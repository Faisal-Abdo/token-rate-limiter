# ADR-0004: Return 503 on Redis failure, with no retries

- Status: Accepted
- Date: 2026-10-18
- Spec: D2, A6, A13, AC-7.1 to AC-7.3, NFR-4, NFR-7

## Context

When Redis is down or slow, the service can't know the real state. It could:
- **fail open** (ALLOW): unsafe, because a Redis outage removes all limits,
- **fail closed** (DENY): an outage of the limiter becomes an outage of every caller,
- **fall back to an in-memory limiter**: answers diverge from Redis and break AC-4.3,
- **report the failure** (503) and let the caller choose. D2 picks this.

The open details are what counts as "failure", how long to wait, and whether to retry.

## Decision

- **Every** error from Redis on a request path maps to `ratelimit.ErrStoreUnavailable` → HTTP **503** `{"error":"store_unavailable",...}`. This covers connection refused, timeout, `LOADING`, `READONLY`, and script errors. No `X-RateLimit-*` headers are sent (A6). From the caller's point of view, all of these mean "no decision available". The log line carries the real error.
- Each Redis call has its own `context.WithTimeout` of `RL_REDIS_TIMEOUT` (50 ms). go-redis dial, read, write and pool timeouts use the same value, and `ContextTimeoutEnabled` is on.
- **No retries:** go-redis `MaxRetries: -1`. (In v9, `0` means the default of 3.) A retry would exceed the 50 ms budget, and retrying a consuming script whose reply was lost would spend a second token.
- Admin endpoints and `/healthz` use the same mapping (AC-3.5).
- The service starts and keeps running while Redis is down. go-redis reconnects on demand, so normal answers resume when Redis returns (AC-7.2).
- Non-Redis bugs (recovered panic, an unparseable stored config) are **500** `internal_error`, so they are not mistaken for an outage.

## Consequences

- The service never silently allows or denies. Callers must handle 503 and choose fail-open or fail-closed themselves. API docs must say this.
- Worst case, a check takes about 100 ms before its 503 (2 calls × 50 ms).
- A few requests right after Redis recovers may still get 503 from stale pooled connections. That is acceptable.
- 503s are counted (`ratelimiter_http_errors_total{code="503"}`, `ratelimiter_redis_errors_total`) and logged at ERROR (AC-7.3).
