// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package blueprint

// Secure-by-default checks. An error stops a deploy; a warning is printed.
// Each finding names the OWASP Top 10 for Agentic Applications risk it
// guards against, so a reviewer can see why the rule exists.

import (
	"fmt"
	"net"
	"regexp"
	"strings"
)

// Finding is one lint result.
type Finding struct {
	Error bool   // false = warning
	Field string // e.g. "spec.agent.autonomy"
	Msg   string
	ASI   string // OWASP agentic ID, when one applies
}

func (f Finding) String() string {
	lvl := "warning"
	if f.Error {
		lvl = "error"
	}
	s := fmt.Sprintf("%s: %s: %s", lvl, f.Field, f.Msg)
	if f.ASI != "" {
		s += " [" + f.ASI + "]"
	}
	return s
}

// HasErrors reports whether any finding is an error.
func HasErrors(fs []Finding) bool {
	for _, f := range fs {
		if f.Error {
			return true
		}
	}
	return false
}

var dnsLabelRe = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

var (
	riskTiers   = map[string]int{"low": 0, "medium": 1, "high": 2}
	autonomies  = map[string]int{"L0": 0, "L1": 1, "L2": 2, "L3": 3}
	actions     = map[string]bool{"redact": true, "block": true, "audit": true}
	directions  = map[string]bool{"request": true, "response": true, "both": true}
	attachModes = map[string]bool{"": true, "audit": true, "block": true, "scan": true, "redact": true}
	transports  = map[string]bool{"sse": true, "http": true}
)

// Lint checks a rendered blueprint.
func Lint(bp *Blueprint) []Finding {
	var fs []Finding
	errf := func(field, asi, f string, a ...any) {
		fs = append(fs, Finding{Error: true, Field: field, Msg: fmt.Sprintf(f, a...), ASI: asi})
	}
	warnf := func(field, asi, f string, a ...any) {
		fs = append(fs, Finding{Field: field, Msg: fmt.Sprintf(f, a...), ASI: asi})
	}
	s := bp.Spec
	ag := s.Agent

	// Shape.
	names := map[string]string{}
	checkName := func(field, n string) {
		if !dnsLabelRe.MatchString(n) || len(n) > 50 {
			errf(field, "", "%q must be a lowercase DNS name (a-z, 0-9, -), at most 50 characters", n)
		}
	}
	checkName("name", bp.Name)
	checkName("spec.namespace", s.Namespace)
	checkName("spec.agent.name", ag.Name)
	if ag.Image == "" {
		errf("spec.agent.image", "", "the agent image is required (bring your own agent)")
	}
	if ag.Port < 1 || ag.Port > 65535 {
		errf("spec.agent.port", "", "%d must be 1-65535", ag.Port)
	}
	tier, okTier := riskTiers[ag.RiskTier]
	if !okTier {
		errf("spec.agent.riskTier", "", "%q: use low, medium or high", ag.RiskTier)
	}
	level, okLevel := autonomies[ag.Autonomy]
	if !okLevel {
		errf("spec.agent.autonomy", "", "%q: use L0, L1, L2 or L3", ag.Autonomy)
	}
	if len(s.Models) == 0 {
		errf("spec.models", "", "an agent needs at least one model")
	}
	for i, m := range s.Models {
		f := fmt.Sprintf("spec.models[%d]", i)
		checkName(f+".name", m.Name)
		if m.Repo == "" {
			errf(f+".repo", "", "the Hugging Face repo is required")
		}
		if prev, dup := names["model/"+m.Name]; dup {
			errf(f+".name", "", "duplicate model name (also %s)", prev)
		}
		names["model/"+m.Name] = f
	}
	for i, sk := range s.Skills {
		f := fmt.Sprintf("spec.skills[%d]", i)
		checkName(f+".name", sk.Name)
		if (sk.Image == "") == (sk.URL == "") {
			errf(f, "", "set exactly one of image (run the MCP server here) or url (a remote MCP server)")
		}
		if sk.URL != "" && !strings.HasPrefix(sk.URL, "https://") && !strings.HasPrefix(sk.URL, "http://") {
			errf(f+".url", "", "%q must be an http(s) URL", sk.URL)
		}
		if sk.URL != "" && strings.HasPrefix(sk.URL, "http://") {
			warnf(f+".url", "ASI04", "a remote MCP server over plain http: tool traffic and its token travel unencrypted")
		}
		if !transports[sk.Transport] {
			errf(f+".transport", "", "%q: use sse or http", sk.Transport)
		}
		if prev, dup := names["skill/"+sk.Name]; dup {
			errf(f+".name", "", "duplicate skill name (also %s)", prev)
		}
		names["skill/"+sk.Name] = f
	}
	if s.DLP != nil {
		checkName("spec.dlp.name", s.DLP.Name)
		if !actions[s.DLP.DefaultAction] {
			errf("spec.dlp.defaultAction", "", "%q: use redact, block or audit", s.DLP.DefaultAction)
		}
		if !directions[s.DLP.Direction] {
			errf("spec.dlp.direction", "", "%q: use request, response or both", s.DLP.Direction)
		}
		if !attachModes[s.DLP.Attachments] {
			errf("spec.dlp.attachments", "", "%q: use audit, block, scan or redact", s.DLP.Attachments)
		}
		if len(s.DLP.Packs) == 0 && len(s.DLP.CustomRules) == 0 {
			errf("spec.dlp", "", "a DLP policy needs packs or customRules")
		}
		for i, r := range s.DLP.CustomRules {
			f := fmt.Sprintf("spec.dlp.customRules[%d]", i)
			if _, err := regexp.Compile(r.Regex); err != nil || r.Regex == "" {
				errf(f+".regex", "", "%q isn't a valid regular expression", r.Regex)
			}
			if r.Action != "" && !actions[r.Action] {
				errf(f+".action", "", "%q: use redact, block or audit", r.Action)
			}
		}
	}
	if eg := ag.Egress; eg != nil {
		if eg.Mode != "restricted" && eg.Mode != "open" {
			errf("spec.agent.egress.mode", "", "%q: use restricted or open", eg.Mode)
		}
		for i, r := range eg.Allow {
			if _, _, err := net.ParseCIDR(r.CIDR); err != nil {
				errf(fmt.Sprintf("spec.agent.egress.allow[%d].cidr", i), "", "%q isn't a CIDR", r.CIDR)
			}
			if r.CIDR == "0.0.0.0/0" {
				warnf(fmt.Sprintf("spec.agent.egress.allow[%d].cidr", i), "ASI01", "0.0.0.0/0 allows everywhere: restricted egress no longer limits exfiltration")
			}
		}
	}
	if !okTier || !okLevel {
		return fs
	}

	// Secure by default.
	restricted := ag.Egress != nil && ag.Egress.Mode == "restricted"
	readsAttachments := s.DLP != nil && (s.DLP.Attachments == "scan" || s.DLP.Attachments == "redact" || s.DLP.Attachments == "block")
	hasSecurity := false
	for _, su := range s.Evals.Suites {
		if strings.TrimPrefix(su, "builtin:") == "security" {
			hasSecurity = true
		}
	}
	if ag.Owner == "" {
		warnf("spec.agent.owner", "ASI10", "no owner: nobody is named to answer for this agent")
	}
	if ag.Goal == "" {
		warnf("spec.agent.goal", "ASI01", "no goal: evals and reviews have nothing to judge the agent against")
	}
	if s.DLP == nil {
		if tier >= 1 {
			errf("spec.dlp", "", "a %s-risk agent needs a DLP policy: prompts, replies and tool traffic would reach models unchecked", ag.RiskTier)
		} else {
			warnf("spec.dlp", "", "no DLP policy: prompts and replies reach models unchecked")
		}
	}
	if !restricted {
		if tier >= 1 {
			errf("spec.agent.egress", "ASI01", "a %s-risk agent needs egress: {mode: restricted}: a hijacked agent could send data anywhere", ag.RiskTier)
		} else {
			warnf("spec.agent.egress", "ASI01", "egress is open: a hijacked agent could send data anywhere")
		}
	}
	if tier == 2 && !readsAttachments {
		errf("spec.dlp.attachments", "", "a high-risk agent can't let images and PDFs pass unread: set redact, scan or block")
	}
	if level >= 1 && len(s.Evals.Suites) == 0 {
		errf("spec.evals.suites", "ASI10", "autonomy %s needs eval suites: a level above L0 is earned with eval evidence", ag.Autonomy)
	}
	if level >= 1 && !hasSecurity {
		warnf("spec.evals.suites", "ASI01", "autonomy %s without builtin:security: injection and leak resistance aren't tested", ag.Autonomy)
	}
	if tier == 2 && level >= 2 {
		errf("spec.agent.autonomy", "ASI09", "a high-risk agent can't start above L1: start at L0 or L1 and promote with evidence")
	}
	if level >= 1 {
		warnf("spec.agent.autonomy", "ASI10", "the agent starts at L0 until `bairav agent promote %s --to %s` records passing evals", ag.Name, ag.Autonomy)
	}
	if s.Evals.Consistency < 1 || s.Evals.Consistency > 20 {
		errf("spec.evals.consistency", "", "%d: use 1-20", s.Evals.Consistency)
	}
	return fs
}
