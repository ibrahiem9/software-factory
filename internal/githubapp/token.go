// Package githubapp mints short-lived GitHub App installation access tokens.
// The private key stays in a mounted secret; callers never log the JWT or token.
package githubapp

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const defaultBaseURL = "https://api.github.com"

type TokenSource struct {
	baseURL        string
	appID          int64
	installationID int64
	privateKey     *rsa.PrivateKey
	http           *http.Client
	now            func() time.Time
}

func New(baseURL, appID, installationID string, privateKeyPEM []byte, client *http.Client) (*TokenSource, error) {
	app, err := strconv.ParseInt(strings.TrimSpace(appID), 10, 64)
	if err != nil || app <= 0 {
		return nil, errors.New("githubapp: app ID must be a positive integer")
	}
	install, err := strconv.ParseInt(strings.TrimSpace(installationID), 10, 64)
	if err != nil || install <= 0 {
		return nil, errors.New("githubapp: installation ID must be a positive integer")
	}
	key, err := parseRSAKey(privateKeyPEM)
	if err != nil {
		return nil, fmt.Errorf("githubapp: private key: %w", err)
	}
	if strings.TrimSpace(baseURL) == "" {
		baseURL = defaultBaseURL
	}
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	return &TokenSource{
		baseURL: strings.TrimRight(baseURL, "/"), appID: app, installationID: install,
		privateKey: key, http: client, now: time.Now,
	}, nil
}

func parseRSAKey(data []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, errors.New("no PEM block found")
	}
	if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return key, nil
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	key, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("private key is not RSA")
	}
	return key, nil
}

func (s *TokenSource) jwt(now time.Time) (string, error) {
	header, err := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT"})
	if err != nil {
		return "", err
	}
	payload, err := json.Marshal(map[string]any{
		"iat": now.Add(-60 * time.Second).Unix(),
		"exp": now.Add(9 * time.Minute).Unix(),
		"iss": s.appID,
	})
	if err != nil {
		return "", err
	}
	signingInput := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(payload)
	digest := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, s.privateKey, crypto.SHA256, digest[:])
	if err != nil {
		return "", err
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

// InstallationToken exchanges a short-lived App JWT for an installation token.
func (s *TokenSource) InstallationToken(ctx context.Context) (string, time.Time, error) {
	now := s.now().UTC()
	jwt, err := s.jwt(now)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("githubapp: sign JWT: %w", err)
	}
	url := fmt.Sprintf("%s/app/installations/%d/access_tokens", s.baseURL, s.installationID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader([]byte("{}")))
	if err != nil {
		return "", time.Time{}, err
	}
	req.Header.Set("Authorization", "Bearer "+jwt)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("Content-Type", "application/json")
	client := *s.http
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("githubapp: installation token request: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, (1<<20)+1))
	if err != nil || len(raw) > 1<<20 {
		return "", time.Time{}, errors.New("githubapp: invalid installation token response")
	}
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return "", time.Time{}, fmt.Errorf("githubapp: installation token HTTP %d", resp.StatusCode)
	}
	var wire struct {
		Token     string     `json:"token"`
		ExpiresAt *time.Time `json:"expires_at"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil || strings.TrimSpace(wire.Token) == "" || wire.ExpiresAt == nil || !wire.ExpiresAt.After(now) {
		return "", time.Time{}, errors.New("githubapp: incomplete installation token response")
	}
	return wire.Token, *wire.ExpiresAt, nil
}
