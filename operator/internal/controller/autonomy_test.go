// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"encoding/json"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"

	orchv1alpha1 "github.com/bairav-foundation/orch-engine/operator/api/v1alpha1"
)

func agentWith(level orchv1alpha1.AgentAutonomy, ev *AutonomyEvidence) *orchv1alpha1.Agent {
	a := &orchv1alpha1.Agent{}
	a.Name, a.Namespace = "support-bot", "default"
	a.Spec.Image = "acme/bot:1"
	a.Spec.Autonomy = level
	if ev != nil {
		e := *ev
		if e.Image == "" {
			e.Image = a.Spec.Image // earned with this image, unless the test says otherwise
		}
		b, _ := json.Marshal(e)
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

// At L1 (with evidence) the guards stay, in approval mode, and only the
// guard gets the approver token, by Secret reference.
func TestBuildDeployment_L1ApprovalGuards(t *testing.T) {
	deps := &resolvedWithFlag{
		resolved: resolved{skills: []resolvedSkill{{name: "crm", endpoint: "http://crm.default.svc.cluster.local:8000/mcp", transport: "http"}}},
		allReady: true,
	}
	a := agentWith(orchv1alpha1.AutonomyL1, &AutonomyEvidence{Level: "L1", Pass: true, K: 3, PassAllK: 1})
	a.Spec.Approvals = &orchv1alpha1.AgentApprovals{
		ApproverSecretRef: &orchv1alpha1.SecretKeyRef{Name: "support-bot-approvers", Key: "token"},
		Timeout:           "5m",
		Webhook:           "http://ops-bot.ops.svc:8080/approvals",
	}
	d := (&AgentReconciler{}).buildDeployment(a, deps)
	cs := d.Spec.Template.Spec.Containers
	if len(cs) != 2 || cs[1].Name != "dlp-tools-crm" {
		t.Fatalf("L1 keeps the tool guard: %d containers", len(cs))
	}
	g := envAsMap(cs[1].Env)
	if g["BAIRAV_MCP_AUTONOMY"] != "L1" || g["BAIRAV_SKILL_NAME"] != "crm" ||
		g["BAIRAV_MCP_APPROVAL_TIMEOUT"] != "5m" || g["BAIRAV_MCP_APPROVAL_WEBHOOK"] != "http://ops-bot.ops.svc:8080/approvals" {
		t.Fatalf("L1 guard env: %v", g)
	}
	if g["BAIRAV_MCP_APPROVALS_LISTEN"] != ":9400" {
		t.Fatalf("approvals listener: %v", g)
	}
	var approvalsPort bool
	for _, p := range cs[1].Ports {
		if p.Name == "approvals-0" && p.ContainerPort == 9400 {
			approvalsPort = true
		}
	}
	if !approvalsPort {
		t.Fatalf("approvals port: %v", cs[1].Ports)
	}
	var tokenRef bool
	for _, e := range cs[1].Env {
		if e.Name == "BAIRAV_MCP_APPROVER_TOKEN" && e.ValueFrom != nil && e.ValueFrom.SecretKeyRef != nil &&
			e.ValueFrom.SecretKeyRef.Name == "support-bot-approvers" && e.ValueFrom.SecretKeyRef.Key == "token" && e.Value == "" {
			tokenRef = true
		}
	}
	if !tokenRef {
		t.Fatal("the approver token must come from the Secret by reference")
	}
	for _, e := range cs[0].Env {
		if strings.Contains(e.Name, "APPROVER") {
			t.Fatalf("the agent container must never get the approver token: %s", e.Name)
		}
	}
	if g["BAIRAV_DLP_ACTION"] != "audit_only" || g["BAIRAV_DLP_PACK"] != reviewPacks {
		t.Fatalf("the guard masks what a person sees and changes nothing for the tool: %v", g)
	}
	// L2 with evidence: the guard records writes for review.
	a2 := agentWith(orchv1alpha1.AutonomyL2, &AutonomyEvidence{Level: "L2", Pass: true, K: 5, PassAllK: 1})
	cs = (&AgentReconciler{}).buildDeployment(a2, deps).Spec.Template.Spec.Containers
	if len(cs) != 2 || envAsMap(cs[1].Env)["BAIRAV_MCP_AUTONOMY"] != "L2" {
		t.Fatalf("L2 with evidence: %d containers", len(cs))
	}
	// L3: nothing to hold, so no guard.
	a3 := agentWith(orchv1alpha1.AutonomyL3, &AutonomyEvidence{Level: "L3", Pass: true, K: 10, PassAllK: 1})
	if n := len((&AgentReconciler{}).buildDeployment(a3, deps).Spec.Template.Spec.Containers); n != 1 {
		t.Fatalf("L3 with evidence: %d containers", n)
	}
}

// spec.budget reaches the agent's DLP sidecars as env; no budget, no env.
func TestBuildDLPSidecar_Budget(t *testing.T) {
	pol := &resolvedDLPPolicy{name: "guard", packs: []string{"global-safe"}, defaultAction: "redact", direction: "both", auditPath: "-"}
	m := resolvedModel{name: "qwen", endpoint: "http://qwen.default.svc.cluster.local:8080/v1"}
	a := agentWith(orchv1alpha1.AutonomyL3, nil)
	c := buildDLPSidecar(a, pol, m, 9100)
	for _, e := range c.Env {
		if strings.HasPrefix(e.Name, "BAIRAV_DLP_BUDGET") {
			t.Fatalf("no budget set, but got %s", e.Name)
		}
	}
	a.Spec.Budget = &orchv1alpha1.AgentBudget{RequestsPerMinute: 30, TokensPerDay: 200000}
	env := envAsMap(buildDLPSidecar(a, pol, m, 9100).Env)
	if env["BAIRAV_DLP_BUDGET_RPM"] != "30" || env["BAIRAV_DLP_BUDGET_TOKENS_PER_DAY"] != "200000" {
		t.Fatalf("budget env: %v", env)
	}
}

// Evidence counts for the agent it was earned with, not for its name.
func TestEvidenceIsForWhatWasTested(t *testing.T) {
	ev := &AutonomyEvidence{Level: "L1", Pass: true, K: 3, PassAllK: 1, Image: "acme/bot:1",
		Models: []string{"shared/qwen"}, Skills: []string{"default/crm", "default/echo"}}
	fresh := func() *orchv1alpha1.Agent {
		a := agentWith(orchv1alpha1.AutonomyL1, ev)
		a.Spec.ModelRefs = []orchv1alpha1.LocalObjectReference{{Name: "qwen", Namespace: "shared"}}
		a.Spec.SkillRefs = []orchv1alpha1.LocalObjectReference{{Name: "echo"}, {Name: "crm"}} // order doesn't matter
		return a
	}
	if eff, why := effectiveAutonomy(fresh()); eff != orchv1alpha1.AutonomyL1 {
		t.Fatalf("unchanged agent: %s %s", eff, why)
	}
	for name, change := range map[string]func(*orchv1alpha1.Agent){
		"image": func(a *orchv1alpha1.Agent) { a.Spec.Image = "acme/bot:2" },
		"model": func(a *orchv1alpha1.Agent) { a.Spec.ModelRefs[0].Name = "other" },
		"skill": func(a *orchv1alpha1.Agent) {
			a.Spec.SkillRefs = append(a.Spec.SkillRefs, orchv1alpha1.LocalObjectReference{Name: "shell"})
		},
	} {
		a := fresh()
		change(a)
		eff, why := effectiveAutonomy(a)
		if eff != orchv1alpha1.AutonomyL0 || !strings.Contains(why, "earned with") || !strings.Contains(why, "bairav agent promote") {
			t.Errorf("changed %s: %s %q", name, eff, why)
		}
	}
	noImage := agentWith(orchv1alpha1.AutonomyL1, nil)
	noImage.Annotations = map[string]string{AutonomyEvidenceAnnotation: `{"level":"L1","pass":true}`}
	if eff, _ := effectiveAutonomy(noImage); eff != orchv1alpha1.AutonomyL0 {
		t.Error("evidence that doesn't say what was tested doesn't count")
	}
}

// A Skill with an access token: its proxy demands it, the agent's guard has
// it, and the agent container never does, at every level.
func TestSkillAccessToken(t *testing.T) {
	ref := &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "crm-access"}, Key: "token"}
	yes := true
	ref.Optional = &yes // must not weaken the check
	s := &orchv1alpha1.Skill{}
	s.Name, s.Namespace = "crm", "default"
	s.Spec.Image, s.Spec.AccessTokenSecretRef = "acme/crm:1", ref
	if validateSkill(s) == "" {
		t.Fatal("an image Skill without DLP has nothing to check the token")
	}
	s.Spec.DLPRef = &orchv1alpha1.LocalObjectReference{Name: "guard"}
	if p := validateSkill(s); p != "" {
		t.Fatal(p)
	}
	tokenIn := func(c corev1.Container, name string) *corev1.SecretKeySelector {
		for _, e := range c.Env {
			if e.Name == name && e.ValueFrom != nil {
				return e.ValueFrom.SecretKeyRef
			}
		}
		return nil
	}
	d := (&SkillReconciler{}).buildDeployment(s)
	withSkillDLP(d, observeOnlyPolicy(), s)
	cs := d.Spec.Template.Spec.Containers
	if r := tokenIn(cs[1], "BAIRAV_SKILL_REQUIRE_TOKEN"); r == nil || r.Name != "crm-access" || r.Optional != nil {
		t.Fatalf("the Skill's proxy must require the token: %+v", r)
	}
	if tokenIn(cs[0], "BAIRAV_SKILL_REQUIRE_TOKEN") != nil {
		t.Fatal("the MCP server itself doesn't need it")
	}

	deps := &resolvedWithFlag{allReady: true, resolved: resolved{skills: []resolvedSkill{
		{name: "crm", endpoint: "http://crm.default.svc.cluster.local:3000", transport: "sse", access: ref},
		{name: "echo", endpoint: "http://echo.default.svc.cluster.local:3000", transport: "sse"},
	}}}
	pass := func(l orchv1alpha1.AgentAutonomy) *AutonomyEvidence {
		return &AutonomyEvidence{Level: l, Pass: true, K: 10, PassAllK: 1}
	}
	for level, guards := range map[orchv1alpha1.AgentAutonomy]int{"": 1, "L0": 2, "L1": 2, "L2": 2, "L3": 1} {
		a := agentWith(level, pass(level))
		cs := (&AgentReconciler{}).buildDeployment(a, deps).Spec.Template.Spec.Containers
		if len(cs) != 1+guards {
			t.Errorf("%q: %d guards, want %d", level, len(cs)-1, guards)
			continue
		}
		if r := tokenIn(cs[1], "BAIRAV_SKILL_SEND_TOKEN"); r == nil || r.Name != "crm-access" || r.Optional != nil {
			t.Errorf("%q: the guard needs the token: %+v", level, r)
		}
		if envAsMap(cs[1].Env)["BAIRAV_AGENT_ID"] != "default/support-bot" {
			t.Errorf("%q: guard doesn't say who it speaks for", level)
		}
		if got := envAsMap(cs[0].Env)["BAIRAV_SKILL_CRM_ENDPOINT"]; got != "http://127.0.0.1:9300" {
			t.Errorf("%q: the agent should call the guard, not %s", level, got)
		}
		for _, e := range cs[0].Env {
			if e.ValueFrom != nil {
				t.Errorf("%q: the agent container got a Secret: %s", level, e.Name)
			}
		}
	}
}
