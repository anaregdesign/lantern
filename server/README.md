# server — Lantern Connect server

The `lantern` server exposes a replicated graph key-value store on **`:6380`**
by default. Each node stores vertices, edges and replication progress in one
local [Tarp](https://github.com/anaregdesign/tarp) database. This module
produces the `lantern` binary shipped by the root module's `Dockerfile`.

The primary listener speaks **Connect** (Connect protocol, gRPC, and
gRPC-Web all multiplexed on the same h2c port). The pre-#347 split
(separate grpc-gateway listener + additive Connect listener) is gone —
everything serves on the single `LANTERN_PORT` socket.

See the [repo README](../README.md) for the end-user usage walkthrough and the
[canonical SearchVertices contract](../docs/search.md) for index, budget,
error, TTL, cursor, and HA semantics. This file documents the **server module
itself** (layout, providers, env vars, observability endpoints).

## Install / run

```bash
# Build & run from source
go build -o lantern ./cmd
./lantern

# Or directly
go run ./cmd

# Container image (published per root tag)
docker run --rm -p 6380:6380 -p 9090:9090 \
  -v lantern-data:/var/lib/lantern/runtime ghcr.io/anaregdesign/lantern:latest
```

The server listens on:

- `:6380` — the single Lantern RPC port. Accepts all three Connect
  protocols (Connect+JSON / Connect+proto, gRPC, gRPC-Web) over the same
  h2c socket. Surfaces mounted on this port:
  - `graph.v1.LanternService` and `graph.v1.LanternReplicationService`
  - `grpc.health.v1.Health` via `connectrpc.com/grpchealth`
  - `grpc.reflection.v1` / `grpc.reflection.v1alpha.ServerReflection`
    via `connectrpc.com/grpcreflect` (when `LANTERN_REFLECTION=true`,
    the default).
  Browser SPAs (admin/, #339) call this port directly via Connect-Web.
- `:9090` — HTTP: `/metrics` (Prometheus), `/healthz` (liveness),
  `/readyz` and `/healthz/ready` (readiness, gated by replication catch-up).

Both ports are configurable via environment variables (see below).
A verified fixed one-member workload does not wait for a remote replication
bootstrap callback. Its current authority, membership and drain checks still gate
readiness. Empty dynamic discovery or unavailable members in a larger fixed
cohort do not qualify as a singleton.

## Package layout

| Path | Description |
| --- | --- |
| [`cmd/`](cmd) | `main`, `App`, and the explicit constructor calls in [`composition.go`](cmd/composition.go). |
| [`cmd/commandenv/`](cmd/commandenv) | Process environment capture for Server commands and fixtures. |
| `service/` | Connect adapters and `LanternServer` HTTP lifecycle, GC and graceful shutdown; construction aliases for callers outside the internal-package boundary. |
| `internal/dataruntime/` | `Executor`, replication producer, private publication/receipt state, committed reads, Snapshot capture/install, Tarp recovery and runtime certification. |
| `provider/` | Constructors and configuration — `Config` aggregation, `LanternListener` (the h2c http.Server wired with the Connect mux + grpchealth + grpcreflect + CORS + otelhttp), Connect interceptors (logging, metrics, slow-rpc, validation, rate-limit), TLS loader, Prometheus registry, metrics HTTP server, OTel tracing, readiness gate, replication pump, anti-entropy driver. |
| `metrics/` | `DomainMetrics` — the `lantern_*` Prometheus collectors and the gauge sampler. |
| `readiness/` | The `Gate` that publishes the overall (`""`) `grpc.health.v1` status and gates HTTP `/readyz` on replication lag bounds. |
| `replication/` | Peer discovery, pump (Subscribe consumer), anti-entropy driver. |
| `internal/query/` | Bounded search execution, validation/settings, terminal observations and signed cursor sessions. `internal/dataruntime/` supplies publication-aware reads and keeps authorization/namespace boundaries. |
| [`internal/config/`](internal/config) | Typed operational settings and semantic validation. |
| [`internal/envconfig/`](internal/envconfig) | Server setting schema, primitive parsing, and load-local registration and diagnostics. |
| `internal/authn/` | Login/session and purpose-callback workflows; genuine Code/Bearer producers. Borrows existing OIDC and security owners without opening state or owning transport. |
| `internal/securitytransport/` | Security management Connect RPCs, Bearer admission interceptor, browser and native authentication adapters. Borrows certified workflow/authority owners; does not import `service`. |
| `internal/rpcwire/` | Shared strict protobuf JSON codec and bounded error detail encoding for control and data transports. |
| `internal/oidc/` | Configured IdP discovery, Code exchange, token verification and one-use login transactions. |
| `internal/security/` | Native policy/session state, current authority, admission, Prepare/Apply and finite output ownership. |

## Authentication modes

No authentication settings, or `LANTERN_AUTH_MODE=off`, permit anonymous data
operations. `LANTERN_AUTH_MODE=oidc` selects the sole quorum authority, with
independent fixed trust, native time, full-cut public contracts and finite output
ownership. Supply the same complete human `LANTERN_SECURITY_CONFIG_JSON` to
`provision-security --operator-directory ...`, explicit one-time `init-security`,
and every normal start/restart. It selects required `material_root`, separate
`persistence_root`, target/fixed named nodes, initial administrator and current
Issuers/secrets/public TLS/proxy settings. A single named node can be inferred;
multiple nodes require `node`. No generated runtime-config reference is used.

Material retains identity keys, historical trust and exact seed identity; it
contains no saved setup/current provider settings. Native state retains security
history/custody, not a configuration fallback. Every startup reads supplied
current JSON and resumes intact state. Configured Issuer additions/changes are
certified through native compare-and-swap before public readiness; mismatched
desired intent leaves a node publicly unavailable. This creates no Principals,
Roles or assignments and never resets policy, regrants a withdrawn assignment or
undoes suspension. Initial administrator input seeds fresh state only.

Keep operator/CA signing keys outside serving mounts and renew both control/data
memberships, even for one node. `renew-security` prepares same-identity certificate
and next-window candidates from identity/operator custody, never a saved setup.
Reviewed maintenance preserves original trust/state and uses CLEAN stop, install,
publisher advance/resume and restart. Browser/API profiles remain independent;
absent API configuration rejects external API JWTs. Missing/partial/malformed
configuration, material or state never triggers fresh fallback. OFF needs no JSON
and rejects any present security JSON, including an empty value. See the
[configuration guide](../deploy/examples/auth/README.md#environment-json-startup)
and [authority contract](../docs/security-current-authority.md#public-oidc-composition).

## Private authentication evidence

The OIDC verifier retains immutable signed-time facts and commitments to the
credential, actual verification key, registered trust and audience/client
profile. Only a consumed login transaction joined to its successful Code
exchange and completed token checks produces Code-complete evidence. Ordinary
login, session step-up and operation approval remain distinct.

The service authentication adapter carries opaque request evidence; the authn
workflow accepts only genuine opaque Code completion/verifier results. Bearer
classification records exact human enrollment and qualified issuer configuration
at the captured native revision. Cookie requests retain the native Session and
which origin/CSRF checks actually ran; they do not reconstruct a login JWT.
Credential, Session, admission and purpose deadlines remain independent.

Browser HTTP and Connect share `authn.InspectSession`; service alone maps DTOs,
headers, cookies, Origin/CSRF checks and public errors. Current callback output
requires Apply, `RefreshRequest` and `BindIssuedSessionOutput` in that order.
Provider composes these adapters and retains certification, resource ownership
and cleanup. See the [design and trust boundary](../docs/login-session-workflows.md).

The [native Google/Apple contract](../docs/native-login-sessions.md) extends these
same owners with dedicated native Connect methods, exact registered client
profiles and opaque eight-hour end-user credentials. Provider code exchange,
committed state, transport and composition keep their existing package owners.
See [operator setup](../docs/oidc-operations.md#native-client-profiles) and the
separate provider/device acceptance requirements; source fixtures do not qualify
actual Google/Apple sign-in.

Operation approvals retain one detached envelope of at most 16 KiB under the
existing owner lock and 1024-record/ten-minute bounds, shortened by credential
expiry. Expiry cleanup and runtime closure discard those process-owned records;
restart cannot recover an outstanding approval. Public status, native Session,
security journal and H wire formats are unchanged. These facts grant no Role,
qualified clock/freshness assertion, final one-use consume or production H.

## Dependency injection

[`cmd/composition.go`](cmd/composition.go) assembles the Server through explicit
constructor calls for both normal startup and native listener adoption. Provider
constructors take typed certification results before building network consumers.
The composition root releases acquired resources in reverse order on startup
failure. `App` owns the orderly serving and drain lifecycle.

### Provider granularity

Providers take the **slice of `Config` they actually need**, never the
aggregate `*Config`, so each provider stays single-purpose. The current
sub-configs are: `NetConfig`, `TLSConfig`, `RateLimitConfig`,
`ObservabilityConfig`, `TracingConfig`, `CacheConfig`, `ShutdownConfig`, `ValidationLimits`,
`ScanConfig`, `MutationLogConfig`, `GraphSnapshotSpoolConfig`, `ReplicationConfig`, `PeerConfig`,
`AntiEntropyConfig`, `ReadinessConfig`. `App` / `main` may still observe the
aggregate `*Config` because they need multiple slices at once.

The command captures the process environment in
[`cmd/commandenv/environment.go`](cmd/commandenv/environment.go) and supplies it
to `provider.NewConfig`. Each load has its own input, registry, and diagnostics.
The provider assembles focused settings, checks the complete registry after all
loaders have registered their keys, and delegates operational validation to
`internal/config`. It owns TLS/key resolution, security and private runtime
certification, durable restore, listener construction, and private cache
namespace selection.
Tracing injects activation and protocol values; exporter destinations, TLS,
headers and other standard options remain owned by the OpenTelemetry SDK.

## Tarp storage budgets

Each node opens its authoritative Graph database and, when Search is enabled,
a separate derived Search database. Both use Tarp's 128 MiB B+tree budget
and 128 MiB value-cache budget per handle when the following startup settings
are unset or zero.

| Store | B+tree workspace setting | Logical value-cache setting | Minimum positive value-cache setting |
| --- | --- | --- | ---: |
| Graph | `LANTERN_GRAPH_TARP_BTREE_MEMORY_BUDGET_BYTES` | `LANTERN_GRAPH_TARP_VALUE_CACHE_BUDGET_BYTES` | 33 MiB + 80 bytes |
| Search | `LANTERN_SEARCH_TARP_BTREE_MEMORY_BUDGET_BYTES` | `LANTERN_SEARCH_TARP_VALUE_CACHE_BUDGET_BYTES` | 4 MiB + 80 bytes |

The minimum positive B+tree workspace is 1 MiB per handle. The value-cache
minimums preserve admission for a maximum-size record, including Tarp's
separate key/value cache charge. Graph allows 33 MiB records to hold a 32 MiB
relay frame with framing and verifies its store with a Full open. Search
allows 4 MiB records and uses Indexed reopen for rebuildable data. Use the
Graph settings with serving, `restore-graph-store`, and `compact-graph-store`.
Generation installation retains its own bounded staging chunks.

`LANTERN_GRAPH_MIXED_ROW_RUN_SCRATCH_BYTES` optionally bounds the overlapping
GraphStore sort-run files of a new local receipt-backed `MutateGraph`. It
applies to serving after both fresh initialization and restart. Zero leaves
the limit unset by default. The writer charges the actual prepared keys and
values, derived rows, and merge overlap before opening a sort-run file.
A small request can retire many retained Source rows, which count toward
the reservation. A spill above the configured limit returns
`ResourceExhausted` before Graph, Receipt, Origin, or relay publication.
Ordinary batches and in-memory coalescing remain available at every setting.
The limit uses logical encoded file lengths. Filesystem allocation, Tarp
DATA, Tarp staging, and Snapshot workspaces have separate ownership.

Each handle also uses Tarp's default 256 MiB segment target, up to 256
reusable DATA file handles, and 16 concurrent BatchGet reads. Budget both
handles together and allow memory for Go heap overhead, concurrent work,
replication, and filesystem cache. The settings above control logical cache
charges and B+tree workspace. [Tarp storage options](https://github.com/anaregdesign/tarp/blob/v0.17.0/README.md#options)

The `/metrics` endpoint reports the two handles with `store="graph"` and
`store="search"`. `lantern_tarp_store_open` is `0` until a handle is open or
when Search is disabled. Other series for that store appear when the handle
opens. Search can open while its index is still warming. Use the Search index
health metrics to track readiness.

| Metric | Type | Meaning per open handle |
| --- | --- | --- |
| `lantern_tarp_btree_memory_budget_bytes` | gauge | Configured B+tree workspace budget including maintenance, with the default resolved. |
| `lantern_tarp_value_cache_limit_bytes` / `_used_bytes` | gauge | Effective logical value LRU limit and resident key, value, and entry charges. |
| `lantern_tarp_value_cache_hits_total` / `_misses_total` | counter | Distinct encoded keys served by the value LRU, or live keys missing from it, per counted Tarp lookup call. |
| `lantern_tarp_missing_key_lookups_total` | counter | Distinct absent encoded keys per counted Tarp lookup call. |
| `lantern_tarp_value_cache_evictions_total` | counter | Value LRU entries evicted to enforce the byte limit. |
| `lantern_tarp_live_keys` / `_live_record_bytes` | gauge | Live index key count and encoded bytes of latest live Put records, including metadata and internal keys. |
| `lantern_tarp_selected_segments` / `_selected_data_bytes` | gauge | DATA files in the selected catalog and their committed lengths, including headers. |
| `lantern_tarp_obsolete_put_bytes` | gauge | Encoded bytes of superseded or deleted Put records still present in selected DATA, including record headers. |
| `lantern_tarp_tombstone_bytes` | gauge | Encoded bytes of physical Delete records still present in selected DATA, including record headers. |
| `lantern_tarp_pending_reclaim_data_bytes` | gauge | Latest cleaner estimate of DATA savings from obsolete-heavy selected segments, before metadata, PARITY, and pin checks. |
| `lantern_tarp_pinned_reclaim_data_bytes` | gauge | Portion of the reclaim estimate deferred by the cleaner because of retention pins under disk pressure. |
| `lantern_tarp_pinned_retired_data_bytes` | gauge | Retired DATA bytes held by pins or live index references at the last completed retirement sweep. |
| `lantern_tarp_graph_read_views` / `lantern_tarp_graph_pinned_generations` | gauge | Open GraphStore read views and their distinct physical generations, including older selected cuts. Only the graph store exports these gauges. |
| `lantern_tarp_graph_query_read_views` | gauge | Open GraphStore read views borrowed by ordinary Vertex or Edge point reads, scans, and counts. |
| `lantern_tarp_graph_oldest_pinned_generation_age_seconds` | gauge | Seconds since the oldest continuously pinned physical graph generation acquired its first view. Closing some of that generation's views leaves its age running. Zero when no graph views are open. |
| `lantern_tarp_graph_retired_read_views` / `lantern_tarp_graph_retired_pinned_generations` | gauge | Open GraphStore read views and distinct pinned physical generations older than the last acknowledged selection. Counts update on selection and view release, even before reclamation runs. |
| `lantern_tarp_graph_retired_query_read_views` | gauge | The ordinary point, scan, and count views on physical generations older than the acknowledged selection. |
| `lantern_tarp_graph_oldest_retired_pin_age_seconds` | gauge | Seconds since the oldest continuously pinned retired graph generation acquired its first view. Zero when no retired generation is pinned. |
| `lantern_tarp_graph_snapshot_generation_reservations` | gauge | Acknowledged occupancy of the logical GraphStore Snapshot generation slot. It is 1 during staging and after abandonment until logical reclamation completes, including across restart. Successful selection releases the slot. |
| `lantern_tarp_write_commits_total` / `_written_records_total` | counter | Published foreground Tarp write calls and their Put/Delete records, including internal writes. |

Each scrape reads one engine snapshot and the latest cleaner observation per
open handle. Query view gauges follow the storage borrow through release of
the read cut. The cleaner gauges report Tarp DATA retirement separately.
Counters start at handle open. The value LRU counters cover Tarp's
counted point lookups and BatchGet calls. Ordered scans and reads from older
pinned cuts can do work outside those counters. A staged Apply can clear the
value LRU without increasing capacity evictions. The reclaim estimates can lag
writes and pin changes. A zero estimate can coexist with obsolete records in
the active log or in segments below the cleaner threshold. The retired DATA
gauge tracks unselected files still held at the last retirement sweep and can
lag pin release. Filesystem usage also includes PARITY, manifests, temporary
files, and allocation overhead. Process memory remains separately observable through
the Go and process collectors. B+tree page residency, an exact pin count,
scratch bytes, and cgroup memory components require separate instrumentation.
[Tarp statistics](https://github.com/anaregdesign/tarp/blob/v0.17.0/docs/stats.md)

## Environment variables

The exhaustive, generated reference is [`docs/env.md`](../docs/env.md)
(regenerate with `make envdoc` from the declarations in
[`internal/envconfig/schema.go`](internal/envconfig/schema.go)). A set-but-malformed value warns
and falls back to its default, an unknown `LANTERN_*` name warns as a
probable typo, and `LANTERN_STRICT_CONFIG=true` turns either into a boot
failure (#847). The most common knobs:

| Variable | Default | Purpose |
| --- | --- | --- |
| `LANTERN_PORT` | `6380` | Primary Lantern RPC listen port (Connect / gRPC / gRPC-Web multiplexed on h2c). |
| `LANTERN_DATA_DIR` | `tarp.db` (`/var/lib/lantern/runtime/graph` in the container image) | Node-owned database directory. Reuse it when restarting the same node. |
| `LANTERN_DEFAULT_TTL_SECONDS` | `60` | Surfaced in `GetServerStatus`/startup logs only; **not** applied to RPC writes (omitted TTL/expiration ⇒ permanent; decay is opt-in per write, #523). |
| `LANTERN_GC_INTERVAL_SECONDS` | `60` | GraphCache GC tick. |
| `LANTERN_GC_EDGE_BUDGET` | `0` | Maximum tails checked per tick for zero-weight and dangling Edge cleanup. `0` keeps the full sweep. Lantern’s durable TTL reclamation uses independent row and byte batches. |
| `LANTERN_MAX_RECV_MSG_BYTES` / `LANTERN_MAX_SEND_MSG_BYTES` | `16 MiB` | Per-RPC message size caps (Connect / gRPC / gRPC-Web). The send cap is also the certified admission bound for canonical full-mutation `SubscribeResponse` frames. |
| `LANTERN_MAX_CONCURRENT_STREAMS` | `1024` | Per-connection stream cap (0 = unlimited). |
| `LANTERN_RATE_LIMIT_RPS` / `LANTERN_RATE_LIMIT_BURST` | `0` | Process-wide token-bucket rate limit (0 disables). |
| `LANTERN_SLOW_RPC_THRESHOLD_MS` | `500` | Emit a `slog` warning per unary/stream RPC whose handler exceeds this duration (0 disables). |
| `LANTERN_ANTI_ENTROPY_GAP_WARN_THRESHOLD` | `1024` | Emit a `slog` warning per anti-entropy tick whose detected peer gap (in seq units) exceeds this value (0 disables). |
| `LANTERN_METRICS_ADDR` | `:9090` | HTTP listen for `/metrics`, `/healthz`, `/readyz` (empty disables). |
| `LANTERN_CORS_ALLOWED_ORIGINS` | _(empty)_ | Comma-separated allow-list of origins for the primary `:6380` listener (e.g. `http://localhost:5173,https://admin.example.com`). Empty disables CORS (default). `*` is honoured only when it is the sole entry. Methods `GET, POST, PUT, DELETE, OPTIONS` and headers `Content-Type, Authorization, X-Request-Id, Connect-Protocol-Version, Connect-Timeout-Ms` are advertised on preflight. Allow-Credentials is never set. |
| `LANTERN_PPROF_ENABLED` | `false` | Mount `/debug/pprof/*` (heap, goroutine, allocs, threadcreate, block, mutex, profile, trace, cmdline, symbol) on the metrics listener. Keep off in production unless the metrics port is bound to an internal-only interface; the endpoint exposes goroutine stacks and live heap data. `block` / `mutex` profiles also require `LANTERN_BLOCK_PROFILE_RATE` / `LANTERN_MUTEX_PROFILE_FRACTION` to be non-zero. |
| `LANTERN_MUTEX_PROFILE_FRACTION` | `0` | `runtime.SetMutexProfileFraction` — 1-in-N sampling of mutex contention. Non-zero adds per-Unlock overhead; leave `0` in production unless actively profiling. Combine with `LANTERN_PPROF_ENABLED=true` to read the samples via `/debug/pprof/mutex`. |
| `LANTERN_BLOCK_PROFILE_RATE` | `0` | `runtime.SetBlockProfileRate` — nanoseconds between block-event samples (lower = more samples). Non-zero adds per-blocking-op overhead; same caveats as `MUTEX_PROFILE_FRACTION`. Read via `/debug/pprof/block`. |
| `LANTERN_REFLECTION` | `true` | gRPC server reflection. |
| `LANTERN_LOG_LEVEL` / `LANTERN_LOG_FORMAT` | `info` / `json` | slog handler. |
| `LANTERN_TLS_CERT_FILE` / `LANTERN_TLS_KEY_FILE` / `LANTERN_TLS_CLIENT_CA_FILE` | (unset) | TLS / mTLS material (all-or-nothing). |
| `LANTERN_SHUTDOWN_TIMEOUT_SECONDS` | `30` | `http.Server.Shutdown` deadline; on expiry, `http.Server.Close` is called as a fallback. |
| `LANTERN_VERSION` / `LANTERN_COMMIT` | (build-info) | Override `lantern_build_info{version,commit}`. |
| `LANTERN_SCAN_DEFAULT_LIMIT` / `LANTERN_SCAN_MAX_LIMIT` | `1000` / `10000` | Prefix-scan pagination caps. |
| `LANTERN_DELETE_BY_PREFIX_DEFAULT_LIMIT` / `LANTERN_DELETE_BY_PREFIX_MAX_LIMIT` | `10000` / `100000` | Delete-by-prefix caps. |
| `LANTERN_MAX_KEY_LEN` / `LANTERN_MAX_BATCH_SIZE` | `1024` / `10000` | Validation limits. |
| `LANTERN_ILLUMINATE_MAX_STEP` / `LANTERN_ILLUMINATE_MAX_K` | `16` / `1024` | Validation limits. |
| `LANTERN_TRAVERSAL_TIMEOUT_MS` | `5000` | Server-side wall-clock budget for `Illuminate` (#842); `0` = client-owned deadline. |
| `LANTERN_MAX_VERTICES` / `LANTERN_MAX_EDGES` | `0` / `0` | Conservative graph-admission soft caps (#848) over live entries plus retained Put barriers. A coexisting live additive edge and Put barrier may count twice; this keeps born-expired Put charged. Replication apply / restore remain exempt. |
| `LANTERN_MAX_VERTEX_CAUSAL_ENTRIES` / `LANTERN_MAX_EDGE_CAUSAL_ENTRIES` | `0` / `0` | Separate atomic local-origin budgets over the exact retained causal-identity union (live HLC floor, Put barrier, or Delete tombstone); `0` = unlimited. Replication apply remains exempt for convergence and may take a node over-limit. |
| `LANTERN_AUTH_MODE` | `off` | Default-off OIDC and Role-only prefix RBAC. OIDC requires complete native security storage, pinned authority and Issuer/admin configuration. Unknown, partial, empty or retired auth settings fail startup. See [ADR 0012](../docs/decisions/0012-oidc-prefix-rbac.md) and the [full environment reference](../docs/env.md). |
| `LANTERN_LLM_*` | `PROVIDER=disabled` | LLM engine wiring (#828): provider, model, key/base-URL, and the injectable auth modes. |
| `LANTERN_TOMBSTONE_TTL` | `8760h` (1 year) | Tombstone retention + clamp on caller-supplied `Expiration`; set to `0` to disable (see HA RFC). |

Slow-RPC and rate-limit owners stay mounted when disabled. A slow-RPC request
uses the threshold captured at its start. Rate updates install RPS and Burst
together per process, preserve existing credit while enabled, and cap credit
when Burst shrinks. Explicitly enabling a disabled bucket grants one initial
burst; reapplying an enabled policy does not. Nonfinite startup RPS is reported
as an invalid policy and closes admission rather than silently disabling it.
OIDC public ingress retains a separate fixed recovery allowance of 4 requests
per second with burst 8 per process. After ordinary admission is exhausted,
only explicitly listed Security management RPCs and the exact browser
login/session/logout/authorization/callback routes can use it. Authentication,
current Roles, CSRF, native authority and output budgets still apply. Data,
CDC, reflection, native registration and `/auth/operations` cannot borrow it.
OFF has no recovery allowance. Operational updates and replay never reset its
credit; this bounded extra admission cannot guarantee availability during an
unlimited hostile flood. Nonfinite bootstrap admission can therefore remain
closed while an authenticated administrator repairs it. Typed managed adoption
and Admin integration retain their independent authority requirements (#1996).

Public edge Put/Add RPCs accept only finite source weights, for both singular and
plural calls. Peer mutations and private Snapshot contributions follow
the same rule. Finite contributions may still overflow to an infinite effective
Add weight; the server does not normalize that result or an authoritative
receipt's original four-byte result (including NaN). Tarp recovery preserves
the accepted sources. A graph-only peer Snapshot can also carry a folded
aggregate explicitly. Public `PutEdges` requires a finite new source.

Replication-specific variables (`LANTERN_PEERS`, `LANTERN_MAX_REPLICATION_LAG`,
anti-entropy intervals, etc.) are documented in
[docs/replication.md](../docs/replication.md) and the runbook at
[docs/ha-runbook.md](../docs/ha-runbook.md).

OIDC public output reserves memory for each connection and in-flight request
from a 2 GiB budget. Each request reserves space for decoding and encoding
based on the configured receive and send caps. Larger caps can reduce admitted
concurrency even for small messages. When sizing these settings, include the
largest expected replication frame and monitor
`lantern_public_output_request_capacity_refusals_total`.

In OFF mode, API and browser Data and WatchChanges share a separate 2 GiB
logical workspace for input, response materialization and encoding. Watch
queues use the same budget but release their credit independently of the HTTP
owner. Monitor `lantern_off_public_work_*` on the
[metrics endpoint](../docs/observability.md); these reservations are not
measurements of heap, transport buffering, export workspace, or Tarp storage.

The receive and send caps are independent: a public request may fit
`LANTERN_MAX_RECV_MSG_BYTES` while its mutation plus `SubscribeResponse`
envelope exceeds `LANTERN_MAX_SEND_MSG_BYTES`. Lantern returns
`ResourceExhausted` before graph, receipt, origin, or log publication in that
case (metric `lantern_validation_rejected_total{reason="replication_frame"}`).
Negotiated gzip is skipped for response messages smaller than 1 KiB (including
individual streaming frames). If a positive send cap is below 1 KiB, the
compression threshold is that cap instead, keeping messages at or above it
gzip-eligible. Request compression and both message-size caps are unchanged.
Receipt writes are also bounded by the largest receiver-local relay of their
same evidence, not just the origin's possibly sparse frame. A restart fails
before listener creation if the configured send cap cannot carry any retained
relay; intrinsic receipt wire bounds are checked even with an unlimited cap.
Receipt bodies and receipt wire frames each have an independent 8 MiB ceiling.
The configured send cap still applies. Snapshot has its own transport limits. Full-mutation Subscribe requires binary protobuf
(Connect, gRPC, or binary gRPC-Web); ProtoJSON is supported only for
identity-only Subscribe, while gRPC-Web text is unsupported. Configure each
peer/client read cap to accept at least the maximum frame its senders admit.

Native ordinary full, identity and counted Resume streams share a runtime
budget for active relay delivery with public WatchChanges. Before reading a retained row,
Lantern waits for a complete Tarp read workspace within the request lifetime.
The wait holds no new read view. It charges ordinary Graph, Put effect and
Delete effect decoders from their checked binary shape, then holds that
credit through projection and the synchronous send. Receipt, mixed, other
effect, and unusually dense relay records have a separate single active
delivery position with the existing record limits. This budget is independent
of the queued relay references and Snapshot tail budgets. If capacity is
busy, resume from the last applied position or opaque cursor after the
server returns `ResourceExhausted`.

## Observability

Already-registered `lantern_*` collectors on `/metrics` (alongside the Go
runtime, process, and `grpc_server_*` collectors):

| Metric | Type | Labels | Purpose |
| --- | --- | --- | --- |
| `lantern_vertices` | gauge | — | Live vertex count. |
| `lantern_edges` | gauge | — | Live edge count. |
| `lantern_causal_metadata_entries` | gauge | `kind` | Current retained causal identities. Each live HLC floor, Put barrier, or Delete tombstone consumes one slot. |
| `lantern_causal_metadata_estimated_bytes` | gauge | `kind` | Stable logical estimate of causal records, budget ledger, and deadline index; not a process-heap measurement. |
| `lantern_causal_metadata_entries_high_water` | gauge | `kind` | All-time retained identity high-water. |
| `lantern_causal_metadata_estimated_bytes_high_water` | gauge | `kind` | All-time stable retained-byte high-water. |
| `lantern_causal_metadata_rejected_total` | counter | `kind` | Locally-originated mutation batches atomically rejected by the causal budget. |
| `lantern_causal_metadata_oldest_retention_deadline_seconds` | gauge | `kind` | Oldest retained Delete-tombstone deadline as Unix seconds; `0` when absent. |
| `lantern_causal_metadata_limit` | gauge | `kind` | Configured local-origin causal identity limit; `0` = unlimited. |
| `lantern_causal_metadata_over_limit` | gauge | `kind` | 1 when converged replicated state exceeds the configured local-origin limit. |
| `lantern_vertex_causal_metadata_entries` / `_entries_high_water` / `_estimated_bytes` / `_over_limit` | gauge | — | Unlabelled vertex aliases consumed by the scalar-only release-sweep metric gate. |
| `lantern_ttl_expirations_total` | counter | `kind` | Reaped per GC tick (`vertex`, `edge`, `dangling_edge`). |
| `lantern_gc_duration_seconds` | histogram | — | GC tick wall-clock. |
| `lantern_gc_edge_backlog_tails` | gauge | — | Tails not yet visited in the current budgeted sweep cycle; `0` when the full sweep is selected or a cycle completes. |
| `lantern_build_info` | gauge | `version`, `commit`, `go_version` | Always 1. |
| `lantern_mutation_log_entries_total` | counter | — | Mutation entries appended to the committed relay log. |
| `lantern_mutation_log_capacity` | gauge | — | Configured ring slots. |
| `lantern_subscribe_active_streams` | gauge | — | Active `Subscribe` streams. |
| `lantern_subscribe_dropped_total` | counter | `reason` | `Subscribe` aborts. |
| `lantern_subscription_queue_depth` | histogram | — | In-process pubsub subscription channel depth, sampled on every successful enqueue (#240). Aggregate across subscriptions. |
| `lantern_subscription_dropped_total` | counter | `policy` | Pubsub messages dropped at the subscription enqueue boundary, partitioned by `FullPolicy` decision (`drop_newest`, `drop_oldest`, `drop_newest_after_oldest`). Pre-warmed. |
| `lantern_subscription_dispatch_duration_seconds` | histogram | — | Pubsub dispatch latency from `Publish` to consumer return. Aggregate across subscriptions. |
| `lantern_replication_dropped_total` | counter | `peer`, `reason` | Replication frames or peer interactions dropped. |
| `lantern_replication_lag_seq` | gauge | `peer`, `origin` | Per-(peer, origin) lag in seq units. |
| `lantern_anti_entropy_cycles_total` | counter | — | Anti-entropy ticks. |
| `lantern_anti_entropy_gaps_found_total` | counter | `peer`, `origin` | Ticks observing a non-zero gap. |
| `lantern_search_config_match` | gauge | `peer` | 1 when the peer reports the exact local search capability fingerprint; 0 keeps replicated readiness degraded. |
| `lantern_search_config_mismatch_total` | counter | `peer` | Pump/anti-entropy observations of missing or mismatched peer search config. |
| `lantern_peer_connected` | gauge | `peer` | 1 while the local pump holds a `Subscribe` stream to `peer`; 0 after disconnect. Flips back to 1 on reconnect. |
| `lantern_replication_apply_total` | counter | `op` | Per-`MutationOp` apply count (`PutVertex`, `PutVertices`, `DeleteVertex`, `DeleteVertices`, `DeleteVerticesByPrefix`, `AddEdge`, `AddEdges`, `PutEdge`, `PutEdges`, `DeleteEdge`, `DeleteEdges`). Unknown ops fold onto `unknown`. Pre-warmed at startup. |
| `lantern_snapshot_replayed_total` | counter | `peer` | Snapshots fully replayed from `peer` (after initial bootstrap or reconnect). |
| `lantern_snapshot_vertices` | histogram | `peer` | Vertex count per replayed snapshot (exp buckets `(1, 4, 10)`). |
| `lantern_snapshot_edges` | histogram | `peer` | Edge count per replayed snapshot (same bucketing). |
| `lantern_snapshot_duration_seconds` | histogram | `peer` | Wall-clock from `Snapshot()` RPC start to last-frame applied (exp buckets `(0.001, 4, 9)`). |
| `lantern_mutation_log_fill_ratio` | gauge | — | `len(log) / cap(log)` in `[0, 1]`. ≥ 0.8 sustained means peers risk needing a Snapshot reseed. |
| `lantern_mutation_log_evicted_total` | counter | — | Ring-buffer evictions since process start. Monotonic; sampler resets are tolerated. |
| `lantern_origin_states_count` | gauge | — | Distinct origins retained by the local apply path, including historical writers. |
| `lantern_origin_recovery_scratch_reserved_bytes` | gauge | — | Logical Origin recovery image bytes reserved through preparation, selection and retirement. Includes overlapping images and charges awaiting confirmed cleanup. |
| `lantern_illuminate_visited_vertices` | histogram | `algorithm`, `reduction`, `objective`, `weighting` | Vertices visited per `Illuminate` call. Per #410/#963 the labels are the orthogonal axes: `algorithm` is the traversal family (`bfs`/`ppr`/`community`) and `reduction` is the post-traversal tree reduction (`none`/`mst`/`spt`). |
| `lantern_illuminate_visited_edges` | histogram | `algorithm`, `reduction`, `objective`, `weighting` | Edges visited per `Illuminate` call. Same labels as above. |
| `lantern_illuminate_duration_seconds` | histogram | `algorithm`, `reduction`, `objective`, `weighting`, `phase` | Per-phase (`traversal`, `optimize`) wall-clock; `optimize` only emitted when a reduction actually ran (i.e. `reduction != none`, for the `bfs` and `community` families). |
| `lantern_scan_results` | histogram | `op` | Result counts for prefix scans (`ScanVertices`, `ScanEdges`, `DeleteVerticesByPrefix`). |
| `lantern_scan_duration_seconds` | histogram | `op` | Wall-clock for the same scan ops. |
| `lantern_search_results` | histogram | `mode`, `outcome` | Hits returned by every terminal `SearchVertices` attempt, including zero-hit and rejected calls. |
| `lantern_search_duration_seconds` | histogram | `mode`, `outcome` | End-to-end handler duration for every terminal search path. |
| `lantern_search_phase_duration_seconds` | histogram | `phase`, `mode` | Executor phase duration for `analysis`, `expansion`, and `selection`; zero/unreached phases are not observed. |
| `lantern_search_calls_total` | counter | `mode`, `phrase`, `fuzziness`, `prefix_terms`, `prefix_present`, `outcome`, `reason` | Exactly one terminal observation per `SearchVertices` attempt. All dimensions are fixed buckets; query text and prefix values are absent. |
| `lantern_search_work` | histogram | `kind`, `mode` | Deterministic work per attempt: query bytes/tokens/clauses/terms, dictionary visits, retained expansions, posting/position/expiration visits, candidate visits/skips. |
| `lantern_search_rejections_total` | counter | `reason` | Rejected attempts split by bounded reason (`invalid_options`, capability/index state, admission, work budget, or `internal`). |
| `lantern_search_index_docs` | gauge | — | Logical live index documents at the sampled time. |
| `lantern_search_index_physical_documents` | gauge | — | Documents in the materialized index, including entries that have since expired. |
| `lantern_search_index_expired_documents` | gauge | — | Expired documents still present in the materialized index. |
| `lantern_search_index_expiration_queue_entries` | gauge | — | Materialized Tarp deadline rows or entries in the in-memory expiration heap. |
| `lantern_off_public_work_active_http_owners` | gauge | — | Admitted OFF Data and WatchChanges HTTP owners on API and browser mounts. |
| `lantern_off_public_work_reserved_logical_bytes` | gauge | — | Logical OFF Data and WatchChanges bytes, including independently released Watch queue credit. |
| `lantern_off_public_work_capacity_refusals_total` | counter | — | Failed reservations from the shared OFF pool, not independent message, validation or authority limits. |
| `lantern_public_output_request_capacity_refusals_total` | counter | — | Requests refused before RPC handling because the protected public output owner reached its request, stream or byte budget. |
| `lantern_search_index_expiration_purged` | gauge | — | Documents removed by in-memory query-time purge. Lantern’s disk Search applies deadlines at the read cut and reports zero physical purges. |
| `lantern_search_index_last_expiration_purge_duration_seconds` | gauge | — | Latest in-memory query-time purge duration. Tarp reports zero. |
| `lantern_search_index_terms` | gauge | — | Logical live term count. |
| `lantern_search_index_retained_term_slots` | gauge | — | Retained term-ID slots, including reusable tombstoned slots. |
| `lantern_search_index_retained_ordinals` | gauge | — | Document ordinal high-water in the current base. Tarp allocates a fresh ID for each indexed document version and preserves the high-water on deletion. |
| `lantern_search_index_postings` | gauge | — | Logical live posting count. |
| `lantern_search_index_position_entries` | gauge | — | Logical live position-entry count. |
| `lantern_search_index_estimated_live_bytes` | gauge | — | Estimated live in-memory index bytes. Tarp reports zero. |
| `lantern_search_index_estimated_retained_bytes` | gauge | — | Estimated retained in-memory index bytes. Tarp reports zero. |
| `lantern_search_index_retained_ratio` | gauge | — | Retained/live byte amplification (`retained / max(live, 1)`). |
| `lantern_search_index_rebuild_count` | gauge | — | Completed index rebuilds. |
| `lantern_search_index_last_rebuild_duration_seconds` | gauge | — | Latest rebuild duration. |
| `lantern_search_index_healthy` | gauge | — | Compatibility gauge: 1 only when the local index is healthy. |
| `lantern_search_index_state` | gauge | `state` | One-hot local state (`disabled`, `healthy`, `incomplete`) so degraded/disabled are distinguishable without pprof. |
| `lantern_batch_size` | histogram | `op` | Batch size for plural RPCs (`GetVertices`, `PutVertices`, `DeleteVertices`, `GetEdges`, `AddEdges`, `PutEdges`, `DeleteEdges`). Singular forwarders are NOT instrumented to avoid double-counting. |
| `lantern_get_vertex_hits_total` | counter | — | `GetVertices` key lookups that found a live vertex (present at read time, including a present-but-nil value). Counted once by the plural impl; the singular `GetVertex` forwards through it. Recall hit ratio = `hits / (hits + misses)`. |
| `lantern_get_vertex_misses_total` | counter | — | `GetVertices` key lookups that found no live vertex (absent or expired). The miss side of the vertex recall ratio. |
| `lantern_get_edge_hits_total` | counter | — | `GetEdges` (tail, head) lookups that found a live edge. Counted once by the plural impl; the singular `GetEdge` forwards through it. |
| `lantern_get_edge_misses_total` | counter | — | `GetEdges` (tail, head) lookups that found no live edge (absent or expired). |
| `lantern_validation_rejected_total` | counter | `reason` | Requests rejected by the validation interceptor or service-layer guards. Reasons: `empty_key`, `key_too_long`, `empty_batch`, `batch_too_large`, `nil_item`, `bad_weight`, `step_too_large`, `k_too_large`, `bad_ttl`, `bad_cursor`. Unknown reasons fold onto `unknown`. Pre-warmed at startup. |
| `lantern_rate_limit_rejected_total` | counter | — | RPCs rejected with `ResourceExhausted` by the process-wide token-bucket rate limiter (`LANTERN_RATE_LIMIT_RPS`). |
| `lantern_tombstone_clamp_rejected_total` | counter | — | HLC `Put*` / `Add*` mutations rejected because a newer tombstone or LWW value already covered the key/edge (only counted while `LANTERN_TOMBSTONE_TTL_SECONDS > 0`). |

Tracing is wired via `otelhttp.NewHandler` so every request — Connect,
gRPC-Health-v1, gRPC reflection — produces a server-side span and any
`OTEL_*` env var the OpenTelemetry Go SDK honours will Just Work. Per-call
logging goes through the Connect `LoggingInterceptor` at `info` level on
call entry and exit.

### Structured-log channels (#223)

In addition to the per-call `LoggingInterceptor`, the server emits
targeted `slog` records on the default logger so operators can grep without
standing up a metrics stack:

| Logger message | Level | Trigger | Key attrs |
| --- | --- | --- | --- |
| `slow rpc` | `warn` | Unary or stream handler ran longer than `LANTERN_SLOW_RPC_THRESHOLD_MS`. | `method`, `code`, `duration_ms`, `threshold_ms`; Search adds bounded `search.mode`, `search.phrase`, `search.fuzziness`, `search.prefix_terms`, `search.prefix_present`. |
| `validation rejected` | `debug` | Validation interceptor returned `InvalidArgument` (also bumps `lantern_validation_rejected_total`). | `reason`, `error` |
| `graph cache: gc tick` | `info` | One record per `GraphCache.Watch` tick (always fires, even on empty ticks). | `vertices_expired`, `edges_expired`, `dangling_edges_removed`, `vertices_remaining`, `edges_remaining`, `duration_ms` |
| `anti-entropy: gap exceeds warn threshold` | `warn` | Detected per-origin gap exceeds `LANTERN_ANTI_ENTROPY_GAP_WARN_THRESHOLD`. | `origin`, `gap`, `threshold` |
| `replication pump: peer transition` | `info` / `warn` | Connect / disconnect / snapshot start / snapshot finish. | `peer`, `transition`, `reason` |

### What to watch in production

- **Replication divergence** — `lantern_anti_entropy_gaps_found_total` rising +
  the `anti-entropy: gap exceeds warn threshold` slog line both point at
  the same condition; the metric is the alerting signal, the log is the
  grep target during triage.
- **Back-pressure** — `lantern_rate_limit_rejected_total` and the
  `slow rpc` slog line correlate: rate-limit rejections without slow-RPC
  warnings mean the limiter is saturating ahead of handler latency,
  whereas the inverse means handlers are blocking upstream of the limiter.
- **Hot scans** — `lantern_scan_results` / `lantern_scan_duration_seconds`
  flag clients fan-paging large prefixes; expect to also see `slow rpc`
  records for the same `method`.
- **Slow search** — start with `lantern_search_duration_seconds` p99, then
  compare `lantern_search_phase_duration_seconds{phase}` and
  `lantern_search_work{kind}`. Expansion/dictionary growth points to fuzzy or
  prefix expansion; posting/position growth points to corpus density or phrase
  work; selection/candidate growth points to a broad result set.
- **Search index retention** — a rising
  `lantern_search_index_retained_ratio` with
  `lantern_search_index_state{state="healthy"} == 1` indicates compaction
  pressure; `state="incomplete"` or `lantern_search_config_match == 0` is a
  correctness/readiness problem and should be handled before latency tuning.
- **Recall effectiveness** — `lantern_get_vertex_hits_total` /
  `lantern_get_vertex_misses_total` (and the `_edge_` pair) give a hit
  ratio `hits / (hits + misses)`; a falling ratio means callers are asking
  for keys that have decayed away or were never written — the read-side
  signal for "memory isn't sticking."

## Dependency boundaries (invariants)

- `server/` imports `pb/` and `core/` only — **never** the client SDK.
- If a server-side test needs the client (e.g. a full-stack `bufconn`
  round-trip), put it under [`tests/integration/`](../tests/integration/),
  not in `server/.../_test.go`.
- `service/` has zero imports from `provider/`. Provider composes
  `internal/securitytransport -> internal/authn -> internal/oidc -> internal/security`;
  security transport does not import service, and authn/security have no upward
  transport imports. Shared protobuf wire safeguards live in `internal/rpcwire`.
- `service/ -> internal/dataruntime` separates Connect framing from data execution.
  Backup consumes runtime-owned capture/restore contracts; the runtime imports
  neither service nor backup. See [ownership and lock order](../docs/data-runtime-ownership.md).
- `internal/dataruntime -> internal/query` delegates bounded search and retained result paging.
  Query consumes a narrow Reader; the executor retains consistent graph and relay cuts,
  authorized contexts, namespace cursor bindings and payload detachment. Fresh
  search captures may retry; retained page reads run at most once.

See [AGENTS.md](../AGENTS.md) for the full dependency graph and release
contract. The server module is **never tagged independently** — it ships
under the root `vX.Y.Z` tag.
