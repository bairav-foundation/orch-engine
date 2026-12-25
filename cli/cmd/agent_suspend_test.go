// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	orchv1alpha1 "github.com/bairav-foundation/orch-engine/operator/api/v1alpha1"
)

func TestPodsLeft(t *testing.T) {
	now := metav1.NewTime(time.Now())
	one, thirty := int64(1), int64(30)
	pod := func(name string, phase corev1.PodPhase, deleted *metav1.Time, grace *int64) corev1.Pod {
		return corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, DeletionTimestamp: deleted, DeletionGracePeriodSeconds: grace},
			Status:     corev1.PodStatus{Phase: phase},
		}
	}
	left, end := podsLeft([]corev1.Pod{
		pod("running", corev1.PodRunning, nil, nil),
		pod("pending", corev1.PodPending, nil, nil),
		pod("slow-exit", corev1.PodRunning, &now, &thirty),
		pod("ending", corev1.PodRunning, &now, &one),
		pod("evicted", corev1.PodFailed, nil, nil),
		pod("ended-not-gone", corev1.PodFailed, &now, &one),
	})
	if left != 5 {
		t.Errorf("left = %d, want 5: one that's being deleted counts until it's gone, an evicted one doesn't", left)
	}
	if len(end) != 3 || end[0] != "running" || end[1] != "pending" || end[2] != "slow-exit" {
		t.Errorf("end = %v", end)
	}
}

func TestKeepSuspended(t *testing.T) {
	obj := func(spec map[string]interface{}) map[string]interface{} { return map[string]interface{}{"spec": spec} }
	next := obj(map[string]interface{}{"image": "x:2"})
	if !keepSuspended(obj(map[string]interface{}{"suspend": true}), next) {
		t.Fatal("a stopped agent must stay stopped")
	}
	if next["spec"].(map[string]interface{})["suspend"] != true {
		t.Fatal("suspend not carried over")
	}
	next = obj(map[string]interface{}{"image": "x:2"})
	if keepSuspended(obj(map[string]interface{}{"suspend": false}), next) {
		t.Fatal("a running agent isn't suspended")
	}
}

func TestStopWait(t *testing.T) {
	ok := stopCheck{confirmed: true, down: true}
	for _, c := range []struct {
		name   string
		checks []stopCheck
		waited time.Duration
		want   bool
	}{
		{"one look isn't enough", []stopCheck{ok}, 0, false},
		{"two in a row", []stopCheck{ok, ok}, 0, true},
		{"a Pod came back in between", []stopCheck{ok, {confirmed: true, down: true, left: 1}, ok}, 0, false},
		{"the operator scaled up again", []stopCheck{ok, {confirmed: true}, ok}, 0, false},
		{"the operator hasn't seen it", []stopCheck{{down: true}, {down: true}, {down: true}}, 5 * time.Second, false},
		{"the operator is down", []stopCheck{{down: true}, {down: true}}, operatorGrace, true},
		{"operator down, Deployment still up", []stopCheck{{}, {}}, time.Minute, false},
	} {
		var w stopWait
		got := false
		for _, k := range c.checks {
			got = w.done(k, c.waited)
		}
		if got != c.want {
			t.Errorf("%s: done = %v", c.name, got)
		}
	}
}

func TestOperatorConfirmed(t *testing.T) {
	a := &orchv1alpha1.Agent{}
	a.Generation, a.Spec.Suspend = 4, true
	a.Status.Phase, a.Status.ObservedGeneration = orchv1alpha1.AgentPhaseSuspended, 3
	if operatorConfirmed(a) {
		t.Error("that status is from before this change")
	}
	a.Status.ObservedGeneration = 4
	if !operatorConfirmed(a) {
		t.Error("confirmed")
	}
	a.Status.Phase = orchv1alpha1.AgentPhaseReady
	if operatorConfirmed(a) {
		t.Error("still running")
	}
}
