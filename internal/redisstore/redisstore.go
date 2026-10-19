// Package redisstore implements ratelimit.ConfigStore and ratelimit.Limiter on Redis.
// Every multi-step operation is a Lua script, so it runs atomically (ADR-0001).
package redisstore

import (
	"context"
	_ "embed"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/Faisal-Abdo/token-rate-limiter/internal/config"
	"github.com/Faisal-Abdo/token-rate-limiter/internal/ratelimit"
)

var (
	//go:embed lua/token_bucket.lua
	tokenBucketSrc string
	//go:embed lua/sliding_window.lua
	slidingWindowSrc string
	//go:embed lua/admin_put.lua
	adminPutSrc string
	//go:embed lua/admin_delete.lua
	adminDeleteSrc string

	// Script.Run sends EVALSHA and falls back to EVAL on NOSCRIPT, e.g. after a
	// Redis restart emptied the script cache.
	tokenBucketScript   = redis.NewScript(tokenBucketSrc)
	slidingWindowScript = redis.NewScript(slidingWindowSrc)
	adminPutScript      = redis.NewScript(adminPutSrc)
	adminDeleteScript   = redis.NewScript(adminDeleteSrc)
)

// Key schema (design §3). The {...} hash tag keeps one client's keys in one
// cluster slot; the fixed suffix keeps the mapping collision-free.
func cfgKey(k string) string { return "rl:{" + k + "}:cfg" }
func tbKey(k string) string  { return "rl:{" + k + "}:tb" }
func swKey(k string) string  { return "rl:{" + k + "}:sw" }

const (
	cfgPrefix  = "rl:{"
	cfgSuffix  = "}:cfg"
	cfgPattern = "rl:{*}:cfg" // { and } are literal in Redis glob patterns
)

// NewClient builds a go-redis client whose every stage fits the per-call budget.
func NewClient(cfg config.Redis) *redis.Client {
	return redis.NewClient(&redis.Options{
		Addr:         cfg.Addr,
		Password:     cfg.Password,
		DB:           cfg.DB,
		DialTimeout:  cfg.Timeout,
		ReadTimeout:  cfg.Timeout,
		WriteTimeout: cfg.Timeout,
		PoolTimeout:  cfg.Timeout,
		// Honour our context deadlines instead of only the fixed timeouts above.
		ContextTimeoutEnabled: true,
		// In go-redis v9, 0 means "default 3 retries". -1 disables them: a retry
		// would blow the time budget and could run a consuming script twice.
		MaxRetries:   -1,
		MinIdleConns: 10,
	})
}

// Ping reports whether Redis answers within timeout (used by /healthz).
func Ping(ctx context.Context, rdb *redis.Client, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := rdb.Ping(ctx).Err(); err != nil {
		return storeErr(err)
	}
	return nil
}

// storeErr marks any Redis failure as ErrStoreUnavailable (→ 503). Both errors are
// wrapped with %w so callers can still detect context.Canceled (caller hung up).
func storeErr(err error) error {
	return fmt.Errorf("%w: %w", ratelimit.ErrStoreUnavailable, err)
}

// ConfigStore keeps client configs in rl:{<key>}:cfg hashes.
type ConfigStore struct {
	rdb         *redis.Client
	timeout     time.Duration
	defaultMode ratelimit.Mode
}

func NewConfigStore(rdb *redis.Client, timeout time.Duration, defaultMode ratelimit.Mode) *ConfigStore {
	return &ConfigStore{rdb: rdb, timeout: timeout, defaultMode: defaultMode}
}

func (s *ConfigStore) Get(ctx context.Context, key string) (ratelimit.Limit, error) {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	fields, err := s.rdb.HGetAll(ctx, cfgKey(key)).Result()
	if err != nil {
		return ratelimit.Limit{}, storeErr(err)
	}
	if len(fields) == 0 { // HGETALL on a missing key returns an empty map, not redis.Nil
		return ratelimit.Limit{}, ratelimit.ErrNotFound
	}
	return parseLimit(key, fields)
}

func (s *ConfigStore) Put(ctx context.Context, key string, l ratelimit.Limit) error {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	keys := []string{cfgKey(key), tbKey(key), swKey(key)}
	err := adminPutScript.Run(ctx, s.rdb, keys, formatRate(l.Rate), l.Burst, string(l.Mode), string(s.defaultMode)).Err()
	if err != nil {
		return storeErr(err)
	}
	return nil
}

func (s *ConfigStore) Delete(ctx context.Context, key string) error {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	keys := []string{cfgKey(key), tbKey(key), swKey(key)}
	deleted, err := adminDeleteScript.Run(ctx, s.rdb, keys).Int64()
	if err != nil {
		return storeErr(err)
	}
	if deleted == 0 {
		return ratelimit.ErrNotFound
	}
	return nil
}

// List walks the keyspace with SCAN (non-blocking, unlike KEYS) and reads every
// config with one pipelined round-trip. Each round-trip gets its own timeout.
func (s *ConfigStore) List(ctx context.Context) (map[string]ratelimit.Limit, error) {
	// SCAN may return a key more than once, so collect into a set first.
	seen := make(map[string]struct{})
	var cursor uint64
	for {
		callCtx, cancel := context.WithTimeout(ctx, s.timeout)
		keys, next, err := s.rdb.Scan(callCtx, cursor, cfgPattern, 100).Result()
		cancel()
		if err != nil {
			return nil, storeErr(err)
		}
		for _, k := range keys {
			seen[k] = struct{}{}
		}
		if cursor = next; cursor == 0 {
			break
		}
	}

	callCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	cmds := make(map[string]*redis.MapStringStringCmd, len(seen))
	pipe := s.rdb.Pipeline()
	for redisKey := range seen {
		clientKey := redisKey[len(cfgPrefix) : len(redisKey)-len(cfgSuffix)]
		cmds[clientKey] = pipe.HGetAll(callCtx, redisKey)
	}
	if _, err := pipe.Exec(callCtx); err != nil {
		return nil, storeErr(err)
	}

	out := make(map[string]ratelimit.Limit, len(cmds))
	for clientKey, cmd := range cmds {
		if len(cmd.Val()) == 0 {
			continue // deleted between SCAN and HGETALL
		}
		l, err := parseLimit(clientKey, cmd.Val())
		if err != nil {
			return nil, err
		}
		out[clientKey] = l
	}
	return out, nil
}

// parseLimit turns a cfg hash into a Limit. A hash that exists but doesn't parse
// is a bug or manual tampering, not an outage, so it's a plain error (→ 500).
func parseLimit(key string, f map[string]string) (ratelimit.Limit, error) {
	rate, err := strconv.ParseFloat(f["rate"], 64)
	if err != nil {
		return ratelimit.Limit{}, fmt.Errorf("stored config for %q: bad rate %q", key, f["rate"])
	}
	burst, err := strconv.ParseInt(f["burst"], 10, 64)
	if err != nil {
		return ratelimit.Limit{}, fmt.Errorf("stored config for %q: bad burst %q", key, f["burst"])
	}
	l := ratelimit.Limit{Rate: rate, Burst: burst, Mode: ratelimit.Mode(f["mode"])}
	if err := l.Validate(); err != nil {
		return ratelimit.Limit{}, fmt.Errorf("stored config for %q: %w", key, err)
	}
	return l, nil
}

// formatRate prints the shortest decimal that round-trips, e.g. 2.5 → "2.5",
// never "2.5e+00", so Lua's tonumber reads exactly the same value.
func formatRate(rate float64) string { return strconv.FormatFloat(rate, 'f', -1, 64) }

// Limiter runs the check scripts.
type Limiter struct {
	rdb     *redis.Client
	timeout time.Duration
}

func NewLimiter(rdb *redis.Client, timeout time.Duration) *Limiter {
	return &Limiter{rdb: rdb, timeout: timeout}
}

// Allow atomically checks and consumes one unit for key under l, using Redis TIME.
func (lim *Limiter) Allow(ctx context.Context, key string, l ratelimit.Limit) (ratelimit.Result, error) {
	return lim.run(ctx, key, l, "") // "" = use the Redis clock; production never pins time
}

// allowAt is Allow with the clock pinned to nowUS (Redis-time µs). Tests only:
// it makes refill and window math deterministic without sleeping (ADR-0003).
func (lim *Limiter) allowAt(ctx context.Context, key string, l ratelimit.Limit, nowUS int64) (ratelimit.Result, error) {
	return lim.run(ctx, key, l, strconv.FormatInt(nowUS, 10))
}

func (lim *Limiter) run(ctx context.Context, key string, l ratelimit.Limit, nowArg string) (ratelimit.Result, error) {
	ctx, cancel := context.WithTimeout(ctx, lim.timeout)
	defer cancel()

	// KEYS = [own state, other mode's state]; the script deletes the other one.
	script, keys := tokenBucketScript, []string{tbKey(key), swKey(key)}
	if l.Mode == ratelimit.ModeSlidingWindow {
		script, keys = slidingWindowScript, []string{swKey(key), tbKey(key)}
	}

	vals, err := script.Run(ctx, lim.rdb, keys, formatRate(l.Rate), l.Burst, nowArg).Int64Slice()
	if err != nil {
		return ratelimit.Result{}, storeErr(err)
	}
	if len(vals) != 5 {
		// A reply of the wrong shape is a bug in this code, not an outage (→ 500).
		return ratelimit.Result{}, fmt.Errorf("check script returned %d values, want 5", len(vals))
	}
	return ratelimit.Result{
		Allowed:           vals[0] == 1,
		Limit:             vals[1],
		Remaining:         vals[2],
		ResetSeconds:      vals[3],
		RetryAfterSeconds: vals[4],
	}, nil
}

// UseLogger sends go-redis's own log lines (e.g. failed background dials while
// Redis is down) to log, so all output stays structured JSON (NFR-6).
func UseLogger(log *slog.Logger) { redis.SetLogger(slogAdapter{log}) }

type slogAdapter struct{ log *slog.Logger }

func (a slogAdapter) Printf(ctx context.Context, format string, v ...any) {
	a.log.WarnContext(ctx, fmt.Sprintf(format, v...), "component", "go-redis")
}
