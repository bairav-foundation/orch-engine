// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"strings"
	"testing"
)

func TestChatAnswer(t *testing.T) {
	if got, err := chatAnswer(200, []byte(`{"choices":[{"message":{"role":"assistant","content":"hi"}}]}`)); err != nil || got != "hi" {
		t.Fatalf("%q %v", got, err)
	}
	for _, c := range []struct {
		code      int
		raw, want string
	}{
		{502, "bad\x1b[2Jgateway", "HTTP 502"},
		{200, "<html>", "OpenAI chat format"},
		{200, `{"choices":[]}`, "OpenAI chat format"},
		{200, `{"choices":[{"message":{"content":null}}]}`, "empty answer"},
		{200, `{"choices":[{"message":{"content":"  "}}]}`, "empty answer"},
	} {
		_, err := chatAnswer(c.code, []byte(c.raw))
		if err == nil || !strings.Contains(err.Error(), c.want) || strings.Contains(err.Error(), "\x1b") {
			t.Errorf("%d %q: %v", c.code, c.raw, err)
		}
	}
}

func TestLocalChatURL(t *testing.T) {
	for in, want := range map[string]string{
		"http://localhost:8000":    "http://localhost:8000/v1",
		"http://127.0.0.1:8000/":   "http://127.0.0.1:8000/v1",
		"http://127.0.0.1:8000/v1": "http://127.0.0.1:8000/v1",
		"http://[::1]:8000":        "http://[::1]:8000/v1",
		"":                         "",
		"http://10.0.0.5:8000":     "",
		"http://evil.example/":     "",
		"file:///etc/passwd":       "",
	} {
		got, err := localChatURL(in)
		if got != want || (err == nil) != (want != "") {
			t.Errorf("%q: %q %v, want %q", in, got, err, want)
		}
	}
}
