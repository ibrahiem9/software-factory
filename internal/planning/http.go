package planning

import (
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/google/uuid"
)

type Handler struct {
	Service *Service
	Token   string
}

func (h Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h.Service == nil || h.Token == "" {
		http.Error(w, "factory planning unavailable", 503)
		return
	}
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+h.Token)) != 1 {
		http.Error(w, "unauthorized", 401)
		return
	}
	id, err := uuid.Parse(r.PathValue("run"))
	if err != nil {
		http.Error(w, "invalid run ID", 400)
		return
	}
	var rec Record
	if r.Method == http.MethodGet {
		rec, err = h.Service.Get(r.Context(), id)
	} else {
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		var req struct {
			Plan     Plan   `json:"plan"`
			Digest   string `json:"digest"`
			State    string `json:"state"`
			Evidence string `json:"evidence"`
			Merged   bool   `json:"merged"`
			Verified bool   `json:"verified"`
		}
		d := json.NewDecoder(r.Body)
		d.DisallowUnknownFields()
		if err = d.Decode(&req); err != nil {
			http.Error(w, "invalid JSON body", 400)
			return
		}
		if err = d.Decode(new(any)); !errors.Is(err, io.EOF) {
			http.Error(w, "trailing JSON", 400)
			return
		}
		switch r.PathValue("action") {
		case "plan":
			rec, err = h.Service.Propose(r.Context(), id, req.Plan)
		case "approve":
			rec, err = h.Service.Approve(r.Context(), id, req.Digest)
		case "publish":
			rec, err = h.Service.Publish(r.Context(), id, req.Digest)
		case "smoke-schedule":
			rec, err = h.Service.ScheduleSmoke(r.Context(), id, req.Digest)
		case "outcome":
			rec, err = h.Service.Outcome(r.Context(), id, req.Digest, r.PathValue("issue"), req.State, req.Evidence, req.Merged, req.Verified)
		default:
			http.NotFound(w, r)
			return
		}
	}
	if err != nil {
		code := 503
		switch {
		case errors.Is(err, ErrInvalid):
			code = 400
		case errors.Is(err, ErrApproval):
			code = 403
		case errors.Is(err, ErrConflict):
			code = 409
		case errors.Is(err, sql.ErrNoRows):
			code = 404
		}
		http.Error(w, err.Error(), code)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(rec)
}
