// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"

	orchv1alpha1 "github.com/bairav-foundation/orch-engine/operator/api/v1alpha1"
)

func tokenRef() *corev1.SecretKeySelector {
	optional := true
	return &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "model-access"}, Key: "token", Optional: &optional}
}

// hasTokenEnv reports whether a container gets env from the token Secret,
// and that a missing Secret would stop it from starting.
func hasTokenEnv(t *testing.T, c corev1.Container, env string) bool {
	t.Helper()
	for _, e := range c.Env {
		if e.Name != env {
			continue
		}
		if e.ValueFrom == nil || e.ValueFrom.SecretKeyRef == nil || e.ValueFrom.SecretKeyRef.Name != "model-access" || e.ValueFrom.SecretKeyRef.Optional != nil {
			t.Errorf("%s in %s: %+v", env, c.Name, e.ValueFrom)
		}
		return true
	}
	return false
}

func TestModelAccessToken_Proxies(t *testing.T) {
	cloud := &orchv1alpha1.Model{}
	cloud.Name, cloud.Namespace = "gpt", "default"
	cloud.Spec.Repo, cloud.Spec.Provider = "gpt-4.1-mini", orchv1alpha1.ModelProviderOpenAI
	cloud.Spec.Cloud = &orchv1alpha1.ModelCloudSpec{APIKeySecretRef: &orchv1alpha1.SecretKeyRef{Name: "k", Key: "api-key"}}
	cloud.Spec.AccessTokenSecretRef = tokenRef()
	if p := validateModel(cloud); p != "" {
		t.Fatalf("a cloud model always has the proxy: %s", p)
	}
	d := (&ModelReconciler{}).buildDeployment(cloud)
	if !hasTokenEnv(t, d.Spec.Template.Spec.Containers[0], "BAIRAV_MODEL_REQUIRE_TOKEN") {
		t.Error("the gateway must require the token")
	}

	local := &orchv1alpha1.Model{}
	local.Spec.Repo = "org/m"
	local.Spec.AccessTokenSecretRef = tokenRef()
	if p := validateModel(local); !strings.Contains(p, "dlpRef") {
		t.Errorf("nothing would check the token: %q", p)
	}
	local.Spec.DLPRef = &orchv1alpha1.LocalObjectReference{Name: "guard"}
	if p := validateModel(local); p != "" {
		t.Error(p)
	}
}

func TestModelAccessToken_Agent(t *testing.T) {
	a := agentWith("", nil)
	a.Spec.DLPRef = &orchv1alpha1.LocalObjectReference{Name: "guard"}
	deps := &resolvedWithFlag{allReady: true, resolved: resolved{
		dlp:    &resolvedDLPPolicy{name: "guard", packs: []string{"global-safe"}, defaultAction: "redact", direction: "both", auditPath: "-"},
		models: []resolvedModel{{name: "qwen", endpoint: "http://qwen.default.svc.cluster.local:8080/v1", access: tokenRef()}},
	}}
	cs := (&AgentReconciler{}).buildDeployment(a, deps).Spec.Template.Spec.Containers
	if len(cs) != 2 || !hasTokenEnv(t, cs[1], "BAIRAV_MODEL_SEND_TOKEN") {
		t.Fatal("the DLP sidecar must send the token")
	}
	if hasTokenEnv(t, cs[0], "BAIRAV_MODEL_SEND_TOKEN") {
		t.Fatal("the agent must not have it")
	}

	// Without a sidecar there's nothing to hold the token: say so, don't
	// start an agent whose every model call gets a 401.
	m := readyModel("team-b", "qwen")
	m.Spec.AccessTokenSecretRef = tokenRef()
	b := xnsAgent()
	b.Spec.ModelRefs = []orchv1alpha1.LocalObjectReference{{Name: "qwen"}}
	got, err := xnsReconciler(t, m).resolveDeps(context.Background(), b)
	if err != nil {
		t.Fatal(err)
	}
	if got.allReady || !strings.Contains(waitingMessage(got), "--dlp-policy") {
		t.Errorf("ready=%v: %s", got.allReady, waitingMessage(got))
	}
}
