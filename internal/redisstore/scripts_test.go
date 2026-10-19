package redisstore

// Script tests: the Lua math, run on a REAL Redis with the clock pinned through
// allowAt, so there is no sleeping and every number is exact.
// They are skipped unless RL_TEST_REDIS_ADDR is set (see README).

import (
	"context"
	"math/rand/v2"
	"strconv"
	"testing"

	"github.com/redis/go-redis/v9"

	"github.com/Faisal-Abdo/token-rate-limiter/internal/ratelimit"
)

const (
	t0  = int64(1_729_000_000_123_456) // a 16-digit µs timestamp, like real Redis TIME
	sec = int64(1_000_000)
)

func tbLimit(rate float64, burst int64) ratelimit.Limit {
	return ratelimit.Limit{Rate: rate, Burst: burst, Mode: ratelimit.ModeTokenBucket}
}

func swLimit(rate float64, burst int64) ratelimit.Limit {
	return ratelimit.Limit{Rate: rate, Burst: burst, Mode: ratelimit.ModeSlidingWindow}
}

// checker bundles what every script test needs.
type checker struct {
	t   *testing.T
	rdb *redis.Client
	lim *Limiter
	key string
}

func newChecker(t *testing.T) *checker {
	rdb := realRedis(t)
	return &checker{t: t, rdb: rdb, lim: NewLimiter(rdb, testTimeout), key: uniqueKey(t, rdb)}
}

func (c *checker) at(now int64, l ratelimit.Limit) ratelimit.Result {
	c.t.Helper()
	res, err := c.lim.allowAt(context.Background(), c.key, l, now)
	if err != nil {
		c.t.Fatalf("allowAt(%d): %v", now, err)
	}
	return res
}

func (c *checker) expect(now int64, l ratelimit.Limit, want ratelimit.Result) {
	c.t.Helper()
	if got := c.at(now, l); got != want {
		c.t.Fatalf("at t0%+d µs: got %+v, want %+v", now-t0, got, want)
	}
}

func allow(limit, remaining, reset int64) ratelimit.Result {
	return ratelimit.Result{Allowed: true, Limit: limit, Remaining: remaining, ResetSeconds: reset}
}

func deny(limit, reset, retryAfter int64) ratelimit.Result {
	return ratelimit.Result{Limit: limit, Remaining: 0, ResetSeconds: reset, RetryAfterSeconds: retryAfter}
}

// --- token bucket -----------------------------------------------------------

// AC-1.1, AC-1.2: burst at one instant, then an empty bucket.
func TestTokenBucketBurstThenDeny(t *testing.T) {
	c := newChecker(t)
	l := tbLimit(5, 5)
	for i := int64(4); i >= 0; i-- {
		c.expect(t0, l, allow(5, i, 1))
	}
	c.expect(t0, l, deny(5, 1, 1)) // Retry-After = ceil(0.2 s) = 1 (A5 minimum 1)
}

// AC-1.3 and R1: exactly 1 s at rate 5 refills exactly 5 tokens.
func TestTokenBucketRefillIsExact(t *testing.T) {
	c := newChecker(t)
	l := tbLimit(5, 5)
	for range 5 {
		c.at(t0, l)
	}
	for i := int64(4); i >= 0; i-- {
		c.expect(t0+sec, l, allow(5, i, 1))
	}
	c.expect(t0+sec, l, deny(5, 1, 1))
}

// Exact boundary: at rate 5 a token takes 200,000 µs. One µs early is a DENY.
func TestTokenBucketExactBoundary(t *testing.T) {
	c := newChecker(t)
	l := tbLimit(5, 1)
	c.expect(t0, l, allow(1, 0, 1))
	c.expect(t0+199_999, l, deny(1, 1, 1))
	c.expect(t0+200_000, l, allow(1, 0, 1))
}

// R2: 16-digit numbers are stored exactly, not as 1.729e+15.
func TestTokenBucketStoresExactIntegers(t *testing.T) {
	c := newChecker(t)
	c.at(t0, tbLimit(3, 10))
	got := c.rdb.HMGet(context.Background(), tbKey(c.key), "tokens", "ts").Val()
	if got[0] != "9000000" || got[1] != strconv.FormatInt(t0, 10) {
		t.Errorf("stored tokens, ts = %v, %v; want 9000000, %d", got[0], got[1], t0)
	}
}

// Refill after a long idle period is capped at burst.
func TestTokenBucketRefillAfterIdleIsCapped(t *testing.T) {
	c := newChecker(t)
	l := tbLimit(10, 3)
	for range 3 {
		c.at(t0, l)
	}
	c.expect(t0, l, deny(3, 1, 1))
	c.expect(t0+3600*sec, l, allow(3, 2, 1)) // full (3), minus this request
}

// A11: TTL = time until full, so expiry can't change an answer.
func TestTokenBucketTTL(t *testing.T) {
	c := newChecker(t)
	c.at(t0, tbLimit(5, 5)) // 1 token missing → full again in 200 ms
	pttl := c.rdb.PTTL(context.Background(), tbKey(c.key)).Val().Milliseconds()
	if pttl <= 0 || pttl > 200 {
		t.Errorf("PTTL = %d ms, want (0, 200]", pttl)
	}
}

// A9: a lowered burst caps the kept tokens.
func TestTokenBucketLoweredBurstCapsTokens(t *testing.T) {
	c := newChecker(t)
	c.expect(t0, tbLimit(1, 10), allow(10, 9, 1))
	// 9 tokens kept, capped to 5, minus this request → 4. Full again in 1 s at rate 1.
	c.expect(t0, tbLimit(1, 5), allow(5, 4, 1))
}

// R6: the Redis clock stepping backwards neither errors nor adds tokens.
func TestTokenBucketClockBackwards(t *testing.T) {
	c := newChecker(t)
	l := tbLimit(1, 1)
	c.expect(t0, l, allow(1, 0, 1))
	c.expect(t0-10*sec, l, deny(1, 1, 1))
	c.expect(t0-10*sec+999_999, l, deny(1, 1, 1))
	c.expect(t0-10*sec+sec, l, allow(1, 0, 1))
}

// Header math with a fractional rate: 0.5 tokens/s → one token per 2 s.
func TestTokenBucketFractionalRateHeaders(t *testing.T) {
	c := newChecker(t)
	l := tbLimit(0.5, 2)
	c.expect(t0, l, allow(2, 1, 2))    // 1 token missing → 2 s to full
	c.expect(t0, l, allow(2, 0, 4))    // 2 missing → 4 s
	c.expect(t0, l, deny(2, 4, 2))     // next token in 2 s
	c.expect(t0+sec, l, deny(2, 3, 1)) // half a token now; 1 s to the next whole one
	c.expect(t0+2*sec, l, allow(2, 0, 4))
}

// Very low rates must still refill when checked often: the sub-micro-token
// remainder is carried in ts instead of being thrown away on every check.
func TestTokenBucketCarryPreventsStarvation(t *testing.T) {
	c := newChecker(t)
	ctx := context.Background()
	// rate = 2^-13 tokens/s (exact in binary): one micro-token per 8,192 µs.
	l := tbLimit(0.0001220703125, 1)
	c.at(t0, l) // tokens 0, ts t0

	c.at(t0+4_096, l) // gained floor(0.5) = 0; those 4,096 µs must not be lost
	if got := c.rdb.HMGet(ctx, tbKey(c.key), "tokens", "ts").Val(); got[0] != "0" || got[1] != strconv.FormatInt(t0, 10) {
		t.Fatalf("after 4,096 µs: tokens, ts = %v, %v; want 0, %d", got[0], got[1], t0)
	}
	c.at(t0+12_288, l) // gained floor(1.5) = 1, carry 4,096 µs
	if got := c.rdb.HMGet(ctx, tbKey(c.key), "tokens", "ts").Val(); got[0] != "1" || got[1] != strconv.FormatInt(t0+8_192, 10) {
		t.Fatalf("after 12,288 µs: tokens, ts = %v, %v; want 1, %d", got[0], got[1], t0+8_192)
	}
}

// Property: over many random check times, allows never exceed burst + rate × elapsed
// (NFR-2), and stay close to it when the client always asks (NFR-2b).
func TestTokenBucketNeverOverAllows(t *testing.T) {
	for _, l := range []ratelimit.Limit{tbLimit(50, 5), tbLimit(0.37, 3), tbLimit(1000, 20)} {
		t.Run(formatRate(l.Rate), func(t *testing.T) {
			c := newChecker(t)
			rng := rand.New(rand.NewPCG(1, 2))
			meanGap := int64(float64(sec) / l.Rate / 4) // ~4 checks per token, so we see DENYs
			now, allows := t0, int64(0)
			for range 3000 {
				now += rng.Int64N(2*meanGap + 1)
				if c.at(now, l).Allowed {
					allows++
				}
			}
			bound := float64(l.Burst) + l.Rate*float64(now-t0)/float64(sec)
			if float64(allows) > bound {
				t.Fatalf("allows = %d > bound %.3f (over-allow)", allows, bound)
			}
			if float64(allows) < 0.95*bound {
				t.Errorf("allows = %d < 95%% of bound %.3f (too strict)", allows, bound)
			}
		})
	}
}

// --- sliding window ---------------------------------------------------------

// AC-6.1, AC-6.2 and the exact window edge: rate 5, burst 5 → 5 per 1 s window.
func TestSlidingWindowBasic(t *testing.T) {
	c := newChecker(t)
	l := swLimit(5, 5)
	// One µs apart, so no score is bumped (a bump would push Reset to 2 s).
	for i := range int64(5) {
		c.expect(t0+i, l, allow(5, 4-i, 1))
	}
	// At t0+0.5 s the oldest entry (t0) leaves at t0+1 s.
	c.expect(t0+sec/2, l, deny(5, 1, 1))
	c.expect(t0+sec-1, l, deny(5, 1, 1)) // 1 µs before the first entry leaves
	c.expect(t0+sec, l, allow(5, 0, 1))  // entry t0 left; t0+1..t0+4 still count
}

// R3: N allows in the same µs give N distinct entries (no lost entries → no over-allow).
func TestSlidingWindowSameMicrosecond(t *testing.T) {
	c := newChecker(t)
	l := swLimit(100, 50)
	for range 50 {
		if !c.at(t0, l).Allowed {
			t.Fatal("unexpected DENY before the limit")
		}
	}
	if n := c.rdb.ZCard(context.Background(), swKey(c.key)).Val(); n != 50 {
		t.Fatalf("ZCARD = %d, want 50", n)
	}
	if c.at(t0, l).Allowed {
		t.Fatal("51st request in the same µs was allowed")
	}
}

// AC-6.4: DENYs are not logged, so they don't extend the block.
func TestSlidingWindowDeniesAreNotRecorded(t *testing.T) {
	c := newChecker(t)
	l := swLimit(2, 2) // window 1 s
	c.at(t0, l)
	c.at(t0, l)
	for i := range int64(100) {
		c.at(t0+1+i*1000, l)
	}
	if n := c.rdb.ZCard(context.Background(), swKey(c.key)).Val(); n != 2 {
		t.Fatalf("ZCARD = %d after denies, want 2", n)
	}
	c.expect(t0+sec, l, allow(2, 0, 1)) // entry t0 left the window on time
}

// AC-6.3 / NFR-2: no window of length burst/rate ever holds more than burst allows.
func TestSlidingWindowNeverOverAllows(t *testing.T) {
	c := newChecker(t)
	l := swLimit(3, 7) // window = ceil(7/3 s) = 2,333,334 µs
	window := int64(2_333_334)
	rng := rand.New(rand.NewPCG(3, 4))

	var allowed []int64
	now := t0
	for range 3000 {
		now += rng.Int64N(30_000) // ~65 asks/s: a freed slot is taken within ~15 ms
		if c.at(now, l).Allowed {
			allowed = append(allowed, now)
		}
	}
	// allowed is sorted; any window holding > limit allows would contain
	// allowed[i] and allowed[i+limit] less than one window apart.
	for i := 0; i+int(l.Burst) < len(allowed); i++ {
		if allowed[i+int(l.Burst)]-allowed[i] < window {
			t.Fatalf("allows at %d and %d (%d apart) put %d allows in one window",
				allowed[i]-t0, allowed[i+int(l.Burst)]-t0, allowed[i+int(l.Burst)]-allowed[i], l.Burst+1)
		}
	}
	// Not too strict either: a 3/s client asking far more often gets about 3/s.
	bound := float64(l.Burst) * float64((now-t0)/window+1)
	if float64(len(allowed)) < 0.95*float64(l.Rate)*float64(now-t0)/float64(sec) || float64(len(allowed)) > bound {
		t.Errorf("allows = %d for %.1f s, want about %.0f/s", len(allowed), float64(now-t0)/float64(sec), l.Rate)
	}
}

// AC-6.5 with a lowered limit: Retry-After uses entry count-limit, not the oldest.
func TestSlidingWindowLoweredLimit(t *testing.T) {
	c := newChecker(t)
	for i := range int64(5) {
		c.at(t0+i*100_000, swLimit(5, 5)) // entries at 0, 0.1, ..., 0.4 s
	}
	// Limit 3, window still 1 s. 5 entries ≥ 3: DENY. A slot frees when 3 entries
	// have left, i.e. when the entry at index 2 (t0+0.2 s) leaves at t0+1.2 s.
	c.expect(t0+500_000, swLimit(3, 3), deny(3, 1, 1)) // 0.7 s → 1
	c.expect(t0+1_199_999, swLimit(3, 3), deny(3, 1, 1))
	c.expect(t0+1_200_000, swLimit(3, 3), allow(3, 0, 1))
}

func TestSlidingWindowTTL(t *testing.T) {
	c := newChecker(t)
	c.at(t0, swLimit(5, 5)) // window 1 s
	pttl := c.rdb.PTTL(context.Background(), swKey(c.key)).Val().Milliseconds()
	if pttl <= 0 || pttl > 1000 {
		t.Errorf("PTTL = %d ms, want (0, 1000]", pttl)
	}
}

// R6: entries "from the future" keep the key strict until real time catches up.
func TestSlidingWindowClockBackwards(t *testing.T) {
	c := newChecker(t)
	l := swLimit(1, 1)
	c.expect(t0, l, allow(1, 0, 1))
	c.expect(t0-5*sec, l, deny(1, 6, 6))
	c.expect(t0+sec, l, allow(1, 0, 1))
}

// --- both modes -------------------------------------------------------------

// Safety net for default-mode changes: each check script deletes the other mode's state.
func TestCheckScriptsDiscardOtherModeState(t *testing.T) {
	c := newChecker(t)
	ctx := context.Background()

	c.at(t0, tbLimit(1, 1))
	c.expect(t0, swLimit(1, 1), allow(1, 0, 1)) // fresh: the drained bucket is not reused
	if c.rdb.Exists(ctx, tbKey(c.key)).Val() != 0 {
		t.Error("sliding_window check left the token bucket state behind")
	}
	c.expect(t0, tbLimit(1, 1), allow(1, 0, 1))
	if c.rdb.Exists(ctx, swKey(c.key)).Val() != 0 {
		t.Error("token_bucket check left the sliding window state behind")
	}
}
