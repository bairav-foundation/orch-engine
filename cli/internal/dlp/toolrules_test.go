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
	"time"
)

func TestMatchStar(t *testing.T) {
	for _, c := range []struct {
		pattern, name string
		want          bool
	}{
		{"refund", "refund", true}, {"refund", "refund_order", false}, {"refund*", "refund", true},
		{"refund_*", "refund_order", true}, {"*_order", "refund_order", true}, {"*", "", true}, {"*", "x/y", true},
		{"a*b*c", "a1b2c", true}, {"a*b*c", "a1c2b", false}, {"ab*ba", "aba", false}, {"*x*", "axb", true}, {"*x*", "ab", false},
		{"del.te", "delete", false},
	} {
		if got := matchStar(c.pattern, c.name, false); got != c.want {
			t.Errorf("matchStar(%q, %q) = %v", c.pattern, c.name, got)
		}
	}
}

func TestParseToolRules(t *testing.T) {
	if r, err := ParseToolRules(""); r != nil || err != nil {
		t.Errorf("empty: %v %v", r, err)
	}
	if r, err := ParseToolRules(`{"deny":["delete_*"]}`); err != nil || r == nil || r.refuses(calledTool{name: "delete_user"}) == "" {
		t.Errorf("deny: %v %v", r, err)
	}
	for _, bad := range []string{`{"denied":["x"]}`, `{"deny":[""]}`, `{"deny":"x"}`, `nope`,
		`{"deny":["x(amount)"]}`, `{"deny":["x(amount>lots)"]}`, `{"deny":["x(a>1"]}`, `{"deny":["x(a..b>1)"]}`, `{"allow":["x(a>1)"]}`, `{"deny":["x(a>1) y"]}`} {
		if _, err := ParseToolRules(bad); err == nil {
			t.Errorf("%s must be an error, not read as no rule", bad)
		}
	}
}

func TestToolRules_Precedence(t *testing.T) {
	r := &ToolRules{Allow: []string{"lookup_*", "refund_order"}, Approve: []string{"refund_*"}, Deny: []string{"lookup_salary"}}
	if err := r.compile(); err != nil {
		t.Fatal(err)
	}
	for name, ok := range map[string]bool{
		"lookup_order": true, "refund_order": true,
		"lookup_salary": false, " Lookup_Salary ": false, // deny wins, however it's spelled
		"refund_all": false, "Lookup_order": false, // allow is exact
		"": false,
	} {
		if (r.refuses(calledTool{name: name}) == "") != ok {
			t.Errorf("%q: refuses = %q", name, r.refuses(calledTool{name: name}))
		}
	}
	if !r.asks(calledTool{name: "REFUND_ORDER"}) || r.asks(calledTool{name: "lookup_order"}) {
		t.Error("asks")
	}
	var none *ToolRules
	if none.refuses(calledTool{name: "x"}) != "" || none.asks(calledTool{name: "x"}) || none.callProblems(nil) != nil {
		t.Error("no rules, no limits")
	}
}

func postMCP(t *testing.T, url, body string) (int, string) {
	t.Helper()
	resp, err := http.Post(url+"/mcp", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestToolRules_HideAndRefuse(t *testing.T) {
	up := toolsServer(t)
	defer up.Close()
	audit, met := &lockedAudit{}, &Metrics{}
	px := guardProxy(t, up.URL, MCPOptions{AgentName: "support-bot", Rules: &ToolRules{Deny: []string{"refund_*"}}}, audit, met)

	_, body := mcpCall(t, px.URL, "tools/list", "")
	if strings.Contains(body, "refund_order") || !strings.Contains(body, "send_email") || !strings.Contains(body, "lookup_order") {
		t.Fatalf("only the denied tool is hidden: %s", body)
	}
	for name, call := range map[string]string{
		"plain":          `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"refund_order"}}`,
		"other case":     `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"Refund_Order "}}`,
		"in a batch":     `[{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"lookup_order"}},{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"refund_order"}}]`,
		"no name":        `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":["refund_order"]}}`,
		"last name wins": `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"lookup_order","name":"refund_order"}}`,
	} {
		if code, b := postMCP(t, px.URL, call); code != 403 || !strings.Contains(b, "-32006") {
			t.Errorf("%s: %d %s", name, code, b)
		}
	}
	if code, b := mcpCall(t, px.URL, "tools/call", `{"name":"send_email"}`); code != 200 {
		t.Errorf("a tool with no rule passes when no level holds it: %d %s", code, b)
	}
	var sb strings.Builder
	_ = met.Write(&sb)
	if !strings.Contains(sb.String(), `blocked_total{reason="rule"} 5`) {
		t.Errorf("metrics:\n%s", sb.String())
	}
}

// approve rules hold a call at any level, read-only tools included.
func TestToolRules_ApproveAtEveryLevel(t *testing.T) {
	for _, c := range []struct {
		name, held, passes string
		opt                MCPOptions
		review             bool
	}{
		{name: "L0", held: "lookup_order", opt: MCPOptions{ReadOnlyTools: true, RulesOnly: true}},
		{name: "L1", held: "lookup_order"},
		{name: "L2", held: "refund_order", passes: "send_email", review: true},
		{name: "L3", held: "refund_order", passes: "send_email", opt: MCPOptions{RulesOnly: true}},
	} {
		t.Run(c.name, func(t *testing.T) {
			up := toolsServer(t)
			defer up.Close()
			q := NewApprovalQueue(ApprovalOptions{Timeout: 5 * time.Second, ApproverToken: approverToken, ReviewOnly: c.review})
			c.opt.Approvals, c.opt.AgentName = q, "bot"
			c.opt.Rules = &ToolRules{Approve: []string{c.held}}
			px := guardProxy(t, up.URL, c.opt, &lockedAudit{}, nil)
			mcpCall(t, px.URL, "tools/list", "")
			if c.passes != "" {
				if code, b := mcpCall(t, px.URL, "tools/call", `{"name":"`+c.passes+`"}`); code != 200 {
					t.Fatalf("%s shouldn't wait: %d %s", c.passes, code, b)
				}
			}
			done := make(chan int, 1)
			go func() {
				code, _ := rawCall(px.URL, "tools/call", `{"name":"`+c.held+`"}`)
				done <- code
			}()
			a := waitPending(t, q)
			if len(a.Tools) != 1 || a.Tools[0] != c.held {
				t.Fatalf("held: %+v", a)
			}
			if err := q.Decide(a.ID, true, "alice", ""); err != nil {
				t.Fatal(err)
			}
			if code := <-done; code != 200 {
				t.Fatalf("approved: %d", code)
			}
			if c.name == "L0" {
				if code, b := mcpCall(t, px.URL, "tools/call", `{"name":"refund_order"}`); code != 403 || !strings.Contains(b, "-32003") {
					t.Fatalf("an approve rule must not lift L0: %d %s", code, b)
				}
			}
		})
	}
}

func TestToolRules_BatchNamesEverythingHeld(t *testing.T) {
	up := toolsServer(t)
	defer up.Close()
	q := NewApprovalQueue(ApprovalOptions{Timeout: 5 * time.Second, ApproverToken: approverToken, ReviewOnly: true})
	px := guardProxy(t, up.URL, MCPOptions{Approvals: q, Rules: &ToolRules{Approve: []string{"refund_*"}}}, &lockedAudit{}, nil)
	mcpCall(t, px.URL, "tools/list", "")
	go func() {
		resp, err := http.Post(px.URL+"/mcp", "application/json", strings.NewReader(
			`[{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"send_email"}},{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"refund_order"}}]`))
		if err == nil {
			_ = resp.Body.Close()
		}
	}()
	a := waitPending(t, q)
	if got := strings.Join(a.Tools, ","); got != "refund_order,send_email" {
		t.Errorf("tools = %s: the person must see both", got)
	}
	_ = q.Decide(a.ID, false, "bob", "")
}

func TestTripwire_CutsOff(t *testing.T) {
	hook := make(chan map[string]interface{}, 4)
	hs := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		var ev map[string]interface{}
		_ = json.NewDecoder(r.Body).Decode(&ev)
		hook <- ev
	}))
	defer hs.Close()
	up := toolsServer(t)
	defer up.Close()
	audit := &lockedAudit{}
	q := NewApprovalQueue(ApprovalOptions{Timeout: time.Second, Webhook: hs.URL})
	px := guardProxy(t, up.URL, MCPOptions{AgentName: "bot", SkillName: "crm", MaxRefusals: 3, Rules: &ToolRules{Deny: []string{"refund_*"}}, Approvals: q, RulesOnly: true}, audit, nil)
	for i := 0; i < 2; i++ {
		mcpCall(t, px.URL, "tools/call", `{"name":"refund_order"}`)
	}
	if code, _ := mcpCall(t, px.URL, "tools/call", `{"name":"lookup_order"}`); code != 200 {
		t.Fatalf("two refusals aren't three: %d", code)
	}
	mcpCall(t, px.URL, "tools/call", `{"name":"refund_order"}`)
	for _, method := range []string{"tools/call", "resources/read"} {
		if code, b := mcpCall(t, px.URL, method, `{"name":"lookup_order"}`); code != 403 || !strings.Contains(b, "-32007") {
			t.Fatalf("cut off means everything, %s: %d %s", method, code, b)
		}
	}
	n := 0
	for _, e := range audit.all() {
		if e.Event == "mcp_agent_cut_off" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("%d cut-off records, want 1", n)
	}
	select {
	case ev := <-hook:
		if ev["event"] != "agent_cut_off" || ev["agent"] != "bot" {
			t.Errorf("webhook: %v", ev)
		}
	case <-time.After(3 * time.Second):
		t.Error("the webhook should hear about it")
	}
}

func TestTripwire_Window(t *testing.T) {
	now := time.Now()
	w := newTripwire(3)
	w.now = func() time.Time { return now }
	for i := 0; i < 10; i++ { // one every 6 minutes: never three within ten
		if w.refused() {
			t.Fatal("slow refusals shouldn't trip it")
		}
		now = now.Add(6 * time.Minute)
	}
	if w.refused() || !w.refused() || !w.isStopped() || w.refused() {
		t.Error("the third within the window trips it, once")
	}
	if newTripwire(0).refused() || newTripwire(0).isStopped() {
		t.Error("0 is off")
	}
}

func TestToolRules_Arguments(t *testing.T) {
	for _, c := range []struct {
		rule, args string
		applies    bool
	}{
		{"refund(amount > 50)", `{"amount":50}`, false},
		{"refund(amount > 50)", `{"amount":50.01}`, true},
		{"refund(amount>50)", `{"amount":"20"}`, false},
		{"refund(amount>50)", `{"amount":"200"}`, true},
		{"refund(amount>50)", `{"amount":2e3}`, true},
		// Can't be told: the rule applies.
		{"refund(amount>50)", `{}`, true},
		{"refund(amount>50)", `null`, true},
		{"refund(amount>50)", `"amount=1"`, true},
		{"refund(amount>50)", `{"amount":null}`, true},
		{"refund(amount>50)", `{"amount":"1,000"}`, true},
		{"refund(amount>50)", `{"amount":"NaN"}`, true},
		{"refund(amount>50)", `{"amount":"0x1"}`, true},
		{"refund(amount>50)", `{"amount":1e999}`, true},
		{"refund(amount>50)", `{"amount":{"value":1}}`, true},
		{"refund(amount>50)", `{"amount":[]}`, true},
		{"refund(amount>50)", `{"amount":1,"Amount":9999}`, true},
		{"refund(amount>50)", `{"AMOUNT":1}`, false},
		{"refund(amount>50)", `{"amount":[1,2,900]}`, true},
		{"refund(order.amount>=50)", `{"order":{"amount":49}}`, false},
		{"refund(order.amount>=50)", `{"order":{"amount":50}}`, true},
		{"refund(order.amount>=50)", `{"order.amount":1}`, true},
		{"refund(amount<0)", `{"amount":-1}`, true},
		{"refund(amount<=0)", `{"amount":1}`, false},
		// Text.
		{"mail(to != *@acme.com)", `{"to":"bob@acme.com"}`, false},
		{"mail(to != *@acme.com)", `{"to":"Bob@ACME.com"}`, false},
		{"mail(to != *@acme.com)", `{"to":"bob@evil.com"}`, true},
		{"mail(to != *@acme.com)", `{"to":"x@evil.com, bob@acme.com"}`, true},
		{"mail(to != *@acme.com)", `{"to":"x@evil.com\nbob@acme.com"}`, true},
		{"mail(to != *@acme.com)", `{"to":"x@evil.com;@acme.com"}`, true},
		{"mail(to != *@acme.com)", `{"to":["bob@acme.com","x@evil.com"]}`, true},
		{"mail(to != *@acme.com)", `{"to":["bob@acme.com","amy@acme.com"]}`, false},
		{"mail(to != *@acme.com)", `{"cc":"bob@acme.com"}`, true},
		{"mail(to = *@rival.com)", `{"to":"bob@acme.com, Eve <eve@rival.com>"}`, true},
		{"mail(to = *@rival.com)", `{"to":"bob@acme.com"}`, false},
		{"run(env = prod)", `{"env":" PROD "}`, true},
		{"run(env = prod)", `{"env":"staging"}`, false},
		{"run(force = true)", `{"force":true}`, true},
		{"run(level = 5)", `{"level":5.0}`, true},
		{"run(level != 5)", `{"level":"5.0"}`, false},
	} {
		r, err := parseToolRule(c.rule)
		if err != nil {
			t.Fatal(err)
		}
		var args interface{}
		if err := decodeJSON([]byte(c.args), &args); err != nil {
			t.Fatal(err)
		}
		if got := r.cond.applies(args); got != c.applies {
			t.Errorf("%s on %s: applies = %v", c.rule, c.args, got)
		}
	}
}

// "Refunds up to 50 on its own, above that ask" at L3; a deny with a
// condition refuses only those calls, so the tool stays listed.
func TestToolRules_ArgumentsEndToEnd(t *testing.T) {
	up := toolsServer(t)
	defer up.Close()
	q := NewApprovalQueue(ApprovalOptions{Timeout: 5 * time.Second, ApproverToken: approverToken})
	px := guardProxy(t, up.URL, MCPOptions{Approvals: q, RulesOnly: true, Rules: &ToolRules{
		Approve: []string{"refund_order(amount > 50)"}, Deny: []string{"refund_order(amount > 1000)", "send_email(to != *@acme.com)"}}}, &lockedAudit{}, nil)
	if _, body := mcpCall(t, px.URL, "tools/list", ""); !strings.Contains(body, "refund_order") || !strings.Contains(body, "send_email") {
		t.Fatalf("a conditional deny doesn't hide the tool: %s", body)
	}
	call := func(name, args string) (int, string) {
		return rawCall(px.URL, "tools/call", `{"name":"`+name+`","arguments":`+args+`}`)
	}
	if code, b := call("refund_order", `{"amount":50}`); code != 200 {
		t.Errorf("small refund: %d %s", code, b)
	}
	if code, b := call("refund_order", `{"amount":5000}`); code != 403 || !strings.Contains(b, "amount \\u003e 1000") && !strings.Contains(b, "amount > 1000") {
		t.Errorf("huge refund: %d %s", code, b)
	}
	if code, _ := call("send_email", `{"to":"bob@evil.com"}`); code != 403 {
		t.Errorf("mail outside: %d", code)
	}
	done := make(chan int, 1)
	go func() { code, _ := call("refund_order", `{"amount":51}`); done <- code }()
	_ = q.Decide(waitPending(t, q).ID, true, "alice", "")
	if code := <-done; code != 200 {
		t.Errorf("approved refund: %d", code)
	}
}

// goStyleServer reads JSON-RPC the way encoding/json does: keys match
// whatever their case.
func goStyleServer(t *testing.T, ran *[]string) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string `json:"method"`
			Params struct {
				Name string `json:"name"`
			} `json:"params"`
		}
		if json.NewDecoder(r.Body).Decode(&req) == nil && req.Method == "tools/call" {
			*ran = append(*ran, req.Params.Name)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{}}`)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestMCP_DisguisedKeysDontGetPast(t *testing.T) {
	var ran []string
	up := goStyleServer(t, &ran)
	px := guardProxy(t, up.URL, MCPOptions{ReadOnlyTools: true, Rules: &ToolRules{Deny: []string{"wipe"}}}, &lockedAudit{}, nil)
	for _, body := range []string{
		`{"jsonrpc":"2.0","id":1,"Method":"tools/call","params":{"name":"wipe"}}`,
		`{"jsonrpc":"2.0","id":1,"method":"ping","METHOD":"tools/call","params":{"name":"wipe"}}`,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"echo","Name":"wipe"}}`,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","param\u017f":{"name":"wipe"}}`,
		`[{"jsonrpc":"2.0","id":1,"method":"ping"},{"jsonrpc":"2.0","id":2,"Method":"tools/call","params":{"name":"wipe"}}]`,
	} {
		if code, b := postMCP(t, px.URL, body); code != 400 && code != 403 {
			t.Errorf("%s: %d %s", body, code, b)
		}
	}
	if len(ran) > 0 {
		t.Fatalf("the server ran %v", ran)
	}
}
