# Artifact intake and project lifecycle

## Manifest contract

Intake receives the bytes or immutable URI of the research artifact and a versioned manifest. Required fields: `project_key`, owning organization, private GitHub repository name, deliverable and audience, acceptance criteria, preview target, operator/reviewer identities, maximum run and daily spend, maximum concurrent Jobs, allowed capability profiles, and policy for optional milestone reviews. The manifest may include existing repository ID, toolchain image, check/acceptance commands, known dependencies, external resource checks, and a human-approved production change request. A missing value never implies an unbounded permission.

Validate repository ownership, artifact accessibility, reviewer identity, tool profile, budget, namespace uniqueness, and safe command configuration before creating side effects. Persist the exact manifest and artifact SHA-256 in MinIO and their references in Postgres. Reject conflicting content for the same project key/version. Repeated identical delivery returns the existing project/run and must not create duplicate repos, issues, or Jobs. Side effects use idempotency keys and reconcile after partial failures.

The first manifest format is YAML with a fixed `factory/v1` schema. Unknown fields and malformed costs fail validation. A representative request is:

```yaml
api_version: factory/v1
project_key: clinic-scheduler
version: 1
owner_org: acme
repo: acme/clinic-scheduler
namespace: factory-clinic-scheduler
artifact_sha256: <64 lowercase hex characters>
deliverable: Private clinic scheduling web app
audience: Clinic staff
acceptance_criteria: [Staff can create and view bookings]
run_budget_usd: 40
daily_budget_usd: 20
max_concurrent_jobs: 2
profiles: [github-code, browser-internal]
worker_image: worker-full@sha256:<image digest>
check_commands: [go test ./...]
acceptance_commands: [./scripts/check-booking-scenario]
preview_target: internal-k3d
plan_approver: <operator identity>
final_reviewer: <product owner identity>
milestone_reviews: []
```

F2 exposes `POST /factory/intakes` with multipart `manifest` (YAML) and
`artifact` (bytes), authenticated by `Authorization: Bearer <FACTORY_INTAKE_TOKEN>`.
The token, authenticated `FACTORY_OPERATOR_ID`, GitHub `GIT_TOKEN`, S3 credentials, and Kubernetes namespace RBAC
must be configured on the orchestrator before this route is enabled.
`FACTORY_ALLOWED_REVIEWERS` must list both named reviewers. A valid new delivery
returns HTTP 201 with `run_id` and `project_id`; an identical
delivery returns HTTP 200 with the same IDs. A changed manifest or artifact for
the same project key and version returns HTTP 409. An unavailable provider
returns HTTP 503; the durable reservation is retried by the reconciler every
15 seconds. No issue or worker Job is created at intake.
For a new version of an existing project, the operator must also send
`X-Factory-Approve-Version: <version>`; that approval and the configured
operator identity are recorded in the audit log. Existing repository IDs are
checked without attempting repository creation.

`FACTORY_ALLOWED_IMAGES` is a comma-separated allowlist of pinned image
digests. The current F2 policy caps `max_concurrent_jobs` at four and allows
`github-code` and `browser-internal` profiles and `internal-k3d` preview. These
fields are recorded for future policy enforcement; intake does not grant tools
or start autonomous work. The legacy issue ingress hides factory projects. F3 supplies a separate
operator-controlled [planning and stub scheduling API](issue-planning.md); real
factory execution remains disabled pending F4.

`artifact_sha256` must match the uploaded bytes. Image references must resolve to an allowed digest, and commands run as argv entries from approved project configuration; the factory does not execute arbitrary shell text from the research artifact. `repo` may be an existing private repository owned by `owner_org`; the operator must have create/read/write rights. `max_concurrent_jobs` is at least one and is also capped by platform policy. Optional fields have no privilege-bearing defaults: absent profiles mean no external tools, absent acceptance commands block plan approval until the operator supplies a functional acceptance scenario, and absent reviewers fail validation. A changed manifest version requires a new explicit approval and run.

## State machine

`received → validated → plan_proposed → plan_approved → executing → preview_ready → awaiting_taste → accepted` is the happy path. `rejected_taste` returns to issue planning/execution; `paused_security`, `paused_approval`, `stopped_global`, and `failed` retain evidence and an explicit resume decision. A run cannot become `accepted` while required issues, checks, external verification, or final verdict are pending. The global stop applies across states and prevents side effects.

The proposed issue plan identifies a source excerpt or artifact location, deliverable, acceptance checks, owner profile, estimated cost, and prerequisite issue IDs for every issue. Validate its dependency DAG and issue scope. Create issues only in the selected private GitHub repo, with stable factory IDs in issue bodies so retries find existing issues. Independent issues may run together; dependent issues wait for merged and verified predecessors. On issue changes, revalidate the DAG and budget before scheduling.

The plan approval records the exact issue-plan digest. Any later change to scope, dependency edges, profile or budget returns to `plan_proposed`; routine worker edits within an approved issue do not. A task becomes `ready` only when all predecessors have merged and their required integration checks passed. Dispatch orders ready work by dependency depth and issue number for repeatability, while honoring the per-project and global concurrency caps. Lease expiry requeues an issue only after confirming no active Job or PR side effect remains.

## Failure behavior

- Failed checks return the failure output to the same worker for a bounded correction loop. Exhausted attempts block the issue with evidence; no merge occurs.
- A security concern or requested capability outside the profile pauses only the affected issue and descendants. A human may deny, grant a scoped exception, or revise the plan; the decision is audited.
- A production infrastructure/SRE change with possible uptime impact pauses before any apply or cutover even if code review and tests pass. See [permissions](agent-permissions.md).
- Duplicate webhooks, issue polls, artifact deliveries, and Job completions are idempotent. A reconciler resumes safe incomplete side effects after a restart; it does not repeat a merge or external contact.
- A rejected final taste review records the reasons and creates linked correction issues. The preview remains internal, and the run cannot be marked accepted until a new verdict is recorded.

The [worked example](worked-example.md) supplies concrete IDs and evidence shapes.
