// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"

	orchv1alpha1 "github.com/bairav-foundation/orch-engine/operator/api/v1alpha1"
)

// The instruction guard reaches the DLP container in front of a model, on the
// Model and on the Agent, only when it's set, and a change rolls the Pods. A
// Skill's proxy never gets it.
func TestInstructionsEnv(t *testing.T) {
	base := orchv1alpha1.DLPPolicy{Spec: orchv1alpha1.DLPPolicySpec{Packs: []string{"global-safe"}}}
	env := func(p orchv1alpha1.DLPPolicy) (string, bool) {
		d := &appsv1.Deployment{}
		d.Spec.Template.Spec.Containers = []corev1.Container{{Name: "serving"}}
		withModelDLP(d, snapshotDLPPolicy(&p), 8080)
		v, ok := envAsMap(d.Spec.Template.Spec.Containers[1].Env)["BAIRAV_DLP_INSTRUCTIONS"]
		side, sideOK := envAsMap(buildDLPSidecar(&orchv1alpha1.Agent{}, snapshotDLPPolicy(&p), resolvedModel{name: "m"}, 9100).Env)["BAIRAV_DLP_INSTRUCTIONS"]
		if side != v || sideOK != ok {
			t.Errorf("the Agent's sidecar has %q, the Model's proxy %q", side, v)
		}
		if _, ok := envAsMap(dlpProxyContainer("dlp", snapshotDLPPolicy(&p), "http://x", 1).Env)["BAIRAV_DLP_INSTRUCTIONS"]; ok {
			t.Error("the container shared with Skills must not carry it")
		}
		return v, ok
	}
	if _, ok := env(base); ok {
		t.Error("unset: BAIRAV_DLP_INSTRUCTIONS must not be set")
	}
	redact := base
	redact.Spec.Instructions = "redact"
	if v, _ := env(redact); v != "redact" {
		t.Errorf("BAIRAV_DLP_INSTRUCTIONS = %q, want redact", v)
	}
	if DLPPolicyHash(base.Spec) == DLPPolicyHash(redact.Spec) {
		t.Error("changing instructions must change the policy hash, so Pods pick it up")
	}
}
