// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package dlp

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const replyCard = "4111 1111 1111 1111"

// replyThrough runs one model reply through a proxy that inspects responses
// and returns what the caller gets.
func replyThrough(t *testing.T, path, contentType, reply string) (string, *lockedAudit) {
	t.Helper()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", contentType)
		_, _ = io.WriteString(w, reply)
	}))
	defer up.Close()
	audit := &lockedAudit{}
	p, err := NewProxy(Config{Upstream: up.URL + "/v1", Direction: DirectionBoth, Audit: audit})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(p)
	defer srv.Close()
	resp, err := http.Post(srv.URL+"/v1"+path, "application/json", strings.NewReader(`{"input":"hi"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b), audit
}

// Every text a reply can carry is redacted, not only the answer.
func TestReply_EveryTextIsRedacted(t *testing.T) {
	for name, c := range map[string][2]string{
		"answer":             {"/chat/completions", `{"choices":[{"message":{"content":"card %s"}}]}`},
		"reasoning":          {"/chat/completions", `{"choices":[{"message":{"content":"ok","reasoning_content":"the card is %s"}}]}`},
		"reasoning (vendor)": {"/chat/completions", `{"choices":[{"message":{"content":"ok","reasoning_details":[{"type":"reasoning.text","text":"it is %s"}]}}]}`},
		"refusal":            {"/chat/completions", `{"choices":[{"message":{"content":null,"refusal":"I can't share %s"}}]}`},
		"tool arguments":     {"/chat/completions", `{"choices":[{"message":{"content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"pay","arguments":"{\"card\":\"%s\"}"}}]}}]}`},
		"content parts":      {"/chat/completions", `{"choices":[{"message":{"content":[{"type":"text","text":"card %s"}]}}]}`},
		"logprobs":           {"/chat/completions", `{"choices":[{"message":{"content":"card %[1]s"},"logprobs":{"content":[{"token":"%[1]s"},{"token":"4111"}]}}]}`},
		"completion":         {"/completions", `{"choices":[{"text":"card %s"}]}`},
		"responses text":     {"/responses", `{"output":[{"type":"message","content":[{"type":"output_text","text":"card %s"}]}]}`},
		"responses thinking": {"/responses", `{"output":[{"type":"reasoning","summary":[{"type":"summary_text","text":"card %s"}]}]}`},
		"responses call":     {"/responses", `{"output":[{"type":"function_call","name":"pay","arguments":"{\"card\":\"%s\"}"}]}`},
		"anthropic thinking": {"/messages", `{"content":[{"type":"thinking","thinking":"card %s","signature":"x"}]}`},
		"an error":           {"/chat/completions", `{"error":{"message":"bad prompt: %s"}}`},
	} {
		got, audit := replyThrough(t, c[0], "application/json", fmt.Sprintf(c[1], replyCard))
		if strings.Contains(got, replyCard) || !strings.Contains(got, "[REDACTED:CREDIT_CARD]") {
			t.Errorf("%s: %s", name, got)
		}
		if name == "logprobs" && strings.Contains(got, "4111") {
			t.Errorf("logprobs repeat the redacted text: %s", got)
		}
		if !json.Valid([]byte(got)) {
			t.Errorf("%s: not JSON: %s", name, got)
		}
		if e := audit.all(); len(e) != 1 || e[0].ResponseHits == 0 {
			t.Errorf("%s: audit %+v", name, e)
		}
	}
	if got, _ := replyThrough(t, "/chat/completions", "text/html", "<p>upstream said "+replyCard+"</p>"); strings.Contains(got, replyCard) {
		t.Errorf("a reply that isn't JSON: %s", got)
	}
}

// A reply without hits arrives byte for byte.
func TestReply_CleanIsUntouched(t *testing.T) {
	in := `{"id":"x", "choices":[{"message":{"content":"hello","reasoning_content":"think"},"logprobs":{"content":[{"token":"hello"}]}}], "n": 1.50}`
	if got, _ := replyThrough(t, "/chat/completions", "application/json", in); got != in {
		t.Errorf("changed: %s", got)
	}
}

// sse joins payloads into a stream. With events, each data line gets its
// "event:" line, as Anthropic and the Responses API send it.
func sse(events bool, payloads ...string) string {
	var sb strings.Builder
	for _, p := range payloads {
		if events {
			var v struct{ Type string }
			_ = json.Unmarshal([]byte(p), &v)
			fmt.Fprintf(&sb, "event: %s\n", v.Type)
		}
		fmt.Fprintf(&sb, "data: %s\n\n", p)
	}
	return sb.String()
}

// gather replays a stream the way a client does: every text field grows by
// what each delta adds. Keys look like "reasoning_content" or "call 0".
func gather(t *testing.T, stream string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, line := range strings.Split(stream, "\n") {
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok || data == "[DONE]" {
			continue
		}
		var v struct {
			Type    string
			Index   int
			Delta   json.RawMessage
			Choices []struct {
				Text  string
				Delta struct {
					Content   string
					Reasoning string `json:"reasoning_content"`
					ToolCalls []struct {
						Index    int
						Function struct{ Name, Arguments string }
					} `json:"tool_calls"`
				}
			}
		}
		if err := json.Unmarshal([]byte(data), &v); err != nil {
			t.Fatalf("%v in %s", err, line)
		}
		for _, c := range v.Choices {
			out["text"] += c.Text
			out["content"] += c.Delta.Content
			out["reasoning"] += c.Delta.Reasoning
			for _, tc := range c.Delta.ToolCalls {
				out[fmt.Sprint("name ", tc.Index)] += tc.Function.Name
				out[fmt.Sprint("call ", tc.Index)] += tc.Function.Arguments
			}
		}
		var s string
		var d struct {
			Text, Thinking string
			JSON           string `json:"partial_json"`
		}
		if json.Unmarshal(v.Delta, &s) == nil {
			out[v.Type] += s
		} else if json.Unmarshal(v.Delta, &d) == nil {
			out[fmt.Sprint("block ", v.Index)] += d.Text + d.Thinking + d.JSON
		}
	}
	return out
}

func TestReplyStream_ReasoningAndToolCalls(t *testing.T) {
	long := strings.Repeat("word ", 60)
	stream := sse(false,
		`{"choices":[{"index":0,"delta":{"role":"assistant","content":""}}]}`,
		`{"choices":[{"index":0,"delta":{"reasoning_content":"the card 4111 11"}}]}`,
		`{"choices":[{"index":0,"delta":{"reasoning_content":"11 1111 1111 again `+long+`"}}]}`,
		`{"choices":[{"index":0,"delta":{"content":"Paying "}}]}`,
		`{"choices":[{"index":0,"delta":{"content":"now."},"logprobs":{"content":[{"token":"now"}]}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"a","type":"function","function":{"name":"pay","arguments":"{\"card\":\"4111 "}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"1111 1111 1111\"}"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"b","type":"function","function":{"name":"log","arguments":"{\"ok\":true}"}}]}}]}`,
		`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
	) + "data: [DONE]\n\n"
	got, audit := replyThrough(t, "/chat/completions", "text/event-stream", stream)
	if strings.Contains(got, "logprobs\":{") {
		t.Errorf("logprobs pass: %s", got)
	}
	all := gather(t, got)
	for k, want := range map[string]string{
		"reasoning": "the card [REDACTED:CREDIT_CARD] again " + long,
		"content":   "Paying now.",
		"name 0":    "pay", "name 1": "log",
		"call 0": `{"card":"[REDACTED:CREDIT_CARD]"}`, "call 1": `{"ok":true}`,
	} {
		if all[k] != want {
			t.Errorf("%s = %q, want %q", k, all[k], want)
		}
	}
	// A tool's name can't wait for the end: clients show it.
	if i, j := strings.Index(got, `"pay"`), strings.Index(got, `"finish_reason":"tool_calls"`); i < 0 || i > j {
		t.Errorf("name held back: %s", got)
	}
	if e := audit.all(); len(e) != 1 || e[0].ResponseHits != 2 {
		t.Errorf("audit %+v", e)
	}
}

// The upstream may stop without a finish_reason: nothing is lost, nothing
// slips through.
func TestReplyStream_CutOff(t *testing.T) {
	stream := sse(false,
		`{"choices":[{"index":0,"delta":{"reasoning_content":"card 4111 1111"}},{"index":1,"delta":{"content":"second"}}]}`,
		`{"choices":[{"index":0,"delta":{"reasoning_content":" 1111 1111","tool_calls":[{"index":2,"function":{"arguments":"{}"}}]}}]}`)
	got, _ := replyThrough(t, "/chat/completions", "text/event-stream", stream)
	all := gather(t, got)
	if all["reasoning"] != "card [REDACTED:CREDIT_CARD]" || all["content"] != "second" || all["call 2"] != "{}" {
		t.Errorf("%v\n%s", all, got)
	}
}

func TestReplyStream_Responses(t *testing.T) {
	stream := sse(true,
		`{"type":"response.created","response":{"id":"r1","output":[]}}`,
		`{"type":"response.reasoning_summary_text.delta","item_id":"rs","output_index":0,"summary_index":0,"delta":"card 4111 1111"}`,
		`{"type":"response.reasoning_summary_text.delta","item_id":"rs","output_index":0,"summary_index":0,"delta":" 1111 1111"}`,
		`{"type":"response.reasoning_summary_text.done","item_id":"rs","output_index":0,"summary_index":0,"text":"card `+replyCard+`"}`,
		`{"type":"response.output_text.delta","item_id":"m","output_index":1,"content_index":0,"delta":"Your card 4111 1111 1","logprobs":[{"token":"4111"}]}`,
		`{"type":"response.output_text.delta","item_id":"m","output_index":1,"content_index":0,"delta":"111 1111."}`,
		`{"type":"response.output_text.done","item_id":"m","output_index":1,"content_index":0,"text":"Your card `+replyCard+`."}`,
		`{"type":"response.function_call_arguments.delta","item_id":"f","output_index":2,"delta":"{\"card\":\"`+replyCard+`\"}"}`,
		`{"type":"response.completed","response":{"id":"r1","output":[{"type":"message","content":[{"type":"output_text","text":"Your card `+replyCard+`."}]}]}}`)
	got, _ := replyThrough(t, "/responses", "text/event-stream", stream)
	if strings.Contains(got, "4111") {
		t.Errorf("card in the stream:\n%s", got)
	}
	all := gather(t, got)
	for k, want := range map[string]string{
		"response.reasoning_summary_text.delta":  "card [REDACTED:CREDIT_CARD]",
		"response.output_text.delta":             "Your card [REDACTED:CREDIT_CARD].",
		"response.function_call_arguments.delta": `{"card":"[REDACTED:CREDIT_CARD]"}`,
	} {
		if all[k] != want {
			t.Errorf("%s = %q, want %q", k, all[k], want)
		}
	}
	// The held tail comes before the event that closes its item, and every
	// data line still has its own event line.
	if strings.Index(got, "event: response.output_text.done") < strings.LastIndex(got, "event: response.output_text.delta") {
		t.Errorf("order:\n%s", got)
	}
	if strings.Count(got, "event: ") != strings.Count(got, "data: ") {
		t.Errorf("events and data don't pair up:\n%s", got)
	}
}

func TestReplyStream_AnthropicThinkingAndTools(t *testing.T) {
	stream := sse(true,
		`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"card 4111 1111"}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":" 1111 1111"}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"c2ln"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"t","name":"pay","input":{}}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"card\":\"4111 1111 "}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"1111 1111\"}"}}`,
		`{"type":"content_block_stop","index":1}`,
		`{"type":"message_stop"}`)
	got, _ := replyThrough(t, "/messages", "text/event-stream", stream)
	all := gather(t, got)
	if all["block 0"] != "card [REDACTED:CREDIT_CARD]" || all["block 1"] != `{"card":"[REDACTED:CREDIT_CARD]"}` {
		t.Errorf("%v\n%s", all, got)
	}
	if !strings.Contains(got, `"signature":"c2ln"`) || strings.Count(got, "event: ") != strings.Count(got, "data: ") {
		t.Errorf("%s", got)
	}
}

// Whatever way a stream is cut into chunks, the caller gets the same text and
// never the card.
func TestReplyStream_AnySplit(t *testing.T) {
	text := "Card " + replyCard + " and mail jane.doe@example.com, thanks. " + strings.Repeat("More text. ", 20)
	want := "Card [REDACTED:CREDIT_CARD] and mail [REDACTED:EMAIL], thanks. " + strings.Repeat("More text. ", 20)
	for size := 1; size < 40; size++ {
		var chunks, events []string
		for i := 0; i < len(text); i += size {
			part, _ := json.Marshal(text[i:min(i+size, len(text))])
			chunks = append(chunks, fmt.Sprintf(`{"choices":[{"index":0,"delta":{"reasoning_content":%s}}]}`, part))
			events = append(events, fmt.Sprintf(`{"type":"response.output_text.delta","item_id":"m","delta":%s}`, part))
		}
		got, _ := replyThrough(t, "/chat/completions", "text/event-stream", sse(false, append(chunks, `{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`)...))
		if r := gather(t, got)["reasoning"]; r != want {
			t.Errorf("chat, chunks of %d: %q", size, r)
		}
		got, _ = replyThrough(t, "/responses", "text/event-stream", sse(true, append(events, `{"type":"response.completed","response":{}}`)...))
		if r := gather(t, got)["response.output_text.delta"]; r != want {
			t.Errorf("responses, chunks of %d: %q", size, r)
		}
	}
}

// Reads that can hand out prompts or replies don't reach the model server.
func TestReads_OnlyHarmlessOnesPass(t *testing.T) {
	var reached []string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached = append(reached, r.URL.Path)
		_, _ = io.WriteString(w, `{"prompt":"someone else's"}`)
	}))
	defer up.Close()
	p, _ := NewProxy(Config{Upstream: up.URL + "/v1"})
	srv := httptest.NewServer(p)
	defer srv.Close()
	for path, want := range map[string]int{
		"/v1/models": 200, "/v1/models/Qwen/Qwen3-4B": 200, "/v1/health": 200, "/version": 200,
		"/slots": 404, "/v1/slots": 404, "/v1/stream": 404, "/v1/responses/resp_1": 404, "/v1/chat/completions": 404, "/v1/chat/completions/chatcmpl-1": 404,
		"/props": 404, "/metrics": 404, "/v1/realtime": 404, "/tools": 404, "/models/sse": 404, "/": 404, "/v1/files/f1/content": 404,
	} {
		reached = nil
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != want || (want == 404) != (len(reached) == 0) {
			t.Errorf("GET %s: %d, reached the model: %v", path, resp.StatusCode, reached)
		}
	}
}
