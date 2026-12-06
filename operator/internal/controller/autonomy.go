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
// At L0 the agent may only use read-only tools: for each of its Skills the
// operator adds a small MCP sidecar (the DLP image in MCP mode with
// BAIRAV_MCP_AUTONOMY=L0) and points the agent at it instead of the Skill.
// The sidecar lists only tools marked readOnlyHint and refuses every other
// call. L1-L3 are recorded and shown; approvals (L1/L2) and budgets (L3)
// come in later releases.
//
// Limits, said plainly: the evidence annotation can be written by anyone
// who can edit the Agent (RBAC decides who may promote; the annotation
// makes it auditable), and an agent that ignores its configured endpoint
// could call a Skill's Service directly until per-agent identity lands.

import (
	"encoding/json"
	"fmt"
	"net/url"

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
		msg := fmt.Sprintf("running at %s", eff)
		if eff == orchv1alpha1.AutonomyL0 {
			msg += ": read-only tools only"
		} else {
			msg += " with eval evidence (approvals and budgets for L1-L3 are not enforced yet)"
		}
		meta.SetStatusCondition(&st.Conditions, metav1.Condition{
			Type: "AutonomyEnforced", Status: metav1.ConditionTrue, Reason: "Level" + string(eff), Message: msg,
		})
	}
}

// toolGuardBasePort is where an L0 agent's per-Skill tool guards listen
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

// toolGuardContainer is the MCP sidecar that limits an L0 agent to
// read-only tools of one Skill.
func toolGuardContainer(a *orchv1alpha1.Agent, s resolvedSkill, i int) corev1.Container {
	port := toolGuardBasePort + int32(i) //nolint:gosec // i < number of Skills on one Agent
	upstream, _ := splitEndpoint(s.endpoint)
	c := corev1.Container{
		Name:  dlpContainerName("tools-" + s.name),
		Image: DLPSidecarImage,
		Env: []corev1.EnvVar{
			{Name: "BAIRAV_DLP_MODE", Value: "mcp"},
			{Name: "BAIRAV_DLP_UPSTREAM", Value: upstream},
			{Name: "BAIRAV_DLP_LISTEN", Value: fmt.Sprintf("127.0.0.1:%d", port)},
			// DLP on tool traffic is the Skill gateway's job; this one
			// only enforces the autonomy level, and logs.
			{Name: "BAIRAV_DLP_ACTION", Value: "audit_only"},
			{Name: "BAIRAV_DLP_PACK", Value: "none"},
			{Name: "BAIRAV_DLP_AUDIT", Value: "-"},
			{Name: "BAIRAV_MCP_TOOLS_PIN_MODE", Value: "off"}, // pinning happens at the Skill's own gateway
			{Name: "BAIRAV_MCP_AUTONOMY", Value: string(orchv1alpha1.AutonomyL0)},
			{Name: "BAIRAV_AGENT_NAME", Value: a.Name},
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
	withMetrics(&c, port)
	return c
}

// toolGuardEndpoint is the address the agent uses for a guarded Skill.
func toolGuardEndpoint(s resolvedSkill, i int) string {
	_, path := splitEndpoint(s.endpoint)
	return fmt.Sprintf("http://127.0.0.1:%d%s", toolGuardBasePort+int32(i), path) //nolint:gosec // i < number of Skills
}

// guardsTools reports whether an Agent's Skills go through tool guards.
func guardsTools(a *orchv1alpha1.Agent) bool {
	eff, _ := effectiveAutonomy(a)
	return eff == orchv1alpha1.AutonomyL0
}
