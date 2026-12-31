package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// runFactorySmoke only exercises a scoped broker credential. It deliberately
// precedes normal config loading: the isolated Job has no database, checkout,
// model, object-store credentials or provider token and performs no tool work.
func runFactorySmoke(ctx context.Context, brokerURL, grant, rawScope string, interval time.Duration) error {
	u, err := url.Parse(brokerURL)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("factory smoke: valid deployment broker URL required")
	}
	var scope map[string]json.RawMessage
	if grant == "" || json.Unmarshal([]byte(rawScope), &scope) != nil || len(scope) == 0 {
		return errors.New("factory smoke: broker grant and scope required")
	}
	if interval <= 0 {
		interval = time.Second
	}
	client := &http.Client{
		Timeout: 2 * time.Second,
		// Never forward a scoped bearer token to a redirect destination.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	call := func(action string) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(brokerURL, "/")+"/capabilities/"+action, bytes.NewBufferString(rawScope))
		if err != nil {
			return errors.New("factory smoke: invalid broker request")
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+grant)
		resp, err := client.Do(req)
		if err != nil {
			return fmt.Errorf("factory smoke: broker unavailable: %w", err)
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("factory smoke: broker denied %s (HTTP %d)", action, resp.StatusCode)
		}
		return nil
	}
	for i := 0; i < 3; i++ {
		if err := call("check"); err != nil {
			return err
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return context.Cause(ctx)
		case <-timer.C:
		}
	}
	// Completion is also an epoch-checked broker action, so a stop during the
	// final interval cannot record the Job successful or revive its grant.
	return call("complete")
}
