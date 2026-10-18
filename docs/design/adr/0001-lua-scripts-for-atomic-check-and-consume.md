# ADR-0001: Lua scripts for atomic check-and-consume

- Status: Accepted
- Date: 2026-10-18
- Spec: AC-5.1, AC-5.2, AC-4.3, NFR-5; brief req 4

## Context

A check must read state, refill, decide and write state. If two requests for the same key each read "1 token left" before either writes, both get ALLOW. That is a double-spend. The service must stay correct with many concurrent requests on one key, and it must not depend on in-process state, so that a second instance would also be correct later (NFR-5).

Options considered:

| Option | Problem |
|---|---|
| Go `sync.Mutex` per key | Only protects one process. Breaks with two instances. Also keeps state in memory (violates AC-4.3). |
| `WATCH` / `MULTI` / `EXEC` (optimistic) | Correct, but under contention on a hot key most transactions abort and retry. Needs a retry loop and gives poor tail latency at 500 RPS on one key. |
| Redis lock (`SET NX PX`) around read/write | Three or more round-trips, lock-expiry edge cases, and more ways to fail. |
| **Lua script (`EVALSHA`)** | Redis runs the script to completion with no other command in between. One round-trip, no retries, no locks. |

## Decision

Every check-and-consume is a single Lua script: `token_bucket.lua` or `sliding_window.lua`. Admin writes that must touch several keys together (`admin_put.lua`, `admin_delete.lua`) are scripts too. Scripts are embedded in the Go binary and run with go-redis `Script.Run` (EVALSHA, falling back to EVAL on `NOSCRIPT`).

The **config lookup is a separate `HGETALL`** before the script, not part of it. This keeps each script about one algorithm and readable on its own, as the spec asks for clarity.

## Consequences

- Double-spend is impossible: the decision and the write are one atomic step. This holds across any number of service instances using the same Redis.
- Each check costs 2 round-trips (config + script). That is well under 1 ms locally, far inside the 10 ms p99 budget.
- A check that races an admin PUT may use the config from just before the PUT. That is the same as the check arriving slightly earlier, so it is acceptable. A mode switch during the race is cleaned up because each check script deletes the other mode's state key.
- Scripts block Redis while they run, so they must stay O(log N) and short. Both are (`HMGET`/`HSET`, or `ZREMRANGEBYSCORE`/`ZCARD`/`ZRANGE`/`ZADD`).
- Lua has gotchas we must handle: doubles only, and number-to-string conversion with 14 significant digits (see design §4).
- For Redis Cluster later, every key a script touches must be in one slot. Our key schema guarantees this with hash tags (ADR-0006).
