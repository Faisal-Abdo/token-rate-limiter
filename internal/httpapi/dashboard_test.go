package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"github.com/Faisal-Abdo/token-rate-limiter/internal/metrics"
	"github.com/Faisal-Abdo/token-rate-limiter/internal/ratelimit"
	"github.com/Faisal-Abdo/token-rate-limiter/internal/stats"
)

// fakeStats is a StatsSource that records the window it was asked for.
type fakeStats struct {
	snap   stats.Snapshot
	err    error
	window int
}

func (f *fakeStats) Snapshot(_ context.Context, window int) (stats.Snapshot, error) {
	f.window = window
	if f.err != nil {
		return stats.Snapshot{}, f.err
	}
	s := f.snap
	s.WindowSeconds = window
	return s, nil
}

func statsEnv(t *testing.T, src StatsSource) *env {
	t.Helper()
	e := newEnv(t, true)
	log := slog.New(slog.NewJSONHandler(io.Discard, nil))
	e.h = NewAdminHandler(e.store, func(context.Context) error { return nil }, e.m, log, WithStats(src))
	return e
}

func TestStatsEndpoint(t *testing.T) {
	src := &fakeStats{snap: stats.Snapshot{Instances: 3, Clients: []stats.Client{{Key: "alice", Allowed: 5}}}}
	e := statsEnv(t, src)

	rec := e.do("GET", "/admin/v1/stats", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET stats = %d %s", rec.Code, rec.Body)
	}
	if src.window != 60 {
		t.Errorf("default window = %d, want 60", src.window)
	}
	var got stats.Snapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Instances != 3 || len(got.Clients) != 1 || got.Clients[0].Key != "alice" {
		t.Errorf("snapshot = %+v", got)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", cc)
	}

	e.do("GET", "/admin/v1/stats?window=10", "")
	if src.window != 10 {
		t.Errorf("window = %d, want 10", src.window)
	}
}

func TestStatsEndpointErrors(t *testing.T) {
	cases := []struct {
		name, path string
		err        error
		code       int
		field      string
	}{
		{"not a number", "/admin/v1/stats?window=abc", nil, 400, "window"},
		{"out of range, reported by the source", "/admin/v1/stats?window=0",
			&ratelimit.ValidationError{Field: "window", Message: "window must be an integer from 1 to 120 seconds"}, 400, "window"},
		{"redis down", "/admin/v1/stats", fmt.Errorf("%w: dial tcp", ratelimit.ErrStoreUnavailable), 503, ""},
		{"unexpected failure", "/admin/v1/stats", errors.New("boom"), 500, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := statsEnv(t, &fakeStats{err: c.err})
			rec := e.do("GET", c.path, "")
			if rec.Code != c.code {
				t.Fatalf("status = %d %s, want %d", rec.Code, rec.Body, c.code)
			}
			var body errorBody
			_ = json.Unmarshal(rec.Body.Bytes(), &body)
			if body.Field != c.field {
				t.Errorf("field = %q, want %q", body.Field, c.field)
			}
		})
	}
}

func TestDashboardPage(t *testing.T) {
	e := statsEnv(t, &fakeStats{})
	rec := e.do("GET", "/dashboard", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /dashboard = %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("Content-Type = %q", ct)
	}
	csp := rec.Header().Get("Content-Security-Policy")
	for _, want := range []string{"default-src 'none'", "connect-src 'self'", "frame-ancestors 'none'"} {
		if !strings.Contains(csp, want) {
			t.Errorf("CSP %q lacks %q", csp, want)
		}
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Error("missing X-Content-Type-Options: nosniff")
	}
	body := rec.Body.String()
	if !strings.Contains(body, "/admin/v1/stats") {
		t.Error("page does not call the stats endpoint")
	}
	// Client keys are untrusted input: the page must never put them in innerHTML.
	if strings.Contains(body, "innerHTML") {
		t.Error("dashboard uses innerHTML; client keys must only be inserted with textContent")
	}
	// The SVG namespace is an identifier, not something the browser fetches.
	external := strings.ReplaceAll(body, "http://www.w3.org/2000/svg", "")
	if strings.Contains(external, "http://") || strings.Contains(external, "https://") {
		t.Error("dashboard references an external URL; it must be self-contained")
	}
}

// Without WithStats the routes simply do not exist (existing deployments and tests unchanged).
func TestStatsRoutesAbsentByDefault(t *testing.T) {
	e := newEnv(t, true)
	for _, p := range []string{"/dashboard", "/admin/v1/stats"} {
		if rec := e.do("GET", p, ""); rec.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404 when stats are off", p, rec.Code)
		}
	}
}

// The public API counts decisions, and only decisions (not 400s or 503s).
func TestPublicHandlerRecordsDecisions(t *testing.T) {
	mr := miniredis.RunT(t)
	mr.SetTime(time.Unix(1_800_000_000, 0))
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr(), MaxRetries: -1})
	t.Cleanup(func() { rdb.Close() })
	log := slog.New(slog.NewJSONHandler(io.Discard, nil))
	rec := stats.NewRecorder(rdb, "t", log)

	e := newEnv(t, false)
	e.h = NewPublicHandler(ratelimit.NewChecker(e.store, e.limiter, defaultLimit),
		func(context.Context) error { return nil }, metrics.New(), log, WithRecorder(rec))

	e.limiter.res = ratelimit.Result{Allowed: true, Limit: 5, Remaining: 4}
	e.do("POST", "/v1/check", `{"key":"alice"}`)
	e.do("POST", "/v1/check", `{"key":"alice"}`)
	e.limiter.res = ratelimit.Result{Allowed: false, Limit: 5, RetryAfterSeconds: 1}
	e.do("POST", "/v1/check", `{"key":"alice"}`)
	e.do("POST", "/v1/check", `{"key":""}`) // 400: no decision
	e.do("POST", "/v1/check", `not json`)   // 400: no decision
	e.limiter.err = ratelimit.ErrStoreUnavailable
	e.do("POST", "/v1/check", `{"key":"alice"}`) // 503: no decision

	if err := rec.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	mr.SetTime(time.Unix(1_800_000_001, 0))
	snap, err := stats.NewReader(rdb, time.Second).Snapshot(context.Background(), 5)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Totals.Allowed != 2 || snap.Totals.Denied != 1 {
		t.Errorf("totals = %+v, want 2 allowed 1 denied", snap.Totals)
	}
}
