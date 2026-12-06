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
	"fmt"
	"sort"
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
	res, ok := msg["result"].(map[string]interface{})
	if !ok {
		return nil, nil
	}
	arr, ok := res["tools"].([]interface{})
	if !ok {
		return nil, nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.seen = true
	kept := make([]interface{}, 0, len(arr))
	var hidden []string
	for _, t := range arr {
		tool, ok := t.(map[string]interface{})
		if !ok {
			continue
		}
		name, _ := tool["name"].(string)
		if name != "" && isReadOnly(tool) && !g.denied[name] {
			g.allowed[name] = true
			kept = append(kept, t)
			continue
		}
		// Not read-only, or was once: hidden and refused from now on, so a
		// server can't re-label a write tool as read-only mid-run.
		delete(g.allowed, name)
		if name != "" {
			g.denied[name] = true
		}
		hidden = append(hidden, name)
	}
	if len(hidden) == 0 {
		return nil, nil
	}
	sort.Strings(hidden)
	out := make(map[string]interface{}, len(msg))
	for k, v := range msg {
		out[k] = v
	}
	newRes := make(map[string]interface{}, len(res))
	for k, v := range res {
		newRes[k] = v
	}
	newRes["tools"] = kept
	out["result"] = newRes
	return out, hidden
}

// callProblems returns a problem for every tools/call (in a message or a
// batch) the agent may not make at L0.
func (g *readOnlyGuard) callProblems(msg interface{}) []string {
	msgs, ok := msg.([]interface{})
	if !ok {
		msgs = []interface{}{msg}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []string
	for _, m := range msgs {
		o, ok := m.(map[string]interface{})
		if !ok || o["method"] != "tools/call" {
			continue
		}
		params, _ := o["params"].(map[string]interface{})
		name, _ := params["name"].(string)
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

func (g *readOnlyGuard) hint(problems []string) string {
	who := "this agent"
	if g.agent != "" {
		who = "agent " + g.agent
	}
	return fmt.Sprintf("Blocked by BAIRAVS: %s runs at autonomy L0 (suggest only), so it may only call read-only tools (annotations.readOnlyHint). Refused: %s. Raise its autonomy with eval evidence: bairav agent promote.",
		who, strings.Join(problems, "; "))
}
