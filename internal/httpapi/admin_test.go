package httpapi

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/Faisal-Abdo/token-rate-limiter/internal/ratelimit"
)

func TestAdminPutGetListDelete(t *testing.T) {
	e := newEnv(t, true)

	rec := e.do("PUT", "/admin/v1/clients/alice", `{"rate": 5, "burst": 10, "mode": "token_bucket"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT = %d %s", rec.Code, rec.Body)
	}
	assertBody(t, rec, `{"key":"alice","rate":5,"burst":10,"mode":"token_bucket"}`)

	e.do("PUT", "/admin/v1/clients/dave", `{"rate": 2.5, "burst": 5, "mode": "sliding_window"}`)

	rec = e.do("GET", "/admin/v1/clients/alice", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET = %d", rec.Code)
	}
	assertBody(t, rec, `{"key":"alice","rate":5,"burst":10,"mode":"token_bucket"}`)

	rec = e.do("GET", "/admin/v1/clients", "")
	assertBody(t, rec, `{"clients":[{"key":"alice","rate":5,"burst":10,"mode":"token_bucket"},{"key":"dave","rate":2.5,"burst":5,"mode":"sliding_window"}]}`)

	rec = e.do("DELETE", "/admin/v1/clients/alice", "")
	if rec.Code != http.StatusNoContent || rec.Body.Len() != 0 {
		t.Fatalf("DELETE = %d %q, want 204 and empty body", rec.Code, rec.Body)
	}
	for _, method := range []string{"GET", "DELETE"} {
		rec = e.do(method, "/admin/v1/clients/alice", "")
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s after delete = %d, want 404", method, rec.Code)
		}
		assertBody(t, rec, `{"error":"not_found","message":"client config not found"}`)
	}
}

func TestAdminListEmpty(t *testing.T) {
	e := newEnv(t, true)
	assertBody(t, e.do("GET", "/admin/v1/clients", ""), `{"clients":[]}`)
}

// Keys with "/" must be percent-encoded in the path; the handler sees them unescaped.
func TestAdminEscapedKey(t *testing.T) {
	e := newEnv(t, true)
	rec := e.do("PUT", "/admin/v1/clients/team%2Fsvc%20a", `{"rate":1,"burst":1,"mode":"token_bucket"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT = %d %s", rec.Code, rec.Body)
	}
	if _, ok := e.store.limits["team/svc a"]; !ok {
		t.Errorf("stored keys = %v, want \"team/svc a\"", e.store.limits)
	}
}

func TestAdminInvalidPathKey(t *testing.T) {
	e := newEnv(t, true)
	long := strings.Repeat("k", 257)
	for _, method := range []string{"GET", "PUT", "DELETE"} {
		rec := e.do(method, "/admin/v1/clients/"+long, `{"rate":1,"burst":1,"mode":"token_bucket"}`)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid_key") {
			t.Errorf("%s with a 257-byte key = %d %s, want 400 invalid_key", method, rec.Code, rec.Body)
		}
	}
	// %FF decodes to a byte that is not valid UTF-8.
	if rec := e.do("GET", "/admin/v1/clients/a%FFb", ""); rec.Code != http.StatusBadRequest {
		t.Errorf("GET with invalid UTF-8 key = %d, want 400", rec.Code)
	}
}

// AC-3.2: bad input → 400 naming the field, and the store is never touched.
func TestAdminPutValidation(t *testing.T) {
	tests := []struct {
		name, body, wantCode, wantField string
	}{
		{"rate zero", `{"rate":0,"burst":10,"mode":"token_bucket"}`, "invalid_field", "rate"},
		{"rate negative", `{"rate":-1,"burst":10,"mode":"token_bucket"}`, "invalid_field", "rate"},
		{"rate too high", `{"rate":100001,"burst":10,"mode":"token_bucket"}`, "invalid_field", "rate"},
		{"rate as string", `{"rate":"5","burst":10,"mode":"token_bucket"}`, "invalid_field", "rate"},
		{"rate overflows float", `{"rate":1e400,"burst":10,"mode":"token_bucket"}`, "invalid_field", "rate"},
		{"rate missing", `{"burst":10,"mode":"token_bucket"}`, "invalid_field", "rate"},
		{"rate null", `{"rate":null,"burst":10,"mode":"token_bucket"}`, "invalid_field", "rate"},
		{"burst zero", `{"rate":5,"burst":0,"mode":"token_bucket"}`, "invalid_field", "burst"},
		{"burst fractional", `{"rate":5,"burst":10.5,"mode":"token_bucket"}`, "invalid_field", "burst"},
		{"burst as string", `{"rate":5,"burst":"10","mode":"token_bucket"}`, "invalid_field", "burst"},
		{"burst too high", `{"rate":5,"burst":100001,"mode":"token_bucket"}`, "invalid_field", "burst"},
		{"burst missing", `{"rate":5,"mode":"token_bucket"}`, "invalid_field", "burst"},
		{"mode foo", `{"rate":5,"burst":10,"mode":"foo"}`, "invalid_field", "mode"},
		{"mode wrong type", `{"rate":5,"burst":10,"mode":1}`, "invalid_field", "mode"},
		{"mode missing", `{"rate":5,"burst":10}`, "invalid_field", "mode"},
		{"first bad field wins", `{"rate":0,"burst":0,"mode":"foo"}`, "invalid_field", "rate"},
		{"unknown field", `{"rate":5,"burst":10,"mode":"token_bucket","window":2}`, "invalid_request", ""},
		{"not JSON", `rate=5`, "invalid_request", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t, true)
			e.store.limits["alice"] = ratelimit.Limit{Rate: 1, Burst: 1, Mode: ratelimit.ModeTokenBucket}

			rec := e.do("PUT", "/admin/v1/clients/alice", tt.body)

			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (%s)", rec.Code, rec.Body)
			}
			body := rec.Body.String()
			if !strings.Contains(body, `"error":"`+tt.wantCode+`"`) {
				t.Errorf("body = %s, want error %q", body, tt.wantCode)
			}
			if tt.wantField != "" && !strings.Contains(body, `"field":"`+tt.wantField+`"`) {
				t.Errorf("body = %s, want field %q", body, tt.wantField)
			}
			if e.store.puts != 0 {
				t.Error("store.Put was called for an invalid request")
			}
		})
	}
}

func TestAdminPutFieldErrorShape(t *testing.T) {
	e := newEnv(t, true)
	rec := e.do("PUT", "/admin/v1/clients/alice", `{"rate": 0, "burst": 10, "mode": "token_bucket"}`)
	assertBody(t, rec, `{"error":"invalid_field","field":"rate","message":"rate must be a number > 0 and <= 100000"}`)
}

// AC-3.5: every admin endpoint returns 503 when Redis is down.
func TestAdminStoreUnavailable(t *testing.T) {
	e := newEnv(t, true)
	e.store.err = fmt.Errorf("%w: connection refused", ratelimit.ErrStoreUnavailable)

	calls := []struct{ method, path, body string }{
		{"PUT", "/admin/v1/clients/alice", `{"rate":1,"burst":1,"mode":"token_bucket"}`},
		{"GET", "/admin/v1/clients/alice", ""},
		{"GET", "/admin/v1/clients", ""},
		{"DELETE", "/admin/v1/clients/alice", ""},
	}
	for _, c := range calls {
		rec := e.do(c.method, c.path, c.body)
		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("%s %s = %d, want 503", c.method, c.path, rec.Code)
		}
		assertBody(t, rec, `{"error":"store_unavailable","message":"rate limit store is unavailable"}`)
	}
	m := e.metricsText(t)
	for _, want := range []string{
		`ratelimiter_redis_errors_total{op="admin"} 4`,
		`ratelimiter_http_errors_total{code="503",server="admin"} 4`,
	} {
		if !strings.Contains(m, want) {
			t.Errorf("metrics lack %s", want)
		}
	}
}

func TestAdminMetricsEndpoint(t *testing.T) {
	e := newEnv(t, true)
	e.do("GET", "/admin/v1/clients/missing", "") // a 404 to count
	rec := e.do("GET", "/metrics", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics = %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `ratelimiter_http_errors_total{code="404",server="admin"} 1`) {
		t.Errorf("metrics body lacks the 404 counter:\n%s", rec.Body)
	}
}
