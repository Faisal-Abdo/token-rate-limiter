# Requirements: Token Bucket Rate Limiter Service (v1)

> Source: `docs/project-brief.md`. Stack: Go + Redis (Lua scripts for atomicity), Redis runs locally via Docker.
> Status: Ready for architecture. Next step: hand off to `architect`.

## 1. Goal

Build a standalone HTTP service that other services call to ask "may client X make a request right now?" It answers ALLOW or DENY using a token bucket, or a sliding window if that client is configured for it. It stores all state in Redis, so answers stay correct when many requests arrive at once and when the service restarts.

## 2. Actors

| Actor | What they do |
|---|---|
| **Calling service** (API client) | Sends `POST /v1/check` for each incoming request and acts on ALLOW/DENY/503. |
| **Operator** (admin, on the same machine) | Creates, reads, updates and deletes per-client limits through the admin API on localhost. |
| **Redis** (backing store) | Holds client configs and limiter state. Provides the clock (`TIME`) and atomicity (Lua). |
| **Load tester** (developer) | Runs the load test that proves correctness and performance. |

## 3. Decisions (already made)

| # | Decision |
|---|---|
| D1 | **Admin security:** the admin API binds to `127.0.0.1` on a separate port from the public check API. It has no authentication in v1. |
| D2 | **Redis unavailable:** `/v1/check` returns **503 Service Unavailable** with a JSON error body. It never returns ALLOW or DENY in this case. The caller decides whether to fail open or fail closed. The service never silently allows. |
| D3 | **Sliding-window mode** is a sliding window **log**: a Redis sorted set of request timestamps. It is exact. Memory per key grows with the limit, which is acceptable for v1. |
| D4 | **Check API:** `POST /v1/check` with body `{"key": "<client-key>"}`. Returns HTTP 200 for ALLOW and 429 for DENY. The body includes a `decision` field. `X-RateLimit-Limit`, `X-RateLimit-Remaining` and `X-RateLimit-Reset` are sent on every decision response, plus `Retry-After` on DENY. Keys with no config use a server-wide **default limit** from config (e.g. 10 rps, burst 20). Unknown keys are not denied. |
| D5 | **Per-client config** is set through the admin API: `rate` (requests/sec), `burst`, `mode` (`token_bucket` \| `sliding_window`). Config is persisted in Redis, so it survives restarts. |
| D6 | **Load-test pass criteria:** see NFR-1 to NFR-4. |
| D7 | **Clock:** all time comes from Redis server time (`TIME` inside Lua), never the Go process clock. |

## 4. Assumptions (minor points resolved by the analyst; change them if you disagree)

| # | Assumption |
|---|---|
| A1 | **Ports:** public check API on `0.0.0.0:8080`, admin API on `127.0.0.1:8081`. Both can be changed in config. |
| A2 | **Cost:** each check uses exactly 1 token (or 1 window slot). Variable cost is out of scope. |
| A3 | **Sliding-window size (decided):** limit per window = `burst`, and window length = `burst / rate` seconds. Example: `rate=10, burst=20` allows 20 requests in any 2 s window. Both modes then have the same long-run rate (`rate`/s) and the same peak (`burst`), so switching `mode` changes only the algorithm, not how generous the limit is. No extra config field is needed. |
| A4 | **Token bucket meaning:** capacity = `burst`, refill = `rate` tokens/sec, continuous (fractional tokens are allowed internally). A new bucket starts full. |
| A5 | **Header meanings** (all integers): |
|    | - `X-RateLimit-Limit`: `burst` (token bucket) or the window limit (sliding). |
|    | - `X-RateLimit-Remaining`: whole tokens/slots left **after** this request, rounded down, minimum 0. |
|    | - `X-RateLimit-Reset`: seconds until the bucket or window is **fully** replenished, rounded up. Value is 0 when already full. |
|    | - `Retry-After` (DENY only): seconds until the next request would be allowed, rounded up, minimum 1. |
| A6 | **Responses without a decision:** 400 (bad request) and 503 (Redis down) responses do **not** include `X-RateLimit-*` headers, because no decision was made. "Every response" in the brief is read as "every ALLOW/DENY response". |
| A7 | **Key rules:** `key` is a non-empty UTF-8 string, at most 256 bytes. Anything else returns 400. Keys are case-sensitive. |
| A8 | **Config validation:** `rate` is a number > 0 and ≤ 100,000. `burst` is an integer ≥ 1 and ≤ 100,000. `mode` is one of the two allowed values. Invalid input returns 400 with a message naming the bad field. |
| A9 | **Config changes** apply to the next check for that key. If the **mode** changes, the old state for that key is discarded and the new limiter starts fresh (full). If only `rate`/`burst` change in token bucket mode, the current token count is kept but capped at the new `burst`. |
| A10 | **Deleting a client config** makes the key fall back to the default limit. Its existing limiter state is discarded. |
| A11 | **State cleanup:** limiter state keys get a Redis TTL so idle keys expire. Token bucket: time to refill fully. Sliding: window length. Config keys have no TTL. |
| A12 | **Redis persistence:** "survives a restart" means a restart of the **limiter service**. Redis in Docker runs with AOF (`appendfsync everysec`), so a Redis restart may lose up to about 1 second of state. That is acceptable. |
| A13 | **Redis timeout:** each Redis call has a timeout of 50 ms (configurable). A timeout is treated the same as Redis being down (503). |
| A14 | **Default limit** is `rate=10, burst=20, mode=token_bucket`, set in the service config file or environment. Changing it requires a service restart. |

## 5. User stories and acceptance criteria

### US-1: Check a request (token bucket), covers brief req 1
*As a calling service, I want to ask whether a client key may proceed, so that I can enforce limits without implementing them myself.*

- **AC-1.1** Given key `alice` is configured `rate=5, burst=5, mode=token_bucket` and has a full bucket, when 5 checks arrive at the same instant, then all 5 return **200** with `"decision":"ALLOW"`, and the 5th has `X-RateLimit-Remaining: 0`.
- **AC-1.2** Given `alice` has 0 tokens, when a check arrives, then it returns **429** with `"decision":"DENY"`, `X-RateLimit-Remaining: 0` and `Retry-After: 1`.
- **AC-1.3** Given `alice` had 0 tokens, when 1 second passes with no requests, then the next 5 checks are allowed and the 6th is denied.
- **AC-1.4** Given any ALLOW or DENY response, then it includes `X-RateLimit-Limit`, `X-RateLimit-Remaining` and `X-RateLimit-Reset`, with values matching A5.
- **AC-1.5** Given a body with a missing, empty or over-long `key`, or invalid JSON, when the check is sent, then it returns **400** with a JSON error and no limiter state changes.

Response body shape (all fields always present on 200/429):
```json
{ "decision": "ALLOW", "key": "alice", "limit": 5, "remaining": 4, "reset_seconds": 1 }
```
Error body shape (400/503):
```json
{ "error": "store_unavailable", "message": "rate limit store is unavailable" }
```

### US-2: Default limit for unknown keys, covers D4
- **AC-2.1** Given key `bob` has no config and the default is `rate=10, burst=20`, when 21 checks arrive at the same instant, then 20 are ALLOW and 1 is DENY, and `X-RateLimit-Limit: 20`.
- **AC-2.2** Given `bob` later gets a config through the admin API, then later checks use the new config (A9).

### US-3: Manage per-client limits, covers brief req 2 and D1, D5
*As an operator, I want to set limits per client, so that different clients get different quotas.*

Endpoints (admin port only):

| Method & path | Purpose | Success |
|---|---|---|
| `PUT /admin/v1/clients/{key}` | Create or replace config. Body: `{"rate":5,"burst":10,"mode":"token_bucket"}` | 200 with the stored config |
| `GET /admin/v1/clients/{key}` | Read config | 200, or 404 if not configured |
| `GET /admin/v1/clients` | List all configured clients | 200 |
| `DELETE /admin/v1/clients/{key}` | Remove config (falls back to default) | 204, or 404 if not configured |

- **AC-3.1** Given a valid PUT, when it succeeds, then a GET returns the same config, and the next check for that key enforces it.
- **AC-3.2** Given a PUT with `rate=0`, `burst=0`, a non-integer `burst` or `mode="foo"`, then it returns **400** naming the bad field, and the stored config is unchanged.
- **AC-3.3** Given the admin API, when a request comes from a non-loopback interface, then the connection is refused (the listener only binds to `127.0.0.1`).
- **AC-3.4** Given the public port, when an `/admin/...` path is requested there, then it returns **404**.
- **AC-3.5** Given Redis is down, when any admin request is made, then it returns **503** with the error body.

### US-4: State survives restart, covers brief req 3
- **AC-4.1** Given `alice` (`rate=1, burst=10`) has used 10 tokens, when the service process is restarted within 1 second, then the next check is **DENY** (the bucket was not reset to full).
- **AC-4.2** Given client configs exist, when the service restarts, then all configs are still returned by `GET /admin/v1/clients`.
- **AC-4.3** The service keeps no limiter state or config cache in process memory that could give a different answer from Redis.

### US-5: No double-spend under concurrency, covers brief req 4
- **AC-5.1** Given `carol` (`rate=1, burst=100`) has a full bucket, when 1,000 concurrent checks are fired at the same time, then **exactly 100** (± refill during the test, by the bound in NFR-2) are ALLOW and the rest are DENY.
- **AC-5.2** Each check-and-consume (read state, refill, decide, write) is a single atomic Redis operation (Lua script). No read-modify-write is split across round-trips.

### US-6: Sliding-window mode, covers brief req 5 and D3
- **AC-6.1** Given `dave` is `mode=sliding_window, rate=5, burst=5` (window = 5/5 = 1 s, A3), when 5 checks arrive at time t, then all are ALLOW and a 6th at t+0.5 s is DENY.
- **AC-6.2** Given the same, when a check arrives just after t+1.0 s, then it is ALLOW (the first entries have left the window).
- **AC-6.3** In **any** 1-second interval, the number of ALLOWs for `dave` never exceeds 5. Unlike a fixed window, there is no 2x burst at window edges.
- **AC-6.4** DENY requests are **not** recorded in the log, so denied traffic does not extend the block.
- **AC-6.5** Headers follow A5. `Remaining` = limit − entries in the current window. `Retry-After` = time until the oldest entry leaves the window.

### US-7: Store failure is explicit, covers D2
- **AC-7.1** Given Redis is stopped (or a call exceeds the A13 timeout), when a check is sent, then it returns **503** with the error body. It is never 200 or 429.
- **AC-7.2** Given Redis comes back, when the next check is sent, then normal ALLOW/DENY resumes without restarting the service.
- **AC-7.3** A 503 is logged and counted (see NFR-6).

### US-8: Load test, covers brief req 7 and D6
- **AC-8.1** The repo includes a repeatable load test (script plus instructions) that runs against the service and a local Redis in Docker, and prints pass/fail for each criterion in NFR-1 to NFR-4.
- **AC-8.2** The test runs at least two scenarios: (a) a token-bucket key and (b) a sliding-window key. Each sends ≥ 500 RPS to **the same key** for 60 s, with a limit set well below 500 RPS so that both ALLOW and DENY occur (e.g. token bucket `rate=100, burst=50`; sliding window `rate=50, burst=50`, i.e. a 1 s window).

## 6. Non-functional requirements

| ID | Requirement | Target |
|---|---|---|
| NFR-1 | **Throughput** | ≥ 500 RPS sustained for 60 s, with concurrent requests on a single key, on a local developer machine. |
| NFR-2 | **Limiting accuracy (no over-allowance)** | Token bucket: total ALLOW ≤ `burst + rate × elapsed_seconds`. Sliding: total ALLOW ≤ `limit × ceil(elapsed_seconds / window)`, and no window of length `burst / rate` seconds (A3) holds more than `burst` ALLOWs. **Zero** overshoot is allowed. |
| NFR-2b | **Limiting accuracy (no excess denial)**, should-have | Total ALLOW ≥ 95% of the NFR-2 bound in the load test. This sanity check catches a limiter that is too strict. |
| NFR-3 | **Added latency** | p99 < 10 ms for `/v1/check` round-trip, measured by the load tool on the same machine. Report p50 as well. |
| NFR-4 | **Error rate** | 0% 5xx while Redis is healthy. |
| NFR-5 | **Distribution / consistency** | v1 runs as a single service instance. Because all state and time live in Redis (D7) and every decision is one atomic Lua call, running several instances should also be correct, but v1 does not test or promise this. |
| NFR-6 | **Observability** | Structured logs (one line per 4xx/5xx and per Redis error). A `GET /metrics` endpoint on the **admin** port with counters for: checks by decision (allow/deny), 503s, 400s; and a latency histogram for `/v1/check`. Use the Prometheus text format. `GET /healthz` on both ports returns 200 if the process is up and Redis responds to PING, otherwise 503. |
| NFR-7 | **Failure behavior** | Store unavailable → 503 (D2). The service must not crash when Redis disconnects, and must reconnect automatically. |
| NFR-8 | **Config** | Ports, Redis address, Redis timeout and the default limit are set through a config file and/or environment variables. There are no hard-coded values in code. |

## 7. Constraints

- Go for the service. Redis for all config and state. Lua scripts for every atomic check-and-consume.
- Redis runs locally through Docker (a `docker-compose.yml` or documented `docker run` is part of the deliverable).
- The time source is Redis `TIME` only (D7).
- The project is for learning, so prefer clarity over cleverness. Each Lua script should be readable on its own.

## 8. Out of scope (v1)

- Distributed / multi-instance mode, including testing of it (stretch goal).
- Dashboard (stretch goal).
- Admin authentication, TLS, and multi-tenant isolation.
- Variable request cost or weighted requests.
- A separate `window_seconds` field (window length is derived as `burst / rate`; see A3).
- Redis Cluster/Sentinel, or high availability for Redis.
- Client SDKs, gRPC, and rate limiting by IP or header (the caller always supplies the key).
- Hot-reloading the default limit.

## 9. Traceability

| Brief req | Covered by |
|---|---|
| 1. ALLOW/DENY endpoint (token bucket) | US-1, US-2 |
| 2. Per-client limits via admin | US-3 |
| 3. State survives restart | US-4, A12 |
| 4. Race-condition safe | US-5, NFR-2 |
| 5. Sliding-window mode | US-6 |
| 6. Rate-limit headers | AC-1.4, A5, A6 |
| 7. Load test at 500+ RPS | US-8, NFR-1 to NFR-4 |

## 10. Open questions

None. The sliding-window sizing question is resolved in A3 (window = `burst / rate` seconds, limit = `burst`).

No questions are blocking. Everything else is recorded as a decision or an assumption above.
