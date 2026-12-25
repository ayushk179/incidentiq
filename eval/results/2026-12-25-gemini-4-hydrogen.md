### gemini-4-hydrogen, 2026-12-25 (gemini-4-hydrogen)

| Case | Source | Expected | Got (rank order) | Verdict | Origin | Evidence | Calls (HTTP) | Tokens in/out | Time (waited) | Pass |
|---|---|---|---|---|---|---|---|---|---|---|
| A | real | payment-service | payment-service HIGH | ✓ | ✓ | ✓ | 1 (2) | 1614/1164 | 32.6s (8.8s) | **pass** |
| B | real | inventory-service | error: analyze with gemini: gemini: context deadline exceeded | ✗ | ✗ | ✗ | 1 (3) | - | 180.0s (1.2s) | FAIL |
| C | real | payment-service | payment-service HIGH | ✓ | ✓ | ✓ | 1 (1) | 1621/1008 | 56.4s | **pass** |
| D | real | payment-service | payment-service HIGH | ✓ | ✓ | ✓ | 1 (2) | 1613/884 | 16.5s (7.0s) | **pass** |
| E | real | order-service | order-service HIGH | ✓ | ✓ | ✓ | 1 (2) | 1561/984 | 87.1s (8.3s) | **pass** |
| F | synthetic | payment-service | payment-service HIGH, order-service HIGH | ✓ | ✓ | ✓ | 1 (1) | 3310/2592 | 11.2s | **pass** |
| G | synthetic | inventory-service + payment-service | inventory-service HIGH, payment-service HIGH | ✓ | ✓ | ✓ | 1 (2) | 1881/1667 | 68.7s (1.3s) | **pass** |
| H | synthetic | order-service | order-service HIGH | ✓ | ✓ | ✓ | 1 (1) | 1686/1948 | 14.7s (4.7s) | **pass** |
| I | synthetic | NO_FAILURE_DETECTED | - | ✓ | ✓ | ✓ | 1 (1) | 1355/757 | 18.3s (2.0s) | **pass** |

**8/9 passed**, 8 valid on the first try, 1 errors, 9 provider calls (15 HTTP requests), 14641/11004 tokens in/out, 486s total.
