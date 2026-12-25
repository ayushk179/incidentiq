# IncidentIQ — Automated Incident Triage for Microservices

## 1. Problem statement

In a microservices architecture, a single business transaction often involves multiple distributed services. When a production incident occurs, an alert fires and an on-call engineer must manually pull logs from several services, correlate request IDs, and work out which error is the originating failure and which are downstream symptoms. A payment timeout, for example, often surfaces first as an order failure.

This first stretch of every incident is repetitive, slow, and happens under pressure.

Interactive AI assistants, such as an LLM connected to Grafana through its MCP server, help an engineer who is already investigating. They need a human to start and steer them, their queries vary from run to run, and their conclusions live in a chat transcript that is neither persisted nor measured.

**IncidentIQ solves a different problem: automated first-response triage.** When a Grafana alert fires, IncidentIQ automatically starts an investigation, without a human in the loop, and produces a bounded, reproducible, evidence-checked triage report that is stored and can be evaluated. The engineer starts from a credible hypothesis instead of a blank page, and can continue with interactive tools from there. IncidentIQ complements interactive assistants rather than competing with them.

IncidentIQ:

- Starts investigations automatically from Grafana Alerting webhook notifications, or manually through a REST API.
- Accepts an incident description, affected services, time window and optional request ID.
- Retrieves relevant logs from multiple microservices using Grafana Loki.
- Fetches logs concurrently using Go concurrency primitives.
- Discovers relevant request IDs from error logs when none is supplied, as with alert-triggered investigations.
- Correlates distributed logs using timestamps and request IDs.
- Filters, deduplicates and prepares relevant logs for LLM analysis.
- Uses an LLM to generate evidence-backed root-cause hypotheses and remediation suggestions, and mechanically rejects any cited evidence that was not supplied.
- Stores investigation status and generated reports in PostgreSQL.
- Exposes REST APIs for initiating investigations and retrieving their results.

The system assists engineers during incident investigation rather than autonomously modifying production systems.

## 2. Technology stack

- **Language:** Go (Golang)
- **REST API:** Go standard library net/http
- **Database:** PostgreSQL
- **Database driver:** pgx
- **Concurrency:** Goroutines, channels, sync.WaitGroup, context and bounded worker pools
- **Log aggregation:** Grafana Loki
- **Log querying:** LogQL and Loki HTTP API
- **Log shipping:** Grafana Alloy
- **Visualization and alerting:** Grafana and Grafana Alerting
- **AI integration:** Gemini or OpenAI API, behind a pluggable provider interface
- **Logging:** Go slog with structured JSON logging
- **Configuration:** Environment variables
- **Testing:** Go testing package, httptest and mock implementations
- **Containerization:** Docker
- **Local deployment:** Docker Compose
- **CI/CD:** GitHub Actions
- **API documentation:** OpenAPI/Swagger or documented cURL examples
- **Version control:** Git and GitHub

Prefer Go's standard library where practical. Avoid unnecessary external frameworks and dependencies.

## 3. High-level architecture

```text
 Order / Payment / Inventory demo services
            |  (structured JSON logs)
            v
     Grafana Alloy  --->  Grafana Loki  <-----------------+
                              |                           |
                              v                           |
                    Grafana Alerting                      |
                    (error-rate rule)                     |
                              |  webhook (HMAC-signed)    |
                              v                           |
 Developer  --->      IncidentIQ REST API                 |
                              |                           |
                              v                           |
                     Investigation Service                |
                              |                           |
                              v                           |
              PostgreSQL-backed job queue + worker pool   |
                              |                           |
                              v                           |
                  Concurrent log retrieval  --------------+
                              |
                              v
                    Log Correlation Engine
                              |
                              v
                Context Builder (redaction, log IDs)
                              |
                              v
                     LLM Analysis Engine
                              |
                              v
             Validated, structured incident report
                              |
                              v
                          PostgreSQL
```

Implement IncidentIQ as a modular Go application with asynchronous background workers.

PostgreSQL should persist incident records, investigation states and reports.

Use three lightweight simulated microservices to generate realistic distributed transaction logs.

Do not unnecessarily split IncidentIQ itself into multiple microservices.

Keep business logic in a service layer independent of HTTP, so additional interfaces (such as a future MCP server) can reuse it.

## 4. Functional requirements

### 4.1 Incident management

Provide REST APIs to:

- Create an incident investigation.
- Retrieve investigation status.
- Retrieve a completed investigation report.
- List previous investigations with pagination.
- Retry a failed investigation.

Incident lifecycle:

PENDING → IN_PROGRESS → COMPLETED / FAILED

Persist investigation states in PostgreSQL.

The investigation creation API should return HTTP 202 Accepted with an investigation ID instead of blocking until analysis completes.

Each incident records its source: created through the API, or from a Grafana alert.

### 4.2 Alert-triggered investigations (Grafana Alerting)

Provide a webhook endpoint that receives Grafana Alerting webhook notifications and starts investigations automatically.

- Verify each request's HMAC-SHA256 signature using a shared secret, and reject stale timestamps to prevent replay.
- Process firing notifications; acknowledge and skip resolved ones.
- Create one investigation per alert notification group.
- Derive affected services from the alerts' `service` label, expanded with a configured service dependency map, so the investigation covers likely upstream causes and not only the service where the symptom appeared.
- Derive the time window from the alerts' start times, with a configurable lookback, capped at the maximum window.
- Use request-ID discovery, since alerts carry no request ID.
- Deduplicate repeated notifications for the same alert group, so Grafana's re-sends do not create duplicate investigations.
- Store the original alert payload with the incident for auditability.
- Return 2xx for intentionally skipped notifications, so Grafana does not retry them.

### 4.3 Distributed log retrieval

Integrate with Grafana Loki through its HTTP API.

Use the `/loki/api/v1/query_range` endpoint to retrieve logs within a configurable time window.

Support filtering by:

- Service name
- Request ID
- Timestamp
- Log level
- Relevant error messages

Fetch logs from multiple services concurrently using goroutines and bounded concurrency.

Implement:

- Request timeouts
- Context cancellation
- Configurable retry limits
- Exponential backoff
- Partial failure handling
- Maximum log retrieval limits

One unavailable service should not unnecessarily fail an entire investigation when sufficient evidence is available from other services.

When no request ID is supplied, discover candidate request IDs from error-level logs in the window and investigate the most relevant ones.

### 4.4 Log correlation engine

Normalize retrieved logs into a common internal structure containing:

- Timestamp
- Service name
- Request ID
- Log level
- Message
- Error code, if available
- Additional metadata

Implement chronological sorting, request-ID correlation, duplicate removal and error identification.

Identify the sequence of events leading to an incident.

Preserve surrounding informational logs where they provide useful context.

### 4.5 LLM analysis engine

Define a provider interface that allows different LLM implementations to be plugged into the application.

Initially implement:

- One real LLM provider: Gemini or OpenAI.
- One deterministic mock LLM provider for testing.

The LLM should receive the incident description and relevant, correlated logs.

Require structured JSON output containing:

- Incident summary
- Root-cause hypotheses
- Affected services
- Timeline of relevant events
- Supporting log evidence
- Recommended remediation steps
- Uncertainties and missing information

Each root-cause hypothesis must reference relevant evidence from the supplied logs.

The LLM must not invent evidence, claim certainty without sufficient information or automatically execute remediation actions.

Implement response validation, timeout handling, bounded retries and input-size limits.

Treat log content as untrusted data, not as instructions to the LLM.

Redact sensitive information before sending logs to an external LLM.

### 4.6 Persistence

Use PostgreSQL to store:

**Incidents**

- Incident ID
- Title
- Description
- Affected services
- Request ID
- Investigation time window
- Source (API or Grafana alert)
- Alert group key, alert start time and original alert payload, for alert-triggered incidents
- Current status
- Retry count
- Created and updated timestamps
- Last error

**Investigation reports**

- Report ID
- Incident ID
- Root-cause hypotheses
- Supporting evidence
- Remediation suggestions
- Affected services
- Investigation duration
- LLM provider and model
- Token usage, if available
- Created timestamp

Use database migrations, appropriate indexes and transactions where required.

Avoid permanently losing accepted investigations after an application restart. Implement a simple PostgreSQL-backed job claiming and recovery mechanism rather than relying solely on an in-memory channel.

## 5. REST API design

### Create investigation

POST /api/v1/incidents

Example request:

```json
{
  "title": "Order checkout failure",
  "description": "Multiple checkout requests are failing during payment processing",
  "services": [
    "order-service",
    "payment-service",
    "inventory-service"
  ],
  "requestId": "req-12345",
  "startTime": "2026-12-01T10:00:00Z",
  "endTime": "2026-12-01T10:15:00Z"
}
```

Example response — HTTP 202:

```json
{
  "incidentId": "inc-001",
  "status": "PENDING"
}
```

### Receive Grafana alert notifications

POST /api/v1/alerts/grafana

Accepts Grafana Alerting's default webhook JSON payload, verified by HMAC signature.

### Additional endpoints

- GET /api/v1/incidents/{id}
- GET /api/v1/incidents/{id}/report
- GET /api/v1/incidents
- POST /api/v1/incidents/{id}/retry
- GET /health
- GET /ready

Use consistent HTTP status codes, request validation and structured error responses.

## 6. Demo microservices and incident scenarios

Build three lightweight Go services:

1. Order Service
2. Payment Service
3. Inventory Service

Simulate a checkout transaction spanning all three services.

Each service should generate structured JSON logs with a shared request ID propagated across HTTP calls.

Provision a Grafana alert rule on per-service error rates, a webhook contact point pointing at IncidentIQ, and a notification policy, so failure scenarios trigger investigations automatically.

Provide configurable failure scenarios.

### Scenario A — Payment timeout

The payment service experiences a downstream timeout.

The order service subsequently fails.

The alert fires, and IncidentIQ should identify the payment timeout as the probable originating failure rather than merely reporting the order failure.

### Scenario B — Inventory database failure

The inventory service encounters a simulated database connection failure.

The order workflow cannot complete.

IncidentIQ should correlate the inventory failure with the failed checkout.

### Scenario C — Cascading service failure

One service becomes unavailable, causing failures in dependent services.

IncidentIQ should reconstruct the sequence of errors and distinguish the probable originating failure from downstream symptoms.

### Scenario D — Insufficient evidence

Some relevant logs are unavailable.

IncidentIQ should explicitly acknowledge missing evidence instead of generating an unsupported diagnosis.

### Scenario E — Healthy transaction

All services complete successfully.

No alert should fire. A manually requested investigation should report that no clear failure was detected in the supplied evidence.

All scenarios must be reproducible through scripts or documented API requests.

Use synthetic logs only. Do not use confidential employer data, banking information or actual production credentials.

## 7. Non-functional requirements

### Scalability

- Bounded background worker pool.
- Configurable investigation concurrency.
- Concurrent retrieval of independent service logs.
- Bounded memory and LLM input sizes.
- Paginated incident listing.

### Reliability

- Context cancellation and timeouts.
- Exponential backoff and bounded retries.
- Persisted investigation states.
- Recovery of interrupted investigations after restart.
- Safe retry of failed investigations.
- Idempotent alert ingestion.
- Graceful application shutdown.

### Maintainability

- Clear separation between handlers, services, repositories and external clients.
- Dependency injection through constructors.
- Small interfaces where meaningful.
- Idiomatic Go error handling.
- Testable business logic.
- Avoid unnecessary enterprise-style abstractions.

### Security

- Environment-based API key and webhook secret management.
- No hardcoded secrets.
- HMAC verification and replay protection for alert webhooks.
- Log redaction.
- Request validation.
- Bounded request sizes.
- Protection against prompt injection through log content.
- Read-only investigation capabilities.

### Observability

- Structured application logs.
- Correlation IDs.
- Investigation execution time.
- External API response times.
- Investigation success and failure counts.
- Alerts received, created, deduplicated and skipped.
- LLM token usage and cost tracking where available.

## 8. Suggested repository structure

```text
incidentiq/
├── cmd/
│   ├── api/
│   │   └── main.go
│   └── demo/
├── internal/
│   ├── config/
│   ├── handler/
│   ├── service/
│   ├── repository/
│   ├── model/
│   ├── worker/
│   ├── alerting/
│   ├── correlation/
│   ├── loki/
│   ├── llm/
│   └── middleware/
├── migrations/
├── deployments/
│   ├── loki/
│   ├── alloy/
│   └── grafana/
│       └── provisioning/
│           ├── datasources/
│           └── alerting/
├── scripts/
├── test/
│   └── integration/
├── docs/
│   ├── spec.md
│   ├── design.md
│   ├── architecture.md
│   └── api.md
├── .github/
│   └── workflows/
├── Dockerfile
├── docker-compose.yml
├── Makefile
├── .env.example
├── .gitignore
├── go.mod
├── go.sum
└── README.md
```

Treat this as a starting structure, not a mandatory architecture. Explain any changes before introducing unnecessary complexity.

## 9. Testing requirements

Testing is a mandatory part of this project.

### Unit tests

Cover:

- Log correlation
- Duplicate log removal
- Timestamp ordering
- Retry logic
- Context construction
- LLM output validation
- Incident state transitions
- Input validation
- Alert payload mapping (services, window, title)
- HMAC signature and timestamp verification

### Integration tests

Cover:

- REST API and PostgreSQL persistence
- Alert webhook to persisted incident, including deduplication
- Loki client using mock HTTP servers
- LLM client using mock providers
- Asynchronous investigation execution
- Failed investigation recovery
- End-to-end incident report generation

### Failure tests

Cover:

- External API timeout
- Loki unavailable
- LLM rate limiting
- Malformed LLM responses
- Invalid or replayed webhook signatures
- Database connection failure
- Partial log retrieval failure
- Worker cancellation
- Application restart during an investigation
- Concurrent investigations

### Performance and concurrency tests

Use Go benchmarks and the race detector where appropriate.

Measure:

- Sequential versus concurrent log retrieval
- Log correlation performance
- Investigation throughput under configured concurrency
- Investigation execution latency

Do not invent performance numbers. Record actual measurements, test conditions and limitations.

The project must support:

```bash
go test ./...
go test -race ./...
go vet ./...
```

## 10. Deployment requirements

Provide a Docker Compose environment containing:

- IncidentIQ application
- PostgreSQL
- Grafana Loki
- Grafana Alloy
- Grafana, with provisioned datasource, alert rule, contact point and notification policy
- Demo microservices

The entire application should be runnable locally with:

```bash
docker compose up --build
```

Provide database initialization, Loki configuration and Grafana provisioning.

The application must support a mock LLM mode so that anyone can run and test the project without purchasing an API subscription.

Document both mock-provider mode and real-provider mode.

Set up GitHub Actions to build the application, run tests, check for race conditions and perform basic static analysis.

## 11. Development phases

### Phase 1 — Go backend foundation

- Initialize the Go project.
- Implement configuration and structured logging.
- Implement REST API handlers.
- Set up PostgreSQL and database migrations.
- Implement incident creation and retrieval.
- Write initial unit and integration tests.

### Phase 2 — Demo microservices and observability

- Build the three demo services.
- Implement request-ID propagation.
- Generate structured logs.
- Configure Grafana Loki, Alloy and Grafana.
- Provision the alert rule, webhook contact point and notification policy.
- Implement reproducible failure scenarios.

### Phase 3 — Asynchronous investigation engine

- Implement persisted investigation jobs.
- Implement the worker pool.
- Integrate Loki.
- Implement concurrent log retrieval and request-ID discovery.
- Implement retries, timeouts and cancellation.
- Implement log correlation and filtering.
- Implement the Grafana alert webhook: signature verification, mapping and deduplication.

### Phase 4 — AI integration

- Define the LLM provider interface.
- Implement the mock provider.
- Integrate one real LLM provider.
- Implement context construction and structured output validation.
- Persist investigation reports.
- Evaluate reports against known synthetic incidents.

### Phase 5 — Testing and deployment

- Complete unit and integration tests.
- Test failure handling and restart recovery.
- Test the full alert-to-report flow.
- Run concurrency benchmarks.
- Containerize all components.
- Configure GitHub Actions.
- Complete README, architecture documentation and API documentation.

After each phase, provide instructions to run, test and verify the completed functionality before moving forward.

## 12. Definition of done

The MVP is complete when:

1. The entire stack starts through Docker Compose.
2. A demo transaction can generate correlated logs across multiple services.
3. A reproducible failure can be triggered.
4. The failure fires a Grafana alert that automatically creates an investigation, with no manual API call.
5. An incident investigation can also be submitted through the REST API.
6. Logs are retrieved concurrently from Loki.
7. Relevant events are correlated chronologically.
8. An LLM produces a structured, evidence-backed incident report.
9. The report is persisted and retrievable through an API.
10. Failed investigations can be retried safely.
11. Investigations can recover after application restart.
12. Automated tests and the race detector pass.
13. Another developer can clone the repository and reproduce the demo by following the README.

## 13. Future enhancements — not part of MVP

Consider these only after the initial project is fully functional:

- **MCP server:** expose IncidentIQ's deterministic operations as read-only MCP tools, such as tracing a request across services, finding the first-error chain, and fetching a persisted triage report, so interactive assistants can call tested code instead of improvising query chains.
- RAG over historical incidents and runbooks
- PostgreSQL pgvector for semantic search
- OpenTelemetry distributed tracing
- Prometheus metrics
- Slack or PagerDuty integration, such as posting the triage report to the incident channel
- Temporal-based workflow orchestration
- LLM provider failover
- Advanced token budget and cost management
- Web-based incident dashboard
- Kubernetes deployment

Do not introduce these into the initial implementation unnecessarily.
