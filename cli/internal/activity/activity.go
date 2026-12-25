// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

// Package activity turns the audit records of an agent's sidecars into a
// timeline a person can read: which tools it called, what was refused and
// why, and who decided what. Input is log text, so it's testable without
// Kubernetes.
package activity

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/bairav-foundation/orch-engine/cli/internal/dlp"
)

// Kinds of Event.
const (
	Called   = "called"   // a tool call went to the tool server
	Refused  = "refused"  // a tool call was stopped
	Held     = "held"     // waiting for a person
	Decided  = "decided"  // a person answered, or nobody did
	Recorded = "recorded" // L2: ran, listed for review
	CutOff   = "cut-off"  // refused too often
	Alert    = "alert"    // read something suspicious, or from outside
)

// Event is one line of the timeline.
type Event struct {
	Time  time.Time `json:"time"`
	Kind  string    `json:"kind"`
	Skill string    `json:"skill,omitempty"`
	Tools []string  `json:"tools,omitempty"`
	Text  string    `json:"text"`
	By    string    `json:"by,omitempty"`
}

// Activity is what an agent did.
type Activity struct {
	Agent  string  `json:"agent"`
	Events []Event `json:"events"`
	// Calls and RefusedCalls count tool calls by tool name.
	Calls        map[string]int `json:"calls"`
	RefusedCalls map[string]int `json:"refusedCalls"`
	ModelCalls   int            `json:"modelCalls"`
	ModelBlocked int            `json:"modelBlocked"` // by DLP or the budget
	Labels       map[string]int `json:"labels"`       // what DLP found in model traffic: label -> records
	Unreadable   int            `json:"unreadableRecords,omitempty"`
}

// New returns an empty Activity.
func New(agent string) *Activity {
	return &Activity{Agent: agent, Events: []Event{}, Calls: map[string]int{}, RefusedCalls: map[string]int{}, Labels: map[string]int{}}
}

// maxRecord is the longest log line read. The kubelet splits longer ones.
const maxRecord = 1 << 20

// AddToolLog adds the log of the tool guard in front of a Skill. Lines that
// aren't JSON (start-up messages) are skipped.
func (a *Activity) AddToolLog(skill string, log io.Reader) error {
	// A record carries the time its call arrived, and is written when it's
	// done: a call that waited five minutes for approval would sort before
	// the approval. So use the end, and never go back within one log.
	var last time.Time
	return a.read(log, func(e dlp.AuditEntry) {
		at := e.Timestamp.Add(time.Duration(e.LatencyMS) * time.Millisecond)
		if at.Before(last) {
			at = last
		}
		last = at
		add := func(kind string, tools []string, text, by string) {
			a.Events = append(a.Events, Event{Time: at, Kind: kind, Skill: skill, Tools: tools, Text: text, By: by})
		}
		count := func(to map[string]int) {
			for _, t := range e.Calls {
				to[t]++
			}
		}
		switch e.Event {
		case "":
			switch {
			case len(e.Calls) == 0: // listing tools, pings
			case e.Action == dlp.ActionBlock: // the decision has its own record
				count(a.RefusedCalls)
			default:
				count(a.Calls)
				text := "called"
				if e.UpstreamCode == 0 || e.UpstreamCode >= 400 {
					text = fmt.Sprintf("called, and the tool server failed (HTTP %d)", e.UpstreamCode)
				}
				add(Called, e.Calls, text, "")
			}
		case "mcp_autonomy_blocked", "mcp_rule_blocked", "mcp_tools_blocked":
			if len(e.Calls) == 0 {
				return // a tools/list held back, not a call
			}
			count(a.RefusedCalls)
			add(Refused, e.Calls, "refused: "+strings.Join(e.ToolProblems, "; "), "")
		case "mcp_agent_stopped":
			count(a.RefusedCalls)
			add(Refused, e.Calls, "refused: cut off after too many refused calls", "")
		case "mcp_suspicious_text":
			add(Alert, e.Calls, fmt.Sprintf("returned text that looks like orders to the agent (score %.1f)", e.InjectionScore), "")
		case "mcp_on_alert":
			why := "suspicious text"
			if len(e.ToolProblems) > 0 && e.ToolProblems[0] == "outside" {
				why = "text from outside"
			}
			add(Alert, nil, "on alert after "+why+": actions wait for a person", "")
		case "mcp_agent_cut_off":
			add(CutOff, nil, "cut off from this Skill: too many refused calls", "")
		case "mcp_approval":
			ap := e.Approval
			if ap == nil {
				return
			}
			switch ap.Status {
			case dlp.ApprovalPending:
				add(Held, ap.Tools, "waiting for a person ("+ap.ID+")", "")
			case dlp.ApprovalRecorded:
				add(Recorded, ap.Tools, "listed for review ("+ap.ID+")", "")
			case "cleared":
				add(Decided, nil, "alert cleared by "+ap.By, ap.By)
			case dlp.ApprovalRepeat:
				add(Decided, ap.Tools, "refused: the same call was just denied by "+ap.By, ap.By)
			case dlp.ApprovalOverflow:
				add(Decided, ap.Tools, "refused: too many calls were waiting", "")
			case dlp.ApprovalExpired:
				add(Decided, ap.Tools, "refused: nobody answered ("+ap.ID+")", "")
			case dlp.ApprovalCancelled:
				add(Decided, ap.Tools, "the agent stopped waiting ("+ap.ID+")", "")
			default: // approved, denied, reviewed
				text := ap.Status + " by " + ap.By + " (" + ap.ID + ")"
				if ap.Reason != "" {
					text += ": " + ap.Reason
				}
				add(Decided, ap.Tools, text, ap.By)
			}
		}
	})
}

// AddModelLog adds the log of a DLP sidecar in front of a model. Model
// calls are counted, not listed.
func (a *Activity) AddModelLog(log io.Reader) error {
	return a.read(log, func(e dlp.AuditEntry) {
		if e.Event != "" && e.Event != "budget_exceeded" {
			return
		}
		a.ModelCalls++
		if e.Event == "budget_exceeded" || e.Action == dlp.ActionBlock {
			a.ModelBlocked++
		}
		seen := map[string]bool{}
		for _, l := range append(append([]string{}, e.Labels...), e.ResponseLabels...) {
			if !seen[l] {
				seen[l] = true
				a.Labels[l]++
			}
		}
	})
}

func (a *Activity) read(log io.Reader, add func(dlp.AuditEntry)) error {
	sc := bufio.NewScanner(log)
	sc.Buffer(make([]byte, 0, 64<<10), maxRecord)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var e dlp.AuditEntry
		if json.Unmarshal([]byte(line), &e) != nil || e.Timestamp.IsZero() {
			a.Unreadable++
			continue
		}
		add(e)
	}
	return sc.Err()
}

// Sort puts the events in time order. Call it after the last log.
func (a *Activity) Sort() {
	sort.SliceStable(a.Events, func(i, j int) bool { return a.Events[i].Time.Before(a.Events[j].Time) })
}

// Text renders the last limit events (0 = all) under a short summary.
func (a *Activity) Text(limit int, loc *time.Location) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s\n", a.Agent)
	fmt.Fprintf(&b, "  tools    %s\n", counts(a.Calls, "no tool calls"))
	if len(a.RefusedCalls) > 0 {
		fmt.Fprintf(&b, "  refused  %s\n", counts(a.RefusedCalls, ""))
	}
	if a.ModelCalls > 0 {
		fmt.Fprintf(&b, "  models   %d calls, %d stopped", a.ModelCalls, a.ModelBlocked)
		if len(a.Labels) > 0 {
			fmt.Fprintf(&b, "; DLP found %s", counts(a.Labels, ""))
		}
		b.WriteString("\n")
	}
	if a.Unreadable > 0 {
		fmt.Fprintf(&b, "  ! %d log records couldn't be read, so this may be incomplete\n", a.Unreadable)
	}
	ev := a.Events
	if limit > 0 && len(ev) > limit {
		fmt.Fprintf(&b, "\n  (%d earlier events; --limit 0 shows all)\n", len(ev)-limit)
		ev = ev[len(ev)-limit:]
	} else if len(ev) > 0 {
		b.WriteString("\n")
	}
	mark := map[string]string{Called: " ", Recorded: " ", Held: "?", Refused: "x", CutOff: "!", Alert: "!", Decided: ">"}
	day := ""
	for _, e := range ev {
		t := e.Time.In(loc)
		if d := t.Format("Mon 2 Jan"); d != day {
			day = d
			fmt.Fprintf(&b, "  %s\n", d)
		}
		what := e.Skill
		if len(e.Tools) > 0 {
			what += "/" + strings.Join(e.Tools, ",")
		}
		fmt.Fprintf(&b, "  %s %s %s  %s\n", t.Format("15:04:05"), mark[e.Kind], printable(what), printable(e.Text))
	}
	return b.String()
}

func counts(m map[string]int, none string) string {
	if len(m) == 0 {
		return none
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if m[keys[i]] != m[keys[j]] {
			return m[keys[i]] > m[keys[j]]
		}
		return keys[i] < keys[j]
	})
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = fmt.Sprintf("%s ×%d", printable(k), m[k])
	}
	return strings.Join(parts, ", ")
}

// printable shows control and invisible characters as escapes: the agent
// picks tool names, and must not be able to rewrite its own record on
// someone's screen.
func printable(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r == unicode.ReplacementChar || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029' {
			fmt.Fprintf(&b, "\\u%04x", r)
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}
