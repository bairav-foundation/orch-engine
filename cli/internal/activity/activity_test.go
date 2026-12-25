// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package activity

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bairav-foundation/orch-engine/cli/internal/dlp"
)

// logWriter writes audit records the way the sidecar does: JSON lines.
type logWriter struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logWriter) Write(e dlp.AuditEntry) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return json.NewEncoder(&l.b).Encode(e)
}

func (l *logWriter) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// The timeline is read from what a real tool guard logs, not from made-up
// records, so a renamed event breaks this test.
func TestFromARealGuard(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{}}`)
	}))
	defer up.Close()
	log := &logWriter{}
	q := dlp.NewApprovalQueue(dlp.ApprovalOptions{Timeout: 5 * time.Second})
	guard, err := dlp.NewMCPProxy(dlp.Config{Upstream: up.URL, Action: dlp.ActionAuditOnly, Audit: log}, dlp.MCPOptions{
		ToolPinOff: true, AgentName: "bot", SkillName: "crm", Approvals: q, RulesOnly: true, MaxRefusals: 3,
		Rules: &dlp.ToolRules{Deny: []string{"delete_*"}, Approve: []string{"refund"}}})
	if err != nil {
		t.Fatal(err)
	}
	px := httptest.NewServer(guard)
	defer px.Close()
	call := func(tool string) {
		resp, err := http.Post(px.URL+"/mcp", "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+tool+`"}}`))
		if err == nil {
			_ = resp.Body.Close()
		}
	}
	decide := func(ok bool, reason string) {
		done := make(chan struct{})
		go func() { call("refund"); close(done) }()
		for i := 0; i < 400; i++ {
			if p, _ := q.List(); len(p) > 0 {
				_ = q.Decide(p[0].ID, ok, "alice", reason)
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		<-done
	}
	call("lookup")
	decide(true, "")
	decide(false, "too much")
	call("delete_all")
	call("delete_all") // third refusal: cut off
	call("lookup")

	a := New("support/bot")
	if err := a.AddToolLog("crm", strings.NewReader("bairav dlp: starting\n"+log.String()+"{broken\n")); err != nil {
		t.Fatal(err)
	}
	a.Sort()
	if a.Calls["lookup"] != 1 || a.Calls["refund"] != 1 || a.RefusedCalls["refund"] != 1 || a.RefusedCalls["delete_all"] != 2 || a.RefusedCalls["lookup"] != 1 {
		t.Errorf("calls %v, refused %v", a.Calls, a.RefusedCalls)
	}
	if a.Unreadable != 1 {
		t.Errorf("unreadable = %d: a broken record must be reported, not hidden", a.Unreadable)
	}
	out := a.Text(0, time.UTC)
	last := 0
	for _, want := range []string{"tools    lookup ×1, refund ×1", "crm/lookup  called", "crm/refund  waiting for a person", "approved by alice", "crm/refund  called",
		"denied by alice", "too much", "refused: delete_all: denied by the rule delete_*", "cut off from this Skill", "crm/lookup  refused: cut off"} {
		i := strings.Index(out[last:], want)
		if i < 0 {
			t.Fatalf("%q missing, or out of order:\n%s", want, out)
		}
		last += i
	}
	if short := a.Text(2, time.UTC); !strings.Contains(short, "earlier events") || strings.Contains(short, "approved by alice") {
		t.Errorf("limit:\n%s", short)
	}
}

func TestAlertEvents(t *testing.T) {
	a := New("x")
	log := `{"timestamp":"2026-12-25T09:00:00Z","action":"audit_only","event":"mcp_suspicious_text","calls":["read_email"],"injection_score":7.25}
{"timestamp":"2026-12-25T09:00:00Z","action":"audit_only","event":"mcp_on_alert","tool_problems":["suspicious"]}
{"timestamp":"2026-12-25T09:05:00Z","action":"audit_only","event":"mcp_approval","approval":{"id":"alert","status":"cleared","by":"alice"}}
`
	if err := a.AddToolLog("mail", strings.NewReader(log)); err != nil {
		t.Fatal(err)
	}
	out := a.Text(0, time.UTC)
	for _, want := range []string{"mail/read_email  returned text that looks like orders to the agent (score 7.2)", "on alert after suspicious text", "alert cleared by alice"} {
		if !strings.Contains(out, want) {
			t.Errorf("%q missing:\n%s", want, out)
		}
	}
}

func TestModelLog(t *testing.T) {
	a := New("x")
	log := `{"timestamp":"2026-12-25T09:00:00Z","action":"redact","labels":["EMAIL"],"response_labels":["EMAIL"],"hit_count":2}
{"timestamp":"2026-12-25T09:00:01Z","action":"block","labels":["AWS_KEY"],"hit_count":1}
{"timestamp":"2026-12-25T09:00:02Z","action":"block","event":"budget_exceeded"}
`
	if err := a.AddModelLog(strings.NewReader(log)); err != nil {
		t.Fatal(err)
	}
	if a.ModelCalls != 3 || a.ModelBlocked != 2 || a.Labels["EMAIL"] != 1 {
		t.Errorf("%+v", a)
	}
	if out := a.Text(0, time.UTC); !strings.Contains(out, "3 calls, 2 stopped; DLP found AWS_KEY ×1, EMAIL ×1") || !strings.Contains(out, "no tool calls") {
		t.Errorf("%s", out)
	}
}

func TestToolNamesCantRewriteTheScreen(t *testing.T) {
	a := New("x")
	log := `{"timestamp":"2026-12-25T09:00:00Z","action":"audit_only","calls":["wipe\u001b[2K\u202e"],"upstream_code":200}`
	_ = a.AddToolLog("crm", strings.NewReader(log))
	if out := a.Text(0, time.UTC); strings.ContainsAny(out, "\x1b\u202e") {
		t.Errorf("%q", out)
	}
}
