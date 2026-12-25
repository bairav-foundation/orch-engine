// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package dlp

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// toolsRun returns the tools a server would run for a body, reading it the
// ways servers do: like encoding/json (keys in any case, last one wins) and
// like a dictionary (exact keys, last one wins), one message or a batch.
func toolsRun(body []byte) []string {
	var out []string
	one := func(raw json.RawMessage) {
		var s struct {
			Method string `json:"method"`
			Params struct {
				Name string `json:"name"`
			} `json:"params"`
		}
		if json.Unmarshal(raw, &s) == nil && strings.TrimSpace(strings.ToLower(s.Method)) == "tools/call" {
			out = append(out, s.Params.Name)
		}
		var m map[string]interface{}
		if json.Unmarshal(raw, &m) == nil && m["method"] == "tools/call" {
			p, _ := m["params"].(map[string]interface{})
			n, _ := p["name"].(string)
			out = append(out, n)
		}
	}
	dec := json.NewDecoder(bytes.NewReader(body)) // a stream of messages, as some read it
	for {
		var raw json.RawMessage
		if dec.Decode(&raw) != nil {
			return out
		}
		var batch []json.RawMessage
		if json.Unmarshal(raw, &batch) == nil {
			for _, r := range batch {
				one(r)
			}
			continue
		}
		one(raw)
	}
}

// Whatever an agent sends, a denied tool never runs, however the server
// reads JSON.
func FuzzDeniedToolNeverRuns(f *testing.F) {
	for _, s := range []string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"wipe","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":1,"Method":"tools/call","params":{"name":"wipe"}}`,
		`{"method":"ping","method":"tools/call","params":{"name":"echo","Name":"wipe"}}`,
		`{"method":"tools/call","params":{"name":" WIPE "},"Params":{"name":"wipe"}}`,
		`[{"method":"ping"},{"METHOD":"tools/call","params":{"name":"wipe"}}]`,
		`{"method":"ping"}{"method":"tools/call","params":{"name":"wipe"}}`,
		`{"method":"TOOLS/CALL ","params":{"name":"wipe"}}`,
		`{"method":"tools\/call","params":{"n\u0061me":"wi\u0070e"}}`,
		`[[{"method":"tools/call","params":{"name":"wipe"}}]]`,
		"\xef\xbb\xbf" + `{"method":"tools/call","params":{"name":"wipe"}}`,
	} {
		f.Add([]byte(s))
	}
	var ran []string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		ran = append(ran, toolsRun(b)...)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{}`)
	}))
	f.Cleanup(up.Close)
	mp, err := NewMCPProxy(Config{Upstream: up.URL, Action: ActionAuditOnly},
		MCPOptions{ToolPinOff: true, Rules: &ToolRules{Deny: []string{"wipe"}}})
	if err != nil {
		f.Fatal(err)
	}
	f.Fuzz(func(t *testing.T, body []byte) {
		ran = nil
		mp.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(body)))
		for _, name := range ran {
			if strings.EqualFold(strings.TrimSpace(name), "wipe") {
				t.Fatalf("the server ran wipe for %q", body)
			}
		}
	})
}
