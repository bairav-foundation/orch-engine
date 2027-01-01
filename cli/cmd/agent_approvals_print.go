// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/bairav-foundation/orch-engine/cli/internal/dlp"
)

var approvalIDRe = regexp.MustCompile(`^apr-[0-9a-f]{12}$`)

// writeApprovals prints what waits for a person, or at L2 what ran and
// wasn't reviewed yet, then the latest decisions. Arguments are printed in
// full: nobody should approve something they only saw the start of.
func writeApprovals(out io.Writer, agent string, review bool, pending, recent []dlp.Approval, now time.Time) {
	sort.Slice(pending, func(i, j int) bool { return pending[i].Expires.Before(pending[j].Expires) })
	sort.Slice(recent, func(i, j int) bool { return recent[i].Created.After(recent[j].Created) })
	var open, done []dlp.Approval
	for _, a := range recent {
		if a.Status == dlp.ApprovalRecorded {
			open = append(open, a)
		} else {
			done = append(done, a)
		}
	}
	if len(pending) > 0 {
		fmt.Fprintf(out, "%s is waiting for a decision (%d):\n", agent, len(pending))
		for _, a := range pending {
			writeCall(out, a, "refused in "+a.Expires.Sub(now).Round(time.Second).String()+" if nobody answers")
		}
		fmt.Fprintf(out, "\n  bairav agent approvals %s approve ID\n  bairav agent approvals %s deny ID --reason \"...\"\n", agent, agent)
	} else if !review {
		fmt.Fprintf(out, "Nothing waiting for %s.\n", agent)
	}
	if review && len(open) == 0 {
		fmt.Fprintf(out, "Nothing to review for %s.\n", agent)
	} else if review {
		fmt.Fprintf(out, "%s did this on its own; not reviewed yet (%d):\n", agent, len(open))
		for _, a := range open {
			writeCall(out, a, "ran "+now.Sub(a.Created).Round(time.Second).String()+" ago")
		}
		fmt.Fprintf(out, "\n  bairav agent approvals %s review ID\n", agent)
	}
	if len(done) == 0 {
		return
	}
	fmt.Fprintf(out, "\nLatest decisions:\n")
	for i, a := range done {
		if i == 10 {
			fmt.Fprintf(out, "  ... %d more; all of them are in the guard's log (mcp_approval)\n", len(done)-i)
			break
		}
		line := fmt.Sprintf("  %s  %-9s %s", a.ID, a.Status, printable(strings.Join(a.Tools, ", ")))
		if a.By != "" {
			line += "  by " + printable(a.By)
		}
		if a.Reason != "" {
			line += ": " + printable(a.Reason)
		}
		fmt.Fprintln(out, line)
	}
}

// writeAlert says why an agent is on alert. The excerpt is text someone
// outside wrote to be believed, so it's quoted and escaped.
func writeAlert(out io.Writer, agent string, a dlp.Alert, now time.Time) {
	fmt.Fprintf(out, "! %s is on alert for another %s: %s.\n", agent, a.Until.Sub(now).Round(time.Minute), printable(a.String()))
	fmt.Fprintf(out, "  Its actions wait for you until then. If all is well: bairav agent approvals %s clear\n\n", agent)
}

func writeCall(out io.Writer, a dlp.Approval, when string) {
	fmt.Fprintf(out, "\n  %s  %s", a.ID, printable(strings.Join(a.Tools, ", ")))
	if a.Skill != "" {
		fmt.Fprintf(out, "  (Skill %s)", printable(a.Skill))
	}
	fmt.Fprintf(out, "  %s\n", when)
	if a.Warning != "" {
		fmt.Fprintf(out, "    ! careful: %s\n", printable(a.Warning))
	}
	for _, l := range argLines(a.Arguments) {
		fmt.Fprintf(out, "    %s\n", l)
	}
}

// plainJSON undoes the escapes Go puts in JSON for the sake of HTML: a
// person should read "<b>", not "\u003cb\u003e". An escaped backslash goes
// first, so it's never taken for the start of one.
var plainJSON = strings.NewReplacer(`\\`, `\\`, `\u003c`, "<", `\u003e`, ">", `\u0026`, "&")

// argLines is a call's arguments as indented JSON, safe to print.
func argLines(raw json.RawMessage) []string {
	var b bytes.Buffer
	if json.Indent(&b, raw, "", "  ") != nil {
		b.Reset()
		b.Write(raw)
	}
	lines := strings.Split(plainJSON.Replace(b.String()), "\n")
	for i, l := range lines {
		lines[i] = printable(l)
	}
	return lines
}

// printable shows control and invisible formatting characters as escapes.
// The agent picks this text; it must not be able to clear the screen, hide
// part of a line or reorder it (bidi overrides) in front of an approver.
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
