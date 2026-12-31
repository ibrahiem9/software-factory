# Local Kubernetes loop example

This is a small, self-contained proof harness for the Software Factory
orchestration path on a local single-node Kubernetes cluster. It drives the
production `internal/orchestrator` reconciler and `internal/dispatcher` through
two real Kubernetes Jobs per run, with an in-cluster PostgreSQL database, a
host-side credential/model broker, sandboxed workers, and an authenticated
Chromium verification stage.

## What one run does

Given a technical document (`SPEC.md`, a small checklist document format):

1. `run.py` ensures the dedicated `factory-example` namespace, PostgreSQL
   Deployment/PVC, RBAC, NetworkPolicies, and run-scoped row-level-security
   tables exist.
2. For each run it creates a per-run PostgreSQL role and password, a browser
   bearer token, and a ConfigMap containing the document, then starts a
   controller Job.
3. The controller runs the production migrations, creates task #1 through the
   orchestrator store, and uses the production dispatcher to lease and create
   the build worker Job. It observes the Job's Kubernetes condition, reconciles
   the task to `completed`, then repeats the same path for task #2 (browser
   verification).
4. The build worker verifies its runtime sandbox, confirms it cannot read
   platform tables, requests model generation through the run-scoped
   `example_model` row, and writes the returned HTML plus its SHA-256 digest to
   `example_builds`.
5. The host broker (outside Kubernetes) fulfills the generation request. It
   checks authenticated access to the private repository configured by
   `EXAMPLE_GITHUB_REPO` with `gh`, invokes Codex CLI in an isolated temporary
   home, and writes the HTML back to that run's row.
6. The browser worker reads the artifact from PostgreSQL, starts a loopback
   preview that requires a bearer token and exchanges it for an HttpOnly session
   cookie, and drives Chromium with Playwright. It asserts unauthenticated `401`,
   missing-token `403`, login `204`, authorized `200`, the heading, all labeled
   checkboxes, the initial progress count, checking each item, and undo.
7. `run.py` validates the stored document digest and `browser_verified` flag,
   then writes the artifact, source document, and all pod logs to
   `<output>/<run-id>/`.

`--runs N` repeats the full submit-and-verify loop N times, each with a fresh
run ID, database role, secrets, controller Job, and worker Jobs.

## Prerequisites

- A local Kubernetes context with a StorageClass and an enforcing NetworkPolicy
  CNI (Rancher Desktop k3s is the default; k3d uses k3s as well). Default kind
  uses kindnet, which does not enforce NetworkPolicies, so use kind with a
  NetworkPolicy-capable CNI if you want the isolation checks to be meaningful.
- `kubectl`, `docker`, and Python 3 (host-side standard library only).
- `codex` CLI installed on the host.
- Model credentials for the host broker: either `DEEPSEEK_API_KEY` in the
  environment (selected automatically) or a signed-in native Codex CLI
  (`BROKER_MODEL=native`). Override the DeepSeek model or endpoint with
  `DEEPSEEK_MODEL` and `DEEPSEEK_BASE_URL` if needed.
- `EXAMPLE_GITHUB_REPO` set to a private `owner/repo` that the authenticated
  `gh` account can read. The broker treats this private repository lookup as
  the authenticated GitHub check, and the controller binds the same value into
  worker Jobs so the build worker must confirm the broker verified it.

The example defaults to `KUBE_CONTEXT=rancher-desktop`; set `KUBE_CONTEXT` to
the context name of another cluster. Its images are built locally and referenced
with `imagePullPolicy: Never`; kind/k3d users must load the images into the
cluster after building:

```bash
# Replace --context rancher-desktop with your Docker context if needed.
docker --context rancher-desktop build -t sf-loop-worker:local examples/local-loop
docker --context rancher-desktop build -t sf-loop-controller:local \
  -f examples/local-loop/controller.Dockerfile .

# Only needed outside Rancher Desktop's shared Docker/k3s image store:
kind load docker-image sf-loop-worker:local sf-loop-controller:local
# or: k3d image import -c <cluster-name> sf-loop-worker:local sf-loop-controller:local
```

## Run

```bash
cd examples/local-loop
export EXAMPLE_GITHUB_REPO=your-org/your-private-repo
PYTHONDONTWRITEBYTECODE=1 python3 run.py --runs 3 \
  --output /path/to/software-factory-loop-output
```

Each completed run is written to
`<output>/<run-id>/{SPEC.md,index.html,evidence.json}`. `evidence.json` records
the document and artifact digests, broker provider metadata, controller and
worker pod logs, runtime sandbox facts, and Chromium's authentication/status
checks.

## Clean up

Delete the example namespace when you no longer need the demo data:

```bash
kubectl --context rancher-desktop delete namespace factory-example
```

## What the run demonstrates

- **Kubernetes orchestration:** the production dispatcher performs lease,
  fleet-epoch, dispatch-intent, and Kubernetes create fencing, and the
  production reconciler owns task state transitions. No separate mock
  orchestrator is used.
- **Agent sandboxing:** worker Jobs run under the namespace's
  `restricted` Pod Security admission profile: UID/GID 10001, non-root,
  read-only root filesystem, all Linux capabilities dropped, no privilege
  escalation, `RuntimeDefault` seccomp, no service-account token, memory-backed
  `/dev/shm`, and a default-deny NetworkPolicy with explicit Postgres/DNS egress.
  Workers assert their runtime UID, read-only root, zero effective capabilities,
  `NoNewPrivs`, seccomp mode, and absent service-account token before doing work.
- **Shared state and handoffs:** the in-cluster PostgreSQL database holds both
  the production task/job state and the per-run build/browser handoff tables.
  Each run gets a scoped database role with row-level security; the build worker
  cannot read platform tables or another run's row. No Redis is used; the shared
  memory/handoff store is PostgreSQL with RLS.
- **Continuous build to completion:** after `run.py` submits a document, the
  controller dispatches the build stage, observes completion, dispatches the
  browser stage, and completes both tasks without a human step. The host broker
  answers the build worker's model request automatically. `--runs` repeats the
  whole lifecycle back to back.
- **Browser use:** the browser stage runs Chromium 156 via constrained Playwright
  inside the sandboxed worker and verifies real DOM behavior, not just string
  presence in HTML.
- **Authentication boundaries:** the worker pods never receive GitHub or model
  API credentials. The host broker holds them; workers receive only a per-run
  database URL and, for the browser stage, a per-run bearer token from a
  Kubernetes Secret. The preview exchanges the bearer token for an HttpOnly
  session cookie, and the worker verifies `401/403/204/200` before and after
  sign-in.

## Deliberate scope limits

This example is a proof of the orchestration boundary, not a full product
deployment:

- No Google Drive/AWS OAuth browser sign-in flow is implemented. The
  authenticated integrations demonstrated here are host-side GitHub CLI
  private-repository verification, host-side model API auth, scoped Postgres
  credentials, and the authenticated browser preview session.
- No Redis, payment handling, or agent email inboxes are included.
- `SPEC.md` validates one small checklist JSON format so browser verification
  can be deterministic. It does not exercise arbitrary repository ingestion,
  PR creation, or autonomous merge policy.
- The controller uses the production migrations and dispatcher/reconciler code
  against a dedicated example database (`software_factory_example`); it is not
  the long-lived production orchestrator Deployment.
