# Token Rate Limiter

A token rate limiter project.

## Development workflow

This repo includes Claude Code subagents for each SDLC phase in `.claude/agents/`:
requirements-analyst → architect → implementer → test-engineer → code-reviewer →
security-auditor → docs-writer → release-engineer, plus debugger for maintenance.

## Running

Go 1.25+ and Docker (for Redis) are required. Configuration is environment
variables only; see `.env.example` for every variable and its default.

```sh
docker compose up -d redis              # Redis 7.4 with AOF (make redis-up)
go run ./cmd/ratelimiter                # public :8080, admin 127.0.0.1:8081 (make run)

# Configure a client, then check it
curl -X PUT 127.0.0.1:8081/admin/v1/clients/alice -d '{"rate":5,"burst":10,"mode":"token_bucket"}'
curl -X POST localhost:8080/v1/check -d '{"key":"alice"}'
```

## Testing

```sh
go test ./...                                          # unit + miniredis tests (make test)
RL_TEST_REDIS_ADDR=localhost:6379 go test -count=1 ./... # also the Lua script tests on real Redis (make test-integration)
```

Tests that need a real Redis skip themselves when `RL_TEST_REDIS_ADDR` is unset.
miniredis is used for HTTP and store wiring only; it is not proof that the Lua
scripts are correct.

Load test (service must be running; exit code 0 only if NFR-1 to NFR-4 pass):

```sh
RL_LOG_LEVEL=warn go run ./cmd/ratelimiter &
go run ./cmd/loadtest -scenario all -rps 600 -duration 60s   # make loadtest
```

## Dashboard

A live view of allowed and denied requests per client, for the whole cluster.
It is served by the admin server, so it follows the same access rule as the admin API.

```sh
go run ./cmd/ratelimiter            # then open http://127.0.0.1:8081/dashboard
```

It shows requests per second (allowed vs denied), the deny share, how many
instances are reporting, and a table of the busiest clients. Pick a 10 s, 60 s
or 2 min window. The same data is available as JSON from
`GET http://127.0.0.1:8081/admin/v1/stats?window=60` (window: 1 to 120 seconds).

How it works (ADR-0008): each instance counts decisions in memory and writes
them to Redis once a second, so `/v1/check` does no extra I/O and statistics
can never change an answer. Figures lag by about 1 to 2 seconds. At most 5,000
distinct clients are tracked per instance per second; the rest are grouped as
`(other)`.

## Running several instances (distributed mode)

All limiter state and the clock live in Redis, and every decision is one atomic
Lua call, so any number of instances can share the same Redis and give the same
answers. Config changes made through one instance apply to all of them at once.

With Docker, three instances behind an nginx load balancer:

```sh
make cluster-up          # docker compose --profile app up -d --build --scale limiter=3
curl -X PUT 127.0.0.1:8081/admin/v1/clients/alice -d '{"rate":5,"burst":10,"mode":"token_bucket"}'
curl -X POST 127.0.0.1:8080/v1/check -d '{"key":"alice"}'
# dashboard: http://127.0.0.1:8081/dashboard   (shows "Instances: 3")
make cluster-loadtest    # 600 rps on one key, sent round-robin to all 3 instances
make cluster-down
```

Without Docker, start more processes on different ports against the same Redis:

```sh
RL_PUBLIC_ADDR=:8080 RL_ADMIN_ADDR=127.0.0.1:8081 go run ./cmd/ratelimiter
RL_PUBLIC_ADDR=:8090 RL_ADMIN_ADDR=127.0.0.1:8091 go run ./cmd/ratelimiter
go run ./cmd/loadtest -target http://localhost:8080,http://localhost:8090 -admin http://127.0.0.1:8081
```

The load tester accepts a comma-separated `-target` list and applies the same
NFR-1 to NFR-4 checks to the combined result. If you change `--scale`, run
`docker compose restart lb` so the load balancer sees the new instances.

**Security note (ADR-0009):** inside a container the admin API cannot stay
loopback-only, so the compose file sets `RL_ADMIN_ALLOW_NON_LOOPBACK=true`.
It publishes nothing itself; only the load balancer does, and only on the
host's `127.0.0.1`. The admin API still has no authentication, so do not
publish port 8081 on other interfaces.

## Windows notes

If Windows Smart App Control blocks `go run` or `go test` ("An Application
Control policy has blocked this file"), run Go inside a container instead:

```sh
docker compose up -d redis
docker run --rm --network tokenbucketlimter_default -v "${PWD}:/src:ro" -w /src \
  -e GOFLAGS=-buildvcs=false -e GOCACHE=/tmp/gocache -e RL_TEST_REDIS_ADDR=redis:6379 \
  golang:1.26 go test -count=1 ./...
```
