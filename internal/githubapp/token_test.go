package githubapp

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func testKey(t *testing.T) []byte {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
}

func TestInstallationToken(t *testing.T) {
	keyPEM := testKey(t)
	var gotJWT, gotPath string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotJWT = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token":      "ghs_test",
			"expires_at": time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
		})
	}))
	defer server.Close()
	src, err := New(server.URL, "12345", "67890", keyPEM, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	src.now = func() time.Time { return time.Unix(1700000000, 0).UTC() }
	token, expires, err := src.InstallationToken(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if token != "ghs_test" || !expires.After(time.Unix(1700000000, 0)) {
		t.Fatalf("unexpected token result: %q %v", token, expires)
	}
	if gotPath != "/app/installations/67890/access_tokens" {
		t.Fatalf("path = %q", gotPath)
	}
	parts := strings.Split(gotJWT, ".")
	if len(parts) != 3 {
		t.Fatalf("JWT has %d parts", len(parts))
	}
	payloadRaw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	var claims map[string]any
	if err := json.Unmarshal(payloadRaw, &claims); err != nil {
		t.Fatal(err)
	}
	if claims["iss"].(float64) != 12345 || claims["exp"].(float64)-claims["iat"].(float64) != 600 {
		t.Fatalf("unexpected JWT claims: %#v", claims)
	}
}

func TestInvalidConfig(t *testing.T) {
	keyPEM := testKey(t)
	for _, tc := range []struct {
		app, install string
		key          []byte
	}{
		{"0", "1", keyPEM},
		{"1", "x", keyPEM},
		{"1", "2", []byte("not a key")},
	} {
		if _, err := New("", tc.app, tc.install, tc.key, nil); err == nil {
			t.Fatalf("accepted invalid config: %+v", tc)
		}
	}
}
