package approvalchannel

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestNewBlankBaseURLIsNoop(t *testing.T) {
	if _, ok := New("", "", "").(Noop); !ok {
		t.Fatal("blank base URL should select Noop channel")
	}
	if err := (Noop{}).Post(context.Background(), Message{Text: "x"}); err != nil {
		t.Fatalf("noop post: %v", err)
	}
}

func TestSlackClientPostShape(t *testing.T) {
	var gotPath, gotAuth, gotCT string
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotCT = r.Header.Get("Content-Type")
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		_, _ = io.WriteString(w, `{"ok":true,"ts":"123.456"}`)
	}))
	defer srv.Close()

	ch := New(srv.URL, "xoxb-token", "default-chan")
	err := ch.Post(context.Background(), Message{Text: "hello", TaskID: "t-1", Approval: true})
	if err != nil {
		t.Fatalf("post: %v", err)
	}

	if gotPath != "/api/chat.postMessage" {
		t.Errorf("path = %q, want /api/chat.postMessage", gotPath)
	}
	if gotAuth != "Bearer xoxb-token" {
		t.Errorf("auth = %q, want Bearer xoxb-token", gotAuth)
	}
	if gotCT != "application/json" {
		t.Errorf("content-type = %q", gotCT)
	}
	if body["channel"] != "default-chan" {
		t.Errorf("channel = %v, want default-chan", body["channel"])
	}
	if body["text"] != "hello" {
		t.Errorf("text = %v", body["text"])
	}
	md, ok := body["metadata"].(map[string]any)
	if !ok {
		t.Fatalf("metadata missing: %v", body)
	}
	if md["event_type"] != "approval_request" {
		t.Errorf("event_type = %v, want approval_request", md["event_type"])
	}
	ep, _ := md["event_payload"].(map[string]any)
	if ep["task_id"] != "t-1" {
		t.Errorf("event_payload.task_id = %v, want t-1", ep["task_id"])
	}
	if ep["approval"] != true {
		t.Errorf("event_payload.approval = %v, want true", ep["approval"])
	}
}

// B5: a PR-gate approval rides its Kind in metadata.event_payload.kind so the
// TUI can pick the Approve/Reject buttons; a kindless message omits the key.
func TestSlackClientPostCarriesKind(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer srv.Close()

	ch := New(srv.URL, "", "c")
	if err := ch.Post(context.Background(), Message{Text: "PR held", TaskID: "t-1", Approval: true, Kind: KindPRGate}); err != nil {
		t.Fatalf("post: %v", err)
	}
	ep := body["metadata"].(map[string]any)["event_payload"].(map[string]any)
	if ep["kind"] != KindPRGate {
		t.Errorf("event_payload.kind = %v, want %q", ep["kind"], KindPRGate)
	}

	// A kindless approval omits the key entirely (no empty "kind":"").
	body = nil
	if err := ch.Post(context.Background(), Message{Text: "blocked", TaskID: "t-2", Approval: true}); err != nil {
		t.Fatalf("post: %v", err)
	}
	ep = body["metadata"].(map[string]any)["event_payload"].(map[string]any)
	if _, present := ep["kind"]; present {
		t.Errorf("event_payload.kind present on a kindless message: %v", ep)
	}
}

func TestSlackClientNonApprovalEventType(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer srv.Close()

	if err := New(srv.URL, "", "c").Post(context.Background(), Message{Text: "done", TaskID: "t"}); err != nil {
		t.Fatalf("post: %v", err)
	}
	md := body["metadata"].(map[string]any)
	if md["event_type"] != "task_notification" {
		t.Errorf("event_type = %v, want task_notification", md["event_type"])
	}
}

func TestSlackClientErrorAck(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"ok":false,"error":"channel_not_found"}`)
	}))
	defer srv.Close()

	err := New(srv.URL, "", "c").Post(context.Background(), Message{Text: "x"})
	if err == nil {
		t.Fatal("expected error on ok:false ack")
	}
}

func TestSlackClientNon200(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	if err := New(srv.URL, "", "c").Post(context.Background(), Message{Text: "x"}); err == nil {
		t.Fatal("expected error on HTTP 500")
	}
}
