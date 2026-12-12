# lantern_client_offline

## Common bound data contract and automatic foreground session

`OfflineLanternDataClient` implements the parent `LanternDataClient` contract.
Bind one verified `LanternSessionBinding` and `OfflineStore` once; ordinary CRUD
has no partition argument. Normal mutation Futures report exact Server handling,
including condition-not-met/expired Put outcomes, false Delete results and
undisclosed handling. They do not report local admission as remote success.
`mutations.submit` returns a local admission ticket; `reobserve` and status never
send or acquire tokens. Canceling a completion waiter leaves accepted work intact.

```dart
final data = await OfflineLanternSession.open(
  client: transport,
  binding: sessionBinding,
  store: MemoryOfflineStore(),
  durability: AdmissionDurability.memory,
);
final ticket = await data.mutations.submit(MutationRequest.putVertices([
  VertexInput(key: 'note:42', value: VertexValue.string('Draft')),
])); // Atomic local admission; no token or RPC.
final snapshot = await data.getVertex('note:42',
  options: const GetOptions(source: ReadSource.cacheOnly));
// snapshot.confirmed remains independent from its exact pending Put view.
```

`OfflineLanternSession` owns bounded preparation, status-first recovery, retries,
expiry and watches while foreground. Matching handles share by refcount. The
platform bridge calls `suspend`/`resume` and supplies newly verified credential
events; applications use the same CRUD vocabulary and do not schedule passes.
`SqliteOfflineStore.openSession` supplies the native exclusive owner for durable
sessions. See [runtime boundaries](https://github.com/anaregdesign/lantern/blob/main/sdks/dart/offline/docs/session-runtime-development.md).
`transferAllowed` defaults true and can be changed by platform policy;
`restoreHeld` is a qualified runtime hold; it does not prevent store initialization
or local maintenance. The SQLite automatic factory instead requires a stable
application installation policy before write-open and returns typed
`SqliteSessionReady` or `SqliteRestoreHeld` without a data session on uncertainty.
Auth refresh never clears a restore, policy or storage hold. Physical, hosted-archive
and publication qualification remain separate proof boundaries.

For automatic incoming updates, pass an `incomingChanges: LanternChangeSource(...)`
using that same client and full binding to either session factory. Its certified
single-responder route must cover the actual transport lifetime. The shared
runtime owns one public `WatchChanges` tail, reconnect and resident recovery;
applications do not start `consumeScopedChanges` beside it. Each new runtime
bootstraps even when storage contains cursor bytes. Only a continuously certified
runtime can resume its completed cursor after ordinary availability loss.

Key-bearing frames atomically invalidate cache, advance the read epoch and install
an optional completion cursor. Partial frames preserve the previous cursor.
Empty progress persists its cursor without invalidating active reads or renewing
cached evidence. The first accepted frame after reconnect still wakes watches.
Bootstrap recovery uses bounded plural reads and proceeds independently of
outgoing mutations. Ordinary disconnection preserves eligible historical evidence
within its original TTL; known gaps, malformed frames or authority/route changes
hide it and require bootstrap. Authentication and permission failures pause work;
permission denial never activates polling around the rejected operation.

Recovery advances through resident pages even when a hot page cannot commit.
After a complete pass or 32 pages, a one-second resident-only delay bounds retry
work without postponing outgoing mutations. Pagination never clears an Unknown
marker without current evidence.

Active Vertex/Edge watches coalesce invalidations and settlement with the existing
bounded coordinator. Edge evidence also requires both live endpoint Vertices:
its evidence deadline is capped by their deadlines while the exact Edge payload
keeps its own expiration. A Vertex invalidation or settlement conservatively
invalidates retained Edge evidence in that partition. Active watches remain
`pollingObservation`, with bounded polling covering unavailable/incomplete CDC
coverage; `strictLive` remains typed unsupported. With read caching disabled,
previously delivered values never become a reusable Offline cache.

Admission freezes TTL/wire values and generated Add contribution IDs in one
transaction. Receipt families enter a checked `awaitingPreparation` state;
qualified capability preparation occurs later under a claim, outside SQL. Complete
evidence commits before the monotone pre-send marker. Under the current qualified
claim, validated false outer/receipt markers and zero attempts prove a first send:
only that case skips the initial receipt-status lookup, including a trusted reopen.
Capability continuity, latency-inclusive freshness and pre-dispatch checks still
apply, and both markers commit true before transport. Possibly sent receipts
retain their original IDs and recover status-first, even when a committed marker
was followed by zero observed wire calls.

A prefix-authorized writer can receive a confirmed content-free receipt by its
original resource. It cannot necessarily obtain an absent-receipt assertion after
an ambiguous attempt. A denied lookup keeps the original IDs unresolved under
`SyncPause.policy`; connectivity recovery or credential refresh does not authorize
blind resend, rekeying or invented acceptance. Automatic progress requires the
current authorization and continuity needed for that operation.

All exact results are historical Server handling, not current graph values; settlement invalidates affected cache
and removes only the owned overlay. Later Put/Delete/conditional/Add effects are
reprojected in order. Conditional/Add/contribution-Delete do not guess numeric or
condition success from a cache. Explicit dependency groups are bounded at 64 nodes
and 256 arcs, include implicit FIFO in cycle checks, and pin prerequisite results.

Common caller operation IDs have a five-minute admission window and 30-second
future skew. Collision guards, absolute TTL and clock high-water survive reopen;
capacity fails atomically instead of evicting guards inside that window. Every
family retains dispatch certainty separately from terminal result certainty.
A fenced live reply can settle despite confirmation commit failure; `storageBlocked`
then stops dispatch and retains pre-send evidence for reopen. Legacy terminal Put
metadata lacking exact results remains unavailable, never fabricated.
`OfflineLanternSession.inspectLegacyOperation` performs one bounded read-only
lookup of an existing opaque legacy ID under the active verified scope; it does
not remint a common `OperationId`, expire, prepare or send work.

Qualified delivery requires the adapter's `OfflineStoreClaimTransaction` capability.
Its bounded claim fence reads committed generation, authority, lease and clock
high-water synchronously at the final send and publication boundaries. Expired or
replaced claims cannot publish live success. An eligible claim can still settle a
valid reply when subsequent storage reads or confirmation fail. These fences cover
the adapter's supported commit coordination; exclusive runtime ownership remains
#1769's responsibility. Possibly sent Put intent retains pending uncertainty after
its TTL, but never keeps its expired Vertex/Edge visible as an exact live value.

An explicit destructive `wipePartition` erases queued work, results, receipts and
local invocation-ID collision history for the old generation. Close and join the
old lifetime first and discard its tickets/references. Wipe cannot undo Server
work or prove an uncertain mutation never ran. A later explicit submission can
execute again even if it reuses a still-fresh caller ID; Add can add twice. Wipe
does not reset clock high-water. Use cache invalidation to clear displayed values;
never use wipe as automatic retry, storage-error recovery or credential refresh.

State versions are outbox **5**, operation **4**, reference snapshot **11**, and
SQLite **9** (schema 8 added Traversal; schema 9 adds guarded installation/adoption metadata). Old IDs, TTL and conservative dispatch proof are preserved; unknown
or damaged state, incompatible downgrade and insufficient migration capacity fail
closed. `MemoryOfflineStore` is the bounded volatile profile over the shared
conformance engine; it has no crash-durability or snapshot/restore promise.
`InMemoryOfflineStore` remains reference/snapshot test infrastructure. Durable
backup/installation continuity and exclusive automatic ownership are separate
factory/runtime responsibilities, not proven by a filename or copied snapshot.
Older caches lack persisted authority proof: migration/first binding hides their
values and retains bounded resident identities for revalidation. Current-format
reopen with unchanged authority preserves eligible historical evidence; a changed
authority hides old cache without altering pending IDs, TTL or receipt proof.

## Bounded Traversal history

`illuminate` and `watchIlluminate` retain complete Server Graph observations in
an independent derived-result lane (codec1, Memory11, introduced in SQLite8 and
retained by SQLite9). Exact CRUD cache
rows and mutation intents never receive synthetic/transformed/reduced edges.
Canonical identity uses the parent's wire-normalized query bytes, stable scope,
full authority, generation and certified responder. Pending mutations contribute
dirty metadata; they never splice an optimistic graph or local relevance result.

Pass optional `readRoute: LanternSingleResponderRoute.certified(...)` to the
standalone Offline factory, automatic session or SQLite session factory. An
incoming source supplies its route by default; an explicit route must be the
identical capability object. Deployment-owned `isCurrent` must certify this
exact transport's actual responder and become false before it changes. Without
a route, current Server reads work, but no reusable traversal history is stored.
`cacheOnly` uses no token or RPC; `serverOnly` never falls back. Empty Graph is a
known result. Traversal `strictLive` remains typed unsupported.

Across owner lifetimes, matching a responder ID is insufficient. Optional
`continuesRetainedResponder` must independently assert the current actual
responder continues the retained observation's context. Omit it when unknown;
never infer it from a URL, label, local UUID, copied row or Health success. Full
binding, current authority, generation, store/installation continuity, original
deadlines and semantic epoch must also remain valid. A required CDC bootstrap,
known gap or discontinuity overrides this assertion before local publication.

Results have original 30-second fresh and 60-second historical ceilings, capped
by the earliest included Vertex/Edge TTL and security deadline. Cache evidence
is explicitly historical. Any included source expiry expires the entire Graph.
Public corpus invalidation, possible mutation dispatch/settlement, reset and
known authority/route discontinuity invalidate the derived epoch; a mere
availability read-epoch change preserves eligible history. Active queries share
the existing foreground runtime and finite polling; inactive retained rows have
no refresh job. A route revocation observed during local lookup or publication
remains latched for that owner lifetime and commits invalidation before returning
Unknown. Restoring the route flag cannot revive the old Graph.

Raw wall-clock rollback is detected before the existing effective clock clamps
it. A hold immediately hides retained Graphs and commits semantic invalidation.
While held, current fenced Server responses may be delivered, but cannot be
retained or replayed as fallback. Raw catch-up permits only a new eligible
attempt to retain; it never revives old rows or rewrites their deadlines. Storage
failure stays explicit and blocked. This does not detect an unobserved rollback
across process death or establish backup/installation continuity.

Normal last-owner `close()` first stops admission and joins active work, then
persists any already-detected rollback or route invalidation under the retained local control fence
before releasing ownership. Parallel and repeated closes share the same result.
A failed or uncertain commit fails close and retains the automatic owner; it
cannot be treated as a successful cleanup or safe reopen. Standalone close also
reports that failure and leaves its caller-owned Store and transport to the
caller. Discarding a failed object or forcibly losing the process does not prove
that its in-memory invalidation was persisted. Cleanup does not acquire tokens,
require an available read route, renew deadlines, or retry in the background.

The derived lane has independent LRU bounds:32 results/8MiB per scope and128
results/32MiB globally. `OfflineStoreLimits` may lower these ceilings. Each
encoded record, including timestamp headroom, is at most1MiB with4096 vertices
and16384 edges. Capacity fails without truncation or eviction of outbox/status
history. Existing16/64 active and1/2 concurrent traversal limits remain with
the shared runtime. Migrations start older schemas with an empty derived lane
and preserve mutation bytes, IDs, TTL and receipt evidence.

## Historical explicit Repository surface


Experimental, storage-neutral offline Repository support for
[`lantern_client`](https://pub.dev/packages/lantern_client). It provides a strict
versioned cache/outbox codec, a deterministic non-production in-memory reference
store, latency-compensated Put writes, receipt-reconciled mutations, and
explicit foreground replay.

The initial independent `0.2.0` release under
[#1162](https://github.com/anaregdesign/lantern/issues/1162) used an exact-code
physical Android/iOS matrix and a one-time interactive OAuth publication.
The published `0.3.0` identity CDC bridge is tracked under
[#1314](https://github.com/anaregdesign/lantern/issues/1314) and depends on
hosted `lantern_client 0.3.0`. The receipt-bearing `0.4.0` release uses hosted
`lantern_client ^0.3.3` and was published after the final source, performance,
Android/iPhone, OIDC, and archive gates in
[#1399](https://github.com/anaregdesign/lantern/issues/1399).
The published `0.5.0` contribution Delete release uses hosted
`lantern_client ^0.4.1`; its exact-source, device and publication evidence is in
[#1586](https://github.com/anaregdesign/lantern/issues/1586).
Published `0.6.0` adds the common bound data client and automatic foreground
synchronization, with typed acceptance through parent `lantern_client ^0.5.1`.
Paired-source development checks use an explicit test-only path override. Parent
`0.5.1` is published with verified archive equality
([Release](https://github.com/anaregdesign/lantern/releases/tag/sdks/dart/v0.5.1); #2142), and the 0.6.0 generated
hosted lock selects `0.5.1`. The published parent `0.5.0` tag/archive remains
immutable. Offline 0.6.0 completed independent final-main FULL+MOBILE hosted
qualification, final-source and physical acceptance, protected publication and
published-archive equality ([Release](https://github.com/anaregdesign/lantern/releases/tag/sdks/dart/offline/v0.6.0); #1766).
These proofs retain their own source and scope; no path override qualifies a
new candidate's hosted archive.
The maintained
Flutter example and unpublished SQLite adapter use local path overrides for
development. The private offline OIDC binding requires package-admin
verification before a later release tag.

It is pure Dart and deliberately does **not** bundle SQLite, Flutter,
connectivity, secure storage, state management, scheduling, or encryption. An
application supplies a partitioned transactional `OfflineStore`, owns at-rest
encryption and logout identity policy, and calls `drain` or `resume` explicitly.
The package never persists credentials and never promises delivery while an app
is suspended or killed.

```dart
final repository = OfflineLanternRepository(
  store: InMemoryOfflineStore(),
  remote: LanternClientOfflineRemote(client),
);

final write = await repository.putVertex(
  partitionId: 'signed-in-user',
  input: VertexInput(
    key: 'profile:42',
    value: VertexValue.string('Ada'),
    expiresIn: const Duration(minutes: 30),
  ),
);
final statuses = write.statuses.listen((status) {
  // locallyCommitted -> sending -> confirmed, deadLetter, or expired
});
await repository.probeAndDrain('signed-in-user');
await statuses.cancel();

// This aggregate is durable and can be reconstructed after process restart.
final operation = repository.watchWrite(
  'signed-in-user',
  write.operationId,
);
```

An offline write Future means the local transaction has committed. Watch its
handle for remote confirmation, retry, expiry, dead-letter, or
`outcomeUnknown` status. Unconditional `PutVertex` and `PutEdge` retain their
idempotent replay path. `putVertexIfAbsent`/`putVerticesIfAbsent`,
`deleteVertex`/`deleteVertices`, and `deleteEdge`/`deleteEdges` use bounded
server receipts and retain each exact original Put/Delete result.
`addEdge`/`addEdges` require explicit, distinct nonzero 24-byte contribution
IDs, persist them with receipt evidence, and retain each exact original
effective weight, including signed infinity and semantic NaN if returned by
Lantern. Add inputs remain finite. Capped prefix Delete remains outside the
durable API.

`deleteEdgeContribution`/`deleteEdgeContributions` accept exact
`EdgeContributionRef` values, including a caller-owned nonzero 24-byte ID.
They use a distinct durable intent and receipt result, preserving each original
`existed` boolean, including `false`, after response loss and process restart.
Duplicate references retain their request indexes and execute in per-edge FIFO
order. A plural enqueue commits atomically; each item has its own receipt group.

```dart
final deletion = await repository.deleteEdgeContributions(
  partitionId: 'signed-in-user',
  contributions: [
    EdgeContributionRef(tail: 'alice', head: 'bob', contribId: contributionId),
  ],
);
await repository.probeAndDrain('signed-in-user');
final result = await repository.getWriteStatus(
  'signed-in-user',
  deletion.operationId,
);
```

While a contribution Delete is pending, a cached edge keeps its confirmed
weight with `hasPendingWrites=true`; the repository cannot infer the remaining
weight locally. Receipt confirmation and a contribution Delete CDC event
invalidate that cache. An ordinary server read then fetches the authoritative
remaining edge. Deleting a contribution never becomes a whole-edge Delete.

Per-item handle streams are process-local conveniences. `getWriteStatus` and
`watchWrite` read a content-free durable operation aggregate, preserve mixed
plural progress, and remain reconstructible after a new repository process.
Terminal operation metadata has explicit retention and capacity limits.
Caller-supplied operation IDs and generated record IDs are collision checked
inside the enqueue transaction. Collisions fail with a typed error and never
replace retained work; generated IDs use a bounded retry budget.

Plural writes atomically enqueue every item in one logical local operation
with stable item indexes. Relative TTL is resolved to one absolute instant at
enqueue and is never rebased during replay. Each receipt-bearing item persists
its operation ID, one-item logical receipt group, endpoint NodeID/generation,
policy fingerprint, and exact `itemIndex=0`/`itemCount=1` receipt topology
before its first mutation send.

The legacy explicit repository replay may make a first send without a status
lookup only while durable evidence proves the receipt was never dispatched.
It still checks the current capability, endpoint continuity and ID freshness,
and persists the dispatch marker before calling the mutation RPC. Possibly sent
receipts, including older records without that proof, remain status-first after
an ambiguous response, lease recovery or process restart. If the server clock
shows a provisional ID nearing the five-minute admission limit, replay may replace
that ID and group under a live claim before its first send, but only while the
durable marker proves no send could have begun. The marker becomes
`mayHaveDispatched` before the first mutation RPC; missing markers in older
records mean it may already have been sent and can never authorize rekeying.
The freshness check includes elapsed time since the capability request began,
including response latency; a delayed preparation cannot make an old ID safe.
A retained `CONFIRMED` receipt completes the local aggregate with the exact
original result. A direct complete-call `MutationAcceptance` is mapped to
`OfflineMutationAcceptedUndisclosed`; a known receipt `EFFECT_UNDISCLOSED`
observation reaches the same terminal `acceptedUndisclosed` state. Under the
current lease/generation/auth fences, the transaction removes owned outbox and
pending overlay, invalidates the affected confirmed cache, and stores no effect
or original result. Restart does not queue it again. `drain` counts confirmed
results only; inspect `acceptedUndisclosedCount` or per-item status to observe
these acknowledgements. Partial batches and real failures retain their original
uncertainty contract. Operation codec v3 retains strict v1/v2 migration; cache,
outbox and SQLite table schemas are unchanged by this terminal state.

`NOT_YET_OBSERVED` permits one send only after mutation
support, endpoint continuity, deployment epoch, retention, caps, and policy
fingerprint still match the persisted evidence.
A lookup failure remains retryable and unresolved; `NO_LONGER_PROVABLE`,
changed continuity, exhausted attempts, or local max age becomes terminal
`outcomeUnknown`, never `false`, zero, or success. Receipt dead letters cannot
be generically retried. Token rotation alone does not change endpoint
continuity: rotate credentials, then call `resume` to perform status-first
reconciliation.

CI runs the real-wire receipt matrix against a separate authenticated Server
that persists mutation receipts in [Tarp](https://github.com/anaregdesign/tarp).
The graph-only fixture still exercises Put without receipts.
The receipt endpoint and ephemeral token are required for that CI run; the
three-replica ambiguity case needs three absolute same-source binary inputs:
`LANTERN_DART_RECEIPT_HA_BINARY`, `LANTERN_DART_RECEIPT_HA_FIXTURE`, and
`LANTERN_DART_RECEIPT_HA_PROVISIONER`. Build the provisioner at the repository
root with `go test -c -buildvcs=true -o <absolute-output> ./server/internal/security`.
It is supplied through `-authority-provisioner` so the isolated supervisor needs
no inherited compiler environment. The native fixture independently provisions
the authority and CA-signed workload identities. Clients/proxies pin that CA;
missing TLS material, original identity/profile drift or a mismatch fails closed.
The HA supervisor allocates and retains its listeners; callers provide no
previously probed ports. C keeps its public URL through an opaque TCP frontend.
Its restart joins forwarding connections, requires successful normal Server
shutdown, and resumes the same original member/profile/custody with new owned
public/data backend sockets. The signed authority listener remains its original
independently provisioned endpoint.
The SQLite adapter's separate `--receipt` crash gate proves process-kill recovery
with a file-backed store.

Snapshots written by the earlier experimental Add implementation remain
readable for migration only. Those legacy `OfflineAddEdgeIntent` records are
distinct from the current receipt-backed `OfflineReceiptAddEdgeIntent`.
Opening snapshot schema v1, v2, or v3 converts
every legacy Add item to an inspectable terminal dead letter with diagnostic
`unsupported_add`, without incrementing its attempt count, overlaying it on
reads, or invoking the remote. Schema v4 fails closed on Add. Schema v5 accepts
only the exact terminal `unsupported_add` shape produced by that migration;
every live or noncanonical Add still fails closed. `retryDeadLetter`
rejects a migrated item with
`OfflineUnsupportedOperationException`; applications may inspect it through
their authorization callback and then retain or delete it. Current Add is
admitted only through its separate receipt-bearing API and never upgrades,
replays, or aliases a legacy persisted Add record.

`readVertex`/`readEdge` expose cache-only, cache-first, and server-only policies.
After a checkpoint reset, a bounded resident identity stays Unknown until the
explicit plural recovery batch revalidates it. An ordinary `serverOnly` Get
does not clear this marker or return its unverified response; a pending Put
overlay remains visible. Accepted CDC chunks advance a durable epoch, so an
ordinary Get already in flight cannot publish a late confirmed result.
`watchVertex`/`watchEdge` emit the cache immediately, revalidate once against
Lantern, coalesce identical snapshots, and then follow local store changes.
Snapshots distinguish fresh, stale, missing, expired, and unknown states and
carry `hasPendingWrites` for exact Put overlays.
No stale policy serves a value at or after its Lantern expiration.
Distinct remote reads, queued reads, active watchers, per-partition watchers,
and watcher-owning partitions all have explicit bounds. Queued cancellation
does not consume a remote permit, and lifecycle cancellation closes a watch
without surfacing a cancellation error as application failure. Same-key reads
share one remote flight while retaining per-caller cancellation; the underlying
call is canceled only after its final waiter leaves. Watches subscribe to local
changes before their initial snapshot and reconcile any mutation that arrives
during that handoff.

Replay is never inferred from network type. Call `drain`, `start`, or `resume`
from explicit foreground work, or `probeAndDrain` to require a successful real
Lantern health probe first. Use `listPending`, `listDeadLetters`,
`inspectDeadLetter`, `retryDeadLetter`, and `deleteDeadLetter` for recovery UI;
sensitive intent inspection requires an application authorization callback.
Public read, list, status, watch, enqueue, and replay entry points lazily sweep
expired work transactionally, so TTL expiry and capacity reclamation do not
depend on a network drain. Dead-letter retention begins at the dead-letter
transition rather than at original enqueue. Adapter-owned deadline indexes are
scoped by partition, operation, and entity, so each observation inspects at most
`maxSweepRecordsPerObservation` due records without walking live FIFO entries.

The Repository serializes replay entry points per partition and applies one
repository-wide/per-partition send limit to every entry point. A wrapped online
client's nested retry policy is suppressed. Each `attemptCount` increment is one
completed durable adapter attempt that permits at most one singular RPC; a
credential-provider or cancellation failure can finish before any wire send.
There are no hidden nested transport attempts.
Receipt-less Put replay consumes the online SDK's server-authoritative
`PutOutcome`. `appliedAndLive` confirms only while the resolved expiration is
live before send, at response observation, and at the local commit; a clock
rollback cannot revive an already expired sample. `expired` terminalizes and
invalidates older confirmed cache state. `conditionNotMet` and `superseded`
become inspectable dead letters because the attempted value is not the
authoritative server value. An observed outcome consumes one attempt; local
pre-send expiration consumes none.
Receipt-bearing operations instead retain their original typed result in the
durable operation aggregate. Their outbox codec includes immutable receipt
identity and continuity evidence; confirmed receipt replay invalidates any
possibly stale cache entry rather than claiming the receipt describes current
graph state after later mutations.
`Unauthenticated` sets a durable partition pause without burning an attempt;
the partition auth epoch also cancels same-batch sibling token acquisition
before another send can start.
`drain`, `start`, and `probeAndDrain` then fail with
`OfflineAuthPausedException` without acquiring a token or sending. Rotate the
credential and call `resume` explicitly to clear the pause.
Retry backoff is stored as `nextAttemptAt`; the Repository never owns one Timer
per record and does not sleep between foreground drain invocations.

`OfflineConfig` makes cache freshness, negative-cache TTL, replay attempts and
age, dead-letter/operation retention, lease duration/renewal, read/replay
concurrency, the active partition-runtime cap, queue/watch/status-controller
limits, bounded sweep work, and jitter explicit. Idle partition runtimes are
released, while concurrent unique partitions fail with
`OfflineCapacityException` before the process-local map can exceed that cap.
`OfflineStoreLimits` bounds global and per-partition cache, outbox, and
operation-metadata bytes and record counts, plus per-record lease-owner and
diagnostic-code bytes. Receipt reconciliation requires at least 28 diagnostic
UTF-8 bytes; smaller custom limits fail closed at configuration time. Outbox
admission charges each immutable payload for its full bounded lifecycle
envelope, so claim, retry, and dead-letter metadata cannot make an accepted
snapshot exceed the same configured byte limits.
Confirmed cache and retained terminal operation entries may be evicted under
pressure; live outbox and non-terminal operation records are never discarded
to admit a new write.

`InMemoryOfflineStore` is useful for deterministic tests and examples only; it
does not survive process termination. Production adapters must preserve the
`OfflineStore` transaction, generation, byte-accounting, lease, and canonical
codec contracts. Every changed partition—and every durably mutated partition
such as an LRU-only `touchCache`—must form a complete cache/outbox/operation
graph before commit. Invalid graphs fail atomically with
`OfflineDurableGraphException`, publish no state or change notification, and
must not strand capacity. Cache keys must match their embedded Vertex or Edge,
negative markers must not end before validation, and every retained outbox item
must have a request-index-aligned aggregate status whose lifecycle matches.
Claim/recovery and aggregate status transitions therefore commit together;
`wipePartition` is the explicit barrier that cancels earlier enqueue
obligations in the same transaction.

Adapter packages must invoke `runStoreConformanceSuite` from their own tests and
provide its required `reopen` callback. That callback crosses the adapter's real
close/reopen persistence boundary under identical limits; every accepted
commit must survive it. The suite includes concurrent claimers, lease renew and
release CAS failures, generation barriers, monotone no-gap change delivery,
notification-controller cleanup, LRU-only cache pressure, and atomic
outbox/operation capacity rejection. Configure the adapter's test limits below
the default probe bounds or raise `maxCapacityProbeRecords` and
`maxNotificationControllerProbe` explicitly. `exportSnapshot` and
`InMemoryOfflineStore.fromSnapshot` exist
only for deterministic fresh-process conformance tests; snapshot schema v11
persists operation aggregates, exact dead-letter transition time, durable
auth pause, an independent opaque public CDC cursor, legacy private chunk
progress, the change epoch, and key-only Unknown residents. Migrating legacy
private progress from schemas v1–v7 hides confirmed rows and clears that
progress before public rebootstrap. No private sequence becomes an opaque
cursor. Schema v6 initially has an empty resident queue; schemas v1–v5
initially have empty CDC state. Restore transactionally reconstructs active v1 metadata, recovers
auth pause from v1-v4 durable metadata, quarantines legacy Add records only
from v1-v3, reopens only that exact terminal quarantine in v5–v7, migrates v1-v3
outbox retention metadata conservatively, and fails
closed when cache, outbox, operation, ordinal, generation, lease, or state
relationships contradict each other. A child Dart VM restores canonical bytes,
recovers an expired lease, and proves stable IDs/order/TTL before re-export; this
is a process-neutral codec/state-machine test, not an fsync or OS-kill claim.
Transaction objects are sealed after both commit and rollback. The reference
snapshot is not a persistence adapter. The
checked-in
`tool/performance_probe.dart` records content-free p50/p95/p99, RSS,
enqueue/read/watch/replay/recovery/dispose latency, exact send and
terminal-state counts,
bounded concurrent/outstanding sends, decoded status objects, remaining
claims/leases, controller/watch lifecycle cycles, and snapshot-size evidence
against conservative checked-in bounds. Lease-renewal Timer cleanup is a
blocking Repository test. See the ADR at
`docs/decisions/0002-dart-offline-repository-contract.md`.

## Security

Every operation requires an application-defined non-empty partition ID.
That `partitionId` is only a local persistence namespace: it is never sent on
the Lantern wire and is not a server tenant, identity, or authorization
boundary. Tenant isolation belongs to the application, gateway, credential
scope, and storage/security domain; distinct partition IDs alone do not create
that isolation. `wipePartition` first blocks new partition work, cancels and awaits
owned reads, sends, probes, leases, and watchers, then transactionally removes
cache, outbox, operations, dead letters, and leases while incrementing the
generation. Rotate to another user's credential only after wipe completes;
old-partition intent can therefore never acquire the new token. A mutation the
server already accepted cannot be recalled: wipe guarantees local isolation
and no further sends, not remote rollback. `dispose` similarly completes only
after every repository-owned call, queue, timer, lease, and watcher quiesces.
The package does not receive storage encryption keys and does not emit keys,
values, contribution IDs, tokens, or partition identifiers in diagnostics.

The maintained Flutter example shows cached/pending Put state, explicit
probe/replay, lifecycle cancellation/resume, and authorized dead-letter
controls. It now uses the opt-in sibling `lantern_client_offline_sqlite` adapter
through `sqflite`. Applications own protected storage, any additional encryption,
and backup policy, and must call `wipePartition` before a different user can open
the same application session. The core retains no platform dependencies.

Transaction operations return `FutureOr<T>`; await each operation inside its
transaction callback. Public scoped CDC uses `scopedChangeCursor`,
`applyScopedChangeFrame` and `resetScopedChangeCursor`. Invalidation and an
optional opaque completion cursor commit atomically; an intermediate frame
invalidates immediately and preserves the last completed cursor. Key-bearing
frames advance the durable read epoch. Empty progress commits its opaque cursor
and ordinary Store notification without invalidating reads or renewing retained
evidence. The first accepted frame of a resumed tail still wakes active watches;
steady progress retains the bounded resident-recovery kick and its existing
fairness floors. The Store never interprets Role, Principal,
policy, raw origin progress or cursor contents.

`consumeScopedChanges(partitionId, source: ...)` owns one explicit foreground
subscription per partition. Inject an `OfflineScopedChangeSource` with bounded,
paused public identity frames and plural reads pinned to the same actual node.
Bootstrap holds its registered tail open while revalidating resident keys.
Unknown markers complete only with epoch-checked plural-read commits; racing
invalidations cannot restore old data. EOF, malformed frames, retention or
policy gaps hide confirmed rows as durable Unknown and permit one fresh
bootstrap per invocation. Authorization hides cache; ordinary availability loss
advances the read epoch while preserving eligible history within original TTL.
Both stop this explicit consumer without automatic reconnect. Pending outbox writes and immutable receipt
dispatch evidence survive. Account logout and dispose cancel owned stream/read
work; no background subscription starts at construction.

The maintained [Offline adapter](https://github.com/anaregdesign/lantern/blob/main/sdks/dart/offline/lib/src/scoped_change_source.dart)
wraps the parent's public `LanternChangeSource`; the example now reexports it.
It requires an explicitly certified actual responder and full binding: an ordinary
load-balancing endpoint is unsupported for resident revalidation. An endpoint
label grants no access or proof of affinity. Credentials remain application-owned and are acquired at RPC
time; the Server validates policy-bound, encrypted cursors. No status/peer RPC,
fake origin vector, dynamic API probe or offline runtime path dependency is
used. This composition needs a parent SDK release containing WatchChanges;
hosted archive resolution is a separate release gate. The `0.6.0` release
retains paired-source checks independently of its hosted parent archive
qualification; later candidates must qualify their own archives.

```dart
// Application composition; online/offline release versions must expose these APIs.
final source = LanternScopedChangeSource(
  source: LanternChangeSource(
    route: LanternSingleResponderRoute.certified(
      client: pinnedClient,
      responderId: deploymentResponderId,
      isCurrent: routeIsCurrent,
    ),
    binding: sessionBinding,
    currentBinding: currentVerifiedBinding,
  ),
);
final cancellation = LanternCancellationToken();
await repository.consumeScopedChanges(
  partitionId, source: source, cancellation: cancellation,
);
```

Adapters run `runScopedChangeStoreConformanceSuite` across their real persistence
boundary. Memory snapshots add independent opaque state in schema 8; SQLite
schema 9 keeps one indexed BLOB cursor per partition. Legacy origin cursors do
not establish scoped freshness. Migration/rebootstrap hides old confirmed rows
as Unknown, preserves outbox records and requires authorized plural reads.
The `OfflineIdentitySource` port and `changeCursor`/`applyChangeChunk` APIs
remain available for application-supplied identity sources, stored data
migration, and adapter conformance. Use `LanternScopedChangeSource` to consume
the Server's public CDC.

Cancel foreground work on account/lifecycle transitions. Already delivered
plaintext cannot be recalled while a device is offline; the application owns
protected storage, encryption and identity-bound partition wipe. Local TTL
continues to expire cache records; public mutation CDC does not promise every
natural TTL expiry event.

The `0.3.0` CDC bridge requires hosted `lantern_client 0.3.0` with
`subscribeIdentity`; the published `0.4.0` receipt release requires hosted
`lantern_client ^0.3.3` for receipt APIs and single-attempt receipt-less
Add. Published `0.5.0` requires hosted `lantern_client ^0.4.1` for targeted
contribution Delete. Published `0.6.0` requires parent `^0.5.1` for typed
acceptance/status and opaque public CDC composition. A separately published
parent API is required; local path testing is not proof of hosted availability. Earlier published versions
retain their original parent constraints.


For paired-source development, run
`python3 -B tool/paired_source_gate.py -- dart test` (and likewise `dart analyze`
or `dart doc`). It enforces the separately generated source lockfile, checks the
parent version, and restores the hosted lockfile and temporary override on exit.
It provides no hosted archive, publication or physical-device qualification.
