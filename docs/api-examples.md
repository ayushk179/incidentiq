# API request/response examples

Captured manually on 2026-12-22 against `go run ./cmd/api` (port 8080) with local Postgres.
Reference only; not committed (`docs/` is in `.gitignore`).

## Health

```bash
curl -i localhost:8080/health
```
```
HTTP/1.1 200 OK
Content-Length: 0
```

## Readiness

```bash
curl -i localhost:8080/ready
```
```
HTTP/1.1 200 OK
Content-Length: 0
```

## Create incident — `POST /api/v1/incidents` (202)

```bash
curl -s -X POST localhost:8080/api/v1/incidents \
  -H "Content-Type: application/json" \
  -d '{
    "title": "checkout failure",
    "description": "users unable to complete checkout",
    "services": ["order-service"],
    "startTime": "2026-12-22T18:00:00Z",
    "endTime": "2026-12-22T18:30:00Z"
  }' | jq .
```
```json
{
  "incidentId": "258c0fc2-5ce6-4eb1-bfbf-1c735179c5a4",
  "status": "PENDING"
}
```

## Get incident — `GET /api/v1/incidents/{id}` (200)

```bash
curl -s localhost:8080/api/v1/incidents/258c0fc2-5ce6-4eb1-bfbf-1c735179c5a4 | jq .
```
```json
{
  "id": "258c0fc2-5ce6-4eb1-bfbf-1c735179c5a4",
  "title": "checkout failure",
  "description": "users unable to complete checkout",
  "services": ["order-service"],
  "startTime": "2026-12-22T18:00:00Z",
  "endTime": "2026-12-22T18:30:00Z",
  "status": "PENDING",
  "attemptCount": 0,
  "retryCount": 0,
  "nextRunAt": "2026-12-22T21:13:10.268657Z",
  "createdAt": "2026-12-22T21:13:10.268657Z",
  "updatedAt": "2026-12-22T21:13:10.268657Z"
}
```

## List incidents — `GET /api/v1/incidents` (200)

```bash
curl -s "localhost:8080/api/v1/incidents" | jq .
```
```json
{
  "items": [
    {
      "id": "258c0fc2-5ce6-4eb1-bfbf-1c735179c5a4",
      "title": "checkout failure",
      "description": "users unable to complete checkout",
      "services": ["order-service"],
      "startTime": "2026-12-22T18:00:00Z",
      "endTime": "2026-12-22T18:30:00Z",
      "status": "PENDING",
      "attemptCount": 0,
      "retryCount": 0,
      "nextRunAt": "2026-12-22T21:13:10.268657Z",
      "createdAt": "2026-12-22T21:13:10.268657Z",
      "updatedAt": "2026-12-22T21:13:10.268657Z"
    },
    {
      "id": "bea0daf1-3bbd-4625-9916-529d838c1ec0",
      "title": "checkout failure",
      "description": "users unable to complete checkout",
      "services": ["order-service"],
      "startTime": "2026-12-22T18:00:00Z",
      "endTime": "2026-12-22T18:30:00Z",
      "status": "PENDING",
      "attemptCount": 0,
      "retryCount": 0,
      "nextRunAt": "2026-12-22T21:12:39.017204Z",
      "createdAt": "2026-12-22T21:12:39.017204Z",
      "updatedAt": "2026-12-22T21:12:39.017204Z"
    }
  ]
}
```

Note: no `nextCursor` in this response (only two items).

## Validation error — `POST /api/v1/incidents` (400)

```bash
curl -s -X POST localhost:8080/api/v1/incidents \
  -H "Content-Type: application/json" \
  -d '{"title":"","services":["bad-service"],"startTime":"2026-12-22T18:00:00Z","endTime":"2026-12-22T17:00:00Z"}' | jq .
```
```json
{
  "error": {
    "code": "VALIDATION_FAILED",
    "message": "request validation failed",
    "details": [
      { "field": "title",       "issue": "required" },
      { "field": "description", "issue": "required" },
      { "field": "services",    "issue": "unknown service \"bad-service\"" },
      { "field": "endTime",     "issue": "must be after startTime" }
    ]
  }
}
```

## Not found — `GET /api/v1/incidents/{id}` (404)

```bash
curl -s localhost:8080/api/v1/incidents/00000000-0000-0000-0000-000000000000 | jq .
```
```json
{
  "error": {
    "code": "NOT_FOUND",
    "message": "incident not found"
  }
}
```

## Not yet captured

- `GET /api/v1/incidents/{id}/report` (200 / 409 `REPORT_NOT_READY`)
- `POST /api/v1/incidents/{id}/retry` (202 / 409 `INVALID_STATE`)
- `POST /api/v1/alerts/grafana` (202 / 200 duplicate / 401)
- List with `limit`, `status`, `source`, `cursor` query params
