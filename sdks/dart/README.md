# lantern_client

Official pure-Dart package for [Lantern](https://github.com/anaregdesign/lantern),
a graph key-vertex store that persists vertices and edges in
[Tarp](https://github.com/anaregdesign/tarp) and supports per-item TTLs.

The package includes exact vertex values, strict TTL handling, bounded core
CRUD, and the reusable transport foundation used by later query and traversal
facades. Generated RPC request/response types remain private.

## Scope

- Android and iOS are the first-class production targets.
- Dart VM is supported for tests and command-line integration tooling.
- This is a pure Dart package: it has no Flutter runtime dependency, plugin
  declaration, platform channel, or native implementation.
- Flutter Web and desktop support are not guaranteed by v0.1.

The public import is:

```dart
import 'package:lantern_client/lantern_client.dart';

final endpoint = Uri.parse('https://lantern.example.com');
final LanternDataClient client = DirectLanternDataClient(
  LanternClient.connect(endpoint, tokenProvider: () => issued.credential),
  binding: LanternSessionBinding.native(issued.session,
    securityDomain: 'my-dataset'),
);
final reply = await client.putVertex(VertexInput(
  key: 'user:42', value: VertexValue.string('alice'),
  expiresIn: const Duration(minutes: 30),
));
final snapshot = await client.getVertex('user:42');
await client.close();
```


`issued` is the verified native login result described below. Other auth/no-auth
applications supply an explicit `LanternSessionBinding.application` and certify
that its endpoint, dataset, account and authority lifetime match their transport.
The SDK never infers identity from an opaque token. UID is metadata; adding it
does not change the existing native account's storage identity.

The maintained [Flutter app](https://github.com/anaregdesign/lantern/blob/main/sdks/dart/example/README.md#common-data-ownership-and-migration)
uses one consumer with Direct, Memory, SQLite and durable-outbox without read
cache. The optional packages own persistence and automatic foreground delivery;
this parent package keeps its platform/storage dependency boundary.

Ordinary application CRUD and traversal use the bound `LanternDataClient`.
Write Futures complete with `MutationKnownEffect<T>` or
`MutationAcceptedUndisclosed<T>` only after known Server handling. The reply
preserves the original Put outcome even if its TTL expires before observation;
reads expire independently. Already-expired Put input is rejected before RPC.
Plural `MutationBatchReply<T>.items` retains every request position, including
duplicate and false Delete results and mixed undisclosed chunks. A
`MutationBatchException<T>` retains handled, failed, unknown, notAttempted and
stillPending positions. A failed dispatched chunk is uncertain; its unsent
suffix is explicit. Direct never automatically replays a mutation.

Reads distinguish present, confirmed Missing, Expired and typed Unknown.
`cacheOnly` performs no token/RPC and is Unknown in Direct; `serverOnly` has no
cache/overlay fallback. Snapshots separate confirmed evidence, pending metadata
and local view. Direct has no reusable confirmed-read or traversal cache.
Typed `illuminate` keeps all existing families/defaults/weightings and absolute
source TTLs. `LanternTraversalQuery` shares the normalized canonical encoder
with the wire path; derived Graphs never hydrate exact CRUD state.

`watchVertex(s)`, `watchEdge(s)` and `watchIlluminate` share matching active
queries, emit initial Unknown and metadata transitions, and periodically refetch
(default 30 seconds). Paused subscriptions keep at most eight events; overflow
emits `observationLost` and revalidates on resume. Last unsubscribe releases its
read/timer ownership. Auth/policy denial pauses that registration rather than
activating another polling path. `strictLive` is typed unsupported in Direct,
including traversal: current public CDC lacks a complete hidden/pruned input
and TTL dependency certificate.

`LanternChangeSource` is the maintained public identity-CDC bridge for adapters.
It takes the full verified `LanternSessionBinding`, a current-binding callback,
and `LanternSingleResponderRoute.certified`. The deployment must guarantee that
the exact client, tail and recovery reads reach one actual responder; neither a
URL nor a responder label establishes affinity. The certificate's `isCurrent`
callback must become false before that route changes. Token acquisition, frames,
reads and publication recheck authority and route continuity.

Offline adapters can use the same route for polling-only Traversal retention.
The optional `continuesRetainedResponder` callback is an application-owned,
synchronous assertion of actual responder continuity across owner lifetimes.
An equal ID or URL alone cannot supply it; all retained-result authority, epoch,
clock and deadline fences still apply. Direct itself retains no result cache.

`source.open(bootstrap: true, cancellation: token)` returns one
`LanternChangeSession` with identity-only `frames`, request-aligned plural reads
and joined `close`. Frames outside the literal prefix (including either Edge
endpoint), value projections and stale authority fail closed. Closing the session
does not close its shared transport. This parent primitive has no reconnect loop
or reusable cache; the optional Offline package composes it into its owned runtime.

Advanced `client.mutations.submit` returns a memory admission ticket separately
from Server completion. `reobserve`, `getStatus`, and `watchStatus` never submit. Submit may request a
bounded live ticket completion observer through `MutationOptions.wait`.
A waiter timeout/cancellation after admission detaches only that observer.
Pending status records and detached waiter errors retain explicit monotone
`neverDispatched`/`mayHaveDispatched` certainty; stillPending alone never proves
nonexecution. Retained failures preserve typed codes with bounded sanitized
metadata. Capacity preflight rejects aggregate item/byte amplification before
protobuf payload copies and preserves previously admitted work.
Fresh structured operation IDs use a five-minute admission window and 30-second
future skew; retained collisions and aged/evicted reuse fail without dispatch.
The effective clock has an in-memory high-water mark. The Direct history caps
are 128 operations, 65,536 items and 32 MiB reservation bytes; history remains
pinned through the admission window. Active send/read lanes default to 2/4 with
32 queued items each, 64 observation subscribers and 128 completion waiters.
Traversal responses are capped at 4,096 vertices/16,384 edges/1 MiB encoded
payload with 16 active traversal identities and one concurrent traversal per
scope. Over-limit results fail as typed capacity without truncation. Capacity fails explicitly.
Dependency groups admit at most 64 nodes/256 arcs within configured session
caps, reject explicit plus same-identity FIFO cycles atomically, and dispatch
only after the requested prerequisite evidence. They are not Server transactions.
Close cancels and joins this lifetime's networking/observations.

Qualified coordination adapters import `lantern_client_adapter.dart` for the
parent-owned exact no-retry attempt seam. `IndexedMutationIntent.normalizedRequest`
exposes immutable public inputs with absolute TTLs and fixed Add contribution IDs;
store codecs need neither private generated classes nor duplicated wire logic.
The synchronous `beforeDispatch` and `beforePublication` hooks let the qualified
owner fence lifetime/account/authority after token acquisition and before result
publication. Direct rechecks bound authority and frozen expiry at that final
send boundary. A late authority failure retains possible dispatch and earlier
indexed replies; entity expiry after an eligible send preserves the Server reply.
`OperationIdPolicy` supplies the same bounded freshness/retention rules to later
profiles. These seams do not introduce offline storage or receipt preparation.

## Explicit low-level wire primitives

`LanternClient` remains available for receipt diagnostics, scans, auth and other
explicit wire operations. The following historical primitive return contracts
apply to it; they do not implement `LanternDataClient`.

`VertexValue` has named factories for every wire oneof kind; bare Dart numbers
are never guessed into a Protobuf numeric kind. `VertexValue.nil()` and
`VertexValue.unset()` remain distinct. `VertexInput` and `EdgeInput` omit wire
expiration when both expiration fields are absent, which means permanent
storage. `expiresIn` must be positive, is mutually exclusive with `expiresAt`,
and is converted to one absolute UTC instant from the client's clock before
chunking. After every chunk succeeds, the same clock is sampled once before
the plural call returns;
`appliedAndLive` is downgraded to `expired` when that absolute expiration is
already past locally. Bounded server outcomes remain authoritative otherwise,
so `conditionNotMet` and `superseded` are never reclassified. Device-clock skew
therefore affects relative TTLs and can only make the client more conservative.

Plural CRUD calls use 1,000-item chunks by default and reject logical batches
above 65,536 items. A later chunk failure throws `BatchException` with the
input-prefix length whose responses were fully observed and validated; despite
the existing `committed` field name, this is not an `appliedAndLive` count.
`addEdge(s)` accumulates weight. An optional exact 24-byte `contribId`
deduplicates a contribution only while it remains live; it cannot recover
the original effective weight after a Delete or expiry. `putEdge(s)`
overwrites weight and expiration idempotently.

For `putVerticesIfAbsent`, that count covers only prior chunks whose responses
were observed. The failed chunk may already have committed; its original
per-item outcomes are unknown, and replay performs a new condition evaluation
that may return `conditionNotMet`. Reconcile server state before retrying it.

Every singular Put resolves to a typed `PutOutcome`; plural Vertex and Edge
Puts both resolve to immutable, request-index-aligned result Lists. The server
clock decides `appliedAndLive`, `expired`, `conditionNotMet`, or `superseded`
at application time. An unconditional born-expired Put removes a prior live
item and reports `expired`; `putVertexIfAbsent` checks an existing live value
first and reports `conditionNotMet` without overwriting it. Unknown,
unspecified, or length-misaligned wire outcomes fail closed as
`LanternInternalException`.

## Native Google and Apple sessions (current source)

The pure-Dart facade supports the Server's OIDC/current-v2 native profile.
Provider plugins and secure storage belong to the app. The maintained
[Flutter example](example/README.md#native-google-and-apple-login) owns both;
the SDK adds no Flutter, Keychain or Android Keystore dependency. These source
APIs do not assert publication or real-provider/device qualification.

```dart
final endpoint = Uri.parse('https://lantern.example.com');
final bootstrap = LanternClient.connect(endpoint);
final attempt = await bootstrap.beginNativeLogin(
  issuer: 'https://accounts.google.com',
  clientProfileId: 'google_mobile',
);
// App-owned adapter calls the registered plugin using attempt.configuration.
final providerInput = await appProviders.authenticate(attempt.configuration);
final issued = await bootstrap.completeNativeLogin(attempt, providerInput);
await bootstrap.close();
final client = LanternClient.connect(
  endpoint,
  tokenProvider: () => issued.credential,
);
final current = await client.getNativeSession();
```

Only an existing exact `(issuer, subject)` Principal can sign in. The session
has fixed eight-hour expiry and is subject to current Role Allows, default refusal,
suspension, issuer configuration and revocation checks on ordinary RPCs. `authTime == null`
means unknown; successful login never fabricates recent authentication.
`GoogleNativeCredential` and `AppleNativeCredential` carry provider inputs only
to Complete; never put a provider ID token into `TokenProvider`.

Begin/Complete suppress any old TokenProvider. Every native call is a single
transport attempt, respects cancellation/deadline, and redacts server error
metadata. A lost completion response can leave an undisclosed fixed-expiry
session. Start a new login; do not replay the old attempt or Apple code.

For logout, call `prepareNativeLogout()`, durably retain `review.toBytes()` in
app-owned storage, then call `applyNativeLogout(review)`. If the result is
uncertain, retain that exact review and call `getNativeLogoutStatus(review)`
under a later session for the same Principal. It is a status read, not a replay
queue. Local account teardown is independent of a confirmed Server outcome.
Close/cancel the old client before switching accounts, partition cache/outbox
by exact account and endpoint, and preserve possibly dispatched mutations for
their original status-first recovery. See the
[Server contract](https://github.com/anaregdesign/lantern/blob/main/docs/native-login-sessions.md) for provider limitations.

## Mobile retries and additive safety (current source)

Retries are opt-in and bounded. The default `RetryPolicy()` makes three total
attempts, uses full-jitter exponential backoff from 100 ms with a 2 second
per-delay cap, and retries `unavailable` only. One absolute deadline and one
cancellation token cover both attempts and backoff. There is no connectivity
preflight, endpoint discovery, or background execution guarantee.

```dart
final client = LanternClient.connect(
  Uri.parse('https://lantern.example.com'),
  retryPolicy: const RetryPolicy(),
  idempotentAdds: true,
);
```

Reads and unconditional Put calls may retry. Plain Add (singular, plural,
or decaying), Put-if-absent, Delete, capped prefix Delete, streams, and unknown
operations are never automatically replayed; a lost Add response leaves its
original result ambiguous even if it committed. `idempotentAdds: true` fills
missing IDs with the canonical 24-byte format once per in-memory logical call
for live deduplication; caller-supplied IDs always win. For a failed plural
Add chunk, only earlier chunks with observed responses count toward
`BatchException.committed`.

Set `LanternCallOptions(retry: false)` when a higher-level durable coordinator
owns retry accounting. Each RPC is then attempted at most once while retaining
the client's deadline, cancellation, token-provider, and typed failure behavior.
A chunked plural logical call may still issue multiple RPCs.

Automatic IDs do not turn two application calls into one operation and do not
survive process restart. This package does not implement an offline queue. A
contribution ID deduplicates only while the server retains that contribution.

**Hosted 0.3.1 retry caveat (#1471):** Published
`lantern_client 0.3.1` has the bug: with `retryPolicy` configured, a
receipt-less Add carrying IDs (including `idempotentAdds` IDs) is eligible for
automatic retry. An intervening Delete or expiry can erase dedup evidence, so
the retried Add may execute again with a different result. Do not rely on
`idempotentAdds` plus automatic retry to recover the original Add result;
upgrade to hosted `lantern_client 0.3.2` for single-attempt plain Add, or use
receipt-backed Add/status on a certified endpoint to recover the original
result after response loss. The 0.3.1 archive remains unsafe for this case.

The hosted `lantern_client_offline` 0.3.0 outbox admits Put only. Merged
offline 0.4.0 source separately implements receipt-backed conditional Vertex
Put, exact Vertex/Edge Delete, and explicit-ContribID Edge Add; it is not a
published or qualified receipt release. Final #1399 performance, archive,
and physical evidence remain open (#1449's generic capture is not device
evidence). The opt-in online APIs described below are hosted in
`lantern_client 0.3.3` on pub.dev; its published archive passed exact-content
verification. Offline 0.4.0 source declares `lantern_client: ^0.3.3`;
before its publication, resolve the offline candidate archive against
that hosted parent outside the checkout and without a path override.

`addDecayingEdge` expands a geometric curve into at most 16 staggered-TTL
contributions whose initial live sum is exact. With `idempotentAdds` enabled,
its contribution IDs are stamped for live deduplication; the plain decaying
call is not automatically retried, and IDs cannot recover an original result
after Delete or expiry.


## Targeted contribution Delete

The 0.4.1 candidate adds `deleteEdgeContribution(s)` and
`deleteEdgeContribution(s)WithReceipt`. Persist the nonzero 24-byte caller-owned
`EdgeInput.contribId` before Add and construct `EdgeContributionRef` from the
same `(tail, head, contribId)`. Plain plural Delete returns immutable
`DeleteEdgeContributionsResult.existed` observations aligned with every input,
including duplicate/missing/expired IDs, and a matching `deleted` count. A failed
chunk is ambiguous; `BatchException.committed` counts only fully observed input
positions and plain Delete is never automatically retried.

Other Add rows and any Put base survive targeted Delete. Removal has the
[D4 boundary](https://github.com/anaregdesign/lantern/blob/main/docs/replication.md),
not an eternal tombstone, and folded graph-only backups do not recover old
contribution identities. Receipt-bearing calls use one atomic unchunked request
and return `ReceiptEdgeContributionDeleteResult`; status exposes a distinct
`EdgeContributionDeleteReceipt` preserving original `false` and `true` results.
Persist the exact target and context before send. A lost response requires
read-only status reconciliation; `notYetObserved` and `noLongerProvable` never
permit a blind retry on another endpoint.

Identity CDC operation `deleteEdgeContribution` names only its affected edge
pair. Invalidate and re-fetch that Edge; do not interpret it as whole-edge Delete.
Natural TTL expiry does not synthesize a CDC event. Existing offline outboxes
leave this family unsupported and fail closed; their codec/intent and release
are separately scoped. The [release procedure](https://github.com/anaregdesign/lantern/blob/main/sdks/dart/example/contribution-delete-release.md)
requires one frozen revision on signed physical Android and iPhone before the
independent parent tag and hosted archive verification.

## Bounded online mutation receipts

Receipt-bearing Vertex Put, exact Vertex Delete, Edge Delete, and
contribution-keyed Edge Add are explicit APIs alongside the existing
receipt-less methods. Plain Add now reports ambiguous transport failures
without replay, while receipt-bearing mutation retries validate endpoint
continuity. Receipt-bearing Add requires a distinct explicit,
nonzero 24-byte contribution ID for every item and returns the exact original
effective weight. Finite Add inputs can accumulate to signed infinity, which
remains an authoritative result. A retained NaN is likewise returned as
semantic Dart NaN; NaN payload-bit identity is not portable across binary64
and ProtoJSON. The online package does not persist receipt state.

Fetch capability from the target endpoint, mint one immutable context, persist
its mutation kind plus exact operation/group/endpoint bytes if recovery must
survive process death, and use that same context for the mutation:

```dart
final capability = await client.getReceiptCapability();
if (capability case ReceiptCapabilityEnabled(
  supportedMutations: final supported,
)) {
  if (!supported.contains(ReceiptMutationKind.vertexPut) ||
      !supported.contains(ReceiptMutationKind.vertexDelete)) {
    throw StateError('endpoint does not support Vertex receipts');
  }
  final putContext = client.mintReceiptContext(
    capability: capability,
    mutation: ReceiptMutationKind.vertexPut,
    itemCount: 1,
  );
  final put = await client.putVertexWithReceipt(
    VertexInput(key: 'user:42', value: VertexValue.string('alice')),
    context: putContext,
    ifAbsent: true,
  );
  print('put outcome: ${put.outcome}');

  final deleteContext = client.mintReceiptContext(
    capability: capability,
    mutation: ReceiptMutationKind.vertexDelete,
    itemCount: 1,
  );
  try {
    final result = await client.deleteVertexWithReceipt(
      'user:42',
      context: deleteContext,
    );
    print('existed: ${result.existed}');
  } on ReceiptReconciliationException catch (error) {
    final status = await client.getReceiptStatus(
      error.context.operationIds.single,
    );
    switch (status.state) {
      case ReceiptStatusState.confirmed:
        final receipt = status.receipt! as VertexDeleteReceipt;
        print('original existed: ${receipt.existed}');
      case ReceiptStatusState.notYetObserved:
        print('not observed; execution remains uncertain');
      case ReceiptStatusState.noLongerProvable:
        print('receipt evidence is no longer available');
    }
  }
}
```

Operation IDs encode the enabled deployment epoch and a server-time-based
issuance timestamp; operation and logical-call entropy comes from
cryptographically secure platform randomness by default. The clock and random
source are injectable for deterministic tests. Constructors validate exact
byte lengths, nonzero identity components, one shared epoch, unique operation
IDs, mutation-family capability, and request-index alignment before network
I/O. Vertex Put supports the same `ifAbsent` intent as its receipt-less
counterpart and returns immutable per-item `PutOutcome` values; receipt-bearing
Vertex Delete preserves an explicit result for every request index, including
`false`. Receipt-bearing Edge Add preserves every request-index-aligned
effective weight, including a born-expired `0`, and rejects missing, duplicate,
zero, or wrong-sized contribution IDs before network I/O.

With `RetryPolicy` configured, a response-loss retry reuses the exact context
only after a read-only capability check confirms the same deployment epoch,
node ID, endpoint generation, and mutation-family support. The retry request
echoes that marker, so a load balancer cannot silently move the replay to
another endpoint. Bearer-token rotation is independent of continuity. Disabled
capability, removed family support, changed continuity, an exhausted ambiguous
attempt, or an untrusted response throws `ReceiptReconciliationException` with
the exact context for status lookup. Confirmed status exposes a sealed
`MutationReceipt` as `VertexPutReceipt`, `VertexDeleteReceipt`, or
`EdgeDeleteReceipt`, or `EdgeAddReceipt`. `notYetObserved` is not proof of
non-execution, and
`noLongerProvable` forbids automatic mutation replay.

## Cursor-paged mobile lists

`scanVertices`, `scanVertexKeys`, and `scanEdges` fetch exactly one bounded
unary page. Each `Page<T>` keeps the item list immutable and exposes an opaque
`ScanCursor?`; `null` unambiguously means end of range. Vertex and keys scans
default to ascending order and support explicit descending order. Edge scans
follow the wire's ascending `(tail, head)` order.

```dart
final subscription = client
    .scanVertexKeysAll(prefix: 'feed:', limit: 100)
    .listen((page) {
      // Append only this page to the visible ListView model.
      visibleKeys.addAll(page.items);
    });

// A screen should release its active page request when disposed.
await subscription.cancel();
```

The `*All` helpers remain page streams: they preserve page boundaries, fetch
at most one page at a time, stop fetching while paused, and propagate stream
cancellation to an active RPC. They preserve the caller's per-RPC options,
including an explicit opt-out from the default timeout, and reject a repeated
continuation cursor. Prefer `scanVertexKeys` when values are not
needed; it avoids transferring and decoding vertex payloads. Smaller pages
reduce peak memory and cancellation latency, while larger pages reduce RPC
overhead and may use more mobile data before a screen can render or stop.

Prefix count and Delete operations are separate unary calls. Vertex Delete
requires a non-empty prefix, edge Delete requires at least one of tail/head
prefix, and `dryRun` previews the server-bounded count. A positive `limit`
caps one call only. The SDK never retries or silently loops prefix Delete.

## Search, discovery, and traversal

The [canonical SearchVertices contract](https://github.com/anaregdesign/lantern/blob/main/docs/search.md)
is authoritative
for document projection, Unicode analysis, relative BM25 scoring, TTL
consistency, budgets, typed reasons, endpoint-sticky cursors, and HA. The
maintained [Flutter example](https://github.com/anaregdesign/lantern/blob/main/sdks/dart/example/lib/main.dart)
compiles both one-shot and incremental flows, including capability discovery,
phrase/typo options, pagination, disabled handling, and cancellation.

`searchVertices` exposes prefix scope, limit, any/all/min-should-match modes,
phrase matching, fuzziness, and prefix-term expansion. Nullable relevance
fields preserve the distinction between omitted server defaults and explicit
values. `SearchMatchMode.minShouldMatch` accepts a null/zero
`minShouldMatch` as the server-threshold sentinel. Non-zero thresholds under
another mode and phrase combined with an explicit mode/fuzziness/prefix terms
fail locally before transport. A server with search disabled returns the `SearchDisabled` result,
which lets UI code render a calm unavailable state without classifying an
exception. Only the typed `SearchErrorReason.searchDisabled` detail maps to
that result; missing positional postings remain a
`LanternFailedPreconditionException` with
`SearchErrorReason.searchPositionsDisabled`, so phrase capability failures are
never mistaken for a disabled index. `getServerStatus().search` exposes the
endpoint's positions flag, defaults, limits, implementation versions, and HA
configuration fingerprint.
`LanternResourceExhaustedException.searchReason` distinguishes work-budget
exhaustion from admission saturation, while `searchWorkKind` identifies the
exhausted counter. Cancellation, deadline, and work-budget failures are
terminal for that attempt; retry unchanged only for admission saturation with
jittered backoff, and issue only the newest input in incremental UI flows.

`searchVerticesPage` returns one immutable, endpoint-sticky ranked page with
`nextCursor`, `effectiveLimit`, `truncated`, and `continuationLimited`. Repeat
the same `SearchOptions` with that cursor. Expired or evicted sessions throw a
typed `LanternAbortedException` with `SearchErrorReason.searchCursorStale`;
tamper or request/config/endpoint mismatch is a
`LanternInvalidArgumentException` with `searchCursorInvalid`. Restart from page
one explicitly. `searchVerticesStream` follows pages lazily, aborts an active
page request when its subscription is canceled, and rejects a repeated
continuation cursor. A bounded tail throws
`LanternSearchContinuationLimitedException` after the final retained hit.

`SearchProjection.keyScore` is the lightweight default.
`SearchProjection.fullVertex` includes the exact value/TTL snapshot selected
with ranking and avoids a racy follow-up read.

```dart
final result = await client.searchVertices(
  'quiet cafe',
  searchOptions: const SearchOptions(
    prefix: 'place:',
    matchMode: SearchMatchMode.all,
  ),
);
switch (result) {
  case SearchEnabled(:final hits):
    showHits(hits);
  case SearchDisabled():
    showSearchUnavailable();
}

await for (final hit in client.searchVerticesStream(
  'quiet cafe',
  searchOptions: const SearchOptions(
    limit: 50,
    prefix: 'place:',
    projection: SearchProjection.fullVertex,
  ),
)) {
  showHit(hit.key, hit.vertex);
}
```

For search-as-you-type, create one screen-owned `IncrementalSearch`, listen to
its core-Dart `updates` stream, call `search` for each edit, and `dispose` it
with the screen. It debounces input, cancels superseded calls, drops stale
successes and errors by epoch, and emits an explicit idle state for cleared or
too-short input. It has no Flutter or state-management dependency.

`illuminate` requires exactly one sealed traversal family:

- `BfsOptions` requires positive `step` and `fanOut`.
- `PprOptions(topN: 0)` uses the configured server traversal result limit.
- `LocalCommunityOptions(maxSize: 0)` lets the sweep choose its natural size.

Nullable restart probability and epsilon preserve the server defaults;
explicit values are validated locally. Shared `TraversalWeighting` and
`vertexPrefix` apply to every family. The returned immutable `Graph` indexes
vertices by key and stores complete `Edge` objects by tail/head, including
expiration. `edgeWeights` is a derived compatibility view and never replaces
the TTL-bearing data.

`topVerticesByDegree` provides prefix-scoped cold-start ranking for out, in,
or both directions. `getServerStatus` and `getReplicationStatus` each fetch
one immutable snapshot; the SDK never starts status polling implicitly.

`LanternClient.connect` requires HTTPS by default; pass `allowInsecure: true`
only for local development. Supply a short-lived `tokenProvider` for
application calls. `ping()` uses the auth-exempt gRPC Health-v1 Connect+JSON
endpoint and throws
`LanternHealthStatusException` when the server is not serving. Generated
request/response types and the raw Connect client remain under `lib/src/gen`.

`subscribeIdentity(bootstrap: true)` exposes an identity-only CDC checkpoint
followed by exact Vertex/Edge key chunks. Each chunk has an origin-local
sequence, operation category, HLC, index, and final marker; no graph value,
weight, or contribution ID is exposed. Persist invalidation before advancing
the origin cursor on the final chunk. The checkpoint stores the **last**
committed sequence, while `IdentityNextCursor.fromLastApplied` converts a
durable last-applied vector into the **next** sequence expected by a resumed
stream. `failedPrecondition` means the retained tail has a gap and requires a
new checkpoint plus resident-key revalidation. The stream is scoped to one
deployment-wide graph; it does not provide tenant filtering or automatic
offline persistence. The default unary timeout is disabled for this long-lived
stream, but an explicit `LanternCallOptions(timeout: ...)` still applies.

```dart
final tail = client.subscribeIdentity(bootstrap: true);
await for (final frame in tail) {
  switch (frame) {
    case IdentityCheckpointFrame(:final lastSequences):
      // Durably mark resident keys Unknown and save lastSequences.
    case IdentityChunkFrame(:final vertexKeys, :final edgeKeys, :final isLast):
      // Durably invalidate these exact identities; advance on isLast.
  }
}
```

```dart
await client.ping();
// Cancel screen-owned calls with LanternCallOptions(cancellation: token).
await client.close();
```

## Generate wire code

From the repository root, run:

```bash
sdks/dart/scripts/codegen.sh
```

The script generates from the canonical root `proto/` workspace with these
immutable pins:

- `buf.build/protocolbuffers/dart:v22.5.0`
- `buf.build/connectrpc/dart:v1.0.0`

The committed `pubspec.lock` resolves the accepted runtime set exactly to
`connectrpc 1.0.0`, `protobuf 4.2.0`, and `fixnum 1.1.1` for reproducible CI.
Published dependency constraints allow compatible Connect 1.x and Protobuf
4.x releases so applications can resolve a shared dependency graph; the
Protobuf `<5.0.0` ceiling is required by Connect-Dart 1.x.

The supported toolchain policy is recorded in
[ADR 0001](https://github.com/anaregdesign/lantern/blob/main/docs/decisions/0001-dart-mobile-transport.md):
CI tests the package's Dart 3.11 floor and the pinned current Flutter/Dart pair.
Generator/runtime compatibility pins move together through reviewed PRs.

Generated files are committed under `lib/src/gen` and must never be edited by
hand. The script removes only that directory before regeneration; it never
uses root `buf generate --clean`.

## Package checks

```bash
cd sdks/dart
dart pub get --enforce-lockfile
dart format --output=none --set-exit-if-changed \
  lib/lantern_client.dart lib/src/*.dart test
dart analyze lib test
dart test
dart doc --validate-links
dart pub publish --dry-run
```

See [ADR 0001](https://github.com/anaregdesign/lantern/blob/main/docs/decisions/0001-dart-mobile-transport.md)
for the transport decision, supported toolchain evidence, and gRPC fallback
triggers.

The maintained [Flutter example](https://github.com/anaregdesign/lantern/tree/main/sdks/dart/example)
demonstrates runtime token refresh,
secure endpoint configuration, app/screen lifecycle ownership, bounded paging,
incremental search, traversal, typed failure states, and the physical-device
smoke checklist. The full app is a repository integration fixture rather than
part of the `lantern_client` publish archive because it also exercises the
separate offline child by path. The archive retains a standalone online
example while remaining dependency-closed. The core SDK has no implicit offline
cache or background-delivery promise. The accepted
[offline Repository and package contract](https://github.com/anaregdesign/lantern/blob/main/docs/decisions/0002-dart-offline-repository-contract.md)
defines the official opt-in `lantern_client_offline` direction: a
storage-adapter-driven cache/outbox engine that remains separate from this
online package and excludes ambiguous mutations from generic replay.


### Conditional connections

`createEdges` / `createEdge` require live, readable endpoints and an explicit
directed `edge.create` Role pair. The aligned `CreateEdgeOutcome` is
`createdAndLive`, `edgeExists`, `endpointNotLive`, or `expired`; no existing
weight/TTL is returned or overwritten. Add, Put and Delete remain independent.
Normal Create never automatically retries an uncertain response.

`createEdgesWithReceipt` / `createEdgeWithReceipt` use one atomic persisted
`ReceiptContext` with `ReceiptMutationKind.edgeCreate`. Relative TTL uses each
original operation ID's issuance time; status preserves `EdgeCreateReceipt`.
Keep original IDs/inputs for reconciliation. HA rejects this new family pending
a cluster-wide conditional-creation guarantee.

### Explicit registration and personal data

`await client.getCurrentUserId()` reads the authenticated Principal's immutable
Server-assigned ID without a data/admin Role. `null` means an authenticated UID-less
legacy or machine Principal; missing authentication is an error. The read makes
one attempt with the current TokenProvider credential and never returns a cached
prior account's ID. `NativeSession.userId` carries the same installed value after
ordinary login or session restoration. See the [shared client contract](https://github.com/anaregdesign/lantern/blob/main/docs/native-user-registration.md#client-use-and-installation-boundary).


For an operator-enabled native profile, call `beginNativeRegistration`, pass its
configuration to the application-owned Google/Apple plugin, and call
`prepareNativeRegistration`. Persist `prepared.review.toBytes()` **before**
`applyNativeRegistration(prepared)`. Keep the proof and provider inputs in memory
only. The returned `sessionCredential`, when present, uses the existing
`TokenProvider` and app-owned secure storage.

`NativeSession.userId` and `personalPrefix` come from the installed Principal.
They are available in login/registration session results and `getNativeSession()`
after restoration. They are null for UID-less legacy users. Use, for example,
`${session.personalPrefix}profile:name` as a logical data key; do not add `data:`.
The OIDC `principal.subject` is a separate identifier. Returned metadata does not
replace current server authorization.

After uncertain registration, retain the original review and authenticate the
same account with `beginNativeRegistration(recoveryReview: original, ...)`.
Prepare the recovery proof and call `getNativeRegistrationStatus`; it never
replays registration or recovers a raw session. Unknown remains unresolved;
confirmed registration without a session requires ordinary sign-in. See
[`docs/native-user-registration.md`](https://github.com/anaregdesign/lantern/blob/main/docs/native-user-registration.md).
