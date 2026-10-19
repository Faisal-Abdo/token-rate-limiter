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
