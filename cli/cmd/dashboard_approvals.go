// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package cmd

// The CLI half of `bairav dashboard --approve`: the same path as `bairav
// agent approvals`, for every agent at once. Nothing new can approve: it
// still takes your kubeconfig (pods/proxy) and the approver token, which
// stay in this process and never reach the browser.

import (
	"context"
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bairav-foundation/orch-engine/cli/internal/dashboard"
	"github.com/bairav-foundation/orch-engine/cli/internal/dlp"
	"github.com/bairav-foundation/orch-engine/cli/internal/k8sclient"
	orchv1alpha1 "github.com/bairav-foundation/orch-engine/operator/api/v1alpha1"
)

type dashboardApprover struct {
	by  string
	log *decisionLog
}

// decisionLog prints what was decided in the browser to the terminal the
// dashboard runs in.
type decisionLog struct {
	mu  sync.Mutex
	out io.Writer
}

func (l *decisionLog) printf(format string, a ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	fmt.Fprintf(l.out, time.Now().Format("15:04:05")+"  "+format+"\n", a...)
}

// Approvals asks the guards of every agent that has calls to decide. An
// agent that can't be read says so in its own entry.
func (d *dashboardApprover) Approvals(ctx context.Context) ([]dashboard.AgentApprovals, error) {
	c, err := k8sclient.New()
	if err != nil {
		return nil, err
	}
	var agents orchv1alpha1.AgentList
	if err := c.List(ctx, &agents); err != nil {
		return nil, fmt.Errorf("list agents: %w", err)
	}
	var ask []orchv1alpha1.Agent
	for _, a := range agents.Items {
		if !a.Spec.Suspend && slices.ContainsFunc(a.Spec.SkillRefs, func(r orchv1alpha1.LocalObjectReference) bool { return asksPerson(&a, r.Name) }) {
			ask = append(ask, a)
		}
	}
	out := make([]dashboard.AgentApprovals, len(ask))
	var wg sync.WaitGroup
	slots := make(chan struct{}, 8)
	for i, a := range ask {
		wg.Add(1)
		go func() {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			q := dashboard.AgentApprovals{Namespace: a.Namespace, Agent: a.Name, Autonomy: string(a.Status.Autonomy)}
			t, err := findApprovalTarget(ctx, a.Namespace, a.Name)
			if err == nil {
				err = fillQueue(ctx, t, &q)
			}
			if err != nil {
				q.Error = printable(err.Error())
			}
			out[i] = q
		}()
	}
	wg.Wait()
	return out, nil
}

func fillQueue(ctx context.Context, t *approvalTarget, q *dashboard.AgentApprovals) error {
	pending, recent, alert, partial, err := t.list(ctx)
	if err != nil {
		return err
	}
	queueOf(q, pending, recent, alert)
	if partial != nil {
		q.Error = "This list may be incomplete: " + printable(partial.Error())
	}
	return nil
}

// queueOf turns the guards' answer into what the page shows. Oldest first,
// so a new call doesn't push the one you're reading out from under you.
func queueOf(q *dashboard.AgentApprovals, pending, recent []dlp.Approval, alert *dlp.Alert) {
	if alert != nil {
		q.Alert, q.AlertUntil = printable(alert.String()), alert.Until.UTC().Format(time.RFC3339)
	}
	sort.SliceStable(pending, func(i, j int) bool { return pending[i].Created.Before(pending[j].Created) })
	sort.SliceStable(recent, func(i, j int) bool { return recent[i].Created.After(recent[j].Created) })
	for _, a := range pending {
		q.Waiting = append(q.Waiting, approvalItem(a))
	}
	for _, a := range recent {
		switch {
		case a.Status == dlp.ApprovalRecorded:
			q.Review = append(q.Review, approvalItem(a))
		case len(q.Done) < 10:
			it := approvalItem(a)
			it.Args = "" // decided: what and who is enough
			q.Done = append(q.Done, it)
		}
	}
}

func approvalItem(a dlp.Approval) dashboard.ApprovalItem {
	it := dashboard.ApprovalItem{
		ID: a.ID, Skill: printable(a.Skill), Tools: printable(strings.Join(a.Tools, ", ")),
		Args: strings.Join(argLines(a.Arguments), "\n"), Warning: printable(a.Warning),
		Created: a.Created.UTC().Format(time.RFC3339), Status: a.Status,
		By: printable(a.By), Reason: printable(a.Reason),
	}
	if !a.Expires.IsZero() {
		it.Expires = a.Expires.UTC().Format(time.RFC3339)
	}
	return it
}

// Decide sends one decision, in the name of who started the dashboard.
func (d *dashboardApprover) Decide(ctx context.Context, dec dashboard.Decision) error {
	t, err := findApprovalTarget(ctx, dec.Namespace, dec.Agent)
	if err != nil {
		return err
	}
	what := dec.ID
	if dec.Decision == "clear" {
		what, err = "the alert", t.clearAlert(ctx, d.by, dec.Reason)
	} else {
		err = t.decide(ctx, dec.Decision, dec.ID, d.by, dec.Reason)
	}
	if err != nil {
		return err
	}
	d.log.printf("%s %s for %s/%s (by %s)", dec.Decision, what, dec.Namespace, dec.Agent, d.by)
	return nil
}
