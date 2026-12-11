# Lantern server environment variables

<!-- GENERATED FILE - do not edit. Regenerate with `make envdoc` (or `go generate ./...`). -->

Live `LANTERN_*` settings are generated from the envconfig
registry (#847). A set-but-malformed value logs a startup warning and falls
back to its default; an unknown `LANTERN_*` name logs a typo warning; with
`LANTERN_STRICT_CONFIG=true` either condition fails boot. An explicitly empty
value is treated as unset for the non-string kinds. The MCP server's
`LANTERN_MCP_*` namespace belongs to that process and is not listed here.
Search projection, membership, error, TTL, cursor, and HA semantics are
canonical in the [SearchVertices contract](search.md).

The public and replication handlers share the message-size limits. Before a
local or relayed mutation is published, Lantern verifies that its exact binary
full-mutation `SubscribeResponse` and the largest receiver-local relay of any
receipt envelope fit `LANTERN_MAX_SEND_MSG_BYTES`; an oversize frame is rejected
with `ResourceExhausted` before committing graph, receipt, relay or origin state.
Startup also fails if a retained frame or its maximal relay exceeds a newly
lowered send cap. `LANTERN_MAX_RECV_MSG_BYTES` remains an independent
request cap, so a request that fits it may still be rejected after response
projection. Receipt bodies and receipt wire frames each have an 8 MiB ceiling.
The configured send cap also applies. Every
full-mutation Subscribe consumer must accept its sender's admitted maximum;
use compatible peer read limits. Full-mutation Subscribe requires binary
protobuf (not gRPC-Web text); identity-only ProtoJSON remains supported.
Snapshot keeps its independent bounded transport contract.
In OFF mode, public API and browser Data requests reserve decoding credit
before reading the body. They share 2 GiB of capacity for input buffers,
decoding, response encoding and compression. Uncompressed requests with
a known length and unary Connect or native gRPC bodies reserve for their own bytes.
Public API and browser `WatchChanges` streams borrow bytes from the same pool
for request decoding, live relay queues and frame encoding.
VALUE streams also reserve before fetching each stored Vertex attachment.
Their existing 28-second limit also bounds stalled native reads and writes.
Stored `GetVertex`, `GetVertices` and `ScanVertices` also reserve from this pool before
fetching Vertex attachments. Point reads also reserve before making
duplicate result copies. In both OFF and OIDC, these point and scan reads return
their fetch and decode workspace after the winning cut closes and response
assembly finishes. Detached results and cursors retain their credit through HTTP
handler return. On stored full-Vertex Search, the request reserves
before loading ranked attachments and cloning a retained cursor page.
Stored Illuminate reserves during Vertex loads and before constructing its
reduced Graph response.
Each response reserves credit based on its uncompressed encoding size before
encoding starts. The request retains its largest encoding reservation through HTTP
handler return. If Connect compresses a message, the configured send limit
applies to the compressed bytes. A full reservation pool returns
`ResourceExhausted`. Compression, payload bytes and decoded structures have
independent limits. Health and control routes do not use this Data pool.
In OIDC mode, stored Vertex reads and VALUE changes reserve materialization
from the protected listener's existing request and connection pool. It reserves
the configured encoding allowance at request entry and
checks authority at final output.

Authentication and peer trust settings are validated strictly even when general strict mode is off.
An explicitly empty authentication setting is configured, not absent. Retired bearer options fail startup.
HA uses a separate TLS 1.3 mTLS listener, signed membership and pinned workload identities in both OFF and OIDC.
Public tokens and browser cookies never admit a peer. OIDC also requires current short policy authority;
namespace isolation alone does not prove asynchronous policy freshness. See [ADR 0012](decisions/0012-oidc-prefix-rbac.md).

| Variable | Type | Default | Description |
|---|---|---|---|
| `LANTERN_ANTI_ENTROPY_GAP_WARN_THRESHOLD` | int | `1024` | Origin-seq gap size above which the anti-entropy sweep logs a warning. |
| `LANTERN_ANTI_ENTROPY_INTERVAL_MS` | int | `30000` | Anti-entropy sweep cadence in milliseconds. |
| `LANTERN_ANTI_ENTROPY_SUBSCRIBE_TIMEOUT_MS` | int | `30000` | Per-peer anti-entropy catch-up subscribe timeout in milliseconds. |
| `LANTERN_AUTH_MODE` | string | `off` | Authentication mode: off (default) or oidc. OFF has anonymous data and unavailable security management; complete OIDC configuration enables Role-only RBAC. Empty/unknown modes, partial trust settings and retired authentication options fail startup. |
| `LANTERN_BACKUP_DIR` | string | (empty) | Destination directory for private recovery points. |
| `LANTERN_BACKUP_ENABLED` | bool | `false` | Periodically produce private recovery points containing a native Tarp image and a verified cut. Requires LANTERN_BACKUP_DIR. |
| `LANTERN_BACKUP_INSTANCE_ID` | string | (empty) | Stable producer identity for backup discovery and retention. Defaults to the hostname. |
| `LANTERN_BACKUP_INTERVAL` | duration | `5m0s` | Backup production cadence (Go duration). |
| `LANTERN_BACKUP_RESTORE_ON_START` | bool | `true` | Allow standalone GraphOnly startup to recover a missing data directory from this instance’s newest private point. Replicated GraphOnly startup and Receipt restart require an existing Graph store. Use restore-graph-store with an independent final cut for destructive loss. |
| `LANTERN_BACKUP_RESTORE_REQUIRED` | bool | `false` | In standalone GraphOnly mode, require an initialized Graph store, including one restored from a private recovery point. Receipt fresh initialization rejects required restore. |
| `LANTERN_BACKUP_RETAIN` | int | `3` | How many valid backups owned by this instance to keep, newest first (0 keeps all). |
| `LANTERN_BACKUP_SNAPSHOT_MAX_LIFETIME` | duration | `0s` | Maximum lifetime of a stored public logical BackupSnapshot, including blocked writes (0s = no server-imposed lifetime). |
| `LANTERN_BLOCK_PROFILE_RATE` | int | `0` | runtime.SetBlockProfileRate in nanoseconds between samples (0 = disabled). |
| `LANTERN_CDC_CURSOR_KEY_RING_FILE` | string | (empty) | Absolute private JSON key ring with current_version and up to four versioned 32-byte lowercase-hex AEAD keys. Required for protected or HA CDC and shared across its replicas. |
| `LANTERN_CDC_ENABLED` | string | `true` | Exact true or false. Enables public scoped WatchChanges; never enables private Subscribe on the public listener. |
| `LANTERN_COMMIT` | string | (empty) | Overrides the commit label reported in lantern_build_info. |
| `LANTERN_CORS_ALLOWED_ORIGINS` | string | (empty) | Comma-separated browser origins allowed by CORS (e.g. the admin SPA origin); empty disables CORS. |
| `LANTERN_DATA_AUTHOR_CUSTODY_FILE` | string | (empty) | Absolute independent checkpoint for a D4-enrolled Graph. Required for every configured native data peer listener, explicit enrolled restore, and stopped-node author commands. Keep it outside Graph, Search, and Backup storage. |
| `LANTERN_DATA_AUTHOR_GENESIS_CERTIFICATE_FILE` | string | (empty) | Absolute clean path to the signed empty genesis certificate for an explicitly enrolled native peer's first start. OIDC requires initialized provisioned authority. Requires the roster file. Both settings can be removed after activation. A retry with both settings requires the exact already selected genesis and roster. |
| `LANTERN_DATA_AUTHOR_GENESIS_ROSTER_FILE` | string | (empty) | Absolute clean path to the exact signed data membership roster named by the first-start genesis certificate. Set both genesis files together. |
| `LANTERN_DATA_AUTHOR_SNAPSHOT_ARTIFACT_FILE` | string | (empty) | Absolute private file holding the exact operator-approved Snapshot of this donor's selected D4 successor. Set with LANTERN_DATA_AUTHOR_SNAPSHOT_SPOOL_DIR to publish over the private workload listener. |
| `LANTERN_DATA_AUTHOR_SNAPSHOT_SPOOL_DIR` | string | (empty) | Absolute resolved pre-existing 0700 directory reserved for sealing one authored Snapshot. Use a directory dedicated to donor publication. The ordinary Snapshot staging limit also bounds the exported artifact. |
| `LANTERN_DATA_DIR` | string | `tarp.db` | Node-owned Tarp database directory for graph, replication and optional receipts. Reuse the same volume on restart. Each node needs a separate directory. |
| `LANTERN_DEFAULT_TTL_SECONDS` | int | `60` | Reported in GetServerStatus and startup logs only; RPC writes without an expiration are permanent (decay is opt-in per write, #523). |
| `LANTERN_DELETE_BY_PREFIX_DEFAULT_LIMIT` | uint32 | `10000` | Deletion cap used when DeleteVerticesByPrefix leaves limit unset. |
| `LANTERN_DELETE_BY_PREFIX_MAX_LIMIT` | uint32 | `100000` | Ceiling DeleteVerticesByPrefix's limit is clamped to. |
| `LANTERN_DRAIN_DELAY_SECONDS` | int | `0` | Zero-drop rolling-update window: keep serving this long after readiness flips NOT_SERVING (0 = disabled). |
| `LANTERN_GC_EDGE_BUDGET` | int | `0` | Maximum tails examined per tick for zero-weight or dangling Edge cleanup (0 = full sweep). Lantern durable TTL reclamation uses its own row and byte batches. |
| `LANTERN_GC_INTERVAL_SECONDS` | int | `60` | Interval in seconds for online TTL reclamation and the Edge cleanup sweep. |
| `LANTERN_GRAPH_MIXED_ROW_RUN_SCRATCH_BYTES` | int | `0` | Optional logical byte limit for overlapping GraphStore sort-run files of a new local receipt-backed MutateGraph. Zero disables the limit. Applies to serving after fresh initialization or restart; ordinary in-memory coalescing remains available. |
| `LANTERN_GRAPH_READ_WORK_LIMIT` | uint64 | `1000000` | Positive per-request bound on range seeks, physical key visits, and attachment or Source probes for durable GetEdges, Scan, Count, prefix Delete discovery (including dry-run), and Edge Create collision or replacement proof. Skipped rows and publication retries consume the same budget. |
| `LANTERN_GRAPH_SNAPSHOT_SPOOL_DIR` | string | (empty) | Canonical resolved absolute path to a pre-existing private 0700 directory owned by the server identity for graph-only Snapshot staging; symlink components are rejected. Required with the private peer plane in graph-only mode; configure a dedicated spool path. Pump and anti-entropy share one installer; each attempt takes the directory owner lease. |
| `LANTERN_GRAPH_SNAPSHOT_SPOOL_MAX_DISK_BYTES` | string | `0` | Positive logical disk budget for graph-only Snapshot frame, index, sort and merge files, charged in 4096-byte extents plus 4096 bytes per file including the owner lease. Required with the spool directory; zero/empty settings disable staging only when graph-only HA is disabled. Staged data remains invisible until the active Tarp generation changes. |
| `LANTERN_GRAPH_SNAPSHOT_SPOOL_MAX_FRAME_BYTES` | string | `0` | Positive finite graph-only Snapshot protobuf frame limit, no larger than the configured disk allowance, required with an explicit spool directory and disk budget. Decoded frame, contribution rows and per-frame maps consume additional memory; this is not a whole-heap quota. Independent of public request/send caps. |
| `LANTERN_GRAPH_TARP_BTREE_MEMORY_BUDGET_BYTES` | int | `0` | Node-owned Graph Tarp B+tree workspace in bytes, including maintenance. The minimum is 1 MiB. Zero selects the engine default (128 MiB). Used by serving and offline Graph commands. |
| `LANTERN_GRAPH_TARP_VALUE_CACHE_BUDGET_BYTES` | int | `0` | Node-owned Graph Tarp logical value LRU budget in bytes. The minimum is 33 MiB plus 80 bytes to preserve record admission. Zero selects the engine default (128 MiB). Used by serving and offline Graph commands. |
| `LANTERN_ILLUMINATE_MAX_K` | int | `1024` | Upper bound on the Illuminate k parameter. |
| `LANTERN_ILLUMINATE_MAX_STEP` | int | `16` | Upper bound on the Illuminate BFS step parameter. |
| `LANTERN_LLM_API_KEY` | string | (empty) | Secret for LANTERN_LLM_AUTH=api-key; leave empty for the token auth modes. |
| `LANTERN_LLM_AUTH` | string | `api-key` | Credential mode (#826/#854): api-key (default) | azure-managed-identity | azure-client-secret | google-adc | google-service-account. Token modes inject a credentialed HTTP client and run with an empty API key. |
| `LANTERN_LLM_AZURE_CLIENT_ID` | string | (empty) | Entra application (client) id for auth=azure-client-secret. |
| `LANTERN_LLM_AZURE_CLIENT_SECRET` | string | (empty) | Entra client secret for auth=azure-client-secret. |
| `LANTERN_LLM_AZURE_TENANT_ID` | string | (empty) | Entra tenant for auth=azure-client-secret. |
| `LANTERN_LLM_BASE_URL` | string | (empty) | Endpoint override: Azure OpenAI resource URL, OpenAI-compatible gateway, region-pinned Gemini, etc. |
| `LANTERN_LLM_GOOGLE_CREDENTIALS_FILE` | string | (empty) | Service-account key file path for auth=google-service-account (google-adc reads the ambient environment instead). |
| `LANTERN_LLM_MAX_TOKENS` | int | `0` | Max output tokens per generation (0 = provider default). |
| `LANTERN_LLM_MODEL` | string | (empty) | Provider model id (required unless provider=disabled). |
| `LANTERN_LLM_PROVIDER` | string | `disabled` | LLM backend for server-side features (#828): disabled (default) | openai | anthropic | gemini. disabled composes the server without any LLM. |
| `LANTERN_LOG_FORMAT` | string | `json` | Log output format: json or text. |
| `LANTERN_LOG_LEVEL` | level | `info` | Structured-log level: debug, info, warn, or error. |
| `LANTERN_MAX_BATCH_SIZE` | int | `10000` | Maximum items accepted per batch RPC (Put/Get/Add/Delete plural forms and receipt status lookups). Receipt status lookups retain a hard 10,000-item ceiling when this value is higher or unlimited. |
| `LANTERN_MAX_CONCURRENT_STREAMS` | uint32 | `1024` | HTTP/2 max concurrent streams per connection (0 = unlimited). |
| `LANTERN_MAX_EDGES` | int | `0` | Soft local-admission cap on the conservative edge footprint: live edges plus retained Put barriers (0 = unlimited). A live additive edge coexisting with a barrier counts twice, and charging born-expired Put barriers prevents a cap bypass. This intentionally overlaps the separate causal-identity budget; replication apply and backup restore bypass it. |
| `LANTERN_MAX_EDGE_CAUSAL_ENTRIES` | int | `0` | Hard atomic local-origin admission budget over the exact retained edge causal-identity union (live HLC floor, Put barrier, or Delete tombstone); 0 = unlimited. Replication apply bypasses the limit for convergence and can report over-limit. |
| `LANTERN_MAX_KEY_LEN` | int | `1024` | Maximum accepted vertex-key length in bytes. |
| `LANTERN_MAX_RECV_MSG_BYTES` | int | `16777216` | Maximum accepted request size per Protobuf message. OFF public Data routes use up to 64 MiB, including when set to 0. OIDC requires a finite positive setting. A signed private listener requires a limit that fits a native Resume header and Origin row. |
| `LANTERN_MAX_REPLICATION_LAG` | int | `10000` | Readiness gate: maximum tolerated replication lag (entries) before /readyz reports not ready. |
| `LANTERN_MAX_SEND_MSG_BYTES` | int | `16777216` | Maximum produced response size per Protobuf message (0 = unlimited without a signed private listener). Signed private replication requires a finite positive setting, certified against actual binary SubscribeResponse frames and maximal receiver-local receipt relays. |
| `LANTERN_MAX_VERTEX_CAUSAL_ENTRIES` | int | `0` | Hard atomic local-origin admission budget over the exact retained vertex causal-identity union (live HLC floor, Put barrier, or Delete tombstone); 0 = unlimited. Replication apply bypasses the limit for convergence and can report over-limit. |
| `LANTERN_MAX_VERTICES` | int | `0` | Soft local-admission cap on the conservative vertex footprint: live vertices plus retained Put barriers (0 = unlimited). Charging born-expired Put barriers prevents a cap bypass. This intentionally overlaps the separate causal-identity budget; replication apply and backup restore bypass it, and edge admission conservatively assumes both endpoints may be new. |
| `LANTERN_METRICS_ADDR` | string | `:9090` | host:port for the /metrics + /healthz + /readyz HTTP listener (empty disables it). |
| `LANTERN_MUTATION_LOG_CAPACITY` | int | `100000` | Replication mutation-log ring capacity in entries; size for peak_cluster_rps x retention_seconds. |
| `LANTERN_MUTATION_LOG_RETAINED_BYTES` | int | `0` | Logical key and value byte cap for the selected durable relay suffix. Zero uses only the entry limit. Positive values must be at least 33 MiB. |
| `LANTERN_MUTATION_LOG_SUBSCRIBER_BUFFER` | int | `512` | Per-subscriber outbound channel depth; a subscriber that falls further behind is gapped. |
| `LANTERN_MUTEX_PROFILE_FRACTION` | int | `0` | runtime.SetMutexProfileFraction sampling rate (0 = disabled; has runtime cost). |
| `LANTERN_NODE_ID` | string | (empty) | Stable nonzero 32-hex-char (16-byte) Graph Origin. Native peer mode generates and binds it with data-author init. A supplied identity must match the native state. Standalone Receipt requires an explicit matching identity. |
| `LANTERN_PEERS` | string | (empty) | Legacy peer setting. HA uses the dedicated workload listener and signed membership; static/DNS origins and legacy credentials are rejected. |
| `LANTERN_PEER_CA_FILE` | string | (empty) | Legacy peer setting. HA uses the dedicated workload listener and signed membership; static/DNS origins and legacy credentials are rejected. |
| `LANTERN_PEER_CERT_FILE` | string | (empty) | Absolute workload certificate with the approved URI SAN and pinned SPKI. Separate from public TLS identity. |
| `LANTERN_PEER_CLIENT_CERT_FILE` | string | (empty) | Legacy peer setting. HA uses the dedicated workload listener and signed membership; static/DNS origins and legacy credentials are rejected. |
| `LANTERN_PEER_CLIENT_KEY_FILE` | string | (empty) | Legacy peer setting. HA uses the dedicated workload listener and signed membership; static/DNS origins and legacy credentials are rejected. |
| `LANTERN_PEER_DEFAULT_PORT` | string | `50051` | Legacy peer setting. HA uses the dedicated workload listener and signed membership; static/DNS origins and legacy credentials are rejected. |
| `LANTERN_PEER_DEPLOYMENT` | string | (empty) | Nonzero deployment ID, exactly 32 lowercase hexadecimal characters, bound into signed membership. |
| `LANTERN_PEER_DISCOVERY` | string | `static` | Legacy peer setting. HA uses the dedicated workload listener and signed membership; static/DNS origins and legacy credentials are rejected. |
| `LANTERN_PEER_DISCOVERY_INTERVAL_MS` | int | `10000` | Legacy peer setting. HA uses the dedicated workload listener and signed membership; static/DNS origins and legacy credentials are rejected. |
| `LANTERN_PEER_DNS_NAME` | string | (empty) | Legacy peer setting. HA uses the dedicated workload listener and signed membership; static/DNS origins and legacy credentials are rejected. |
| `LANTERN_PEER_KEY_FILE` | string | (empty) | Absolute private workload key matching the admitted certificate. |
| `LANTERN_PEER_LISTEN_ADDR` | string | (empty) | Dedicated private workload host:port. Enables only replication peer APIs, with TLS 1.3 and mutual certificates. Private OFF on Linux amd64/arm64 and Darwin arm64 also requires the declared read-only `/etc/ntp.conf` input (`server time.asia.apple.com`); OIDC borrows authority time. Standalone OFF has no source dependency. |
| `LANTERN_PEER_MEMBERSHIP_FILE` | string | (empty) | Absolute signed operator membership manifest; reloaded periodically. At most a ten-minute lifetime. |
| `LANTERN_PEER_MEMBERSHIP_MODE` | string | (empty) | Private durable membership mode: fresh or resume. Retained floors prevent rollback. |
| `LANTERN_PEER_MEMBERSHIP_STATE_FILE` | string | (empty) | Absolute owned membership floor/recovery path for this workload. |
| `LANTERN_PEER_OPERATOR_PUBLIC_KEY_FILE` | string | (empty) | Absolute pinned Ed25519 operator SPKI key verifying membership; serving nodes never need its private key. |
| `LANTERN_PEER_TRUST_CA_FILE` | string | (empty) | Absolute CA bundle for the private mTLS domain; public credentials cannot grant workload membership. |
| `LANTERN_PEER_WORKLOAD_ID` | string | (empty) | Exact operator-approved SPIFFE URI identity for this node; independent of HLC NodeID and public identities. |
| `LANTERN_PORT` | int | `6380` | TCP port of the primary Connect listener (h2c without TLS, HTTPS when TLS is configured). |
| `LANTERN_PPROF_ENABLED` | bool | `false` | Mount /debug/pprof/* on the metrics listener (keep the listener internal-only). |
| `LANTERN_PUMP_BACKOFF_MAX_MS` | int | `30000` | Reconnect backoff ceiling, in milliseconds. |
| `LANTERN_PUMP_BACKOFF_MIN_MS` | int | `250` | Initial reconnect backoff after a peer session error, in milliseconds. |
| `LANTERN_RATE_LIMIT_BURST` | int | `0` | Token-bucket burst size; when unset or <= 0 it resolves to 2x LANTERN_RATE_LIMIT_RPS. |
| `LANTERN_RATE_LIMIT_RPS` | float | `0` | Process-wide token-bucket refill rate in requests/second (0 disables rate limiting). |
| `LANTERN_RECEIPT_EPOCH` | string | (empty) | Nonzero 32-hex-character deployment epoch required by fresh/restart mode and immutable for restart. |
| `LANTERN_RECEIPT_MAX_BYTES` | int | `0` | Positive retained-receipt logical-byte cap required by fresh/restart mode and immutable for restart. |
| `LANTERN_RECEIPT_MAX_ENTRIES` | int | `0` | Positive retained-receipt entry cap required by fresh/restart mode and immutable for restart. |
| `LANTERN_RECEIPT_MODE` | string | `graph-only` | Select graph-only (default), standalone fresh Receipt initialization or Receipt restart. Native peer mode initializes its Receipt ledger through stopped D4 author enrollment and serves with restart. GetReceiptCapability reports the operations enabled by the certified endpoint. |
| `LANTERN_RECEIPT_RETENTION` | duration | `0s` | Receipt retention policy required by fresh/restart mode: a millisecond-aligned Go duration from 1h through 720h, immutable for restart. |
| `LANTERN_REFLECTION` | bool | `true` | Serve gRPC server reflection on the primary listener. |
| `LANTERN_SCAN_DEFAULT_LIMIT` | uint32 | `1000` | Page size used when a Scan* request leaves limit unset. |
| `LANTERN_SCAN_MAX_LIMIT` | uint32 | `10000` | Ceiling a Scan* request's limit is clamped to. |
| `LANTERN_SEARCH_COMPACTION_MIN_RETIRED` | int | `10000` | Minimum retired term/ordinal slots before ratio-triggered compaction. |
| `LANTERN_SEARCH_COMPACTION_RATIO` | float | `2` | Retained-to-live high-water ratio that triggers index compaction. |
| `LANTERN_SEARCH_CURSOR_TTL_SECONDS` | int | `60` | Lifetime of an endpoint-sticky bounded search session and its signed cursors. |
| `LANTERN_SEARCH_DEFAULT_LIMIT` | uint32 | `100` | Ranked-hit count used when SearchVertices leaves limit unset. |
| `LANTERN_SEARCH_DEFAULT_MIN_SHOULD` | uint32 | `1` | Minimum-should-match count applied when the mode resolves to min-should but the request leaves it 0. |
| `LANTERN_SEARCH_DEFAULT_MODE` | string | `any` | Match mode applied when a SearchVertices request omits it: any (OR), all (AND), or min-should. Validated at startup — an unrecognised value fails boot. |
| `LANTERN_SEARCH_ENABLED` | bool | `true` | Build the full-text search index and serve SearchVertices (off = FAILED_PRECONDITION). |
| `LANTERN_SEARCH_MAX_DICTIONARY_VISITS` | int | `1000000` | Maximum dictionary candidates inspected by one search. |
| `LANTERN_SEARCH_MAX_DOCUMENT_BYTES` | int | `1048576` | Maximum UTF-8 bytes in one projected search document before analysis. |
| `LANTERN_SEARCH_MAX_DOCUMENT_TERMS` | int | `100000` | Maximum distinct analyzed terms in one search document. |
| `LANTERN_SEARCH_MAX_DOCUMENT_TOKENS` | int | `250000` | Maximum analyzed tokens produced by one search document. |
| `LANTERN_SEARCH_MAX_EXPIRATION_VISITS` | int | `100000` | Maximum expired documents purged by one search attempt. |
| `LANTERN_SEARCH_MAX_IN_FLIGHT` | int | `32` | Maximum concurrent fresh Search requests, including requests waiting for an active Snapshot or derived-index publication. Excess requests fail immediately. Cursor pages use retained session limits. |
| `LANTERN_SEARCH_MAX_LIMIT` | uint32 | `1000` | Ceiling SearchVertices' limit is clamped to. |
| `LANTERN_SEARCH_MAX_LIVE_POSTINGS` | int | `50000000` | Maximum live term-document posting entries. |
| `LANTERN_SEARCH_MAX_LIVE_TERMS` | int | `5000000` | Maximum distinct terms retained across the live search index. |
| `LANTERN_SEARCH_MAX_POSITION_ENTRIES` | int | `50000000` | Maximum live positional entries when search positions are enabled. |
| `LANTERN_SEARCH_MAX_POSITION_VISITS` | int | `10000000` | Maximum positional entries inspected by one search. |
| `LANTERN_SEARCH_MAX_POSTING_VISITS` | int | `10000000` | Maximum posting entries inspected by one search. |
| `LANTERN_SEARCH_MAX_QUERY_BYTES` | int | `16384` | Maximum UTF-8 bytes accepted in one search query. |
| `LANTERN_SEARCH_MAX_QUERY_TERMS` | int | `1024` | Maximum distinct analyzed terms in one search query. |
| `LANTERN_SEARCH_MAX_SESSIONS` | int | `128` | Maximum live search pagination sessions retained by one endpoint; least-recently-used sessions are evicted. |
| `LANTERN_SEARCH_MAX_SESSION_BYTES` | int | `67108864` | Aggregate byte budget for retained search-session hits on one endpoint. |
| `LANTERN_SEARCH_MAX_SESSION_HITS` | int | `10000` | Maximum ranked hits retained by one search session; must exceed LANTERN_SEARCH_MAX_LIMIT. |
| `LANTERN_SEARCH_POSITIONS` | bool | `true` | Record positional postings so phrase queries verify adjacency and the proximity boost ranks tight matches higher. Off drops the position store: phrase=true fails closed with FAILED_PRECONDITION / SEARCH_POSITIONS_DISABLED instead of returning unordered matches. |
| `LANTERN_SEARCH_TARP_BTREE_MEMORY_BUDGET_BYTES` | int | `0` | Derived Search Tarp B+tree workspace in bytes. The minimum is 1 MiB. Zero selects the engine default (128 MiB). |
| `LANTERN_SEARCH_TARP_VALUE_CACHE_BUDGET_BYTES` | int | `0` | Derived Search Tarp logical value LRU budget in bytes. The minimum is 4 MiB plus 80 bytes to preserve record admission. Zero selects the engine default (128 MiB). |
| `LANTERN_SEARCH_TIMEOUT_MS` | int | `5000` | Server-side deadline applied to every SearchVertices attempt. |
| `LANTERN_SECURITY_CONFIG_JSON` | string | (empty) | Required complete declarative OIDC input (at most 120 KiB) for provision-security, init-security and every start/restart: public origin, material_root, persistence root, target platform, fixed nodes, initial administrator and an explicit issuers array. Current Issuer profiles, secrets, TLS, roots/private origins and exact proxy boundaries come from this supplied input. Durable material stores identity/trust only; normal startup requires intact state and never falls back to a saved configuration. Issuer changes reconcile through certified native authority before readiness and add no Principals/Roles/grants. Never log this value or mix it with separate OIDC/security, TLS-file or CDC settings. OFF rejects any present input. |
| `LANTERN_SHUTDOWN_TIMEOUT_SECONDS` | int | `30` | Graceful-shutdown drain budget for in-flight requests before a hard close. |
| `LANTERN_SLOW_RPC_THRESHOLD_MS` | int | `500` | RPCs slower than this emit a warn-level "slow rpc" log line (0 disables). |
| `LANTERN_STORAGE_VOLUME_BUDGET_BYTES` | uint64 | `0` | Per-filesystem cap on concurrent accounted scratch bytes within the Server process (0 disables shared admission). Covers the exact prepared native Backup image and cut metadata allowance, GraphOnly and Receipt Snapshot receive spools, and sort runs, staged input and candidate DATA for fresh prepared Graph and Receipt publication. Also covers relationship proof spills during namespaced native Receipt Snapshot receive, retired Receipt union proof spills and replay spools during installation, counted Resume donor proof sort runs, and overlapping Origin recovery images for fresh local and peer writers and fresh native Snapshot selection. An underfit Backup refuses before copy or pruning. Startup and repair of an accepted Original use separate Origin accounting. This cap is not physical preallocation: filesystem space for startup, index and publication metadata, other verification workspace, published data and retained backups have independent requirements. |
| `LANTERN_STRICT_CONFIG` | bool | `false` | Refuse to boot when any LANTERN_* value is malformed or an unknown LANTERN_* variable is set. |
| `LANTERN_TLS_CERT_FILE` | string | (empty) | PEM certificate path; setting cert + key enables TLS on the public primary listener. Private workload mTLS uses its separate identity and trust settings. |
| `LANTERN_TLS_CLIENT_CA_FILE` | string | (empty) | PEM client-CA bundle path; setting it additionally enables mTLS client verification. |
| `LANTERN_TLS_KEY_FILE` | string | (empty) | PEM private-key path; pairs with LANTERN_TLS_CERT_FILE. |
| `LANTERN_TOMBSTONE_TTL` | duration | `8760h0m0s` | Delete-tombstone retention window (D4) and upper bound on caller-supplied expirations. A tombstone consumes one causal-identity entry until expiration; an equal/newer write can transition the same identity between live floor, Put barrier, and tombstone without consuming another slot. |
| `LANTERN_TRAVERSAL_MAX_PUSHES` | int | `1000000` | Maximum PPR/PageRank-Nibble forward pushes per Illuminate call; exhaustion returns RESOURCE_EXHAUSTED, never a partial result. |
| `LANTERN_TRAVERSAL_MAX_RESULTS` | int | `1024` | Maximum PPR star members or local-community members returned by Illuminate; wire top_n=0/max_size=0 resolve to this cap. |
| `LANTERN_TRAVERSAL_MAX_TOUCHED_EDGES` | int | `10000000` | Maximum adjacency entries scanned by PPR/PageRank-Nibble per Illuminate call; exhaustion returns RESOURCE_EXHAUSTED. |
| `LANTERN_TRAVERSAL_TIMEOUT_MS` | int | `5000` | Server-side wall-clock budget for Illuminate traversals in milliseconds (default 5000; 0 explicitly disables it); expiry surfaces as DEADLINE_EXCEEDED. |
| `LANTERN_VERSION` | string | (empty) | Overrides the version label reported in lantern_build_info and GetServerStatus. |

## Retired authentication settings

These names are documentation-only metadata, not live parsed settings or defaults.
Any explicit retired authentication key, including an empty value, is rejected
before configuration is published in both OFF and OIDC, even when general strict mode is off.
Unknown or case-variant `LANTERN_AUTH_*` keys are also rejected. Remove these settings.

| Retired variable | Guidance |
|---|---|
| `LANTERN_AUTH_EXEMPT_REFLECTION` | The static-token reflection exemption is unsupported. OIDC reflection requires current schema.read authority. |
| `LANTERN_AUTH_TOKENS` | Static token lists are unsupported. Use current OIDC API or named machine credentials. |
