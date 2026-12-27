# IncidentIQ — Progress Tracker

Legend: `[ ]` not started · `[~]` in progress · `[x]` done

## Phase 0 — Environment setup
- [x] Go (latest stable) installed, `go version` works
- [x] IDE configured (Go extension / GoLand, gopls, format-on-save)
- [x] Tools installed: golangci-lint, goose, delve
- [x] Docker + Docker Compose working
- [x] GitHub repo created, `go mod init` done, folder skeleton committed

## Phase 1 — Go backend foundation
- [x] Config loading from env (fail fast on missing values)
- [x] Structured JSON logging with slog
- [x] Postgres via docker-compose (dev only)
- [x] Migrations (goose, embedded) — `incidents`, `investigation_reports`
- [x] pgxpool connection + `/ready` check
- [x] Domain model + state transition rules
- [x] Repository: create, get, list (keyset), retry (conditional update)
- [x] Service layer + validation
- [x] HTTP handlers on stdlib ServeMux + structured errors
- [x] Middleware: request ID, recovery, access log, body limit
- [x] Graceful shutdown
- [x] Unit tests: validation, state transitions
- [x] Integration tests: repository + Postgres (testcontainers-go); API-level tests still open
- [x] `go test ./...`, `go test -race ./...`, `go vet ./...` pass

## Phase 2 — Demo microservices and observability
- [x] order-service, payment-service, inventory-service
- [x] Request-ID propagation over HTTP
- [x] Structured JSON logs (labels: service, level only)
- [x] Loki + Grafana Alloy + Grafana in compose
- [x] Grafana datasource provisioned
- [x] Failure scenarios A–E triggerable via script

## Phase 3 — Asynchronous investigation engine
- [x] Worker pool with SKIP LOCKED claiming
- [x] Lease (job timeout + margin), reaper, fenced completion, retry with backoff — heartbeat deferred, see docs/job-queue.md
- [x] Loki client: query_range, pagination (bisection), timeouts, backoff — live-tested against Loki 3.0
- [x] Request-ID discovery when none supplied (ranking as a pure function; error-line fetch wired in the fan-out step)
- [x] Concurrent per-service fetch + partial failure handling (two phases: error lines, then request traces) — live-tested
- [x] Correlation: normalize, sort, dedupe, first-error chain (call-graph near-tie rule) — live-tested
- [x] Heuristic mock LLM provider, end-to-end pipeline working (GET report endpoint; scenarios A–E verified live)

## Phase 4 — AI integration
- [x] Provider interface finalized (raw JSON output + repair turn; parsing and validation shared by all providers)
- [x] Context builder with line IDs and size budget (priority-ordered, prompt rendering, injection-safe quoting)
- [x] Redaction (secrets, credentials, JWTs, emails, Luhn-checked card numbers, sensitive field names)
- [x] Real provider (Gemini or OpenAI) with structured output — Gemini via stdlib HTTP, responseSchema, retries, permanent errors, process-wide rate limit; live-tested on scenario B
- [x] Output validator + one repair attempt (all problems at once; attempts and first problems in log_coverage)
- [x] Reports persisted with token usage (prompt + completion incl. thinking, summed across a repair)
- [x] Scenario evaluation harness (A–E recorded + synthetic F–P; `go run ./cmd/eval`; results and prompt transcripts in eval/results/; confidence calibration scored separately since 2026-12-27)

## Phase 5 — Testing and deployment
- [x] Failure tests (timeouts, Loki down, rate limits, malformed output, restart): end-to-end in `cmd/api/app_test.go`; found and fixed /ready hanging on an unreachable DB
- [x] Benchmarks: queue claim + complete (real Postgres), sequential vs concurrent fetch (fake Loki, fixed latency): see Benchmarks below. Correlation CPU cost not yet measured
- [ ] Later, after functional sign-off: load-test the API and job queue (incident intake rate, claims/sec, Postgres contention, workers vs throughput); design drafted 2026-12-25 (controlled fake-Loki + live dev-stack fetch benchmarks; correlate/context CPU cost at 100–50k lines)
- [x] Dockerfile + full `docker compose up --build` (distroless nonroot, 23.8 MB; `make deps` for local dev)
- [x] GitHub Actions: build, test, race, vet, lint (first run green: lint, test incl. testcontainers, docker)
- [x] README, architecture.md, api.md (docs/ now tracked; generalised, scaling section; found and fixed invalid cursor → 500)

---

## Decisions log
| Date | Decision | Why | Alternatives considered |
|---|---|---|---|
| | stdlib net/http, no web framework | Go 1.22+ mux has methods + path params | gin, echo, chi |
| | Postgres SKIP LOCKED job queue with leases | Survives restarts, no extra infra | in-memory channel, SQS, Temporal |
| | goose for migrations | Embeddable SQL, simple | golang-migrate |
| | JSONB for report body | Read as whole document | normalized tables |
| 2026-12-23 | Worker pool = N independent claim loops, polling with jitter | Workers claim only when idle (natural backpressure, no leases ticking in a buffer); NOTIFY can be lost, so polling is needed anyway | dispatcher + channel, LISTEN/NOTIFY |
| 2026-12-23 | Two-stage worker shutdown: stop claiming, then grace period for in-flight jobs | Abandoned jobs are safe: lease expires, reaper requeues | cancel jobs immediately, wait forever |
| 2026-12-23 | `Claim` is not on `IncidentRepository`; worker declares its own `Claimer` interface | Service layer never claims; consumer-side interfaces keep fakes small | one big repository interface |
| 2026-12-23 | No heartbeat in MVP: hard job timeout, lease = timeout + 1m margin | Pipeline is bounded, so a live worker always settles before its lease expires; half the code. Heartbeat and release-on-shutdown deferred (docs/job-queue.md) | heartbeat every lease/3 |
| 2026-12-23 | Completion fenced by lease token only, not expiry | Expired-but-unclaimed work is still valid; only a new claim makes it stale | also check lease_expires_at |
| 2026-12-23 | Loki pagination by window bisection, not a timestamp cursor | Live test showed a full Loki page is not the earliest N lines (split slices filled stream by stream); only a non-full page is guaranteed complete | cursor at last timestamp + boundary dedup (original design, loses lines) |
| 2026-12-23 | Loki client returns partial entries together with an error | Partial logs are still evidence; the fan-out step records the gap | all-or-nothing |
| 2026-12-25 | Discovery ranks by services-with-errors, then error count, then earliest; pure function | Cascading failures cross services, single-service noise sinks; pure function is table-testable, fetch reuses fan-out. Weakness (ties among single-error candidates) documented with ideas in design.md | rank by error count only; one query across all services |
| 2026-12-25 | Fan-out with a generic semaphore helper, not errgroup; never cancels siblings | Partial failure is the goal; errgroup cancels on first error and is not an approved dependency | errgroup.SetLimit, worker pool with job channel |
| 2026-12-25 | One query per (service, request ID); attempt fails only if every error-line query fails | Per-request line budgets; a report on zero data is worthless, so retry instead | one regex query per service; fail on any error |
| 2026-12-25 | Fetch concurrency is per investigation; process-wide Loki limit deferred | 429s are already retried with backoff; add a shared semaphore if Loki struggles | global semaphore in the Loki client |
| 2026-12-25 | Correlation is neutral and pure; "blame the service named in the error" rule lives in the mock provider | Keeps facts separate from interpretation; scenario A shows time order alone blames the symptom | put blame heuristics in correlation |
| 2026-12-25 | Near-tie rule: callee first when first errors are within 100ms (assumed clock jitter, not measured) | A caller logs its failure just after the callee fails | pure time order |
| 2026-12-25 | Demo scenario request IDs made unique per run | Fixed IDs merged separate runs into one request timeline (seen live) | split timelines by time gaps in correlation |
| 2026-12-25 | Mock provider: first error of each followed request; blame the callee named in its error text; confidence by what the origin itself logged | Deterministic, no API key, reproduces A–E; the blame rule fixes scenarios where the root cause logs no error (A, C) | pure time order; LLM only |
| 2026-12-25 | Provider interface provisional; line IDs assigned before the provider, in request-rank order | Phase 4 finalizes it with context builder, redaction and validator; IDs make every claim checkable | provider numbers its own lines |
| 2026-12-25 | Call graph from SERVICE_DEPENDENCIES, validated against ALLOWED_SERVICES at startup | A typo would silently disable the blame and near-tie rules | hard-coded graph; discover from traces |
| 2026-12-25 | GET report returns latest run; 409 REPORT_NOT_READY carries current status | Clients can tell pending from failed without a second call | 404 until ready |
| 2026-12-25 | First real provider: Gemini Flash on the free tier, behind our own validator; stdlib HTTP, no SDK | Free to start, structured output; the validator (not provider guarantees) makes reports trustworthy, so switching provider stays cheap | OpenAI, Groq, Claude Haiku, local Ollama |
| 2026-12-25 | Context builder is the only path to a provider; it redacts, numbers, budgets and renders | Redaction cannot be skipped by a new provider; the mock sees exactly what an LLM would | redact inside each provider |
| 2026-12-25 | Budget in characters (48k default), filled by priority: request errors/warnings, request INFO by rank, other errors; drops counted and told to the model | No tokenizer dependency; chars/4 ≈ tokens is a rule of thumb, tuned later by the eval harness | token counting via provider API |
| 2026-12-25 | Log text rendered Go-quoted with < > escaped | A log line cannot fake a line ID or close the evidence block (prompt injection) | raw lines between delimiters |
| 2026-12-25 | Card numbers redacted only when 13-19 digits, start 2-6, and pass Luhn | Keeps order IDs and nanosecond timestamps (start with 1) as evidence | redact every long digit run |
| 2026-12-25 | Providers return raw JSON text; one shared parse + validate path for all, mock included | Mock reports are validated too, so A–E tests guard the validator and the mock together | each provider validates its own output |
| 2026-12-25 | Validator rejects, never rewrites; returns every problem with a JSON path | Silent fixes would hide model errors from the eval harness; one repair can fix everything | auto-correct IDs or confidence |
| 2026-12-25 | originatingService must be a requested service; HIGH must cite a line of the origin itself | Only requested services were fetched, so no evidence can exist for others; HIGH must be checkable | any allowed service |
| 2026-12-25 | One repair, then ErrInvalidOutput: the job is retried by the queue | Model output varies between runs; permanent-error classification comes with the real provider | unlimited repairs; fail permanently |
| 2026-12-25 | Gemini provider in internal/llm/gemini on stdlib HTTP; default model gemini-3.6-flash (on the user's free-tier list), configurable | No SDK dependency; free tier; model choice to be settled by the eval harness | SDK; Gemini 4 Hydrogen first |
| 2026-12-25 | Permanent errors via a Permanent() bool method found with errors.As; worker fails them at once | Bad key, unknown model, daily quota or blocked content cannot succeed by retrying; no import between worker and providers | wrapper type in worker; retry everything |
| 2026-12-25 | Process-wide limiter (LLM_RPM, default 5) spacing calls evenly; 429 per-minute waits Google's retryDelay up to 30s | Free tier is 5 RPM / 20 RPD; a burst should queue, not burn quota on 429s | x/time/rate (not approved); no limiter |
| 2026-12-25 | Completion tokens = answer + thinking tokens | Thinking is billed as output; cost estimates must include it | answer tokens only |
| 2026-12-25 | Eval harness runs the real pipeline on case files with a fake Loki; deterministic scoring (verdict, origin, key line cited), no LLM judge | Measures the whole system, not just the model; reproducible and free to re-score | LLM-as-judge; unit tests on the provider only |
| 2026-12-25 | Prompt states per-service error-line counts, including zeros | Eval case I: with zero lines, the model could not tell "searched, nothing wrong" from "collected nothing" | leave empty evidence unexplained |
| 2026-12-25 | Keep gemini-3.6-flash as default after one eval run each | Both models answered every case they completed correctly; Hydrogen timed out on B and needed 6 retries in 15 requests; one run is too small to call quality | switch to gemini-4-hydrogen |
| 2026-12-25 | API image: multi-stage, CGO_ENABLED=0 static binary on distroless static nonroot | CA certs for Gemini TLS, non-root, no shell; migrations embedded so only the binary is copied | alpine runtime (shell, larger); scratch (no CA certs) |
| 2026-12-25 | .dockerignore excludes .env and key files | The Gemini key must never land in an image layer | rely on not copying them |
| 2026-12-25 | API in compose by default; `make deps` starts the rest for `make run` | `docker compose up --build` is the one-command demo; local dev keeps fast go run | compose profile for the API |
| 2026-12-25 | CI: gofmt + golangci-lint v2.16.0 (pinned to local), vet + race tests incl. testcontainers, docker build; no secrets | CI and laptops agree; live LLM tests never run in CI | lint version floating; push images now |
| 2026-12-25 | Wiring moved from run() to newApp(); end-to-end failure tests build it against real Postgres, fake Loki and fake Gemini over HTTP | Unit tests proved each layer; nothing proved a failure ends in the right incident state. Tests use the production wiring, not a copy | wire components by hand in the test; only unit tests |
| 2026-12-25 | Tests fast-forward retry backoff and leases in SQL | No production settings that only tests use | WORKER_RETRY_BACKOFF setting |
| 2026-12-25 | Invalid LLM output stays retryable (worst case 3 attempts × 2 model calls = 6 calls; each call retries transient errors up to LLM_MAX_RETRIES = 2, so up to **18 HTTP requests**. Corrected 2026-12-27: this row said "6 requests") | Output varies per call, so a fresh attempt often succeeds; the eval showed invalid output is rare | make ErrInvalidOutput permanent (2 calls max) |
| 2026-12-25 | /ready pings the DB with a 2s deadline; /health checks nothing | An unreachable DB never answers, so Ping waited as long as the caller (found by the e2e test); restarting would not fix a DB outage | Ping with the request context only |
| 2026-12-25 | Defer benchmarks and load testing until functional requirements are settled | Performance work on a moving design is wasted; LLM latency (11–127 s) dominates today | benchmark now |
| 2026-12-25 | Track docs/ in git; docs describe the system generically (any services, config-driven) with built vs planned marked | Public repo: architecture and API docs are the entry point for readers | keep docs private, README only |
| 2026-12-25 | Invalid list cursor → 400 VALIDATION_FAILED via repository.ErrInvalidCursor | Was a 500 logged as an internal error; it is a client mistake | validate cursor in the handler |
| 2026-12-26 | Providers record every request (outcome, duration, wait) as ProviderCall: on success in Analysis.Calls → report logCoverage.llmCalls; on failure in a CallsError (errors.As), which also appends a summary to lastError; retries logged at WARN | Counters said how many retries, not why; Hydrogen's 6 retries and B's timeout were unexplainable | counters only; logging only |
| 2026-12-26 | Outcome "timeout" (this request's LLM_TIMEOUT) vs "cancelled" (job deadline or shutdown) | Says which limit to raise | one "timeout" outcome |
| 2026-12-26 | Prompt shows JSON numbers, booleans and null unquoted (Attr.Literal); a redacted value is always a quoted marker | The model could not tell 4942 from "4942"; literals are decoder-validated, so no injection risk | quote everything |
| 2026-12-26 | Prompt states the actual redaction count by kind, or "No values needed redaction." | The fixed note made the model look for markers that were not there | fixed note |
| 2026-12-26 | LLM_TIMEOUT 60s → 120s, WORKER_JOB_TIMEOUT 3m → 5m (eval case limit too) | Hydrogen B: 3 requests ≈ 60 s each, all at the limit; Flash G: 127 s for one provider call implies a timed-out request and retry; timed-out requests still use quota. Cost: crash recovery takes job timeout + 1 m = 6 m | keep 60 s; drop retries on timeout |
| 2026-12-26 | Grafana webhook: HMAC-SHA256 over timestamp:body, timestamp required, ±5 m window, constant-time compare, verify before parsing; route exists only when the secret is set | Unsigned alerts would let anyone spend LLM quota; a body-only signature can be replayed forever | bearer token (Grafana 11 compatible); optional timestamp |
| 2026-12-26 | (Superseded 2026-12-27, see below) Idempotency key (groupKey, earliest startsAt), partial unique index + INSERT … ON CONFLICT DO NOTHING, then read back | At-least-once delivery from the sender; concurrent duplicates handled by the database without locks (10 concurrent deliveries → 1 incident, tested) | SELECT-then-INSERT (races); dedup table |
| 2026-12-26 | Alert services expand transitively downstream along the call graph | The alert fires where users feel it; the cause is usually downstream | alerting services only; one hop |
| 2026-12-26 | Alert → incident mapping in the service layer over a source-neutral AlertInput; Grafana specifics in internal/alert + handler | Another alert source adds an adapter only | map in the handler |
| 2026-12-26 | Webhook route exempt from the 64 KiB middleware limit, enforces 1 MiB itself | A notification carries every alert of its group; a handler limit cannot raise the middleware's | raise the global limit |
| 2026-12-26 | Demo Grafana 11.3.0 → 13.4.1, alerting provisioned as code (rule, signed contact point with secret from env, group_by alertname) | Webhook HMAC signing needs a newer Grafana; verified live end to end | keep 11.3 with a bearer token |
| 2026-12-26 | Discovery ranking: steady-noise demotion, burst detection over 20 slices, error signatures; ordered keys, not a weighted score | Stale or background noise outranked the incident when every request failed in one service; ordered keys need no tuned weights and explain themselves | weighted score; message frequency over the whole window (counts noise too) |
| 2026-12-26 | Alert start bounds the burst search (slices up to it, +1), not a ranking key | startsAt lags the onset by the rule's interval/for/threshold; post-alert errors are consequences; API incidents have none | rank by distance to startsAt |
| 2026-12-26 | Eval case J (steady two-service noise + payment burst) | Fails with the old ranking, passes with the new; guards the change in every `go test` | unit tests only |
| 2026-12-26 | API auth: API keys as `Authorization: Bearer`, bound to a client ID (logged, stored as created_by) | An ID alone (X-Client-ID) is not a secret; Basic is built for humans and browsers; bearer keys are the norm for machine clients | X-Client-ID only; Basic; OAuth2/JWT (no identity provider yet) |
| 2026-12-26 | Keys configured as SHA-256 hashes; several per client; fail closed without keys unless API_AUTH_DISABLED=true | Leaked config does not leak keys; rotation without downtime; a forgotten setting must not open the API | raw keys in env; bcrypt (needless for random keys); open by default |
| 2026-12-26 | All /api/ routes on one sub-router behind the auth middleware; webhook registered more specifically on the outer mux | New routes protected by default; unknown /api/ paths give 401, not 404 | wrap each route |
| 2026-12-26 | Shared LLM rate limiter deferred until the API runs on more than 2 pods | Per-process LLM_RPM is enough at 1-2 replicas; design kept: one Postgres row with GCRA (next_slot = greatest(next_slot, now()) + 60s/RPM, database clock), daily counter row for RPD, fail fast when the slot is past the job deadline | build now |
| 2026-12-26 | Prometheus metrics on a separate listener (:9091), own registry, observer interfaces per package | Internal scrape without exposing metrics on the public API or needing a key; no global state; only main imports Prometheus | /metrics on the API port behind auth; global default registry |
| 2026-12-26 | Route label = mux pattern resolved by asking the muxes; no ID labels | Unbounded label values grow Prometheus without limit; the pattern a mux sets lives on its own request copy, invisible to outer middleware | raw path; r.Pattern read after serving |
| 2026-12-26 | Queue gauges read from Postgres at scrape time (custom collector, 1 s timeout); absent, not zero, when the DB is down | True cross-replica state; "0 pending" during an outage would be false | per-process counters |
| 2026-12-26 | Demo: Prometheus v3.17.0 + provisioned Grafana dashboard; queue alert documented, not provisioned | The only contact point is IncidentIQ's webhook: an ops alert must not trigger an investigation | provision with a dummy receiver |
| 2026-12-26 | Discovery baseline: error lines of the hour before the window, fetched with phase 1; signatures marked new / surge (>= 3x, +1 smoothed) / known | In-window signals call a bad deploy's evenly spread new error "steady" noise; "unusual for this service" is the real question. Stateless, no warm-up, unbiased | stored signature history in Postgres (warm-up, learns only from investigated windows); Prometheus (label cardinality) |
| 2026-12-26 | Known-background lines excluded from burst detection; failed baseline fetches dropped, never fail the investigation | A clustering probe must not define the burst; half a baseline would make unread errors look new | count all lines; use partial results |
| 2026-12-26 | Baseline used for ranking and the coverage record only; the prompt note comes with the next Gemini eval re-run | A prompt change invalidates the last Gemini numbers | change the prompt now |
| 2026-12-26 | Idea, out of scope for now (revisit if meaningful for this project): RCA library, match a new incident against past reports by error signatures and originating service | Past root causes and remediations for similar failures; needs a responder-confirmation step so unverified reports are not reinforced | embeddings/pgvector (new dependency) |
| 2026-12-27 | External review fixes (interview prep): each started from a failing test, then mutation-checked | A reviewer read the repo against its docs; every claim checked against the code before fixing | — |
| 2026-12-27 | Noisy services: a read over the 1000-line budget is redone as 10 time slices × 100 lines, concurrently; lines weighted by slice/covered time (cap 60×) for counts, rates and burst | Loki reads oldest-first, so a noisy service hid an incident at the end of the window (test: 1,500 noise lines, discovery followed 3 noise requests); and a truncated window under-counted, so a surge looked "known" | read newest first (moves the blind spot to the onset); count in Loki with metric queries (cannot group by our signatures); raise the budget (cost grows with noise) |
| 2026-12-27 | Release unfinished jobs at shutdown: fenced update to PENDING, next_run_at now, attempt_count − 1 | A deploy delayed each in-flight incident by the lease (≥ job timeout); the attempt was not the job's fault | keep leases (slow); fail them (burns attempts on deploys). Trade-off: only orderly shutdowns are free; a crash keeps the attempt counted |
| 2026-12-27 | Strip NUL (U+0000) from text and JSON at the storage boundary | Postgres rejects it; a log line or model answer containing one made the result unstorable: every attempt spent its LLM calls, then the job failed | mark the error permanent (loses a valid result); reject at intake (it comes from logs, not the caller) |
| 2026-12-27 | Reports carry `evidence`: each cited line as sent (redacted, cut), filled after validation; the model cannot supply it | "Evidence-backed" was checkable only by re-querying Loki | store all sent lines (larger rows; uncited lines add little) |
| 2026-12-27 | Redact discovery messages in the stored coverage record | `firstErrorMsg` and `signature` were stored raw although the prompt was redacted | drop the messages (they explain the ranking) |
| 2026-12-27 | Alert episodes: continue the group's latest episode if any alert in the notification started no later than it was last seen (`alert_last_seen_at`, migration 00005); advisory lock per group key | When the earliest alert resolved while others kept firing, the earliest start moved and a second investigation began | key on group only + cooldown (merges genuinely new episodes); track each alert's fingerprint (more state, same result here) |
| 2026-12-27 | Prompt keys and level quoted unless plain identifiers (`^[A-Za-z0-9_.-]{1,64}$`) | JSON keys are log content: a key with a newline or instructions went into the prompt bare | quote all keys (noisier for the model) |
| 2026-12-27 | HTTP metric `method` label limited to standard methods, else OTHER | Any token is a valid method, so clients could create unbounded series | drop the label |
| 2026-12-27 | Migrations under goose's Postgres session lock, polled every 1 s for up to 5 min | Replicas starting with a new migration both applied it; all but one failed (reproduced: "column already exists") | run migrations as a separate job (better at scale; more deploy machinery) |
| 2026-12-27 | Eval cases L–P (silent callee, prompt injection, thin evidence, background + new, retry storm); expected confidence per case, scored as calibration outside Pass | Review: "the heuristic scores the same as the LLM, so why use one?"; and every Gemini hypothesis was HIGH | grow pass criteria (would break comparison with earlier runs) |
| 2026-12-27 | Prompt states per followed request whether its first error was new, surging or known before the window; system rule: errors as frequent before are usually background | The model cannot see the baseline; "what changed" is the strongest hint. Only IDs, services and rates, no log text | send baseline lines (cost, and redaction of more text) |
| 2026-12-27 | Coverage note for sampled services says "sampled evenly across the window" | Was still "later lines are missing", untrue since sampling | — |
| 2026-12-27 | Open, found by eval case O: background errors outside the followed requests get no baseline note, so models list them as a 2nd HIGH hypothesis (hydrogen and helium) | Next: one note naming which other errors were already as frequent before the window; re-run O | — |

## Learnings log (Go concepts I can now explain)
| Date | Concept | One-line explanation in my own words |
|---|---|---|
| | | |

## Benchmarks (real measurements only)
| Date | Test | Conditions | Result |
|---|---|---|---|
| 2026-12-25 | Eval, mock heuristic-v1 | 9 cases (A–E real, F–I synthetic), fake Loki, real pipeline | 8/9 pass; fails H (blames the service named in the caller's error) |
| 2026-12-25 | Eval, gemini-3.6-flash, free tier | Same 9 cases, 1 run, RPM 5 | 8/9 first run (I: INSUFFICIENT_EVIDENCE when given zero lines); after adding per-service error counts to the prompt, I re-run alone: pass. A–H not re-run after that change. All 9 valid on the first try; 24–127 s per case; 10,083/15,218 tokens in/out for the first 9 |
| 2026-12-25 | Eval, gemini-4-hydrogen, free tier | Same 9 cases incl. the prompt fix, 1 run, RPM 5 | 8/9; B failed: 3 HTTP requests ≈ 60 s each (consistent with per-request timeouts), hit the 3-min case limit. 15 HTTP requests for 9 calls (6 retries, reasons not recorded). All 8 answered cases correct and valid first try; 11–87 s per case; 14,641/11,004 tokens in/out (excl. B) |
| 2026-12-27 | Queue: claim (`FOR UPDATE SKIP LOCKED` + lease) then complete (fenced update + report insert, one tx); no investigation work | Go benchmark, 2,000 jobs per run, 3 runs; Postgres 16 in Docker (testcontainers) on WSL2; Ryzen 7 5800H, 16 threads; pgxpool default (16 conns) | 1 worker: 436–459 jobs/s (2.2–2.3 ms/job). 4 workers: 1,352–1,457 jobs/s. 16 workers: 3,090–3,505 jobs/s. Not the bottleneck: one investigation takes seconds to minutes in the LLM |
| 2026-12-27 | Fetch for one investigation, sequential vs concurrent | Go benchmark, fake Loki answering each query after a fixed 50 ms; scenario B (3 services, baseline on): 12 queries in 2 dependent phases; 20 iterations × 3 runs | Concurrency 1: 605 ms. 4 (default): 202 ms. 8: 101 ms. Wall time = phases × ceil(queries per phase / concurrency) × latency: this measures the round trips and their overlap, not Loki itself |
| 2026-12-27 | Eval, gemini-3.6-flash, free tier, after the review fixes | 11 cases (A–E real, F–K synthetic), 1 run, RPM 5, current prompt (no baseline note) | **11/11**, all valid on the first try; 13 HTTP requests for 11 calls (A: 1 timeout, B: 1 HTTP 503, both retried); 15.6–179.9 s per case, 694 s total; 17,168/22,380 tokens in/out. Every hypothesis HIGH. Mock heuristic-v1 same day: 10/11 (fails H, as before) |
| 2026-12-27 | Eval, gemini-3.6-flash, free tier, 16 cases (new prompt with baseline notes) | 1 run, RPM 5; **partial**: the daily quota ran out (Google quotaId PerDay), 7 cases (F, I, J, M–P) never reached the model; some cases still succeeded between rejections | 9/9 answered passed (A–E, G, H, K, L). L: MEDIUM, as expected (first non-HIGH answer). 18 HTTP requests (1 timeout, 1 HTTP 503 retried). Not a 9/16 score |
| 2026-12-27 | Eval, gemini-4-hydrogen, free tier, cases F, I, J, M–P | Same prompt, 1 run, RPM 5 (own quota) | **7/7**, all valid first try, 7 HTTP requests, 79 s total, 17,923/12,204 tokens. Confidence as expected 3/3. M: ignored the injected instructions. N: INSUFFICIENT_EVIDENCE with order-service only LOW. O: payment HIGH, but inventory background also listed as a 2nd HIGH hypothesis |
| 2026-12-27 | Eval, gemini-4-helium, free tier, cases F, I, J, M–P | Same prompt, 1 run, RPM 5 (own quota) | 6/7; N not answered (2 requests at the 120 s timeout, then the 5-min case limit); others correct, confidence 3/3; 11 HTTP requests (2× 503, 2 timeouts), 651 s total, 16,470/21,214 tokens. O: same 2nd-HIGH background hypothesis |
| 2026-12-27 | Mock heuristic-v1, 16 cases | Same day | 14/16: fails H (trusts the caller's message) and N (blames order-service HIGH on one generic 500); confidence 4/4 |
