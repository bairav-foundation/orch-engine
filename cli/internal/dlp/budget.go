// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package dlp

// Budgets: autonomy L3 means "unattended, within a budget". The DLP proxy
// in front of an agent's model enforces it: requests per minute and
// tokens per day. Over budget, the call is refused with HTTP 429 and
// Retry-After before it reaches the model, so a runaway loop costs
// nothing past the limit.
//
// Tokens are what the model server reports in "usage". OpenAI-style servers
// leave usage out of a stream unless asked, so with a token budget the proxy
// asks (stream_options.include_usage) and drops the extra chunk again if the
// client didn't want it. When there is still no number (a server that
// doesn't report it, a stream the client cut short) the tokens are
// estimated, so not reporting usage is never a way around the budget.
//
// The check happens when a request starts and tokens are known when it
// ends, so requests already running can go past the daily limit; nothing
// new starts after it. Counters live in memory: a Pod restart resets them.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Budget limits one proxy's traffic. Zero fields are unlimited.
type Budget struct {
	RequestsPerMinute int
	TokensPerDay      int64
}

// budgetState tracks use against a Budget. Safe for concurrent use.
type budgetState struct {
	b        Budget
	mu       sync.Mutex
	recent   []time.Time // request times in the last minute
	day      string      // UTC date the token count belongs to
	tokens   int64
	now      func() time.Time
	rejected map[string]uint64
}

func newBudgetState(b Budget) *budgetState {
	return &budgetState{b: b, now: time.Now, rejected: map[string]uint64{}}
}

// allow records a request if it fits the budget. Otherwise it returns
// which limit was hit and how long until it frees up.
func (s *budgetState) allow() (ok bool, limit string, retry time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	s.rollDay(now)
	if s.b.TokensPerDay > 0 && s.tokens >= s.b.TokensPerDay {
		y, m, d := now.UTC().Date()
		midnight := time.Date(y, m, d+1, 0, 0, 0, 0, time.UTC)
		s.rejected["tokens_per_day"]++
		return false, "tokens_per_day", midnight.Sub(now)
	}
	if s.b.RequestsPerMinute > 0 {
		cut := now.Add(-time.Minute)
		i := 0
		for i < len(s.recent) && !s.recent[i].After(cut) {
			i++
		}
		s.recent = s.recent[i:]
		if len(s.recent) >= s.b.RequestsPerMinute {
			s.rejected["requests_per_minute"]++
			return false, "requests_per_minute", s.recent[0].Add(time.Minute).Sub(now)
		}
	}
	if s.b.RequestsPerMinute > 0 { // otherwise it would only grow
		s.recent = append(s.recent, now)
	}
	return true, "", 0
}

func (s *budgetState) rollDay(now time.Time) {
	if d := now.UTC().Format("2006-01-02"); d != s.day {
		s.day, s.tokens = d, 0
	}
}

func (s *budgetState) addTokens(n int64) {
	if n <= 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rollDay(s.now())
	s.tokens += n
}

// snapshot returns tokens used today and rejections by limit.
func (s *budgetState) snapshot() (int64, map[string]uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rollDay(s.now())
	cp := make(map[string]uint64, len(s.rejected))
	for k, v := range s.rejected {
		cp[k] = v
	}
	return s.tokens, cp
}

// refuse writes the 429.
func (s *budgetState) refuse(w http.ResponseWriter, limit string, retry time.Duration) {
	secs := int(retry.Seconds() + 0.999)
	if secs < 1 {
		secs = 1
	}
	w.Header().Set("Retry-After", strconv.Itoa(secs))
	what := map[string]string{
		"requests_per_minute": fmt.Sprintf("%d requests a minute", s.b.RequestsPerMinute),
		"tokens_per_day":      fmt.Sprintf("%d tokens a day", s.b.TokensPerDay),
	}[limit]
	writeJSONError(w, http.StatusTooManyRequests, "budget_exceeded",
		fmt.Sprintf("bairav: over this agent's budget of %s; retry in %ds", what, secs))
}

// askForUsage makes an OpenAI-style streaming request report its usage. It
// returns the body to send, and whether the client didn't ask itself (so
// the usage chunk should be kept from it).
func askForUsage(path string, body []byte) ([]byte, bool) {
	if !strings.HasSuffix(path, "/completions") {
		return body, false
	}
	var v map[string]interface{}
	if decodeJSON(body, &v) != nil || v["stream"] != true {
		return body, false
	}
	so, _ := v["stream_options"].(map[string]interface{})
	if so["include_usage"] == true {
		return body, false
	}
	if so == nil {
		so = map[string]interface{}{}
	}
	so["include_usage"] = true
	v["stream_options"] = so
	out, err := marshalPlain(v)
	if err != nil {
		return body, false
	}
	return out, true
}

// charsPerToken is the usual rule of thumb for English text; other
// languages and code run to more tokens per character.
const charsPerToken = 4

// textChars adds up the text in a JSON value: strings, but not base64
// attachments, which would count an image as hundreds of thousands of
// tokens.
func textChars(v interface{}) int64 {
	switch t := v.(type) {
	case string:
		if strings.HasPrefix(t, "data:") || isBinaryBlob(t) {
			return 0
		}
		return int64(len(t))
	case map[string]interface{}:
		var n int64
		for k, val := range t {
			if k == "data" && t["type"] == "base64" {
				continue
			}
			n += textChars(val)
		}
		return n
	case []interface{}:
		var n int64
		for _, val := range t {
			n += textChars(val)
		}
		return n
	}
	return 0
}

func estimateTokens(body []byte) int64 {
	var v interface{}
	if decodeJSON(body, &v) != nil {
		return int64(len(body)) / charsPerToken
	}
	return (textChars(v) + charsPerToken - 1) / charsPerToken
}

const maxUsageScan = 8 << 20 // bytes of a non-stream reply kept to find its usage

// usageMeter wraps an upstream reply body and, when it has been read to the
// end or closed, adds its tokens to the budget.
type usageMeter struct {
	rc        io.ReadCloser
	s         *budgetState
	promptEst int64 // estimated request tokens, used only when none are reported
	usage     tokenUsage
	done      bool

	whole     bytes.Buffer // not a stream: the reply, bounded
	truncated bool

	sse       *bufio.Reader // a stream: read line by line
	hideUsage bool          // drop the usage-only chunk: the client didn't ask for it
	skipBlank bool          // the blank line ending a dropped event
	pending   []byte
	err       error
	deltas    int64 // chunks with text, each at least a token
}

// meter wraps resp.Body. Errors cost nothing: only a 2xx reply is counted.
func (s *budgetState) meter(resp *http.Response, reqBody []byte, hideUsage bool) io.ReadCloser {
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return resp.Body
	}
	m := &usageMeter{rc: resp.Body, s: s, promptEst: estimateTokens(reqBody), hideUsage: hideUsage}
	if strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
		m.sse = bufio.NewReader(resp.Body)
	}
	return m
}

func (m *usageMeter) Read(p []byte) (int, error) {
	if m.sse == nil {
		n, err := m.rc.Read(p)
		if m.whole.Len()+n <= maxUsageScan {
			m.whole.Write(p[:n])
		} else {
			m.truncated = true
		}
		if err == io.EOF {
			m.finish()
		}
		return n, err
	}
	for len(m.pending) == 0 {
		if m.err != nil {
			if m.err == io.EOF {
				m.finish()
			}
			return 0, m.err
		}
		var line []byte
		line, m.err = m.sse.ReadBytes('\n')
		if m.keepLine(line) {
			m.pending = line
		}
	}
	n := copy(p, m.pending)
	m.pending = m.pending[n:]
	return n, nil
}

// keepLine reads one SSE line for usage and says whether to pass it on.
func (m *usageMeter) keepLine(line []byte) bool {
	trimmed := bytes.TrimSpace(line)
	if m.skipBlank && len(trimmed) == 0 {
		m.skipBlank = false
		return false
	}
	m.skipBlank = false
	if !bytes.HasPrefix(line, []byte("data:")) {
		return true
	}
	data := bytes.TrimSpace(line[len("data:"):])
	if bytes.Contains(data, []byte(`"delta"`)) || bytes.Contains(data, []byte(`"text"`)) {
		m.deltas++
	}
	if m.usage.read(data) && m.hideUsage {
		var c struct {
			Choices []json.RawMessage `json:"choices"`
		}
		if json.Unmarshal(data, &c) == nil && len(c.Choices) == 0 {
			m.skipBlank = true
			return false
		}
	}
	return true
}

func (m *usageMeter) Close() error {
	m.finish()
	return m.rc.Close()
}

func (m *usageMeter) finish() {
	if m.done {
		return
	}
	m.done = true
	if m.sse == nil {
		m.usage.read(m.whole.Bytes())
	}
	n := m.usage.tokens()
	if n == 0 {
		n = m.promptEst + m.deltas
		if m.sse == nil {
			n += m.replyEstimate()
		}
	}
	m.s.addTokens(n)
}

// replyEstimate is for a JSON reply without usage: the text in its choices
// (OpenAI) or content (Anthropic). Embedding vectors aren't text.
func (m *usageMeter) replyEstimate() int64 {
	if m.truncated {
		return maxUsageScan / charsPerToken
	}
	var v struct {
		Choices interface{} `json:"choices"`
		Content interface{} `json:"content"`
	}
	if json.Unmarshal(m.whole.Bytes(), &v) != nil {
		return 0
	}
	return (textChars(v.Choices) + textChars(v.Content) + charsPerToken - 1) / charsPerToken
}

// tokenUsage gathers "usage" across one reply. Numbers in a stream are
// running totals, so the largest one counts.
type tokenUsage struct{ total, in, out int64 }

func (u *tokenUsage) tokens() int64 { return max(u.total, u.in+u.out) }

type usageFields struct {
	Total      int64 `json:"total_tokens"`
	Prompt     int64 `json:"prompt_tokens"`
	Completion int64 `json:"completion_tokens"`
	// Anthropic's names.
	Input  int64 `json:"input_tokens"`
	Output int64 `json:"output_tokens"`
}

// read takes the usage from one JSON object, if it has any.
func (u *tokenUsage) read(b []byte) bool {
	var v struct {
		Usage *usageFields `json:"usage"`
		// Anthropic's message_start event nests it.
		Message *struct {
			Usage *usageFields `json:"usage"`
		} `json:"message"`
	}
	if json.Unmarshal(b, &v) != nil {
		return false
	}
	f := v.Usage
	if f == nil && v.Message != nil {
		f = v.Message.Usage
	}
	if f == nil {
		return false
	}
	u.total = max(u.total, f.Total)
	u.in = max(u.in, f.Prompt, f.Input)
	u.out = max(u.out, f.Completion, f.Output)
	return true
}
