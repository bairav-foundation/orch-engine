// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package dlp

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// agent -> its DLP sidecar (which has the token) -> the model's proxy (which
// wants it) -> the model.
func TestModelAccessToken(t *testing.T) {
	var seen http.Header
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"hi"}}]}`)
	}))
	defer model.Close()
	proxy := func(cfg Config) *httptest.Server {
		p, err := NewProxy(cfg)
		if err != nil {
			t.Fatal(err)
		}
		s := httptest.NewServer(p)
		t.Cleanup(s.Close)
		return s
	}
	audit, met := &lockedAudit{}, &Metrics{}
	door := proxy(Config{Upstream: model.URL, RequireToken: "m0del-secret", Audit: audit, Metrics: met})
	sidecar := proxy(Config{Upstream: door.URL, SendToken: "m0del-secret", AgentID: "support/bot"})

	call := func(url string, hdr map[string]string) int {
		req, _ := http.NewRequest(http.MethodPost, url+"/v1/chat/completions", strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`))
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
	// The agent can't vouch for itself or bring its own token to the sidecar.
	if code := call(sidecar.URL, map[string]string{AgentHeader: "someone/else", ModelTokenHeader: "guess"}); code != 200 {
		t.Fatalf("through the sidecar: %d", code)
	}
	if seen.Get(ModelTokenHeader) != "" || seen.Get(AgentHeader) != "" {
		t.Error("the token must not reach the model server (or a cloud provider)")
	}
	if e := audit.all(); len(e) != 1 || e[0].Agent != "support/bot" {
		t.Errorf("the model's log should name the agent: %+v", e)
	}
	for name, hdr := range map[string]map[string]string{
		"nothing": nil, "wrong": {ModelTokenHeader: "guess"}, "wrong bearer": {"Authorization": "Bearer guess"}, "agent name only": {AgentHeader: "support/bot"},
	} {
		if code := call(door.URL, hdr); code != 401 {
			t.Errorf("around the sidecar with %s: %d, want 401", name, code)
		}
	}
	if code := call(door.URL, map[string]string{"Authorization": "Bearer m0del-secret"}); code != 200 {
		t.Errorf("a client with the token: %d", code)
	}
	// Listing models needs it too; the kubelet's health check doesn't.
	for path, want := range map[string]int{"/v1/models": 401, "/healthz": 200} {
		resp, err := http.Get(door.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("GET %s: %d, want %d", path, resp.StatusCode, want)
		}
	}
	var sb strings.Builder
	_ = met.Write(&sb)
	if !strings.Contains(sb.String(), `"unauthorized"`) {
		t.Errorf("metrics:\n%s", sb.String())
	}
}

// A cloud gateway with a token doesn't pass it to the provider.
func TestModelAccessToken_NotSentToProvider(t *testing.T) {
	var seen http.Header
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[]}`)
	}))
	defer provider.Close()
	p, err := NewProxy(Config{Upstream: provider.URL + "/v1", Provider: "openai", APIKey: "sk-provider", Model: "m", RequireToken: "m0del-secret"})
	if err != nil {
		t.Fatal(err)
	}
	gw := httptest.NewServer(p)
	defer gw.Close()
	req, _ := http.NewRequest(http.MethodPost, gw.URL+"/v1/chat/completions", strings.NewReader(`{"messages":[]}`))
	req.Header.Set("Authorization", "Bearer m0del-secret")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || seen.Get("Authorization") != "Bearer sk-provider" {
		t.Errorf("%d, Authorization %q", resp.StatusCode, seen.Get("Authorization"))
	}
	for k, vs := range seen {
		if strings.Contains(strings.Join(vs, " "), "m0del-secret") {
			t.Errorf("the token went to the provider in %s", k)
		}
	}
}
