package httpapi

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/Faisal-Abdo/token-rate-limiter/internal/metrics"
)

// reqInfo carries what a handler learned (client key, underlying error) back to
// the middleware, which writes the single log line for the request.
type reqInfo struct {
	key string
	err error
}

type reqInfoKey struct{}

func noteKey(r *http.Request, key string) {
	if ri, ok := r.Context().Value(reqInfoKey{}).(*reqInfo); ok {
		ri.key = key
	}
}

func noteErr(r *http.Request, err error) {
	if ri, ok := r.Context().Value(reqInfoKey{}).(*reqInfo); ok {
		ri.err = err
	}
}

// statusRecorder remembers the status code a handler wrote.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	if s.status == 0 {
		s.status = code
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	return s.ResponseWriter.Write(b)
}

// countedCodes are the http_errors_total code label values (design §6.4).
var countedCodes = map[int]bool{400: true, 404: true, 500: true, 503: true}

// withMiddleware adds panic recovery (→ 500), error counting and request logging
// (NFR-6, design §7.4): 5xx at ERROR with the error, 4xx (including 429) at INFO,
// 2xx not logged because the metrics already cover them.
func withMiddleware(server string, log *slog.Logger, m *metrics.Metrics, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		ri := &reqInfo{}
		r = r.WithContext(context.WithValue(r.Context(), reqInfoKey{}, ri))
		rec := &statusRecorder{ResponseWriter: w}

		defer func() {
			if p := recover(); p != nil {
				if p == http.ErrAbortHandler {
					panic(p) // net/http's own "abort silently" signal
				}
				ri.err = fmt.Errorf("panic: %v", p)
				if rec.status == 0 {
					writeJSON(rec, http.StatusInternalServerError, errorBody{Error: "internal_error", Message: "internal error"})
				}
			}

			if countedCodes[rec.status] {
				m.HTTPErrors.WithLabelValues(server, strconv.Itoa(rec.status)).Inc()
			}

			attrs := []any{
				"server", server, "method", r.Method, "path", r.URL.Path,
				"status", rec.status, "duration_ms", float64(time.Since(start).Microseconds()) / 1000,
			}
			if ri.key != "" {
				attrs = append(attrs, "key", ri.key)
			}
			switch {
			case rec.status == 0: // nothing written: the caller went away
				log.Debug("request abandoned by client", append(attrs, "err", ri.err)...)
			case rec.status >= 500:
				log.Error("request failed", append(attrs, "err", ri.err)...)
			case rec.status >= 400:
				log.Info("request rejected", attrs...)
			}
		}()

		next.ServeHTTP(rec, r)
	})
}
