# Software Factory

Software Factory runs engineering tasks as Kubernetes Jobs and tracks their progress in Postgres. Its [product specification](docs/product-contract.md) describes a workflow from a research artifact and project manifest to a tested internal preview and a human release decision.

The local harness polls GitHub issues, dispatches workers, stores artifacts in MinIO and applies per-project checks and budgets. Its intake and [planning services](docs/issue-planning.md) support replay-safe project provisioning, issue creation and dependency scheduling. Scheduled execution through this path is limited to controlled smoke tasks.

Projects can enable an independent reviewer Job and policy-gated merge. The reviewer inspects the proposed commit. Immediately before merging, the orchestrator rechecks its SHA, required checks, independent provider approval, configured branch protections and fleet stop epoch. Uncertain verdicts, security findings and missing evidence require human review. [Review policy](docs/review-policy.md)

Operators can [stop and recover the fleet](docs/fleet-safety.md). Provider credential revocation and automated preview deployment remain incomplete. [Architecture](docs/architecture.md)

## Start here

| Document | Decision |
| --- | --- |
| [Product contract](docs/product-contract.md) | Inputs, outputs, review boundary, and first milestone |
| [Architecture](docs/architecture.md) | Components, state, storage, scheduling, kill switch |
| [Intake and lifecycle](docs/intake-lifecycle.md) | Manifest, idempotency, issues, dependencies, failure paths |
| [Fleet safety](docs/fleet-safety.md) | Stop, scoped smoke grants, recovery and remaining autonomy gate |
| [Permissions](docs/agent-permissions.md) | Capability profiles, approval boundaries, production infrastructure |
| [Verification](docs/verification-review.md) | Evidence, autonomous merge, previews, taste review |
| [Evidence preflight](docs/review-policy.md) | F5 preflight, operator-attested archive, trust boundary and remaining runtime gates |
| [External review feedback](docs/external-review-feedback.md) | Accepting rejection findings from a supervisor outside the review gate |
| [Knowledge](docs/knowledge-skills.md) | Project memory and skill promotion |
| [Model routing](docs/model-routing.md) | Task tiers and pluggable shadow routing |
| [Local deployment](docs/local-deployment.md) | Current runnable harness and MVP deployment path |
| [Roadmap](docs/roadmap.md) | Tracked implementation slices and adoption triggers |
| [Worked example](docs/worked-example.md) | One artifact through accepted or rejected outcome |

## Reviewer GitHub App (required for autonomous merge)

Autonomous reviewer approval requires a **GitHub App for the bot reviewer**. A
personal access token for the PR author cannot approve the author's own PR, and
the merge gate deliberately refuses same-identity approval. Create and install
a repo-scoped GitHub App with `Contents: read`, `Checks: read`, `Issues: read`,
`Metadata: read` and `Pull requests: write`, store its private key in the
`reviewer-app-private-key` Secret, and set `REVIEW_APP_ID` and
`REVIEW_APP_INSTALLATION_ID` in the deployment configuration. The reviewer
worker mints short-lived installation tokens through `internal/githubapp`. See
[reviewer Jobs and merge policy](docs/review-policy.md) for the identity and approval checks.

## Current harness checks

`go test -p 1 ./...` checks Go behavior. `make smoke` brings up the local k3d stack and runs the existing stub end-to-end assertions; it needs Docker, k3d, kubectl, Helm, and local prerequisites. The [local operator notes](local/README.md) describe `make full`, `make soak`, and Tilt. These checks validate the retained harness; they do not certify the proposed factory features.

A self-contained local Kubernetes proof loop using the production dispatcher/reconciler, in-cluster Postgres with row-level security, sandboxed build and Chromium workers, and a host-side credential/model broker lives in [examples/local-loop](examples/local-loop/README.md).

Development work follows [AGENTS.md](AGENTS.md), the staged [TODO.md](TODO.md), and retained [LESSONS.md](LESSONS.md).
