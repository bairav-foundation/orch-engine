// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	"sort"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// AgentPhase describes the high-level lifecycle of an Agent.
//
// Pending          — CR observed; not reconciled yet.
// WaitingForDeps   — Referenced Models or Skills aren't Ready yet. Agent
//
//	isn't rolled until they are, so its Pod doesn't start
//	with stale endpoint env vars.
//
// Deploying        — Dependencies satisfied; Pod is scheduling / starting.
// Ready            — /health responding.
// Failed           — Terminal error; see Conditions for the cause.
// Suspended        — Stopped by spec.suspend; no Pod runs until it's resumed.
//
// The WaitingForDeps phase is the piece Model and Skill don't have.
// Agents pull together a graph — if the graph isn't fully assembled the
// Agent shouldn't come up half-wired.
type AgentPhase string

// AgentPhase values. See the AgentPhase type doc for what each means.
const (
	AgentPhasePending        AgentPhase = "Pending"
	AgentPhaseWaitingForDeps AgentPhase = "WaitingForDeps"
	AgentPhaseDeploying      AgentPhase = "Deploying"
	AgentPhaseReady          AgentPhase = "Ready"
	AgentPhaseFailed         AgentPhase = "Failed"
	AgentPhaseSuspended      AgentPhase = "Suspended"
)

// AnnotationSuspendReason says why an Agent is suspended (shown in status).
const AnnotationSuspendReason = "orch.bairavs.com/suspend-reason"

// LocalObjectReference is a reference by name, same-namespace by default.
//
// an optional Namespace makes it cross-namespace. A cross-namespace
// ref only resolves when the TARGET namespace holds an AccessGrant that
// lets the Agent's namespace use that object (see accessgrant_types.go).
// The type name is kept for API compatibility.
type LocalObjectReference struct {
	// Name of the referenced object.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// Namespace of the referenced object. Empty = the Agent's own
	// namespace. Not allowed on spec.dlpRef (a Pod can't mount a
	// ConfigMap from another namespace).
	// +optional
	Namespace string `json:"namespace,omitempty"`
}

// AgentSpec is the user-facing knobs of an Agent CR.
//
// Think of an Agent as the "runtime shape" for a user-provided container
// that does the actual agent loop. The Agent CR declares: which model
// endpoints the agent should have access to, which MCP tool servers it
// should be able to call, and how much it costs to run. The operator
// wires it up — inject env vars pointing at each dependency, create the
// Pod + Service, wait until dependencies are Ready before rolling.
//
// Deliberate constraint: **we do not write the agent code**. The user
// does, in LangGraph, AutoGen, Anthropic SDK, custom Go, whatever. We
// provide the substrate. This is the same "run, don't author" principle
// as Skill — the runtime pattern that's now proven three times over.
type AgentSpec struct {
	// Image is the container image ref for the user's agent code.
	// Required. The image must expose an HTTP endpoint on Port that
	// responds to HealthPath — otherwise readiness never resolves.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Image string `json:"image"`

	// ModelRefs is the set of Model CRs this Agent will call. Each ref
	// produces an env var in the Pod: BAIRAV_MODEL_<UPPER_NAME>_ENDPOINT
	// = the Model's in-cluster URL. The operator waits until each
	// referenced Model is Ready before rolling the Agent Pod.
	//
	// Empty is legal — some agents don't need a model (e.g. pure
	// tool-orchestration agents that call other agents).
	// +optional
	ModelRefs []LocalObjectReference `json:"modelRefs,omitempty"`

	// SkillRefs is the set of Skill CRs this Agent will invoke. Each
	// ref produces an env var: BAIRAV_SKILL_<UPPER_NAME>_ENDPOINT.
	// Same waiting semantics as ModelRefs.
	// +optional
	SkillRefs []LocalObjectReference `json:"skillRefs,omitempty"`

	// Port is the port the agent's HTTP endpoint listens on inside its
	// container. Defaults to 8000 (arbitrary — pick whatever matches
	// your framework's default: FastAPI/uvicorn uses 8000, Flask 5000,
	// Express 3000). Override to match your image.
	// +optional
	// +kubebuilder:default=8000
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port,omitempty"`

	// HealthPath is the readiness/liveness probe path. Default /health.
	// +optional
	// +kubebuilder:default="/health"
	HealthPath string `json:"healthPath,omitempty"`

	// Env is pass-through container environment. Agent-framework-
	// specific config (ANTHROPIC_API_KEY, model choice, temperature,
	// etc.) lives here. The operator's own injected env vars
	// (BAIRAV_MODEL_*, BAIRAV_SKILL_*) come from ModelRefs/SkillRefs
	// and never collide because they use the BAIRAV_ prefix namespace.
	// +optional
	Env []corev1.EnvVar `json:"env,omitempty"`

	// Resources overrides the default Pod resource requests/limits.
	// +optional
	Resources corev1.ResourceRequirements `json:"resources,omitempty"`

	// Service controls the K8s Service the operator creates for this
	// Agent. Same shape as Model/Skill so tooling stays symmetric.
	// +optional
	Service ModelServiceSpec `json:"service,omitempty"`

	// DLPRef is an OPTIONAL reference to a DLPPolicy CR in the same
	// namespace. When set, the operator injects one DLP proxy sidecar
	// per ModelRef into this Agent's Pod, wearing the DLPPolicy's
	// packs + custom rules, and rewrites BAIRAV_MODEL_<X>_ENDPOINT env
	// vars to point at the sidecar's localhost address so ALL
	// outbound Model traffic is inspected.
	//
	// The Agent waits until the DLPPolicy is Ready (validated) — same
	// WaitingForDeps semantics as Model + Skill refs. If the policy is
	// Invalid the Agent surfaces the policy's error via a Degraded
	// condition so the user sees why the Pod isn't rolling.
	//
	// Tool calls are covered separately: set dlpRef on the Skill.
	// +optional
	DLPRef *LocalObjectReference `json:"dlpRef,omitempty"`

	// Egress limits where this workload's Pods may connect to. Unset or
	// mode "open" = no limit (today's behaviour). Mode "restricted" =
	// DNS, its own dependencies and spec.egress.allow only.
	// +optional
	Egress *EgressSpec `json:"egress,omitempty"`

	// Owner is who answers for this agent: a team, person or on-call
	// alias. Shown in status and the evidence bundle.
	// +optional
	Owner string `json:"owner,omitempty"`

	// Goal says, in a sentence, what the agent is for. Evals and reviews
	// are judged against it.
	// +optional
	Goal string `json:"goal,omitempty"`

	// RiskTier is how bad a mistake by this agent can be: low (internal,
	// reversible), medium (customer-facing or touches records), high
	// (money, health, legal or irreversible actions).
	// +optional
	// +kubebuilder:validation:Enum=low;medium;high
	RiskTier AgentRiskTier `json:"riskTier,omitempty"`

	// Autonomy is how far the agent may act on its own (OWASP's "least
	// agency"): L0 suggests only (read-only tools), L1 acts with approval,
	// L2 acts and every action is reviewed after, L3 acts unattended
	// within a budget. A level above L0 needs eval evidence for this
	// image, these models and these Skills; without it the agent runs at
	// L0 (see status.autonomy). Empty means not managed: nothing is
	// enforced.
	// +optional
	// +kubebuilder:validation:Enum=L0;L1;L2;L3
	Autonomy AgentAutonomy `json:"autonomy,omitempty"`

	// Approvals configures autonomy L1: at L1 every tool call that isn't
	// read-only waits for a person to approve it. Without an approver
	// secret nobody can approve, so those calls time out and are refused.
	// +optional
	Approvals *AgentApprovals `json:"approvals,omitempty"`

	// Budget limits the agent's model calls, enforced by its DLP sidecars
	// (so it needs spec.dlpRef): requests per minute and tokens per day,
	// per model it uses. Over budget, calls get HTTP 429 before they reach
	// the model. This is what "L3: unattended, within a budget" rests on.
	// +optional
	Budget *AgentBudget `json:"budget,omitempty"`

	// Tools are rules for single tools, on top of the autonomy level: what
	// the agent may never call, what always waits for a person, and, when
	// allow is set, the only tools it gets. They apply at every level and
	// only take away. At most one entry per Skill.
	// +optional
	// +listType=map
	// +listMapKey=skill
	Tools []AgentToolRules `json:"tools,omitempty"`

	// MaxRefusals cuts the agent off from a Skill after this many refused
	// tool calls within 10 minutes (not allowed at its level, against its
	// rules, or denied by a person). It stays cut off until its Pod is
	// replaced: bairav agent suspend, then resume. 0 = never.
	// +optional
	// +kubebuilder:validation:Minimum=0
	MaxRefusals int32 `json:"maxRefusals,omitempty"`

	// OnInjection is what to do when a tool result looks like orders to the
	// agent (prompt injection), judged by a small built-in model. "log"
	// records it. "ask" also puts the agent on alert: for 30 minutes every
	// tool call that isn't read-only waits for a person, at any level and on
	// any Skill (needs approvals.approverSecretRef). Empty = don't look.
	// +optional
	// +kubebuilder:validation:Enum=log;ask
	OnInjection string `json:"onInjection,omitempty"`

	// Suspend stops the agent: no Pod runs until it's false again. Tool
	// calls waiting for approval are dropped, never run. The spec, Service
	// and eval evidence stay. `bairav agent suspend` sets it.
	// +optional
	Suspend bool `json:"suspend,omitempty"`
}

// AgentToolRules are an agent's rules for one Skill's tools. A name may use
// * for any run of characters ("delete_*"). Deny wins over allow, and both
// win over approve. Deny and approve can look at one argument, with
// > >= < <= for numbers and = != for text: "refund(amount > 50)",
// "send_email(to != *@acme.com)". Such a rule also applies when the argument
// is missing or can't be read.
type AgentToolRules struct {
	// Skill is the name of one of the agent's skillRefs.
	// +kubebuilder:validation:MinLength=1
	Skill string `json:"skill"`
	// Allow, when set, is the only tools the agent sees and may call.
	// +optional
	Allow []string `json:"allow,omitempty"`
	// Approve are tools whose every call waits for a person, whatever the
	// agent's level (needs approvals.approverSecretRef to be approvable). A
	// condition narrows it: refund_order(amount > 50) for one call,
	// refund_order(sum amount > 500/day) or send_email(count > 100/hour)
	// for what the agent did before.
	// +optional
	Approve []string `json:"approve,omitempty"`
	// Deny are tools the agent never sees and may not call. Takes the same
	// conditions as approve.
	// +optional
	Deny []string `json:"deny,omitempty"`
	// Outside are tools whose results come from people you don't know, like
	// reading mail or a web page. After a call to one the agent is on alert:
	// for 30 minutes every tool call that isn't read-only waits for a person.
	// +optional
	Outside []string `json:"outside,omitempty"`
}

// AgentBudget caps an agent's model use. Zero = no limit.
type AgentBudget struct {
	// +optional
	// +kubebuilder:validation:Minimum=0
	RequestsPerMinute int32 `json:"requestsPerMinute,omitempty"`
	// TokensPerDay counts tokens as the model reports them (estimated when
	// it reports none), per UTC day.
	// +optional
	// +kubebuilder:validation:Minimum=0
	TokensPerDay int64 `json:"tokensPerDay,omitempty"`
}

// AgentApprovals is how held tool calls get decided at autonomy L1.
type AgentApprovals struct {
	// ApproverSecretRef is the Secret key holding the approver token.
	// Only the tool guard container gets it; the agent can't, so it can't
	// approve its own calls. Who can read this Secret is who can approve.
	// +optional
	ApproverSecretRef *SecretKeyRef `json:"approverSecretRef,omitempty"`

	// Timeout is how long a call waits for a decision (Go duration,
	// default 2m). No decision means no.
	// +optional
	// +kubebuilder:validation:Pattern=`^([0-9]+(ms|s|m|h))+$`
	Timeout string `json:"timeout,omitempty"`

	// Webhook, when set, is POSTed a JSON event for every held call, so a
	// chat bot can ask a person. Identifiers in the arguments are masked.
	// +optional
	Webhook string `json:"webhook,omitempty"`
}

// AgentRiskTier is how bad a mistake by an agent can be.
type AgentRiskTier string

// AgentRiskTier values.
const (
	AgentRiskLow    AgentRiskTier = "low"
	AgentRiskMedium AgentRiskTier = "medium"
	AgentRiskHigh   AgentRiskTier = "high"
)

// AgentAutonomy is how far an agent may act on its own.
type AgentAutonomy string

// AgentAutonomy values.
const (
	AutonomyL0 AgentAutonomy = "L0" // suggest: read-only tools only
	AutonomyL1 AgentAutonomy = "L1" // act with approval
	AutonomyL2 AgentAutonomy = "L2" // act, everything reviewed after
	AutonomyL3 AgentAutonomy = "L3" // unattended within budget
)

// AgentStatus reports observed state.
type AgentStatus struct {
	// Phase is the high-level lifecycle marker; see AgentPhase docs.
	// +optional
	Phase AgentPhase `json:"phase,omitempty"`

	// Endpoint is the in-cluster URL the agent's own HTTP surface
	// listens on, e.g. "http://my-agent.default.svc.cluster.local:8000".
	// +optional
	Endpoint string `json:"endpoint,omitempty"`

	// BoundModels lists the ModelRefs that resolved successfully at
	// the last reconcile. Useful for debugging (which of my refs is
	// causing WaitingForDeps?) and for auditors (what did this agent
	// actually talk to?).
	// +optional
	BoundModels []string `json:"boundModels,omitempty"`

	// BoundSkills mirrors BoundModels for Skill refs.
	// +optional
	BoundSkills []string `json:"boundSkills,omitempty"`

	// ObservedGeneration tracks the .metadata.generation we last reconciled.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Conditions are the standard K8s condition stream. Type values:
	//   "Available"    — Pod is running and /health has answered.
	//   "Progressing"  — Reconciler is making progress (image pull, start-up, dependency wait).
	//   "Degraded"     — Pod is crash-looping or a dependency Model/Skill went NotFound.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// Autonomy is the level the Agent actually runs at: spec.autonomy when
	// it carries passing eval evidence for it, otherwise L0. Empty when no
	// level is declared (nothing enforced).
	// +optional
	Autonomy AgentAutonomy `json:"autonomy,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=agt;agts
// +kubebuilder:printcolumn:name="Phase",type="string",JSONPath=".status.phase"
// +kubebuilder:printcolumn:name="Image",type="string",JSONPath=".spec.image"
// +kubebuilder:printcolumn:name="Endpoint",type="string",JSONPath=".status.endpoint"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"

// Agent is the schema for a user-provided agent container deployed and
// managed by BAIRAVS.
//
// An Agent packages a container the user built (in their agent framework
// of choice) and declares which Models and Skills it needs to reach. The
// operator wires those dependencies as env vars, waits for them to be
// Ready, then rolls the Agent Pod. This is the piece that makes the
// three-layer story ("Model + Skill + user code") a single deployable
// graph.
type Agent struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   AgentSpec   `json:"spec,omitempty"`
	Status AgentStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// AgentList is the K8s standard list wrapper for Agent.
type AgentList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Agent `json:"items"`
}

func init() {
	SchemeBuilder.Register(&Agent{}, &AgentList{})
}

// ToolRules returns the agent's rules for a Skill, by its name in skillRefs;
// nil = none.
func (in *Agent) ToolRules(skill string) *AgentToolRules {
	for i := range in.Spec.Tools {
		if r := &in.Spec.Tools[i]; r.Skill == skill && len(r.Allow)+len(r.Approve)+len(r.Deny)+len(r.Outside) > 0 {
			return r
		}
	}
	return nil
}

// GoesOnAlert reports whether something can put the agent on alert, which
// takes a tool guard in front of every one of its Skills.
func (in *Agent) GoesOnAlert() bool {
	for i := range in.Spec.Tools {
		if len(in.Spec.Tools[i].Outside) > 0 {
			return true
		}
	}
	return in.Spec.OnInjection == "ask"
}

// Dependencies lists the Models and Skills the agent uses as "namespace/name",
// sorted. Autonomy evidence records them (with the image): evidence only
// counts for the agent it was earned with.
func (in *Agent) Dependencies() (models, skills []string) {
	names := func(refs []LocalObjectReference) []string {
		out := make([]string, 0, len(refs))
		for _, r := range refs {
			ns := r.Namespace
			if ns == "" {
				ns = in.Namespace
			}
			out = append(out, ns+"/"+r.Name)
		}
		sort.Strings(out)
		return out
	}
	return names(in.Spec.ModelRefs), names(in.Spec.SkillRefs)
}
