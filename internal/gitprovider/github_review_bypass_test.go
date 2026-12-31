package gitprovider

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

func TestGitHubReadReviewBypassAllowances(t *testing.T) {
	const required = `"required_approving_review_count":1,"dismiss_stale_reviews":true,"require_last_push_approval":true,"require_code_owner_reviews":false`
	for _, tc := range []struct {
		name   string
		fields string
		want   *ReviewBypassAllowances
		bad    bool
	}{
		{name: "missing"},
		{name: "null", fields: `,"bypass_pull_request_allowances":null`},
		{name: "empty", fields: `,"bypass_pull_request_allowances":{"users":[],"teams":[],"apps":[]}`, want: &ReviewBypassAllowances{}},
		{name: "users", fields: `,"bypass_pull_request_allowances":{"users":[{"id":1,"login":"private-user"},{"id":2}],"teams":[],"apps":[]}`, want: &ReviewBypassAllowances{Users: 2}},
		{name: "teams", fields: `,"bypass_pull_request_allowances":{"users":[],"teams":[{"id":1,"name":"private-team"}],"apps":[]}`, want: &ReviewBypassAllowances{Teams: 1}},
		{name: "apps", fields: `,"bypass_pull_request_allowances":{"users":[],"teams":[],"apps":[{"id":1,"slug":"private-app"}]}`, want: &ReviewBypassAllowances{Apps: 1}},
		// All nonempty arrays are retained as blocking counts. Actor payloads
		// cannot turn a nonempty exemption list into a passing empty list.
		{name: "unknown-actors", fields: `,"bypass_pull_request_allowances":{"users":[null,"private-actor"],"teams":[],"apps":[]}`, want: &ReviewBypassAllowances{Users: 2}},
		{name: "missing-users", fields: `,"bypass_pull_request_allowances":{"teams":[],"apps":[]}`, bad: true},
		{name: "missing-teams", fields: `,"bypass_pull_request_allowances":{"users":[],"apps":[]}`, bad: true},
		{name: "missing-apps", fields: `,"bypass_pull_request_allowances":{"users":[],"teams":[]}`, bad: true},
		{name: "null-users", fields: `,"bypass_pull_request_allowances":{"users":null,"teams":[],"apps":[]}`, bad: true},
		{name: "null-teams", fields: `,"bypass_pull_request_allowances":{"users":[],"teams":null,"apps":[]}`, bad: true},
		{name: "null-apps", fields: `,"bypass_pull_request_allowances":{"users":[],"teams":[],"apps":null}`, bad: true},
		{name: "object-users", fields: `,"bypass_pull_request_allowances":{"users":{},"teams":[],"apps":[]}`, bad: true},
		{name: "string-teams", fields: `,"bypass_pull_request_allowances":{"users":[],"teams":"private-team","apps":[]}`, bad: true},
		{name: "bool-apps", fields: `,"bypass_pull_request_allowances":{"users":[],"teams":[],"apps":false}`, bad: true},
		{name: "array-object", fields: `,"bypass_pull_request_allowances":[]`, bad: true},
		{name: "unknown-category", fields: `,"bypass_pull_request_allowances":{"users":[],"teams":[],"apps":[],"other":[]}`, bad: true},
		{name: "substituted-category", fields: `,"bypass_pull_request_allowances":{"users":[],"teams":[],"other":[]}`, bad: true},
		{name: "duplicate-object", fields: `,"bypass_pull_request_allowances":null,"bypass_pull_request_allowances":{"users":[],"teams":[],"apps":[]}`, bad: true},
		{name: "duplicate-category", fields: `,"bypass_pull_request_allowances":{"users":[{}],"users":[],"teams":[],"apps":[]}`, bad: true},
		{name: "duplicate-actor", fields: `,"bypass_pull_request_allowances":{"users":[{"id":1,"id":2}],"teams":[],"apps":[]}`, bad: true},
		{name: "duplicate-required", fields: `,"dismiss_stale_reviews":false`, bad: true},
		{name: "duplicate-metadata", fields: `,"ignored":{"private":1,"private":2}`, bad: true},
		{name: "metadata", fields: `,"url":"https://private.invalid","other":{"ignored":true},"bypass_pull_request_allowances":{"users":[],"teams":[],"apps":[]}`, want: &ReviewBypassAllowances{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("{" + required + tc.fields + "}")), Request: r}, nil
			})
			out, err := NewGitHub("http://api.invalid", "read-secret", &http.Client{Transport: transport}).ReadReviewProtection(context.Background(), "org/repo", "main")
			if calls != 1 || (err != nil) != tc.bad {
				t.Fatalf("calls=%d out=%+v err=%v", calls, out, err)
			}
			if err != nil {
				if strings.Contains(err.Error(), "private") || strings.Contains(err.Error(), "read-secret") {
					t.Fatalf("provider details leaked: %v", err)
				}
				return
			}
			if !reflect.DeepEqual(out.BypassAllowances, tc.want) || out.RequiredApprovingReviewCount != 1 || !out.DismissStaleReviews || !out.RequireLastPushApproval || out.RequireCodeOwnerReviews {
				t.Fatalf("wrong sanitized observation: %+v", out)
			}
			encoded, err := json.Marshal(out)
			if err != nil || strings.Contains(string(encoded), "private") || strings.Contains(string(encoded), "read-secret") {
				t.Fatalf("provider details leaked: %s err=%v", encoded, err)
			}
		})
	}
}
