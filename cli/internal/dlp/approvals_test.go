// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package dlp

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const approverToken = "approver-secret-123"

// l1Proxy is an L1 tool guard in front of toolsServer, with an approval
// queue, a metrics registry and an in-memory audit log.
func l1Proxy(t *testing.T, timeout time.Duration, webhook string) (*httptest.Server, *ApprovalQueue, *lockedAudit, *Metrics, func()) {
	t.Helper()
	up := toolsServer(t)
	q := NewApprovalQueue(ApprovalOptions{Timeout: timeout, ApproverToken: approverToken, Webhook: webhook})
	audit := &lockedAudit{}
	met := &Metrics{}
	mp, err := NewMCPProxy(Config{Upstream: up.URL, Audit: audit, Action: ActionRedact, Metrics: met},
		MCPOptions{ToolPinOff: true, Approvals: q, AgentName: "support-bot", SkillName: "crm"})
	if err != nil {
		t.Fatal(err)
	}
	px := httptest.NewServer(mp)
	return px, q, audit, met, func() { px.Close(); up.Close() }
}

func approvalsAPI(t *testing.T, url, method, path, token, body string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(method, url+ApprovalsPath+path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// rawCall is mcpCall for goroutines: no *testing.T, errors come back as code 0.
func rawCall(url, method, params string) (int, string) {
	body := `{"jsonrpc":"2.0","id":1,"method":"` + method + `","params":` + params + `}`
	resp, err := http.Post(url+"/mcp", "application/json", strings.NewReader(body))
	if err != nil {
		return 0, err.Error()
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// waitPending polls until one approval is pending and returns it.
func waitPending(t *testing.T, q *ApprovalQueue) Approval {
	t.Helper()
	for i := 0; i < 200; i++ {
		if p, _ := q.List(); len(p) > 0 {
			return p[0]
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("no pending approval appeared")
	return Approval{}
}

func TestAutonomyL1_ListsEverythingReadOnlyPasses(t *testing.T) {
	px, q, _, _, done := l1Proxy(t, time.Second, "")
	defer done()
	// L1 hides nothing: the agent may use write tools, with approval.
	if _, body := mcpCall(t, px.URL, "tools/list", ""); !strings.Contains(body, "refund_order") || !strings.Contains(body, "send_email") {
		t.Fatalf("L1 should list every tool: %s", body)
	}
	// A read-only tool needs no approval.
	if code, body := mcpCall(t, px.URL, "tools/call", `{"name":"lookup_order","arguments":{"id":"A1"}}`); code != 200 || !strings.Contains(body, "done") {
		t.Fatalf("read-only call: %d %s", code, body)
	}
	if p, _ := q.List(); len(p) != 0 {
		t.Fatalf("read-only call must not be held: %v", p)
	}
}

func TestAutonomyL1_ApprovedCallGoesThrough(t *testing.T) {
	px, q, audit, met, done := l1Proxy(t, 5*time.Second, "")
	defer done()
	mcpCall(t, px.URL, "tools/list", "")

	var code int
	var body string
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		// The card number in the arguments must reach the approver redacted.
		code, body = rawCall(px.URL, "tools/call", `{"name":"refund_order","arguments":{"order":"A1","card":"4111 1111 1111 1111"}}`)
	}()
	a := waitPending(t, q)
	if a.Agent != "support-bot" || a.Skill != "crm" || len(a.Tools) != 1 || a.Tools[0] != "refund_order" {
		t.Fatalf("pending approval: %+v", a)
	}
	if strings.Contains(string(a.Arguments), "4111") || !strings.Contains(string(a.Arguments), "REDACTED") {
		t.Fatalf("the approver must see DLP-redacted arguments: %s", a.Arguments)
	}
	if c, b := approvalsAPI(t, px.URL, "POST", "/"+a.ID, approverToken, `{"decision":"approve","by":"alice"}`); c != 200 {
		t.Fatalf("approve: %d %s", c, b)
	}
	wg.Wait()
	if code != 200 || !strings.Contains(body, "done") {
		t.Fatalf("approved call should reach the tool: %d %s", code, body)
	}
	var sawApproved bool
	for _, e := range audit.all() {
		if e.Event == "mcp_approval" && e.Approval != nil && e.Approval.Status == "approved" && e.Approval.By == "alice" {
			sawApproved = true
		}
	}
	if !sawApproved {
		t.Fatal("the approval must be audited with who approved it")
	}
	var sb strings.Builder
	_ = met.Write(&sb)
	if !strings.Contains(sb.String(), `bairav_dlp_approvals_total{status="approved"} 1`) || !strings.Contains(sb.String(), `bairav_dlp_approvals_total{status="requested"} 1`) {
		t.Fatalf("metrics:\n%s", sb.String())
	}
}

func TestAutonomyL1_DeniedAndExpired(t *testing.T) {
	px, q, _, _, done := l1Proxy(t, 150*time.Millisecond, "")
	defer done()
	mcpCall(t, px.URL, "tools/list", "")

	// Denied, with a reason the agent is told.
	var code int
	var body string
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		code, body = rawCall(px.URL, "tools/call", `{"name":"send_email","arguments":{"to":"x"}}`)
	}()
	a := waitPending(t, q)
	approvalsAPI(t, px.URL, "POST", "/"+a.ID, approverToken, `{"decision":"deny","by":"bob","reason":"not to customers"}`)
	wg.Wait()
	if code != 403 || !strings.Contains(body, "-32004") || !strings.Contains(body, "bob denied send_email") || !strings.Contains(body, "not to customers") {
		t.Fatalf("denied: %d %s", code, body)
	}

	// Nobody answers: it expires, and expired means no.
	code, body = mcpCall(t, px.URL, "tools/call", `{"name":"send_email","arguments":{"to":"y"}}`)
	if code != 403 || !strings.Contains(body, "nobody approved") {
		t.Fatalf("expired: %d %s", code, body)
	}
	_, recent := q.List()
	if len(recent) != 2 || recent[0].Status != "expired" || recent[1].Status != "denied" {
		t.Fatalf("recent decisions, newest first: %+v", recent)
	}
}

// The agent shares localhost with the proxy: it must not be able to approve itself.
func TestAutonomyL1_AgentCantApproveItself(t *testing.T) {
	px, q, _, _, done := l1Proxy(t, 2*time.Second, "")
	defer done()
	mcpCall(t, px.URL, "tools/list", "")
	go rawCall(px.URL, "tools/call", `{"name":"refund_order","arguments":{}}`)
	a := waitPending(t, q)
	for _, tok := range []string{"", "wrong", approverToken[:5]} {
		if c, _ := approvalsAPI(t, px.URL, "POST", "/"+a.ID, tok, `{"decision":"approve","by":"agent"}`); c != 401 {
			t.Fatalf("token %q should be refused, got %d", tok, c)
		}
		if c, _ := approvalsAPI(t, px.URL, "GET", "", tok, ""); c != 401 {
			t.Fatalf("listing with token %q should be refused, got %d", tok, c)
		}
	}
	if p, _ := q.List(); len(p) != 1 {
		t.Fatal("the call must still be pending")
	}
	// The header the CLI uses through the API server's pod proxy works too.
	req, _ := http.NewRequest("GET", px.URL+ApprovalsPath, nil)
	req.Header.Set(ApproverTokenHeader, approverToken)
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != 200 {
		t.Fatalf("token header: %v %v", err, resp)
	} else {
		_ = resp.Body.Close()
	}
	// Deciding twice: the second is refused.
	approvalsAPI(t, px.URL, "POST", "/"+a.ID, approverToken, `{"decision":"deny","by":"carol"}`)
	if c, _ := approvalsAPI(t, px.URL, "POST", "/"+a.ID, approverToken, `{"decision":"approve","by":"carol"}`); c != 409 {
		t.Fatalf("a decided approval can't be decided again, got %d", c)
	}
	// "by" is required. (Different arguments: the denied call isn't asked again.)
	go rawCall(px.URL, "tools/call", `{"name":"refund_order","arguments":{"n":2}}`)
	a2 := waitPending(t, q)
	if c, _ := approvalsAPI(t, px.URL, "POST", "/"+a2.ID, approverToken, `{"decision":"approve"}`); c != 409 {
		t.Fatalf("an approval without a name should be refused, got %d", c)
	}
}

func TestAutonomyL1_NoTokenMeansNobodyApproves(t *testing.T) {
	q := NewApprovalQueue(ApprovalOptions{Timeout: 50 * time.Millisecond})
	rec := httptest.NewRecorder()
	q.ServeHTTP(rec, httptest.NewRequest("GET", "/approvals", nil))
	if rec.Code != 403 || !strings.Contains(rec.Body.String(), "approvals_disabled") {
		t.Fatalf("without a token the API is off: %d %s", rec.Code, rec.Body.String())
	}
}

// Before the agent has listed tools, nothing is known to be read-only, so
// every call waits for a person (fail closed).
func TestAutonomyL1_UnknownToolsWait(t *testing.T) {
	px, q, _, _, done := l1Proxy(t, 80*time.Millisecond, "")
	defer done()
	if code, _ := mcpCall(t, px.URL, "tools/call", `{"name":"lookup_order","arguments":{}}`); code != 403 {
		t.Fatalf("a call before tools/list must wait and, unanswered, be refused: %d", code)
	}
	if _, recent := q.List(); len(recent) != 1 || recent[0].Status != "expired" {
		t.Fatalf("recent: %+v", recent)
	}
}

func TestAutonomyL1_Webhook(t *testing.T) {
	got := make(chan map[string]interface{}, 1)
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var ev map[string]interface{}
		_ = json.NewDecoder(r.Body).Decode(&ev)
		got <- ev
	}))
	defer hook.Close()
	px, q, _, _, done := l1Proxy(t, 2*time.Second, hook.URL)
	defer done()
	mcpCall(t, px.URL, "tools/list", "")
	go rawCall(px.URL, "tools/call", `{"name":"refund_order","arguments":{"order":"A9"}}`)
	a := waitPending(t, q)
	select {
	case ev := <-got:
		if ev["event"] != "approval_requested" || !strings.Contains(ev["approve"].(string), "approve "+a.ID) {
			t.Fatalf("webhook event: %v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("webhook not called")
	}
	_ = q.Decide(a.ID, false, "test", "")
}

// guardProxy is a tool guard the way the operator runs one: DLP is
// audit-only there, so nothing is redacted on the way to the tool.
func guardProxy(t *testing.T, upURL string, opt MCPOptions, audit *lockedAudit, met *Metrics) *httptest.Server {
	t.Helper()
	opt.ToolPinOff = true
	mp, err := NewMCPProxy(Config{Upstream: upURL, Audit: audit, Metrics: met, Action: ActionAuditOnly}, opt)
	if err != nil {
		t.Fatal(err)
	}
	px := httptest.NewServer(mp)
	t.Cleanup(px.Close)
	return px
}

func TestApproval_PersonSeesMaskedToolGetsReal(t *testing.T) {
	var got string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = string(b)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{}}`)
	}))
	defer up.Close()
	q := NewApprovalQueue(ApprovalOptions{Timeout: 5 * time.Second, ApproverToken: approverToken})
	px := guardProxy(t, up.URL, MCPOptions{Approvals: q, AgentName: "bot"}, &lockedAudit{}, nil)
	done := make(chan int, 1)
	go func() {
		c, _ := rawCall(px.URL, "tools/call", `{"name":"send_email","arguments":{"to":"bob.smith@example.com","body":"card 4111 1111 1111 1111 <b>"}}`)
		done <- c
	}()
	a := waitPending(t, q)
	shown := string(a.Arguments)
	if strings.Contains(shown, "4111") || !strings.Contains(shown, "REDACTED:CREDIT_CARD") {
		t.Fatalf("the approver must not see the card number: %s", shown)
	}
	if strings.Contains(shown, "bob.smith") || !strings.Contains(shown, "b***@example.com") {
		t.Fatalf("the approver should see where it's going, not the whole address: %s", shown)
	}
	_ = q.Decide(a.ID, true, "alice", "")
	if c := <-done; c != 200 {
		t.Fatalf("approved call: %d", c)
	}
	if !strings.Contains(got, "4111 1111 1111 1111 <b>") || !strings.Contains(got, "bob.smith@example.com") {
		t.Fatalf("masking is for the person; the tool gets the real call: %s", got)
	}
}

func TestApproval_DeniedCallIsntAskedAgain(t *testing.T) {
	px, q, _, met, done := l1Proxy(t, 5*time.Second, "")
	defer done()
	mcpCall(t, px.URL, "tools/list", "")
	res := make(chan string, 1)
	go func() {
		_, b := rawCall(px.URL, "tools/call", `{"name":"refund_order","arguments":{"order":"A1"}}`)
		res <- b
	}()
	_ = q.Decide(waitPending(t, q).ID, false, "bob", "too much")
	<-res
	start := time.Now()
	code, body := mcpCall(t, px.URL, "tools/call", `{"arguments":{"order":"A1"},"name":"refund_order"}`)
	if code != 403 || !strings.Contains(body, "nobody was asked again") || !strings.Contains(body, "too much") || time.Since(start) > time.Second {
		t.Fatalf("the same call again: %d %s", code, body)
	}
	// A different call is a new question.
	go rawCall(px.URL, "tools/call", `{"name":"refund_order","arguments":{"order":"A2"}}`)
	_ = q.Decide(waitPending(t, q).ID, false, "bob", "")
	// The memory fades.
	q.mu.Lock()
	q.now = func() time.Time { return time.Now().Add(denyMemory + time.Minute) }
	q.mu.Unlock()
	go rawCall(px.URL, "tools/call", `{"name":"refund_order","arguments":{"order":"A1"}}`)
	_ = q.Decide(waitPending(t, q).ID, false, "bob", "")
	var sb strings.Builder
	_ = met.Write(&sb)
	if !strings.Contains(sb.String(), `bairav_dlp_approvals_total{status="repeat"} 1`) {
		t.Fatalf("metrics:\n%s", sb.String())
	}
}

// An agent can't bury a person in requests, or fill the guard's memory.
func TestApproval_QueueIsBounded(t *testing.T) {
	up := toolsServer(t)
	defer up.Close()
	q := NewApprovalQueue(ApprovalOptions{Timeout: 5 * time.Second, ApproverToken: approverToken, MaxPending: 2})
	px := guardProxy(t, up.URL, MCPOptions{Approvals: q, AgentName: "bot"}, &lockedAudit{}, nil)
	for i := 0; i < 2; i++ {
		go rawCall(px.URL, "tools/call", `{"name":"refund_order","arguments":{"n":`+string(rune('0'+i))+`}}`)
	}
	for i := 0; i < 200; i++ {
		if p, _ := q.List(); len(p) == 2 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if code, body := mcpCall(t, px.URL, "tools/call", `{"name":"refund_order","arguments":{"n":9}}`); code != 403 || !strings.Contains(body, "too many calls") {
		t.Fatalf("third call: %d %s", code, body)
	}
	p, _ := q.List()
	for _, a := range p {
		_ = q.Decide(a.ID, false, "t", "")
	}
}

// What DLP found in a refused call still belongs in the audit log.
func TestApproval_RefusedCallKeepsDLPRecord(t *testing.T) {
	px, _, audit, _, done := l1Proxy(t, 60*time.Millisecond, "")
	defer done()
	mcpCall(t, px.URL, "tools/call", `{"name":"send_email","arguments":{"card":"4111 1111 1111 1111"}}`)
	for _, e := range audit.all() {
		if e.Event == "" && e.HitCount == 1 && e.Action == ActionBlock {
			return
		}
	}
	t.Fatalf("no DLP record for the refused call: %+v", audit.all())
}

// Two readings of one message: Go keeps the last duplicate key, some
// servers the first. The server must get what was checked.
func TestMCP_ForwardsWhatItChecked(t *testing.T) {
	var got string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = string(b)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{}}`)
	}))
	defer up.Close()
	px := guardProxy(t, up.URL, MCPOptions{ReadOnlyTools: true}, &lockedAudit{}, nil)
	for name, body := range map[string]string{
		"duplicate method": `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"wipe"},"method":"ping"}`,
		"a second message": `{"jsonrpc":"2.0","id":1,"method":"ping"}{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"wipe"}}`,
	} {
		got = ""
		resp, err := http.Post(px.URL+"/mcp", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if strings.Contains(got, "tools/call") {
			t.Errorf("%s reached the server: %s", name, got)
		}
	}
}

func TestAutonomyL2_RunsAndIsReviewed(t *testing.T) {
	up := toolsServer(t)
	defer up.Close()
	q := NewApprovalQueue(ApprovalOptions{ApproverToken: approverToken, ReviewOnly: true})
	audit := &lockedAudit{}
	px := guardProxy(t, up.URL, MCPOptions{Approvals: q, AgentName: "bot", SkillName: "crm"}, audit, nil)
	mcpCall(t, px.URL, "tools/list", "")
	if code, body := mcpCall(t, px.URL, "tools/call", `{"name":"lookup_order","arguments":{}}`); code != 200 {
		t.Fatalf("read: %d %s", code, body)
	}
	if code, body := mcpCall(t, px.URL, "tools/call", `{"name":"refund_order","arguments":{"order":"A1"}}`); code != 200 || !strings.Contains(body, "done") {
		t.Fatalf("at L2 a write goes straight through: %d %s", code, body)
	}
	pending, recent := q.List()
	if len(pending) != 0 || len(recent) != 1 || recent[0].Status != ApprovalRecorded || recent[0].Tools[0] != "refund_order" {
		t.Fatalf("the write should be recorded for review: %+v %+v", pending, recent)
	}
	if c, b := approvalsAPI(t, px.URL, "POST", "/"+recent[0].ID, approverToken, `{"decision":"review","by":"alice","reason":"fine"}`); c != 200 || !strings.Contains(b, "reviewed") {
		t.Fatalf("review: %d %s", c, b)
	}
	if c, _ := approvalsAPI(t, px.URL, "POST", "/"+recent[0].ID, approverToken, `{"decision":"review","by":"alice"}`); c != 409 {
		t.Fatalf("already reviewed: %d", c)
	}
	n := 0
	for _, e := range audit.all() {
		if e.Event == "mcp_approval" {
			n++
		}
	}
	if n != 2 {
		t.Fatalf("recorded and reviewed should both be audited, got %d", n)
	}
}

// The whole point of the Skill token: an agent that ignores its guard and
// calls the Skill directly gets nowhere, and can't borrow the guard's name.
func TestSkillToken_NoWayAroundTheGuard(t *testing.T) {
	up := toolsServer(t)
	defer up.Close()
	skillAudit, met := &lockedAudit{}, &Metrics{}
	skill := guardProxy(t, up.URL, MCPOptions{RequireSkillToken: "skill-secret"}, skillAudit, met)
	guard := guardProxy(t, skill.URL, MCPOptions{ReadOnlyTools: true, AgentName: "bot", AgentID: "team-a/bot", SendSkillToken: "skill-secret"}, &lockedAudit{}, nil)

	direct := func(hdr map[string]string) int {
		req, _ := http.NewRequest("POST", skill.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"refund_order"}}`))
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	for _, h := range []map[string]string{nil, {SkillTokenHeader: "wrong"}, {AgentHeader: "team-a/bot"}, {"Authorization": "Bearer skill-secret"}} {
		if c := direct(h); c != 401 {
			t.Fatalf("direct call with %v: %d, want 401", h, c)
		}
	}
	// Even a GET (the SSE stream) needs the token; the health check doesn't.
	if resp, err := http.Get(skill.URL + "/sse"); err != nil || resp.StatusCode != 401 {
		t.Fatalf("GET /sse: %v %v", resp, err)
	}

	if _, body := mcpCall(t, guard.URL, "tools/list", ""); !strings.Contains(body, "lookup_order") || strings.Contains(body, "refund_order") {
		t.Fatalf("through the guard: %s", body)
	}
	if code, _ := mcpCall(t, guard.URL, "tools/call", `{"name":"lookup_order","arguments":{}}`); code != 200 {
		t.Fatalf("read through the guard: %d", code)
	}
	if code, _ := mcpCall(t, guard.URL, "tools/call", `{"name":"refund_order","arguments":{}}`); code != 403 {
		t.Fatalf("write through the guard: %d", code)
	}
	// The Skill's audit log says which agent called, even if it lied.
	req, _ := http.NewRequest("POST", guard.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"lookup_order"}}`))
	req.Header.Set(AgentHeader, "team-b/ceo-bot")
	if resp, err := http.DefaultClient.Do(req); err == nil {
		_ = resp.Body.Close()
	}
	refused, named := 0, 0
	for _, e := range skillAudit.all() {
		if e.Event == "mcp_caller_refused" {
			refused++
		} else if e.Agent == "team-a/bot" {
			named++
		} else if e.Agent != "" {
			t.Fatalf("wrong agent in the audit log: %q", e.Agent)
		}
	}
	if refused != 5 || named < 3 {
		t.Fatalf("refused %d (want 5), named %d", refused, named)
	}
	var sb strings.Builder
	_ = met.Write(&sb)
	if !strings.Contains(sb.String(), `bairav_dlp_tool_calls_blocked_total{reason="caller"} 5`) {
		t.Fatalf("metrics:\n%s", sb.String())
	}
}

// Neither the token nor the agent's name leaves for the MCP server.
func TestSkillToken_StaysInside(t *testing.T) {
	var hdr http.Header
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hdr = r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{}`)
	}))
	defer up.Close()
	skill := guardProxy(t, up.URL, MCPOptions{RequireSkillToken: "s"}, &lockedAudit{}, nil)
	guard := guardProxy(t, skill.URL, MCPOptions{SendSkillToken: "s", AgentID: "a/b"}, &lockedAudit{}, nil)
	mcpCall(t, guard.URL, "ping", "")
	if hdr == nil || hdr.Get(SkillTokenHeader) != "" || hdr.Get(AgentHeader) != "" {
		t.Fatalf("headers at the MCP server: %v", hdr)
	}
}
