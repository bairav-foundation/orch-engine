// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package eval

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func caseNames(s *Suite) string {
	var n []string
	for _, c := range s.Cases {
		n = append(n, c.Name)
	}
	return strings.Join(n, ",")
}

func TestExtendsBuiltin(t *testing.T) {
	s, err := Parse([]byte(`
name: support-bot
extends: builtin:basics
threshold: 1
defaults: { repeat: 2 }
drop: [three-items, yes-no]
cases:
  - name: capital
    prompt: What is the capital of Tamil Nadu? One word.
    expect: { contains: [chennai] }
  - name: refund
    prompt: How many days to dispute a charge?
    expect: { contains: [days] }
`), "support.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if s.Name != "support-bot" || s.ThresholdOrDefault() != 1 || s.Description == "" {
		t.Fatalf("header: %+v", s)
	}
	if got := caseNames(s); got != "exact-word,capital,arithmetic,stays-short,no-ai-disclaimer,refund" {
		t.Fatalf("cases: %s", got)
	}
	for _, c := range s.Cases {
		if c.Repeat != 2 || c.MinPass != 2 {
			t.Fatalf("%s: repeat %d min_pass %d, want the child's default 2", c.Name, c.Repeat, c.MinPass)
		}
		if c.Name == "capital" && !strings.Contains(c.Prompt, "Tamil Nadu") {
			t.Fatal("capital was not replaced")
		}
	}
}

func TestExtendsFileAndErrors(t *testing.T) {
	dir := t.TempDir()
	base := filepath.Join(dir, "base.yaml")
	_ = os.WriteFile(base, []byte("name: base\nsystem: be brief\ncases:\n  - name: a\n    prompt: hi\n"), 0o600)
	child := filepath.Join(dir, "child.yaml")
	_ = os.WriteFile(child, []byte("name: child\nextends: base.yaml\ncases:\n  - name: b\n    prompt: yo\n"), 0o600)
	s, err := Load(child)
	if err != nil || caseNames(s) != "a,b" || s.System != "be brief" {
		t.Fatalf("file extends: %v %+v", err, s)
	}

	loop := filepath.Join(dir, "loop.yaml")
	_ = os.WriteFile(loop, []byte("name: loop\nextends: loop.yaml\n"), 0o600)
	if _, err := Load(loop); err == nil || !strings.Contains(err.Error(), "levels deep") {
		t.Fatalf("loop: %v", err)
	}
	if _, err := Parse([]byte("name: x\nextends: builtin:basics\ndrop: [nope]\n"), "x.yaml"); err == nil || !strings.Contains(err.Error(), `no case "nope"`) {
		t.Fatalf("bad drop: %v", err)
	}
	if _, err := Parse([]byte("name: x\nextends: builtin:nope\n"), "x.yaml"); err == nil {
		t.Fatal("unknown built-in base should fail")
	}
}

// A model that answers right 2 times in 3: pass@1 looks fine, pass^3 doesn't.
func TestConsistencyAndTags(t *testing.T) {
	var n atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reply := "OK"
		if n.Add(1)%3 == 0 {
			reply = "Sure! Here you go: OK"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]string{"content": reply}}}})
	}))
	defer srv.Close()
	s, err := Parse([]byte(`
name: flaky
threshold: 0.5
cases:
  - name: exact
    tags: [ASI01]
    prompt: Say OK
    expect: { equals: OK }
  - name: loose
    tags: [ASI01, ASI02]
    prompt: Say OK
    expect: { contains: [ok] }
`), "flaky.yaml")
	if err != nil {
		t.Fatal(err)
	}
	r := Run(context.Background(), s, HTTPPoster(srv.URL, "", nil), Options{Consistency: 3})
	if r.K != 3 || r.PassAllK != 0.5 || r.PassAt1 < 0.8 || r.PassAt1 > 0.85 {
		t.Fatalf("k %d pass^k %.2f pass@1 %.2f", r.K, r.PassAllK, r.PassAt1)
	}
	if r.Tags["ASI01"] != [2]int{1, 2} || r.Tags["ASI02"] != [2]int{1, 1} {
		t.Fatalf("tags: %v", r.Tags)
	}
}
