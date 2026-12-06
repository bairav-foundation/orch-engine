// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package dlp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image/gif"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseTSVAndLayout(t *testing.T) {
	tsv := "level\tpage_num\tblock_num\tpar_num\tline_num\tword_num\tleft\ttop\twidth\theight\tconf\ttext\n" +
		"5\t1\t1\t1\t1\t1\t10\t10\t40\t20\t96\tCard\n" +
		"5\t1\t1\t1\t1\t2\t60\t10\t40\t20\t96\tnumber\n" +
		"4\t1\t1\t2\t1\t0\t10\t40\t200\t20\t-1\t\n" +
		"5\t1\t1\t2\t1\t1\t10\t40\t80\t20\t95\t4111\n" +
		"5\t1\t1\t2\t1\t2\t100\t40\t80\t20\t95\t1111\n"
	ws := parseTSV([]byte(tsv), 2)
	if len(ws) != 4 || ws[0].X != 5 || ws[0].W != 20 || ws[2].Line == ws[1].Line {
		t.Fatalf("words: %+v", ws)
	}
	text, spans := layoutWords(ws)
	if text != "Card number\n4111 1111" || spans[2] != [2]int{12, 16} {
		t.Fatalf("text %q spans %v", text, spans)
	}
	boxes, ok := boxesForHits(ws, spans, []Hit{{Label: "X", Start: 14, End: 19}})
	if !ok || len(boxes) != 2 {
		t.Fatalf("a hit across two words must cover both: %v %v", boxes, ok)
	}
}

func haveTesseract(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("tesseract"); err != nil {
		t.Skip("tesseract not installed")
	}
}

// TestRedactTestSet redacts every image in the OCR test set that has
// sensitive data, then reads the redacted image again: nothing the
// detectors find may be left, and the rest of the text should survive.
func TestRedactTestSet(t *testing.T) {
	haveTesseract(t)
	raw, err := os.ReadFile(filepath.Join("testdata", "ocr", "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		File   string   `json:"file"`
		Labels []string `json:"labels"`
	}
	_ = json.Unmarshal(raw, &cases)
	dets, err := detectorsWithPack("global-safe")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewOCRServer("eng"))
	defer srv.Close()
	ocr := NewHTTPOCR(srv.URL)
	clean, total, kept := 0, 0, 0
	for _, c := range cases {
		if len(c.Labels) == 0 || !strings.HasSuffix(c.File, ".png") && !strings.HasSuffix(c.File, ".jpg") {
			continue
		}
		img, _ := os.ReadFile(filepath.Join("testdata", "ocr", c.File))
		mime := "image/png"
		if strings.HasSuffix(c.File, ".jpg") {
			mime = "image/jpeg"
		}
		ws, err := ocr.Words(context.Background(), mime, img)
		if err != nil {
			t.Fatalf("%s: %v", c.File, err)
		}
		text, spans := layoutWords(ws)
		hits := Scan(text, dets)
		if len(hits) == 0 {
			continue // OCR missed it in the first place: the scan test reports those
		}
		total++
		boxes, ok := boxesForHits(ws, spans, hits)
		if !ok {
			t.Errorf("%s: couldn't place hits", c.File)
			continue
		}
		out, err := paintBoxes(img, boxes)
		if err != nil {
			t.Errorf("%s: %v", c.File, err)
			continue
		}
		after, err := ocr.Text(context.Background(), mime, out)
		if err != nil {
			t.Errorf("%s: re-read: %v", c.File, err)
			continue
		}
		if left := Labels(Scan(after, dets)); len(left) > 0 {
			t.Errorf("%s: still readable after redaction: %v", c.File, left)
			continue
		}
		clean++
		if len(strings.Fields(after)) >= 3 {
			kept++
		}
	}
	t.Logf("redacted %d/%d images clean; %d kept the rest of their text", clean, total, kept)
	if total == 0 {
		t.Fatal("no images to redact")
	}
}

// End to end: a card screenshot through the proxy in redact mode reaches
// the upstream with the card blacked out; a WebP is blocked.
func TestRedactThroughProxy(t *testing.T) {
	haveTesseract(t)
	ocrSrv := httptest.NewServer(NewOCRServer("eng"))
	defer ocrSrv.Close()
	up := newRecordingUpstream()
	defer up.close()
	audit := newCollectingAudit()
	p, err := NewProxy(Config{Upstream: up.srv.URL + "/v1", Audit: audit, Attachments: AttachmentsRedact, OCR: NewHTTPOCR(ocrSrv.URL)})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(p)
	defer srv.Close()

	img, _ := os.ReadFile(filepath.Join("testdata", "ocr", "card-checkout--plain.png"))
	resp := postChat(t, srv.URL, imageChatWith(img))
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get(RedactedHeader) != "image" {
		t.Fatalf("status %d %s headers %v", resp.StatusCode, b, resp.Header)
	}
	e := audit.next(t)
	if e.Action != ActionRedact || len(e.Redacted) != 1 || e.ImageLabels[0] != "CREDIT_CARD" {
		t.Fatalf("audit: %+v", e)
	}
	up.mu.Lock()
	sent := up.gotBody
	up.mu.Unlock()
	var req struct {
		Messages []struct {
			Content []struct {
				ImageURL struct {
					URL string `json:"url"`
				} `json:"image_url"`
			} `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(sent, &req); err != nil {
		t.Fatal(err)
	}
	uri := req.Messages[0].Content[1].ImageURL.URL
	if !strings.HasPrefix(uri, "data:image/png;base64,") || strings.Contains(string(sent), base64.StdEncoding.EncodeToString(img)) {
		t.Fatal("upstream got the original image")
	}
	redacted, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(uri, "data:image/png;base64,"))
	after, err := NewHTTPOCR(ocrSrv.URL).Text(context.Background(), "image/png", redacted)
	if err != nil || len(Scan(after, DefaultDetectors())) > 0 || !strings.Contains(after, "Payment") {
		t.Fatalf("redacted image reads %q (err %v)", after, err)
	}

	// A format we can't re-encode (GIF) is blocked, not passed unredacted.
	src, _ := png.Decode(bytes.NewReader(img))
	var g bytes.Buffer
	if err := gif.Encode(&g, src, nil); err != nil {
		t.Fatal(err)
	}
	gifBody := `{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/gif;base64,` + base64.StdEncoding.EncodeToString(g.Bytes()) + `"}}]}]}`
	resp = postChat(t, srv.URL, gifBody)
	b, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(string(b), "PNG or JPEG") {
		t.Fatalf("gif: %d %s", resp.StatusCode, b)
	}
	audit.next(t)
}
