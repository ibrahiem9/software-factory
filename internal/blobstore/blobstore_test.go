// Unit tests that run in the default `go test ./...` (no integration tag).
// They cover the pure logic — URI assembly, prefix constants, constructor
// validation, backend gating — none of which need a live MinIO. The S3 I/O
// paths (Put/Get/Exists) are covered by blobstore_integration_test.go.
package blobstore_test

import (
	"context"
	"testing"

	"github.com/ibrahiem9/software-factory-public/internal/blobstore"
	appconfig "github.com/ibrahiem9/software-factory-public/internal/config"
)

func newStoreT(t *testing.T) *blobstore.S3Store {
	t.Helper()
	s, err := blobstore.New(context.Background(), blobstore.Options{
		Bucket:         "agent-harness-local",
		Region:         "us-east-1",
		Endpoint:       "http://minio.agent-platform.svc.cluster.local:9000",
		ForcePathStyle: true,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return s
}

func TestNew_RequiresBucket(t *testing.T) {
	_, err := blobstore.New(context.Background(), blobstore.Options{Region: "us-east-1"})
	if err == nil {
		t.Fatal("New with empty bucket should error")
	}
}

func TestURI(t *testing.T) {
	s := newStoreT(t)
	cases := []struct {
		key  string
		want string
	}{
		{blobstore.PrefixTranscripts + "t1/j1/s1.jsonl", "s3://agent-harness-local/transcripts/t1/j1/s1.jsonl"},
		{"artifacts/plan.md", "s3://agent-harness-local/artifacts/plan.md"},
		// A leading slash is trimmed so the URI has no empty path segment.
		{"/replan/x.patch", "s3://agent-harness-local/replan/x.patch"},
	}
	for _, tc := range cases {
		if got := s.URI(tc.key); got != tc.want {
			t.Errorf("URI(%q) = %q, want %q", tc.key, got, tc.want)
		}
	}
}

func TestBucket(t *testing.T) {
	if got := newStoreT(t).Bucket(); got != "agent-harness-local" {
		t.Errorf("Bucket() = %q, want agent-harness-local", got)
	}
}

func TestPrefixesMatchConstants(t *testing.T) {
	// Guards the bootstrap-minio.sh ↔ Go sync: the script seeds a .keep under
	// each of these, so the set must stay stable and deduplicated.
	want := []string{
		blobstore.PrefixTranscripts,
		blobstore.PrefixArtifacts,
		blobstore.PrefixCheckpoints,
		blobstore.PrefixReplan,
	}
	if len(blobstore.Prefixes) != len(want) {
		t.Fatalf("Prefixes has %d entries, want %d", len(blobstore.Prefixes), len(want))
	}
	seen := map[string]bool{}
	for i, p := range blobstore.Prefixes {
		if p != want[i] {
			t.Errorf("Prefixes[%d] = %q, want %q", i, p, want[i])
		}
		if seen[p] {
			t.Errorf("duplicate prefix %q", p)
		}
		seen[p] = true
	}
}

func TestNewFromConfig_RejectsNonS3Backend(t *testing.T) {
	c := &appconfig.Config{
		BlobstoreBackend: appconfig.BlobstoreBackend("gcs"), // not the s3 seam
		S3Bucket:         "agent-harness-local",
		AWSRegion:        "us-east-1",
	}
	if _, err := blobstore.NewFromConfig(context.Background(), c); err == nil {
		t.Fatal("NewFromConfig with non-s3 backend should error")
	}
}

func TestNewFromConfig_S3OK(t *testing.T) {
	c := &appconfig.Config{
		BlobstoreBackend: appconfig.BlobstoreS3,
		S3Bucket:         "agent-harness-local",
		S3Endpoint:       "http://minio.agent-platform.svc.cluster.local:9000",
		S3ForcePathStyle: true,
		AWSRegion:        "us-east-1",
	}
	s, err := blobstore.NewFromConfig(context.Background(), c)
	if err != nil {
		t.Fatalf("NewFromConfig: %v", err)
	}
	if s.Bucket() != "agent-harness-local" {
		t.Errorf("Bucket() = %q", s.Bucket())
	}
}
