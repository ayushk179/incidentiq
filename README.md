# IncidentIQ

[![ci](https://github.com/ayushk179/incidentiq/actions/workflows/ci.yml/badge.svg)](https://github.com/ayushk179/incidentiq/actions/workflows/ci.yml)

**Automated first-response triage for distributed systems.** Give IncidentIQ a time window and
the services involved; it searches their logs, follows the failing requests across services,
asks an LLM for the most likely root cause, checks that every piece of cited evidence is real,
and stores a structured report.

```
alert / API call ──▶ find failing requests ──▶ trace them across services ──▶ correlate
                                                                                   │
        stored report ◀── validate citations ◀── LLM reasoning ◀── redacted, bounded context
```

It is designed to run **unattended**, the moment an incident starts: every stage is bounded
(time, lines, prompt size, retries), every answer is mechanically verified, and every report
records exactly what was and was not searched.

Written in Go, backed by PostgreSQL (which also serves as the job queue), reading logs from
Grafana Loki, with Google Gemini as the LLM provider and a deterministic mock for keyless runs.

---

## Why

In the first minutes of an incident, an engineer typically: searches each service for errors in
the alert window, finds a request ID, follows it through every service, works out which service
failed *first* and which merely reported the failure, and writes a summary. The searching and
lining-up is mechanical; only the final judgement needs reasoning.

IncidentIQ does the mechanical part deterministically and hands a small, clean, redacted body of
evidence to a model for the judgement, then refuses any answer that cites lines it was never
shown or claims certainty it has no evidence for.

## Features

- **Request-ID discovery**: no request ID needed; failing requests are found and ranked from
  error logs (requests failing in several services first).
- **Cross-service correlation**: per-request timelines, exact-duplicate removal, deterministic
  ordering, and a first-error chain that separates the origin from downstream symptoms using
  your service dependency graph.
- **Safe prompting**: secrets and personal data are redacted before anything leaves the
  process; log content is quoted and escaped against prompt injection; the evidence size is
  bounded and prioritised.
- **Verified output**: a JSON contract checked mechanically (citations must exist, HIGH
  confidence needs direct evidence, verdict consistent with hypotheses) with one automatic
  repair round.
- **Reliable background processing**: Postgres-backed job queue with `SKIP LOCKED` claims,
  leases, a reaper for crashed workers, fencing tokens against stale writes, exponential
  backoff, and immediate failure for non-retryable errors (bad key, exhausted quota).
- **Coverage you can audit**: every report lists each log query, its result and any failure or
  truncation, discovery candidates, what fit in the prompt and what was redacted.
- **Evaluation harness**: run recorded and synthetic incidents against any provider with
  deterministic scoring, and keep the exact prompts and answers for review.
- **Production basics**: structured JSON logs, graceful shutdown, liveness and readiness probes,
  a small non-root container image, CI with race-enabled tests against real Postgres.

## Status

| Area | State |
|---|---|
| REST API, persistence, job queue | Built and tested |
| Log retrieval, discovery, correlation | Built and tested |
| Context builder (redaction, budget, injection defence) | Built and tested |
| Gemini provider, mock provider, validator with repair | Built and tested |
| Evaluation harness | Built; initial case set (see `PROGRESS.md` → Benchmarks) |
| Container image, Compose stack, CI | Built |
| End-to-end failure tests | Built |
| Grafana alert webhook (signed, idempotent) | Built and tested, verified live with Grafana 13.4 |
| API authentication (API keys, hashed, fail-closed) | Built and tested |
| Prometheus metrics + Grafana dashboard | Built and tested, verified live |
| Shared LLM rate limiter | Deferred until more than two replicas (design in PROGRESS.md) |
| Benchmarks | Queue claim + complete and fetch concurrency measured (see `PROGRESS.md` → Benchmarks); full load testing planned |

---

## Quick start

Requirements: Docker with Compose. Go 1.27+ for development.

```bash
git clone https://github.com/ayushk179/incidentiq.git
cd incidentiq
cp .env.example .env          # defaults use the mock provider: no LLM key needed
make dev-key                  # an API key for you, written into .env (not printed)
make up                       # Postgres, Loki, Alloy, Grafana, demo services and the API
curl -s localhost:8080/ready  # 200 when the API can reach its database
export IQ_API_KEY=$(grep '^IQ_API_KEY=' .env | cut -d= -f2)   # for the calls below
```

The Compose stack includes a few **demo services** with switchable failure modes, so you can
watch an investigation end to end. They are only a sandbox; IncidentIQ is not tied to them.

```bash
make scenario-b   # make the demo services fail and send traffic (see scripts/scenarios.sh)

# Investigate the last few minutes (GNU date shown; adjust on macOS)
curl -s -X POST localhost:8080/api/v1/incidents -H "Authorization: Bearer $IQ_API_KEY" \
  -H 'Content-Type: application/json' -d "{
  \"title\": \"Orders failing\",
  \"description\": \"Orders are being rejected with a server error.\",
  \"services\": [\"order-service\", \"payment-service\", \"inventory-service\"],
  \"startTime\": \"$(date -u -d '-5 min' +%FT%TZ)\",
  \"endTime\": \"$(date -u +%FT%TZ)\"
}"
# → {"incidentId":"…","status":"PENDING"}

curl -s -H "Authorization: Bearer $IQ_API_KEY" localhost:8080/api/v1/incidents/<id>/report | jq .
```

Grafana runs at <http://localhost:3000>: logs (Explore → Loki) and the **IncidentIQ** dashboard
(queue, investigations, LLM and log-store outcomes, alerts, API). Prometheus is at
<http://localhost:9090>; the API's metrics are on its internal port 9091.

**Hands-free:** with `GRAFANA_WEBHOOK_SECRET` set in `.env` (e.g. `openssl rand -hex 32`), the
provisioned `HighErrorRate` rule fires when services log errors, Grafana sends a signed webhook,
and an investigation starts by itself, about 30–60 s after a scenario:

```bash
make scenario-b
sleep 90
curl -s -H "Authorization: Bearer $IQ_API_KEY" "localhost:8080/api/v1/incidents?source=grafana_alert" | jq '.items[0]'
```

To use a real model, set `LLM_PROVIDER=gemini` and `GEMINI_API_KEY` in `.env` (create a key in
Google AI Studio), then `make up` again. **Do not send real production logs to a free-tier model
API**: free tiers may use prompts for training. Redaction reduces the risk; it does not remove it.

## Using it with your own services

IncidentIQ needs nothing from your services except their logs:

1. **Log one JSON object per line** with `time`, `level` and `msg`, plus a `request_id` that you
   propagate on every downstream call (a trace ID works the same way).
2. **Ship logs to Loki** with two labels: `service` and `level`. Keep request IDs out of labels.
3. **Configure** which services may be investigated and how they call each other:
   ```bash
   ALLOWED_SERVICES=checkout,payments,inventory,shipping
   SERVICE_DEPENDENCIES=checkout:payments|inventory;inventory:shipping
   ```
4. **Point it at Loki and Postgres** (`LOKI_URL`, `DATABASE_URL`), then create incidents through
   the API, or let Grafana Alerting do it: set `GRAFANA_WEBHOOK_SECRET` and add a signed webhook
   contact point (see [`docs/api.md`](docs/api.md#receive-grafana-alerts) and
   `grafana/provisioning/alerting/`).

See [`docs/architecture.md`](docs/architecture.md) for how investigations work and how to scale
them.

---

## Configuration

All configuration is through environment variables (`.env` is read by `make` and Compose).
Invalid values stop the process at startup with a clear message. Secrets are never logged.

| Variable | Default | Purpose |
|---|---|---|
| **Server** | | |
| `DATABASE_URL` | — (required) | PostgreSQL connection string |
| `HTTP_ADDR` | `:8080` | Listen address |
| `METRICS_ADDR` | `:9091` | Prometheus `/metrics` listener, internal only (no API key); empty disables |
| `LOG_LEVEL` | `info` | `debug`, `info`, `warn`, `error` |
| `ALLOWED_SERVICES` | demo services | Comma-separated services that may be investigated |
| `MAX_WINDOW` | `1h` | Longest investigation window |
| `SERVICE_DEPENDENCIES` | demo graph | Call graph: `caller:callee1\|callee2;caller2:callee3` |
| **Workers and queue** | | |
| `WORKER_CONCURRENCY` | `4` | Investigations in parallel per process |
| `WORKER_POLL_INTERVAL` | `1s` | Wait after finding no work (jittered) |
| `WORKER_JOB_TIMEOUT` | `5m` | Hard limit per attempt; must exceed 2 × `LLM_TIMEOUT` |
| `WORKER_MAX_ATTEMPTS` | `3` | Attempts before FAILED |
| `WORKER_SHUTDOWN_GRACE` | `20s` | Time in-flight jobs get on shutdown |
| `REAPER_INTERVAL` | `30s` | How often expired leases are requeued |
| **Logs (Loki)** | | |
| `LOKI_URL` | `http://localhost:3100` | Loki base URL |
| `LOKI_TIMEOUT` | `10s` | Per HTTP request |
| `LOKI_MAX_RETRIES` | `3` | Retries on transport errors, 429, 502–504 |
| `LOKI_PAGE_SIZE` | `1000` | Lines per page |
| `LOKI_MAX_LINES` | `5000` | Cap per query (sets `truncated`) |
| `FETCH_CONCURRENCY` | `4` | Loki queries in flight per investigation |
| `DISCOVERY_TOP_N` | `3` | Request IDs followed when none is given |
| **LLM** | | |
| `LLM_PROVIDER` | `mock` | `mock` (no key) or `gemini` |
| `LLM_MODEL` | `gemini-3.6-flash` | Model ID |
| `GEMINI_API_KEY` | — | Required for `gemini`; never logged |
| `GEMINI_BASE_URL` | Google's endpoint | Override for proxies or tests |
| `LLM_TIMEOUT` | `120s` | Per HTTP request (thinking models can take over a minute) |
| `LLM_MAX_RETRIES` | `2` | Retries on transport errors and 5xx |
| `LLM_RPM` | `5` | Requests per minute per process (`0` = unlimited) |
| `LLM_MAX_OUTPUT_TOKENS` | `8192` | Output cap, including reasoning |
| `LLM_MAX_EVIDENCE_CHARS` | `48000` | Evidence budget per investigation |
| `LLM_MAX_LINE_CHARS` | `1000` | Longer lines are cut |
| `BASELINE_WINDOW` | `1h` | Error lines read before the window to tell new errors from a service's usual ones; `0` turns it off |
| **Authentication** | | |
| `API_KEYS` | — | Required. `client:sha256hex` pairs, comma-separated; `make dev-key` or `go run ./cmd/apikey -client <name>` |
| `API_AUTH_DISABLED` | `false` | `true` turns authentication off (local experiments only; logged as a warning) |
| **Alert webhook** | | |
| `GRAFANA_WEBHOOK_SECRET` | — | Enables `POST /api/v1/alerts/grafana`; shared with Grafana's contact point (≥ 16 chars); never logged |
| `GRAFANA_WEBHOOK_MAX_SKEW` | `5m` | Maximum age of a signed request (replay protection) |
| `GRAFANA_WEBHOOK_SIGNATURE_HEADER` | `X-Grafana-Alerting-Signature` | Signature header |
| `GRAFANA_WEBHOOK_TIMESTAMP_HEADER` | `X-Grafana-Alerting-Timestamp` | Timestamp header (must also be set in Grafana) |
| `ALERT_LOOKBACK` | `10m` | Investigation window starts this long before the alert |
| `ALERT_SERVICE_LABEL` | `service` | Alert label naming the service |

---

## Development

```bash
make deps                      # everything except the API, in Docker
make run                       # the API with `go run`
make test                      # unit + integration tests (needs Docker for testcontainers)
go test -short ./...           # skip container-based tests
make test-race                 # with the race detector
make vet && make lint          # go vet, golangci-lint
```

Opt-in live tests: `LOKI_LIVE_URL=http://localhost:3100` (real Loki) and `GEMINI_LIVE=1` with a
key (one real model call).

### Evaluating a model

```bash
go run ./cmd/eval                                           # mock provider, free
go run ./cmd/eval -provider gemini -model gemini-3.6-flash  # prints the request estimate, sends nothing
go run ./cmd/eval -provider gemini -model gemini-3.6-flash -yes
```

Results go to `eval/results/<date>-<model>.json` and `.md`, with the exact prompts and raw
answers per case in `-prompts/`. Cases live in `internal/eval/cases/`.

### Repository layout

```
cmd/
  api/            service entry point; wiring (newApp); end-to-end failure tests
  eval/           evaluation harness CLI
  *-service/      demo services for the local sandbox
internal/
  config/         environment → validated config
  handler/        HTTP adapters; middleware/  request ID, logging, limits
  service/        use cases and validation
  model/          domain types and the report contract
  repository/     PostgreSQL: CRUD, queue SQL, fencing
  worker/         worker pool and reaper
  investigation/  discovery, fetch, correlation, context builder, validator, mock provider
  loki/           Loki client
  llm/gemini/     Gemini client
  eval/           evaluation cases and scoring
migrations/       SQL migrations (embedded in the binary)
docs/             architecture, API, design notes
```

## Documentation

| Document | Contents |
|---|---|
| [`docs/architecture.md`](docs/architecture.md) | How it works, failure handling, scaling, security, limitations |
| [`docs/api.md`](docs/api.md) | HTTP API reference |
| [`docs/job-queue.md`](docs/job-queue.md) | Queue design: leases, reaper, fencing, deferred items |
| [`docs/design.md`](docs/design.md) | Original agreed design, schema and component notes |
| [`docs/spec.md`](docs/spec.md) | Requirements |
| [`PROGRESS.md`](PROGRESS.md) | Progress, decisions log, measured results |

## Limitations

Request-ID propagation is required for cross-service reconstruction; cross-service ordering
assumes reasonably synchronised clocks; the API has no authentication yet; the LLM rate limit is
per process. Details and the plan for each are in
[`docs/architecture.md`](docs/architecture.md#12-known-limitations).
