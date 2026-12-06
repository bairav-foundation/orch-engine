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
