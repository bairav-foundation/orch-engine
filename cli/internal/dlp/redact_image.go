// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package dlp

// attachments: redact. Instead of blocking a screenshot with a card number
// in it, black out the words the detectors matched and send the rest on.
//
// The OCR server returns every word with its box (Tesseract TSV). We join
// the words into text, remembering where each word sits in that text, run
// the detectors, and paint a black box (with a margin) over every word a
// hit touches. If anything can't be done exactly (an image format we can't
// re-encode, a hit we can't map to a box), the request is blocked instead:
// redaction must never pass an unredacted image.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// Word is one word OCR found, with its box in image pixels.
type Word struct {
	Text string `json:"text"`
	X    int    `json:"x"`
	Y    int    `json:"y"`
	W    int    `json:"w"`
	H    int    `json:"h"`
	Line int    `json:"line"` // words with the same Line are on one line
}

// WordOCR reads an image's words with their positions. HTTPOCR implements it.
type WordOCR interface {
	Words(ctx context.Context, mime string, image []byte) ([]Word, error)
}

// Words implements WordOCR.
func (o *HTTPOCR) Words(ctx context.Context, mime string, img []byte) ([]Word, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, o.URL+"/ocr?words=1", bytes.NewReader(img))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", mime)
	resp, err := o.Client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("ocr: %w", err)
	}
	defer resp.Body.Close()
	var r ocrReply
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&r); err != nil {
		return nil, fmt.Errorf("ocr: HTTP %d, unreadable reply", resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("ocr: HTTP %d: %s", resp.StatusCode, r.Error)
	}
	return r.Words, nil
}

// parseTSV reads Tesseract's TSV output (level 5 rows are words) and maps
// boxes back to the original image when it was scaled up for OCR.
func parseTSV(out []byte, scale int) []Word {
	if scale < 1 {
		scale = 1
	}
	var words []Word
	lineIDs := map[string]int{}
	for i, row := range strings.Split(string(out), "\n") {
		if i == 0 || row == "" {
			continue
		}
		f := strings.Split(row, "\t")
		if len(f) < 12 || f[0] != "5" {
			continue
		}
		text := strings.TrimSpace(f[11])
		if text == "" {
			continue
		}
		n := make([]int, 4)
		ok := true
		for j := 0; j < 4; j++ {
			v, err := strconv.Atoi(f[6+j])
			if err != nil {
				ok = false
				break
			}
			n[j] = v / scale
		}
		if !ok {
			continue
		}
		key := f[1] + "/" + f[2] + "/" + f[3] + "/" + f[4]
		id, seen := lineIDs[key]
		if !seen {
			id = len(lineIDs)
			lineIDs[key] = id
		}
		words = append(words, Word{Text: text, X: n[0], Y: n[1], W: n[2], H: n[3], Line: id})
	}
	return words
}

// wordsText joins words into text (spaces within a line, newlines between
// lines) and returns where each word starts and ends in it.
func wordsText(words []Word) string {
	t, _ := layoutWords(words)
	return t
}

func layoutWords(words []Word) (string, [][2]int) {
	var b strings.Builder
	spans := make([][2]int, len(words))
	for i, w := range words {
		if i > 0 {
			if w.Line != words[i-1].Line {
				b.WriteByte('\n')
			} else {
				b.WriteByte(' ')
			}
		}
		spans[i][0] = b.Len()
		b.WriteString(w.Text)
		spans[i][1] = b.Len()
	}
	return b.String(), spans
}

// boxesForHits returns the boxes of every word a hit overlaps. ok is false
// when a hit touches no word (it must have come from joining text across
// words in a way we can't map back): the caller then blocks.
func boxesForHits(words []Word, spans [][2]int, hits []Hit) (boxes []image.Rectangle, ok bool) {
	for _, h := range hits {
		found := false
		for i, sp := range spans {
			if sp[0] < h.End && h.Start < sp[1] {
				w := words[i]
				boxes = append(boxes, image.Rect(w.X, w.Y, w.X+w.W, w.Y+w.H))
				found = true
			}
		}
		if !found {
			return nil, false
		}
	}
	return boxes, true
}

var errCantReencode = errors.New("can't re-encode this image format after redacting")

// paintBoxes draws solid black boxes (with a margin) over an image and
// re-encodes it in the same format.
func paintBoxes(data []byte, boxes []image.Rectangle) ([]byte, error) {
	src, format, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	if format != "png" && format != "jpeg" {
		return nil, errCantReencode
	}
	dst := image.NewRGBA(src.Bounds())
	draw.Draw(dst, dst.Bounds(), src, src.Bounds().Min, draw.Src)
	black := &image.Uniform{C: color.Black}
	for _, r := range boxes {
		pad := max(2, r.Dy()/5)
		draw.Draw(dst, r.Inset(-pad).Add(src.Bounds().Min).Intersect(dst.Bounds()), black, image.Point{}, draw.Src)
	}
	var buf bytes.Buffer
	switch format {
	case "jpeg":
		err = jpeg.Encode(&buf, dst, &jpeg.Options{Quality: 90})
	default:
		err = png.Encode(&buf, dst)
	}
	if err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// redactedMIME is the type of the re-encoded image.
func redactedMIME(mt string) string {
	if strings.Contains(mt, "jpeg") || strings.Contains(mt, "jpg") {
		return "image/jpeg"
	}
	return "image/png"
}

// redactResult is what attachments: redact did with a request's attachments.
type redactResult struct {
	hits     []Hit
	unread   []string // kinds it couldn't read (the request is blocked)
	scanned  []string // kinds it read
	redacted []string // kinds it blacked parts out of
	fail     string   // set when a hit couldn't be redacted: block with this reason
}

// redactAttachments reads every attachment; in PNG and JPEG images it
// blacks out the words that redact-action hits touch and returns the body
// with those images replaced. Block-action hits are left to the caller
// (they make the whole request block); audit_only hits are only counted.
func (p *Proxy) redactAttachments(ctx context.Context, atts []attachment, body []byte) (redactResult, []byte) {
	var res redactResult
	var bad, ok, red []attachment
	repl := map[string]string{}
	words, _ := p.cfg.OCR.(WordOCR)
	for _, a := range atts {
		if why := unreadableReason(a, p.cfg.OCR != nil); why != "" {
			fmt.Fprintf(os.Stderr, "bairav dlp: %s not read, blocked: %s\n", a.Kind, why)
			bad = append(bad, a)
			continue
		}
		if a.Kind == KindPDF || words == nil {
			start := time.Now()
			text, err := p.cfg.OCR.Text(ctx, a.MIME, a.Data)
			p.cfg.Metrics.observeOCR(time.Since(start), err)
			if err != nil {
				fmt.Fprintf(os.Stderr, "bairav dlp: OCR failed, %s blocked: %v\n", a.Kind, err)
				bad = append(bad, a)
				continue
			}
			hs := Scan(text, p.detectors)
			res.hits = append(res.hits, hs...)
			ok = append(ok, a)
			if imageHitsBlock(hs, p.cfg.Action) && res.fail == "" {
				res.fail = fmt.Sprintf("a %s contains %s, and it can't be redacted inside a %s yet", a.Kind, strings.Join(Labels(hs), ", "), a.Kind)
			}
			continue
		}
		start := time.Now()
		ws, err := words.Words(ctx, a.MIME, a.Data)
		p.cfg.Metrics.observeOCR(time.Since(start), err)
		if err != nil {
			fmt.Fprintf(os.Stderr, "bairav dlp: OCR failed, image blocked: %v\n", err)
			bad = append(bad, a)
			continue
		}
		text, spans := layoutWords(ws)
		hs := Scan(text, p.detectors)
		res.hits = append(res.hits, hs...)
		ok = append(ok, a)
		var toRedact []Hit
		for _, h := range hs {
			if effectiveAction(h, p.cfg.Action) == ActionRedact {
				toRedact = append(toRedact, h)
			}
		}
		if len(toRedact) == 0 {
			continue
		}
		boxes, placed := boxesForHits(ws, spans, toRedact)
		if !placed {
			res.fail = "an image contains " + strings.Join(Labels(toRedact), ", ") + " that couldn't be located to black out"
			continue
		}
		clean, err := paintBoxes(a.Data, boxes)
		if err != nil {
			res.fail = "an image contains " + strings.Join(Labels(toRedact), ", ") + " and its format can't be redacted (send PNG or JPEG)"
			continue
		}
		enc := base64.StdEncoding.EncodeToString(clean)
		if strings.HasPrefix(a.Raw, "data:") {
			repl[a.Raw] = "data:" + redactedMIME(a.MIME) + ";base64," + enc
		} else {
			repl[a.Raw] = enc
		}
		red = append(red, a)
	}
	if len(bad) > 0 {
		res.unread = kindsOf(bad)
	}
	if len(ok) > 0 {
		res.scanned = kindsOf(ok)
	}
	if len(red) > 0 {
		res.redacted = kindsOf(red)
		out, err := replaceStrings(body, repl)
		if err != nil {
			res.fail = "a redacted image couldn't be put back into the request"
			return res, body
		}
		body = out
	}
	return res, body
}

// replaceStrings swaps exact JSON string values in a body.
func replaceStrings(body []byte, repl map[string]string) ([]byte, error) {
	var v interface{}
	if err := decodeJSON(body, &v); err != nil {
		return nil, err
	}
	var walk func(interface{}) interface{}
	walk = func(v interface{}) interface{} {
		switch t := v.(type) {
		case string:
			if r, ok := repl[t]; ok {
				return r
			}
		case []interface{}:
			for i := range t {
				t[i] = walk(t[i])
			}
		case map[string]interface{}:
			for k := range t {
				t[k] = walk(t[k])
			}
		}
		return v
	}
	return json.Marshal(walk(v))
}
