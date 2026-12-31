package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCapture_RoundTrip(t *testing.T) {
	dir := t.TempDir()
	s := &captureServer{path: filepath.Join(dir, "captured.json")}
	body := `{"action":"label_updated","issue":{"number":1}}`

	// POST /capture persists the raw bytes.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/capture", strings.NewReader(body))
	req.Header.Set("X-Gitea-Event", "issues")
	s.handleCapture(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("capture status = %d, want 204", rec.Code)
	}
	got, err := os.ReadFile(s.path)
	if err != nil {
		t.Fatalf("read persisted: %v", err)
	}
	if string(got) != body {
		t.Errorf("persisted = %q, want %q", got, body)
	}

	// GET /captured serves the same bytes back.
	rec2 := httptest.NewRecorder()
	s.handleCaptured(rec2, httptest.NewRequest(http.MethodGet, "/captured", nil))
	if rec2.Code != http.StatusOK {
		t.Fatalf("captured status = %d, want 200", rec2.Code)
	}
	served, _ := io.ReadAll(rec2.Result().Body)
	if string(served) != body {
		t.Errorf("served = %q, want %q", served, body)
	}
}

func TestCapture_GETBeforeCaptureIs404(t *testing.T) {
	s := &captureServer{path: filepath.Join(t.TempDir(), "nope.json")}
	rec := httptest.NewRecorder()
	s.handleCaptured(rec, httptest.NewRequest(http.MethodGet, "/captured", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404 before any capture", rec.Code)
	}
}

func TestCapture_RejectsGET(t *testing.T) {
	s := &captureServer{path: filepath.Join(t.TempDir(), "c.json")}
	rec := httptest.NewRecorder()
	s.handleCapture(rec, httptest.NewRequest(http.MethodGet, "/capture", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("status = %d, want 405 for GET on /capture", rec.Code)
	}
}
