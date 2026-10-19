package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/Faisal-Abdo/token-rate-limiter/internal/ratelimit"
)

func TestCheckAllow(t *testing.T) {
	e := newEnv(t, false)
	e.limiter.res = ratelimit.Result{Allowed: true, Limit: 5, Remaining: 4, ResetSeconds: 1}

	rec := e.do("POST", "/v1/check", `{"key":"alice"}`)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	for h, want := range map[string]string{
		"Content-Type":          "application/json",
		"Cache-Control":         "no-store",
		"X-RateLimit-Limit":     "5",
		"X-RateLimit-Remaining": "4",
		"X-RateLimit-Reset":     "1",
		"Retry-After":           "",
	} {
		if got := rec.Header().Get(h); got != want {
			t.Errorf("%s = %q, want %q", h, got, want)
		}
	}
	assertBody(t, rec, `{"decision":"ALLOW","key":"alice","limit":5,"remaining":4,"reset_seconds":1}`)
	if !strings.Contains(e.metricsText(t), `ratelimiter_checks_total{decision="allow"} 1`) {
		t.Error("allow not counted")
	}
	if e.logs.Len() != 0 {
		t.Errorf("2xx must not be logged, got %s", e.logs)
	}
}

func TestCheckDeny(t *testing.T) {
	e := newEnv(t, false)
	e.limiter.res = ratelimit.Result{Allowed: false, Limit: 5, Remaining: 0, ResetSeconds: 1, RetryAfterSeconds: 1}

	rec := e.do("POST", "/v1/check", `{"key":"alice"}`)

	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", rec.Code)
	}
	if got := rec.Header().Get("Retry-After"); got != "1" {
		t.Errorf("Retry-After = %q, want 1", got)
	}
	if got := rec.Header().Get("X-RateLimit-Remaining"); got != "0" {
		t.Errorf("X-RateLimit-Remaining = %q, want 0", got)
	}
	assertBody(t, rec, `{"decision":"DENY","key":"alice","limit":5,"remaining":0,"reset_seconds":1}`)
	if !strings.Contains(e.metricsText(t), `ratelimiter_checks_total{decision="deny"} 1`) {
		t.Error("deny not counted")
	}
	if !strings.Contains(e.logs.String(), `"level":"INFO"`) || !strings.Contains(e.logs.String(), `"status":429`) {
		t.Errorf("429 should be logged at INFO, got %s", e.logs)
	}
}

// AC-1.5: every bad request is a 400 with no headers and no limiter call.
func TestCheckBadRequests(t *testing.T) {
	tests := []struct {
		name, body, wantCode string
	}{
		{"not JSON", `key=alice`, "invalid_request"},
		{"empty body", ``, "invalid_request"},
		{"array", `["alice"]`, "invalid_request"},
		{"key wrong type", `{"key":5}`, "invalid_request"},
		{"unknown field", `{"key":"alice","cost":2}`, "invalid_request"},
		{"trailing data", `{"key":"alice"} {"key":"bob"}`, "invalid_request"},
		{"body over 4 KiB", `{"key":"alice","x":"` + strings.Repeat("a", 5000) + `"}`, "invalid_request"},
		{"missing key", `{}`, "invalid_key"},
		{"empty key", `{"key":""}`, "invalid_key"},
		{"key over 256 bytes", `{"key":"` + strings.Repeat("k", 257) + `"}`, "invalid_key"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t, false)
			rec := e.do("POST", "/v1/check", tt.body)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (body %s)", rec.Code, rec.Body)
			}
			if !strings.Contains(rec.Body.String(), `"error":"`+tt.wantCode+`"`) {
				t.Errorf("body = %s, want error %q", rec.Body, tt.wantCode)
			}
			assertNoRateLimitHeaders(t, rec)
			if e.limiter.calls != 0 {
				t.Error("limiter was called for a bad request")
			}
			if !strings.Contains(e.metricsText(t), `ratelimiter_http_errors_total{code="400",server="public"} 1`) {
				t.Error("400 not counted")
			}
		})
	}
}

func TestCheckKeyExactly256BytesIsAccepted(t *testing.T) {
	e := newEnv(t, false)
	e.limiter.res = ratelimit.Result{Allowed: true, Limit: 1}
	rec := e.do("POST", "/v1/check", `{"key":"`+strings.Repeat("k", 256)+`"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
}

func TestInvalidKeyMessage(t *testing.T) {
	e := newEnv(t, false)
	rec := e.do("POST", "/v1/check", `{"key":""}`)
	assertBody(t, rec, `{"error":"invalid_key","message":"key must be 1-256 bytes of UTF-8"}`)
}

// D2 / AC-7.1 / AC-7.3: a store failure is a 503 with no decision headers, counted and logged.
func TestCheckStoreUnavailable(t *testing.T) {
	cause := fmt.Errorf("%w: %w", ratelimit.ErrStoreUnavailable, errors.New("dial tcp 127.0.0.1:6379: connection refused"))

	for _, tt := range []struct {
		name, op string
		setup    func(*env)
	}{
		{"config read fails", "config_get", func(e *env) { e.store.err = cause }},
		{"script fails", "check", func(e *env) { e.limiter.err = cause }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t, false)
			tt.setup(e)
			rec := e.do("POST", "/v1/check", `{"key":"alice"}`)

			if rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("status = %d, want 503", rec.Code)
			}
			assertBody(t, rec, `{"error":"store_unavailable","message":"rate limit store is unavailable"}`)
			assertNoRateLimitHeaders(t, rec)
			m := e.metricsText(t)
			for _, want := range []string{
				`ratelimiter_http_errors_total{code="503",server="public"} 1`,
				`ratelimiter_redis_errors_total{op="` + tt.op + `"} 1`,
			} {
				if !strings.Contains(m, want) {
					t.Errorf("metrics lack %s", want)
				}
			}
			logs := e.logs.String()
			if !strings.Contains(logs, `"level":"ERROR"`) || !strings.Contains(logs, "connection refused") || !strings.Contains(logs, `"key":"alice"`) {
				t.Errorf("want one ERROR line with the cause and key, got %s", logs)
			}
		})
	}
}

func TestCheckInternalErrors(t *testing.T) {
	t.Run("unparseable stored config", func(t *testing.T) {
		e := newEnv(t, false)
		e.store.err = errors.New(`stored config for "alice": bad rate "fast"`)
		rec := e.do("POST", "/v1/check", `{"key":"alice"}`)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", rec.Code)
		}
		assertBody(t, rec, `{"error":"internal_error","message":"internal error"}`)
		if strings.Contains(e.metricsText(t), "ratelimiter_redis_errors_total") {
			t.Error("a 500 must not count as a Redis error")
		}
	})
	t.Run("panic is recovered", func(t *testing.T) {
		e := newEnv(t, false)
		e.limiter.panic = true
		rec := e.do("POST", "/v1/check", `{"key":"alice"}`)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", rec.Code)
		}
		assertBody(t, rec, `{"error":"internal_error","message":"internal error"}`)
		if !strings.Contains(e.logs.String(), "panic: boom") {
			t.Errorf("panic not logged: %s", e.logs)
		}
		if !strings.Contains(e.metricsText(t), `ratelimiter_http_errors_total{code="500",server="public"} 1`) {
			t.Error("500 not counted")
		}
	})
}

// When the caller hangs up, nobody is listening: write nothing and don't count a 503.
func TestCheckCallerCanceled(t *testing.T) {
	e := newEnv(t, false)
	e.limiter.err = fmt.Errorf("%w: %w", ratelimit.ErrStoreUnavailable, context.Canceled)
	rec := e.do("POST", "/v1/check", `{"key":"alice"}`)

	if rec.Body.Len() != 0 {
		t.Errorf("body = %s, want nothing written", rec.Body)
	}
	if m := e.metricsText(t); strings.Contains(m, "ratelimiter_http_errors_total") || strings.Contains(m, "ratelimiter_redis_errors_total") {
		t.Error("a canceled request must not be counted as an error")
	}
	if !strings.Contains(e.logs.String(), `"level":"DEBUG"`) {
		t.Errorf("want a DEBUG line, got %s", e.logs)
	}
}

func TestPublicRoutes(t *testing.T) {
	e := newEnv(t, false)
	// AC-3.4: the admin API does not exist on the public port.
	for _, path := range []string{"/admin/v1/clients", "/admin/v1/clients/alice", "/metrics", "/nope"} {
		if rec := e.do("GET", path, ""); rec.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", path, rec.Code)
		}
	}
	if rec := e.do("PUT", "/admin/v1/clients/alice", `{}`); rec.Code != http.StatusNotFound {
		t.Errorf("PUT admin on public = %d, want 404", rec.Code)
	}
	if rec := e.do("GET", "/v1/check", ""); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET /v1/check = %d, want 405", rec.Code)
	}
}

func TestHealthz(t *testing.T) {
	for _, admin := range []bool{false, true} {
		e := newEnv(t, admin)
		rec := e.do("GET", "/healthz", "")
		if rec.Code != http.StatusOK {
			t.Errorf("admin=%v: healthz = %d, want 200", admin, rec.Code)
		}
		assertBody(t, rec, `{"status":"ok"}`)

		e.pingErr = fmt.Errorf("%w: i/o timeout", ratelimit.ErrStoreUnavailable)
		rec = e.do("GET", "/healthz", "")
		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("admin=%v: healthz with Redis down = %d, want 503", admin, rec.Code)
		}
		assertBody(t, rec, `{"status":"unavailable"}`)
		if !strings.Contains(e.metricsText(t), `ratelimiter_redis_errors_total{op="ping"} 1`) {
			t.Error("failed ping not counted")
		}
	}
}

func TestStatusFor(t *testing.T) {
	tests := []struct {
		err        error
		wantStatus int
		wantCode   string
	}{
		{&ratelimit.ValidationError{Field: "key"}, 400, "invalid_key"},
		{&ratelimit.ValidationError{Field: "rate"}, 400, "invalid_field"},
		{&requestError{errors.New("x")}, 400, "invalid_request"},
		{ratelimit.ErrNotFound, 404, "not_found"},
		{&ratelimit.OpError{Op: "check", Err: ratelimit.ErrStoreUnavailable}, 503, "store_unavailable"},
		{fmt.Errorf("%w: %w", ratelimit.ErrStoreUnavailable, context.Canceled), 0, ""},
		{context.Canceled, 0, ""},
		// Our own per-call timeout is an outage, not a hang-up.
		{fmt.Errorf("%w: %w", ratelimit.ErrStoreUnavailable, context.DeadlineExceeded), 503, "store_unavailable"},
		{errors.New("bug"), 500, "internal_error"},
	}
	for _, tt := range tests {
		status, code := statusFor(tt.err)
		if status != tt.wantStatus || code != tt.wantCode {
			t.Errorf("statusFor(%v) = %d %q, want %d %q", tt.err, status, code, tt.wantStatus, tt.wantCode)
		}
	}
}

func TestSetRateLimitHeaders(t *testing.T) {
	h := http.Header{}
	setRateLimitHeaders(h, ratelimit.Result{Allowed: true, Limit: 20, Remaining: 19, ResetSeconds: 1})
	if h.Get("Retry-After") != "" || h.Get("X-RateLimit-Limit") != "20" || h.Get("X-RateLimit-Remaining") != "19" || h.Get("X-RateLimit-Reset") != "1" {
		t.Errorf("allow headers = %v", h)
	}
	h = http.Header{}
	setRateLimitHeaders(h, ratelimit.Result{Limit: 20, ResetSeconds: 0, RetryAfterSeconds: 3})
	if h.Get("Retry-After") != "3" || h.Get("X-RateLimit-Reset") != "0" || h.Get("X-RateLimit-Remaining") != "0" {
		t.Errorf("deny headers = %v", h)
	}
}
