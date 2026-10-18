# ADR-0007: Custom Go load tester with sound over-allowance checks

- Status: Accepted
- Date: 2026-10-18
- Spec: US-8, NFR-1 to NFR-4, NFR-2b

## Context

The load test must send ≥ 500 RPS to one key for 60 s, then print pass/fail for throughput, p99 latency, 5xx rate and, most importantly, **zero over-allowance**. For sliding mode that includes "no window holds more than `limit` ALLOWs". This needs per-request timing data, not just aggregates.

| Tool | Fit |
|---|---|
| k6 | Strong aggregates and thresholds. Per-request timestamps for a window check are awkward. Needs JS and a separate install. |
| vegeta | Open-loop and exports per-request results. Still needs a custom analyzer. |
| **Custom Go (`cmd/loadtest`)** | Records exact `sent`/`recv` per request and checks every criterion in one place. Same language as the service. |

## Decision

- Build `cmd/loadtest`: an **open-loop** sender (request *i* is sent at `start + i/rps`, regardless of responses), so server slowness shows up as latency instead of quietly lowering the load (avoids coordinated omission). In-flight requests are capped. A dropped send fails NFR-1.
- Two scenarios on fresh keys: `tb` (`rate=100, burst=50`) and `sw` (`rate=50, burst=50`, window = 1 s).
- Over-allowance checks use only **sound** bounds. The server decides each request at a time inside that request's `[sent, recv]`, and the tester and Redis share one machine:
  - TB: `allows ≤ floor(burst + rate × span)`, where `span` = last recv − first sent.
  - SW: total `allows ≤ limit × ceil(span / window)`, and no more than `limit` allows have their whole `[sent, recv]` inside any `[t, t + window)`.
  - NFR-2b: `allows ≥ 95%` of the bound.
- Exit code 0 only if all criteria pass.

## Consequences

- A reported over-allowance is real (no false failures). A violation right at a window edge could go unnoticed by the load test. Script tests with pinned time cover that exact property.
- We own about 250 lines of tool code, which is also good Go practice (goroutines, `net/http` client tuning, percentiles).
- The sliding scenario uses `rate=50` instead of the spec's example `rate=100`, so that the window is exactly 1 s and NFR-2's literal "1-s window" wording applies directly. It is still ≥ 10x below the offered load, so both ALLOW and DENY occur.
