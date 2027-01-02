# Engineering notes

## Local development

- Check the Go version required by new dependencies after running `go mod tidy`. Reconcile `go.mod`, the build images and `local/.tool-versions` together.
- Verify that the live-reload tool builds with the development image's Go version. Size the Pod for the compiler as well as the running service.
- Build minimal, synthetic fixtures around the protocol fields the parser consumes. Include optional events, such as rate-limit updates, when testing stream handling.
- Test shell scripts on the supported macOS Bash version. Under `set -u`, exercise both empty and populated optional argument arrays.

## Storage and recovery

- Cast bound parameters passed to polymorphic PostgreSQL JSON builders. Run the persisted path against PostgreSQL.
- Verify that the Kustomize migration bundle contains every up and down migration. Database tests load files from disk and cannot catch omissions in the deployment bundle.
- Commit the intent to create a remote issue before contacting the provider. After an ambiguous response, reconcile using the stored marker. Retrying the creation can duplicate an issue.
- Bound dispatch attempts even when every Job submission fails. Counting only successful submissions allows a rejected Job to exhaust a dispatcher pass.
- Protect append-only tables against both row changes and statement-level truncation. Run destructive checks on a disposable database with a verified identity.

## Verification

- Exercise HTTP handlers through the deployed router so tests cover route registration and authorization.
- Preserve the distinction between absent evidence and an explicit zero when decoding limits, confidence and correction counts. Cover missing, null and zero fields separately.
- Normalize a fresh copy of a plan before sorting nested slices. Check that canonicalization preserves the caller's input.
- Collect Pod status, events, logs and volume state after a rollout timeout. A timeout alone cannot distinguish an image pull failure from a readiness problem.
- Configure artifact upload to include required hidden result files and fail when they are missing.
- When a BlobStore key layout changes, update every smoke/full MinIO assertion in the same change; a hardcoded legacy prefix silently stops covering the new layout.
- Run build-tagged migration reversibility tests on a disposable database. Check the environment needed for each integration suite.
