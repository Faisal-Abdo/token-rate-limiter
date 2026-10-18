# ADR-0003: Redis server time as the only clock

- Status: Accepted
- Date: 2026-10-18
- Spec: D7, NFR-5, AC-1.3, AC-6.x

## Context

Refill and window math need "now". If each service instance used its own clock, two instances with clocks 50 ms apart would compute different refills for the same bucket and could over-allow. Even with one instance, passing Go's time into the script means the time was read *before* the script ran, so concurrent requests could arrive at Redis out of time order.

## Decision

- Every script reads time with `redis.call('TIME')` (seconds + microseconds) and works in **integer microseconds**. The Go process clock is never used for limiter math.
- Big numbers are always passed back to Redis with `string.format('%.0f', x)`, because Redis's default Lua number-to-string conversion keeps only 14 significant digits and a µs timestamp has 16.
- **Testing hook:** each check script accepts `ARGV[3] = now_override_us`. Production code always sends `""`. Only the unexported `redisstore.allowAt` (used by that package's tests) sets it. This lets tests check refill math deterministically without `time.Sleep`. It is not reachable through any HTTP endpoint.
- Requires Redis ≥ 5 (effects replication, so a script may call `TIME` and then write). We pin `redis:7.4`.

## Consequences

- One clock for all instances, so v1 is distribution-ready (NFR-5) with no clock-sync work.
- Inside a script, time and state are read in the same atomic step, so time can never go backwards between two decisions on one key. The exception is the Redis host's own clock stepping back. Scripts clamp elapsed time at 0 (token bucket) or stay strict (sliding window).
- The Go monotonic clock is still used for **non-limiter** things: HTTP timeouts, the latency histogram and the load tester.
- The test hook is a small production surface. It is kept unexported, and a code-review check confirms `Allow` always passes `""`.
