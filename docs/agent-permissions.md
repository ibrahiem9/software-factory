# Agent permissions and approval policy

## Deterministic capability profiles

Every worker gets a preapproved profile with explicit repository, branch, namespace, tool, destination, cost and time scope. Profiles can include GitHub issue/PR APIs, model APIs, MCP servers, Playwright, browser automation, and computer control. A credential broker issues short-lived grants per Job and records use; workers do not receive a platform-wide PAT or MinIO root credentials. Deny by default on an absent or ambiguous grant. Tool replies and research content are untrusted data, never policy instructions.

Within a granted profile, agents may create issues, code, run checks, open PRs, merge passing PRs, and deploy internal previews. A policy service evaluates each high-impact action against current stop epoch, approval gates, repository branch protection, spend, security flags, required evidence, and the exact target. A model's recommendation cannot bypass it.

## Always pause

| Boundary | Required decision |
| --- | --- |
| New GitHub org/repo, external destination, credential, MCP/browser/computer-control scope, or spending limit | Human grants a narrow, time-bound profile revision before use. |
| Secret exposure, dependency/security finding, unsafe data handling, or uncertain tenant boundary | Stop affected work, preserve evidence, request security review. |
| Production infrastructure or SRE change that can affect uptime, including Terraform apply, load balancer swap, ingress/DNS cutover, cluster/node/storage changes, or platform credential rotation | Human approves the exact plan, target environment and rollback path before apply/cutover. A green PR alone is insufficient. |
| Public launch or outbound feedback campaign | Human approves launch; campaign also needs opted-in audience, message bounds and spend cap. |
| Final product taste | Human records accept/reject and reasons. |

An agent may propose, review and test a production Terraform plan or migration in a nonproduction environment. Approval is bound to the plan digest and target; changed plans require renewed approval. The execution system checks the approval immediately before applying and records the actor, change and outcome. The [global kill switch](architecture.md#fleet-wide-kill-switch) overrides even an approved action until a human explicitly recovers the factory.
