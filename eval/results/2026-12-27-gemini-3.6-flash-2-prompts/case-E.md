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
- Request "req-scenario-ord-E001-124841": its first error (in order-service) did not occur in the hour before the window: new.
- No values needed redaction.
- Timestamps come from each service's own clock; cross-service order assumes synchronized clocks.

<evidence>
Request "req-scenario-ord-E001-124841" (rank 1 of 1 followed):
L001 2026-12-25T12:00:00Z order-service INFO "received order" amount=74.99 item="tablet" order_id="ord-E001"
L002 2026-12-25T12:00:00.000047Z order-service ERROR "triggering panic for scenario E" order_id="ord-E001"
Errors outside the followed requests:
L003 2026-12-25T12:00:00.000064Z order-service ERROR "panic recovered" panic="scenario E: intentional panic for order ord-E001"
</evidence>
~~~

### Raw answer

~~~json
{"verdict":"ROOT_CAUSE_IDENTIFIED","summary":"order-service encountered an explicit panic ('scenario E') while processing order ord-E001, leading to 500 errors. No downstream payment or inventory calls were recorded before the panic occurred.","hypotheses":[{"rank":1,"title":"Intentional or test panic triggered in order-service","originatingService":"order-service","confidence":"HIGH","reasoning":"order-service directly logged an explicit panic trigger 'triggering panic for scenario E' while handling order ord-E001 (L001, L002), which was then recovered by the panic handler (L003), causing HTTP 500 responses.","evidenceIds":["L001","L002","L003"]}],"timeline":[{"logId":"L001","description":"order-service received order ord-E001 for item tablet (amount 74.99)"},{"logId":"L002","description":"order-service logged ERROR triggering panic for scenario E for order ord-E001"},{"logId":"L003","description":"order-service recovered from intentional panic scenario E"}],"affectedServices":["order-service"],"remediation":["Inspect and remove scenario E test/simulation code or feature flags from order-service in production.","Ensure error handling gracefully manages unexpected panics without returning unhandled 500 errors where possible."],"uncertainties":["No logs from payment-service or inventory-service were present for this request, likely because order-service failed before calling downstream services."]}
~~~

