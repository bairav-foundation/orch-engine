// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package dashboard

// Talking to an agent and stopping it from the dashboard (`bairav dashboard
// --control`). Same lock as approving: off by default, loopback only, and only
// with the key from the link in the terminal.
//
// The chat is for trying and supervising an agent. Nothing is kept: the page
// holds the conversation and sends all of it with each message.

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"
)

// Controller is what chat, stop and resume need from the CLI.
type Controller interface {
	// Chat sends a conversation to an agent and returns its answer. It can
	// take minutes: the agent waits when one of its calls waits for a person.
	Chat(ctx context.Context, c ChatRequest) (string, error)
	// Activity is what the agent's guards logged lately.
	Activity(ctx context.Context, a AgentRef) ([]AuditEvent, error)
	// Act stops or resumes an agent, and returns when it's done.
	Act(ctx context.Context, a AgentAction) error
}

// AgentRef names one agent. Target is "k8s" or "docker"; a docker agent's
// namespace is "docker", as in the snapshot.
type AgentRef struct {
	Target    string `json:"target"`
	Namespace string `json:"namespace"`
	Agent     string `json:"agent"`
}

func (a AgentRef) problem() string {
	if a.Target != "k8s" && a.Target != "docker" {
		return "target must be k8s or docker"
	}
	if !k8sName.MatchString(a.Namespace) || !k8sName.MatchString(a.Agent) {
		return "that isn't an agent"
	}
	return ""
}

// ChatMessage is one turn. The page can't set a system prompt: that's the
// agent's own.
type ChatMessage struct {
	Role    string `json:"role"` // user | assistant
	Content string `json:"content"`
}

// ChatRequest is a conversation so far, ending with what the person said.
type ChatRequest struct {
	AgentRef
	Messages []ChatMessage `json:"messages"`
}

const (
	maxChatBytes = 1 << 20
	maxChatTurns = 200
	// chatTimeout leaves room for a few approvals in one answer.
	chatTimeout = 15 * time.Minute
)

func (c ChatRequest) problem() string {
	if p := c.AgentRef.problem(); p != "" {
		return p
	}
	n := len(c.Messages)
	if n == 0 || c.Messages[n-1].Role != "user" || strings.TrimSpace(c.Messages[n-1].Content) == "" {
		return "say something first"
	}
	if n > maxChatTurns {
		return "this conversation is too long: start a new one"
	}
	for _, m := range c.Messages {
		if m.Role != "user" && m.Role != "assistant" {
			return "role must be user or assistant"
		}
	}
	return ""
}

// AgentAction stops or resumes an agent.
type AgentAction struct {
	AgentRef
	Action string `json:"action"` // stop | resume
	Reason string `json:"reason"`
}

func (a AgentAction) problem() string {
	switch {
	case a.Action != "stop" && a.Action != "resume":
		return "action must be stop or resume"
	case len(a.Reason) > 500:
		return "keep the reason under 500 characters"
	}
	return a.AgentRef.problem()
}

func chatHandler(c Controller, key string) http.Handler {
	return locked(key, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			reply(w, http.StatusMethodNotAllowed, "POST")
			return
		}
		var in ChatRequest
		if !readBody(w, r, maxChatBytes, &in) {
			return
		}
		if p := in.problem(); p != "" {
			reply(w, http.StatusBadRequest, p)
			return
		}
		// Leaving the page, or "Stop waiting", ends the request.
		ctx, cancel := context.WithTimeout(r.Context(), chatTimeout)
		defer cancel()
		started := time.Now()
		answer, err := c.Chat(ctx, in)
		if err != nil {
			reply(w, http.StatusBadGateway, err.Error())
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"reply": answer, "latencyMs": time.Since(started).Milliseconds()})
	})
}

func activityHandler(c Controller, key string) http.Handler {
	return locked(key, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			reply(w, http.StatusMethodNotAllowed, "GET")
			return
		}
		q := r.URL.Query()
		a := AgentRef{Target: q.Get("target"), Namespace: q.Get("namespace"), Agent: q.Get("agent")}
		if p := a.problem(); p != "" {
			reply(w, http.StatusBadRequest, p)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		ev, err := c.Activity(ctx, a)
		if err != nil {
			reply(w, http.StatusBadGateway, err.Error())
			return
		}
		if ev == nil {
			ev = []AuditEvent{}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"events": ev})
	})
}

func agentHandler(c Controller, key string) http.Handler {
	return locked(key, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			reply(w, http.StatusMethodNotAllowed, "POST")
			return
		}
		var in AgentAction
		if !readBody(w, r, 8<<10, &in) {
			return
		}
		if p := in.problem(); p != "" {
			reply(w, http.StatusBadRequest, p)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
		defer cancel()
		if err := c.Act(ctx, in); err != nil {
			reply(w, http.StatusConflict, err.Error())
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
	})
}
