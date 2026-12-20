# AI 1: natural-language event search, scope

The one-page scope for plain-text search in `event-api`: the problem, the targets as numbers, and the risk to test first. Targets are first drafts; the "Measured" column fills in after the model matrix, and "Now" records what each target became. Which models and libraries meet these targets is a decision, recorded separately once the matrix has run.

## Summary

- **Problem:** finding a suitable event takes many steps (set dates, pick a genre, fill in filters, sift through results), and each step loses buyers.
- **Approach:** one step. The buyer describes what they want in plain text; the backend splits it into hard filters (facts) and a vibe (mood), filters in SQL, and ranks by vibe.
- **Primary metric:** searches that lead to a confirmed order in the same session.
- **Scariest question:** can a small, fast model produce correct filters at p50 ≤ 1 s and ≤ $0.001 per search with zero invented filters, and does vibe ranking clearly beat a keyword baseline?

## Who and what hurts

```
knows the event   "<artist> Dec 20"             keyword search already works
knows the mood    "low key date this weekend"   ← our user: intent, no specific event
```

Today that user sets dates, guesses a genre, and reads through every result. The test set is mostly mood-style queries, plus a few exact ones to check they don't get worse.

## Does AI make sense?

```
query  "low key"       event  "Candlelit acoustic set, small room"
keyword search   0 shared words  → miss    (vocabulary mismatch)
embeddings       close in meaning → hit
```

Two separate jobs:

| Job | Tool | Example |
|---|---|---|
| Parsing | small LLM, structured output | "this weekend under $50" → `{from, to, max_price}` |
| Meaning | embedding model | "low key" ≈ "candlelit, small room" |

Without AI, buyers pick the genre and description fields themselves, which is the friction we're removing.

## Input → output

```
GET /events/search?q=low key date this weekend under $50
        │
        ├─► LLM ──────► { from: Sat, to: Sun, max_price: 5000, category: null,
        │                 vibe: "low key, intimate, date", backup_keywords: [...] }
        │               validated in code (dates, enums, prices ≥ 0)
        │
        ├─► embed raw query ─► vector          (in parallel with the LLM call)
        │
        ▼
SQL WHERE <filters>  ORDER BY embedding <=> vector  LIMIT 20
        │
        ▼
real events only: the model shapes the query, it never produces events
```

Data the `events` table needs first: `description`, `category`, `city`, `min_price_cents` (a copy, [ADR 13](../adr/0013-search-read-model-min-price.md)), and an `embedding` column (pgvector). Events are embedded when written, not at search time.

## Constraints

| Constraint | First-draft target | Measured | Now |
|---|---|---|---|
| Latency | p50 ≤ 1 s, p95 ≤ 2 s; hard timeout 2 s → fallback | | |
| Cost | ≤ $0.001 per search (LLM + embedding) | | |
| Quality | zero invented filters; other pass lines set in the MVP proposal, before the matrix runs | | |
| Privacy | providers that don't train on API data; logs keep the query, not the user ID | | |
| Availability | never an error; degrade (see R4–R5) | | |
| Throughput | provider rate limits cover ~120 searches/s at an on-sale peak | | |

Why these numbers:

- **Latency:** past ~1 s a search box feels like waiting. p95 because averages hide the slow tail. The timeout makes p95 a guarantee: worst case ≈ 2 s plus a fast SQL fallback.
- **Cost:** 1M searches/day × $0.001 = $1,000/day. A small model at ~1k tokens in and ~100 out lands around $0.0002–0.001.
- **Invented filters:** the worst failure, because a filter nobody asked for silently hides good events. Code catches invalid values ("Mars"); only model choice catches plausible ones (an added `max_price`). Counted separately from wrong or missed filters.
- **Throughput:** 1M/day ≈ 12/s on average, ~10× at an on-sale peak. Rate limits may bind before cost does; caching repeated queries helps.

## Success metrics

| Level | Metric | Measured where |
|---|---|---|
| User | search → confirmed order in the same session (reserve as a leading signal) | production, via A/B test; not measurable without real users |
| Technical | filters: exact match per field, invented filters; vibe: recall@5, MRR, LLM-judge relevance (0–3) | offline test set |
| System | p50/p95 latency, cost per search, fallback rate, error rate | test set runs, then logs |

## Requirements

- **R1** Given "jazz this weekend under $50", when searched, then every result is music, on Saturday or Sunday, with a minimum price ≤ $50, and jazz events rank first (jazz is a vibe term, not a category).
- **R2** Given "low key date night", when searched, then no hard filters are invented, and results are ranked by vibe (e.g. a book reading, local stand-up, an aquarium, a museum, a crafting or painting lesson).
- **R3** Given "jazz on Mars for $1", when searched, then the unknown place is dropped by validation; if the remaining filters match nothing, they are relaxed and the response says there was no exact match.
- **R4** Given the embedding provider is down, when searched, then results use the filters plus the LLM's backup keywords.
- **R5** Given the LLM provider is down or slower than 2 s, when searched, then the response is popular upcoming events with a notice, never an error.

## Business case

Illustrative numbers, to check against real data:

```
1M searches/day × 2% → order = 20,000 orders/day, ~$20 margin each
run cost  $1,000/day ÷ $20 = 50 extra orders/day = +0.25% relative lift
dev cost  ~2 engineers × 3 months ≈ $150k ≈ 5 months of that lift
```

- **Proof:** A/B test on the primary metric; ship if the lift clears break-even.
- **Cost levers:** route short exact queries straight to keyword search, and cache repeated queries.
- **Strongest argument:** seats are perishable. Vibe search surfaces long-tail events that filter search rarely shows.

## Scope

In v1: single-turn plain-text search, filters plus vibe ranking, the fallbacks in R3–R5.

Later:

- **Follow-ups** ("narrow it to hip-hop, under $150"): multi-turn.
- **Personalization** from the buyer's history.
- **Inventory exposed to external assistants:** an MCP server whose `search_events` tool calls the same `search(filters)` core. The assistant's LLM parses the query and pays for the tokens; we keep vibe ranking, validation, and checkout.

```
built in (v1)   buyer ─► our box ─► OUR LLM ─┐
                                             ├─► search(filters) ─► Postgres
MCP (later)     buyer ─► assistant LLM ─► MCP┘
```

Out: seat-level asks ("good view"), which need seat-quality data.

## Evaluation plan

- **Catalog:** ~200 generated events with descriptions, designed for coverage (category × vibe × price band × day part; see [AI1-01](changes/01-catalog.md)), with some terse, promotional, or incomplete descriptions for realism. Doubles as seed data.
- **Filters test:** labelled queries with the filters each should produce, a fixed "today", scored per field; invented filters counted separately.
- **Vibe test:** generated known-item queries (paraphrased, not reusing the description's words), scored by recall@5 and MRR; an LLM judge grades the top 5 against a rubric, checked against 20 human-graded queries.
- **Baseline:** the same queries through keyword search, to show vibe ranking earns its cost.
- **Matrix:** 2–3 models per job through one gateway, logging tokens, cost, and latency per call. Embedding the raw query is compared with embedding the extracted vibe.
- **Spend:** prepaid credits with auto-reload off and a per-key limit; tests and load tests use a fake LLM.
