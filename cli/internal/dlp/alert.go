// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package dlp

// On alert: for a while after an agent has read something that could have
// turned it, its actions need a person.
//
// Two things raise an alert. The injection model finds a tool result
// suspicious (OnInjection "ask"). Or the agent calls a tool whose results
// come from outside, like reading mail or a web page (Rules.Outside): that
// one needs no model and can't be fooled by clever wording.
//
// While on alert, every tool call that isn't read-only waits for a person,
// at any autonomy level. Reading goes on, so a false alarm costs an approval,
// not a broken agent.
//
// An agent has one tool guard per Skill, and the mail that turned it isn't
// where the money leaves. So a guard tells the others before it hands over
// the result. They share localhost with the agent, which could therefore
// raise an alert too, but only against itself; the message carries no text,
// so it can't be used to talk to the approver.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
)

// AlertPath is where a tool guard hears from the agent's other guards.
const AlertPath = "/_bairav/alert"

// DefaultAlertFor is how long an alert lasts after the last reason for one.
const DefaultAlertFor = 30 * time.Minute

// Values of MCPOptions.OnInjection.
const (
	InjectionLog = "log" // record suspicious text
	InjectionAsk = "ask" // and go on alert
)

// Why an agent is on alert.
const (
	alertSuspicious = "suspicious"
	alertOutside    = "outside"
)

// Alert is why an agent's actions wait for a person, and for how long.
type Alert struct {
	Why     string    `json:"why"`            // suspicious | outside
	Skill   string    `json:"skill"`          // where it came in
	Tool    string    `json:"tool,omitempty"` // known on the guard that saw it
	Since   time.Time `json:"since"`
	Until   time.Time `json:"until"`
	Excerpt string    `json:"excerpt,omitempty"` // suspicious text, masked; only on the guard that saw it
}

// String says it for the approver.
func (a Alert) String() string {
	from := a.Skill
	if a.Tool != "" {
		from += "/" + a.Tool
	}
	if a.Why == alertOutside {
		return "the agent has read text from outside (" + from + ")"
	}
	s := "the agent has read text that looks like orders to it (" + from + ")"
	if a.Excerpt != "" {
		s += ": \"" + a.Excerpt + "\""
	}
	return s
}

// alertState is one guard's view. Safe for concurrent use.
type alertState struct {
	mu     sync.Mutex
	cur    Alert
	length time.Duration
	peers  []string
	client *http.Client
	now    func() time.Time
	retry  time.Duration
	calls  map[string]string // request id -> tool, to say which tool a result came from
}

func newAlertState(length time.Duration, peers []string) *alertState {
	if length <= 0 {
		length = DefaultAlertFor
	}
	return &alertState{length: length, peers: peers, client: &http.Client{Timeout: 2 * time.Second},
		now: time.Now, retry: 3 * time.Second, calls: map[string]string{}}
}

// raise puts this guard on alert, or keeps it there. It reports whether the
// alert is new.
func (s *alertState) raise(a Alert) (Alert, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	fresh := !now.Before(s.cur.Until)
	a.Since, a.Until = now.UTC(), now.Add(s.length).UTC()
	if !fresh {
		a.Since = s.cur.Since
		if a.Why == alertOutside && s.cur.Why == alertSuspicious || a.Why == s.cur.Why && a.Excerpt == "" && s.cur.Excerpt != "" {
			// Keep the more telling reason, but start the clock again.
			a.Why, a.Skill, a.Tool, a.Excerpt = s.cur.Why, s.cur.Skill, s.cur.Tool, s.cur.Excerpt
		}
	}
	s.cur = a
	return a, fresh
}

// active returns the alert, if there is one now.
func (s *alertState) active() (Alert, bool) {
	if s == nil {
		return Alert{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cur, s.now().Before(s.cur.Until)
}

func (s *alertState) clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cur = Alert{}
}

// called remembers which tool a request id belongs to.
func (s *alertState) called(msg interface{}) {
	msgs, ok := msg.([]interface{})
	if !ok {
		msgs = []interface{}{msg}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, m := range msgs {
		if o, ok := m.(map[string]interface{}); ok && isToolCall(o) {
			if len(s.calls) > 500 {
				s.calls = map[string]string{}
			}
			p, _ := o["params"].(map[string]interface{})
			s.calls[fmt.Sprint(o["id"])], _ = p["name"].(string)
		}
	}
}

func (s *alertState) toolOf(id interface{}) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls[fmt.Sprint(id)]
}

// tellPeers passes an alert on to the agent's other guards, and returns once
// they have it: the agent must not act through one of them first. A guard
// that doesn't answer (it's restarting) is tried again in the background.
func (s *alertState) tellPeers(a Alert) {
	body, _ := json.Marshal(map[string]string{"why": a.Why, "skill": a.Skill})
	var wg sync.WaitGroup
	for _, p := range s.peers {
		wg.Add(1)
		go func(url string) {
			defer wg.Done()
			if err := s.tell(url, body); err != nil {
				go func() {
					for i := 0; i < 10; i++ {
						time.Sleep(s.retry)
						if s.tell(url, body) == nil {
							return
						}
					}
					fmt.Fprintf(os.Stderr, "bairav dlp: couldn't tell %s that the agent is on alert: %v\n", url, err)
				}()
			}
		}(strings.TrimRight(p, "/") + AlertPath)
	}
	wg.Wait()
}

func (s *alertState) tell(url string, body []byte) error {
	resp, err := s.client.Post(url, "application/json", bytes.NewReader(body))
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return nil
}

var skillNameRe = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]{0,251}[a-z0-9])?$`)

// serveAlert takes an alert from another guard. Only fixed words and a Skill
// name get in: the agent can reach this too.
func (m *MCPProxy) serveAlert(w http.ResponseWriter, r *http.Request) {
	var in struct{ Why, Skill string }
	if r.Method != http.MethodPost || json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&in) != nil ||
		(in.Why != alertSuspicious && in.Why != alertOutside) || !skillNameRe.MatchString(in.Skill) {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "bairav: not an alert")
		return
	}
	m.alert.raise(Alert{Why: in.Why, Skill: in.Skill})
	w.WriteHeader(http.StatusNoContent)
}

// goOnAlert raises an alert here and at the agent's other guards.
func (m *MCPProxy) goOnAlert(a Alert) {
	a, fresh := m.alert.raise(a)
	m.alert.tellPeers(a)
	if !fresh {
		return
	}
	m.p.writeAudit(AuditEntry{Timestamp: time.Now().UTC(), Method: "ALERT", Direction: m.p.direction, Action: ActionAuditOnly,
		Event: "mcp_on_alert", ToolProblems: []string{a.Why}, Calls: nonEmpty(a.Tool)})
	if m.approve != nil {
		m.approve.tell(map[string]interface{}{"event": "agent_on_alert", "agent": m.opt.AgentName, "alert": a,
			"list": "bairav agent approvals " + m.opt.AgentName})
	}
}

// checkReply looks for orders to the agent in what a server sent.
func (m *MCPProxy) checkReply(msg map[string]interface{}) {
	if m.opt.OnInjection == "" {
		return
	}
	body := msg["result"]
	if msg["method"] != nil {
		body = msg["params"] // a request or notification from the server
	}
	if res, ok := body.(map[string]interface{}); ok && res["tools"] != nil {
		return // tool descriptions are full of legitimate orders; pinning is for those
	}
	res := CheckInjection(injectionText(body))
	if !res.Suspicious {
		return
	}
	tool := m.alert.toolOf(msg["id"])
	m.p.writeAudit(AuditEntry{Timestamp: time.Now().UTC(), Method: "REPLY", Direction: DirectionResponse, Action: ActionAuditOnly,
		Event: "mcp_suspicious_text", Calls: nonEmpty(tool), InjectionScore: res.Score})
	if m.opt.OnInjection != InjectionAsk {
		return
	}
	ex, _ := maskArguments(res.Excerpt, m.p.detectors).(string)
	if r := []rune(ex); len(r) > 400 {
		ex = string(r[:400]) + "..."
	}
	m.goOnAlert(Alert{Why: alertSuspicious, Skill: m.opt.SkillName, Tool: tool, Excerpt: ex})
}

func nonEmpty(s string) []string {
	if s == "" {
		return nil
	}
	return []string{s}
}
