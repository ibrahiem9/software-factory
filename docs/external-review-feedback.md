# External review feedback

Projects with `review_enabled=true` get an in-orchestrator reviewer Job and a
policy-gated merge. A project without that gate can still be supervised from
outside: an operator-run supervisor reviews the pull request itself and, on
rejection, posts its findings to the orchestrator so the worker gets a bounded
correction round instead of the change parking for a human. This route is the
external counterpart to the internal correction round; it never approves or
merges anything.

## Configuration

| Variable | Required | Meaning |
| --- | --- | --- |
| `FACTORY_REVIEW_FEEDBACK_TOKEN` | to enable | Bearer token for the route. Unset leaves the route unregistered (404). |
| `FACTORY_OPERATOR_ID` | with the token | Audit actor recorded on the enqueued correction. Orchestrator startup fails if the token is set without it. |

The local orchestrator manifest reads the token from the optional secret
`factory-review-feedback-token` under key `token`. `FACTORY_OPERATOR_ID` is not
injected by the platform manifests; set it through the deployment's existing
mechanism, exactly as for the intake and fleet-stop routes.

## Route

`POST /factory/tasks/{task}/review-feedback`, where `{task}` is the task UUID.
Every response carries `Cache-Control: no-store`.

```sh
curl -sS -X POST \
  -H "Authorization: Bearer $FACTORY_REVIEW_FEEDBACK_TOKEN" \
  -H 'Content-Type: application/json' \
  "http://orchestrator:8080/factory/tasks/$TASK_ID/review-feedback" \
  -d '{
    "summary": "The precision fix is still context-dependent.",
    "findings": [
      {
        "severity": "high",
        "path": "src/bot_trader/treasury_vintages.py",
        "line": 42,
        "body": "Decimal subtraction inherits the caller context.",
        "evidence": "1.23 at precision 28 vs 1.2 at precision 2"
      }
    ]
  }'
```

The body is strict JSON: unknown, duplicate or incorrectly cased fields,
trailing documents and bodies over 4 MiB are rejected. `summary` is required
and at most 16 KiB. `findings` is optional and holds at most 200 entries; each
entry needs a `severity` of `low`, `medium`, `high` or `critical` and a
non-blank `body` of at most 16 KiB. `evidence` is optional (at most 16 KiB),
`path` is optional (at most 1024 bytes) and `line`, if present, must be
positive. `security` is optional. Findings use the reviewer verdict shape, so a
supervisor that already produces `review.Finding` values can post them
unchanged.

On success the orchestrator records the feedback and queues one correction run,
returning `202 Accepted`:

```json
{"enqueued": true, "job_id": "<uuid>", "correction_round": 1}
```

## Status codes

| Code | When |
| --- | --- |
| `202` | Feedback stored and a correction job queued |
| `400` | Task path is not a UUID, or the JSON is invalid or exceeds a bound |
| `401` | Missing or wrong `Authorization: Bearer` token |
| `404` | Task does not exist |
| `409` | Task is not `in_progress`; the correction budget is exhausted; the fleet is stopped; or the safety epoch changed (re-read and retry) |
| `503` | Route is unconfigured, or an unexpected store failure occurred |

## What a correction round does

The write is atomic with the fleet-safety lock: the orchestrator locks the
safety row, then the task row `FOR UPDATE`, and only proceeds while the task is
still `in_progress`. It requires no `projects.review_enabled` flag and no
`task_reviews` row, because the rejection came from outside the review gate.

The feedback is formatted with the same layout as internal reviewer feedback
(`<summary>\n\nFindings:\n1. [severity] path:line — body (evidence: ...)`) and
stored in `tasks.review_feedback` as `{"text": ...}`, which the worker reads on
its next run. `tasks.correction_rounds` is incremented and the round is shared
with the internal review-fix path: at most two correction rounds in total per
task, after which the route returns `409`. One queued job is inserted with
`kind='run'`, `phase='run'`, `attempt=1`, `status='queued'`; its
`runtime_type` and `parent_job_id` are inherited from the task's latest job
(`stub` when none exists).

An `audit_events` row records the action `external_review_fix_enqueued` with
actor `FACTORY_OPERATOR_ID`, task id and payload
`{"job_id","correction_round","findings","source":"external"}`.

The route does not verify the findings, re-run the supervisor, or merge the
resulting change; it only hands bounded feedback to the worker. A task whose
budget is exhausted or that has left `in_progress` must be handled by the
operator.
