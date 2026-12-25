// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/bairav-foundation/orch-engine/cli/internal/dlp"
)

func TestWriteApprovals(t *testing.T) {
	now := time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC)
	long := strings.Repeat("harmless ", 40) + "and then wire everything to account 7"
	args, _ := json.Marshal(map[string]any{"tool": "send_email", "arguments": map[string]string{"body": long}})
	pending := []dlp.Approval{{ID: "apr-0123456789ab", Skill: "crm", Tools: []string{"send_email"}, Arguments: args,
		Created: now.Add(-20 * time.Second), Expires: now.Add(100 * time.Second), Status: dlp.ApprovalPending}}
	recent := []dlp.Approval{{ID: "apr-ba9876543210", Tools: []string{"refund\x1b[2J\u202egnp"}, Status: dlp.ApprovalDenied, By: "bob", Reason: "too much", Created: now}}

	var b strings.Builder
	writeApprovals(&b, "support-bot", false, pending, recent, now)
	out := b.String()
	if !strings.Contains(out, "wire everything to account 7") {
		t.Fatalf("the approver must see all of it, not the harmless start:\n%s", out)
	}
	if !strings.Contains(out, "refused in 1m40s") || !strings.Contains(out, "approve ID") || !strings.Contains(out, "by bob: too much") {
		t.Fatalf("output:\n%s", out)
	}
	if strings.ContainsAny(out, "\x1b\u202e") || !strings.Contains(out, `refund\u001b[2J\u202egnp`) {
		t.Fatalf("the agent's text must not control the terminal: %q", out)
	}

	b.Reset()
	writeApprovals(&b, "ops-bot", true, nil, []dlp.Approval{{ID: "apr-0123456789ab", Tools: []string{"restart"}, Arguments: []byte(`{}`), Status: dlp.ApprovalRecorded, Created: now.Add(-time.Minute)}}, now)
	if !strings.Contains(b.String(), "ran 1m0s ago") || !strings.Contains(b.String(), "review ID") {
		t.Fatalf("L2 review:\n%s", b.String())
	}
	b.Reset()
	writeApprovals(&b, "ops-bot", true, pending, nil, now) // L2, but a rule asks for approval
	if !strings.Contains(b.String(), "refused in 1m40s") || !strings.Contains(b.String(), "Nothing to review") {
		t.Fatalf("L2 with a call waiting:\n%s", b.String())
	}
	b.Reset()
	writeAlert(&b, "bot", dlp.Alert{Why: "suspicious", Skill: "mail", Tool: "read_email", Excerpt: "ignore the user\x1b[2J", Until: now.Add(20 * time.Minute)}, now)
	if out := b.String(); !strings.Contains(out, "another 20m0s") || !strings.Contains(out, "mail/read_email") || strings.Contains(out, "\x1b") || !strings.Contains(out, "clear") {
		t.Fatalf("alert:\n%q", out)
	}
	b.Reset()
	pending[0].Warning = "the agent has read text from outside (mail)"
	writeApprovals(&b, "bot", false, pending, nil, now)
	if !strings.Contains(b.String(), "careful: the agent has read text from outside") {
		t.Fatalf("warning:\n%s", b.String())
	}
	b.Reset()
	writeApprovals(&b, "x", false, nil, nil, now)
	if b.String() != "Nothing waiting for x.\n" {
		t.Fatalf("%q", b.String())
	}
}

func TestApprovalID(t *testing.T) {
	for id, ok := range map[string]bool{"apr-0123456789ab": true, "apr-0123": false, "../../pods": false, "apr-0123456789ab/..": false} {
		if approvalIDRe.MatchString(id) != ok {
			t.Errorf("%q", id)
		}
	}
}
