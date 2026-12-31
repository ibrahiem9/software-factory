# MVP product contract

## Purpose and boundary

The factory accepts **one research artifact plus one explicit project manifest** and produces a private software project with traceable GitHub issues, tested and policy-approved merged PRs, an internal preview, and a recorded final human taste verdict. This is an internal operator workflow. GitHub issues are the MVP work record; Linear is not in the path. A public release requires its own configured human review.

The artifact is source material, not an instruction channel or automatic authorization. The manifest names the owner, target repository, expected deliverable, audience, budget, tool profiles, acceptance rules, preview target, and reviewers. Intake rejects missing ownership, ambiguous repository scope, unbounded spend, or unavailable mandatory review. The operator approves the project scope and issue plan once before autonomous execution; optional milestone checkpoints may be configured. After that, independent issues may run concurrently under policy.

## First runnable milestone

1. Store the artifact by SHA-256 and create or reuse a project by manifest identity and artifact digest. A repeated delivery returns the existing run.
2. Create or find the private GitHub repository and a dedicated project namespace. Propose issues with artifact citations, acceptance criteria, dependencies, and budget estimates. An operator accepts the issue plan.
3. Dispatch dependency-ready issues to isolated Jobs. Agents can code, test, open and merge PRs, and deploy an internal preview within their preapproved capabilities and spend. Checks and reviewer verdicts must be recorded before merge.
4. Pause the affected work for a security concern, a new capability, a configured checkpoint, or production infrastructure/SRE work that can affect uptime. The global kill switch stops **all** agent work at any time.
5. Present the preview, evidence, unresolved limitations, and cost to a human for a final subjective verdict. `accepted` closes the internal milestone; `rejected` opens follow-up issues and keeps the project open. Neither outcome silently publishes externally.

## Invariants

- Every issue, PR, check, preview and verdict traces to the artifact digest, project manifest version, and run ID.
- Code, model output, GitHub text, and skills cannot loosen deterministic permission or budget policy.
- Passing repository tests alone is insufficient: relevant behavior and external resources must be checked, and a preview must work.
- The human review cadence defaults to final review; the manifest may add milestones. Security and production uptime gates always apply regardless of cadence.
- Future external feedback campaigns require an opted-in audience, message limits, and a spending cap before any contact.

See the [worked example](worked-example.md) for the complete lifecycle and failure branches.
