// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package dashboard

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type fakeApprover struct {
	got []Decision
	err error
}

func (f *fakeApprover) Approvals(context.Context) ([]AgentApprovals, error) {
	return []AgentApprovals{{Namespace: "support", Agent: "bot", Waiting: []ApprovalItem{{ID: "apr-0123456789ab", Tools: "refund_order"}}}}, f.err
}

func (f *fakeApprover) Decide(_ context.Context, d Decision) error {
	f.got = append(f.got, d)
	return f.err
}

const testKey = "0123456789abcdef0123456789abcdef0123456789abcdef"

func approvalServer(t *testing.T, a Approver) http.Handler {
	t.Helper()
	h, err := Handler(Options{Snapshot: func(context.Context) Snapshot { return Snapshot{CanApprove: true} }, Approver: a, Key: testKey})
	if err != nil {
		t.Fatal(err)
	}
	return LoopbackOnly(h)
}

func call(h http.Handler, method, body string, hdr map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "/api/approvals", strings.NewReader(body))
	r.Host = "127.0.0.1:7777"
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

const approveBody = `{"namespace":"support","agent":"bot","id":"apr-0123456789ab","decision":"approve","reason":"ok"}`

func TestApprove(t *testing.T) {
	f := &fakeApprover{}
	h := approvalServer(t, f)
	ok := map[string]string{KeyHeader: testKey, "Content-Type": "application/json", "Origin": "http://127.0.0.1:7777"}

	if w := call(h, "GET", "", ok); w.Code != 200 || !strings.Contains(w.Body.String(), "refund_order") {
		t.Fatalf("list: %d %s", w.Code, w.Body)
	}
	if w := call(h, "POST", approveBody, ok); w.Code != 200 || len(f.got) != 1 || f.got[0].ID != "apr-0123456789ab" || f.got[0].Decision != "approve" {
		t.Fatalf("approve: %d %s %+v", w.Code, w.Body, f.got)
	}
	f.err = errors.New("already denied by bob")
	if w := call(h, "POST", approveBody, ok); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "already denied by bob") {
		t.Fatalf("the person must see why it failed: %d %s", w.Code, w.Body)
	}
}

// Everything that must not be able to approve: another local user or a page
// on another site (no key), a page that somehow has the key, junk.
func TestApproveRefuses(t *testing.T) {
	with := func(k, v string) map[string]string {
		h := map[string]string{KeyHeader: testKey, "Content-Type": "application/json"}
		h[k] = v
		return h
	}
	for name, c := range map[string]struct {
		method, body string
		hdr          map[string]string
		want         int
	}{
		"no key":           {"POST", approveBody, with(KeyHeader, ""), 401},
		"wrong key":        {"POST", approveBody, with(KeyHeader, testKey[:47]+"0"), 401},
		"no key, list":     {"GET", "", with(KeyHeader, ""), 401},
		"another site":     {"POST", approveBody, with("Origin", "https://evil.example"), 403},
		"another port":     {"POST", approveBody, with("Origin", "http://127.0.0.1:8080"), 403},
		"sandboxed frame":  {"POST", approveBody, with("Origin", "null"), 403},
		"a plain form":     {"POST", approveBody, with("Content-Type", "text/plain"), 415},
		"bad id":           {"POST", `{"namespace":"support","agent":"bot","id":"../../x","decision":"approve"}`, with("X", "y"), 400},
		"bad agent":        {"POST", `{"namespace":"support/../kube-system","agent":"bot","id":"apr-0123456789ab","decision":"approve"}`, with("X", "y"), 400},
		"bad decision":     {"POST", `{"namespace":"support","agent":"bot","id":"apr-0123456789ab","decision":"approve-all"}`, with("X", "y"), 400},
		"who from browser": {"POST", `{"namespace":"support","agent":"bot","id":"apr-0123456789ab","decision":"approve","by":"ceo"}`, with("X", "y"), 400},
		"clear with an id": {"POST", `{"namespace":"support","agent":"bot","id":"apr-0123456789ab","decision":"clear"}`, with("X", "y"), 400},
		"long reason":      {"POST", `{"namespace":"support","agent":"bot","id":"apr-0123456789ab","decision":"deny","reason":"` + strings.Repeat("x", 501) + `"}`, with("X", "y"), 400},
		"huge body":        {"POST", `{"reason":"` + strings.Repeat("x", 9<<10) + `"}`, with("X", "y"), 400},
		"delete":           {"DELETE", "", with("X", "y"), 405},
	} {
		f := &fakeApprover{}
		if w := call(approvalServer(t, f), c.method, c.body, c.hdr); w.Code != c.want || len(f.got) != 0 {
			t.Errorf("%s: got %d %s (decisions %v), want %d and none", name, w.Code, w.Body, f.got, c.want)
		}
	}
	// DNS rebinding: right key, wrong Host.
	r := httptest.NewRequest("GET", "/api/approvals", nil)
	r.Host = "evil.example:7777"
	r.Header.Set(KeyHeader, testKey)
	w := httptest.NewRecorder()
	approvalServer(t, &fakeApprover{}).ServeHTTP(w, r)
	if w.Code != http.StatusMisdirectedRequest {
		t.Errorf("rebinding: %d", w.Code)
	}
}

func TestApprovalsAreOff(t *testing.T) {
	snap := func(context.Context) Snapshot { return Snapshot{} }
	h, err := Handler(Options{Snapshot: snap})
	if err != nil {
		t.Fatal(err)
	}
	if w := call(h, "GET", "", map[string]string{KeyHeader: ""}); w.Code != http.StatusNotFound {
		t.Errorf("without --approve there must be no approval API: %d", w.Code)
	}
	if _, err := Handler(Options{Snapshot: snap, Approver: &fakeApprover{}, Key: "short"}); err == nil {
		t.Error("an approver without a real key must not start")
	}
	if _, err := Handler(Options{Demo: true, Approver: &fakeApprover{}, Key: testKey}); err == nil {
		t.Error("the demo must not approve")
	}
	a, _ := NewKey()
	b, err := NewKey()
	if err != nil || len(a) < 32 || a == b {
		t.Errorf("keys: %q %q %v", a, b, err)
	}
}
