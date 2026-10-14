# Project Brief: Token Bucket Rate Limiter Service

> Source: "5 Backend Projects Every GOAT Has Built" (@yatincodes), Project 01 — Beginner.
> Stack-agnostic spec; our chosen stack is recorded under **Decisions**.

A standalone API that rate-limits other APIs — not a feature, a product.

## Why
Most backends import a rate-limiting library. Building it as its own networked
service forces us to deal with shared state, clock precision, and concurrency.

## Core requirements
1. Expose an endpoint that, given a client key, returns ALLOW or DENY based on a token bucket algorithm.
2. Support per-client configurable limits (requests per second, burst size) set via an admin endpoint.
3. State must survive a service restart — persist bucket state, don't keep it only in memory.
4. Handle concurrent requests for the SAME client key without letting tokens be double-spent (race-condition safe).
5. Provide a sliding-window mode in addition to token bucket, selectable per client.
6. Return standard rate-limit headers (limit, remaining, reset time) on every response.
7. Include a load test proving correctness under 500+ concurrent requests per second.

## Stretch goals (later milestones — not in v1)
- Distributed mode: multiple instances of the limiter share state correctly.
- Tiny dashboard showing live request/deny rates per client.

## Skills targeted
Concurrency control, atomic operations, algorithm design, API contracts, load testing.

## Decisions
- **Language:** Go
- **State store:** Redis (run locally via Docker), using Lua scripts for atomic check-and-consume
- **Scope:** v1 = the 7 core requirements; stretch goals follow as separate milestones
