package reviewarchive

import (
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/google/uuid"
	"github.com/ibrahiem9/software-factory-public/internal/reviewpolicy"
	"github.com/ibrahiem9/software-factory-public/internal/safety"
)

type Handler struct {
	Service *Service
	Token   string
}

func (h Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if h.Service == nil || h.Token == "" {
		http.Error(w, "review archive unavailable", 503)
		return
	}
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+h.Token)) != 1 {
		http.Error(w, "unauthorized", 401)
		return
	}
	if inspection := r.PathValue("inspection"); inspection != "" && inspection != "live" {
		http.NotFound(w, r)
		return
	}
	run, err := uuid.Parse(r.PathValue("run"))
	if err != nil || run == uuid.Nil {
		http.Error(w, "invalid run ID", 400)
		return
	}
	id, err := uuid.Parse(r.PathValue("submission"))
	if err != nil || id == uuid.Nil {
		http.Error(w, "invalid submission ID", 400)
		return
	}
	var rec any
	switch r.Method {
	case http.MethodPost:
		var packet reviewpolicy.Packet
		if err = reviewpolicy.DecodeJSON(http.MaxBytesReader(w, r.Body, reviewpolicy.MaxJSONBytes), &packet); err != nil {
			http.Error(w, "invalid evidence JSON", 400)
			return
		}
		rec, err = h.Service.Submit(r.Context(), run, id, packet)
	case http.MethodGet:
		if r.PathValue("inspection") == "live" {
			rec, err = h.Service.InspectLive(r.Context(), run, id)
		} else {
			rec, err = h.Service.Get(r.Context(), run, id)
		}
	default:
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "method not allowed", 405)
		return
	}
	if err != nil {
		code := 503
		message := "review archive unavailable"
		switch {
		case errors.Is(err, ErrInvalid):
			code = 400
			message = err.Error()
		case errors.Is(err, ErrConflict):
			code = 409
			message = err.Error()
		case errors.Is(err, sql.ErrNoRows):
			code = 404
			message = "review evidence or run not found"
		case errors.Is(err, safety.ErrStopped):
			code = 409
			message = "fleet stopped"
		}
		http.Error(w, message, code)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(rec)
}

// LoadPolicy shares the CLI's bounded strict decoding. No request can select a
// policy file; the orchestrator calls this once with an operator-configured path.
func LoadPolicy(r io.Reader) (reviewpolicy.Policy, error) {
	var p reviewpolicy.Policy
	if err := reviewpolicy.DecodeJSON(r, &p); err != nil {
		return p, err
	}
	_, err := reviewpolicy.PolicyDigest(p)
	return p, err
}
