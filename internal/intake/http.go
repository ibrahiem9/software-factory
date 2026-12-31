package intake

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
)

type Handler struct {
	Service *Service
	Token   string
}

// POST /factory/intakes accepts multipart fields manifest (YAML) and artifact.
// This operator-only endpoint must have an independently configured token.
func (h Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h.Service == nil || h.Token == "" {
		http.Error(w, "factory intake unavailable", http.StatusServiceUnavailable)
		return
	}
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+h.Token)) != 1 {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 34<<20)
	if err := r.ParseMultipartForm(34 << 20); err != nil {
		http.Error(w, "invalid multipart body", http.StatusBadRequest)
		return
	}
	readFile := func(name string, limit int64) ([]byte, error) {
		f, _, err := r.FormFile(name)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		return io.ReadAll(io.LimitReader(f, limit+1))
	}
	manifest, err := readFile("manifest", 1<<20)
	if err != nil {
		http.Error(w, "manifest is required", http.StatusBadRequest)
		return
	}
	artifact, err := readFile("artifact", 32<<20)
	if err != nil {
		http.Error(w, "artifact is required", http.StatusBadRequest)
		return
	}
	approvedVersion, _ := strconv.Atoi(r.Header.Get("X-Factory-Approve-Version"))
	run, created, err := h.Service.Deliver(r.Context(), manifest, artifact, approvedVersion)
	if err != nil {
		status := http.StatusServiceUnavailable
		if errors.Is(err, ErrConflict) {
			status = http.StatusConflict
		} else if errors.Is(err, ErrApprovalRequired) {
			status = http.StatusForbidden
		} else if errors.Is(err, ErrInvalid) {
			status = http.StatusBadRequest
		}
		http.Error(w, err.Error(), status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"created": created, "run": run})
}
