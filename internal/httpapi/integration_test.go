package httpapi

// Integration tests: the real handlers + real redisstore, through HTTP.
// They use the Redis at RL_TEST_REDIS_ADDR when set, and an in-process
// miniredis otherwise. miniredis is good enough for wiring and HTTP behavior,
// but only a real Redis proves the Lua math (see redisstore/scripts_test.go).

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	"github.com/Faisal-Abdo/token-rate-limiter/internal/config"
	"github.com/Faisal-Abdo/token-rate-limiter/internal/metrics"
	"github.com/Faisal-Abdo/token-rate-limiter/internal/ratelimit"
	"github.com/Faisal-Abdo/token-rate-limiter/internal/redisstore"
)

const itTimeout = 2 * time.Second // generous: these tests are about behavior, not speed

// stack is one "process": its own Redis client, stores, metrics and handlers.
type stack struct {
	public, admin http.Handler
}

func newStack(t *testing.T, redisAddr string) *stack {
	t.Helper()
	rdb := redisstore.NewClient(config.Redis{Addr: redisAddr, Timeout: itTimeout})
	t.Cleanup(func() { rdb.Close() })
	m := metrics.New()
	log := slog.New(slog.NewJSONHandler(io.Discard, nil))
	ping := func(ctx context.Context) error { return redisstore.Ping(ctx, rdb, itTimeout) }
	configs := redisstore.NewConfigStore(rdb, itTimeout, defaultLimit.Mode)
	checker := ratelimit.NewChecker(configs, redisstore.NewLimiter(rdb, itTimeout), defaultLimit)
	return &stack{
		public: NewPublicHandler(checker, ping, m, log),
		admin:  NewAdminHandler(configs, ping, m, log),
	}
}

func redisAddr(t *testing.T) string {
	t.Helper()
	if addr := os.Getenv("RL_TEST_REDIS_ADDR"); addr != "" {
		return addr
	}
	return miniredis.RunT(t).Addr()
}

var itSeq atomic.Int64

// itKey is unique per test so runs against a shared Redis never collide.
// Its state expires by TTL; configs are removed explicitly.
func itKey(t *testing.T, s *stack) string {
	k := fmt.Sprintf("it-%s-%d-%d", t.Name(), time.Now().UnixNano(), itSeq.Add(1))
	t.Cleanup(func() { serve(s.admin, "DELETE", "/admin/v1/clients/"+k, "") })
	return k
}

func serve(h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
	return rec
}

func check(s *stack, key string) *httptest.ResponseRecorder {
	return serve(s.public, "POST", "/v1/check", `{"key":"`+key+`"}`)
}

func putConfig(t *testing.T, s *stack, key, body string) {
	t.Helper()
	if rec := serve(s.admin, "PUT", "/admin/v1/clients/"+key, body); rec.Code != http.StatusOK {
		t.Fatalf("PUT %s = %d %s", key, rec.Code, rec.Body)
	}
}

// AC-1.1, AC-1.2, AC-1.4, AC-3.1.
func TestIntegrationTokenBucket(t *testing.T) {
	s := newStack(t, redisAddr(t))
	alice := itKey(t, s)
	putConfig(t, s, alice, `{"rate":5,"burst":5,"mode":"token_bucket"}`)

	for i := 4; i >= 0; i-- {
		rec := check(s, alice)
		if rec.Code != http.StatusOK {
			t.Fatalf("check %d = %d, want 200", 5-i, rec.Code)
		}
		if got := rec.Header().Get("X-RateLimit-Remaining"); got != fmt.Sprint(i) {
			t.Errorf("check %d: Remaining = %s, want %d", 5-i, got, i)
		}
		if rec.Header().Get("X-RateLimit-Limit") != "5" || rec.Header().Get("X-RateLimit-Reset") != "1" {
			t.Errorf("check %d: headers = %v", 5-i, rec.Header())
		}
	}
	rec := check(s, alice)
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "1" || rec.Header().Get("X-RateLimit-Remaining") != "0" {
		t.Fatalf("6th check = %d %v, want 429 with Retry-After 1, Remaining 0", rec.Code, rec.Header())
	}
	if !strings.Contains(rec.Body.String(), `"decision":"DENY"`) {
		t.Errorf("body = %s", rec.Body)
	}
}

// AC-2.1, AC-2.2.
func TestIntegrationDefaultLimitThenConfig(t *testing.T) {
	s := newStack(t, redisAddr(t))
	bob := itKey(t, s)

	allows := 0
	for range 21 {
		rec := check(s, bob)
		if rec.Header().Get("X-RateLimit-Limit") != "20" {
			t.Fatalf("Limit = %q, want default burst 20", rec.Header().Get("X-RateLimit-Limit"))
		}
		if rec.Code == http.StatusOK {
			allows++
		}
	}
	if allows != 20 {
		t.Fatalf("allows = %d of 21, want 20", allows)
	}

	// Same mode, lower burst: the bucket is kept (empty), and capped at the new burst.
	putConfig(t, s, bob, `{"rate":1,"burst":3,"mode":"token_bucket"}`)
	if rec := check(s, bob); rec.Code != http.StatusTooManyRequests || rec.Header().Get("X-RateLimit-Limit") != "3" {
		t.Fatalf("after PUT: %d Limit=%s, want 429 under the new config", rec.Code, rec.Header().Get("X-RateLimit-Limit"))
	}
}

// A9 / R8: a mode change starts fresh; DELETE falls back to the default, also fresh (A10).
func TestIntegrationModeChangeAndDelete(t *testing.T) {
	s := newStack(t, redisAddr(t))
	k := itKey(t, s)
	putConfig(t, s, k, `{"rate":1,"burst":2,"mode":"token_bucket"}`)
	check(s, k)
	check(s, k)
	if rec := check(s, k); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("drained bucket: %d, want 429", rec.Code)
	}

	putConfig(t, s, k, `{"rate":1,"burst":2,"mode":"sliding_window"}`)
	if rec := check(s, k); rec.Code != http.StatusOK || rec.Header().Get("X-RateLimit-Remaining") != "1" {
		t.Fatalf("after mode change: %d Remaining=%s, want a fresh window", rec.Code, rec.Header().Get("X-RateLimit-Remaining"))
	}

	if rec := serve(s.admin, "DELETE", "/admin/v1/clients/"+k, ""); rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE = %d", rec.Code)
	}
	if rec := check(s, k); rec.Code != http.StatusOK || rec.Header().Get("X-RateLimit-Remaining") != "19" {
		t.Fatalf("after delete: %d Remaining=%s, want a full default bucket", rec.Code, rec.Header().Get("X-RateLimit-Remaining"))
	}
}

// AC-6.1: sliding window through HTTP.
func TestIntegrationSlidingWindow(t *testing.T) {
	s := newStack(t, redisAddr(t))
	dave := itKey(t, s)
	putConfig(t, s, dave, `{"rate":5,"burst":5,"mode":"sliding_window"}`)
	for i := range 5 {
		if rec := check(s, dave); rec.Code != http.StatusOK {
			t.Fatalf("check %d = %d, want 200", i+1, rec.Code)
		}
	}
	rec := check(s, dave)
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "1" {
		t.Fatalf("6th = %d Retry-After=%s, want 429 and 1", rec.Code, rec.Header().Get("Retry-After"))
	}
}

// AC-4.1, AC-4.2: a new process (new handler stack, same Redis) sees the same state.
func TestIntegrationSurvivesRestart(t *testing.T) {
	addr := redisAddr(t)
	first := newStack(t, addr)
	alice := itKey(t, first)
	putConfig(t, first, alice, `{"rate":1,"burst":10,"mode":"token_bucket"}`)
	for range 10 {
		check(first, alice)
	}

	second := newStack(t, addr) // "restarted" service
	if rec := check(second, alice); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("after restart: %d, want 429 (bucket must not reset to full)", rec.Code)
	}
	if rec := serve(second.admin, "GET", "/admin/v1/clients", ""); !strings.Contains(rec.Body.String(), `"key":"`+alice+`"`) {
		t.Errorf("config missing after restart: %s", rec.Body)
	}
}

// AC-5.1: 1,000 simultaneous checks on a burst-100 bucket allow exactly 100,
// plus at most what the refill (rate 1/s) adds while the test runs.
func TestIntegrationNoDoubleSpend(t *testing.T) {
	s := newStack(t, redisAddr(t))
	carol := itKey(t, s)
	putConfig(t, s, carol, `{"rate":1,"burst":100,"mode":"token_bucket"}`)

	var allows, denies, other atomic.Int64
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range 1000 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start // release all goroutines at once
			switch check(s, carol).Code {
			case http.StatusOK:
				allows.Add(1)
			case http.StatusTooManyRequests:
				denies.Add(1)
			default:
				other.Add(1)
			}
		}()
	}
	began := time.Now()
	close(start)
	wg.Wait()
	elapsed := time.Since(began)

	bound := 100 + int64(elapsed.Seconds()*1) // NFR-2: burst + rate × elapsed
	if other.Load() != 0 {
		t.Fatalf("%d responses were neither 200 nor 429", other.Load())
	}
	if a := allows.Load(); a < 100 || a > bound {
		t.Fatalf("allows = %d (denies %d) in %s, want 100..%d", a, denies.Load(), elapsed, bound)
	}
}

// AC-7.1, AC-7.2: Redis down → 503 (never 200/429); back up → normal answers,
// without restarting the service. Always uses miniredis, which can be stopped.
func TestIntegrationRedisOutageAndRecovery(t *testing.T) {
	mr := miniredis.RunT(t)
	s := newStack(t, mr.Addr())
	key := "outage-test"

	if rec := check(s, key); rec.Code != http.StatusOK {
		t.Fatalf("before outage: %d, want 200", rec.Code)
	}

	mr.Close()
	for i := range 3 {
		rec := check(s, key)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("check %d with Redis down = %d, want 503", i, rec.Code)
		}
		assertNoRateLimitHeaders(t, rec)
	}
	if rec := serve(s.admin, "GET", "/healthz", ""); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("healthz with Redis down = %d, want 503", rec.Code)
	}
	if rec := serve(s.admin, "GET", "/admin/v1/clients", ""); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("admin list with Redis down = %d, want 503 (AC-3.5)", rec.Code)
	}

	if err := mr.Restart(); err != nil {
		t.Fatal(err)
	}
	// A pooled connection may still be dead for a request or two (design §7.3).
	var last int
	for range 5 {
		if last = check(s, key).Code; last == http.StatusOK {
			break
		}
	}
	if last != http.StatusOK {
		t.Fatalf("after Redis came back: %d, want 200", last)
	}
	if rec := serve(s.public, "GET", "/healthz", ""); rec.Code != http.StatusOK {
		t.Errorf("healthz after recovery = %d, want 200", rec.Code)
	}
}

// Redis that never answers: a closed port gives 503 within the timeout budget.
func TestIntegrationClosedPort(t *testing.T) {
	rdb := redisstore.NewClient(config.Redis{Addr: "127.0.0.1:1", Timeout: 50 * time.Millisecond})
	defer rdb.Close()
	configs := redisstore.NewConfigStore(rdb, 50*time.Millisecond, ratelimit.ModeTokenBucket)
	checker := ratelimit.NewChecker(configs, redisstore.NewLimiter(rdb, 50*time.Millisecond), defaultLimit)
	h := NewPublicHandler(checker, func(context.Context) error { return nil }, metrics.New(), slog.New(slog.NewJSONHandler(io.Discard, nil)))

	began := time.Now()
	rec := serve(h, "POST", "/v1/check", `{"key":"alice"}`)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
	if d := time.Since(began); d > time.Second {
		t.Errorf("took %s; a refused connection should fail fast", d)
	}
}
