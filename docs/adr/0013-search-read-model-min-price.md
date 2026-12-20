# 13. Search filters on a copy of the minimum price, kept in event-api

Date: 2026-12-19 · Status: Accepted · AI 1

## Context

Natural-language search (AI 1, [scope](../ai/search-scope.md)) runs in event-api and must filter by price: "jazz this weekend under $50". Prices belong to booking: they are per seat, in `booking.seats.price_cents`, and can change at any time (ADR 12). The price actually charged is read from booking's Postgres at checkout.

Event-api can't read booking's schema (ADR 3). Search has a latency budget of p50 ≤ 1 s, almost all of it spent on the model call, so the SQL side must stay at a few milliseconds.

## Decision

`events.min_price_cents` holds a copy of the lowest seat price for the event. It is a read model: booking stays the owner, and the copy is display and filter data only. Until something syncs it, the dev seed writes both the seats and the copy. Epic 8 replaces the column with a search index fed by the services that own the data.

The minimum is taken over all seats, not only the available ones, until the planned fix below.

Rejected:

- **Ask booking-api at search time.** One more network hop on every search, and search would slow down or fail exactly when booking is busiest, during an on-sale.
- **An organizer-set "from $X" price on the event.** A second source of truth that can disagree with the seats.
- **A view or grant across schemas.** It breaks ADR 3's ownership boundary.

## Consequences

- \+ A price filter is one indexed column in the same query as the date and category filters.
- \+ Booking can change how it prices seats without event-api noticing, as long as it publishes the new minimum.
- − The copy can be stale. Search may show "from $40" when the cheapest seat is now $45. Checkout always charges the real price.
- − "From $40" may refer to a seat that's already sold, since the minimum ignores availability.
- − Outside the seed, nothing updates the copy yet. Dynamic pricing needs a "price changed" message before it ships.

Planned fix, once a sync path exists (Epic 8 at the latest): a periodic batch, every 30–60 s, in which booking computes the lowest *available* price per event from the sold bitmap and prices it already keeps in Redis (ADR 12) and sends it to event-api. The search label stays approximate, with staleness bounded by the batch interval. The event page's seat map (about 1 s fresh) is the truth for display, and checkout's price is the truth for payment.

**Reopen if:** search needs more booking data than a price (availability, for example), which would bring the Epic 8 index forward, or stale prices turn out to mislead buyers often enough to matter.
