# Implementation status

The [roadmap](docs/roadmap.md) describes the intended sequence. The local harness supports GitHub polling, per-project toolchains, acceptance checks, verification and PR-open approval gates, budget limits, and smoke and soak tests.

| Area | Implemented | Outstanding work |
| --- | --- | --- |
| F1 local harness | Go services, Kubernetes manifests and local k3d smoke checks | |
| F2 intake | Manifest validation, artifact storage, replay-safe repository and namespace provisioning, and audit records | |
| F3 planning | Artifact-linked issue proposals, revision approval, dependency scheduling, budget reservations and concurrent leases | Execution is limited to controlled smoke tasks. |
| F4 fleet safety | Durable stop and recovery, scoped stub grants, action epochs, Job cleanup and Pod termination evidence | Provider credential revocation and live node fencing. Unattended execution remains disabled. |
| F5 verification | Offline evaluation, evidence archive, live GitHub checks, fresh-context review Jobs and policy-gated merge | Reviewer provisioning, effective ruleset checks, integration with the PR-open approval gate, and post-merge integration tests. |
| F6 internal preview | | Deploy a verified revision, attach its URL and record a human verdict and any follow-up work. |
| F7 knowledge and routing | | Add per-project memory and skills, then evaluate model routing against representative tasks. |

Implementation details and acceptance commands are in the [planning runbook](docs/issue-planning.md), [fleet safety runbook](docs/fleet-safety.md), and [review policy](docs/review-policy.md).
