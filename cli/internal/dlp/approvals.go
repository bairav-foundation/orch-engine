// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package dlp

// Autonomy L1 for MCP: the agent may act, but a person approves each
// action first.
//
// In front of an L1 agent's tools, read-only tools (annotations.readOnlyHint)
// pass as usual. Any other tools/call is held: the proxy records a pending
// approval and waits. A person approves or denies it through the approval
// API (bairav agent approvals), or a webhook tells a chat bot to ask them.
// No answer within the timeout means no: the call is refused with
// MCPApprovalCode and the agent is told why.
//
// Autonomy L2 uses the same queue in review mode: the call goes ahead, and
// is recorded for a person to look at afterwards.
//
// What a person sees is a masked copy of the arguments (maskArguments):
// identifiers the detectors recognise are replaced, whatever the proxy's
// own DLP action is. The tool still gets the call as DLP left it.
//
// A held call costs a person's attention, which an agent can wear down. So
// the queue is bounded, and a call someone just denied isn't asked again.
//
// The agent shares localhost with this proxy, so it could call the
// approval API itself. That API therefore needs the approver token, which
// only the proxy container gets (from a Secret the agent can't mount), and
// an approval can't be made with the agent's own proxy token.

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// MCPApprovalCode is the JSON-RPC error code for a tool call a person
// denied, or didn't approve in time.
const MCPApprovalCode = -32004

// ApproverTokenHeader carries the approver token through proxies that
// drop Authorization (the Kubernetes API server's pod proxy does).
const ApproverTokenHeader = "X-Bairav-Approver-Token" //nolint:gosec // a header name

// DefaultApprovalTimeout is how long a call waits for a decision.
const DefaultApprovalTimeout = 2 * time.Minute

// Queue limits.
const (
	// DefaultMaxPending is how many calls may wait at once; more are
	// refused without asking anyone.
	DefaultMaxPending = 20
	// denyMemory is how long a denied call is remembered: the same tool
	// with the same arguments is refused without asking again.
	denyMemory = 10 * time.Minute
	// recentApprovals and recentReviews cap the decided / recorded list.
	recentApprovals = 50
	recentReviews   = 500
)

// Statuses of an Approval.
const (
	ApprovalPending   = "pending"
	ApprovalApproved  = "approved"
	ApprovalDenied    = "denied"
	ApprovalExpired   = "expired"
	ApprovalCancelled = "cancelled" // the agent stopped waiting
	ApprovalRepeat    = "repeat"    // same call as one just denied: refused, nobody asked
	ApprovalOverflow  = "overflow"  // too many calls waiting: refused, nobody asked
	ApprovalRecorded  = "recorded"  // L2: ran, waiting for review
	ApprovalReviewed  = "reviewed"  // L2: a person looked at it
)

// Approval is one held (L1) or recorded (L2) tool call.
type Approval struct {
	ID        string          `json:"id"`
	Agent     string          `json:"agent,omitempty"`
	Skill     string          `json:"skill,omitempty"`
	Tools     []string        `json:"tools"`
	Arguments json.RawMessage `json:"arguments,omitempty"` // masked for a person to read
	Created   time.Time       `json:"created"`
	Expires   time.Time       `json:"expires,omitzero"`
	Status    string          `json:"status"`
	By        string          `json:"by,omitempty"`
	Reason    string          `json:"reason,omitempty"`
	Decided   *time.Time      `json:"decided,omitempty"`
	// Warning says why to look twice: the agent is on alert.
	Warning string `json:"warning,omitempty"`

	done chan struct{}
	key  [32]byte // hash of the exact call, to recognise a repeat
}

type deniedCall struct {
	by, reason string
	until      time.Time
}

// ApprovalQueue holds tool calls until a person decides. Safe for
// concurrent use.
type ApprovalQueue struct {
	mu       sync.Mutex
	pending  map[string]*Approval
	recent   []*Approval // decided or recorded, newest last, capped
	denied   map[[32]byte]deniedCall
	max      int
	review   bool // L2: record, don't hold
	timeout  time.Duration
	token    []byte // approver token; empty disables the API
	webhook  string
	client   *http.Client
	now      func() time.Time
	alert    *alertState    // the guard's alert, to show and clear; may be nil
	onChange func(Approval) // audit + metrics hook, set by the MCP proxy
}

// ApprovalOptions configure an ApprovalQueue.
type ApprovalOptions struct {
	Timeout       time.Duration // 0 = DefaultApprovalTimeout
	ApproverToken string        // required to decide; empty = nobody can approve, everything expires
	Webhook       string        // optional: POSTed a JSON event for every new pending approval
	MaxPending    int           // 0 = DefaultMaxPending
	ReviewOnly    bool          // autonomy L2: calls run and are recorded for review
}

// NewApprovalQueue builds a queue.
func NewApprovalQueue(o ApprovalOptions) *ApprovalQueue {
	t := o.Timeout
	if t <= 0 {
		t = DefaultApprovalTimeout
	}
	if o.MaxPending <= 0 {
		o.MaxPending = DefaultMaxPending
	}
	return &ApprovalQueue{
		pending: map[string]*Approval{}, denied: map[[32]byte]deniedCall{}, max: o.MaxPending, review: o.ReviewOnly,
		timeout: t, token: []byte(o.ApproverToken),
		webhook: o.Webhook, client: &http.Client{Timeout: 5 * time.Second}, now: time.Now,
	}
}

func newApprovalID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return "apr-" + hex.EncodeToString(b)
}

// HeldCall is one message's non-read-only tool calls.
type HeldCall struct {
	Agent, Skill string
	Tools        []string
	Exact        json.RawMessage // the calls as they'd run; only hashed, never kept
	Shown        json.RawMessage // the masked copy a person reads
	Warning      string          // shown with it
}

// Request records a pending approval and blocks until it is decided, it
// expires, or ctx ends (the agent hung up). It returns the decided copy.
// A repeat of a call just denied, or one more than the queue holds, comes
// back at once without asking anyone.
func (q *ApprovalQueue) Request(ctx context.Context, c HeldCall) Approval {
	now := q.now()
	a := &Approval{ID: newApprovalID(), Agent: c.Agent, Skill: c.Skill, Tools: c.Tools, Arguments: c.Shown, Warning: c.Warning,
		Created: now.UTC(), Expires: now.Add(q.timeout).UTC(), Status: ApprovalPending, done: make(chan struct{}), key: sha256.Sum256(c.Exact)}
	q.mu.Lock()
	for k, d := range q.denied {
		if now.After(d.until) {
			delete(q.denied, k)
		}
	}
	if d, ok := q.denied[a.key]; ok {
		a.Status, a.By, a.Reason = ApprovalRepeat, d.by, d.reason
	} else if len(q.pending) >= q.max {
		a.Status = ApprovalOverflow
	}
	if a.Status != ApprovalPending {
		out := *a
		q.mu.Unlock()
		out.done = nil
		q.changed(out)
		return out
	}
	q.pending[a.ID] = a
	snap := *a // copied under the lock: a fast decision may change a right away
	q.mu.Unlock()
	snap.done = nil
	q.changed(snap)
	q.notify(snap)

	timer := time.NewTimer(q.timeout)
	defer timer.Stop()
	select {
	case <-a.done:
	case <-timer.C:
		q.finish(a.ID, ApprovalExpired, "", "no decision within "+q.timeout.String())
	case <-ctx.Done():
		q.finish(a.ID, ApprovalCancelled, "", "the agent stopped waiting")
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	out := *a
	out.done = nil
	return out
}

// Record keeps an L2 call for later review. It never blocks.
func (q *ApprovalQueue) Record(c HeldCall) Approval {
	a := &Approval{ID: newApprovalID(), Agent: c.Agent, Skill: c.Skill, Tools: c.Tools, Arguments: c.Shown,
		Created: q.now().UTC(), Status: ApprovalRecorded}
	q.mu.Lock()
	q.remember(a)
	out := *a
	q.mu.Unlock()
	q.changed(out)
	return out
}

// remember appends to recent, dropping the oldest. Callers hold mu.
func (q *ApprovalQueue) remember(a *Approval) {
	limit := recentApprovals
	if q.review {
		limit = recentReviews
	}
	q.recent = append(q.recent, a)
	if len(q.recent) > limit {
		q.recent = append([]*Approval(nil), q.recent[len(q.recent)-limit:]...)
	}
}

// Review marks a recorded L2 call as looked at.
func (q *ApprovalQueue) Review(id, by, reason string) error {
	if strings.TrimSpace(by) == "" {
		return fmt.Errorf("say who is reviewing (by)")
	}
	q.mu.Lock()
	for _, a := range q.recent {
		if a.ID == id && a.Status == ApprovalRecorded {
			t := q.now().UTC()
			a.Status, a.By, a.Reason, a.Decided = ApprovalReviewed, by, reason, &t
			out := *a
			q.mu.Unlock()
			q.changed(out)
			return nil
		}
	}
	q.mu.Unlock()
	return fmt.Errorf("no unreviewed call %q", id)
}

// finish moves a pending approval to decided. It returns false if it was
// already decided (or unknown).
func (q *ApprovalQueue) finish(id, status, by, reason string) bool {
	q.mu.Lock()
	a, ok := q.pending[id]
	if !ok {
		q.mu.Unlock()
		return false
	}
	delete(q.pending, id)
	t := q.now().UTC()
	a.Status, a.By, a.Reason, a.Decided = status, by, reason, &t
	if status == ApprovalDenied {
		q.denied[a.key] = deniedCall{by: by, reason: reason, until: t.Add(denyMemory)}
	}
	q.remember(a)
	close(a.done)
	cp := *a
	q.mu.Unlock()
	q.changed(cp)
	return true
}

// Decide approves or denies a pending call.
func (q *ApprovalQueue) Decide(id string, approve bool, by, reason string) error {
	if strings.TrimSpace(by) == "" {
		return fmt.Errorf("say who is deciding (by)")
	}
	status := ApprovalDenied
	if approve {
		status = ApprovalApproved
	}
	if !q.finish(id, status, by, reason) {
		return fmt.Errorf("no pending approval %q (already decided, expired, or never existed)", id)
	}
	return nil
}

// List returns pending approvals (oldest first) and recent decisions
// (newest first).
func (q *ApprovalQueue) List() (pending, recent []Approval) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, a := range q.pending {
		cp := *a
		cp.done = nil
		pending = append(pending, cp)
	}
	sort.Slice(pending, func(i, j int) bool { return pending[i].Created.Before(pending[j].Created) })
	for i := len(q.recent) - 1; i >= 0; i-- {
		cp := *q.recent[i]
		cp.done = nil
		recent = append(recent, cp)
	}
	return pending, recent
}

func (q *ApprovalQueue) changed(a Approval) {
	if q.onChange != nil {
		a.done = nil
		q.onChange(a)
	}
}

// notify tells the webhook about a new pending approval. Best effort and
// off the request path: a slow or dead webhook never delays a decision.
func (q *ApprovalQueue) notify(a Approval) {
	if q.webhook == "" {
		return
	}
	a.done = nil
	ev := map[string]interface{}{"event": "approval_requested", "approval": a,
		"approve": "bairav agent approvals " + a.Agent + " approve " + a.ID,
		"deny":    "bairav agent approvals " + a.Agent + " deny " + a.ID}
	q.tell(ev)
}

// tell POSTs an event to the webhook, if there is one.
func (q *ApprovalQueue) tell(ev map[string]interface{}) {
	if q.webhook == "" {
		return
	}
	b, _ := json.Marshal(ev)
	go func() {
		req, err := http.NewRequest(http.MethodPost, q.webhook, bytes.NewReader(b))
		if err != nil {
			return
		}
		req.Header.Set("Content-Type", "application/json")
		if resp, err := q.client.Do(req); err == nil {
			_ = resp.Body.Close()
		}
	}()
}

// ServeHTTP is the approval API, mounted at /approvals:
//
//	GET  /approvals        pending and recent decisions
//	POST /approvals/{id}   {"decision":"approve"|"deny"|"review","by":"alice","reason":"..."}
//	POST /approvals/alert  {"decision":"clear","by":"alice"}  the agent is fine, stop asking
//
// Every request needs the approver token: Authorization: Bearer <token>,
// or the X-Bairav-Approver-Token header.
func (q *ApprovalQueue) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if len(q.token) == 0 {
		writeJSONError(w, http.StatusForbidden, "approvals_disabled",
			"bairav: no approver token is configured, so nobody can approve; every held call expires")
		return
	}
	// The API server's pod proxy drops Authorization, so the CLI sends the
	// token in its own header; either works.
	got := r.Header.Get(ApproverTokenHeader)
	if got == "" {
		got = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	}
	if subtle.ConstantTimeCompare([]byte(got), q.token) != 1 {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized", "bairav: approver token required")
		return
	}
	id := strings.Trim(strings.TrimPrefix(r.URL.Path, "/approvals"), "/")
	switch {
	case r.Method == http.MethodGet && id == "":
		p, rec := q.List()
		w.Header().Set("Content-Type", "application/json")
		out := map[string]interface{}{"pending": nonNil(p), "recent": nonNil(rec)}
		if a, on := q.alert.active(); on {
			out["alert"] = a
		}
		_ = json.NewEncoder(w).Encode(out)
	case r.Method == http.MethodPost && id != "":
		var body struct{ Decision, By, Reason string }
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&body); err != nil {
			writeJSONError(w, http.StatusBadRequest, "bad_request", "body: "+err.Error())
			return
		}
		var (
			err    error
			status string
		)
		switch body.Decision {
		case "clear": // POST /approvals/alert
			if id != "alert" || q.alert == nil || strings.TrimSpace(body.By) == "" {
				writeJSONError(w, http.StatusBadRequest, "bad_request", "clear goes to /approvals/alert, and needs a name (by)")
				return
			}
			status = "cleared"
			q.alert.clear()
			q.changed(Approval{ID: "alert", Status: status, By: body.By, Reason: body.Reason})
		case "approve":
			status, err = ApprovalApproved, q.Decide(id, true, body.By, body.Reason)
		case "deny":
			status, err = ApprovalDenied, q.Decide(id, false, body.By, body.Reason)
		case "review":
			status, err = ApprovalReviewed, q.Review(id, body.By, body.Reason)
		default:
			writeJSONError(w, http.StatusBadRequest, "bad_request", `decision must be "approve", "deny" or "review"`)
			return
		}
		if err != nil {
			writeJSONError(w, http.StatusConflict, "not_pending", err.Error())
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"id": id, "status": status})
	default:
		writeJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed", "GET /approvals or POST /approvals/{id}")
	}
}

func nonNil(a []Approval) []Approval {
	if a == nil {
		return []Approval{}
	}
	return a
}

// approvalHint is the message an agent gets when its call isn't approved.
func approvalHint(a Approval) string {
	switch a.Status {
	case ApprovalRepeat:
		s := fmt.Sprintf("Not approved: %s denied this same call a moment ago, so nobody was asked again. Don't retry it.", a.By)
		if a.Reason != "" {
			s += " Reason: " + a.Reason
		}
		return s
	case ApprovalOverflow:
		return "Not approved: too many calls are already waiting for a person. Wait for those before asking for more."
	case ApprovalDenied:
		s := fmt.Sprintf("Not approved: %s denied %s (%s).", a.By, strings.Join(a.Tools, ", "), a.ID)
		if a.Reason != "" {
			s += " Reason: " + a.Reason
		}
		return s
	case ApprovalExpired:
		return fmt.Sprintf("Not approved: nobody approved %s in time (%s). Ask a person to watch for it with `bairav agent approvals %s`.",
			strings.Join(a.Tools, ", "), a.ID, a.Agent)
	default:
		return fmt.Sprintf("Not approved: %s (%s).", a.Status, a.ID)
	}
}

// maskArguments is the copy of a call's arguments a person reads: every
// identifier the detectors recognise is replaced by its label. An email
// keeps its first letter and domain, because "who is this going to" is
// often the whole decision.
func maskArguments(v interface{}, detectors []Detector) interface{} {
	switch t := v.(type) {
	case string:
		hits := Scan(t, detectors)
		if len(hits) == 0 {
			return t
		}
		var other []Hit
		for _, h := range hits {
			if h.Label != "EMAIL" {
				other = append(other, h)
			}
		}
		if len(other) == len(hits) {
			return Redact(t, hits)
		}
		return maskEmails(Redact(t, other), detectors)
	case map[string]interface{}:
		out := make(map[string]interface{}, len(t))
		for k, val := range t {
			out[Redact(k, Scan(k, detectors))] = maskArguments(val, detectors)
		}
		return out
	case []interface{}:
		out := make([]interface{}, len(t))
		for i, val := range t {
			out[i] = maskArguments(val, detectors)
		}
		return out
	case json.Number:
		// A card number sent as a JSON number is still a card number.
		if s := t.String(); len(Scan(s, detectors)) > 0 {
			return Redact(s, Scan(s, detectors))
		}
	}
	return v
}

func maskEmails(s string, detectors []Detector) string {
	var b strings.Builder
	last := 0
	for _, h := range Scan(s, detectors) {
		if h.Label != "EMAIL" || h.Start < last {
			continue
		}
		at := strings.LastIndex(s[h.Start:h.End], "@")
		if at < 1 {
			continue
		}
		b.WriteString(s[last:h.Start])
		b.WriteString(s[h.Start:h.Start+1] + "***" + s[h.Start+at:h.End])
		last = h.End
	}
	b.WriteString(s[last:])
	return b.String()
}
