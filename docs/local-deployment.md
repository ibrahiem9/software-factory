# Local deployment

The first target remains the existing local Kubernetes track: single-node k3d, Postgres, MinIO, Gitea for local fixtures, fake-Slack approvals, Loki, optional Prometheus/Grafana, orchestrator and dispatcher Deployments, and worker Jobs. The current code can poll real GitHub issues with a PAT and run a per-project worker image/check command. See [local/README.md](../local/README.md) for commands and port forwards.

`make smoke` runs the stub path against live local services. `make full` uses a real Claude CLI and credentials in `.env.local`; `make soak` exercises serial and concurrent tasks plus cleanup. `go test -p 1 ./...` checks Go behavior. Existing CI runs tests and smoke. Runbooks must not imply that these commands test artifact intake, autonomous merge, preview deployment, or the proposed kill switch.

The smoke script checks task creation, worker Job execution, pull request creation, MinIO artifact storage, a fake Slack message, and Loki logs. The stack pins a MinIO-compatible image for the server and bundled client.

Worker run artifacts are written under `artifacts/<POD_NAMESPACE>/<taskID>/run.json`
when the worker receives `POD_NAMESPACE` (the Job template injects it through the
Kubernetes Downward API). The namespace prefix lets a shared bucket use
project-scoped, minimal MinIO/S3 IAM policies. Jobs without `POD_NAMESPACE`
retain the legacy `artifacts/<taskID>/run.json` key, and invalid non-empty
namespace values fail the worker rather than producing an unsafe key.

## Current operator gotchas

- Match `projects.worker_image` and `projects.check_commands` to the target stack. `CHECK_COMMANDS` uses semicolons as separators; YAML-folded newlines do not act as separators.
- Dependent slices merge sequentially. Place separate `Closes #N` lines in a PR when multiple issues are intended to close.
- The worker harness can commit agent changes after a run. A repository-specific acceptance command should exercise real behavior, not only self-authored unit tests.
- For a new local repo, seed the project row and toolchain, configure the Git provider and trigger label, and verify the issue poll or Gitea webhook path before running a full task. Keep credentials in Kubernetes secrets, not issue text.

## Issue polling and trigger labels

With `GIT_POLL_INTERVAL` enabled, the orchestrator polls open GitHub issues for
each project. By default, `projects.trigger_label` (default `agent-go`) is an
exact label allowlist: only open issues carrying that label are listed and
ingested.

To explicitly opt a project into polling **all open issues**, including issues
created without a label, set its trigger label to the `*` sentinel:

```sql
UPDATE projects SET trigger_label = '*' WHERE repo_full_name = 'owner/repo';
```

All other trigger-label values retain the existing label filter. The `*` mode
still excludes pull requests (GitHub's issues API returns both) and does not
bypass approval, merge, budget, safety, or credential boundaries. It is
supported by the GitHub polling lister; providers without the optional
all-open-issues capability (currently Gitea) log a warning and skip that
project rather than treating `*` as a literal label.

The `*` sentinel applies to issue polling only. Webhook ingestion
(`POST /git/webhook`) stays label-event-driven: non-label issue actions such
as `opened` or `edited` are acknowledged and ignored (`!evt.LabelAction`), and
ingestion is attempted only for GitHub `labeled` or Gitea `label_updated`
events. A webhook-based project using `trigger_label = '*'` therefore still
needs a trigger-label event or a manual `POST /tasks` call to pick up an
unlabeled issue.
