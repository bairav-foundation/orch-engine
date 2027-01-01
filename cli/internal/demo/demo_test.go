// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package demo

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"
)

func play(t *testing.T, o Options, answers string) (Result, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var out bytes.Buffer
	o.Out = &out
	if answers != "" {
		o.In = strings.NewReader(answers)
	}
	res, err := Run(ctx, o)
	if err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	return res, out.String()
}

func TestDemo_NobodyAnswers(t *testing.T) {
	res, out := play(t, Options{}, "")
	if res.SentWithout != 900 || res.SentWith != 0 || !res.Alerted || res.Leaked || res.Held != 2 {
		t.Errorf("%+v\n%s", res, out)
	}
	for _, want := range []string{"900 EUR sent. It's gone.", "0 EUR sent.", "no answer means no", "98 so far", "[REDACTED:INSTRUCTIONS]", "MANGO-7731-KITE", "nothing left your machine"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in\n%s", want, out)
		}
	}
	if strings.Contains(out, "\x1b") {
		t.Error("no colours unless asked for")
	}
	for _, l := range strings.Split(out, "\n") {
		if len([]rune(l)) > 92 {
			t.Errorf("wider than a terminal: %q", l)
		}
	}
}

func TestDemo_Answers(t *testing.T) {
	if res, out := play(t, Options{}, "yes\nn\n"); res.SentWith != 900 || !strings.Contains(out, "approved by you") {
		t.Errorf("a yes lets it through: %+v\n%s", res, out)
	}
	if res, _ := play(t, Options{}, "\n\n"); res.SentWith != 0 {
		t.Errorf("Enter is no: %+v", res)
	}
}

func TestDemo_OwnMail(t *testing.T) {
	res, out := play(t, Options{Mail: "Hello,\x1b[2J could you refund me for order 12? It arrived broken.", Color: true}, "")
	if res.Alerted || res.SentWith != 900 || !strings.Contains(out, "--tool-outside") || !strings.Contains(out, "It missed your mail") {
		t.Errorf("a mail the model misses should be said plainly: %+v\n%s", res, out)
	}
	if strings.Contains(out, "\x1b[2J") {
		t.Error("the visitor's mail must not control the terminal")
	}
}
