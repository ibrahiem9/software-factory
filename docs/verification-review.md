# Verification, review and evidence

## Evidence contract

Each issue outcome records run, artifact digest, manifest version, commit/PR SHA, image digest, commands, exit codes, log/object URIs, cost, reviewer verdict, and timestamps. A check report distinguishes repository build/test/lint from externally defined acceptance checks. Acceptance commands live in project configuration so a worker cannot make a weak test pass by changing its own repository test. Include a recorded real sample where behavior depends on external data.

A PR can merge autonomously only when branch protection, required deterministic checks, acceptance checks, configured external resource verification, policy and automated reviewer all pass. The reviewer supplies findings with severity and evidence; a low-confidence or security finding pauses for human review. Failed checks enter a bounded fix loop and then block. Review findings cannot be waved away by the same worker without new evidence. A merged commit must be retested at the integration head when concurrent PRs can interact.

For the first milestone, allow at most two worker correction rounds and two automated review rounds per issue, matching the current worker's bounded correction approach. A third failure marks the issue `blocked` and asks an operator to revise it. The default reviewer policy is enabled; autonomous merge is enabled for approved low-risk project profiles after F4 safety is verified. Any missing evidence, unknown check status, high-severity finding, low reviewer confidence, or policy-service outage fails closed. The reviewer cannot change required checks or its own severity threshold. A human can set stricter per-project rules but cannot waive the security, global stop, or production uptime gate through issue text.

The merge transaction records the head SHA evaluated, obtains a short-lived merge grant, rechecks checks/approval/stop epoch, and merges only that SHA. If the branch moves, reevaluate. After a merge, run integration checks against the resulting default-branch SHA before unlocking descendants. A failed integration check opens a repair issue, blocks dependent dispatch and prevents a `preview_ready` claim.

The existing harness has `CHECK_COMMANDS`, per-project `acceptance_checks`, and an optional `verify_command` Job. Its `verify_gated` setting pauses when a human must supply an external resource; an always-on resource can run automatically. This is a useful starting seam, not proof that browser, Playwright, or real-world checks are already available. Record the resource endpoint identity, timestamp, scenario, observed result and evidence object; do not log credentials or full private content.

## Preview and final review

Deploy the merged revision to a private preview namespace or service using a scoped deploy capability. Record preview URL, environment, image digest, health check, functional scenario, and expiry. A preview is `ready` only after health and at least one end-to-end function check pass. Passing an internal preview may deploy autonomously; it does not authorize public launch.

The default human checkpoint is final taste review. The packet includes the original goal, issue/PR trace, automated and external checks, preview link, unresolved limitations, total spend and security/infra decisions. Subjective goals such as interaction fluidity, clarity and visual quality need an explicit human `accepted` or `rejected` verdict. A rejection creates scoped follow-up issues and a new preview/review cycle. Optional milestone checkpoints can be requested in the manifest.
