package fakeslack

import (
	"fmt"
	"sync"
	"time"
)

// Message is one stored chat.postMessage, plus the approval bookkeeping the TUI
// needs. TaskID and Approval are lifted out of Slack's metadata.event_payload
// at store time so /api/messages can expose them flat (the smoke assertion does
// `select(.task_id == $task)`).
type Message struct {
	TS         string     `json:"ts"` // Slack-style message timestamp / id
	Channel    string     `json:"channel"`
	Text       string     `json:"text"`
	TaskID     string     `json:"task_id"`
	Approval   bool       `json:"approval"`           // requests an operator decision
	Kind       string     `json:"kind,omitempty"`     // approval decision shape: "" recovery, "pr_gate" PR-open (B5), "verify_gate" verify (H2)
	Resolved   bool       `json:"resolved"`           // an approval that has been decided
	Decision   string     `json:"decision,omitempty"` // resume | defer | cancel | approve | reject | verify | skip
	ReceivedAt time.Time  `json:"received_at"`
	DecidedAt  *time.Time `json:"decided_at,omitempty"`
}

// store is an in-memory message log. fake-Slack is a test substitute, so there
// is no persistence — restart clears it (local-setup-plan leaves persistence
// choice open; in-memory is the simplest correct choice for smoke runs).
type store struct {
	mu   sync.Mutex
	msgs []*Message
	seq  int64 // disambiguates timestamps minted within the same nanosecond
}

func newStore() *store { return &store{} }

// add records a message and returns the minted ts.
func (s *store) add(now time.Time, channel, text, taskID string, approval bool, kind string) *Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq++
	m := &Message{
		TS:         slackTS(now, s.seq),
		Channel:    channel,
		Text:       text,
		TaskID:     taskID,
		Approval:   approval,
		Kind:       kind,
		ReceivedAt: now,
	}
	s.msgs = append(s.msgs, m)
	return m
}

// list returns a snapshot copy of all messages in insertion order.
func (s *store) list() []Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Message, len(s.msgs))
	for i, m := range s.msgs {
		out[i] = *m
	}
	return out
}

// pending returns unresolved approval requests in insertion order.
func (s *store) pending() []Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Message
	for _, m := range s.msgs {
		if m.Approval && !m.Resolved {
			out = append(out, *m)
		}
	}
	return out
}

// resolve atomically claims the approval identified by ts: it marks the message
// resolved and returns a copy. It returns ok=false if the ts is unknown or was
// already resolved (so concurrent clicks can't both forward). On a downstream
// failure the caller reverts with unresolve.
func (s *store) resolve(ts, decision string, now time.Time) (Message, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, m := range s.msgs {
		if m.TS == ts {
			if m.Resolved {
				return *m, false
			}
			m.Resolved = true
			m.Decision = decision
			t := now
			m.DecidedAt = &t
			return *m, true
		}
	}
	return Message{}, false
}

// unresolve reverts a claim made by resolve — used when forwarding the decision
// to the orchestrator failed, so the approval returns to the pending list and
// the operator can retry from the TUI.
func (s *store) unresolve(ts string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, m := range s.msgs {
		if m.TS == ts {
			m.Resolved = false
			m.Decision = ""
			m.DecidedAt = nil
			return
		}
	}
}

// slackTS mimics Slack's "<seconds>.<fraction>" message timestamp. The sequence
// number is the fractional part (zero-padded to Slack's 6 digits, but not
// truncated) so the id is strictly monotonic and unique — it is the key resolve
// and the TUI use to look a message back up.
func slackTS(now time.Time, seq int64) string {
	return fmt.Sprintf("%d.%06d", now.Unix(), seq)
}
