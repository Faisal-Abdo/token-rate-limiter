package httpapi

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"sort"

	"github.com/Faisal-Abdo/token-rate-limiter/internal/metrics"
	"github.com/Faisal-Abdo/token-rate-limiter/internal/ratelimit"
)

// putRequest keeps each field raw so we can tell "missing" and "wrong type"
// apart from a JSON syntax error, and report them as invalid_field (AC-3.2).
type putRequest struct {
	Rate  json.RawMessage `json:"rate"`
	Burst json.RawMessage `json:"burst"`
	Mode  json.RawMessage `json:"mode"`
}

type clientConfig struct {
	Key   string         `json:"key"`
	Rate  float64        `json:"rate"`
	Burst int64          `json:"burst"`
	Mode  ratelimit.Mode `json:"mode"`
}

type adminAPI struct {
	store ratelimit.ConfigStore
	m     *metrics.Metrics
}

// NewAdminHandler serves the client CRUD API, /metrics and /healthz.
// main binds it to a loopback address only (D1).
func NewAdminHandler(s ratelimit.ConfigStore, ping PingFunc, m *metrics.Metrics, log *slog.Logger) http.Handler {
	api := &adminAPI{store: s, m: m}
	mux := http.NewServeMux()
	// {key} matches one escaped path segment; PathValue returns it unescaped,
	// so a key "a/b" is sent as /admin/v1/clients/a%2Fb.
	mux.HandleFunc("PUT /admin/v1/clients/{key}", api.put)
	mux.HandleFunc("GET /admin/v1/clients/{key}", api.get)
	mux.HandleFunc("DELETE /admin/v1/clients/{key}", api.delete)
	mux.HandleFunc("GET /admin/v1/clients", api.list)
	mux.Handle("GET /metrics", m.Handler())
	mux.HandleFunc("GET /healthz", healthz(ping, m))
	return withMiddleware("admin", log, m, mux)
}

// pathKey reads and validates {key} with the same A7 rules as /v1/check.
func pathKey(w http.ResponseWriter, r *http.Request) (string, bool) {
	key := r.PathValue("key")
	if err := ratelimit.ValidateKey(key); err != nil {
		writeError(w, r, err)
		return "", false
	}
	noteKey(r, key)
	return key, true
}

// fail writes the error response and counts Redis failures.
func (api *adminAPI) fail(w http.ResponseWriter, r *http.Request, err error) {
	if writeError(w, r, err) == http.StatusServiceUnavailable {
		api.m.RedisErrors.WithLabelValues("admin").Inc()
	}
}

func (api *adminAPI) put(w http.ResponseWriter, r *http.Request) {
	key, ok := pathKey(w, r)
	if !ok {
		return
	}
	var req putRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeError(w, r, err)
		return
	}
	l := parseLimit(req)
	// Validation happens before any Redis call, so a bad PUT changes nothing (AC-3.2).
	if err := l.Validate(); err != nil {
		writeError(w, r, err)
		return
	}
	if err := api.store.Put(r.Context(), key, l); err != nil {
		api.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, toClientConfig(key, l))
}

// parseLimit converts the raw fields. A field that is missing, null or of the
// wrong type is left at its zero value, which Limit.Validate rejects with the
// right field name and the usual message, in the fixed order rate, burst, mode.
func parseLimit(req putRequest) ratelimit.Limit {
	var l ratelimit.Limit
	if json.Unmarshal(req.Rate, &l.Rate) != nil {
		l.Rate = 0
	}
	// Decoding into int64 rejects 10.5, 1e3 and "10" instead of truncating them.
	if json.Unmarshal(req.Burst, &l.Burst) != nil {
		l.Burst = 0
	}
	var mode string
	if json.Unmarshal(req.Mode, &mode) == nil {
		l.Mode = ratelimit.Mode(mode)
	}
	return l
}

func (api *adminAPI) get(w http.ResponseWriter, r *http.Request) {
	key, ok := pathKey(w, r)
	if !ok {
		return
	}
	l, err := api.store.Get(r.Context(), key)
	if err != nil {
		api.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, toClientConfig(key, l))
}

func (api *adminAPI) delete(w http.ResponseWriter, r *http.Request) {
	key, ok := pathKey(w, r)
	if !ok {
		return
	}
	if err := api.store.Delete(r.Context(), key); err != nil {
		api.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (api *adminAPI) list(w http.ResponseWriter, r *http.Request) {
	all, err := api.store.List(r.Context())
	if err != nil {
		api.fail(w, r, err)
		return
	}
	clients := make([]clientConfig, 0, len(all)) // [] rather than null when empty
	for key, l := range all {
		clients = append(clients, toClientConfig(key, l))
	}
	sort.Slice(clients, func(i, j int) bool { return clients[i].Key < clients[j].Key })
	writeJSON(w, http.StatusOK, map[string][]clientConfig{"clients": clients})
}

func toClientConfig(key string, l ratelimit.Limit) clientConfig {
	return clientConfig{Key: key, Rate: l.Rate, Burst: l.Burst, Mode: l.Mode}
}
