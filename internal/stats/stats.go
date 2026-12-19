// Package stats records per-client ALLOW/DENY counts for the dashboard
// (stretch goal). Counts are cluster-wide: every instance adds its own counts to
// per-second buckets in Redis, and the dashboard reads those buckets back.
//
// Stats are best effort and never affect a decision:
//   - Record only touches an in-memory map, so the check path does no extra I/O.
//   - A background goroutine flushes once a second. If Redis is down the batch is
//     dropped (the Prometheus counters still count every decision).
package stats

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/Faisal-Abdo/token-rate-limiter/internal/ratelimit"
)

const (
	bucketPrefix = "rl:stats:" // + unix second (Redis time) → hash of "a:<key>" / "d:<key>" counters
	instancesKey = "rl:instances"

	// MaxWindow is the longest window the dashboard can ask for, in seconds.
	MaxWindow = 120
	// bucketTTL outlives MaxWindow so a slow reader never finds a bucket missing.
	bucketTTL = (MaxWindow + 10) * time.Second
	// instanceTTL is how long an instance counts as alive after its last flush.
	instanceTTL = 15

	// maxKeysPerInterval bounds memory and Redis work per flush. Further distinct
	// keys in the same interval are folded into OtherKey.
	maxKeysPerInterval = 5000
	// OtherKey is the pseudo-client that collects keys beyond the cap.
	OtherKey = "(other)"

	flushTimeout = time.Second // background work, so not the 50 ms hot-path budget
)

type counts struct{ allowed, denied int64 }

// Recorder collects decisions in memory and flushes them to Redis.
// A nil *Recorder is valid and records nothing.
type Recorder struct {
	rdb *redis.Client
	id  string
	log *slog.Logger

	mu  sync.Mutex
	cur map[string]*counts
}

// NewRecorder returns a Recorder that identifies itself as instanceID.
func NewRecorder(rdb *redis.Client, instanceID string, log *slog.Logger) *Recorder {
	return &Recorder{rdb: rdb, id: instanceID, log: log, cur: make(map[string]*counts)}
}

// Record counts one decision for key. It never blocks on I/O.
func (r *Recorder) Record(key string, allowed bool) {
	if r == nil {
		return
	}
	r.mu.Lock()
	c := r.cur[key]
	if c == nil {
		if len(r.cur) >= maxKeysPerInterval {
			key = OtherKey
			c = r.cur[key]
		}
		if c == nil {
			c = &counts{}
			r.cur[key] = c
		}
	}
	if allowed {
		c.allowed++
	} else {
		c.denied++
	}
	r.mu.Unlock()
}

// Run flushes every interval until ctx ends, then flushes once more so a clean
// shutdown loses nothing. It returns when done.
func (r *Recorder) Run(ctx context.Context, interval time.Duration) {
	if r == nil {
		return
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	failing := false
	for {
		select {
		case <-ctx.Done():
			_ = r.Flush(context.Background())
			return
		case <-t.C:
			err := r.Flush(ctx)
			// Log on the transition only, not once per second during an outage.
			if err != nil && !failing {
				r.log.Warn("stats flush failed; dashboard data is dropped until Redis is back", "err", err)
			} else if err == nil && failing {
				r.log.Info("stats flush recovered")
			}
			failing = err != nil
		}
	}
}

// Flush writes the counts gathered since the last flush and refreshes this
// instance's heartbeat. The batch is dropped if the write fails.
func (r *Recorder) Flush(ctx context.Context) error {
	r.mu.Lock()
	batch := r.cur
	r.cur = make(map[string]*counts, len(batch))
	r.mu.Unlock()

	ctx, cancel := context.WithTimeout(ctx, flushTimeout)
	defer cancel()

	// Redis time, not this host's clock: all instances then agree on the bucket
	// (the same reason the limiter itself uses Redis time, ADR-0003).
	now, err := r.rdb.Time(ctx).Result()
	if err != nil {
		return fmt.Errorf("stats flush: %w", err)
	}
	sec := now.Unix()
	bucket := bucketPrefix + strconv.FormatInt(sec, 10)

	pipe := r.rdb.Pipeline()
	for key, c := range batch {
		if c.allowed > 0 {
			pipe.HIncrBy(ctx, bucket, "a:"+key, c.allowed)
		}
		if c.denied > 0 {
			pipe.HIncrBy(ctx, bucket, "d:"+key, c.denied)
		}
	}
	if len(batch) > 0 {
		pipe.Expire(ctx, bucket, bucketTTL)
	}
	pipe.ZAdd(ctx, instancesKey, redis.Z{Score: float64(sec), Member: r.id})
	pipe.ZRemRangeByScore(ctx, instancesKey, "-inf", strconv.FormatInt(sec-instanceTTL, 10))
	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("stats flush: %w", err)
	}
	return nil
}

// Reader builds dashboard snapshots from the buckets in Redis.
type Reader struct {
	rdb     *redis.Client
	timeout time.Duration
}

// NewReader returns a Reader. timeout bounds each Redis round-trip.
func NewReader(rdb *redis.Client, timeout time.Duration) *Reader {
	return &Reader{rdb: rdb, timeout: timeout}
}

// Snapshot returns the last windowSeconds complete seconds (1..MaxWindow),
// across all instances. The current, still-filling second is left out.
func (rd *Reader) Snapshot(ctx context.Context, windowSeconds int) (Snapshot, error) {
	if windowSeconds < 1 || windowSeconds > MaxWindow {
		return Snapshot{}, &ratelimit.ValidationError{
			Field:   "window",
			Message: fmt.Sprintf("window must be an integer from 1 to %d seconds", MaxWindow),
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 2*rd.timeout)
	defer cancel()

	now, err := rd.rdb.Time(ctx).Result()
	if err != nil {
		return Snapshot{}, storeErr(err)
	}
	sec := now.Unix()

	pipe := rd.rdb.Pipeline()
	cmds := make([]*redis.MapStringStringCmd, windowSeconds)
	for i := range cmds {
		t := sec - int64(windowSeconds) + int64(i) // oldest first, ending at sec-1
		cmds[i] = pipe.HGetAll(ctx, bucketPrefix+strconv.FormatInt(t, 10))
	}
	alive := pipe.ZCount(ctx, instancesKey, strconv.FormatInt(sec-instanceTTL, 10), "+inf")
	if _, err := pipe.Exec(ctx); err != nil {
		return Snapshot{}, storeErr(err)
	}

	buckets := make([]map[string]string, windowSeconds)
	for i, c := range cmds {
		buckets[i] = c.Val()
	}
	return aggregate(sec, buckets, alive.Val()), nil
}

func storeErr(err error) error {
	return fmt.Errorf("%w: %w", ratelimit.ErrStoreUnavailable, err)
}
