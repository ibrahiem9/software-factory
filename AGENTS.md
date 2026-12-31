# Software Factory agent instructions

Read [README.md](README.md), [TODO.md](TODO.md), and relevant docs before changing behavior. Check [LESSONS.md](LESSONS.md) for engineering notes. The docs describe the target; inspect code and migrations before claiming that a feature exists.

## Working contract

- Work in one tracked roadmap slice at a time. Link the GitHub issue and acceptance evidence in the PR. Preserve unrelated edits and the current local harness until its replacement has passed smoke checks.
- Keep deterministic policy in code. Prompts and model recommendations cannot grant capabilities, raise budgets, or override an approval boundary.
- The fleet-wide kill switch has priority over dispatch, retries, approvals, merges, and preview deployment. Never treat a task-level budget halt as the global kill switch.
- Require human approval before production infrastructure or SRE changes that can affect platform uptime, including Terraform applies, load balancer replacements, routing, cluster, storage, and credential infrastructure changes. A worker may prepare and test a plan but may not apply it without a recorded approval.
- Security concerns and capability boundary crossings pause the affected task and preserve evidence. Autonomous merge is allowed only when the configured policy and all required checks pass.
- Record test results, preview identity, external resource checks, and reviewer decisions against the issue and run. Subjective product taste gets a final human verdict.
- Do not place private research or secrets in global skills, prompts sent to a model router, public issues, or external feedback campaigns. Global skill promotion needs human privacy and quality review.
- If current behavior differs from the specification, report the gap. Do not silently describe proposed behavior as live.

## Existing code conventions

Go module at repository root; SQL migrations use `golang-migrate`; local deployment lives in `local/`. Current orchestrator and dispatcher are Deployments, and workers are per-task Jobs. Keep meaningful Go tests and the existing Kubernetes smoke runbook.

## Operator references

The current runnable harness is documented in [local/README.md](local/README.md) and [docs/local-deployment.md](docs/local-deployment.md). The target decisions are in [docs/product-contract.md](docs/product-contract.md), [docs/architecture.md](docs/architecture.md), and [docs/agent-permissions.md](docs/agent-permissions.md). [TODO.md](TODO.md) tracks the transition.
