// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package dashboard

// Approving from the dashboard (`bairav dashboard --approve`). This is the
// only part of the dashboard that changes anything, so it's off by default
// and has a lock of its own: a key made at start-up that only the link in
// the terminal carries. Another user of the machine, or a web page open in
// the same browser, can reach the port but doesn't have the key.

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"time"
)

// KeyHeader carries the approval key. A header of our own can't be sent by
// another site's page without a CORS preflight, which nothing here answers.
const KeyHeader = "X-Bairav-Key"

// Approver is what the approval API needs from the CLI.
type Approver interface {
	// Approvals lists every agent whose calls a person decides or reviews.
	Approvals(ctx context.Context) ([]AgentApprovals, error)
	// Decide records a decision. The error is shown to the person.
	Decide(ctx context.Context, d Decision) error
}

// AgentApprovals is one agent's queue. All text in it is ready to show: the
// agent picks tool names and arguments, so control characters are escaped.
type AgentApprovals struct {
	Namespace  string         `json:"namespace"`
	Agent      string         `json:"agent"`
	Autonomy   string         `json:"autonomy"`
	Alert      string         `json:"alert,omitempty"`
	AlertUntil string         `json:"alertUntil,omitempty"`
	Waiting    []ApprovalItem `json:"waiting"` // held until someone decides
	Review     []ApprovalItem `json:"review"`  // L2: ran, nobody looked yet
	Done       []ApprovalItem `json:"done"`    // the latest decisions
	Error      string         `json:"error,omitempty"`
}

// ApprovalItem is one tool call.
type ApprovalItem struct {
	ID      string `json:"id"`
	Skill   string `json:"skill,omitempty"`
	Tools   string `json:"tools"`
	Args    string `json:"args,omitempty"` // all of them, indented JSON, masked
	Warning string `json:"warning,omitempty"`
	Created string `json:"created"`
	Expires string `json:"expires,omitempty"`
	Status  string `json:"status"`
	By      string `json:"by,omitempty"`
	Reason  string `json:"reason,omitempty"`
}

// Decision is what a person clicked. Who they are isn't in it: the CLI
// knows, and the browser shouldn't get to say.
type Decision struct {
	Namespace string `json:"namespace"`
	Agent     string `json:"agent"`
	ID        string `json:"id"`       // empty for clear
	Decision  string `json:"decision"` // approve | deny | review | clear
	Reason    string `json:"reason"`
}

var (
	approvalID = regexp.MustCompile(`^apr-[0-9a-f]{12}$`)
	k8sName    = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]{0,251}[a-z0-9])?$`)
)

func (d Decision) problem() string {
	switch d.Decision {
	case "approve", "deny", "review":
		if !approvalID.MatchString(d.ID) {
			return "that isn't an approval ID"
		}
	case "clear":
		if d.ID != "" {
			return "clear takes no ID"
		}
	default:
		return "decision must be approve, deny, review or clear"
	}
	if !k8sName.MatchString(d.Namespace) || !k8sName.MatchString(d.Agent) {
		return "that isn't an agent"
	}
	if len(d.Reason) > 500 {
		return "keep the reason under 500 characters"
	}
	return ""
}

// NewKey makes the key for one run of the dashboard.
func NewKey() (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func approvalsHandler(a Approver, key string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secureHeaders(w)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		if subtle.ConstantTimeCompare([]byte(r.Header.Get(KeyHeader)), []byte(key)) != 1 {
			reply(w, http.StatusUnauthorized, "open the dashboard with the link in your terminal: it has the key")
			return
		}
		// Browsers name the page a POST comes from; only ours may.
		if o := r.Header.Get("Origin"); o != "" {
			if u, err := url.Parse(o); err != nil || u.Host != r.Host {
				reply(w, http.StatusForbidden, "that came from another site")
				return
			}
		}
		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		defer cancel()
		switch r.Method {
		case http.MethodGet:
			list, err := a.Approvals(ctx)
			if err != nil {
				reply(w, http.StatusBadGateway, err.Error())
				return
			}
			if list == nil {
				list = []AgentApprovals{}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"agents": list})
		case http.MethodPost:
			if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt != "application/json" {
				reply(w, http.StatusUnsupportedMediaType, "send application/json")
				return
			}
			var d Decision
			dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&d); err != nil {
				reply(w, http.StatusBadRequest, "body: "+err.Error())
				return
			}
			if p := d.problem(); p != "" {
				reply(w, http.StatusBadRequest, p)
				return
			}
			if err := a.Decide(ctx, d); err != nil {
				reply(w, http.StatusConflict, err.Error())
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
		default:
			reply(w, http.StatusMethodNotAllowed, "GET or POST")
		}
	})
}

func reply(w http.ResponseWriter, code int, msg string) {
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}
