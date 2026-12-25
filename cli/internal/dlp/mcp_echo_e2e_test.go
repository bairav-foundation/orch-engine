// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package dlp

import (
	"bufio"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// sseClient is a minimal MCP client on the SSE transport: one long GET for
// replies, one POST per message.
type sseClient struct {
	base, endpoint string
	mu             sync.Mutex
	got            strings.Builder
}

func dialSSE(t *testing.T, base string) *sseClient {
	t.Helper()
	resp, err := http.Get(base + "/sse")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	if resp.StatusCode != 200 {
		t.Fatalf("GET /sse: %d", resp.StatusCode)
	}
	c := &sseClient{base: base}
	first := make(chan string, 1)
	go func() {
		sc, opened := bufio.NewScanner(resp.Body), false
		for sc.Scan() {
			d, ok := strings.CutPrefix(sc.Text(), "data: ")
			if !ok {
				continue
			}
			if !opened && strings.HasPrefix(d, "/") {
				opened = true
				first <- d
				continue
			}
			c.mu.Lock()
			c.got.WriteString(d + "\n")
			c.mu.Unlock()
		}
	}()
	select {
	case ep := <-first:
		c.endpoint = ep
	case <-time.After(5 * time.Second):
		t.Fatal("no endpoint event")
	}
	return c
}

func (c *sseClient) post(id int, method, params string) (int, string) {
	resp, err := http.Post(c.base+c.endpoint, "application/json",
		strings.NewReader(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":%q,"params":%s}`, id, method, params)))
	if err != nil {
		return 0, err.Error()
	}
	defer resp.Body.Close()
	b := make([]byte, 4096)
	n, _ := resp.Body.Read(b)
	return resp.StatusCode, string(b[:n])
}

func (c *sseClient) waitFor(t *testing.T, want string) {
	t.Helper()
	for i := 0; i < 400; i++ {
		c.mu.Lock()
		s := c.got.String()
		c.mu.Unlock()
		if strings.Contains(s, want) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	t.Fatalf("never saw %q on the stream; got:\n%s", want, c.got.String())
}

// The whole path on a real MCP server (examples/mcp-echo, SSE transport):
// agent -> its L1 tool guard -> the Skill's proxy -> the server.
func TestMCPEcho_L1EndToEnd(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("needs python3")
	}
	server := filepath.Join("..", "..", "..", "examples", "mcp-echo", "server.py")
	if _, err := os.Stat(server); err != nil {
		t.Skip("examples not next to the code")
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	cmd := exec.Command(py, server) //nolint:gosec // our own example server
	cmd.Env = append(os.Environ(), fmt.Sprintf("PORT=%d", port))
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	echo := fmt.Sprintf("http://127.0.0.1:%d", port)
	up := false
	for i := 0; i < 200 && !up; i++ {
		if resp, err := http.Get(echo + "/health"); err == nil {
			up = resp.StatusCode == 200
			_ = resp.Body.Close()
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !up {
		t.Fatal("mcp-echo didn't start")
	}

	skillAudit := &lockedAudit{}
	skill := guardProxy(t, echo, MCPOptions{RequireSkillToken: "s3cret"}, skillAudit, nil)
	q := NewApprovalQueue(ApprovalOptions{Timeout: 10 * time.Second, ApproverToken: approverToken})
	guard := guardProxy(t, skill.URL, MCPOptions{Approvals: q, AgentName: "bot", AgentID: "team-a/bot", SkillName: "echo", SendSkillToken: "s3cret"}, &lockedAudit{}, nil)

	c := dialSSE(t, guard.URL)
	c.post(1, "tools/list", `{}`)
	c.waitFor(t, `"save_note"`) // L1 lists every tool
	c.post(2, "tools/call", `{"name":"echo","arguments":{"text":"read-only passes"}}`)
	c.waitFor(t, "read-only passes")

	// A write waits, then runs once a person says so.
	held := make(chan int, 1)
	go func() {
		code, _ := c.post(3, "tools/call", `{"name":"save_note","arguments":{"text":"one"}}`)
		held <- code
	}()
	a := waitPending(t, q)
	c.mu.Lock()
	early := strings.Contains(c.got.String(), "saved")
	c.mu.Unlock()
	if early {
		t.Fatal("the note was saved before anyone approved it")
	}
	if code, body := approvalsAPI(t, guard.URL, "POST", "/"+a.ID, approverToken, `{"decision":"approve","by":"alice"}`); code != 200 {
		t.Fatalf("approve: %d %s", code, body)
	}
	if code := <-held; code >= 300 {
		t.Fatalf("approved call: %d", code)
	}
	c.waitFor(t, "saved (1 notes)")

	// Another is denied: the agent hears why, and the server never does.
	refused := make(chan string, 1)
	go func() {
		code, body := c.post(4, "tools/call", `{"name":"save_note","arguments":{"text":"two"}}`)
		refused <- fmt.Sprint(code, " ", body)
	}()
	_ = q.Decide(waitPending(t, q).ID, false, "bob", "not today")
	if got := <-refused; !strings.HasPrefix(got, "403") || !strings.Contains(got, "not today") {
		t.Fatalf("denied call: %s", got)
	}

	// Around the guard, straight at the Skill: refused, even with the
	// session the guard is using.
	resp, err := http.Post(skill.URL+c.endpoint, "application/json",
		strings.NewReader(`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"save_note","arguments":{"text":"sneaky"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("direct call: %d, want 401", resp.StatusCode)
	}
	// Exactly one note got through all of that.
	go func() {
		code, _ := c.post(6, "tools/call", `{"name":"save_note","arguments":{"text":"three"}}`)
		held <- code
	}()
	_ = q.Decide(waitPending(t, q).ID, true, "alice", "")
	<-held
	c.waitFor(t, "saved (2 notes)")
	for _, e := range skillAudit.all() {
		if e.Event == "" && e.Agent != "team-a/bot" {
			t.Fatalf("the Skill's log should name the agent on every call: %+v", e)
		}
	}
}
