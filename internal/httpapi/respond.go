// Package httpapi serves the public check API and the localhost-only admin API.
package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/Faisal-Abdo/token-rate-limiter/internal/ratelimit"
)

// PingFunc reports whether the store is reachable (used by /healthz).
type PingFunc func(ctx context.Context) error

const maxBodyBytes = 4 << 10 // 4 KiB is far more than any valid request needs

type errorBody struct {
	Error   string `json:"error"`
	Field   string `json:"field,omitempty"` // which input to fix (400 only)
	Message string `json:"message"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false) // this is an API, not HTML: keep "<=" readable instead of "\u003c="
	_ = enc.Encode(v)        // the client may have gone; nothing useful to do
}

// setRateLimitHeaders writes the A5 headers. Only decision responses get them (A6).
func setRateLimitHeaders(h http.Header, res ratelimit.Result) {
	h.Set("X-RateLimit-Limit", strconv.FormatInt(res.Limit, 10))
	h.Set("X-RateLimit-Remaining", strconv.FormatInt(res.Remaining, 10))
	h.Set("X-RateLimit-Reset", strconv.FormatInt(res.ResetSeconds, 10))
	if !res.Allowed {
		h.Set("Retry-After", strconv.FormatInt(res.RetryAfterSeconds, 10))
	}
}

// requestError marks a body that is not the JSON we expect (→ 400 invalid_request).
type requestError struct{ err error }

func (e *requestError) Error() string { return "invalid JSON body: " + e.err.Error() }
func (e *requestError) Unwrap() error { return e.err }

// decodeJSON reads exactly one JSON object of at most 4 KiB with no unknown fields.
func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return &requestError{err}
	}
	if _, err := dec.Token(); err != io.EOF {
		return &requestError{errors.New("unexpected data after the JSON object")}
	}
	return nil
}

// statusFor is the single error → HTTP mapping (design §6.3). A status of 0
// means "write nothing": the caller hung up, so there is nobody to answer.
func statusFor(err error) (status int, code string) {
	var ve *ratelimit.ValidationError
	var re *requestError
	switch {
	case errors.As(err, &ve) && ve.Field == "key":
		return http.StatusBadRequest, "invalid_key"
	case errors.As(err, &ve):
		return http.StatusBadRequest, "invalid_field"
	case errors.As(err, &re):
		return http.StatusBadRequest, "invalid_request"
	case errors.Is(err, context.Canceled):
		return 0, ""
	case errors.Is(err, ratelimit.ErrNotFound):
		return http.StatusNotFound, "not_found"
	case errors.Is(err, ratelimit.ErrStoreUnavailable):
		return http.StatusServiceUnavailable, "store_unavailable"
	default:
		return http.StatusInternalServerError, "internal_error"
	}
}

// writeError maps err to a response and notes err for the request log line.
// It returns the status written (0 if none).
func writeError(w http.ResponseWriter, r *http.Request, err error) int {
	noteErr(r, err)
	status, code := statusFor(err)
	if status == 0 {
		return 0
	}
	body := errorBody{Error: code}
	var ve *ratelimit.ValidationError
	switch {
	case errors.As(err, &ve):
		body.Message = ve.Message
		if ve.Field != "key" {
			body.Field = ve.Field
		}
	case status == http.StatusBadRequest:
		body.Message = err.Error()
	case status == http.StatusNotFound:
		body.Message = ratelimit.ErrNotFound.Error()
	case status == http.StatusServiceUnavailable:
		body.Message = ratelimit.ErrStoreUnavailable.Error() // the real cause goes to the log only
	default:
		body.Message = "internal error"
	}
	writeJSON(w, status, body)
	return status
}
