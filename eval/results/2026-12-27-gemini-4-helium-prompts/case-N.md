# Case N: what the model saw

Source: synthetic: a single generic 500 in order-service with no detail and no other lines; nothing supports a root cause  
Expected: INSUFFICIENT_EVIDENCE   
Result: FAIL

The system prompt (identical for every case) is in `system-prompt.md`.

## Call 1

### User prompt

~~~text
<incident>
title: "One failed request"
description: "A customer reported an error."
services: order-service, payment-service, inventory-service
window: 2026-12-25T11:59:00Z to 2026-12-25T12:05:00Z
</incident>

Service dependencies (caller -> services it calls):
- order-service -> payment-service, inventory-service

What was collected:
- Error-level lines found in the incident window, per service: order-service 1, payment-service 0, inventory-service 0.
- No request ID was given; 1 request(s) were followed out of 1 candidates found in error logs.
- Request "req-ord-N1": its first error (in order-service) did not occur in the hour before the window: new.
- No values needed redaction.
- Timestamps come from each service's own clock; cross-service order assumes synchronized clocks.

<evidence>
Request "req-ord-N1" (rank 1 of 1 followed):
L001 2026-12-25T12:01:35Z order-service ERROR "request failed" status=500
</evidence>
~~~

### Error

~~~text
gemini: context deadline exceeded [3 requests: timeout 120.0s, timeout 120.0s, cancelled 58.4s]
~~~

