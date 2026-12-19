// Package config loads service settings from environment variables (NFR-8).
// All defaults live here; no other package hard-codes these values.
package config

import (
	"fmt"
	"log/slog"
	"net"
	"os"
	"strconv"
	"time"

	"github.com/Faisal-Abdo/token-rate-limiter/internal/ratelimit"
)

// Config is everything the service needs at startup.
type Config struct {
	PublicAddr      string
	AdminAddr       string
	Redis           Redis
	DefaultLimit    ratelimit.Limit // A14: used for keys with no stored config
	ShutdownTimeout time.Duration
	LogLevel        slog.Level

	// InstanceID names this process in the dashboard's instance count. Empty
	// means "pick one at startup" (hostname plus a random suffix).
	InstanceID string
	// AdminAllowNonLoopback lets RL_ADMIN_ADDR be a non-loopback address. The
	// admin API has no auth (D1), so only turn this on when something else keeps
	// the port private, e.g. a container whose port is published to 127.0.0.1 only.
	AdminAllowNonLoopback bool
}

// Redis holds the connection settings for the backing store.
type Redis struct {
	Addr     string
	Password string
	DB       int
	Timeout  time.Duration // per Redis call (A13)
}

// Load reads the RL_* environment variables, applies defaults and validates.
func Load() (Config, error) {
	cfg := Config{
		PublicAddr: getString("RL_PUBLIC_ADDR", "0.0.0.0:8080"),
		AdminAddr:  getString("RL_ADMIN_ADDR", "127.0.0.1:8081"),
		Redis: Redis{
			Addr:     getString("RL_REDIS_ADDR", "localhost:6379"),
			Password: getString("RL_REDIS_PASSWORD", ""),
		},
		DefaultLimit: ratelimit.Limit{
			Mode: ratelimit.Mode(getString("RL_DEFAULT_MODE", string(ratelimit.ModeTokenBucket))),
		},
	}

	// Parse the typed values; the first error wins so the message stays specific.
	var err error
	if cfg.Redis.DB, err = getInt("RL_REDIS_DB", 0); err != nil {
		return Config{}, err
	}
	if cfg.Redis.Timeout, err = getDuration("RL_REDIS_TIMEOUT", 50*time.Millisecond); err != nil {
		return Config{}, err
	}
	if cfg.DefaultLimit.Rate, err = getFloat("RL_DEFAULT_RATE", 10); err != nil {
		return Config{}, err
	}
	burst, err := getInt("RL_DEFAULT_BURST", 20)
	if err != nil {
		return Config{}, err
	}
	cfg.DefaultLimit.Burst = int64(burst)
	if cfg.ShutdownTimeout, err = getDuration("RL_SHUTDOWN_TIMEOUT", 10*time.Second); err != nil {
		return Config{}, err
	}
	if err := cfg.LogLevel.UnmarshalText([]byte(getString("RL_LOG_LEVEL", "info"))); err != nil {
		return Config{}, fmt.Errorf("RL_LOG_LEVEL: %w", err)
	}
	cfg.InstanceID = getString("RL_INSTANCE_ID", "")
	if cfg.AdminAllowNonLoopback, err = getBool("RL_ADMIN_ALLOW_NON_LOOPBACK", false); err != nil {
		return Config{}, err
	}

	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// Validate checks values that parse but make no sense.
func (c Config) Validate() error {
	if err := c.DefaultLimit.Validate(); err != nil {
		return fmt.Errorf("default limit (RL_DEFAULT_*): %w", err)
	}
	if c.Redis.Timeout <= 0 {
		return fmt.Errorf("RL_REDIS_TIMEOUT must be > 0, got %s", c.Redis.Timeout)
	}
	if c.ShutdownTimeout <= 0 {
		return fmt.Errorf("RL_SHUTDOWN_TIMEOUT must be > 0, got %s", c.ShutdownTimeout)
	}
	if _, _, err := net.SplitHostPort(c.PublicAddr); err != nil {
		return fmt.Errorf("RL_PUBLIC_ADDR: %w", err)
	}
	// The admin API has no auth (D1), so it must only be reachable from this machine.
	host, _, err := net.SplitHostPort(c.AdminAddr)
	if err != nil {
		return fmt.Errorf("RL_ADMIN_ADDR: %w", err)
	}
	if ip := net.ParseIP(host); !c.AdminAllowNonLoopback && (ip == nil || !ip.IsLoopback()) {
		return fmt.Errorf("RL_ADMIN_ADDR host must be a loopback IP such as 127.0.0.1 or ::1, got %q "+
			"(set RL_ADMIN_ALLOW_NON_LOOPBACK=true only if the port is kept private some other way)", host)
	}
	return nil
}

func getBool(name string, def bool) (bool, error) {
	v, ok := os.LookupEnv(name)
	if !ok {
		return def, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("%s: %q is not true or false", name, v)
	}
	return b, nil
}

func getString(name, def string) string {
	if v, ok := os.LookupEnv(name); ok {
		return v
	}
	return def
}

func getInt(name string, def int) (int, error) {
	v, ok := os.LookupEnv(name)
	if !ok {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("%s: %q is not an integer", name, v)
	}
	return n, nil
}

func getFloat(name string, def float64) (float64, error) {
	v, ok := os.LookupEnv(name)
	if !ok {
		return def, nil
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return 0, fmt.Errorf("%s: %q is not a number", name, v)
	}
	return f, nil
}

func getDuration(name string, def time.Duration) (time.Duration, error) {
	v, ok := os.LookupEnv(name)
	if !ok {
		return def, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("%s: %q is not a duration (e.g. 50ms)", name, v)
	}
	return d, nil
}
