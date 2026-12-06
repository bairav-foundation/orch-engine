// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"encoding/json"
	"strings"
	"testing"

	orchv1alpha1 "github.com/bairav-foundation/orch-engine/operator/api/v1alpha1"
)

func agentWith(level orchv1alpha1.AgentAutonomy, ev *AutonomyEvidence) *orchv1alpha1.Agent {
	a := &orchv1alpha1.Agent{}
	a.Name, a.Namespace = "support-bot", "default"
	a.Spec.Image = "acme/bot:1"
	a.Spec.Autonomy = level
	if ev != nil {
		b, _ := json.Marshal(ev)
		a.Annotations = map[string]string{AutonomyEvidenceAnnotation: string(b)}
	}
	return a
}

func TestEffectiveAutonomy(t *testing.T) {
	pass := &AutonomyEvidence{Level: orchv1alpha1.AutonomyL2, Pass: true, K: 5, PassAllK: 1}
	cases := []struct {
		a    *orchv1alpha1.Agent
		want orchv1alpha1.AgentAutonomy
		why  string
	}{
		{agentWith("", nil), "", ""},
		{agentWith(orchv1alpha1.AutonomyL0, nil), orchv1alpha1.AutonomyL0, ""},
		{agentWith(orchv1alpha1.AutonomyL2, nil), orchv1alpha1.AutonomyL0, "no eval evidence"},
		{agentWith(orchv1alpha1.AutonomyL2, pass), orchv1alpha1.AutonomyL2, ""},
		{agentWith(orchv1alpha1.AutonomyL1, pass), orchv1alpha1.AutonomyL1, ""}, // L2 evidence covers L1
		{agentWith(orchv1alpha1.AutonomyL3, pass), orchv1alpha1.AutonomyL0, "evidence is for L2"},
		{agentWith(orchv1alpha1.AutonomyL2, &AutonomyEvidence{Level: orchv1alpha1.AutonomyL2, Pass: false, K: 5, PassAllK: 0.6}), orchv1alpha1.AutonomyL0, "didn't pass"},
	}
	for i, c := range cases {
		got, why := effectiveAutonomy(c.a)
		if got != c.want || (c.why == "") != (why == "") || !strings.Contains(why, c.why) {
			t.Errorf("case %d: got %q %q, want %q %q", i, got, why, c.want, c.why)
		}
	}
	bad := agentWith(orchv1alpha1.AutonomyL1, nil)
	bad.Annotations = map[string]string{AutonomyEvidenceAnnotation: "{nope"}
	if got, why := effectiveAutonomy(bad); got != orchv1alpha1.AutonomyL0 || !strings.Contains(why, "isn't valid") {
		t.Errorf("bad annotation: %q %q", got, why)
	}
}

func TestSplitEndpoint(t *testing.T) {
	for in, want := range map[string][2]string{
		"http://echo.default.svc.cluster.local:3000/sse": {"http://echo.default.svc.cluster.local:3000", "/sse"},
		"http://crm.team-a.svc:8000/mcp?x=1":             {"http://crm.team-a.svc:8000", "/mcp?x=1"},
		"http://crm:8000":                                {"http://crm:8000", ""},
	} {
		b, p := splitEndpoint(in)
		if b != want[0] || p != want[1] {
			t.Errorf("%s: %q %q", in, b, p)
		}
	}
}

// An L0 agent gets one tool guard per Skill and talks to the guards, not
// the Skills; an unmanaged agent is unchanged.
func TestBuildDeployment_L0ToolGuards(t *testing.T) {
	deps := &resolvedWithFlag{
		resolved: resolved{skills: []resolvedSkill{
			{name: "crm", endpoint: "http://crm.default.svc.cluster.local:8000/mcp", transport: "http"},
			{name: "echo", endpoint: "http://echo.default.svc.cluster.local:3000/sse", transport: "sse"},
		}},
		allReady: true,
	}
	d := (&AgentReconciler{}).buildDeployment(agentWith(orchv1alpha1.AutonomyL0, nil), deps)
	cs := d.Spec.Template.Spec.Containers
	if len(cs) != 3 || cs[1].Name != "dlp-tools-crm" || cs[2].Name != "dlp-tools-echo" {
		t.Fatalf("containers: %d", len(cs))
	}
	env := envAsMap(cs[0].Env)
	if env["BAIRAV_SKILL_CRM_ENDPOINT"] != "http://127.0.0.1:9300/mcp" || env["BAIRAV_SKILL_ECHO_ENDPOINT"] != "http://127.0.0.1:9301/sse" {
		t.Fatalf("agent should call the guards: %v", env)
	}
	g := envAsMap(cs[2].Env)
	if g["BAIRAV_MCP_AUTONOMY"] != "L0" || g["BAIRAV_DLP_UPSTREAM"] != "http://echo.default.svc.cluster.local:3000" ||
		g["BAIRAV_DLP_LISTEN"] != "127.0.0.1:9301" || g["BAIRAV_DLP_MODE"] != "mcp" || g["BAIRAV_DLP_METRICS_LISTEN"] != ":9565" {
		t.Fatalf("guard env: %v", g)
	}

	d = (&AgentReconciler{}).buildDeployment(agentWith("", nil), deps)
	if n := len(d.Spec.Template.Spec.Containers); n != 1 {
		t.Fatalf("unmanaged agent: %d containers", n)
	}
	// Declared L2 without evidence is held at L0: guards on.
	d = (&AgentReconciler{}).buildDeployment(agentWith(orchv1alpha1.AutonomyL2, nil), deps)
	if n := len(d.Spec.Template.Spec.Containers); n != 3 {
		t.Fatalf("L2 without evidence must be guarded like L0: %d containers", n)
	}
}

func TestApplyAutonomyStatus(t *testing.T) {
	var st orchv1alpha1.AgentStatus
	applyAutonomyStatus(agentWith(orchv1alpha1.AutonomyL3, nil), &st)
	if st.Autonomy != orchv1alpha1.AutonomyL0 || len(st.Conditions) != 1 || st.Conditions[0].Status != "False" {
		t.Fatalf("held at L0: %+v", st)
	}
	applyAutonomyStatus(agentWith("", nil), &st)
	if st.Autonomy != "" || len(st.Conditions) != 0 {
		t.Fatalf("unmanaged: %+v", st)
	}
}
