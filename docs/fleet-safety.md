# Fleet safety: controlled F4 validation

This slice implements durable stop, scoped broker grants for isolated stub Jobs,
and recovery controls. **Unattended factory execution remains disabled.** Real
GitHub/model/MCP/browser credentials are not issued by this broker. Their
provider-specific scope, revocation and egress adapters still need implementation
and live acceptance evidence before F4 can be called complete.

## Durable stop and recovery

Migration 000011 creates the fleet singleton, monotonically increasing epoch,
capability grants, dispatch intents and safety audit events. The initial epoch
is 1. Production command wiring always enables the safety gate; a missing row,
missing migration or unavailable database denies new work.

`POST /admin/stop` accepts `{"reason":"operator reason"}` with bearer
`FACTORY_STOP_TOKEN`; its actor comes from `FACTORY_OPERATOR_ID`, never request
text. It commits the stopped epoch and broker revocations before Kubernetes
cleanup. Repeated stop calls while stopped preserve the epoch and append audit
evidence. Stop applies to legacy and factory dispatch, ingestion, planning,
publication, approvals, verification scheduling and retries. Task budget halts
remain separate.

`GET /admin/stop` uses the same credential and reconciles the observed inventory.
The response includes epoch, status, active Jobs/Pods, active broker grants,
unresolved dispatch intents and cleanup failures. `stopping` is deliberately
incomplete. `stopped_confirmed` requires no observed active fleet Jobs/Pods, no
live broker grants, no unresolved creates, no pending Pod termination evidence
and no cleanup errors. An accepted
Kubernetes delete request alone does not prove termination. The controller
retries cleanup each second and logs incomplete cleanup until resolved.

`POST /admin/resume` uses a **different** `FACTORY_RESUME_TOKEN` and configured
`FACTORY_RECOVERY_OPERATOR_ID`, with a reason. It performs fresh reconciliation,
requires confirmed cleanup, audits recovery and advances the epoch again.
Restarting controllers never clears stop. Recovery cancels old queued/leased/
running Jobs and pending tasks, blocks scheduled plan issues and invalidates
plan approvals; it does not restart old work. An operator must reconcile remote
side effects and explicitly prepare fresh work/plan approval.

All these tokens are operator credentials. Do not inject them into worker Jobs.
The optional `factory-safety-tokens` Secret supplies keys `stop` and `resume` to
the orchestrator. Configure the operator identities through the deployment's
existing configuration mechanism. If tokens are absent, HTTP administration
is unavailable; epoch enforcement and background cleanup still run. Recovery
credentials cannot equal stop credentials.

## Action and dispatch boundaries

Operations pin one epoch and recheck it immediately before provider requests
(including redirects), namespace operations and privileged actions. Scheduling
transactions lock fleet state against stop. Dispatch writes a durable create
intent before each bounded Kubernetes request. Interrupted or ambiguous creates
remain parked, excluded from automatic reclamation/retry, and prevent confirmed
stop. A fresh inventory is required after a create completes; an earlier empty
list cannot certify its absence.

After independently confirming the exact provider request has terminated, a
recovery operator can resolve an ambiguous intent using:

```text
POST /admin/dispatch-intents/<intent UUID>/resolve
Authorization: Bearer <recovery token>
{"reason":"evidence that exact request ended", "request_terminated":true}
```

This requires at least 30 seconds since the intent, a stopped fleet and fresh
empty Job/Pod inventory. Time passing or an absent Job alone is insufficient;
the human attestation supplies the otherwise missing request evidence. The
request and actor are audited. Never attest completion while a request may
still be running.

Legacy workers require the dispatch-pinned `FACTORY_STOP_EPOCH`, recheck before
checkout, model/check commands, push, artifact write and PR creation, and poll
policy each second with bounded queries. Stop, stale epoch or policy outage
cancels work and kills command process groups; controller cleanup does not wait
for that cooperative path. Terminal worker writes cannot revive cancelled work.

An external request already in flight can finish. Epoch checks cannot retract
it. Legacy model child tools also retain their legacy direct credentials: Job
termination does **not** revoke a leaked PAT, model key or MinIO root key.
`stopped_confirmed` certifies observed workloads and broker-local grants, not
revocation of those legacy platform credentials. In particular, zero-grace
Pod deletion and absence from the Kubernetes API do not prove process exit on
an unreachable node. The evidence gate below prevents API disappearance from
clearing an observed Pod. Provider-backed fencing and live node-partition
acceptance remain blockers for unattended factory execution.

Legacy `extra_env` cannot replace template-owned variables, the policy database,
credential routes, `FACTORY_*` values or process-loader settings.

## Durable Pod termination evidence

Migration 000012 adds `fleet_pod_terminations`. Cleanup commits each observed
fleet Pod's UID, namespace, name, node name and stopped epoch **before** deleting
Jobs or Pods. It inventories again before Pod deletion and after cleanup. If
inventory or persistence fails, that deletion stage is denied. Production wiring
requires the evidence store; API disappearance, a delete acknowledgement, a
controller restart or a same-name replacement cannot discharge a pending UID.
`GET /admin/stop` returns these as `pending_pod_terminations`. Both cleanup
confirmation and the transactional recovery gate require no pending records.

Automatic resolution requires an observed terminal phase plus current terminated
states, container IDs and exit timestamps for every declared regular, init and
ephemeral container. Missing statuses, including init sidecars that never
started, conservatively require manual evidence. Phase `Failed` alone is
insufficient: the control plane can assign it to Pods on lost nodes. See the
[Kubernetes Pod lifecycle](https://kubernetes.io/docs/concepts/workloads/pods/pod-lifecycle/).
Container exit evidence is retained without Pod environment or secret data. A
later live/incomplete observation reopens the UID's obligation.

Forced deletion commonly removes a Pod before terminal statuses can be observed.
After independently verifying **all processes for that exact UID have exited**,
or verifying that its exact host is powered off/fenced so they cannot continue,
a recovery operator can record evidence:

```text
POST /admin/pod-terminations/<Pod UID>/resolve
Authorization: Bearer <recovery token>
{"reason":"exact UID, host/provider identity and independent exit/fencing evidence", "processes_terminated":true}
```

The configured recovery actor is audited; the stop token and worker grants
cannot authorize this operation. A stopped fleet and a fresh inventory with no
active Jobs/Pods are required. Unknown or already resolved UIDs are rejected.
The attestation resolves only that UID; it does not resolve dispatch intents,
revoke provider credentials, resume work or execute a node-fencing operation.
Record the exact node/provider identity in the reason; node-name reuse, elapsed
time, `NotReady`, API absence and a successful delete are not fencing evidence.
Production fencing still needs the exact infrastructure approval.

This is evidence for **observed Pods**, not a complete node-process census. It
cannot reconstruct Pods removed before inventory (including a create/delete
race), retroactively cover pre-upgrade cleanup, or independently validate a human
attestation. Trusted Kubernetes container statuses are observations rather than
provider-backed host attestation. Keep unattended execution disabled until
provider adapters, workload identity coverage and live partition/fencing checks
prove the stronger contract. Never resume merely because an empty inventory has
no recorded UIDs when previously running workloads were not covered.

## Scoped isolated smoke

The only enabled broker profile is `stub-smoke`, tool `stub`, destination
`local`, zero cost, with a lifetime bounded to 300 seconds (dispatcher: 60).
Each grant is bound to the exact Job, repository, branch, namespace and epoch,
and checked against the persisted leased/running Job. The database stores only
the token hash. Unknown or broader profiles are denied.

Factory smoke rendering ignores project image, command, environment and runtime
overrides. It uses the deployment worker image with a minimal read-only,
non-root container, no volumes, init containers, secret references or mounted
service-account token. Only broker URL, opaque grant and scope are passed.
The isolated worker calls `/capabilities/check` three times and then
`/capabilities/complete`; it does not clone, call a model, push, write S3 or open
a PR. Completion records only stub Job success and revokes the grant; it does
not attest merge or verification. Redirects are rejected to keep grants at the
configured deployment broker. `FACTORY_BROKER_URL` defaults to the internal
orchestrator Service and cannot be selected by project content.

Namespace provisioning reconciles a fixed dispatcher RoleBinding, rejecting
ownership or scope drift. It grants Job management only, with no secret read or
pod-exec permission. Fleet cleanup has cross-namespace Job/Pod list/delete
permissions, selecting `software-factory` worker/verifier labels.

## Emergency operator path

Use a verified **local or approved target context** explicitly. If the policy
store or orchestrator is unavailable:

1. Scale orchestrator and dispatcher Deployments to zero to stop dispatch and
   controller actions. Record prior replica counts.
2. Delete fleet worker/verifier Jobs and Pods across namespaces using both
   `app.kubernetes.io/part-of=software-factory` and
   `app.kubernetes.io/name in (worker,verifier)`. Use zero grace; independently
   observe workloads gone. Keep controllers suspended if any API/node is
   unreachable; deletion acknowledgement is not proof of process termination.
3. Revoke any externally issued or exposed provider credentials. Legacy
   platform credentials require their provider's operator revocation/rotation
   procedure; this broker cannot revoke them.
4. Restore the policy store while dispatch stays suspended. Persist stop by
   calling the trusted stop service/store operation before restoring dispatch
   replicas. Its transaction increments the epoch, revokes broker tokens and
   records the operator and reason. If HTTP is down, run that same operation
   from the trusted operator checkout with network access to Postgres:
   `go run ./cmd/fleet-admin -actor <operator> -reason <evidence> stop` with
   `DATABASE_URL` supplied securely. This fallback can stop/status only; it
   cannot resume or certify Kubernetes termination. Do not clear stop by
   editing its row or restarting a Deployment.
5. Restart the control plane, inspect `/admin/stop` and unresolved intents, then
   use the separate recovery authorization only after evidence is complete.

Production infrastructure or credential changes still require exact human
approval under [agent permissions](agent-permissions.md). This runbook is not
permission to apply production changes.

## Upgrade boundary

Suspend dispatch and reconcile existing Jobs before deploying migrations 000011/000012 and
new controllers. Pre-upgrade binaries do not contain epoch checks; a rolling
restart alone cannot retroactively add the guard to already running workers.
Keep the legacy harness available until its smoke checks pass. This change
prepares local manifests and does not apply production infrastructure. Do not
downgrade migration 000012 while termination records are pending; its down
migration removes that evidence table. Preserve the audit and reconcile the
exact workloads first.

## Acceptance checks

Use a disposable `PGTEST_DSN`; default tests isolate the new policy cases in
fresh schemas. `make f4-smoke` requires Postgres and runs composed HTTP + SQL +
dispatcher + renderer + fake Kubernetes checks. It exercises concurrent isolated
Jobs, grant use/completion, lingering Pods, durable stop/restart, blocked
recovery, ambiguous late creates, durable missing-Pod obligations and separately
authorized UID-specific termination attestation/recovery.

```sh
go test -p 1 ./...
go test -race -p 1 ./internal/safety ./internal/safetycontext ./internal/dispatcher ./internal/intake ./internal/planning ./internal/orchestrator ./internal/gitprovider ./internal/worker ./cmd/worker
go test -tags=integration -p 1 ./internal/dispatcher ./internal/worker
make f3-smoke
make f4-smoke
go vet ./...
go build ./...
```

The controlled smoke uses fake external APIs and launches no model. The separate
`make smoke` / CI k3d gate covers the retained live harness. Neither certifies
external credential revocation or unattended execution. F4 remains open until
those remaining adapters and live acceptance checks pass; F5 autonomous review,
merge and F6 preview remain gated.
