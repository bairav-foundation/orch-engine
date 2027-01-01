// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package dlp

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// streamHoldback is how many bytes of generated text the streaming
// redactor keeps unemitted at the tail of each choice's buffer. A PII
// span that straddles two SSE chunks ("jane@co" | "rp.com") is only
// detectable once both halves are in the buffer, so we never emit the
// last streamHoldback bytes until more text arrives or the choice ends.
//
// 128 bytes covers every built-in and pack detector with room to spare
// (the longest realistic match — a long email address — is well under
// that). Cost: the caller sees text ~128 bytes "late"; total latency
// to the final token is unchanged because the tail is flushed on
// finish_reason / [DONE].
const streamHoldback = 128

// streamKind reports which streaming shape a path produces, or "" when the
// path isn't one that streams text.
func streamKind(path string) string {
	switch {
	case strings.HasSuffix(path, "/chat/completions"):
		return "chat"
	case strings.HasSuffix(path, "/completions"):
		return "completion"
	case strings.HasSuffix(path, "/messages"):
		return "messages" // Anthropic Messages SSE
	case strings.HasSuffix(path, "/responses"):
		return "responses" // OpenAI Responses SSE
	}
	return ""
}

// streamRedactor redacts model streams incrementally. A reply is made of
// several texts that grow side by side: the answer, the model's reasoning,
// a refusal, the arguments of each tool call. Each is a channel with its own
// buffer. Every chunk is appended, the buffer is scanned, and only the part
// that can no longer be inside an undetected span is sent on. The rest goes
// out when the choice (or block, or item) finishes.
//
// Which fields are text isn't a list we keep: any string in a delta is, so
// a field some server adds next year ("reasoning_details") is covered too.
type streamRedactor struct {
	p     *replyScanner
	kind  string // "chat" | "completion" | "messages" | "responses"
	chans map[string]*streamChannel
	order []string // channel keys, in the order they first appeared
	// hits are counted once, at the moment the span is emitted, so
	// re-scanning the same buffer across chunks never double counts.
	hits []Hit
	// pendingEvent holds an "event:" line until its data line arrives, so
	// held-back text can be flushed as a complete event before the event
	// that closes its block (messages and responses kinds).
	pendingEvent string
}

// streamChannel is one growing text and where it lives in a chunk.
type streamChannel struct {
	choice int                    // chat, completion: the choice; messages: the block
	path   []pathStep             // chat, completion: where the text sits in the choice
	event  map[string]interface{} // messages, responses: the last delta event, reused for the tail
	field  string                 // messages, responses: the field that holds the text
	buf    string
}

// pathStep is a key of an object or, with key "", an element of a list.
// List elements are told apart by their "index" field when they have one
// (tool_calls), since a chunk carries only the elements that changed.
type pathStep struct {
	key     string
	index   int
	indexed bool
}

func newStreamRedactor(p *replyScanner, kind string) *streamRedactor {
	return &streamRedactor{p: p, kind: kind, chans: map[string]*streamChannel{}}
}

func (s *streamRedactor) channel(key string) *streamChannel {
	ch := s.chans[key]
	if ch == nil {
		ch = &streamChannel{}
		s.chans[key] = ch
		s.order = append(s.order, key)
	}
	return ch
}

// drain returns the redacted text of a channel that is safe to emit. When
// final is true the whole buffer is emitted.
func (s *streamRedactor) drain(ch *streamChannel, final bool) string {
	buf := ch.buf
	if buf == "" {
		return ""
	}
	hits := Scan(buf, s.p.detectors)

	cut := len(buf)
	if !final {
		cut = len(buf) - s.p.hold
		if cut < 0 {
			cut = 0
		}
		// Never cut through a detected span — pull the cut back to the
		// span's start and repeat until stable (overlapping candidates).
		for moved := true; moved; {
			moved = false
			for _, h := range hits {
				if h.Start < cut && h.End > cut {
					cut = h.Start
					moved = true
				}
			}
		}
		// Keep the cut on a UTF-8 boundary so we never split a rune.
		for cut > 0 && cut < len(buf) && !utf8.RuneStart(buf[cut]) {
			cut--
		}
	}

	var emitted, redactable []Hit
	for _, h := range hits {
		if h.End <= cut {
			emitted = append(emitted, h)
			// Response side: anything but audit_only gets redacted — see
			// inspectResponse for why block degrades to redact here.
			if effectiveAction(h, s.p.cfg.Action) != ActionAuditOnly {
				redactable = append(redactable, h)
			}
		}
	}
	s.hits = append(s.hits, emitted...)
	out := Redact(buf[:cut], redactable)
	ch.buf = buf[cut:]
	return out
}

// walkNow redacts strings that arrive whole (an error message, a tool's
// name), without holding anything back.
func (s *streamRedactor) walkNow(v interface{}) (interface{}, bool) {
	changed := false
	out := s.p.walk(v, &s.hits, &changed)
	return out, changed
}

// arrivesWhole are delta fields that clients need at once and that servers
// send in one piece. They're scanned, but not held back.
var arrivesWhole = map[string]bool{"name": true, "format": true, "status": true}

// touched is a channel that got text in the current chunk, and how to put
// the redacted text back.
type touched struct {
	ch  *streamChannel
	set func(string)
}

// collect appends every string under v to its channel.
func (s *streamRedactor) collect(choice int, path []pathStep, v interface{}, got *[]touched) {
	add := func(path []pathStep, text string, set func(string)) {
		key := fmt.Sprintf("%d %+v", choice, path)
		ch := s.channel(key)
		if ch.path == nil {
			ch.choice, ch.path = choice, append([]pathStep(nil), path...)
		}
		ch.buf += text
		*got = append(*got, touched{ch, set})
	}
	switch t := v.(type) {
	case map[string]interface{}:
		for k, val := range t {
			at := append(append([]pathStep(nil), path...), pathStep{key: k})
			text, isText := val.(string)
			switch {
			case walkSkipKeys[k]:
			case k == "data" && len(path) > 0 && path[len(path)-1].key == "audio": // base64 sound; its transcript is text
			case isText && arrivesWhole[k]:
				t[k], _ = s.walkNow(text)
			case isText:
				add(at, text, func(out string) { t[k] = out })
			default:
				s.collect(choice, at, val, got)
			}
		}
	case []interface{}:
		for i, val := range t {
			step := pathStep{index: i}
			if m, ok := val.(map[string]interface{}); ok {
				if f, ok := m["index"].(float64); ok {
					step = pathStep{index: int(f), indexed: true}
				}
			}
			at := append(append([]pathStep(nil), path...), step)
			if text, ok := val.(string); ok {
				add(at, text, func(out string) { t[i] = out })
				continue
			}
			s.collect(choice, at, val, got)
		}
	}
}

// putAt adds text to the string at path inside v, creating what's missing.
func putAt(v interface{}, path []pathStep, text string) interface{} {
	if len(path) == 0 {
		old, _ := v.(string)
		return old + text
	}
	step := path[0]
	if step.key != "" {
		m, ok := v.(map[string]interface{})
		if !ok {
			m = map[string]interface{}{}
		}
		m[step.key] = putAt(m[step.key], path[1:], text)
		return m
	}
	list, _ := v.([]interface{})
	for i, el := range list {
		m, isMap := el.(map[string]interface{})
		f, hasIndex := m["index"].(float64)
		if (step.indexed && isMap && hasIndex && int(f) == step.index) || (!step.indexed && i == step.index) {
			list[i] = putAt(el, path[1:], text)
			return list
		}
	}
	var el interface{}
	if step.indexed {
		el = map[string]interface{}{"index": float64(step.index)}
	}
	return append(list, putAt(el, path[1:], text))
}

// processPayload rewrites one parsed chat or completion chunk in place.
// Returns true when it was modified and must be re-serialised.
func (s *streamRedactor) processPayload(payload map[string]interface{}) bool {
	changed := false
	for k, v := range payload { // an error or a warning next to the choices
		if k == "choices" || walkSkipKeys[k] {
			continue
		}
		out, ch := s.walkNow(v)
		if ch {
			payload[k], changed = out, true
		}
	}
	choices, _ := payload["choices"].([]interface{})
	for pos, c := range choices {
		choice, ok := c.(map[string]interface{})
		if !ok {
			continue
		}
		idx := pos
		if f, ok := choice["index"].(float64); ok {
			idx = int(f)
		}
		// Token by token copies of the text we're holding back.
		if choice["logprobs"] != nil {
			choice["logprobs"], changed = nil, true
		}
		var got []touched
		s.collect(idx, nil, choice, &got)
		finished := choice["finish_reason"] != nil
		for _, t := range got {
			t.set(s.drain(t.ch, finished))
			changed = true
		}
		if !finished {
			continue
		}
		if s.putTails(choice, idx) {
			changed = true
		}
	}
	return changed
}

// putTails adds what is still held for a choice to it.
func (s *streamRedactor) putTails(choice map[string]interface{}, idx int) bool {
	added := false
	for _, key := range s.order {
		ch := s.chans[key]
		if ch.path == nil || ch.choice != idx {
			continue
		}
		if tail := s.drain(ch, true); tail != "" {
			putAt(choice, ch.path, tail)
			added = true
		}
	}
	return added
}

// flushAll emits any still-buffered text as synthetic SSE frames. Called
// on [DONE] and on upstream EOF so a stream that never sends a
// finish_reason still delivers every (redacted) byte.
func (s *streamRedactor) flushAll() string {
	var sb strings.Builder
	if s.kind == "messages" || s.kind == "responses" {
		for _, key := range s.order {
			sb.WriteString(s.eventTail(s.chans[key]))
		}
	} else {
		seen := map[int]bool{}
		var idxs []int
		for _, key := range s.order {
			if ch := s.chans[key]; ch.buf != "" && !seen[ch.choice] {
				seen[ch.choice] = true
				idxs = append(idxs, ch.choice)
			}
		}
		sort.Ints(idxs)
		for _, i := range idxs {
			choice := map[string]interface{}{"index": i, "finish_reason": nil}
			if !s.putTails(choice, i) {
				continue
			}
			frame := map[string]interface{}{"choices": []interface{}{choice}}
			if s.kind == "chat" {
				frame["object"] = "chat.completion.chunk"
			}
			if b, err := json.Marshal(frame); err == nil {
				fmt.Fprintf(&sb, "data: %s\n\n", b)
			}
		}
	}
	if s.pendingEvent != "" { // stream ended between an event: and its data:
		sb.WriteString(s.pendingEvent)
		s.pendingEvent = ""
	}
	return sb.String()
}

// asText redacts a line that isn't the JSON we expect, as plain text.
func (s *streamRedactor) asText(line string) string {
	out, _ := s.walkNow(line)
	return out.(string)
}

// processLine transforms one raw SSE line. Non-data lines (comments,
// "event:", blank separators) pass through untouched.
func (s *streamRedactor) processLine(line string) string {
	if s.kind == "messages" || s.kind == "responses" {
		return s.processEventLine(line)
	}
	trimmed := strings.TrimRight(line, "\r\n")
	if !strings.HasPrefix(trimmed, "data:") {
		return line
	}
	data := strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
	if data == "[DONE]" {
		return s.flushAll() + line
	}
	var payload map[string]interface{}
	if err := json.Unmarshal([]byte(data), &payload); err != nil {
		return s.asText(line)
	}
	if !s.processPayload(payload) {
		return line
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return s.asText(line)
	}
	return "data: " + string(b) + "\n"
}

// forwardStream relays an SSE response line by line through a
// streamRedactor, flushing after every line so the caller still sees
// tokens incrementally.
func (p *replyScanner) forwardStream(w http.ResponseWriter, resp *http.Response, kind string, entry *AuditEntry, started time.Time) {
	for k, vs := range resp.Header {
		if strings.EqualFold(k, "Content-Length") {
			continue // body is rewritten; length unknown up front
		}
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	flusher, _ := w.(http.Flusher)

	sr := newStreamRedactor(p, kind)
	reader := bufio.NewReader(resp.Body)
	for {
		line, err := reader.ReadString('\n')
		if line != "" {
			if _, werr := io.WriteString(w, sr.processLine(line)); werr != nil {
				break
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if err != nil {
			break
		}
	}
	if tail := sr.flushAll(); tail != "" {
		_, _ = io.WriteString(w, tail)
		if flusher != nil {
			flusher.Flush()
		}
	}

	entry.ResponseHits = len(sr.hits)
	entry.ResponseLabels = Labels(sr.hits)
	if respAction := overallAction(sr.hits, p.cfg.Action); len(sr.hits) > 0 && actionRank(respAction) > actionRank(entry.Action) {
		entry.Action = respAction
	}
	entry.UpstreamCode = resp.StatusCode
	entry.LatencyMS = time.Since(started).Milliseconds()
	p.writeAudit(*entry)
}

// -----------------------------------------------------------------------------
// Streams of named events: Anthropic Messages and OpenAI Responses
//
//	event: content_block_delta
//	data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hel"}}
//
//	event: response.output_text.delta
//	data: {"type":"response.output_text.delta","item_id":"msg_1","content_index":0,"delta":"Hel"}
//
// Deltas (answer, reasoning, tool arguments) are held back and redacted like
// chat deltas. The tail goes out as one more delta event right before the
// event that closes the block or item. Everything else is redacted whole;
// the Responses API repeats the full text in its "done" and "completed"
// events.
// -----------------------------------------------------------------------------

func (s *streamRedactor) processEventLine(line string) string {
	trimmed := strings.TrimRight(line, "\r\n")
	switch {
	case strings.HasPrefix(trimmed, "event:"):
		s.pendingEvent = line
		return ""
	case !strings.HasPrefix(trimmed, "data:"):
		ev := s.pendingEvent
		s.pendingEvent = ""
		return ev + line
	}
	ev := s.pendingEvent
	s.pendingEvent = ""
	data := strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
	if data == "[DONE]" {
		return s.flushAll() + ev + line
	}
	var payload map[string]interface{}
	if err := json.Unmarshal([]byte(data), &payload); err != nil {
		return ev + s.asText(line)
	}

	before, changed := "", false
	typ, _ := payload["type"].(string)
	delta, isObject := payload["delta"].(map[string]interface{})
	text, isText := payload["delta"].(string)
	switch {
	case typ == "content_block_delta" && isObject: // Anthropic
		field := map[string]string{"text_delta": "text", "thinking_delta": "thinking", "input_json_delta": "partial_json"}[fmt.Sprint(delta["type"])]
		if text, ok := delta[field].(string); ok && field != "" {
			delta[field], changed = s.eventDelta(blockKey(payload)+" "+field, payload, field, text), true
			break
		}
		changed = s.walkEvent(payload)
	case typ == "content_block_stop":
		for _, key := range s.order {
			if strings.HasPrefix(key, blockKey(payload)+" ") {
				before += s.eventTail(s.chans[key])
			}
		}
	case strings.HasSuffix(typ, ".delta") && isText: // OpenAI Responses
		payload["delta"], changed = s.eventDelta(itemKey(typ, payload), payload, "", text), true
		if payload["logprobs"] != nil {
			payload["logprobs"] = []interface{}{}
		}
	case strings.HasSuffix(typ, ".done"):
		if ch := s.chans[itemKey(strings.TrimSuffix(typ, ".done")+".delta", payload)]; ch != nil {
			before = s.eventTail(ch)
		}
		changed = s.walkEvent(payload)
	default:
		if typ == "response.completed" || typ == "response.incomplete" || typ == "response.failed" || typ == "message_stop" {
			before = s.flushAll()
		}
		changed = s.walkEvent(payload)
	}
	if !changed {
		return before + ev + line
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return before + ev + s.asText(line)
	}
	return before + ev + "data: " + string(b) + "\n"
}

// walkEvent redacts every string of an event that isn't a delta.
func (s *streamRedactor) walkEvent(payload map[string]interface{}) bool {
	_, changed := s.walkNow(payload)
	if changed {
		dropLogprobs(payload)
	}
	return changed
}

func blockKey(payload map[string]interface{}) string {
	return fmt.Sprintf("block %v", payload["index"])
}

func itemKey(typ string, payload map[string]interface{}) string {
	return fmt.Sprint(typ, " ", payload["item_id"], " ", payload["output_index"], " ", payload["content_index"], " ", payload["summary_index"])
}

// eventDelta adds text to a channel and returns what may go out now. It
// remembers the event, to say where the tail belongs.
func (s *streamRedactor) eventDelta(key string, payload map[string]interface{}, field, text string) string {
	ch := s.channel(key)
	ch.buf += text
	ch.field = field
	ch.event = map[string]interface{}{}
	for k, v := range payload {
		if k != "delta" && k != "logprobs" && k != "obfuscation" {
			ch.event[k] = v
		}
	}
	if d, ok := payload["delta"].(map[string]interface{}); ok {
		ch.event["delta"] = map[string]interface{}{"type": d["type"]}
	}
	return s.drain(ch, false)
}

// eventTail drains a channel completely and wraps the text in a delta event
// of its own ("" when nothing is held).
func (s *streamRedactor) eventTail(ch *streamChannel) string {
	text := s.drain(ch, true)
	if text == "" || ch.event == nil {
		return ""
	}
	if d, ok := ch.event["delta"].(map[string]interface{}); ok {
		d[ch.field] = text
	} else {
		ch.event["delta"] = text
	}
	b, err := json.Marshal(ch.event)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("event: %v\ndata: %s\n\n", ch.event["type"], b)
}
