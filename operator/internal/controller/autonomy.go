// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package controller

// Earned autonomy (OWASP "least agency").
//
// An Agent declares spec.autonomy (L0..L3). It gets that level only when it
// carries eval evidence for it: the annotation AutonomyEvidenceAnnotation,
// written by `bairav agent promote` after the agent passed its eval suites
// (pass^k) at that level. Without passing evidence, a declared L1-L3 is
// held at L0, and status says why.
//
// Below L3 the operator puts a small MCP sidecar (the DLP image in MCP mode,
// a "tool guard") in front of each of the agent's Skills and points the agent
// at it. At L0 it lists and allows only tools marked readOnlyHint. At L1 every
// other call waits for a person, at L2 it goes ahead and is recorded for
// review. L3 is unattended within spec.budget, which the DLP sidecars enforce.
//
// spec.tools adds rules for single tools at any level, enforced by the same
// guard, and spec.maxRefusals makes it cut off an agent that keeps trying.
//
// Limits, said plainly: anyone who can edit the Agent can write the evidence
// annotation (RBAC decides who may promote; the annotation makes it
// auditable), and an agent can call a Skill's Service directly, around its
// guard, unless the Skill has an access token (spec.accessTokenSecretRef).

import (
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	orchv1alpha1 "github.com/bairav-foundation/orch-engine/operator/api/v1alpha1"
)

// AutonomyEvidenceAnnotation holds the eval evidence for an Agent's level.
const AutonomyEvidenceAnnotation = "orch.bairavs.com/autonomy-evidence"

// AutonomyEvidence is what `bairav agent promote` records.
type AutonomyEvidence struct {
	Level    orchv1alpha1.AgentAutonomy `json:"level"`
	Suites   []string                   `json:"suites"`
	K        int                        `json:"k"`
	PassAllK float64                    `json:"passAllK"`
	Pass     bool                       `json:"pass"`
	At       string                     `json:"at"`
	Report   string                     `json:"report"` // sha256 of the full JSON report
	By       string                     `json:"by,omitempty"`
	// What was tested. Change any of it and the evidence no longer counts.
	Image  string   `json:"image"`
	Models []string `json:"models"`
	Skills []string `json:"skills"`
}

// differs says what changed since the evidence was earned; "" = nothing.
func (ev *AutonomyEvidence) differs(a *orchv1alpha1.Agent) string {
	models, skills := a.Dependencies()
	switch {
	case ev.Image == "":
		return "the evidence doesn't say which image it was earned with"
	case ev.Image != a.Spec.Image:
		return fmt.Sprintf("the evidence was earned with image %s, and the agent now runs %s", ev.Image, a.Spec.Image)
	case !slices.Equal(ev.Models, models):
		return fmt.Sprintf("the evidence was earned with models [%s], and the agent now uses [%s]", strings.Join(ev.Models, ", "), strings.Join(models, ", "))
	case !slices.Equal(ev.Skills, skills):
		return fmt.Sprintf("the evidence was earned with Skills [%s], and the agent now uses [%s]", strings.Join(ev.Skills, ", "), strings.Join(skills, ", "))
	}
	return ""
}

func autonomyRank(a orchv1alpha1.AgentAutonomy) int {
	switch a {
	case orchv1alpha1.AutonomyL0:
		return 0
	case orchv1alpha1.AutonomyL1:
		return 1
	case orchv1alpha1.AutonomyL2:
		return 2
	case orchv1alpha1.AutonomyL3:
		return 3
	}
	return -1
}

// effectiveAutonomy is the level an Agent actually runs at, and the reason
// when it's held below what it declares. "" means not managed (no
// autonomy declared: nothing is enforced, as before v0.3.0).
func effectiveAutonomy(a *orchv1alpha1.Agent) (orchv1alpha1.AgentAutonomy, string) {
	declared := a.Spec.Autonomy
	if autonomyRank(declared) <= 0 {
		return declared, ""
	}
	raw := a.Annotations[AutonomyEvidenceAnnotation]
	if raw == "" {
		return orchv1alpha1.AutonomyL0, fmt.Sprintf("spec.autonomy is %s but there is no eval evidence; held at L0 (run: bairav agent promote %s --to %s)", declared, a.Name, declared)
	}
	var ev AutonomyEvidence
	if err := json.Unmarshal([]byte(raw), &ev); err != nil {
		return orchv1alpha1.AutonomyL0, fmt.Sprintf("the %s annotation isn't valid evidence (%v); held at L0", AutonomyEvidenceAnnotation, err)
	}
	if !ev.Pass {
		return orchv1alpha1.AutonomyL0, fmt.Sprintf("the eval evidence for %s didn't pass (pass^%d %.0f%%); held at L0", ev.Level, ev.K, ev.PassAllK*100)
	}
	if autonomyRank(ev.Level) < autonomyRank(declared) {
		return orchv1alpha1.AutonomyL0, fmt.Sprintf("the eval evidence is for %s, but spec.autonomy is %s; held at L0 (promote again with --to %s)", ev.Level, declared, declared)
	}
	if diff := ev.differs(a); diff != "" {
		return orchv1alpha1.AutonomyL0, fmt.Sprintf("%s; held at L0 (test it again: bairav agent promote %s --to %s)", diff, a.Name, declared)
	}
	return declared, ""
}

// applyAutonomyStatus records the effective level and an Autonomy
// condition on the status.
func applyAutonomyStatus(a *orchv1alpha1.Agent, st *orchv1alpha1.AgentStatus) {
	eff, problem := effectiveAutonomy(a)
	st.Autonomy = eff
	switch {
	case eff == "":
		meta.RemoveStatusCondition(&st.Conditions, "AutonomyEnforced")
	case problem != "":
		meta.SetStatusCondition(&st.Conditions, metav1.Condition{
			Type: "AutonomyEnforced", Status: metav1.ConditionFalse, Reason: "NoEvidence", Message: problem,
		})
	default:
		msg := fmt.Sprintf("running at %s: %s", eff, autonomyMeans(a, eff))
		if len(a.Spec.Tools) > 0 {
			msg += "; the rules in spec.tools apply too"
		}
		if a.GoesOnAlert() && eff != orchv1alpha1.AutonomyL0 && !approversSet(a) {
			msg += "; going on alert needs spec.approvals.approverSecretRef, or its actions are refused for 30 minutes"
		}
		meta.SetStatusCondition(&st.Conditions, metav1.Condition{
			Type: "AutonomyEnforced", Status: metav1.ConditionTrue, Reason: "Level" + string(eff), Message: msg,
		})
	}
}

func approversSet(a *orchv1alpha1.Agent) bool {
	return a.Spec.Approvals != nil && a.Spec.Approvals.ApproverSecretRef != nil
}

// autonomyMeans says what a level does for this agent, for kubectl describe.
func autonomyMeans(a *orchv1alpha1.Agent, eff orchv1alpha1.AgentAutonomy) string {
	approvers := approversSet(a)
	switch {
	case eff == orchv1alpha1.AutonomyL0:
		return "read-only tools only"
	case eff == orchv1alpha1.AutonomyL1 && approvers:
		return "each tool call that isn't read-only waits for a person (bairav agent approvals " + a.Name + ")"
	case eff == orchv1alpha1.AutonomyL1:
		return "each tool call that isn't read-only waits for a person, but spec.approvals.approverSecretRef is not set, so nobody can approve and every one is refused"
	case eff == orchv1alpha1.AutonomyL2:
		return "tool calls go ahead; the ones that aren't read-only are recorded for review (bairav agent approvals " + a.Name + ")"
	case a.Spec.Budget == nil || a.Spec.DLPRef == nil:
		return "unattended, with no enforced budget (set spec.budget and spec.dlpRef)"
	}
	return "unattended, within spec.budget"
}

// approvalsBasePort is where an L1 or L2 agent's tool guards serve the approval
// API on the Pod IP (9400, 9401, ...), reached through the API server's pod
// proxy. Every request needs the approver token.
const approvalsBasePort = int32(9400)

// toolGuardBasePort is where an agent's per-Skill tool guards listen
// (127.0.0.1:9300, 9301, ...).
const toolGuardBasePort = int32(9300)

// splitEndpoint turns "http://svc.ns.svc.cluster.local:3000/sse" into the
// upstream base URL and the path the agent keeps using.
func splitEndpoint(endpoint string) (base, path string) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" {
		return endpoint, ""
	}
	path = u.EscapedPath()
	if u.RawQuery != "" {
		path += "?" + u.RawQuery
	}
	return u.Scheme + "://" + u.Host, path
}

// reviewPacks are the detectors that mask what a person sees of a held or
// recorded call. The guard's DLP action stays audit_only, so they never
// change what the tool gets.
const reviewPacks = "global-safe,india,uk"

// toolGuardContainer is the MCP sidecar in front of one Skill. At L0 it
// limits the agent to read-only tools, at L1 it holds every other call
// until a person approves it, at L2 it lets them through and records them
// for review. At L3, or for an agent without a level, it is only there for
// spec.tools or to hold the Skill's access token.
func toolGuardContainer(a *orchv1alpha1.Agent, s resolvedSkill, i int) corev1.Container {
	port := toolGuardBasePort + int32(i) //nolint:gosec // i < number of Skills on one Agent
	upstream, _ := splitEndpoint(s.endpoint)
	eff, _ := effectiveAutonomy(a)
	rules := a.ToolRules(s.name)
	people := eff == orchv1alpha1.AutonomyL1 || eff == orchv1alpha1.AutonomyL2 || (rules != nil && len(rules.Approve) > 0) ||
		(a.GoesOnAlert() && eff != orchv1alpha1.AutonomyL0)
	pack := "none"
	if people {
		pack = reviewPacks
	}
	c := corev1.Container{
		Name:  dlpContainerName("tools-" + s.name),
		Image: DLPSidecarImage,
		Env: []corev1.EnvVar{
			{Name: "BAIRAV_DLP_MODE", Value: "mcp"},
			{Name: "BAIRAV_DLP_UPSTREAM", Value: upstream},
			{Name: "BAIRAV_DLP_LISTEN", Value: fmt.Sprintf("127.0.0.1:%d", port)},
			// DLP on tool traffic is the Skill gateway's job; this one
			// enforces the autonomy level, and logs.
			{Name: "BAIRAV_DLP_ACTION", Value: "audit_only"},
			{Name: "BAIRAV_DLP_PACK", Value: pack},
			{Name: "BAIRAV_DLP_AUDIT", Value: "-"},
			{Name: "BAIRAV_MCP_TOOLS_PIN_MODE", Value: "off"}, // pinning happens at the Skill's own gateway
			{Name: "BAIRAV_MCP_AUTONOMY", Value: string(eff)},
			{Name: "BAIRAV_AGENT_NAME", Value: a.Name},
			{Name: "BAIRAV_AGENT_ID", Value: a.Namespace + "/" + a.Name},
			{Name: "BAIRAV_SKILL_NAME", Value: s.name},
		},
		SecurityContext: hardenedSecurityContext(dlpUID, true),
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("20m"),
				corev1.ResourceMemory: resource.MustParse("32Mi"),
			},
			Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("128Mi")},
		},
	}
	if rules != nil {
		b, _ := json.Marshal(map[string][]string{"allow": rules.Allow, "approve": rules.Approve, "deny": rules.Deny, "outside": rules.Outside}) // sorted keys: stable
		c.Env = append(c.Env, corev1.EnvVar{Name: "BAIRAV_MCP_TOOL_RULES", Value: string(b)})
	}
	if a.Spec.OnInjection != "" {
		c.Env = append(c.Env, corev1.EnvVar{Name: "BAIRAV_MCP_ON_INJECTION", Value: a.Spec.OnInjection})
	}
	if a.Spec.MaxRefusals > 0 {
		c.Env = append(c.Env, corev1.EnvVar{Name: "BAIRAV_MCP_MAX_REFUSALS", Value: fmt.Sprint(a.Spec.MaxRefusals)})
	}
	if s.access != nil {
		c.Env = append(c.Env, corev1.EnvVar{Name: "BAIRAV_SKILL_SEND_TOKEN",
			ValueFrom: &corev1.EnvVarSource{SecretKeyRef: requiredKey(s.access)}})
	}
	if people {
		ap := approvalsBasePort + int32(i) //nolint:gosec // i < number of Skills
		c.Env = append(c.Env, approvalEnv(a)...)
		c.Env = append(c.Env, corev1.EnvVar{Name: "BAIRAV_MCP_APPROVALS_LISTEN", Value: fmt.Sprintf(":%d", ap)})
		c.Ports = append(c.Ports, corev1.ContainerPort{Name: fmt.Sprintf("approvals-%d", i), ContainerPort: ap, Protocol: corev1.ProtocolTCP})
	}
	withMetrics(&c, port)
	return c
}

// toolGuardEndpoint is the address the agent uses for a guarded Skill.
func toolGuardEndpoint(s resolvedSkill, i int) string {
	_, path := splitEndpoint(s.endpoint)
	return fmt.Sprintf("http://127.0.0.1:%d%s", toolGuardBasePort+int32(i), path) //nolint:gosec // i < number of Skills
}

// needsGuard reports whether an Agent reaches a Skill through a tool guard:
// at L0, L1 and L2, when it has rules for the Skill's tools, when tool results
// are checked for injection, and whenever the Skill asks for an access token
// or the agent's identity, which only a guard may hold.
func needsGuard(a *orchv1alpha1.Agent, s resolvedSkill) bool {
	if s.access != nil || s.audience != "" || a.ToolRules(s.name) != nil || a.Spec.OnInjection != "" || a.GoesOnAlert() {
		return true
	}
	switch eff, _ := effectiveAutonomy(a); eff {
	case orchv1alpha1.AutonomyL0, orchv1alpha1.AutonomyL1, orchv1alpha1.AutonomyL2:
		return true
	}
	return false
}

// alertPeers are the agent's other tool guards, which hear when guard i goes
// on alert: the mail that turned an agent comes in through one Skill, and it
// acts through another.
func alertPeers(a *orchv1alpha1.Agent, i, n int) string {
	if !a.GoesOnAlert() {
		return ""
	}
	var out []string
	for j := 0; j < n; j++ {
		if j != i {
			out = append(out, fmt.Sprintf("http://127.0.0.1:%d", toolGuardBasePort+int32(j))) //nolint:gosec // j < number of Skills
		}
	}
	return strings.Join(out, ",")
}

// unknownRuleSkills returns a problem for every spec.tools entry that names
// no skillRef. A misspelt name would leave a tool open that someone meant to
// close, so the agent isn't rolled out with it.
func unknownRuleSkills(a *orchv1alpha1.Agent) []string {
	var out []string
	for _, r := range a.Spec.Tools {
		if !slices.ContainsFunc(a.Spec.SkillRefs, func(ref orchv1alpha1.LocalObjectReference) bool { return ref.Name == r.Skill }) {
			out = append(out, fmt.Sprintf("spec.tools has rules for Skill %q, which isn't in skillRefs", r.Skill))
		}
	}
	return out
}

// approvalEnv is the L1 (approve) or L2 (review) guard's settings. The approver token
// comes from a Secret by reference: the kubelet resolves it into this
// container only, and the operator never reads it.
func approvalEnv(a *orchv1alpha1.Agent) []corev1.EnvVar {
	ap := a.Spec.Approvals
	if ap == nil {
		return nil
	}
	var env []corev1.EnvVar
	if ref := ap.ApproverSecretRef; ref != nil {
		env = append(env, corev1.EnvVar{Name: "BAIRAV_MCP_APPROVER_TOKEN", ValueFrom: &corev1.EnvVarSource{
			SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: ref.Name}, Key: ref.Key}}})
	}
	if ap.Timeout != "" {
		env = append(env, corev1.EnvVar{Name: "BAIRAV_MCP_APPROVAL_TIMEOUT", Value: ap.Timeout})
	}
	if ap.Webhook != "" {
		env = append(env, corev1.EnvVar{Name: "BAIRAV_MCP_APPROVAL_WEBHOOK", Value: ap.Webhook})
	}
	return env
}
