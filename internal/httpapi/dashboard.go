package httpapi

import (
	_ "embed"
	"net/http"
	"strconv"

	"github.com/Faisal-Abdo/token-rate-limiter/internal/ratelimit"
	"github.com/Faisal-Abdo/token-rate-limiter/internal/stats"
)

//go:embed dashboard.html
var dashboardHTML []byte

const defaultStatsWindow = 60

// getStats serves GET /admin/v1/stats?window=<seconds>.
func (api *adminAPI) getStats(w http.ResponseWriter, r *http.Request) {
	window := defaultStatsWindow
	if raw := r.URL.Query().Get("window"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			writeError(w, r, &ratelimit.ValidationError{
				Field:   "window",
				Message: "window must be an integer from 1 to " + strconv.Itoa(stats.MaxWindow) + " seconds",
			})
			return
		}
		window = n
	}
	snap, err := api.stats.Snapshot(r.Context(), window)
	if err != nil {
		api.fail(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, snap)
}

// serveDashboard serves the single-file dashboard. The CSP allows only the
// page's own inline script/style and calls back to the same origin, so a client
// key containing markup can never run as script (the page also uses textContent).
func serveDashboard(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Content-Security-Policy",
		"default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
	_, _ = w.Write(dashboardHTML)
}
