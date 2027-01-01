// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package dlp

// Per-tool rules: what an agent may do with one Skill's tools, on top of its
// autonomy level.
//
//	deny     never: hidden from tools/list and refused
//	allow    when set, only these: everything else is hidden and refused
//	approve  always waits for a person, at every level, read-only or not
//	outside  its results come from people you don't know (see alert.go)
//
// deny wins over allow, and both win over approve. Rules only take away: a
// tool that's allowed here still needs the level (at L0, the read-only mark).
//
// Names may use * for any run of characters ("delete_*"). deny and approve
// ignore case and surrounding space, because a server might; allow is exact.
//
// deny and approve can also look at one argument:
//
//	refund_order(amount > 50)        numbers: > >= < <=
//	send_email(to != *@acme.com)     text: = !=, with *
//
// Such a rule applies when the condition holds, and also when it can't be
// told: the argument is missing, or isn't something the condition can read.
// An agent must not get past a limit by leaving out the amount.
//
// And they can look at what the agent did before (limits.go):
//
//	send_email(count > 100/hour)         how often
//	refund_order(sum amount > 500/day)   how much, added up

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// MCPToolRuleCode is the JSON-RPC error code for a call to a tool the
// agent's rules don't allow.
const MCPToolRuleCode = -32006

// ToolRules are one Skill's rules for one agent.
type ToolRules struct {
	Allow   []string `json:"allow,omitempty"`
	Approve []string `json:"approve,omitempty"`
	Deny    []string `json:"deny,omitempty"`
	// Outside are tools whose results come from people you don't know: mail,
	// web pages, tickets. After a call to one, the agent is on alert.
	Outside []string `json:"outside,omitempty"`

	allow, approve, deny, outsideRules []toolRule // set by compile
	spent                              *ledger    // for rules that look back
}

// toolRule is one parsed rule.
type toolRule struct {
	text string // as written
	tool string
	cond *argCond  // nil = every call
	over *overTime // instead of cond: what the agent did in a while
}

// argCond is a condition on one argument.
type argCond struct {
	path   []string // "order.amount" looks inside objects
	op     string
	number float64 // for > >= < <=
	text   string  // for = !=
}

var (
	ruleRe = regexp.MustCompile(`^([^()]+?)\s*(?:\(\s*((?:sum\s+)?[A-Za-z0-9_.-]+)\s*(>=|<=|!=|>|<|=)\s*([^()]+?)\s*\))?$`)
	numRe  = regexp.MustCompile(`^-?[0-9]+(\.[0-9]+)?([eE][+-]?[0-9]+)?$`)
)

// ParseToolRules reads rules from JSON; "" is no rules. An unknown field is
// an error: a misspelt "deny" must not be read as no rule.
func ParseToolRules(s string) (*ToolRules, error) {
	if strings.TrimSpace(s) == "" {
		return nil, nil
	}
	dec := json.NewDecoder(strings.NewReader(s))
	dec.DisallowUnknownFields()
	var r ToolRules
	if err := dec.Decode(&r); err != nil {
		return nil, fmt.Errorf("tool rules: %w", err)
	}
	if err := r.compile(); err != nil {
		return nil, err
	}
	if len(r.Allow)+len(r.Approve)+len(r.Deny)+len(r.Outside) == 0 {
		return nil, nil
	}
	return &r, nil
}

// CheckToolRules reports the first rule that can't be read.
func CheckToolRules(allow, approve, deny, outside []string) error {
	return (&ToolRules{Allow: allow, Approve: approve, Deny: deny, Outside: outside}).compile()
}

func (r *ToolRules) compile() error {
	if r == nil {
		return nil
	}
	r.allow, r.approve, r.deny, r.outsideRules = nil, nil, nil, nil
	r.spent = &ledger{now: time.Now}
	for _, l := range []struct {
		from []string
		to   *[]toolRule
	}{{r.Allow, &r.allow}, {r.Approve, &r.approve}, {r.Deny, &r.deny}, {r.Outside, &r.outsideRules}} {
		for _, s := range l.from {
			one, err := parseToolRule(s)
			if err != nil {
				return err
			}
			if (l.to == &r.allow || l.to == &r.outsideRules) && (one.cond != nil || one.over != nil) {
				return fmt.Errorf("tool rule %q: allow and outside take tool names only; put the condition in deny or approve", s)
			}
			*l.to = append(*l.to, one)
		}
	}
	return nil
}

func parseToolRule(s string) (toolRule, error) {
	m := ruleRe.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return toolRule{}, fmt.Errorf("tool rule %q: write TOOL, or TOOL(argument OP value) with > >= < <= = or !=", s)
	}
	out := toolRule{text: strings.TrimSpace(s), tool: m[1]}
	if m[2] == "" {
		return out, nil
	}
	over, err := parseOverTime(s, m[2], m[3], m[4])
	if err != nil {
		return toolRule{}, err
	}
	if over != nil {
		out.over = over
		return out, nil
	}
	c := &argCond{path: strings.Split(m[2], "."), op: m[3], text: m[4]}
	for _, p := range c.path {
		if p == "" {
			return toolRule{}, fmt.Errorf("tool rule %q: %q isn't an argument name", s, m[2])
		}
	}
	if c.op != "=" && c.op != "!=" {
		n, ok := plainNumber(m[4])
		if !ok {
			return toolRule{}, fmt.Errorf("tool rule %q: %s compares numbers, and %q isn't one", s, c.op, m[4])
		}
		c.number = n
	}
	out.cond = c
	return out, nil
}

// plainNumber reads a decimal number and nothing fancier: "1,000", "0x10"
// or "NaN" could mean something else to the tool.
func plainNumber(s string) (float64, bool) {
	if !numRe.MatchString(s) {
		return 0, false
	}
	n, err := strconv.ParseFloat(s, 64)
	return n, err == nil && !math.IsInf(n, 0)
}

// applies reports whether the condition holds for a call's arguments, or
// can't be told.
func (c *argCond) applies(args interface{}) bool {
	if c == nil {
		return true
	}
	v, ok := argAt(args, c.path)
	return !ok || c.holds(v)
}

// argAt finds an argument; ok is false when there's no telling what it is.
func argAt(args interface{}, path []string) (v interface{}, ok bool) {
	v = args
	for _, p := range path {
		o, ok := v.(map[string]interface{})
		if !ok {
			return nil, false
		}
		// Some servers read "Amount" as amount. With both present there's
		// no telling which one counts.
		found := 0
		for k, val := range o {
			if strings.EqualFold(k, p) {
				v, found = val, found+1
			}
		}
		if found != 1 {
			return nil, false
		}
	}
	return v, true
}

func (c *argCond) holds(v interface{}) bool {
	var s string
	switch t := v.(type) {
	case []interface{}: // a list of recipients: one is enough
		if len(t) == 0 {
			return true
		}
		for _, one := range t {
			if c.holds(one) {
				return true
			}
		}
		return false
	case string:
		s = t
	case json.Number:
		s = t.String()
	case bool:
		s = strconv.FormatBool(t)
	default:
		return true
	}
	n, isNum := plainNumber(s)
	if want, ok := plainNumber(c.text); ok && isNum { // 5 is 5.0
		switch c.op {
		case "=":
			return n == want
		case "!=":
			return n != want
		}
	}
	switch c.op {
	case "=":
		// "a@x.com, b@rival.com" contains the address someone named, so look
		// at the parts too.
		for _, part := range append(strings.FieldsFunc(s, isSeparator), s) {
			if matchStar(foldText(c.text), foldText(part), false) {
				return true
			}
		}
		return false
	case "!=":
		// Here * stops at separators: "evil@x.com, a@acme.com" is not an
		// address at acme.com.
		return !matchStar(foldText(c.text), strings.ToLower(s), true)
	}
	if !isNum {
		return true
	}
	switch c.op {
	case ">":
		return n > c.number
	case ">=":
		return n >= c.number
	case "<":
		return n < c.number
	default: // <=
		return n <= c.number
	}
}

func foldText(s string) string { return strings.ToLower(strings.TrimSpace(s)) }

func isSeparator(r rune) bool {
	return unicode.IsSpace(r) || unicode.IsControl(r) || strings.ContainsRune(`,;<>"'()`, r)
}

// refuses says why the agent may not make a call; "" = it may.
func (r *ToolRules) refuses(c calledTool) string {
	if r == nil {
		return ""
	}
	if c.name == "" {
		return "a call that doesn't name its tool"
	}
	if hit := match(r.deny, c); hit != nil {
		return c.name + ": denied by the rule " + hit.text
	}
	if !r.allows(c.name) {
		return c.name + ": not in the agent's allowed tools"
	}
	return ""
}

func (r *ToolRules) allows(name string) bool {
	if len(r.allow) == 0 {
		return true
	}
	for _, a := range r.allow {
		if matchStar(a.tool, name, false) {
			return true
		}
	}
	return false
}

// hides reports whether a tool is kept out of tools/list: it can never be
// called, whatever the arguments.
func (r *ToolRules) hides(name string) bool {
	if name == "" || !r.allows(name) {
		return true
	}
	for i := range r.deny {
		if r.deny[i].cond == nil && r.deny[i].over == nil && matchStar(foldText(r.deny[i].tool), foldText(name), false) {
			return true
		}
	}
	return false
}

// asks reports whether a call always waits for a person.
func (r *ToolRules) asks(c calledTool) bool {
	return r != nil && match(r.approve, c) != nil
}

// outside returns the first tool a message calls whose results come from
// outside, "" for none.
func (r *ToolRules) outside(msg interface{}) string {
	if r == nil || len(r.outsideRules) == 0 {
		return ""
	}
	for _, c := range toolCalls(msg) {
		if match(r.outsideRules, c) != nil {
			return c.name
		}
	}
	return ""
}

func match(rules []toolRule, c calledTool) *toolRule {
	for i := range rules {
		if rules[i].over == nil && matchStar(foldText(rules[i].tool), foldText(c.name), false) && rules[i].cond.applies(c.args) {
			return &rules[i]
		}
	}
	return nil
}

// matchStar matches a pattern whose only special character is *. With
// word set, * doesn't match separators or @, so a pattern for one address
// can't match a list of them.
func matchStar(pattern, s string, word bool) bool {
	parts := strings.Split(pattern, "*")
	if len(parts) == 1 {
		return pattern == s
	}
	if word {
		// What the stars match can't contain a separator, so the text has
		// no more of them than the pattern itself.
		count := func(x string) (n int) {
			for _, r := range x {
				if isSeparator(r) || r == '@' {
					n++
				}
			}
			return n
		}
		if count(s) != count(pattern) {
			return false
		}
	}
	first, last := parts[0], parts[len(parts)-1]
	if len(s) < len(first)+len(last) || !strings.HasPrefix(s, first) || !strings.HasSuffix(s, last) {
		return false
	}
	s = s[len(first) : len(s)-len(last)]
	for _, mid := range parts[1 : len(parts)-1] {
		i := strings.Index(s, mid)
		if i < 0 {
			return false
		}
		s = s[i+len(mid):]
	}
	return true
}

// disguisedKey returns a key of a JSON-RPC message that's a known one in
// another spelling ("Method", "Params"). Servers written in Go, for one,
// match keys without regard to case: they'd run a call this proxy didn't
// recognise as one.
func disguisedKey(msg interface{}) string {
	msgs, ok := msg.([]interface{})
	if !ok {
		msgs = []interface{}{msg}
	}
	odd := func(o map[string]interface{}, known ...string) string {
		for k := range o {
			for _, want := range known {
				if k != want && strings.EqualFold(k, want) {
					return k
				}
			}
		}
		return ""
	}
	for _, m := range msgs {
		o, ok := m.(map[string]interface{})
		if !ok {
			continue
		}
		if k := odd(o, "jsonrpc", "id", "method", "params"); k != "" {
			return k
		}
		if p, ok := o["params"].(map[string]interface{}); ok && isToolCall(o) {
			if k := odd(p, "name", "arguments"); k != "" {
				return k
			}
		}
	}
	return ""
}

// callNames names the tools a message calls, for the audit log.
func callNames(msg interface{}) []string {
	var out []string
	for i, c := range toolCalls(msg) {
		if i == 20 {
			return append(out, "...")
		}
		n := c.name
		if r := []rune(n); len(r) > 128 {
			n = string(r[:128]) + "..."
		}
		out = append(out, n)
	}
	return out
}

// calledTool is one tools/call.
type calledTool struct {
	name string
	args interface{}
}

// isToolCall reports whether a message is a tools/call, also in a spelling
// only a forgiving server would take.
func isToolCall(o map[string]interface{}) bool {
	m, _ := o["method"].(string)
	return strings.EqualFold(strings.TrimSpace(m), "tools/call")
}

// toolCalls returns every tools/call in a message or batch.
func toolCalls(msg interface{}) []calledTool {
	msgs, ok := msg.([]interface{})
	if !ok {
		msgs = []interface{}{msg}
	}
	var out []calledTool
	for _, m := range msgs {
		o, ok := m.(map[string]interface{})
		if !ok || !isToolCall(o) {
			continue
		}
		params, _ := o["params"].(map[string]interface{})
		name, _ := params["name"].(string)
		out = append(out, calledTool{name: name, args: params["arguments"]})
	}
	return out
}

// callProblems returns a problem for every tools/call the rules refuse.
func (r *ToolRules) callProblems(msg interface{}) []string {
	if r == nil {
		return nil
	}
	var out []string
	for _, c := range toolCalls(msg) {
		if why := r.refuses(c); why != "" {
			out = append(out, why)
		}
	}
	return out
}

// filter removes the tools the agent may never call from a tools/list
// reply. It returns the replacement (nil when nothing changed) and what it
// hid.
func (r *ToolRules) filter(msg map[string]interface{}) (map[string]interface{}, []string) {
	if r == nil {
		return nil, nil
	}
	return dropTools(msg, func(tool map[string]interface{}) bool {
		name, _ := tool["name"].(string)
		return r.hides(name)
	})
}

// dropTools copies a tools/list reply without the tools drop picks.
func dropTools(msg map[string]interface{}, drop func(map[string]interface{}) bool) (map[string]interface{}, []string) {
	res, ok := msg["result"].(map[string]interface{})
	if !ok {
		return nil, nil
	}
	arr, ok := res["tools"].([]interface{})
	if !ok {
		return nil, nil
	}
	kept := make([]interface{}, 0, len(arr))
	var hidden []string
	for _, t := range arr {
		tool, ok := t.(map[string]interface{})
		if !ok || drop(tool) {
			name, _ := tool["name"].(string)
			hidden = append(hidden, name)
			continue
		}
		kept = append(kept, t)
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

func toolRuleHint(agent string, problems []string) string {
	who := "this agent"
	if agent != "" {
		who = "agent " + agent
	}
	return fmt.Sprintf("Blocked by BAIRAVS: %s may not make this call. Refused: %s. Don't retry it; a person can change the rules (spec.tools on the Agent).",
		who, strings.Join(problems, "; "))
}
