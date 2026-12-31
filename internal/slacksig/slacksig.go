// Package slacksig implements Slack's v0 request-signing scheme, shared by the
// fake-Slack service (which signs the interactive callbacks it forwards) and
// the orchestrator (which verifies them). See
// https://api.slack.com/authentication/verifying-requests-from-slack.
//
// The signing secret is the substitution-seam knob SLACK_SIGNING_SECRET. When
// it is empty, signing/verification is a no-op — the local default, where the
// fake-Slack ↔ orchestrator hop is in-cluster and unauthenticated. Keeping the
// real scheme here (rather than a bespoke local one) means the EKS swap to real
// Slack is a config change, not a code change (master-plan §"ApprovalChannel").
package slacksig

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"time"
)

// maxSkew bounds how stale a request timestamp may be — Slack's own replay
// guard is 5 minutes. Applied only when a secret is configured.
const maxSkew = 5 * time.Minute

// Headers Slack uses (and we mirror).
const (
	HeaderTimestamp = "X-Slack-Request-Timestamp"
	HeaderSignature = "X-Slack-Signature"
)

// Sign returns the v0 signature for body at the given unix timestamp. The
// caller sends it in HeaderSignature alongside ts in HeaderTimestamp.
func Sign(secret string, ts int64, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte("v0:" + strconv.FormatInt(ts, 10) + ":"))
	mac.Write(body)
	return "v0=" + hex.EncodeToString(mac.Sum(nil))
}

// Verify checks sig against body using secret and the request timestamp. A
// blank secret disables verification (returns nil) so local mode can run
// unauthenticated. The comparison is constant-time, and stale timestamps are
// rejected to blunt replay.
func Verify(secret, tsHeader, sig string, body []byte, now time.Time) error {
	if secret == "" {
		return nil // verification disabled (local default)
	}
	if tsHeader == "" || sig == "" {
		return errors.New("slacksig: missing timestamp or signature header")
	}
	ts, err := strconv.ParseInt(tsHeader, 10, 64)
	if err != nil {
		return fmt.Errorf("slacksig: bad timestamp %q: %w", tsHeader, err)
	}
	if skew := now.Sub(time.Unix(ts, 0)); skew > maxSkew || skew < -maxSkew {
		return fmt.Errorf("slacksig: timestamp skew %s exceeds %s", skew, maxSkew)
	}
	want := Sign(secret, ts, body)
	if !hmac.Equal([]byte(want), []byte(sig)) {
		return errors.New("slacksig: signature mismatch")
	}
	return nil
}
