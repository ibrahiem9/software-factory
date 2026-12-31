# Local mode — operator notes

Local-mode harness on a single-node k3d cluster (`agent-local`). Two test depths
share one bring-up path; the profile is selected by `LOCAL_PROFILE`.

## Profiles

| Profile | `LOCAL_PROFILE` | Runtime | Observability | Use |
| --- | --- | --- | --- | --- |
| **smoke** (default) | `smoke` | `claude-stub` (no model, no creds) | Loki + Fluent Bit | Fast infra check (<90s). `make smoke`. |
| **full** | `full` | real `claude` (needs `ANTHROPIC_API_KEY`) | Loki + Fluent Bit **+ kube-prometheus-stack** | Real end-to-end run (<20m). `make full`. |

The default is **smoke**: it never installs Prometheus/Grafana, keeping the
4GB/2-core laptop target. `full` adds kube-prometheus-stack (trimmed) and flips
the control plane to `RUNTIME_ADAPTER=claude` with the `worker-full` image
(Node + Claude CLI + Go toolchain). See [local deployment](../docs/local-deployment.md)
for how this existing harness relates to the Software Factory specification.

The worker also supports `RUNTIME_ADAPTER=codex` through the
`cmd/codex-worker` stream-compatibility shim. That profile expects a custom
worker image containing the shim and the `@openai/codex` CLI, plus an optional
`codex-auth` Kubernetes Secret containing the subscription `auth.json`.

## Commands

```bash
make smoke        # default profile: bring up + assert §4.1 (<90s)
make full         # full profile: kube-prometheus-stack + real Claude + §4.2 (<20m)
make soak         # stub profile: sustained load + cleanup checks (serial+concurrent+approval)
make build-images # build + k3d-import images (worker-full too when LOCAL_PROFILE=full)
make deploy       # stand up the harness (honours LOCAL_PROFILE)
make cluster-up / cluster-down
make dev-tools    # install pinned tilt + air for the hot-reload loop (A19)
make tilt         # run the hot-reload inner loop (after cluster-up + deploy)
```

`make full` requires a real `ANTHROPIC_API_KEY` in `.env.local` (seeded into the
`anthropic-api-key` secret; the worker runs real Claude Code). Grafana admin
creds default to `admin`/`admin`; override with `GRAFANA_ADMIN_USER` /
`GRAFANA_ADMIN_PASSWORD` in `.env.local`.

## Hot-reload dev loop (Tilt + air)

For iterating on the orchestrator or dispatcher, Tilt gives a sub-10s
edit→running cycle instead of the ~60s rebuild→k3d-import→rollout one.

- **Tilt** watches your source and syncs *only the changed files* into the
  running pod (`live_update`), and streams each service's logs in a web UI.
- **air** runs *inside* a dev container (`cmd/<svc>/Dockerfile.dev`,
  `local/tilt/*.air.toml`): it recompiles the Go binary and restarts the
  process in place when Tilt drops new files in. air lives only in the dev
  image — the production images stay clean (distroless, no toolchain).

```bash
make dev-tools                 # one-time: install pinned tilt + air (any host)
make cluster-up && make deploy # Tilt reuses these platform services + ConfigMaps
make tilt                      # opens the Tilt UI; orchestrator+dispatcher hot-reload
# edit cmd/orchestrator/*.go (or internal/*) → live in the pod in <10s
make tilt-down                 # stop Tilt, remove the resources it manages
```

Only the orchestrator + dispatcher hot-reload (the long-lived Go services). The
worker is a per-task Job, not a running service, so it keeps the imported
`worker:local` image from `make deploy`. tilt + air are optional — smoke / full
/ soak and CI never need them; `check-prereqs` skips them with a warning if
absent.

## Expected ports (port-forward to inspect)

```bash
kubectl -n agent-platform      port-forward svc/gitea-http 3000:3000
kubectl -n agent-platform      port-forward svc/minio-console 9001:9001
kubectl -n agent-platform      port-forward svc/fake-slack 13000:13000
kubectl -n agent-observability port-forward svc/loki 3100:3100
# full profile only:
kubectl -n agent-observability port-forward svc/grafana 3001:80
kubectl -n agent-observability port-forward svc/kube-prometheus-stack-prometheus 9090:9090
```

Metrics endpoints (full profile): orchestrator `:8080/metrics`, dispatcher
`:9090/metrics`, worker pods `:9090/metrics`. Scraped via the
ServiceMonitor/PodMonitor objects in `local/manifests/observability/` (applied
only in `full`, after the kube-prometheus-stack CRDs exist).

## Reset flow

```bash
make cluster-down            # delete the cluster (fastest full reset)
make cluster-up && make smoke
```

To switch a running cluster from smoke to full, just `make full` — it installs
the metrics stack and restarts the control plane in place.

## Known failure modes

- **Worker run blocks instead of completing (full):** the demo repo must be a Go
  module so `go build/test ./...` pass. `full.sh` seeds a tiny module
  (`go.mod` + `mathutil/`) on first run; if you reset Gitea's PVC, it re-seeds.
- **Prometheus targets down for k3s control plane:** expected — the values file
  disables the kube-controller-manager/scheduler/proxy/etcd scrape jobs (k3s
  runs them in one container, unreachable on standard ports).
- **Loki replays old logs / 429s:** `read_from_head: false` + raised ingestion
  limits (see `loki-values.yaml`); Fluent Bit drops the `/etc/machine-id` mount
  (absent on k3d nodes).
