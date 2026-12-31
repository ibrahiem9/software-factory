//go:build integration

// Integration test for the S3-shaped BlobStore against a real MinIO endpoint.
//
// Requires a MinIO (or S3-compatible) endpoint and a pre-created bucket,
// supplied via env:
//
//	S3TEST_ENDPOINT   e.g. http://localhost:9000   (empty → real AWS S3)
//	S3TEST_BUCKET     e.g. agent-harness-local
//	AWS_ACCESS_KEY_ID / AWS_SECRET_ACCESS_KEY    MinIO root creds
//	AWS_REGION        e.g. us-east-1  (MinIO ignores it but the SDK requires one)
//
// Spin up an ephemeral MinIO and run:
//
//	docker run --rm -d --name miniotest -p 9000:9000 \
//	    -e MINIO_ROOT_USER=minioadmin -e MINIO_ROOT_PASSWORD=minioadmin \
//	    minio/minio server /data
//	# create the bucket once (mc, or aws s3api), then:
//	S3TEST_ENDPOINT=http://localhost:9000 S3TEST_BUCKET=agent-harness-local \
//	AWS_ACCESS_KEY_ID=minioadmin AWS_SECRET_ACCESS_KEY=minioadmin AWS_REGION=us-east-1 \
//	    go test -tags=integration -run TestS3Store ./internal/blobstore/...
//
// Run via: make test-integration (Phase A goal: wire into the smoke loop, A15).
package blobstore_test

import (
	"bytes"
	"context"
	"os"
	"testing"

	"github.com/ibrahiem9/software-factory-public/internal/blobstore"
)

func newStore(t *testing.T) *blobstore.S3Store {
	t.Helper()
	bucket := os.Getenv("S3TEST_BUCKET")
	if bucket == "" {
		t.Skip("S3TEST_BUCKET not set; skipping blobstore integration test")
	}
	region := os.Getenv("AWS_REGION")
	if region == "" {
		region = "us-east-1"
	}
	s, err := blobstore.New(context.Background(), blobstore.Options{
		Bucket:   bucket,
		Endpoint: os.Getenv("S3TEST_ENDPOINT"),
		Region:   region,
		// Path-style is the whole point against MinIO: virtual-host-style
		// would resolve to <bucket>.localhost and fail.
		ForcePathStyle: true,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return s
}

func TestS3Store_RoundTrip(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)

	key := blobstore.PrefixArtifacts + "roundtrip/hello.txt"
	want := []byte("hello blobstore — path-style works\n")

	if err := s.Put(ctx, key, want, "text/plain"); err != nil {
		t.Fatalf("Put: %v", err)
	}

	ok, err := s.Exists(ctx, key)
	if err != nil {
		t.Fatalf("Exists(present): %v", err)
	}
	if !ok {
		t.Fatalf("Exists(present) = false, want true")
	}

	got, err := s.Get(ctx, key)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("Get = %q, want %q", got, want)
	}
}

func TestS3Store_ExistsMissing(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)

	ok, err := s.Exists(ctx, blobstore.PrefixArtifacts+"definitely/not/here.bin")
	if err != nil {
		t.Fatalf("Exists(missing) returned error, want (false, nil): %v", err)
	}
	if ok {
		t.Fatalf("Exists(missing) = true, want false")
	}
}

func TestS3Store_GetMissingErrors(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)

	if _, err := s.Get(ctx, blobstore.PrefixArtifacts+"definitely/not/here.bin"); err == nil {
		t.Fatalf("Get(missing) = nil error, want a not-found error")
	}
}
