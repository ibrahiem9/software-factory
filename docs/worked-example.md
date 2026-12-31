# Worked example: research brief to internal preview

**Illustrative, not a completed factory run.** An operator supplies `research/clinic-scheduler-v1.pdf` and manifest `clinic-scheduler/v1`: private repo `acme/clinic-scheduler`, a scheduler for one clinic, $40 run cap, two concurrent Jobs, browser and GitHub profiles, `go test ./...`, an independently configured scheduling acceptance scenario, and final reviewer `product-owner`. Intake stores artifact SHA-256 `a1…`, manifest version `v1`, and run `R-104` in the project org store.

| Stage | Traceable record | Evidence and decision |
| --- | --- | --- |
| Intake | `R-104`, artifact digest `a1…`, manifest `v1` | Validation passed; private repo and namespace `factory-clinic-scheduler` created or found. A second identical delivery returns `R-104` with no second issue or Job. |
| Issue plan | `I-1` appointment model; `I-2` booking API depends on `I-1`; `I-3` accessible UI depends on `I-1`; `I-4` end-to-end preview depends on `I-2` and `I-3` | Each GitHub issue cites artifact section, acceptance scenario and budget. Operator accepts scope. `I-2` and `I-3` run concurrently only after `I-1` merges. |
| Code and review | PRs linked to each issue and `R-104` | `I-2` first attempt fails the independently defined double-booking check. Worker fixes it, reruns checks, and attaches logs and commit SHA. Passing reviewer and branch rules allow merge. Exhausted failure would block `I-2` and `I-4`. |
| Security pause | `I-3` requests a new external browser destination | Policy denies the call, pauses `I-3`, and records the requested scope. A human either grants a narrow destination or changes the test. No other permission is inferred. A proposed production load balancer swap would additionally require human approval of the exact plan and rollback before cutover. |
| Preview | `preview/R-104`, merged image digest and internal URL | Health check, create-booking, and double-booking rejection pass in the internal preview. Browser capture and external resource identity are attached. A failing preview keeps `I-4` open. |
| Taste verdict | Human `rejected`: “calendar transitions feel abrupt” | The project stays open and internal. The factory creates linked `I-5` with the feedback, revises the preview and asks for a new verdict. Only an explicit later `accepted` verdict completes the milestone. |

At any point an authenticated operator may trigger the [fleet-wide kill switch](architecture.md#fleet-wide-kill-switch). It blocks new leases and merges, revokes grants, and terminates active Jobs; recovery is an audited human action. A task budget halt alone does not stop the whole factory.
