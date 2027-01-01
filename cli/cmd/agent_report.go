// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package cmd

// `bairav agent report NAME`: one page a reviewer can sign off on. Who
// answers for the agent, how far it may act and on what eval evidence,
// what guards its models and tools, where it may send data, and which
// OWASP agentic risks that covers. Text for a terminal, markdown for a
// pull request or ticket, JSON for tooling; --strict fails on any gap.

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"

	orchv1alpha1 "github.com/bairav-foundation/orch-engine/operator/api/v1alpha1"

	"github.com/bairav-foundation/orch-engine/cli/internal/k8sclient"
	"github.com/bairav-foundation/orch-engine/cli/internal/report"
)

var agentReportCmd = &cobra.Command{
	Use:   "report NAME",
	Short: "One review page for an agent: owner, autonomy and evidence, DLP, tools, egress, OWASP coverage",
	Long: `Reads the Agent and everything it uses (Models, Skills, DLP policies) and
checks the setup: is someone named as owner, is autonomy managed and backed
by eval evidence, does DLP sit in front of every model and tool, are models
and tools pinned, is egress restricted, are uploads read. Each check names
the OWASP agentic risk it covers, and the report ends with coverage per
risk, including the ones nothing here checks.

Gaps are things to fix before the agent carries real data; warnings are
worth a look. --strict exits non-zero on any gap, for CI or a release gate.`,
	Example: `  bairav agent report support-desk -n support
  bairav agent report support-desk -n support --format markdown > review.md
  bairav agent report support-desk -n support --format json | jq '.checks[] | select(.status=="gap")'
  bairav agent report support-desk -n support --strict          # exit 1 on a gap`,
	Args: cobra.ExactArgs(1),
	RunE: runAgentReport,
}

func init() {
	f := agentReportCmd.Flags()
	f.StringP("namespace", "n", "default", "namespace of the Agent")
	f.String("format", "text", "text, markdown or json")
	f.Bool("strict", false, "exit non-zero if any check is a gap")
	agentCmd.AddCommand(agentReportCmd)
}

func runAgentReport(cmd *cobra.Command, args []string) error {
	ns, _ := cmd.Flags().GetString("namespace")
	format, _ := cmd.Flags().GetString("format")
	strict, _ := cmd.Flags().GetBool("strict")
	switch format {
	case "text", "markdown", "md", "json":
	default:
		return fmt.Errorf("--format %q: use text, markdown or json", format)
	}

	c, err := k8sclient.New()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	var a orchv1alpha1.Agent
	if err := c.Get(ctx, types.NamespacedName{Namespace: ns, Name: args[0]}, &a); err != nil {
		return fmt.Errorf("get agent %s/%s: %w", ns, args[0], err)
	}
	in := report.Input{
		Namespace: a.Namespace, Name: a.Name, Image: a.Spec.Image, Phase: string(a.Status.Phase), Suspended: a.Spec.Suspend,
		Owner: a.Spec.Owner, Goal: a.Spec.Goal, RiskTier: string(a.Spec.RiskTier),
		Autonomy: string(a.Spec.Autonomy), EffectiveAutonomy: string(a.Status.Autonomy),
		Blueprint: a.Labels[blueprintLabel], BlueprintSource: a.Annotations["orch.bairavs.com/blueprint-source"],
	}
	if cond := meta.FindStatusCondition(a.Status.Conditions, "AutonomyEnforced"); cond != nil {
		in.AutonomyMessage = cond.Message
	}
	if raw := a.Annotations[autonomyEvidenceAnnotation]; raw != "" {
		var ev report.Evidence
		if err := json.Unmarshal([]byte(raw), &ev); err != nil {
			in.EvidenceError = err.Error()
		} else {
			in.Evidence = &ev
		}
	}
	if s := a.Annotations[blueprintEvalsAnnotation]; s != "" {
		in.BlueprintSuites = strings.Split(s, ",")
		in.BlueprintK, _ = strconv.Atoi(a.Annotations[blueprintEvalsKAnnotation])
	}
	if e := a.Spec.Egress; e != nil {
		in.Egress = &report.Egress{Mode: string(e.Mode)}
		for _, r := range e.Allow {
			s := r.CIDR
			if len(r.Ports) > 0 {
				ps := make([]string, len(r.Ports))
				for i, p := range r.Ports {
					ps[i] = strconv.Itoa(int(p))
				}
				s += ":" + strings.Join(ps, ",")
			}
			in.Egress.Allow = append(in.Egress.Allow, s)
		}
	}

	// DLP policies are looked up once each, in the namespace of whatever
	// references them.
	policyRefs := []string{}
	seen := map[string]bool{}
	addPolicy := func(namespace string, ref *orchv1alpha1.LocalObjectReference) string {
		if ref == nil || ref.Name == "" {
			return ""
		}
		key := namespace + "/" + ref.Name
		if !seen[key] {
			seen[key] = true
			policyRefs = append(policyRefs, key)
		}
		return ref.Name
	}
	in.AgentDLP = addPolicy(a.Namespace, a.Spec.DLPRef)
	if ap := a.Spec.Approvals; ap != nil && ap.ApproverSecretRef != nil {
		in.ApproverSecret = ap.ApproverSecretRef.Name
	}
	in.MaxRefusals, in.OnInjection = int(a.Spec.MaxRefusals), a.Spec.OnInjection
	if b := a.Spec.Budget; b != nil {
		in.BudgetRPM, in.BudgetTokens = int(b.RequestsPerMinute), b.TokensPerDay
	}

	for _, ref := range a.Spec.ModelRefs {
		mns := refNamespace(ref, a.Namespace)
		m := report.Model{Ref: mns + "/" + ref.Name}
		var obj orchv1alpha1.Model
		err := c.Get(ctx, types.NamespacedName{Namespace: mns, Name: ref.Name}, &obj)
		switch {
		case apierrors.IsNotFound(err):
		case err != nil:
			return fmt.Errorf("get model %s: %w", m.Ref, err)
		default:
			m.Found, m.Phase = true, string(obj.Status.Phase)
			m.Provider, m.Repo, m.File = obj.Spec.Provider, obj.Spec.Repo, obj.Spec.File
			m.Revision, m.SHA256 = obj.Spec.Revision, obj.Spec.SHA256
			m.DLP = addPolicy(mns, obj.Spec.DLPRef)
			m.AccessToken = obj.Spec.AccessTokenSecretRef != nil || obj.Spec.AgentsOnly
		}
		in.Models = append(in.Models, m)
	}
	for _, ref := range a.Spec.SkillRefs {
		sns := refNamespace(ref, a.Namespace)
		s := report.Skill{Ref: sns + "/" + ref.Name}
		var obj orchv1alpha1.Skill
		err := c.Get(ctx, types.NamespacedName{Namespace: sns, Name: ref.Name}, &obj)
		switch {
		case apierrors.IsNotFound(err):
		case err != nil:
			return fmt.Errorf("get skill %s: %w", s.Ref, err)
		default:
			s.Found, s.Phase = true, string(obj.Status.Phase)
			s.Image, s.URL, s.PinnedTools = obj.Spec.Image, obj.Spec.URL, len(obj.Spec.ToolsPin)
			s.DLP = addPolicy(sns, obj.Spec.DLPRef)
			s.AccessToken = obj.Spec.AccessTokenSecretRef != nil || obj.Spec.AgentsOnly
		}
		if r := a.ToolRules(ref.Name); r != nil {
			s.AllowTools, s.ApproveTools, s.DenyTools, s.OutsideTools = r.Allow, r.Approve, r.Deny, r.Outside
		}
		in.Skills = append(in.Skills, s)
	}
	for _, key := range policyRefs {
		pns, name, _ := strings.Cut(key, "/")
		p := report.Policy{Ref: key}
		var obj orchv1alpha1.DLPPolicy
		err := c.Get(ctx, types.NamespacedName{Namespace: pns, Name: name}, &obj)
		switch {
		case apierrors.IsNotFound(err):
		case err != nil:
			return fmt.Errorf("get DLPPolicy %s: %w", key, err)
		default:
			p.Found = true
			p.Packs, p.CustomRules = obj.Spec.Packs, len(obj.Spec.CustomRules)
			p.DefaultAction, p.Direction = string(obj.Spec.DefaultAction), string(obj.Spec.Direction)
			p.Attachments = string(obj.Spec.Attachments)
			p.Instructions = string(obj.Spec.Instructions)
		}
		in.Policies = append(in.Policies, p)
	}

	r := report.Build(in, time.Now())
	out := cmd.OutOrStdout()
	switch format {
	case "json":
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		if err := enc.Encode(r); err != nil {
			return err
		}
	case "markdown", "md":
		fmt.Fprint(out, r.Markdown())
	default:
		fmt.Fprint(out, r.Text())
	}
	if strict && r.Gaps() > 0 {
		return fmt.Errorf("%d gap(s) in agent %s/%s", r.Gaps(), a.Namespace, a.Name)
	}
	return nil
}

func refNamespace(ref orchv1alpha1.LocalObjectReference, def string) string {
	if ref.Namespace != "" {
		return ref.Namespace
	}
	return def
}
