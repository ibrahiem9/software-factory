package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ibrahiem9/software-factory-public/internal/reviewpolicy"
)

func ptr[T any](v T) *T { return &v }

func TestLocalEvaluation(t *testing.T) {
	now := time.Now().UTC()
	target := reviewpolicy.Target{Repository: "org/repo", RunID: "run-1", PullRequest: 1, HeadSHA: strings.Repeat("a", 40), PolicyRevision: "rev-1"}
	policy := reviewpolicy.Policy{Revision: "rev-1", RequiredChecks: []reviewpolicy.CheckID{{Phase: "checks", Name: "test"}, {Phase: "acceptance", Name: "scenario"}}, MinimumConfidence: .9, MaxEvidenceAge: time.Minute, MaxReviewRounds: 2, MaxCorrectionRounds: ptr(2)}
	target.PolicySHA256, _ = reviewpolicy.PolicyDigest(policy)
	evidence := reviewpolicy.Evidence{Target: target, URI: "s3://evidence/report", ObservedAt: now}
	packet := reviewpolicy.Packet{Target: target, AuthorJobID: "author", Risk: "low", CorrectionRounds: ptr(0), ReviewRounds: 1, Review: reviewpolicy.Review{Evidence: evidence, JobID: "reviewer", Decision: "approve", Confidence: ptr(.99), Findings: []reviewpolicy.Finding{}}}
	zero := 0
	for _, id := range policy.RequiredChecks {
		packet.Checks = append(packet.Checks, reviewpolicy.Check{Evidence: evidence, CheckID: id, Status: "passed", ExitCode: &zero})
	}
	dir := t.TempDir()
	write := func(name string, value any) string {
		t.Helper()
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	policyPath := write("policy.json", policy)
	packetPath := write("packet.json", packet)
	args := []string{"-policy", policyPath, "-packet", packetPath}
	var digestOut, digestErr bytes.Buffer
	if code := run([]string{"-policy", policyPath, "-policy-digest"}, &digestOut, &digestErr, time.Now); code != 0 || strings.TrimSpace(digestOut.String()) != target.PolicySHA256 {
		t.Fatalf("digest command: code %d, %s, %s", code, &digestOut, &digestErr)
	}
	for _, tc := range []struct {
		name     string
		at       time.Time
		code     int
		decision string
	}{
		{"passing", now, 0, "evidence_passed"},
		{"expired", now.Add(time.Minute), 1, "blocked"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out, stderr bytes.Buffer
			code := run(args, &out, &stderr, func() time.Time { return tc.at })
			var result reviewpolicy.Result
			if err := json.Unmarshal(out.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			if code != tc.code || result.Decision != tc.decision || result.Target != target || stderr.Len() != 0 {
				t.Fatalf("code %d, result %+v, stderr %s", code, result, &stderr)
			}
		})
	}
	for _, path := range []string{policyPath, packetPath} {
		write("policy.json", policy)
		write("packet.json", packet)
		for _, data := range []string{`{"typo":true}`, `{} {}`, `null`, `{`, `{"risk":"security","risk":"low"}`, `{"Risk":"low"}`, `{"target":{"run_id":"one","run_id":"two"}}`, strings.Repeat(" ", (4<<20)+1)} {
			if err := os.WriteFile(path, []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
			var out, stderr bytes.Buffer
			code := run(args, &out, &stderr, func() time.Time { return now })
			want := 2
			if data == "null" {
				want = 1
			}
			if code != want {
				t.Fatalf("path %s, input length %d returned %d: %s", path, len(data), code, &stderr)
			}
		}
	}
	for _, missing := range []bool{true, false} {
		for _, field := range []string{"correction_rounds", "confidence", "max_correction_rounds"} {
			write("policy.json", policy)
			write("packet.json", packet)
			var data []byte
			path := packetPath
			if field == "max_correction_rounds" {
				path = policyPath
				data, _ = json.Marshal(policy)
			} else {
				data, _ = json.Marshal(packet)
			}
			var document map[string]any
			if err := json.Unmarshal(data, &document); err != nil {
				t.Fatal(err)
			}
			object := document
			if field == "confidence" {
				object = document["review"].(map[string]any)
			}
			if missing {
				delete(object, field)
			} else {
				object[field] = nil
			}
			data, err := json.Marshal(document)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
			var out, stderr bytes.Buffer
			code := run(args, &out, &stderr, func() time.Time { return now })
			var result reviewpolicy.Result
			if err := json.Unmarshal(out.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			if code != 1 || result.Decision != "blocked" {
				t.Fatalf("missing=%t field=%s: code=%d result=%+v", missing, field, code, result)
			}
		}
	}
}
