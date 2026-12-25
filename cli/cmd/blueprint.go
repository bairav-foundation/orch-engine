// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package cmd

// `bairav blueprint`: deploy a whole agent setup (agent, models, tools, DLP
// policy, network limits, evals, autonomy level) from one YAML file, after
// checking it against secure-by-default rules.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	"github.com/bairav-foundation/orch-engine/cli/internal/blueprint"
	"github.com/bairav-foundation/orch-engine/cli/internal/hf"
	"github.com/bairav-foundation/orch-engine/cli/internal/k8sclient"
)

var blueprintCmd = &cobra.Command{
	Use:   "blueprint",
	Short: "Deploy a whole agent setup from one file, secure by default",
	Long: `A blueprint is one YAML file describing an agent and everything around it:
its models, its tools (MCP servers), its DLP policy, its network limits, the
eval suites it must pass and its autonomy level. You bring the agent image.

  bairav blueprint list
  bairav blueprint lint support-desk --set image=ghcr.io/acme/bot:1
  bairav blueprint deploy support-desk --set image=ghcr.io/acme/bot:1
  bairav blueprint render support-desk --set image=ghcr.io/acme/bot:1 > bot.yaml   # plain Kubernetes YAML
  bairav blueprint init --from support-desk > my-agent.yaml                      # start your own

Before deploying, every blueprint is checked: a medium- or high-risk agent
needs a DLP policy and restricted egress, a high-risk one must read or
block uploads, autonomy above L0 needs eval suites, and so on. Errors stop
the deploy; warnings are printed. Agents start at L0 (read-only tools)
until ` + "`bairav agent promote`" + ` records passing evals.`,
}

func init() {
	for _, c := range []*cobra.Command{blueprintLintCmd, blueprintRenderCmd, blueprintDeployCmd} {
		c.Flags().StringArray("set", nil, "parameter value, name=value (repeatable)")
	}
	blueprintDeployCmd.Flags().Bool("dry-run", false, "check and show what would be created, change nothing")
	blueprintDeployCmd.Flags().Bool("no-pin", false, "don't pin models to a commit and file SHA-256")
	blueprintInitCmd.Flags().String("from", "support-desk", "built-in blueprint to start from")
	blueprintCmd.AddCommand(blueprintListCmd, blueprintLintCmd, blueprintRenderCmd, blueprintDeployCmd, blueprintInitCmd)
	rootCmd.AddCommand(blueprintCmd)
}

var blueprintListCmd = &cobra.Command{
	Use:   "list",
	Short: "List the built-in blueprints",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		out := cmd.OutOrStdout()
		for _, n := range blueprint.BuiltinNames() {
			src, _, err := blueprint.Source(blueprint.BuiltinPrefix + n)
			if err != nil {
				return err
			}
			h, err := blueprint.ReadHeader(src)
			if err != nil {
				return err
			}
			fmt.Fprintf(out, "%s\n  %s\n", n, h.Description)
			var params []string
			for _, p := range h.Parameters {
				s := p.Name
				if p.Required {
					s += " (required)"
				}
				params = append(params, s)
			}
			fmt.Fprintf(out, "  parameters: %s\n\n", strings.Join(params, ", "))
		}
		fmt.Fprintln(out, "Deploy one: bairav blueprint deploy NAME --set image=<your agent image>")
		return nil
	},
}

var blueprintInitCmd = &cobra.Command{
	Use:   "init",
	Short: "Print a built-in blueprint to start your own from",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		from, _ := cmd.Flags().GetString("from")
		src, _, err := blueprint.Source(blueprint.BuiltinPrefix + strings.TrimPrefix(from, blueprint.BuiltinPrefix))
		if err != nil {
			return err
		}
		_, err = cmd.OutOrStdout().Write(src)
		return err
	},
}

var blueprintLintCmd = &cobra.Command{
	Use:   "lint BLUEPRINT",
	Short: "Check a blueprint against the secure-by-default rules",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		bp, _, err := loadBlueprint(cmd, args[0])
		if err != nil {
			return err
		}
		return printLint(cmd.OutOrStdout(), bp)
	},
}

var blueprintRenderCmd = &cobra.Command{
	Use:   "render BLUEPRINT",
	Short: "Print the Kubernetes resources a blueprint creates (kubectl apply -f -)",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		bp, source, err := loadBlueprint(cmd, args[0])
		if err != nil {
			return err
		}
		fs := blueprint.Lint(bp)
		for _, f := range fs {
			fmt.Fprintln(cmd.ErrOrStderr(), f)
		}
		if blueprint.HasErrors(fs) {
			return fmt.Errorf("blueprint %s has errors", bp.Name)
		}
		for _, s := range bp.TokenSecrets() {
			// Not in the output: a token doesn't belong in Git.
			fmt.Fprintf(cmd.ErrOrStderr(), "needs a Secret: kubectl create secret generic %s -n %s --from-literal=%s=\"$(openssl rand -hex 32)\"\n", s.Name, bp.Spec.Namespace, s.Key)
		}
		y, err := blueprint.YAML(blueprint.Manifests(bp, source))
		if err != nil {
			return err
		}
		_, err = io.WriteString(cmd.OutOrStdout(), y)
		return err
	},
}

var blueprintDeployCmd = &cobra.Command{
	Use:   "deploy BLUEPRINT",
	Short: "Check a blueprint and create (or update) its resources on Kubernetes",
	Args:  cobra.ExactArgs(1),
	RunE:  runBlueprintDeploy,
}

// loadBlueprint reads, fills in and parses a blueprint.
func loadBlueprint(cmd *cobra.Command, ref string) (*blueprint.Blueprint, string, error) {
	src, source, err := blueprint.Source(ref)
	if err != nil {
		return nil, "", err
	}
	sets, _ := cmd.Flags().GetStringArray("set")
	values := map[string]string{}
	for _, s := range sets {
		k, v, ok := strings.Cut(s, "=")
		if !ok || strings.TrimSpace(k) == "" {
			return nil, "", fmt.Errorf("--set %q: use name=value", s)
		}
		values[strings.TrimSpace(k)] = v
	}
	bp, err := blueprint.Render(src, source, values, map[string]string{"bairav_version": imageTag()})
	return bp, source, err
}

// balancedGGUF picks the Q4_K_M file when the repo has one: a blueprint's
// agent is judged by its evals, and 2- and 3-bit quants lose noticeably.
// Otherwise the smallest GGUF, as `model deploy` does. Set `file:` in the
// blueprint to choose yourself.
func balancedGGUF(files []hf.RepoFile) *hf.RepoFile {
	var best *hf.RepoFile
	for i := range files {
		p := strings.ToLower(files[i].Path)
		if strings.HasSuffix(p, ".gguf") && strings.Contains(p, "q4_k_m") && !strings.Contains(p, "-of-") {
			if best == nil || files[i].Size < best.Size {
				best = &files[i]
			}
		}
	}
	if best != nil {
		return best
	}
	return smallestGGUF(files)
}

// imageTag is the image tag matching this CLI: its version for releases,
// latest for dev builds.
func imageTag() string {
	if strings.HasPrefix(version, "v") && !strings.Contains(version, "dev") && !strings.Contains(version, "dirty") {
		return version
	}
	return "latest"
}

func printLint(out io.Writer, bp *blueprint.Blueprint) error {
	fs := blueprint.Lint(bp)
	sort.SliceStable(fs, func(i, j int) bool { return fs[i].Error && !fs[j].Error })
	for _, f := range fs {
		fmt.Fprintln(out, f)
	}
	if blueprint.HasErrors(fs) {
		return fmt.Errorf("blueprint %s has errors: fix them before deploying", bp.Name)
	}
	fmt.Fprintf(out, "✓ %s passes the secure-by-default checks (%d warnings)\n", bp.Name, len(fs))
	return nil
}

func runBlueprintDeploy(cmd *cobra.Command, args []string) error {
	out := cmd.OutOrStdout()
	bp, source, err := loadBlueprint(cmd, args[0])
	if err != nil {
		return err
	}
	if err := printLint(out, bp); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	if noPin, _ := cmd.Flags().GetBool("no-pin"); !noPin {
		c := hf.NewClient()
		for i := range bp.Spec.Models {
			m := &bp.Spec.Models[i]
			if m.Revision != "" && hf.IsCommit(m.Revision) && m.File != "" {
				continue
			}
			p, err := c.Pin(ctx, m.Repo, m.Revision, m.File, balancedGGUF)
			if err != nil {
				return pinErr(err)
			}
			m.File, m.Revision = p.File, p.Commit
			fmt.Fprintf(out, "Pinned:    %s @ %s, %s\n", m.Repo, short(p.Commit, 12), p.File)
		}
	}
	objs := blueprint.Manifests(bp, source)
	if dry, _ := cmd.Flags().GetBool("dry-run"); dry {
		y, err := blueprint.YAML(objs)
		if err != nil {
			return err
		}
		for _, s := range bp.TokenSecrets() {
			fmt.Fprintf(out, "Secret:    %s/%s, created with a random token if it doesn't exist\n", bp.Spec.Namespace, s.Name)
		}
		fmt.Fprintf(out, "\n# --dry-run: these %d resources would be created in %s (nothing changed)\n%s", len(objs), bp.Spec.Namespace, y)
		return nil
	}

	c, err := k8sclient.New()
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "\nContext:   %s\nNamespace: %s\n", k8sclient.CurrentContext(), bp.Spec.Namespace)
	if err := ensureNamespace(ctx, c, bp.Spec.Namespace, out); err != nil {
		return err
	}
	if err := ensureTokenSecrets(ctx, bp, out); err != nil {
		return err
	}
	for _, o := range objs {
		// Round-trip through JSON: unstructured objects hold int64/float64,
		// not Go ints, or DeepCopy panics.
		raw, err := json.Marshal(map[string]interface{}(o))
		if err != nil {
			return err
		}
		u := &unstructured.Unstructured{}
		if err := u.UnmarshalJSON(raw); err != nil {
			return fmt.Errorf("%s/%s: %w", o.Kind(), o.Name(), err)
		}
		u.SetGroupVersionKind(schema.GroupVersionKind{Group: "orch.bairavs.com", Version: "v1alpha1", Kind: o.Kind()})
		var cur unstructured.Unstructured
		cur.SetGroupVersionKind(u.GroupVersionKind())
		err = c.Get(ctx, types.NamespacedName{Namespace: bp.Spec.Namespace, Name: o.Name()}, &cur)
		switch {
		case apierrors.IsNotFound(err):
			if err := c.Create(ctx, u); err != nil {
				return fmt.Errorf("create %s/%s: %w", o.Kind(), o.Name(), err)
			}
			fmt.Fprintf(out, "  ✓ created %s/%s\n", o.Kind(), o.Name())
		case err == nil:
			if cur.GetLabels()[blueprint.LabelBlueprint] != bp.Name {
				return fmt.Errorf("%s/%s already exists and wasn't created by blueprint %s: not touching it (rename it in the blueprint)", o.Kind(), o.Name(), bp.Name)
			}
			// Keep what others own: status, the autonomy evidence on the
			// Agent, and the tools approved on a Skill.
			keepApprovedTools(cur.Object, u.Object)
			if keepSuspended(cur.Object, u.Object) {
				fmt.Fprintf(out, "  ! %s/%s is suspended and stays stopped (bairav agent resume %s -n %s)\n", o.Kind(), o.Name(), o.Name(), bp.Spec.Namespace)
			}
			cur.Object["spec"] = u.Object["spec"]
			labels := cur.GetLabels()
			if labels == nil {
				labels = map[string]string{}
			}
			for k, v := range u.GetLabels() {
				labels[k] = v
			}
			cur.SetLabels(labels)
			ann := cur.GetAnnotations()
			if ann == nil {
				ann = map[string]string{}
			}
			for k, v := range u.GetAnnotations() {
				ann[k] = v
			}
			cur.SetAnnotations(ann)
			if err := c.Update(ctx, &cur); err != nil {
				return fmt.Errorf("update %s/%s: %w", o.Kind(), o.Name(), err)
			}
			fmt.Fprintf(out, "  ✓ updated %s/%s\n", o.Kind(), o.Name())
		default:
			return fmt.Errorf("get %s/%s: %w", o.Kind(), o.Name(), err)
		}
	}
	ag := bp.Spec.Agent
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintf(out, "\n%s is deploying. It starts at L0 (read-only tools).\n", ag.Name)
	fmt.Fprintf(tw, "  watch:\tkubectl get agents,models,skills -n %s -l %s=%s\n", bp.Spec.Namespace, blueprint.LabelBlueprint, bp.Name)
	if ag.Autonomy != "L0" {
		fmt.Fprintf(tw, "  earn %s:\tbairav agent promote %s -n %s --to %s   (runs: %s, k=%d)\n",
			ag.Autonomy, ag.Name, bp.Spec.Namespace, ag.Autonomy, strings.Join(bp.Spec.Evals.Suites, ", "), bp.Spec.Evals.Consistency)
	} else if len(bp.Spec.Evals.Suites) > 0 {
		fmt.Fprintf(tw, "  test it:\tbairav agent promote %s -n %s --to L1 --dry-run\n", ag.Name, bp.Spec.Namespace)
	}
	fmt.Fprintf(tw, "  review it:\tbairav agent report %s -n %s\n", ag.Name, bp.Spec.Namespace)
	return tw.Flush()
}

// ensureTokenSecrets creates the blueprint's token Secrets that don't exist
// yet, each with its own random token. An existing Secret is never changed;
// one without the expected key is an error, because the Pods that need it
// would only sit there not starting.
func ensureTokenSecrets(ctx context.Context, bp *blueprint.Blueprint, out io.Writer) error {
	refs := bp.TokenSecrets()
	if len(refs) == 0 {
		return nil
	}
	cs, err := k8sclient.NewClientset()
	if err != nil {
		return err
	}
	api := cs.CoreV1().Secrets(bp.Spec.Namespace)
	for _, r := range refs {
		sec, err := api.Get(ctx, r.Name, metav1.GetOptions{})
		if err == nil {
			if len(sec.Data[r.Key]) == 0 {
				return fmt.Errorf("the Secret %s/%s exists but has no key %q: add it, or name another Secret in the blueprint", bp.Spec.Namespace, r.Name, r.Key)
			}
			continue
		}
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("read Secret %s/%s: %w", bp.Spec.Namespace, r.Name, err)
		}
		tok := make([]byte, 32)
		if _, err := rand.Read(tok); err != nil {
			return err
		}
		_, err = api.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: r.Name, Namespace: bp.Spec.Namespace, Labels: map[string]string{blueprint.LabelBlueprint: bp.Name}},
			StringData: map[string]string{r.Key: hex.EncodeToString(tok)},
		}, metav1.CreateOptions{})
		if err != nil {
			return fmt.Errorf("create Secret %s/%s: %w", bp.Spec.Namespace, r.Name, err)
		}
		fmt.Fprintf(out, "  ✓ created Secret/%s (random token)\n", r.Name)
	}
	return nil
}

// keepSuspended carries spec.suspend over from the live object, so a deploy
// doesn't restart an agent someone stopped. It reports whether it did.
func keepSuspended(live, next map[string]interface{}) bool {
	old, _ := live["spec"].(map[string]interface{})
	spec, _ := next["spec"].(map[string]interface{})
	if on, _ := old["suspend"].(bool); !on || spec == nil {
		return false
	}
	spec["suspend"] = true
	return true
}

// keepApprovedTools copies spec.toolsPin (set by `bairav skill approve`)
// from the live object unless the new one has its own.
func keepApprovedTools(live, next map[string]interface{}) {
	old, _ := live["spec"].(map[string]interface{})
	spec, _ := next["spec"].(map[string]interface{})
	if pin, ok := old["toolsPin"]; ok && spec != nil && spec["toolsPin"] == nil {
		spec["toolsPin"] = pin
	}
}
