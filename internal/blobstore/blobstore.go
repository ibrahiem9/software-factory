// Package blobstore is the BlobStore substitution seam: one S3-shaped adapter
// that talks to real S3 in EKS and to in-cluster MinIO in local mode. There is
// no per-call `if local` branch — the only difference is the endpoint and
// path-style flag, both resolved once from config (see local-setup-plan.md
// §"Substitution-seam mapping", BlobStore row).
//
// MinIO requires path-style addressing (bucket in the path, not the host);
// virtual-host-style would resolve to `<bucket>.<endpoint>` and fail against a
// single-host MinIO. Production S3 tolerates path-style too, so we keep it on
// everywhere rather than branching.
//
// A single bucket holds every artifact, partitioned by the prod-shaped key
// prefixes below — the same layout bootstrap-minio.sh seeds and EKS uses, so
// object keys are portable between modes.
package blobstore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"

	appconfig "github.com/ibrahiem9/software-factory-public/internal/config"
)

// Canonical key prefixes. bootstrap-minio.sh seeds a placeholder under each so
// the prefixes are visible in the MinIO console before any real object lands.
const (
	PrefixTranscripts = "transcripts/" // raw Claude Code session JSONL
	PrefixArtifacts   = "artifacts/"   // phase outputs: plans, diffs, test reports
	PrefixCheckpoints = "checkpoints/" // structured handoff payloads
	PrefixReplan      = "replan/"      // archived rejected diffs for replan
)

// Prefixes is the canonical key-layout set, in apply order. bootstrap-minio.sh
// reads this same list (kept in sync by hand — it's a shell script, not Go).
var Prefixes = []string{PrefixTranscripts, PrefixArtifacts, PrefixCheckpoints, PrefixReplan}

// BlobStore is the interface the worker harness and stub_side_effects depend
// on. Bodies are passed as []byte: Phase A artifacts (plans, diffs, transcripts)
// are small enough to hold in memory, and a []byte API keeps the seam trivial
// to fake in unit tests. Switch to io.Reader if streaming large objects becomes
// a real need.
type BlobStore interface {
	Put(ctx context.Context, key string, body []byte, contentType string) error
	Get(ctx context.Context, key string) ([]byte, error)
	Exists(ctx context.Context, key string) (bool, error)
	// URI returns the stable s3://bucket/key reference recorded in the
	// artifacts table. The scheme stays s3:// in local mode too — the endpoint
	// is a deploy-time concern, not part of the stored reference.
	URI(key string) string
}

// S3Store is the AWS-SDK-backed BlobStore. Safe for concurrent use — the
// underlying *s3.Client is.
type S3Store struct {
	client *s3.Client
	bucket string
}

// compile-time interface check.
var _ BlobStore = (*S3Store)(nil)

// Options configures an S3Store. Endpoint empty means "use the AWS default
// endpoint for Region" — the EKS path. Local mode sets it to the MinIO service
// URL.
type Options struct {
	Bucket         string
	Endpoint       string
	Region         string
	ForcePathStyle bool
}

// New builds an S3Store. Credentials come from the AWS default chain
// (AWS_ACCESS_KEY_ID / AWS_SECRET_ACCESS_KEY env in local mode, seeded from the
// minio-credentials secret; IRSA in EKS), so they are never passed here.
func New(ctx context.Context, opts Options) (*S3Store, error) {
	if opts.Bucket == "" {
		return nil, errors.New("blobstore: bucket is required")
	}
	awsCfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(opts.Region))
	if err != nil {
		return nil, fmt.Errorf("blobstore: load aws config: %w", err)
	}
	client := s3.NewFromConfig(awsCfg, func(o *s3.Options) {
		if opts.Endpoint != "" {
			o.BaseEndpoint = aws.String(opts.Endpoint)
		}
		o.UsePathStyle = opts.ForcePathStyle
	})
	return &S3Store{client: client, bucket: opts.Bucket}, nil
}

// NewFromConfig adapts the central seam config into an S3Store. This is the
// production wiring path used by the harness binaries.
func NewFromConfig(ctx context.Context, c *appconfig.Config) (*S3Store, error) {
	if c.BlobstoreBackend != appconfig.BlobstoreS3 {
		return nil, fmt.Errorf("blobstore: unsupported BLOBSTORE_BACKEND %q", c.BlobstoreBackend)
	}
	return New(ctx, Options{
		Bucket:         c.S3Bucket,
		Endpoint:       c.S3Endpoint,
		Region:         c.AWSRegion,
		ForcePathStyle: c.S3ForcePathStyle,
	})
}

// Put writes body at key. contentType may be "" to let S3 infer/omit it.
func (s *S3Store) Put(ctx context.Context, key string, body []byte, contentType string) error {
	in := &s3.PutObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(key),
		Body:   bytes.NewReader(body),
	}
	if contentType != "" {
		in.ContentType = aws.String(contentType)
	}
	if _, err := s.client.PutObject(ctx, in); err != nil {
		return fmt.Errorf("blobstore: put %q: %w", key, err)
	}
	return nil
}

// Get reads the whole object at key into memory.
func (s *S3Store) Get(ctx context.Context, key string) ([]byte, error) {
	out, err := s.client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		return nil, fmt.Errorf("blobstore: get %q: %w", key, err)
	}
	defer out.Body.Close()
	data, err := io.ReadAll(out.Body)
	if err != nil {
		return nil, fmt.Errorf("blobstore: read %q: %w", key, err)
	}
	return data, nil
}

// Exists reports whether key is present. A 404 (S3 NoSuchKey / MinIO NotFound)
// is reported as (false, nil); any other error propagates.
func (s *S3Store) Exists(ctx context.Context, key string) (bool, error) {
	_, err := s.client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(key),
	})
	if err == nil {
		return true, nil
	}
	// HeadObject reports a missing key as a generic smithy APIError — the code
	// is "NotFound" (S3) or "NoSuchKey" (some MinIO versions), not a typed
	// *types.NoSuchKey, because there is no response body to decode on a HEAD.
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "NotFound", "NoSuchKey":
			return false, nil
		}
	}
	return false, fmt.Errorf("blobstore: exists %q: %w", key, err)
}

// URI returns the s3://bucket/key string stored in the artifacts table and
// checkpoints.transcript_s3_uri. The scheme stays s3:// in local mode too — the
// endpoint is a deploy-time concern, not part of the stored reference.
func (s *S3Store) URI(key string) string {
	return "s3://" + s.bucket + "/" + strings.TrimPrefix(key, "/")
}

// Bucket returns the configured bucket name.
func (s *S3Store) Bucket() string { return s.bucket }
