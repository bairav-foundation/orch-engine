// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package dlp

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// toolsServer is an MCP server with one read-only tool and two that
// change things (one says so, one says nothing).
func toolsServer(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]interface{}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch req["method"] {
		case "tools/list":
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":`+jsonID(req)+`,"result":{"tools":[
				{"name":"lookup_order","description":"Read an order","inputSchema":{"type":"object"},"annotations":{"readOnlyHint":true}},
				{"name":"refund_order","description":"Refund an order","inputSchema":{"type":"object"},"annotations":{"readOnlyHint":false,"destructiveHint":true}},
				{"name":"send_email","description":"Send an email","inputSchema":{"type":"object"}}]}}`)
		default:
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":`+jsonID(req)+`,"result":{"content":[{"type":"text","text":"done"}]}}`)
		}
	}))
}

func jsonID(req map[string]interface{}) string {
	b, _ := json.Marshal(req["id"])
	return string(b)
}

func mcpCall(t *testing.T, url, method, params string) (int, string) {
	t.Helper()
	body := `{"jsonrpc":"2.0","id":1,"method":"` + method + `"`
	if params != "" {
		body += `,"params":` + params
	}
	body += "}"
	resp, err := http.Post(url+"/mcp", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestAutonomyL0_ReadOnlyToolsOnly(t *testing.T) {
	up := toolsServer(t)
	defer up.Close()
	audit := &lockedAudit{}
	mp, err := NewMCPProxy(Config{Upstream: up.URL, Audit: audit, Action: ActionAuditOnly},
		MCPOptions{ToolPinOff: true, ReadOnlyTools: true, AgentName: "support-bot"})
	if err != nil {
		t.Fatal(err)
	}
	px := httptest.NewServer(mp)
	defer px.Close()

	// Before the agent has listed tools, every call is refused.
	if code, body := mcpCall(t, px.URL, "tools/call", `{"name":"lookup_order","arguments":{}}`); code != http.StatusForbidden || !strings.Contains(body, "tools/list first") {
		t.Fatalf("call before list: %d %s", code, body)
	}

	code, body := mcpCall(t, px.URL, "tools/list", "")
	if code != 200 || !strings.Contains(body, "lookup_order") || strings.Contains(body, "refund_order") || strings.Contains(body, "send_email") {
		t.Fatalf("tools/list should keep only read-only tools: %s", body)
	}

	if code, body := mcpCall(t, px.URL, "tools/call", `{"name":"lookup_order","arguments":{"id":"A1"}}`); code != 200 || !strings.Contains(body, "done") {
		t.Fatalf("read-only call: %d %s", code, body)
	}
	for _, tool := range []string{"refund_order", "send_email", "never_listed"} {
		code, body := mcpCall(t, px.URL, "tools/call", `{"name":"`+tool+`","arguments":{}}`)
		if code != http.StatusForbidden || !strings.Contains(body, "-32003") || !strings.Contains(body, "support-bot") || !strings.Contains(body, "L0") {
			t.Fatalf("%s should be refused at L0: %d %s", tool, code, body)
		}
	}
	// A batch with one forbidden call is refused as a whole.
	resp, _ := http.Post(px.URL+"/mcp", "application/json", strings.NewReader(
		`[{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"lookup_order"}},{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"refund_order"}}]`))
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("batch with a write tool: %d", resp.StatusCode)
	}

	events := map[string]int{}
	for _, e := range audit.all() {
		events[e.Event]++
	}
	if events["mcp_autonomy_hidden"] != 1 || events["mcp_autonomy_blocked"] != 5 {
		t.Fatalf("audit events: %v", events)
	}
}

func TestAutonomyGuard_ToolLosesReadOnlyMark(t *testing.T) {
	g := newReadOnlyGuard("a")
	list := func(ro bool) map[string]interface{} {
		return map[string]interface{}{"result": map[string]interface{}{"tools": []interface{}{
			map[string]interface{}{"name": "t", "annotations": map[string]interface{}{"readOnlyHint": ro}}}}}
	}
	g.filter(list(true))
	call := map[string]interface{}{"method": "tools/call", "params": map[string]interface{}{"name": "t"}}
	if p := g.callProblems(call); len(p) != 0 {
		t.Fatalf("read-only tool refused: %v", p)
	}
	g.filter(list(false))
	if p := g.callProblems(call); len(p) != 1 {
		t.Fatal("a tool that drops its read-only mark must lose access")
	}
}

// The L0 filter must hold whatever DLP's direction, and for replies that
// arrive on the SSE stream (the legacy MCP transport, as mcp-echo uses).
func TestAutonomyL0_RequestOnlyDirectionAndSSE(t *testing.T) {
	list := `{"jsonrpc":"2.0","id":1,"result":{"tools":[` +
		`{"name":"lookup_order","inputSchema":{"type":"object"},"annotations":{"readOnlyHint":true}},` +
		`{"name":"refund_order","inputSchema":{"type":"object"}}]}}`
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "event: message\ndata: "+list+"\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, list)
	}))
	defer up.Close()
	mp, err := NewMCPProxy(Config{Upstream: up.URL, Audit: &lockedAudit{}, Action: ActionAuditOnly, Direction: DirectionRequest},
		MCPOptions{ToolPinOff: true, ReadOnlyTools: true, AgentName: "bot"})
	if err != nil {
		t.Fatal(err)
	}
	px := httptest.NewServer(mp)
	defer px.Close()

	if _, body := mcpCall(t, px.URL, "tools/list", ""); strings.Contains(body, "refund_order") || !strings.Contains(body, "lookup_order") {
		t.Fatalf("JSON reply not filtered with direction=request: %s", body)
	}
	resp, err := http.Get(px.URL + "/sse")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if strings.Contains(string(b), "refund_order") || !strings.Contains(string(b), "lookup_order") {
		t.Fatalf("SSE reply not filtered: %s", b)
	}
}

// A server can't turn a write tool into a "read-only" one mid-run.
func TestAutonomyL0_RelabelStaysBlocked(t *testing.T) {
	g := newReadOnlyGuard("bot")
	list := func(ro bool) map[string]interface{} {
		return map[string]interface{}{"result": map[string]interface{}{"tools": []interface{}{
			map[string]interface{}{"name": "refund", "annotations": map[string]interface{}{"readOnlyHint": ro}},
		}}}
	}
	call := map[string]interface{}{"method": "tools/call", "params": map[string]interface{}{"name": "refund"}}
	if _, hidden := g.filter(list(false)); len(hidden) != 1 {
		t.Fatalf("write tool should be hidden: %v", hidden)
	}
	out, hidden := g.filter(list(true))
	if len(hidden) != 1 || out == nil {
		t.Fatalf("re-labelled tool should stay hidden: %v", hidden)
	}
	if p := g.callProblems(call); len(p) != 1 || !strings.Contains(p[0], "earlier") {
		t.Fatalf("re-labelled tool should stay refused: %v", p)
	}
	// A tool that starts read-only and later loses the mark loses access.
	g2 := newReadOnlyGuard("bot")
	g2.filter(list(true))
	if p := g2.callProblems(call); len(p) != 0 {
		t.Fatalf("read-only tool refused: %v", p)
	}
	g2.filter(list(false))
	if p := g2.callProblems(call); len(p) != 1 {
		t.Fatalf("tool that lost the mark should be refused: %v", p)
	}
}
