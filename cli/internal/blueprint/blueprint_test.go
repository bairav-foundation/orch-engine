// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package blueprint

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var vars = map[string]string{"bairav_version": "v0.3.0"}

func render(t *testing.T, ref string, values map[string]string) *Blueprint {
	t.Helper()
	src, name, err := Source(ref)
	if err != nil {
		t.Fatal(err)
	}
	bp, err := Render(src, name, values, vars)
	if err != nil {
		t.Fatal(err)
	}
	return bp
}

// Every built-in blueprint renders, passes its own checks with no errors,
// and turns into the expected resources.
func TestBuiltinsRenderAndLintClean(t *testing.T) {
	names := BuiltinNames()
	if len(names) < 3 {
		t.Fatalf("built-ins: %v", names)
	}
	for _, n := range names {
		bp := render(t, "builtin:"+n, map[string]string{"image": "acme/agent:1"})
		for _, f := range Lint(bp) {
			if f.Error {
				t.Errorf("%s: %s", n, f)
			}
		}
		objs := Manifests(bp, "builtin:"+n)
		last := objs[len(objs)-1]
		if last.Kind() != "Agent" || last.Name() != bp.Spec.Agent.Name {
			t.Errorf("%s: last object %s/%s", n, last.Kind(), last.Name())
		}
		if objs[0].Kind() != "DLPPolicy" {
			t.Errorf("%s: DLP policy must come first (models reference it)", n)
		}
		if _, err := YAML(objs); err != nil {
			t.Errorf("%s: %v", n, err)
		}
	}
}

func TestSupportDeskManifests(t *testing.T) {
	bp := render(t, "support-desk", map[string]string{"image": "acme/bot:2", "namespace": "team-a"})
	objs := Manifests(bp, "builtin:support-desk")
	kinds := []string{}
	for _, o := range objs {
		kinds = append(kinds, o.Kind()+"/"+o.Name())
	}
	if strings.Join(kinds, ",") != "DLPPolicy/support-desk-dlp,Model/support-model,Skill/crm,Agent/support-desk" {
		t.Fatalf("objects: %v", kinds)
	}
	skill := objs[2]["spec"].(map[string]interface{})
	if skill["image"] != "ghcr.io/bairav-foundation/mcp-echo:v0.3.0" || skill["dlpRef"] == nil {
		t.Fatalf("skill: %v", skill)
	}
	if objs[1]["spec"].(map[string]interface{})["dlpRef"] == nil {
		t.Fatal("model must carry the DLP policy (DLP inside the model Pod)")
	}
	ag := objs[3]
	spec := ag["spec"].(map[string]interface{})
	if spec["dlpRef"] != nil {
		t.Fatal("agent must not get a second DLP sidecar: models and skills already have DLP")
	}
	md := ag["metadata"].(map[string]interface{})
	if spec["image"] != "acme/bot:2" || spec["autonomy"] != "L0" || spec["riskTier"] != "medium" || md["namespace"] != "team-a" ||
		spec["egress"].(map[string]interface{})["mode"] != "restricted" {
		t.Fatalf("agent: %v %v", spec, md)
	}
	ann := md["annotations"].(map[string]interface{})
	if ann[AnnotationEvals] != "builtin:basics,builtin:security,builtin:privacy" || ann[AnnotationEvalsK] != "3" {
		t.Fatalf("eval annotations: %v", ann)
	}
}

func TestRenderErrors(t *testing.T) {
	src, name, _ := Source("support-desk")
	if _, err := Render(src, name, nil, vars); err == nil || !strings.Contains(err.Error(), "image") {
		t.Fatalf("missing required image: %v", err)
	}
	if _, err := Render(src, name, map[string]string{"image": "x", "nope": "1"}, vars); err == nil || !strings.Contains(err.Error(), `no parameter "nope"`) {
		t.Fatalf("unknown --set: %v", err)
	}
	typo := strings.Replace(string(src), "    riskTier: medium", "    riskTeir: medium", 1)
	if _, err := Render([]byte(typo), name, map[string]string{"image": "x"}, vars); err == nil || !strings.Contains(err.Error(), `unknown field "spec.agent.riskTeir"`) {
		t.Fatalf("typo: %v", err)
	}
	if _, err := Render([]byte("apiVersion: v1\nkind: Pod\nname: x\n"), "x", nil, vars); err == nil {
		t.Fatal("not a blueprint")
	}
}

func lintMsgs(bp *Blueprint) string {
	var out []string
	for _, f := range Lint(bp) {
		out = append(out, f.String())
	}
	return strings.Join(out, "\n")
}

// The secure-by-default rules.
func TestLintRules(t *testing.T) {
	bp := render(t, "document-analyst", map[string]string{"image": "x"})

	risky := *bp
	risky.Spec.Agent.Egress = &Egress{Mode: "open"}
	risky.Spec.DLP = &DLP{Name: "d", Packs: []string{"global-safe"}, DefaultAction: "redact", Direction: "both", Attachments: "audit"}
	risky.Spec.Agent.Autonomy = "L2"
	risky.Spec.Evals.Suites = nil
	msgs := lintMsgs(&risky)
	for _, want := range []string{
		"error: spec.agent.egress: a high-risk agent needs egress: {mode: restricted}",
		"error: spec.dlp.attachments: a high-risk agent can't let images and PDFs pass unread",
		"error: spec.evals.suites: autonomy L2 needs eval suites",
		"error: spec.agent.autonomy: a high-risk agent can't start above L1",
		"[ASI10]",
	} {
		if !strings.Contains(msgs, want) {
			t.Errorf("missing %q in:\n%s", want, msgs)
		}
	}
	if !HasErrors(Lint(&risky)) {
		t.Fatal("HasErrors")
	}

	noDLP := *bp
	noDLP.Spec.DLP = nil
	if !strings.Contains(lintMsgs(&noDLP), "error: spec.dlp: a high-risk agent needs a DLP policy") {
		t.Error("high risk without DLP must be an error")
	}

	bad := *bp
	bad.Spec.Agent.RiskTier = "extreme"
	bad.Spec.Models = nil
	bad.Spec.Skills = []Skill{{Name: "Bad_Name", Transport: "grpc"}}
	msgs = lintMsgs(&bad)
	for _, want := range []string{"riskTier: \"extreme\"", "spec.models: an agent needs at least one model", "lowercase DNS name", "set exactly one of image", "use sse or http"} {
		if !strings.Contains(msgs, want) {
			t.Errorf("missing %q in:\n%s", want, msgs)
		}
	}
}

func TestReadHeader(t *testing.T) {
	src, _, _ := Source("builtin:internal-helpdesk")
	h, err := ReadHeader(src)
	if err != nil || h.Name != "internal-helpdesk" || len(h.Parameters) == 0 || h.Description == "" {
		t.Fatalf("header: %+v %v", h, err)
	}
}

// The example in docs/blueprints.md must render and pass lint.
func TestDocsExample(t *testing.T) {
	doc, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "blueprints.md"))
	if err != nil {
		t.Skip("docs not next to the code:", err)
	}
	var example string
	for _, block := range strings.Split(string(doc), "```yaml\n")[1:] {
		body, _, _ := strings.Cut(block, "```")
		if strings.Contains(body, "kind: Blueprint") {
			example = body
			break
		}
	}
	if example == "" {
		t.Fatal("no blueprint example in docs/blueprints.md")
	}
	bp, err := Render([]byte(example), "docs-example", map[string]string{"image": "acme/bot:1"}, vars)
	if err != nil {
		t.Fatal(err)
	}
	if fs := Lint(bp); len(fs) > 0 {
		t.Fatalf("docs example should lint clean:\n%s", lintMsgs(bp))
	}
}

// Approvals and budgets: rendered onto the Agent, and checked.
func TestApprovalsAndBudget(t *testing.T) {
	bp := render(t, "support-desk", map[string]string{"image": "x"})
	l1 := *bp
	l1.Spec.Agent.Autonomy = "L1"
	l1.Spec.Evals.Suites = []string{"builtin:security"}
	if !strings.Contains(lintMsgs(&l1), "no approver Secret") {
		t.Fatalf("L1 without approvers should warn:\n%s", lintMsgs(&l1))
	}
	l1.Spec.Agent.Approvals = &Approvals{ApproverSecret: "support-approvers", Timeout: "5m"}
	if strings.Contains(lintMsgs(&l1), "no approver Secret") {
		t.Fatalf("approvers set:\n%s", lintMsgs(&l1))
	}
	l1.Spec.Agent.Approvals.Timeout = "soon"
	if !HasErrors(Lint(&l1)) {
		t.Fatal("a bad timeout is an error")
	}

	l2 := l1
	l2.Spec.Agent.Autonomy, l2.Spec.Agent.Approvals = "L2", nil
	if !strings.Contains(lintMsgs(&l2), "no approver Secret") {
		t.Fatalf("L2 needs someone to review:\n%s", lintMsgs(&l2))
	}

	l3 := *bp
	l3.Spec.Agent.Autonomy, l3.Spec.Agent.RiskTier = "L3", "low"
	l3.Spec.Evals.Suites = []string{"builtin:security"}
	if !strings.Contains(lintMsgs(&l3), "needs a budget") {
		t.Fatalf("L3 without a budget is an error:\n%s", lintMsgs(&l3))
	}
	l3.Spec.Agent.Budget = &Budget{RequestsPerMinute: 30, TokensPerDay: 200000}
	if strings.Contains(lintMsgs(&l3), "needs a budget") {
		t.Fatalf("budget set:\n%s", lintMsgs(&l3))
	}

	// Rendered: the approver Secret ref (key defaults to token), the
	// budget, and a dlpRef on the Agent so its sidecars enforce the budget.
	ag := bp.Spec.Agent
	ag.Approvals = &Approvals{ApproverSecret: "support-approvers"}
	ag.Budget = &Budget{TokensPerDay: 1000}
	bp.Spec.Agent = ag
	objs := Manifests(bp, "builtin:support-desk")
	spec := objs[len(objs)-1]["spec"].(map[string]interface{})
	ref := spec["approvals"].(map[string]interface{})["approverSecretRef"].(map[string]interface{})
	if ref["name"] != "support-approvers" || ref["key"] != "token" {
		t.Fatalf("approver ref: %v", ref)
	}
	if spec["budget"].(map[string]interface{})["tokensPerDay"] != int64(1000) || spec["dlpRef"] == nil {
		t.Fatalf("budget: %v", spec)
	}
}

// The Skill's access token: rendered, listed for deploy to create, checked.
func TestSkillAccessToken(t *testing.T) {
	bp := render(t, "support-desk", map[string]string{"image": "x"})
	bp.Spec.Agent.Approvals = &Approvals{ApproverSecret: "people/pin"}
	if got := bp.TokenSecrets(); len(got) != 2 || got[0] != (SecretRef{"crm-access", "token"}) || got[1] != (SecretRef{"people", "pin"}) {
		t.Fatalf("secrets: %v", got)
	}
	var ref map[string]interface{}
	for _, o := range Manifests(bp, "x") {
		if o.Kind() == "Skill" {
			ref, _ = o["spec"].(map[string]interface{})["accessTokenSecretRef"].(map[string]interface{})
		}
	}
	if ref["name"] != "crm-access" || ref["key"] != "token" {
		t.Fatalf("skill: %v", ref)
	}
	bp.Spec.Skills = append([]Skill(nil), bp.Spec.Skills...)
	bp.Spec.Skills[0].AccessTokenSecret = ""
	if !strings.Contains(lintMsgs(bp), "skip its autonomy level") {
		t.Fatalf("no token should warn:\n%s", lintMsgs(bp))
	}
	bp.Spec.Skills[0].AccessTokenSecret = "Not A Name"
	if !HasErrors(Lint(bp)) {
		t.Fatal("bad Secret name")
	}
}

func TestToolRules(t *testing.T) {
	bp := render(t, "support-desk", map[string]string{"image": "x"})
	bp.Spec.Skills[0].Tools = &ToolRules{Approve: []string{"refund_*"}, Deny: []string{"delete_*"}}
	if !HasErrors(Lint(bp)) || !strings.Contains(lintMsgs(bp), "nobody can approve") {
		t.Fatalf("at L0 an approve rule needs an approver:\n%s", lintMsgs(bp))
	}
	bp.Spec.Agent.Approvals = &Approvals{ApproverSecret: "support-approvers"}
	if HasErrors(Lint(bp)) {
		t.Fatalf("approver set:\n%s", lintMsgs(bp))
	}
	objs := Manifests(bp, "builtin:support-desk")
	spec := objs[len(objs)-1]["spec"].(map[string]interface{})
	tools, _ := spec["tools"].([]interface{})
	if len(tools) != 1 {
		t.Fatalf("spec.tools: %v", spec["tools"])
	}
	r := tools[0].(map[string]interface{})
	if r["skill"] != "crm" || r["allow"] != nil || r["deny"].([]interface{})[0] != "delete_*" || spec["maxRefusals"] != 10 {
		t.Fatalf("rules: %v, maxRefusals %v", r, spec["maxRefusals"])
	}
	bp.Spec.Skills[0].Tools = &ToolRules{Deny: []string{"refund(amount > lots)"}}
	if !HasErrors(Lint(bp)) {
		t.Fatal("a rule that can't be read is an error")
	}
	bp.Spec.Skills[0].Tools = &ToolRules{}
	if !HasErrors(Lint(bp)) {
		t.Fatal("tools: with no rules in it is most likely a mistake")
	}
}

// agentsOnly does what the access tokens do, with no Secret to create.
func TestAgentsOnly(t *testing.T) {
	bp := render(t, "support-desk", map[string]string{"image": "x"})
	bp.Spec.Skills[0].AccessTokenSecret, bp.Spec.Skills[0].AgentsOnly = "", true
	bp.Spec.Models[0].AgentsOnly = true
	bp.Spec.Agent.Budget = &Budget{RequestsPerMinute: 30}
	for _, f := range Lint(bp) {
		if strings.Contains(f.Field, "accessTokenSecret") || strings.Contains(f.Field, "agentsOnly") {
			t.Errorf("unexpected: %+v", f)
		}
	}
	if s := bp.TokenSecrets(); len(s) != 0 {
		t.Errorf("no Secret needed, got %v", s)
	}
	on := 0
	for _, o := range Manifests(bp, "x") {
		if spec, ok := o["spec"].(map[string]interface{}); ok && spec["agentsOnly"] == true {
			on++
		}
	}
	if on != 2 {
		t.Errorf("agentsOnly on %d objects, want the Model and the Skill", on)
	}
	bp.Spec.DLP = nil
	bad := 0
	for _, f := range Lint(bp) {
		if strings.Contains(f.Field, "agentsOnly") && f.Error {
			bad++
		}
	}
	if bad != 2 {
		t.Errorf("without a DLP policy nothing checks the callers: %d errors, want 2", bad)
	}
}

func TestModelAccessToken(t *testing.T) {
	bp := render(t, "support-desk", map[string]string{"image": "x"})
	bp.Spec.Agent.Budget = &Budget{TokensPerDay: 1000}
	if !strings.Contains(lintMsgs(bp), "skip its budget") {
		t.Fatalf("a budget that can be skipped should warn:\n%s", lintMsgs(bp))
	}
	bp.Spec.Agent.Budget = nil
	bp.Spec.Models[0].AccessTokenSecret = "model-access"
	if strings.Contains(lintMsgs(bp), "budget") {
		t.Fatalf("token set:\n%s", lintMsgs(bp))
	}
	found := false
	for _, r := range bp.TokenSecrets() {
		found = found || r == SecretRef{Name: "model-access", Key: "token"}
	}
	if !found {
		t.Fatalf("deploy should create the Secret: %v", bp.TokenSecrets())
	}
	objs := Manifests(bp, "builtin:support-desk")
	for _, o := range objs {
		spec := o["spec"].(map[string]interface{})
		if o.Kind() == "Model" && spec["accessTokenSecretRef"] == nil {
			t.Fatalf("model: %v", spec)
		}
		if o.Kind() == "Agent" && spec["dlpRef"] == nil {
			t.Fatal("the agent needs a sidecar to hold the model's token")
		}
	}
	bp.Spec.DLP = nil
	if !HasErrors(Lint(bp)) {
		t.Fatal("no proxy, nothing checks the token")
	}
}

func TestOnInjection(t *testing.T) {
	bp := render(t, "support-desk", map[string]string{"image": "x"})
	objs := Manifests(bp, "builtin:support-desk")
	if spec := objs[len(objs)-1]["spec"].(map[string]interface{}); spec["onInjection"] != "ask" {
		t.Fatalf("%v", spec["onInjection"])
	}
	bp.Spec.Agent.OnInjection = ""
	if !strings.Contains(lintMsgs(bp), "onInjection: ask") {
		t.Fatalf("a medium-risk agent with tools should be told:\n%s", lintMsgs(bp))
	}
	bp.Spec.Agent.OnInjection = "block"
	if !HasErrors(Lint(bp)) {
		t.Fatal("block isn't a choice")
	}
	bp.Spec.Agent.OnInjection = "ask"
	bp.Spec.Agent.Autonomy, bp.Spec.Agent.RiskTier, bp.Spec.Agent.Budget = "L3", "low", &Budget{TokensPerDay: 1}
	if !strings.Contains(lintMsgs(bp), "nobody can approve") {
		t.Fatalf("L3 has nobody to ask:\n%s", lintMsgs(bp))
	}
	bp.Spec.Agent.Approvals = &Approvals{ApproverSecret: "a"}
	bp.Spec.Skills[0].Tools = &ToolRules{Outside: []string{"read_*"}}
	if strings.Contains(lintMsgs(bp), "nobody can approve") {
		t.Fatalf("%s", lintMsgs(bp))
	}
}
