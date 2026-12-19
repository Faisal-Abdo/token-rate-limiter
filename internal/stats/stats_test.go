package stats

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"github.com/Faisal-Abdo/token-rate-limiter/internal/ratelimit"
)

var t0 = time.Unix(1_800_000_000, 0)

func quietLog() *slog.Logger { return slog.New(slog.NewJSONHandler(io.Discard, nil)) }

func newRedis(t *testing.T) (*miniredis.Miniredis, *redis.Client) {
	t.Helper()
	mr := miniredis.RunT(t)
	mr.SetTime(t0)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr(), MaxRetries: -1, DialTimeout: time.Second})
	t.Cleanup(func() { rdb.Close() })
	return mr, rdb
}

func TestAggregate(t *testing.T) {
	now := int64(1000)
	buckets := []map[string]string{
		{"a:alice": "3", "d:alice": "1", "a:bob": "2"}, // second 997
		{}, // second 998
		{"a:alice": "4", "d:bob": "6", "x:junk": "9", "a": "1", "a:bad": "12x"}, // second 999
	}
	s := aggregate(now, buckets, 2)

	if s.WindowSeconds != 3 || s.Now != now || s.Instances != 2 {
		t.Fatalf("header = %+v", s)
	}
	if s.Totals.Allowed != 9 || s.Totals.Denied != 7 {
		t.Errorf("totals = %+v, want allowed 9 denied 7", s.Totals)
	}
	if want := 9.0 / 3; s.Totals.AllowRate != want {
		t.Errorf("allow rate = %v, want %v", s.Totals.AllowRate, want)
	}
	if want := 7.0 * 100 / 16; s.Totals.DenyPercent != want {
		t.Errorf("deny percent = %v, want %v", s.Totals.DenyPercent, want)
	}
	// Series: oldest first, ending at now-1.
	wantSeries := []Point{{T: 997, Allowed: 5, Denied: 1}, {T: 998}, {T: 999, Allowed: 4, Denied: 6}}
	for i, w := range wantSeries {
		if s.Series[i] != w {
			t.Errorf("series[%d] = %+v, want %+v", i, s.Series[i], w)
		}
	}
	// Busiest first: bob 8 total, alice 8 total → tie broken by key.
	if len(s.Clients) != 2 || s.ClientsTotal != 2 {
		t.Fatalf("clients = %+v", s.Clients)
	}
	if s.Clients[0].Key != "alice" || s.Clients[0].Allowed != 7 || s.Clients[0].Denied != 1 {
		t.Errorf("clients[0] = %+v", s.Clients[0])
	}
	if s.Clients[1].Key != "bob" || s.Clients[1].Allowed != 2 || s.Clients[1].Denied != 6 {
		t.Errorf("clients[1] = %+v", s.Clients[1])
	}
	if s.Clients[1].DenyPercent != 75 {
		t.Errorf("bob deny percent = %v, want 75", s.Clients[1].DenyPercent)
	}
}

func TestAggregateEmptyAndCap(t *testing.T) {
	s := aggregate(50, make([]map[string]string, 5), 0)
	if s.Totals.DenyPercent != 0 || len(s.Clients) != 0 || s.Clients == nil || len(s.Series) != 5 {
		t.Errorf("empty snapshot = %+v (clients must be [] not null)", s)
	}

	h := map[string]string{}
	for i := range maxClients + 25 {
		h[fmt.Sprintf("a:k%03d", i)] = "1"
	}
	s = aggregate(50, []map[string]string{h}, 1)
	if len(s.Clients) != maxClients || s.ClientsTotal != maxClients+25 {
		t.Errorf("listed %d of %d clients, want %d of %d", len(s.Clients), s.ClientsTotal, maxClients, maxClients+25)
	}
}

func TestNilRecorderIsSafe(t *testing.T) {
	var r *Recorder
	r.Record("alice", true) // must not panic
	r.Run(context.Background(), time.Millisecond)
}

// Two instances write to the same Redis; the reader sees the sum, and counts both.
func TestRecordFlushSnapshotAcrossInstances(t *testing.T) {
	mr, rdb := newRedis(t)
	a := NewRecorder(rdb, "inst-a", quietLog())
	b := NewRecorder(rdb, "inst-b", quietLog())

	for range 3 {
		a.Record("alice", true)
	}
	a.Record("alice", false)
	b.Record("alice", true)
	b.Record("svc:with:colons", false)
	if err := a.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := b.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}

	mr.SetTime(t0.Add(time.Second)) // the bucket written at t0 is now a complete second
	snap, err := NewReader(rdb, time.Second).Snapshot(context.Background(), 5)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Instances != 2 {
		t.Errorf("instances = %d, want 2", snap.Instances)
	}
	if snap.Totals.Allowed != 4 || snap.Totals.Denied != 2 {
		t.Errorf("totals = %+v, want allowed 4 denied 2", snap.Totals)
	}
	got := map[string]Client{}
	for _, c := range snap.Clients {
		got[c.Key] = c
	}
	if c := got["alice"]; c.Allowed != 4 || c.Denied != 1 {
		t.Errorf("alice = %+v, want 4 allowed 1 denied", c)
	}
	if c := got["svc:with:colons"]; c.Denied != 1 {
		t.Errorf("key with colons = %+v, want 1 denied", c)
	}

	// The still-filling second is excluded, so a reader in the same second sees nothing yet.
	mr.SetTime(t0)
	snap, err = NewReader(rdb, time.Second).Snapshot(context.Background(), 5)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Totals.Allowed != 0 {
		t.Errorf("current second leaked into the snapshot: %+v", snap.Totals)
	}

	// Heartbeats expire: 30 s later neither instance counts as alive.
	mr.SetTime(t0.Add(30 * time.Second))
	snap, _ = NewReader(rdb, time.Second).Snapshot(context.Background(), 5)
	if snap.Instances != 0 {
		t.Errorf("instances after 30 s of silence = %d, want 0", snap.Instances)
	}
}

func TestFlushWithNothingStillSendsHeartbeat(t *testing.T) {
	mr, rdb := newRedis(t)
	r := NewRecorder(rdb, "idle", quietLog())
	if err := r.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	mr.SetTime(t0.Add(time.Second))
	snap, err := NewReader(rdb, time.Second).Snapshot(context.Background(), 5)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Instances != 1 || snap.Totals.Allowed+snap.Totals.Denied != 0 {
		t.Errorf("snapshot = %+v, want 1 instance and no traffic", snap)
	}
}

func TestKeyCapFoldsIntoOther(t *testing.T) {
	mr, rdb := newRedis(t)
	r := NewRecorder(rdb, "cap", quietLog())
	for i := range maxKeysPerInterval + 10 {
		r.Record(fmt.Sprintf("k%d", i), true)
	}
	if err := r.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	mr.SetTime(t0.Add(time.Second))
	snap, err := NewReader(rdb, time.Second).Snapshot(context.Background(), 2)
	if err != nil {
		t.Fatal(err)
	}
	if snap.ClientsTotal != maxKeysPerInterval+1 {
		t.Errorf("clients_total = %d, want %d (cap + the %q bucket)", snap.ClientsTotal, maxKeysPerInterval+1, OtherKey)
	}
	if snap.Totals.Allowed != int64(maxKeysPerInterval+10) {
		t.Errorf("allowed = %d, want every request counted even beyond the cap", snap.Totals.Allowed)
	}
}

func TestSnapshotRejectsBadWindow(t *testing.T) {
	_, rdb := newRedis(t)
	rd := NewReader(rdb, time.Second)
	for _, w := range []int{0, -1, MaxWindow + 1} {
		_, err := rd.Snapshot(context.Background(), w)
		var ve *ratelimit.ValidationError
		if !errors.As(err, &ve) || ve.Field != "window" {
			t.Errorf("window %d: err = %v, want a ValidationError on field window", w, err)
		}
	}
}

func TestRedisDown(t *testing.T) {
	mr, rdb := newRedis(t)
	r := NewRecorder(rdb, "down", quietLog())
	r.Record("alice", true)
	mr.Close()

	if err := r.Flush(context.Background()); err == nil {
		t.Error("Flush with Redis down returned nil, want an error")
	}
	// The failed batch is dropped, not kept forever: the next flush starts empty.
	r.mu.Lock()
	pending := len(r.cur)
	r.mu.Unlock()
	if pending != 0 {
		t.Errorf("%d keys still pending after a failed flush, want the batch dropped", pending)
	}

	_, err := NewReader(rdb, time.Second).Snapshot(context.Background(), 5)
	if !errors.Is(err, ratelimit.ErrStoreUnavailable) {
		t.Errorf("Snapshot error = %v, want ErrStoreUnavailable (→ 503)", err)
	}
}

// Run flushes on a timer and once more when its context ends.
func TestRunFlushesOnShutdown(t *testing.T) {
	mr, rdb := newRedis(t)
	r := NewRecorder(rdb, "run", quietLog())
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r.Run(ctx, time.Hour); close(done) }() // the ticker never fires: only the final flush runs

	r.Record("alice", true)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after its context was canceled")
	}

	mr.SetTime(t0.Add(time.Second))
	snap, err := NewReader(rdb, time.Second).Snapshot(context.Background(), 5)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Totals.Allowed != 1 {
		t.Errorf("allowed = %d, want 1 (the final flush on shutdown)", snap.Totals.Allowed)
	}
}
