# Replication architecture (RFC)

> Status: **Accepted** for v1.
> Tracking issue: [#175](https://github.com/anaregdesign/lantern/issues/175).
> Implementation: issues [#176–#192](https://github.com/anaregdesign/lantern/issues?q=label%3Aha).

The [High availability specification](specification/ha.md) defines the
normative operating contract. This RFC describes the replication algorithms,
wire formats and historical design decisions behind it.

---

## OIDC/RBAC extension boundary

[ADR 0012](decisions/0012-oidc-prefix-rbac.md), tracked by
[#1599](https://github.com/anaregdesign/lantern/issues/1599), defines the
security extension. Native source is in flight; final exact-source/provider/device
qualification remains in #1610. Public clients use OIDC/machine Role admission;
workload peers use an independent private listener and signed membership.
The leaderless invariants below apply to application data. Physical `data:`
keys preserve public logical keys; physical `sys:` contains native metadata.
System security changes use original fixed-membership consensus, separate origin
custody and qualified native time under the [authority contract](security-current-authority.md).
They do not use application HLC/LWW merge as authorization proof. Private data
log/Snapshot and control quorum transports retain distinct owners and typed
envelopes. Peers must validate public mode, storage version and peer trust before
bootstrap. Public scoped CDC is a separate authorized protocol; raw peer
Subscribe/Snapshot remains complete internal synchronization.

Control commit, cluster-wide enforcement and graph availability are distinct.
Writer loss prevents control changes/login and eventually protected serving
when leases expire. Manual replacement requires fencing and certified state;
there is no automatic security election. See ADR 0012 for the lease,
anti-rollback, durable system lane, recovery and response-publication contracts.

The #1658 browser-session interpretation uses security image v2, `LNSEC03`
signed revisions and native journal binding v2. Replication/checkpoint/restart
preserve missing authentication time as unknown and retain old signed evidence;
neither can make a session eligible for recent-auth management. Image v1,
`LNSEC02` and native binding v1 are incompatible, with no implicit migration or
mixed-cohort rolling acceptance. Reject incompatible state before admission or
advancing any durable security floor. Operators must fence an old cohort before
an explicit certified generation/bootstrap or separately reviewed migration.
The native security journal has its own recovery contract. Each node stores
its graph, relay and optional receipt history in Tarp. See [the operations runbook](oidc-operations.md#security-state-version-boundary).

## 1. Goal

Lantern must run as a **leaderless, full-replica cluster** with the operational
shape of a Kubernetes `Deployment` (any pod accepts any RPC) while still
holding the actual workload shape of a `StatefulSet` (stable pod identity for
peer discovery).

```
Client (sdks/go: Connect over h2c or HTTPS to a ClusterIP / reverse proxy)
                │
   ┌────────────┼────────────┐
   ▼            ▼            ▼
 pod-0 ◀──── pod-1 ◀──── pod-2     (StatefulSet, RF = number of pods)
 full replica / any pod accepts any R/W / no leader / no consensus
```

Every replica holds the **full graph**. Application writes accepted on any node are
replicated asynchronously to all peers. No single node is special; no quorum
is required for application data reads or writes. Protected serving additionally
requires the independent security authority described above.

## 2. Invariants

1. **Single-node commit, async fan-out.** A write is committed locally on the
   receiving node, then asynchronously fanned out to all peers. Clients see
   success as soon as the local commit lands.
2. **Idempotent, commutative mutations.** Every mutation carries an HLC
   timestamp (§5) and a contribution ID (§6). Applying the same mutation more
   than once, or out of order relative to other mutations from other origins,
   is a no-op or produces the same final state.
3. **Snapshot + tail bootstrap.** A new pod calls `Snapshot` against any peer
   to seed its graph and replication frontiers. `SnapshotHeader.cutoff_seq_per_origin`
   carries the per-origin watermark the snapshot was materialised against;
   the bootstrapping peer resumes against the same responder with
   `from_seq_per_origin` set to the later of each snapshot cutoff plus one
   and the receiver's locally committed next sequence (when available);
   `from_local_seq` remains the responder's snapshot cutoff plus one.
   Native peers reserve the exact bounded live tail inside this capture cut
   and claim it with the next Subscribe, so rollover during transfer does not
   discard that history. Ordinary reconnects still use the retained-origin
   proof to detect genuinely evicted history. See #415
   (Reading B) and the wire types in §8.2/§8.3.
4. **Readiness gates traffic.** `/healthz/ready` returns `NOT_SERVING`
   whenever replication lag exceeds `LANTERN_MAX_REPLICATION_LAG` or an
   observed peer reports a different search config fingerprint, so the load
   balancer drains the instance. Graph replication continues across a search
   mismatch for repair and diagnosis. **Single-instance mode** (no private peer plane) has no data-lag gate.
   Current public-mode/security authority still gates OIDC readiness; configured
   workload membership gates HA readiness in OFF as well as OIDC.
5. **Each node owns its Tarp database.** Graph and retained relay records
   persist across restarts in both modes. Receipt mode includes its status
   and original results in the same commits. Reattach the node’s volume
   after a crash. After volume loss, continued use of the same Origin or
   Receipt epoch requires an independently witnessed final cut. See [backup
   and restore](backup.md).
6. **Rolling update safe.** One pod down → remaining pods serve → new pod
   bootstraps → ready → next. This invariant is about **cluster
   availability** (the cluster keeps accepting requests throughout). **Zero
   client-visible request drops** additionally require the graceful-drain
   window (#768): on `SIGTERM` the rotating pod flips readiness to
   `NOT_SERVING` immediately, then keeps its listener serving for
   `LANTERN_DRAIN_DELAY_SECONDS` so kube-proxy / load balancers deregister
   it before it stops accepting. See the runbook §7.
7. **Every HA peer has independent workload identity.** OFF and OIDC use a
   separate TLS 1.3/mTLS listener, operator-signed bounded membership and exact
   approved HTTPS origins. Membership binds deployment, public mode, namespace,
   security generation, the full OIDC authority profile, URI SAN and certificate
   SPKI; the signed wire's retired writer-key slot must be zero. Public Bearer,
   cookies and client Role headers never authorize a peer. DNS resolves approved
   origins only. No plaintext, redirect, arbitrary proxy, certificate-verification
   bypass or public/private-handler co-mount is permitted. An idle accepted
   Subscribe flushes response headers without a synthetic event or cursor advance.


## 3. Binding decisions (D1–D7)

| # | Decision | Default | Rationale |
|---|---|---|---|
| D1 | Crash persistence | Per-node Tarp commits graph state, relay entries and enabled receipt state together. | Restart reopens the same database. Receipt restart requires an existing database; recovering a lost volume under the same epoch requires the witnessed final cut. |
| D2 | External CDC | **Separate public `WatchChanges` service**, using scope/policy/request/corpus-bound opaque cursors and Role-authorized identity/value projection. Private `Subscribe` remains full workload synchronization. | Reuse the committed log/projector without exposing origin vectors, mutation/receipt envelopes, HLCs or sys: state. Apply every frame invalidation before saving its cursor; gap/policy rejection requires rebootstrap and authorized revalidation. Offline public adapters migrate under #1613; old per-origin consumer infrastructure cannot infer public checkpoints. |
| D3 | WAN replication | **Out of scope for v1**, single DC only. HLC max skew bound = **500 ms**. | Geo replication requires looser skew + read repair; defer until single-DC HA is proven. |
| D4 | Tombstone TTL | **Cluster-wide config, default 1 year (8760h).** Any `Add*` / `Put*` whose TTL would exceed tombstone TTL is **rejected** with `InvalidArgument`. | Resurrection-proof deletes require tombstones to outlive every live contribution. This is a real backwards-incompatible constraint. |
| D5 | Workload kind (k8s reference impl) | **StatefulSet** (not Deployment). | Stable pod identity simplifies peer discovery and supports operator-managed volume ownership for node-local Tarp storage. The *user experience* is Deployment-like; the *resource kind* is `StatefulSet`. |
| D6 | Cluster membership | **Independent signed workload manifest**, exact HTTPS private origins, distinct per-node mTLS identity and durable anti-rollback enrollment. Signed lifetime is at most ten minutes. | DNS locates only approved peers and never grants membership. OFF and OIDC enforce the same private boundary; domain/public-mode/generation/namespace mismatch fails closed. Renewal and fencing are operator-owned, with no external coordinator. |
| D7 | Supported deployment topologies | **Full HA:** k8s StatefulSet, Nomad, plain VMs, Docker Compose with stable peer hostnames. **Single-instance (no HA):** any platform without stable per-instance addressing — Docker Compose single service, or any container runtime that hides/recycles instance addresses. **Not supported:** running multiple address-hidden instances as a replicated cluster. | Leaderless P2P needs **stable inter-instance addressing** and **long-lived inbound gRPC streams between peers**. Platforms that intentionally hide instance addresses and recycle instances fit single-instance deploys with a persistent node volume but not the replicated topology. |

The bounded mutation-receipt extension commits the graph effect, original
result, receipt and relay frontier together. An authenticated receiver exposes
its supported operations through `GetReceiptCapability` after certification.
In receipt mode, Pump and anti-entropy share one installer for the `RECEIPT`
Snapshot format. The sender pins its committed generation and the receiver
publishes the verified state and resume cut together. See [ADR 0010](decisions/0010-bounded-mutation-receipts.md).

### Staged OIDC/RBAC boundary (#1599/#1613)

ADR 0012 replaces D2's deployment-wide public Subscribe contract when the
namespaced OIDC runtime is enabled. Raw Subscribe, Snapshot and PeerStatus are
private peer operations. Public consumers use a separate scoped change service;
it shares the committed mutation log without exposing peer envelopes, receipts,
origin sequences, HLCs or system metadata. Legacy SDK Subscribe
is not a scoped consumer and must never bypass this boundary.

Each receipt retains the logical Vertex identity or both Edge endpoint
identities and the original Put lifecycle reduction bit. The Tarp database,
private relay, receipt Snapshot and private recovery point preserve that
evidence and the original result. Current Roles govern status and replay
against the recorded resources. Unknown scoped IDs fail closed.

## 4. CRDT semantics per RPC

Every write RPC is classified as one of three CRDT shapes. The classification
is **load-bearing**: it determines whether two concurrent writes commute, and
whether re-applying an already-seen mutation is a no-op.

| RPC | CRDT shape | Conflict rule |
|---|---|---|
| `PutVertex(es)` | LWW-Register | Higher HLC wins; same HLC ⇒ higher origin ID wins (deterministic tiebreak). |
| `AddEdge(s)` | G-Set of contributions above a reset floor | Each unique `ContribID` is an element at its own HLC. Re-apply = set-insert ⇒ no-op. A Put/Delete at HLC `R` removes rows at or before `R`; a later Add survives regardless of delivery order. Weight is the float32 sum of live rows in `(HLC, ContribID)` order. |
| `PutEdge(s)` | LWW reset on `(tail, head)` | The greatest Put/Delete HLC is the reset floor. The Put replaces one reset source and keeps every Add whose HLC is strictly greater than its own. Higher HLC wins; the origin ID is part of the HLC tiebreak. |
| `DeleteVertex(es)` | Tombstone (LWW) | A tombstone is itself an entry with HLC. Any `Put*` / `Add*` whose HLC < tombstone HLC is dropped. Tombstone TTL = D4. |
| `DeleteEdge(s)` | Tombstone (LWW reset) on `(tail, head)` | Removes the reset source and every Add at or before its HLC while preserving later Adds. The floor is retained for D4, including when later Adds make the edge live. |
| `DeleteEdgeContribution(s)` | D4-bounded remove-wins set on `(tail, head, ContribID)` | Removes only the identified live Add row, never the reset source or a different Add ID. An accepted missing/duplicate target still retains its own D4 floor, so a delayed Add with that ID is suppressed while the floor lives; `existed` is true only at the request position that removed a live row. |

The stored Edge header carries the reset HLC and the local Add ordinal
high-water mark. Each weight belongs to one Source row. At an equal HLC,
the reset source sorts first, then local Adds in ordinal order and replicated
Adds in contribution-ID order. Reads fold that sequence at their admitted
TTL time. A born-expired Put retains its reset floor after its payload is
gone. A Delete has its own D4 deadline, and an equal-HLC replay cannot renew it.


The targeted API is separate from whole-edge `DeleteEdge(s)`; an omitted or
zero ID must fail validation rather than silently widening a Delete. It
requires replication/HLC and positive D4 retention; without those guarantees
the server fails with `FAILED_PRECONDITION`. Each item requires nonempty
endpoints and an exactly 24-byte nonzero ID. Plural responses are
request-index-aligned (including duplicate/missing IDs), with `deleted` equal
to the count of true `existed` entries. Source rows, including signed and
zero-weight live rows, are re-folded in canonical order after removal; a
zero-sum bucket can retain Add ID evidence. Expiration of a row alone does
not create a synthetic Delete mutation or CDC notification.

An origin samples one absolute D4 deadline for each exact Delete batch and
publishes it as `Mutation.tombstone_expiration` alongside the HLC and victim
identities. Prefix Deletes publish exact victim batches with the same rule.
Followers apply that deadline unchanged, even when delivery is delayed past
it; a D4-enabled receiver rejects a Delete missing the deadline before it
enters the pending replication queue. This keeps Subscribe and recovery
from silently starting a new retention window. The origin samples the deadline
before its HLC stamp. A receiver rejects deadlines later than either the
origin HLC wall time plus its configured D4 TTL or its own current wall time
plus D4 TTL and the D3 skew allowance. Both checks are needed: the first
prevents a late relay from stretching the origin's window, while the second
prevents a forged future HLC from creating an unbounded tombstone. The origin
runs the same checks before changing its graph, so a wall-clock rollback
between deadline and HLC sampling fails closed.

An unconditional Put whose absolute expiration is already past at the
serving node is still an accepted LWW mutation. It returns `EXPIRED`, removes
the previous value/edge at that identity, records its HLC, and is replicated.
This includes explicit epoch, pre-epoch, and positive fractional first-second
deadlines; only an omitted expiration is permanent. An explicit year-one
zero-time expiration cannot be distinguished from the no-expiration sentinel
inside the cache and is rejected before any graph or receipt mutation, as
are invalid Protobuf timestamps. Pre-epoch timestamps stored as vertex
**values** remain valid and are unrelated to expiration.
This delete-like overwrite is distinct from a tombstone (it has no independent
tombstone retention window). Its HLC is retained as a causal barrier even
though no live cache entry/bucket is created, and ordinary TTL GC never reaps
that barrier. Otherwise a delayed HLC-older live Put could resurrect the
identity after GC or a local clock rollback. The barrier is part of replication
Snapshot bootstrap state (see §8); it is not exposed by graph reads or
`BackupSnapshot`. Omitting the accepted-expired mutation from the mutation log
would likewise let a peer retain an older live value. `if_absent` evaluates its
condition first: an existing live vertex returns `CONDITION_NOT_MET` and is
preserved; an absent born-expired candidate returns `EXPIRED` without creating
live state.

The barrier is a state transition, not a permanent second representation of
the identity. An equal/newer live Put supersedes the floor and removes the
barrier. An explicit singular/plural Delete with an HLC at least as new as the
floor instead replaces the barrier with a normal D4-bounded tombstone; the
Delete may report that no live value existed while still completing this
causal transition. A strictly older Put or Delete is rejected and leaves the
barrier intact. Prefix Delete RPCs enumerate the live prefix indexes, so they
cannot discover or reclaim an identity represented only by a barrier. Use an
exact-key/pair Delete when bounded D4 retention is required for such an
identity.

For mixed edge histories, each replica keeps the winning reset floor and only
the Add rows causally later than it. A Delete floor is D4-bounded: convergence
requires all lagging replicas to learn it before that deadline, just as for
Put/Delete histories. Receipt-bearing Add binds each explicit `ContribID` to
one operation ID and semantic intent under bounded retention, rejecting reuse
under another intent even after a later Delete removes the graph contribution.
Receipt-less Add only deduplicates retained graph contributions: conflicting
reuse of an explicit ID remains outside its contract. A targeted Delete fences
the matching ID even when the original Add has not reached this replica, but
does not promise indefinite replay suppression after D4. A receipt-less retry
of either Add or Delete after an uncertain response cannot recover the
original result. Receipt status may converge to other replicas, but no
cross-endpoint exactly-once execution is promised.

Reads (`GetVertex(es)`, `GetEdge(s)`, `Illuminate`, `SearchVertices`) are
local-only — they never block on peers and never read-repair. Read-after-write
across nodes is **eventual**, bounded by the readiness gate (invariant 4) plus
the pump's flush latency target (§9).

`SearchVertices` is derived from each replica's local live graph. During lag
or a partition, membership, document frequency, BM25 scores, and top-k order
may differ across replicas; a client-side failover can therefore return a
different response. Once replicas have the same live graph and identical
`search.config_fingerprint`, they return the same ordered hits and score bits.
BM25 scores are query- and corpus-relative, so clients must not compare their
numeric values across lagging replicas or unrelated queries. Mixed
search-affecting configuration is prohibited on serving members: fingerprint
mismatch keeps readiness `NOT_SERVING` even though replication continues.
Snapshot bootstrap, anti-entropy snapshot repair, and backup restore mark the
local search index `INCOMPLETE` before replay and rebuild it from the complete
live graph before reporting `HEALTHY`. `DISABLED` remains a separate state.
The canonical projection, error, cursor, and failover rules are in the
[SearchVertices contract](search.md#replication-failover-and-cursors).

## 5. Hybrid Logical Clock

`Timestamp = (wallNs int64, logical uint32, nodeID [16]byte)`. Wall is in
**nanoseconds since the Unix epoch** to match `time.Time.UnixNano()` and keep
the proto encoding (#178) loss-free. `nodeID` is folded into every timestamp
so two distinct origins can never produce a colliding stamp; the origin
tiebreak from §4 is therefore intrinsic to ordering rather than bolted on.

Reference implementation: [`core/hlc`](../core/hlc/hlc.go).

### 5.1 Local tick (called on every locally-originated mutation)

```
now := time.Now().UnixNano()
if now > last.wallNs:
    last = Timestamp{wallNs: now, logical: 0, nodeID: self}
else:
    last = Timestamp{wallNs: last.wallNs, logical: last.logical + 1, nodeID: self}
return last
```

### 5.2 Update on receive (`recv` carries a remote Timestamp `r`)

```
now := time.Now().UnixNano()
rWall := r.wallNs
if rWall > now + MaxSkew:        // §5.3
    rWall = now + MaxSkew
max := max(now, last.wallNs, rWall)
switch max:
case last.wallNs where last.wallNs == rWall:
    last = Timestamp{wallNs: max, logical: max(last.logical, r.logical) + 1, nodeID: self}
case last.wallNs:
    last = Timestamp{wallNs: max, logical: last.logical + 1, nodeID: self}
case rWall:
    last = Timestamp{wallNs: max, logical: r.logical + 1, nodeID: self}
default: // now strictly greater
    last = Timestamp{wallNs: max, logical: 0, nodeID: self}
```

Note that the returned timestamp always carries the local `nodeID`; the
remote `nodeID` is only used by the comparator in §5.4.

### 5.3 Skew clamp

If `r.wallNs > now + MaxSkew` (default `MaxSkew = 500ms`, per D3), the wall
component is **clamped** to `now + MaxSkew` and an `OnSkewExceeded` callback
fires. The intended default wiring increments `lantern_hlc_skew_clamped_total`,
but that counter is **not yet wired** (the provider leaves `OnSkewExceeded`
nil — see #180 and #182); until then, monitor NTP directly. The remote
timestamp is never rejected — replication keeps making progress even when
peers drift, and operators are expected to fix NTP. (Earlier drafts of this RFC rejected with
`OutOfRange`; that was changed during #176 implementation because rejecting
risks a cascading replication stall while the clock heals.)

### 5.4 Comparison

`a < b` iff `(a.wallNs, a.logical, a.nodeID) < (b.wallNs, b.logical, b.nodeID)`
lexicographically. `nodeID` is compared bytewise. Two distinct origins thus
yield a strict total order without any extra tiebreak machinery.

## 6. Contribution IDs

Every additive edge row carries a 24-byte `ContribID`. A caller can supply a
nonzero 24-byte ID to make retries of the same contribution idempotent. For an
unkeyed replicated Add, the origin and followers synthesize the same ID from
the mutation's origin, origin-local sequence, and original request index:

```
contribID = originID[16 bytes] || bigEndian64((localSeq << 16) | wireIndex)
```

- `originID` is the 16-byte NodeID in the Graph manifest. In replicated
  GraphOnly, explicit initialization generates it and an optional
  `LANTERN_NODE_ID` verifies it. Receipt mode requires a matching configured
  NodeID. Intact restart retains the persisted Origin.
- `localSeq` is the persisted Origin's monotonic counter. A new Origin starts
  at sequence 1.
- `wireIndex` is the original position in an `AddEdges` request, including nil
  slots. Synthesis accepts only indexes 0–65,535 and sequences 1–2⁴⁸−1; an
  out-of-range unkeyed Add is rejected before graph, log, or origin progress.
  Explicit nonzero 24-byte IDs do not use this packing limit.

Properties of synthesized IDs (assuming distinct origin IDs and monotonic
origin sequences):

- Globally unique without coordination.
- Suitable as a G-Set element for `AddEdge` contributions, so re-applying a
  mutation already present is a cheap set-insert no-op.

Callers supplying explicit IDs to receipt-less Add must keep them unique
across distinct intents; conflicting reuse is outside that contract. In
certified receipt-bearing Add, a conflicting `ContribID`/operation binding
fails before commit while receipt evidence is retained, even after a graph
Delete. A receipt-less retry after that Delete cannot prove the original
result. A caller wishing to retract one row must persist its explicit
`ContribID` before sending the Add (or have otherwise durably recorded the
actual ID); an untracked/synthesized ID and the reset source cannot be selected
through `DeleteEdgeContribution(s)`. There is no per-contribution listing or
global ID lookup. The target ID is distinct from the Delete's own receipt
operation ID; deleting a row does not erase an existing Add receipt.

## 7. Mutation log

The append-only relay log has a bounded retention window. Both runtime modes
persist its entries and frontiers in the node’s Tarp database. The in-memory
ring keeps positions and origin metadata. Retained replay reads the mutation
payloads from a pinned database view.
Each stored `Entry.Seq` is a position in that replica's mixed
local-and-relay log. The carried `Mutation.Seq` is a separate, contiguous
sequence belonging to `Mutation.Origin`:

```go
type Mutation struct {
    Seq    uint64   // next seq for this origin only
    Origin []byte   // 16-byte HLC NodeID
    HLC    HLC
    Op     MutationOp
}
```

`Subscribe.from_local_seq` indexes the responder's `Entry.Seq` ring position;
`from_seq_per_origin` filters by each mutation's portable `(origin, seq)`.
The service tracks the **contiguous committed prefix** per origin, rather
than the maximum seq observed. A relay may receive seq 4 before seq 1–3, but
it must keep seq 4 outside its graph, relay log, and Snapshot cutoff until
the gap closes. The pending queue is bounded (4,096 mutations, 32 MiB of
encoded mutation bytes, and a maximum seq gap of 4,096); overflow rejects
the incoming mutation before graph apply. A definite relay append failure leaves
the graph-applied effect pending and keeps the advertised cutoff at its last
committed position. An uncertain storage outcome requires restart.
`Pump.PeerSnapshot.AppliedSeq` is an arrival observation that can include a
queued future seq; it is not a contiguous committed cursor. Resume and
Snapshot decisions use `OriginStates` and the Snapshot header cutoff instead.
A relay or local graph-first log append failure also marks the responder's CDC generation as
`gapped`: all already-open `Subscribe` streams close with
`FailedPrecondition`, and new `Subscribe`/`Snapshot` calls fail the same way
until append-only retry or verified Snapshot repair clears the fault. Streams
from the old generation never resume after repair. This prevents an external
consumer from mistaking a graph-visible but unpublished remote mutation for
a complete mutation history.
A completed Snapshot replay may advance the prefix past unavailable log
entries because its graph image supplies the missing effects.

Buffer size is `LANTERN_MUTATION_LOG_CAPACITY` (default 100,000). Overflow
drops **oldest** entries. Consumers whose needed per-origin entries were
evicted must re-bootstrap via `Snapshot`; a portable origin vector may
still resume without a Snapshot if every entry it needs is retained.
The capacity is published as
`lantern_mutation_log_capacity`; successful appends increment
`lantern_mutation_log_entries_total`.

## 8. Wire protocol

### 8.1 Mutation message

The realised wire types live in
[proto/graph/v1/replication.proto](../proto/graph/v1/replication.proto) and
their generated Go form in `pb/graph/v1/replication.pb.go`. The shipped
shapes are:

```proto
message HLCTimestamp {
  int64  wall_ns = 1;   // nanoseconds since Unix epoch
  uint32 logical = 2;
  bytes  node_id = 3;   // 16 bytes, matches core/hlc.NodeID
}

message MutationOp {
  oneof op {
    PutVertexRequest               put_vertex                = 1;
    PutVerticesRequest             put_vertices              = 2;
    DeleteVertexRequest            delete_vertex             = 3;
    DeleteVerticesRequest          delete_vertices           = 4;
    DeleteVerticesByPrefixRequest  delete_vertices_by_prefix = 5;
    AddEdgeRequest                 add_edge                  = 6;
    AddEdgesRequest                add_edges                 = 7;
    PutEdgeRequest                 put_edge                  = 8;
    PutEdgesRequest                put_edges                 = 9;
    DeleteEdgeRequest              delete_edge               = 10;
    DeleteEdgesRequest             delete_edges              = 11;
    DeleteEdgesByPrefixRequest     delete_edges_by_prefix    = 12;
    ReplicatedPutVertices          replicated_put_vertices   = 13;
    ReplicatedPutEdges             replicated_put_edges      = 14;
    ReplicatedReceiptEdgeDelete    replicated_receipt_edge_delete = 15;
    ReplicatedReceiptVertexPut     replicated_receipt_vertex_put = 16;
    ReplicatedReceiptVertexDelete  replicated_receipt_vertex_delete = 17;
    ReplicatedReceiptEdgeAdd       replicated_receipt_edge_add = 18;
    DeleteEdgeContributionsRequest delete_edge_contributions = 19;
    ReplicatedReceiptEdgeContributionDelete replicated_receipt_edge_contribution_delete = 20;
  }
}

message VertexCausalBarrier { string key = 1; }
message ReplicatedPutVertex {
  oneof outcome {
    Vertex live = 1;
    VertexCausalBarrier causal_barrier = 2;
  }
}
message ReplicatedPutVertices {
  repeated ReplicatedPutVertex entries = 1;
}

message EdgeCausalBarrier { string tail = 1; string head = 2; }
message ReplicatedPutEdge {
  oneof outcome {
    Edge live = 1;
    EdgeCausalBarrier causal_barrier = 2;
  }
}
message ReplicatedPutEdges {
  repeated ReplicatedPutEdge entries = 1;
}

message Mutation {
  uint64       seq    = 1;
  HLCTimestamp hlc    = 2;
  bytes        origin = 3;
  MutationOp   op     = 4;
  google.protobuf.Timestamp tombstone_expiration = 5; // origin's absolute D4 Delete deadline
}
```

Current HA origins encode a successful `Delete*ByPrefix` call as an exact
`DeleteVertices` / `DeleteEdges` mutation containing only the identities that
the origin committed under its per-call limit and causal-metadata budget. The
prefix oneof arms remain decodable for older mutation logs, but must not be
used for new origin writes: applying a broad predicate on a peer could widen a
bounded origin commit and permanently diverge the replicas.
Receivers reject legacy predicate-shaped Delete relay records before graph
apply. A context-interrupted predicate scan could otherwise mutate only part
of the graph before returning an error, with no safe retry boundary.

Deviations from the §7 conceptual sketch (recorded as part of #178):

- HLC is **nanoseconds**, not milliseconds (matches `core/hlc.Timestamp`).
- `origin` is a 16-byte `NodeID` (mirrors `HLCTimestamp.node_id`), not a
  packed `uint64`. The split between `contrib_seq` and `payload` does not
  appear on the wire — per-origin `(origin, seq)` already plays the
  contribution-ID role and the request payload is carried directly by the
  `MutationOp` oneof.
- Most `MutationOp` arms reuse the existing write-RPC request messages.
  Accepted Put requests are the intentional exception: the origin emits one
  ordered, authoritative `ReplicatedPutVertices` or `ReplicatedPutEdges`
  mutation. Its `live` and `causal_barrier` entries remain interleaved in the
  accepted items' original request order. This preserves duplicate-identity
  sequencing inside a batch and prevents a receiver's wall clock from
  reclassifying the origin's accepted-expired decision. `CONDITION_NOT_MET`
  and `SUPERSEDED` items made no committed state transition, so they are not
  replicated. If no item committed, no mutation is logged.
- Receipt-bearing Vertex Put, exact Vertex/Edge Delete, explicit-ContribID
  Edge Add, and targeted Edge contribution Delete use their own result- and
  identity-preserving `ReplicatedReceipt*`
  arms instead of nesting a receipt context in a generic graph mutation.
  An accepted graph-only targeted Delete publishes the original triple and
  accepted indexes, including absent targets, with one absolute D4 deadline.
  No-op receipts still consume an origin sequence; raw graph arms carrying a
  receipt context fail closed.
- A receiver applies all ordered authoritative entries under one graph-cache
  lock with the mutation HLC. It must not regroup live entries and barriers by
  outcome: doing so changes the result for duplicate keys/pairs in one request.

### 8.2 Subscribe (server streaming)

```proto
service LanternReplicationService {
  rpc Subscribe(SubscribeRequest) returns (stream SubscribeResponse);
}

message SubscribeRequest  {
  // Per-origin resume cursor. Keys are 32-char lowercase hex of the
  // 16-byte HLC NodeID; values are the next origin-anchored seq the
  // consumer expects from that origin. An empty map = cold start =
  // deliver every retained entry from every origin.
  map<string, uint64> from_seq_per_origin = 1;
}
message SubscribeResponse { Mutation mutation = 1; }
```

Realised on a dedicated `LanternReplicationService` (split from
`LanternService`) so that replication can be authorised, throttled, or
disabled independently of the public read/write API; the split also avoids
a cyclic proto import between `graph.proto` and `replication.proto`.

**Leaderless Subscribe contract** (#415, Reading B). Every replica's
local mutation log retains entries from every cluster origin: a write
that lands at replica X via `PutVertex` is appended at X's local log
(via local publication); replicas Y and Z then receive it through the peer
pump and append it to their own local logs via
`LanternService.ApplyMutation` (which publishes only the next contiguous
origin seq to avoid double-Append from fan-out triangles).

Consequence:

- A consumer that picks **any one** replica and calls `Subscribe` with
  an empty cursor observes the entire cluster's mutation stream,
  ordered by per-origin local seq inside each origin and HLC-orderable
  across origins. There is no need to subscribe to every replica and
  dedupe by `(origin, seq)` on the client side; the server already
  does that work via the per-origin commit cursor.
- A consumer that fails over from replica X to replica Y resumes by
  sending the next seq it expects FOR EACH origin in
  `from_seq_per_origin`. The new replica delivers only entries with
  `mu.Seq >= cursor[origin]` for origins present in the cursor;
  origins absent from the cursor are delivered from the oldest
  retained entry (so a freshly-joined origin is picked up
  automatically). Under the same publication cut used to register the
  live tail, full and identity-only Subscribe prove that each needed
  origin-anchored entry through the published frontier is still retained.
  A genuinely missing origin entry returns `FailedPrecondition` (`gapped`)
  for Snapshot repair; evicting unrelated already-consumed entries does
  not force a Snapshot. Pump reconnects and anti-entropy catch-up send
  their complete committed local origin vectors; a cold node sends an
  empty vector and Snapshot resume uses the later of verified header
  cutoffs and locally committed origin cursors.
- `Mutation.Seq` is the originating writer's local seq, NOT the
  forwarding replica's local seq. This is preserved end-to-end: the
  Subscribe relay never overwrites `mu.Seq`, and the originating writer
  allocates it independently of the mixed relay log's `Entry.Seq`.

Local writes and accepted peer effects publish graph changes and the relay
entry with the matching origin frontier in one Tarp commit. Receipt mode
includes original results and receipt changes in that commit. A write that
changes the serving graph before its relay append succeeds holds the exact
effect for publication repair, including conditional outcomes and exact
prefix victims. CDC reports a gap while that effect is outstanding. If the
storage outcome is uncertain, the runtime fences publication until restart
recovers the committed cut. A receipt-less client retry is a new operation.
A receipt-bearing retry can return its original result when the endpoint and
generation prove continuity. A different replica may still be catching up.

Pump and anti-entropy use `LanternNativeResumeService.SubscribeWithResume`
when signed `PeerStatus` advertises the counted request bounds and the local
node has finite receive and relay limits. The dedicated workload transport
requires HTTP/2 at the verified TLS handshake. The requester captures the
contiguous committed Origin rows in a bounded file and releases its read cut.
It sends one header, ordered 24-byte Origin/last-sequence rows in bounded
chunks, and a seal. The half-close ends the upload. The peer verifies the row
count and digest before checking retention against its committed cut. The
requester closes its scratch before receiving live frames. The existing
`Subscribe` path serves standalone, reserved Snapshot tails and sessions where
the counted profile is disabled by the configured limits.

Counted Resume delivers the same full mutation format, in relay order, and
preserves the same per-Origin history proof. Missing durable history can trigger
Snapshot repair. Temporary admission pressure or a lost position during
delivery allows a retry from the last committed cursor. For a reserved Snapshot
tail, the same-responder local cursor still comes from the verified handoff.
In graph-only mode,
if PeerStatus proves the peer's local-origin watermark does not exceed the
receiver's nonempty committed prefix and the receiver has no publication
fault, the Pump requests that its own origin be filtered from that Subscribe
stream. A cold session started before the first local write reopens when it
receives a committed self-echo, so the next PeerStatus check can prove the
prefix and enable source-side filtering without leaving an unfiltered stream
open indefinitely. On a certified graph-only responder, cursor-covered
non-receipt mutations are excluded before retained replay and live subscriber
buffering; they still count toward the local log position and retained-origin
gap proof. Receipt mode retains the full stream. This planned
`self_echo_upgrade` reconnect is not a Snapshot repair. The input-side
self-echo guard remains defence-in-depth; if a peer reports local-origin history
ahead of a restarted receiver, or sends such a frame after status, the Pump
repairs it by verified Snapshot, not by discarding those frames. Equal
peer/local NodeIDs fail closed.

**Full-mutation frame admission (#1440).** The canonical transport projection
is the protobuf `SubscribeResponse` containing the mutation that `Subscribe`
will send, including receipt evidence when present. Lantern measures that
exact outer message, not only the inner `Mutation`. For receipt-bearing Edge
Add, Edge Delete, Vertex Delete, and Vertex Put, a
receiving replica can retain more causally accepted effects than the sender.
Admission therefore also sizes the maximum valid receiver-local relay of the
**same** receipt evidence (every contribution or eligible Delete item
accepted; all original Put effects accepted), before local
publication of graph, receipt, relay and origin state. Follower ingress applies
the same bound before its own publication. Prefix Deletes choose their exact bounded,
causally accepted victims and preflight their projected frame under a single
GraphCache write lock; an expired victim cannot disappear between selection
and deletion and leave a matching live key behind a zero-count response.

Live `Subscribe` uses the same projector; startup certifies both actual and
maximal retained projections. A frame larger than
`LANTERN_MAX_SEND_MSG_BYTES` is rejected with `ResourceExhausted` and
`lantern_validation_rejected_total{reason="replication_frame"}`. Intrinsic
receipt wire limits also reject before publication even with an unlimited
configured send cap. Lowering the cap below any retained relay bound fails
startup before listener creation instead of exposing a cursor that cannot
advance. Full-mutation `Subscribe` requires binary protobuf encoding over
Connect, gRPC, or binary gRPC-Web: ProtoJSON cannot share the binary byte proof
and is rejected with `InvalidArgument`. The current Connect handler rejects
gRPC-Web text with HTTP 415; it is also excluded from full-mutation admission
because base64 expansion is not covered by binary sizing. Identity-only
ProtoJSON remains supported.

The public and replication handlers intentionally share the configured send
cap. `LANTERN_MAX_RECV_MSG_BYTES` is an independent inbound-request limit:
there is no requirement that send be at least receive, and a request may fit
receive admission but fail after its replication response is projected.
Receipt bodies and receipt wire frames each have an 8 MiB ceiling.
The outer stored relay envelope also has a 32 MiB limit. Any lower send cap
still applies. The local proof cannot establish an unknown downstream
client's read limit. Operators must configure
every full-mutation Subscribe consumer's receive cap at least as high as the
maximum frame its senders admit (homogeneous compatible peer caps are the
simplest policy). A lower peer/client read cap can still make that consumer
retry until configuration is corrected. The Snapshot frame and aggregate-stream
limits in §8.3 remain independent and are not raised by this invariant.

Back-pressure and publication faults: server terminates the stream with
`FAILED_PRECONDITION` (`gapped`) if (a) the ring has been truncated below the
requested responder-local replay position or an undelivered replay tail,
(b) the bounded **live** subscriber buffer overflows after retained replay
has caught up, or (c) a local or remote mutation changed the graph but its log
append failed. A publication fault rejects new Subscribe/Snapshot attempts
until repair, and closes every stream from the previous generation even if
repair completes quickly.

Ordinary signed Subscribe and native `WatchChanges` share a replay-reference
budget equal to two full configured relay windows. The server reserves the
actual retained suffix
before copying its references or opening the Tarp read view, and releases the
reservation after the last historical entry is decoded or the window is
abandoned. If the budget is full, Subscribe returns `RESOURCE_EXHAUSTED` and
the peer can retry its committed cursor. This pressure does not trigger a
Snapshot. This budget covers retained references. Frame limits and Tarp's
retained DATA observations remain independent.

Signed namespaced full and identity-only `Subscribe` prove portable resume
before replay admission without storing a per-Origin prefix table. They
scan the existing compact relay references for the earliest qualifying local
position and compare their count with the requested positions in the fully
verified Origin frontier. Commit and restart certify unique retained positions
through each Origin's selected terminal; a Snapshot boundary drops the
previous suffix. The qualifying references are therefore a subset of the
required positions, so equal counts prove exact coverage, including for
Origins omitted from the request. A deficit is missing history, not replay
pressure. Sequence exhaustion preserves any earlier Origin's gap and can
require one extra pass over the bounded ring. The proof's own state is fixed
size, separate from the decoded request cursor, Origin verification, retained
ring, replay credit and decoder. This adds no Origin cap to the existing
server request limit; the caller's inline producer policy is independent.

Native `WatchChanges` resume verifies the full selected Origin count and root
under the subscription's publication cut. It keeps prefix evidence for at most
the first 128 Origins, the public cursor envelope, and scans the compact relay
references without copying the ring. Commits and restart certify that retained
references belong to the selected frontier; a Snapshot boundary discards the
previous suffix. An over-envelope start still checks the trusted data before
refusing and does not register a replay window or live queue. This workspace
bound does not cap ordinary signed Subscribe or Counted Resume.

Ticketed `Subscribe` and `WatchChanges` reserve their configured live queue
depth plus one handoff position, including when a queue is empty. OFF
`WatchChanges` borrows the bytes from the public API and browser's shared
transport pool. OIDC can admit eight public queues. The donor reserves a
separate set of up to 254 signed queues, allowing one Pump and one ordinary
anti-entropy stream for each possible remote member. These queue reservations
leave the two retained replay windows available. Queue admission pressure
returns `RESOURCE_EXHAUSTED` so clients can retry using the last applied cursor.
Snapshot export and reserved Snapshot tails have their own admission paths.

Signed native identity-only `Subscribe` observes terminal delivery independently
of checkpoint and chunk sends, like full `Subscribe`. When a live queue retires
during a blocked send, the private HTTP owner interrupts the send. The decoded
mutation stays charged until that send returns, even if the queue credit has
already been returned. Retry a transient retirement from the last complete
identity position, not an unfinished chunk. Only the next cursor check can
prove missing retained history.

Counted Resume checks each position against the ordered upload before delivery
and keeps at most one pending position notification while it waits for new
entries. Decoder credit is returned after the request half-close. The uploaded
frontier keeps its own signed-member scratch credit while entries still need
it, and an active frame keeps response credit through the synchronous send.

**Snapshot tail handoff (#1840).** Native Pump and anti-entropy request
`Lantern-Snapshot-Tail: reserve` on Snapshot. The responder opens an owned,
tail-only subscription at `cutoff_local_seq + 1` inside the same graph or
receipt publication cut, before writers resume. Snapshot returns one opaque
token in that response header. Only a completely verified install may use it
in the next full Subscribe's same header; anti-entropy claims during that tick
and catches up to every origin advertised by its fresh finite status vector.
This transfers the exact subscription, without reopening the ring or repeating
its retention proof. The request must use that local cutoff plus one and cover
every captured origin cutoff plus one; greater already-committed origin cursors
remain valid. All ordinary namespace, frame, receipt, and receiver application
checks still apply. Committed self-echo filtering does not reopen this stream.

A token grants no access. Reservation requires native admission and a finite
original request deadline. Claim checks both the original and fresh current
native admissions, exact member/store identity, service-owned token, cursor,
and unchanged publication generation. A token is single-use and cannot be
claimed before Snapshot successfully finishes. Successful Snapshot handler
cancellation does not discard the tail; its original deadline and membership
budget still bound an unclaimed reservation. After claim, Subscribe's current
admission owns delivery and its ordinary lifetime. Invalid or expired tokens
fail closed; native clients reject missing or ambiguous reservation metadata.

**Deployment compatibility:** a new native client refuses Snapshot recovery from
an older responder that does not return the tail reservation metadata, even if
that responder sends a complete Snapshot. It does not retry recovery without a
reservation or install that image. Although pre-v1 compatibility is not promised,
operators must update the replication cohort to mutually supporting versions
before relying on Snapshot recovery during a rolling deployment. An ordinary
retained-history Subscribe can still work across these versions; that does not
prove Snapshot-recovery compatibility.

The additional queue holds only owned protobuf bytes. Fixed limits allow eight
owners per service, one per peer identity, 512 frames and 16 MiB per owner,
and 4,096 frames and 64 MiB in aggregate. Channel capacity is also capped by
the existing configured subscriber size; detached cursor metadata is capped at
4,096 origins per owner. The 64 MiB limit bounds additional retained encoded
payload storage, not total process heap or decoded protobuf objects; active
decoding and transport retain their existing bounded frame owners.
Credits are acquired before byte
allocation and include a frame held by synchronous Send. Rich receipt projection
first reserves its intrinsic worst-case wire bound and refunds unused space;
this may reject conservatively before actual encoded storage reaches the cap.
Only an unclaimed owned queue lost to `queue_full` may retire its queued
bytes and keep the same reservation as a ring-backed cursor. Snapshot finish
and claim both prove retention from the original local cut; claim does not
advance that cut or refresh the original admission or deadline. After claim,
replay projects one retained entry at a time, rechecking continuity and the
original log generation before each entry, then switches atomically to bounded
live delivery. It never copies the retained ring or pins original mutation or
receipt envelopes. Byte/count projection failures, claimed queue loss, missing
history, changed generation and other terminal causes still fail closed.
No new owner or additional buffering is admitted for this fallback.
Closing unregisters and joins projection,
discards queued references, and joins the owner watcher. A claimed owner keeps
its credits and peer slot until the HTTP handler acknowledges exit. Capture,
validation or send failure, cancellation before completion, expiry, membership
withdrawal, publication fault, log close, and peer-plane shutdown release the
corresponding owners. These bounds do not guarantee convergence under churn
that exceeds both the queue and retained ring, or the original native admission
lifetime. The fallback addresses a retained-history queue overflow mechanism;
it does not attribute every observed load failure to that mechanism.

Live subscriber loss is signaled independently of queued entries. The sender
does not wait for the old buffer to drain before withdrawing a blocked private
HTTP write. Its original HTTP owner cancels that request and applies the write
deadline; the synchronous Send and its termination watcher finish before the
handler returns and deadlines are reset. This can only shorten the existing
membership, certificate and RPC admission, never renew it. A forced transport
abort may prevent delivery of the typed terminal status. The Pump still uses
its bounded reconnect path and committed cursor; the subsequent retained-origin
proof decides whether Snapshot is required.

The status carries a fixed `google.rpc.ErrorInfo` detail (domain
`github.com/anaregdesign/lantern`) for two conditions that do **not** by
themselves prove missing history: `SUBSCRIBER_STREAM_CLOSED` when the log
subscriber closes (a live-buffer overrun, a replay tail evicted during
forwarding, or shutdown) and `PUBLICATION_FAULT` when this responder cannot
currently publish or serve a consistent snapshot. The peer Pump backs off
and reconnects from its **committed per-origin cursor** for those two
peer-side reasons; anti-entropy defers to its next tick. A publication
fault may require a verified repair of the affected node before retries can
succeed. In particular, a local publication fault returned by
`ApplyMutation` still requires the receiver to install a Snapshot from a
healthy peer. Neither error detail permits skipping an origin or advancing
a cursor without applying its mutation. Since a closed stream alone cannot
distinguish buffer overflow from an evicted replay tail, the next
per-origin cursor validation must prove the retained history before replay.
After successfully applying a Subscribe frame, the Pump resets its bounded
reconnect backoff; repeated transient closures cannot compound a delay despite
forward progress. If a Snapshot is already installing locally, another Pump
defers its own repair until that install completes. An interrupted install
still requires a subsequent verified Snapshot, rather than silently reopening
publication.

Anti-entropy does not open a competing catch-up stream when the Pump has
recently delivered frames from that peer and the peer origin's committed
watermark is advancing between probes. Retained-ring eviction on a *second*
stream does not prove that the active stream missed those mutations. If
the peer origin stops advancing, the Pump becomes inactive, or its last
delivery grows stale, anti-entropy resumes its normal Subscribe/Snapshot
repair on the next tick; neither process skips missing mutations.

A proven retained-ring/origin gap is still an unannotated
`FAILED_PRECONDITION`: the receiver installs `Snapshot`, then resumes
`Subscribe` with the `cutoff_seq_per_origin` and `cutoff_local_seq` from
`SnapshotHeader`. Unknown or missing reasons retain this safe Snapshot
fallback; consumers do not parse error text. A transient reconnect can
discover that history was evicted in the meantime and then take this
Snapshot path. Writes arriving while replay is being forwarded are caught
up from the retained ring before the live subscriber is registered; a small
live buffer alone does not make a retained replay gap.

Handler implementation notes (issue #180):

- The handler is `service.LanternReplicationService` in
  `server/internal/dataruntime/replication.go`. The Server composes it alongside
  `LanternService` in `server/cmd/composition.go` using the same
  `*mutationlog.Log` as the write path.
- The handler maps `mutationlog.ErrGapped` to `codes.FailedPrecondition`
  with the message `"gapped"` at subscribe time; only a live-channel
  overflow carries the typed transient reason. Both keep the existing
  `FAILED_PRECONDITION` status for other clients.
- The handler forwards the buffered `*pb.Mutation` with its originating
  writer's `Mutation.Seq` intact. A relay's replica-local `entry.Seq` is a
  separate transport cursor and must never overwrite the portable origin seq.
- Health: a separate service name `graph.v1.LanternReplicationService`
  is registered with the grpc health server and flipped to
  `NOT_SERVING` on shutdown alongside `LanternService`.
- Metrics: `lantern_subscribe_active_streams` (gauge) and
  `lantern_subscribe_dropped_total{reason}` (counter; `reason ∈ {gapped,
  send_failed}`) are pre-rendered in `server/metrics/metrics.go`.

#### Private identity projection (#1116; former external CDC contract)

This origin-vector projection is now private workload infrastructure. Public
clients use `WatchChanges`; no user Role authorizes raw Subscribe. The retained
format/consumer details below describe private synchronization and historical
offline primitives, not the public checkpoint or access-control contract.


The former external cache invalidation contract used this `Subscribe` RPC
and mutation log. Its retained private `IDENTITY_ONLY` projection does not change the zero/default
full-`Mutation` stream used by peer replication. The request distinguishes
ordinary vector-cursor resume from bootstrap. The response carries exactly one
of a bootstrap checkpoint, a full mutation, or an identity chunk. This is the
server wire projection implemented by #1294 and typed SDK facades by
#1302/#1303/#1305. The storage-neutral offline live consumer is implemented by
#1300. The production Dart adapter and physical-device release qualification
remain in #1314.

A checkpoint contains the responder's **contiguous published** last sequence
for each origin. On bootstrap the server holds the publication cut gate while
it registers a live log subscriber at `last_local_seq + 1` and captures that
vector. It then releases the gate and sends the checkpoint as the first frame;
the registered tail buffers later mutations. Reading `OriginStates()` before
or after an independent `Log.Subscribe` would leave a skip window. The
subscriber buffer is finite; overflow ends the stream as `gapped` with
the same `SUBSCRIBER_STREAM_CLOSED` error detail. A bootstrap
checkpoint reports this responder's state, not a cluster-wide consensus
barrier or a proof that another replica has caught up.

Normal resume supplies the next sequence for each origin. The server must
validate the vector against its contiguous frontier and retained ring window
while opening the log subscription under the same publication cut. If the
request needs an evicted entry from any origin, it returns `gapped`; it must
not silently begin at the oldest retained entry. A cursor ahead of a lagging
responder is allowed: that origin emits nothing until the responder reaches
the requested sequence. Origins absent from the vector begin at sequence 1.
The responder-local log sequence may optimize same-endpoint replay but is
never a portable cursor. A client durably advances an origin only after every
chunk of its mutation commits and verifies contiguous mutation sequence at
the consumer boundary. An empty identity set still requires a final marker so
it cannot create an invisible cursor hole. Each receipt-bearing family uses
a zero-key `RECEIPT_ONLY` final chunk for a no-graph-effect call.

An identity chunk carries `(origin, origin_seq, HLC, operation category,
chunk_index, is_last)` plus exact Vertex keys or collision-free Edge
`(tail, head)` pairs. It has no graph value, Edge weight, contribution ID,
credential, or auth metadata. `first_item_index` counts identities within the
projected mutation, starting at zero, including earlier chunks. The
projector maps origin-authoritative Put, Add, and exact Delete mutations to
their exact committed identities. Capped prefix Delete is already logged
as an exact victim list; projecting the old
prefix predicate would invalidate keys outside the capped commit. Legacy
predicate-shaped log entries fail closed because their committed victim set
cannot be reconstructed safely after the fact. Projected chunks obey both
1,024-identity and 1 MiB serialized-frame caps, with a bounded chunk index;
an unrepresentable mutation closes the stream with a typed error rather than
truncating its invalidation set. An invalidation may conservatively include an
identity whose LWW write lost; it may never omit an identity that changed.
Identity-only ProtoJSON (including browser/Node consumers) remains
value-free: it never projects receipt bodies, contribution IDs, or weights,
and its marker is not permission to retry an uncertain mutation.
`DELETE_EDGE_CONTRIBUTION` invalidates the affected `(tail, head)` pair,
including an accepted missing-ID floor, but does not assert that the entire
edge disappeared. The consumer re-reads the effective edge if needed; neither
the target ID nor its expiration is present in the identity frame. A
receipt-only targeted Delete uses the same zero-key final marker as other
no-graph-effect receipt calls. Natural TTL expiry emits no synthetic
identity-only frame.

The stream is deployment-scoped. Current bearer auth protects one graph and
does not define tenant principals or ACLs. Prefix filtering, if later added,
is a performance optimization and not an authorization boundary. A client
must not infer linearizable global freshness from CDC in a leaderless,
asynchronously replicated cluster. Local append failures and any graph change
that cannot be published must force existing and new CDC streams into a
detectable fail-closed recovery state. #1282 closes the remote relay
boundary, and #1293 closes local Put/Delete graph-first publication. The
Pump and anti-entropy stage a graph-only Snapshot without changing the current
CDC generation. Only after the complete source stream, final status and original
native admission are verified does the live installer close that generation
before replaying graph frames: those changes have no individual local-log
entries. This still invalidates locally owned tokens from the old generation;
staging does not preserve them across a later live install. New streams remain
gapped throughout live replay, and an interrupted live install keeps that gap.
After recovery a fresh bootstrap revalidates resident identities against the
repaired responder. The server
identity projection, typed SDK facades, and storage-neutral mobile consumer are
implemented; physical-device release qualification retains its separate #1314
gate.

Graph-only staging writes the encoded candidate and identity indexes to an
owned disk spool, using bounded buffers and external-sort work files.
Framing/body-validation failures, exceeded staging limits,
incomplete streams and non-OK source status are rejected before live Snapshot
admission, preserving an existing healthy generation and its tokens; staging
does not clear a pre-existing repair fault. Runtime application and watermark
validation can still fail during live replay and retain the repair fault.
The subsequent live replay applies the validated frames to the serving cache
under the existing fail-closed install gate. Public graph-data reads
(including prefix/dry-run queries, search, traversal, degree ranking,
and backup) hold a Snapshot-admission read latch across their GraphCache
access, detach returned Vertex values before releasing it, and return
`FAILED_PRECONDITION` at the underlying admission boundary throughout an
active or failed install. Snapshot
admission and verified fault-clear take the exclusive side of that same
latch. Status and replication Snapshot also capture under this latch and
their committed cut. The Snapshot producer streams from a pinned Tarp
view after releasing the publication gate.
Public graph writes, including conditional/outcome-bearing Puts, effective
Adds, exact/prefix Deletes, and receipt commits, reject the same fault before
reading or changing graph, receipt Store, origin, or log state.
The public Connect unary adapter first waits for the one live install active
after initial authorization, subject to the caller's context, before running
its original final admission checks and operation (#1933). Completion alone
does not authorize access: an unsuccessful install, persistent fault, expired
credential or stale policy still fails closed. The adapter never retries a
mutation or renews authority, and a later competing install may still reject
the call. Nongraph `GetReplicationStatus` remains available without this wait;
direct service calls, private replication and streaming APIs retain their
existing fault behavior.
Peer mutation admission also rejects an active or failed graph-only Snapshot
before queueing a new effect, including a duplicate retry. An earlier remote
effect applied before Snapshot admission but waiting for its relay commit
remains owned: after complete frame validation, installer watermarks either
cover it with the verified cutoff or commit its retained relay entry above
the cutoff without reapplying the graph effect. Outside Snapshot installation,
ordinary peer retries can repair a pending relay append while the store is healthy.
An uncertain storage commit requires recovery on restart.
The ordinary publication cut is sampled before and after the graph-data
capture, not held through a slow query. Pure read-only captures retry at
most twice after an overlapping local publication; continued healthy
contention takes the shared publication cut for one final consistent
capture instead of returning `UNAVAILABLE`. Non-repeatable cursor/session
reads do not retry, and capture errors or Snapshot/publication faults fail
closed. A publication after a complete detached capture cannot invalidate
that immutable result while it is assembled and serialized.
A cleanly interrupted attempt can retry after the runtime proves that live
state still matches the committed cut. After partial replay or an uncertain
publication, restart the node so recovery selects the durable generation.
`GetReplicationStatus` remains available for diagnosis without reading the
graph; direct in-process GraphCache access is outside this public-read gate.

After `gapped`, a mobile consumer opens bootstrap and atomically marks its
**resident confirmed cache** Unknown at that checkpoint. It retains resident
identities in durable, bounded key-only recovery state, revalidates them in
bounded `GetVertices`/`GetEdges` batches against the checkpoint responder,
buffers the already-registered live tail, then applies buffered invalidations
and advances cursors transactionally. It does not request the full-value
replication `Snapshot`. If interrupted, it remains Unknown and resumes from
durable recovery progress. A Get started before invalidation must not restore
or return a stale confirmed value after the invalidation's commit; the offline
store and repository coordinate a read-versus-change epoch at that boundary.
The stream emits explicit mutations only. Absolute TTL is enforced locally;
no synthetic expiry event is implied, and finite freshness still bounds
staleness from expiring additive contributions.

### 8.3 Snapshot (server streaming)

```proto
rpc Snapshot(SnapshotRequest) returns (stream SnapshotResponse);

enum SnapshotFormat {
  SNAPSHOT_FORMAT_UNSPECIFIED = 0;
  SNAPSHOT_FORMAT_GRAPH_ONLY_V1 = 1;
  SNAPSHOT_FORMAT_RECEIPT = 3;
}

message SnapshotRequest {
  SnapshotFormat required_format = 1;
  string namespace_format = 2;
  uint32 max_frame_bytes = 3;
}

message SnapshotReceiptMetadata {
  // Each policy includes the 16-byte deployment epoch, 32-byte fingerprint,
  // retention_ms, max_entries, and max_bytes.
  ReceiptPolicy active_policy = 1;
  uint64 clock_high_water_unix_ms = 2;
  repeated OriginState origin_cutoffs = 3; // Sorted by raw origin bytes.
  repeated ReceiptPolicy retired_policies = 4; // Strict epoch order.
}

message SnapshotResponse {
  oneof entry {
    SnapshotHeader header = 1;   // first frame: cutoffs + receipt metadata
    SnapshotVertex vertex = 2;   // body: live vertex with stored HLC
    SnapshotEdge   edge   = 3;   // body: edge with per-contribution payloads
    SnapshotFooter footer = 4;   // last frame: all streamed counts
    SnapshotVertexCausalBarrier vertex_causal_barrier = 5;
    SnapshotEdgeCausalBarrier edge_causal_barrier = 6;
    SnapshotVertexTombstone vertex_tombstone = 7;
    SnapshotEdgeTombstone edge_tombstone = 8;
    SnapshotReceipt receipt = 9;
    SnapshotEdgeContributionTombstone edge_contribution_tombstone = 10;
  }
}

message SnapshotHeader {
  // Per-origin watermark at snapshot-open time. Same keying convention
  // as SubscribeRequest.from_seq_per_origin (§8.2): 32-char hex of the
  // 16-byte HLC NodeID → highest origin-anchored seq the server had
  // applied from that origin. Empty when the cluster is cold.
  map<string, uint64> cutoff_seq_per_origin = 1;
  HLCTimestamp cutoff_hlc = 2;
  uint64 cutoff_local_seq = 3; // same-responder log position
  SnapshotFormat format = 4;
  SnapshotReceiptMetadata receipt_metadata = 5; // RECEIPT only
}

message SnapshotFooter {
  uint64 vertex_count = 1;
  uint64 edge_count = 2;
  uint64 vertex_causal_barrier_count = 3;
  uint64 edge_causal_barrier_count = 4;
  uint64 vertex_tombstone_count = 5;
  uint64 edge_tombstone_count = 6;
  uint64 active_receipt_count = 7;
  uint64 origin_count = 8;
  uint64 retired_epoch_count = 9;
  uint64 retired_receipt_count = 10;
  uint64 edge_contribution_tombstone_count = 11;
}

enum SnapshotReceiptKind {
  SNAPSHOT_RECEIPT_KIND_UNSPECIFIED = 0;
  SNAPSHOT_RECEIPT_KIND_PUT_VERTEX = 1;
  SNAPSHOT_RECEIPT_KIND_PUT_EDGE = 2;
  SNAPSHOT_RECEIPT_KIND_ADD_EDGE = 3;
  SNAPSHOT_RECEIPT_KIND_DELETE_VERTEX = 4;
  SNAPSHOT_RECEIPT_KIND_DELETE_EDGE = 5;
  SNAPSHOT_RECEIPT_KIND_DELETE_EDGE_CONTRIBUTION = 6;
  SNAPSHOT_RECEIPT_KIND_CREATE_EDGE = 7;
}

message SnapshotReceiptContribution {
  bytes contribution_id = 1; // Nonzero 24-byte Add ContribID.
}

message SnapshotReceipt {
  bytes operation_id = 1;     // Exactly 49 bytes; strict wire sort key.
  bytes logical_call_id = 2;  // Exactly 16 nonzero bytes.
  uint32 item_index = 3;
  uint32 item_count = 4;
  SnapshotReceiptKind kind = 5;
  bytes intent_sha256 = 6;    // Exactly 32 bytes.
  uint64 deadline_unix_ms = 7;
  bytes original_result = 8;  // Exact opaque Store result, not recomputed.
  SnapshotReceiptContribution contribution = 9; // AddEdge only.
}

message SnapshotVertexTombstone {
  string key = 1;
  HLCTimestamp hlc = 2;
  google.protobuf.Timestamp expiration = 3; // original absolute D4 deadline
}

message SnapshotEdgeTombstone {
  string tail = 1;
  string head = 2;
  HLCTimestamp hlc = 3;
  google.protobuf.Timestamp expiration = 4; // original absolute D4 deadline
}

message SnapshotEdgeContributionTombstone {
  string tail = 1;
  string head = 2;
  bytes contrib_id = 3; // nonzero 24-byte target
  HLCTimestamp hlc = 4;
  google.protobuf.Timestamp expiration = 5; // original absolute D4 deadline
}

message SnapshotEdge {
  string tail = 1;
  string head = 2;
  HLCTimestamp hlc = 3;
  repeated SnapshotEdgeContribution contributions = 4;
  SnapshotEdgeDerivedAggregate derived_aggregate = 5; // graph-only folded base
  bool no_endpoint_creation = 6;
  uint32 source_part = 7;
  bool last_source_part = 8;
}

message SnapshotEdgeContribution {
  float weight = 1;
  google.protobuf.Timestamp expiration = 2;
  bytes contrib_id = 3;   // 24-byte ContribID; empty = local-only
  HLCTimestamp hlc = 4;    // original Add HLC; Put row uses SnapshotEdge.hlc
}

message SnapshotEdgeDerivedAggregate {
  float weight = 1; // effective graph-only backup value, not a new source
  google.protobuf.Timestamp expiration = 2;
  repeated SnapshotEdgeContribution adds = 3; // later finite Add rows
}
```

Framing contract:

- The responder advertises an explicit format in PeerStatus, the request
  names the expected format, and the first header repeats it. GraphOnly
  uses `GRAPH_ONLY_V1`. Receipt mode uses `RECEIPT`. Pump and anti-entropy
  reject a missing or incompatible advertised format before Subscribe and
  reject a mismatched header before Apply. An unspecified or unknown request
  format returns `InvalidArgument`. A request for the other supported profile
  returns `FailedPrecondition` before capture. Numeric value `2` remains
  unassigned and unreserved. When receipt continuity is required, the responder
  advertises `PeerStatus.required_snapshot_format = RECEIPT`, rejects
  receipt-less full Subscribe before checking the retained ring, and rejects every
  graph-only Snapshot request. An opt-in receipt producer exists, but it must
  be configured with the exact service-owned atomic capture source and policy.
  Generic `AddEdge`/`AddEdges`, `DeleteEdge`/`DeleteEdges`, and
  `DeleteEdgeContributions` mutation arms
  reject a nested receipt context before queueing, applying or encoding the graph effect. Receipt
  replication uses the dedicated arms that carry the original evidence.
  The source's private identity must match the responder's primary service,
  serving runtime, graph backend, mutation log, HLC clock, origin tracker, and
  active Store plus the runtime-owned retired-catalog slot; a foreign or
  incomplete configuration fails before a header is sent.
  The durable production runtime configures this producer against its exact
  certified state. Its transport-neutral installer fully drains the stream
  into the bounded detached collector, validates its contents and stages the
  replacement in a hidden Tarp generation. The incoming
  retired evidence is deterministically unioned with the local runtime catalog;
  exact duplicates are idempotent, while policy, row, relationship, and
  capacity conflicts fail before publication. Graph, active receipt Store,
  unioned retired catalog, origin vector, HLC floor, install marker and
  resume cutoff become active together when the Tarp manifest switches generations. Cancellation, corruption,
  truncation, capacity, epoch/policy mismatch, and format downgrade failures
  publish nothing. Snapshot installation alone does not enable public receipt
  writes or status; the production provider activates the receipt surface after certifying
  the exact runtime, recovery, replication, Snapshot and backup state in
  OIDC mode.
  Production bounds are 8 MiB per frame, 512 MiB per complete wire/canonical
  image, 1,048,576 total frames, 65,536 origin rows, and independent nonzero
  caps for active receipt rows, retired epochs, retired receipt rows, and
  graph frames. The active and retired row caps are each further limited by
  the configured Store entry cap; the complete frame cap still bounds their
  sum.
- The **header** is always the first frame. `cutoff_seq_per_origin` is
  the primary's contiguous per-origin committed prefix (every prior
  mutation has been applied to the graph and published to its relay log,
  or supplied by a verified Snapshot). Pending future seqs are absent from
  both the graph image and this cutoff. `cutoff_hlc` is the primary's `clock.Now()` at
  snapshot-open time. The consumer Subscribes with
  `from_seq_per_origin = {origin: seq + 1 for each (origin, seq) in
  cutoff_seq_per_origin}` and `from_local_seq = cutoff_local_seq + 1`
  against that same responder to stitch the snapshot and the live tail.
  `cutoff_local_seq` is deliberately not portable across replicas; the
  per-origin map remains the portable CDC/failover watermark.
  An empty map means the primary has not yet applied any origin
  (cold cluster); the consumer should pass an empty Subscribe cursor.
- A `RECEIPT` header carries the complete immutable active policy and every
  represented retired policy (deployment epoch, fingerprint, retention, entry
  capacity, and byte capacity), the active Store's monotonic clock high-water,
  and sorted full origin rows with both HLC and sequence. Retired policies are
  strictly epoch-sorted, exclude the active epoch, and each have at least one
  row. The retired catalog high-water must exactly equal the active Store's
  high-water; that sole clock authority must be no later than `cutoff_hlc` at
  millisecond precision. Origin rows must exactly agree with the graph cutoff
  map. One receipt stream follows the header: active and retired rows
  self-identify their epochs in `operation_id`, are globally strictly sorted
  by raw operation ID, and retain Store-reconstructable identity, grouping,
  intent, deadline, exact original result bytes, and Add contribution
  metadata. An empty retired catalog, zero active rows, and a receipt-only
  graph cut are valid.
- The **footer** is always the last frame. It reports eleven separate actually
  streamed counts: live vertices, live edges, vertex causal barriers, edge
  causal barriers, vertex Delete tombstones, edge Delete tombstones, active
  receipt rows, origin rows, retired epochs, retired receipt rows, and active
  per-contribution Delete tombstones. Pump and anti-entropy consumers reject
  count mismatches, duplicate/missing
  header/footer frames, or any out-of-order body frame before advancing resume
  watermarks.
- Before sending any frames, the native Receipt producer validates the pinned
  Origin frontier, ledger and Graph. It stages only the retired policies that
  fit the header under the effective serving or receiver-requested frame limit.
  If a header or Receipt row that satisfies the intrinsic format limit cannot
  fit that effective limit, the producer finishes validating the cut before
  refusing the stream. A successful stream includes every represented policy
  and walks the same pinned cut in canonical order.
  The standalone producer instead owns the complete detached sequence and
  canonicalizes graph frames by phase and identity. Contributions inside each
  edge are sorted by raw contribution ID. The receiver stages the
  whole candidate, reconstructs both receipt stores, and compares a canonical
  deterministic re-encoding before any serving-state mutation.
- Pump and anti-entropy share one outbound Snapshot receive slot on the local
  Server. They acquire it before dispatch and hold it until the Snapshot response
  closes, including anti-entropy's same-tick native tail. A competing attempt
  returns `ResourceExhausted` immediately and follows the worker's existing
  retry schedule. This bounds concurrent requests that could hold read cuts on
  donors. A Server can still produce an inbound peer's Snapshot during its own
  recovery. The dedicated Connect client rejects frames over the configured
  decompressed per-message limit before protobuf unmarshal. A request-local
  codec charges the exact decompressed protobuf payload bytes, including
  duplicate known fields, against a separate stream transport budget. The
  deterministic length-prefixed receipt spool has its own canonical-byte limit.
  Its total-frame cap is exactly header + footer + the independent active-row,
  retired-row, and graph-frame maxima, so no section borrows another section's
  capacity.
- The graph-only installer first stages the complete stream in a configured
  private disk spool and
  verifies frame validity, counts, EOF and the source's final status before
  beginning live replay. It rechecks the original native admission and request
  deadline at that boundary; staging never grants a fresh deadline or admission.
  Graph-only HA requires all three `LANTERN_GRAPH_SNAPSHOT_SPOOL_*` settings:
  `DIR`, `MAX_DISK_BYTES`, and `MAX_FRAME_BYTES`. The directory must already
  exist, have mode 0700, and belong to the server identity. Its absolute path
  must be canonical and resolved; symlink components are rejected. A dedicated owner
  lease prevents concurrent use of that directory during each attempt; Pump and
  anti-entropy share the same installer and its single staging flight. Configure a dedicated
  graph Snapshot spool directory for graph-only HA. An unconfigured
  single-node server can start, but its installer rejects before receiving data.
  Receipt-mode installation retains its separate existing collector contract.
  The operator's positive disk quota covers the frame spool, on-disk identity
  indexes, sort/merge files, and charged metadata together: logical extents round
  up to 4096 bytes and each file, including the stable owner, charges another
  4096 bytes. Frame size is also explicit, positive, and no larger than the disk
  allowance; the disk allowance itself cannot exceed the signed 64-bit file
  offset range. Sorting retains at most 1 MiB of run records
  and uses binary merge with at most 128 staging file slots plus the stable
  owner lease; keys are referenced on disk
  instead of accumulating in image-sized identity maps. A candidate may exceed
  the former 64 MiB encoded-image limit if its complete staging work fits the
  configured disk and frame bounds. Quota exhaustion, filesystem capacity errors
  such as ENOSPC, and malformed or interrupted input all fail before live install.
  The disk quota is logical accounting, not a filesystem reservation or a
  whole-process heap limit; filesystem overhead, the current decoded frame,
  its contribution rows/per-frame maps and normal graph storage still need
  capacity. The responder's existing 64 MiB
  aggregate tail-reservation budget is independent of receiver staging. Temporary
  staged data is discarded on exit and never serves as a recovery baseline.
  The receiver merges the incoming HLC history and stages the resulting graph
  and relay frontiers in a hidden Tarp generation. Its final manifest commit
  publishes that generation atomically. A definite failure before publication
  leaves the previous committed generation available on restart. A healthy
  node keeps serving during collection and detached validation. All payload,
  identity, lease and directory descriptors must close before verified finish,
  followed by another check of the same original admission and caller context.
  On Linux/Darwin, each data file is unlinked before its first write. Process
  exit releases those unlinked files and the flock. A later owner recovers only
  exact reserved empty creation-window slots after validating mode, identity and
  single-link ownership; unknown, nonempty or unsafe artifacts fail closed and
  are preserved. The empty stable owner file remains in the dedicated directory.
- Every live vertex frame is self-describing and non-nil. In particular,
  endpoint vertices auto-created by `PutEdge*` / `AddEdge*` are serialized as a
  concrete `Vertex` carrying the endpoint key, expiration, and `nil` value arm;
  the internal `*Vertex == nil` sentinel is never exposed on the wire. A nil
  `SnapshotVertex.vertex` is a truncated/corrupt frame and consumers fail
  closed. This invariant is load-bearing for gap recovery because edge-only
  working sets contain implicit endpoints even when no `PutVertex*` call has
  occurred.
- Protected public Edge Add/Put records the immutable
  `MutationOp.no_endpoint_creation` effect after checking both live endpoints
  at origin. Peer apply and relay preserve that effect. Tarp recovery
  reconstructs the accepted Edge sources with the original Vertex lifetimes. Receiver liveness is not an
  origin admission proof. Auth OFF public writes retain legacy endpoint creation.
- Private Snapshot may retain accepted Edge sources whose explicit endpoints
  have not arrived or have been deleted/expired. These frames set
  `SnapshotEdge.no_endpoint_creation`; a receiver without the effect seam fails
  closed instead of applying legacy creation. GC retains sources until their own
  expiry/causal removal, including indefinitely for nil TTL. Pending buckets
  participate in physical Edge accounting and local admission limits; replica
  union preserves already accepted effects and can exceed a local admission cap. Public graph export,
  reads and exploration remain referentially closed. Private Snapshot and Tarp recovery preserve those
  endpoint and source semantics. HA Create remains disabled.
- Retained Put causal barriers are streamed **before live entries**.
  They use explicit `SnapshotVertexCausalBarrier` and
  `SnapshotEdgeCausalBarrier` oneof arms, never overloaded live
  `SnapshotVertex` / `SnapshotEdge` shapes. Receivers replay them through
  dedicated causal-barrier seams that create no vertex, endpoint, edge bucket,
  or Search document. Sending barriers first preserves an older retained floor
  when the same identity also has a newer live value.
- Active D4 Delete tombstones, including the keyed contribution floors, follow
  causal barriers and precede live entries.
  Their frames carry the original absolute expiration, so bootstrap and a
  repeated Snapshot do not start a new D4 window. Expired frames in transit
  count toward the footer but install no floor. Missing/invalid HLC or
  expiration, a truncated stream, and reordered frames fail closed before
  resume watermarks advance. A keyed floor must precede an edge's live Add
  rows in either Snapshot format and must survive relay, receipt whole-state
  backup/restore, and gap repair.
  A public logical export folds contributions into the effective weight.
  Private Tarp recovery preserves the rows and keyed floors. Replay follows the existing remote-apply rule:
  it may exceed a locally configured causal budget rather than diverging from
  a peer that already committed the Delete.
- Native Snapshot Edges preserve each live `SnapshotEdgeContribution`. A
  complete Edge uses the zero part number. A split Edge starts at part one,
  repeats the identity, Put floor and endpoint mode in consecutive frames,
  and marks the final part. Continuation frames contain identified Adds.
  The footer counts logical Edges, and the frame and spool limits charge
  every encoded part. The receiver provides its frame limit in the request.
  The sender honors the smaller effective limit and bounds its Source
  buffer. Incomplete, reordered and duplicate parts fail before the
  receiver selects the new generation.
  A zero-`ContribID` row represents the
  LWW Put value and is restored through `PutEdgeWithExpirationHLC`; non-zero
  rows retain their original Add HLC and are restored through
  `AddEdgeWithExpirationContribHLC`. `SnapshotEdge.hlc` carries the winning Put
  floor, including a retained accepted-expired Put barrier. Receivers reject
  malformed or missing Add HLCs, duplicate contribution identities, and
  non-finite source contribution weights before applying the frame. These
  weights are individual inputs, not the summed effective edge weight: finite
  contributions may legitimately overflow to +/-Infinity. `ContribID` dedup
  makes the snapshot-then-Subscribe-tail handoff idempotent:
  any additive contribution that also appears in the replayed tail is detected
  and dropped at apply time.
- A private graph-only backup preserves the exact Edge rows, including source
  weights, identities, expirations and causal floors. A public logical export
  contains effective weights. The graph-only peer protocol can carry a derived
  aggregate in `SnapshotEdge.derived_aggregate`, together with later Adds.
  Receipt Snapshots require the original source rows.
- A live additive edge may coexist with a retained Put barrier or Delete
  tombstone. The source streams those floors before the live edge, then replays
  only Add rows newer than the floor at their own HLCs. Repeating Snapshot or
  replaying the overlapping Subscribe tail cannot duplicate the rows.

Implementation notes:

- The production Snapshot handler pins one Tarp view under the service
  publication gate. It captures the origin vector and local relay cutoff,
  samples expiry and HLC, and registers the requested tail against that cut.
  In receipt mode it first raises the HLC floor to the stored receipt
  high-water. A publication fault rejects capture. The gate is released before
  scanning or streaming. See [the Snapshot reader](../server/internal/dataruntime/tarp_snapshot_stream.go).
- The sender streams causal barriers, unexpired tombstones and graph rows from
  that same view using the original expiry sample. For `RECEIPT`, it also
  validates the stored receipt table, origin frontiers and graph frames before
  sending the header. It reads the same pinned records to emit the verified
  frames and releases the view on completion, cancellation or send failure.
- Provider selection is runtime-aware. Graph-only mode creates one bounded
  staging `GRAPH_ONLY_V1` installer after service/runtime certification and
  injects that same instance into Pump and anti-entropy. One single-flight guard
  covers collection and live replay, rejecting a competing installer before it
  changes serving state. Receipt mode creates one bounded
  collector-backed installer and likewise shares the exact instance between
  both consumers, preventing their format policy or install serialization from
  diverging. Receipt installs stage graph, origin and receipt state together and
  publish the verified generation through one manifest update. An
  indeterminate publication fences the runtime until the database is reopened.
  These staging bounds do not establish configured-source, sustained-load or
  whole-process memory acceptance for the candidate.
- A fresh receiver can start with a Store clock ahead of a quiescent source's
  valid `RECEIPT` Snapshot high-water. The private baseline installer may use
  `max(source high-water, receiver high-water)` only after proving the receiver
  pristine (no prior application history, origin, active/retired receipt, or
  graph/causal evidence) at both preparation and final publication cuts. It
  prunes expired receipt rows and persists the receiver-local clock in the
  Store, retired catalog, committed Tarp generation and HLC `RestoreFloor`; it
  never rewrites the sender's Snapshot cutoff, per-origin frontiers, or marker
  `SnapshotHLC`. The source-header high-water/cutoff rule above is unchanged,
  and post-cutoff mutations still replay. A non-pristine receiver continues
  to reject clock rollback.
- A final pre-listener provider barrier activates public receipts only after
  the exact runtime, primary service, replication service, backup source, and
  recovery evidence are certified and OIDC is configured.
  The supported operation list includes Vertex Put, exact Vertex and Edge
  Delete, contribution-keyed Edge Add and targeted contribution Delete.
  Existing-endpoint Edge Create is advertised only when local policy admits it
  and HA is disabled. Capability and singular/plural status share the
  same committed view. A faulted, recovering, closed, auth-disabled or
  uncertified runtime omits receipt identity and fails closed. Restart
  activation requires a verified Tarp generation containing the same-cut
  graph, relay frontier, active Store and retired catalog.
- The producer pins its committed generation and streams ordered graph rows.
  The receiver stages frames and publishes its validated generation. Its
  configured collector and graph indexes contribute to memory use.
  Real Connect/h2c tests cover two-node durable gap recovery through Pump and
  anti-entropy plus tail resumption. For volume loss, recover a receipt node
  from the independently witnessed final cut before resuming the same epoch.
  See [private recovery](backup.md).
- Delete tombstones committed before the Snapshot cutoff cannot be re-derived
  from the Subscribe tail. Explicit tombstone frames preserve their exact D4
  deadline across bootstrap. Put causal barriers — whether born expired or
  migrated when a live payload becomes non-visible — remain distinct unbounded
  LWW floors, carried by separate marker frames.

Retention and memory:

- A causal barrier has no time-based GC. It remains until an equal/newer
  accepted live Put supersedes it or an equal/newer explicit Delete replaces it
  with a D4-bounded tombstone. Reaping it any other way would permit an
  indefinitely delayed older replica write to resurrect data. Memory is
  therefore `O(Vb + Eb)` in retained barrier identities, in addition to the
  live graph and bounded delete tombstones. Prefix Delete cannot perform the
  transition for barrier-only identities because those identities are absent
  from the live prefix indexes.
- `LANTERN_MAX_VERTICES` and `LANTERN_MAX_EDGES` remain conservative soft
  admission caps over live identities plus matching Put barriers (a live
  additive edge coexisting with a barrier can be counted twice). This preserves
  the #1178 defense against unique born-expired Put churn. Retained causal state
  additionally has its own exact identity-union budgets:
  `LANTERN_MAX_VERTEX_CAUSAL_ENTRIES` and
  `LANTERN_MAX_EDGE_CAUSAL_ENTRIES` (`0` = unlimited). One key/pair consumes
  exactly one causal slot while represented by a live Put HLC floor, an
  accepted-expired Put barrier, or a Delete tombstone. Barrier→tombstone and
  tombstone→newer Put transitions reuse that slot atomically. The intentional
  overlap means a Put barrier is charged to both the conservative legacy cap
  and the complete causal budget; moving it to a tombstone frees only the
  legacy live/barrier slot.
- Each retained `(tail, head, ContribID)` Delete floor consumes an additional
  Edge causal slot and a separately accounted deadline/byte record, even
  when its edge is absent or another Add keeps that pair live. Repeating the
  same ID reuses its slot. Local plural Deletes reserve the complete set
  atomically before changing graph/log state; a receiver importing committed
  remote effects may exceed its own budget. GC removes expired keyed floors
  and releases their capacity without extending their deadline on replay.
- A local Put or Delete that needs a new causal identity beyond its per-kind
  budget fails with `RESOURCE_EXHAUSTED` before graph, causal state, or the
  mutation log changes. A write replacing an already-accounted identity still
  proceeds even when remote convergence previously took the replica over its
  local limit. Replication apply and backup restore both bypass admission.
  Non-zero-HLC replicated causal state is accounted and can expose
  `over_limit`; zero-HLC backup restore creates live state without a causal
  floor and therefore affects live/legacy capacity rather than this budget.
- The causal gauges/status report current entries, a stable logical byte
  estimate covering retained causal identities and deadline-index entries,
  all-time high-water, local rejects, configured limit, over-limit state, and
  the oldest bounded tombstone deadline. They deliberately separate logical
  accounting from Go heap bytes; pair them with `go_memstats_*` and
  `GOMEMLIMIT`.

## 9. Bootstrap flow

1. Load and durably verify independent signed workload membership. Validate
   exact self/peer certificate identities, domain/mode/namespace/generation and
   current expiry before private listeners or replication workers serve.
2. For each approved private origin, obtain its verified Snapshot, origin and
   responder-local cutoffs, apply the complete accepted cut and rebuild exact
   local indexes before marking them healthy. Receipt and typed sys: envelopes
   retain their separate certification and continuity requirements.
3. Open private Subscribe for each approved origin with the later of snapshot
   origin cutoff + 1 and locally committed next sequence, and that responder's
   local cutoff + 1. Reject a genuinely evicted tail and repair by certified
   Snapshot. Header-only flushing of an accepted idle stream consumes no event.
4. Compare peer search configuration and data lag. OIDC independently installs
   the exact original authority profile and current quorum admission under
   qualified native time. Data availability does not prove authorization
   freshness, original-H custody or an immutable public output grant.
5. `/readyz` becomes serving only when applicable data and workload/security
   gates are all satisfied. The public Health Check remains auth-exempt but
   reports current readiness; raw replication/diagnostics are not public probes.

Target steady-state flush latency remains **< 100 ms** intra-DC at 1k mut/s;
this target requires final qualification, not a cached component benchmark.

### 9.1 Signed peer membership

Configure the complete `LANTERN_PEER_LISTEN_ADDR`, deployment, membership
mode/file/state file, operator public key, workload ID, cert/key and trust CA
contract in [env.md](env.md). Omission disables the peer plane; partial or
retired static/DNS configuration fails closed. `fresh` is first enrollment;
`resume` preserves rollback protection. Never copy one node's private identity
or writable enrollment state to another node.

The operator distributes an atomically replaced signed manifest, with a
maximum ten-minute lifetime. A worker reloads it every second; existing
admissions also check current membership/expiry. Revocation, expiry or rejected
renewal cannot leave an indefinitely authorized idle stream. Account for
projection/distribution delay in the renewal budget. The signing private key
is never mounted in the database. Trust rotation/domain migration requires
explicit fenced operator action; no unsigned DNS answer can change trust.

For scheduling only, the Pump treats a live, selected signed roster that
excludes its enrolled local member as an empty peer set. It cancels existing
workers on reconciliation and retains their slots until they exit. An
unavailable or expired roster remains a discovery error and does not replace
the previous desired set. Transport authority is checked independently.

Kubernetes uses stable per-pod private origins under a headless Service with
`publishNotReadyAddresses: true`; the public Service remains readiness gated.
Compose/VM/Nomad use the same exact origin and per-node identity contract.
The [Helm](../deploy/helm/lantern/README.md) and
[Compose](../deploy/compose/README.md) examples default to one OFF Server and
require explicit peer configuration for HA.

## 10. Partition & split-brain analysis

Application data uses asynchronous replica delivery with local commits. During
a data partition:

- A node can accept local data reads and writes while its durable state and
  applicable workload and security admissions remain valid. Routing readiness
  also checks bootstrap, observed lag, Search agreement and drain.
- `SearchVertices` uses the admitted answering node's local cut. Corpus membership,
  BM25 statistics, scores, and top-k order may differ until mutation streaming
  or anti-entropy repairs the graph; clients must not interpret a partition-time
  response as a cluster-wide snapshot or compare its numeric score with another
  replica. Cursor sessions and signing keys are endpoint-local; failover must
  discard a continuation and restart from page one.
- For an edge identity with an Add-only history, `AddEdge*` writes on both
  sides combine by G-Set union when the partition heals. A targeted
  `DeleteEdgeContribution(s)` removes only its `(tail, head, ContribID)` row,
  even when that row's Add arrives after the Delete; the accepted per-ID D4
  floor must reach the lagging side before expiry. Other Add IDs and reset sources
  are untouched.
- For Put-only LWW/barrier histories, `Put*` writes converge to the higher-HLC
  outcome. The losing side's live value or accepted-expired floor is silently
  superseded — this is intentional LWW semantics.
- Put/Delete LWW histories converge while the Delete tombstone is retained. If
  `Delete` HLC is newer, an older remote Put is dropped after heal. If the
  partition lasts **longer than `tombstone_ttl` (D4, default 1 year / 8760h)**,
  the tombstone may be collected before the other side learns about it. Admitting
  old history without proof can resurrect a value. Require verified causal
  coverage or reconciliation before accepting historical work from that replica.
- Mixed `PutEdge`/`AddEdge` and `DeleteEdge`/`AddEdge` histories converge after
  the same mutation set is delivered: the greatest reset floor wins, and only
  strictly later Add rows survive. A Delete still requires the D4 retention
  bound above. Each origin's sequence is published in order so Snapshot and
  Subscribe expose one contiguous committed prefix.

The [HA runbook](ha-runbook.md) describes detection (`lantern_replication_lag_seq` and
`lantern_anti_entropy_gaps_found_total`) and recovery (forced re-snapshot).

## 11. Failure modes

| Failure | Detection | Recovery |
|---|---|---|
| Single pod crash | k8s probe / Compose healthcheck | k8s/Compose restarts pod → bootstraps from peers. |
| Pod falls behind > buffer | `Subscribe` returns `FailedPrecondition` (reason `gapped`) | Pump auto re-snapshots and resumes. |
| Retained full-mutation frame exceeds a lowered `LANTERN_MAX_SEND_MSG_BYTES` | Startup certification names the retained local log seq and projected size, then refuses listener creation. | Restore the prior cap or start from a certified verified state whose retained frames fit; do not bypass certification. |
| Subscribe consumer read cap is lower than a sender's admitted frame | Consumer reports `ResourceExhausted` and cannot advance that cursor. | Make peer/client read limits at least the maximum sender send cap, then reconnect. |
| Search config differs across replicas | `lantern_search_config_match{peer}=0`, mismatch counter/log, readiness `NOT_SERVING` | Make every search-affecting `LANTERN_SEARCH_*` value homogeneous, then wait for the next pump/anti-entropy comparison. |
| All peers unreachable on boot | `Snapshot` fails on every peer | Pod stays `NOT_SERVING`; operator alert on readiness. |
| Total-cluster loss | Every replica is down | Reopen surviving Tarp volumes. Reusing a replicated Origin or Receipt epoch after volume loss requires an independently witnessed final cut. See [private recovery](backup.md). |
| NTP skew > 500ms | `lantern_hlc_skew_clamped_total > 0` (planned — #180/#182) | Fix NTP. Mutations from the drifted peer keep applying (their HLC wall is clamped, §5.3); convergence is preserved but the drifted peer's stamps land behind real wall time until it heals. |
| Network partition < tombstone TTL | `lantern_replication_lag_seq` spike | Auto-converges via anti-entropy (#186) when partition heals. |
| Network partition > tombstone TTL | same | Resurrection possible (§10). Manual reconciliation or operator-driven re-snapshot of the winning side. |
| Mixed edge histories have different weights while lag remains | Replication lag and unequal edge weights | Wait for the missing origin prefix; if a D4 Delete floor expired before heal, reconcile from an authoritative snapshot. |

## 12. Deployment-topology suitability matrix

This is the operator-facing decision table. The [HA runbook](ha-runbook.md)
carries the full per-platform instructions; this is the summary.

| Platform | HA mode | Single-instance | Notes |
|---|---|---|---|
| Kubernetes (StatefulSet + headless Service) | ✅ canonical | ✅ | Helm chart in `deploy/helm/lantern/` (#191). |
| Docker Compose (explicit signed `lantern-N` origins) | ✅ | ✅ | Example in `deploy/compose/` (#191, #435). Best for local dev / single-host. |
| Nomad + Consul DNS | ✅ | ✅ | Operator-signed per-instance private origins; DNS grants no admission. |
| Plain VMs / bare metal | ✅ | ✅ | Stable signed HTTPS origins and per-node mTLS identity. |
| Platforms that hide per-instance addresses (autoscaled, request-scoped runtimes) | ❌ HA not supported | ✅ | Instance-level addressing hidden; long-lived peer streams incompatible with the request-scoped lifecycle. Attach a persistent volume and use public `WatchChanges`. |

For every "not supported" platform, the **single-instance** deploy is fully
supported: omit private peer settings; no pump runs and no data-lag gate
is needed. OIDC readiness still requires current authority. Public
`WatchChanges` remains available under the declared public mode and Roles. Keep the node’s database on a persistent volume. When a
volume is lost, follow [private recovery](backup.md).

## 13. Out of scope (v1)

- Cross-DC replication (D3).
- ACL-gated `Subscribe` for external CDC consumers (D2 ships the unified RPC;
  policy is layered later).
- Multi-instance support on platforms that hide per-instance addressing
  (D7 — fundamental platform incompatibility, not a v2 backlog item).

---

## Appendix A — Implementation roadmap

Tracked in [#176–#192](https://github.com/anaregdesign/lantern/issues?q=label%3Aha)
and grouped in dependency order:

| Phase | Issues | Theme |
|---|---|---|
| 1 — Foundations | #176, #177, #178, #179 | HLC + mutation log + proto |
| 2 — Apply semantics | #180, #181, #182, #183 | Subscribe handler, contrib IDs, ApplyMutation, tombstones |
| 3 — Replication | #184, #185, #186, #187 | Snapshot, pump, anti-entropy, metrics |
| 4 — Operability | #188, #189, #190 | Readiness, SDK LB, DNS discovery |
| 5 — Delivery | #191, #192 | Helm + Compose, runbook |


### Accepted idle private subscriptions (#1630)

A validated full-mutation subscription flushes its transport response headers
once it has registered under the publication cut. This is a transport handshake,
not a `SubscribeResponse`, synthetic mutation, checkpoint or origin advance.
The private workload transport keeps its bounded response-header timeout;
accepted empty logs stay connected while waiting for real mutations. Admission
expiry/removal, publication faults, cursor gaps and cancellation retain their
existing checks. Public applications use the separate authorized `WatchChanges`
service and never receive the peer protocol.
