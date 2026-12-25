// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package cmd

// `bairav agent suspend` and `resume`: the kill switch. Suspend sets
// spec.suspend (the operator keeps the agent at zero Pods, and redeploys
// keep the field), and doesn't wait for the operator to act on it: it
// scales the Deployment down and ends the Pods itself. It only says
// "stopped" once no Pod is left and none can come back.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	orchv1alpha1 "github.com/bairav-foundation/orch-engine/operator/api/v1alpha1"

	"github.com/bairav-foundation/orch-engine/cli/internal/k8sclient"
)

var agentSuspendCmd = &cobra.Command{
	Use:   "suspend NAME... | --all",
	Short: "Stop an agent now and keep it stopped (kill switch)",
	Long: `Stops an agent's Pods right away and keeps it stopped until someone runs
bairav agent resume. Redeploys and blueprint deploys don't start it again.
Tool calls waiting for approval are dropped, never run. A call that already
reached its tool can't be taken back.

It doesn't ask for confirmation, and it exits non-zero unless every Pod is
gone. The agent's spec, eval evidence and Service stay.`,
	Example: `  bairav agent suspend support-bot -n support --reason "sent 40 refunds in a minute"
  bairav agent suspend --all -n support --reason "incident 12"`,
	RunE: runAgentSuspend,
}

var agentResumeCmd = &cobra.Command{
	Use:   "resume NAME...",
	Short: "Start a suspended agent again",
	Args:  cobra.MinimumNArgs(1),
	RunE:  runAgentResume,
}

func init() {
	agentSuspendCmd.Flags().StringP("namespace", "n", "default", "namespace of the Agent")
	agentSuspendCmd.Flags().String("reason", "", "why (shown in the agent's status)")
	agentSuspendCmd.Flags().Bool("all", false, "stop every agent in the namespace")
	agentSuspendCmd.Flags().Duration("timeout", time.Minute, "how long to wait for the Pods to be gone")
	agentResumeCmd.Flags().StringP("namespace", "n", "default", "namespace of the Agent")
	agentCmd.AddCommand(agentSuspendCmd, agentResumeCmd)
}

func runAgentSuspend(cmd *cobra.Command, args []string) error {
	ns, _ := cmd.Flags().GetString("namespace")
	reason, _ := cmd.Flags().GetString("reason")
	all, _ := cmd.Flags().GetBool("all")
	timeout, _ := cmd.Flags().GetDuration("timeout")
	if all == (len(args) > 0) {
		return errors.New("name the agents to stop, or pass --all for every agent in the namespace")
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	c, err := k8sclient.New()
	if err != nil {
		return err
	}
	cs, err := k8sclient.NewClientset()
	if err != nil {
		return err
	}
	if all {
		var list orchv1alpha1.AgentList
		if err := c.List(ctx, &list, ctrlclient.InNamespace(ns)); err != nil {
			return fmt.Errorf("list agents: %w", err)
		}
		for i := range list.Items {
			args = append(args, list.Items[i].Name)
		}
		if len(args) == 0 {
			return fmt.Errorf("no agents in namespace %s", ns)
		}
	}

	// Flag all of them first, then see each one stop: with several agents
	// the last shouldn't keep running while the first winds down.
	out := cmd.OutOrStdout()
	var failed []error
	fail := func(name string, err error) {
		fmt.Fprintf(out, "✗ %s/%s: %v\n", ns, name, err)
		failed = append(failed, fmt.Errorf("%s: %w", name, err))
	}
	var flagged []string
	for _, name := range args {
		if err := setSuspend(ctx, c, ns, name, true, reason); err != nil {
			fail(name, err)
			continue
		}
		flagged = append(flagged, name)
	}
	for _, name := range flagged {
		_, _ = scaleToZero(ctx, cs, ns, name) // tried again, and reported, below
	}
	for _, name := range flagged {
		if err := waitStopped(ctx, c, cs, ns, name, timeout, out); err != nil {
			fail(name, err)
			continue
		}
		fmt.Fprintf(out, "✓ %s/%s is stopped. Start it again: bairav agent resume %s -n %s\n", ns, name, name, ns)
	}
	return errors.Join(failed...)
}

func runAgentResume(cmd *cobra.Command, args []string) error {
	ns, _ := cmd.Flags().GetString("namespace")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c, err := k8sclient.New()
	if err != nil {
		return err
	}
	var failed []error
	for _, name := range args {
		if err := setSuspend(ctx, c, ns, name, false, ""); err != nil {
			failed = append(failed, fmt.Errorf("%s: %w", name, err))
			continue
		}
		fmt.Fprintf(cmd.OutOrStdout(), "✓ %s/%s is starting. Watch it: kubectl get agent %s -n %s -w\n", ns, name, name, ns)
	}
	return errors.Join(failed...)
}

// setSuspend sets spec.suspend and checks that the cluster kept it: a CRD
// from an older release drops the field without an error.
func setSuspend(ctx context.Context, c ctrlclient.Client, ns, name string, on bool, reason string) error {
	key := types.NamespacedName{Namespace: ns, Name: name}
	var a orchv1alpha1.Agent
	if err := c.Get(ctx, key, &a); err != nil {
		return fmt.Errorf("get agent: %w", err)
	}
	base := a.DeepCopy()
	a.Spec.Suspend = on
	switch {
	case !on:
		delete(a.Annotations, orchv1alpha1.AnnotationSuspendReason)
	case reason != "":
		if a.Annotations == nil {
			a.Annotations = map[string]string{}
		}
		a.Annotations[orchv1alpha1.AnnotationSuspendReason] = reason
	}
	if err := c.Patch(ctx, &a, ctrlclient.MergeFrom(base)); err != nil {
		return fmt.Errorf("set spec.suspend: %w", err)
	}
	var now orchv1alpha1.Agent
	if err := c.Get(ctx, key, &now); err != nil {
		return fmt.Errorf("get agent: %w", err)
	}
	if now.Spec.Suspend != on {
		return errors.New("the cluster dropped spec.suspend: its Agent CRD is older than this CLI. Update the CRDs and the operator; to stop the agent now, run bairav agent undeploy --target k8s")
	}
	return nil
}

// Once nothing is left, how long to wait for the operator to confirm before
// concluding it's down and the agent is stopped without it.
const operatorGrace = 15 * time.Second

// stopCheck is one look at an agent that's being stopped.
type stopCheck struct {
	confirmed bool // the operator has seen spec.suspend: it won't scale up again
	down      bool // the Deployment is at zero, and its controller agrees
	left      int  // Pods that still exist
}

// stopWait decides when an agent counts as stopped. One look at zero Pods
// isn't enough: an operator still working from the agent as it was a moment
// ago, or a rollout under way, can start one right after.
type stopWait struct{ quiet int }

func (w *stopWait) done(c stopCheck, waited time.Duration) bool {
	if !c.down || c.left > 0 {
		w.quiet = 0
		return false
	}
	w.quiet++
	return w.quiet >= 2 && (c.confirmed || waited >= operatorGrace)
}

// scaleToZero sets the agent's Deployment to zero replicas if it isn't, without
// waiting for the operator, and reports whether it's all the way down.
func scaleToZero(ctx context.Context, cs kubernetes.Interface, ns, name string) (down bool, err error) {
	d, err := cs.AppsV1().Deployments(ns).Get(ctx, name, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		return true, nil // never ran
	case err != nil:
		return false, err
	case d.Labels["orch.bairavs.com/agent"] != name:
		return true, nil // someone else's: the agent has none
	case d.Spec.Replicas == nil || *d.Spec.Replicas != 0:
		_, err = cs.AppsV1().Deployments(ns).Patch(ctx, name, types.MergePatchType,
			[]byte(`{"spec":{"replicas":0}}`), metav1.PatchOptions{})
		return false, err
	}
	return d.Status.ObservedGeneration >= d.Generation && d.Status.Replicas == 0, nil
}

// operatorConfirmed reports whether the operator has acted on spec.suspend.
func operatorConfirmed(a *orchv1alpha1.Agent) bool {
	return a.Spec.Suspend && a.Status.Phase == orchv1alpha1.AgentPhaseSuspended && a.Status.ObservedGeneration >= a.Generation
}

// waitStopped ends the agent's Pods (one second to exit, not the usual 30),
// keeps its Deployment at zero, and returns once it's stopped and will stay so.
func waitStopped(ctx context.Context, c ctrlclient.Client, cs kubernetes.Interface, ns, name string, timeout time.Duration, out io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	grace := int64(1)
	started := time.Now()
	var wait stopWait
	var last error
	left := -1
	for {
		last = nil
		// In this order: once the operator has confirmed, what's seen after
		// can't be undone by it.
		var now stopCheck
		var a orchv1alpha1.Agent
		if err := c.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, &a); err == nil {
			now.confirmed = operatorConfirmed(&a)
		}
		var err error
		if now.down, err = scaleToZero(ctx, cs, ns, name); err != nil {
			last = fmt.Errorf("scale it down: %w", err)
			now.down = now.confirmed // not allowed to look, but the operator did it
		}
		pods, err := cs.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{LabelSelector: "orch.bairavs.com/agent=" + name})
		if err != nil {
			last = fmt.Errorf("list pods: %w", err)
			now.down = false // can't say
		} else {
			var end []string
			left, end = podsLeft(pods.Items)
			now.left = left
			for _, p := range end {
				if err := cs.CoreV1().Pods(ns).Delete(ctx, p, metav1.DeleteOptions{GracePeriodSeconds: &grace}); err != nil && !apierrors.IsNotFound(err) {
					last = fmt.Errorf("end pod %s: %w", p, err)
				}
			}
		}
		if wait.done(now, time.Since(started)) {
			if !now.confirmed {
				fmt.Fprintf(out, "! the operator hasn't confirmed, so it's probably down. %s/%s stays marked as suspended for when it's back.\n", ns, name)
			}
			return nil
		}
		select {
		case <-ctx.Done():
			msg := fmt.Sprintf("not confirmed stopped: %d Pod(s) still there", left)
			switch {
			case left < 0:
				msg = "not confirmed stopped: couldn't list its Pods"
			case left == 0:
				msg = "not confirmed stopped: no Pods right now, but its Deployment isn't down"
			}
			if last != nil {
				return fmt.Errorf("%s (%w)", msg, last)
			}
			return fmt.Errorf("%s; check kubectl get deploy,pods -n %s -l orch.bairavs.com/agent=%s", msg, ns, name)
		case <-time.After(time.Second):
		}
	}
}

// podsLeft counts the Pods that still exist, and names those not yet told to
// end within a second. A Pod that ended by itself (evicted, say) can stay
// listed for good, so it doesn't count; one being deleted does until it's gone.
func podsLeft(pods []corev1.Pod) (left int, end []string) {
	for i := range pods {
		p := &pods[i]
		ended := p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed
		if ended && p.DeletionTimestamp == nil {
			continue
		}
		left++
		if g := p.DeletionGracePeriodSeconds; !ended && (p.DeletionTimestamp == nil || g == nil || *g > 1) {
			end = append(end, p.Name)
		}
	}
	return left, end
}
