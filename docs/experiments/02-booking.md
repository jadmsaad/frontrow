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

_To come._
