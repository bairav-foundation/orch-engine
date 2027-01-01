// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package dlp

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"
	"sync/atomic"
	"time"
)

// Action is what the proxy does when a hit is found.
type Action string

const (
	// ActionRedact replaces each detected span with [REDACTED:LABEL] before
	// forwarding to the upstream. This is the default — preserves UX while
	// keeping the secret out of the model's input.
	ActionRedact Action = "redact"

	// ActionBlock rejects the request with HTTP 403 and a JSON error body.
	// No prompt is forwarded; nothing reaches the model. Use for hard PII
	// like SSN or PAN in regulated environments.
	ActionBlock Action = "block"

	// ActionAuditOnly logs the hit but forwards the unmodified request.
	// Useful for measuring exposure before turning enforcement on.
	ActionAuditOnly Action = "audit_only"
)

// Direction is which side of the Model call the proxy inspects.
//
// Response-side inspection means a Model that returns PII in its
// completion gets scrubbed before the caller sees it. Both sides use
// the same detector set — the direction only picks which body(s) the
// proxy actually walks.
type Direction string

// Direction values.
const (
	DirectionRequest  Direction = "request"
	DirectionResponse Direction = "response"
	DirectionBoth     Direction = "both"
)

// inspectsRequest reports whether the proxy should scan the request body.
func (d Direction) inspectsRequest() bool {
	return d == "" || d == DirectionRequest || d == DirectionBoth
}

// inspectsResponse reports whether the proxy should scan the response body.
func (d Direction) inspectsResponse() bool {
	return d == DirectionResponse || d == DirectionBoth
}

// Config configures one proxy instance.
type Config struct {
	// Upstream is the base URL of the model endpoint we proxy to,
	// e.g. "http://127.0.0.1:8080/v1". Required.
	Upstream string

	// Detectors is the rule set; nil means DefaultDetectors().
	Detectors []Detector

	// Action is the global enforcement action on any hit. Default redact.
	Action Action

	// Audit, if non-nil, receives one entry per request. The CLI wires this
	// to a JSONL file writer; tests can inject a buffer.
	Audit AuditWriter

	// Direction is which side of the traffic to inspect. Empty = request
	// (the default). "response" or "both" activates response-side
	// scanning of OpenAI responses: JSON bodies are buffered and
	// rewritten; SSE streams on /chat/completions and
	// /completions are redacted incrementally with a hold-back window so
	// spans split across chunks are still caught.
	Direction Direction

	// Provider turns on gateway mode: "openai",
	// "anthropic" or "openai-compatible". Empty = plain DLP proxy in front
	// of a model the caller could otherwise reach (non-gateway behaviour).
	Provider string

	// APIKey is the provider key the gateway injects. Callers' own
	// credentials are always stripped in gateway mode. Never logged.
	APIKey string

	// Model pins the request "model" field (gateway mode). Empty = pass
	// the caller's choice through.
	Model string

	// MaxBodyBytes caps a request body (0 = DefaultMaxBodyBytes). Bigger
	// requests get 413 instead of being buffered into memory.
	MaxBodyBytes int64

	// ClientTokens, when non-empty, are the only credentials accepted from
	// callers ("Authorization: Bearer <token>" or "X-Api-Key: <token>").
	// Requests without one get 401 before anything is read or forwarded.
	// In gateway mode this is what stops any pod that can reach the
	// Service from spending the organisation's provider key.
	ClientTokens []string

	// AuditRequired makes a failed audit write fatal: the proxy reports
	// unhealthy on /healthz and refuses new requests with 503 until it is
	// restarted. For deployments where an unaudited request must not happen.
	AuditRequired bool

	// AuditMatches controls how matched text appears in the audit log:
	// "masked" (default: first/last 2 chars + length), "raw", or "none".
	// Raw puts the very PII the proxy protects into every log pipeline
	// that ingests the audit stream, so it is opt-in.
	AuditMatches string

	// Attachments is what to do with a request that carries an image, PDF,
	// audio clip or file: audit (default: forward, record it, set
	// X-Bairav-DLP-Uninspected), block (HTTP 403) or scan (read images with
	// OCR, block on a hit or on anything unreadable).
	Attachments AttachmentMode

	// OCR reads images for attachments: scan. Required in scan mode.
	OCR OCR

	// Instructions is what to do with a reply that repeats the system prompt
	// (instructions.go): off (default), audit or redact. It works whatever
	// Direction says.
	Instructions InstructionMode

	// Metrics, when set, counts every decision (served on /metrics by the
	// CLI's metrics listener).
	Metrics *Metrics

	// Budget, when set, limits requests per minute and tokens per day
	// (autonomy L3: unattended, within a budget). Over it: HTTP 429.
	Budget *Budget

	// RequireToken is set on a Model's own proxy: inference requests need
	// this access token, in ModelTokenHeader or as a bearer token.
	RequireToken string
	// SendToken is set on an agent's DLP sidecar: the access token it
	// presents to the model, along with AgentID ("namespace/name").
	SendToken string
	AgentID   string

	// Callers is set on the proxy of a Model or Skill with spec.agentsOnly:
	// only the agents it accepts get through (or a caller with the access
	// token, when there is one too). See identity.go.
	Callers *Callers
	// Identity is set on an agent's guards: the token they show there.
	Identity IdentityFile
}

// ModelTokenHeader carries a Model's access token from an agent's DLP sidecar
// to the Model's proxy. The sidecar has it; the agent doesn't, so it can't go
// around the sidecar and its budget.
const ModelTokenHeader = "X-Bairav-Model-Token" //nolint:gosec // a header name

// DefaultMaxBodyBytes bounds request bodies. 16 MiB leaves room for base64
// images in vision prompts; peak memory per request is a few times this
// (raw body, decoded JSON, re-encoded copy), which is why the operator
// gives DLP containers a 512Mi limit.
const DefaultMaxBodyBytes = 16 << 20

// maxResponseBytes bounds a buffered (non-streaming) upstream reply that
// response-side inspection has to hold in memory.
const maxResponseBytes = 64 << 20

// decodeJSON is json.Unmarshal with UseNumber, so numbers we pass through
// untouched (seeds, token ids, logit_bias keys' values) keep full
// precision when the body is re-marshalled after redaction.
func decodeJSON(body []byte, v interface{}) error {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	return dec.Decode(v)
}

// AuditWriter is anything that can record an audit entry. A
// NewFileAuditWriter helper writes JSONL; tests pass a buffer-backed
// implementation.
type AuditWriter interface {
	Write(entry AuditEntry) error
}

// AuditApproval records a human decision on a held tool call.
type AuditApproval struct {
	ID     string   `json:"id"`
	Status string   `json:"status"`
	Tools  []string `json:"tools,omitempty"`
	By     string   `json:"by,omitempty"`
	Reason string   `json:"reason,omitempty"`
}

// AuditEntry is one proxy decision, serialised as one line of JSONL.
type AuditEntry struct {
	Timestamp time.Time `json:"timestamp"`
	Method    string    `json:"method"`
	Path      string    `json:"path"`

	// Direction is which side(s) inspection ran on for this request:
	// "request", "response", or "both". Blank for older audit
	// entries — those always meant request-side.
	Direction Direction `json:"direction,omitempty"`

	// ResponseHits is the number of hits the response scanner found
	// (only populated when Direction includes response). Kept as a
	// separate counter from HitCount so SOC dashboards can tell "PII
	// leaving via the caller's prompt" from "PII coming back in the
	// completion" without re-scanning.
	ResponseHits int `json:"response_hits,omitempty"`

	// ResponseLabels lists the labels that fired on the response side.
	ResponseLabels []string `json:"response_labels,omitempty"`

	// Action is the OVERALL action the proxy took on this request. When
	// every hit inherits the global action, this equals --action. When
	// custom policy rules mix actions (e.g. one rule blocks, another
	// redacts), this is the strongest observed action (block > redact >
	// audit_only) — the actual outcome, not the configured default.
	Action Action `json:"action"`

	Labels   []string `json:"labels,omitempty"` // unique detector labels triggered
	HitCount int      `json:"hit_count"`        // total hits across all detectors

	// LabelActions gives the per-label effective action for every label
	// that fired on this request — useful when a mixed policy takes
	// different actions on different labels and the SOC team needs to
	// know which rule tripped which behaviour. Absent when empty.
	LabelActions map[string]Action `json:"label_actions,omitempty"`

	UpstreamCode int   `json:"upstream_code,omitempty"`
	LatencyMS    int64 `json:"latency_ms"`

	// Matches is the verbatim list of matched substrings. Useful for SOC
	// review of false positives. Customer deployments can mask this in the
	// audit pipeline if it's too sensitive to retain.
	Matches []string `json:"matches,omitempty"`

	// Event names a non-DLP record: "mcp_tools" (a tools/list the MCP
	// proxy saw, with Tools) or "mcp_tools_blocked" (tools held back by
	// tool pinning, with ToolProblems).
	Event        string      `json:"event,omitempty"`
	Tools        []ToolPrint `json:"tools,omitempty"`
	ToolProblems []string    `json:"tool_problems,omitempty"`
	// Calls names the tools a message calls.
	Calls []string `json:"calls,omitempty"`
	// InjectionScore is the injection model's score of a suspicious text. The
	// text itself isn't logged.
	InjectionScore float64 `json:"injection_score,omitempty"`
	// Agent is the calling agent ("namespace/name"), on a Skill or Model
	// that requires an access token (the caller's sidecar vouches for it) or
	// an identity (spec.agentsOnly: it's proven).
	Agent string `json:"agent,omitempty"`
	// Reason says why a caller was refused.
	Reason string `json:"reason,omitempty"`
	// Approval is set on autonomy L1 and L2 records: the held or recorded
	// call's id, its outcome and who decided.
	Approval *AuditApproval `json:"approval,omitempty"`

	// Uninspected lists the kinds of attachment in the request that the
	// detectors could not read (image, pdf, audio, file). Present whether
	// the request was forwarded (attachments: audit) or refused (block).
	Uninspected []string `json:"uninspected,omitempty"`

	// Scanned lists the kinds of attachment read with OCR (attachments:
	// scan), and ImageLabels the labels found in them. The text read from
	// the image is never recorded.
	Scanned     []string `json:"scanned,omitempty"`
	ImageLabels []string `json:"image_labels,omitempty"`
	// Redacted lists the kinds of attachment that had words blacked out
	// (attachments: redact).
	Redacted []string `json:"redacted,omitempty"`
}

// Proxy is the HTTP handler that intercepts OpenAI-compatible model
// requests, applies DLP policy, and forwards to the configured upstream.
type Proxy struct {
	cfg       Config
	upstream  *url.URL
	detectors []Detector
	direction Direction
	client    *http.Client
	// auditFailures counts audit records that could not be written.
	auditFailures atomic.Int64
	budget        *budgetState // nil = no budget
}

// NewProxy constructs a Proxy from cfg. Returns an error if Upstream is
// missing or unparseable.
func NewProxy(cfg Config) (*Proxy, error) {
	if cfg.Upstream == "" {
		return nil, fmt.Errorf("dlp: Upstream is required")
	}
	u, err := url.Parse(cfg.Upstream)
	if err != nil {
		return nil, fmt.Errorf("dlp: parse upstream: %w", err)
	}
	if u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("dlp: upstream must be an absolute URL (got %q)", cfg.Upstream)
	}
	detectors := cfg.Detectors
	if detectors == nil {
		detectors = DefaultDetectors()
	}
	action := cfg.Action
	if action == "" {
		action = ActionRedact
	}
	cfg.Action = action
	direction := cfg.Direction
	if direction == "" {
		direction = DirectionRequest
	}
	cfg.Direction = direction
	mode, ok := ParseAttachmentMode(string(cfg.Attachments))
	if !ok {
		return nil, fmt.Errorf("dlp: attachments must be audit or block (got %q)", cfg.Attachments)
	}
	cfg.Attachments = mode
	if cfg.Instructions, ok = ParseInstructionMode(string(cfg.Instructions)); !ok {
		return nil, fmt.Errorf("dlp: instructions must be off, audit or redact")
	}
	if mode.reads() && cfg.OCR == nil {
		return nil, fmt.Errorf("dlp: attachments: scan needs an OCR server (--ocr-url or BAIRAV_DLP_OCR_URL)")
	}
	var budget *budgetState
	if b := cfg.Budget; b != nil && (b.RequestsPerMinute > 0 || b.TokensPerDay > 0) {
		budget = newBudgetState(*b)
		if cfg.Metrics != nil {
			cfg.Metrics.mu.Lock()
			cfg.Metrics.budget = budget
			cfg.Metrics.mu.Unlock()
		}
	}
	return &Proxy{
		budget:    budget,
		cfg:       cfg,
		upstream:  u,
		detectors: detectors,
		direction: direction,
		client: &http.Client{
			// No timeout — chat completions can stream for minutes. The
			// caller's context cancels via the request, which is what we
			// want for upstream too.
			Timeout: 0,
			// Never follow redirects: Go would re-send the (inspected)
			// body to wherever the upstream points, and a redirect is the
			// classic way to land a request on a route we didn't check.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

// ServeHTTP implements http.Handler.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	started := time.Now()
	// One spelling per route: "/v1/Chat/Completions/" must be inspected
	// exactly like "/v1/chat/completions", and is forwarded as such.
	r.URL.Path, r.URL.RawPath = canonicalPath(r.URL.Path), ""
	if r.URL.Path == "/healthz" || (p.gatewayMode() && r.URL.Path == "/health") {
		p.serveHealth(w)
		return
	}
	if !p.authorized(r) {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized",
			"bairav: missing or invalid token (Authorization: Bearer <token>)")
		return
	}
	agent, why := p.caller(r, p.cfg.RequireToken, p.hasModelToken)
	if why != "" {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized",
			"bairav: this model only answers its agents, through their DLP sidecar (the BAIRAV_MODEL_*_ENDPOINT the operator gave the agent), or a caller with its access token")
		p.writeAudit(AuditEntry{Timestamp: started.UTC(), Method: r.Method, Path: r.URL.Path, Direction: p.direction,
			Action: ActionBlock, Event: "model_caller_refused", Agent: agent, Reason: why})
		return
	}
	if p.cfg.AuditRequired && p.auditFailures.Load() > 0 {
		writeJSONError(w, http.StatusServiceUnavailable, "audit_unavailable",
			"bairav: audit log is failing and audit is required; refusing requests")
		return
	}
	if p.handleLocal(w, r) {
		return
	}
	// Fail closed on anything carrying a body that we don't know how to
	// inspect (llama-server's native /completion, /infill, /tokenize, ...):
	// otherwise a caller simply picks an uninspected endpoint.
	switch r.Method {
	case http.MethodOptions: // CORS preflight, no data either way
	case http.MethodGet, http.MethodHead:
		// Reads aren't inspected, so only the ones known to carry no
		// prompts or replies pass. Model servers have others: llama-server's
		// /slots shows what other callers sent, and /v1/stream and
		// /v1/responses/{id} hand out a finished reply again, unredacted.
		if !isHarmlessRead(r.URL.Path) {
			writeJSONError(w, http.StatusNotFound, "path_not_inspected",
				fmt.Sprintf("bairav DLP: %s %s could return prompts or replies that DLP hasn't seen, so it isn't forwarded", r.Method, r.URL.Path))
			p.writeAudit(AuditEntry{Timestamp: started.UTC(), Method: r.Method, Path: r.URL.Path, Direction: p.direction,
				Action: ActionBlock, Event: "read_refused", Agent: agent})
			return
		}
	default:
		if !isInferencePath(r.URL.Path) {
			writeJSONError(w, http.StatusNotFound, "path_not_inspected",
				fmt.Sprintf("bairav DLP: %s %s is not an inspected inference path", r.Method, r.URL.Path))
			return
		}
		// Over budget: refused before it costs anything.
		if p.budget != nil {
			if ok, limit, retry := p.budget.allow(); !ok {
				p.budget.refuse(w, limit, retry)
				p.writeAudit(AuditEntry{Timestamp: started.UTC(), Method: r.Method, Path: r.URL.Path, Direction: p.direction,
					Action: ActionBlock, Event: "budget_exceeded", ToolProblems: []string{limit}})
				return
			}
		}
	}

	// Read the body once so we can inspect AND forward it, bounded so a
	// huge or endless body can't exhaust memory.
	limit := p.cfg.MaxBodyBytes
	if limit <= 0 {
		limit = DefaultMaxBodyBytes
	}
	bodyBytes, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "dlp_body_too_large",
				fmt.Sprintf("request body over %d bytes", limit))
			return
		}
		http.Error(w, fmt.Sprintf("dlp proxy: read body: %v", err), http.StatusBadRequest)
		return
	}
	_ = r.Body.Close()

	// Fail closed: whatever we can't parse, we can't inspect, so it isn't
	// forwarded (gateway and sidecar alike).
	if isInferencePath(r.URL.Path) && len(bytes.TrimSpace(bodyBytes)) > 0 && !validJSONObject(bodyBytes) {
		writeJSONError(w, http.StatusBadRequest, "dlp_unparseable",
			"bairav DLP: request body is not a JSON object, so it can't be inspected; not forwarded")
		return
	}

	// Request-side inspection (skipped entirely when direction=response).
	// inspect returns a body with only the redact-effective spans replaced.
	// block-effective and audit_only-effective spans are NOT redacted in the
	// body (block short-circuits before forwarding; audit_only means "let it
	// through"), but they still appear in hits so they're logged and can
	// escalate the overall decision.
	var (
		rewritten = bodyBytes
		hits      []Hit
		atts      []attachment
	)
	if p.direction.inspectsRequest() {
		rewritten, hits = p.inspect(r.URL.Path, bodyBytes)
		atts = p.attachmentsIn(r.URL.Path, bodyBytes)
	}
	uninspected := kindsOf(atts)
	var (
		scanned, imageLabels, redactedKinds []string
		imgHits                             []Hit
		redactFail                          string
	)
	switch {
	case len(atts) > 0 && p.cfg.Attachments == AttachmentsScan:
		imgHits, uninspected, scanned = p.scanAttachments(r.Context(), atts)
	case len(atts) > 0 && p.cfg.Attachments == AttachmentsRedact:
		var res redactResult
		res, rewritten = p.redactAttachments(r.Context(), atts, rewritten)
		imgHits, uninspected, scanned, redactedKinds, redactFail = res.hits, res.unread, res.scanned, res.redacted, res.fail
	}
	if len(imgHits) > 0 {
		imageLabels = Labels(imgHits)
		hits = append(hits, imgHits...)
	}
	if len(uninspected) == 0 {
		uninspected = nil
	}
	overall := overallAction(hits, p.cfg.Action)

	entry := AuditEntry{
		Timestamp:    started.UTC(),
		Method:       r.Method,
		Path:         r.URL.Path,
		Direction:    p.direction,
		Action:       overall,
		Labels:       Labels(hits),
		HitCount:     len(hits),
		LabelActions: labelActionMap(hits, p.cfg.Action),
		Matches:      p.auditMatches(hits),
		Uninspected:  uninspected,
		Scanned:      scanned,
		ImageLabels:  imageLabels,
		Redacted:     redactedKinds,
		Agent:        agent,
	}

	// attachments: redact couldn't black out a hit (a PDF, a format it
	// can't re-encode, a match it can't place): block rather than pass it.
	if redactFail != "" {
		writeJSONError(w, http.StatusForbidden, "dlp_image_blocked",
			"Request blocked by BAIRAVS DLP — "+redactFail)
		entry.Action = ActionBlock
		entry.LatencyMS = time.Since(started).Milliseconds()
		p.writeAudit(entry)
		return
	}

	// attachments: scan. Text found in an image can't be redacted inside
	// the picture yet, so any hit that would redact or block blocks.
	if p.cfg.Attachments == AttachmentsScan && len(imgHits) > 0 && imageHitsBlock(imgHits, p.cfg.Action) {
		writeJSONError(w, http.StatusForbidden, "dlp_image_blocked",
			fmt.Sprintf("Request blocked by BAIRAVS DLP — an attachment (%s) contains: %s", strings.Join(scanned, ", "), strings.Join(imageLabels, ", ")))
		entry.Action = ActionBlock
		entry.LatencyMS = time.Since(started).Milliseconds()
		p.writeAudit(entry)
		return
	}

	// An attachment the detectors can't read: refused under
	// attachments: block and scan, otherwise forwarded and flagged.
	if len(uninspected) > 0 {
		if p.cfg.Attachments.reads() {
			writeJSONError(w, http.StatusForbidden, "dlp_attachment_blocked",
				fmt.Sprintf("Request blocked by BAIRAVS DLP — it contains %s, which the DLP can't read (attachments: scan reads images and PDFs sent inline; audio, other files and links are blocked)",
					strings.Join(uninspected, ", ")))
			entry.Action = ActionBlock
			entry.LatencyMS = time.Since(started).Milliseconds()
			p.writeAudit(entry)
			return
		}
		if p.cfg.Attachments == AttachmentsBlock {
			writeJSONError(w, http.StatusForbidden, "dlp_attachment_blocked",
				fmt.Sprintf("Request blocked by BAIRAVS DLP — it contains %s, which the DLP can't inspect yet (policy attachments: block)",
					strings.Join(uninspected, ", ")))
			entry.Action = ActionBlock
			entry.LatencyMS = time.Since(started).Milliseconds()
			p.writeAudit(entry)
			return
		}
		w.Header().Set(UninspectedHeader, strings.Join(uninspected, ","))
	}
	if len(scanned) > 0 {
		w.Header().Set(ScannedHeader, strings.Join(scanned, ","))
	}
	if len(redactedKinds) > 0 {
		w.Header().Set(RedactedHeader, strings.Join(redactedKinds, ","))
	}

	// Two outcomes: block short-circuits with 403; every other overall
	// action (redact, audit_only, or "no hits") forwards. In the no-hit
	// and audit_only cases rewritten == bodyBytes (nothing was redacted).
	if overall == ActionBlock {
		writeJSONError(w, http.StatusForbidden, "dlp_block",
			fmt.Sprintf("Request blocked by BAIRAVS DLP — detected: %s", strings.Join(entry.Labels, ", ")))
		entry.LatencyMS = time.Since(started).Milliseconds()
		p.writeAudit(entry)
		return
	}
	if p.gatewayMode() {
		rewritten = p.pinModel(rewritten)
	}
	p.forward(w, r, rewritten, &entry, started)
}

// effectiveAction returns h's per-rule action if set, else the global fallback.
func effectiveAction(h Hit, global Action) Action {
	if h.Action != "" {
		return h.Action
	}
	return global
}

// overallAction folds every hit's effective action into the single decision
// the proxy will take on this request. Precedence: block > redact > audit_only.
// No hits → redact (a no-op forward — same shape as if all hits were audit_only).
func overallAction(hits []Hit, global Action) Action {
	if len(hits) == 0 {
		return ActionRedact
	}
	seen := map[Action]bool{}
	for _, h := range hits {
		seen[effectiveAction(h, global)] = true
	}
	if seen[ActionBlock] {
		return ActionBlock
	}
	if seen[ActionRedact] {
		return ActionRedact
	}
	return ActionAuditOnly
}

// labelActionMap builds the per-label effective-action map for the audit
// entry. Returns nil (not an empty map) when there are no hits so the JSON
// output omits the field entirely.
func labelActionMap(hits []Hit, global Action) map[string]Action {
	if len(hits) == 0 {
		return nil
	}
	out := map[string]Action{}
	for _, h := range hits {
		out[h.Label] = effectiveAction(h, global)
	}
	return out
}

// inferencePaths are the request paths whose bodies the proxy knows how to
// inspect (OpenAI and Anthropic styles). Matched on the canonical path
// (canonicalPath), as a suffix so any /v1 prefix works.
var inferencePaths = []string{
	"/chat/completions", "/completions", "/embeddings",
	"/messages", "/messages/count_tokens", "/responses",
}

func isInferencePath(path string) bool {
	for _, s := range inferencePaths {
		if strings.HasSuffix(path, s) {
			return true
		}
	}
	return false
}

// isHarmlessRead reports whether a GET may go to the model server: its
// health, its version and the models it lists.
func isHarmlessRead(path string) bool {
	for _, s := range []string{"/health", "/version", "/models"} {
		if strings.HasSuffix(path, s) {
			return true
		}
	}
	// One model: /v1/models/{id}; ids can contain a slash.
	_, id, ok := strings.Cut(path, "/models/")
	return ok && id != "sse"
}

// canonicalPath folds the spellings an HTTP server may treat as the same
// route ("/v1/Chat/Completions/", "/v1//chat/completions") into one, so a
// variant can't skip inspection and then be redirected upstream to the
// real endpoint with the raw body.
func canonicalPath(p string) string {
	c := path.Clean("/" + strings.ToLower(p))
	if c == "." {
		return "/"
	}
	return c
}

// inspect scans and redacts a request body. Every string in the JSON
// document is scanned except a short reviewed list of identifier keys
// (walkSkipKeys): scanning only the fields we know about left new or
// unusual fields (tool descriptions, metadata, Anthropic document blocks,
// Responses prompt variables, ...) as silent bypasses.
func (p *Proxy) inspect(path string, body []byte) (rewritten []byte, hits []Hit) {
	if !isInferencePath(path) {
		return body, nil
	}
	return p.walkBody(body)
}

// attachmentsIn returns the attachments in a request body. Only inference
// paths carry them.
func (p *Proxy) attachmentsIn(path string, body []byte) []attachment {
	if !isInferencePath(path) {
		return nil
	}
	var v interface{}
	if decodeJSON(body, &v) != nil {
		return nil
	}
	return collectAttachments(v)
}

// scanAttachments reads every inline image with OCR and runs the
// detectors on the text. It returns the hits, the kinds it couldn't read
// (sorted, unique) and the kinds it did read. The OCR text itself is
// dropped here: only labels and masked matches reach the audit log.
func (p *Proxy) scanAttachments(ctx context.Context, atts []attachment) (hits []Hit, unread, scanned []string) {
	var bad, ok []attachment
	for _, a := range atts {
		if why := unreadableReason(a, p.cfg.OCR != nil); why != "" {
			fmt.Fprintf(os.Stderr, "bairav dlp: %s not read, blocked: %s\n", a.Kind, why)
			bad = append(bad, a)
			continue
		}
		ocrStart := time.Now()
		text, err := p.cfg.OCR.Text(ctx, a.MIME, a.Data)
		p.cfg.Metrics.observeOCR(time.Since(ocrStart), err)
		if err != nil {
			// Say why on stderr (the error only, never the image or its
			// text), so "can't read" is diagnosable: OCR server down,
			// tesseract missing, unsupported format.
			fmt.Fprintf(os.Stderr, "bairav dlp: OCR failed, image blocked: %v\n", err)
			bad = append(bad, a)
			continue
		}
		hits = append(hits, Scan(text, p.detectors)...)
		ok = append(ok, a)
	}
	if len(bad) > 0 {
		unread = kindsOf(bad)
	}
	if len(ok) > 0 {
		scanned = kindsOf(ok)
	}
	return hits, unread, scanned
}

// unreadableReason says why scan mode can't read an attachment, or "".
func unreadableReason(a attachment, haveOCR bool) string {
	switch {
	case a.Kind != KindImage && a.Kind != KindPDF:
		return "only images and PDFs are read in scan mode"
	case a.URL != "":
		return "image links aren't fetched; send the image inline (data: URI or base64)"
	case a.Data == nil:
		return "no image data (empty or not valid base64)"
	case len(a.Data) > MaxOCRBytes:
		return fmt.Sprintf("image over %d MB", MaxOCRBytes>>20)
	case !haveOCR:
		return "no OCR server configured"
	}
	return ""
}

// imageHitsBlock reports whether any hit's effective action is redact or
// block (audit_only hits are only logged).
func imageHitsBlock(hits []Hit, global Action) bool {
	for _, h := range hits {
		if effectiveAction(h, global) != ActionAuditOnly {
			return true
		}
	}
	return false
}

// forward sends the (possibly rewritten) body to the upstream and streams
// the response back to the client. Writes the audit entry on completion.
func (p *Proxy) forward(w http.ResponseWriter, r *http.Request, body []byte, entry *AuditEntry, started time.Time) {
	hideUsage := false
	countTokens := p.budget != nil && r.Method == http.MethodPost && isInferencePath(r.URL.Path)
	if countTokens && p.budget.b.TokensPerDay > 0 {
		body, hideUsage = askForUsage(r.URL.Path, body)
	}
	target := *p.upstream
	// Strip our own /v1 prefix duplication if both upstream and incoming have it.
	target.Path = singleJoin(target.Path, r.URL.Path)
	if r.URL.RawQuery != "" {
		target.RawQuery = r.URL.RawQuery
	}

	req, err := http.NewRequestWithContext(r.Context(), r.Method, target.String(), bytes.NewReader(body))
	if err != nil {
		http.Error(w, fmt.Sprintf("dlp proxy: build upstream request: %v", err), http.StatusBadGateway)
		entry.LatencyMS = time.Since(started).Milliseconds()
		p.writeAudit(*entry)
		return
	}
	// Copy headers except hop-by-hop ones. Length is recomputed because we
	// may have changed the body during redaction.
	copyHeaders(req.Header, r.Header)
	// Let Go's transport negotiate compression and decompress for us: a
	// caller's "Accept-Encoding: gzip" would otherwise hand us a gzipped
	// body that response-side inspection can't read (silent DLP bypass).
	req.Header.Del("Accept-Encoding")
	// Ours, never the caller's.
	req.Header.Del(ModelTokenHeader)
	req.Header.Del(AgentHeader)
	req.Header.Del(IdentityHeader)
	if p.cfg.SendToken != "" {
		req.Header.Set(ModelTokenHeader, p.cfg.SendToken)
		req.Header.Set(AgentHeader, p.cfg.AgentID)
	}
	if t := p.cfg.Identity.Token(); t != "" {
		req.Header.Set(IdentityHeader, t)
	}
	p.applyProviderAuth(req.Header, r.URL.Path)
	req.ContentLength = int64(len(body))
	req.Header.Set("Content-Length", fmt.Sprintf("%d", len(body)))

	resp, err := p.client.Do(req)
	if err != nil {
		http.Error(w, fmt.Sprintf("dlp proxy: upstream: %v", err), http.StatusBadGateway)
		entry.LatencyMS = time.Since(started).Milliseconds()
		p.writeAudit(*entry)
		return
	}
	if countTokens {
		resp.Body = p.budget.meter(resp, body, hideUsage)
	}
	defer resp.Body.Close()
	if p.gatewayMode() {
		stripProviderHeaders(resp.Header)
	}

	// Decide: buffer and scan, redact as it streams, or (direction:
	// request) pass it through unchanged.
	contentType := resp.Header.Get("Content-Type")
	isStream := strings.Contains(strings.ToLower(contentType), "text/event-stream")

	if scan := p.replyScanner(r.URL.Path, body); scan != nil {
		if !isStream {
			scan.forwardBuffered(w, r, resp, entry, started)
			return
		}
		// SSE streams of known shapes are redacted incrementally.
		if kind := streamKind(r.URL.Path); kind != "" {
			scan.forwardStream(w, resp, kind, entry, started)
			return
		}
	}

	// Stream headers + body back to the client (request-only behaviour).
	for k, vs := range resp.Header {
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	// Flush as we go so SSE streaming responses don't buffer.
	if f, ok := w.(http.Flusher); ok {
		buf := make([]byte, 4096)
		for {
			n, rerr := resp.Body.Read(buf)
			if n > 0 {
				if _, werr := w.Write(buf[:n]); werr != nil {
					break
				}
				f.Flush()
			}
			if rerr != nil {
				break
			}
		}
	} else {
		_, _ = io.Copy(w, resp.Body)
	}

	entry.UpstreamCode = resp.StatusCode
	entry.LatencyMS = time.Since(started).Milliseconds()
	p.writeAudit(*entry)
}

// forwardBuffered reads the full response body, runs response-side
// inspection over it, redacts any hits, and then writes the (possibly
// rewritten) body back to the client. Only invoked for non-streaming
// responses when direction includes "response" — streaming responses
// go through the pass-through path so SSE isn't broken.
//
// The upstream is trusted to eventually close its body; we bound the
// read implicitly via the caller's request context (see http.Client's
// Timeout=0 + context cancellation).
func (p *replyScanner) forwardBuffered(w http.ResponseWriter, r *http.Request, resp *http.Response, entry *AuditEntry, started time.Time) {
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err == nil && len(body) > maxResponseBytes {
		err = fmt.Errorf("response over %d bytes, too large to inspect", maxResponseBytes)
	}
	if err != nil {
		http.Error(w, fmt.Sprintf("dlp proxy: read upstream response: %v", err), http.StatusBadGateway)
		entry.LatencyMS = time.Since(started).Milliseconds()
		p.writeAudit(*entry)
		return
	}

	rewritten, respHits := p.inspectResponse(r.URL.Path, body)
	entry.ResponseHits = len(respHits)
	entry.ResponseLabels = Labels(respHits)

	// Escalate the overall audited action if response-side hits push
	// the decision higher (e.g. request had none, response has block).
	// Precedence stays block > redact > audit_only.
	respAction := overallAction(respHits, p.cfg.Action)
	if actionRank(respAction) > actionRank(entry.Action) {
		entry.Action = respAction
	}

	for k, vs := range resp.Header {
		if strings.EqualFold(k, "Content-Length") {
			// We're rewriting the body — the original Content-Length
			// no longer matches. Recompute below after WriteHeader.
			continue
		}
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(rewritten)))
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(rewritten)

	entry.UpstreamCode = resp.StatusCode
	entry.LatencyMS = time.Since(started).Milliseconds()
	p.writeAudit(*entry)
}

// actionRank maps an Action onto the block-wins precedence used across
// the proxy. Higher = "more serious." Keep the numbers stable — audit
// consumers rely on Action strings, but tests can (and do) sanity-check
// the ordering by ranking.
func actionRank(a Action) int {
	switch a {
	case ActionBlock:
		return 3
	case ActionRedact:
		return 2
	case ActionAuditOnly:
		return 1
	}
	return 0
}

// replyScanner is what scans the reply to one request: the policy's detectors
// when direction includes the response, and a guard for that request's own
// instructions when that's on. nil when neither applies.
type replyScanner struct {
	*Proxy
	detectors []Detector
	hold      int // bytes held back at the end of a stream
}

func (p *Proxy) replyScanner(path string, request []byte) *replyScanner {
	s := &replyScanner{Proxy: p, hold: streamHoldback}
	if p.direction.inspectsResponse() {
		s.detectors = p.detectors
	}
	if streamKind(path) != "" {
		if g := newInstructionGuard(request, p.cfg.Instructions); g != nil {
			s.detectors = append(append([]Detector(nil), s.detectors...), g)
			s.hold = g.hold
		}
	}
	if len(s.detectors) == 0 {
		return nil
	}
	return s
}

// walk redacts every string of a reply; see walkStrings.
func (p *replyScanner) walk(v interface{}, hits *[]Hit, changed *bool) interface{} {
	return walkStrings(v, p.detectors, p.cfg.Action, true, hits, changed)
}

// inspectResponse is the response-body counterpart to inspect(). Every
// string of the reply is scanned: the answer, but also the model's reasoning,
// a refusal, tool-call arguments and the Responses API's output items. As on
// the request side, looking only at the fields we know leaves new ones as
// silent bypasses. Embeddings are numbers and pass.
//
// Redact-effective hits are replaced in place; audit_only-effective hits are
// logged only; block-effective hits are treated as redact (we cannot un-send
// a 200 once the upstream committed, and dropping the reply would be worse
// than redacting).
func (p *replyScanner) inspectResponse(path string, body []byte) ([]byte, []Hit) {
	if streamKind(path) == "" {
		return body, nil
	}
	var hits []Hit
	changed := false
	var payload map[string]interface{}
	if err := decodeJSON(body, &payload); err != nil {
		// Not the JSON we expect (a proxy's error page): redact it as text.
		out := p.walk(string(body), &hits, &changed)
		return []byte(out.(string)), hits
	}
	p.walk(payload, &hits, &changed)
	if !changed {
		return body, hits
	}
	dropLogprobs(payload)
	out, err := json.Marshal(payload)
	if err != nil {
		return body, hits
	}
	return out, hits
}

// dropLogprobs empties logprobs anywhere under v: they repeat a text token by
// token, so they'd undo a redaction.
func dropLogprobs(v interface{}) {
	switch t := v.(type) {
	case map[string]interface{}:
		for k, val := range t {
			if k == "logprobs" && val != nil {
				if _, isList := val.([]interface{}); isList {
					t[k] = []interface{}{} // Responses API: always a list
				} else {
					t[k] = nil
				}
				continue
			}
			dropLogprobs(val)
		}
	case []interface{}:
		for _, val := range t {
			dropLogprobs(val)
		}
	}
}

// writeAudit best-effort-records the audit entry. We never fail a request
// because the audit writer errored.
//
// A failed write is counted, logged to stderr (first failure and then every
// 100th, so a dead disk can't flood the log), reported on /healthz, and,
// with AuditRequired, turns the proxy unhealthy.
func (p *Proxy) writeAudit(e AuditEntry) {
	p.cfg.Metrics.record(e)
	if p.cfg.Audit == nil {
		return
	}
	if err := p.cfg.Audit.Write(e); err != nil {
		p.cfg.Metrics.auditFailed()
		if n := p.auditFailures.Add(1); n == 1 || n%100 == 0 {
			fmt.Fprintf(os.Stderr, "bairav dlp: AUDIT WRITE FAILED (%d so far): %v\n", n, err)
		}
	}
}

// AuditFailures is the number of audit records that could not be written.
func (p *Proxy) AuditFailures() int64 { return p.auditFailures.Load() }

// serveHealth answers /healthz locally (never forwarded, never costs a
// provider call): 200 normally, 503 when audit is required and failing.
func (p *Proxy) serveHealth(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	n := p.auditFailures.Load()
	if p.cfg.AuditRequired && n > 0 {
		w.WriteHeader(http.StatusServiceUnavailable)
		fmt.Fprintf(w, `{"status":"audit_failing","audit_failures":%d}`, n)
		return
	}
	fmt.Fprintf(w, `{"status":"ok","audit_failures":%d}`, n)
}

// caller decides who may use this Model or Skill, when it's particular about
// that. why is empty when the call may go on; agent is who it is, if known.
func (p *Proxy) caller(r *http.Request, token string, hasToken func(*http.Request) bool) (agent, why string) {
	if p.cfg.Callers == nil && token == "" {
		return "", ""
	}
	// An identity is proof of who's calling, so it counts first.
	if p.cfg.Callers != nil {
		var err error
		if agent, err = p.cfg.Callers.Agent(r.Header.Get(IdentityHeader)); err == nil {
			return agent, ""
		}
		why = err.Error()
	}
	if token != "" {
		if hasToken(r) {
			// Only a guard holds the token, so its word on who's calling counts.
			if agent = r.Header.Get(AgentHeader); len(agent) > 256 {
				agent = agent[:256]
			}
			return agent, ""
		}
		if why == "" {
			why = "no valid access token"
		}
	}
	return agent, why
}

// hasModelToken checks a caller for the Model's access token. A bearer token
// works too, for clients that aren't agents.
func (p *Proxy) hasModelToken(r *http.Request) bool {
	want := []byte(p.cfg.RequireToken)
	own := subtle.ConstantTimeCompare([]byte(r.Header.Get(ModelTokenHeader)), want)
	bearer := subtle.ConstantTimeCompare([]byte(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")), want)
	return own|bearer == 1
}

// authorized checks the caller's token when ClientTokens is configured.
func (p *Proxy) authorized(r *http.Request) bool {
	if len(p.cfg.ClientTokens) == 0 {
		return true
	}
	got := r.Header.Get("X-Api-Key")
	if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
		got = strings.TrimPrefix(auth, "Bearer ")
	}
	if got == "" {
		return false
	}
	ok := false
	for _, t := range p.cfg.ClientTokens {
		if subtle.ConstantTimeCompare([]byte(got), []byte(t)) == 1 {
			ok = true // no early exit: same work whichever token matches
		}
	}
	return ok
}

// -----------------------------------------------------------------------------
// helpers
// -----------------------------------------------------------------------------

// hopByHopHeaders are stripped between client and upstream per RFC 7230 §6.1.
var hopByHopHeaders = map[string]bool{
	"Connection":          true,
	"Keep-Alive":          true,
	"Proxy-Authenticate":  true,
	"Proxy-Authorization": true,
	"Te":                  true,
	"Trailer":             true,
	"Transfer-Encoding":   true,
	"Upgrade":             true,
}

func copyHeaders(dst, src http.Header) {
	for k, vs := range src {
		if hopByHopHeaders[k] {
			continue
		}
		for _, v := range vs {
			dst.Add(k, v)
		}
	}
}

// singleJoin joins prefix and suffix with exactly one "/" between them.
// If suffix already starts with prefix (with a trailing slash, e.g. prefix
// "/v1" + suffix "/v1/models"), it deduplicates so we don't end up hitting
// /v1/v1/models upstream.
func singleJoin(prefix, suffix string) string {
	if prefix == "" {
		return suffix
	}
	if suffix == "" {
		return prefix
	}
	// Dedupe path prefix. Compare against pTrim (no trailing /) so we treat
	// prefix "/v1" and "/v1/" the same; the return uses pTrim+remainder so
	// the "/" from the suffix is preserved (the earlier version stripped the
	// pTrim+"/" and re-concatenated prefix, which dropped the separator and
	// produced "/v1models" instead of "/v1/models").
	pTrim := strings.TrimRight(prefix, "/")
	if strings.HasPrefix(suffix, pTrim+"/") {
		return pTrim + strings.TrimPrefix(suffix, pTrim)
	}
	if !strings.HasSuffix(prefix, "/") && !strings.HasPrefix(suffix, "/") {
		return prefix + "/" + suffix
	}
	if strings.HasSuffix(prefix, "/") && strings.HasPrefix(suffix, "/") {
		return prefix + suffix[1:]
	}
	return prefix + suffix
}

func writeJSONError(w http.ResponseWriter, status int, code, message string) {
	body := map[string]interface{}{
		"error": map[string]string{
			"code":    code,
			"message": message,
		},
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// Audit match modes. See Config.AuditMatches.
const (
	AuditMatchesMasked = "masked"
	AuditMatchesRaw    = "raw"
	AuditMatchesNone   = "none"
)

// auditMatches renders hits for the audit log per Config.AuditMatches.
func (p *Proxy) auditMatches(hits []Hit) []string {
	switch p.cfg.AuditMatches {
	case AuditMatchesRaw:
		return matchStrings(hits)
	case AuditMatchesNone:
		return nil
	}
	raw := matchStrings(hits)
	for i, m := range raw {
		raw[i] = MaskMatch(m)
	}
	return raw
}

// MaskMatch keeps just enough of a match for a reviewer to tell a false
// positive from a real hit without storing the value: "al…om (17)".
// Matches of 6 runes or fewer show only their length.
func MaskMatch(m string) string {
	r := []rune(m)
	if len(r) <= 6 {
		return fmt.Sprintf("… (%d)", len(r))
	}
	return fmt.Sprintf("%s…%s (%d)", string(r[:2]), string(r[len(r)-2:]), len(r))
}

func matchStrings(hits []Hit) []string {
	if len(hits) == 0 {
		return nil
	}
	out := make([]string, 0, len(hits))
	for _, h := range hits {
		out = append(out, h.Match)
	}
	return out
}
