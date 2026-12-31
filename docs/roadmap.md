# Staged roadmap

## Internal MVP, in dependency order

| Slice | Result | Acceptance gate |
| --- | --- | --- |
| F1 local harness | Go module, Kubernetes manifests and CI use consistent project identifiers | Go build, vet, tests and local k3d smoke checks pass |
| F2 intake | Artifact + manifest validated, stored and replay-safe; repo and namespace provisioned | Duplicate delivery creates no duplicate side effects; partial failures reconcile |
| F3 planning | Traceable GitHub issues and dependency scheduler | Independent issues run concurrently; blocked predecessors park descendants |
| F4 safety | Scoped grants, deterministic action policy and fleet-wide kill switch | Kill stops scheduling, active Jobs and privileges; restart preserves stop; human recovery audited |
| F5 execution/review | Automated reviewer, checks, external verification and policy-controlled autonomous merge | Failure/security/uptime gates pause; passing PRs merge and retest at integration head |
| F6 preview/taste | Internal deployment and final human verdict | Working preview evidence; rejection returns to issues; no public release by default |
| F7 knowledge/routing | Private project memory, skill workflow, pluggable shadow routing evaluation | No private leakage; routing activated only after verified quality and cost comparison |

## Adopt only on measured need

| Component | Role | Trigger |
| --- | --- | --- |
| Langfuse | Trace prompts, model routes and evaluation outcomes | Existing audit/metrics cannot explain cost or quality regressions on representative runs |
| Model or MCP gateway | Central auth, routing, rate and egress controls | Direct scoped grants become hard to audit or rotate across multiple providers |
| vCluster | Stronger tenant control-plane isolation | A real multi-tenant customer workload exceeds namespace isolation requirements |
| GPU inference | Run selected models privately or at lower cost | Measured throughput/cost and data policy justify GPU operations |
| RWX filesystem | POSIX sharing across Jobs | A measured workload cannot use S3/object handoff and a supported storage backend is chosen |
| Customer intake and billing | Accept and deliver a **whole project**, isolated per tenant | Internal artifact-to-preview loop succeeds repeatedly; isolation, support and billing contract are ready |
| External feedback | Bounded opt-in audience research | Human-approved campaign has audience, messages, privacy review and spend limit |

Production EKS or other hosting can follow once the local path has evidence. No DaemonSet, gateway, vCluster, GPU service, or extra shared filesystem is part of the first milestone merely to make the architecture look complete.
