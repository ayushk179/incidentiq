# Job queue: leases, reaper and fencing

How IncidentIQ runs investigations asynchronously, why it is built this way, and
what is deliberately left for later. The schema and claim query are in `design.md`.

## The problem

An investigation takes minutes (Loki queries, then an LLM call). During that time the
worker can crash, the pod can be killed, or the process can stall. The queue must answer:

1. **Who is working on this job, and until when?** The **lease**: `lease_owner`,
   `lease_expires_at`, and a fresh `lease_token` per claim.
2. **What if that worker dies?** The **reaper** finds IN_PROGRESS rows whose lease has
   expired and requeues them (or fails them after the maximum attempts).
3. **What if it was only slow, not dead?** Worker A stalls, is reaped, worker B claims
   the job, then A wakes up and tries to write its result. **Fencing** stops A: every
   write is `... WHERE id = $1 AND lease_token = $2`, and B's claim issued a new token,
   so A's write matches zero rows and is rolled back (`ErrLeaseLost`).

Same idea as Zeebe job activation with a timeout, or Kleppmann's fencing tokens.

## Lifecycle

```
PENDING --claim--> IN_PROGRESS --Complete (fenced)--> COMPLETED   (report saved in the same tx)
                        |
                        +--Fail (fenced)--> PENDING after backoff   (attempts < max)
                        |                   FAILED                  (attempts >= max)
                        |
                        +--lease expired, reaper--> PENDING / FAILED (same rule)

FAILED --POST /retry--> PENDING  (attempt_count reset, retry_count + 1)
```

- `attempt_count` is incremented at claim time, so a crash still uses up an attempt.
  A "poison" incident that crashes the process every time therefore stops after
  `WORKER_MAX_ATTEMPTS`.
- `run_number` of a report = `retry_count + 1`: one report per manual retry run.
  Within a run, fencing guarantees at most one attempt can complete.
- All expiry times use the database clock (`now()`), never an app-server clock.

## Key decisions

| Decision | Why |
| --- | --- |
| Postgres `FOR UPDATE SKIP LOCKED`, not a broker | Job state lives in Postgres anyway; survives restarts; no extra infrastructure. |
| Claim is one short statement; the lease protects the work | Holding a transaction open for minutes would tie up pool connections and hit idle-in-transaction timeouts. |
| N independent worker loops, polling with jitter | A worker claims only when idle (backpressure). A dispatcher + channel could claim jobs whose leases tick while they wait in the buffer. NOTIFY can be lost, so polling is needed anyway. |
| **Hard job timeout, lease = job timeout + margin, no heartbeat** | A live worker always finishes or gives up before its lease expires, so it is never mistaken for a dead one. This works because the pipeline is bounded by design (Loki timeouts, line cap, LLM timeout). |
| Completion checks the token, not `lease_expires_at` | If the lease expired but nobody re-claimed, the result is still valid. Only a new claim (new token) makes it stale. The token is the fence, not the clock. |
| Fenced UPDATE first, then insert the report, one transaction | A worker that lost its lease never writes a report. |
| Settle calls (Complete/Fail) use `context.WithoutCancel` + a short timeout | The job's own context may already be cancelled (timeout); recording the failure must not use the context that caused it. |
| On shutdown, an unfinished job is released, not failed | Shutdown is not the job's fault. A fenced update returns it to PENDING, runnable now, with the interrupted attempt uncounted, so a deploy does not delay it until the lease expires. If the release fails (database down), the lease expires and the reaper requeues it as before. A crash cannot release, so crash loops still use up attempts. |
| Reaper batches with `SKIP LOCKED LIMIT n` | Safe to run in every replica; short transactions even after a long outage. |
| Retry backoff is exponential with a cap | Avoid hammering Loki or the LLM provider during an outage. |

## Alternatives considered

| Option | Verdict |
| --- | --- |
| [River](https://riverqueue.com) (Go, Postgres-backed) | What I'd pick in production: essentially this design, battle-tested. Built by hand here to understand the mechanics. |
| Temporal | Durable workflows, but a whole extra cluster. Overkill for one-step jobs. |
| SQS / Kafka / Redis | Extra infrastructure, and job state still needs to live in Postgres. |
| In-memory channel | Jobs lost on restart. |

## Deferred (add when needed)

Neither needs a schema change; each is a new `JobStore` method plus a few lines in the worker.

1. **Heartbeat.** Extend the lease every `lease/3` while a job runs. On zero rows updated
   (lease lost), cancel the job with `context.WithCancelCause(ErrLeaseLost)`; if no
   heartbeat succeeds for a whole lease, the worker cancels itself.
   *Add when:* job durations become unbounded or vary widely (e.g. multi-step agentic
   investigations), so a fixed timeout would be either too short or make crash recovery slow.
2. **Release on shutdown.** When the shutdown grace expires, set the job back to
   PENDING immediately (fenced, keep `attempt_count`) instead of waiting for the lease
   to expire. *Add when:* frequent deploys make the requeue delay noticeable.
3. ~~**Permanent vs retryable errors.**~~ *Done (2026-12-25, with the Gemini provider).*
   Any error in the chain with a `Permanent() bool` method returning true makes the
   worker call `Fail` with `maxAttempts = 0`, so the incident goes straight to FAILED
   (bad request, bad API key, unknown model, daily quota exhausted, content blocked).
   The worker declares the one-method interface itself and imports no provider.
4. **LISTEN/NOTIFY wake-up.** Cut pickup latency below the poll interval; keep polling
   as the fallback. *Add when:* sub-second pickup matters.
5. **Process-wide Loki concurrency limit.** Fetch concurrency is per investigation
   (`DefaultFetchConcurrency` = 4), so N workers can have 4N requests in flight. A semaphore
   shared through the Loki client would cap the total. *Add when:* Loki returns 429s or
   slows down under concurrent investigations.
6. **Metrics.** Queue depth, claim latency, reaped count, attempts histogram
   (prometheus/client_golang, planned).

## Known limitations

- A job that times out burns an attempt even if the cause was a slow dependency.
- Poll interval adds up to `WORKER_POLL_INTERVAL` of pickup latency.
- After a crash, recovery takes up to `lease + REAPER_INTERVAL`.
