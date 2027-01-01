// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package dlp

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func limitRules(t *testing.T, r ToolRules) (*ToolRules, *time.Time) {
	t.Helper()
	if err := r.compile(); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	r.spent.now = func() time.Time { return now }
	return &r, &now
}

func callMsg(t *testing.T, calls ...string) interface{} {
	t.Helper()
	var out []interface{}
	for _, c := range calls {
		name, args, _ := strings.Cut(c, " ")
		if args == "" {
			args = "{}"
		}
		var v interface{}
		if err := decodeJSON([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, name, args)), &v); err != nil {
			t.Fatal(err)
		}
		out = append(out, v)
	}
	if len(out) == 1 {
		return out[0]
	}
	return out
}

func TestParseLimits(t *testing.T) {
	for _, good := range []string{"refund(sum amount > 500/day)", "refund( sum  order.amount >= 0.5 / hour )", "send_*(count > 100/hour)", "x(count>=1/min)", "x(count > 3/minute)"} {
		r := ToolRules{Deny: []string{good}}
		if err := r.compile(); err != nil || r.deny[0].over == nil || r.deny[0].cond != nil {
			t.Errorf("%s: %v %+v", good, err, r.deny)
		}
		if r.hides("refund") {
			t.Errorf("%s: a limited tool isn't hidden", good)
		}
	}
	for bad, hint := range map[string]string{
		"x(sum amount > 500)":     "500/day",
		"x(amount > 500/day)":     "sum amount",
		"x(count < 5/day)":        "> or >=",
		"x(count > many/day)":     "isn't a limit",
		"x(count > -1/day)":       "isn't a limit",
		"x(sum a..b > 5/day)":     "argument name",
		"x(count > 1,000/day)":    "isn't a limit",
		"x(sum amount > 5/month)": "a sum needs a time",
	} {
		if err := (&ToolRules{Approve: []string{bad}}).compile(); err == nil || !strings.Contains(err.Error(), hint) {
			t.Errorf("%s: %v, want a hint with %q", bad, err, hint)
		}
	}
	if err := (&ToolRules{Allow: []string{"x(count > 5/day)"}}).compile(); err == nil {
		t.Error("allow takes names only")
	}
	// Arguments that happen to be called count or sum still work.
	r := ToolRules{Deny: []string{"x(count > 5)", "y(sum > 5)", "z(summary = a/day)"}}
	if err := r.compile(); err != nil || r.deny[0].cond == nil || r.deny[1].cond == nil || r.deny[2].cond == nil {
		t.Errorf("%v %+v", err, r.deny)
	}
}

// The hole this closes: ten refunds of 49 pass "amount > 50".
func TestLimits_SmallRefundsAddUp(t *testing.T) {
	r, now := limitRules(t, ToolRules{Approve: []string{"refund_order(sum amount > 200/day)"}})
	refund := func(args string) bool { // true = a person has to look
		denied, ask, _ := r.spend(callMsg(t, "refund_order "+args))
		if len(denied) > 0 {
			t.Fatalf("denied: %v", denied)
		}
		return len(ask) > 0
	}
	for i := 1; i <= 4; i++ {
		if refund(`{"amount":49}`) {
			t.Fatalf("refund %d (%d in total) is within the limit", i, i*49)
		}
	}
	if !refund(`{"amount":49}`) {
		t.Error("the fifth makes 245")
	}
	if !refund(`{"amount":1}`) {
		t.Error("past the limit, every one asks")
	}
	for _, odd := range []string{`{}`, `{"amount":null}`, `{"amount":"1,0"}`, `{"amount":-500}`, `{"amount":[1]}`, `{"amount":1,"Amount":2}`} {
		if !refund(odd) {
			t.Errorf("%s: can't be counted, so a person looks", odd)
		}
	}
	*now = now.Add(24*time.Hour - time.Second)
	if !refund(`{"amount":1}`) {
		t.Error("the window slides: a second short of a day isn't a day")
	}
	*now = now.Add(24 * time.Hour)
	if refund(`{"amount":"200"}`) {
		t.Error("a day later it starts over, and exactly the limit isn't over it")
	}
	if _, ask, _ := r.spend(callMsg(t, "Refund_Order "+`{"AMOUNT":1}`)); len(ask) == 0 {
		t.Error("another spelling is the same tool")
	}
	if _, ask, _ := r.spend(callMsg(t, "lookup_order")); len(ask) != 0 {
		t.Error("other tools aren't counted")
	}
}

func TestLimits_Count(t *testing.T) {
	r, now := limitRules(t, ToolRules{Deny: []string{"delete_*(count > 3/hour)"}, Approve: []string{"delete_*(count >= 3/hour)"}})
	step := func(tool string) string {
		denied, ask, undo := r.spend(callMsg(t, tool))
		switch {
		case len(denied) > 0:
			undo()
			return "denied"
		case len(ask) > 0:
			return "asks"
		}
		return "goes"
	}
	// All tools a pattern matches count together. The third asks, the fourth is refused.
	got := []string{step("delete_a"), step("delete_b"), step("delete_c"), step("delete_d"), step("delete_a")}
	if fmt.Sprint(got) != "[goes goes asks denied denied]" {
		t.Errorf("%v", got)
	}
	*now = now.Add(time.Hour)
	if s := step("delete_a"); s != "goes" {
		t.Errorf("an hour later: %s", s)
	}
}

func TestLimits_BatchAndUndo(t *testing.T) {
	r, _ := limitRules(t, ToolRules{Approve: []string{"pay(sum amount > 100/day)"}})
	// One message with several calls can't hide the total.
	_, ask, undo := r.spend(callMsg(t, `pay {"amount":60}`, `pay {"amount":60}`))
	if len(ask) != 1 || !strings.Contains(ask[0].why, "60 so far") {
		t.Fatalf("batch: %v", ask)
	}
	undo()
	undo() // twice is once
	if _, ask, _ = r.spend(callMsg(t, `pay {"amount":100}`)); len(ask) != 0 {
		t.Errorf("a refused message doesn't use up the limit: %v", ask)
	}
	// 0.1 + 0.2 stays within 0.3.
	r, _ = limitRules(t, ToolRules{Approve: []string{"pay(sum amount > 0.3/day)"}})
	r.spend(callMsg(t, `pay {"amount":0.1}`))
	if _, ask, _ = r.spend(callMsg(t, `pay {"amount":0.2}`)); len(ask) != 0 {
		t.Errorf("rounding decided: %v", ask)
	}
}

func TestLimits_ThroughTheGuard(t *testing.T) {
	up := toolsServer(t)
	defer up.Close()
	audit := &lockedAudit{}
	q := NewApprovalQueue(ApprovalOptions{Timeout: 5 * time.Second, ApproverToken: approverToken})
	px := guardProxy(t, up.URL, MCPOptions{AgentName: "bot", SkillName: "crm", RulesOnly: true, Approvals: q,
		Rules: &ToolRules{Approve: []string{"refund_order(sum amount > 100/day)"}, Deny: []string{"refund_order(count > 3/day)"}}}, audit, nil)
	refund := func() (int, string) {
		return rawCall(px.URL, "tools/call", `{"name":"refund_order","arguments":{"amount":49}}`)
	}
	for i := 0; i < 2; i++ {
		if code, b := refund(); code != 200 {
			t.Fatalf("refund %d: %d %s", i+1, code, b)
		}
	}
	decide := func(verdict string) int {
		done := make(chan int, 1)
		go func() { code, _ := refund(); done <- code }()
		var list struct{ Pending []Approval }
		for i := 0; i < 200 && len(list.Pending) == 0; i++ {
			time.Sleep(10 * time.Millisecond)
			_, b := approvalsAPI(t, px.URL, "GET", "", approverToken, "")
			_ = json.Unmarshal([]byte(b), &list)
		}
		if len(list.Pending) != 1 {
			t.Fatal("the third refund should wait for a person")
		}
		if w := list.Pending[0].Warning; !strings.Contains(w, "sum amount > 100/day") || !strings.Contains(w, "98 so far") {
			t.Errorf("the approver should see why: %q", w)
		}
		if code, b := approvalsAPI(t, px.URL, "POST", "/"+list.Pending[0].ID, approverToken, `{"decision":"`+verdict+`","by":"alice"}`); code != 200 {
			t.Fatalf("%s: %d %s", verdict, code, b)
		}
		return <-done
	}
	if code := decide("deny"); code != 403 {
		t.Errorf("denied: %d", code)
	}
	// A denied call isn't asked again for a while, whatever the limits say.
	q.mu.Lock()
	clear(q.denied)
	q.mu.Unlock()
	if code := decide("approve"); code != 200 { // the denied one didn't count: this is the third
		t.Errorf("approved: %d", code)
	}
	if code, b := refund(); code != 403 || !strings.Contains(b, "-32006") || !strings.Contains(b, "3/day) (3 so far)") {
		t.Errorf("the fourth is refused: %d %s", code, b)
	}
	blocked := 0
	for _, e := range audit.all() {
		if e.Event == "mcp_rule_blocked" {
			blocked++
		}
	}
	if blocked != 1 {
		t.Errorf("%d refusals in the log, want 1", blocked)
	}
}

// Calls that arrive together can't slip through together.
func TestLimits_Parallel(t *testing.T) {
	up := toolsServer(t)
	defer up.Close()
	px := guardProxy(t, up.URL, MCPOptions{SkillName: "crm", Rules: &ToolRules{Deny: []string{"refund_order(count > 5/day)"}}}, &lockedAudit{}, nil)
	var ok atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if code, _ := rawCall(px.URL, "tools/call", `{"name":"refund_order","arguments":{"amount":1}}`); code == 200 {
				ok.Add(1)
			}
		}()
	}
	wg.Wait()
	if ok.Load() != 5 {
		t.Errorf("%d calls went through, want 5", ok.Load())
	}
	// Without anyone to ask, past an approve limit means no.
	px = guardProxy(t, up.URL, MCPOptions{SkillName: "crm", Rules: &ToolRules{Approve: []string{"refund_order(count > 1/day)"}}}, &lockedAudit{}, nil)
	rawCall(px.URL, "tools/call", `{"name":"refund_order"}`)
	if code, _ := rawCall(px.URL, "tools/call", `{"name":"refund_order"}`); code != 403 {
		t.Errorf("no approver: %d", code)
	}
}
