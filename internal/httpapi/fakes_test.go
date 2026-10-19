package httpapi

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/Faisal-Abdo/token-rate-limiter/internal/metrics"
	"github.com/Faisal-Abdo/token-rate-limiter/internal/ratelimit"
)

// fakeStore is an in-memory ConfigStore. err, when set, is returned by every method.
type fakeStore struct {
	mu     sync.Mutex
	limits map[string]ratelimit.Limit
	err    error
	puts   int
}

func newFakeStore() *fakeStore { return &fakeStore{limits: map[string]ratelimit.Limit{}} }

func (f *fakeStore) Get(_ context.Context, key string) (ratelimit.Limit, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return ratelimit.Limit{}, f.err
	}
	l, ok := f.limits[key]
	if !ok {
		return ratelimit.Limit{}, ratelimit.ErrNotFound
	}
	return l, nil
}

func (f *fakeStore) Put(_ context.Context, key string, l ratelimit.Limit) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.puts++
	if f.err != nil {
		return f.err
	}
	f.limits[key] = l
	return nil
}

func (f *fakeStore) Delete(_ context.Context, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	if _, ok := f.limits[key]; !ok {
		return ratelimit.ErrNotFound
	}
	delete(f.limits, key)
	return nil
}

func (f *fakeStore) List(context.Context) (map[string]ratelimit.Limit, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	out := make(map[string]ratelimit.Limit, len(f.limits))
	for k, v := range f.limits {
		out[k] = v
	}
	return out, nil
}

// fakeLimiter returns a fixed result, error, or panics, and counts calls.
type fakeLimiter struct {
	res   ratelimit.Result
	err   error
	panic bool
	calls int
}

func (f *fakeLimiter) Allow(context.Context, string, ratelimit.Limit) (ratelimit.Result, error) {
	f.calls++
	if f.panic {
		panic("boom")
	}
	return f.res, f.err
}

// env bundles a handler under test with its fakes, metrics and captured logs.
type env struct {
	h       http.Handler
	store   *fakeStore
	limiter *fakeLimiter
	m       *metrics.Metrics
	logs    *bytes.Buffer
	pingErr error
}

var defaultLimit = ratelimit.Limit{Rate: 10, Burst: 20, Mode: ratelimit.ModeTokenBucket}

func newEnv(t *testing.T, admin bool) *env {
	t.Helper()
	e := &env{store: newFakeStore(), limiter: &fakeLimiter{}, m: metrics.New(), logs: &bytes.Buffer{}}
	log := slog.New(slog.NewJSONHandler(e.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	ping := func(context.Context) error { return e.pingErr }
	if admin {
		e.h = NewAdminHandler(e.store, ping, e.m, log)
	} else {
		e.h = NewPublicHandler(ratelimit.NewChecker(e.store, e.limiter, defaultLimit), ping, e.m, log)
	}
	return e
}

func (e *env) do(method, path, body string) *httptest.ResponseRecorder {
	return e.doCtx(context.Background(), method, path, body)
}

func (e *env) doCtx(ctx context.Context, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return rec
}

// metricsText scrapes the metrics registry, as Prometheus would.
func (e *env) metricsText(t *testing.T) string {
	t.Helper()
	rec := httptest.NewRecorder()
	e.m.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	b, _ := io.ReadAll(rec.Body)
	return string(b)
}

func assertBody(t *testing.T, rec *httptest.ResponseRecorder, want string) {
	t.Helper()
	if got := strings.TrimSpace(rec.Body.String()); got != want {
		t.Errorf("body = %s\nwant   %s", got, want)
	}
}

func assertNoRateLimitHeaders(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	for _, h := range []string{"X-RateLimit-Limit", "X-RateLimit-Remaining", "X-RateLimit-Reset", "Retry-After"} {
		if v := rec.Header().Get(h); v != "" {
			t.Errorf("%s = %q on a non-decision response (A6)", h, v)
		}
	}
}
