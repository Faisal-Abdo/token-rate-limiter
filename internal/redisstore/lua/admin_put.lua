-- Create or replace a client's config, discarding limiter state on a mode change (A9).
--
-- KEYS[1] rl:{<key>}:cfg   KEYS[2] rl:{<key>}:tb   KEYS[3] rl:{<key>}:sw
-- ARGV[1] rate  ARGV[2] burst  ARGV[3] mode  ARGV[4] default_mode
-- Returns 1 if the mode changed (state discarded), else 0.

-- With no stored config the key was running under the default limit, so
-- compare against the default mode. HGET gives false if the field is missing.
local old_mode = redis.call('HGET', KEYS[1], 'mode') or ARGV[4]
redis.call('HSET', KEYS[1], 'rate', ARGV[1], 'burst', ARGV[2], 'mode', ARGV[3])
if old_mode ~= ARGV[3] then
  redis.call('DEL', KEYS[2], KEYS[3])     -- A9: new mode starts fresh (full)
  return 1
end
return 0
