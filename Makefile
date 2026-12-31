# Makefile — existing local harness test depths.
#
# `make smoke` chains the bring-up scripts and asserts the local stub path
# end-to-end on a fresh (or warm) k3d cluster, targeting <90s.
#
#   make smoke   — full chain: prereqs -> cluster -> secrets -> images -> deploy -> assert
#   make deploy / build-images / cluster-up / cluster-down — individual steps
#
# full + soak share the same deploy path; their extra observability/assertions
# land with A18 (Prometheus + `make full`) and A20 (soak + CI).

SHELL := /usr/bin/env bash
SCRIPTS := local/scripts
CLUSTER := agent-local

.PHONY: help smoke f3-smoke f4-smoke full soak build-images deploy cluster-up cluster-down clean dev-tools tilt tilt-down

help:
	@echo "Targets:"
	@echo "  smoke         end-to-end smoke test (<90s): bring up + assert §4.1"
	@echo "  full          real-Claude end-to-end (<20m): bring up + Prometheus + assert §4.2"
	@echo "  soak          sustained load (serial + concurrent + approval run) + cleanup checks"
	@echo "  build-images  build + k3d-import orchestrator/dispatcher/worker/fake-slack"
	@echo "  deploy        stand up the harness + seed project row + Gitea webhook"
	@echo "  cluster-up    create the k3d cluster"
	@echo "  cluster-down  delete the k3d cluster"
	@echo "  clean         cluster-down"
	@echo "  dev-tools     install pinned tilt + air for the hot-reload loop (A19)"
	@echo "  tilt          run the Tilt hot-reload inner loop (after cluster-up + deploy)"
	@echo "  tilt-down     stop Tilt and remove the resources it manages"

# Full smoke chain. RUNTIME_ADAPTER=stub is the harness-config default, so no
# per-target override is needed; LOCAL_PROFILE is exported for forward-compat.
smoke: export LOCAL_PROFILE=smoke
smoke:
	$(SCRIPTS)/check-prereqs.sh
	$(SCRIPTS)/cluster-up.sh
	$(SCRIPTS)/seed-secrets.sh
	$(SCRIPTS)/build-images.sh $(CLUSTER)
	$(SCRIPTS)/deploy.sh
	$(SCRIPTS)/smoke.sh

build-images:
	$(SCRIPTS)/build-images.sh $(CLUSTER)

deploy:
	$(SCRIPTS)/deploy.sh

cluster-up:
	$(SCRIPTS)/cluster-up.sh

cluster-down:
	$(SCRIPTS)/cluster-down.sh

clean: cluster-down

# Hot-reload inner loop (objective A19). dev-tools installs the pinned, OPTIONAL
# tilt + air (smoke/full/soak and CI never need them). tilt runs the loop: edit
# a .go file under cmd/orchestrator, cmd/dispatcher, or internal/ and air
# rebuilds the binary in-pod in <10s. Requires cluster-up + deploy first (Tilt
# reuses the platform services + ConfigMaps that deploy.sh stands up).
dev-tools:
	$(SCRIPTS)/install-tools.sh

tilt:
	tilt up -f local/tilt/Tiltfile

tilt-down:
	tilt down -f local/tilt/Tiltfile

# Full chain (objective A18). Same bring-up as smoke, but LOCAL_PROFILE=full
# makes build-images.sh also build worker-full (real Claude CLI) and deploy.sh
# install kube-prometheus-stack + flip the harness to RUNTIME_ADAPTER=claude.
# Needs a real ANTHROPIC_API_KEY in .env.local (seed-secrets seeds it; the
# worker runs real Claude Code). Targets <20m end-to-end. See §"Test depths".
full: export LOCAL_PROFILE=full
full:
	$(SCRIPTS)/check-prereqs.sh
	$(SCRIPTS)/cluster-up.sh
	$(SCRIPTS)/seed-secrets.sh
	$(SCRIPTS)/build-images.sh $(CLUSTER)
	$(SCRIPTS)/deploy.sh
	$(SCRIPTS)/full.sh

# Soak chain (objective A20). Same stub bring-up as smoke, then soak.sh drives
# sustained load (serial + concurrent tasks + one approval-flow run) and asserts
# cleanup invariants (queue drains, no stuck leases, no orphaned worker pods,
# Gitea/MinIO stay responsive). A deterministic wrapper on the same deploy path,
# not a different environment. See docs/local-deployment.md.
soak: export LOCAL_PROFILE=smoke
soak:
	$(SCRIPTS)/check-prereqs.sh
	$(SCRIPTS)/cluster-up.sh
	$(SCRIPTS)/seed-secrets.sh
	$(SCRIPTS)/build-images.sh $(CLUSTER)
	$(SCRIPTS)/deploy.sh
	$(SCRIPTS)/soak.sh

# Operator-controlled F3 smoke: real Postgres, local fake GitHub/Kubernetes APIs.
# Require the database rather than reporting a skipped smoke as a pass.
f3-smoke:
	@if [ -z "$$PGTEST_DSN" ]; then echo "PGTEST_DSN must point to a disposable Postgres database" >&2; exit 1; fi
	go test -count=1 -v ./internal/planning -run '^TestF3HTTPDispatcherSmoke$$'

# Controlled F4 safety smoke: real Postgres/HTTP, fake external Kubernetes API.
f4-smoke:
	@if [ -z "$$PGTEST_DSN" ]; then echo "PGTEST_DSN must point to a disposable Postgres database" >&2; exit 1; fi
	go test -count=1 -v ./internal/dispatcher -run '^TestF4'
