package intake

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/ibrahiem9/software-factory-public/internal/blobstore"
)

type Repository interface {
	EnsurePrivateRepo(context.Context, string, string) (int64, error)
	FindPrivateRepo(context.Context, string, string) (int64, bool, error)
}
type Namespaces interface {
	Ensure(context.Context, string, string) error
}

type Service struct {
	Safety     SafetyGate
	Store      Store
	Blobs      blobstore.BlobStore
	Repos      Repository
	Namespaces Namespaces
	Policy     Policy
	Actor      string
}

var ErrInvalid = errors.New("invalid factory intake")

func (s *Service) Deliver(ctx context.Context, manifest, artifact []byte, approvedVersion int) (Record, bool, error) {
	ctx, err := pinSafety(ctx, s.Safety)
	if err != nil {
		return Record{}, false, err
	}
	m, manifestSHA, err := Decode(manifest, artifact, s.Policy)
	if err != nil {
		return Record{}, false, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	unlock, err := s.Store.Lock(ctx, m.ProjectKey)
	if err != nil {
		return Record{}, false, err
	}
	defer unlock()
	if err := s.Store.Check(ctx, m, manifestSHA, string(manifest), approvedVersion); err != nil {
		return Record{}, false, err
	}
	if m.ExistingRepoID != 0 {
		if err := checkSafety(ctx); err != nil {
			return Record{}, false, err
		}
		id, exists, err := s.Repos.FindPrivateRepo(ctx, m.OwnerOrg, strings.TrimPrefix(m.Repo, m.OwnerOrg+"/"))
		if err != nil {
			return Record{}, false, err
		}
		if !exists || id != m.ExistingRepoID {
			return Record{}, false, ErrConflict
		}
	}
	artifactKey := fmt.Sprintf("research/%s/%s/%s", m.OwnerOrg, m.ProjectKey, m.ArtifactSHA256)
	manifestKey := fmt.Sprintf("research/%s/%s/manifests/%s", m.OwnerOrg, m.ProjectKey, manifestSHA)
	// Content-addressed writes can be safely retried after a lost response. The
	// database never points to an object until both writes have succeeded.
	for _, object := range []struct {
		key         string
		body        []byte
		contentType string
	}{{artifactKey, artifact, "application/octet-stream"}, {manifestKey, manifest, "application/yaml"}} {
		if err := checkSafety(ctx); err != nil {
			return Record{}, false, err
		}
		exists, err := s.Blobs.Exists(ctx, object.key)
		if err != nil {
			return Record{}, false, err
		}
		if exists {
			if err := checkSafety(ctx); err != nil {
				return Record{}, false, err
			}
			stored, err := s.Blobs.Get(ctx, object.key)
			if err != nil {
				return Record{}, false, err
			}
			if !bytes.Equal(stored, object.body) {
				return Record{}, false, ErrConflict
			}
		} else {
			if err := checkSafety(ctx); err != nil {
				return Record{}, false, err
			}
			if err := s.Blobs.Put(ctx, object.key, object.body, object.contentType); err != nil {
				return Record{}, false, err
			}
		}
	}
	if err := checkSafety(ctx); err != nil {
		return Record{}, false, err
	}
	r, created, err := s.Store.Reserve(ctx, m, manifestSHA, s.Blobs.URI(manifestKey), s.Blobs.URI(artifactKey), string(manifest), s.Actor)
	if err != nil {
		return Record{}, false, err
	}
	if err := s.provision(ctx, &r, m); err != nil {
		return r, created, err
	}
	return r, created, nil
}

func (s *Service) provision(ctx context.Context, r *Record, m Manifest) error {
	if err := checkSafety(ctx); err != nil {
		return err
	}
	if !r.RepoReady {
		var id int64
		var err error
		if m.ExistingRepoID != 0 {
			var exists bool
			id, exists, err = s.Repos.FindPrivateRepo(ctx, m.OwnerOrg, strings.TrimPrefix(m.Repo, m.OwnerOrg+"/"))
			if err == nil && !exists {
				return ErrConflict
			}
		} else {
			id, err = s.Repos.EnsurePrivateRepo(ctx, m.OwnerOrg, strings.TrimPrefix(m.Repo, m.OwnerOrg+"/"))
		}
		if err != nil {
			return fmt.Errorf("ensure private repository: %w", err)
		}
		if m.ExistingRepoID != 0 && m.ExistingRepoID != id {
			return ErrConflict
		}
		if err := s.Store.MarkRepo(ctx, r.ID, id); err != nil {
			return err
		}
		r.RepoID.Int64, r.RepoID.Valid, r.RepoReady = id, true, true
	}
	if !r.NamespaceReady {
		if err := checkSafety(ctx); err != nil {
			return err
		}
		if err := s.Namespaces.Ensure(ctx, m.Namespace, m.ProjectKey); err != nil {
			return fmt.Errorf("ensure namespace: %w", err)
		}
		if err := s.Store.MarkNamespace(ctx, r.ID); err != nil {
			return err
		}
		r.NamespaceReady = true
	}
	if r.Status != "ready" {
		if err := checkSafety(ctx); err != nil {
			return err
		}
		if err := s.Store.MarkReady(ctx, r.ID); err != nil {
			return err
		}
		r.Status = "ready"
	}
	return nil
}

// Reconcile is safe after a process restart or a lost provider response.
// Each remote ensure checks existing state before creating anything.
func (s *Service) Reconcile(ctx context.Context) error {
	ctx, err := pinSafety(ctx, s.Safety)
	if err != nil {
		return err
	}
	pending, err := s.Store.Pending(ctx)
	if err != nil {
		return err
	}
	var failures []error
	for _, item := range pending {
		unlock, err := s.Store.Lock(ctx, item.ProjectKey)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		var m Manifest
		err = yaml.Unmarshal([]byte(item.ManifestYAML), &m)
		if err == nil {
			err = s.provision(ctx, &item, m)
		}
		unlock()
		if err != nil {
			failures = append(failures, fmt.Errorf("reconcile %s v%d: %w", item.ProjectKey, item.Version, err))
		}
	}
	return errors.Join(failures...)
}
