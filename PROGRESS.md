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
- [ ] Service layer + validation
- [ ] HTTP handlers on stdlib ServeMux + structured errors
- [ ] Middleware: request ID, recovery, access log, body limit
- [ ] Graceful shutdown
- [ ] Unit tests: validation, state transitions
- [ ] Integration tests: API + Postgres (testcontainers-go)
- [ ] `go test ./...`, `go test -race ./...`, `go vet ./...` pass

## Phase 2 — Demo microservices and observability
- [ ] order-service, payment-service, inventory-service
- [ ] Request-ID propagation over HTTP
- [ ] Structured JSON logs (labels: service, level only)
- [ ] Loki + Grafana Alloy + Grafana in compose
- [ ] Grafana datasource provisioned
- [ ] Failure scenarios A–E triggerable via script

## Phase 3 — Asynchronous investigation engine
- [ ] Worker pool with SKIP LOCKED claiming
- [ ] Lease, heartbeat, reaper, fenced completion
- [ ] Loki client: query_range, pagination, timeouts, backoff
- [ ] Request-ID discovery when none supplied
- [ ] Concurrent per-service fetch + partial failure handling
- [ ] Correlation: normalize, sort, dedupe, first-error detection
- [ ] Heuristic mock LLM provider, end-to-end pipeline working

## Phase 4 — AI integration
- [ ] Provider interface finalized
- [ ] Context builder with line IDs and size budget
- [ ] Redaction
- [ ] Real provider (Gemini or OpenAI) with structured output
- [ ] Output validator + one repair attempt
- [ ] Reports persisted with token usage
- [ ] Scenario evaluation harness (A–E)

## Phase 5 — Testing and deployment
- [ ] Failure tests (timeouts, Loki down, rate limits, malformed output, restart)
- [ ] Benchmarks: sequential vs concurrent fetch, correlation (record real numbers)
- [ ] Dockerfile + full `docker compose up --build`
- [ ] GitHub Actions: build, test, race, vet, lint
- [ ] README, architecture.md, api.md

---

## Decisions log
| Date | Decision | Why | Alternatives considered |
|---|---|---|---|
| | stdlib net/http, no web framework | Go 1.22+ mux has methods + path params | gin, echo, chi |
| | Postgres SKIP LOCKED job queue with leases | Survives restarts, no extra infra | in-memory channel, SQS, Temporal |
| | goose for migrations | Embeddable SQL, simple | golang-migrate |
| | JSONB for report body | Read as whole document | normalized tables |

## Learnings log (Go concepts I can now explain)
| Date | Concept | One-line explanation in my own words |
|---|---|---|
| | | |

## Benchmarks (real measurements only)
| Date | Test | Conditions | Result |
|---|---|---|---|
| | | | |
