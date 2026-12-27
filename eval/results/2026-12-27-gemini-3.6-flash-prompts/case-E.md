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
{"verdict":"ROOT_CAUSE_IDENTIFIED","summary":"The order-service threw an intentional panic during the processing of order ord-E001 due to scenario E fault-injection or test code. The panic was caught by recovery middleware, resulting in a 500 error response to the client.","hypotheses":[{"rank":1,"title":"Intentional panic triggered in order-service (Scenario E)","originatingService":"order-service","confidence":"HIGH","reasoning":"Log L002 shows order-service explicitly triggering an intentional panic for scenario E during processing of order ord-E001, which was caught by panic recovery in L003.","evidenceIds":["L002","L003"]}],"timeline":[{"logId":"L001","description":"order-service received order ord-E001 for tablet ($74.99)"},{"logId":"L002","description":"order-service triggered intentional panic for scenario E"},{"logId":"L003","description":"order-service panic handler recovered from scenario E panic"}],"affectedServices":["order-service"],"remediation":["Identify and remove scenario E fault-injection logic or test flags from order-service in production.","Ensure test scenarios and chaos engineering triggers are disabled outside staging environments."],"uncertainties":["Only one error request sample was followed during the incident window.","No trace details were available for payment-service or inventory-service beyond error count of 0."]}
~~~

