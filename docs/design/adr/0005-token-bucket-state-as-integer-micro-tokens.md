# ADR-0005: Token bucket state as integer micro-tokens in a hash

- Status: Accepted
- Date: 2026-10-18
- Spec: A4, A5, A9, A11, NFR-2

## Context

A4 allows fractional tokens (continuous refill, and `rate` may be fractional). Lua numbers are doubles. Storing a float token count and adding `elapsed × rate` on every check accumulates rounding error. Also, the error direction is uncontrolled, and NFR-2 allows **zero** overshoot.

Alternatives:
- **Float tokens:** simple, but drift and rounding can go either way.
- **GCRA** (store one "theoretical arrival time"): elegant and O(1), but it is a different algorithm from the token bucket the brief names, and harder for a learner to map to headers.
- **Integer micro-tokens:** the same token bucket with exact integer math.

## Decision

- `rl:{<key>}:tb` is a HASH with `tokens` (integer, 1 token = 1,000,000 micro-tokens) and `ts` (Redis time in µs of the last update).
- Refill: `tokens = min(burst × 1e6, tokens + floor(elapsed_us × rate))`. A rate in tokens/s is the same number in micro-tokens/µs, so no extra scaling is needed.
- `floor` always rounds toward **fewer** tokens, so rounding can never cause an over-allow. The loss is < 1 micro-token per check, about 0.03 tokens over a whole 60 s load test.
- A missing hash means a full bucket (A4). TTL = time until full, recomputed on each check (A11), so expiry never changes an answer.
- `min(capacity, …)` also applies a lowered `burst` after a config change, which gives A9's "kept but capped" for free.

## Consequences

- Every value stays an integer < 2^53 (max 1e11 micro-tokens), so doubles represent it exactly.
- The bound `allows ≤ burst + rate × elapsed` holds exactly, which makes the load test's NFR-2 check meaningful.
- Header math is simple integer division (`remaining = floor(tokens / 1e6)`).
