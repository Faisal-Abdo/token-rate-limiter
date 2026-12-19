# ADR-0009: Multi-instance deployment, and an explicit opt-in for a non-loopback admin address

- Status: Accepted
- Date: 2026-12-19
- Spec: D1, NFR-5, brief stretch goal "distributed mode"

## Context

NFR-5 said several instances "should also be correct" because all state and time live in Redis, but v1 did not test or promise it. Making distributed mode a real feature means proving it and giving people a way to run it.

Running it in containers collides with D1. The admin API has no authentication, so startup fails unless `RL_ADMIN_ADDR` is a loopback IP. Inside a container, a loopback-only listener cannot be reached through a published port, and a load balancer on the container network cannot reach it either.

## Decision

**Distributed mode needs no change to the limiting code.** Every decision is already one atomic Lua call on Redis time, and there is no per-instance cache. What was missing was evidence and packaging:

- `internal/httpapi/cluster_test.go` runs three complete handler stacks (separate Redis clients, like separate processes) against one Redis: 1,500 simultaneous checks on one key never exceed the NFR-2 bound in either mode, config and mode changes made through one instance are enforced by the others at once, and the dashboard sums all three.
- `cmd/loadtest -target a,b,c` sends requests round-robin to several instances. It runs the same NFR-1 to NFR-4 checks on the combined result.
- A `Dockerfile`, and a compose profile `app` that runs `limiter` (scale with `--scale limiter=N`) behind an nginx round-robin load balancer.

**Admin address opt-out.** `RL_ADMIN_ALLOW_NON_LOOPBACK=true` lets `RL_ADMIN_ADDR` be any address. The default is unchanged (loopback only, startup fails otherwise), the error message names the variable, and the service logs a warning at startup when it is on.

In the compose file:
- the `limiter` containers set it, but publish **no** ports;
- only the load balancer publishes 8080 and 8081, and both are bound to the **host's 127.0.0.1**, so the admin API and dashboard are reachable from this machine only.

## Consequences

- Any other container on the compose network can reach the admin API of every instance. That is acceptable for local development and is the reason the option is off by default. Anyone deploying beyond a developer machine must add authentication or a private network first (admin authentication is still out of scope).
- The load balancer resolves `limiter` when it starts. After changing `--scale`, restart it: `docker compose restart lb`.
- Redis is still a single point of failure (Redis HA remains out of scope).
