package httpapi

import (
	"log/slog"
	"os"
	"testing"

	"github.com/Faisal-Abdo/token-rate-limiter/internal/redisstore"
)

func TestMain(m *testing.M) {
	// The outage tests make go-redis log every failed background dial; keep test output readable.
	redisstore.UseLogger(slog.New(slog.DiscardHandler))
	os.Exit(m.Run())
}
