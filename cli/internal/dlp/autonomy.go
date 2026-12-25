// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package dlp

// Autonomy L0 for MCP: an agent that may only suggest gets only the tools
// that can't change anything.
//
// The MCP spec lets a server mark a tool read-only (annotations.readOnlyHint
// = true). In front of an L0 agent's tools, this proxy:
//   - removes every tool that isn't marked read-only from tools/list
//     replies, so the model never sees it, and
//   - refuses any tools/call for a tool it hasn't seen marked read-only
//     (fail closed: unknown, unlisted or changed tools are refused too).
//
// The hint is declared by the server, so it's only as honest as the
// server. A server could also re-label a write tool as read-only later
// (tool pinning fingerprints name, description and schema, not
// annotations), so the guard is sticky: a tool it has once seen without
// the read-only mark stays blocked for as long as the guard runs, whatever
// later lists say. Review the hints when you approve a Skill.

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
)

// MCPAutonomyCode is the JSON-RPC error code for a tool call refused
// because the agent's autonomy level doesn't allow it.
const MCPAutonomyCode = -32003

type readOnlyGuard struct {
	mu      sync.Mutex
	seen    bool            // a tools/list reply has been seen
	allowed map[string]bool // tools marked read-only
	denied  map[string]bool // tools ever seen without the mark: blocked for good
	agent   string          // for messages
	// observe is every level but L0: every tool stays listed and callable, but
	// the guard still learns which are read-only, so the others can be
	// held for approval.
	observe bool
}

func newReadOnlyGuard(agent string) *readOnlyGuard {
	return &readOnlyGuard{allowed: map[string]bool{}, denied: map[string]bool{}, agent: agent}
}

// isReadOnly reads annotations.readOnlyHint.
func isReadOnly(tool map[string]interface{}) bool {
	ann, _ := tool["annotations"].(map[string]interface{})
	ro, _ := ann["readOnlyHint"].(bool)
	return ro
}

// filter removes tools that aren't read-only from a tools/list reply and
// remembers the ones that are. It returns the replacement message (nil
// when nothing changed) and the names it hid.
func (g *readOnlyGuard) filter(msg map[string]interface{}) (map[string]interface{}, []string) {
	if res, ok := msg["result"].(map[string]interface{}); !ok {
		return nil, nil
	} else if _, ok := res["tools"].([]interface{}); !ok {
		return nil, nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.seen = true
	repl, hidden := dropTools(msg, func(tool map[string]interface{}) bool {
		name, _ := tool["name"].(string)
		if name != "" && isReadOnly(tool) && !g.denied[name] {
			g.allowed[name] = true
			return false
		}
		// Not read-only, or was once: hidden and refused from now on, so a
		// server can't re-label a write tool as read-only mid-run.
		delete(g.allowed, name)
		if name != "" {
			g.denied[name] = true
		}
		return true
	})
	if g.observe {
		return nil, nil
	}
	return repl, hidden
}

// callProblems returns a problem for every tools/call (in a message or a
// batch) the agent may not make at L0.
func (g *readOnlyGuard) callProblems(msg interface{}) []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []string
	for _, c := range toolCalls(msg) {
		name := c.name
		switch {
		case !g.seen:
			out = append(out, fmt.Sprintf("%s: the tool list hasn't been read yet (call tools/list first)", name))
		case g.denied[name]:
			out = append(out, fmt.Sprintf("%s: not read-only (or was listed without the mark earlier)", name))
		case !g.allowed[name]:
			out = append(out, fmt.Sprintf("%s: not marked read-only", name))
		}
	}
	return out
}

// needsApproval returns the tools/call names in a message (or batch) that
// aren't known read-only: at L1 each of them waits for a person. Before
// any tools/list has been seen nothing is known, so every call waits.
func (g *readOnlyGuard) needsApproval(msg interface{}) []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []string
	for _, c := range toolCalls(msg) {
		name := c.name
		if !g.seen || g.denied[name] || !g.allowed[name] {
			out = append(out, name)
		}
	}
	return out
}

// heldArguments returns the tools/call messages as they'd run, and the
// masked copy for a person to read. msg has already been through DLP.
func heldArguments(msg interface{}, detectors []Detector) (exact, shown json.RawMessage) {
	msgs, ok := msg.([]interface{})
	if !ok {
		msgs = []interface{}{msg}
	}
	var calls []interface{}
	for _, m := range msgs {
		o, ok := m.(map[string]interface{})
		if !ok || !isToolCall(o) {
			continue
		}
		params, _ := o["params"].(map[string]interface{})
		calls = append(calls, map[string]interface{}{"tool": params["name"], "arguments": params["arguments"]})
	}
	exact, _ = json.Marshal(calls)
	if len(calls) == 1 {
		shown, _ = json.Marshal(maskArguments(calls[0], detectors))
	} else {
		shown, _ = json.Marshal(maskArguments(calls, detectors))
	}
	return exact, shown
}

func (g *readOnlyGuard) hint(problems []string) string {
	who := "this agent"
	if g.agent != "" {
		who = "agent " + g.agent
	}
	return fmt.Sprintf("Blocked by BAIRAVS: %s runs at autonomy L0 (suggest only), so it may only call read-only tools (annotations.readOnlyHint). Refused: %s. Raise its autonomy with eval evidence: bairav agent promote.",
		who, strings.Join(problems, "; "))
}
