# Experiment 02: the booking flow under an on-sale spike

Epic 2, T4. How does reserve-then-confirm (ADR 11) and the seat map (ADR 12) behave when many buyers chase few seats at once, and does any buyer get told something untrue?

Run it with `make loadtest SCENARIO=<name>`; see [loadtest/run.sh](../../loadtest/run.sh).

## Method and limits

```
k6 (Mac) ─► nginx (1 s cache, CDN stand-in) ─► booking-api ─► Redis + Postgres
                                                     │
loadverify ◄── k6 outcomes + Postgres + Redis ◄──────┘   after holds expire
```

- **One laptop:** MacBook Air M2, 8 GB. k6 and the whole system share 8 cores, so results show behaviour (correctness, what saturates first), not capacity.
- **Scaled to fit:** a 2,000-seat venue (20k on AWS), 25 buyers per seat (50,000), arrivals peaking at 200 buyers/s. k6's `dropped_iterations` shows when the laptop couldn't keep up.
- **Compressed time:** holds last 45 s plus 10 s grace (production: 10 min plus 1 min); buyers take 3–15 s to pay.
- **Fresh environment per run:** new containers, migrations, and seed every time.
- **Open model:** buyers arrive at a set rate whatever the system does, so overload builds a queue instead of hiding.
- **Full-scale runs** repeat on AWS in Epic 5, with the same script.

### Scenarios

| Scenario | Arrivals | Seat choice |
|---|---|---|
| `one-seat` | 1,000 at the same instant | all the same seat |
| `uniform` | 0 → 200/s in 5 s, held until 50k | any free seat |
| `skewed` | as `uniform` | 70% try the hot 10% (top price tier) first |
| `ramp` | 0 → 200/s over 3 min | as `skewed` |

Each buyer polls the seat map, picks a free seat, and reserves it. On a 409 it waits 1 s and tries again, up to 3 times. With a hold, 20% abandon; the rest pay, then confirm.

## Predictions

Written before any full-scale run. Claude made them at the user's request, after seeing only a 400-buyer smoke run (p95 ≈ 8 ms).

| # | Question | Prediction | Reasoning |
|---|---|---|---|
| 1 | `one-seat`: bookings | exactly 1 | `SET NX` in Redis, then `UNIQUE (seat_id)` |
| 2 | `skewed`: seat map shows sold out | ~15 s | 2,000 holds ≈ the first ~2,000 arrivals |
| 2b | `skewed`: all 2,000 actually booked | ~3–4 min, maybe never | abandoned holds return in 55 s waves: 400 → 80 → 16… |
| 3 | `skewed`: p95 reserve latency | ~30 ms | ~10× the smoke load, plus Docker networking |
| 4 | buyers who get a seat | ~2,000 of 50k (4%) | seats, not speed, are the limit |
| 5 | `skewed` vs `uniform`: 409 conflicts | `skewed` has more | 70% of buyers fight over 200 hot seats |
| 6 | `ramp` vs spike: p95 | `ramp` slightly better | smaller burst, but 200/s isn't near the limit |
| 7 | what saturates first | nothing; if anything, the laptop | Redis handles 100k+ ops/s; only ~2,000 confirms reach Postgres |
| 8 | seats confirmed to 2+ buyers | 0 | the design's guarantee |

## Results

Run on 2026-12-12. Raw summaries are in [02-booking/runs](02-booking/runs/).

| | `one-seat` | `uniform` | `skewed` | `ramp` |
|---|---|---|---|---|
| **seats confirmed to 2+ buyers** | **0** | **0** | **0** | **0** |
| booked | 1 | 1,999 | 2,000 | 2,000 |
| got a hold / abandoned | 1 / 0 | 2,484 / 485 | 2,499 / 499 | 2,502 / 502 |
| 409 conflicts | 999 | 26,644 | 26,505 | 49,241 |
| gave up after 3 tries | — | 7,696 | 7,320 | 13,551 |
| saw the map sold out | — | 39,915 | 40,274 | 33,944 |
| reserve p95 / p99 (ms) | 254 / 366 ¹ | 46 / 197 | 109 / 347 | 79 / 263 |
| confirm p95 / p99 (ms) | — | 24 / 168 | 35 / 258 | 47 / 138 |
| availability p95 / p99 (ms) | — | 31 / 620 | 51 / 204 | 48 / 174 |
| availability cache hits | — | 99.2% | 99.1% | 99.0% |
| DB pool waits / acquires | 1 / 13 | 9 / 2,458 | 10 / 2,447 | 5 / 2,596 |
| dropped arrivals | 0 | 0 | 2 ² | 0 |

¹ All requests, since `one-seat` has 1,000 reserves arriving in the same second.
² 2 of 50,000: k6 needed 1,502 workers and had 1,500 ready.

`loadverify` passed every run: every "confirmed" matched a booking, no booking went unreported, and the seat map matched Postgres.

## Predicted vs actual

| # | Prediction | Actual | |
|---|---|---|---|
| 1 | `one-seat`: exactly 1 booking | 1 | ✅ |
| 2 | `skewed`: map sold out at ~15 s | not measured (the summary has no timeline) | — |
| 2b | all 2,000 booked in ~3–4 min, maybe never | all 2,000 booked within the run | ✅ |
| 3 | `skewed`: reserve p95 ~30 ms | 109 ms | ✗ |
| 4 | ~2,000 of 50k get a seat | 2,000 | ✅ |
| 5 | `skewed` has more 409s than `uniform` | about the same (26.5k vs 26.6k) | ✗ |
| 6 | `ramp` p95 slightly better than the spike | 79 vs 109 ms | ✅ |
| 7 | nothing saturates | no errors, ≤10 pool waits per run | ✅ |
| 8 | 0 seats confirmed to 2+ buyers | 0 | ✅ |

## Findings

- **Correct under contention.** 1,000 simultaneous buyers for one seat produced exactly one booking, and 50,000 buyers for 2,000 seats produced no double-sale, no false "confirmed", and a seat map that matched Postgres.
- **Postgres stays out of the spike.** Only confirms reach it: about 2,500 connection acquires per run, almost none waiting.
- **The cache absorbs the seat map.** 99% of availability polls never reached booking-api.
- **Contention cost is in the sell-out, not the hot seats.** The 200 hot seats go in seconds; after that, skewed buyers fall back to the rest, so `skewed` and `uniform` see the same conflicts. Reserve latency is still higher under `skewed` (p95 109 vs 46 ms).
- **A slow ramp means more retries.** `ramp` stretches the sell-out over a longer window with buyers still arriving, nearly doubling conflicts and give-ups (49k vs 26.5k), at lower latency.
- **Not measured:** time to sell out. A timeline (k6 time-series output or Prometheus) comes with Epic 10.

## Next

- Repeat on AWS in Epic 5 with the 20k-seat venue and production-sized hold times.
