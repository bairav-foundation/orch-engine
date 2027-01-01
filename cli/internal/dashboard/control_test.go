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

type fakeController struct {
	chats []ChatRequest
	acts  []AgentAction
	err   error
}

func (f *fakeController) Chat(_ context.Context, c ChatRequest) (string, error) {
	f.chats = append(f.chats, c)
	return "hello", f.err
}

func (f *fakeController) Activity(_ context.Context, a AgentRef) ([]AuditEvent, error) {
	return []AuditEvent{{Agent: a.Agent, Kind: "held", Text: "refund"}}, f.err
}

func (f *fakeController) Act(_ context.Context, a AgentAction) error {
	f.acts = append(f.acts, a)
	return f.err
}

func controlServer(t *testing.T, c Controller) http.Handler {
	t.Helper()
	h, err := Handler(Options{Snapshot: func(context.Context) Snapshot { return Snapshot{CanControl: true} }, Controller: c, Key: testKey})
	if err != nil {
		t.Fatal(err)
	}
	return LoopbackOnly(h)
}

func callPath(h http.Handler, method, path, body string, hdr map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Host = "127.0.0.1:7777"
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

const (
	chatBody = `{"target":"k8s","namespace":"support","agent":"bot","messages":[{"role":"user","content":"hi"}]}`
	stopBody = `{"target":"k8s","namespace":"support","agent":"bot","action":"stop","reason":""}`
)

func TestControl(t *testing.T) {
	f := &fakeController{}
	h := controlServer(t, f)
	ok := map[string]string{KeyHeader: testKey, "Content-Type": "application/json", "Origin": "http://127.0.0.1:7777"}
	if w := callPath(h, "POST", "/api/chat", chatBody, ok); w.Code != 200 || !strings.Contains(w.Body.String(), `"reply":"hello"`) || f.chats[0].Agent != "bot" {
		t.Fatalf("chat: %d %s", w.Code, w.Body)
	}
	if w := callPath(h, "POST", "/api/agent", stopBody, ok); w.Code != 200 || len(f.acts) != 1 || f.acts[0].Action != "stop" {
		t.Fatalf("stop: %d %s %+v", w.Code, w.Body, f.acts)
	}
	if w := callPath(h, "GET", "/api/activity?target=k8s&namespace=support&agent=bot", "", ok); w.Code != 200 || !strings.Contains(w.Body.String(), "refund") {
		t.Fatalf("activity: %d %s", w.Code, w.Body)
	}
	f.err = errors.New("the agent answered with HTTP 500")
	if w := callPath(h, "POST", "/api/chat", chatBody, ok); w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), "HTTP 500") {
		t.Fatalf("the person must see why: %d %s", w.Code, w.Body)
	}
}

func TestControlRefuses(t *testing.T) {
	good := map[string]string{KeyHeader: testKey, "Content-Type": "application/json"}
	with := func(k, v string) map[string]string {
		return map[string]string{KeyHeader: testKey, "Content-Type": "application/json", k: v}
	}
	turn := `{"role":"user","content":"x"},`
	for name, c := range map[string]struct {
		method, path, body string
		hdr                map[string]string
		want               int
	}{
		"chat, no key":         {"POST", "/api/chat", chatBody, with(KeyHeader, ""), 401},
		"stop, no key":         {"POST", "/api/agent", stopBody, with(KeyHeader, ""), 401},
		"activity, no key":     {"GET", "/api/activity?target=k8s&namespace=a&agent=b", "", with(KeyHeader, ""), 401},
		"chat, another site":   {"POST", "/api/chat", chatBody, with("Origin", "https://evil.example"), 403},
		"stop, another site":   {"POST", "/api/agent", stopBody, with("Origin", "https://evil.example"), 403},
		"chat, plain form":     {"POST", "/api/chat", chatBody, with("Content-Type", "text/plain"), 415},
		"chat by GET":          {"GET", "/api/chat", "", good, 405},
		"stop by GET":          {"GET", "/api/agent", "", good, 405},
		"a system prompt":      {"POST", "/api/chat", strings.Replace(chatBody, `"user"`, `"system"`, 1), good, 400},
		"nothing said":         {"POST", "/api/chat", strings.Replace(chatBody, `"hi"`, `" "`, 1), good, 400},
		"no messages":          {"POST", "/api/chat", `{"target":"k8s","namespace":"a","agent":"b","messages":[]}`, good, 400},
		"too many turns":       {"POST", "/api/chat", strings.Replace(chatBody, `{"role"`, strings.Repeat(turn, maxChatTurns)+`{"role"`, 1), good, 400},
		"path in the name":     {"POST", "/api/chat", strings.Replace(chatBody, `"bot"`, `"bot/../../secrets"`, 1), good, 400},
		"a port in the name":   {"POST", "/api/chat", strings.Replace(chatBody, `"bot"`, `"bot:443"`, 1), good, 400},
		"unknown target":       {"POST", "/api/agent", strings.Replace(stopBody, `"k8s"`, `"http"`, 1), good, 400},
		"unknown action":       {"POST", "/api/agent", strings.Replace(stopBody, `"stop"`, `"delete"`, 1), good, 400},
		"who from the browser": {"POST", "/api/agent", strings.Replace(stopBody, `"reason"`, `"by":"ceo","reason"`, 1), good, 400},
		"activity, bad name":   {"GET", "/api/activity?target=k8s&namespace=a&agent=../b", "", good, 400},
	} {
		f := &fakeController{}
		if w := callPath(controlServer(t, f), c.method, c.path, c.body, c.hdr); w.Code != c.want || len(f.chats)+len(f.acts) != 0 {
			t.Errorf("%s: got %d %s, want %d and nothing done", name, w.Code, w.Body, c.want)
		}
	}
}

func TestControlIsOff(t *testing.T) {
	h, err := Handler(Options{Snapshot: func(context.Context) Snapshot { return Snapshot{} }, Approver: &fakeApprover{}, Key: testKey})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/api/chat", "/api/agent", "/api/activity"} {
		if w := callPath(h, "POST", p, chatBody, map[string]string{KeyHeader: testKey}); w.Code != http.StatusNotFound {
			t.Errorf("--approve alone must not open %s: %d", p, w.Code)
		}
	}
	if _, err := Handler(Options{Snapshot: func(context.Context) Snapshot { return Snapshot{} }, Controller: &fakeController{}}); err == nil {
		t.Error("control without a key must not start")
	}
	if _, err := Handler(Options{Demo: true, Controller: &fakeController{}, Key: testKey}); err == nil {
		t.Error("the demo must not control anything")
	}
}
