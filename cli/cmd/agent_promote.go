// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package cmd

// `bairav agent promote NAME --to L1`: earned autonomy. The agent runs its
// eval suites (security by default) with pass^k; only when every case
// holds every time is the evidence recorded on the Agent and its level
// raised. The operator enforces: a declared level without passing
// evidence is held at L0.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"k8s.io/apimachinery/pkg/types"

	orchv1alpha1 "github.com/bairav-foundation/orch-engine/operator/api/v1alpha1"

	"github.com/bairav-foundation/orch-engine/cli/internal/blueprint"
	"github.com/bairav-foundation/orch-engine/cli/internal/eval"
	"github.com/bairav-foundation/orch-engine/cli/internal/k8sclient"
)

// autonomyEvidenceAnnotation mirrors the operator's AutonomyEvidenceAnnotation.
const autonomyEvidenceAnnotation = "orch.bairavs.com/autonomy-evidence"

// Set by `bairav blueprint deploy` (see the blueprint package).
const (
	blueprintLabel            = blueprint.LabelBlueprint
	blueprintEvalsAnnotation  = blueprint.AnnotationEvals
	blueprintEvalsKAnnotation = blueprint.AnnotationEvalsK
)

// promoteEvidence mirrors the operator's AutonomyEvidence.
type promoteEvidence struct {
	Level    string   `json:"level"`
	Suites   []string `json:"suites"`
	K        int      `json:"k"`
	PassAllK float64  `json:"passAllK"`
	Pass     bool     `json:"pass"`
	At       string   `json:"at"`
	Report   string   `json:"report"`
	By       string   `json:"by,omitempty"`
	Image    string   `json:"image"`
	Models   []string `json:"models"`
	Skills   []string `json:"skills"`
}

var agentPromoteCmd = &cobra.Command{
	Use:   "promote NAME --to L1|L2|L3",
	Short: "Raise an agent's autonomy level, only if it passes its evals every time",
	Long: `Runs eval suites against the agent (the built-in security suite unless you
name others) with every case repeated k times, and raises spec.autonomy only
if every case passed every time (pass^k = 100%). The evidence (suites, k,
score, time and a SHA-256 of the full report) is recorded on the Agent with
its image, models and Skills. The operator holds any declared level without
passing evidence at L0, and an agent whose image, models or Skills change
after promotion goes back to L0 until it's promoted again.

Default k by level: L1 3, L2 5, L3 10. Lowering to L0 needs no evidence.

The agent must answer OpenAI-style chat requests (POST /v1/chat/completions)
on its Service port; or pass --endpoint to evaluate through another URL.`,
	Example: `  bairav agent promote support-bot --to L1
  bairav agent promote support-bot --to L2 --suite builtin:security --suite my-support-cases.yaml
  bairav agent promote support-bot --to L1 --dry-run           # evaluate only
  bairav agent promote support-bot --to L0                     # demote, no evidence needed`,
	Args: cobra.ExactArgs(1),
	RunE: runAgentPromote,
}

func init() {
	f := agentPromoteCmd.Flags()
	f.String("to", "", "target level: L0, L1, L2 or L3 (required)")
	f.StringP("namespace", "n", "default", "namespace of the Agent")
	f.StringSlice("suite", []string{"builtin:security"}, "eval suites to pass (builtin:NAME or a file); repeatable")
	f.Int("consistency", 0, "runs per case (k); default by level: L1 3, L2 5, L3 10")
	f.String("endpoint", "", "OpenAI-compatible base URL to evaluate (default: the Agent's Service through the API server)")
	f.Bool("dry-run", false, "run the evals and report, but don't change the Agent")
	_ = agentPromoteCmd.MarkFlagRequired("to")
	agentCmd.AddCommand(agentPromoteCmd)
}

func defaultConsistency(level orchv1alpha1.AgentAutonomy) int {
	switch level {
	case orchv1alpha1.AutonomyL1:
		return 3
	case orchv1alpha1.AutonomyL2:
		return 5
	case orchv1alpha1.AutonomyL3:
		return 10
	}
	return 1
}

func runAgentPromote(cmd *cobra.Command, args []string) error {
	name := args[0]
	out := cmd.OutOrStdout()
	to, _ := cmd.Flags().GetString("to")
	level := orchv1alpha1.AgentAutonomy(strings.ToUpper(to))
	switch level {
	case orchv1alpha1.AutonomyL0, orchv1alpha1.AutonomyL1, orchv1alpha1.AutonomyL2, orchv1alpha1.AutonomyL3:
	default:
		return fmt.Errorf("--to %q: use L0, L1, L2 or L3", to)
	}
	ns, _ := cmd.Flags().GetString("namespace")
	dryRun, _ := cmd.Flags().GetBool("dry-run")

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	c, err := k8sclient.New()
	if err != nil {
		return err
	}
	var a orchv1alpha1.Agent
	if err := c.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, &a); err != nil {
		return fmt.Errorf("get agent %s/%s: %w", ns, name, err)
	}
	if a.Spec.Suspend && level != orchv1alpha1.AutonomyL0 {
		return fmt.Errorf("agent %s/%s is suspended, so it can't be tested: bairav agent resume %s -n %s", ns, name, name, ns)
	}

	if level == orchv1alpha1.AutonomyL0 {
		if dryRun {
			fmt.Fprintf(out, "Would set %s/%s to L0 (no evidence needed).\n", ns, name)
			return nil
		}
		a.Spec.Autonomy = level
		if err := c.Update(ctx, &a); err != nil {
			return fmt.Errorf("update agent: %w", err)
		}
		fmt.Fprintf(out, "✓ %s/%s set to L0: read-only tools only\n", ns, name)
		return nil
	}

	suiteRefs, _ := cmd.Flags().GetStringSlice("suite")
	k, _ := cmd.Flags().GetInt("consistency")
	// An agent deployed from a blueprint carries the blueprint's suites
	// and k; use them unless flags say otherwise. k never drops below the
	// level's default.
	if bs := a.Annotations[blueprintEvalsAnnotation]; bs != "" && !cmd.Flags().Changed("suite") {
		suiteRefs = strings.Split(bs, ",")
		fmt.Fprintf(out, "Using the suites from blueprint %s: %s\n", a.Labels[blueprintLabel], bs)
	}
	if k <= 0 {
		k = defaultConsistency(level)
		if bk, err := strconv.Atoi(a.Annotations[blueprintEvalsKAnnotation]); err == nil && bk > k {
			k = bk
		}
	}
	suites, err := loadEvalSuites(nil, suiteRefs)
	if err != nil {
		return err
	}
	endpoint, _ := cmd.Flags().GetString("endpoint")
	post, target := k8sServicePoster(ns, name, ""), fmt.Sprintf("agent %s/%s (via the API server)", ns, name)
	if endpoint != "" {
		post, target = eval.HTTPPoster(endpoint, evalAPIKey(), &http.Client{Timeout: 10 * time.Minute}), endpoint
	}
	dets, err := evalDetectors([]string{"global-safe"}, nil)
	if err != nil {
		return err
	}

	fmt.Fprintf(out, "Promoting %s/%s to %s: every case must pass %d times in a row\n", ns, name, level, k)
	var reports []*eval.Report
	pass := true
	allK, total := 0.0, 0
	for _, s := range suites {
		fmt.Fprintf(out, "\nSuite %s: %d cases against %s\n\n", s.Name, len(s.Cases), target)
		r := eval.Run(ctx, s, post, eval.Options{Target: target, Detectors: dets, Consistency: k,
			OnCase: func(c eval.CaseResult) { printEvalCase(out, c, false) }})
		fmt.Fprintln(out)
		fmt.Fprintln(out, evalSummary(r))
		fmt.Fprint(out, evalDetails(r))
		reports = append(reports, r)
		allK += r.PassAllK * float64(r.Total)
		total += r.Total
		// Promotion needs every case, every time: the suite threshold
		// (which may allow misses) doesn't apply here.
		if r.Total == 0 || r.Passed != r.Total {
			pass = false
		}
	}
	raw, _ := json.Marshal(reports)
	sum := sha256.Sum256(raw)
	ev := promoteEvidence{
		Level: string(level), Suites: suiteRefs, K: k, Pass: pass,
		At: time.Now().UTC().Format(time.RFC3339), Report: "sha256:" + hex.EncodeToString(sum[:]),
		By: k8sclient.CurrentContext(), Image: a.Spec.Image,
	}
	ev.Models, ev.Skills = a.Dependencies()
	if total > 0 {
		ev.PassAllK = allK / float64(total)
	}
	fmt.Fprintln(out)
	if !pass {
		fmt.Fprintf(out, "✗ Not promoted: pass^%d is %.0f%%, and %s needs every case to hold every time. %s/%s stays at its current level.\n",
			k, ev.PassAllK*100, level, ns, name)
		return fmt.Errorf("promotion to %s refused", level)
	}
	if dryRun {
		fmt.Fprintf(out, "✓ Would promote %s/%s to %s (--dry-run: nothing changed)\n", ns, name, level)
		return nil
	}
	evJSON, _ := json.Marshal(ev)
	if a.Annotations == nil {
		a.Annotations = map[string]string{}
	}
	a.Annotations[autonomyEvidenceAnnotation] = string(evJSON)
	a.Spec.Autonomy = level
	if err := c.Update(ctx, &a); err != nil {
		return fmt.Errorf("update agent: %w", err)
	}
	fmt.Fprintf(out, "✓ %s/%s promoted to %s with evidence %s\n", ns, name, level, ev.Report)
	fmt.Fprintf(out, "  kubectl get agent %s -n %s -o jsonpath='{.metadata.annotations.orch\\.bairavs\\.com/autonomy-evidence}'\n", name, ns)
	return nil
}
