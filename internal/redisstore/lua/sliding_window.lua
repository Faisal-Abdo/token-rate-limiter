-- Atomic check-and-record for a sliding window log (D3, A3, A5, AC-6.x).
--
-- KEYS[1]  rl:{<key>}:sw   ZSET  score = member = µs time of an ALLOWED request
-- KEYS[2]  rl:{<key>}:tb   HASH  other mode's state, discarded
-- ARGV[1]  rate             > 0
-- ARGV[2]  burst            integer >= 1  (= the window limit, A3)
-- ARGV[3]  now_override_us  "" in production
-- Returns  {allowed, limit, remaining, reset_s, retry_after_s}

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
  local newest = redis.call('ZRANGE', key, -1, -1, 'WITHSCORES')   -- {member, score}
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
