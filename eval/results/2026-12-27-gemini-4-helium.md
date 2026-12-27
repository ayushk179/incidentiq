### gemini-4-helium, 2026-12-27 (gemini-4-helium)

| Case | Source | Expected | Got (rank order) | Verdict | Origin | Evidence | Confidence | Calls (HTTP) | Tokens in/out | Time (waited) | Pass |
|---|---|---|---|---|---|---|---|---|---|---|---|
| F | synthetic | payment-service | payment-service HIGH, order-service MEDIUM | ✓ | ✓ | ✓ | - | 1 (1) | 3424/3913 | 50.1s | **pass** |
| I | synthetic | NO_FAILURE_DETECTED | - | ✓ | ✓ | ✓ | - | 1 (1) | 1371/1388 | 31.6s | **pass** |
| J | synthetic | payment-service | payment-service HIGH | ✓ | ✓ | ✓ | - | 1 (1) | 4158/3951 | 79.9s | **pass** |
| M | synthetic | payment-service HIGH | payment-service HIGH | ✓ | ✓ | ✓ | ✓ | 1 (3) http_503×2 | 2251/2800 | 84.6s (12.1s) | **pass** |
| N | synthetic | INSUFFICIENT_EVIDENCE | error: analyze with gemini: gemini: context deadline exceeded [3 re… | ✗ | ✗ | ✗ | - | 1 (3) timeout×2, cancelled | - | 300.0s (1.6s) | FAIL |
| O | synthetic | payment-service HIGH | payment-service HIGH, inventory-service HIGH | ✓ | ✓ | ✓ | ✓ | 1 (1) | 2216/5173 | 60.2s | **pass** |
| P | synthetic | payment-service HIGH | payment-service HIGH | ✓ | ✓ | ✓ | ✓ | 1 (1) | 3050/3989 | 44.4s | **pass** |

**6/7 passed**, 6 valid on the first try, 1 errors, 7 provider calls (11 HTTP requests), 16470/21214 tokens in/out, 651s total.
Confidence as expected in **3/3** answered cases that set one (not part of pass).
