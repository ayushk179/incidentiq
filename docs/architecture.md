# IncidentIQ architecture

This document explains how IncidentIQ works, why it is built this way, and how it is meant
to grow. It is written for engineers who will run, extend or review the system. Every
section separates what is **built** from what is **designed but not built**, so nothing
here overstates the current state.

Related documents: [`api.md`](api.md) (HTTP API), [`job-queue.md`](job-queue.md) (queue
internals and deferred items), [`design.md`](design.md) (the original agreed design and
schema), [`spec.md`](spec.md) (requirements), [`../PROGRESS.md`](../PROGRESS.md) (decisions
log and measured results).

---

## 1. What problem it solves

When a production alert fires in a system of many services, the first twenty minutes of an
incident usually go the same way: someone opens the log tool, searches each service for
errors in the alert window, finds a request ID, follows it across services, works out which
service failed first and which ones only reported the failure, and writes a summary for the
channel. The steps are mechanical; the judgement at the end is not.

IncidentIQ automates that first response. Given a time window and a set of services (from an
alert or an API call), it:

1. finds the failing requests in the logs,
2. reconstructs what happened to them across services,
3. asks an LLM to explain the most likely root cause, citing specific log lines,
4. checks mechanically that every citation is real and the conclusion is consistent, and
5. stores a structured report that an on-call engineer can read in a minute.

It is built to run **unattended**: no human prompts it, so every step is bounded (time,
number of log lines, prompt size, retries), every answer is checked, and every result is
stored with enough metadata to audit and measure it later.

### What it is not

- Not an interactive chat assistant. An engineer exploring logs with an LLM and a log-tool
  integration is a different, complementary workflow. IncidentIQ produces a first report
  before anyone is looking.
- Not an alerting system. It consumes alerts (Grafana webhooks) or API calls; it does not decide when
  something is wrong.
- Not a remediation tool. It never changes production systems; it reads logs and writes
  reports.

---

## 2. System context

```mermaid
flowchart LR
    subgraph Producers
        A[Alerting system<br/>Grafana Alerting<br/>signed webhook]
        U[Engineer or tool<br/>REST client]
    end

    subgraph IncidentIQ
        API[HTTP API]
        Q[(PostgreSQL<br/>incidents + reports<br/>= job queue)]
        W[Worker pool<br/>+ reaper]
    end

    subgraph Dependencies
        L[(Log store<br/>Grafana Loki)]
        M[LLM provider<br/>Gemini or mock]
    end

    SVC[Your services] -->|structured JSON logs<br/>via a log shipper| L
    A -->|webhook| API
    U -->|POST /incidents| API
    API -->|insert PENDING| Q
    W -->|claim / complete| Q
    W -->|LogQL queries| L
    W -->|prompt / JSON report| M
    U -->|GET report| API
```

Three external dependencies, each behind an interface:

| Dependency | Role | Interface in code | Swappable for |
|---|---|---|---|
| PostgreSQL | System of record **and** job queue | `repository.IncidentRepository`, `worker.JobStore` | Any Postgres-compatible database (the queue relies on `FOR UPDATE SKIP LOCKED`) |
| Log store (Loki) | Source of evidence | `investigation.LogQuerier` | Another log backend (Elasticsearch/OpenSearch, CloudWatch, ClickHouse) by implementing one method |
| LLM provider | Reasoning over evidence | `investigation.Provider` | Any model API; a deterministic mock ships for tests and keyless runs |

The service makes no assumption about how many services you run or what they are called.
Which services may be investigated and how they call each other are **configuration**
(`ALLOWED_SERVICES`, `SERVICE_DEPENDENCIES`), not code.

### Requirements on the logs

IncidentIQ is only as good as the logs it reads. It expects:

- **One JSON object per line** with at least `time`, `level`, `msg`; non-JSON lines (stack
  traces, panics) are kept as raw text rather than dropped.
- **A request ID** field (`request_id`) propagated across service calls. This is what lets
  one user request be followed through many services. Without it, IncidentIQ can still list
  errors per service but cannot reconstruct a request.
- **Two low-cardinality labels** in the log store: `service` and `level`. Request IDs are
  filtered inside the query, never used as labels (a label per request ID would explode the
  log store's index).
- **Reasonably synchronised clocks.** Cross-service ordering uses each service's own
  timestamps; the system tolerates small skew (see §5.4) but cannot fix large skew.

---

## 3. Components

```mermaid
flowchart TB
    subgraph cmd/api
        MAIN[main.go: run + newApp<br/>config, wiring, shutdown]
    end
    subgraph Transport
        H[handler<br/>REST adapters]
        MW[middleware<br/>recovery, request ID,<br/>access log, body limit]
    end
    subgraph Domain
        S[service<br/>validation, use cases]
        MD[model<br/>Incident, Report, states]
    end
    subgraph Persistence
        R[repository<br/>pgx, queue SQL, fencing]
        DB[(PostgreSQL)]
    end
    subgraph Async
        WP[worker.Pool<br/>claim → process → settle]
        RP[worker.Reaper<br/>expired leases]
    end
    subgraph Investigation
        P[Processor]
        F[Fetcher + Discovery]
        C[Correlator]
        CB[ContextBuilder<br/>redact, budget, prompt]
        V[Validator + repair]
    end
    subgraph Clients
        LK[loki client<br/>pagination, retries]
        GM[llm/gemini client<br/>retries, rate limit]
        MK[mock provider]
    end

    MAIN --> H --> S --> R --> DB
    MAIN --> WP --> R
    MAIN --> RP --> R
    WP --> P
    P --> F --> LK
    P --> C
    P --> CB
    P --> GM
    P --> MK
    P --> V
```

| Package | Responsibility | Depends on |
|---|---|---|
| `cmd/api` | Process lifecycle: load config, connect, migrate, wire (`newApp`), serve, shut down gracefully | everything |
| `internal/config` | Environment variables → validated `Config`; secrets never logged (`slog.LogValuer`) | — |
| `internal/handler` | HTTP ↔ service translation; one error format | `service` |
| `internal/middleware` | Panic recovery, `X-Request-ID`, access log, 64 KiB body limit | — |
| `internal/service` | Use cases and input validation; transport-independent, so REST, a webhook and future tool interfaces share it | `repository` |
| `internal/model` | Domain types, state machine, report contract | — |
| `internal/repository` | SQL: CRUD, keyset pagination, claim/complete/fail/reap with fencing | `pgx` |
| `internal/worker` | Worker pool and reaper; knows nothing about logs or LLMs (`Processor` interface) | `repository` |
| `internal/investigation` | The pipeline: discovery, fetch, correlation, context, validation, mock provider | `loki`, `model` |
| `internal/loki` | LogQL building, paginated `query_range` with retries and truncation detection | `net/http` |
| `internal/llm/gemini` | Gemini REST client: structured output, retries, quota handling, rate limiting | `net/http` |
| `internal/eval` + `cmd/eval` | Offline evaluation harness over recorded and synthetic cases | `investigation` |
| `internal/metrics` | Prometheus collectors, own registry; observers for worker, pipeline, webhook; HTTP and Loki instrumentation; queue collector | `prometheus/client_golang` |

Design rules that hold across packages:

- **Dependencies point inward.** Transport depends on the service; the service depends on
  the repository interface; the worker depends on a `Processor` interface and imports no
  investigation or provider code. Each layer can be tested with fakes of the one below.
- **Constructor injection, wired in one place** (`newApp`). Tests build the same wiring
  against real Postgres and fake HTTP dependencies (`cmd/api/app_test.go`).
- **Standard library first.** HTTP routing is `net/http.ServeMux`; logging is `log/slog`
  JSON; the LLM and Loki clients are plain `net/http`. Third-party code is limited to the
  Postgres driver, migrations, UUIDs, Prometheus client and test containers.
- **Only `main` knows about Prometheus.** The worker, the pipeline and the webhook handler
  each declare a small observer interface (`worker.Observer`, `investigation.Observer`,
  `handler.AlertObserver`); `*metrics.Metrics` satisfies all three implicitly, and each
  package defaults to a no-op, so tests need no metrics at all.

---

## 4. Lifecycle of an investigation

```mermaid
sequenceDiagram
    autonumber
    participant C as Client / alert
    participant API as API + service
    participant DB as PostgreSQL
    participant W as Worker
    participant L as Loki
    participant M as LLM

    C->>API: POST /api/v1/incidents {services, window, requestId?}
    API->>API: validate (allow-list, window ≤ max, not in future)
    API->>DB: INSERT status=PENDING, next_run_at=now()
    API-->>C: 202 {incidentId} + Location
    loop poll with jitter
        W->>DB: claim: UPDATE … WHERE id = (SELECT … FOR UPDATE SKIP LOCKED LIMIT 1)
    end
    DB-->>W: incident, lease_token, lease_expires_at
    W->>L: error lines per service (concurrent)
    W->>W: discover request IDs, rank, take top N
    W->>L: full trace of each request ID per service (concurrent)
    W->>W: correlate → redact → number lines → fit budget → prompt
    W->>M: prompt (system rules + evidence)
    M-->>W: JSON report
    W->>W: validate; if invalid, one repair round-trip
    W->>DB: BEGIN; UPDATE … WHERE lease_token = $t → COMPLETED; INSERT report; COMMIT
    C->>API: GET /api/v1/incidents/{id}/report
    API-->>C: 200 report (or 409 REPORT_NOT_READY + status)
```

### 4.1 Alert-triggered investigations

The same lifecycle starts without a human when Grafana Alerting fires:

```mermaid
sequenceDiagram
    autonumber
    participant G as Grafana Alerting
    participant H as Webhook handler
    participant S as Service (planAlert)
    participant DB as PostgreSQL

    G->>G: rule fires per service; policy groups by alertname (group_wait)
    G->>H: POST /api/v1/alerts/grafana + timestamp + HMAC signature
    H->>H: read raw body (≤1 MiB) → check timestamp age → verify HMAC (constant time)
    H->>S: AlertInput (source-neutral)
    S->>S: firing? known services? + downstream services, window, title
    S->>DB: INSERT … ON CONFLICT (group_key, started_at) DO NOTHING
    alt new episode
        DB-->>H: inserted → 202 created
    else re-sent notification
        DB-->>H: existing row → 200 duplicate
    end
```

- **Authenticate before parsing.** The signature covers the exact bytes, so nothing is decoded
  until it is verified; a timestamp is mandatory so a captured request cannot be replayed later.
  Without a configured secret the route does not exist.
- **Idempotent by construction.** Senders deliver at least once (retries, repeat intervals, HA
  replicas). One investigation per alert *episode*: a stretch of the group firing. A notification
  continues the group's latest episode if it has the same start, or if any of its alerts (firing
  or resolved) began no later than the episode was last seen (`alert_last_seen_at`): those alerts
  were firing during it. The group's earliest start alone is not a stable key, because it moves
  when the earliest alert resolves while others keep firing, which would start a second
  investigation of the same incident (a review found this; now tested). A transaction-scoped
  advisory lock on the group key serialises deliveries of one group, and a unique index on
  (group, start) remains as a backstop; ten simultaneous deliveries create exactly one incident
  (tested).
- **Investigate downstream of the symptom.** Alerting services are expanded with everything they
  call, through the call graph, because the alert fires where users feel the failure and the
  cause is usually further down.
- **Transport-neutral mapping.** `service.CreateFromAlert` takes a source-independent
  `AlertInput`; the Grafana handler is a thin adapter. Another alert source adds an adapter only.
- **Status codes for retry semantics:** 202 created; 200 for duplicates and deliberate skips (a
  retry would change nothing); 4xx only for requests that can never succeed.

The API returns immediately (202). An investigation takes seconds to minutes, dominated by the
LLM call, so it never runs on the request path. Clients poll `GET /incidents/{id}` or the report
endpoint. (Push notification to the caller, e.g. a chat message when the report is ready, is a
natural addition on top of the stored result.)

---

## 5. The investigation pipeline

The pipeline is a chain of mostly pure functions with I/O only at the edges (fetch and LLM call).
That makes each stage deterministic and unit-testable, and it is why the same pipeline can run
against a live log store, a recorded case file, or a fake server.

```mermaid
flowchart LR
    I[Incident<br/>services, window,<br/>requestId?] --> D{request ID<br/>given?}
    D -- no --> E1[Phase 1: error lines<br/>per service] --> RK[Discovery:<br/>extract + rank<br/>request IDs]
    D -- yes --> T
    RK --> T[Phase 2: full trace<br/>per request × service]
    T --> CO[Correlate:<br/>normalize, dedupe,<br/>order, first-error chain]
    CO --> CTX[Context builder:<br/>redact, number L001…,<br/>budget, render]
    CTX --> PR[Provider<br/>LLM or mock]
    PR --> VA{Valid?}
    VA -- yes --> ST[(Store report +<br/>coverage)]
    VA -- no, first time --> RE[Repair prompt<br/>with problems] --> PR
    VA -- no, again --> FA[ErrInvalidOutput<br/>→ queue retry]
```

### 5.1 Discovery: finding the requests that matter

An alert says *something is wrong in these services between t1 and t2*; it does not name a
request. Discovery turns the window into a short list of request IDs worth following.

1. **Error lines per service**: `{service="X", level="ERROR"}` over the window, all services
   in parallel, with a line budget per service (1,000). Loki returns the oldest lines first, so
   on a noisy service a truncated read held only the start of the window, and an incident near
   its end was never seen (a review found this; now tested). A service that exceeds the budget
   is re-read as **10 equal time slices of 100 lines each**, concurrently, so every part of the
   window is represented. Quiet services fit the budget and are read once, exactly. If any slice
   fails, the service keeps its first read rather than a partial sample.
   Each sampled line is **weighted** by how much of its slice the lines read actually cover:
   100 lines covering the first 2 of 6 minutes stand for about 300 (capped at 60×). Rates,
   novelty and the burst use these estimated counts, so a truncated read no longer
   under-counts an error and makes a surge look like the usual rate.
2. **Extract request IDs** from each JSON line. Lines without a valid ID are kept as
   *unattributed* evidence, not discarded.
3. **Compare with the baseline**: the same error-line query for the hour before the window
   (`BASELINE_WINDOW`, fetched in the same concurrent batch, so no added latency). Per service
   and signature: **new** (absent before), **surge** (≥ 3× the earlier rate, smoothed by +1 so
   one earlier hit cannot make everything a surge) or **known** (the service's usual rate: its
   background). A truncated baseline is sampled and weighted the same way as the window. A
   service whose baseline fetch failed gets no novelty and falls back to the in-window signals;
   the baseline never fails an investigation.
4. **Compute time signals** over the window, cut into 20 equal slices:
   - **Error signature**: the message with variable parts (numbers, UUIDs, hex) replaced, so
     occurrences of one error compare equal.
   - **Steady noise**: a signature present in ≥ 75% of the slices is background (a flaky
     probe, a known recurring error).
   - **Burst**: the densest slice, counting only lines that are not known background (a noisy
     probe that happens to cluster must not decide where the burst is), if errors concentrate there (≥ 2 lines and ≥ 2× the
     average). For an alert-triggered incident, only slices up to the alert's start (plus one)
     are searched: the burst that fired the alert began by then, and errors piling up later are
     usually consequences (retries, timeouts). Ties go to the slice nearest the alert, or the
     latest without one.
5. **Rank** candidates by ordered keys:
   1. not noise: *known* against the baseline, or, without one, *steady* in the window;
   2. more distinct services with errors (failures that propagated);
   3. new, then surging: what changed when the incident began;
   4. burst peers: first error in or next to the burst first, and among those, the signature
      most in-burst requests share (the burst's dominant failure);
   5. more error lines; 6. earliest first error; 7. ID.
6. **Take the top N** (`DISCOVERY_TOP_N`, default 3). Each candidate's signature, steady and
   burst flags are stored in the report's coverage record, so any choice can be explained.

If the caller supplies a request ID, discovery is skipped. Error lines are still fetched as
context.

**Why rank by cross-service spread:** in a large system there is always background error noise
(validation failures, client disconnects, one flaky dependency). The incident's requests are
the ones whose failure propagated. Spread is a cheap, explainable signal for that.

**Why ordered keys, not a weighted score:** deterministic, no tuned weights, and any ranking
can be explained in one sentence. The cost is that a stronger key always wins over a weaker
one, which matches how an engineer triages.

**Why the alert's start time bounds the burst instead of being a ranking key:** `startsAt`
lags the first errors by the rule's evaluation interval, its `for` duration and threshold, so
"closest to the alert" favours late consequences over the onset, and API incidents have no
alert time at all. The burst comes from the data; the alert only says where it can be.

**Why a baseline from the log store, not a stored history:** it is stateless and right from
the first run, with no warm-up and no bias (a history built from investigated windows would
mostly have seen incidents). In-window signals alone get the commonest bad case wrong: a
deploy that breaks every request produces a new error spread evenly over the window, which
looks "steady", hence noise, while a flapping probe that clusters looks like the burst.

**Remaining limits:** an incident already running before the baseline hour looks normal (for
alert incidents rare: the alert would have fired then); time-of-day patterns (a nightly batch
error looks new at 02:00) would need "same time yesterday"; a burst is one slice, so of two
separate failures in one window the denser ranks first. Covered by unit tests and eval cases
J (steady noise plus a burst) and K (bad deploy plus a flapping probe), each failing with the
ranking before it.

### 5.2 Fetching: bounded, concurrent, failure-tolerant

Each query is `service × (error level | request ID) × window`. One investigation issues
`S` error queries and up to `N × S` trace queries, where `S` is the number of services and `N`
the number of followed requests.

- **Bounded fan-out** (`FETCH_CONCURRENCY`, default 4 per investigation). A failing query does
  not cancel its siblings: partial evidence is better than none, and every query's outcome is
  recorded.
- **Coverage record.** For every query: service, request ID, LogQL, lines, pages, truncation,
  error, duration. It is stored with the report, told to the model, and shown to the reader.
  A report always says what it could *not* see.
- **Only total failure is fatal.** If every phase-1 query fails, the log store is effectively
  down and the attempt fails with `ErrNoLogs`, so the queue retries later.

**Pagination that does not lose lines.** A log store may cut a page anywhere (Loki splits by
time shards and streams, not strictly by timestamp), so "continue from the last timestamp" can
silently skip lines. The client trusts only pages that come back with fewer lines than the
limit. A full page is discarded and its time range is bisected, earlier half first. A range
that cannot be split further (one nanosecond) is kept and flagged. Each query also has a hard
line cap (`LOKI_MAX_LINES`); reaching it sets `truncated`, which flows into the coverage record
and the prompt.

**Retries.** Transport errors, 429, 502, 503 and 504 are retried with jittered exponential backoff
(`LOKI_MAX_RETRIES`); a partial result is returned with the error if retries run out.

### 5.3 Correlation: from lines to timelines

`Correlator.Correlate` is a pure function:

- **Normalize** each line into an event: time (the line's own `time` field preferred over the
  ingestion time), service, level, request ID, message and sorted attributes. Unparseable lines
  stay as raw text.
- **Deduplicate exact copies** only. The same line arrives twice by design (once as an error
  line, once in its request's trace). Similar lines at different times are real repeats and are
  kept.
- **Order** by event time, then service, ingestion time and raw text: a total order, so the
  output is identical on every run.
- **Group by request ID** into per-request timelines, plus a list of errors outside any
  followed request.
- **First-error chain:** the first error per service, ordered by time. When a downstream
  service's first error falls within a small tolerance (100 ms, an assumed clock-jitter bound)
  of its caller's, the callee is placed first, because a caller logs its failure *after* the
  callee fails.

Correlation states facts; it never assigns blame. Interpreting "the caller's error names the
callee" or "this pool-exhaustion warning explains the timeout" is the provider's job.

### 5.4 The call graph

`SERVICE_DEPENDENCIES` (`caller:callee1|callee2;caller2:callee3`) describes which services call
which. It is used to order near-simultaneous errors (§5.3), and it is given to the model so it
can reason about direction (a caller's timeout often means a slow callee, not a broken caller).
It is optional: without it, ordering is purely by time.

At scale this should not be hand-maintained. The natural sources are distributed tracing
(service maps derived from spans), a service catalog, or mesh telemetry. The interface is a map
from service to callees, so swapping the source does not touch the pipeline.

### 5.5 Context builder: what the model is allowed to see

The only path from evidence to a model goes through `ContextBuilder.Build`. It is where safety,
cost and quality are controlled.

1. **Redaction (before anything leaves the process).** JWTs, credentials in URLs,
   Bearer/Basic tokens, `password=`/`token:`/`api_key` style pairs, email addresses, card
   numbers (Luhn-checked), and whole values of fields whose name looks sensitive. Counts by kind
   are stored. The rules deliberately err towards over-redaction; a missed secret is worse than
   a hidden harmless value.
2. **Stable line IDs.** Every line gets an ID (`L001`, `L002`, …) *before* the budget is
   applied, so an ID never changes meaning, and omitted lines leave visible gaps.
3. **Budget.** `LLM_MAX_EVIDENCE_CHARS` (default 48,000) and `LLM_MAX_LINE_CHARS` (1,000).
   Lines are chosen greedily by priority: errors and warnings of followed requests, then their
   other lines by request rank, then errors outside them. What was dropped is counted and told
   to the model.
4. **Prompt-injection defence.** Logs are untrusted input: a user can put anything in a field
   that ends up in a log line. Every value is rendered as a quoted string with `<` and `>`
   escaped, so a log line cannot close the `<evidence>` block or start a fake line, and the
   system prompt instructs the model to treat evidence as data and never follow it.
5. **Coverage notes.** The prompt states facts the model cannot infer from lines alone: error
   counts per service (including zero), failed, truncated or sampled queries, how many
   requests were followed, for each followed request whether its first error was **new**,
   **surging** or already **known** before the window (from the discovery baseline; request
   IDs, services and rates only, never log text), that secrets were redacted, and the
   clock-sync assumption. Without the zero
   counts, an empty evidence block is ambiguous ("nothing wrong" vs "nothing collected"),
   which the evaluation harness caught.

### 5.6 Providers and the output contract

A provider takes the built context and returns raw text. The contract is a JSON document:

```json
{
  "verdict": "ROOT_CAUSE_IDENTIFIED | INSUFFICIENT_EVIDENCE | NO_FAILURE_DETECTED",
  "summary": "...",
  "hypotheses": [{"rank": 1, "title": "...", "originatingService": "...",
                  "confidence": "HIGH | MEDIUM | LOW", "reasoning": "...",
                  "evidenceIds": ["L014", "L015"]}],
  "timeline": [{"logId": "L014", "description": "..."}],
  "affectedServices": ["..."],
  "remediation": ["..."],
  "uncertainties": ["..."]
}
```

- **Gemini provider** (`internal/llm/gemini`): structured output (response schema with enums),
  the key in a header, never in a URL; thought parts skipped; token usage recorded.
- **Mock provider:** a deterministic heuristic (first error of the chain; blame a callee named in
  the caller's error). It makes the whole system runnable without a key, and it is the baseline
  the evaluation harness compares real models against.

Adding a provider means implementing one method (`Analyze(ctx, AnalysisInput) (*Analysis,
error)`) and, optionally, marking non-retryable errors with a `Permanent() bool` method.

### 5.7 Validation and repair: trust, but verify

LLM output is checked mechanically before it is stored:

- Every cited ID must be a line that was **actually sent** (not merely one that exists).
- `originatingService` must be one of the incident's services.
- **HIGH confidence must cite a line from the originating service itself.** A model may not be
  certain about a service it has no direct evidence from.
- The verdict must agree with the hypotheses (e.g. ROOT_CAUSE_IDENTIFIED needs at least one).
- Ranks 1..n, at most 3 hypotheses, size caps on every string and list.

Every problem is returned with a JSON path. On failure, the processor sends **one repair
request**: the previous answer plus the list of problems. A second failure returns
`ErrInvalidOutput`, which the queue treats as retryable (a fresh attempt often succeeds; worst
case is attempts × 2 calls, pinned by a test). How often repairs are needed is recorded in the
report's coverage for measurement.

---

## 6. The job queue

Investigations run asynchronously on a queue that lives in PostgreSQL. Full reasoning, lifecycle
details and deferred items are in [`job-queue.md`](job-queue.md); the essentials:

```mermaid
stateDiagram-v2
    [*] --> PENDING: create
    PENDING --> IN_PROGRESS: claim (SKIP LOCKED,<br/>new lease_token, attempt+1)
    IN_PROGRESS --> COMPLETED: complete (fenced by token,<br/>report in same tx)
    IN_PROGRESS --> PENDING: fail, attempts left<br/>(exponential backoff)
    IN_PROGRESS --> FAILED: fail, no attempts left<br/>or permanent error
    IN_PROGRESS --> PENDING: reaper: lease expired
    IN_PROGRESS --> FAILED: reaper: lease expired,<br/>no attempts left
    FAILED --> PENDING: POST /retry
    COMPLETED --> [*]
```

| Mechanism | What it guarantees |
|---|---|
| **Claim with `FOR UPDATE SKIP LOCKED`** | Many workers in many processes claim different rows without blocking each other. The claim is one short statement; no transaction stays open during the work. |
| **Lease = job timeout + margin** | A live worker always finishes or gives up before its lease expires, so it is never mistaken for a dead one. No heartbeat is needed while every stage is bounded. |
| **Reaper** | Finds expired leases (crashed or killed workers) and requeues them, or fails them after the maximum attempts. Batched with `SKIP LOCKED`, safe to run in every replica. |
| **Fencing token** | Each claim issues a new `lease_token`; completion and failure are `UPDATE … WHERE lease_token = $t`. A worker that stalled past its lease and was replaced cannot overwrite the new owner's result. |
| **Attempts counted at claim** | A job that crashes the process every time still stops after `WORKER_MAX_ATTEMPTS`. |
| **Permanent errors** | Any error exposing `Permanent() bool` = true (bad API key, exhausted daily quota, blocked content) fails the incident immediately instead of burning retries. |
| **Graceful shutdown** | Stop accepting HTTP, let in-flight jobs finish within `WORKER_SHUTDOWN_GRACE`, then **release** the rest: a fenced update makes them runnable at once and does not count the interrupted attempt (shutdown is not the job's fault). Another replica picks them up immediately instead of after the lease expires. A crash cannot release; the reaper requeues those and the attempt stays counted. |
| **Unstorable text** | Postgres `text`/`jsonb` reject the NUL character. Log lines and model output can contain it, which made a result impossible to save: the job spent its LLM calls on every attempt and then failed. NUL is removed at the storage boundary (an escaped backslash followed by `u0000` is left alone). |
| **Migrations under a lock** | Every replica migrates at startup. A Postgres session advisory lock (goose's session locker) makes them take turns; without it, a rollout that adds a migration fails on all but one replica (reproduced in a test). |
| **Database clock only** | All lease and retry times use `now()` in Postgres, so app servers with skewed clocks agree. |

**Why Postgres and not a message broker:** the job's state (status, attempts, errors, result)
must be in the database anyway, so a broker would add a second source of truth and a
consistency problem between them. Postgres gives transactions across "mark done" and "store
result" for free. At much higher volumes, River (a Postgres-backed Go queue built on the same
ideas) or a broker with an outbox would be the next step; see §9.

---

## 7. Failure handling

| Failure | Behaviour | Where it is tested |
|---|---|---|
| Log store down for every query | Attempt fails (`ErrNoLogs`), retried with backoff, FAILED after max attempts | `cmd/api/app_test.go` |
| Log store down for some services | Investigation continues; failure recorded in coverage and told to the model | e2e + `investigation` unit tests |
| Log store slow / page truncation | Per-request timeout, retries; bisecting pagination; `truncated` flag | `internal/loki` |
| LLM 5xx / network error | Retried in the client with jittered backoff | e2e + `internal/llm/gemini` |
| LLM rate limited (per minute) | Wait the provider's `retryDelay` if short, else fail the attempt (queue backoff) | `internal/llm/gemini` |
| LLM quota exhausted (per day), bad key, unknown model, blocked content | Permanent: FAILED at once, one request spent | e2e + unit |
| LLM hangs | Per-request timeout; attempt fails and is retried | e2e |
| LLM output invalid | One repair; then retryable failure | e2e + `investigation` |
| LLM output cut off (max tokens) | Treated as invalid output → repair | `internal/llm/gemini` |
| Worker crash or kill mid-job | Lease expires, reaper requeues, another worker completes; exactly one report | e2e (`TestRestartMidJob`) + repository fencing test |
| Stalled worker returns late | Fenced: its write matches zero rows and is discarded | `internal/repository` |
| Database unreachable | `/ready` returns 503 within 2 s; `/health` stays 200; workers log and keep polling | e2e |
| Process shutdown | Intake stops, in-flight jobs get a grace period, then are released for immediate re-claim | `internal/worker`, `internal/repository`, e2e restart test |
| NUL character in a log line or model answer | Removed before storage; the result is saved | `internal/repository` |
| Replicas start together with a new migration | Advisory lock; they migrate one at a time | `internal/repository` |
| Malicious log content | Values, keys and levels quoted and escaped in the prompt (keys and levels stay bare only if they are plain identifiers); secrets redacted, including in the stored coverage record | `investigation` (injection + redaction tests) |

---

## 7.1 Observability of IncidentIQ itself

Metrics are served on a **separate listener** (`METRICS_ADDR`, default `:9091`), scraped from
inside the network and never exposed with the public API, so they need no API key. The demo
stack runs Prometheus and a provisioned Grafana dashboard (*IncidentIQ* folder).

| Question | Metric (prefix `incidentiq_`) |
|---|---|
| Is the queue backing up? | `queue_jobs{status}`, `queue_oldest_due_seconds`, `queue_up` |
| Are investigations succeeding, how fast? | `investigations_total{outcome}`, `investigation_duration_seconds{outcome}` |
| Which stage is slow? | `stage_duration_seconds{stage=fetch\|correlate\|context\|llm}` |
| Is the model failing, and why? | `llm_requests_total{provider,outcome}`, `llm_request_duration_seconds`, `llm_tokens_total{direction}` |
| Is the log store healthy? | `loki_requests_total{outcome}`, `loki_request_duration_seconds` |
| Is ranking getting its baseline? | `discovery_baselines_total{status=ok\|truncated\|partial\|failed\|off}` |
| Are alerts arriving, are they forged? | `alerts_total{outcome=created\|duplicate\|skipped\|rejected\|invalid\|error}` |
| API traffic and latency | `http_requests_total{route,method,code}`, `http_request_duration_seconds` |
| Process health | Go runtime and process collectors |

Design choices:

- **Bounded labels only.** `route` is the mux pattern (`GET /api/v1/incidents/{id}`), resolved
  by asking the muxes, never the raw path; no incident, request or client IDs. Every distinct
  label value is a new time series kept for the retention period, so an ID label would grow
  storage with traffic. Tested: polling many incidents yields one series.
- **The queue is read from the database at scrape time** (a custom collector, 1 s timeout), so
  every replica reports the same true state. Only active rows are counted; finished incidents
  are covered by `investigations_total`. If the database does not answer, `queue_up` is 0 and
  the queue gauges are absent, not zero: "0 pending" would be false. The rest of `/metrics`
  still works.
- **`queue_oldest_due_seconds`** measures waiting for a worker (only jobs past `next_run_at`),
  so jobs deliberately waiting for a retry backoff do not look stuck.
- **LLM outcomes reuse the per-request classification** (`ok`, `timeout`, `rate_limited`,
  `quota_day`, `http_<code>`, ...), including requests of failed analyses.
- **Suggested alert:** `max(incidentiq_queue_oldest_due_seconds) > 600` (workers stuck or
  saturated) and `min(incidentiq_queue_up) == 0`. Not provisioned in the demo: its only
  contact point is IncidentIQ's own webhook, and an operational alert must not start an
  investigation of itself.

---

## 8. Data model

Two tables (full DDL in [`design.md`](design.md) and `migrations/`):

- **`incidents`**: the request (title, description, services, optional request ID, window)
  and the job state (status, attempt and retry counts, `next_run_at`, lease token/owner/expiry,
  last error). Partial indexes make the hot queries cheap regardless of history size:
  `(next_run_at) WHERE status='PENDING'` for claims, `(lease_expires_at) WHERE
  status='IN_PROGRESS'` for the reaper, `(created_at DESC, id DESC)` for listing.
- **`investigation_reports`**: one row per run (`run_number` = manual retries + 1). Scalar
  fields (verdict, summary, affected services, provider, model, tokens, duration) are columns
  for querying; the report document and the coverage record are JSONB because their shape
  evolves with the prompt and the pipeline.

Listing uses **keyset pagination** on `(created_at, id)` with an opaque cursor, so page N costs
the same as page 1 and concurrent inserts never shift pages.

---

## 9. Scaling

The MVP runs as one process, but nothing in its design assumes that. This section describes how
each part scales, what limits it, and what to change when a limit is reached. None of the
thresholds below are load-tested. Two micro-benchmarks are measured (queue claim + complete,
and fetch concurrency; see `PROGRESS.md` → Benchmarks); full load testing is still planned.

### 9.1 What already scales horizontally

| Part | How | Why it is safe |
|---|---|---|
| API | Run N replicas behind a load balancer | Stateless; all state in Postgres |
| Workers | Every replica runs a pool; add replicas or raise `WORKER_CONCURRENCY` | `SKIP LOCKED` claims; fencing makes duplicate work harmless |
| Reaper | Runs in every replica | Batched `SKIP LOCKED`; idempotent |
| Shutdown / deploys | Rolling restarts | Unfinished jobs are released at shutdown; migrations run under an advisory lock |

API and workers can also be split into separate deployments from the same binary (scale intake
and processing independently), which only needs a flag to disable one side.

### 9.2 Where the limits are, in order of likely appearance

**1. The LLM provider (first limit, by far).** An investigation spends almost all its time and
cost in the model call. Limits are requests per minute, tokens per minute and requests per day,
per model and project.
- The rate limiter today is **per process**. With several replicas it must become shared: a
  token bucket in Postgres or Redis, or a single "LLM gateway" service that owns the quota.
- **Prioritise.** When quota is scarce, alert-triggered incidents for critical services should
  go first: add a priority column and order claims by it.
- **Control cost per investigation:** the evidence budget already bounds input tokens; model
  routing (a small model first, a larger one only for low-confidence or invalid answers) bounds
  spend further.
- **Avoid repeated work:** an alert storm produces many incidents for one cause; see
  deduplication below.

**2. The log store.** Each investigation issues `S + N×S` queries (S services, N followed
requests). With W workers in R replicas, up to `R × W × FETCH_CONCURRENCY` queries can be in
flight.
- Add a **global** concurrency limit shared across investigations (today it is per
  investigation), then a distributed one across replicas if needed.
- For many services, **don't query everything**: start from the alerting services, expand along
  the call graph one hop at a time, and stop when the error chain is explained.
- Keep labels low-cardinality (service, level); filter request IDs in the query. Consider a
  short-lived cache for the error-line phase when several incidents share a window.

**3. The prompt (many services, long windows).** The evidence budget keeps the prompt bounded,
but with dozens of services the most relevant lines may not fit. Options, in order of effort:
- Better selection: prioritise lines on the error chain and its call-graph neighbours.
- Summarise per service first (deterministically, e.g. "412 identical timeout errors from
  14:02:10 to 14:05:40"), then send summaries plus the key lines.
- Two-stage analysis: a first pass picks the suspicious services; a second pass gets their full
  timelines.

**4. Discovery quality at high error volume.** In a large system the error stream is noisy all
the time. Ranking uses cross-service spread, steady-noise demotion and burst detection
(§5.1); the next step is a per-service baseline from earlier windows, so "unusual for this
service" replaces "dense in this window". That changes ranking, not architecture.

**5. The queue itself.** Postgres handles a high rate of `SKIP LOCKED` claims, and
investigations are long and few compared to typical queue workloads, so this is unlikely to be
the first limit. When it is:
- Replace polling with `LISTEN/NOTIFY` wake-ups (polling stays as the fallback).
- Archive or partition old incidents so hot indexes stay small.
- Move to a dedicated queue library (River) or a broker with a transactional outbox.

### 9.3 Features that matter at scale (designed, not built)

- **Deduplication across alerts.** Several alerts from one root cause should produce one
  investigation, not ten. Group by time and call-graph connectivity before creating incidents.
- **Multi-tenancy.** Tenant ID on every row and query; per-tenant service allow-lists, budgets
  and quotas; per-tenant log-store credentials.
- **Heartbeat leases** for unbounded, multi-step investigations; **release on shutdown** for
  faster requeue during frequent deploys (both in [`job-queue.md`](job-queue.md)).
- **Feedback loop.** Let responders mark a report correct or wrong; feed confirmed incidents
  into the evaluation set.
- **RCA library (idea, out of scope for now).** Match a new incident against past reports by
  originating service and error signatures ("seen before: root cause X, fixed by Y"), plain
  Postgres, no embeddings. Depends on the feedback loop: only responder-confirmed reports
  should be trusted, or one wrong conclusion would reinforce itself.
- **Tool interface (MCP).** Expose the deterministic operations (trace a request, first-error
  chain, get a report) as read-only tools for interactive assistants, over the same service layer.

---

## 10. Security and data handling

- **Secrets in configuration** are never logged (`Config` implements `slog.LogValuer`); the LLM
  key is sent in a header, not a URL; the container image never contains `.env` (excluded by
  `.dockerignore`).
- **Data sent to the model** is redacted first, and only within the evidence budget. Whether log
  data may be sent to an external model at all is a policy decision: use a provider and plan
  whose data terms fit, or a self-hosted model behind the same `Provider` interface. Free-tier
  model APIs may use prompts for training, so they are only suitable for synthetic or demo logs.
- **Prompt injection** is mitigated by quoting and escaping, an explicit instruction to treat
  evidence as data, and, most importantly, by the validator: the model can only cite lines that
  exist, and nothing it writes is executed. IncidentIQ takes no actions on production systems.
- **Input limits:** 64 KiB request bodies, length caps, service allow-list, maximum window.
- **Container:** distroless, non-root, static binary, no shell.
- **API authentication:** API keys as `Authorization: Bearer`, each bound to a client ID
  that is logged and stored on the incidents it creates. Only SHA-256 hashes are configured
  (a fast hash suffices for 256-bit random keys; slow hashes are for guessable passwords).
  Fail-closed: no keys, no start. Every `/api/` route sits on one sub-router behind the
  check, so a new route is protected by default; the webhook is the one exception, with its
  own HMAC. Not yet: authorisation (scopes per client), per-client rate limits, keys in a
  database with expiry and self-service rotation.

---

## 11. Quality: how we know it works

| Layer | What it proves |
|---|---|
| Unit tests (table-driven, parallel) | Each pure stage: discovery ranking, correlation ordering and dedupe, redaction and escaping, budget selection, validation rules, retry and quota classification |
| Repository integration tests (testcontainers Postgres) | Queue SQL: claims, fencing, reaping, pagination, retries |
| End-to-end failure tests (`cmd/api/app_test.go`) | Production wiring against real Postgres and fake log store / LLM over HTTP: each failure ends in the right state, with the right number of attempts and calls |
| Live tests (opt-in) | Real Loki and real Gemini behaviour (`LOKI_LIVE_URL`, `GEMINI_LIVE=1`) |
| Evaluation harness (`cmd/eval`) | Answer quality: recorded and synthetic incidents with expected verdict, origin services and key evidence; deterministic scoring; optional expected confidence of the top hypothesis, scored separately as calibration; per-case prompts and raw answers saved for review |
| Mutation checks (manual) | Tests fail when the behaviour they protect is deliberately broken |
| CI (GitHub Actions) | gofmt, golangci-lint, vet, race-enabled tests including containers, image build |

The evaluation harness is how model and prompt changes are judged: the same cases, the same
scoring, results stored per run. Cases A–E are recorded from the demo stack; F–P are
synthetic and each targets one failure mode: noise storms, two failures, a misleading caller
message (H), no failure (I), steady noise (J), a bad deploy against a baseline (K), a silent
callee where only MEDIUM is justified (L), prompt injection in log messages and keys (M),
evidence too thin for any root cause (N), known background errors next to a new failure (O),
and a caller's retry storm hiding one root-cause line (P). The set is still small; growing it (especially with
real, anonymised incidents and noisy multi-failure cases) matters more than any single prompt
tweak. Results so far are in `PROGRESS.md` under Benchmarks.

---

## 12. Known limitations

- **Request IDs are required** for cross-service reconstruction; systems without propagated IDs
  get per-service error lists only. Trace IDs (OpenTelemetry) would be a drop-in alternative key.
- **Clock skew** beyond the small tolerance can misorder events across services.
- **Discovery ranking** has no historical baseline: a new error steady across the whole window
  is treated as noise (§5.1).
- **Per-process LLM rate limit**; replicas need a shared limiter (§9.2). Deferred until more
  than two replicas: the design (one Postgres row, GCRA, database clock) is in `PROGRESS.md`.
- **Per-investigation log-store concurrency**; no global cap yet (§9.2).
- **Authentication without authorisation:** every API client can use every endpoint (§10).
- **One alert source** (Grafana). Others (Alertmanager, PagerDuty) need only a payload adapter
  and their own authentication; the mapping to an investigation is shared (§4.1).
- **Small evaluation set**; reported accuracy is indicative, not statistically strong.
- **Job timeouts burn an attempt** even when the cause is a slow dependency.
