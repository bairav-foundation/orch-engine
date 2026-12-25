// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"reflect"
	"testing"

	orchv1alpha1 "github.com/bairav-foundation/orch-engine/operator/api/v1alpha1"
)

func TestApplyToolRules(t *testing.T) {
	type rules = []orchv1alpha1.AgentToolRules
	old := rules{{Skill: "crm", Deny: []string{"delete_*"}, Approve: []string{"refund"}}}
	for _, c := range []struct {
		name  string
		given map[string][]string
		want  rules
	}{
		{"nothing given keeps them", nil, old},
		{"one flag leaves the others", map[string][]string{"tool-approve": {"crm:refund_*, send_email", "crm:refund_*"}},
			rules{{Skill: "crm", Deny: []string{"delete_*"}, Approve: []string{"refund_*", "send_email"}}}},
		{"a condition", map[string][]string{"tool-approve": {"crm:refund(amount > 50),mail(to != *@acme.com)"}},
			rules{{Skill: "crm", Deny: []string{"delete_*"}, Approve: []string{"refund(amount > 50)", "mail(to != *@acme.com)"}}}},
		{"from outside", map[string][]string{"tool-outside": {"mail:read_*"}}, rules{old[0], {Skill: "mail", Outside: []string{"read_*"}}}},
		{"empty clears one list", map[string][]string{"tool-deny": {""}}, rules{{Skill: "crm", Approve: []string{"refund"}}}},
		{"all cleared", map[string][]string{"tool-deny": {""}, "tool-approve": {""}}, nil},
		{"another Skill", map[string][]string{"tool-allow": {"mail:read"}}, rules{old[0], {Skill: "mail", Allow: []string{"read"}}}},
	} {
		got, err := applyToolRules(old, c.given)
		if err != nil || len(got) != len(c.want) {
			t.Errorf("%s: %+v, %v", c.name, got, err)
			continue
		}
		for i := range got {
			for _, f := range toolRuleFlags {
				g, w := *ruleList(&got[i], f), *ruleList(&c.want[i], f)
				if got[i].Skill != c.want[i].Skill || len(g) != len(w) || (len(w) > 0 && !reflect.DeepEqual(g, w)) {
					t.Errorf("%s: %+v, want %+v", c.name, got, c.want)
				}
			}
		}
	}
	for _, bad := range []string{"delete_*", ":x", "crm:", "crm:a,,b"} {
		if _, err := applyToolRules(nil, map[string][]string{"tool-deny": {bad}}); err == nil {
			t.Errorf("%q should be an error", bad)
		}
	}
	if old[0].Approve[0] != "refund" {
		t.Error("the live rules were changed in place")
	}
}

func TestCheckToolRules(t *testing.T) {
	spec := orchv1alpha1.AgentSpec{
		SkillRefs: []orchv1alpha1.LocalObjectReference{{Name: "crm", Namespace: "team-a"}},
		Tools:     []orchv1alpha1.AgentToolRules{{Skill: "crm", Deny: []string{"x"}}},
	}
	if err := checkToolRules(spec); err != nil {
		t.Error(err)
	}
	spec.Tools[0].Deny = []string{"refund(amount > lots)"}
	if err := checkToolRules(spec); err == nil {
		t.Error("a rule that can't be read should be refused before it reaches the cluster")
	}
	spec.Tools[0].Deny = nil
	spec.Tools[0].Skill = "crn"
	if err := checkToolRules(spec); err == nil {
		t.Error("a rule for a Skill the agent doesn't have should be refused")
	}
}
