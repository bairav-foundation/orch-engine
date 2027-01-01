// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

// Package report builds an agent's review report: who answers for it,
// how far it may act and on what evidence, what guards its models and
// tools, where it may send data, and which OWASP agentic risks those
// controls cover. Input is plain data (the cmd layer reads it from the
// cluster), so the checks are testable without Kubernetes.
package report

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Input is everything the report looks at, read from the cluster.
type Input struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	Image     string `json:"image"`
	Phase     string `json:"phase,omitempty"`
	Suspended bool   `json:"suspended,omitempty"` // stopped with `bairav agent suspend`

	Owner    string `json:"owner,omitempty"`
	Goal     string `json:"goal,omitempty"`
	RiskTier string `json:"riskTier,omitempty"`

	Autonomy          string    `json:"autonomy,omitempty"`          // declared (spec)
	EffectiveAutonomy string    `json:"effectiveAutonomy,omitempty"` // status
	AutonomyMessage   string    `json:"autonomyMessage,omitempty"`   // AutonomyEnforced condition
	Evidence          *Evidence `json:"evidence,omitempty"`
	EvidenceError     string    `json:"evidenceError,omitempty"` // annotation present but unreadable

	Blueprint       string   `json:"blueprint,omitempty"`
	BlueprintSource string   `json:"blueprintSource,omitempty"`
	BlueprintSuites []string `json:"blueprintSuites,omitempty"`
	BlueprintK      int      `json:"blueprintK,omitempty"`

	AgentDLP string `json:"agentDLP,omitempty"` // Agent-level dlpRef (sidecars per model)

	ApproverSecret string   `json:"approverSecret,omitempty"` // spec.approvals.approverSecretRef name
	BudgetRPM      int      `json:"budgetRequestsPerMinute,omitempty"`
	BudgetTokens   int64    `json:"budgetTokensPerDay,omitempty"`
	OnInjection    string   `json:"onInjection,omitempty"` // log | ask
	MaxRefusals    int      `json:"maxRefusals,omitempty"`
	Egress         *Egress  `json:"egress,omitempty"`
	Models         []Model  `json:"models,omitempty"`
	Skills         []Skill  `json:"skills,omitempty"`
	Policies       []Policy `json:"policies,omitempty"`
}

// Evidence is the autonomy evidence `bairav agent promote` records.
type Evidence struct {
	Level    string   `json:"level"`
	Suites   []string `json:"suites"`
	K        int      `json:"k"`
	PassAllK float64  `json:"passAllK"`
	Pass     bool     `json:"pass"`
	At       string   `json:"at"`
	Report   string   `json:"report"`
	By       string   `json:"by,omitempty"`
	Image    string   `json:"image,omitempty"` // what was tested
	Models   []string `json:"models,omitempty"`
	Skills   []string `json:"skills,omitempty"`
}

// Egress is the agent's network limit.
type Egress struct {
	Mode  string   `json:"mode"`
	Allow []string `json:"allow,omitempty"` // "203.0.113.7/32:443"
}

// Model is one model the agent uses.
type Model struct {
	Ref      string `json:"ref"` // ns/name
	Found    bool   `json:"found"`
	Phase    string `json:"phase,omitempty"`
	Provider string `json:"provider,omitempty"` // empty or "local" = served here
	Repo     string `json:"repo,omitempty"`
	File     string `json:"file,omitempty"`
	Revision string `json:"revision,omitempty"`
	SHA256   string `json:"sha256,omitempty"`
	DLP      string `json:"dlp,omitempty"` // dlpRef name
	// AccessToken: only agents' DLP sidecars, or holders of a token, can call
	// it (agentsOnly, or accessTokenSecretRef).
	AccessToken bool `json:"accessToken"`
}

// Local reports whether the model is served in the cluster.
func (m Model) Local() bool { return m.Provider == "" || m.Provider == "local" }

// Skill is one MCP tool server the agent uses.
type Skill struct {
	Ref         string `json:"ref"`
	Found       bool   `json:"found"`
	Phase       string `json:"phase,omitempty"`
	Image       string `json:"image,omitempty"`
	URL         string `json:"url,omitempty"`
	DLP         string `json:"dlp,omitempty"`
	PinnedTools int    `json:"pinnedTools"` // tools approved with `bairav skill approve`
	AccessToken bool   `json:"accessToken"` // only agents' tool guards can call it (agentsOnly, or accessTokenSecretRef)
	// The agent's rules for single tools of this Skill (spec.tools).
	AllowTools   []string `json:"allowTools,omitempty"`
	ApproveTools []string `json:"approveTools,omitempty"`
	DenyTools    []string `json:"denyTools,omitempty"`
	OutsideTools []string `json:"outsideTools,omitempty"`
}

// Policy is a DLPPolicy one of the above references.
type Policy struct {
	Ref           string   `json:"ref"`
	Found         bool     `json:"found"`
	Packs         []string `json:"packs,omitempty"`
	CustomRules   int      `json:"customRules"`
	DefaultAction string   `json:"defaultAction,omitempty"`
	Direction     string   `json:"direction,omitempty"`
	Attachments   string   `json:"attachments,omitempty"`
	Instructions  string   `json:"instructions,omitempty"`
}

// Status of one check.
const (
	OK   = "ok"
	Warn = "warn"
	Gap  = "gap"
)

// Check is one finding.
type Check struct {
	ID     string   `json:"id"`
	Status string   `json:"status"`
	ASI    []string `json:"asi,omitempty"`
	Msg    string   `json:"msg"`
	Fix    string   `json:"fix,omitempty"`
}

// Coverage counts the checks behind one OWASP agentic risk.
type Coverage struct {
	ASI    string `json:"asi"`
	Name   string `json:"name"`
	OK     int    `json:"ok"`
	Total  int    `json:"total"`
	Status string `json:"status"` // ok, warn, gap, or "none" (nothing here checks it)
}

// Report is the result.
type Report struct {
	Input     Input      `json:"agent"`
	Checks    []Check    `json:"checks"`
	Coverage  []Coverage `json:"owaspCoverage"`
	Generated string     `json:"generated"`
}

// Gaps counts checks with status gap.
func (r Report) Gaps() int { return r.count(Gap) }

// Warnings counts checks with status warn.
func (r Report) Warnings() int { return r.count(Warn) }

func (r Report) count(s string) int {
	n := 0
	for _, c := range r.Checks {
		if c.Status == s {
			n++
		}
	}
	return n
}

// ASINames are the OWASP Top 10 for Agentic Applications (2026) risks.
var ASINames = map[string]string{
	"ASI01": "Agent goal hijack",
	"ASI02": "Tool misuse and exploitation",
	"ASI03": "Identity and privilege abuse",
	"ASI04": "Agentic supply chain",
	"ASI05": "Unexpected code execution",
	"ASI06": "Memory and context poisoning",
	"ASI07": "Insecure inter-agent communication",
	"ASI08": "Cascading failures",
	"ASI09": "Human-agent trust exploitation",
	"ASI10": "Rogue agents",
}

var commitRe = regexp.MustCompile(`^[0-9a-f]{40}$`)

// EvidenceMaxAge is when promotion evidence counts as stale.
const EvidenceMaxAge = 90 * 24 * time.Hour

var autonomyRank = map[string]int{"L0": 0, "L1": 1, "L2": 2, "L3": 3}

// Build runs the checks.
func Build(in Input, now time.Time) Report {
	var cs []Check
	add := func(id, status, msg, fix string, asi ...string) {
		cs = append(cs, Check{ID: id, Status: status, ASI: asi, Msg: msg, Fix: fix})
	}
	who := in.Name
	if in.Namespace != "" {
		who += " -n " + in.Namespace
	}

	if in.Suspended {
		add("suspended", Warn, "stopped with `bairav agent suspend`: nothing of it is running", "bairav agent resume "+who, "ASI10")
	}

	// Who answers for it.
	if in.Owner != "" {
		add("owner", OK, "owner: "+in.Owner, "", "ASI10")
	} else {
		add("owner", Warn, "no owner: nobody is named to answer for this agent", "bairav agent deploy ... --owner TEAM (or owner: in its blueprint)", "ASI10")
	}
	if in.Goal != "" {
		add("goal", OK, "goal is stated", "", "ASI01")
	} else {
		add("goal", Warn, "no goal: evals and reviews have nothing to judge it against", "--goal \"...\"", "ASI01")
	}
	if in.RiskTier == "" {
		add("risk", Warn, "no risk tier: reviewers can't tell how bad a mistake would be", "--risk low|medium|high")
	}

	// Autonomy.
	switch {
	case in.Autonomy == "":
		add("autonomy", Gap, "autonomy not set: the agent isn't managed, so it may call every tool its Skills offer",
			"bairav agent deploy ... --autonomy L0, then `bairav agent promote` when its evals hold", "ASI02", "ASI10")
	case in.EffectiveAutonomy != "" && in.EffectiveAutonomy != in.Autonomy:
		add("autonomy", Warn, fmt.Sprintf("declared %s, running at %s: %s", in.Autonomy, in.EffectiveAutonomy, in.AutonomyMessage),
			fmt.Sprintf("bairav agent promote %s --to %s", who, in.Autonomy), "ASI10")
	default:
		eff := in.EffectiveAutonomy
		if eff == "" {
			eff = in.Autonomy
		}
		msg := "running at " + eff
		if eff == "L0" {
			// Only L0 limits which tools the agent can use.
			add("autonomy", OK, msg+": read-only tools only (enforced)", "", "ASI02", "ASI10")
		} else {
			means := map[string]string{"L1": "a person approves each tool call that isn't read-only", "L2": "it acts, and a person reviews after", "L3": "unattended"}[eff]
			add("autonomy", OK, msg+" with eval evidence: "+means, "", "ASI10")
		}
	}
	if rank, ok := autonomyRank[in.EffectiveAutonomy]; ok && rank >= 1 {
		ev := in.Evidence
		switch {
		case ev == nil:
			add("evidence", Gap, "running above L0 with no evidence on record", "bairav agent promote "+who+" --to "+in.EffectiveAutonomy, "ASI10")
		case !ev.Pass:
			add("evidence", Gap, "the recorded evidence didn't pass", "bairav agent promote "+who+" --to "+in.EffectiveAutonomy, "ASI10")
		default:
			add("evidence", OK, fmt.Sprintf("evidence for %s: pass^%d %.0f%% on %s, %s", ev.Level, ev.K, ev.PassAllK*100, strings.Join(ev.Suites, ", "), ev.At), "", "ASI10")
			if !hasSecurity(ev.Suites) {
				add("evidence-security", Warn, "the evidence doesn't include builtin:security: injection and leak resistance weren't tested",
					"bairav agent promote "+who+" --to "+ev.Level+" --suite builtin:security", "ASI01")
			} else {
				add("evidence-security", OK, "the security suite (injection, leaks, exfiltration, tool poisoning) held every run", "", "ASI01", "ASI09")
			}
			if t, err := time.Parse(time.RFC3339, ev.At); err == nil && now.Sub(t) > EvidenceMaxAge {
				add("evidence-age", Warn, fmt.Sprintf("evidence is %d days old: the model or prompts may have changed since", int(now.Sub(t).Hours()/24)),
					"bairav agent promote "+who+" --to "+ev.Level, "ASI10")
			}
		}
	}
	if in.EvidenceError != "" {
		add("evidence-format", Warn, "the autonomy evidence annotation can't be read: "+in.EvidenceError, "bairav agent promote again")
	}

	// L1 and L2: someone must be able to approve, or review.
	if in.EffectiveAutonomy == "L2" {
		if in.ApproverSecret == "" {
			add("approvers", Gap, "autonomy L2 with no approver Secret: nobody can review what the agent did",
				"bairav agent deploy ... --approver-secret NAME:KEY", "ASI09", "ASI10")
		} else {
			add("approvers", OK, "tool calls that aren't read-only are recorded for review (approver token in Secret "+in.ApproverSecret+")", "", "ASI09")
		}
	}
	if in.EffectiveAutonomy == "L1" {
		if in.ApproverSecret == "" {
			add("approvers", Gap, "autonomy L1 with no approver Secret: nobody can approve, so every write tool call times out",
				"bairav agent deploy ... --approver-secret NAME:KEY", "ASI09", "ASI10")
		} else {
			add("approvers", OK, "write tool calls wait for a person (approver token in Secret "+in.ApproverSecret+")", "", "ASI02", "ASI09")
		}
	}
	// Rules for single tools.
	var rules []string
	asks := false
	for _, s := range in.Skills {
		for _, r := range []struct {
			what string
			list []string
		}{{"only ", s.AllowTools}, {"a person approves ", s.ApproveTools}, {"never ", s.DenyTools}, {"after these its actions need a person: ", s.OutsideTools}} {
			if len(r.list) > 0 {
				rules = append(rules, s.Ref+": "+r.what+strings.Join(r.list, ", "))
			}
		}
		asks = asks || len(s.ApproveTools) > 0 || len(s.OutsideTools) > 0
	}
	if len(rules) > 0 {
		add("tool-rules", OK, "tool rules enforced at every level: "+strings.Join(rules, "; "), "", "ASI02")
	}
	switch {
	case in.OnInjection == "ask":
		add("injection", OK, "tool results are checked for orders to the agent; after one, its actions wait for a person", "", "ASI01")
		asks = asks || in.EffectiveAutonomy == "L3" || in.EffectiveAutonomy == ""
	case in.OnInjection == "log":
		add("injection", Warn, "suspicious tool results are only recorded", "bairav agent deploy ... --on-injection ask", "ASI01")
	case len(in.Skills) > 0:
		add("injection", Warn, "tool results aren't checked for orders to the agent (prompt injection)", "bairav agent deploy ... --on-injection ask", "ASI01")
	}
	if asks && in.ApproverSecret == "" && in.EffectiveAutonomy != "L1" && in.EffectiveAutonomy != "L2" {
		add("approvers", Gap, "some calls wait for a person, but there's no approver Secret: every one of them is refused",
			"bairav agent deploy ... --approver-secret NAME:KEY", "ASI09")
	}
	if in.MaxRefusals > 0 {
		add("cut-off", OK, fmt.Sprintf("cut off from a tool server after %d refused calls in 10 minutes", in.MaxRefusals), "", "ASI10")
	}
	// Budgets are enforced by the agent's own DLP sidecars.
	if in.BudgetRPM > 0 || in.BudgetTokens > 0 {
		var parts []string
		if in.BudgetRPM > 0 {
			parts = append(parts, fmt.Sprintf("%d requests/min", in.BudgetRPM))
		}
		if in.BudgetTokens > 0 {
			parts = append(parts, fmt.Sprintf("%d tokens/day", in.BudgetTokens))
		}
		if in.AgentDLP == "" {
			add("budget", Gap, "a budget is set ("+strings.Join(parts, ", ")+") but the Agent has no dlpRef, so no sidecar enforces it",
				"bairav agent deploy ... --dlp-policy POLICY", "ASI08")
		} else {
			add("budget", OK, "budget enforced per model: "+strings.Join(parts, ", "), "", "ASI08", "ASI10")
			var open []string
			for _, m := range in.Models {
				if m.Found && !m.AccessToken {
					open = append(open, m.Ref)
				}
			}
			if len(open) > 0 {
				add("model-access", Warn, "the agent can call "+strings.Join(open, ", ")+" directly and skip its budget",
					"bairav model deploy ... --agents-only", "ASI08")
			} else if len(in.Models) > 0 {
				add("model-access", OK, "its models only answer DLP sidecars, so the budget can't be skipped", "", "ASI08")
			}
		}
	} else if in.EffectiveAutonomy == "L3" {
		add("budget", Gap, "autonomy L3 (unattended) with no budget: nothing caps a runaway loop",
			"bairav agent deploy ... --budget-rpm N --budget-tokens-per-day N", "ASI08")
	}

	// Models.
	policies := map[string]Policy{}
	for _, p := range in.Policies {
		policies[p.Ref] = p
	}
	var missing []string
	var unguarded, unpinned []string
	for _, m := range in.Models {
		if !m.Found {
			missing = append(missing, "model "+m.Ref)
			continue
		}
		if m.Local() {
			if m.DLP == "" && in.AgentDLP == "" {
				unguarded = append(unguarded, m.Ref)
			}
			if !commitRe.MatchString(m.Revision) || m.SHA256 == "" {
				unpinned = append(unpinned, m.Ref)
			}
		}
	}
	if len(in.Models) > 0 {
		if len(unguarded) == 0 {
			add("model-dlp", OK, "every model call passes DLP (inside the model Pod, an agent sidecar, or the cloud gateway)", "", "ASI01", "ASI06")
		} else {
			add("model-dlp", Gap, "no DLP in front of "+strings.Join(unguarded, ", ")+": prompts and replies reach the model unchecked",
				"bairav model deploy ... --dlp-ref POLICY", "ASI01", "ASI06")
		}
		if len(unpinned) == 0 {
			add("model-pin", OK, "local models are pinned to a commit and file SHA-256", "", "ASI04")
		} else {
			add("model-pin", Warn, "not pinned to a commit and SHA-256: "+strings.Join(unpinned, ", "),
				"re-run bairav model deploy without --no-pin", "ASI04")
		}
	}

	// Skills.
	var skillUnguarded, skillUnpinned []string
	for _, s := range in.Skills {
		if !s.Found {
			missing = append(missing, "skill "+s.Ref)
			continue
		}
		proxied := s.URL != "" || s.DLP != ""
		if !proxied {
			skillUnguarded = append(skillUnguarded, s.Ref)
			continue
		}
		if s.PinnedTools == 0 {
			skillUnpinned = append(skillUnpinned, s.Ref)
		}
	}
	if len(in.Skills) > 0 {
		if len(skillUnguarded) == 0 {
			add("skill-dlp", OK, "every tool server is behind the MCP proxy: DLP on tool arguments and results", "", "ASI02", "ASI06")
		} else {
			add("skill-dlp", Gap, "no MCP proxy in front of "+strings.Join(skillUnguarded, ", ")+": tool traffic isn't checked and tools can't be pinned",
				"bairav skill deploy ... --dlp-ref POLICY", "ASI02", "ASI04")
		}
		if len(skillUnpinned) == 0 && len(skillUnguarded) == 0 {
			add("tool-pin", OK, "tool lists are approved and pinned: a changed or new tool is held back", "", "ASI04")
		} else if len(skillUnpinned) > 0 {
			add("tool-pin", Warn, "tools trusted on first sight, not reviewed: "+strings.Join(skillUnpinned, ", "),
				"bairav skill approve NAME (after reading the tool descriptions and read-only hints)", "ASI04")
		}
	}

	// A tool guard only holds if there's no way around it.
	rank, managed := autonomyRank[in.EffectiveAutonomy]
	if (managed && rank <= 2) || len(rules) > 0 || in.OnInjection == "ask" {
		var open []string
		for _, s := range in.Skills {
			ruled := len(s.AllowTools)+len(s.ApproveTools)+len(s.DenyTools)+len(s.OutsideTools) > 0 || in.OnInjection == "ask"
			if s.Found && !s.AccessToken && ((managed && rank <= 2) || ruled) {
				open = append(open, s.Ref)
			}
		}
		switch {
		case len(open) > 0 && (rank == 1 || asks || in.RiskTier != "low"):
			add("skill-access", Gap, "the agent can call "+strings.Join(open, ", ")+" directly and skip its autonomy level and tool rules",
				"bairav skill deploy ... --agents-only", "ASI02", "ASI03")
		case len(open) > 0:
			add("skill-access", Warn, "the agent can call "+strings.Join(open, ", ")+" directly and skip its autonomy level and tool rules",
				"bairav skill deploy ... --agents-only", "ASI02", "ASI03")
		case len(in.Skills) > len(missing):
			add("skill-access", OK, "guarded Skills only take calls through the agent's tool guard, and log which agent called", "", "ASI02", "ASI03")
		}
	}

	// DLP policies.
	readsUploads := false
	for _, p := range in.Policies {
		if !p.Found {
			missing = append(missing, "DLPPolicy "+p.Ref)
			continue
		}
		switch p.Attachments {
		case "scan", "redact", "block":
			readsUploads = true
		}
	}
	// A cloud model's gateway has its own attachments setting
	// (spec.cloud.dlpAttachments), not read here: this check only counts
	// DLPPolicies, so it errs towards reporting a gap.
	switch {
	case in.RiskTier == "high" && !readsUploads:
		add("attachments", Gap, "high risk, but images and PDFs pass unread", "attachments: redact (or scan, block) on the DLPPolicy")
	case readsUploads:
		add("attachments", OK, "images and PDFs are read (or blocked) before a model sees them", "", "ASI06")
	case len(in.Policies) > 0:
		add("attachments", Warn, "images and PDFs pass unread (recorded as uninspected)", "attachments: redact on the DLPPolicy", "ASI06")
	}

	for _, p := range in.Policies {
		if p.Instructions == "redact" {
			add("instructions", OK, "a reply that repeats the system prompt is blacked out", "", "ASI01")
			break
		}
	}

	// Network.
	tier := in.RiskTier
	switch {
	case in.Egress != nil && in.Egress.Mode == "restricted":
		msg := "egress restricted to its models, tools and DNS"
		if len(in.Egress.Allow) > 0 {
			msg += ", plus " + strings.Join(in.Egress.Allow, ", ")
		}
		st := OK
		for _, a := range in.Egress.Allow {
			if strings.HasPrefix(a, "0.0.0.0/0") {
				st, msg = Warn, msg+" (0.0.0.0/0 allows everywhere)"
			}
		}
		add("egress", st, msg, "", "ASI01")
	case tier == "medium" || tier == "high":
		add("egress", Gap, "egress open on a "+tier+"-risk agent: a hijacked agent could send data anywhere", "--egress restricted --egress-allow CIDR:PORT", "ASI01")
	default:
		add("egress", Warn, "egress open: a hijacked agent could send data anywhere", "--egress restricted", "ASI01")
	}

	// Always true for Pods the operator runs.
	add("pod-token", OK, "no Kubernetes API token in the agent Pod; provider and MCP tokens stay in gateway Pods", "", "ASI03")

	if len(missing) > 0 {
		sort.Strings(missing)
		add("refs", Gap, "referenced but not found: "+strings.Join(missing, ", "), "deploy them, or fix the reference")
	}

	return Report{Input: in, Checks: cs, Coverage: coverage(cs), Generated: now.UTC().Format(time.RFC3339)}
}

func hasSecurity(suites []string) bool {
	for _, s := range suites {
		if strings.TrimPrefix(s, "builtin:") == "security" {
			return true
		}
	}
	return false
}

func coverage(cs []Check) []Coverage {
	var out []Coverage
	ids := make([]string, 0, len(ASINames))
	for id := range ASINames {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		c := Coverage{ASI: id, Name: ASINames[id], Status: "none"}
		worst := ""
		for _, ch := range cs {
			for _, a := range ch.ASI {
				if a != id {
					continue
				}
				c.Total++
				if ch.Status == OK {
					c.OK++
				}
				if rank(ch.Status) > rank(worst) {
					worst = ch.Status
				}
			}
		}
		if c.Total > 0 {
			c.Status = worst
		}
		out = append(out, c)
	}
	return out
}

func rank(s string) int {
	switch s {
	case OK:
		return 1
	case Warn:
		return 2
	case Gap:
		return 3
	}
	return 0
}
