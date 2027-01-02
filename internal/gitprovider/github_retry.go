package gitprovider

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/ibrahiem9/software-factory/internal/safetycontext"
)

// Bounded retry policy for idempotent GitHub API reads.
//
// GitHub intermittently answers with connection resets, TLS handshake
// timeouts, 502/503/504 and secondary rate limit responses (429, or 403 with
// rate-limit headers). Those are safe to retry when the request is a read. A
// create, review submission or merge is never retried: the server may have
// applied it before the connection failed.
const (
	// DefaultGitHubRetryAttempts bounds how many times an idempotent GitHub
	// read is attempted before a transient failure is returned to the caller.
	DefaultGitHubRetryAttempts = 3
	defaultGitHubRetryBase     = 250 * time.Millisecond
	defaultGitHubRetryMax      = 5 * time.Second
	// maxRetryServerDelay bounds how long a server hint (Retry-After or
	// X-RateLimit-Reset) can make one request wait inside the client. Longer
	// hints are returned to the caller, whose own loop decides when to retry.
	maxRetryServerDelay = 30 * time.Second
	// retryBodyPeek bounds how much of a 403 body is inspected for a rate-limit
	// message. The bytes are replayed to the caller when the request is not
	// retried.
	retryBodyPeek = 64 << 10
)

// idempotentRead reports whether method may be retried by this client.
func idempotentRead(method string) bool {
	return method == http.MethodGet || method == http.MethodHead
}

func (g *GitHubClient) retryAttempts() int {
	if g.retryMaxAttempts > 0 {
		return g.retryMaxAttempts
	}
	return DefaultGitHubRetryAttempts
}

func (g *GitHubClient) retryBase() time.Duration {
	if g.retryBaseDelay > 0 {
		return g.retryBaseDelay
	}
	return defaultGitHubRetryBase
}

// retryBackoff returns the delay before retry number attempt (attempt is the
// 1-based number of the attempt that just failed).
func (g *GitHubClient) retryBackoff(attempt int) time.Duration {
	delay := g.retryBase()
	for i := 1; i < attempt; i++ {
		delay *= 2
		if delay >= defaultGitHubRetryMax {
			return defaultGitHubRetryMax
		}
	}
	if delay > defaultGitHubRetryMax {
		return defaultGitHubRetryMax
	}
	return delay
}

// waitRetry sleeps between attempts and stops immediately on context cancel.
func (g *GitHubClient) waitRetry(ctx context.Context, delay time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if g.sleep != nil {
		return g.sleep(ctx, delay)
	}
	if delay <= 0 {
		return nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// safeDoRetry issues an idempotent GitHub read through safeDo with bounded
// retries for transient transport errors, rate limiting and 5xx responses.
// Every attempt still goes through safeDo, so fleet-stop checks apply to
// retries and redirects alike. The caller owns the returned response body.
func (g *GitHubClient) safeDoRetry(client *http.Client, req *http.Request) (*http.Response, error) {
	if !idempotentRead(req.Method) {
		return safeDo(client, req)
	}
	attempts := g.retryAttempts()
	for attempt := 1; ; attempt++ {
		resp, err := safeDo(client, req.Clone(req.Context()))
		if err != nil {
			if attempt >= attempts || !g.retryableTransportError(req.Context(), err) {
				return nil, err
			}
			if err := g.waitRetry(req.Context(), g.retryBackoff(attempt)); err != nil {
				return nil, err
			}
			continue
		}
		serverDelay, retryable := retryableResponse(resp)
		if !retryable || attempt >= attempts || serverDelay > maxRetryServerDelay {
			return resp, nil
		}
		if err := safetycontext.Check(req.Context()); err != nil {
			resp.Body.Close()
			return nil, err
		}
		drainAndClose(resp)
		delay := serverDelay
		if delay <= 0 {
			delay = g.retryBackoff(attempt)
		}
		if err := g.waitRetry(req.Context(), delay); err != nil {
			return nil, err
		}
	}
}

// doReadWithRetry performs one idempotent request (building a fresh request per
// attempt) and reads the whole body inside the retry loop, so a connection
// reset mid-body is retried too. The returned response body is already closed.
func (g *GitHubClient) doReadWithRetry(req *http.Request) (*http.Response, []byte, error) {
	attempts := g.retryAttempts()
	for attempt := 1; ; attempt++ {
		resp, raw, err := readOnce(g.http, req)
		if err != nil {
			if attempt >= attempts || !g.retryableTransportError(req.Context(), err) {
				return nil, nil, err
			}
			if err := g.waitRetry(req.Context(), g.retryBackoff(attempt)); err != nil {
				return nil, nil, err
			}
			continue
		}
		serverDelay, retryable := retryableResponseWithBody(resp, raw)
		if !retryable || attempt >= attempts || serverDelay > maxRetryServerDelay {
			return resp, raw, nil
		}
		if err := safetycontext.Check(req.Context()); err != nil {
			return nil, nil, err
		}
		delay := serverDelay
		if delay <= 0 {
			delay = g.retryBackoff(attempt)
		}
		if err := g.waitRetry(req.Context(), delay); err != nil {
			return nil, nil, err
		}
	}
}

// readOnce issues one request through safeDo and reads + closes its body.
func readOnce(client *http.Client, req *http.Request) (*http.Response, []byte, error) {
	path := req.URL.RequestURI()
	resp, err := safeDo(client, req.Clone(req.Context()))
	if err != nil {
		return nil, nil, fmt.Errorf("gitprovider: %s %s: %w", req.Method, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, nil, fmt.Errorf("gitprovider: read %s %s body: %w", req.Method, path, err)
	}
	return resp, raw, nil
}

// retryableResponse classifies a response whose body has not been read. It
// returns how long the server asked us to wait (0 when it gave no hint) and
// whether another attempt is worthwhile. A 403 is only retryable when it is a
// rate-limit response; otherwise the peeked body is restored so the caller
// still sees the full error payload.
func retryableResponse(resp *http.Response) (serverDelay time.Duration, retryable bool) {
	if resp.StatusCode == http.StatusForbidden {
		peeked, _ := io.ReadAll(io.LimitReader(resp.Body, retryBodyPeek))
		restoreResponseBody(resp, peeked)
		if !rateLimitResponse(resp, peeked) {
			return 0, false
		}
		return parseRetryDelay(resp.Header, time.Now()), true
	}
	return retryableResponseWithBody(resp, nil)
}

// retryableResponseWithBody classifies a response whose body the caller has
// already read (or that needs no body inspection).
func retryableResponseWithBody(resp *http.Response, body []byte) (time.Duration, bool) {
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		return parseRetryDelay(resp.Header, time.Now()), true
	case resp.StatusCode >= 500 && resp.StatusCode <= 599:
		return parseRetryDelay(resp.Header, time.Now()), true
	case resp.StatusCode == http.StatusForbidden:
		if !rateLimitResponse(resp, body) {
			return 0, false
		}
		return parseRetryDelay(resp.Header, time.Now()), true
	}
	return 0, false
}

// rateLimitResponse recognises GitHub's primary and secondary rate-limit 403s.
func rateLimitResponse(resp *http.Response, body []byte) bool {
	if strings.TrimSpace(resp.Header.Get("X-RateLimit-Remaining")) == "0" {
		return true
	}
	if strings.TrimSpace(resp.Header.Get("Retry-After")) != "" {
		return true
	}
	if len(body) > retryBodyPeek {
		body = body[:retryBodyPeek]
	}
	lower := strings.ToLower(string(body))
	return strings.Contains(lower, "rate limit") || strings.Contains(lower, "abuse detection")
}

// parseRetryDelay reads GitHub's Retry-After (seconds or HTTP date) or, for a
// primary rate limit, the X-RateLimit-Reset epoch. It returns 0 when the server
// gave no usable hint or the hint is already in the past.
func parseRetryDelay(h http.Header, now time.Time) time.Duration {
	if v := strings.TrimSpace(h.Get("Retry-After")); v != "" {
		if secs, err := strconv.Atoi(v); err == nil {
			if secs <= 0 {
				return 0
			}
			return time.Duration(secs) * time.Second
		}
		if at, err := http.ParseTime(v); err == nil {
			if d := at.Sub(now); d > 0 {
				return d
			}
			return 0
		}
	}
	if strings.TrimSpace(h.Get("X-RateLimit-Remaining")) == "0" {
		if reset, err := strconv.ParseInt(strings.TrimSpace(h.Get("X-RateLimit-Reset")), 10, 64); err == nil {
			if d := time.Unix(reset, 0).Sub(now); d > 0 {
				return d
			}
		}
	}
	return 0
}

// retryableTransportError reports whether a request errored before a response
// was received in a way a fresh idempotent attempt could survive.
func (g *GitHubClient) retryableTransportError(ctx context.Context, err error) bool {
	// A cancelled or timed-out caller context is a decision, not a transient
	// fault. A context.DeadlineExceeded with a live caller context is the
	// per-attempt http.Client timeout and is retried like any other timeout.
	if err == nil || ctx.Err() != nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	// A stopped fleet epoch is a policy decision, not a transient network
	// error. safeDo returns the gate's error instead of making the request.
	if safetycontext.Check(ctx) != nil {
		return false
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	if errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.EPIPE) {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, frag := range []string{
		"connection reset",
		"broken pipe",
		"i/o timeout",
		"tls handshake timeout",
		"timeout awaiting response headers",
		"server closed idle connection",
		"unexpected eof",
	} {
		if strings.Contains(msg, frag) {
			return true
		}
	}
	return false
}

type replayBody struct {
	io.Reader
	closer io.Closer
}

func (b *replayBody) Close() error { return b.closer.Close() }

// restoreResponseBody makes resp.Body return the peeked prefix followed by the
// unread remainder.
func restoreResponseBody(resp *http.Response, peeked []byte) {
	rest := resp.Body
	resp.Body = &replayBody{Reader: io.MultiReader(bytes.NewReader(peeked), rest), closer: rest}
}

// drainAndClose discards a bounded amount of a retryable response body so the
// transport can reuse the connection, then closes it.
func drainAndClose(resp *http.Response) {
	if resp == nil || resp.Body == nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	_ = resp.Body.Close()
}
