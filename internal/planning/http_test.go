package planning

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHTTPBoundary(t *testing.T) {
	for _, tc := range []struct {
		name, token, auth, id, action, body string
		code                                int
	}{
		{"disabled", "", "", "bad", "plan", "{}", 503},
		{"unauthenticated", "secret", "", "bad", "plan", "{}", 401},
		{"invalid run", "secret", "Bearer secret", "bad", "plan", "{}", 400},
		{"unknown fields", "secret", "Bearer secret", "00000000-0000-0000-0000-000000000001", "plan", `{"unexpected":true}`, 400},
		{"trailing JSON", "secret", "Bearer secret", "00000000-0000-0000-0000-000000000001", "plan", "{} {}", 400},
		{"unknown action", "secret", "Bearer secret", "00000000-0000-0000-0000-000000000001", "execute", "{}", 404},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := Handler{Service: &Service{}, Token: tc.token}
			r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(tc.body))
			r.SetPathValue("run", tc.id)
			r.SetPathValue("action", tc.action)
			r.Header.Set("Authorization", tc.auth)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != tc.code {
				t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
			}
		})
	}
}
