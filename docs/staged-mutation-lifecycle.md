# Staged mutation lifecycle

This guide describes the GraphCache transaction interfaces and the Server call
paths that use them. The [GraphStore specification](specification.md) defines the
target publication contract. GraphCache prepares reversible changes. The Server
owns the final durable Graph, Receipt and Origin outcome.

## Ownership and phases

Every graph transaction has one goroutine owner. The owner must resolve it
before reentering the same GraphCache. Results are detached from the journal.
Abort is idempotent, including after Commit. Commit after close panics for
graph transactions. Planning, accepted projections, results, dictionary/index
undo, TTL/HLC barriers and contribution identity remain operation-specific.

| Path | Locks held after successful preparation | Prepared state | Commit prerequisite |
| --- | --- | --- | --- |
| Edge Delete, contribution Delete | `mu -> publicationGate` | Prepare computes undo/results without applying; Begin also calls Apply | Apply required, including an empty projection |
| Edge Add | `mu -> publicationGate -> searchCommitMu` | Begin applies hidden Edge and endpoint/search effects | Applied |
| Edge Create/replay | `mu -> publicationGate` | Begin applies hidden Edge effects; endpoints unchanged | Open, including no effect |
| Vertex Put/Delete | `mu -> publicationGate -> searchCommitMu` | Begin applies hidden effects when accepted | Open; empty/no-effect stages valid with `applied=false` |
| SystemMetadata | Independent metadata mutex | Prepared next image | Commit installs image then unlocks; repeated close is harmless |

User projection/document callbacks execute outside exclusive graph locks.
Preparation retries preserve the existing lock order. Graph rollback runs
before release; locks release in reverse acquisition order. A preparation or
Apply panic uses each operation's existing sparse rollback and cleanup path.
SystemMetadata does not share the graph lifecycle or release callback.

Receipt commits acquire service publication, receipt origin cut, Store,
GraphCache, origin tracker, then Log. They stage all fallible changes before
entering WAL. The log installs WAL then ring/sequence; its post-ring callback
releases Store, GraphCache, then origin, while Log readers are excluded. All
three release before dispatcher backpressure; the outer service gates remain
held. The callback performs no new graph mutation. SystemMetadata instead
uses `CommitWithPublication`: WAL, image installation, then ring.

The publication coordinator takes ownership of each acquired stage. Local
operations classify duplicates under both service gates. An authorized
duplicate returns the original result before reservation, capacity checks or
a new graph plan. New groups reserve result space and restore the receipt
clock floor before selecting their origin sequence. Replicated operations enter
with the replication gate held, validate the origin evidence and maximal relay
frame, then prepare the committed receipt group before planning their local
effects. Both paths check cancellation immediately before WAL. A peer retains
its exact receiver-local envelope across a WAL attempt.

| WAL disposition | Service response | Recovery action |
| --- | --- | --- |
| Committed and published | Return the original result, including after cancellation during WAL | Continue serving |
| Definitely unapplied | Sequence or WAL capacity rejection returns `ResourceExhausted`, Search admission uses its typed status, and other WAL failures return `Unavailable` | Roll back open stages and allow retry |
| Indeterminate, including loss of acknowledgement or contradictory WAL evidence | `Unavailable` even with a nested capacity sentinel | Fence until recovery establishes the committed state |
| WAL proved successful but publication was interrupted | `Unavailable` if the call returns an error | Fence until recovery finishes publication |

A panic after starting the WAL attempt also fences the runtime. A definite-abort
retry stages the current graph cut again. Successful publication releases the
Store, graph and origin under the Log lock before subscriber dispatch.

### Mutation inputs, decisions and effects

Core's pre-v1 checked mutation functions receive a separate origin-only
`WriteAdmission`. Server authorization supplies required live endpoints and
per-input lifecycle restrictions. Receipt Vertex Put can also request lifecycle
reduction evidence for later disclosure. The admitted Edge carries the durable
endpoint-creation policy. Peer apply and WAL replay consume the admitted effects
without evaluating the origin's authority or endpoint liveness again.

| Mutation | Originating input and admission | Input-aligned result | Durable effect |
| --- | --- | --- | --- |
| Vertex Put | Vertex value and expiration, optional absence condition, lifecycle authority | Live, expired, superseded or condition missed | Live value or causal barrier for an accepted expiration. Superseded and condition-missed inputs contribute no effect. |
| Edge Put | Directed pair, weight, expiration and origin constraints | Live, expired, superseded or condition missed | A live accepted Put resets the source set. An expired accepted Put records a causal effect. |
| Edge Add | Directed pair and source weight/expiration, contribution identity and optional endpoint check | Acceptance and the effective weight after each request position | Accepted source with the original contribution ID and endpoint-creation policy. An implicit ID uses the original wire slot, including positions omitted from the admitted batch. |
| Vertex, Edge and contribution Delete | Key, directed pair, or directed pair plus source ID | Causal acceptance and whether the object existed at that position | An accepted deletion carries its tombstone, including when the object was absent. Repeated identities retain individual results. |
| Edge Create | Directed pair, weight and expiration, both endpoints live and Edge absent on the same cut | Created and live, already present, endpoint unavailable, or expired | Only a created Edge installs its source. HA Create requires cluster-wide absence proof and stays disabled. |
| Mixed Put and Add | Ordered Vertex Put intents followed by Edge Add intents, with origin lifecycle and endpoint constraints | The corresponding Put dispositions and Add acceptance/weights at each original index | A receiver records its own accepted Put/barrier and source positions in the relay projection. |

Counts, accepted indexes, RPC observations and WAL effects are derived from
these decisions. Count-only Core paths can omit materializing the result slice.
Receipt status and duplicate replies use the original result bytes, including
the exact float32 bits of an Add. Each receipt envelope holds the original
intent and receipts plus its accepted effects. WAL and relay codecs project
these fields and validate untrusted evidence at decode, including bounds,
index order, origin identity, intent digest and receipt alignment. Edge Add WAL
also cross-checks its encoded accepted-index table. The mutation wire and WAL
formats stay unchanged by this Core API cleanup.

### Graph projection ownership

| Projection | Owner and publication point |
| --- | --- |
| RAM Vertex membership, dictionary and prefix | GraphCache updates these with each physical slot insertion or removal under its aggregate lock. Ordinary Delete and TTL collection give the graph the exact removed keys. Releasing a resident payload preserves the slot and projections. |
| RAM Search | Prepared Vertex and implicit-endpoint stages publish the final document for each touched key under `searchCommitMu` and roll it back before unlocking on abort. Ordinary mutations, peer effects and TTL collection synchronize slot changes with the same Search read barrier. A Search capture keeps the barrier through hydration. Whole-state installation publishes or restores the complete graph and index together. |
| RAM Edge topology | The Edge bucket owns its dictionary references and retained counts. GraphCache maintains the per-tail head index on actual bucket creation or removal, including reclamation and rollback. A live degree read folds admitted buckets and tests both endpoints at its captured time. |
| Tarp Vertex metadata and Edge indexes | The typed row writer stages Vertex metadata alongside the authoritative Vertex. Edge writes maintain incoming adjacency and Source indexes in the same batch. The database writer observes final incoming-key presence so opaque bulk, maintenance and generation writers also update retained topology counts once per changed pair. |
| Disk Search | The relay stages the accepted-key journal with graph, origin and service rows. Typed Vertex writes supply the logical key and encoded postimage. Custom raw stagers pass through a physical-row adapter. Both compare against the same pinned preimage. Repeated writes, implicit endpoints and retry use the final changed keys. Admission retains only touched postimages within its proposal budget. The disk index publishes a certified base plus its journal suffix. |
| Durable expiry and replacement | Queries apply TTL at their read time. Bounded collection rechecks the candidate rows, stages the reclaimed Vertex deadline watermark and publishes residency changes after commit. The watermark protects a later read after a clock rollback. Ordinary writes and expiry keep the selected generation and Search source epoch. A verified whole-graph replacement installs its own source epoch. |

Standalone Create is staged even without receipts when Log/Clock exist.
Legacy graph-only Put/Add/Delete stay graph-first, retaining `pending.applied`
and exact retry evidence after failed append. They are not converted to
receipt atomicity. Whole-state capture retains graph, receipts, retired
catalog, origins, Log position, HLC and the exact durable-tip witness.

## Measurements from #1667

Predeclared diagnostic comparison: same Go toolchain, host, benchmark selector,
`-benchtime=100x -count=3 -benchmem`; compare medians, no selected samples.
Budget: no added allocations/op, at most 5% bytes/op and 5% ns/op increase.
Timing failures require investigation; shared-host results cannot qualify
production latency or throughput. The short iteration count bounds retained
receipt fixtures and is identical for baseline/final.

```sh
go test ./core/graphcache -run '^$' -bench 'Benchmark(EdgeCreateTransaction|EdgeDeleteTransactionAbort|GraphCacheStagingCosts|PutVertex_Search|AddEdges_ExistingBatch)$' -benchmem -benchtime=100x -count=3
go test ./server/service -run '^$' -bench 'BenchmarkPublicReceipt(VertexPut|VertexDelete|EdgeAdd|EdgeDelete)Admission$' -benchmem -benchtime=100x -count=3
```

The development host is Darwin arm64, Go 1.27.0, shared with other work. A
writable isolated Go cache is required in the restricted execution environment.
Baseline/final raw logs and hashes are retained with the task evidence.

The one declared diagnostic comparison completed for 19 benchmark cases:
allocations/op were unchanged in every case, maximum median bytes/op increase
was 0.014%, and maximum median time increase was 4.76% (Edge Delete Abort).
All diagnostic medians were within the predeclared budgets. Raw
[baseline/final logs and comparison](evidence/staged-mutation-lifecycle/) and
[SHA-256 manifest](evidence/staged-mutation-lifecycle/sha256.json) retain all
three repetitions. These shared-host observations are not final qualification.

Final quiet-host measurement remains pending: matched exact-source/image
search-enabled batch/receipt workloads, throughput, latency, allocations,
lock hold/writer delay, relay lag, retained and peak memory. Existing workload
floors remain unchanged. Native HA partition/rejoin and final-stack evidence
remain pending independently of unit, held-WAL, replay, crash/reopen and
Snapshot+tail tests. Coordinate final evidence with #1610; historical source
or unit success does not close these exits.

## Characterization from #1667

The added paired GraphCache transaction tests passed on unchanged production
source before extraction and on the refactor. They cover local and replicated
Delete/contribution Prepare, Apply, Begin, pre-Apply Commit rejection followed
by Abort, detached results, nil/double close, and empty/no-effect Vertex
Commit/Abort with `applied=false`. `staged_lifecycle_test.go` checks ownership
and both lock sets during rollback panic cleanup. Add retains its original
Edge-rollback-before-Vertex-cleanup boundary.

`staged_publication_test.go` uses real Store, graph, origin and Log stages to
check Store-before-graph-before-origin release, continued outer gate ownership,
panic before WAL, interrupted release after ring installation, and panic after
the successful commit call returns. Partial publication is unavailable through
the service receipt view. `create_edges_test.go` covers receipt-present and
receipt-absent definite abort/retry, indeterminate outcome, WAL panic,
cancellation before WAL, and cancellation inside a successful WAL call.

Existing selected tests retain original receipt/WAL bytes, held-WAL graph and
whole-cut visibility, exact relay retry evidence, capacity recovery, multi-hop
Vertex effects, crash/reopen, current-format rejection and Snapshot/durable-tip
capture. Legacy graph-first retry tests and Core post-ring dispatcher tests
remain part of validation. SystemMetadata and its independent journal were
not routed through the shared release callback.
