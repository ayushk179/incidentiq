# Case E: what the model saw

Source: real: demo scenario E captured from Loki on 2026-12-25  
Expected: ROOT_CAUSE_IDENTIFIED order-service  
Result: **pass**

The system prompt (identical for every case) is in `system-prompt.md`.

## Call 1

### User prompt

~~~text
<incident>
title: "Order API returning errors"
description: "The order API returns 500 for some requests."
services: order-service, payment-service, inventory-service
window: 2026-12-25T11:59:00Z to 2026-12-25T12:05:00Z
</incident>

Service dependencies (caller -> services it calls):
- order-service -> payment-service, inventory-service

What was collected:
- Error-level lines found in the incident window, per service: order-service 2, payment-service 0, inventory-service 0.
- No request ID was given; 1 request(s) were followed out of 1 candidates found in error logs.
- Secrets and personal data were replaced with [REDACTED:<kind>] markers.
- Timestamps come from each service's own clock; cross-service order assumes synchronized clocks.

<evidence>
Request "req-scenario-ord-E001-124841" (rank 1 of 1 followed):
L001 2026-12-25T12:00:00Z order-service INFO "received order" amount="74.99" item="tablet" order_id="ord-E001"
L002 2026-12-25T12:00:00.000047Z order-service ERROR "triggering panic for scenario E" order_id="ord-E001"
Errors outside the followed requests:
L003 2026-12-25T12:00:00.000064Z order-service ERROR "panic recovered" panic="scenario E: intentional panic for order ord-E001"
</evidence>
~~~

### Raw answer

~~~json
{"verdict":"ROOT_CAUSE_IDENTIFIED","summary":"Most likely root cause: order-service panicked while handling the request (confidence HIGH), first seen in request req-scenario-ord-E001-124841 at 2026-12-25T12:00:00Z.","hypotheses":[{"rank":1,"title":"order-service panicked while handling the request","originatingService":"order-service","confidence":"HIGH","reasoning":"The first error of request req-scenario-ord-E001-124841 is in order-service (L002: \"triggering panic for scenario E\").","evidenceIds":["L002"]}],"timeline":[{"logId":"L002","description":"order-service: triggering panic for scenario E"}],"affectedServices":["order-service"],"remediation":["Fix the panic in order-service and add a regression test for the failing input."],"uncertainties":["1 error line(s) outside the investigated requests were present (first: L003).","Cross-service ordering assumes synchronized clocks."]}
~~~

