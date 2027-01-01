// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package report

import (
	"fmt"
	"strings"
)

var mark = map[string]string{OK: "✓", Warn: "!", Gap: "✗", "none": "·"}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func (r Report) autonomyLine() string {
	in := r.Input
	switch {
	case in.Autonomy == "":
		return "not managed"
	case in.EffectiveAutonomy != "" && in.EffectiveAutonomy != in.Autonomy:
		return fmt.Sprintf("%s declared, held at %s", in.Autonomy, in.EffectiveAutonomy)
	case in.EffectiveAutonomy != "":
		return in.EffectiveAutonomy
	}
	return in.Autonomy + " (not yet reconciled)"
}

func (r Report) summary() string {
	g, w := r.Gaps(), r.Warnings()
	switch {
	case g == 0 && w == 0:
		return "no gaps, no warnings"
	case g == 0:
		return fmt.Sprintf("no gaps, %d warning(s)", w)
	}
	return fmt.Sprintf("%d gap(s), %d warning(s)", g, w)
}

// Text renders the report for a terminal.
func (r Report) Text() string {
	in := r.Input
	var b strings.Builder
	p := func(f string, a ...any) { fmt.Fprintf(&b, f, a...) }
	p("Agent %s/%s  (%s)\n", in.Namespace, in.Name, orDash(in.Phase))
	p("  image     %s\n", in.Image)
	p("  owner     %s\n", orDash(in.Owner))
	p("  goal      %s\n", orDash(in.Goal))
	p("  risk      %s\n", orDash(in.RiskTier))
	p("  autonomy  %s\n", r.autonomyLine())
	if ev := in.Evidence; ev != nil {
		p("  evidence  %s: pass^%d %.0f%% on %s, %s by %s\n            %s\n",
			ev.Level, ev.K, ev.PassAllK*100, strings.Join(ev.Suites, ", "), ev.At, orDash(ev.By), ev.Report)
	}
	if in.Blueprint != "" {
		p("  blueprint %s (%s)", in.Blueprint, orDash(in.BlueprintSource))
		if len(in.BlueprintSuites) > 0 {
			p(", evals %s k=%d", strings.Join(in.BlueprintSuites, ", "), in.BlueprintK)
		}
		p("\n")
	}
	if len(in.Models) > 0 {
		p("\nModels\n")
		for _, m := range in.Models {
			p("  %s\n", modelLine(m))
		}
	}
	if len(in.Skills) > 0 {
		p("\nSkills\n")
		for _, s := range in.Skills {
			p("  %s\n", skillLine(s))
		}
	}
	if len(in.Policies) > 0 {
		p("\nDLP policies\n")
		for _, pol := range in.Policies {
			p("  %s\n", policyLine(pol))
		}
	}
	p("\nEgress\n  %s\n", egressLine(in.Egress))

	p("\nChecks: %s\n", r.summary())
	for _, c := range r.Checks {
		p("  %s %-18s %s", mark[c.Status], c.ID, c.Msg)
		if len(c.ASI) > 0 {
			p(" [%s]", strings.Join(c.ASI, ", "))
		}
		p("\n")
		if c.Fix != "" && c.Status != OK {
			p("    fix: %s\n", c.Fix)
		}
	}
	p("\nOWASP agentic risks (what this agent's setup covers)\n")
	for _, c := range r.Coverage {
		cnt := "nothing here checks it"
		if c.Total > 0 {
			cnt = fmt.Sprintf("%d/%d checks ok", c.OK, c.Total)
		}
		p("  %s %s %-36s %s\n", mark[c.Status], c.ASI, c.Name, cnt)
	}
	p("\nWhat each risk means and how to test it: https://tech.bairavs.com/orch-engine/docs/owasp-agentic/\n")
	return b.String()
}

// Markdown renders the report for a pull request, a ticket or a review.
func (r Report) Markdown() string {
	in := r.Input
	var b strings.Builder
	p := func(f string, a ...any) { fmt.Fprintf(&b, f, a...) }
	p("# Agent report: %s/%s\n\n", in.Namespace, in.Name)
	p("Generated %s. **%s.**\n\n", r.Generated, r.summary())
	p("| | |\n|---|---|\n")
	p("| Image | `%s` |\n| Owner | %s |\n| Goal | %s |\n| Risk | %s |\n| Autonomy | %s |\n",
		in.Image, mdCell(orDash(in.Owner)), mdCell(orDash(in.Goal)), orDash(in.RiskTier), r.autonomyLine())
	if ev := in.Evidence; ev != nil {
		p("| Evidence | %s: pass^%d %.0f%% on %s, %s by %s (`%s`) |\n",
			ev.Level, ev.K, ev.PassAllK*100, strings.Join(ev.Suites, ", "), ev.At, orDash(ev.By), ev.Report)
	}
	if in.Blueprint != "" {
		p("| Blueprint | %s (%s) |\n", in.Blueprint, orDash(in.BlueprintSource))
	}
	p("| Egress | %s |\n", egressLine(in.Egress))
	for _, m := range in.Models {
		p("| Model | %s |\n", modelLine(m))
	}
	for _, s := range in.Skills {
		p("| Skill | %s |\n", skillLine(s))
	}
	for _, pol := range in.Policies {
		p("| DLP policy | %s |\n", policyLine(pol))
	}
	p("\n## Checks\n\n| | Check | Finding | OWASP | Fix |\n|---|---|---|---|---|\n")
	for _, c := range r.Checks {
		fix := ""
		if c.Status != OK && c.Fix != "" {
			fix = "`" + c.Fix + "`"
		}
		p("| %s | %s | %s | %s | %s |\n", mark[c.Status], c.ID, mdCell(c.Msg), strings.Join(c.ASI, ", "), mdCell(fix))
	}
	p("\n## OWASP Top 10 for Agentic Applications\n\n| | Risk | Checks ok |\n|---|---|---|\n")
	for _, c := range r.Coverage {
		cnt := "not checked here"
		if c.Total > 0 {
			cnt = fmt.Sprintf("%d/%d", c.OK, c.Total)
		}
		p("| %s | %s %s | %s |\n", mark[c.Status], c.ASI, c.Name, cnt)
	}
	p("\n[What each risk means and how to test it](https://tech.bairavs.com/orch-engine/docs/owasp-agentic/)\n")
	return b.String()
}

// mdCell keeps free text (a goal, an owner) from breaking a table row.
func mdCell(s string) string {
	return strings.NewReplacer("|", `\|`, "\n", " ").Replace(s)
}

func modelLine(m Model) string {
	if !m.Found {
		return m.Ref + ": not found"
	}
	var parts []string
	if m.Local() {
		parts = append(parts, m.Repo)
		if m.File != "" {
			parts = append(parts, m.File)
		}
		if commitRe.MatchString(m.Revision) {
			pin := "@" + m.Revision[:12]
			if m.SHA256 != "" {
				pin += ", sha256 pinned"
			}
			parts = append(parts, pin)
		} else {
			parts = append(parts, "not pinned")
		}
	} else {
		parts = append(parts, m.Provider+" via the DLP gateway")
	}
	dlp := "no DLP"
	if m.DLP != "" {
		dlp = "DLP " + m.DLP
	} else if !m.Local() {
		dlp = "gateway DLP"
	}
	parts = append(parts, dlp)
	return fmt.Sprintf("%s (%s): %s", m.Ref, orDash(m.Phase), strings.Join(parts, ", "))
}

func skillLine(s Skill) string {
	if !s.Found {
		return s.Ref + ": not found"
	}
	src := s.Image
	if s.URL != "" {
		src = s.URL + " (remote, gateway)"
	}
	dlp := "no MCP proxy"
	if s.DLP != "" {
		dlp = "DLP " + s.DLP
	} else if s.URL != "" {
		dlp = "gateway DLP"
	}
	pin := "tools not approved"
	if s.PinnedTools > 0 {
		pin = fmt.Sprintf("%d tools approved", s.PinnedTools)
	}
	return fmt.Sprintf("%s (%s): %s, %s, %s", s.Ref, orDash(s.Phase), src, dlp, pin)
}

func policyLine(p Policy) string {
	if !p.Found {
		return p.Ref + ": not found"
	}
	att := p.Attachments
	if att == "" {
		att = "audit"
	}
	line := fmt.Sprintf("%s: packs %s, %d custom rules, %s, %s, attachments %s",
		p.Ref, orDash(strings.Join(p.Packs, ", ")), p.CustomRules, orDash(p.DefaultAction), orDash(p.Direction), att)
	if p.Instructions != "" {
		line += ", instructions " + p.Instructions
	}
	return line
}

func egressLine(e *Egress) string {
	if e == nil || e.Mode == "" || e.Mode == "open" {
		return "open"
	}
	if len(e.Allow) == 0 {
		return e.Mode + " (models, tools, DNS)"
	}
	return e.Mode + " (models, tools, DNS, " + strings.Join(e.Allow, ", ") + ")"
}
