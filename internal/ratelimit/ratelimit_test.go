package ratelimit

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"
)

func TestLimitValidate(t *testing.T) {
	valid := Limit{Rate: 5, Burst: 10, Mode: ModeTokenBucket}

	tests := []struct {
		name      string
		modify    func(*Limit)
		wantField string // "" means valid
	}{
		{"valid token bucket", func(l *Limit) {}, ""},
		{"valid sliding window", func(l *Limit) { l.Mode = ModeSlidingWindow }, ""},
		{"fractional rate", func(l *Limit) { l.Rate = 0.001 }, ""},
		{"max rate", func(l *Limit) { l.Rate = MaxRate }, ""},
		{"min and max burst", func(l *Limit) { l.Burst = 1 }, ""},
		{"max burst", func(l *Limit) { l.Burst = MaxBurst }, ""},
		{"zero rate", func(l *Limit) { l.Rate = 0 }, "rate"},
		{"negative rate", func(l *Limit) { l.Rate = -1 }, "rate"},
		{"rate too high", func(l *Limit) { l.Rate = MaxRate + 0.5 }, "rate"},
		{"NaN rate", func(l *Limit) { l.Rate = math.NaN() }, "rate"},
		{"infinite rate", func(l *Limit) { l.Rate = math.Inf(1) }, "rate"},
		{"zero burst", func(l *Limit) { l.Burst = 0 }, "burst"},
		{"burst too high", func(l *Limit) { l.Burst = MaxBurst + 1 }, "burst"},
		{"empty mode", func(l *Limit) { l.Mode = "" }, "mode"},
		{"unknown mode", func(l *Limit) { l.Mode = "foo" }, "mode"},
		// Several bad fields: the first in the order rate, burst, mode wins.
		{"order rate first", func(l *Limit) { l.Rate, l.Burst, l.Mode = 0, 0, "foo" }, "rate"},
		{"order burst before mode", func(l *Limit) { l.Burst, l.Mode = 0, "foo" }, "burst"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l := valid
			tt.modify(&l)
			err := l.Validate()
			if tt.wantField == "" {
				if err != nil {
					t.Fatalf("Validate() = %v, want nil", err)
				}
				return
			}
			var ve *ValidationError
			if !errors.As(err, &ve) {
				t.Fatalf("Validate() = %v, want *ValidationError", err)
			}
			if ve.Field != tt.wantField {
				t.Errorf("Field = %q, want %q", ve.Field, tt.wantField)
			}
		})
	}
}

func TestValidateKey(t *testing.T) {
	tests := []struct {
		name string
		key  string
		ok   bool
	}{
		{"simple", "alice", true},
		{"one byte", "a", true},
		{"exactly 256 bytes", strings.Repeat("k", 256), true},
		{"multibyte UTF-8", "ключ-🔑", true},
		{"special chars", "a{b}:c/d", true},
		{"empty", "", false},
		{"257 bytes", strings.Repeat("k", 257), false},
		{"invalid UTF-8", "a\xffb", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateKey(tt.key)
			if (err == nil) != tt.ok {
				t.Fatalf("ValidateKey(%q) = %v, want ok=%v", tt.key, err, tt.ok)
			}
			var ve *ValidationError
			if err != nil && (!errors.As(err, &ve) || ve.Field != "key") {
				t.Errorf("error = %v, want *ValidationError for field key", err)
			}
		})
	}
}

// fakeConfigs and fakeLimiter let us test Checker without Redis.
type fakeConfigs struct {
	limits map[string]Limit
	err    error
}

func (f *fakeConfigs) Get(_ context.Context, key string) (Limit, error) {
	if f.err != nil {
		return Limit{}, f.err
	}
	l, ok := f.limits[key]
	if !ok {
		return Limit{}, ErrNotFound
	}
	return l, nil
}
func (f *fakeConfigs) Put(context.Context, string, Limit) error       { return nil }
func (f *fakeConfigs) Delete(context.Context, string) error           { return nil }
func (f *fakeConfigs) List(context.Context) (map[string]Limit, error) { return nil, nil }

type fakeLimiter struct {
	gotKey   string
	gotLimit Limit
	calls    int
	res      Result
	err      error
}

func (f *fakeLimiter) Allow(_ context.Context, key string, l Limit) (Result, error) {
	f.calls++
	f.gotKey, f.gotLimit = key, l
	return f.res, f.err
}

func TestCheckerUsesStoredConfig(t *testing.T) {
	stored := Limit{Rate: 5, Burst: 5, Mode: ModeSlidingWindow}
	def := Limit{Rate: 10, Burst: 20, Mode: ModeTokenBucket}
	lim := &fakeLimiter{res: Result{Allowed: true, Limit: 5, Remaining: 4, ResetSeconds: 1}}
	c := NewChecker(&fakeConfigs{limits: map[string]Limit{"alice": stored}}, lim, def)

	res, err := c.Check(context.Background(), "alice")
	if err != nil {
		t.Fatal(err)
	}
	if lim.gotLimit != stored || lim.gotKey != "alice" {
		t.Errorf("limiter got %q %v, want alice %v", lim.gotKey, lim.gotLimit, stored)
	}
	if res != lim.res {
		t.Errorf("result = %+v, want %+v", res, lim.res)
	}
}

func TestCheckerFallsBackToDefault(t *testing.T) {
	def := Limit{Rate: 10, Burst: 20, Mode: ModeTokenBucket}
	lim := &fakeLimiter{}
	c := NewChecker(&fakeConfigs{}, lim, def)

	if _, err := c.Check(context.Background(), "bob"); err != nil {
		t.Fatal(err)
	}
	if lim.gotLimit != def {
		t.Errorf("limiter got %v, want default %v", lim.gotLimit, def)
	}
}

func TestCheckerInvalidKeyNeverReachesStore(t *testing.T) {
	lim := &fakeLimiter{}
	c := NewChecker(&fakeConfigs{}, lim, Limit{Rate: 1, Burst: 1, Mode: ModeTokenBucket})

	_, err := c.Check(context.Background(), "")
	var ve *ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("err = %v, want *ValidationError", err)
	}
	if lim.calls != 0 {
		t.Errorf("limiter called %d times, want 0 (AC-1.5: no state change)", lim.calls)
	}
}

func TestCheckerErrorPassthrough(t *testing.T) {
	storeErr := errors.Join(ErrStoreUnavailable, errors.New("dial tcp: refused"))
	def := Limit{Rate: 1, Burst: 1, Mode: ModeTokenBucket}

	t.Run("config get fails", func(t *testing.T) {
		lim := &fakeLimiter{}
		c := NewChecker(&fakeConfigs{err: storeErr}, lim, def)
		_, err := c.Check(context.Background(), "k")
		assertOpError(t, err, "config_get")
		if lim.calls != 0 {
			t.Error("limiter must not run when the config read fails (no guessing, D2)")
		}
	})
	t.Run("limiter fails", func(t *testing.T) {
		c := NewChecker(&fakeConfigs{}, &fakeLimiter{err: storeErr}, def)
		_, err := c.Check(context.Background(), "k")
		assertOpError(t, err, "check")
	})
}

func assertOpError(t *testing.T, err error, wantOp string) {
	t.Helper()
	var oe *OpError
	if !errors.As(err, &oe) || oe.Op != wantOp {
		t.Fatalf("err = %v, want *OpError with Op %q", err, wantOp)
	}
	if !errors.Is(err, ErrStoreUnavailable) {
		t.Errorf("errors.Is(err, ErrStoreUnavailable) = false for %v", err)
	}
}
