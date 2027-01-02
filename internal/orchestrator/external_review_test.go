package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/ibrahiem9/software-factory/internal/safety"
)

type fakeExternalReviewStore struct {
	calls    int
	taskID   uuid.UUID
	actor    string
	feedback ExternalReviewFeedback
	jobID    uuid.UUID
	round    int
	err      error
}

func (f *fakeExternalReviewStore) EnqueueExternalReviewFix(_ context.Context, taskID uuid.UUID, actor string, feedback ExternalReviewFeedback) (uuid.UUID, int, error) {
	f.calls++
	f.taskID, f.actor, f.feedback = taskID, actor, feedback
	return f.jobID, f.round, f.err
}

const (
	externalReviewToken = "review-secret"
	externalReviewActor = "supervisor"
)

var externalReviewTaskID = uuid.MustParse("0190a5b0-0000-7000-8000-000000000001")

func externalReviewRequest(taskID, body, auth string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/factory/tasks/"+taskID+"/review-feedback", strings.NewReader(body))
	if auth != "" {
		r.Header.Set("Authorization", auth)
	}
	return r
}

func postExternalReview(t *testing.T, h http.Handler, taskID, body, auth string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, externalReviewRequest(taskID, body, auth))
	return w
}

func externalReviewHandler(store ExternalReviewStore) http.Handler {
	return (&Server{ExternalReview: ExternalReviewHandler{
		Store: store,
		Token: externalReviewToken,
		Actor: externalReviewActor,
	}}).Handler()
}

func TestExternalReviewFeedbackBoundary(t *testing.T) {
	validBody := `{"summary":"fix the bug","findings":[{"severity":"high","body":"nil pointer","path":"main.go","line":3}]}`
	tooMany := strings.Repeat(`{"severity":"low","body":"b"},`, maxExternalReviewFindings) + `{"severity":"low","body":"b"}`

	for _, tc := range []struct {
		name  string
		token string
		actor string
		store ExternalReviewStore
		task  string
		auth  string
		body  string
		code  int
	}{
		{"unavailable without token", "", externalReviewActor, &fakeExternalReviewStore{}, externalReviewTaskID.String(), "Bearer " + externalReviewToken, validBody, http.StatusServiceUnavailable},
		{"unavailable without actor", externalReviewToken, " ", &fakeExternalReviewStore{}, externalReviewTaskID.String(), "Bearer " + externalReviewToken, validBody, http.StatusServiceUnavailable},
		{"unavailable without store", externalReviewToken, externalReviewActor, nil, externalReviewTaskID.String(), "Bearer " + externalReviewToken, validBody, http.StatusServiceUnavailable},
		{"unauthenticated", externalReviewToken, externalReviewActor, &fakeExternalReviewStore{}, externalReviewTaskID.String(), "", validBody, http.StatusUnauthorized},
		{"wrong token", externalReviewToken, externalReviewActor, &fakeExternalReviewStore{}, externalReviewTaskID.String(), "Bearer wrong", validBody, http.StatusUnauthorized},
		{"invalid task id", externalReviewToken, externalReviewActor, &fakeExternalReviewStore{}, "not-a-uuid", "Bearer " + externalReviewToken, validBody, http.StatusBadRequest},
		{"malformed JSON", externalReviewToken, externalReviewActor, &fakeExternalReviewStore{}, externalReviewTaskID.String(), "Bearer " + externalReviewToken, `{`, http.StatusBadRequest},
		{"unknown field", externalReviewToken, externalReviewActor, &fakeExternalReviewStore{}, externalReviewTaskID.String(), "Bearer " + externalReviewToken, `{"summary":"x","unexpected":true}`, http.StatusBadRequest},
		{"trailing JSON", externalReviewToken, externalReviewActor, &fakeExternalReviewStore{}, externalReviewTaskID.String(), "Bearer " + externalReviewToken, `{"summary":"x"} {}`, http.StatusBadRequest},
		{"empty summary", externalReviewToken, externalReviewActor, &fakeExternalReviewStore{}, externalReviewTaskID.String(), "Bearer " + externalReviewToken, `{"summary":"   "}`, http.StatusBadRequest},
		{"oversized summary", externalReviewToken, externalReviewActor, &fakeExternalReviewStore{}, externalReviewTaskID.String(), "Bearer " + externalReviewToken, `{"summary":"` + strings.Repeat("x", maxExternalReviewSummary+1) + `"}`, http.StatusBadRequest},
		{"invalid severity", externalReviewToken, externalReviewActor, &fakeExternalReviewStore{}, externalReviewTaskID.String(), "Bearer " + externalReviewToken, `{"summary":"x","findings":[{"severity":"urgent","body":"b"}]}`, http.StatusBadRequest},
		{"missing body", externalReviewToken, externalReviewActor, &fakeExternalReviewStore{}, externalReviewTaskID.String(), "Bearer " + externalReviewToken, `{"summary":"x","findings":[{"severity":"low","body":" "}]}`, http.StatusBadRequest},
		{"invalid line", externalReviewToken, externalReviewActor, &fakeExternalReviewStore{}, externalReviewTaskID.String(), "Bearer " + externalReviewToken, `{"summary":"x","findings":[{"severity":"low","body":"b","line":0}]}`, http.StatusBadRequest},
		{"too many findings", externalReviewToken, externalReviewActor, &fakeExternalReviewStore{}, externalReviewTaskID.String(), "Bearer " + externalReviewToken, `{"summary":"x","findings":[` + tooMany + `]}`, http.StatusBadRequest},
		{"accepted", externalReviewToken, externalReviewActor, &fakeExternalReviewStore{jobID: externalReviewTaskID, round: 1}, externalReviewTaskID.String(), "Bearer " + externalReviewToken, validBody, http.StatusAccepted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := (&Server{ExternalReview: ExternalReviewHandler{Store: tc.store, Token: tc.token, Actor: tc.actor}}).Handler()
			w := postExternalReview(t, h, tc.task, tc.body, tc.auth)
			if w.Code != tc.code {
				t.Fatalf("status=%d want %d body=%s", w.Code, tc.code, w.Body.String())
			}
			if got := w.Header().Get("Cache-Control"); got != "no-store" {
				t.Errorf("Cache-Control=%q, want no-store", got)
			}
		})
	}
}

func TestExternalReviewFeedbackAcceptedEnqueuesCorrection(t *testing.T) {
	jobID := uuid.MustParse("0190a5b0-0000-7000-8000-000000000002")
	store := &fakeExternalReviewStore{jobID: jobID, round: 2}
	h := externalReviewHandler(store)
	body := `{"summary":"fix the bug","findings":[{"severity":"high","body":"nil pointer","path":"main.go","line":3,"evidence":"test output"}]}`

	w := postExternalReview(t, h, externalReviewTaskID.String(), body, "Bearer "+externalReviewToken)
	if w.Code != http.StatusAccepted {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type=%q, want application/json", ct)
	}
	var got struct {
		Enqueued        bool   `json:"enqueued"`
		JobID           string `json:"job_id"`
		CorrectionRound int    `json:"correction_round"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode response: %v (%s)", err, w.Body.String())
	}
	if !got.Enqueued || got.JobID != jobID.String() || got.CorrectionRound != 2 {
		t.Fatalf("response=%+v, want enqueued job %s round 2", got, jobID)
	}
	if store.calls != 1 {
		t.Fatalf("store calls=%d, want 1", store.calls)
	}
	if store.taskID != externalReviewTaskID || store.actor != externalReviewActor {
		t.Errorf("store args task=%s actor=%s", store.taskID, store.actor)
	}
	if store.feedback.Summary != "fix the bug" || len(store.feedback.Findings) != 1 {
		t.Errorf("feedback=%+v", store.feedback)
	}
	finding := store.feedback.Findings[0]
	if finding.Severity != "high" || finding.Path != "main.go" || finding.Line == nil || *finding.Line != 3 {
		t.Errorf("finding=%+v", finding)
	}
}

func TestExternalReviewFeedbackErrorMapping(t *testing.T) {
	body := `{"summary":"fix the bug"}`
	for _, tc := range []struct {
		name string
		err  error
		code int
	}{
		{"task not found", ErrTaskNotFound, http.StatusNotFound},
		{"task not in progress", ErrTaskNotInProgress, http.StatusConflict},
		{"correction budget exhausted", ErrCorrectionBudgetExhausted, http.StatusConflict},
		{"fleet stopped", safety.ErrStopped, http.StatusConflict},
		{"stale epoch", safety.ErrEpoch, http.StatusConflict},
		{"unexpected failure", errors.New("database down"), http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &fakeExternalReviewStore{err: tc.err}
			w := postExternalReview(t, externalReviewHandler(store), externalReviewTaskID.String(), body, "Bearer "+externalReviewToken)
			if w.Code != tc.code {
				t.Fatalf("status=%d want %d body=%s", w.Code, tc.code, w.Body.String())
			}
			if store.calls != 1 {
				t.Errorf("store calls=%d, want 1", store.calls)
			}
		})
	}
}

func TestExternalReviewRouteUnavailableWhenUnwired(t *testing.T) {
	h := (&Server{}).Handler()
	w := postExternalReview(t, h, externalReviewTaskID.String(), `{"summary":"x"}`, "Bearer "+externalReviewToken)
	if w.Code != http.StatusNotFound {
		t.Fatalf("status=%d, want 404 when ExternalReview is nil", w.Code)
	}
}
