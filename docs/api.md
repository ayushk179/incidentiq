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
| Authentication | `Authorization: Bearer <API key>` on every `/api/` route; see [Authentication](#authentication). |

### Authentication

Every route under `/api/` requires an API key, sent as `Authorization: Bearer <key>` (scheme
case-insensitive). The exceptions:

- `GET /health` and `GET /ready`: probes, outside `/api/`;
- `POST /api/v1/alerts/grafana`: authenticated by its own HMAC signature instead.

A missing or wrong key returns `401 UNAUTHORIZED` with `WWW-Authenticate: Bearer`, the same
answer for both cases. Unknown paths under `/api/` also return `401` without a key, so
probing reveals nothing about which routes exist.

Each key belongs to a **client ID**: it appears in the access log (`client_id`) and on
incidents the client creates (`createdBy`). Keys are issued with `go run ./cmd/apikey -client
<name>`, which prints the key once and the line for the server's `API_KEYS`. The server stores
only SHA-256 hashes, so a leaked configuration does not leak usable keys. A client may have
several keys at once, which allows rotation without downtime: add the new key, move the
client over, remove the old one.

The service refuses to start without keys unless `API_AUTH_DISABLED=true` is set explicitly
(local experiments only). Keys authenticate; they do not authorise: every client may use every
endpoint. Per-client scopes and rate limits are future work.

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
  -H "Authorization: Bearer $IQ_API_KEY" \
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

Creating is not idempotent: two identical requests create two investigations. (The alert
webhook is idempotent per alert episode; see [Receive Grafana alerts](#receive-grafana-alerts).)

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
  "source": "api",
  "createdAt": "2026-12-25T12:06:20.101Z",
  "updatedAt": "2026-12-25T12:06:21.412Z"
}
```

`source` is `api` or `grafana_alert`; alert incidents also carry `alertGroupKey` and
`alertStartedAt` (the alert episode). `createdBy` is the API client that created it. `requestId` appears if one was given. `lastError` appears after a failed attempt and is cleared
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
| `source` | all | `api` or `grafana_alert` |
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
    "uncertainties": ["Cross-service order assumes synchronized clocks."],
    "evidence": [
      {"id": "L005", "time": "2026-12-26T10:14:03.120Z", "service": "inventory", "level": "ERROR",
       "line": "L005 2026-12-26T10:14:03.12Z inventory ERROR \"db query failed\" request_id=\"r-81\""},
      {"id": "L006", "time": "2026-12-26T10:14:03.180Z", "service": "checkout", "level": "ERROR",
       "line": "L006 2026-12-26T10:14:03.18Z checkout ERROR \"inventory reservation failed\" request_id=\"r-81\""}
    ]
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
| `evidenceIds` | IDs of log lines the model was shown. Every ID is checked to exist. |
| `evidence` | Every cited line exactly as the model saw it: redacted and cut to the line limit. Filled by IncidentIQ after validation, never by the model, so each claim can be checked without opening Loki. |
| `uncertainties` | What the report could not establish. Read these before acting. |
| `logCoverage` | What was actually searched: per-query results and errors, request-ID discovery, deduplication, what fit in the prompt, what was redacted, whether the answer needed a repair. A query with an `error` or `truncated: true` means the report may be missing evidence; `sampledSlices` means a noisy service was sampled across the window. Log text in it (discovery messages) is redacted like the prompt. |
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

### Receive Grafana alerts

`POST /api/v1/alerts/grafana`

Starts an investigation when Grafana Alerting fires, with no human involved. Configure a Grafana
**webhook contact point** pointing here (provisioned for the demo stack in
`grafana/provisioning/alerting/`). The endpoint **exists only when `GRAFANA_WEBHOOK_SECRET` is
set**; otherwise it returns 404, so a missing secret can never mean "accept unsigned alerts".

**Authentication: HMAC signature (required).** In the contact point's *HMAC signature* settings,
set the same secret, the signature header (`X-Grafana-Alerting-Signature`) and a **timestamp
header** (`X-Grafana-Alerting-Timestamp`; Grafana has no default, so it must be set). Grafana then
sends `hex(HMAC-SHA256(secret, timestamp + ":" + body))`. IncidentIQ:

1. reads the raw body (up to 1 MiB; the 64 KiB API limit does not apply here),
2. rejects a missing or malformed timestamp, or one more than `GRAFANA_WEBHOOK_MAX_SKEW`
   (default 5 m) from its own clock, which blocks replays of captured requests,
3. recomputes the HMAC and compares in constant time,
4. only then parses the JSON.

Failures return `401 INVALID_SIGNATURE` with no detail; the reason is logged. Header names are
configurable (`GRAFANA_WEBHOOK_SIGNATURE_HEADER`, `GRAFANA_WEBHOOK_TIMESTAMP_HEADER`).
Requires a Grafana version with webhook HMAC signing; the demo stack runs 13.4.1, verified live.

**From notification to investigation**

| Rule | Behaviour |
|---|---|
| Status | Only `firing` notifications start investigations; `resolved` is acknowledged and skipped |
| One per episode | Idempotency key = (`groupKey`, earliest `startsAt` of the group's firing alerts). Grafana re-sends a firing group on its repeat interval and when the group changes; those map to the existing investigation. When the group fires again later, the new start time makes it a new episode |
| Services | The alerts' `service` label (`ALERT_SERVICE_LABEL`), restricted to `ALLOWED_SERVICES`, **plus every service they call** (transitively, through `SERVICE_DEPENDENCIES`): the symptom is where users notice, the cause is often downstream. If no known service remains, the notification is skipped |
| Window | From `ALERT_LOOKBACK` (default 10 m) before the earliest `startsAt` to the time received, capped to the most recent `MAX_WINDOW` |
| Title, description | From `alertname` and the alerts' `summary`/`description` annotations; the description also lists the services added from the call graph. The model reads these as the symptom |
| Request ID | None: the investigation discovers the failing requests itself |
| Audit | The notification is stored with the incident (not returned by the API) |

Group alerts by `alertname` in the notification policy, with a short `group_wait` (e.g. 30 s), so a
cascade of alerts from several services arrives as **one** notification and one investigation.

**Responses** are chosen for the sender's retry behaviour:

| HTTP | Body | Meaning |
|---|---|---|
| 202 | `{"outcome":"created","incidentId":"…","status":"PENDING"}` + `Location` | Investigation started |
| 200 | `{"outcome":"duplicate","incidentId":"…","status":"…"}` | This episode is already investigated; retrying changes nothing |
| 200 | `{"outcome":"skipped","reason":"resolved"}` | Also `no_firing_alerts`, `no_known_services` |
| 400 | `INVALID_JSON`, `VALIDATION_FAILED` (no `groupKey`) | Will never succeed as sent |
| 401 | `INVALID_SIGNATURE` | Bad or missing signature, or stale timestamp |
| 413 | `BODY_TOO_LARGE` | Over 1 MiB |

If Grafana reports `truncatedAlerts > 0` (its *Max Alerts* setting), the missing alerts are
logged; the investigation still runs on the alerts received.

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
auth="Authorization: Bearer $IQ_API_KEY"
id=$(curl -s -X POST localhost:8080/api/v1/incidents -H "$auth" -H 'Content-Type: application/json' -d @incident.json | jq -r .incidentId)
while :; do
  status=$(curl -s -H "$auth" localhost:8080/api/v1/incidents/$id | jq -r .status)
  case $status in COMPLETED|FAILED) break;; esac
  sleep 5
done
curl -s -H "$auth" localhost:8080/api/v1/incidents/$id/report | jq .
```

Investigations usually take as long as one or two model calls, from seconds to a few minutes.
Poll every few seconds, with backoff for long waits. A `PENDING` incident with a `lastError` is
waiting to be retried; its `nextRunAt` says when.

---
