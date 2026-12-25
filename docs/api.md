# IncidentIQ HTTP API

Version 1, base path `/api/v1`. This document describes the API as implemented; planned
endpoints are listed separately at the end and marked as such. For how the system works behind
the API, see [`architecture.md`](architecture.md).

## Conventions

| Topic | Rule |
|---|---|
| Format | JSON request and response bodies, UTF-8. Send `Content-Type: application/json`. |
| Times | RFC 3339 with a time zone, e.g. `2026-12-25T12:00:00Z`. Responses use UTC. |
| IDs | Incident IDs are UUIDs. A malformed ID returns `400 INVALID_ID`. |
| Request size | Bodies are limited to 64 KiB (`413 BODY_TOO_LARGE`). |
| Unknown fields | Ignored in request bodies, so clients can send fields from a newer version. |
| Tracing | Send `X-Request-ID` to correlate your call with IncidentIQ's logs; if absent, one is generated. It is returned in the response header either way. |
| Asynchrony | Creating or retrying an investigation returns `202 Accepted` immediately. The work runs in the background; poll for the result (see [Polling](#polling-for-a-result)). |
| Authentication | **None yet.** Deploy behind a trusted network boundary or an authenticating proxy. |

### Error format

Every error has the same shape:

```json
{
  "error": {
    "code": "VALIDATION_FAILED",
    "message": "request validation failed",
    "details": [
      {"field": "endTime", "issue": "must be after startTime"}
    ]
  }
}
```

- `code` is stable and meant for programs; `message` is for humans and may change.
- `details` appears for field-level validation errors and lists **every** problem found, not
  just the first.
- `status` appears on `REPORT_NOT_READY` and gives the incident's current status.

| HTTP | `code` | Meaning |
|---|---|---|
| 400 | `INVALID_JSON` | Body is not valid JSON or has wrong types |
| 400 | `INVALID_ID` | Path ID is not a UUID |
| 400 | `VALIDATION_FAILED` | Field validation failed (see `details`), or a bad query parameter or cursor |
| 404 | `NOT_FOUND` | No incident with that ID |
| 409 | `REPORT_NOT_READY` | The investigation has not completed; `status` says where it is |
| 409 | `INVALID_STATE` | The operation is not allowed in the incident's current status |
| 413 | `BODY_TOO_LARGE` | Body exceeds 64 KiB |
| 500 | `INTERNAL_ERROR` | Unexpected server error; details are logged, never returned |

---

## Incident lifecycle

```
PENDING ──claim──▶ IN_PROGRESS ──▶ COMPLETED
   ▲                    │
   └── retry backoff ◀──┤  (failure with attempts left)
                        └──▶ FAILED ──POST /retry──▶ PENDING
```

| Status | Meaning | Client action |
|---|---|---|
| `PENDING` | Waiting for a worker, or waiting to be retried after a failure (`nextRunAt`) | Keep polling |
| `IN_PROGRESS` | A worker is investigating | Keep polling |
| `COMPLETED` | A report is available | `GET …/report` |
| `FAILED` | All attempts failed, or a non-retryable error occurred (`lastError`) | Fix the cause if needed, then `POST …/retry` |

`attemptCount` counts attempts in the current run (including attempts interrupted by a crash).
`retryCount` counts manual retries.

---

## Endpoints

### Create an investigation

`POST /api/v1/incidents`

Starts an investigation of the given services over a time window.

| Field | Type | Required | Rules |
|---|---|---|---|
| `title` | string | yes | 1–200 bytes |
| `description` | string | yes | 1–2000 bytes. Given to the model as context, so describe the symptom ("checkout requests time out"). |
| `services` | string[] | yes | Non-empty; every name must be in the server's allow-list (`ALLOWED_SERVICES`) |
| `startTime` | time | yes | Not in the future (5 s tolerance) |
| `endTime` | time | yes | After `startTime`; window at most `MAX_WINDOW` (default 1 h) |
| `requestId` | string | no | A known failing request. Skips discovery and follows this request only. |

**Choosing services and a window.** Include the services showing the symptom *and* the ones
they call: the root cause is often downstream of where the error appears. Keep the window
tight around the incident start; a long window adds unrelated noise and can push discovery
towards older errors.

```bash
curl -s -X POST localhost:8080/api/v1/incidents \
  -H 'Content-Type: application/json' \
  -d '{
    "title": "Checkout requests time out",
    "description": "Customers report checkout hangs for several seconds and then fails.",
    "services": ["checkout", "payments", "inventory"],
    "startTime": "2026-12-25T11:59:00Z",
    "endTime":   "2026-12-25T12:05:00Z"
  }'
```

**202 Accepted**, with `Location: /api/v1/incidents/{id}`:

```json
{"incidentId": "a9b77133-fc33-4b50-8a95-20f4c81a9572", "status": "PENDING"}
```

Errors: `400 INVALID_JSON`, `400 VALIDATION_FAILED`, `413 BODY_TOO_LARGE`.

```json
{
  "error": {
    "code": "VALIDATION_FAILED",
    "message": "request validation failed",
    "details": [
      {"field": "title", "issue": "required"},
      {"field": "services", "issue": "unknown service \"billing\""},
      {"field": "endTime", "issue": "must be after startTime"}
    ]
  }
}
```

Creating is not idempotent: two identical requests create two investigations. (Alert ingestion
will deduplicate by alert group; see [Planned](#planned-endpoints).)

---

### Get an incident

`GET /api/v1/incidents/{id}`

**200 OK**

```json
{
  "id": "a9b77133-fc33-4b50-8a95-20f4c81a9572",
  "title": "Checkout requests time out",
  "description": "Customers report checkout hangs for several seconds and then fails.",
  "services": ["checkout", "payments", "inventory"],
  "startTime": "2026-12-25T11:59:00Z",
  "endTime": "2026-12-25T12:05:00Z",
  "status": "PENDING",
  "attemptCount": 1,
  "retryCount": 0,
  "nextRunAt": "2026-12-25T12:06:31.412Z",
  "lastError": "fetch logs: fetch: all 3 error-line queries failed: no logs could be fetched: …",
  "createdAt": "2026-12-25T12:06:20.101Z",
  "updatedAt": "2026-12-25T12:06:21.412Z"
}
```

`requestId` appears if one was given. `lastError` appears after a failed attempt and is cleared
on success or manual retry. Internal lease fields are never exposed.

Errors: `400 INVALID_ID`, `404 NOT_FOUND`.

---

### List incidents

`GET /api/v1/incidents?limit=20&status=FAILED&cursor=…`

Newest first.

| Parameter | Default | Rules |
|---|---|---|
| `limit` | 20 | 1–100 |
| `status` | all | `PENDING`, `IN_PROGRESS`, `COMPLETED` or `FAILED` |
| `cursor` | — | `nextCursor` from the previous page, passed back unchanged |

**200 OK**

```json
{
  "items": [ { "id": "…", "status": "FAILED", "…": "…" } ],
  "nextCursor": "eyJjcmVhdGVkX2F0Ijoi…"
}
```

`nextCursor` is absent on the last page. Cursors are opaque: do not build or modify them.
Pagination is keyset-based, so pages stay stable while new incidents are created, and deep
pages cost the same as the first.

Errors: `400 VALIDATION_FAILED` (bad `limit`, `status` or `cursor`).

---

### Get the report

`GET /api/v1/incidents/{id}/report`

Returns the latest report once the incident is `COMPLETED`.

**200 OK**

```json
{
  "incidentId": "a9b77133-fc33-4b50-8a95-20f4c81a9572",
  "runNumber": 1,
  "verdict": "ROOT_CAUSE_IDENTIFIED",
  "summary": "Inventory reservations failed with a database error, so checkout rejected orders.",
  "affectedServices": ["inventory", "checkout"],
  "report": {
    "verdict": "ROOT_CAUSE_IDENTIFIED",
    "summary": "…",
    "hypotheses": [
      {
        "rank": 1,
        "title": "Inventory database errors",
        "originatingService": "inventory",
        "confidence": "HIGH",
        "reasoning": "inventory logged a database error (L005) before checkout reported the failed reservation (L006).",
        "evidenceIds": ["L005", "L006"]
      }
    ],
    "timeline": [
      {"logId": "L005", "description": "inventory: database query failed"},
      {"logId": "L006", "description": "checkout: reservation failed, order rejected"}
    ],
    "affectedServices": ["inventory", "checkout"],
    "remediation": ["Check inventory database health and connection limits."],
    "uncertainties": ["Cross-service order assumes synchronized clocks."]
  },
  "logCoverage": {
    "errorFetches": [
      {"service": "inventory", "query": "{service=\"inventory\", level=\"ERROR\"}", "lines": 1, "pages": 1, "durationMs": 12}
    ],
    "traceFetches": [ "…" ],
    "discovery": {"candidates": [ "…" ], "errorLines": 3, "unattributed": 0},
    "correlation": {"linesIn": 14, "duplicates": 3, "unparsed": 0, "events": 11},
    "context": {"lines": 11, "included": 11, "dropped": 0, "cut": 0, "evidenceChars": 1840, "redactions": {"email": 1}},
    "validation": {"attempts": 1}
  },
  "durationMs": 16840,
  "llmProvider": "gemini",
  "llmModel": "gemini-3.6-flash",
  "promptTokens": 1012,
  "completionTokens": 1658,
  "createdAt": "2026-12-25T12:06:38.020Z"
}
```

**Reading a report**

| Field | Meaning |
|---|---|
| `verdict` | `ROOT_CAUSE_IDENTIFIED`: at least one evidence-backed hypothesis. `INSUFFICIENT_EVIDENCE`: something failed but the logs do not show why. `NO_FAILURE_DETECTED`: no failure in the window. |
| `hypotheses` | Up to 3, ranked. `originatingService` is where the failure started, which is often not where the error was reported. |
| `confidence` | `HIGH` requires a cited line from the originating service itself (enforced). `MEDIUM`/`LOW` mean the cause is inferred, e.g. from a caller's timeout. |
| `evidenceIds` | IDs of log lines the model was shown. Every ID is checked to exist. The lines themselves are not stored in the report; use the timeline descriptions and the query in `logCoverage` to find them in your log tool. |
| `uncertainties` | What the report could not establish. Read these before acting. |
| `logCoverage` | What was actually searched: per-query results and errors, request-ID discovery, deduplication, what fit in the prompt, what was redacted, whether the answer needed a repair. A query with an `error` or `truncated: true` means the report may be missing evidence. |
| `runNumber` | 1 for the first run; increases with each manual retry. |
| `promptTokens`, `completionTokens` | As reported by the model API; completion includes reasoning tokens. Absent for the mock provider. |

Errors: `400 INVALID_ID`, `404 NOT_FOUND`, and while the investigation is not complete:

```json
{"error": {"code": "REPORT_NOT_READY", "message": "the investigation has not completed", "status": "IN_PROGRESS"}}
```

---

### Retry a failed investigation

`POST /api/v1/incidents/{id}/retry`

Moves a `FAILED` incident back to `PENDING` with a fresh set of attempts (`attemptCount` reset,
`retryCount` + 1, `lastError` cleared). Use it after fixing the cause of a permanent failure
(for example, an exhausted model quota after it resets).

**202 Accepted**

```json
{"incidentId": "a9b77133-fc33-4b50-8a95-20f4c81a9572", "status": "PENDING"}
```

Errors: `400 INVALID_ID`, `404 NOT_FOUND`, `409 INVALID_STATE` (the incident is not `FAILED`).
The state check and the update are one conditional statement, so two concurrent retries cannot
both succeed.

---

### Health and readiness

| Endpoint | 200 means | Otherwise | Use as |
|---|---|---|---|
| `GET /health` | The process is running | — | Liveness probe. Never checks dependencies: restarting would not fix a database outage. |
| `GET /ready` | The database answered a ping within 2 s | `503` | Readiness probe: stop routing traffic while the database is unreachable. |

Migrations run at startup before the server starts listening, so a ready instance has an
up-to-date schema.

---

## Polling for a result

```bash
id=$(curl -s -X POST localhost:8080/api/v1/incidents -H 'Content-Type: application/json' -d @incident.json | jq -r .incidentId)
while :; do
  status=$(curl -s localhost:8080/api/v1/incidents/$id | jq -r .status)
  case $status in COMPLETED|FAILED) break;; esac
  sleep 5
done
curl -s localhost:8080/api/v1/incidents/$id/report | jq .
```

Investigations usually take as long as one or two model calls, from seconds to a few minutes.
Poll every few seconds, with backoff for long waits. A `PENDING` incident with a `lastError` is
waiting to be retried; its `nextRunAt` says when.

---

## Planned endpoints

Designed, not built. See [`design.md`](design.md#alert-ingestion-grafana-alerting).

| Endpoint | Purpose |
|---|---|
| `POST /api/v1/alerts/grafana` | Receive Grafana Alerting webhooks. HMAC-SHA256 signature over timestamp and body, replay window, one investigation per alert group (idempotent on group key and start time), services taken from alert labels and expanded along the call graph. `202` created, `200` duplicate or skipped, `401` bad signature. |
| `source` filter on list | Filter incidents by origin (`api`, `grafana_alert`). |
