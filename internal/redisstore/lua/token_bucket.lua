-- Atomic check-and-consume for one token bucket (A2, A4, A5, A9, A11).
--
-- KEYS[1]  rl:{<key>}:tb   HASH {tokens, ts}   this mode's state
-- KEYS[2]  rl:{<key>}:sw   ZSET                other mode's state, discarded
-- ARGV[1]  rate             tokens per second, > 0 (may be fractional)
-- ARGV[2]  burst            capacity, integer >= 1
-- ARGV[3]  now_override_us  "" in production
-- Returns  {allowed, limit, remaining, reset_s, retry_after_s}

local SCALE = 1000000                     -- micro-tokens per token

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
--    cap:     at capacity (the `if` below). This also applies a lowered burst after a config change.
--    max(0):  if the Redis host clock ever steps backwards, don't remove tokens.
local elapsed = math.max(0, now - ts)
local gained  = math.floor(elapsed * rate)

-- carry = the µs whose refill was cut off by floor(). We keep them by storing
-- ts = now - carry instead of now. Without this, a very low rate (e.g. 0.0001/s)
-- checked more often than once per micro-token would gain 0 on every check and
-- never refill. carry is always less than the time for one micro-token, and the
-- time we consume (elapsed - carry) is >= gained / rate, so this never over-allows.
local carry = 0
if tokens + gained >= capacity then
  tokens = capacity                       -- full: nothing left to carry
else
  tokens = tokens + gained
  carry  = math.min(elapsed, math.floor((elapsed * rate - gained) / rate))
end

-- 3. Decide and consume 1 token (A2).
local allowed, retry_after = 0, 0
if tokens >= SCALE then
  tokens  = tokens - SCALE
  allowed = 1
else
  -- Time until we have one whole token again; minimum 1 s (A5).
  retry_after = math.max(1, ceil_s(math.ceil((SCALE - tokens) / rate) - carry))
end

-- 4. Header values (A5).
local remaining = math.floor(tokens / SCALE)                        -- whole tokens left
local full_in   = math.ceil((capacity - tokens) / rate) - carry     -- µs until full
local reset     = ceil_s(full_in)                                   -- 0 only if already full

-- 5. Persist. After step 3 the bucket is never full (we either took a token or
--    have < 1 token), so full_in > 0 and the TTL is always positive.
redis.call('HSET', key, 'tokens', int(tokens), 'ts', int(now - carry))
redis.call('PEXPIRE', key, int(math.max(1, math.ceil(full_in / 1000))))

return {allowed, burst, remaining, reset, retry_after}
