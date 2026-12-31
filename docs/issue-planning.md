# F3 issue planning and controlled scheduling

The planning API accepts
operator-authored proposals; it does not ask a model to generate a plan. The
operator reviews artifact citations and acceptance checks before approving.
F4 is still the gate for unattended execution. No production runtime selector,
autonomous scheduling loop, factory lease reclamation or factory infra retry is
available. Legacy harness projects retain their existing behavior.

## Operator API

Apply migration `000010_factory_plans` through the existing migration Job.
Planning is enabled alongside intake by `FACTORY_INTAKE_TOKEN`, using the same
Bearer authentication and configured `FACTORY_OPERATOR_ID`. The operator must
match the intake manifest's `plan_approver`. Only the latest, fully provisioned
manifest version can be changed or scheduled.

| Method and route | JSON body | Effect |
| --- | --- | --- |
| `GET /factory/runs/{run}/plan` | — | Current proposal, revision, digest, approval and issue states |
| `POST /factory/runs/{run}/plan` | `{"plan":{"issues":[...]}}` | Validate and persist proposal |
| `POST /factory/runs/{run}/approve` | `{"digest":"<returned digest>"}` | Approve this exact proposal revision |
| `POST /factory/runs/{run}/publish` | `{"digest":"..."}` | Find/create approved GitHub issues; safe to retry |
| `POST /factory/runs/{run}/smoke-schedule` | `{"digest":"..."}` | Recheck remote content and queue ready stub tasks |
| `POST /factory/runs/{run}/issues/{id}/outcome` | See below | Record operator merge/verification or blocked evidence |

Example issue entry (costs are integer cents):

```json
{
  "id": "booking-api",
  "title": "Persist staff bookings",
  "deliverable": "Create and read booking endpoints",
  "source": {
    "artifact_sha256": "<intake artifact SHA-256>",
    "location": "page 2, staff workflow",
    "excerpt": "Staff can create and view bookings"
  },
  "acceptance_checks": ["Create a booking, reload, and retrieve it by ID"],
  "profile": "github-code",
  "estimate_cents": 400,
  "prerequisites": []
}
```

Prerequisites refer to plan-local IDs, including not-yet-created issues. Every
entry needs a matching immutable artifact hash, location and excerpt,
deliverable, checks, manifest-approved profile and positive estimate. The plan
has 1–200 issues and its estimates cannot exceed the manifest run budget.
Manifest acceptance commands are required. Unknown IDs, self-edges, duplicate
IDs/edges and cycles fail before publication. Citations and acceptance prose are
reviewed by the operator; F3 does not prove that a cited excerpt entails a task
or run the proposed functional checks.

## Approval and replay

Issues and prerequisite lists are sorted for canonical JSON; absent prerequisite
lists become empty arrays. Every changed proposal receives a persisted revision
UUID. The returned digest is SHA-256 of
`run_id + ":" + revision + ":" + SHA256(canonical_plan_JSON)` (lowercase hex).
The canonical JSON is the Go `Plan` encoding in `internal/planning/plan.go`.
This binds approval to the exact content and revision, including an A→B→A scope
change. Identical current proposals return the same revision and approval.

Postgres stores the current document, edges, approval actor/time and digest.
Audit events retain each full proposal with its revision, publication decisions,
reservations, approval and outcome evidence. Revisions cancel old queued work
and clear approval; active leased/running Jobs cause HTTP 409 until an operator
quiesces them. Old tasks, charges and remote issues remain as history.

Each published body contains the content-addressed artifact URI, citation,
acceptance checks, profile, estimate, prerequisite plan IDs and marker
`<!-- factory-issue:<run>:<digest>:<id> -->`. Publication scans all pages of open
and closed GitHub issues, excluding PRs. A create with a lost response is found
on replay by its marker. Database locking serializes publishers; a durable publication intent commits
before each issue's first remote create attempt, and each issue link commits
separately. After an interrupted attempt, restart performs lookup only: if the
issue is still absent it parks with HTTP 409 rather than issuing another POST
while the first request might be in flight. An issue that becomes visible later
is recovered on the next publication request. If no issue was ever created, an
operator must reconcile the provider and use a fresh explicitly approved
manifest/plan revision; F3 exposes no automatic intent reset. A conflicting
marker fails closed. Publication is explicitly retried by the operator, not a background
controller. The authenticated GitHub destination comes from the ready private
intake, never from proposal text. The provider rechecks repository ownership/name
and privacy before publishing artifact excerpts.

Before each smoke scheduling request, remote issue title/body must still match
approved content. Drift clears approval and blocks leases until review. A new
scope belongs in a new proposal; unchanged scope can be restored remotely and
explicitly approved again. F3 has no webhook that continuously monitors edits
after this check, and real factory worker execution remains disabled.

## Readiness, budgets and outcomes

Ready roots can queue together. Ready work is ordered by dependency depth and
GitHub issue number. Tasks and initial Jobs are inserted with their reservation
in one transaction. Run accounting conservatively counts all project work,
including retired revisions and prior manifest versions, using the greater of
estimated reservation and recorded spend per task. UTC daily accounting counts
today's reservations/spend and all outstanding queued/leased/running reservations
from previous days. Reservations are not refunded automatically. Budget waits
and transitive blocked dependencies expose a reason on the issue record.

The dispatcher serializes capacity checks with leasing, including across
replicas. Factory Jobs count against the manifest project cap and a platform cap
of four active Jobs (configurable through `PGStore.GlobalMaxJobs` for embedded
callers; the deployment uses four). All active legacy Jobs count toward the factory capacity check; legacy
leases retain their previous behavior. Approval, latest manifest, prerequisites,
actual run/day spend and task halt state are checked again at lease time.

F4 now replaces the earlier factory stub renderer with an isolated broker-backed
smoke Job. It ignores project image, command and environment overrides and
receives no platform credentials, mounts or service-account token. It only
validates its exact short-lived grant and records stub completion; it does not
clone repositories, call a model, push a branch, open a PR or write S3. Intake
reconciles a fixed namespace dispatcher Job RoleBinding. See the
[F4 runbook](fleet-safety.md) for stop, recovery and the remaining external
credential/revocation gate. The fake-API smoke does not certify live namespace
RBAC. Expired factory leases and infra failures remain parked for explicit
operator investigation, and ambiguous dispatch intents block recovery.

Worker success or an open PR never unlocks descendants. After the Job is terminal,
the operator can attest:

```json
{
  "digest": "<current digest>",
  "state": "merged_verified",
  "evidence": "PR #12 merged at <SHA>; required integration checks passed at <SHA>, <evidence URL>",
  "merged": true,
  "verified": true
}
```

Both booleans and nonempty evidence are mandatory. This is an authenticated human
attestation, not independent provider verification; F5 supplies automated reviewer
and merge evidence. A blocked result uses `state: "blocked"`, evidence and false
booleans. Descendants stay waiting, including through restarts; an operator must
revise the plan to recover blocked work. Duplicate identical outcomes are no-ops.

## Acceptance verification

Run with a disposable Postgres database, using the existing CI service or a local
`postgres:16-alpine` container:

```sh
PGTEST_DSN='postgres://.../disposable?sslmode=disable' make f3-smoke
PGTEST_DSN='postgres://.../disposable?sslmode=disable' go test -p 1 ./...
PGTEST_DSN='postgres://.../disposable?sslmode=disable' go test -race ./internal/planning ./internal/dispatcher ./internal/gitprovider
PGTEST_DSN='postgres://.../disposable?sslmode=disable' go test -tags=integration ./internal/dispatcher
```

The F3 tests use disposable schemas. They cover exact approval, changed scope,
restored scope, cycle rejection, duplicate and partial issue publication, lost
provider responses, not-yet-visible in-flight creates, controller restart,
concurrent execution and lease requests,
project/global capacity, day boundaries, persistent spend, blocked descendants,
and merged-plus-verified readiness. The controlled HTTP/provider/dispatcher smoke
uses real Postgres and fake remote HTTP/Kubernetes surfaces; it creates no real
GitHub issues and invokes no model. `make smoke` remains the separate full local
k3d harness gate. A controlled test pass does not certify F4 or enable autonomy.
