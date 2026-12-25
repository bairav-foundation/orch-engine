// Copyright 2026 BAIRAV Foundation
// SPDX-License-Identifier: Apache-2.0

package dlp

import (
	"fmt"
	"sync"
	"time"
)

// MCPStoppedCode is the JSON-RPC error code once an agent has been cut off
// from a Skill for too many refused calls.
const MCPStoppedCode = -32007

// tripwireWindow is the time refused calls are counted over.
const tripwireWindow = 10 * time.Minute

// tripwire cuts an agent off from a Skill after too many refused tool calls
// in tripwireWindow. An agent that keeps trying what it may not do is
// broken or hijacked, and the read-only tools it still has are enough to
// leak data with. It stays cut off until its Pod is replaced, which takes a
// person (bairav agent suspend, then resume).
type tripwire struct {
	mu      sync.Mutex
	max     int
	times   []time.Time
	stopped bool
	now     func() time.Time
}

func newTripwire(maxRefusals int) *tripwire {
	if maxRefusals <= 0 {
		return nil
	}
	return &tripwire{max: maxRefusals, now: time.Now}
}

// refused counts one refused message. It returns true for the one that
// trips the wire.
func (t *tripwire) refused() bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.stopped {
		return false
	}
	now := t.now()
	keep := t.times[:0]
	for _, at := range t.times {
		if now.Sub(at) < tripwireWindow {
			keep = append(keep, at)
		}
	}
	t.times = append(keep, now)
	t.stopped = len(t.times) >= t.max
	return t.stopped
}

func (t *tripwire) isStopped() bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.stopped
}

func stoppedHint(agent, skill string, maxRefusals int) string {
	if agent == "" {
		agent = "this agent"
	}
	if skill == "" {
		skill = "this Skill"
	}
	return fmt.Sprintf("Blocked by BAIRAVS: %s made %d calls that were refused within %s, so it's cut off from %s. A person has to look at it, then restart it (bairav agent suspend and resume).",
		agent, maxRefusals, tripwireWindow, skill)
}
