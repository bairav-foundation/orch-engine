// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	orchv1alpha1 "github.com/bairav-foundation/orch-engine/operator/api/v1alpha1"
)

// spec.tools puts a guard in front of the Skill it names, also at a level
// that has none, and opens the approval API only when a rule needs it.
func TestToolRules_Guard(t *testing.T) {
	deps := &resolvedWithFlag{
		resolved: resolved{skills: []resolvedSkill{
			{name: "crm", endpoint: "http://crm.default.svc.cluster.local:8000/mcp", transport: "http"},
			{name: "mail", endpoint: "http://mail.default.svc.cluster.local:8000/mcp", transport: "http"},
		}},
		allReady: true,
	}
	for _, level := range []orchv1alpha1.AgentAutonomy{"", orchv1alpha1.AutonomyL3} {
		a := agentWith(level, &AutonomyEvidence{Level: "L3", Pass: true, K: 10, PassAllK: 1})
		a.Spec.Tools = []orchv1alpha1.AgentToolRules{{Skill: "mail", Deny: []string{"delete_*"}}}
		a.Spec.MaxRefusals = 5
		cs := (&AgentReconciler{}).buildDeployment(a, deps).Spec.Template.Spec.Containers
		if len(cs) != 2 || cs[1].Name != "dlp-tools-mail" {
			t.Fatalf("%q: want a guard for mail only, got %d containers", level, len(cs))
		}
		agent, g := envAsMap(cs[0].Env), envAsMap(cs[1].Env)
		if !strings.HasPrefix(agent["BAIRAV_SKILL_MAIL_ENDPOINT"], "http://127.0.0.1:9301") || strings.Contains(agent["BAIRAV_SKILL_CRM_ENDPOINT"], "127.0.0.1") {
			t.Errorf("%q: endpoints: %v", level, agent)
		}
		var rules map[string][]string
		if err := json.Unmarshal([]byte(g["BAIRAV_MCP_TOOL_RULES"]), &rules); err != nil || len(rules["deny"]) != 1 || rules["deny"][0] != "delete_*" {
			t.Errorf("%q: rules: %q", level, g["BAIRAV_MCP_TOOL_RULES"])
		}
		if g["BAIRAV_MCP_MAX_REFUSALS"] != "5" || g["BAIRAV_MCP_APPROVALS_LISTEN"] != "" {
			t.Errorf("%q: env: %v", level, g)
		}

		a.Spec.Tools[0].Approve = []string{"send_*"}
		cs = (&AgentReconciler{}).buildDeployment(a, deps).Spec.Template.Spec.Containers
		if g = envAsMap(cs[1].Env); g["BAIRAV_MCP_APPROVALS_LISTEN"] != ":9401" || g["BAIRAV_DLP_PACK"] != reviewPacks {
			t.Errorf("%q: an approve rule needs the approval API: %v", level, g)
		}
	}
}

// A rule for a Skill the agent doesn't have is a typo that leaves a tool open.
func TestToolRules_UnknownSkillHoldsRollout(t *testing.T) {
	a := agentWith(orchv1alpha1.AutonomyL0, nil)
	a.Spec.SkillRefs = nil
	a.Spec.Tools = []orchv1alpha1.AgentToolRules{{Skill: "crn", Deny: []string{"delete_*"}}}
	deps, err := xnsReconciler(t).resolveDeps(context.Background(), a)
	if err != nil {
		t.Fatal(err)
	}
	if deps.allReady || !strings.Contains(waitingMessage(deps), `"crn"`) {
		t.Errorf("ready=%v: %s", deps.allReady, waitingMessage(deps))
	}
}

// An alert has to reach every Skill's guard, so all of them get one, and
// each knows the others.
func TestAlerts_EveryGuardKnowsTheOthers(t *testing.T) {
	deps := &resolvedWithFlag{allReady: true, resolved: resolved{skills: []resolvedSkill{
		{name: "mail", endpoint: "http://mail:8000/mcp"}, {name: "bank", endpoint: "http://bank:8000/mcp"}, {name: "crm", endpoint: "http://crm:8000/mcp"}}}}
	ev := &AutonomyEvidence{Level: "L3", Pass: true, K: 10, PassAllK: 1}
	for name, set := range map[string]func(*orchv1alpha1.Agent){
		"onInjection ask": func(a *orchv1alpha1.Agent) { a.Spec.OnInjection = "ask" },
		"outside tool": func(a *orchv1alpha1.Agent) {
			a.Spec.Tools = []orchv1alpha1.AgentToolRules{{Skill: "mail", Outside: []string{"read_*"}}}
		},
	} {
		a := agentWith(orchv1alpha1.AutonomyL3, ev)
		set(a)
		cs := (&AgentReconciler{}).buildDeployment(a, deps).Spec.Template.Spec.Containers
		if len(cs) != 4 {
			t.Fatalf("%s: %d containers, want the agent and three guards", name, len(cs))
		}
		g := envAsMap(cs[2].Env) // bank
		if g["BAIRAV_MCP_ALERT_PEERS"] != "http://127.0.0.1:9300,http://127.0.0.1:9302" || g["BAIRAV_MCP_APPROVALS_LISTEN"] != ":9401" {
			t.Errorf("%s: bank guard: %v", name, g)
		}
	}
	a := agentWith(orchv1alpha1.AutonomyL3, ev)
	a.Spec.OnInjection = "log"
	cs := (&AgentReconciler{}).buildDeployment(a, deps).Spec.Template.Spec.Containers
	if g := envAsMap(cs[1].Env); len(cs) != 4 || g["BAIRAV_MCP_ON_INJECTION"] != "log" || g["BAIRAV_MCP_ALERT_PEERS"] != "" || g["BAIRAV_MCP_APPROVALS_LISTEN"] != "" {
		t.Errorf("log only looks: %d containers, %v", len(cs), g)
	}
	a.Spec.OnInjection = ""
	if n := len((&AgentReconciler{}).buildDeployment(a, deps).Spec.Template.Spec.Containers); n != 1 {
		t.Errorf("off: %d containers", n)
	}
}
