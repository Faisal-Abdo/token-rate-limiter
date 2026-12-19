package httpapi

// Distributed-mode tests (stretch goal). Each "instance" is a full handler stack
// with its own Redis client, like a separate process, all sharing one Redis.
// They use RL_TEST_REDIS_ADDR when set and miniredis otherwise.

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"math"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Faisal-Abdo/token-rate-limiter/internal/config"
	"github.com/Faisal-Abdo/token-rate-limiter/internal/metrics"
	"github.com/Faisal-Abdo/token-rate-limiter/internal/ratelimit"
	"github.com/Faisal-Abdo/token-rate-limiter/internal/redisstore"
	"github.com/Faisal-Abdo/token-rate-limiter/internal/stats"
)

type instance struct {
	stack
	rec *stats.Recorder
}

func newInstance(t *testing.T, addr, id string) *instance {
	t.Helper()
	rdb := redisstore.NewClient(config.Redis{Addr: addr, Timeout: itTimeout})
	t.Cleanup(func() { rdb.Close() })
	log := slog.New(slog.NewJSONHandler(io.Discard, nil))
	m := metrics.New()
	ping := func(ctx context.Context) error { return redisstore.Ping(ctx, rdb, itTimeout) }
	configs := redisstore.NewConfigStore(rdb, itTimeout, defaultLimit.Mode)
	checker := ratelimit.NewChecker(configs, redisstore.NewLimiter(rdb, itTimeout), defaultLimit)
	rec := stats.NewRecorder(rdb, id, log)
	return &instance{
		stack: stack{
			public: NewPublicHandler(checker, ping, m, log, WithRecorder(rec)),
			admin:  NewAdminHandler(configs, ping, m, log, WithStats(stats.NewReader(rdb, itTimeout))),
		},
		rec: rec,
	}
}

func newCluster(t *testing.T, n int) []*instance {
	t.Helper()
	addr := redisAddr(t)
	out := make([]*instance, n)
	for i := range out {
		out[i] = newInstance(t, addr, "test-"+t.Name()+"-"+string(rune('a'+i)))
	}
	return out
}

// hammer sends total checks for key, all released at once, spread round-robin
// over the instances. It returns allows, denies and the elapsed time.
func hammer(cluster []*instance, key string, total int) (allows, denies int64, elapsed time.Duration, other int64) {
	var a, d, o atomic.Int64
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range total {
		wg.Add(1)
		inst := cluster[i%len(cluster)]
		go func() {
			defer wg.Done()
			<-start
			switch check(&inst.stack, key).Code {
			case http.StatusOK:
				a.Add(1)
			case http.StatusTooManyRequests:
				d.Add(1)
			default:
				o.Add(1)
			}
		}()
	}
	began := time.Now()
	close(start)
	wg.Wait()
	return a.Load(), d.Load(), time.Since(began), o.Load()
}

// Brief stretch goal: several instances share state correctly. 1500 simultaneous
// checks on ONE key, spread over 3 instances, must never exceed burst + rate × elapsed.
func TestClusterTokenBucketNoDoubleSpend(t *testing.T) {
	cluster := newCluster(t, 3)
	key := itKey(t, &cluster[0].stack)
	putConfig(t, &cluster[0].stack, key, `{"rate":1,"burst":100,"mode":"token_bucket"}`)

	allows, denies, elapsed, other := hammer(cluster, key, 1500)

	bound := 100 + int64(math.Ceil(elapsed.Seconds())) // burst + rate × elapsed, rounded up
	if other != 0 {
		t.Fatalf("%d responses were neither 200 nor 429", other)
	}
	if allows < 100 || allows > bound {
		t.Fatalf("allows = %d (denies %d) in %s across 3 instances, want 100..%d", allows, denies, elapsed, bound)
	}
}

func TestClusterSlidingWindowNoDoubleSpend(t *testing.T) {
	cluster := newCluster(t, 3)
	key := itKey(t, &cluster[0].stack)
	putConfig(t, &cluster[0].stack, key, `{"rate":50,"burst":50,"mode":"sliding_window"}`) // 1 s window, 50 per window

	allows, denies, elapsed, other := hammer(cluster, key, 1500)

	bound := 50 * int64(math.Ceil(elapsed.Seconds())) // NFR-2: limit × ceil(span / window)
	if other != 0 {
		t.Fatalf("%d responses were neither 200 nor 429", other)
	}
	if allows < 50 || allows > bound {
		t.Fatalf("allows = %d (denies %d) in %s across 3 instances, want 50..%d", allows, denies, elapsed, bound)
	}
}

// Config written through one instance is what every other instance enforces, at
// once (no per-instance cache), including a mode change and a delete.
func TestClusterSharesConfig(t *testing.T) {
	cluster := newCluster(t, 3)
	a, b, c := &cluster[0].stack, &cluster[1].stack, &cluster[2].stack
	key := itKey(t, a)

	putConfig(t, a, key, `{"rate":5,"burst":7,"mode":"token_bucket"}`)
	for name, s := range map[string]*stack{"b": b, "c": c} {
		rec := check(s, key)
		if got := rec.Header().Get("X-RateLimit-Limit"); rec.Code != http.StatusOK || got != "7" {
			t.Errorf("instance %s: %d, limit %q; want 200 and 7", name, rec.Code, got)
		}
		if rec := serve(s.admin, "GET", "/admin/v1/clients/"+key, ""); rec.Code != http.StatusOK {
			t.Errorf("instance %s cannot read the config written elsewhere: %d", name, rec.Code)
		}
	}

	putConfig(t, b, key, `{"rate":2,"burst":3,"mode":"sliding_window"}`) // change via another instance
	if got := check(c, key).Header().Get("X-RateLimit-Limit"); got != "3" {
		t.Errorf("after a mode change on b, instance c reports limit %q, want 3", got)
	}

	if rec := serve(c.admin, "DELETE", "/admin/v1/clients/"+key, ""); rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE via c = %d", rec.Code)
	}
	if rec := serve(a.admin, "GET", "/admin/v1/clients/"+key, ""); rec.Code != http.StatusNotFound {
		t.Errorf("after delete via c, GET via a = %d, want 404", rec.Code)
	}
}

// The dashboard is cluster-wide: counts from every instance add up in one view.
func TestClusterDashboardSeesAllInstances(t *testing.T) {
	cluster := newCluster(t, 3)
	key := itKey(t, &cluster[0].stack)
	putConfig(t, &cluster[0].stack, key, `{"rate":1,"burst":10,"mode":"token_bucket"}`)

	const total = 60
	for i := range total {
		check(&cluster[i%3].stack, key)
	}
	for _, inst := range cluster {
		if err := inst.rec.Flush(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(1100 * time.Millisecond) // the second the counts landed in must be over

	// Read through a different instance than any single writer to prove the view is shared.
	rec := serve(cluster[2].admin, "GET", "/admin/v1/stats?window=10", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("stats = %d %s", rec.Code, rec.Body)
	}
	var snap stats.Snapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil {
		t.Fatal(err)
	}
	var mine *stats.Client
	for i := range snap.Clients {
		if snap.Clients[i].Key == key {
			mine = &snap.Clients[i]
		}
	}
	if mine == nil {
		t.Fatalf("client %q missing from the dashboard: %+v", key, snap.Clients)
	}
	if got := mine.Allowed + mine.Denied; got != total {
		t.Errorf("dashboard counted %d decisions for the key, want %d (all three instances)", got, total)
	}
	if mine.Allowed < 10 || mine.Denied == 0 {
		t.Errorf("allowed %d denied %d, want a burst of 10 allowed and the rest denied", mine.Allowed, mine.Denied)
	}
	if snap.Instances < 3 {
		t.Errorf("instances = %d, want at least 3", snap.Instances)
	}
}
