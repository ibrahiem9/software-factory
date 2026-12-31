package safety

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"github.com/google/uuid"
	"io"
	"net/http"
	"strings"
)

type Handler struct {
	Controller                                   *Controller
	StopToken, ResumeToken, Actor, RecoveryActor string
}

func same(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }
func (h Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == "POST" && (r.URL.Path == "/capabilities/check" || r.URL.Path == "/capabilities/complete") {
		h.checkGrant(w, r)
		return
	}
	if h.Controller == nil || h.StopToken == "" || h.Actor == "" {
		http.Error(w, "fleet controls unavailable", 503)
		return
	}
	resolve := r.Method == "POST" && strings.HasPrefix(r.URL.Path, "/admin/dispatch-intents/") && strings.HasSuffix(r.URL.Path, "/resolve")
	resolvePod := r.Method == "POST" && strings.HasPrefix(r.URL.Path, "/admin/pod-terminations/") && strings.HasSuffix(r.URL.Path, "/resolve")
	resume := r.Method == "POST" && r.URL.Path == "/admin/resume"
	token, actor := h.StopToken, h.Actor
	if resume || resolve || resolvePod {
		token, actor = h.ResumeToken, h.RecoveryActor
		if token == "" || actor == "" || same(token, h.StopToken) {
			http.Error(w, "separate recovery authorization unavailable", 503)
			return
		}
	}
	if !same(r.Header.Get("Authorization"), "Bearer "+token) {
		http.Error(w, "unauthorized", 401)
		return
	}
	var s State
	var err error
	switch {
	case r.Method == "GET" && r.URL.Path == "/admin/stop":
		s, err = h.Controller.Reconcile(r.Context())
	case r.Method == "POST" && (r.URL.Path == "/admin/stop" || resume || resolve || resolvePod):
		var req struct {
			Reason              string `json:"reason"`
			RequestTerminated   bool   `json:"request_terminated"`
			ProcessesTerminated bool   `json:"processes_terminated"`
		}
		r.Body = http.MaxBytesReader(w, r.Body, 8192)
		d := json.NewDecoder(r.Body)
		d.DisallowUnknownFields()
		if err = d.Decode(&req); err != nil || !validActorReason(actor, req.Reason) {
			http.Error(w, "valid reason required", 400)
			return
		}
		if err = d.Decode(new(any)); !errors.Is(err, io.EOF) {
			http.Error(w, "trailing JSON", 400)
			return
		}
		if resolvePod {
			uid := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/admin/pod-terminations/"), "/resolve")
			if uid == "" || strings.Contains(uid, "/") || !req.ProcessesTerminated {
				http.Error(w, "exact Pod UID and processes_terminated attestation required", 400)
				return
			}
			s, err = h.Controller.ResolvePodTermination(r.Context(), uid, actor, req.Reason)
		} else if resolve {
			id, parseErr := uuid.Parse(strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/admin/dispatch-intents/"), "/resolve"))
			if parseErr != nil || !req.RequestTerminated {
				http.Error(w, "exact intent and request_terminated attestation required", 400)
				return
			}
			s, err = h.Controller.ResolveDispatch(r.Context(), id, actor, req.Reason)
		} else if resume {
			s, err = h.Controller.Resume(r.Context(), actor, req.Reason)
		} else {
			s, err = h.Controller.Stop(r.Context(), actor, req.Reason)
		}
	default:
		http.NotFound(w, r)
		return
	}
	if err != nil {
		code := 503
		if errors.Is(err, ErrRecovery) || errors.Is(err, ErrEpoch) {
			code = 409
		}
		if errors.Is(err, ErrDenied) {
			code = 403
		}
		http.Error(w, err.Error(), code)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(s)
}

func (h Handler) checkGrant(w http.ResponseWriter, r *http.Request) {
	if h.Controller == nil || h.Controller.Store == nil {
		http.Error(w, "capability broker unavailable", 503)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 8192)
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	var scope Scope
	if err := d.Decode(&scope); err != nil {
		http.Error(w, "invalid scope", 400)
		return
	}
	if err := d.Decode(new(any)); !errors.Is(err, io.EOF) {
		http.Error(w, "trailing JSON", 400)
		return
	}
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "Bearer ") {
		http.Error(w, "unauthorized", 401)
		return
	}
	var err error
	if r.URL.Path == "/capabilities/complete" {
		err = h.Controller.Store.CompleteGrant(r.Context(), strings.TrimPrefix(auth, "Bearer "), scope)
	} else {
		err = h.Controller.Store.CheckGrant(r.Context(), strings.TrimPrefix(auth, "Bearer "), scope)
	}
	if err != nil {
		code := 503
		if errors.Is(err, ErrDenied) || errors.Is(err, ErrEpoch) || errors.Is(err, ErrStopped) {
			code = 403
		}
		http.Error(w, "capability unavailable", code)
		return
	}
	w.WriteHeader(http.StatusOK)
}
