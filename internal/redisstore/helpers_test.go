package redisstore

import (
	"context"
	"fmt"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"github.com/Faisal-Abdo/token-rate-limiter/internal/config"
)

// testTimeout is generous so a slow CI machine doesn't turn into flaky 503s.
const testTimeout = 2 * time.Second

// realRedis connects to the Redis at RL_TEST_REDIS_ADDR, or skips the test.
// The Lua math tests use only this: miniredis runs Lua with a different engine
// (gopher-lua) and formats numbers differently, so it can't prove the scripts.
func realRedis(t *testing.T) *redis.Client {
	t.Helper()
	addr := os.Getenv("RL_TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("RL_TEST_REDIS_ADDR not set; skipping test that needs a real Redis (see README)")
	}
	rdb := NewClient(config.Redis{Addr: addr, Timeout: testTimeout})
	t.Cleanup(func() { rdb.Close() })
	if err := rdb.Ping(context.Background()).Err(); err != nil {
		t.Fatalf("RL_TEST_REDIS_ADDR=%s is set but Redis is not reachable: %v", addr, err)
	}
	return rdb
}

// anyRedis is for tests of plain Redis wiring (no Lua math): it uses the real
// Redis when RL_TEST_REDIS_ADDR is set, and an in-process miniredis otherwise.
func anyRedis(t *testing.T) *redis.Client {
	t.Helper()
	if os.Getenv("RL_TEST_REDIS_ADDR") != "" {
		return realRedis(t)
	}
	mr := miniredis.RunT(t)
	rdb := NewClient(config.Redis{Addr: mr.Addr(), Timeout: testTimeout})
	t.Cleanup(func() { rdb.Close() })
	return rdb
}

var keySeq atomic.Int64

// uniqueKey returns a client key no other test (or earlier run) uses, and deletes
// its Redis keys afterwards, so tests never need FLUSHDB on a shared Redis.
func uniqueKey(t *testing.T, rdb *redis.Client) string {
	t.Helper()
	k := fmt.Sprintf("test-%s-%d-%d", t.Name(), time.Now().UnixNano(), keySeq.Add(1))
	t.Cleanup(func() { rdb.Del(context.Background(), cfgKey(k), tbKey(k), swKey(k)) })
	return k
}
