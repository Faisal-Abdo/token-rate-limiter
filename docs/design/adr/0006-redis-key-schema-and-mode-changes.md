# ADR-0006: Redis key schema, client listing and mode-change handling

- Status: Accepted
- Date: 2026-10-18
- Spec: D5, A9, A10, A11, AC-3.x, NFR-5

## Context

We need keys for config and for two kinds of state. The schema must:
- be collision-free for arbitrary client keys (any UTF-8, ≤ 256 bytes, which may contain `:`, `{`, `}`),
- let one Lua script touch a client's config and both state keys together, including on Redis Cluster later,
- support "list all configured clients",
- apply A9 (discard state when the mode changes).

## Decision

- Keys: `rl:{<key>}:cfg` (HASH, no TTL), `rl:{<key>}:tb` (HASH, TTL), `rl:{<key>}:sw` (ZSET, TTL).
  - The `{<key>}` hash tag puts all three in one cluster slot. It has no cost on single-node Redis.
  - The fixed prefix and suffix make the mapping one-to-one, so different client keys can't share a Redis key.
- **Listing:** `SCAN … MATCH rl:{*}:cfg`, then strip the prefix and suffix and read each hash with a pipelined `HGETALL`. Results are de-duplicated (SCAN may repeat keys) and sorted. There is no separate index set, so there is nothing to keep in sync, and `SCAN` doesn't block Redis the way `KEYS` would.
- **Mode change:** `admin_put.lua` compares the stored mode (or the default mode if none) with the new one. If they differ, it deletes `tb` and `sw` in the same atomic step. `admin_delete.lua` deletes config and both state keys. As a safety net (for example, a default-mode change across restarts), each check script also deletes the *other* mode's state key.

## Consequences

- All per-client multi-key scripts are cluster-safe.
- Listing is O(keyspace) because SCAN walks every key. That is fine for v1. If there are ever many thousands of keys, an index set (in its own slot, updated outside the scripts) would be the next step.
- One extra `DEL` per check for the other mode's key. It costs O(1) and does nothing when the key is absent.
