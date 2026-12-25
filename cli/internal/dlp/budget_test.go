// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package dlp

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

// usageServer answers chat completions with `tokens` of usage, as JSON or
// as an SSE stream whose last chunk carries the usage.
func usageServer(t *testing.T, tokens int, stream bool) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if stream {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
			_, _ = io.WriteString(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":"+strconv.Itoa(tokens-2)+",\"completion_tokens\":2,\"total_tokens\":"+strconv.Itoa(tokens)+"}}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}],"usage":{"total_tokens":`+strconv.Itoa(tokens)+`}}`)
	}))
}

func chat(t *testing.T, url string) (int, http.Header, string) {
	t.Helper()
	resp, err := http.Post(url+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"hello"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, string(b)
}

func budgetProxy(t *testing.T, up *httptest.Server, b Budget, dir Direction) (*httptest.Server, *Proxy, *Metrics, *lockedAudit) {
	t.Helper()
	met, audit := &Metrics{}, &lockedAudit{}
	p, err := NewProxy(Config{Upstream: up.URL + "/v1", Budget: &b, Metrics: met, Audit: audit, Direction: dir})
	if err != nil {
		t.Fatal(err)
	}
	return httptest.NewServer(p), p, met, audit
}

func TestBudget_RequestsPerMinute(t *testing.T) {
	up := usageServer(t, 10, false)
	defer up.Close()
	px, p, met, audit := budgetProxy(t, up, Budget{RequestsPerMinute: 2}, DirectionBoth)
	defer px.Close()
	clock := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	p.budget.now = func() time.Time { return clock }

	for i := 0; i < 2; i++ {
		if code, _, body := chat(t, px.URL); code != 200 {
			t.Fatalf("request %d within budget: %d %s", i, code, body)
		}
	}
	code, h, body := chat(t, px.URL)
	if code != 429 || !strings.Contains(body, "budget_exceeded") || !strings.Contains(body, "2 requests a minute") || h.Get("Retry-After") != "60" {
		t.Fatalf("third request should be refused: %d %q %s", code, h.Get("Retry-After"), body)
	}
	// 30s later the first request is still in the window; 61s later it isn't.
	clock = clock.Add(30 * time.Second)
	if code, h, _ := chat(t, px.URL); code != 429 || h.Get("Retry-After") != "30" {
		t.Fatalf("still over: %d %q", code, h.Get("Retry-After"))
	}
	clock = clock.Add(31 * time.Second)
	if code, _, _ := chat(t, px.URL); code != 200 {
		t.Fatalf("window moved on: %d", code)
	}
	var sb strings.Builder
	_ = met.Write(&sb)
	if !strings.Contains(sb.String(), `bairav_dlp_budget_rejections_total{limit="requests_per_minute"} 2`) {
		t.Fatalf("metrics:\n%s", sb.String())
	}
	var audited bool
	for _, e := range audit.all() {
		if e.Event == "budget_exceeded" && e.Action == ActionBlock {
			audited = true
		}
	}
	if !audited {
		t.Fatal("a refusal must be in the audit log")
	}
}

func TestBudget_TokensPerDay(t *testing.T) {
	for _, tc := range []struct {
		name   string
		stream bool
		dir    Direction
	}{
		{"json, response inspected", false, DirectionBoth},
		{"json, request only (pass-through)", false, DirectionRequest},
		{"stream, response inspected", true, DirectionBoth},
		{"stream, pass-through", true, DirectionRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := usageServer(t, 40, tc.stream)
			defer up.Close()
			px, p, met, _ := budgetProxy(t, up, Budget{TokensPerDay: 100}, tc.dir)
			defer px.Close()
			clock := time.Date(2026, 12, 25, 23, 0, 0, 0, time.UTC)
			p.budget.now = func() time.Time { return clock }

			for i := 0; i < 3; i++ { // 40 + 40 + 40: the third starts at 80 < 100, so it runs
				if code, _, body := chat(t, px.URL); code != 200 {
					t.Fatalf("request %d: %d %s", i, code, body)
				}
			}
			if used, _ := p.budget.snapshot(); used != 120 {
				t.Fatalf("tokens counted: %d, want 120", used)
			}
			code, h, body := chat(t, px.URL)
			if code != 429 || !strings.Contains(body, "100 tokens a day") || h.Get("Retry-After") != "3600" {
				t.Fatalf("over the daily budget until midnight UTC: %d %q %s", code, h.Get("Retry-After"), body)
			}
			var sb strings.Builder
			_ = met.Write(&sb)
			if !strings.Contains(sb.String(), "bairav_dlp_budget_tokens_today 120") || !strings.Contains(sb.String(), "bairav_dlp_budget_tokens_per_day 100") {
				t.Fatalf("metrics:\n%s", sb.String())
			}
			// A new UTC day starts from zero.
			clock = clock.Add(time.Hour + time.Second)
			if code, _, _ := chat(t, px.URL); code != 200 {
				t.Fatalf("new day: %d", code)
			}
		})
	}
}

func TestBudget_NoneConfigured(t *testing.T) {
	up := usageServer(t, 10, false)
	defer up.Close()
	p, err := NewProxy(Config{Upstream: up.URL + "/v1", Budget: &Budget{}})
	if err != nil {
		t.Fatal(err)
	}
	if p.budget != nil {
		t.Fatal("an all-zero budget means no budget")
	}
}

func TestTokenUsage(t *testing.T) {
	for _, tc := range []struct {
		chunks []string
		want   int64
	}{
		{[]string{`{"usage":{"total_tokens":12}}`}, 12},
		{[]string{`{"usage":{"prompt_tokens":5,"completion_tokens":7}}`}, 12},
		{[]string{`{"usage":{"input_tokens":3,"output_tokens":4}}`}, 7},
		{[]string{`{"choices":[]}`}, 0},
		{[]string{`not json`}, 0},
		// Anthropic streams: input in message_start, output (cumulative) in message_delta.
		{[]string{`{"type":"message_start","message":{"usage":{"input_tokens":25,"output_tokens":1}}}`,
			`{"type":"message_delta","usage":{"output_tokens":15}}`}, 40},
	} {
		var u tokenUsage
		for _, c := range tc.chunks {
			u.read([]byte(c))
		}
		if got := u.tokens(); got != tc.want {
			t.Errorf("%v: %d, want %d", tc.chunks, got, tc.want)
		}
	}
}

func budgetChat(t *testing.T, url, body string) string {
	t.Helper()
	resp, err := http.Post(url+"/v1/chat/completions", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

// An OpenAI-style server only reports usage on a stream when asked. The
// proxy asks, counts it, and keeps the extra chunk from a client that
// didn't ask (many index choices[0] and would crash on it).
func TestBudget_StreamAsksForUsage(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			StreamOptions struct {
				IncludeUsage bool `json:"include_usage"`
			} `json:"stream_options"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
		if req.StreamOptions.IncludeUsage {
			_, _ = io.WriteString(w, "data: {\"choices\":[],\"usage\":{\"total_tokens\":77}}\n\n")
		}
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer up.Close()
	for _, dir := range []Direction{DirectionBoth, DirectionRequest} {
		px, p, _, _ := budgetProxy(t, up, Budget{TokensPerDay: 1000}, dir)
		out := budgetChat(t, px.URL, `{"model":"m","stream":true,"messages":[{"role":"user","content":"hello"}]}`)
		if strings.Contains(out, "usage") || !strings.Contains(out, "hi") || !strings.Contains(out, "[DONE]") || strings.Contains(out, "\n\n\n") {
			t.Fatalf("%s: the client should see the stream it asked for:\n%q", dir, out)
		}
		if used, _ := p.budget.snapshot(); used != 77 {
			t.Fatalf("%s: counted %d, want 77", dir, used)
		}
		out = budgetChat(t, px.URL, `{"model":"m","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"hello"}]}`)
		if !strings.Contains(out, `"total_tokens":77`) {
			t.Fatalf("%s: a client that asked for usage must get it:\n%q", dir, out)
		}
		px.Close()
	}
}

// No usage from the server is not a free pass: tokens are estimated.
func TestBudget_NoUsageIsEstimated(t *testing.T) {
	long := strings.Repeat("word ", 400) // 2000 characters, ~500 tokens
	for name, stream := range map[string]bool{"json": false, "stream": true} {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if stream {
				w.Header().Set("Content-Type", "text/event-stream")
				for i := 0; i < 30; i++ {
					_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n")
				}
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"`+long+`"}}]}`)
		}))
		px, p, _, _ := budgetProxy(t, up, Budget{TokensPerDay: 100000}, DirectionBoth)
		budgetChat(t, px.URL, `{"model":"m","stream":`+strconv.FormatBool(stream)+`,"messages":[{"role":"user","content":"`+long+`"}]}`)
		used, _ := p.budget.snapshot()
		want := map[string]int64{"json": 1000, "stream": 530}[name]
		if used < want || used > want+20 {
			t.Errorf("%s: estimated %d tokens, want about %d", name, used, want)
		}
		px.Close()
		up.Close()
	}
	// An attached image is not hundreds of thousands of tokens.
	img := `{"messages":[{"content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,` + strings.Repeat("A", 100000) + `"}}]}]}`
	if n := estimateTokens([]byte(img)); n > 50 {
		t.Errorf("image counted as %d tokens", n)
	}
}

func TestBudget_FailedCallsCostNothing(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":"model not loaded"}`, http.StatusServiceUnavailable)
	}))
	defer up.Close()
	px, p, _, _ := budgetProxy(t, up, Budget{TokensPerDay: 100}, DirectionBoth)
	defer px.Close()
	chat(t, px.URL)
	if used, _ := p.budget.snapshot(); used != 0 {
		t.Fatalf("a 503 counted %d tokens", used)
	}
	// With only a token budget, request times aren't kept: they'd never be pruned.
	if len(p.budget.recent) != 0 {
		t.Fatalf("kept %d request times without a per-minute limit", len(p.budget.recent))
	}
}
