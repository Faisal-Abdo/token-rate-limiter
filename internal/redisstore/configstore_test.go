package redisstore

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/Faisal-Abdo/token-rate-limiter/internal/config"
	"github.com/Faisal-Abdo/token-rate-limiter/internal/ratelimit"
)

func TestKeySchema(t *testing.T) {
	if got := cfgKey("alice"); got != "rl:{alice}:cfg" {
		t.Errorf("cfgKey = %q", got)
	}
	if got := tbKey("alice"); got != "rl:{alice}:tb" {
		t.Errorf("tbKey = %q", got)
	}
	if got := swKey("alice"); got != "rl:{alice}:sw" {
		t.Errorf("swKey = %q", got)
	}
}

func TestFormatRate(t *testing.T) {
	for in, want := range map[float64]string{5: "5", 2.5: "2.5", 0.0001: "0.0001", 100000: "100000"} {
		if got := formatRate(in); got != want {
			t.Errorf("formatRate(%v) = %q, want %q", in, got, want)
		}
	}
}

// R4: the client must never retry, and every stage must fit the per-call budget.
func TestNewClientOptions(t *testing.T) {
	rdb := NewClient(config.Redis{Addr: "localhost:1", Password: "pw", DB: 2, Timeout: 50 * time.Millisecond})
	defer rdb.Close()
	o := rdb.Options()
	// go-redis normalizes the -1 we pass to 0 ("no retries"); had we passed 0,
	// it would have become 3.
	if o.MaxRetries != 0 {
		t.Errorf("normalized MaxRetries = %d, want 0 (retries disabled)", o.MaxRetries)
	}
	if !o.ContextTimeoutEnabled {
		t.Error("ContextTimeoutEnabled = false, want true")
	}
	for name, d := range map[string]time.Duration{
		"DialTimeout": o.DialTimeout, "ReadTimeout": o.ReadTimeout,
		"WriteTimeout": o.WriteTimeout, "PoolTimeout": o.PoolTimeout,
	} {
		if d != 50*time.Millisecond {
			t.Errorf("%s = %s, want 50ms", name, d)
		}
	}
	if o.MinIdleConns != 10 || o.Addr != "localhost:1" || o.Password != "pw" || o.DB != 2 {
		t.Errorf("unexpected options: MinIdleConns=%d Addr=%q DB=%d", o.MinIdleConns, o.Addr, o.DB)
	}
}

func TestConfigStoreCRUD(t *testing.T) {
	rdb := anyRedis(t)
	ctx := context.Background()
	s := NewConfigStore(rdb, testTimeout, ratelimit.ModeTokenBucket)
	alice, dave := uniqueKey(t, rdb), uniqueKey(t, rdb)

	if _, err := s.Get(ctx, alice); !errors.Is(err, ratelimit.ErrNotFound) {
		t.Fatalf("Get on unset key: err = %v, want ErrNotFound", err)
	}

	la := ratelimit.Limit{Rate: 2.5, Burst: 10, Mode: ratelimit.ModeTokenBucket}
	ld := ratelimit.Limit{Rate: 5, Burst: 5, Mode: ratelimit.ModeSlidingWindow}
	if err := s.Put(ctx, alice, la); err != nil {
		t.Fatal(err)
	}
	if err := s.Put(ctx, dave, ld); err != nil {
		t.Fatal(err)
	}

	got, err := s.Get(ctx, alice)
	if err != nil || got != la {
		t.Fatalf("Get = %v, %v; want %v", got, err, la)
	}
	// The stored form is human-readable decimal strings (design §3).
	if v := rdb.HGet(ctx, cfgKey(alice), "rate").Val(); v != "2.5" {
		t.Errorf("stored rate = %q, want \"2.5\"", v)
	}

	all, err := s.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// On a shared Redis other configs may exist, so only check ours.
	if all[alice] != la || all[dave] != ld {
		t.Errorf("List missing entries: alice=%v dave=%v", all[alice], all[dave])
	}

	if err := s.Delete(ctx, alice); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ctx, alice); !errors.Is(err, ratelimit.ErrNotFound) {
		t.Errorf("second Delete: err = %v, want ErrNotFound", err)
	}
	if _, err := s.Get(ctx, alice); !errors.Is(err, ratelimit.ErrNotFound) {
		t.Errorf("Get after Delete: err = %v, want ErrNotFound", err)
	}
}

func TestConfigStoreKeysWithSpecialCharacters(t *testing.T) {
	rdb := anyRedis(t)
	ctx := context.Background()
	s := NewConfigStore(rdb, testTimeout, ratelimit.ModeTokenBucket)
	// Braces, colons and a suffix look-alike must round-trip through List unchanged.
	key := uniqueKey(t, rdb) + "{a}:cfg/ключ"
	t.Cleanup(func() { rdb.Del(ctx, cfgKey(key)) })
	l := ratelimit.Limit{Rate: 1, Burst: 1, Mode: ratelimit.ModeTokenBucket}

	if err := s.Put(ctx, key, l); err != nil {
		t.Fatal(err)
	}
	all, err := s.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if all[key] != l {
		t.Errorf("List()[%q] = %v, want %v", key, all[key], l)
	}
}

// A9 / A10: state is discarded on a mode change and on delete, kept otherwise.
func TestConfigStoreStateHandling(t *testing.T) {
	rdb := anyRedis(t)
	ctx := context.Background()
	s := NewConfigStore(rdb, testTimeout, ratelimit.ModeTokenBucket)
	tb := ratelimit.Limit{Rate: 1, Burst: 5, Mode: ratelimit.ModeTokenBucket}
	sw := ratelimit.Limit{Rate: 1, Burst: 5, Mode: ratelimit.ModeSlidingWindow}

	// seedState pretends a check already ran, without depending on the check scripts.
	seedState := func(k string) {
		rdb.HSet(ctx, tbKey(k), "tokens", 0, "ts", 1)
		rdb.ZAdd(ctx, swKey(k), redis.Z{Score: 1, Member: "1"})
	}
	stateExists := func(k string) bool {
		return rdb.Exists(ctx, tbKey(k), swKey(k)).Val() > 0
	}

	t.Run("same mode keeps state", func(t *testing.T) {
		k := uniqueKey(t, rdb)
		seedState(k)
		// No config yet: the key ran under the default mode (token_bucket).
		if err := s.Put(ctx, k, tb); err != nil {
			t.Fatal(err)
		}
		if !stateExists(k) {
			t.Error("state discarded although mode stayed token_bucket")
		}
		if err := s.Put(ctx, k, ratelimit.Limit{Rate: 9, Burst: 9, Mode: ratelimit.ModeTokenBucket}); err != nil {
			t.Fatal(err)
		}
		if !stateExists(k) {
			t.Error("state discarded on a rate/burst-only change")
		}
	})
	t.Run("mode change vs default discards state", func(t *testing.T) {
		k := uniqueKey(t, rdb)
		seedState(k)
		if err := s.Put(ctx, k, sw); err != nil {
			t.Fatal(err)
		}
		if stateExists(k) {
			t.Error("state kept after switching from default token_bucket to sliding_window")
		}
	})
	t.Run("mode change vs stored discards state", func(t *testing.T) {
		k := uniqueKey(t, rdb)
		if err := s.Put(ctx, k, sw); err != nil {
			t.Fatal(err)
		}
		seedState(k)
		if err := s.Put(ctx, k, tb); err != nil {
			t.Fatal(err)
		}
		if stateExists(k) {
			t.Error("state kept after switching sliding_window -> token_bucket")
		}
	})
	t.Run("delete discards state", func(t *testing.T) {
		k := uniqueKey(t, rdb)
		if err := s.Put(ctx, k, tb); err != nil {
			t.Fatal(err)
		}
		seedState(k)
		if err := s.Delete(ctx, k); err != nil {
			t.Fatal(err)
		}
		if stateExists(k) {
			t.Error("state kept after delete")
		}
	})
	t.Run("delete of unknown key keeps default-limit state", func(t *testing.T) {
		k := uniqueKey(t, rdb)
		seedState(k)
		if err := s.Delete(ctx, k); !errors.Is(err, ratelimit.ErrNotFound) {
			t.Fatalf("err = %v, want ErrNotFound", err)
		}
		if !stateExists(k) {
			t.Error("a 404 delete must not touch state")
		}
	})
}

func TestConfigStoreCorruptConfigIsNotAnOutage(t *testing.T) {
	rdb := anyRedis(t)
	ctx := context.Background()
	s := NewConfigStore(rdb, testTimeout, ratelimit.ModeTokenBucket)
	k := uniqueKey(t, rdb)
	rdb.HSet(ctx, cfgKey(k), "rate", "fast", "burst", "5", "mode", "token_bucket")

	_, err := s.Get(ctx, k)
	if err == nil || errors.Is(err, ratelimit.ErrStoreUnavailable) || errors.Is(err, ratelimit.ErrNotFound) {
		t.Fatalf("err = %v, want a plain error (→ 500)", err)
	}
}

func TestStoreUnavailable(t *testing.T) {
	// Port 1 on localhost refuses connections immediately.
	rdb := NewClient(config.Redis{Addr: "127.0.0.1:1", Timeout: 50 * time.Millisecond})
	defer rdb.Close()
	ctx := context.Background()
	s := NewConfigStore(rdb, 50*time.Millisecond, ratelimit.ModeTokenBucket)
	lim := NewLimiter(rdb, 50*time.Millisecond)
	l := ratelimit.Limit{Rate: 1, Burst: 1, Mode: ratelimit.ModeTokenBucket}

	_, getErr := s.Get(ctx, "k")
	_, listErr := s.List(ctx)
	_, allowErr := lim.Allow(ctx, "k", l)
	for name, err := range map[string]error{
		"Get":    getErr,
		"Put":    s.Put(ctx, "k", l),
		"Delete": s.Delete(ctx, "k"),
		"List":   listErr,
		"Allow":  allowErr,
		"Ping":   Ping(ctx, rdb, 50*time.Millisecond),
	} {
		if !errors.Is(err, ratelimit.ErrStoreUnavailable) {
			t.Errorf("%s: err = %v, want ErrStoreUnavailable", name, err)
		}
	}
}

func TestStoreErrorKeepsContextCanceled(t *testing.T) {
	err := storeErr(context.Canceled)
	if !errors.Is(err, ratelimit.ErrStoreUnavailable) || !errors.Is(err, context.Canceled) {
		t.Errorf("storeErr(context.Canceled) = %v, want both sentinels reachable", err)
	}
}
