// Package claudestream parses the JSONL event stream produced by
// `claude -p --output-format stream-json --verbose`.
//
// Event types observed in the sanitized baseline
// (local/fixtures/claude-stream/baseline.jsonl, claude-code v2.1.145):
//
//   - rate_limit_event: first event; carries rate_limit_info
//   - system / init:    session_id, model, tools, mcp_servers, etc.
//   - assistant:        wraps a full Anthropic-API `message` per turn
//   - user:             tool results inbound to the model
//   - result:           final event with modelUsage, iterations, total_cost_usd
//
// The parser must tolerate unknown top-level fields gracefully so the
// harness survives Claude Code stream-format additions: every parsed Event
// keeps the verbatim source line in Event.Raw, unknown JSON fields are
// ignored rather than rejected, and an unrecognized `type` yields a typed-but-
// payloadless Event (not an error).
//
// See master-plan.md §"Per-turn event loop (worker harness)" and TODO
// objective A9 (#26).
package claudestream

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// EventType is the set of top-level `type` values the harness acts on. Other
// values are parsed without error (see package doc) but have no typed payload.
type EventType string

const (
	EventRateLimit EventType = "rate_limit_event"
	EventSystem    EventType = "system"
	EventAssistant EventType = "assistant"
	EventUser      EventType = "user"
	EventResult    EventType = "result"
)

// Event is one decoded line of the stream. Type/Subtype and the common header
// (session_id, uuid) are always populated when present. Exactly one of the
// typed-payload pointers is non-nil for a recognized Type; all are nil for
// `user` (log-only in Phase A) and for unknown types. Raw holds the verbatim
// source line so callers can recover fields this package does not model.
type Event struct {
	Type    string          // top-level "type"
	Subtype string          // "subtype" if present (e.g. system/init, result/success)
	Raw     json.RawMessage // verbatim source line — preserves unmodeled fields

	RateLimit *RateLimitInfo    // non-nil iff Type == rate_limit_event
	System    *SystemInit       // non-nil iff Type == system
	Message   *AssistantMessage // non-nil iff Type == assistant
	Result    *Result           // non-nil iff Type == result

	sessionID string
	uuid      string
}

// RateLimitInfo is the rate_limit_event payload. The harness halts before
// doing work when Status != "allowed" (master-plan §"Per-turn event loop").
type RateLimitInfo struct {
	Status                string `json:"status"`
	ResetsAt              int64  `json:"resetsAt"`
	RateLimitType         string `json:"rateLimitType"`
	OverageStatus         string `json:"overageStatus"`
	OverageDisabledReason string `json:"overageDisabledReason"`
	IsUsingOverage        bool   `json:"isUsingOverage"`
}

// SystemInit is the system/init payload. We persist Model, ClaudeCodeVersion,
// and APIKeySource to the audit trail; the remaining init fields (mcp_servers,
// agents, skills, plugins, slash_commands, memory_paths, …) stay in Event.Raw.
type SystemInit struct {
	CWD               string   `json:"cwd"`
	Model             string   `json:"model"`
	PermissionMode    string   `json:"permissionMode"`
	APIKeySource      string   `json:"apiKeySource"`
	ClaudeCodeVersion string   `json:"claude_code_version"`
	Tools             []string `json:"tools"`
}

// AssistantMessage wraps the Anthropic-API message carried by an assistant
// event. In Phase A it drives inter-turn halt checks, not cost accounting —
// cost truth comes from the final result event (master-plan §"Cost tracking").
type AssistantMessage struct {
	Model      string         `json:"model"`
	ID         string         `json:"id"`
	Role       string         `json:"role"`
	Content    []ContentBlock `json:"content"`
	StopReason *string        `json:"stop_reason"` // null mid-stream
	Usage      *Usage         `json:"usage"`
}

// ContentBlock is one entry of an assistant message's content[]. Type and (for
// text blocks) Text are decoded; the verbatim block is kept in Raw so callers
// can handle tool_use / thinking / other block shapes without this package
// modeling them.
type ContentBlock struct {
	Type string          `json:"type"`
	Text string          `json:"text,omitempty"`
	Raw  json.RawMessage `json:"-"`
}

// UnmarshalJSON keeps the verbatim block in Raw while decoding the common
// Type/Text fields. The type alias drops ContentBlock's method set so the
// inner Unmarshal does not recurse.
func (c *ContentBlock) UnmarshalJSON(b []byte) error {
	c.Raw = append(c.Raw[:0], b...)
	type alias ContentBlock
	var a alias
	if err := json.Unmarshal(b, &a); err != nil {
		return err
	}
	c.Type, c.Text = a.Type, a.Text
	return nil
}

// Usage is the per-message (assistant) or per-session (result) token tally.
// Iterations is populated only on the result event's usage block.
type Usage struct {
	InputTokens              int            `json:"input_tokens"`
	OutputTokens             int            `json:"output_tokens"`
	CacheCreationInputTokens int            `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int            `json:"cache_read_input_tokens"`
	ServiceTier              string         `json:"service_tier,omitempty"`
	CacheCreation            *CacheCreation `json:"cache_creation,omitempty"`
	Iterations               []Iteration    `json:"iterations,omitempty"`
}

// CacheCreation breaks cache-creation tokens down by ephemeral TTL.
type CacheCreation struct {
	Ephemeral5mInputTokens int `json:"ephemeral_5m_input_tokens"`
	Ephemeral1hInputTokens int `json:"ephemeral_1h_input_tokens"`
}

// Iteration is one per-turn token breakdown from result.usage.iterations[].
// Persisted as JSON to session_usage.turn_breakdown_jsonb for later analysis;
// not used for budget enforcement in Phase A.
type Iteration struct {
	InputTokens              int            `json:"input_tokens"`
	OutputTokens             int            `json:"output_tokens"`
	CacheReadInputTokens     int            `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int            `json:"cache_creation_input_tokens"`
	CacheCreation            *CacheCreation `json:"cache_creation,omitempty"`
	Type                     string         `json:"type"`
}

// ModelUsage is one entry of result.modelUsage{<model>: …}. The harness writes
// one session_usage row per (session_id, model) pair using CostUSD directly —
// no client-side rate table. Note the camelCase JSON keys (distinct from the
// snake_case Usage block).
type ModelUsage struct {
	InputTokens              int     `json:"inputTokens"`
	OutputTokens             int     `json:"outputTokens"`
	CacheReadInputTokens     int     `json:"cacheReadInputTokens"`
	CacheCreationInputTokens int     `json:"cacheCreationInputTokens"`
	WebSearchRequests        int     `json:"webSearchRequests"`
	CostUSD                  float64 `json:"costUSD"`
	ContextWindow            int     `json:"contextWindow"`
	MaxOutputTokens          int     `json:"maxOutputTokens"`
}

// Result is the final event of a session. ModelUsage and Usage.Iterations are
// the cost-truth fields the worker persists at session end.
type Result struct {
	IsError bool `json:"is_error"`
	// APIErrorStatus is informational only and polymorphic across claude versions:
	// a number (HTTP status, e.g. 401/429/529) in current builds, a string in
	// older ones. RawMessage tolerates either so a stream parse never fails on it
	// (a *string typing crashed the live worker on a 401). Absent on success.
	APIErrorStatus json.RawMessage `json:"api_error_status"`

	DurationMS        int64                 `json:"duration_ms"`
	DurationAPIMS     int64                 `json:"duration_api_ms"`
	TTFTMS            int64                 `json:"ttft_ms"`
	NumTurns          int                   `json:"num_turns"`
	Result            string                `json:"result"`
	StopReason        string                `json:"stop_reason"`
	TotalCostUSD      float64               `json:"total_cost_usd"`
	TerminalReason    string                `json:"terminal_reason"`
	Usage             *Usage                `json:"usage"`
	ModelUsage        map[string]ModelUsage `json:"modelUsage"`
	PermissionDenials []json.RawMessage     `json:"permission_denials"`
}

// header is the minimal common shape decoded from every line first, so we know
// the type before committing to a payload struct.
type header struct {
	Type      string `json:"type"`
	Subtype   string `json:"subtype"`
	SessionID string `json:"session_id"`
	UUID      string `json:"uuid"`
}

// ParseLine decodes a single JSONL line into an Event. A missing top-level
// "type" or malformed JSON is an error; an unrecognized type is not (the Event
// carries Type, Subtype, Raw, and the common header, with nil payloads).
func ParseLine(line []byte) (Event, error) {
	var h header
	if err := json.Unmarshal(line, &h); err != nil {
		return Event{}, fmt.Errorf("claudestream: parse header: %w", err)
	}
	if h.Type == "" {
		return Event{}, fmt.Errorf("claudestream: missing top-level %q field", "type")
	}

	// Own the bytes: a streaming reader may reuse the line buffer underneath us.
	raw := make(json.RawMessage, len(line))
	copy(raw, line)

	ev := Event{
		Type:      h.Type,
		Subtype:   h.Subtype,
		Raw:       raw,
		sessionID: h.SessionID,
		uuid:      h.UUID,
	}

	switch EventType(h.Type) {
	case EventRateLimit:
		var p struct {
			RateLimitInfo *RateLimitInfo `json:"rate_limit_info"`
		}
		if err := json.Unmarshal(line, &p); err != nil {
			return Event{}, fmt.Errorf("claudestream: parse %s: %w", h.Type, err)
		}
		ev.RateLimit = p.RateLimitInfo
	case EventSystem:
		var p SystemInit
		if err := json.Unmarshal(line, &p); err != nil {
			return Event{}, fmt.Errorf("claudestream: parse %s: %w", h.Type, err)
		}
		ev.System = &p
	case EventAssistant:
		var p struct {
			Message *AssistantMessage `json:"message"`
		}
		if err := json.Unmarshal(line, &p); err != nil {
			return Event{}, fmt.Errorf("claudestream: parse %s: %w", h.Type, err)
		}
		ev.Message = p.Message
	case EventResult:
		var p Result
		if err := json.Unmarshal(line, &p); err != nil {
			return Event{}, fmt.Errorf("claudestream: parse %s: %w", h.Type, err)
		}
		ev.Result = &p
	case EventUser:
		// Tool results inbound to the model — log-only in Phase A, no payload.
	default:
		// Unknown type: tolerate. Type + Raw are set; payloads stay nil.
	}

	return ev, nil
}

// Scan reads a JSONL stream and calls fn for each parsed Event, in order. It
// uses a json.Decoder rather than a line scanner so there is no line-length
// cap (system/init lines carry the full tool/MCP/skill inventory). Scan stops
// and returns the first parse error, or the first error fn returns.
//
// A truncated final object (io.ErrUnexpectedEOF) is treated as a clean end of
// stream, not an error: the worker reads `claude`'s stdout live, and a
// cooperative-halt SIGTERM can cut the process off mid-line — every complete
// event delivered before the cut has already been handed to fn.
func Scan(r io.Reader, fn func(Event) error) error {
	dec := json.NewDecoder(r)
	for {
		var raw json.RawMessage
		err := dec.Decode(&raw)
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("claudestream: decode stream: %w", err)
		}
		ev, err := ParseLine(raw)
		if err != nil {
			return err
		}
		if err := fn(ev); err != nil {
			return err
		}
	}
}

// SessionID returns the top-level session_id, present on every event type.
func (e Event) SessionID() string { return e.sessionID }

// UUID returns the top-level event uuid.
func (e Event) UUID() string { return e.uuid }

// RateLimitStatus returns rate_limit_info.status and true for a rate_limit_event;
// ("", false) for any other event. The harness halts when status != "allowed".
func (e Event) RateLimitStatus() (string, bool) {
	if e.RateLimit == nil {
		return "", false
	}
	return e.RateLimit.Status, true
}

// Usage returns the event's token usage block: result.usage for a result
// event, message.usage for an assistant event, and (nil, false) otherwise.
func (e Event) Usage() (*Usage, bool) {
	switch {
	case e.Result != nil && e.Result.Usage != nil:
		return e.Result.Usage, true
	case e.Message != nil && e.Message.Usage != nil:
		return e.Message.Usage, true
	}
	return nil, false
}

// ModelUsage returns result.modelUsage and true for a result event with usage
// present; (nil, false) otherwise. This is the per-(session, model) cost-truth
// the worker writes to session_usage.
func (e Event) ModelUsage() (map[string]ModelUsage, bool) {
	if e.Result == nil || e.Result.ModelUsage == nil {
		return nil, false
	}
	return e.Result.ModelUsage, true
}
