package slacksig

import (
	"testing"
	"time"
)

func TestSignVerifyRoundTrip(t *testing.T) {
	const secret = "test-only"
	body := []byte("payload=%7B%22type%22%3A%22block_actions%22%7D")
	now := time.Unix(1700000000, 0)

	sig := Sign(secret, now.Unix(), body)
	if err := Verify(secret, "1700000000", sig, body, now); err != nil {
		t.Fatalf("round-trip verify failed: %v", err)
	}
}

func TestVerifyDisabledWhenSecretBlank(t *testing.T) {
	// Local default: no secret → accept anything, even a bogus signature.
	if err := Verify("", "", "", []byte("whatever"), time.Now()); err != nil {
		t.Fatalf("blank secret should disable verification, got %v", err)
	}
	if err := Verify("", "123", "v0=deadbeef", []byte("x"), time.Now()); err != nil {
		t.Fatalf("blank secret should ignore a present-but-wrong sig, got %v", err)
	}
}

func TestVerifyRejectsTamperedBody(t *testing.T) {
	const secret = "s3cr3t"
	now := time.Unix(1700000000, 0)
	sig := Sign(secret, now.Unix(), []byte("original"))
	if err := Verify(secret, "1700000000", sig, []byte("tampered"), now); err == nil {
		t.Fatal("expected signature mismatch on tampered body")
	}
}

func TestVerifyRejectsStaleTimestamp(t *testing.T) {
	const secret = "s3cr3t"
	signedAt := time.Unix(1700000000, 0)
	body := []byte("x")
	sig := Sign(secret, signedAt.Unix(), body)
	// Verify 10 minutes later — beyond the 5-minute skew window.
	later := signedAt.Add(10 * time.Minute)
	if err := Verify(secret, "1700000000", sig, body, later); err == nil {
		t.Fatal("expected stale-timestamp rejection")
	}
}

func TestVerifyRejectsMissingHeaders(t *testing.T) {
	if err := Verify("s3cr3t", "", "", []byte("x"), time.Now()); err == nil {
		t.Fatal("expected error when secret set but headers absent")
	}
}
