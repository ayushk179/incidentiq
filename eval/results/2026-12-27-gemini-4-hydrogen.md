### gemini-4-hydrogen, 2026-12-27 (gemini-4-hydrogen)

| Case | Source | Expected | Got (rank order) | Verdict | Origin | Evidence | Confidence | Calls (HTTP) | Tokens in/out | Time (waited) | Pass |
|---|---|---|---|---|---|---|---|---|---|---|---|
| F | synthetic | payment-service | payment-service HIGH, order-service HIGH | ✓ | ✓ | ✓ | - | 1 (1) | 3424/1838 | 9.5s | **pass** |
| I | synthetic | NO_FAILURE_DETECTED | - | ✓ | ✓ | ✓ | - | 1 (1) | 1371/906 | 7.2s (2.5s) | **pass** |
| J | synthetic | payment-service | payment-service HIGH, inventory-service LOW | ✓ | ✓ | ✓ | - | 1 (1) | 4158/2262 | 16.4s (7.3s) | **pass** |
| M | synthetic | payment-service HIGH | payment-service HIGH | ✓ | ✓ | ✓ | ✓ | 1 (1) | 2251/1021 | 8.5s (3.0s) | **pass** |
| N | synthetic | INSUFFICIENT_EVIDENCE | order-service LOW | ✓ | ✓ | ✓ | - | 1 (1) | 1453/2092 | 17.1s (6.5s) | **pass** |
| O | synthetic | payment-service HIGH | payment-service HIGH, inventory-service HIGH | ✓ | ✓ | ✓ | ✓ | 1 (1) | 2216/2640 | 14.1s (1.4s) | **pass** |
| P | synthetic | payment-service HIGH | payment-service HIGH | ✓ | ✓ | ✓ | ✓ | 1 (1) | 3050/1445 | 6.6s | **pass** |

**7/7 passed**, 7 valid on the first try, 0 errors, 7 provider calls (7 HTTP requests), 17923/12204 tokens in/out, 79s total.
Confidence as expected in **3/3** answered cases that set one (not part of pass).
