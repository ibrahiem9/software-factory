// Unit tests for the claudestream parser. They run under the default
// `go test ./...` (no build tags) and lean on the sanitized captured baseline
// (fixtures > mocks, AGENTS.md): every line of baseline.jsonl must parse, and
// the accessors must read the cost/rate-limit fields the worker depends on.
package claudestream_test

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ibrahiem9/software-factory-public/internal/claudestream"
)

const fixturePath = "../../local/fixtures/claude-stream/baseline.jsonl"

// nonBlankLines returns the JSONL lines of the baseline fixture.
func baselineLines(t *testing.T) [][]byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Clean(fixturePath))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	var out [][]byte
	for _, ln := range bytes.Split(data, []byte("\n")) {
		if len(bytes.TrimSpace(ln)) > 0 {
			out = append(out, ln)
		}
	}
	if len(out) == 0 {
		t.Fatal("fixture has no lines")
	}
	return out
}

// knownTypes is the set of top-level event types the parser recognizes. A
// re-captured baseline may add lines (e.g. a `user` event or extra turns) but
// every line should still be a known type.
var knownTypes = map[string]bool{
	"rate_limit_event": true, "system": true, "assistant": true,
	"user": true, "result": true,
}

// TestParseLine_Baseline parses every line of the sanitized baseline without
// error (the core acceptance criterion) and checks the invariants that hold
// regardless of how the fixture is later re-captured: a single consistent
// session_id, every type recognized, and the canonical session bookends
// (rate_limit_event + system/init + result) present. It deliberately does NOT
// hard-assert the exact line count or order, so enriching the fixture (the
// fixtures-first way to grow coverage) doesn't break the test.
func TestParseLine_Baseline(t *testing.T) {
	lines := baselineLines(t)

	seen := map[string]claudestream.Event{}
	var sessionID string
	for i, ln := range lines {
		ev, err := claudestream.ParseLine(ln)
		if err != nil {
			t.Fatalf("line %d: ParseLine: %v", i+1, err)
		}
		if !knownTypes[ev.Type] {
			t.Errorf("line %d: unrecognized Type %q", i+1, ev.Type)
		}
		if ev.SessionID() == "" {
			t.Errorf("line %d (%s): empty SessionID", i+1, ev.Type)
		}
		if sessionID == "" {
			sessionID = ev.SessionID()
		} else if ev.SessionID() != sessionID {
			t.Errorf("line %d: SessionID = %q, want consistent %q", i+1, ev.SessionID(), sessionID)
		}
		if len(ev.Raw) == 0 {
			t.Errorf("line %d (%s): Raw not preserved", i+1, ev.Type)
		}
		seen[ev.Type] = ev
	}

	for _, want := range []string{"rate_limit_event", "system", "result"} {
		if _, ok := seen[want]; !ok {
			t.Errorf("baseline missing expected %q event", want)
		}
	}
	// Subtypes we rely on downstream, looked up by type (order-independent).
	if sys := seen["system"]; sys.Subtype != "init" {
		t.Errorf("system Subtype = %q, want init", sys.Subtype)
	}
	if res := seen["result"]; res.Subtype != "success" {
		t.Errorf("result Subtype = %q, want success", res.Subtype)
	}
}

// TestParseLine_PayloadShape spot-checks that each recognized type populates
// exactly its own payload pointer (and only that one).
func TestParseLine_PayloadShape(t *testing.T) {
	lines := baselineLines(t)
	rl, _ := claudestream.ParseLine(lines[0])
	if rl.RateLimit == nil || rl.System != nil || rl.Message != nil || rl.Result != nil {
		t.Errorf("rate_limit_event: unexpected payload set: %+v", rl)
	}
	sys, _ := claudestream.ParseLine(lines[1])
	if sys.System == nil || sys.RateLimit != nil || sys.Message != nil || sys.Result != nil {
		t.Errorf("system: unexpected payload set")
	}
	if sys.System.Model == "" || sys.System.ClaudeCodeVersion == "" || len(sys.System.Tools) == 0 {
		t.Errorf("system payload under-decoded: %+v", sys.System)
	}
	asst, _ := claudestream.ParseLine(lines[2])
	if asst.Message == nil || asst.Result != nil {
		t.Errorf("assistant: unexpected payload set")
	}
	if asst.Message.Model == "" || len(asst.Message.Content) == 0 {
		t.Errorf("assistant message under-decoded: %+v", asst.Message)
	}
	if got := asst.Message.Content[0]; got.Type != "text" || got.Text != "pong" || len(got.Raw) == 0 {
		t.Errorf("content block = %+v, want text/pong with Raw preserved", got)
	}
}

// TestAccessors covers the four required helper accessors against the baseline.
func TestAccessors(t *testing.T) {
	lines := baselineLines(t)

	// RateLimitStatus — set on the rate_limit_event, absent elsewhere.
	rl, _ := claudestream.ParseLine(lines[0])
	if status, ok := rl.RateLimitStatus(); !ok || status != "allowed" {
		t.Errorf("RateLimitStatus() = (%q, %v), want (allowed, true)", status, ok)
	}
	res, _ := claudestream.ParseLine(lines[3])
	if _, ok := res.RateLimitStatus(); ok {
		t.Errorf("result RateLimitStatus() ok = true, want false")
	}

	// ModelUsage — only on result; carries per-model cost truth.
	mu, ok := res.ModelUsage()
	if !ok {
		t.Fatal("result ModelUsage() ok = false, want true")
	}
	opus, found := mu["claude-opus-4-7[1m]"]
	if !found {
		t.Fatalf("modelUsage missing opus entry; got keys %v", keys(mu))
	}
	if opus.CostUSD == 0 || opus.ContextWindow != 1_000_000 {
		t.Errorf("opus ModelUsage = %+v, want non-zero cost and 1M context", opus)
	}
	if _, ok := mu["claude-haiku-4-5-20251001"]; !ok {
		t.Errorf("modelUsage missing internal-Haiku entry (auto-captured spend)")
	}
	if _, ok := rl.ModelUsage(); ok {
		t.Errorf("rate_limit_event ModelUsage() ok = true, want false")
	}

	// Usage — result.usage (with iterations) and assistant message.usage.
	u, ok := res.Usage()
	if !ok || len(u.Iterations) == 0 {
		t.Errorf("result Usage() = (%v, %v), want non-nil with iterations", u, ok)
	}
	asst, _ := claudestream.ParseLine(lines[2])
	au, ok := asst.Usage()
	if !ok || au.CacheReadInputTokens == 0 {
		t.Errorf("assistant Usage() = (%v, %v), want message.usage with cache reads", au, ok)
	}
}

// TestScan walks the whole stream through the Decoder-based helper.
func TestScan(t *testing.T) {
	data, err := os.ReadFile(filepath.Clean(fixturePath))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	var types []string
	if err := claudestream.Scan(bytes.NewReader(data), func(ev claudestream.Event) error {
		types = append(types, ev.Type)
		return nil
	}); err != nil {
		t.Fatalf("Scan: %v", err)
	}
	want := []string{"rate_limit_event", "system", "assistant", "result"}
	if strings.Join(types, ",") != strings.Join(want, ",") {
		t.Errorf("Scan types = %v, want %v", types, want)
	}
}

// TestToleration asserts the two graceful-degradation requirements: unknown
// top-level fields on a known type don't error and survive in Raw, and an
// unknown event type parses to a typed-but-payloadless Event.
func TestToleration(t *testing.T) {
	// Unknown field on a known (result) type.
	withExtra := []byte(`{"type":"result","subtype":"success","total_cost_usd":0.5,"brand_new_field":{"x":1},"session_id":"s1"}`)
	ev, err := claudestream.ParseLine(withExtra)
	if err != nil {
		t.Fatalf("unknown field should not error: %v", err)
	}
	if ev.Result == nil || ev.Result.TotalCostUSD != 0.5 {
		t.Errorf("known fields lost: %+v", ev.Result)
	}
	if !bytes.Contains(ev.Raw, []byte("brand_new_field")) {
		t.Errorf("unknown field not preserved in Raw: %s", ev.Raw)
	}

	// Error result with api_error_status as a NUMBER (the real claude shape on a
	// 401/429/529). Regression: the field was typed *string and crashed the live
	// worker's stream parse ("cannot unmarshal number into ... of type string").
	apiErr := []byte(`{"type":"result","subtype":"success","is_error":true,"api_error_status":401,"result":"Invalid API key","session_id":"s3"}`)
	ev3, err := claudestream.ParseLine(apiErr)
	if err != nil {
		t.Fatalf("numeric api_error_status should parse: %v", err)
	}
	if ev3.Result == nil || !ev3.Result.IsError || string(ev3.Result.APIErrorStatus) != "401" {
		t.Errorf("api_error_status not preserved as 401: %+v", ev3.Result)
	}
	// String form (older claude) must also parse without error.
	strForm := []byte(`{"type":"result","subtype":"success","is_error":true,"api_error_status":"overloaded","session_id":"s4"}`)
	if _, err := claudestream.ParseLine(strForm); err != nil {
		t.Fatalf("string api_error_status should also parse: %v", err)
	}

	// Unknown event type: no error, no payload, Raw + header intact.
	unknown := []byte(`{"type":"telemetry_event","session_id":"s2","uuid":"u2","blob":[1,2,3]}`)
	ev2, err := claudestream.ParseLine(unknown)
	if err != nil {
		t.Fatalf("unknown type should not error: %v", err)
	}
	if ev2.Type != "telemetry_event" || ev2.SessionID() != "s2" || ev2.UUID() != "u2" {
		t.Errorf("unknown-type header wrong: %+v", ev2)
	}
	if ev2.RateLimit != nil || ev2.System != nil || ev2.Message != nil || ev2.Result != nil {
		t.Errorf("unknown type should have no typed payload")
	}
	if !bytes.Contains(ev2.Raw, []byte("blob")) {
		t.Errorf("unknown-type body not preserved in Raw")
	}
}

// TestParseLine_Errors covers the two error paths: malformed JSON and a line
// with no top-level "type".
func TestParseLine_Errors(t *testing.T) {
	cases := map[string][]byte{
		"malformed json": []byte(`{"type":"result"`),
		"missing type":   []byte(`{"session_id":"s1","subtype":"init"}`),
		"empty line":     []byte(``),
	}
	for name, in := range cases {
		if _, err := claudestream.ParseLine(in); err == nil {
			t.Errorf("%s: ParseLine error = nil, want non-nil", name)
		}
	}
}

// TestRawOwnsBytes guards the buffer-copy in ParseLine: mutating the caller's
// slice after parsing must not corrupt Event.Raw (the Scan/decoder path reuses
// buffers underneath).
func TestRawOwnsBytes(t *testing.T) {
	line := []byte(`{"type":"user","session_id":"s1"}`)
	ev, err := claudestream.ParseLine(line)
	if err != nil {
		t.Fatalf("ParseLine: %v", err)
	}
	snapshot := string(ev.Raw)
	for i := range line {
		line[i] = 'X'
	}
	if string(ev.Raw) != snapshot {
		t.Errorf("Raw aliases caller buffer: got %q after mutation, want %q", ev.Raw, snapshot)
	}
}

func keys(m map[string]claudestream.ModelUsage) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// TestContentBlock_RawPreservedOnToolUse exercises ContentBlock.UnmarshalJSON's
// reason for existing: a non-text block (tool_use) decodes its Type while
// keeping the verbatim block in Raw so callers can recover fields the package
// does not model. The baseline has only a text block, so this uses a synthetic
// assistant message.
func TestContentBlock_RawPreservedOnToolUse(t *testing.T) {
	line := []byte(`{"type":"assistant","session_id":"s1","message":{"model":"claude-opus-4-7","role":"assistant","content":[` +
		`{"type":"text","text":"calling a tool"},` +
		`{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"ls"}}` +
		`]}}`)
	ev, err := claudestream.ParseLine(line)
	if err != nil {
		t.Fatalf("ParseLine: %v", err)
	}
	if ev.Message == nil || len(ev.Message.Content) != 2 {
		t.Fatalf("expected 2 content blocks, got %+v", ev.Message)
	}
	text, tool := ev.Message.Content[0], ev.Message.Content[1]
	if text.Type != "text" || text.Text != "calling a tool" {
		t.Errorf("text block = %+v", text)
	}
	if tool.Type != "tool_use" {
		t.Errorf("tool block Type = %q, want tool_use", tool.Type)
	}
	if tool.Text != "" {
		t.Errorf("tool block Text = %q, want empty (block has no text key)", tool.Text)
	}
	// The unmodeled fields (id, name, input) must survive verbatim in Raw.
	for _, want := range []string{"toolu_1", "Bash", "command"} {
		if !bytes.Contains(tool.Raw, []byte(want)) {
			t.Errorf("tool_use Raw missing %q: %s", want, tool.Raw)
		}
	}
}

// TestParseLine_UserEvent confirms a user event parses to a typed-but-
// payloadless Event (log-only in Phase A).
func TestParseLine_UserEvent(t *testing.T) {
	ev, err := claudestream.ParseLine([]byte(`{"type":"user","session_id":"s1","message":{"role":"user","content":[]}}`))
	if err != nil {
		t.Fatalf("ParseLine: %v", err)
	}
	if ev.Type != "user" {
		t.Errorf("Type = %q, want user", ev.Type)
	}
	if ev.RateLimit != nil || ev.System != nil || ev.Message != nil || ev.Result != nil {
		t.Errorf("user event should carry no typed payload, got %+v", ev)
	}
	if ev.SessionID() != "s1" {
		t.Errorf("SessionID = %q, want s1", ev.SessionID())
	}
}

// TestScan_StopsOnParseError asserts Scan surfaces a malformed line mid-stream
// (the resilience case the package emphasizes) rather than silently skipping it.
func TestScan_StopsOnParseError(t *testing.T) {
	stream := `{"type":"system","subtype":"init","session_id":"s1"}` + "\n" +
		`{"session_id":"s1","no_type":true}` + "\n" + // missing top-level "type"
		`{"type":"result","session_id":"s1"}`
	var seen int
	err := claudestream.Scan(strings.NewReader(stream), func(claudestream.Event) error {
		seen++
		return nil
	})
	if err == nil {
		t.Fatal("Scan error = nil, want a parse error on the type-less line")
	}
	if seen != 1 {
		t.Errorf("fn called %d times, want 1 (stop at the bad line)", seen)
	}
}

// TestScan_PropagatesCallbackError asserts an error returned by fn stops the
// scan and is propagated to the caller.
func TestScan_PropagatesCallbackError(t *testing.T) {
	data, err := os.ReadFile(filepath.Clean(fixturePath))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	sentinel := errors.New("stop here")
	var seen int
	got := claudestream.Scan(bytes.NewReader(data), func(claudestream.Event) error {
		seen++
		return sentinel
	})
	if !errors.Is(got, sentinel) {
		t.Errorf("Scan error = %v, want sentinel", got)
	}
	if seen != 1 {
		t.Errorf("fn called %d times, want 1 (stop on first fn error)", seen)
	}
}

// TestScan_TruncatedTailIsClean asserts a truncated final object (e.g. a
// SIGTERM'd subprocess cut off mid-line) is treated as a clean end: every
// complete event before the cut is delivered and Scan returns nil.
func TestScan_TruncatedTailIsClean(t *testing.T) {
	stream := `{"type":"system","subtype":"init","session_id":"s1"}` + "\n" +
		`{"type":"assistant","session_id":"s1","message":{"role":"ass` // truncated mid-object
	var types []string
	if err := claudestream.Scan(strings.NewReader(stream), func(ev claudestream.Event) error {
		types = append(types, ev.Type)
		return nil
	}); err != nil {
		t.Fatalf("Scan on truncated tail = %v, want nil", err)
	}
	if len(types) != 1 || types[0] != "system" {
		t.Errorf("delivered types = %v, want [system] (complete events before the cut)", types)
	}
}
