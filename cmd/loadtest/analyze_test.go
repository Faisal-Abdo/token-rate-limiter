package main

import (
	"errors"
	"strings"
	"testing"
	"time"
)

var base = time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)

func ms(n float64) time.Duration { return time.Duration(n * float64(time.Millisecond)) }

// at builds a sample sent at offset `sent` with the given latency and status.
func at(sent, latency time.Duration, status int) sample {
	return sample{sent: base.Add(sent), recv: base.Add(sent + latency), status: status}
}

var (
	tbScenario = scenario{name: "tb", rate: 100, burst: 50, mode: "token_bucket"}
	swScenario = scenario{name: "sw", rate: 50, burst: 50, mode: "sliding_window"}
)

// steadyLoad sends rps requests/s for d with 1 ms latency; isAllowed decides each status.
func steadyLoad(rps int, d time.Duration, isAllowed func(i int, sent time.Duration) bool) []sample {
	n := int(d.Seconds()*float64(rps)) + 1
	out := make([]sample, n)
	for i := range n {
		sent := time.Duration(i) * time.Second / time.Duration(rps)
		status := 429
		if isAllowed(i, sent) {
			status = 200
		}
		out[i] = at(sent, ms(1), status)
	}
	return out
}

func find(t *testing.T, cs []criterion, name string) criterion {
	t.Helper()
	for _, c := range cs {
		if c.name == name {
			return c
		}
	}
	t.Fatalf("no criterion %q in %v", name, cs)
	return criterion{}
}

func TestAnalyzeTokenBucketPassesAtTheBound(t *testing.T) {
	// 600 rps for 60 s; span = 60.001 s, so bound = floor(50 + 100 × 60.001) = 6050.
	// The burst of 50, then every 6th request (100/s): 6042 allows.
	samples := steadyLoad(600, 60*time.Second, func(i int, _ time.Duration) bool { return i < 50 || i%6 == 0 })
	cs := analyze(tbScenario, samples)
	for _, c := range cs {
		if !c.pass {
			t.Errorf("%s failed: %s", c.name, c.detail)
		}
	}
}

func TestAnalyzeTokenBucketOverAllowFails(t *testing.T) {
	// 1 s of load: bound = floor(50 + 100 × 1.001) = 150. Allow 151.
	samples := steadyLoad(600, time.Second, func(i int, _ time.Duration) bool { return i < 151 })
	c := find(t, analyze(tbScenario, samples), "NFR-2 no over-allow")
	if c.pass {
		t.Errorf("151 allows passed: %s", c.detail)
	}
	samples = steadyLoad(600, time.Second, func(i int, _ time.Duration) bool { return i < 150 })
	if c := find(t, analyze(tbScenario, samples), "NFR-2 no over-allow"); !c.pass {
		t.Errorf("exactly the bound failed: %s", c.detail)
	}
}

func TestAnalyzeExcessDenialFails(t *testing.T) {
	// bound 150, 95% = 142.5: 142 allows is too strict, 143 is fine.
	for allows, want := range map[int]bool{142: false, 143: true} {
		samples := steadyLoad(600, time.Second, func(i int, _ time.Duration) bool { return i < allows })
		if c := find(t, analyze(tbScenario, samples), "NFR-2b no excess denial"); c.pass != want {
			t.Errorf("%d allows: pass = %v, want %v (%s)", allows, c.pass, want, c.detail)
		}
	}
}

func TestAnalyzeThroughput(t *testing.T) {
	t.Run("too short", func(t *testing.T) {
		samples := steadyLoad(600, 10*time.Second, func(int, time.Duration) bool { return false })
		if c := find(t, analyze(tbScenario, samples), "NFR-1 throughput"); c.pass {
			t.Errorf("a 10 s run passed NFR-1: %s", c.detail)
		}
	})
	t.Run("too slow", func(t *testing.T) {
		samples := steadyLoad(400, 60*time.Second, func(int, time.Duration) bool { return false })
		if c := find(t, analyze(tbScenario, samples), "NFR-1 throughput"); c.pass {
			t.Errorf("400 rps passed NFR-1: %s", c.detail)
		}
	})
	t.Run("dropped", func(t *testing.T) {
		samples := steadyLoad(600, 60*time.Second, func(int, time.Duration) bool { return false })
		samples[100] = sample{dropped: true}
		if c := find(t, analyze(tbScenario, samples), "NFR-1 throughput"); c.pass {
			t.Errorf("a dropped request passed NFR-1: %s", c.detail)
		}
	})
	t.Run("ok", func(t *testing.T) {
		samples := steadyLoad(600, 60*time.Second, func(int, time.Duration) bool { return false })
		if c := find(t, analyze(tbScenario, samples), "NFR-1 throughput"); !c.pass {
			t.Errorf("600 rps for 60 s failed: %s", c.detail)
		}
	})
}

func TestAnalyzeLatency(t *testing.T) {
	samples := steadyLoad(100, time.Second, func(int, time.Duration) bool { return true })
	if c := find(t, analyze(tbScenario, samples), "NFR-3 latency"); !c.pass {
		t.Errorf("1 ms latency failed: %s", c.detail)
	}
	// Make 2 of 101 requests slow: more than 1%, so p99 is slow.
	samples[0].recv = samples[0].sent.Add(ms(10))
	samples[1].recv = samples[1].sent.Add(ms(10))
	if c := find(t, analyze(tbScenario, samples), "NFR-3 latency"); c.pass {
		t.Errorf("p99 of 10 ms passed: %s", c.detail)
	}
}

func TestAnalyzeErrors(t *testing.T) {
	samples := steadyLoad(100, time.Second, func(int, time.Duration) bool { return true })
	samples[3].status = 503
	if c := find(t, analyze(tbScenario, samples), "NFR-4 errors"); c.pass || !strings.Contains(c.detail, "5xx 1") {
		t.Errorf("a 503 passed: %s", c.detail)
	}
	samples[3] = sample{sent: samples[3].sent, err: errors.New("connection reset")}
	if c := find(t, analyze(tbScenario, samples), "NFR-4 errors"); c.pass || !strings.Contains(c.detail, "transport errors 1") {
		t.Errorf("a transport error passed: %s", c.detail)
	}
}

func TestAnalyzeSlidingWindow(t *testing.T) {
	// Correct limiter: 50 allows at the start of every second, 3001 in total.
	// (60 s, as in the real run: over a few seconds ceil(span / window) adds a
	// whole extra window to the bound and NFR-2b becomes meaningless.)
	good := steadyLoad(600, 60*time.Second, func(i int, _ time.Duration) bool { return i%600 < 50 })
	for _, c := range analyze(swScenario, good)[1:4] { // NFR-2 total, per window, NFR-2b
		if !c.pass {
			t.Errorf("%s failed for a correct limiter: %s", c.name, c.detail)
		}
	}

	// Fixed-window bug: 50 at the end of second 0 and 50 at the start of second 1.
	// The total stays under the bound, but one window holds 100.
	bad := steadyLoad(600, 5*time.Second, func(i int, _ time.Duration) bool {
		return (i >= 550 && i < 600) || (i >= 600 && i < 650)
	})
	if c := find(t, analyze(swScenario, bad), "NFR-2 no over-allow (per window)"); c.pass {
		t.Errorf("fixed-window burst passed: %s", c.detail)
	}
}

func TestMaxInWindow(t *testing.T) {
	w := time.Second
	tests := []struct {
		name   string
		allows []sample
		want   int
	}{
		{"none", nil, 0},
		{"one", []sample{at(0, ms(1), 200)}, 1},
		// recv exactly at the window end is outside [t, t+w).
		{"edge excluded", []sample{at(0, ms(1), 200), at(ms(999), ms(1), 200)}, 1},
		{"just inside", []sample{at(0, ms(1), 200), at(ms(998), ms(1), 200)}, 2},
		// A slow response may straddle the edge: sound checks don't count it.
		{"straddler", []sample{at(0, ms(1), 200), at(ms(500), ms(600), 200), at(ms(900), ms(1), 200)}, 2},
		// Order of input doesn't matter.
		{"unsorted", []sample{at(ms(900), ms(1), 200), at(0, ms(1), 200), at(ms(100), ms(1), 200)}, 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := maxInWindow(tt.allows, w); got != tt.want {
				t.Errorf("maxInWindow = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestPercentile(t *testing.T) {
	d := []time.Duration{5, 1, 4, 2, 3, 6, 7, 8, 9, 10}
	for q, want := range map[float64]time.Duration{0.5: 5, 0.99: 10, 0.1: 1, 0.9: 9} {
		if got := percentile(d, q); got != want {
			t.Errorf("percentile(%v) = %d, want %d", q, got, want)
		}
	}
	if percentile(nil, 0.99) != 0 {
		t.Error("empty input should give 0")
	}
}

func TestScenarioWindow(t *testing.T) {
	if got := swScenario.window(); got != time.Second {
		t.Errorf("window(rate 50, burst 50) = %s, want 1s", got)
	}
	// Rounded up like the Lua: 7/3 s = 2,333,333.33 µs → 2,333,334 µs.
	if got := (scenario{rate: 3, burst: 7}).window(); got != 2_333_334*time.Microsecond {
		t.Errorf("window(rate 3, burst 7) = %s", got)
	}
}

func TestSplitTargets(t *testing.T) {
	cases := []struct {
		in   string
		want []string
	}{
		{"http://a:8080", []string{"http://a:8080"}},
		{"http://a:8080/", []string{"http://a:8080"}},
		{" http://a:8080 , http://b:8080/,, ", []string{"http://a:8080", "http://b:8080"}},
		{"", nil},
		{" , ", nil},
	}
	for _, c := range cases {
		got := splitTargets(c.in)
		if len(got) != len(c.want) {
			t.Errorf("splitTargets(%q) = %q, want %q", c.in, got, c.want)
			continue
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Errorf("splitTargets(%q) = %q, want %q", c.in, got, c.want)
			}
		}
	}
}
