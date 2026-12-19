// Command loadtest drives the rate limiter at a fixed request rate on one key,
// then prints PASS/FAIL for NFR-1 to NFR-4 (US-8, design §9).
//
//	go run ./cmd/loadtest -scenario all -rps 600 -duration 60s
//
// It exits 0 only if every criterion of every scenario passes.
package main

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// maxInFlight caps concurrent requests. Hitting it means the server can't keep
// up; the request is counted as dropped and NFR-1 fails.
const maxInFlight = 2000

var scenarios = map[string]scenario{
	// AC-8.2: rate well below the offered load, so both ALLOW and DENY occur.
	"tb": {name: "tb", rate: 100, burst: 50, mode: "token_bucket"},
	// rate == burst, so the window is exactly 1 s and NFR-2's "1-s window" applies literally (§9.4).
	"sw": {name: "sw", rate: 50, burst: 50, mode: "sliding_window"},
}

func main() {
	target := flag.String("target", "http://localhost:8080",
		"public API base URL; a comma-separated list sends requests round-robin to several instances")
	admin := flag.String("admin", "http://127.0.0.1:8081", "admin API base URL")
	rps := flag.Int("rps", 600, "requests per second to send (open loop)")
	duration := flag.Duration("duration", 60*time.Second, "how long to send for")
	which := flag.String("scenario", "all", "tb, sw or all")
	flag.Parse()

	var names []string
	switch *which {
	case "all":
		names = []string{"tb", "sw"}
	case "tb", "sw":
		names = []string{*which}
	default:
		fmt.Fprintf(os.Stderr, "unknown -scenario %q (want tb, sw or all)\n", *which)
		os.Exit(2)
	}
	if *rps <= 0 || *duration <= 0 {
		fmt.Fprintln(os.Stderr, "-rps and -duration must be > 0")
		os.Exit(2)
	}

	targets := splitTargets(*target)
	if len(targets) == 0 {
		fmt.Fprintln(os.Stderr, "-target must name at least one URL")
		os.Exit(2)
	}

	client := &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			MaxIdleConns:        maxInFlight,
			MaxIdleConnsPerHost: 1000, // reuse connections instead of dialing per request
			IdleConnTimeout:     90 * time.Second,
		},
	}

	allPass := true
	for _, name := range names {
		sc := scenarios[name]
		ok, err := runScenario(client, targets, *admin, sc, *rps, *duration)
		if err != nil {
			fmt.Fprintf(os.Stderr, "scenario %s: %v\n", name, err)
			os.Exit(1)
		}
		allPass = allPass && ok
	}

	if allPass {
		fmt.Println("\nRESULT: PASS")
		return
	}
	fmt.Println("\nRESULT: FAIL")
	os.Exit(1)
}

// splitTargets turns "a, b,,c/" into ["a" "b" "c"]: trimmed, no empties, no trailing slash.
func splitTargets(s string) []string {
	var out []string
	for _, t := range strings.Split(s, ",") {
		if t = strings.TrimRight(strings.TrimSpace(t), "/"); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func runScenario(client *http.Client, targets []string, admin string, sc scenario, rps int, duration time.Duration) (bool, error) {
	// A fresh key per run: full bucket / empty log and no leftovers from earlier runs.
	key := fmt.Sprintf("loadtest-%s-%d", sc.name, time.Now().UnixNano())
	cfgURL := admin + "/admin/v1/clients/" + url.PathEscape(key)
	body := fmt.Sprintf(`{"rate":%s,"burst":%d,"mode":%q}`, strconv.FormatFloat(sc.rate, 'f', -1, 64), sc.burst, sc.mode)
	if err := adminCall(client, http.MethodPut, cfgURL, body, http.StatusOK); err != nil {
		return false, fmt.Errorf("setup: %w", err)
	}
	defer func() {
		if err := adminCall(client, http.MethodDelete, cfgURL, "", http.StatusNoContent); err != nil {
			fmt.Fprintf(os.Stderr, "teardown of %s failed: %v\n", key, err)
		}
	}()

	fmt.Printf("\n== scenario %s: key=%s rate=%g burst=%d mode=%s, %d rps for %s across %d instance(s)\n",
		sc.name, key, sc.rate, sc.burst, sc.mode, rps, duration, len(targets))
	checkURLs := make([]string, len(targets))
	for i, t := range targets {
		checkURLs[i] = t + "/v1/check"
	}
	samples := sendLoad(client, checkURLs, key, rps, duration)

	printSummary(samples)
	pass := true
	for _, c := range analyze(sc, samples) {
		mark := "PASS"
		if !c.pass {
			mark, pass = "FAIL", false
		}
		fmt.Printf("[%s] %-34s %s\n", mark, c.name, c.detail)
	}
	return pass, nil
}

// sendLoad is an open-loop sender: request i goes out at start + i/rps whether
// or not earlier ones have returned. A closed loop (wait, then send) would let a
// slow server quietly lower the load and hide its latency ("coordinated omission").
func sendLoad(client *http.Client, checkURLs []string, key string, rps int, duration time.Duration) []sample {
	// +1 so the last request goes out exactly at start + duration; otherwise the
	// measured span would fall just short of the 60 s NFR-1 asks for.
	n := int(duration.Seconds()*float64(rps)) + 1
	samples := make([]sample, n) // each goroutine writes only its own index: no lock needed
	body := []byte(fmt.Sprintf(`{"key":%q}`, key))
	sem := make(chan struct{}, maxInFlight)
	var wg sync.WaitGroup

	start := time.Now()
	for i := range n {
		// Absolute schedule, so sleep jitter never accumulates.
		time.Sleep(time.Until(start.Add(time.Duration(float64(i) * float64(time.Second) / float64(rps)))))
		select {
		case sem <- struct{}{}:
		default:
			samples[i].dropped = true
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			// Round-robin over instances: with several, every instance sees the same key.
			samples[i] = send(client, checkURLs[i%len(checkURLs)], body)
		}()
	}
	wg.Wait()
	return samples
}

func send(client *http.Client, checkURL string, body []byte) sample {
	s := sample{sent: time.Now()} // time.Now carries the monotonic clock reading
	resp, err := client.Post(checkURL, "application/json", bytes.NewReader(body))
	if err != nil {
		s.recv, s.err = time.Now(), err
		return s
	}
	_, err = io.Copy(io.Discard, resp.Body) // read fully so the connection is reused
	resp.Body.Close()
	s.recv, s.status, s.err = time.Now(), resp.StatusCode, err
	return s
}

func adminCall(client *http.Client, method, u, body string, want int) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, u, bytes.NewBufferString(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != want {
		b, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("%s %s: got %d %s, want %d", method, u, resp.StatusCode, bytes.TrimSpace(b), want)
	}
	return nil
}

func printSummary(samples []sample) {
	statuses := map[int]int{}
	var dropped, transportErrs int
	for _, s := range samples {
		switch {
		case s.dropped:
			dropped++
		case s.err != nil:
			transportErrs++
		default:
			statuses[s.status]++
		}
	}
	codes := make([]int, 0, len(statuses))
	for c := range statuses {
		codes = append(codes, c)
	}
	sort.Ints(codes)
	fmt.Printf("requests: %d scheduled, %d dropped, %d transport errors; by status:", len(samples), dropped, transportErrs)
	for _, c := range codes {
		fmt.Printf(" %d=%d", c, statuses[c])
	}
	fmt.Println()
}
