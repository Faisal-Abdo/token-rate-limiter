# ADR-0008: Dashboard stats are per-second buckets in Redis, flushed in the background

- Status: Accepted
- Date: 2026-12-19
- Spec: brief stretch goals (dashboard, distributed mode), NFR-3, NFR-5, NFR-6

## Context

The dashboard must show live ALLOW/DENY rates **per client**. Two constraints pull against each other:

- **Distributed mode:** with several instances, per-process counters would show each instance's slice only. The view has to be cluster-wide.
- **Hot path:** `/v1/check` has a p99 budget of 10 ms (NFR-3) and must not get slower, or fail, because of statistics.

ADR-0003 already established that anything shared across instances uses Redis time. Prometheus labels per client were ruled out in `metrics.go`: keys are unbounded, so one time series per key would grow memory without limit.

Options:
- **Prometheus with a `key` label:** unbounded cardinality. Rejected.
- **Per-instance in-memory counters, dashboard asks every instance:** needs service discovery and merges N partial answers. Rejected.
- **`HINCRBY` on every check:** exact, but adds a third Redis call to every decision and ties statistics to the 50 ms budget. Rejected.
- **In-memory counters per instance, flushed to Redis once a second.** Chosen.

## Decision

- `stats.Recorder.Record(key, allowed)` only updates an in-memory map under a mutex. No I/O on the check path.
- A background goroutine flushes every second. It reads `TIME` from Redis, then in one pipeline does `HINCRBY rl:stats:<second> a:<key> n` / `d:<key> n`, `EXPIRE` (130 s), and refreshes the instance heartbeat (`ZADD rl:instances`).
- `stats.Reader.Snapshot(window)` reads the last `window` complete seconds (1..120) with one pipeline of `HGETALL` and sums them. The still-filling current second is excluded, so figures lag by about 1 to 2 s.
- Active instances are counted from a sorted set of heartbeats (alive = flushed in the last 15 s).
- Memory and Redis work are bounded: at most 5,000 distinct keys per flush interval per instance. Further keys are folded into a `(other)` pseudo-client, and every request is still counted in the totals. The snapshot lists at most 100 clients.
- Stats are best effort. If a flush fails the batch is dropped (the Prometheus counters still count every decision), and a warning is logged once when the failure starts and once when it recovers. A final flush runs on clean shutdown.
- The dashboard (`GET /dashboard`) and its data (`GET /admin/v1/stats?window=N`) are served by the **admin** server, so they stay behind the same access rule as the rest of the admin API (D1).

## Consequences

- No extra latency or failure mode on `/v1/check`. Verified by the load test: p99 stays well under 10 ms with stats on.
- The dashboard is the same from every instance, because it reads shared state.
- Counts are attributed to the second in which they were *flushed*, so a burst can be shifted by up to 1 s between buckets. Totals over a window stay exact; per-second bars are approximate.
- If an instance is killed hard (`SIGKILL`), up to 1 s of its counts is lost. Decisions are unaffected.
- Client keys appear in the dashboard, so the dashboard is as sensitive as the admin list endpoint. The page renders keys with `textContent` only, and a strict Content-Security-Policy backs that up.
