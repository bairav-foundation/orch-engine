// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/bairav-foundation/orch-engine/cli/internal/activity"
	"github.com/bairav-foundation/orch-engine/cli/internal/k8sclient"
)

const (
	toolGuardPrefix = "dlp-tools-" // the operator's tool guard containers: dlp-tools-<skill>
	modelDLPPrefix  = "dlp-"       // and its DLP sidecars: dlp-<model>
)

var agentActivityCmd = &cobra.Command{
	Use:   "activity NAME",
	Short: "What an agent did: tools called, calls refused, who approved what",
	Long: `Reads the logs of an agent's sidecars and prints a timeline: every tool call,
every refused one and why, and every decision a person made. Model calls are
counted. Arguments aren't in the logs, so they aren't shown.

It covers the Pods that exist now, as far back as Kubernetes keeps their logs.
For a lasting record, ship the sidecars' logs to your log store. Tool calls are
only recorded for Skills behind a tool guard (autonomy L0 to L2, tool rules, or
a Skill access token).`,
	Example: `  bairav agent activity support-bot -n support
  bairav agent activity support-bot -n support --since 24h --limit 0
  bairav agent activity support-bot -n support --format json`,
	Args: cobra.ExactArgs(1),
	RunE: runAgentActivity,
}

func init() {
	f := agentActivityCmd.Flags()
	f.StringP("namespace", "n", "default", "namespace of the Agent")
	f.Duration("since", time.Hour, "how far back to look")
	f.Int("limit", 50, "show the last N events; 0 = all")
	f.String("format", "text", "text | json")
	agentCmd.AddCommand(agentActivityCmd)
}

func runAgentActivity(cmd *cobra.Command, args []string) error {
	name := args[0]
	ns, _ := cmd.Flags().GetString("namespace")
	since, _ := cmd.Flags().GetDuration("since")
	limit, _ := cmd.Flags().GetInt("limit")
	format, _ := cmd.Flags().GetString("format")
	if format != "text" && format != "json" {
		return fmt.Errorf("--format %q: use text or json", format)
	}
	if since < time.Second || limit < 0 {
		return errors.New("--since wants a duration like 2h, and --limit can't be negative")
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	cs, err := k8sclient.NewClientset()
	if err != nil {
		return err
	}
	pods, err := cs.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{LabelSelector: "orch.bairavs.com/agent=" + name})
	if err != nil {
		return fmt.Errorf("list pods: %w", err)
	}
	if len(pods.Items) == 0 {
		return fmt.Errorf("no Pods for agent %s/%s, so no logs to read (is it suspended? bairav agent report %s -n %s)", ns, name, name, ns)
	}

	a := activity.New(ns + "/" + name)
	errOut := cmd.ErrOrStderr()
	read, guards := 0, 0
	for i := range pods.Items {
		p := &pods.Items[i]
		for _, c := range sidecarContainers(p) {
			skill, isGuard := strings.CutPrefix(c, toolGuardPrefix)
			if isGuard {
				guards++
			}
			if err := readSidecarLog(ctx, cs, a, p, c, skill, isGuard, since); err != nil {
				fmt.Fprintf(errOut, "! %s/%s: %v (this list may be incomplete)\n", p.Name, c, err)
				continue
			}
			read++
		}
	}
	if read == 0 {
		return fmt.Errorf("agent %s/%s has no sidecar logs to read: it needs an autonomy level, tool rules or a DLP policy", ns, name)
	}
	a.Sort()
	out := cmd.OutOrStdout()
	if format == "json" {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(a)
	}
	fmt.Fprint(out, a.Text(limit, time.Local))
	if guards == 0 {
		fmt.Fprintln(errOut, "! no tool guard, so tool calls aren't recorded (set --autonomy or tool rules)")
	}
	return nil
}

// sidecarContainers are the containers of an agent's Pod that keep an audit log.
func sidecarContainers(p *corev1.Pod) []string {
	var out []string
	for i, c := range p.Spec.Containers {
		if i > 0 && strings.HasPrefix(c.Name, modelDLPPrefix) { // the first is the agent
			out = append(out, c.Name)
		}
	}
	return out
}

func readSidecarLog(ctx context.Context, cs kubernetes.Interface, a *activity.Activity, p *corev1.Pod, container, skill string, isGuard bool, since time.Duration) error {
	secs := int64(since.Seconds())
	rc, err := cs.CoreV1().Pods(p.Namespace).GetLogs(p.Name, &corev1.PodLogOptions{Container: container, SinceSeconds: &secs}).Stream(ctx)
	if err != nil {
		return err
	}
	defer rc.Close()
	if isGuard {
		return a.AddToolLog(skill, rc)
	}
	return a.AddModelLog(rc)
}
