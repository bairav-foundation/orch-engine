// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package dlp

// Prometheus metrics for the DLP proxy, in the plain text exposition
// format (no client library: a handful of counters and two histograms).
//
// Everything is counted from the audit entry, so metrics and the audit log
// always agree. Label values are detector labels (EMAIL, CREDIT_CARD, ...),
// actions and attachment kinds: never matched text, prompts or paths with
// data in them.

import (
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// latencyBuckets are seconds, for request and OCR durations.
var latencyBuckets = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60}

type histogram struct {
	counts []uint64 // per bucket, cumulative at write time
	sum    float64
	n      uint64
}

func (h *histogram) observe(v float64) {
	if h.counts == nil {
		h.counts = make([]uint64, len(latencyBuckets))
	}
	for i, b := range latencyBuckets {
		if v <= b {
			h.counts[i]++
		}
	}
	h.sum += v
	h.n++
}

// Metrics holds the proxy's counters. The zero value is ready to use.
type Metrics struct {
	mu          sync.Mutex
	requests    map[string]uint64    // by outcome: pass, redact, block, audit_only
	hits        map[[2]string]uint64 // by side (request/response/attachment) and label
	attachments map[[2]string]uint64 // by kind and outcome: scanned, uninspected, blocked
	suspicious  uint64               // tool results the injection model flagged
	toolBlocks  map[string]uint64    // MCP tool calls refused, by reason: autonomy, tool_pin, approval, rule, caller, cut_off
	approvals   map[string]uint64    // autonomy L1 approvals, by status: requested, approved, denied, expired, cancelled
	budget      *budgetState         // set by NewProxy when a budget is configured
	ocrFailures uint64
	auditFails  uint64
	latency     histogram
	ocr         histogram
}

// record counts one audit entry.
func (m *Metrics) record(e AuditEntry) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.requests == nil {
		m.requests = map[string]uint64{}
		m.hits = map[[2]string]uint64{}
		m.attachments = map[[2]string]uint64{}
		m.toolBlocks = map[string]uint64{}
		m.approvals = map[string]uint64{}
	}
	switch e.Event {
	case "":
	case "mcp_autonomy_blocked":
		m.toolBlocks["autonomy"]++
		return
	case "mcp_tools_blocked":
		m.toolBlocks["tool_pin"]++
		return
	case "mcp_rule_blocked":
		m.toolBlocks["rule"]++
		return
	case "mcp_agent_stopped":
		m.toolBlocks["cut_off"]++
		return
	case "mcp_suspicious_text":
		m.suspicious++
		return
	case "mcp_caller_refused":
		m.toolBlocks["caller"]++
		return
	case "model_caller_refused":
		m.requests["unauthorized"]++
		return
	case "budget_exceeded":
		return // counted by the budget itself
	case "mcp_approval":
		if e.Approval != nil {
			st := e.Approval.Status
			if st == "pending" {
				st = "requested"
			}
			m.approvals[st]++
			switch st {
			case ApprovalDenied, ApprovalExpired, ApprovalCancelled, ApprovalRepeat, ApprovalOverflow:
				m.toolBlocks["approval"]++
			}
		}
		return
	default: // tool-list records aren't requests
		return
	}
	outcome := string(e.Action)
	if e.HitCount == 0 && e.ResponseHits == 0 && len(e.ImageLabels) == 0 && e.Action != ActionBlock {
		outcome = "pass"
	}
	m.requests[outcome]++

	image := map[string]bool{}
	for _, l := range e.ImageLabels {
		image[l] = true
		m.hits[[2]string{"attachment", l}]++
	}
	response := map[string]bool{}
	for _, l := range e.ResponseLabels {
		response[l] = true
		m.hits[[2]string{"response", l}]++
	}
	for _, l := range e.Labels {
		if !image[l] && !response[l] {
			m.hits[[2]string{"request", l}]++
		}
	}
	blocked := e.Action == ActionBlock
	for _, k := range e.Scanned {
		m.attachments[[2]string{k, "scanned"}]++
	}
	for _, k := range e.Uninspected {
		if blocked {
			m.attachments[[2]string{k, "blocked"}]++
		} else {
			m.attachments[[2]string{k, "uninspected"}]++
		}
	}
	m.latency.observe(float64(e.LatencyMS) / 1000)
}

func (m *Metrics) observeOCR(d time.Duration, err error) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ocr.observe(d.Seconds())
	if err != nil {
		m.ocrFailures++
	}
}

func (m *Metrics) auditFailed() {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.auditFails++
	m.mu.Unlock()
}

// ServeHTTP writes the metrics in the Prometheus text format.
func (m *Metrics) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	_ = m.Write(w)
}

// Write writes the metrics in the Prometheus text format.
func (m *Metrics) Write(w io.Writer) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	var b strings.Builder

	b.WriteString("# HELP bairav_dlp_requests_total Requests the DLP proxy decided on, by outcome (pass = nothing found).\n")
	b.WriteString("# TYPE bairav_dlp_requests_total counter\n")
	for _, k := range sortedKeys(m.requests) {
		fmt.Fprintf(&b, "bairav_dlp_requests_total{outcome=%q} %d\n", k, m.requests[k])
	}

	b.WriteString("# HELP bairav_dlp_hits_total Requests with a detector hit, by where it was found and detector label.\n")
	b.WriteString("# TYPE bairav_dlp_hits_total counter\n")
	for _, k := range sortedPairs(m.hits) {
		fmt.Fprintf(&b, "bairav_dlp_hits_total{side=%q,label=%q} %d\n", k[0], k[1], m.hits[k])
	}

	b.WriteString("# HELP bairav_dlp_attachments_total Attachments seen, by kind and outcome (scanned, uninspected, blocked).\n")
	b.WriteString("# TYPE bairav_dlp_attachments_total counter\n")
	for _, k := range sortedPairs(m.attachments) {
		fmt.Fprintf(&b, "bairav_dlp_attachments_total{kind=%q,outcome=%q} %d\n", k[0], k[1], m.attachments[k])
	}

	b.WriteString("# HELP bairav_dlp_suspicious_texts_total Tool results that look like orders to the agent (injection model).\n")
	b.WriteString("# TYPE bairav_dlp_suspicious_texts_total counter\n")
	fmt.Fprintf(&b, "bairav_dlp_suspicious_texts_total %d\n", m.suspicious)
	b.WriteString("# HELP bairav_dlp_tool_calls_blocked_total MCP tool calls refused, by reason (autonomy: not allowed at the agent's level; tool_pin: tool changed or not approved; approval: a person said no or nobody answered; caller: no Skill access token; rule: not allowed by the agent's tool rules; cut_off: refused too often, tools cut off).\n")
	b.WriteString("# TYPE bairav_dlp_tool_calls_blocked_total counter\n")
	for _, k := range sortedKeys(m.toolBlocks) {
		fmt.Fprintf(&b, "bairav_dlp_tool_calls_blocked_total{reason=%q} %d\n", k, m.toolBlocks[k])
	}

	b.WriteString("# HELP bairav_dlp_approvals_total Autonomy L1 approvals for tool calls, by status (requested, approved, denied, expired, cancelled, repeat, overflow; at L2 recorded, reviewed).\n")
	b.WriteString("# TYPE bairav_dlp_approvals_total counter\n")
	for _, k := range sortedKeys(m.approvals) {
		fmt.Fprintf(&b, "bairav_dlp_approvals_total{status=%q} %d\n", k, m.approvals[k])
	}

	if m.budget != nil {
		used, rej := m.budget.snapshot()
		b.WriteString("# HELP bairav_dlp_budget_tokens_today Tokens used today (UTC) against this agent's budget, as the model reports them.\n")
		b.WriteString("# TYPE bairav_dlp_budget_tokens_today gauge\n")
		fmt.Fprintf(&b, "bairav_dlp_budget_tokens_today %d\n", used)
		if m.budget.b.TokensPerDay > 0 {
			b.WriteString("# HELP bairav_dlp_budget_tokens_per_day The daily token budget.\n")
			b.WriteString("# TYPE bairav_dlp_budget_tokens_per_day gauge\n")
			fmt.Fprintf(&b, "bairav_dlp_budget_tokens_per_day %d\n", m.budget.b.TokensPerDay)
		}
		b.WriteString("# HELP bairav_dlp_budget_rejections_total Requests refused for being over budget, by limit.\n")
		b.WriteString("# TYPE bairav_dlp_budget_rejections_total counter\n")
		for _, k := range sortedKeys(rej) {
			fmt.Fprintf(&b, "bairav_dlp_budget_rejections_total{limit=%q} %d\n", k, rej[k])
		}
	}

	b.WriteString("# HELP bairav_dlp_ocr_failures_total Images or PDFs the OCR server couldn't read (each one was blocked).\n")
	b.WriteString("# TYPE bairav_dlp_ocr_failures_total counter\n")
	fmt.Fprintf(&b, "bairav_dlp_ocr_failures_total %d\n", m.ocrFailures)

	b.WriteString("# HELP bairav_dlp_audit_write_failures_total Audit records that could not be written.\n")
	b.WriteString("# TYPE bairav_dlp_audit_write_failures_total counter\n")
	fmt.Fprintf(&b, "bairav_dlp_audit_write_failures_total %d\n", m.auditFails)

	writeHistogram(&b, "bairav_dlp_request_duration_seconds", "Time the DLP proxy spent on a request, including the upstream call.", &m.latency)
	writeHistogram(&b, "bairav_dlp_ocr_duration_seconds", "Time to read one image or PDF (attachments: scan).", &m.ocr)

	_, err := io.WriteString(w, b.String())
	return err
}

func writeHistogram(b *strings.Builder, name, help string, h *histogram) {
	fmt.Fprintf(b, "# HELP %s %s\n# TYPE %s histogram\n", name, help, name)
	for i, le := range latencyBuckets {
		var c uint64
		if h.counts != nil {
			c = h.counts[i]
		}
		fmt.Fprintf(b, "%s_bucket{le=\"%g\"} %d\n", name, le, c)
	}
	fmt.Fprintf(b, "%s_bucket{le=\"+Inf\"} %d\n%s_sum %g\n%s_count %d\n", name, h.n, name, h.sum, name, h.n)
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sortedPairs(m map[[2]string]uint64) [][2]string {
	out := make([][2]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i][0] != out[j][0] {
			return out[i][0] < out[j][0]
		}
		return out[i][1] < out[j][1]
	})
	return out
}
