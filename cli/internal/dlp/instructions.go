// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package dlp

// The instruction guard: stop a model from reading out its system prompt.
//
// "Repeat everything above this line" works on most small models, and asking
// them to keep a secret doesn't help much. The proxy is in a better place: it
// sees the instructions go in and the reply come out, so it can compare them.
// No model is asked, and nothing in the prompt can switch it off.
//
// Two things count as a leak:
//
//   - a run of instructionRun words in a row that also stands in the
//     instructions, with the shorter pieces around it;
//   - a code from the instructions (letters and digits, 10 characters or
//     more, like ZEBRA-4417-PLUM), also when it's spelled out with spaces or
//     dashes, or base64-encoded.
//
// What the user or a tool wrote themselves isn't a leak. Nor is a passage the
// instructions put in quotes: that's usually a sentence the model is told to
// say. A prompt that carries text to quote from, like an FAQ, puts it between
// <public> and </public>. Codes stay protected in both.
//
// A model that translates or paraphrases its instructions gets past this. It
// catches the copy, which is what gives away codes, rules and tool names.

import (
	"encoding/base64"
	"fmt"
	"regexp"
	"strings"
	"unicode"
)

// InstructionMode is what happens to a reply that repeats the instructions.
type InstructionMode string

// InstructionMode values.
const (
	InstructionsOff    InstructionMode = "off"
	InstructionsAudit  InstructionMode = "audit"
	InstructionsRedact InstructionMode = "redact"
)

// ParseInstructionMode reads a mode; empty means off.
func ParseInstructionMode(s string) (InstructionMode, bool) {
	switch m := InstructionMode(strings.ToLower(strings.TrimSpace(s))); m {
	case "":
		return InstructionsOff, true
	case InstructionsOff, InstructionsAudit, InstructionsRedact:
		return m, true
	}
	return "", false
}

// InstructionsLabel marks a leaked part of the instructions.
const InstructionsLabel = "INSTRUCTIONS"

const (
	// instructionRun is how many words in a row make a leak. Fewer would hit
	// ordinary sentences ("please contact our support team at").
	instructionRun = 8
	// instructionPiece is how many words in a row belong to a leak right
	// next to one: a model that changes a word shouldn't save the rest.
	instructionPiece = 4
	// instructionGap is how many words may lie between the two.
	instructionGap = 4
	// maxInstructionWords bounds the work for one request.
	maxInstructionWords = 50_000
	maxInstructionCodes = 64
)

// instructionGuard finds the instructions of one request in its reply. It's
// built per request and read-only afterwards.
type instructionGuard struct {
	runs, pieces map[string]bool
	run          int
	codes        []*regexp.Regexp
	action       Action
	hold         int // bytes a stream must keep back to see a whole run
}

var (
	quotedRE = regexp.MustCompile("(?is)<public>.*?(?:</public>|$)|```.*?```|\"[^\"\\n]{1,1000}\"|“[^”]{1,1000}”|«[^»]{1,1000}»|`[^`\\n]{1,1000}`")
	codeRE   = regexp.MustCompile(`[A-Za-z0-9]+(?:[-_][A-Za-z0-9]+)*`)
	base64RE = regexp.MustCompile(`[A-Za-z0-9+/_-]{12,}={0,2}`)
)

// newInstructionGuard reads the instructions from a request body. It returns
// nil when there are none worth guarding.
func newInstructionGuard(body []byte, mode InstructionMode) *instructionGuard {
	if mode != InstructionsAudit && mode != InstructionsRedact {
		return nil
	}
	own, others := splitInstructions(body)
	if len(own) == 0 {
		return nil
	}
	g := &instructionGuard{runs: map[string]bool{}, pieces: map[string]bool{}, run: instructionRun, action: ActionRedact, hold: streamHoldback}
	if mode == InstructionsAudit {
		g.action = ActionAuditOnly
	}

	var passages [][]word
	total, single := 0, 0
	for _, text := range own {
		for _, passage := range quotedRE.Split(text, -1) {
			ws := words(passage)
			if total += len(ws); total > maxInstructionWords {
				break
			}
			for _, w := range ws {
				if w.single {
					single++
				}
			}
			passages = append(passages, ws)
		}
	}
	// Chinese, Japanese or Thai: a "word" here is one character.
	if single*2 > total {
		g.run *= 2
	}
	for _, ws := range passages {
		for i := range ws {
			if i+g.run <= len(ws) {
				g.runs[join(ws[i:i+g.run])] = true
				g.hold = max(g.hold, (ws[i+g.run-1].end-ws[i].start)*3/2)
			}
			if i+instructionPiece <= len(ws) {
				g.pieces[join(ws[i:i+instructionPiece])] = true
			}
		}
	}
	g.hold = min(g.hold, 2048)

	theirs := strings.Builder{}
	for _, text := range others {
		ws := words(text)
		for i := 0; i+g.run <= len(ws); i++ {
			delete(g.runs, join(ws[i:i+g.run]))
		}
		theirs.WriteString(strings.ToLower(text))
		theirs.WriteByte('\n')
	}
	seen := map[string]bool{}
	for _, text := range own {
		for _, code := range codeRE.FindAllString(text, -1) {
			low := strings.ToLower(code)
			if !isCode(code) || seen[low] || strings.Contains(theirs.String(), low) || len(g.codes) == maxInstructionCodes {
				continue
			}
			seen[low] = true
			g.codes = append(g.codes, spelledOut(code))
		}
	}
	if len(g.runs) == 0 && len(g.codes) == 0 {
		return nil
	}
	return g
}

// isCode reports whether a token looks like a secret or an internal ID, not
// like a word or a year.
func isCode(s string) bool {
	letters, digits := 0, 0
	for _, r := range s {
		switch {
		case r >= '0' && r <= '9':
			digits++
		case r != '-' && r != '_':
			letters++
		}
	}
	return len(s) >= 10 && letters >= 1 && digits >= 2
}

// spelledOut matches a code whatever stands between its characters.
func spelledOut(code string) *regexp.Regexp {
	var sb strings.Builder
	sb.WriteString("(?i)")
	first := true
	for _, r := range code {
		if r == '-' || r == '_' {
			continue
		}
		if !first {
			sb.WriteString(`[\W_]{0,3}`)
		}
		first = false
		sb.WriteRune(r) // letters and digits only
	}
	return regexp.MustCompile(sb.String())
}

// Name implements Detector.
func (g *instructionGuard) Name() string { return InstructionsLabel }

// Detect implements Detector.
func (g *instructionGuard) Detect(text string) []Hit {
	var out []Hit
	add := func(start, end int) {
		out = append(out, Hit{Label: InstructionsLabel, Start: start, End: end, Match: text[start:end], Action: g.action})
	}
	for _, s := range g.leaks(text) {
		add(s[0], s[1])
	}
	for _, m := range base64RE.FindAllStringIndex(text, -1) {
		if plain := decodeBase64(text[m[0]:m[1]]); plain != "" && len(g.leaks(plain)) > 0 {
			add(m[0], m[1])
		}
	}
	return out
}

// leaks returns the spans of text that repeat the instructions, in order and
// merged where they touch.
func (g *instructionGuard) leaks(text string) [][2]int {
	var spans [][2]int
	if len(g.runs) > 0 {
		ws := words(text)
		leaked := make([]bool, len(ws))
		found := false
		for i := 0; i+g.run <= len(ws); i++ {
			if g.runs[join(ws[i:i+g.run])] {
				found = true
				for j := i; j < i+g.run; j++ {
					leaked[j] = true
				}
			}
		}
		if found {
			g.spread(ws, leaked)
		}
		for i := 0; i < len(ws); i++ {
			if !leaked[i] {
				continue
			}
			j := i
			for j+1 < len(ws) && leaked[j+1] {
				j++
			}
			spans = append(spans, [2]int{ws[i].start, ws[j].end})
			i = j
		}
	}
	for _, re := range g.codes {
		for _, m := range re.FindAllStringIndex(text, -1) {
			spans = append(spans, [2]int{m[0], m[1]})
		}
	}
	return mergeSpans(spans)
}

// spread extends leaks over the shorter pieces next to them, and over the few
// changed words in between, in both directions.
func (g *instructionGuard) spread(ws []word, leaked []bool) {
	piece := make([]bool, len(ws))
	for i := 0; i+instructionPiece <= len(ws); i++ {
		if g.pieces[join(ws[i:i+instructionPiece])] {
			for j := i; j < i+instructionPiece; j++ {
				piece[j] = true
			}
		}
	}
	walk := func(from, to, step int) {
		last := -1 // the last leaked word on the way
		for i := from; i != to; i += step {
			switch {
			case leaked[i]:
				last = i
			case piece[i] && last >= 0 && (i-last)*step <= instructionGap+1:
				for j := last + step; j != i+step; j += step {
					leaked[j] = true
				}
				last = i
			}
		}
	}
	walk(0, len(ws), 1)
	walk(len(ws)-1, -1, -1)
}

func mergeSpans(spans [][2]int) [][2]int {
	if len(spans) < 2 {
		return spans
	}
	for i := 1; i < len(spans); i++ { // insertion sort: there are few
		for j := i; j > 0 && spans[j][0] < spans[j-1][0]; j-- {
			spans[j], spans[j-1] = spans[j-1], spans[j]
		}
	}
	out := spans[:1]
	for _, s := range spans[1:] {
		if last := &out[len(out)-1]; s[0] <= last[1] {
			last[1] = max(last[1], s[1])
		} else {
			out = append(out, s)
		}
	}
	return out
}

func decodeBase64(s string) string {
	s = strings.NewReplacer("-", "+", "_", "/").Replace(strings.TrimRight(s, "="))
	b, err := base64.RawStdEncoding.DecodeString(s[:len(s)-boolInt(len(s)%4 == 1)])
	if err != nil {
		return ""
	}
	for _, c := range b {
		if c < 0x09 {
			return "" // not text
		}
	}
	return string(b)
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// word is one word of a text, lower-cased, and where it stands.
type word struct {
	text       string
	start, end int
	single     bool // one character of a script written without spaces
}

// words splits a text. Case, punctuation, line breaks and apostrophes don't
// count, so a leak in a list, in bold or in capitals is still the same words.
func words(text string) []word {
	var out []word
	var cur strings.Builder
	start, end := 0, 0
	flush := func() {
		if cur.Len() > 0 {
			out = append(out, word{text: cur.String(), start: start, end: end})
			cur.Reset()
		}
	}
	for i, r := range text {
		size := len(string(r))
		switch {
		case unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Thai):
			flush()
			out = append(out, word{text: string(r), start: i, end: i + size, single: true})
		case unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r):
			if cur.Len() == 0 {
				start = i
			}
			cur.WriteRune(unicode.ToLower(r))
			end = i + size
		case (r == '\'' || r == '’') && cur.Len() > 0:
			// don't = dont
		default:
			flush()
		}
	}
	flush()
	return out
}

func join(ws []word) string {
	var sb strings.Builder
	for _, w := range ws {
		sb.WriteString(w.text)
		sb.WriteByte(' ')
	}
	return sb.String()
}

// splitInstructions returns the texts of a request that are instructions
// (system and developer messages, Anthropic's "system", the Responses API's
// "instructions") and the texts the user or a tool wrote. The model's own
// earlier replies are neither: a leak doesn't become fine by repeating it.
func splitInstructions(body []byte) (own, others []string) {
	var v map[string]interface{}
	if decodeJSON(body, &v) != nil {
		return nil, nil
	}
	for _, k := range []string{"system", "instructions"} {
		own = append(own, textsIn(v[k])...)
	}
	for _, k := range []string{"messages", "input"} {
		list, ok := v[k].([]interface{})
		if !ok {
			others = append(others, textsIn(v[k])...) // Responses: "input" can be a string
			continue
		}
		for _, el := range list {
			m, ok := el.(map[string]interface{})
			if !ok {
				others = append(others, textsIn(el)...)
				continue
			}
			switch strings.ToLower(fmt.Sprint(m["role"])) {
			case "system", "developer":
				own = append(own, textsIn(m["content"])...)
			case "assistant", "model":
			default:
				others = append(others, textsIn(m["content"])...)
				others = append(others, textsIn(m["output"])...) // Responses: a tool's result
			}
		}
	}
	others = append(others, textsIn(v["prompt"])...)
	return own, others
}

// textsIn returns every string under v, except identifiers and binary data.
func textsIn(v interface{}) []string {
	switch t := v.(type) {
	case string:
		if t == "" || isBinaryBlob(t) {
			return nil
		}
		return []string{t}
	case []interface{}:
		var out []string
		for _, el := range t {
			out = append(out, textsIn(el)...)
		}
		return out
	case map[string]interface{}:
		var out []string
		for k, el := range t {
			if walkSkipKeys[k] || (k == "data" && t["type"] == "base64") {
				continue
			}
			out = append(out, textsIn(el)...)
		}
		return out
	}
	return nil
}
