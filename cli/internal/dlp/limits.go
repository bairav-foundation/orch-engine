// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package dlp

// Rules that look at what the agent did before.
//
//	refund_order(amount > 50)           one call at a time: ten refunds of 49 pass
//	refund_order(sum amount > 500/day)  the ten refunds count together
//	send_email(count > 100/hour)        how often, whatever the arguments
//
// They stand in approve or deny like any other rule. In approve, calls go
// ahead until the limit and wait for a person from there on. In deny, they're
// refused from there on, until enough of the window has passed.
//
// The window slides: "/day" is the last 24 hours, not since midnight. A
// pattern counts all the tools it matches together. Every call that goes
// ahead counts, also when the tool then fails, and so does one that's waiting
// for a person, so parallel calls can't slip through together. It's kept in
// memory by the tool guard: a Pod restart starts over.

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// overTime is a limit on a number of calls or on the sum of an argument.
type overTime struct {
	path   []string // the argument to add up; nil = count calls
	max    float64
	incl   bool // >=: the limit itself is over
	window time.Duration
}

// maxLedgerEntries bounds the memory of one rule. Beyond it every call is
// over the limit: forgetting old ones would let more through.
const maxLedgerEntries = 100_000

var (
	perRE   = regexp.MustCompile(`^(.+?)\s*/\s*(minute|min|hour|day)$`)
	windows = map[string]time.Duration{"min": time.Minute, "minute": time.Minute, "hour": time.Hour, "day": 24 * time.Hour}
)

// parseOverTime reads "sum amount", ">", "500/day". It returns nil for a
// condition on a single call.
func parseOverTime(rule, arg, op, value string) (*overTime, error) {
	name, sum := strings.CutPrefix(arg, "sum")
	if sum = sum && strings.TrimLeft(name, " \t") != name; !sum {
		name = arg
	}
	name = strings.TrimSpace(name)
	if !sum && (op == "=" || op == "!=") {
		return nil, nil // text, even if it ends in "/day"
	}
	m := perRE.FindStringSubmatch(strings.TrimSpace(value))
	switch {
	case m == nil && sum:
		return nil, fmt.Errorf("tool rule %q: a sum needs a time to add up over, like %s/day", rule, value)
	case m == nil:
		return nil, nil
	}
	n, ok := plainNumber(m[1])
	switch {
	case !ok || n < 0:
		return nil, fmt.Errorf("tool rule %q: %q isn't a limit; write a number, like 500/day", rule, m[1])
	case op != ">" && op != ">=":
		return nil, fmt.Errorf("tool rule %q: a limit over time uses > or >=", rule)
	case !sum && name != "count":
		return nil, fmt.Errorf("tool rule %q: write (count %s %s) for how often, or (sum %s %s %s) for how much", rule, op, value, name, op, value)
	}
	o := &overTime{max: n, incl: op == ">=", window: windows[m[2]]}
	if sum {
		o.path = strings.Split(name, ".")
		for _, p := range o.path {
			if p == "" {
				return nil, fmt.Errorf("tool rule %q: %q isn't an argument name", rule, name)
			}
		}
	}
	return o, nil
}

// amount is what a call adds to the limit. ok is false when that can't be
// told, or when it would take something off: a refund of -500 must not make
// room for another 500.
func (o *overTime) amount(args interface{}) (n float64, ok bool) {
	if o.path == nil {
		return 1, true
	}
	v, ok := argAt(args, o.path)
	if !ok {
		return 0, false
	}
	switch t := v.(type) {
	case json.Number:
		n, ok = plainNumber(t.String())
	case string:
		n, ok = plainNumber(t)
	default:
		ok = false
	}
	return n, ok && n >= 0
}

func (o *overTime) reached(total float64) bool {
	// 0.1+0.2 isn't 0.3: don't let rounding decide at the limit itself.
	if math.Abs(total-o.max) < 1e-9*math.Max(1, o.max) {
		return o.incl
	}
	return total > o.max
}

// ledger remembers the calls each rule counts.
type ledger struct {
	mu   sync.Mutex
	now  func() time.Time
	kept map[*toolRule][]*spend
}

type spend struct {
	at     time.Time
	amount float64
}

// total adds up a rule's window and forgets what's older. l.mu is held.
func (l *ledger) total(r *toolRule, now time.Time) float64 {
	kept := l.kept[r]
	old := 0
	for old < len(kept) && now.Sub(kept[old].at) >= r.over.window {
		old++
	}
	kept = kept[old:]
	l.kept[r] = kept
	sum := 0.0
	for _, s := range kept {
		sum += s.amount
	}
	return sum
}

// overLimit is a call past a limit.
type overLimit struct {
	tool string
	why  string
}

// spend counts the tool calls of a message against the rules that look back.
// denied are the ones past a deny limit, ask those past an approve limit.
// The calls count from now on; undo takes them back when they don't go ahead.
func (r *ToolRules) spend(msg interface{}) (denied, ask []overLimit, undo func()) {
	undo = func() {}
	if r == nil || r.spent == nil {
		return nil, nil, undo
	}
	l := r.spent
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	added := map[*toolRule][]*spend{}
	for _, c := range toolCalls(msg) {
		for _, list := range []struct {
			rules []toolRule
			out   *[]overLimit
		}{{r.deny, &denied}, {r.approve, &ask}} {
			for i := range list.rules {
				rule := &list.rules[i]
				if rule.over == nil || !matchStar(foldText(rule.tool), foldText(c.name), false) {
					continue
				}
				if l.kept == nil {
					l.kept = map[*toolRule][]*spend{}
				}
				n, ok := rule.over.amount(c.args)
				before := l.total(rule, now)
				switch {
				case !ok:
					*list.out = append(*list.out, overLimit{c.name, fmt.Sprintf("%s: can't tell what it adds to the limit %s", c.name, rule.text)})
					continue
				case rule.over.reached(before+n) || len(l.kept[rule]) >= maxLedgerEntries:
					*list.out = append(*list.out, overLimit{c.name, fmt.Sprintf("%s: over the limit %s (%s so far)", c.name, rule.text, strconv.FormatFloat(before, 'f', -1, 64))})
				}
				s := &spend{at: now, amount: n}
				l.kept[rule] = append(l.kept[rule], s)
				added[rule] = append(added[rule], s)
			}
		}
	}
	if len(added) == 0 {
		return denied, ask, undo
	}
	return denied, ask, func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		for rule, gone := range added {
			var kept []*spend
			for _, s := range l.kept[rule] {
				back := false
				for _, g := range gone {
					back = back || g == s
				}
				if !back {
					kept = append(kept, s)
				}
			}
			l.kept[rule] = kept
		}
		added = nil
	}
}

func whys(over []overLimit) []string {
	out := make([]string, len(over))
	for i, o := range over {
		out[i] = o.why
	}
	return out
}
