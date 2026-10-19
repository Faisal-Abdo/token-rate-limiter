package main

import (
	"fmt"
	"math"
	"net/http"
	"slices"
	"time"
)

// Targets from the spec (NFR-1, NFR-2b, NFR-3).
const (
	minRPS        = 500
	minSpan       = 60 * time.Second
	minAllowRatio = 0.95
	maxP99        = 10 * time.Millisecond
)

// scenario is one load-test run against a single fresh key.
type scenario struct {
	name  string
	rate  float64
	burst int64
	mode  string // "token_bucket" or "sliding_window"
}

// window is the sliding-window length, computed exactly like sliding_window.lua:
// ceil(burst × 1,000,000 / rate) µs (A3).
func (s scenario) window() time.Duration {
	return time.Duration(math.Ceil(float64(s.burst)*1e6/s.rate)) * time.Microsecond
}

// sample is one request. sent and recv carry Go's monotonic clock reading.
type sample struct {
	sent, recv time.Time
	status     int   // 0 if there was no response
	err        error // transport error
	dropped    bool  // never sent: the in-flight cap was hit
}

type criterion struct {
	name   string
	pass   bool
	detail string
}

// analyze applies the pass/fail rules of design §9.3. Every bound is "sound":
// the server decided each request somewhere inside its [sent, recv], so a
// reported over-allowance is real, never a measurement artifact.
func analyze(sc scenario, samples []sample) []criterion {
	var (
		dropped, completed, transportErrs, serverErrs int
		allows                                        []sample
		latencies                                     []time.Duration
		first, last                                   time.Time
	)
	for _, s := range samples {
		if s.dropped {
			dropped++
			continue
		}
		if first.IsZero() || s.sent.Before(first) {
			first = s.sent
		}
		if s.err != nil {
			transportErrs++
			continue
		}
		completed++
		if s.recv.After(last) {
			last = s.recv
		}
		switch {
		case s.status == http.StatusOK:
			allows = append(allows, s)
			latencies = append(latencies, s.recv.Sub(s.sent))
		case s.status == http.StatusTooManyRequests:
			latencies = append(latencies, s.recv.Sub(s.sent))
		case s.status >= 500:
			serverErrs++
		}
	}

	var span time.Duration
	if completed > 0 {
		span = last.Sub(first)
	}
	var out []criterion

	// NFR-1: throughput.
	rps := 0.0
	if span > 0 {
		rps = float64(completed) / span.Seconds()
	}
	out = append(out, criterion{
		name:   "NFR-1 throughput",
		pass:   rps >= minRPS && dropped == 0 && span >= minSpan,
		detail: fmt.Sprintf("%.1f completed/s (>= %d), dropped %d (== 0), span %.3fs (>= %s)", rps, minRPS, dropped, span.Seconds(), minSpan),
	})

	// NFR-2: no over-allowance, and NFR-2b: no excess denial against the same bound.
	var bound float64
	if sc.mode == "sliding_window" {
		w := sc.window()
		bound = float64(sc.burst) * math.Ceil(float64(span)/float64(w))
		out = append(out, criterion{
			name:   "NFR-2 no over-allow (total)",
			pass:   float64(len(allows)) <= bound,
			detail: fmt.Sprintf("allows %d <= limit × ceil(span / window) = %.0f", len(allows), bound),
		})
		most := maxInWindow(allows, w)
		out = append(out, criterion{
			name:   "NFR-2 no over-allow (per window)",
			pass:   int64(most) <= sc.burst,
			detail: fmt.Sprintf("most allows inside one %s window: %d (<= %d)", w, most, sc.burst),
		})
	} else {
		bound = math.Floor(float64(sc.burst) + sc.rate*span.Seconds())
		out = append(out, criterion{
			name:   "NFR-2 no over-allow",
			pass:   float64(len(allows)) <= bound,
			detail: fmt.Sprintf("allows %d <= floor(burst + rate × span) = %.0f", len(allows), bound),
		})
	}
	out = append(out, criterion{
		name:   "NFR-2b no excess denial",
		pass:   float64(len(allows)) >= minAllowRatio*bound,
		detail: fmt.Sprintf("allows %d >= %.0f%% of %.0f = %.1f", len(allows), minAllowRatio*100, bound, minAllowRatio*bound),
	})

	// NFR-3: latency of decision responses (200 and 429).
	p50, p99 := percentile(latencies, 0.50), percentile(latencies, 0.99)
	out = append(out, criterion{
		name:   "NFR-3 latency",
		pass:   len(latencies) > 0 && p99 < maxP99,
		detail: fmt.Sprintf("p50 %s, p99 %s (< %s) over %d decisions", p50, p99, maxP99, len(latencies)),
	})

	// NFR-4: errors.
	out = append(out, criterion{
		name:   "NFR-4 errors",
		pass:   serverErrs == 0 && transportErrs == 0,
		detail: fmt.Sprintf("5xx %d, transport errors %d (both == 0)", serverErrs, transportErrs),
	})
	return out
}

// maxInWindow returns the largest number of allowed requests whose whole
// [sent, recv] interval fits inside one window [t, t+w). It is enough to try
// t = each request's sent time: for any such set, moving t up to the set's
// earliest sent time keeps every interval inside.
func maxInWindow(allows []sample, w time.Duration) int {
	sorted := slices.Clone(allows)
	slices.SortFunc(sorted, func(a, b sample) int { return a.sent.Compare(b.sent) })

	most := 0
	for i := range sorted {
		end := sorted[i].sent.Add(w)
		n := 0
		// sent is sorted, so stop at the first request sent at or after the window end.
		for j := i; j < len(sorted) && sorted[j].sent.Before(end); j++ {
			if sorted[j].recv.Before(end) {
				n++
			}
		}
		most = max(most, n)
	}
	return most
}

// percentile uses the nearest-rank method: the smallest value with at least
// q of all values at or below it. It returns 0 for no data.
func percentile(d []time.Duration, q float64) time.Duration {
	if len(d) == 0 {
		return 0
	}
	sorted := slices.Clone(d)
	slices.Sort(sorted)
	idx := int(math.Ceil(q*float64(len(sorted)))) - 1
	return sorted[max(idx, 0)]
}
