// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package cmd

// The CLI half of `bairav dashboard --control`: talk to an agent, see what its
// guards do, stop and resume it. Everything goes the way the CLI goes, with
// your kubeconfig: chat through the API server's service proxy (as `bairav
// agent promote` tests an agent), stop and resume as `bairav agent suspend`.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/types"

	"github.com/bairav-foundation/orch-engine/cli/internal/compose"
	"github.com/bairav-foundation/orch-engine/cli/internal/dashboard"
	"github.com/bairav-foundation/orch-engine/cli/internal/eval"
	"github.com/bairav-foundation/orch-engine/cli/internal/k8sclient"
	orchv1alpha1 "github.com/bairav-foundation/orch-engine/operator/api/v1alpha1"
)

type dashboardController struct {
	by          string
	log         *decisionLog
	k8s, docker bool
}

func (d *dashboardController) Chat(ctx context.Context, c dashboard.ChatRequest) (string, error) {
	post := k8sServicePoster(c.Namespace, c.Agent, "")
	switch {
	case c.Target == "docker" && d.docker:
		base, err := dockerAgentURL(ctx, c.Agent)
		if err != nil {
			return "", err
		}
		post = eval.HTTPPoster(base, "", &http.Client{}) // ctx has the time limit
	case c.Target != "k8s" || !d.k8s:
		return "", fmt.Errorf("the dashboard was started without %s", c.Target)
	}
	body, err := json.Marshal(map[string]any{"messages": c.Messages})
	if err != nil {
		return "", err
	}
	code, raw, err := post(ctx, body)
	if err != nil {
		return "", fmt.Errorf("the agent didn't answer: %s", printable(err.Error()))
	}
	return chatAnswer(code, raw)
}

// chatAnswer reads an agent's reply: OpenAI chat format, as `agent promote`
// needs it too.
func chatAnswer(code int, raw []byte) (string, error) {
	excerpt := printable(truncate(strings.TrimSpace(string(raw)), 300))
	if code < 200 || code > 299 {
		return "", fmt.Errorf("the agent answered with HTTP %d: %s", code, excerpt)
	}
	var r struct {
		Choices []struct {
			Message struct {
				Content *string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &r); err != nil || len(r.Choices) == 0 {
		return "", fmt.Errorf("the agent doesn't speak the OpenAI chat format (POST /v1/chat/completions): %s", excerpt)
	}
	text := r.Choices[0].Message.Content
	if text == nil || strings.TrimSpace(*text) == "" {
		return "", errors.New("the agent sent an empty answer")
	}
	return *text, nil
}

// dockerAgentURL finds the address of an agent on this machine.
func dockerAgentURL(ctx context.Context, name string) (string, error) {
	stacks, err := listDocker(ctx)
	if err != nil {
		return "", fmt.Errorf("list docker stacks: %w", err)
	}
	for _, st := range stacks {
		if st.Kind == compose.KindAgent && st.Role == compose.RoleAgent && st.Name == name {
			return localChatURL(st.Endpoint)
		}
	}
	return "", fmt.Errorf("no agent %s on docker", name)
}

// localChatURL turns an agent's endpoint into its OpenAI base URL. Containers
// name their own labels, so an endpoint that isn't on this machine is refused.
func localChatURL(endpoint string) (string, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "http" {
		return "", fmt.Errorf("the agent has no address here (%q)", endpoint)
	}
	if ip := net.ParseIP(u.Hostname()); u.Hostname() != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return "", fmt.Errorf("%s isn't on this machine", u.Host)
	}
	return strings.TrimSuffix(strings.TrimSuffix(u.Scheme+"://"+u.Host+u.Path, "/"), "/v1") + "/v1", nil
}

func (d *dashboardController) Activity(ctx context.Context, a dashboard.AgentRef) ([]dashboard.AuditEvent, error) {
	if a.Target != "k8s" {
		return nil, nil // docker agents: docker logs, see the docs
	}
	c, err := k8sclient.New()
	if err != nil {
		return nil, err
	}
	var obj orchv1alpha1.Agent
	if err := c.Get(ctx, types.NamespacedName{Namespace: a.Namespace, Name: a.Agent}, &obj); err != nil {
		return nil, fmt.Errorf("get agent: %w", err)
	}
	var s dashboard.Snapshot
	ev := collectAudit(ctx, c, []orchv1alpha1.Agent{obj}, &s)
	if len(s.Warnings) > 0 {
		return nil, errors.New(strings.Join(s.Warnings, "; "))
	}
	return ev, nil
}

func (d *dashboardController) Act(ctx context.Context, a dashboard.AgentAction) error {
	if a.Target != "k8s" || !d.k8s {
		return errors.New("stop and resume are for agents on Kubernetes; on docker use bairav agent undeploy")
	}
	c, err := k8sclient.New()
	if err != nil {
		return err
	}
	if a.Action == "resume" {
		if err := setSuspend(ctx, c, a.Namespace, a.Agent, false, ""); err != nil {
			return err
		}
		d.log.printf("resumed %s/%s (by %s)", a.Namespace, a.Agent, d.by)
		return nil
	}
	cs, err := k8sclient.NewClientset()
	if err != nil {
		return err
	}
	reason := "stopped from the dashboard by " + d.by
	if r := strings.TrimSpace(a.Reason); r != "" {
		reason += ": " + r
	}
	if err := setSuspend(ctx, c, a.Namespace, a.Agent, true, reason); err != nil {
		return err
	}
	d.log.printf("stopping %s/%s (by %s)", a.Namespace, a.Agent, d.by)
	if err := waitStopped(ctx, c, cs, a.Namespace, a.Agent, time.Minute, io.Discard); err != nil {
		return err
	}
	d.log.printf("%s/%s is stopped", a.Namespace, a.Agent)
	return nil
}
