package intake

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestIntakeHTTPAuthAndReplay(t *testing.T) {
	b := &memoryBlobs{objects: map[string][]byte{}}
	s := &Service{Store: &memoryStore{records: map[string]Record{}}, Blobs: b, Repos: &memoryRepos{}, Namespaces: &memoryNamespaces{}, Policy: Policy{MaxConcurrentJobs: 4, AllowedProfiles: map[string]bool{"github-code": true}, AllowedPreviewTargets: map[string]bool{"internal-k3d": true}, AllowedReviewers: map[string]bool{"operator1": true, "reviewer1": true}}}
	h := Handler{Service: s, Token: "operator-token"}
	manifest, artifact := fixture()
	request := func(token string) *http.Request {
		var body bytes.Buffer
		form := multipart.NewWriter(&body)
		f, _ := form.CreateFormFile("manifest", "manifest.yaml")
		_, _ = f.Write(manifest)
		f, _ = form.CreateFormFile("artifact", "research.bin")
		_, _ = f.Write(artifact)
		_ = form.Close()
		r := httptest.NewRequest(http.MethodPost, "/factory/intakes", &body)
		r.Header.Set("Content-Type", form.FormDataContentType())
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		return r
	}
	for i, tc := range []struct {
		token string
		want  int
	}{{"", http.StatusUnauthorized}, {"operator-token", http.StatusCreated}, {"operator-token", http.StatusOK}} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, request(tc.token))
		if w.Code != tc.want {
			t.Fatalf("request %d status=%d body=%s", i, w.Code, w.Body.String())
		}
	}
}
