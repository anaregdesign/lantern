# Changelog

## 0.6.1

- Raise the minimum supported `lantern_client` version to `0.5.2` to match
  the parent SDK used for paired-source validation.
- Remove `LanternClientIdentitySource`. Use `LanternScopedChangeSource` with
  the parent's `LanternChangeSource` for public CDC.

## 0.6.0

- Allow legacy receipt replay to make its first send without an absence-status
  lookup when durable evidence proves it was never dispatched. Keep capability,
  endpoint and freshness checks, persist the dispatch marker before the RPC,
  and retain status-first recovery for possibly sent or legacy unmarked work.
- Add the common Offline admission/result contract with checked preparation,
  full pending projection, bounded dependency groups, exact durable results
  and storage migrations.
- Add automatic foreground scheduling, bounded recovery and joined session
  ownership so admitted writes can reach the server without a manual Sync or
  drain call. Suspend, resume, credential changes and account retirement retain
  their explicit ownership and authorization boundaries.
- Ignore late internal store, clock and scheduler notifications after session
  authority is retired or its transport closes. Keep strict public lifetime
  fences and ordinary expiry and pause handling for live shared sessions.
- Expose common client adapters for volatile storage and the separately
  packaged SQLite factory, including durable writes with the read cache
  disabled. SQLite and native installation policy remain outside this
  storage-neutral package.

- Require parent `lantern_client ^0.5.1`; its typed acceptance API was introduced
  in `0.5.0`.
- Persist terminal `acceptedUndisclosed` acknowledgements in operation schema
  v3, retaining strict v1/v2 decoding. Retire the owned outbox and overlay,
  invalidate confirmed cache, preserve no effect/result, and never resend.
- Handle immediate mutation acknowledgement and known receipt
  `effectUndisclosed` status separately from confirmed results and uncertainty.
  Lease/generation/auth fences and partial-failure semantics remain enforced.
- Paired-source development checks do not qualify standalone hosted-parent
  archives, physical devices or publication. All three remain separate exits.

## 0.5.0

- Require hosted `lantern_client ^0.4.1` and add singular/plural targeted
  contribution Delete through `EdgeContributionRef`.
- Persist the exact contribution ID in a distinct receipt-backed intent and
  retain each original `existed` result, including `false`. Atomic plural
  enqueue preserves duplicate indexes and per-edge FIFO ordering.
- Reconcile possibly dispatched Deletes by status after response loss or
  restart, preserving receipt identity and never blindly resending.
- Keep the confirmed edge weight visible with a pending flag until confirmation;
  invalidate its cache on confirmation or contribution Delete CDC, then fetch
  the authoritative remaining edge on a server read.
- Extend SQLite real-wire/SIGKILL and Android/iPhone qualification targets to
  the fifth receipt mutation family without introducing a platform dependency
  into the offline core.

## 0.4.0

- Require published `lantern_client ^0.3.3` for receipt-capable offline writes,
  single-attempt receipt-less Add, and bounded native connection cancellation.
- Add storage-neutral, status-first bounded-receipt reconciliation for
  conditional Vertex Put, exact Vertex Delete, exact Edge Delete, and
  contribution-keyed Edge Add. Persist
  each operation ID, one-item logical group, endpoint NodeID/generation, policy
  evidence, explicit Add contribution ID, and exact original result; retry a mutation only after
  `NOT_YET_OBSERVED` plus exact same-endpoint continuity proof.
- Preserve lookup failures as unresolved retry state and terminalize
  `NO_LONGER_PROVABLE`, changed continuity, exhausted mutation attempts, and
  max age as explicit `outcomeUnknown` work. Never infer `false`, zero, or
  success, and reject generic replay of receipt dead letters.
- Advance strict outbox and operation codecs for receipt evidence/results while
  retaining strict legacy readers. Preserve the new payloads through the
  storage-neutral reference store and migrate SQLite schema v1/v2/v3 payloads
  and reservations atomically into schema v4. Keep legacy Add records quarantined
  as `unsupported_add`; only the distinct receipt Add intent is sendable.
- Persist a monotone pre-dispatch marker before receipt mutations. Refresh an
  aged provisional ID and group only when durable evidence proves no send
  could have started; treat missing legacy markers as possibly dispatched.
- Raise the minimum diagnostic-code capacity to 28 UTF-8 bytes so every
  receipt reconciliation terminal code remains durably representable.
- Preserve signed zero, infinities, and semantic NaN in retained Edge Add
  receipt results without admitting non-finite mutation inputs.

## 0.3.0

- Add a production `LanternClientIdentitySource` for the typed identity-only
  stream in hosted `lantern_client 0.3.0`. The explicit foreground consumer
  bootstraps Unknown residents, revalidates bounded plural batches, applies
  contiguous per-origin chunks, and fails closed on gaps, changed responders,
  cancellation, and logout.
- Retain bounded key-only Unknown residents and a durable change epoch across
  checkpoint reset and fresh-process snapshot restore (schema v7). Reject late
  remote Get results and error fallbacks after CDC invalidation; revalidate
  resident keys through bounded plural reads without starting a CDC stream.

## 0.2.0

- Allow asynchronous `OfflineStoreTransaction` methods through `FutureOr`, and
  await the public port throughout Repository and reusable conformance code.
- Add atomic identity invalidation and per-origin CDC cursor/chunk persistence,
  with uint64-safe cursors and reference snapshot schema v6. Checkpoint reset
  clears confirmed cache while preserving pending intent; network subscription
  remains a separate capability.
- Expand reusable Store conformance across lease CAS/concurrent claimers,
  generation isolation, notification ordering/cleanup, capacity/LRU, and
  same-limit reopen; run canonical lease recovery in a fresh Dart VM and add
  checked resource/mobile exact-revision evidence gates. Committed-response
  loss now runs through a loopback response-dropping proxy after the real
  Connect server commits, before the SDK adapter observes a response.
- Preserve deadline-exceeded as a typed offline remote failure, expose the
  shared online-client failure mapper with retry-exhausted unwrapping, and add
  exact Connect mapping, token-rotation, cancellation, and retry-ownership
  evidence.
- Consume server-authoritative Put outcomes during replay: confirm only a
  still-live `appliedAndLive`, terminalize `expired`, quarantine
  `conditionNotMet`/`superseded`, invalidate contradicted cache entries, and
  keep response/commit time monotone across wall-clock rollback.
- Reject retained operation/record identity collisions atomically with bounded
  generated-ID retries, seal transactions after callbacks, and fail closed on
  contradictory restored durable-state graphs.
- Sweep expiration and retention at public observation/control points, reclaim
  expired capacity without replay, retain dead letters from their transition
  time, use scoped deadline indexes for bounded due work, and bound
  process-local status/change notification resources.
- Add outbox codec schema v2 and reference snapshot schema v5 for exact
  dead-letter transition retention with conservative legacy migration.
- Preserve typed cancellation through the online adapter, isolate same-key
  single-flight waiters, cancel transport only after the final waiter leaves,
  and close idle watches immediately without missing initial store changes.
- Make the first-release durable mutation surface Put-only: retain
  `putVertex`, `putVertices`, `putEdge`, and `putEdges`, and remove offline Add
  enqueue/replay plus Add estimate metadata. Direct-online Add in
  `lantern_client` is unchanged.
- Add snapshot schema v5 durable auth-pause metadata and recover equivalent
  pause state from v1-v4 operation metadata. Legacy Add records in v1-v3
  become inspectable terminal `unsupported_add` dead letters with no overlay,
  retry attempt, or remote call; v4+ Add fails closed and generic retry fails with
  `OfflineUnsupportedOperationException` until #1115 provides
  server-authoritative operation receipts.
- Serialize and bound replay across every foreground entry point, make
  authentication pause durable until explicit resume, suppress nested online
  retries, cancel same-batch sibling token acquisition through a partition auth
  epoch, bound and evict process-local partition runtimes, and quiesce active,
  deferred, and watched partition work before wipe or repository disposal.
- Prepare the independent pub.dev package with a hosted `lantern_client`
  constraint and a storage-neutral publish archive.

## 0.1.0 (unpublished development baseline)

- Initial experimental storage-neutral offline Repository core.
- Add strict canonical v1 cache/outbox codecs and fresh-process conformance
  snapshots.
- Add partition/generation-safe confirmed caching, negative markers,
  cache-first revalidation, and coalesced local snapshot watches.
- Add atomic plural Put/PutEdge enqueue, pending overlays, expiration-safe
  foreground replay, probe-gated drain, and process-local status streams.
- Add global/per-partition capacity limits, lease recovery, content-free
  diagnostics, partition wipe, and authorized dead-letter controls.
- Add real-Lantern committed-response-loss coverage and maintained Flutter
  cached/pending/replay UX.
