// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"strings"
	"testing"
	"time"

	"github.com/bairav-foundation/orch-engine/cli/internal/dashboard"
	"github.com/bairav-foundation/orch-engine/cli/internal/dlp"
)

func TestQueueOf(t *testing.T) {
	now := time.Date(2026, 12, 31, 9, 0, 0, 0, time.UTC)
	pending := []dlp.Approval{
		{ID: "apr-000000000002", Tools: []string{"second"}, Created: now, Expires: now.Add(time.Minute), Status: dlp.ApprovalPending},
		{ID: "apr-000000000001", Tools: []string{"refund\u202e"}, Arguments: []byte(`{"note":"a \u003cb\u003e \\u003c"}`), Created: now.Add(-time.Minute), Status: dlp.ApprovalPending},
	}
	recent := []dlp.Approval{
		{ID: "apr-000000000003", Status: dlp.ApprovalRecorded, Created: now},
		{ID: "apr-000000000004", Status: dlp.ApprovalDenied, By: "bob", Arguments: []byte(`{}`), Created: now},
	}
	var q dashboard.AgentApprovals
	queueOf(&q, pending, recent, &dlp.Alert{Why: "suspicious", Skill: "mail", Until: now})
	if len(q.Waiting) != 2 || q.Waiting[0].ID != "apr-000000000001" {
		t.Fatalf("oldest first: %+v", q.Waiting)
	}
	if w := q.Waiting[0]; strings.Contains(w.Tools, "\u202e") || !strings.Contains(w.Args, `a <b> \\u003c`) {
		t.Fatalf("tools %q args %q", w.Tools, w.Args)
	}
	if len(q.Review) != 1 || len(q.Done) != 1 || q.Done[0].Args != "" || q.Done[0].By != "bob" || !strings.Contains(q.Alert, "mail") {
		t.Fatalf("%+v", q)
	}
}

func TestCanApproveHere(t *testing.T) {
	if err := canApproveHere(true, false, false); err != nil {
		t.Fatal(err)
	}
	for _, c := range [][3]bool{{false, false, false}, {true, true, false}, {true, false, true}} {
		if canApproveHere(c[0], c[1], c[2]) == nil {
			t.Errorf("%v must be refused", c)
		}
	}
}
