// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package report

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

var now = time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)

const commit = "91cad51170dc346986eccefdc2dd33a9da36ead9"

// A support-desk agent deployed from its blueprint, promoted to L1.
func goodInput() Input {
	return Input{
		Namespace: "support", Name: "support-desk", Image: "acme/bot:1", Phase: "Ready",
		Owner: "support-platform", Goal: "answer order questions", RiskTier: "medium",
		Autonomy: "L1", EffectiveAutonomy: "L1",
		Evidence: &Evidence{Level: "L1", Suites: []string{"builtin:basics", "builtin:security"}, K: 3, PassAllK: 1, Pass: true,
			At: "2026-12-20T10:00:00Z", Report: "sha256:abc", By: "k3d-bairavs"},
		Blueprint: "support-desk", BlueprintSource: "builtin:support-desk",
		Egress: &Egress{Mode: "restricted"},
		Models: []Model{{Ref: "support/support-model", Found: true, Phase: "Ready", Repo: "Qwen/Qwen2.5-1.5B-Instruct-GGUF",
			File: "q4_k_m.gguf", Revision: commit, SHA256: "e3b0", DLP: "support-desk-dlp"}},
		Skills:   []Skill{{Ref: "support/crm", Found: true, Phase: "Ready", Image: "acme/crm:2", DLP: "support-desk-dlp", PinnedTools: 2}},
		Policies: []Policy{{Ref: "support/support-desk-dlp", Found: true, Packs: []string{"global-safe", "india"}, DefaultAction: "redact", Direction: "both", Attachments: "redact"}},
	}
}

func byID(r Report) map[string]Check {
	m := map[string]Check{}
	for _, c := range r.Checks {
		m[c.ID] = c
	}
	return m
}

func TestGoodAgentHasNoGaps(t *testing.T) {
	r := Build(goodInput(), now)
	if r.Gaps() != 0 || r.Warnings() != 0 {
		t.Fatalf("want a clean report, got:\n%s", r.Text())
	}
	cov := map[string]Coverage{}
	for _, c := range r.Coverage {
		cov[c.ASI] = c
	}
	if cov["ASI01"].Status != OK || cov["ASI04"].Status != OK || cov["ASI03"].Status != OK {
		t.Fatalf("coverage: %+v", r.Coverage)
	}
	if cov["ASI07"].Status != "none" || cov["ASI07"].Total != 0 {
		t.Fatalf("nothing checks ASI07, so it must say so: %+v", cov["ASI07"])
	}
}

func TestUnmanagedOpenAgent(t *testing.T) {
	in := Input{Namespace: "default", Name: "bot", Image: "x", RiskTier: "high",
		Models: []Model{{Ref: "default/qwen", Found: true, Repo: "Qwen/x", Revision: "main"}},
		Skills: []Skill{{Ref: "default/echo", Found: true, Image: "echo"}}}
	c := byID(Build(in, now))
	for id, want := range map[string]string{
		"autonomy": Gap, "model-dlp": Gap, "model-pin": Warn, "skill-dlp": Gap,
		"egress": Gap, "attachments": Gap, "owner": Warn, "goal": Warn,
	} {
		if c[id].Status != want {
			t.Errorf("%s: want %s, got %s (%s)", id, want, c[id].Status, c[id].Msg)
		}
	}
	if _, ok := c["tool-pin"]; ok {
		t.Error("an unproxied skill can't be pinned: report the missing proxy, not a pin warning")
	}
}

func TestHeldAndEvidence(t *testing.T) {
	in := goodInput()
	in.Autonomy, in.EffectiveAutonomy = "L2", "L0"
	in.AutonomyMessage = "the eval evidence is for L1, but spec.autonomy is L2; held at L0"
	c := byID(Build(in, now))
	if c["autonomy"].Status != Warn || !strings.Contains(c["autonomy"].Fix, "--to L2") {
		t.Fatalf("held: %+v", c["autonomy"])
	}
	if _, ok := c["evidence"]; ok {
		t.Fatal("running at L0: evidence isn't required")
	}

	in = goodInput()
	in.Evidence.Suites = []string{"builtin:basics"}
	in.Evidence.At = "2026-08-01T00:00:00Z"
	c = byID(Build(in, now))
	if c["evidence-security"].Status != Warn || c["evidence-age"].Status != Warn {
		t.Fatalf("no security suite, old evidence: %+v %+v", c["evidence-security"], c["evidence-age"])
	}

	in = goodInput()
	in.Evidence = nil
	if c := byID(Build(in, now)); c["evidence"].Status != Gap {
		t.Fatalf("above L0 with no evidence: %+v", c["evidence"])
	}
}

func TestCloudRemoteAndMissing(t *testing.T) {
	in := goodInput()
	in.Models = []Model{{Ref: "support/gpt", Found: true, Provider: "openai"}, {Ref: "support/gone"}}
	in.Skills = []Skill{{Ref: "support/remote", Found: true, URL: "https://mcp.example.com/sse"}}
	c := byID(Build(in, now))
	if c["model-dlp"].Status != OK || c["model-pin"].Status != OK {
		t.Fatalf("cloud models: gateway DLP, nothing to pin: %+v %+v", c["model-dlp"], c["model-pin"])
	}
	if c["skill-dlp"].Status != OK || c["tool-pin"].Status != Warn {
		t.Fatalf("remote skill: gateway, tools not approved: %+v %+v", c["skill-dlp"], c["tool-pin"])
	}
	if c["refs"].Status != Gap || !strings.Contains(c["refs"].Msg, "model support/gone") {
		t.Fatalf("missing ref: %+v", c["refs"])
	}
}

func TestFormats(t *testing.T) {
	in := goodInput()
	in.Goal = "orders | refunds"
	r := Build(in, now)
	txt := r.Text()
	for _, want := range []string{"Agent support/support-desk", "evidence  L1: pass^3 100%", "q4_k_m.gguf", "@91cad51170dc, sha256 pinned", "2 tools approved", "ASI07"} {
		if !strings.Contains(txt, want) {
			t.Errorf("text missing %q:\n%s", want, txt)
		}
	}
	md := r.Markdown()
	if !strings.Contains(md, `orders \| refunds`) || !strings.Contains(md, "## Checks") {
		t.Errorf("markdown:\n%s", md)
	}
	b, err := json.Marshal(r)
	if err != nil || !strings.Contains(string(b), `"owaspCoverage"`) {
		t.Fatalf("json: %v %s", err, b)
	}
}
