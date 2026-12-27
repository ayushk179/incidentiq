# IncidentIQ — agreed design

This records the design agreed before Phase 1. Change it deliberately, and log the change
in the decisions table in `PROGRESS.md`.

## Positioning
IncidentIQ is automated first-response triage: it runs unattended when a Grafana alert
fires and produces a bounded, reproducible, evidence-checked report. It complements
interactive assistants (an LLM with the Grafana MCP server) rather than competing with
them. Every design choice below follows from "unattended": deterministic queries, hard
budgets, mechanical evidence checks, redaction, and persisted, measurable results.

## Pipeline
1. Trigger: a Grafana alert webhook or `POST /api/v1/incidents`.
2. Discover request IDs (when none supplied): query error-level lines across the listed
   services in the window, extract request IDs, take the top N (default 3).
3. Fan out Loki fetches per service, concurrently, with a bounded pool.
4. Normalize, sort chronologically, dedupe, group by request ID, find the first error
   per service.
5. Redact sensitive values, assign each line a stable ID (`L001`, `L002`, ...), and build
   a size-bounded context.
6. Call the LLM provider.
7. Validate the output, then persist the report.

## Key decisions
- **Job queue:** Postgres `FOR UPDATE SKIP LOCKED` with leases. Same idea as Zeebe job
  activation with a timeout. A separate reaper resets expired leases to PENDING, or to
  FAILED after the maximum attempts. No heartbeat in the MVP: each job has a hard
  timeout and the lease is that timeout plus a margin. Reasoning, lifecycle and
  deferred items (heartbeat, release on shutdown): `docs/job-queue.md`.
- **Fencing:** each claim generates a `lease_token`. Completion is
  `UPDATE ... WHERE id = $1 AND lease_token = $2`; zero rows affected means the lease was
  lost, so roll back.
- **Loki labels:** only `service` and `level`. Request ID is filtered at query time
  (`|= "req-123" | json | request_id="req-123"`), never a label, because of cardinality.
- **Per-service fan-out** is justified by per-service limits, failure isolation and a
  per-service coverage record, not raw speed. Benchmarks use an `httptest` server with
  injected latency, and say so.
- **Loki pagination:** never trust a full page (Loki truncates slice-by-slice and stream-by-stream,
  not by time, so a "start at last timestamp" cursor silently skips lines; found against
  Loki 3.0). A page with fewer than `limit` lines is complete; a full page is discarded and
  the window bisected, earlier half first. A full 1ns window is kept and flagged. Line cap
  per query; reaching it sets `Truncated`.
- **Evidence enforcement:** the validator rejects any cited log ID that was not supplied.
- **Deterministic hints:** first-error-per-service ordered by time and the known call
  graph (order → inventory, order → payment) is passed to the LLM. The mock provider uses
  the same heuristic, so scenario tests are deterministic.
- **Always call the LLM**, even with zero errors; the validator enforces that the
  verdict matches the evidence.
- **Confidence** is categorical: HIGH, MEDIUM, LOW.
- **Pagination** is keyset on `(created_at, id)` with an opaque base64 cursor.
- **Reports** are JSONB for the document; scalar fields stay as columns.
- **Log shipping:** Grafana Alloy (Promtail is end-of-life).
- **Service layer is transport-independent:** handlers (REST, alert webhook, and later
  MCP) are thin adapters over the same service methods.
- **Known limitation:** cross-service ordering assumes synchronized clocks.

## Request-ID discovery

Runs only when the incident has no request ID (always for alert-triggered incidents).
`investigation.Discover` is a pure function over per-service error lines; fetching them
reuses the concurrent per-service fetch.

1. Error lines per service: `{service="x", level="ERROR"}`, budget 1000 lines per service. A
   service over budget is re-read as 10 time slices of 100 lines; sampled lines are weighted
   so counts estimate the true totals (`docs/architecture.md` §5.1).
2. Extract `request_id` from the JSON line. Lines without a valid ID (1-128 printable
   characters, no whitespace) are kept as *unattributed* evidence, not dropped.
3. Rank (revised 2026-12-26): not steady noise (signature in ≥ 75% of 20 window slices), then
   most services with errors, then burst peers (in or next to the densest slice; for alerts
   the slice is searched up to the alert start), then most error lines, then earliest first
   error, then request ID. Take the top N (default 3). Details: `docs/architecture.md` §5.1.
   Revised again 2026-12-26: a baseline (error lines of the hour before the window) marks
   each signature new, surging or known; known replaces steady as noise when available,
   new/surging ranks after cross-service spread, and known lines are left out of the burst.
4. Zero errors: no request IDs; the pipeline still runs and the LLM may return
   NO_FAILURE_DETECTED.

The root-cause service may log no error at all (scenario A: payment-service only sleeps);
the request ID is discovered through the caller's error, and correlation then fetches every
line of that request, errors or not.

**Former weakness, addressed 2026-12-26:** when every candidate had one error in one service,
only "earliest first" separated them, so stale noise could outrank the incident. Without a
window (unit tests calling `Discover` with no options) the old order still applies, pinned
in `TestDiscoverRealScenarioLines`. Alert start is used to bound the burst search rather
than as a ranking key: it lags the onset.
- Down-weight request IDs whose errors all come from one known-noisy message.

## Correlation

`investigation.Correlator.Correlate` is a pure function from fetched evidence to timelines.
- **Normalize:** JSON lines become events (time, service, level, request ID, msg, sorted
  attrs); the line's own `time` is preferred over the Loki entry time; non-JSON lines
  (panics, stack traces) are kept with the raw line as the message.
- **Dedupe:** exact copies only, keyed by (service, Loki timestamp, raw line). Lines arrive
  twice by design (error-line fetch and trace fetch); similar lines at different times are
  real repeats and are kept.
- **Order:** event time, service, Loki time, raw line (total, deterministic). Cross-service
  order assumes synchronized clocks.
- **Error chain:** first error per service, time-ordered; when a callee's first error is within
  100ms of its caller's, the callee goes first. 100ms is an assumed clock-jitter bound, not a
  measurement.
- Correlation states facts only. Interpreting them (e.g. "the error text names
  payment-service, so blame it", needed for scenario A where the root cause logs no error)
  is the provider's job.

## Mock provider (heuristic-v1)
Deterministic stand-in for the LLM (`internal/investigation/mock.go`), so the pipeline runs
without an API key and scenario results are reproducible.
- Lines are numbered `L001…` before the provider runs: request timelines in rank order,
  then errors outside the followed requests. Reports cite only these IDs.
- Per followed request: take the first error of the error chain. If its text (msg plus
  `error`/`reason`/`panic` fields) names a service its own service calls, blame that callee;
  otherwise blame the first error's service. One hypothesis per distinct origin, ranked by
  request rank.
- Confidence: HIGH if the origin logged an error in that request, MEDIUM if it logged other
  lines, LOW if it logged nothing.
- Verdict: ROOT_CAUSE_IDENTIFIED with any hypothesis; INSUFFICIENT_EVIDENCE when errors exist
  but none is in a followed request; NO_FAILURE_DETECTED with no error lines.
- Titles and remediation are templates per error class (timeout, 5xx, malformed response,
  panic, generic). Uncertainties list fetch errors, truncation, blame-only origins,
  unexplained errors, discovery coverage and the clock assumption.

Live results (2026-12-25, no request ID supplied): A payment-service MEDIUM (timeout),
B inventory-service HIGH, C payment-service MEDIUM (malformed response), D payment-service
HIGH, E order-service HIGH (panic). Known limit: the blame rule is substring matching on
service names; Phase 4's LLM replaces it.

## Context builder (Phase 4, step 1)
`internal/investigation/promptctx.go`, `redact.go`. The only path from evidence to a
provider: correlation → redact (copy, cached per event so identities still match) →
number lines L001… → cut long lines → fit the budget → render the prompt.
- Redaction: JWTs, `user:pass@` in URLs, Bearer/Basic values, `password=`/`token:`/
  `api_key` style pairs, emails, card numbers (13–19 digits, first digit 2–6, Luhn), and
  whole values of fields whose name looks sensitive. Heuristic: errs towards redacting.
  Counts by kind go to `log_coverage.context.redactions`.
- Budget (`LLM_MAX_EVIDENCE_CHARS`, default 48000; `LLM_MAX_LINE_CHARS`, 1000): greedy by
  priority — errors and warnings of followed requests, then their other lines by request
  rank, then errors outside them. IDs are assigned before the budget, so an ID never changes;
  omitted lines leave gaps, are counted, and are told to the model.
- Prompt: a fixed system prompt (rules + output contract) and a user prompt with
  `<incident>`, service dependencies, coverage notes, and `<evidence>` grouped by request.
  Every untrusted value is Go-quoted with `<`/`>` escaped, so a log line cannot start a new
  evidence line or close a block.

## Alert ingestion (Grafana Alerting)

*Built 2026-12-26. As built, the differences from the text below: a timestamp header is required
(Grafana has no default name; ours is `X-Grafana-Alerting-Timestamp`); the endpoint exists only
when the secret is set; the body limit for this route is 1 MiB; services expand transitively
downstream; Grafana 13.4.1 in the demo stack. Reference: `docs/api.md`, `docs/architecture.md` §4.1.*

Endpoint: `POST /api/v1/alerts/grafana`, receiving Grafana's default webhook JSON payload.

**Authentication: HMAC-SHA256.** The contact point is configured with a shared secret and
a timestamp header. Grafana computes `HMAC(timestamp + ":" + body)` and sends it hex-encoded
in `X-Grafana-Alerting-Signature` (default header name). The handler:
1. Reads the raw body through `http.MaxBytesReader` before decoding, because the
   signature covers the exact bytes.
2. Rejects timestamps older than `GRAFANA_WEBHOOK_MAX_SKEW` (default 5m) to block replays.
3. Recomputes the HMAC and compares with `hmac.Equal` (constant time), returning 401 on
   mismatch.

**Mapping a notification to an investigation:**
- Only `status: "firing"` notifications create investigations. Resolved ones get 200
  with `skipped: resolved`. Also enable "Disable resolved message" on the contact point.
- One investigation per notification group.
- Services: union of the firing alerts' `service` labels, expanded with the configured
  dependency map (`order-service → payment-service, inventory-service`). The symptom shows
  in one service; the cause may be upstream. Unknown services are ignored; if none remain,
  respond 200 with `skipped: no_known_services`.
- Window: start = earliest `startsAt` minus `ALERT_LOOKBACK` (default 10m); end = time
  received; capped to the maximum window, keeping the most recent part.
- Title from `alertname`; description from the `summary` and `description` annotations.
- No request ID, so the run uses request-ID discovery.
- The raw payload is stored in `alert_payload` for audit.

**Idempotency.** Grafana re-sends notifications for an active group (repeat interval,
group changes). One investigation per episode: a notification continues the group's latest
episode if it has the same earliest firing `startsAt`, or if any of its alerts (firing or
resolved) started no later than the episode was last seen (`alert_last_seen_at`), and then
returns the existing incident ID. A per-group advisory lock serialises deliveries; the unique
index on `(alert_group_key, alert_started_at)` is a backstop. (Revised 2026-12-27: keying on
the earliest start alone opened a second investigation when the earliest alert resolved
while others kept firing.)

**Responses.** 202 with the created incident ID; 200 for duplicates and intentional skips
(so Grafana does not retry); 400 for malformed payloads; 401 for bad signatures; 413 for
oversized bodies.

**Grafana provisioning (Phase 2).** Files under `deployments/grafana/provisioning/alerting/`:
- One multi-dimensional rule, `HighErrorRate`, on a Loki query such as
  `sum by (service) (count_over_time({level="error"}[1m]))`, producing one alert instance
  per service, with a `service` label.
- A webhook contact point pointing at `http://incidentiq:8080/api/v1/alerts/grafana`,
  with the HMAC secret and timestamp header.
- A notification policy grouping by `alertname`, with a short `group_wait` (around 30s)
  so cascading alerts from several services land in the same notification. The default
  `groupKey` without grouping labels is a constant, which is why explicit grouping matters.

## Schema
```sql
CREATE TABLE incidents (
    id                UUID PRIMARY KEY,
    title             TEXT        NOT NULL,
    description       TEXT        NOT NULL,
    services          TEXT[]      NOT NULL,
    request_id        TEXT,
    window_start      TIMESTAMPTZ NOT NULL,
    window_end        TIMESTAMPTZ NOT NULL,
    source            TEXT        NOT NULL DEFAULT 'api'
        CHECK (source IN ('api','grafana_alert')),
    alert_group_key   TEXT,
    alert_started_at  TIMESTAMPTZ,
    alert_payload     JSONB,
    status            TEXT        NOT NULL
        CHECK (status IN ('PENDING','IN_PROGRESS','COMPLETED','FAILED')),
    attempt_count     INT         NOT NULL DEFAULT 0,
    retry_count       INT         NOT NULL DEFAULT 0,
    next_run_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    lease_token       UUID,
    lease_owner       TEXT,
    lease_expires_at  TIMESTAMPTZ,
    last_error        TEXT,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK (window_end > window_start),
    CHECK (source = 'api' OR (alert_group_key IS NOT NULL AND alert_started_at IS NOT NULL))
);
CREATE INDEX idx_incidents_claimable ON incidents (next_run_at) WHERE status = 'PENDING';
CREATE INDEX idx_incidents_leases    ON incidents (lease_expires_at) WHERE status = 'IN_PROGRESS';
CREATE INDEX idx_incidents_listing   ON incidents (created_at DESC, id DESC);
CREATE UNIQUE INDEX uq_incidents_alert_group
    ON incidents (alert_group_key, alert_started_at) WHERE source = 'grafana_alert';

CREATE TABLE investigation_reports (
    id                 UUID PRIMARY KEY,
    incident_id        UUID        NOT NULL REFERENCES incidents(id),
    run_number         INT         NOT NULL,
    verdict            TEXT        NOT NULL
        CHECK (verdict IN ('ROOT_CAUSE_IDENTIFIED','INSUFFICIENT_EVIDENCE','NO_FAILURE_DETECTED')),
    summary            TEXT        NOT NULL,
    affected_services  TEXT[]      NOT NULL,
    report             JSONB       NOT NULL,
    log_coverage       JSONB       NOT NULL,
    duration_ms        INT         NOT NULL,
    llm_provider       TEXT        NOT NULL,
    llm_model          TEXT        NOT NULL,
    prompt_tokens      INT,
    completion_tokens  INT,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (incident_id, run_number)
);
```

The alert columns can ship in the Phase 1 migration (nullable, harmless), or arrive in a
separate migration in Phase 3. Adding them later is the more realistic practice of
evolving a schema with migrations.

Claim query:
```sql
UPDATE incidents
SET status = 'IN_PROGRESS', lease_token = $1, lease_owner = $2,
    lease_expires_at = now() + $3::interval,
    attempt_count = attempt_count + 1, updated_at = now()
WHERE id = (
    SELECT id FROM incidents
    WHERE status = 'PENDING' AND next_run_at <= now()
    ORDER BY next_run_at
    FOR UPDATE SKIP LOCKED
    LIMIT 1
)
RETURNING *;
```
The report insert and the fenced status update to COMPLETED run in one transaction.

## API
| Method and path | Success | Errors |
| --- | --- | --- |
| `POST /api/v1/incidents` | 202 `{incidentId, status}` + `Location` | 400 validation, 413 body too large |
| `POST /api/v1/alerts/grafana` | 202 created; 200 duplicate or skipped | 400 malformed, 401 bad signature, 413 |
| `GET /api/v1/incidents/{id}` | 200 incident | 404 |
| `GET /api/v1/incidents/{id}/report` | 200 report | 404 no incident, 409 `REPORT_NOT_READY` with current status |
| `GET /api/v1/incidents?limit=&status=&source=&cursor=` | 200 `{items, nextCursor}` | 400 bad cursor or limit |
| `POST /api/v1/incidents/{id}/retry` | 202 (only from FAILED; conditional update) | 404, 409 `INVALID_STATE` |
| `GET /health` | 200 when the process is alive | |
| `GET /ready` | 200 when the DB is reachable and migrations are applied | 503 |

Create validation: services non-empty and in an allow-list; `endTime` after `startTime`;
window no longer than a configured maximum (default 1h); `startTime` not in the future;
length caps on title and description; body limited with `http.MaxBytesReader`.
Retry resets `attempt_count`, increments `retry_count` and clears `last_error`.

Error shape:
```json
{"error": {"code": "VALIDATION_FAILED", "message": "request validation failed",
           "details": [{"field": "endTime", "issue": "must be after startTime"}]}}
```

## LLM output contract
```json
{
  "verdict": "ROOT_CAUSE_IDENTIFIED | INSUFFICIENT_EVIDENCE | NO_FAILURE_DETECTED",
  "summary": "...",
  "hypotheses": [{"rank": 1, "title": "...", "originatingService": "payment-service",
                  "confidence": "HIGH", "reasoning": "...", "evidenceIds": ["L014"]}],
  "timeline": [{"logId": "L014", "description": "..."}],
  "affectedServices": ["..."],
  "remediation": ["..."],
  "uncertainties": ["..."]
}
```
Validator rules: every cited ID exists in the context; `originatingService` is a
requested service; ROOT_CAUSE_IDENTIFIED needs at least one hypothesis with evidence;
NO_FAILURE_DETECTED is rejected when the context has error-level lines. On failure, make
one repair attempt with the validation errors, then fail the run.

Implementation (`internal/investigation/validate.go`): providers return raw text;
`ParseReport` strips a Markdown fence, decodes (unknown fields ignored; wrong types, trailing
content and prose are problems) and normalizes nulls to `[]`. `Validate` adds: HIGH must cite
a line of the originating service itself; ranks 1..n; at most 3 hypotheses; required strings;
size caps (2000 chars per string, 10 remediation, 20 uncertainties, 50 timeline items). It
returns every problem as `{field, issue}` with a JSON path. The processor asks once more with
the previous answer and `RepairPrompt(problems)`; a second failure returns `ErrInvalidOutput`
and the queue retries the job. Token counts of both calls are summed; `log_coverage.validation`
records `attempts` and `firstProblems` for the evaluation harness.

## Gemini provider (Phase 4, step 3)
`internal/llm/gemini`, plain `net/http`. `POST {base}/models/{model}:generateContent` with the
key in the `x-goog-api-key` header (never the URL). `systemInstruction` = system prompt;
`contents` = user prompt, plus `model` (previous answer) and `user` (RepairPrompt) on a repair.
`generationConfig`: `responseMimeType: application/json`, `responseSchema` (the contract's shape
and enums), `maxOutputTokens`. Thought parts are skipped; completion tokens include thinking.

| Failure | Handling |
| --- | --- |
| transport, 500/502/503/504 | retry in client, full-jitter backoff 1s..10s, `LLM_MAX_RETRIES` |
| 429 per-minute | wait Google's `RetryInfo.retryDelay` if ≤ 30s, else return (job backoff) |
| 429 per-day (`QuotaFailure` quotaId contains PerDay) | permanent: FAILED, retry by API after reset |
| 400, 401, 403, 404 | permanent |
| blocked prompt or SAFETY-like finish reason | permanent |
| MAX_TOKENS | answer returned as is; validation fails; repair |

A limiter shared by all workers spaces calls `60s / LLM_RPM` apart (one process; several
replicas would need a shared limiter). Config validation requires `WORKER_JOB_TIMEOUT >
2 × LLM_TIMEOUT` so an answer plus a repair fit in one attempt. The 429 detail parsing follows
Google's documented error envelope but has not yet been seen live.

Live (2026-12-25, gemini-3.6-flash, scenario B evidence): 1 request, valid on the first
attempt, inventory-service HIGH citing L004–L006; 1012 prompt / 1658 completion tokens; 16.5s.

## Evaluation harness (Phase 4, step 4)
`internal/eval`, `cmd/eval`. Case files (`internal/eval/cases/*.json`, embedded) hold an
incident, raw JSON log lines with microsecond offsets, and the expected verdict, origin(s) and
key root-cause lines. A fake Loki serves them with the real label/request-ID filtering; the real
Fetcher → Correlator → ContextBuilder → provider → validator → repair path runs, under a 5-min
case timeout. Scoring is deterministic: valid report, verdict, top-N origins equal the expected
set, every key line cited. Cases: A–E real demo captures; F noise storm, G two failures,
H misleading caller message (the blame rule fails it), I no failure — all synthetic and labelled.
`cmd/eval` prints the planned request count and needs `-yes` for a real provider; it saves
`eval/results/<date>-<model>.json|.md` and `-prompts/` transcripts (system prompt, per-case user
prompt, raw answers, repairs). The mock baseline runs in `go test`.

## Post-MVP: MCP server
Expose deterministic operations as read-only MCP tools over the same service layer:
- `trace_request(request_id, window)`: one ordered, deduplicated timeline across services.
- `first_error_chain(services, window)`: first error per service, ordered by time and
  call graph, separating origin from symptoms.
- `get_triage_report(incident_id)` and `list_incidents(filters)`.

Interactive assistants then call tested code instead of improvising query chains. No
tool modifies production systems. Not part of the MVP.

## Phase 1 steps
1. Config and slog logging
2. Local Postgres via docker-compose, `.env.example`, Makefile
3. Embedded goose migrations, pgxpool, HTTP server with `/health` and `/ready`, graceful shutdown
4. Domain model and state transitions
5. Repository with integration tests (testcontainers)
6. Service layer and validation
7. Handlers, error format, middleware
8. Wrap-up: race, vet, lint, PROGRESS.md
