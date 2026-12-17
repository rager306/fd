---
title: "Carry per-chunk memory and readiness-order invariants into a shared embedding runner"
date: 2026-12-16
category: architecture-patterns
module: api/internal/embedkit
problem_type: architecture_pattern
component: service_layer
severity: high
applies_when:
  - "replacing per-chunk cache-aside embedding loops with one shared runner"
  - "reviewing a shared runner that returns assembled vectors or samples caller policy before a readiness gate"
tags:
  - embedding-orchestration
  - cache-aside
  - chunking
  - memory-retention
  - readiness
---

# Carry per-chunk memory and readiness-order invariants into a shared embedding runner

## Context

Three callers (the HTTP embedding handlers, the queue worker, and the batch manager's local drain) each ran their own cache-peek, miss-order, chunked-embed, and canonical-cache-backfill loop. They were unified behind one shared runner. Code review then found two defects that the extraction introduced because the shared runner was written around the chunks' data flow but not around the per-chunk invariants the old loops had held by construction:

- The runner assembled a result slice for every embedded text, so a caller that only consumes chunks through hooks retained every chunk's vectors until the run ended. On a large local batch that is the whole batch's vectors in memory at once instead of one chunk.
- The batch drain sampled the TEI sub-batch size while building the run policy, before the gate that waits for readiness. Capability discovery refreshes during warmup, so a recovered batch could run its whole drain with the pre-warmup default instead of the discovered limit.

## Guidance

When a shared runner replaces per-chunk loops, carry the loops' per-chunk resource bounds and policy-sampling points into the runner's API, and pin each with a regression test at the caller boundary.

1. **Do not assemble results the caller discards.** Keep the assembled-vector return for callers that map results onto response slots, and let hook-only callers opt out so live vectors stay bounded to the current chunk. Document the opt-out on the policy field, and make the default preserve the existing contract.
2. **Sample readiness-dependent policy after the gate that establishes readiness.** A size, limit, or capability read from a provider that warmup refreshes must be read after the readiness wait, not when the request or policy object is built. When the provider is one-shot after warmup, one post-gate sample is enough; keep the per-chunk gate for cancellation and idle checks.
3. **Keep the caller's chunk hooks as the only place it consumes a chunk.** Checkpointing, WAL writes, and waiter completion stay in caller hooks, and the runner writes the canonical cache backfill before invoking the resolved hook, so a hook-only caller's live vector retention stays bounded to the current chunk.

Rejected alternatives (recorded so they are not re-proposed without new evidence):

- **Always returning nil vectors from the runner.** Rejected because the HTTP handlers need the parallel result to build their response slots; the change is opt-in, not unconditional.
- **Adding a per-chunk chunk-size provider hook evaluated inside the runner.** Rejected as extra machinery: capability discovery is one-shot after warmup, so hoisting the first readiness gate before the single sample restores the old sizing without widening the policy surface.
- **Keeping the three per-chunk loops.** Rejected as the duplication this refactor removes; it is also why the invariants above must be stated rather than inherited from each loop.

## Why This Matters

The batch manager's old drain re-read the effective size after its readiness gate on every iteration, and each old loop only owned the texts and vectors of the chunk it was embedding. A shared runner makes both accidental. The memory regression can pin the whole batch's vectors as peak RSS and carries OOM risk under large background batches; the sizing regression can send oversized backend calls from recovered batches, which the drain routes to a backend error during the exact window (restart, warmup) when recovery matters.

## When to Apply

- Extracting a chunked cache-aside or batching loop into a shared runner used by more than one caller.
- Reviewing a shared orchestration API whose result type is consumed only through callbacks.
- Reviewing code that reads a readiness-, warmup-, or capability-dependent value before the wait that makes it valid.

## Examples

Result retention opt-out:

```go
var vectors [][]float32
if !policy.DiscardVectors {
    vectors = make([][]float32, len(texts))
}
```

Readiness-ordered sizing:

```go
if len(missing) == 0 {
    return true
}
if !m.readyForLocalDrain(batchID) { // can continue? ready and idle?
    return false
}
chunkSize := m.effectiveChunkSize() // provider is valid after readiness
```

## Related

- Regression tests: `TestRunDiscardVectors` in the shared runner's tests, and `TestManagerChunkSizeResolvedAfterReadiness` in the batch manager tests.
- `docs/same-host-embedding-service-contract.md` documents the cache-aside and readiness behavior these invariants protect.
- The refactor plan: `docs/plans/2026-12-16-132322-unify-3way-embed-orchestration.md`.
