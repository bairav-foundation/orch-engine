// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package cmd

// `bairav agent approvals NAME`: the human side of autonomy L1 and L2. At L1
// tool calls that aren't read-only wait in the agent's tool guards until
// someone approves or denies them here; at L2 they went ahead and are listed
// for review.
//
// The guards serve their approval API on the Pod IP (port 9400 + skill
// index). This command reaches it through the API server's pod proxy, so
// an approver needs Kubernetes RBAC for pods/proxy in the namespace AND
// the approver token (from the Secret in spec.approvals, or
// BAIRAV_APPROVER_TOKEN). The agent has neither.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/user"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"

	orchv1alpha1 "github.com/bairav-foundation/orch-engine/operator/api/v1alpha1"

	"github.com/bairav-foundation/orch-engine/cli/internal/dlp"
	"github.com/bairav-foundation/orch-engine/cli/internal/k8sclient"
)

const approvalsBasePort = 9400 // mirrors the operator's approvalsBasePort

var agentApprovalsCmd = &cobra.Command{
	Use:   "approvals NAME [approve|deny|review ID | clear]",
	Short: "Decide an L1 agent's held tool calls, or review what an L2 agent did",
	Long: `At autonomy L1 an agent may act, but each tool call that isn't read-only
waits for a person. So does every call to a tool named in --tool-approve, at
any level. This lists what's waiting, in full, and approves or denies a call.
At L2 the other calls went ahead; this lists them for review.

An agent that read something suspicious (--on-injection ask) or something from
outside (--tool-outside) is on alert: this says why, and its actions wait here
too. "clear" ends the alert once you've looked.

Card numbers, IDs and keys in the arguments are masked for you ("[REDACTED:
CREDIT_CARD]"), and emails keep their first letter and domain. The tool gets
the real ones.

You need RBAC for pods/proxy in the agent's namespace and the approver
token: read from the Secret named in the Agent's spec.approvals, or set
BAIRAV_APPROVER_TOKEN. No decision before the timeout means no. Your name in
the record (--by) is what you say it is: the token is shared. For proof of
who called, use the Kubernetes API server's audit log.`,
	Example: `  bairav agent approvals support-bot -n support
  bairav agent approvals support-bot -n support --watch
  bairav agent approvals support-bot -n support approve apr-3f9c2a1b7e04
  bairav agent approvals support-bot -n support deny apr-3f9c2a1b7e04 --reason "not for this customer"
  bairav agent approvals ops-bot -n ops review apr-51d0c9e2aa17             # L2
  bairav agent approvals support-bot -n support clear                       # end an alert`,
	Args: cobra.RangeArgs(1, 3),
	RunE: runAgentApprovals,
}

func init() {
	f := agentApprovalsCmd.Flags()
	f.StringP("namespace", "n", "default", "namespace of the Agent")
	f.String("reason", "", "why (shown to the agent, and in the audit log)")
	f.String("by", "", "who is deciding (default: your OS user name)")
	f.Bool("watch", false, "keep listing; new held calls appear as they arrive (Ctrl-C to stop)")
	agentCmd.AddCommand(agentApprovalsCmd)
}

type approvalTarget struct {
	cs     kubernetes.Interface
	ns     string
	level  orchv1alpha1.AgentAutonomy
	guards []guardAddr
	token  string
}

// guardAddr is one tool guard's approval API: a Pod and a port.
type guardAddr struct {
	pod  string
	port int
}

func runAgentApprovals(cmd *cobra.Command, args []string) error {
	out := cmd.OutOrStdout()
	name := args[0]
	ns, _ := cmd.Flags().GetString("namespace")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	tgt, err := findApprovalTarget(ctx, ns, name)
	if err != nil {
		return err
	}

	if len(args) == 1 {
		watch, _ := cmd.Flags().GetBool("watch")
		if !watch {
			return printApprovals(ctx, out, tgt, name)
		}
		for {
			fmt.Fprint(out, "\033[H\033[2J") // clear the screen between refreshes
			wctx, wcancel := context.WithTimeout(context.Background(), 10*time.Second)
			if err := printApprovals(wctx, out, tgt, name); err != nil {
				fmt.Fprintln(out, "  (", err, ")")
			}
			wcancel()
			fmt.Fprintf(out, "\nwatching %s/%s, refreshing every 2s, Ctrl-C to stop\n", ns, name)
			time.Sleep(2 * time.Second)
		}
	}
	if len(args) == 2 && args[1] == "clear" {
		return clearAlert(ctx, cmd, tgt, name)
	}
	verb := map[string]string{"approve": "approved", "deny": "denied", "review": "reviewed"}
	if len(args) != 3 || verb[args[1]] == "" {
		return fmt.Errorf("use: bairav agent approvals %s [approve|deny|review ID | clear]", name)
	}
	if !approvalIDRe.MatchString(args[2]) {
		return fmt.Errorf("%q isn't an approval ID (apr- and 12 hex digits)", args[2])
	}
	by := decider(cmd)
	reason, _ := cmd.Flags().GetString("reason")
	if err := tgt.decide(ctx, args[1], args[2], by, reason); err != nil {
		return err
	}
	fmt.Fprintf(out, "✓ %s %s (by %s)\n", verb[args[1]], args[2], by)
	return nil
}

// decide sends a decision to the guard that holds the call. The ID lives in
// one of the agent's guards (one per Skill), so it tries each.
func (t *approvalTarget) decide(ctx context.Context, decision, id, by, reason string) error {
	body, _ := json.Marshal(map[string]string{"decision": decision, "by": by, "reason": reason})
	var last string
	for _, g := range t.guards {
		code, raw, err := t.do(ctx, "POST", g, body, "approvals", id)
		if err != nil {
			last = err.Error()
			continue
		}
		if code == 200 {
			return nil
		}
		last = strings.TrimSpace(string(raw))
	}
	return fmt.Errorf("couldn't %s %s: %s", decision, id, last)
}

// decider is who decides: --by, or the OS user.
func decider(cmd *cobra.Command) string {
	by, _ := cmd.Flags().GetString("by")
	if by == "" {
		if u, err := user.Current(); err == nil {
			by = u.Username
		}
	}
	return by
}

// clearAlert ends an alert on every one of the agent's guards.
func clearAlert(ctx context.Context, cmd *cobra.Command, t *approvalTarget, name string) error {
	by := decider(cmd)
	reason, _ := cmd.Flags().GetString("reason")
	if err := t.clearAlert(ctx, by, reason); err != nil {
		return err
	}
	fmt.Fprintf(cmd.OutOrStdout(), "✓ %s is off alert (by %s)\n", name, by)
	return nil
}

func (t *approvalTarget) clearAlert(ctx context.Context, by, reason string) error {
	body, _ := json.Marshal(map[string]string{"decision": "clear", "by": by, "reason": reason})
	for _, g := range t.guards {
		code, raw, err := t.do(ctx, "POST", g, body, "approvals", "alert")
		if err == nil && code != 200 {
			err = fmt.Errorf("%d %s", code, strings.TrimSpace(string(raw)))
		}
		if err != nil {
			return fmt.Errorf("the alert is not cleared everywhere: guard %s:%d: %w", g.pod, g.port, err)
		}
	}
	return nil
}

func findApprovalTarget(ctx context.Context, ns, name string) (*approvalTarget, error) {
	c, err := k8sclient.New()
	if err != nil {
		return nil, err
	}
	var a orchv1alpha1.Agent
	if err := c.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, &a); err != nil {
		return nil, fmt.Errorf("get agent %s/%s: %w", ns, name, err)
	}
	if a.Spec.Suspend {
		return nil, fmt.Errorf("agent %s/%s is suspended: nothing is waiting or running", ns, name)
	}
	if len(a.Spec.SkillRefs) == 0 {
		return nil, fmt.Errorf("agent %s/%s has no Skills, so it has no tool calls to approve", ns, name)
	}
	if !slices.ContainsFunc(a.Spec.SkillRefs, func(r orchv1alpha1.LocalObjectReference) bool { return asksPerson(&a, r.Name) }) {
		return nil, fmt.Errorf("agent %s/%s runs at %q and has no tools that need approval: calls wait at L1, are reviewed at L2, or wait by rule (--tool-approve) or on alert (--on-injection ask, --tool-outside); see bairav agent report %s -n %s",
			ns, name, a.Status.Autonomy, name, ns)
	}
	cs, err := k8sclient.NewClientset()
	if err != nil {
		return nil, err
	}
	token := os.Getenv("BAIRAV_APPROVER_TOKEN")
	if token == "" {
		if a.Spec.Approvals == nil || a.Spec.Approvals.ApproverSecretRef == nil {
			return nil, fmt.Errorf("agent %s/%s has no spec.approvals.approverSecretRef, so nobody can approve; set one, or BAIRAV_APPROVER_TOKEN", ns, name)
		}
		ref := a.Spec.Approvals.ApproverSecretRef
		sec, err := cs.CoreV1().Secrets(ns).Get(ctx, ref.Name, metav1.GetOptions{})
		if err != nil {
			return nil, fmt.Errorf("read approver token from Secret %s/%s (are you an approver?): %w", ns, ref.Name, err)
		}
		token = strings.TrimSpace(string(sec.Data[ref.Key]))
		if token == "" {
			return nil, fmt.Errorf("the Secret %s/%s has no key %q", ns, ref.Name, ref.Key)
		}
	}
	pods, err := cs.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{LabelSelector: "orch.bairavs.com/agent=" + name})
	if err != nil {
		return nil, fmt.Errorf("list pods: %w", err)
	}
	// Every running Pod: during a rollout, calls can wait in the old one.
	var guards []guardAddr
	for _, p := range pods.Items {
		if p.Status.Phase != "Running" || p.DeletionTimestamp != nil {
			continue
		}
		for i, ref := range a.Spec.SkillRefs {
			if asksPerson(&a, ref.Name) {
				guards = append(guards, guardAddr{pod: p.Name, port: approvalsBasePort + i})
			}
		}
	}
	if len(guards) == 0 {
		return nil, fmt.Errorf("no running Pod for agent %s/%s", ns, name)
	}
	return &approvalTarget{cs: cs, ns: ns, level: a.Status.Autonomy, guards: guards, token: token}, nil
}

// do calls one guard's approval API through the API server's pod proxy.
func (t *approvalTarget) do(ctx context.Context, method string, g guardAddr, body []byte, path ...string) (int, []byte, error) {
	segs := append([]string{"/api/v1/namespaces", t.ns, "pods", fmt.Sprintf("%s:%d", g.pod, g.port), "proxy"}, path...)
	req := t.cs.CoreV1().RESTClient().Verb(method).AbsPath(segs...).SetHeader(dlp.ApproverTokenHeader, t.token)
	if body != nil {
		req = req.SetHeader("Content-Type", "application/json").Body(body)
	}
	res := req.Do(ctx)
	var code int
	res.StatusCode(&code)
	raw, err := res.Raw()
	if code != 0 {
		return code, raw, nil
	}
	return 0, raw, err
}

// list reads every guard. err alone means none answered; partial is the last
// error when some did.
func (t *approvalTarget) list(ctx context.Context) (pending, recent []dlp.Approval, alert *dlp.Alert, partial, err error) {
	reached := 0
	for _, g := range t.guards {
		code, raw, err := t.do(ctx, "GET", g, nil, "approvals")
		if err == nil && code != 200 {
			err = fmt.Errorf("%d %s", code, strings.TrimSpace(string(raw)))
		}
		var r struct {
			Pending, Recent []dlp.Approval
			Alert           *dlp.Alert
		}
		if err == nil {
			err = json.Unmarshal(raw, &r)
		}
		if err != nil {
			partial = fmt.Errorf("guard %s:%d: %w", g.pod, g.port, err)
			continue
		}
		reached++
		if r.Alert != nil && (alert == nil || alert.Excerpt == "") {
			alert = r.Alert // the guard that saw it knows more than the others
		}
		pending, recent = append(pending, r.Pending...), append(recent, r.Recent...)
	}
	if reached == 0 {
		return nil, nil, nil, nil, partial
	}
	return pending, recent, alert, partial, nil
}

func printApprovals(ctx context.Context, out io.Writer, t *approvalTarget, agent string) error {
	pending, recent, alert, last, err := t.list(ctx)
	if err != nil {
		return err
	}
	if alert != nil {
		writeAlert(out, agent, *alert, time.Now())
	}
	writeApprovals(out, agent, t.level == orchv1alpha1.AutonomyL2, pending, recent, time.Now())
	if last != nil {
		fmt.Fprintf(out, "\n! This list may be incomplete: %v\n", last)
	}
	return nil
}
