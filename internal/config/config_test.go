package config

import (
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Faisal-Abdo/token-rate-limiter/internal/ratelimit"
)

var allVars = []string{
	"RL_PUBLIC_ADDR", "RL_ADMIN_ADDR", "RL_REDIS_ADDR", "RL_REDIS_PASSWORD", "RL_REDIS_DB",
	"RL_REDIS_TIMEOUT", "RL_DEFAULT_RATE", "RL_DEFAULT_BURST", "RL_DEFAULT_MODE",
	"RL_SHUTDOWN_TIMEOUT", "RL_LOG_LEVEL", "RL_INSTANCE_ID", "RL_ADMIN_ALLOW_NON_LOOPBACK",
}

// clearEnv unsets every RL_* variable for the duration of the test, so the
// developer's own shell settings can't change the results.
func clearEnv(t *testing.T) {
	t.Helper()
	for _, name := range allVars {
		t.Setenv(name, "") // registers restore on cleanup
		os.Unsetenv(name)
	}
}

func TestLoadDefaults(t *testing.T) {
	clearEnv(t)

	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	want := Config{
		PublicAddr:      "0.0.0.0:8080",
		AdminAddr:       "127.0.0.1:8081",
		Redis:           Redis{Addr: "localhost:6379", Timeout: 50 * time.Millisecond},
		DefaultLimit:    ratelimit.Limit{Rate: 10, Burst: 20, Mode: ratelimit.ModeTokenBucket},
		ShutdownTimeout: 10 * time.Second,
		LogLevel:        slog.LevelInfo,
	}
	if cfg != want {
		t.Errorf("Load() =\n%+v\nwant\n%+v", cfg, want)
	}
}

func TestLoadFromEnv(t *testing.T) {
	clearEnv(t)
	t.Setenv("RL_PUBLIC_ADDR", ":9090")
	t.Setenv("RL_ADMIN_ADDR", "[::1]:9091")
	t.Setenv("RL_REDIS_ADDR", "redis:6380")
	t.Setenv("RL_REDIS_PASSWORD", "secret")
	t.Setenv("RL_REDIS_DB", "3")
	t.Setenv("RL_REDIS_TIMEOUT", "100ms")
	t.Setenv("RL_DEFAULT_RATE", "2.5")
	t.Setenv("RL_DEFAULT_BURST", "7")
	t.Setenv("RL_DEFAULT_MODE", "sliding_window")
	t.Setenv("RL_SHUTDOWN_TIMEOUT", "3s")
	t.Setenv("RL_LOG_LEVEL", "warn")

	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	want := Config{
		PublicAddr:      ":9090",
		AdminAddr:       "[::1]:9091",
		Redis:           Redis{Addr: "redis:6380", Password: "secret", DB: 3, Timeout: 100 * time.Millisecond},
		DefaultLimit:    ratelimit.Limit{Rate: 2.5, Burst: 7, Mode: ratelimit.ModeSlidingWindow},
		ShutdownTimeout: 3 * time.Second,
		LogLevel:        slog.LevelWarn,
	}
	if cfg != want {
		t.Errorf("Load() =\n%+v\nwant\n%+v", cfg, want)
	}
}

func TestLoadErrors(t *testing.T) {
	tests := []struct {
		name, env, value, wantInErr string
	}{
		{"bad db", "RL_REDIS_DB", "x", "RL_REDIS_DB"},
		{"bad timeout", "RL_REDIS_TIMEOUT", "50", "RL_REDIS_TIMEOUT"},
		{"zero timeout", "RL_REDIS_TIMEOUT", "0s", "RL_REDIS_TIMEOUT"},
		{"bad rate", "RL_DEFAULT_RATE", "fast", "RL_DEFAULT_RATE"},
		{"zero rate", "RL_DEFAULT_RATE", "0", "rate"},
		{"bad burst", "RL_DEFAULT_BURST", "1.5", "RL_DEFAULT_BURST"},
		{"burst too big", "RL_DEFAULT_BURST", "100001", "burst"},
		{"bad mode", "RL_DEFAULT_MODE", "fixed", "mode"},
		{"bad shutdown", "RL_SHUTDOWN_TIMEOUT", "-1s", "RL_SHUTDOWN_TIMEOUT"},
		{"bad log level", "RL_LOG_LEVEL", "loud", "RL_LOG_LEVEL"},
		{"bad public addr", "RL_PUBLIC_ADDR", "8080", "RL_PUBLIC_ADDR"},
		{"admin on all interfaces", "RL_ADMIN_ADDR", "0.0.0.0:8081", "loopback"},
		{"admin on empty host", "RL_ADMIN_ADDR", ":8081", "loopback"},
		{"admin on LAN IP", "RL_ADMIN_ADDR", "192.168.1.5:8081", "loopback"},
		{"admin hostname", "RL_ADMIN_ADDR", "localhost:8081", "loopback"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clearEnv(t)
			t.Setenv(tt.env, tt.value)
			_, err := Load()
			if err == nil {
				t.Fatalf("Load() with %s=%q succeeded, want error", tt.env, tt.value)
			}
			if !strings.Contains(err.Error(), tt.wantInErr) {
				t.Errorf("error %q does not mention %q", err, tt.wantInErr)
			}
		})
	}
}

// The admin API has no auth, so a non-loopback address is refused unless the
// operator explicitly opts out (used for containers behind a loopback-only port mapping).
func TestAdminNonLoopbackNeedsOptIn(t *testing.T) {
	clearEnv(t)
	t.Setenv("RL_ADMIN_ADDR", "0.0.0.0:8081")

	_, err := Load()
	if err == nil || !strings.Contains(err.Error(), "RL_ADMIN_ALLOW_NON_LOOPBACK") {
		t.Fatalf("Load() error = %v, want a refusal that names RL_ADMIN_ALLOW_NON_LOOPBACK", err)
	}

	t.Setenv("RL_ADMIN_ALLOW_NON_LOOPBACK", "true")
	t.Setenv("RL_INSTANCE_ID", "node-1")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("with the opt-in, Load() = %v", err)
	}
	if !cfg.AdminAllowNonLoopback || cfg.AdminAddr != "0.0.0.0:8081" || cfg.InstanceID != "node-1" {
		t.Errorf("cfg = %+v", cfg)
	}
}

func TestAdminAllowNonLoopbackMustBeABool(t *testing.T) {
	clearEnv(t)
	t.Setenv("RL_ADMIN_ALLOW_NON_LOOPBACK", "yes please")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "RL_ADMIN_ALLOW_NON_LOOPBACK") {
		t.Fatalf("Load() error = %v, want a message naming the variable", err)
	}
}
