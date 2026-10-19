// Package ratelimit holds the domain types of the rate limiter: limits, results,
// validation rules and the Checker. It does no I/O; Redis and HTTP live in other
// packages and depend on this one, never the other way round.
package ratelimit

import (
	"context"
	"errors"
	"math"
	"unicode/utf8"
)

// Mode selects the limiting algorithm for a client.
type Mode string

const (
	ModeTokenBucket   Mode = "token_bucket"
	ModeSlidingWindow Mode = "sliding_window"
)

// Bounds from the spec (A7, A8).
const (
	MaxKeyBytes = 256
	MaxRate     = 100000
	MaxBurst    = 100000
)

// Limit is the configuration for one client key.
type Limit struct {
	Rate  float64 // requests per second, (0, 100000]
	Burst int64   // [1, 100000]
	Mode  Mode
}

// Validate applies A8 in the order rate, burst, mode, returning *ValidationError
// for the first bad field.
func (l Limit) Validate() error {
	// The NaN check matters: every comparison with NaN is false, so it would
	// otherwise slip through the range check.
	if math.IsNaN(l.Rate) || math.IsInf(l.Rate, 0) || l.Rate <= 0 || l.Rate > MaxRate {
		return &ValidationError{Field: "rate", Message: "rate must be a number > 0 and <= 100000"}
	}
	if l.Burst < 1 || l.Burst > MaxBurst {
		return &ValidationError{Field: "burst", Message: "burst must be an integer >= 1 and <= 100000"}
	}
	if l.Mode != ModeTokenBucket && l.Mode != ModeSlidingWindow {
		return &ValidationError{Field: "mode", Message: `mode must be "token_bucket" or "sliding_window"`}
	}
	return nil
}

// ValidationError reports a bad input field. Field is "key" for key errors.
type ValidationError struct{ Field, Message string }

func (e *ValidationError) Error() string { return e.Field + ": " + e.Message }

// ValidateKey applies A7: non-empty, valid UTF-8, <= 256 bytes.
func ValidateKey(key string) error {
	if key == "" || len(key) > MaxKeyBytes || !utf8.ValidString(key) {
		return &ValidationError{Field: "key", Message: "key must be 1-256 bytes of UTF-8"}
	}
	return nil
}

// Result is the outcome of one check. Every field maps to a response header.
type Result struct {
	Allowed           bool
	Limit             int64 // X-RateLimit-Limit
	Remaining         int64 // X-RateLimit-Remaining
	ResetSeconds      int64 // X-RateLimit-Reset
	RetryAfterSeconds int64 // Retry-After; 0 when Allowed
}

var (
	ErrNotFound         = errors.New("client config not found")
	ErrStoreUnavailable = errors.New("rate limit store is unavailable")
)

// OpError records which store operation failed, so callers can label metrics
// (config_get vs check) without parsing error strings. It unwraps to the
// underlying error, so errors.Is(err, ErrStoreUnavailable) still works.
type OpError struct {
	Op  string
	Err error
}

func (e *OpError) Error() string { return e.Op + ": " + e.Err.Error() }
func (e *OpError) Unwrap() error { return e.Err }

// ConfigStore persists per-client limits.
type ConfigStore interface {
	Get(ctx context.Context, key string) (Limit, error) // ErrNotFound if unset
	Put(ctx context.Context, key string, l Limit) error // discards state if mode changes
	Delete(ctx context.Context, key string) error       // ErrNotFound if unset
	List(ctx context.Context) (map[string]Limit, error)
}

// Limiter makes the actual decision.
type Limiter interface {
	// Allow atomically checks and consumes one unit for key under l.
	Allow(ctx context.Context, key string, l Limit) (Result, error)
}

// Checker resolves the effective limit (stored config or default) and asks the Limiter.
// It holds no state between calls (AC-4.3).
type Checker struct {
	configs ConfigStore
	limiter Limiter
	def     Limit
}

func NewChecker(configs ConfigStore, limiter Limiter, def Limit) *Checker {
	return &Checker{configs: configs, limiter: limiter, def: def}
}

// Check validates key, looks up its limit and runs one atomic check-and-consume.
func (c *Checker) Check(ctx context.Context, key string) (Result, error) {
	if err := ValidateKey(key); err != nil {
		return Result{}, err
	}

	l, err := c.configs.Get(ctx, key)
	switch {
	case errors.Is(err, ErrNotFound):
		l = c.def // A14: unknown keys get the default limit, not a DENY
	case err != nil:
		return Result{}, &OpError{Op: "config_get", Err: err}
	}

	res, err := c.limiter.Allow(ctx, key, l)
	if err != nil {
		return Result{}, &OpError{Op: "check", Err: err}
	}
	return res, nil
}
