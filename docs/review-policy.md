# F5 evidence preflight

The offline evaluator in `internal/reviewpolicy` and the `cmd/review-evaluate` command check a supplied evidence packet against the supplied policy at the evaluation time. An `evidence_passed` result records that comparison. The operator can archive the packet and result. Provider verification and merge authorization require separate checks.

The reviewer-Job and policy-gated merge workflow below (R1–R3) is implemented
and opt-in per project. Preview deployment, production activation and the
remaining F4 credential/revocation adapters remain disabled. Existing F3
outcomes still use operator attestations.

## Reviewer Jobs and policy-gated merge (R1–R3)

When `projects.review_enabled` is true, a completed run that opened a PR does not
finish the task. The orchestrator enqueues a fresh-context `kind='review'` Job
(`JOB_MODE=review`) for the task branch. The reviewer Job:

1. Resolves the open PR for its exact head/base branch pair and pins its clone
   to the PR head SHA (a moved branch fails the Job rather than reviewing a
   different commit).
2. Reads the issue and the bounded PR diff, and runs the configured model
   adapter once with `prompts/review.md` — an adversarial reviewer persona with
   no author session or reasoning.
3. Writes a strict JSON verdict to `/workspace/review-verdict.json`
   (`decision`, `confidence`, `risk`, `summary`, and an explicit `findings`
   array where every finding has severity, an explicit boolean security flag,
   evidence and body). Unknown, duplicate, missing or oversized fields fail the
   Job.
4. Applies deterministic policy in `internal/review`: low confidence below
   `projects.min_review_confidence`, security or production-uptime risk,
   high/critical findings and any security finding always become
   `human_review`; the model cannot waive these boundaries.
5. Submits the corresponding provider review (`APPROVE`, `REQUEST_CHANGES` or
   an escalating `COMMENT`) bound to the exact PR head SHA. The reviewer token
   comes from `reviewer-git-token` (`REVIEW_GIT_TOKEN_SECRET_NAME`) or a GitHub
   App installation token minted from `REVIEW_APP_ID` /
   `REVIEW_APP_INSTALLATION_ID` / `reviewer-app-private-key`. If the reviewer
   identity equals the PR author (or GitHub refuses self-approval), the Job
   downgrades to `COMMENT`/`human_review` instead of claiming approval.
6. Records the verdict and provider review identity in `task_reviews`, pins
   `tasks.pr_number`, and finishes the Job in one transaction guarded by the
   fleet stop epoch.

The orchestrator's review gate then acts on the recorded result:

- `review_passed` with `auto_merge=false` completes the task and leaves the PR
  open for a human merge.
- `review_passed` with `auto_merge=true` runs `attemptReviewMerge`: it re-reads
  the live PR, requires the reviewed head/base SHA/ref to match, requires a
  distinct provider approver identity, validates configured required checks
  against the exact head, verifies the provider APPROVED review for the exact
  commit, checks branch/review/admin/force-push protection unless the project
  has the explicit `allow_unprotected_merge` override, rechecks the fleet stop
  epoch, and calls the provider merge API with the exact reviewed `sha`. The
  merged commit is recorded on the task and in `audit_events`.
- `review_changes_requested` enqueues at most two correction runs
  (`correction_rounds`), copying the reviewer summary/findings into
  `tasks.review_feedback` for the next run prompt, then enqueues a second review
  (`review_rounds`). Exhausted limits block and escalate.
- `review_human_review`, `review_failed` or any merge-gate failure marks the
  task `blocked`, writes the reasons and reviewed SHA to `audit_events`, and
  sends an approval notification with the reviewer summary.

The orchestrator also observes the Kubernetes Job condition for every
reconciled row whose job is `leased` or `running`. If the Job is `Failed` or
`Complete` but the worker never recorded a result, it marks the job row
`failed`/`infra_error` in the same reconcile pass, guarded by the live fleet
epoch and excluding unresolved dispatch intents. A dead worker therefore
enters the normal retry or escalation path immediately instead of leaving the
task `in_progress` until the two-hour lease expires. A missing Job is treated
as active; lease expiry remains the fallback.

`allow_unprotected_merge` is an explicit operator override for repositories
where GitHub's classic branch-protection API is unavailable (for example a
private repository on a free plan). It only relaxes the branch-protection
check; exact SHA binding, required checks, independent provider approval,
review evidence and fleet-stop checks remain mandatory. It defaults to false.

Risk classification distinguishes preparing a migration from applying it: a
PR that only adds a reviewed migration file and does not execute it is `low`
unless it broadens security boundaries, grants privileges, rewrites or deletes
data, or can affect running production services on merge. Production
application/cutover remains a separate human-approved operation.

## Trust boundary

The caller must load policy from operator-controlled configuration and collect
authenticated evidence. Issue text, repository content, model output and a
worker-authored JSON packet cannot establish policy, risk classification,
reviewer independence or successful checks. Distinct Job IDs are a consistency
check, not proof of independent model contexts. The evaluator compares evidence
identities and timestamps; it does not fetch evidence URIs or validate their
contents. The local command is an inspection tool, not an authorization API.

Each evidence record binds repository, run, PR number, full lowercase commit
SHA, operator policy revision and policy SHA-256. New packets can also bind an
exact `base_sha` and `base_ref`, repeated in every check and reviewer target;
live inspection requires both as described below. `PolicyDigest` hashes the
validated policy JSON with required checks sorted as a set. Thresholds, budgets
and requirements are bound even if a revision label is accidentally reused.
The trusted loader must still assign a new revision when requirements change.
Evidence from a previous head, another run or a different policy is rejected.
The opt-in live inspection below reads the current GitHub PR identity. Supplying
an old packet and old target to the offline tool or ordinary archive GET still
does not establish current branch identity.

## Evaluation rules

- Operator policy requires at least one repository check (`checks`) and one
  externally configured acceptance check (`acceptance`). Configured external
  resource checks use phase `external`. Names are qualified by phase.
- Each required check needs exactly one matching record, status `passed`, an
  explicit zero exit code, an evidence URI and a recent observation. Duplicate
  records fail even when one passes. Additional unconfigured checks cannot
  satisfy requirements and do not affect the decision.
- Evidence must predate or equal the trusted evaluation clock and be strictly
  younger than `max_evidence_age_ns`. Equality with the age limit is expired.
- Reviewer evidence needs the same target binding, a separate Job identity,
  an explicit `approve` or `request_changes`, and explicit finite confidence in [0, 1].
  Missing or unknown risk/verdict/severity fails closed. Findings must be an
  explicit list (empty is allowed); each needs evidence and an explicit boolean
  security classification. Omitted/null security classification blocks.
- Low confidence, high/critical findings, any security finding, and security or
  production uptime changes require human review. A reviewer approval cannot
  waive these gates. Human review does not waive failing or missing evidence.
- Correction rounds count completed worker corrections (0–2). Review rounds
  count review attempts including the current verdict (1–2). Operator limits
  may be stricter but cannot raise either cap above two. Limits and the completed
  correction count must be explicit; missing/null is invalid. Exceeded caps block;
  a rejection also blocks when either remaining correction or review budget is
  exhausted. Approval on the final allowed round can pass. This component does
  not schedule retries or escalate via external messages.

Decision precedence is `blocked`, then `human_review`, then `changes_requested`,
then `evidence_passed`. All reasons are retained in evaluation order. The result
includes the evaluated target, timestamp, actual policy digest and packet
SHA-256. The packet digest hashes its typed Go JSON serialization, retaining
evidence array order and timestamp representation; input whitespace/key order
do not affect it. It identifies the supplied evidence, not its authenticity.
Invalid policy or non-JSON numeric values block before their digest is available.

## Local inspection

```sh
go run ./cmd/review-evaluate -policy policy.json -policy-digest
go run ./cmd/review-evaluate -policy policy.json -packet packet.json
```

Use the digest command to populate `policy_sha256` in the packet target and all
check/reviewer targets before collecting evidence. It exits 0 for valid policy
and 2 for invalid input/output; a digest does not approve that policy.

Build the binary when scripting exit statuses: it exits 0 for `evidence_passed`,
1 for other decisions, and 2 for input/output errors. `go run` wraps nonzero
program exits. JSON files are limited to 4 MiB each; duplicate fields, unknown
fields (including incorrect casing) and trailing documents are rejected. JSON
parsing does not authenticate the files.

Example operator policy (15-minute evidence lifetime, expressed in nanoseconds):

```json
{
  "revision": "operator-policy-1",
  "required_checks": [
    {"phase": "checks", "name": "go-test"},
    {"phase": "acceptance", "name": "project-scenario"},
    {"phase": "external", "name": "browser-scenario"}
  ],
  "minimum_confidence": 0.9,
  "max_evidence_age_ns": 900000000000,
  "max_correction_rounds": 2,
  "max_review_rounds": 2
}
```

A packet contains `target`, `author_job_id`, `risk`, `correction_rounds`,
`review_rounds`, `checks` and `review`. Every check and review repeats `target`,
`observed_at` (RFC3339) and `uri`. A target contains `repository`, `run_id`,
`pull_request`, `head_sha`, `policy_revision` and `policy_sha256`, plus `base_sha` and `base_ref`
for live preflight. Each check adds `phase`, `name`,
`status` and `exit_code`; a review adds `job_id`, `decision`, `confidence` and
`findings`. A finding contains `severity`, `security` and `evidence`.
`cmd/review-evaluate/main_test.go` constructs and serializes a complete packet
and exercises the command with passing and expired evidence.

## Durable operator attestations

The opt-in `internal/reviewarchive` service stores typed packets, operator policy
snapshots and preflight results in Postgres (migration 000013). It is an evidence
archive, not an authorization service. `provenance: operator_attestation` means
only that a holder of the configured operator token submitted these assertions.
It does not authenticate workers, reviewers, external services, observation
timestamps, risk labels, evidence URIs or their contents. It does not fetch URIs.
Never submit credentials or unnecessary private source content in packets.

Configure these **only on the orchestrator**, keeping the token out of worker
Jobs and project environment. The default deployment does not enable the API:

- `FACTORY_REVIEW_TOKEN`: dedicated operator bearer secret.
- `FACTORY_REVIEW_POLICY_FILE`: trusted read-only operator JSON policy file,
  decoded strictly and validated once at startup. No request can replace it.
- `FACTORY_OPERATOR_ID`: the configured identity recorded on submissions and audit.

If either review setting is present, all three settings and a valid policy are
required; partial, missing or invalid policy configuration fails startup. Policy
changes require a restart and a new operator revision. The policy-content digest
also catches content changes made under an accidentally reused revision label.
Use a protected internal connection for these bearer-authenticated endpoints.

The real orchestrator router exposes:

```text
POST /factory/runs/{run}/review-evidence/{submission}
GET  /factory/runs/{run}/review-evidence/{submission}
Authorization: Bearer <FACTORY_REVIEW_TOKEN>
```

`run` is an existing intake UUID; `submission` is a caller-chosen nonzero UUID
that must be saved before POST so an interrupted request can be retried safely.
The POST body is the same packet JSON used by the offline evaluator. Its run ID
must be the canonical route UUID, repository must equal the intake project's
stored repository, and target must bind the configured policy revision/digest.
PR and full lowercase head/base SHAs are validated assertions, **not
provider-resolved identities**. A target mismatch is HTTP 400, absent run/submission is 404, and
unavailable storage is 503. Duplicate/unknown/mis-cased fields, trailing documents
and input over 4 MiB are rejected. Extra fields cannot claim an actor or policy.

A successful POST returns HTTP 200 even if its preflight is `blocked`,
`human_review` or `changes_requested`: those results are valuable evidence and
must be inspected explicitly. The response contains `packet`, `policy`, actor,
stop epoch, `recorded_result` and `current_preflight`. It changes no task, Job,
plan outcome or dependency state and does not consume or authorize retry rounds.
Missing checks and other invalid evidence remain blocked by the same evaluator.

The submission ID binds run, actor, policy digest and typed packet digest.
Identical concurrent/restarted retries return the original recorded result with
no duplicate audit. Reusing it for different content or actor is HTTP 409;
submit a new UUID for a new attempt. Content-equivalent policies share a digest
regardless of required-check ordering; the first snapshot is retained. Distinct
submission IDs can intentionally retain the same evidence. Policy binding is
validated before replay, so a POST under a changed policy must use evidence
bound to that policy; historical records remain available through GET.

The evidence row and `factory_review_evidence_recorded` audit event commit in one
transaction. Database triggers reject normal UPDATE/DELETE/TRUNCATE; they do not
protect against a privileged database administrator. Stop is locked in the
same transaction, denies new submissions with HTTP 409, and the saved epoch
identifies that transaction. No provider calls happen while this lock is held.
Read-only GET remains available during a stop for investigation.

Every read verifies stored packet/policy/result consistency and reevaluates the
packet against the **active** policy and the database clock. The original
`recorded_result` is historical; `current_preflight` becomes blocked on expiry or
policy drift. It still evaluates the recorded target, not the live provider head.
Do not use either result as a cached merge grant or a verified merge event.
The database clock is sampled after submission lock acquisition so waiting
cannot preserve a pass for evidence that expires while blocked.

## Read-only live PR identity inspection

Operators can enable the live inspection endpoint:

```text
GET /factory/runs/{run}/review-evidence/{submission}/live
Authorization: Bearer <FACTORY_REVIEW_TOKEN>
```

Set `FACTORY_REVIEW_GITHUB_TOKEN` only on the orchestrator, alongside the archive
configuration. Use a dedicated repository-scoped token with **Pull requests: read**
permission, **Contents: read** for test-merge commit inspection,
**Checks: read** for configured check-run verification, and **Administration: read**
for classic required-check, required-review and administrator enforcement inspection
([GitHub check-run contract](https://docs.github.com/en/rest/checks/runs#list-check-runs-for-a-git-reference); [PR endpoint contract](https://docs.github.com/en/rest/pulls/pulls#get-a-pull-request)).
No existing worker Git token is reused. The default deployment leaves this unset;
only public GitHub's `https://api.github.com` is configured by this startup path.
Enterprise/Gitea support and credential rotation/revocation remain future work.
A provider token without valid archive configuration fails startup.

The service obtains repository and PR number from an integrity-checked archive
record bound to its stored run/project, never from a request URL or query override.
The inspection has a 30-second overall deadline and rejects redirects. It first
performs a bounded PR GET and requires explicit draft/merged flags, full 40-character head/base SHAs, known state
and matching PR/base repository identity. It returns the current head SHA, base
SHA/ref, state and draft/merged flags. Missing/inaccessible PRs, rate limits,
timeouts, malformed responses or a disabled reader return HTTP 503 with no result;
ordinary archive GET remains available for historical investigation.

A successful inspection returns HTTP 200 with `record`, `provider_snapshot`,
`observed_at`, `identity_matches`, `evidence_base_matches`,
`evidence_base_ref_matches`, `base_allowed`,
`provider_check_runs`,
`provider_checks_passed`, `provider_reviews`, `provider_reviews_passed`,
`provider_mergeability_passed`, `provider_merge_commit`,
`provider_merge_commit_passed`, `provider_merge_check_runs`,
`provider_merge_checks_passed`, `provider_branch_protection`,
`provider_branch_protection_passed`, `provider_review_protection`,
`provider_review_protection_passed`, `provider_admin_protection`,
`provider_admin_protection_passed`, `provider_review_bypass_protection_passed`
and `preflight`. A different head, closed/merged PR or
draft PR sets `identity_matches: false` and blocks `preflight`. Matching identity cannot waive blocked, human-review or changes-requested evidence.
`evidence_base_matches` independently requires the archived base SHA to equal
the stable observed provider base commit. Missing or mismatched evidence blocks
preflight even when the PR head matches and all provider checks pass.
`evidence_base_ref_matches` separately requires an explicit archived base branch
name equal to the stable observed provider ref. Retargeting between two allowed
branches at the same commit still requires fresh branch-bound evidence.
`base_allowed` independently checks the live repository/base ref against the
active operator allowlist described below; a missing or unmatched rule blocks
preflight even when identity matches. The service rereads and reevaluates evidence
with the database clock after provider I/O so evidence expiring during the request
cannot keep a previous pass.
`observed_at` is the post-read evaluation timestamp, not a provider timestamp.

With configured check/reviewer requirements, it also reads check runs for the recorded
SHA and PR reviews. It reads the test-merge commit when available and configured
checks for that exact SHA after validating its ancestry. It then reads classic
required-check protection for an allowed base with configured checks, and
required-review protection for an allowed base with configured reviewers,
and administrator enforcement for every allowed base. It always
rereads the PR, including when those requirements are absent. Any head/base/state
change between the two PR reads
blocks identity matching. A changed mergeability result or test-merge SHA independently
blocks the mergeability gate. The final evidence reevaluation follows **all**
provider reads. There is no transaction or lock spanning these reads.

The response is a point-in-time inspection: the branch may move immediately
after inspection. Provider-returned check runs and reviews are inspected separately from
the archive; acceptance/external checks, risk and the rich reviewer packet remain operator
attestations. This does not enforce provider branch protection or establish post-merge
integration success, issue a grant, authorize merge, or alter any
archive/task/Job/dependency state.
`record` retains operator-attestation provenance and its original recorded result.
Live inspection is read-only and available during fleet stop for investigation;
a matching result during stop conveys no permission to act. Every future action
still needs the F4 safety gates and fresh provider/epoch checks. Unattended
execution remains disabled and F4/F5 remain open.

## Allowed repository/base branches

The startup policy file can include an explicit set of exact pairs:

```json
"allowed_bases": [
  {"repository": "org/repo", "base_ref": "main"},
  {"repository": "org/repo", "base_ref": "release/1"}
]
```

This is a field within the existing policy object, not a complete policy file.
Repository and short branch names match exactly, including case. There are no
wildcards, default branches, prefix matches or cross-repository inheritance.
Duplicate pairs, malformed repository names and invalid branch refs fail policy
loading. The provider snapshot supplies the base; a caller cannot override it.
Retargeting a PR to a disallowed branch blocks live preflight even if its head
has not changed. This does not pin the base commit or validate merged-tree checks.

`PolicyDigest` includes the validated pairs sorted as a set, without changing the
caller's slice order. Adding or changing a pair requires a new policy revision,
restart and newly bound evidence. Reordering pairs preserves the digest. Absent,
null and empty lists retain the legacy policy digest so existing immutable
archive records remain readable, but **live preflight blocks without an explicit
matching pair**. Offline evaluation and ordinary archive GET cannot resolve a
base branch and continue to evaluate evidence only. `base_allowed: true` cannot
waive stale evidence, policy drift, risk gates or a reviewer request for changes.
The allowlist does not prove provider branch protection or authorize any action.

## GitHub check-run verification

Add required check names and trusted **numeric GitHub App IDs** to the startup
policy object, alongside `allowed_bases`:

```json
"required_github_checks": [
  {"name": "test", "app_id": 12345},
  {"name": "smoke", "app_id": 12345}
]
```

The IDs are examples, not trusted defaults. Operators must independently choose
the producer and check names appropriate for each project. A name alone, App slug,
worker packet or issue text cannot select the producer. Names and App IDs match
exactly; up to 100 distinct pairs are permitted. Empty names, nonpositive or
missing IDs and duplicate pairs fail startup policy validation. The set is bound
into the policy digest without mutating caller order. Changing it requires a new
revision, restart and newly bound archive evidence.

Live inspection queries the GitHub check-run endpoint at the **recorded full
head SHA**, using `filter=all&per_page=100`. It never fetches evidence links,
check logs, output text or arbitrary URLs. It returns only ID, name, head SHA,
App ID, status, conclusion and completion time. It rejects redirects, non-200
responses, malformed/oversized bodies, invalid identities, duplicate run IDs,
missing/null counts or arrays, inconsistent totals and advertised next pages.
This first adapter supports a single complete page of at most 100 runs; larger
or truncated responses are unavailable (HTTP 503), never a partial pass. GitHub's
own endpoint limits still apply; this is not a full historical audit.

Each required pair needs exactly one matching provider run with `completed`
status, `success` conclusion and an explicit nonzero completion timestamp no
later than the post-read database clock and strictly younger than
`max_evidence_age_ns`. Missing, queued, failed, skipped, neutral, unknown, stale
and duplicate required runs block preflight. A successful run from another App
cannot satisfy the configured producer. Unconfigured checks cannot satisfy a
requirement. Reruns that yield multiple matching runs deliberately block this
first slice; it does not guess which attempt supersedes another.

Missing/empty/null requirements retain legacy policy digests and archive
readability, but now **block live preflight** with `provider_checks_passed: false`.
No check-run request is made when requirements are absent. A configured reader
outage or missing check-reader implementation returns HTTP 503 with no result.
A complete read with failing/missing checks returns HTTP 200 with blocked
`preflight`; inspect the verdict explicitly. Ordinary archive GET and offline
preflight still evaluate only the supplied operator attestations.

`provider_checks_passed` describes the configured provider runs only. Passing
runs cannot waive an identity/base mismatch, expired archive evidence, policy
drift, human-review requirement or reviewer rejection. The response retains the
original archive provenance/result and writes no new evidence or audit row.
The App ID establishes which GitHub App reported a result; it does not establish
workflow integrity or externally configured acceptance coverage. Repository code
may control workflow behavior even when GitHub Actions is the reporting App.
Legacy commit statuses, branch/ruleset protection, merge-queue/test-merge check-run verification,
trusted workflow identity and base/integration evidence remain future work.
No capabilities, merges, reviewer Jobs or descendant scheduling are enabled.

## GitHub reviewer approval verification

The startup policy can additionally require explicit numeric GitHub user IDs:

```json
"required_github_reviewers": [12345, 67890]
```

These are examples, not trusted defaults. Every configured account must pass;
there is no quorum, login-name matching or automatic team membership expansion.
Up to 100 distinct positive IDs are accepted. Missing, nonpositive or duplicate
IDs fail policy loading. The set is sorted on a copy for the policy digest;
changing it requires a new revision, restart and newly bound evidence. Omitted,
null and empty lists preserve historical digests and archive reads but now block
live preflight with `provider_reviews_passed: false`. No review request is made
without requirements. Offline evaluation and ordinary archive GET stay evidence-only.

The read-only adapter uses [GitHub's PR reviews endpoint](https://docs.github.com/en/rest/pulls/reviews#list-reviews-for-a-pull-request),
with `per_page=100` and the existing dedicated orchestrator token's **Pull requests:
read** permission. No new credentials or deployed settings are introduced.
It returns only review ID, numeric user ID, commit SHA, state and submission time,
never review bodies, comments, logins or URLs. It rejects redirects, non-200
responses, null/malformed/oversized responses, duplicate/invalid identities,
invalid commit SHAs, more than 100 reviews and any advertised next page.
Pagination is not followed. Provider failure or a missing configured review reader
returns HTTP 503 with no result; a complete but failing review set returns HTTP
200 with blocked preflight.

Each required account must have **exactly one review across the returned PR
history**, with `APPROVED` state, the recorded full head SHA and an explicit nonzero
submission time no later than, and strictly younger than `max_evidence_age_ns` at,
the post-network database clock. Old-head, pending, commented, dismissed,
changes-requested, unknown, missing, future or stale reviews cannot pass. Multiple
reviews from a required account block even across different commits; this first
slice deliberately does not infer supersession or choose a latest review.
Unconfigured accounts cannot satisfy requirements. Their reviews do not implement
branch-wide veto rules; branch protection and team/dismissal policy remain open.

The response adds `provider_reviews` and `provider_reviews_passed`. The final PR
reread follows checks, reviews and any test-merge commit read, detecting
head/base/state movement during collection. Fresh archive and provider-review expiry evaluation follows all network
reads. Passing reviews cannot waive existing check, identity/base, archive policy,
human-risk, confidence, finding or request-changes gates. Inspection remains
read-only during fleet stop and writes no evidence/audit/task/Job state.

Provider provenance establishes which GitHub account submitted an approval for a
commit. It does **not** authenticate the archived reviewer Job, structured findings,
confidence, independence from the author, security/risk classification or execution
of a fresh-context model. It also does not establish account integrity, branch
protection, integration success or continued approval after this point-in-time
read. A review may change or be dismissed immediately afterward. No capability,
merge, deployment, lifecycle, descendant scheduling or unattended execution is enabled.

## GitHub mergeability inspection

Live preflight additionally requires a stable conflict-free result from the
[GitHub PR endpoint](https://docs.github.com/en/rest/pulls/pulls#get-a-pull-request).
The existing dedicated token and endpoint are reused; no new permissions,
credentials, deployed settings or provider writes are introduced. GitHub may
compute a test merge in response to its own PR read; the service never requests
an actual merge or creates a branch.

The sanitized `provider_snapshot` adds `mergeability` (`mergeable`, `conflicting`
or `unknown`) and `merge_commit_sha`. An explicit provider `mergeable: true`
maps to `mergeable`; false maps to `conflicting`; absent or null maps to
`unknown`. Missing/null test-merge SHA is preserved as empty. A nonempty SHA must
be a full lowercase 40-character hexadecimal value other than all zeroes;
malformed values/types make inspection unavailable (HTTP 503 with no result).
No undocumented mergeability-state strings are interpreted.

`provider_mergeability_passed` requires matching open, non-draft, unmerged PR
identity, explicit conflict-free mergeability and a valid nonempty test-merge
SHA. The complete snapshots must match across both PR reads, including base SHA,
mergeability and test-merge SHA. Unknown, conflicting or missing results return
HTTP 200 with blocked preflight. A transition from unknown to mergeable during
collection also blocks; a later request can inspect a stable result. There is
no polling loop or inferred success. Identity matching remains independent of
a change limited to mergeability or test-merge SHA.

Passing this gate cannot waive failed checks, rejected reviews, policy drift,
expired evidence or human review boundaries. Historical archive records, policy
digests and recorded results remain unchanged. The ordinary archive GET and offline
CLI continue to evaluate supplied evidence only. Live inspection remains
read-only during fleet stop and conveys no authority to act.

A conflict-free test merge does not establish effective branch/ruleset policy,
required check coverage, trusted workflow identity, approval independence or
integration success. Checks are read separately at the recorded PR head and
inspected test-merge SHA as described below. Test-merge checks do not establish a post-merge
integration-head retest or authenticate externally configured acceptance evidence.
Results can change immediately
after the final read, and changes that move away and back between reads cannot
be detected. Merge-queue evaluation, actual
integration-head retest, short-lived grants and fresh action/stop checks remain
open. No merge, deployment, Job, lifecycle or descendant scheduling is enabled.

## GitHub test-merge ancestry inspection

When the first PR snapshot has a conflict-free result and valid test-merge SHA,
live inspection reads the [GitHub Git commit endpoint](https://docs.github.com/en/rest/git/commits#get-a-commit-object)
for that exact SHA in the recorded repository. The dedicated token additionally
needs **Contents: read**; this change does not provision credentials or change
deployed settings. The adapter uses only GET, rejects redirects and non-200
responses, and bounds the body to 1 MiB within the existing overall deadline.
It validates the returned commit SHA against the requested SHA and requires a
valid tree SHA and a present, non-null parent array. SHAs must be nonzero,
lowercase 40-character hex; invalid/duplicate parents, malformed responses and
more than 100 parents return HTTP 503 with no inspection result.

The response adds `provider_merge_commit` (only SHA, tree SHA and ordered parent
SHAs; null when no commit was read) and `provider_merge_commit_passed`.
Passing requires the existing stable mergeability/identity gate and exactly two
parents: the observed base SHA first, the recorded PR head second. Zero, one,
extra, reversed or mismatched parents return HTTP 200 with blocked preflight.
A missing commit reader or provider failure returns HTTP 503. Unknown/conflicting
mergeability and missing test-merge SHA skip this read and block both merge gates.
The final PR reread follows the commit read, including when check/reviewer
requirements are absent, so movement during commit collection blocks the gates.
Archive/check/review freshness is reevaluated after all network reads.

This checks provider-reported Git ancestry and a valid tree identity. It does
not recompute Git object hashes, compare file contents, verify tree semantics,
run tests on the merged tree or by itself bind archived evidence to that base.
The separate evidence-base gate below supplies the latter identity comparison.
Checks are also inspected at the test-merge SHA as described below. Passing
ancestry cannot waive any other gate or verdict. Historical archive records,
policy digests and recorded results remain unchanged. The endpoint remains read-only during fleet stop, with no grant,
merge, deployment, Job, lifecycle or descendant side effects.

## GitHub test-merge check verification

Live preflight requires the same operator-configured `required_github_checks`
(name and numeric App ID pairs) at **both** the recorded PR head and the exact
inspected test-merge SHA. The policy digest and historical archive records remain
unchanged: this adds a live requirement without changing recorded results.
Operators must arrange for those checks to run on both commits. Head-only CI
cannot satisfy the test-merge gate, even when every head check passes.

After reading the test-merge commit and validating its ordered base/head parents,
the service reads check runs using the existing bounded read-only adapter at that
full test-merge SHA. No new token permissions are needed. Missing requirements,
unknown/conflicting mergeability, a missing merge SHA or invalid ancestry skip
this check read and block the gate. Adapter errors, including incomplete pages,
wrong returned SHAs or provider outages, return HTTP 503 with no inspection result.
The final PR reread follows test-merge check collection; a changed head, base or
merge result blocks the gate. The database clock and archive reevaluation follow
all provider reads, so evidence cannot retain a pass by expiring during collection.

The response adds `provider_merge_check_runs` (the same sanitized fields as head
check runs, empty when not read) and `provider_merge_checks_passed`. A pass requires
stable inspected ancestry and exactly one fresh, completed, successful run per
configured name/App pair at the exact test-merge SHA. Missing, pending, failed,
skipped, neutral, duplicate, future or expired results block HTTP 200 preflight.
Failure reasons identify test-merge checks separately from head checks. Passing
merge checks cannot waive head checks, reviewers, policy drift, archive expiry,
base scope or human review. Inspection remains read-only during fleet stop.

This verifies provider-reported checks on the proposed base/head combination;
it does not trigger tests, recompute Git objects, prove trusted workflow semantics,
authenticate rich acceptance/reviewer evidence or enforce branch protection.
It does not retest the actual resulting default-branch SHA after merge or unlock
descendants. A merge result can move immediately after the final read; no grant,
merge, Job, deployment or lifecycle transition is introduced. F4/F5 stay open and
unattended execution stays disabled.

## Archived evidence base binding

A packet intended for live preflight must include `base_sha` and `base_ref` in
its top-level `target` and repeat that exact target in every required check and reviewer record.
A supplied base must be a nonzero, lowercase 40-character hexadecimal commit SHA.
Malformed nonempty top-level bases are rejected by archive POST with HTTP 400 and
block offline evaluation. Mismatched check or reviewer targets produce a blocked
record, just like evidence for the wrong head. This binds assertions to a commit;
it does not authenticate the evidence producer or resolve the base at submission.
A nonempty `base_ref` must satisfy the same short Git branch-name constraints as
the operator allowlist (for example, `main` or `release/1`). Invalid top-level refs
return HTTP 400 without a write. Empty refs remain valid for historical offline
inspection but block live preflight. Ref matching is exact and case-sensitive.

The live response adds `evidence_base_matches`. It requires a valid archived base
SHA equal to the provider's base commit and unchanged PR identity across both
snapshot reads. Missing or mismatched bases return HTTP 200 with blocked preflight,
even when the recorded head still matches and provider checks, reviews and
merge ancestry all pass. This is independent of `identity_matches`, the branch
allowlist and the provider merge gates. A stable new base can pass those provider
gates while still failing this archived-evidence gate.

The separate `evidence_base_ref_matches` gate requires a nonempty archived ref
equal to the provider base branch, with unchanged PR identity across both reads.
It cannot be satisfied by the allowlist or a matching base SHA: two allowed
branches can point to the same commit. A missing or mismatched ref blocks with
HTTP 200 while other provider flags remain independent. Movement into the
recorded branch during inspection also blocks.

When the base advances or the PR is retargeted, collect and attest fresh evidence
for the new base branch and base/head combination using a new submission UUID.
Changing either the base SHA or ref changes the packet
digest and conflicts with reuse of an existing submission ID (HTTP 409). Do not
just relabel old results. This service checks identity consistency, not whether
an operator actually reran the checks or reviewer. A new base does not change the
operator policy or its digest.

For compatibility, absent, null or empty `base_sha` and `base_ref` are omitted
from typed JSON.
Historical packet digests, recorded results and ordinary archive GET remain
readable and retain their previous offline semantics. Legacy packets can still
be submitted and inspected offline but **cannot pass live preflight** without an
explicit matching base SHA and ref. SHA-only packets retain their historical
digests and offline results but now also block live preflight. Existing immutable
records are not rewritten; new bound packets have new digests. No schema migration, new policy setting, credential
permission or provider request is added.

Base matching cannot waive expired evidence, policy drift, human review or a
request for changes. Inspection remains read-only and available during fleet
stop, with no grant or task/Job/lifecycle changes. A base can move immediately
after collection; trusted workflow provenance, branch protection, action-time
rechecks and actual post-merge integration testing remain separate requirements.
F4/F5 stay open and unattended execution stays disabled.

## Classic required-check protection inspection

Live preflight additionally returns `provider_branch_protection` and
`provider_branch_protection_passed`. It reads
`GET /repos/{owner}/{repo}/branches/{branch}/protection/required_status_checks`
for the initial observed allowed base when operator check requirements are present.
The short branch name is escaped as one path parameter, including embedded slashes.
See the [GitHub endpoint and permission contract](https://docs.github.com/en/rest/branches/branch-protection#get-status-checks-protection).

The independent gate requires unchanged PR identity across the two PR reads,
an allowed base, a protection response bound to that repository/ref, `strict: true`,
and exactly one required check entry by name with the same positive App ID as
every operator `required_github_checks` entry. Additional provider requirements
are retained but do not expand operator policy or establish that they passed.
Duplicate names are ambiguous and rejected. Legacy name-only `contexts` cannot
establish an App binding; missing/null/any-App IDs cannot satisfy a requirement.
Missing configured requirements or a disallowed initial base skips this read and
blocks the gate. A 404 returns an empty, non-strict observation and blocks; this
also safely covers a resource hidden by permissions. Other provider errors,
redirects, malformed/incomplete/oversized bodies or an unavailable reader return
503 without a result. A 200 response must explicitly contain `strict` and `checks`.
Only repository/ref, strict mode and check name/App identities are returned.

The final PR reread and database-clock reevaluation follow protection collection,
so retargeting, head/base movement and evidence expiry during that read cannot
retain a pass. Protection is a single point-in-time observation: it can change
during or after inspection, independently of the PR. The archive and historical
results are unchanged. Inspection remains read-only during fleet stop and creates
no grants, Jobs, merges, deployments or lifecycle transitions.

This is a conservative classic required-check configuration gate. It does not
resolve rulesets (ruleset-only protection cannot pass), all bypass permissions or
review restrictions, prove effective permissions or workflow trust, prove every
additional provider requirement passed, or enforce protection at action time.
Full branch policy, authenticated structured/external evidence, action-time stop
checks and actual post-merge integration retests remain open. No policy field,
SQL migration or deployment/credential setting changes; the dedicated read token
needs the additional permission above. Unattended execution stays disabled.

## Verification and remaining gates

```sh
go test -race ./internal/reviewpolicy ./cmd/review-evaluate
# Set PGTEST_DSN to a disposable Postgres DB; unset means DB cases skip.
PGTEST_DSN="<disposable-postgres-dsn>" go test -race ./internal/reviewarchive ./cmd/orchestrator
go test -p 1 ./...
go vet ./...
go build ./...
```

Tests exercise identity and policy drift, missing/duplicate/contradictory checks,
phase separation, expiry, malformed reviewer output, human boundaries, bounded
rounds, deterministic evaluation and CLI ingestion/exit status. Archive checks cover
real-router authorization/parsing, replay/concurrency/restart, atomic audit,
policy drift/expiry, repository binding, stop locking, post-lock clock freshness,
append-only records and migration down/up. Live inspection checks cover the
production HTTP mux, authorization, moved/closed/draft heads, outage/disabled
reader, read-only behavior during stop and expiry while awaiting the provider.
Base-policy checks cover exact repository/ref scope, retargeting with an unchanged
head, missing rules, digest ordering/drift, malformed rules and preserved verdicts.
Check-run tests cover producer/SHA identity, malformed and truncated responses,
missing/pending/unsuccessful/stale/duplicate runs, absent configuration/readers,
provider outages and head/base movement during collection. Reviewer tests cover
configured numeric producers, exact commits, approval/dismissal/rejection, history
ambiguity, missing configuration/readers, freshness after review I/O and preserved
archive/human-review verdicts. Mergeability tests cover explicit conflict-free,
unknown/null/omitted/conflicting results, missing or malformed test-merge SHAs,
merge-result movement during collection, preserved identity and other verdicts,
and read-only behavior during fleet stop. Test-merge ancestry cases cover
commit identity/tree validation, ordered/missing/extra/wrong parents, unavailable
readers/provider, movement and evidence expiry during commit collection, and
preserved archive/human-review verdicts. Test-merge check cases cover separate
head/merge results, exact SHA/App binding, failed/missing/duplicate/stale runs,
provider outage, skipped reads without valid ancestry/configuration, movement and
post-network expiry, preserved verdicts and read-only behavior during fleet stop.
Evidence-base cases cover legacy packet/result digest compatibility, malformed
bases, required-check/reviewer target consistency, replay conflicts, matching and
advanced bases, missing historical bases, preserved verdicts and read-only stop
behavior. Base-ref cases additionally cover SHA-only compatibility, two allowed
branches at the same SHA, stable retargeting and movement into the recorded ref,
invalid refs, changed-ref replay and fresh submissions. Protection tests cover
strict mode, exact App-bound names, absent/ambiguous/unbound requirements,
unavailable readers and responses, safe branch escaping, skipped reads, PR movement
during collection, evidence expiry, preserved verdicts and read-only fleet stop.

Remaining work includes trusted workflow identity and authenticated acceptance/
external-resource evidence,
a fresh-context reviewer Job and authenticated structured verdicts, policy provenance and
risk classification, lifecycle/fix-loop wiring, full effective branch protection and exact-head
merge with a short-lived capability, stop-epoch rechecks, and integration-head
retest before descendants unlock. None of those can be inferred from this
preflight result. F4 credential/revocation and node-fencing acceptance remain
prerequisites for enabling autonomous actions.

## Classic required-review protection

The inspector reads the observed allowed base's classic required-review
configuration through GitHub's read-only
[Get pull request review protection endpoint](https://docs.github.com/en/rest/branches/branch-protection#get-pull-request-review-protection).
It uses the same dedicated Administration: read permission as required-check
inspection; no credentials or deployment settings are changed.

`provider_review_protection` contains only repository, base ref, approval count,
stale-dismissal, last-push-approval and code-owner flags. The independent
`provider_review_protection_passed` gate requires stable PR identity across both
snapshots, an allowed base, explicit stale-review dismissal and last-push approval,
and an approval count from 1 through 6 covered by the distinct operator-configured
reviewer accounts. Their fresh exact-head approvals remain a separate required
gate. Code-owner requirements block because their satisfaction is not verified.
Missing reviewer configuration or a disallowed initial base skips collection and
blocks. A 404 yields an absent configuration and blocked preflight; unavailable
readers, malformed/incomplete responses or other provider errors return HTTP 503.
The bounded read rejects redirects and pagination. Final PR reread and database-clock
evidence reevaluation follow collection, covering movement and evidence expiry.

This conservative configuration check does not prove reviewer write permissions,
last-pusher independence, code ownership, ruleset satisfaction, review dismissal or
bypass restrictions, or all provider merge requirements. Classic administrator
enforcement is checked independently below. These other requirements
remain open before action authority. The single observation may become stale
immediately. Archive packets, policy digests and historical results are unchanged.
Inspection remains read-only during fleet stop; it creates no grant, review Job,
merge, deployment or lifecycle transition. F4/F5 remain open and unattended
execution stays disabled.

## Classic administrator enforcement

The inspector reads GitHub's
[Get admin branch protection endpoint](https://docs.github.com/en/rest/branches/branch-protection#get-admin-branch-protection)
for the initially allowed repository/base. It uses the existing dedicated
Administration: read permission; no credentials or deployment configuration change.

`provider_admin_protection` exposes only repository, base ref and `enabled`.
The independent `provider_admin_protection_passed` gate requires explicit enabled
classic administrator enforcement on the allowed base, with stable open non-draft
PR identity across both snapshots. Disabled or 404/absent enforcement blocks.
Disallowed initial bases skip collection and block, including movement into an
allowed base during inspection. This read does not depend on check/reviewer
configuration; missing check/reviewer rules still block their independent gates.
Unavailable readers, malformed/incomplete/ambiguous responses and provider errors
return HTTP 503. Reads are bounded and reject redirects and pagination. The final
PR reread and database-clock evidence reevaluation occur after this observation.

This is point-in-time classic configuration evidence. It does not resolve rulesets,
actor-specific bypass permissions, review dismissal restrictions, code ownership,
reviewer permission or last-pusher independence, workflow trust or all provider
merge requirements. A passing administrator flag cannot waive those remaining
gates, archived failures, changes requested or human review. Archive formats,
digests and recorded results are unchanged. Inspection remains read-only during
fleet stop, creates no grant/Job/merge/deployment/lifecycle transition, and does not
complete F4/F5 or enable unattended execution.


## Classic review bypass allowances

The inspector reads `bypass_pull_request_allowances` from the existing
[required-review protection read](https://docs.github.com/en/rest/branches/branch-protection#get-pull-request-review-protection).
GitHub defines these as user, team and app exemptions from pull request requirements.
No extra request, token permission or deployment configuration is needed.

`provider_review_protection.bypass_allowances` exposes only counts named `users`,
`teams` and `apps`; provider actor identities and metadata are not returned.
The independent `provider_review_bypass_protection_passed` gate requires all three
counts to be zero, matching repository/base identity on an allowed base and stable
open non-draft PR identity across both reads. The existing review-protection gate
still checks stale dismissal, last-push approval and supported approval counts.
A passing gate cannot waive any other gate or archived verdict.

An omitted or null allowance object is unknown, represented as null and blocked;
404/absent review protection also blocks. This deliberately requires explicit empty
lists rather than treating omitted provider data as proof of no exemptions.
A present object must have explicit non-null `users`, `teams` and `apps` arrays.
Partial objects, unknown allowance categories, duplicate fields, malformed data and
provider errors return HTTP 503 without a live result. Existing response bounds,
redirect and pagination rejection still apply. Collection is skipped and blocked
when the initial base is disallowed or reviewer policy is absent. The final PR
reread and database-clock evidence reevaluation still follow all provider reads.

This is a point-in-time observation of classic review exemptions. It does not
establish effective rulesets, dismissal restrictions, reviewer permissions or
last-pusher independence, code ownership, workflow trust, merge-actor authority,
action-time enforcement or integration success. No actor membership is resolved.
Historical archive formats, policy digests and recorded results are unchanged.
Inspection remains read-only during fleet stop and creates no grants, Jobs,
merges, deployments or lifecycle transitions. F4/F5 remain incomplete and
unattended execution stays disabled.


## Classic force-push protection

The inspector reads `allow_force_pushes.enabled` from GitHub's read-only
[Get branch protection endpoint](https://docs.github.com/en/rest/branches/branch-protection#get-branch-protection)
for the initially allowed repository/base. This adds one GET using the existing
Administration: read permission; no credential or deployment setting changes.

`provider_force_push_protection` exposes only repository, base ref and nullable
`enabled`. The independent `provider_force_push_protection_passed` gate requires
explicit `enabled: false`, matching repository/ref and stable open non-draft PR
identity across both snapshots. Enabled force pushes, missing/null configuration
and 404 block. A present configuration with a missing/null/non-boolean `enabled`
field is malformed and returns HTTP 503, as do provider errors, unavailable
readers, duplicate fields anywhere in the response, redirects, pagination and
oversized bodies. A disallowed initial base skips this read and blocks, including
movement into an allowed base. Collection is independent of configured checks
and reviewers; their missing configuration still blocks their own gates.
The final PR reread and database-clock reevaluation follow collection.

This is point-in-time classic configuration evidence, not proof of effective
rulesets, actor authority, review dismissal restrictions, reviewer permissions,
workflow trust or action-time enforcement. GitHub's empty dismissal restriction
object disables restrictions; empty lists are not used as proof that nobody can
dismiss reviews. Dismissal authorization needs a separate explicit actor policy.
Protection may change independently of PR identity during or after inspection.
A pass cannot waive any other gate, historical failure, changes requested or
human review. Historical packets, policy digests and stored results are unchanged.
Inspection remains read-only during fleet stop and creates no grants, Jobs,
merges, deployments or lifecycle transitions. F4/F5 remain open and unattended
execution stays disabled.
