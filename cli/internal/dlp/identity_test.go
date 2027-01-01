// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package dlp

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// cluster signs tokens the way a Kubernetes API server does.
type cluster struct {
	t   *testing.T
	rsa *rsa.PrivateKey
	ec  *ecdsa.PrivateKey
	dir string
}

func newCluster(t *testing.T) *cluster {
	t.Helper()
	r, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	e, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return &cluster{t: t, rsa: r, ec: e, dir: t.TempDir()}
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func (c *cluster) callers(audience string, namespaces []string, suspended ...string) string {
	c.t.Helper()
	point, err := c.ec.PublicKey.Bytes() // 4, x, y
	if err != nil {
		c.t.Fatal(err)
	}
	f := callersFile{Issuer: "https://kubernetes.default.svc", Audience: audience, Namespaces: namespaces, Suspended: suspended, Keys: []jwk{
		{Kty: "RSA", Kid: "r1", N: b64(c.rsa.N.Bytes()), E: b64(big.NewInt(int64(c.rsa.E)).Bytes())},
		{Kty: "EC", Kid: "e1", Crv: "P-256", X: b64(point[1:33]), Y: b64(point[33:])},
		{Kty: "OKP", Kid: "unknown"},
	}}
	b, _ := json.Marshal(f)
	path := filepath.Join(c.dir, strings.NewReplacer("/", "_", ":", "_").Replace(audience)+".json")
	if err := os.WriteFile(path, b, 0o600); err != nil {
		c.t.Fatal(err)
	}
	return path
}

func claims(aud, sub string) map[string]any {
	now := time.Now().Unix()
	return map[string]any{"iss": "https://kubernetes.default.svc", "aud": []string{aud}, "sub": sub, "iat": now, "nbf": now, "exp": now + 3600}
}

func (c *cluster) token(alg, kid string, cl map[string]any) string {
	c.t.Helper()
	h, _ := json.Marshal(map[string]string{"alg": alg, "kid": kid})
	p, _ := json.Marshal(cl)
	text := b64(h) + "." + b64(p)
	sum := sha256.Sum256([]byte(text))
	var sig []byte
	switch alg {
	case "RS256":
		sig, _ = rsa.SignPKCS1v15(rand.Reader, c.rsa, crypto.SHA256, sum[:])
	case "ES256":
		r, s, _ := ecdsa.Sign(rand.Reader, c.ec, sum[:])
		sig = append(r.FillBytes(make([]byte, 32)), s.FillBytes(make([]byte, 32))...)
	case "HS256": // the classic: HMAC, with the public key as the secret
		m := hmac.New(sha256.New, c.rsa.N.Bytes())
		_, _ = m.Write([]byte(text))
		sig = m.Sum(nil)
	}
	return text + "." + b64(sig)
}

const botSub = "system:serviceaccount:support:bairav-agent-bot"

func TestCallers(t *testing.T) {
	c := newCluster(t)
	const aud = "bairav:skill:tools/crm"
	path := c.callers(aud, []string{"support", "ops"}, "support/stopped")
	v, err := NewCallers(path)
	if err != nil {
		t.Fatal(err)
	}
	good := c.token("RS256", "r1", claims(aud, botSub))
	for _, tok := range []string{good, c.token("ES256", "e1", claims(aud, botSub))} {
		if a, err := v.Agent(tok); err != nil || a != "support/bot" {
			t.Fatalf("a guard's token: %q %v", a, err)
		}
	}

	with := func(k string, val any) map[string]any { cl := claims(aud, botSub); cl[k] = val; return cl }
	now := time.Now().Unix()
	parts := strings.Split(good, ".")
	other, _ := json.Marshal(claims(aud, "system:serviceaccount:ops:bairav-agent-a-b"))
	for name, bad := range map[string]string{
		"nothing":                 "",
		"junk":                    "a.b.c",
		"no signature":            parts[0] + "." + parts[1] + ".",
		"another agent's name":    parts[0] + "." + b64(other) + "." + parts[2],
		"alg none":                b64([]byte(`{"alg":"none","kid":"r1"}`)) + "." + parts[1] + ".",
		"hmac with a public key":  c.token("HS256", "r1", claims(aud, botSub)),
		"key and alg don't match": c.token("RS256", "e1", claims(aud, botSub)),
		"unknown key":             c.token("RS256", "r2", claims(aud, botSub)),
		"for another Skill":       c.token("RS256", "r1", claims("bairav:skill:tools/bank", botSub)),
		"for the API server":      c.token("RS256", "r1", claims("https://kubernetes.default.svc", botSub)),
		"another cluster":         c.token("RS256", "r1", with("iss", "https://other")),
		"expired":                 c.token("RS256", "r1", with("exp", now-120)),
		"no expiry":               c.token("RS256", "r1", with("exp", nil)),
		"not yet":                 c.token("RS256", "r1", with("nbf", now+600)),
		"made to last a year":     c.token("RS256", "r1", with("exp", now+365*86400)),
		"suspended":               c.token("RS256", "r1", claims(aud, "system:serviceaccount:support:bairav-agent-stopped")),
		"same name elsewhere":     c.token("RS256", "r1", claims(aud, "system:serviceaccount:evil:bairav-agent-bot")),
		"a user's account":        c.token("RS256", "r1", claims(aud, "system:serviceaccount:support:default")),
		"a person":                c.token("RS256", "r1", claims(aud, "support/bot")),
		"huge":                    strings.Repeat("a", 9<<10),
	} {
		if a, err := v.Agent(bad); err == nil {
			t.Errorf("%s: accepted as %q", name, a)
		}
	}
}

// Suspending an agent or revoking a grant shuts it out; the proxy
// picks that up without a restart, and a broken file doesn't open the door.
func TestCallersReload(t *testing.T) {
	c := newCluster(t)
	const aud = "bairav:skill:tools/crm"
	path := c.callers(aud, []string{"support"})
	v, err := NewCallers(path)
	if err != nil {
		t.Fatal(err)
	}
	v.logErr = func(error) {}
	tok := c.token("RS256", "r1", claims(aud, botSub))
	later := time.Now()
	touch := func() { later = later.Add(time.Second); _ = os.Chtimes(path, later, later) }

	_ = os.WriteFile(path, []byte("{"), 0o600)
	touch()
	if _, err := v.Agent(tok); err != nil {
		t.Errorf("a broken update keeps the last good list: %v", err)
	}
	c.callers(aud, []string{"tools"})
	touch()
	if _, err := v.Agent(tok); err == nil {
		t.Error("the grant is gone, still let in")
	}
	c.callers(aud, []string{"support"}, "support/bot")
	touch()
	if _, err := v.Agent(tok); err == nil {
		t.Error("suspended, still let in")
	}
	c.callers(aud, []string{"support"})
	touch()
	if _, err := v.Agent(tok); err != nil {
		t.Errorf("resumed: %v", err)
	}
	if _, err := NewCallers(filepath.Join(c.dir, "missing.json")); err == nil {
		t.Error("no file: must not start")
	}
}

// agent -> guard (shows the agent's identity) -> Skill's proxy (checks it) ->
// MCP server.
func TestSkillIdentity(t *testing.T) {
	c := newCluster(t)
	var seen http.Header
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"content":[]}}`)
	}))
	defer up.Close()
	mcp := func(cfg Config, opt MCPOptions) *httptest.Server {
		opt.ToolPinOff = true
		p, err := NewMCPProxy(cfg, opt)
		if err != nil {
			t.Fatal(err)
		}
		s := httptest.NewServer(p)
		t.Cleanup(s.Close)
		return s
	}
	const aud = "bairav:skill:tools/crm"
	callers, err := NewCallers(c.callers(aud, []string{"support"}))
	if err != nil {
		t.Fatal(err)
	}
	tokenFile := filepath.Join(c.dir, "token")
	write := func(tok string) { _ = os.WriteFile(tokenFile, []byte(tok+"\n"), 0o600) }
	write(c.token("RS256", "r1", claims(aud, botSub)))

	audit := &lockedAudit{}
	skill := mcp(Config{Upstream: up.URL, Audit: audit, Callers: callers}, MCPOptions{})
	guard := mcp(Config{Upstream: skill.URL, Audit: &lockedAudit{}, Identity: IdentityFile(tokenFile)}, MCPOptions{AgentID: "support/bot"})

	call := func(url string, hdr map[string]string) int {
		req, _ := http.NewRequest("POST", url+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"lookup","arguments":{}}}`))
		req.Header.Set("Content-Type", "application/json")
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
	if code := call(guard.URL, map[string]string{IdentityHeader: "mine", AgentHeader: "ops/ceo"}); code != 200 {
		t.Fatalf("through the guard: %d", code)
	}
	if seen.Get(IdentityHeader) != "" || seen.Get(AgentHeader) != "" {
		t.Error("the identity must not reach the MCP server: it could use it")
	}
	if e := audit.all(); len(e) != 1 || e[0].Agent != "support/bot" {
		t.Errorf("the Skill's log names who really called: %+v", e)
	}
	if code := call(skill.URL, map[string]string{AgentHeader: "support/bot"}); code != 401 {
		t.Errorf("around the guard: %d, want 401", code)
	}
	// The kubelet replaces the token; the guard uses the new one at once.
	write(c.token("RS256", "r1", map[string]any{"iss": "x"}))
	if code := call(guard.URL, nil); code != 401 {
		t.Errorf("with a bad token: %d, want 401", code)
	}
	write(c.token("ES256", "e1", claims(aud, botSub)))
	if code := call(guard.URL, nil); code != 200 {
		t.Errorf("after rotation: %d", code)
	}
	last := audit.all()
	if e := last[len(last)-2]; e.Event != "mcp_caller_refused" || e.Reason == "" {
		t.Errorf("a refusal says why in the log: %+v", e)
	}
}

func TestModelIdentity(t *testing.T) {
	c := newCluster(t)
	var seen http.Header
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"hi"}}]}`)
	}))
	defer model.Close()
	const aud = "bairav:model:shared/qwen"
	callers, err := NewCallers(c.callers(aud, []string{"support"}))
	if err != nil {
		t.Fatal(err)
	}
	// Both ways in, for moving from an access token to agentsOnly.
	door, err := NewProxy(Config{Upstream: model.URL, Callers: callers, RequireToken: "old-token"})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(door)
	defer srv.Close()
	call := func(hdr map[string]string) int {
		req, _ := http.NewRequest("POST", srv.URL+"/v1/chat/completions", strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`))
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
	if code := call(map[string]string{IdentityHeader: c.token("RS256", "r1", claims(aud, botSub))}); code != 200 {
		t.Errorf("identity: %d", code)
	}
	if seen.Get(IdentityHeader) != "" {
		t.Error("the identity must not reach the model")
	}
	if code := call(map[string]string{ModelTokenHeader: "old-token"}); code != 200 {
		t.Errorf("access token: %d", code)
	}
	if code := call(map[string]string{IdentityHeader: c.token("RS256", "r1", claims("bairav:skill:tools/crm", botSub))}); code != 401 {
		t.Errorf("a token for a Skill used on a Model: %d, want 401", code)
	}
	if code := call(nil); code != 401 {
		t.Errorf("nothing: %d", code)
	}
}
