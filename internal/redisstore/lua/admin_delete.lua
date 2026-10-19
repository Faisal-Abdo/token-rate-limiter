-- Delete a client's config and its limiter state in one step (A10).
--
-- KEYS[1] rl:{<key>}:cfg   KEYS[2] rl:{<key>}:tb   KEYS[3] rl:{<key>}:sw
-- Returns 1 if deleted, 0 if there was no config (→ 404).
if redis.call('DEL', KEYS[1]) == 0 then return 0 end
redis.call('DEL', KEYS[2], KEYS[3])       -- A10: discard state, fall back to default
return 1
