# Design: Token Bucket Rate Limiter Service (v1)

> Input: `docs/requirements/rate-limiter-v1.md` (approved), `docs/project-brief.md`.
> Stack: Go + Redis 7 (Docker), Lua scripts for atomicity, Redis `TIME` as the clock.
> Status: Ready for implementation. Next step: hand off to `implementer`.
> ADRs: `docs/design/adr/0001` to `0007`.

This document follows the spec's decisions D1 to D7 and assumptions A1 to A14. Where it adds a rule the spec did not cover, the text says **(design decision)**.

---

## 1. Overview

The service has one job: answer "may client `key` make a request now?" with ALLOW or DENY. To do that it:

1. reads that client's config (`rate`, `burst`, `mode`) from Redis, or uses the default limit,
2. runs **one** Lua script in Redis that reads the state, refills, decides, writes the state and returns the header values, all in one atomic step.

The Go process holds **no** limiter state and **no** config cache (AC-4.3). Every answer comes from Redis, so restarting the service changes nothing, and a second instance would give the same answers (NFR-5).

### Why this shape

- **Atomicity.** Redis runs a Lua script to completion before it runs any other command. So "read tokens → decide → write tokens" cannot interleave with another request for the same key. This is how we prevent double-spend (US-5). See ADR-0001.
- **One clock.** Every time value comes from `redis.call('TIME')` inside the script, so the Go process clock never matters (D7, ADR-0003).
- **Fail loud.** If Redis can't answer within 50 ms, the service returns 503 and never guesses (D2, ADR-0004).

---

## 2. Component diagram

```
                    calling services                         operator (same machine)
                          │                                           │
              POST /v1/check, GET /healthz        PUT/GET/DELETE /admin/v1/clients/..., GET /metrics, GET /healthz
                          │                                           │
                          ▼                                           ▼
  ┌──────────────────────────────────────── ratelimiter process ─────────────────────────────────────────┐
  │   public http.Server  0.0.0.0:8080                       admin http.Server  127.0.0.1:8081           │
  │   ┌──────────────────────────┐                           ┌─────────────────────────────┐             │
  │   │ httpapi.PublicHandler    │                           │ httpapi.AdminHandler         │             │
  │   │  - decode + validate key │                           │  - validate path key + body │             │
  │   │  - set X-RateLimit-*     │                           │  - CRUD client configs      │             │
  │   └────────────┬─────────────┘                           └──────┬──────────────────────┘             │
  │                ▼                                                │          metrics.Metrics (Prom)    │
  │   ┌──────────────────────────┐                                  │          slog JSON logger          │
  │   │ ratelimit.Checker        │  config found? use it : default  │                                    │
  │   │  (no state, no cache)    │──────────────┐                   │                                    │
  │   └────────────┬─────────────┘              ▼                   ▼                                    │
  │                │                 ┌──────────────────────────────────────┐                            │
  │                └───────────────► │ redisstore (ConfigStore + Limiter)   │                            │
  │                                  │  embedded Lua: token_bucket.lua,     │                            │
  │                                  │  sliding_window.lua, admin_put.lua,  │                            │
  │                                  │  admin_delete.lua                    │                            │
  │                                  └──────────────────┬───────────────────┘                            │
  └─────────────────────────────────────────────────────┼────────────────────────────────────────────────┘
                                                        │ go-redis v9, 50 ms per call, no retries
                                                        ▼
                         ┌──────────────────── Redis 7 (Docker, AOF everysec) ─────────────────────┐
                         │ rl:{key}:cfg  HASH   rl:{key}:tb  HASH   rl:{key}:sw  ZSET   TIME (clock) │
                         └──────────────────────────────────────────────────────────────────────────┘
```

### Request flow for `POST /v1/check`

```
handler ── validate body (A7) ──400──► error
   │
   ▼
Checker.Check(ctx, key)
   1. ConfigStore.Get(key)            HGETALL rl:{key}:cfg          (Redis call #1, 50 ms)
        not found → use default limit (A14)
   2. Limiter.Allow(key, limit)       EVALSHA token_bucket.lua      (Redis call #2, 50 ms)
                                   or EVALSHA sliding_window.lua
   │
   ▼
handler ── Redis error ──► 503 (no X-RateLimit-* headers, A6)
        ── Allowed     ──► 200 + headers
        ── Denied      ──► 429 + headers + Retry-After
```

The config read is a separate call from the decision script. That keeps each Lua script about one algorithm, readable on its own (spec §7). The trade-off is covered in ADR-0001: a check that races with an admin update may use the config from a few microseconds earlier, which is the same as if it had arrived slightly earlier.

---

## 3. Redis key schema

All keys for one client share the prefix `rl:{<key>}`. The `{...}` is a Redis Cluster **hash tag**. It puts all of a client's keys in the same slot, so the multi-key Lua scripts would still work on a cluster later. Single-node Redis ignores it. See ADR-0006.

`<key>` is the raw client key (any UTF-8, ≤ 256 bytes). Every key ends in a fixed suffix (`}:cfg`, `}:tb`, `}:sw`), so two different client keys can never produce the same Redis key, even if the client key itself contains `{`, `}` or `:`.

| Redis key | Type | Fields / members | TTL | Written by |
|---|---|---|---|---|
| `rl:{<key>}:cfg` | HASH | `rate` (decimal string, e.g. `"2.5"`), `burst` (integer string), `mode` (`token_bucket` \| `sliding_window`) | **none** (A11) | `admin_put.lua`, `admin_delete.lua` |
| `rl:{<key>}:tb` | HASH | `tokens`: integer **micro-tokens** (1 token = 1,000,000), `ts`: last update, Redis time in µs | time until the bucket is full again, recomputed on every check (A11) | `token_bucket.lua` |
| `rl:{<key>}:sw` | ZSET | one entry per **allowed** request: score = member = decision time in µs (unique, strictly increasing) | time until the newest entry leaves the window, recomputed on every check (A11) | `sliding_window.lua` |

Notes:
- **Default-limit keys** (no `cfg`) still get `tb`/`sw` state keys. They need state just like configured keys.
- **Micro-tokens** keep all bucket math in exact integers (Lua numbers are doubles, which are exact for integers up to 2^53). This avoids float drift. See ADR-0005.
- **Listing clients** (`GET /admin/v1/clients`) uses `SCAN 0 MATCH rl:{*}:cfg COUNT 100` and strips the 4-byte prefix `rl:{` and the 5-byte suffix `}:cfg`. There is no separate index set to keep in sync. `{` and `}` are literal characters in Redis glob patterns. (design decision, ADR-0006)
- Worst-case memory for `sw`: one ZSET entry per allowed request in the window, at most `burst` ≤ 100,000 entries per key. That is a few MB for the largest config, which is acceptable per D3.

### Mode and config changes (A9, A10)

| Event | What happens | Where |
|---|---|---|
| `PUT` with the **same mode** | Only `cfg` changes. Token bucket: the next check refills with the new `rate`, and `min(capacity, …)` caps tokens at the new `burst`. Sliding: the log is kept and recounted against the new window and limit. | `token_bucket.lua` / `sliding_window.lua` |
| `PUT` with a **different mode** (compared with the stored mode, or with the default mode if there was no config) | `cfg` is written **and** both `tb` and `sw` are deleted in the same script. The next check starts fresh and full. | `admin_put.lua` |
| `DELETE` | `cfg`, `tb` and `sw` are deleted atomically. The key falls back to the default limit, starting full. | `admin_delete.lua` |
| Default mode changed in env + restart (A14) | Each check script deletes the **other** mode's state key (`DEL` on a missing key costs nothing). Old state from the previous mode is never reused. | both check scripts |

So a mode change is detected in two places. The admin script compares old and new mode, which covers every admin-driven change exactly. The check scripts' `DEL other` is the safety net for default-mode changes, which don't go through the admin API. **(design decision)**

---

## 4. Lua scripts

All scripts live in `internal/redisstore/lua/` and are embedded with `//go:embed`. Go runs them with go-redis `redis.NewScript(src).Run(...)`. That sends `EVALSHA` and falls back to `EVAL` if Redis answers `NOSCRIPT`, for example after a Redis restart flushed the script cache.

**Shared conventions** (each script copies these few lines so it stays readable on its own):

```lua
-- Redis converts Lua numbers to strings with only 14 significant digits.
-- A µs timestamp has 16 digits, so ALWAYS format big numbers ourselves.
local function int(x) return string.format('%.0f', x) end

-- Current time in microseconds from the Redis server clock (D7).
-- ARGV[3] lets tests pin the clock. Production code always passes "".
local function now_us()
  if ARGV[3] ~= nil and ARGV[3] ~= '' then return tonumber(ARGV[3]) end
  local t = redis.call('TIME')            -- { seconds, microseconds }
  return tonumber(t[1]) * 1000000 + tonumber(t[2])
end

-- Round a positive µs duration up to whole seconds.
local function ceil_s(us) return math.ceil(us / 1000000) end
```

Every check script returns `{allowed, limit, remaining, reset_s, retry_after_s}` as integers. `allowed` is 1 or 0, and `retry_after_s` is 0 when allowed.

Redis ≥ 5 replicates script **effects**, not the script text. That is why calling `TIME` (non-deterministic) before writing is allowed. We pin `redis:7.4`.

### 4.1 `token_bucket.lua`

```lua
-- Atomic check-and-consume for one token bucket (A2, A4, A5, A9, A11).
--
-- KEYS[1]  rl:{<key>}:tb   HASH {tokens, ts}   this mode's state
-- KEYS[2]  rl:{<key>}:sw   ZSET                other mode's state, discarded
-- ARGV[1]  rate             tokens per second, > 0 (may be fractional)
-- ARGV[2]  burst            capacity, integer >= 1
-- ARGV[3]  now_override_us  "" in production
-- Returns  {allowed, limit, remaining, reset_s, retry_after_s}

local SCALE = 1000000                     -- micro-tokens per token

-- (int, now_us, ceil_s helpers from above)

local key, other = KEYS[1], KEYS[2]
local rate     = tonumber(ARGV[1])
local burst    = tonumber(ARGV[2])
local capacity = burst * SCALE
local now      = now_us()

-- If this key was used in the other mode, that state is stale: drop it.
redis.call('DEL', other)

-- 1. Load. A bucket that doesn't exist (new key, or expired after idling) starts full.
local s = redis.call('HMGET', key, 'tokens', 'ts')
local tokens, ts = tonumber(s[1]), tonumber(s[2])
if tokens == nil or ts == nil then
  tokens, ts = capacity, now
end

-- 2. Refill. `rate` tokens/s equals `rate` micro-tokens/µs, so gained = elapsed_us * rate.
--    floor(): stay integer, rounding toward "stricter" (never over-allow).
--    min():   cap at capacity. This also applies a lowered burst after a config change.
--    max(0):  if the Redis host clock ever steps backwards, don't remove tokens.
local elapsed = math.max(0, now - ts)
tokens = math.min(capacity, tokens + math.floor(elapsed * rate))

-- 3. Decide and consume 1 token (A2).
local allowed, retry_after = 0, 0
if tokens >= SCALE then
  tokens  = tokens - SCALE
  allowed = 1
else
  -- Time until we have one whole token again; minimum 1 s (A5).
  retry_after = math.max(1, ceil_s(math.ceil((SCALE - tokens) / rate)))
end

-- 4. Header values (A5).
local remaining = math.floor(tokens / SCALE)                -- whole tokens left
local full_in   = math.ceil((capacity - tokens) / rate)     -- µs until full
local reset     = ceil_s(full_in)                           -- 0 only if already full

-- 5. Persist. After step 3 the bucket is never full (we either took a token or
--    have < 1 token), so full_in > 0 and the TTL is always positive.
redis.call('HSET', key, 'tokens', int(tokens), 'ts', int(now))
redis.call('PEXPIRE', key, int(math.max(1, math.ceil(full_in / 1000))))

return {allowed, burst, remaining, reset, retry_after}
```

Why the TTL is safe: the key expires only once the bucket would be full anyway. A missing key is treated as a full bucket, so expiry never changes an answer (A11).

Worked example (AC-1.1/1.2, `rate=5, burst=5`, full bucket):
- Check 1: tokens 5,000,000 → 4,000,000. Remaining 4. full_in = 1,000,000/5 = 200,000 µs → Reset 1.
- Check 5: tokens → 0. Remaining 0, Reset ceil(1.0 s) = 1.
- Check 6: tokens ≈ 0 < SCALE → DENY. Retry-After = ceil(1,000,000/5 µs = 0.2 s) = **1**.

### 4.2 `sliding_window.lua`

```lua
-- Atomic check-and-record for a sliding window log (D3, A3, A5, AC-6.x).
--
-- KEYS[1]  rl:{<key>}:sw   ZSET  score = member = µs time of an ALLOWED request
-- KEYS[2]  rl:{<key>}:tb   HASH  other mode's state, discarded
-- ARGV[1]  rate             > 0
-- ARGV[2]  burst            integer >= 1  (= the window limit, A3)
-- ARGV[3]  now_override_us  "" in production
-- Returns  {allowed, limit, remaining, reset_s, retry_after_s}

-- (int, now_us, ceil_s helpers from above)

local key, other = KEYS[1], KEYS[2]
local rate   = tonumber(ARGV[1])
local limit  = tonumber(ARGV[2])                          -- A3: limit = burst
local window = math.ceil(limit * 1000000 / rate)          -- A3: burst/rate s, in µs, rounded UP (stricter)
local now    = now_us()

redis.call('DEL', other)

-- 1. Forget entries that have left the window.
--    An entry at time e counts while now < e + window, i.e. drop e <= now - window.
redis.call('ZREMRANGEBYSCORE', key, '-inf', int(now - window))
local count = redis.call('ZCARD', key)

-- 2. Decide. Only ALLOWs are recorded, so denied traffic never extends a block (AC-6.4).
local allowed = 0
if count < limit then
  -- Scores must be unique (a ZSET member can't be added twice) and should not go
  -- backwards. Two checks can see the same µs, so bump past the newest entry if needed.
  -- Bumping by 1 µs keeps the entry in the window slightly longer: stricter, never looser.
  local score = now
  local newest = redis.call('ZRANGE', key, -1, -1, 'WITHSCORES')
  if newest[2] ~= nil and tonumber(newest[2]) >= score then
    score = tonumber(newest[2]) + 1
  end
  redis.call('ZADD', key, int(score), int(score))
  count   = count + 1
  allowed = 1
end

-- 3. Header values (A5, AC-6.5).
local remaining = math.max(0, limit - count)   -- max(): limit may have been lowered by a config change
local reset, retry_after = 0, 0

if count > 0 then
  -- The window is fully free again when the NEWEST entry leaves it.
  local newest  = redis.call('ZRANGE', key, -1, -1, 'WITHSCORES')
  local free_in = tonumber(newest[2]) + window - now          -- µs, > 0
  reset = ceil_s(free_in)
  -- TTL: recomputed on every call, so a config change that widens the window
  -- also extends the TTL on the next check.
  redis.call('PEXPIRE', key, int(math.max(1, math.ceil(free_in / 1000))))
end

if allowed == 0 then
  -- A slot frees when enough of the oldest entries leave. Normally count == limit, so the
  -- entry at index 0 (the oldest). If the limit was lowered, it's index count - limit.
  local idx = count - limit
  local e   = redis.call('ZRANGE', key, idx, idx, 'WITHSCORES')
  retry_after = math.max(1, ceil_s(tonumber(e[2]) + window - now))
end

return {allowed, limit, remaining, reset, retry_after}
```

Worked example (AC-6.1/6.2, `rate=5, burst=5`, window 1,000,000 µs): 5 checks at t → ALLOW (scores t, t+1, …, t+4 if they share a µs). At t+0.5 s: count 5 → DENY, Retry-After = ceil((t + 1 s) − (t + 0.5 s)) = 1. Just after t+1.0 s, the first entries have score ≤ now − window and are removed → ALLOW.

Why a fixed window would be wrong: with fixed 1 s buckets, 5 requests at 0.99 s and 5 at 1.01 s would all pass, which is 10 in 20 ms. The log counts the real last `window` µs, so AC-6.3 holds by construction. See ADR-0002.

### 4.3 `admin_put.lua`

```lua
-- KEYS[1] rl:{<key>}:cfg   KEYS[2] rl:{<key>}:tb   KEYS[3] rl:{<key>}:sw
-- ARGV[1] rate  ARGV[2] burst  ARGV[3] mode  ARGV[4] default_mode
-- Returns 1 if the mode changed (state discarded), else 0.
local old_mode = redis.call('HGET', KEYS[1], 'mode') or ARGV[4]   -- HGET gives false if missing
redis.call('HSET', KEYS[1], 'rate', ARGV[1], 'burst', ARGV[2], 'mode', ARGV[3])
if old_mode ~= ARGV[3] then
  redis.call('DEL', KEYS[2], KEYS[3])     -- A9: new mode starts fresh (full)
  return 1
end
return 0
```

### 4.4 `admin_delete.lua`

```lua
-- KEYS[1] cfg  KEYS[2] tb  KEYS[3] sw
-- Returns 1 if deleted, 0 if there was no config (→ 404).
if redis.call('DEL', KEYS[1]) == 0 then return 0 end
redis.call('DEL', KEYS[2], KEYS[3])       -- A10: discard state, fall back to default
return 1
```

Validation (A8) happens in Go **before** any script runs, so a bad PUT never touches Redis (AC-3.2).

---

## 5. HTTP API contract

Both servers return JSON with `Content-Type: application/json`. Decision responses also send `Cache-Control: no-store`.

### 5.1 Public server (`0.0.0.0:8080`)

| Method & path | Purpose |
|---|---|
| `POST /v1/check` | Check and consume |
| `GET /healthz` | Liveness and Redis PING |
| anything else (including `/admin/...`) | 404 (AC-3.4). Go's `ServeMux` default 404/405 text responses are fine for v1. |

**Request**

```http
POST /v1/check HTTP/1.1
Content-Type: application/json

{"key": "alice"}
```

Body rules **(design decision, extends A7)**: max body 4 KiB (`http.MaxBytesReader`). The body must be exactly one JSON object. Unknown fields → 400 (`DisallowUnknownFields`). Trailing data after the object → 400.

**ALLOW → 200**

```http
HTTP/1.1 200 OK
Content-Type: application/json
X-RateLimit-Limit: 5
X-RateLimit-Remaining: 4
X-RateLimit-Reset: 1

{"decision":"ALLOW","key":"alice","limit":5,"remaining":4,"reset_seconds":1}
```

**DENY → 429**

```http
HTTP/1.1 429 Too Many Requests
Content-Type: application/json
X-RateLimit-Limit: 5
X-RateLimit-Remaining: 0
X-RateLimit-Reset: 1
Retry-After: 1

{"decision":"DENY","key":"alice","limit":5,"remaining":0,"reset_seconds":1}
```

The body shape is exactly the spec's. `Retry-After` is only a header.

**Errors (no `X-RateLimit-*` headers, A6)**

| Status | `error` | When |
|---|---|---|
| 400 | `invalid_request` | Not JSON, wrong JSON type, unknown field, trailing data, body > 4 KiB |
| 400 | `invalid_key` | `key` missing, empty, > 256 bytes, or not valid UTF-8 (A7) |
| 503 | `store_unavailable` | Any Redis error or timeout (D2, A13) |
| 500 | `internal_error` | Bug: panic (recovered), a config hash in Redis that can't be parsed |

```json
{"error":"invalid_key","message":"key must be 1-256 bytes of UTF-8"}
{"error":"store_unavailable","message":"rate limit store is unavailable"}
```

**`GET /healthz`** (both ports) → `200 {"status":"ok"}` if Redis answers PING within the timeout, else `503 {"status":"unavailable"}`.

### 5.2 Admin server (`127.0.0.1:8081`)

Client keys in paths must be percent-encoded (e.g. `a%2Fb` for `a/b`). Go 1.22 `ServeMux` matches `{key}` on the escaped path and `r.PathValue("key")` returns it unescaped. The path key is validated with the same A7 rules.

| Method & path | Success | Errors |
|---|---|---|
| `PUT /admin/v1/clients/{key}` | 200 + stored config | 400 `invalid_key` / `invalid_field` / `invalid_request`, 503 |
| `GET /admin/v1/clients/{key}` | 200 + config | 400, 404 `not_found`, 503 |
| `GET /admin/v1/clients` | 200 + list (sorted by key) | 503 |
| `DELETE /admin/v1/clients/{key}` | 204, empty body | 400, 404 `not_found`, 503 |
| `GET /metrics` | 200, Prometheus text format | none |
| `GET /healthz` | 200 / 503 as above | none |

```http
PUT /admin/v1/clients/alice
{"rate": 5, "burst": 10, "mode": "token_bucket"}

200 OK
{"key":"alice","rate":5,"burst":10,"mode":"token_bucket"}
```

```http
PUT /admin/v1/clients/alice
{"rate": 0, "burst": 10, "mode": "token_bucket"}

400 Bad Request
{"error":"invalid_field","field":"rate","message":"rate must be a number > 0 and <= 100000"}
```

```http
GET /admin/v1/clients

200 OK
{"clients":[{"key":"alice","rate":5,"burst":10,"mode":"token_bucket"},
            {"key":"dave","rate":5,"burst":5,"mode":"sliding_window"}]}
```

PUT body rules: all three fields are required. Unknown fields → 400. `burst` is decoded as `json.Number` so `10.5` and `"10"` are rejected as `invalid_field` / `burst` rather than silently truncated. `rate` must be finite, > 0 and ≤ 100,000. Validation checks fields in a fixed order (`rate`, `burst`, `mode`) and reports the first bad one. Max body 4 KiB.

Each 400 response adds an optional `field` member to the spec's error shape so the operator knows what to fix (AC-3.2). **(design decision)**

---

## 6. Go package layout

Module: `github.com/Faisal-Abdo/token-rate-limiter` (adjust if the remote differs). Go ≥ 1.22 (method and wildcard patterns in `net/http.ServeMux`). Dependencies: `github.com/redis/go-redis/v9`, `github.com/prometheus/client_golang`. Logging uses stdlib `log/slog`.

```
cmd/
  ratelimiter/main.go      wiring: config → redis client → stores → checker → 2 servers; run; shutdown
  loadtest/main.go         load test tool (§9)
internal/
  config/                  Config struct, Load() from env, Validate()
  ratelimit/               domain: Mode, Limit, Result, errors, key validation, Checker
  redisstore/              Redis implementations of ConfigStore, Limiter, Pinger; Lua scripts
    lua/token_bucket.lua
    lua/sliding_window.lua
    lua/admin_put.lua
    lua/admin_delete.lua
  httpapi/                 public + admin handlers, JSON/headers, error mapping, middleware
  metrics/                 Prometheus collectors and /metrics handler
docker-compose.yml         redis:7.4 with AOF
```

Dependencies point inward: `httpapi → ratelimit ← redisstore`. `ratelimit` imports nothing from Redis or HTTP, so it can be unit-tested with fakes. Interfaces are defined where they are **used** (Go convention), in `ratelimit`.

### 6.1 `internal/ratelimit` (domain, no I/O)

```go
type Mode string

const (
    ModeTokenBucket   Mode = "token_bucket"
    ModeSlidingWindow Mode = "sliding_window"
)

type Limit struct {
    Rate  float64 // requests per second, (0, 100000]
    Burst int64   // [1, 100000]
    Mode  Mode
}

// Validate applies A8 in the order rate, burst, mode, returning *ValidationError for the first bad field.
func (l Limit) Validate() error

type ValidationError struct{ Field, Message string }
func (e *ValidationError) Error() string

// ValidateKey applies A7: non-empty, valid UTF-8, <= 256 bytes.
func ValidateKey(key string) error

type Result struct {
    Allowed           bool
    Limit             int64 // X-RateLimit-Limit
    Remaining         int64 // X-RateLimit-Remaining
    ResetSeconds      int64 // X-RateLimit-Reset
    RetryAfterSeconds int64 // Retry-After; 0 when Allowed
}

var (
    ErrNotFound         = errors.New("client config not found")
    ErrStoreUnavailable = errors.New("rate limit store is unavailable")
)

type ConfigStore interface {
    Get(ctx context.Context, key string) (Limit, error)    // ErrNotFound if unset
    Put(ctx context.Context, key string, l Limit) error    // discards state if mode changes
    Delete(ctx context.Context, key string) error          // ErrNotFound if unset
    List(ctx context.Context) (map[string]Limit, error)
}

type Limiter interface {
    // Allow atomically checks and consumes one unit for key under l.
    Allow(ctx context.Context, key string, l Limit) (Result, error)
}

// Checker resolves the effective limit (stored config or default) and asks the Limiter.
// It holds no state between calls (AC-4.3).
type Checker struct { /* configs ConfigStore; limiter Limiter; def Limit */ }

func NewChecker(configs ConfigStore, limiter Limiter, def Limit) *Checker
func (c *Checker) Check(ctx context.Context, key string) (Result, error)
```

### 6.2 `internal/redisstore`

```go
func NewClient(cfg config.Redis) *redis.Client   // options in §7.2
func NewConfigStore(rdb *redis.Client, timeout time.Duration, defaultMode ratelimit.Mode) *ConfigStore
func NewLimiter(rdb *redis.Client, timeout time.Duration) *Limiter
func Ping(ctx context.Context, rdb *redis.Client, timeout time.Duration) error  // used by /healthz

// key helpers (unexported)
func cfgKey(k string) string { return "rl:{" + k + "}:cfg" }
func tbKey(k string)  string { return "rl:{" + k + "}:tb"  }
func swKey(k string)  string { return "rl:{" + k + "}:sw"  }
```

- `Limiter.Allow` picks the script by `l.Mode` and passes `KEYS = [own, other]`, `ARGV = [rate, burst, ""]`. `rate` is formatted with `strconv.FormatFloat(rate, 'f', -1, 64)`.
- An unexported `allowAt(ctx, key, l, nowUS int64)` passes a pinned time in `ARGV[3]`. Only this package's tests use it, so refill math can be tested exactly without `time.Sleep`. It is **not** reachable from HTTP. (ADR-0003)
- Every method wraps its own call in `context.WithTimeout(ctx, timeout)` (A13).
- **Error wrapping:** `redis.Nil` → `ErrNotFound` where relevant. Every other go-redis error (network, timeout, `LOADING`, script error) → `fmt.Errorf("%w: %v", ratelimit.ErrStoreUnavailable, err)`. A `cfg` hash that exists but doesn't parse is returned as a plain error, which becomes 500.

### 6.3 `internal/httpapi`

```go
func NewPublicHandler(c *ratelimit.Checker, ping PingFunc, m *metrics.Metrics, log *slog.Logger) http.Handler
func NewAdminHandler(s ratelimit.ConfigStore, ping PingFunc, m *metrics.Metrics, log *slog.Logger) http.Handler
type PingFunc func(ctx context.Context) error
```

Files: `public.go`, `admin.go`, `health.go`, `respond.go` (`writeJSON`, `writeError`, `setRateLimitHeaders`), `middleware.go` (panic recovery → 500, request logging).

**Error mapping** (single function `statusFor(err)`):

| Error | Status | `error` code |
|---|---|---|
| `*ratelimit.ValidationError` | 400 | `invalid_field` (or `invalid_key`) |
| JSON decode failure | 400 | `invalid_request` |
| `errors.Is(err, ratelimit.ErrNotFound)` | 404 | `not_found` |
| `errors.Is(err, ratelimit.ErrStoreUnavailable)` | **503** | `store_unavailable` |
| `errors.Is(err, context.Canceled)` (caller hung up) | none written; log at debug, not counted as 503 | none |
| anything else | 500 | `internal_error` |

### 6.4 `internal/metrics`

Own `prometheus.Registry` (not the global one, so tests stay isolated):

| Metric | Type | Labels |
|---|---|---|
| `ratelimiter_checks_total` | counter | `decision` = `allow` \| `deny` |
| `ratelimiter_http_errors_total` | counter | `server` = `public` \| `admin`, `code` = `400` \| `404` \| `500` \| `503` |
| `ratelimiter_redis_errors_total` | counter | `op` = `config_get` \| `check` \| `admin` \| `ping` |
| `ratelimiter_check_duration_seconds` | histogram | none; buckets 0.25, 0.5, 1, 2, 5, 10, 25, 50, 100 ms |

There is **no client-key label**. Keys are unbounded, and one label per key would blow up memory.

### 6.5 `internal/config` and `cmd/ratelimiter`

`config.Load()` reads environment variables (table in §7.1), applies the defaults listed there, and validates. `main` does the wiring and shutdown (§7.4) and nothing else.

---

## 7. Config, timeouts, failure handling, shutdown

### 7.1 Configuration (NFR-8)

Configuration comes from environment variables only. `docker-compose.yml` / a `.env.example` file serves as the documented "config file". All defaults live in one place, `internal/config`, and no other package has literals for these values. **(design decision)**

| Variable | Default | Notes |
|---|---|---|
| `RL_PUBLIC_ADDR` | `0.0.0.0:8080` | A1 |
| `RL_ADMIN_ADDR` | `127.0.0.1:8081` | A1. Startup **fails** if the host is not a loopback IP, to keep D1 true. **(design decision)** |
| `RL_REDIS_ADDR` | `localhost:6379` | |
| `RL_REDIS_PASSWORD` | empty | |
| `RL_REDIS_DB` | `0` | |
| `RL_REDIS_TIMEOUT` | `50ms` | A13, per Redis call |
| `RL_DEFAULT_RATE` | `10` | A14, validated with `Limit.Validate` |
| `RL_DEFAULT_BURST` | `20` | A14 |
| `RL_DEFAULT_MODE` | `token_bucket` | A14 |
| `RL_SHUTDOWN_TIMEOUT` | `10s` | |
| `RL_LOG_LEVEL` | `info` | `debug` \| `info` \| `warn` \| `error` |

The default limit is read only at startup (A14). For multi-instance later, every instance must use the same values.

### 7.2 Timeouts

| Where | Value | Why |
|---|---|---|
| Per Redis call (`context.WithTimeout`) | `RL_REDIS_TIMEOUT` (50 ms) | A13. A check makes 2 calls, so the worst case is about 100 ms before a 503. |
| go-redis `DialTimeout`, `ReadTimeout`, `WriteTimeout`, `PoolTimeout` | same 50 ms | No single stage can exceed the budget |
| go-redis `ContextTimeoutEnabled` | `true` | Makes go-redis honour our context deadline |
| go-redis `MaxRetries` | **`-1`** (disabled) | In v9, `0` means "default 3 retries". Retrying would blow the 50 ms budget and could run a consuming script twice. |
| go-redis `MinIdleConns` | 10 | Warm pool, so the first requests don't pay for dialing |
| `http.Server.ReadHeaderTimeout` | 2 s | Slowloris protection |
| `ReadTimeout` / `WriteTimeout` | 5 s / 5 s | |
| `IdleTimeout` | 60 s | Keep-alive for callers making many checks |

### 7.3 Redis failure → 503 (D2, NFR-7, US-7)

- Any Redis error or timeout on the check path → `ErrStoreUnavailable` → **503**, with no rate-limit headers. The service never invents an ALLOW or DENY. ADR-0004.
- Each 503 increments `ratelimiter_http_errors_total{code="503"}` and `ratelimiter_redis_errors_total`, and logs one ERROR line with the underlying error (AC-7.3).
- **Reconnect:** go-redis dials new connections on demand and drops broken ones from the pool, so once Redis is back the next checks succeed without a restart (AC-7.2). A few requests right after recovery may still hit a dead pooled connection and get 503. That is acceptable.
- **Startup with Redis down:** the service starts anyway, logs a WARN, and returns 503 until Redis is reachable. It does not crash or exit. **(design decision)**
- After a Redis restart the script cache is empty. `Script.Run` falls back from `EVALSHA` to `EVAL` automatically.

### 7.4 Logging (NFR-6)

`slog` JSON handler on stdout. Each line has: `server`, `method`, `path`, `status`, `duration_ms`, and `key` when known.
- 4xx (including 429) → INFO, one line each, as NFR-6 asks. During the load test, run with `RL_LOG_LEVEL=warn` to keep output small.
- 5xx and every Redis error → ERROR with the `err` field.
- 2xx → not logged (metrics cover them).

### 7.5 Graceful shutdown

```
ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
start public and admin servers (errgroup); a bind failure on either cancels ctx → exit 1
<-ctx.Done()
shutdownCtx := context.WithTimeout(background, RL_SHUTDOWN_TIMEOUT)
public.Shutdown(shutdownCtx) and admin.Shutdown(shutdownCtx)   // in parallel: stop accepting, drain in-flight
rdb.Close()                                                      // only after servers are drained
exit 0 (or 1 if shutdown timed out)
```

There is no state to flush: every decision was already written to Redis inside its script. That is why a restart can't lose or reset buckets (US-4). The only limit on what survives is Redis AOF `everysec` (A12).

### 7.6 Redis in Docker

`docker-compose.yml`: `redis:7.4-alpine`, command `redis-server --appendonly yes --appendfsync everysec`, a named volume for `/data`, port published as `127.0.0.1:6379:6379` (not exposed to the LAN).

---

## 8. Testing approach and risks

### 8.1 Test layers (for `test-engineer`)

| Layer | What | How |
|---|---|---|
| Unit | `Limit.Validate`, `ValidateKey`, `Checker` (default fallback, error passthrough), error mapping, header writing | Fakes for `ConfigStore` / `Limiter`. No Redis. |
| Script | Refill math, header values, TTLs, mode-change discard, score bumping, lowered limit | Real Redis (`RL_TEST_REDIS_ADDR`, test is skipped if unset). Uses `allowAt` with pinned µs times, no sleeps. |
| Integration | Every AC in US-1 to US-7 through HTTP, using `httptest` handlers and real Redis | AC-5.1: 1,000 goroutines released by one `close(start)` channel, then assert ALLOW count. AC-4.1: build a new handler stack (new process state) on the same Redis. AC-7.x: point the client at a closed port for 503, then at the real Redis for recovery. |
| Load | NFR-1 to NFR-4 | `cmd/loadtest` (§9) |

### 8.2 Risks

| # | Risk | Mitigation | Verified by |
|---|---|---|---|
| R1 | Float drift in token math | Integer micro-tokens and `floor` in the strict direction (ADR-0005) | Script tests with pinned time: 1 s at rate 5 gives exactly 5 tokens |
| R2 | Redis formats Lua numbers with 14 significant digits, which corrupts µs timestamps | `int()` helper used for **every** numeric argument to `redis.call` | Script test: a stored `ts` equals the pinned 16-digit time |
| R3 | Two allows in the same µs collide in the ZSET (lost entry → over-allow) | Unique, strictly increasing scores (bump +1 µs) | Script test: N calls with the same pinned time → N entries |
| R4 | go-redis retries a timed-out script | `MaxRetries: -1` | Code review; unit test on `NewClient` options |
| R5 | Over-allowance under concurrency | One Lua script per decision (ADR-0001) | AC-5.1 test and load test NFR-2 |
| R6 | Redis host clock steps backwards | TB: `max(0, elapsed)`, so no harm. SW: entries from "the future" make the key stricter until real time catches up. This is accepted, because NTP normally slews instead of stepping. | Script test with a decreasing pinned time: no error, no over-allow |
| R7 | After a config change, a TTL computed under the **old** config expires early, and the bucket or log comes back full or empty slightly early (small over-allow, only right after a change) | Accepted for v1. TTLs are recomputed on the next check under the new config. Documented here. | Not tested. NFR-2 runs with a fixed config. |
| R8 | Config read and decision are 2 calls, so a check can race an admin PUT | Harmless: equivalent to the check arriving before the PUT. A mode switch mid-race is cleaned up by the `DEL other` in the next check. | Integration test: PUT mode change, then check sees fresh state |
| R9 | AC-4.1 is timing-sensitive (`rate=1`, restart must take < 1 s) | Restart in-process (new handler stack) or use pinned time | Integration test |
| R10 | Load-test measurement noise produces false failures | Sound bounds only (§9.3): client timestamps always bracket the server decision time | n/a |

---

## 9. Load test (US-8, NFR-1 to NFR-4)

### 9.1 Tool choice: a small Go program, `cmd/loadtest`

| Option | Pros | Cons |
|---|---|---|
| k6 | Popular, good reports, thresholds | JS scripting and an extra install. Proving "no 1-s window over limit" needs per-request timestamps that k6 doesn't easily export. |
| vegeta | Open-loop, exports per-request results | Still needs a custom analyzer for the window check. Two tools to learn. |
| **Custom Go (chosen)** | Same language as the service. Records exact send/receive times per request. Prints pass/fail per NFR directly (AC-8.1). Good Go practice. | About 250 lines we own |

See ADR-0007.

### 9.2 How it runs

```
docker compose up -d redis
RL_LOG_LEVEL=warn go run ./cmd/ratelimiter &
go run ./cmd/loadtest -scenario all -rps 600 -duration 60s
```

Flags: `-target` (default `http://localhost:8080`), `-admin` (default `http://127.0.0.1:8081`), `-rps`, `-duration`, `-scenario tb|sw|all`. Exit code 0 only if every criterion passes.

For each scenario:
1. **Setup:** create a fresh key (`loadtest-<scenario>-<unixnano>`) with `PUT` on the admin API, so the run starts with a full bucket or empty log and no leftovers.
   - `tb`: `rate=100, burst=50, mode=token_bucket` (AC-8.2).
   - `sw`: `rate=50, burst=50, mode=sliding_window`, so window = 50/50 = **1 s**. This makes NFR-2's "no 1-s window" check match the real window exactly. **(design decision, see §9.4)**
2. **Open-loop load:** request *i* is sent at `start + i/rps`, each in its own goroutine, all to the same key. It is open-loop (it does not wait for responses before sending more), so a slow server can't hide latency by slowing down the sender (avoids "coordinated omission"). In-flight requests are capped by a semaphore (2,000). If the cap is hit, the request counts as `dropped` and NFR-1 fails. The HTTP transport uses `MaxIdleConnsPerHost: 1000`.
3. **Record** per request: `sent` and `recv` (Go monotonic clock), HTTP status, transport error.
4. **Teardown:** `DELETE` the key.

### 9.3 Pass/fail criteria

Let `span = last recv − first sent` (seconds), and `allows` = number of 200 responses.

| Criterion | Check |
|---|---|
| NFR-1 throughput | `completed / span ≥ 500` and `dropped == 0` and `span ≥ 60` |
| NFR-2 TB no over-allow | `allows ≤ floor(burst + rate × span)` |
| NFR-2 SW no over-allow (total) | `allows ≤ limit × ceil(span / window)` |
| NFR-2 SW no over-allow (per window) | No set of allowed requests whose whole `[sent, recv]` interval fits inside any `[t, t + window)` has size > `limit` (sliding two-pointer over allows sorted by `sent`) |
| NFR-2b no excess denial | `allows ≥ 0.95 × bound` (same bound as NFR-2) |
| NFR-3 latency | p99 of all 200 and 429 latencies < 10 ms. Print p50 and p99. |
| NFR-4 errors | zero 5xx and zero transport errors |

**Why these checks are sound (no false failures).** The server makes each decision at some Redis time inside `[sent, recv]` of that request. Redis and the load tester run on the same machine, so their elapsed times agree. Therefore:
- The server's real decision span is ≤ `span`, so `burst + rate × span` is a true upper bound on what a correct server may allow. Exceeding it proves over-allowance.
- If more than `limit` allows each have their whole interval inside one window, the server really did make that many decisions within one window, which proves a violation. Allows near the window edges may be missed (a false pass is possible, a false fail is not). With ~1 ms latency against a 1 s window, the blind spot is tiny, and the exact property is also covered by the script tests.

AC-5.1 (1,000 simultaneous checks → exactly 100) is an integration test, not part of this tool, because it's a burst rather than a sustained rate.

### 9.4 Interpretation of NFR-2 (sliding)

NFR-2 says "no 1-s window holds more than `limit` ALLOWs". Under A3 the window is `burst / rate` seconds, which is only 1 s when `burst == rate`. With `rate=100, burst=50` the window is 0.5 s, and a correct limiter legitimately allows up to 100 in 1 s. The checker therefore tests "no window of length `burst / rate` holds more than `limit`", and the sliding scenario uses `rate=50, burst=50` so the window is exactly 1 s and both readings agree.

---

## 10. Traceability

| Story / NFR | Acceptance criteria | Design sections | ADRs | Verified by |
|---|---|---|---|---|
| US-1 Check (token bucket) | AC-1.1 to 1.5 | §4.1, §5.1, §6.1, §6.3 | 0001, 0003, 0005 | Script + integration tests |
| US-2 Default limit | AC-2.1, 2.2 | §2 flow, §6.1 `Checker`, §7.1 | none | Integration tests |
| US-3 Admin API | AC-3.1 to 3.5 | §3 (mode changes), §4.3, §4.4, §5.2, §7.1 (loopback check) | 0006 | Integration tests. AC-3.3 by bind address and the startup check. |
| US-4 Survives restart | AC-4.1 to 4.3 | §1, §3, §7.5, §7.6 | 0001 | Integration tests (new handler stack, same Redis) |
| US-5 No double-spend | AC-5.1, 5.2 | §4.1, §4.2, §2 flow | 0001 | AC-5.1 integration test, load test NFR-2 |
| US-6 Sliding window | AC-6.1 to 6.5 | §4.2 | 0002, 0003 | Script tests (pinned time), load test |
| US-7 Store failure | AC-7.1 to 7.3 | §6.3 error mapping, §7.2, §7.3 | 0004 | Integration tests (closed port, recovery) |
| US-8 Load test | AC-8.1, 8.2 | §9 | 0007 | `cmd/loadtest` |
| NFR-1 to NFR-4 | none | §9.3 | 0007 | `cmd/loadtest` |
| NFR-5 Distribution-ready | none | §1, §3 (hash tags), §7.1 | 0001, 0003, 0006 | Not tested in v1 (out of scope) |
| NFR-6 Observability | none | §6.4, §7.4, §5.1 `/healthz` | none | Integration tests on `/metrics`, `/healthz` |
| NFR-7 Failure behavior | none | §7.3 | 0004 | AC-7.2 test |
| NFR-8 Config | none | §7.1 | none | Unit test of `config.Load` |
