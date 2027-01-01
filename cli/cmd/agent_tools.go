// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"fmt"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	orchv1alpha1 "github.com/bairav-foundation/orch-engine/operator/api/v1alpha1"

	"github.com/bairav-foundation/orch-engine/cli/internal/dlp"
)

// toolRuleFlags are the per-tool rule flags, each repeatable: SKILL:TOOL[,TOOL].
var toolRuleFlags = []string{"tool-allow", "tool-approve", "tool-deny", "tool-outside"}

func addToolRuleFlags(cmd *cobra.Command) {
	cmd.Flags().StringArray("tool-deny", nil,
		"k8s target: tools the agent never sees and may not call, as SKILL:TOOL[,TOOL...]; * matches anything, e.g. crm:delete_*; takes the same conditions as --tool-approve (repeatable)")
	cmd.Flags().StringArray("tool-approve", nil,
		"k8s target: tools whose calls wait for a person at any autonomy level, as SKILL:TOOL[,TOOL...]; a condition narrows it: 'crm:refund_order(amount > 50)' for one call, 'crm:refund_order(sum amount > 500/day)' or 'mail:send_email(count > 100/hour)' over time; needs --approver-secret (repeatable)")
	cmd.Flags().StringArray("tool-allow", nil,
		"k8s target: the only tools the agent gets from a Skill, as SKILL:TOOL[,TOOL...] (repeatable)")
	cmd.Flags().StringArray("tool-outside", nil,
		"k8s target: tools whose results come from people you don't know, as SKILL:TOOL[,TOOL...], e.g. mail:read_*; after a call to one, the agent's actions wait for a person for 30 minutes (repeatable)")
	cmd.Flags().String("on-injection", "",
		"k8s target: when a tool result looks like orders to the agent: log (record it) | ask (and its actions wait for a person for 30 minutes); needs --approver-secret for ask")
	cmd.Flags().Int32("max-refusals", 0,
		"k8s target: cut the agent off from a Skill after this many refused tool calls in 10 minutes, until suspend + resume (0 = never)")
}

// ruleList is the list of r that a flag sets.
func ruleList(r *orchv1alpha1.AgentToolRules, flag string) *[]string {
	switch flag {
	case "tool-allow":
		return &r.Allow
	case "tool-approve":
		return &r.Approve
	case "tool-outside":
		return &r.Outside
	default:
		return &r.Deny
	}
}

// applyToolRules returns old with the lists of every given flag replaced.
// Flags not given keep what the agent has; a flag given as "" clears its list.
func applyToolRules(old []orchv1alpha1.AgentToolRules, given map[string][]string) ([]orchv1alpha1.AgentToolRules, error) {
	rules := make([]orchv1alpha1.AgentToolRules, len(old))
	for i := range old {
		old[i].DeepCopyInto(&rules[i])
	}
	for _, flag := range toolRuleFlags {
		vals, ok := given[flag]
		if !ok {
			continue
		}
		for i := range rules {
			*ruleList(&rules[i], flag) = nil
		}
		for _, v := range vals {
			if strings.TrimSpace(v) == "" {
				continue
			}
			skill, tools, ok := strings.Cut(v, ":")
			skill = strings.TrimSpace(skill)
			if !ok || skill == "" {
				return nil, fmt.Errorf("--%s wants SKILL:TOOL[,TOOL...], got %q", flag, v)
			}
			i := slices.IndexFunc(rules, func(r orchv1alpha1.AgentToolRules) bool { return r.Skill == skill })
			if i < 0 {
				rules = append(rules, orchv1alpha1.AgentToolRules{Skill: skill})
				i = len(rules) - 1
			}
			list := ruleList(&rules[i], flag)
			for _, tool := range strings.Split(tools, ",") {
				if tool = strings.TrimSpace(tool); tool == "" {
					return nil, fmt.Errorf("--%s %q names no tool", flag, v)
				}
				if !slices.Contains(*list, tool) {
					*list = append(*list, tool)
				}
			}
		}
	}
	rules = slices.DeleteFunc(rules, func(r orchv1alpha1.AgentToolRules) bool {
		return len(r.Allow)+len(r.Approve)+len(r.Deny)+len(r.Outside) == 0
	})
	if len(rules) == 0 {
		return nil, nil
	}
	return rules, nil
}

// toolRulesFromFlags sets spec.tools and spec.maxRefusals from the flags,
// keeping what old has for the ones not given.
func toolRulesFromFlags(cmd *cobra.Command, spec *orchv1alpha1.AgentSpec, old orchv1alpha1.AgentSpec) error {
	given := map[string][]string{}
	for _, f := range toolRuleFlags {
		if cmd.Flags().Changed(f) {
			given[f], _ = cmd.Flags().GetStringArray(f)
		}
	}
	rules, err := applyToolRules(old.Tools, given)
	if err != nil {
		return err
	}
	spec.Tools = rules
	spec.MaxRefusals = old.MaxRefusals
	if cmd.Flags().Changed("max-refusals") {
		spec.MaxRefusals, _ = cmd.Flags().GetInt32("max-refusals")
		if spec.MaxRefusals < 0 {
			return fmt.Errorf("--max-refusals can't be negative")
		}
	}
	spec.OnInjection = old.OnInjection
	if cmd.Flags().Changed("on-injection") {
		switch v, _ := cmd.Flags().GetString("on-injection"); v {
		case "", dlp.InjectionLog, dlp.InjectionAsk:
			spec.OnInjection = v
		default:
			return fmt.Errorf("--on-injection %q: use log or ask", v)
		}
	}
	return checkToolRules(*spec)
}

// checkToolRules catches a rule that can't be read, and one for a Skill the agent doesn't have: most
// likely a typo, and the tool it was meant for would stay open.
func checkToolRules(spec orchv1alpha1.AgentSpec) error {
	for _, r := range spec.Tools {
		if err := dlp.CheckToolRules(r.Allow, r.Approve, r.Deny, r.Outside); err != nil {
			return err
		}
		if !slices.ContainsFunc(spec.SkillRefs, func(ref orchv1alpha1.LocalObjectReference) bool { return ref.Name == r.Skill }) {
			return fmt.Errorf("tool rules for Skill %q, but the agent doesn't use it (its Skills come from --skill; name it without the namespace)", r.Skill)
		}
	}
	return nil
}

// asksPerson reports whether calls to a Skill can wait for a person, or be
// recorded for one: at L1 and L2, by an approve rule, or on alert.
func asksPerson(a *orchv1alpha1.Agent, skill string) bool {
	if l := a.Status.Autonomy; l == orchv1alpha1.AutonomyL1 || l == orchv1alpha1.AutonomyL2 {
		return true
	}
	if a.GoesOnAlert() && a.Status.Autonomy != orchv1alpha1.AutonomyL0 {
		return true
	}
	r := a.ToolRules(skill)
	return r != nil && len(r.Approve) > 0
}
