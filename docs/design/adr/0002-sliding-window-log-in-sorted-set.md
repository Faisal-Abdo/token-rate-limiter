# ADR-0002: Sliding-window log in a Redis sorted set

- Status: Accepted
- Date: 2026-10-18
- Spec: D3, A3, AC-6.1 to AC-6.5, NFR-2

## Context

D3 already chooses an exact sliding window **log**. This ADR records how it is stored and the details the spec left open: the window boundary, duplicate timestamps, which requests are logged, and TTL.

Alternatives, for the record:
- **Fixed window counter:** allows up to 2x the limit across a window edge, which fails AC-6.3.
- **Sliding window counter** (weighted average of two fixed windows): O(1) memory, but it is an approximation and can overshoot, while NFR-2 demands zero overshoot.
- **List of timestamps:** trimming old entries is fine, but there is no cheap "count in range" and no ordering guarantee if we bump scores.

## Decision

- Key `rl:{<key>}:sw` is a **ZSET**. Each **allowed** request adds one entry: score = member = decision time in µs (Redis `TIME`).
- Window length = `ceil(burst × 1,000,000 / rate)` µs (A3, rounded up so it is never looser). Limit = `burst`.
- An entry at time `e` counts while `now < e + window`. Each check first runs `ZREMRANGEBYSCORE key -inf (now - window)`, then `ZCARD`.
- **DENY is not logged** (AC-6.4), so denied traffic can't extend a block.
- **Unique, increasing scores:** if the newest entry's score is ≥ now, the new score is newest + 1 µs. A ZSET can't hold the same member twice, so two allows in the same µs would otherwise collapse into one entry and cause an over-allow. The bump only makes the entry stay a µs longer, which is stricter.
- TTL = time until the newest entry leaves the window, recomputed on every check.
- `Retry-After` = time until entry at index `count − limit` (normally the oldest) leaves the window. `Reset` = time until the newest one leaves.

## Consequences

- Exact: no window of length `window` ever holds more than `limit` allows (AC-6.3, NFR-2).
- Memory per key is O(limit), up to 100,000 entries (a few MB) for the largest config. D3 accepts this.
- Each check is O(log N + removed). Fine at our sizes.
- If the Redis host clock steps backwards, existing entries look like they are in the future and the key stays stricter until real time catches up. This is never looser. Accepted (design §8.2 R6).
