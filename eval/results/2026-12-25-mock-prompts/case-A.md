# Case A: what the model saw

Source: real: demo scenario A captured from Loki on 2026-12-25, some fields trimmed  
Expected: ROOT_CAUSE_IDENTIFIED payment-service  
Result: **pass**

The system prompt (identical for every case) is in `system-prompt.md`.

## Call 1

### User prompt

~~~text
<incident>
title: "Checkout requests time out"
description: "Customers report checkout hangs for several seconds and then fails."
services: order-service, payment-service, inventory-service
window: 2026-12-25T11:59:00Z to 2026-12-25T12:05:00Z
</incident>

Service dependencies (caller -> services it calls):
- order-service -> payment-service, inventory-service

What was collected:
- Error-level lines found in the incident window, per service: order-service 1, payment-service 0, inventory-service 0.
- No request ID was given; 1 request(s) were followed out of 1 candidates found in error logs.
- Secrets and personal data were replaced with [REDACTED:<kind>] markers.
- Timestamps come from each service's own clock; cross-service order assumes synchronized clocks.

<evidence>
Request "req-scenario-ord-A001-125759" (rank 1 of 1 followed):
L001 2026-12-25T12:00:00Z order-service INFO "received order" order_id="ord-A001"
L002 2026-12-25T12:00:00.0018Z payment-service INFO "processing payment" order_id="ord-A001"
L003 2026-12-25T12:00:00.0019Z payment-service WARN "timeout mode active, sleeping" order_id="ord-A001"
L004 2026-12-25T12:00:05.005Z order-service ERROR "payment failed" error="payment-service unreachable: Post \"http://payment-service:8082/payment\": context deadline exceeded (Client.Timeout exceeded while awaiting headers)" order_id="ord-A001"
</evidence>
~~~

### Raw answer

~~~json
{"verdict":"ROOT_CAUSE_IDENTIFIED","summary":"Most likely root cause: payment-service did not respond in time (confidence MEDIUM), first seen in request req-scenario-ord-A001-125759 at 2026-12-25T12:00:05Z.","hypotheses":[{"rank":1,"title":"payment-service did not respond in time","originatingService":"payment-service","confidence":"MEDIUM","reasoning":"The first error of request req-scenario-ord-A001-125759 is in order-service (L004: \"payment failed: payment-service unreachable: Post \\\"http://payment-service:8082/payment\\\": context deadline exceeded (Client.Timeout exceeded while awaiting headers)\"). Its error names payment-service, a service order-service calls. payment-service logged no error for this request, but its lines show it was involved.","evidenceIds":["L004","L003"]}],"timeline":[{"logId":"L003","description":"payment-service: timeout mode active, sleeping"},{"logId":"L004","description":"order-service: payment failed: payment-service unreachable: Post \"http://payment-service:8082/payment\": context deadline exceeded (Client.Timeout exceeded while awaiting headers)"}],"affectedServices":["order-service","payment-service"],"remediation":["Check payment-service latency, saturation and dependencies at the time of the incident.","Review order-service's timeout and retry policy for calls to payment-service."],"uncertainties":["payment-service logged no error for request req-scenario-ord-A001-125759; it is implicated by order-service's error message.","Cross-service ordering assumes synchronized clocks."]}
~~~

