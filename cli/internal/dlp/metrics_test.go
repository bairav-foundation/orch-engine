// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package dlp

import (
	"bytes"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestMetrics_CountDecisionsNotData(t *testing.T) {
	up := newRecordingUpstream()
	defer up.close()
	m := &Metrics{}
	p, err := NewProxy(Config{Upstream: up.srv.URL + "/v1", Metrics: m, Attachments: AttachmentsScan,
		OCR: fakeOCR{"card": "card 4111 1111 1111 1111"}})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(p)
	defer srv.Close()
	for _, body := range []string{
		`{"messages":[{"role":"user","content":"hello"}]}`,
		`{"messages":[{"role":"user","content":"mail me at priya.k@example.com"}]}`,
		imageChatWith([]byte("card")),
		imageChatWith([]byte("unreadable")),
	} {
		resp := postChat(t, srv.URL, body)
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
	var b bytes.Buffer
	if err := m.Write(&b); err != nil {
		t.Fatal(err)
	}
	out := b.String()
	for _, want := range []string{
		`bairav_dlp_requests_total{outcome="pass"} 1`,
		`bairav_dlp_requests_total{outcome="redact"} 1`,
		`bairav_dlp_requests_total{outcome="block"} 2`,
		`bairav_dlp_hits_total{side="request",label="EMAIL"} 1`,
		`bairav_dlp_hits_total{side="attachment",label="CREDIT_CARD"} 1`,
		`bairav_dlp_attachments_total{kind="image",outcome="scanned"} 1`,
		`bairav_dlp_attachments_total{kind="image",outcome="blocked"} 1`,
		`bairav_dlp_ocr_failures_total 1`,
		`bairav_dlp_ocr_duration_seconds_count 2`,
		`bairav_dlp_request_duration_seconds_count 4`,
		`# TYPE bairav_dlp_request_duration_seconds histogram`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	for _, leak := range []string{"priya", "4111", "example.com", "hello"} {
		if strings.Contains(out, leak) {
			t.Errorf("metrics contain %q", leak)
		}
	}
}
