// Command capture-shim is a throwaway webhook sink used during
// `bootstrap-gitea.sh` to capture one live Gitea `issues.labeled` payload.
//
// Gitea is pointed at POST /capture; the shim writes the raw request body to
// CAPTURE_PATH (a file on a PVC) so the bootstrap script can read it back and
// commit it as local/fixtures/gitea/issues-labeled.json. GET /captured serves
// the last captured body, and GET /healthz is the readiness probe.
//
// It is NOT part of the running system — the webhook is re-pointed at the real
// orchestrator once the fixture is captured. See local-setup-plan.md
// §"Gitea webhook fixture capture".
package main

import (
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"sync"
)

func main() {
	addr := envOr("CAPTURE_ADDR", ":9000")
	path := envOr("CAPTURE_PATH", "/data/captured.json")

	srv := &captureServer{path: path}

	mux := http.NewServeMux()
	mux.HandleFunc("/capture", srv.handleCapture)
	mux.HandleFunc("/captured", srv.handleCaptured)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	log.Printf("capture-shim listening on %s, writing to %s", addr, path)
	if err := http.ListenAndServe(addr, mux); err != nil {
		log.Fatalf("capture-shim: %v", err)
	}
}

type captureServer struct {
	path string
	mu   sync.Mutex
}

// handleCapture persists the raw request body. We deliberately store bytes
// verbatim (no re-marshalling) so the committed fixture is the exact wire
// shape Gitea sent — the normalizer in the orchestrator is written against it.
func (s *captureServer) handleCapture(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "read body: "+err.Error(), http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	err = os.WriteFile(s.path, body, 0o644)
	s.mu.Unlock()
	if err != nil {
		http.Error(w, "write: "+err.Error(), http.StatusInternalServerError)
		return
	}
	log.Printf("captured %d bytes (event=%q)", len(body), r.Header.Get("X-Gitea-Event"))
	w.WriteHeader(http.StatusNoContent)
}

// handleCaptured serves the last captured body back, so the bootstrap script
// can pull it without exec-ing into the pod or mounting the PVC elsewhere.
func (s *captureServer) handleCaptured(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	body, err := os.ReadFile(s.path)
	s.mu.Unlock()
	if errors.Is(err, os.ErrNotExist) {
		http.Error(w, "nothing captured yet", http.StatusNotFound)
		return
	}
	if err != nil {
		http.Error(w, "read: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
