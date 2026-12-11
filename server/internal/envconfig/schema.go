package envconfig

import (
	"log/slog"
	"maps"
	"time"
)

// Setting describes one input and uses a Reader to track its use and diagnostics.
type Setting[T any] struct {
	key          string
	defaultValue T
	parse        func(*Reader, string, T) T
}

func setting[T any](key string, fallback T, parse func(*Reader, string, T) T) Setting[T] {
	return Setting[T]{key: key, defaultValue: fallback, parse: parse}
}

func (s Setting[T]) Key() string { return s.key }

func (s Setting[T]) Default() T { return s.defaultValue }

func (s Setting[T]) Read(reader *Reader) T {
	return s.parse(reader, s.key, s.defaultValue)
}

// The Server schema is ordered by variable name. Loaders keep the semantic
// validation that depends on multiple settings or on the operating mode.
var (
	AntiEntropyGapWarnThreshold     = setting[int]("LANTERN_ANTI_ENTROPY_GAP_WARN_THRESHOLD", 1024, (*Reader).Int)
	AntiEntropyIntervalMS           = setting[int]("LANTERN_ANTI_ENTROPY_INTERVAL_MS", 30_000, (*Reader).Int)
	AntiEntropySubscribeTimeoutMS   = setting[int]("LANTERN_ANTI_ENTROPY_SUBSCRIBE_TIMEOUT_MS", 30_000, (*Reader).Int)
	AuthMode                        = setting[string]("LANTERN_AUTH_MODE", "off", (*Reader).String)
	BackupDir                       = setting[string]("LANTERN_BACKUP_DIR", "", (*Reader).String)
	BackupEnabled                   = setting[bool]("LANTERN_BACKUP_ENABLED", false, (*Reader).Bool)
	BackupInstanceID                = setting[string]("LANTERN_BACKUP_INSTANCE_ID", "", (*Reader).String)
	BackupInterval                  = setting[time.Duration]("LANTERN_BACKUP_INTERVAL", 5*time.Minute, (*Reader).Duration)
	BackupRestoreOnStart            = setting[bool]("LANTERN_BACKUP_RESTORE_ON_START", true, (*Reader).Bool)
	BackupRestoreRequired           = setting[bool]("LANTERN_BACKUP_RESTORE_REQUIRED", false, (*Reader).Bool)
	BackupRetain                    = setting[int]("LANTERN_BACKUP_RETAIN", 3, (*Reader).Int)
	BackupSnapshotMaxLifetime       = setting[time.Duration]("LANTERN_BACKUP_SNAPSHOT_MAX_LIFETIME", 0, (*Reader).Duration)
	BlockProfileRate                = setting[int]("LANTERN_BLOCK_PROFILE_RATE", 0, (*Reader).Int)
	CDCCursorKeyRingFile            = setting[string]("LANTERN_CDC_CURSOR_KEY_RING_FILE", "", (*Reader).String)
	CDCEnabled                      = setting[string]("LANTERN_CDC_ENABLED", "true", (*Reader).String)
	Commit                          = setting[string]("LANTERN_COMMIT", "", (*Reader).String)
	CORSAllowedOrigins              = setting[string]("LANTERN_CORS_ALLOWED_ORIGINS", "", (*Reader).String)
	DataAuthorCustodyFile           = setting[string]("LANTERN_DATA_AUTHOR_CUSTODY_FILE", "", (*Reader).String)
	DataAuthorSnapshotArtifactFile  = setting[string]("LANTERN_DATA_AUTHOR_SNAPSHOT_ARTIFACT_FILE", "", (*Reader).String)
	DataAuthorSnapshotSpoolDir      = setting[string]("LANTERN_DATA_AUTHOR_SNAPSHOT_SPOOL_DIR", "", (*Reader).String)
	DataDir                         = setting[string]("LANTERN_DATA_DIR", "tarp.db", (*Reader).String)
	DefaultTTLSeconds               = setting[int]("LANTERN_DEFAULT_TTL_SECONDS", 60, (*Reader).Int)
	DeleteByPrefixDefaultLimit      = setting[uint32]("LANTERN_DELETE_BY_PREFIX_DEFAULT_LIMIT", 10000, (*Reader).Uint32)
	DeleteByPrefixMaxLimit          = setting[uint32]("LANTERN_DELETE_BY_PREFIX_MAX_LIMIT", 100000, (*Reader).Uint32)
	DrainDelaySeconds               = setting[int]("LANTERN_DRAIN_DELAY_SECONDS", 0, (*Reader).Int)
	GCEdgeBudget                    = setting[int]("LANTERN_GC_EDGE_BUDGET", 0, (*Reader).Int)
	GCIntervalSeconds               = setting[int]("LANTERN_GC_INTERVAL_SECONDS", 60, (*Reader).Int)
	GraphMixedRowRunScratchBytes    = setting[int]("LANTERN_GRAPH_MIXED_ROW_RUN_SCRATCH_BYTES", 0, (*Reader).Int)
	GraphSnapshotSpoolDir           = setting[string]("LANTERN_GRAPH_SNAPSHOT_SPOOL_DIR", "", (*Reader).String)
	GraphSnapshotSpoolMaxDiskBytes  = setting[string]("LANTERN_GRAPH_SNAPSHOT_SPOOL_MAX_DISK_BYTES", "0", (*Reader).String)
	GraphSnapshotSpoolMaxFrameBytes = setting[string]("LANTERN_GRAPH_SNAPSHOT_SPOOL_MAX_FRAME_BYTES", "0", (*Reader).String)
	GraphTarpBTreeBudget            = setting[int]("LANTERN_GRAPH_TARP_BTREE_MEMORY_BUDGET_BYTES", 0, (*Reader).Int)
	GraphTarpValueBudget            = setting[int]("LANTERN_GRAPH_TARP_VALUE_CACHE_BUDGET_BYTES", 0, (*Reader).Int)
	IlluminateMaxK                  = setting[int]("LANTERN_ILLUMINATE_MAX_K", 1024, (*Reader).Int)
	IlluminateMaxStep               = setting[int]("LANTERN_ILLUMINATE_MAX_STEP", 16, (*Reader).Int)
	LLMAPIKey                       = setting[string]("LANTERN_LLM_API_KEY", "", (*Reader).String)
	LLMAuth                         = setting[string]("LANTERN_LLM_AUTH", "api-key", (*Reader).String)
	LLMAzureClientID                = setting[string]("LANTERN_LLM_AZURE_CLIENT_ID", "", (*Reader).String)
	LLMAzureClientSecret            = setting[string]("LANTERN_LLM_AZURE_CLIENT_SECRET", "", (*Reader).String)
	LLMAzureTenantID                = setting[string]("LANTERN_LLM_AZURE_TENANT_ID", "", (*Reader).String)
	LLMBaseURL                      = setting[string]("LANTERN_LLM_BASE_URL", "", (*Reader).String)
	LLMGoogleCredentialsFile        = setting[string]("LANTERN_LLM_GOOGLE_CREDENTIALS_FILE", "", (*Reader).String)
	LLMMaxTokens                    = setting[int]("LANTERN_LLM_MAX_TOKENS", 0, (*Reader).Int)
	LLMModel                        = setting[string]("LANTERN_LLM_MODEL", "", (*Reader).String)
	LLMProvider                     = setting[string]("LANTERN_LLM_PROVIDER", "disabled", (*Reader).String)
	LogFormat                       = setting[string]("LANTERN_LOG_FORMAT", "json", (*Reader).String)
	MaxBatchSize                    = setting[int]("LANTERN_MAX_BATCH_SIZE", 10000, (*Reader).Int)
	MaxConcurrentStreams            = setting[uint32]("LANTERN_MAX_CONCURRENT_STREAMS", 1024, (*Reader).Uint32)
	MaxEdges                        = setting[int]("LANTERN_MAX_EDGES", 0, (*Reader).Int)
	MaxEdgeCausalEntries            = setting[int]("LANTERN_MAX_EDGE_CAUSAL_ENTRIES", 0, (*Reader).Int)
	MaxKeyLen                       = setting[int]("LANTERN_MAX_KEY_LEN", 1024, (*Reader).Int)
	MaxRecvMsgBytes                 = setting[int]("LANTERN_MAX_RECV_MSG_BYTES", 16*1024*1024, (*Reader).Int)
	MaxReplicationLag               = setting[int]("LANTERN_MAX_REPLICATION_LAG", 10_000, (*Reader).Int)
	MaxSendMsgBytes                 = setting[int]("LANTERN_MAX_SEND_MSG_BYTES", 16*1024*1024, (*Reader).Int)
	MaxVertexCausalEntries          = setting[int]("LANTERN_MAX_VERTEX_CAUSAL_ENTRIES", 0, (*Reader).Int)
	MaxVertices                     = setting[int]("LANTERN_MAX_VERTICES", 0, (*Reader).Int)
	MetricsAddr                     = setting[string]("LANTERN_METRICS_ADDR", ":9090", (*Reader).String)
	MutationLogCapacity             = setting[int]("LANTERN_MUTATION_LOG_CAPACITY", 100_000, (*Reader).Int)
	MutationLogRetainedBytes        = setting[int]("LANTERN_MUTATION_LOG_RETAINED_BYTES", 0, (*Reader).Int)
	MutationLogSubscriberBuffer     = setting[int]("LANTERN_MUTATION_LOG_SUBSCRIBER_BUFFER", 512, (*Reader).Int)
	MutexProfileFraction            = setting[int]("LANTERN_MUTEX_PROFILE_FRACTION", 0, (*Reader).Int)
	NodeID                          = setting[string]("LANTERN_NODE_ID", "", (*Reader).String)
	Peers                           = setting[string]("LANTERN_PEERS", "", (*Reader).String)
	PeerCAFile                      = setting[string]("LANTERN_PEER_CA_FILE", "", (*Reader).String)
	PeerCertFile                    = setting[string]("LANTERN_PEER_CERT_FILE", "", (*Reader).String)
	PeerClientCertFile              = setting[string]("LANTERN_PEER_CLIENT_CERT_FILE", "", (*Reader).String)
	PeerClientKeyFile               = setting[string]("LANTERN_PEER_CLIENT_KEY_FILE", "", (*Reader).String)
	PeerDefaultPort                 = setting[string]("LANTERN_PEER_DEFAULT_PORT", "50051", (*Reader).String)
	PeerDeployment                  = setting[string]("LANTERN_PEER_DEPLOYMENT", "", (*Reader).String)
	PeerDiscovery                   = setting[string]("LANTERN_PEER_DISCOVERY", "static", (*Reader).String)
	PeerDiscoveryIntervalMS         = setting[int]("LANTERN_PEER_DISCOVERY_INTERVAL_MS", 10_000, (*Reader).Int)
	PeerDNSName                     = setting[string]("LANTERN_PEER_DNS_NAME", "", (*Reader).String)
	PeerKeyFile                     = setting[string]("LANTERN_PEER_KEY_FILE", "", (*Reader).String)
	PeerListenAddr                  = setting[string]("LANTERN_PEER_LISTEN_ADDR", "", (*Reader).String)
	PeerMembershipFile              = setting[string]("LANTERN_PEER_MEMBERSHIP_FILE", "", (*Reader).String)
	PeerMembershipMode              = setting[string]("LANTERN_PEER_MEMBERSHIP_MODE", "", (*Reader).String)
	PeerMembershipStateFile         = setting[string]("LANTERN_PEER_MEMBERSHIP_STATE_FILE", "", (*Reader).String)
	PeerOperatorPublicKeyFile       = setting[string]("LANTERN_PEER_OPERATOR_PUBLIC_KEY_FILE", "", (*Reader).String)
	PeerTrustCAFile                 = setting[string]("LANTERN_PEER_TRUST_CA_FILE", "", (*Reader).String)
	PeerWorkloadID                  = setting[string]("LANTERN_PEER_WORKLOAD_ID", "", (*Reader).String)
	Port                            = setting[int]("LANTERN_PORT", 6380, (*Reader).Int)
	PprofEnabled                    = setting[bool]("LANTERN_PPROF_ENABLED", false, (*Reader).Bool)
	PumpBackoffMaxMS                = setting[int]("LANTERN_PUMP_BACKOFF_MAX_MS", 30_000, (*Reader).Int)
	PumpBackoffMinMS                = setting[int]("LANTERN_PUMP_BACKOFF_MIN_MS", 250, (*Reader).Int)
	RateLimitRPS                    = setting[float64]("LANTERN_RATE_LIMIT_RPS", 0, (*Reader).Float)
	ReceiptEpoch                    = setting[string]("LANTERN_RECEIPT_EPOCH", "", (*Reader).String)
	ReceiptMaxBytes                 = setting[int]("LANTERN_RECEIPT_MAX_BYTES", 0, (*Reader).Int)
	ReceiptMaxEntries               = setting[int]("LANTERN_RECEIPT_MAX_ENTRIES", 0, (*Reader).Int)
	ReceiptMode                     = setting[string]("LANTERN_RECEIPT_MODE", "graph-only", (*Reader).String)
	ReceiptRetention                = setting[time.Duration]("LANTERN_RECEIPT_RETENTION", 0, (*Reader).Duration)
	Reflection                      = setting[bool]("LANTERN_REFLECTION", true, (*Reader).Bool)
	ScanDefaultLimit                = setting[uint32]("LANTERN_SCAN_DEFAULT_LIMIT", 1000, (*Reader).Uint32)
	ScanMaxLimit                    = setting[uint32]("LANTERN_SCAN_MAX_LIMIT", 10000, (*Reader).Uint32)
	GraphReadWorkLimit              = setting[uint64]("LANTERN_GRAPH_READ_WORK_LIMIT", 1_000_000, (*Reader).Uint64)
	SearchCompactionMinRetired      = setting[int]("LANTERN_SEARCH_COMPACTION_MIN_RETIRED", 10_000, (*Reader).Int)
	SearchCompactionRatio           = setting[float64]("LANTERN_SEARCH_COMPACTION_RATIO", 2, (*Reader).Float)
	SearchCursorTTLSeconds          = setting[int]("LANTERN_SEARCH_CURSOR_TTL_SECONDS", 60, (*Reader).Int)
	SearchDefaultLimit              = setting[uint32]("LANTERN_SEARCH_DEFAULT_LIMIT", 100, (*Reader).Uint32)
	SearchDefaultMinShould          = setting[uint32]("LANTERN_SEARCH_DEFAULT_MIN_SHOULD", 1, (*Reader).Uint32)
	SearchDefaultMode               = setting[string]("LANTERN_SEARCH_DEFAULT_MODE", "any", (*Reader).String)
	SearchEnabled                   = setting[bool]("LANTERN_SEARCH_ENABLED", true, (*Reader).Bool)
	SearchMaxDictionaryVisits       = setting[int]("LANTERN_SEARCH_MAX_DICTIONARY_VISITS", 1_000_000, (*Reader).Int)
	SearchMaxDocumentBytes          = setting[int]("LANTERN_SEARCH_MAX_DOCUMENT_BYTES", 1<<20, (*Reader).Int)
	SearchMaxDocumentTerms          = setting[int]("LANTERN_SEARCH_MAX_DOCUMENT_TERMS", 100_000, (*Reader).Int)
	SearchMaxDocumentTokens         = setting[int]("LANTERN_SEARCH_MAX_DOCUMENT_TOKENS", 250_000, (*Reader).Int)
	SearchMaxExpirationVisits       = setting[int]("LANTERN_SEARCH_MAX_EXPIRATION_VISITS", 100_000, (*Reader).Int)
	SearchMaxInFlight               = setting[int]("LANTERN_SEARCH_MAX_IN_FLIGHT", 32, (*Reader).Int)
	SearchMaxLimit                  = setting[uint32]("LANTERN_SEARCH_MAX_LIMIT", 1000, (*Reader).Uint32)
	SearchMaxLivePostings           = setting[int]("LANTERN_SEARCH_MAX_LIVE_POSTINGS", 50_000_000, (*Reader).Int)
	SearchMaxLiveTerms              = setting[int]("LANTERN_SEARCH_MAX_LIVE_TERMS", 5_000_000, (*Reader).Int)
	SearchMaxPositionEntries        = setting[int]("LANTERN_SEARCH_MAX_POSITION_ENTRIES", 50_000_000, (*Reader).Int)
	SearchMaxPositionVisits         = setting[int]("LANTERN_SEARCH_MAX_POSITION_VISITS", 10_000_000, (*Reader).Int)
	SearchMaxPostingVisits          = setting[int]("LANTERN_SEARCH_MAX_POSTING_VISITS", 10_000_000, (*Reader).Int)
	SearchMaxQueryBytes             = setting[int]("LANTERN_SEARCH_MAX_QUERY_BYTES", 16*1024, (*Reader).Int)
	SearchMaxQueryTerms             = setting[int]("LANTERN_SEARCH_MAX_QUERY_TERMS", 1024, (*Reader).Int)
	SearchMaxSessions               = setting[int]("LANTERN_SEARCH_MAX_SESSIONS", 128, (*Reader).Int)
	SearchMaxSessionBytes           = setting[int]("LANTERN_SEARCH_MAX_SESSION_BYTES", 64<<20, (*Reader).Int)
	SearchMaxSessionHits            = setting[int]("LANTERN_SEARCH_MAX_SESSION_HITS", 10_000, (*Reader).Int)
	SearchPositions                 = setting[bool]("LANTERN_SEARCH_POSITIONS", true, (*Reader).Bool)
	SearchTarpBTreeBudget           = setting[int]("LANTERN_SEARCH_TARP_BTREE_MEMORY_BUDGET_BYTES", 0, (*Reader).Int)
	SearchTarpValueBudget           = setting[int]("LANTERN_SEARCH_TARP_VALUE_CACHE_BUDGET_BYTES", 0, (*Reader).Int)
	SearchTimeoutMS                 = setting[int]("LANTERN_SEARCH_TIMEOUT_MS", 5000, (*Reader).Int)
	ShutdownTimeoutSeconds          = setting[int]("LANTERN_SHUTDOWN_TIMEOUT_SECONDS", 30, (*Reader).Int)
	SlowRPCThresholdMS              = setting[int]("LANTERN_SLOW_RPC_THRESHOLD_MS", 500, (*Reader).Int)
	StorageVolumeBudgetBytes        = setting[uint64]("LANTERN_STORAGE_VOLUME_BUDGET_BYTES", 0, (*Reader).Uint64)
	StrictConfig                    = setting[bool]("LANTERN_STRICT_CONFIG", false, (*Reader).Bool)
	TLSCertFile                     = setting[string]("LANTERN_TLS_CERT_FILE", "", (*Reader).String)
	TLSClientCAFile                 = setting[string]("LANTERN_TLS_CLIENT_CA_FILE", "", (*Reader).String)
	TLSKeyFile                      = setting[string]("LANTERN_TLS_KEY_FILE", "", (*Reader).String)
	TombstoneTTL                    = setting[time.Duration]("LANTERN_TOMBSTONE_TTL", 365*24*time.Hour, (*Reader).Duration)
	TraversalMaxPushes              = setting[int]("LANTERN_TRAVERSAL_MAX_PUSHES", 1_000_000, (*Reader).Int)
	TraversalMaxResults             = setting[int]("LANTERN_TRAVERSAL_MAX_RESULTS", 1_024, (*Reader).Int)
	TraversalMaxTouchedEdges        = setting[int]("LANTERN_TRAVERSAL_MAX_TOUCHED_EDGES", 10_000_000, (*Reader).Int)
	TraversalTimeoutMS              = setting[int]("LANTERN_TRAVERSAL_TIMEOUT_MS", 5_000, (*Reader).Int)
	Version                         = setting[string]("LANTERN_VERSION", "", (*Reader).String)

	DataAuthorGenesisCertificateFile = setting[string]("LANTERN_DATA_AUTHOR_GENESIS_CERTIFICATE_FILE", "", (*Reader).String)
	DataAuthorGenesisRosterFile      = setting[string]("LANTERN_DATA_AUTHOR_GENESIS_ROSTER_FILE", "", (*Reader).String)
)

const (
	logLevelKey           = "LANTERN_LOG_LEVEL"
	RateLimitBurstKey     = "LANTERN_RATE_LIMIT_BURST"
	SecurityConfigJSONKey = "LANTERN_SECURITY_CONFIG_JSON"
)

// The OpenTelemetry SDK owns these standard inputs. Lantern uses their captured
// values for activation and protocol selection outside the LANTERN_* registry.
const (
	OTLPTracesEndpoint = "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"
	OTLPEndpoint       = "OTEL_EXPORTER_OTLP_ENDPOINT"
	OTLPTracesProtocol = "OTEL_EXPORTER_OTLP_TRACES_PROTOCOL"
	OTLPProtocol       = "OTEL_EXPORTER_OTLP_PROTOCOL"
)

// ReadMetricsAddr uses a loopback default when OIDC is configured.
func ReadMetricsAddr(reader *Reader, oidc bool) string {
	if oidc {
		return reader.String(MetricsAddr.key, "127.0.0.1:9090")
	}
	return MetricsAddr.Read(reader)
}

// ReadRateLimitBurst derives the default from the loaded rate.
func ReadRateLimitBurst(reader *Reader, rps float64) int {
	return reader.Int(RateLimitBurstKey, int(2*rps))
}

// ReadLogLevel distinguishes a valid explicit level from the fallback.
func ReadLogLevel(reader *Reader) (slog.Level, bool) {
	return reader.LevelWithSource(logLevelKey, slog.LevelInfo)
}

// LookupSecurityConfigJSON registers this conditional setting and preserves
// presence without including its secret value in generic parser diagnostics.
func LookupSecurityConfigJSON(reader *Reader) (string, bool) {
	reader.RegisterString(SecurityConfigJSONKey, "")
	return reader.LookupEnv(SecurityConfigJSONKey)
}

// Descriptions returns the operator reference for the live Server schema.
// The reference generator checks that every described key is registered.
func Descriptions() map[string]string { return maps.Clone(descriptions) }

var descriptions = map[string]string{
	AuthMode.Key():                  "Authentication mode: off (default) or oidc. OFF has anonymous data and unavailable security management; complete OIDC configuration enables Role-only RBAC. Empty/unknown modes, partial trust settings and retired authentication options fail startup.",
	Port.Key():                      "TCP port of the primary Connect listener (h2c without TLS, HTTPS when TLS is configured).",
	MaxRecvMsgBytes.Key():           "Maximum accepted request size per Protobuf message. OFF public Data routes use up to 64 MiB, including when set to 0. OIDC requires a finite positive setting. A signed private listener requires a limit that fits a native Resume header and Origin row.",
	MaxSendMsgBytes.Key():           "Maximum produced response size per Protobuf message (0 = unlimited without a signed private listener). Signed private replication requires a finite positive setting, certified against actual binary SubscribeResponse frames and maximal receiver-local receipt relays.",
	MaxConcurrentStreams.Key():      "HTTP/2 max concurrent streams per connection (0 = unlimited).",
	BackupSnapshotMaxLifetime.Key(): "Maximum lifetime of a stored public logical BackupSnapshot, including blocked writes (0s = no server-imposed lifetime).",

	TLSCertFile.Key():     "PEM certificate path; setting cert + key enables TLS on the public primary listener. Private workload mTLS uses its separate identity and trust settings.",
	TLSKeyFile.Key():      "PEM private-key path; pairs with LANTERN_TLS_CERT_FILE.",
	TLSClientCAFile.Key(): "PEM client-CA bundle path; setting it additionally enables mTLS client verification.",

	RateLimitRPS.Key(): "Process-wide token-bucket refill rate in requests/second (0 disables rate limiting).",
	RateLimitBurstKey:  "Token-bucket burst size; when unset or <= 0 it resolves to 2x LANTERN_RATE_LIMIT_RPS.",

	logLevelKey:                "Structured-log level: debug, info, warn, or error.",
	LogFormat.Key():            "Log output format: json or text.",
	MetricsAddr.Key():          "host:port for the /metrics + /healthz + /readyz HTTP listener (empty disables it).",
	Reflection.Key():           "Serve gRPC server reflection on the primary listener.",
	Version.Key():              "Overrides the version label reported in lantern_build_info and GetServerStatus.",
	Commit.Key():               "Overrides the commit label reported in lantern_build_info.",
	SlowRPCThresholdMS.Key():   "RPCs slower than this emit a warn-level \"slow rpc\" log line (0 disables).",
	PprofEnabled.Key():         "Mount /debug/pprof/* on the metrics listener (keep the listener internal-only).",
	MutexProfileFraction.Key(): "runtime.SetMutexProfileFraction sampling rate (0 = disabled; has runtime cost).",
	BlockProfileRate.Key():     "runtime.SetBlockProfileRate in nanoseconds between samples (0 = disabled).",

	DefaultTTLSeconds.Key(): "Reported in GetServerStatus and startup logs only; RPC writes without an expiration are permanent (decay is opt-in per write, #523).",
	GCIntervalSeconds.Key(): "Interval in seconds for online TTL reclamation and the Edge cleanup sweep.",
	GCEdgeBudget.Key():      "Maximum tails examined per tick for zero-weight or dangling Edge cleanup (0 = full sweep). Lantern durable TTL reclamation uses its own row and byte batches.",

	ShutdownTimeoutSeconds.Key(): "Graceful-shutdown drain budget for in-flight requests before a hard close.",
	DrainDelaySeconds.Key():      "Zero-drop rolling-update window: keep serving this long after readiness flips NOT_SERVING (0 = disabled).",

	MaxKeyLen.Key():                "Maximum accepted vertex-key length in bytes.",
	MaxBatchSize.Key():             "Maximum items accepted per batch RPC (Put/Get/Add/Delete plural forms and receipt status lookups). Receipt status lookups retain a hard 10,000-item ceiling when this value is higher or unlimited.",
	LLMProvider.Key():              "LLM backend for server-side features (#828): disabled (default) | openai | anthropic | gemini. disabled composes the server without any LLM.",
	LLMModel.Key():                 "Provider model id (required unless provider=disabled).",
	LLMAPIKey.Key():                "Secret for LANTERN_LLM_AUTH=api-key; leave empty for the token auth modes.",
	LLMBaseURL.Key():               "Endpoint override: Azure OpenAI resource URL, OpenAI-compatible gateway, region-pinned Gemini, etc.",
	LLMMaxTokens.Key():             "Max output tokens per generation (0 = provider default).",
	LLMAuth.Key():                  "Credential mode (#826/#854): api-key (default) | azure-managed-identity | azure-client-secret | google-adc | google-service-account. Token modes inject a credentialed HTTP client and run with an empty API key.",
	LLMAzureTenantID.Key():         "Entra tenant for auth=azure-client-secret.",
	LLMAzureClientID.Key():         "Entra application (client) id for auth=azure-client-secret.",
	LLMAzureClientSecret.Key():     "Entra client secret for auth=azure-client-secret.",
	LLMGoogleCredentialsFile.Key(): "Service-account key file path for auth=google-service-account (google-adc reads the ambient environment instead).",
	MaxVertices.Key():              "Soft local-admission cap on the conservative vertex footprint: live vertices plus retained Put barriers (0 = unlimited). Charging born-expired Put barriers prevents a cap bypass. This intentionally overlaps the separate causal-identity budget; replication apply and backup restore bypass it, and edge admission conservatively assumes both endpoints may be new.",
	MaxEdges.Key():                 "Soft local-admission cap on the conservative edge footprint: live edges plus retained Put barriers (0 = unlimited). A live additive edge coexisting with a barrier counts twice, and charging born-expired Put barriers prevents a cap bypass. This intentionally overlaps the separate causal-identity budget; replication apply and backup restore bypass it.",
	MaxVertexCausalEntries.Key():   "Hard atomic local-origin admission budget over the exact retained vertex causal-identity union (live HLC floor, Put barrier, or Delete tombstone); 0 = unlimited. Replication apply bypasses the limit for convergence and can report over-limit.",
	MaxEdgeCausalEntries.Key():     "Hard atomic local-origin admission budget over the exact retained edge causal-identity union (live HLC floor, Put barrier, or Delete tombstone); 0 = unlimited. Replication apply bypasses the limit for convergence and can report over-limit.",
	IlluminateMaxStep.Key():        "Upper bound on the Illuminate BFS step parameter.",
	IlluminateMaxK.Key():           "Upper bound on the Illuminate k parameter.",

	ScanDefaultLimit.Key():           "Page size used when a Scan* request leaves limit unset.",
	ScanMaxLimit.Key():               "Ceiling a Scan* request's limit is clamped to.",
	GraphReadWorkLimit.Key():         "Positive per-request bound on range seeks, physical key visits, and attachment or Source probes for durable GetEdges, Scan, Count, prefix Delete discovery (including dry-run), and Edge Create collision or replacement proof. Skipped rows and publication retries consume the same budget.",
	DeleteByPrefixDefaultLimit.Key(): "Deletion cap used when DeleteVerticesByPrefix leaves limit unset.",
	DeleteByPrefixMaxLimit.Key():     "Ceiling DeleteVerticesByPrefix's limit is clamped to.",

	SearchEnabled.Key():              "Build the full-text search index and serve SearchVertices (off = FAILED_PRECONDITION).",
	SearchPositions.Key():            "Record positional postings so phrase queries verify adjacency and the proximity boost ranks tight matches higher. Off drops the position store: phrase=true fails closed with FAILED_PRECONDITION / SEARCH_POSITIONS_DISABLED instead of returning unordered matches.",
	SearchDefaultLimit.Key():         "Ranked-hit count used when SearchVertices leaves limit unset.",
	SearchMaxLimit.Key():             "Ceiling SearchVertices' limit is clamped to.",
	SearchDefaultMode.Key():          "Match mode applied when a SearchVertices request omits it: any (OR), all (AND), or min-should. Validated at startup — an unrecognised value fails boot.",
	SearchDefaultMinShould.Key():     "Minimum-should-match count applied when the mode resolves to min-should but the request leaves it 0.",
	SearchTimeoutMS.Key():            "Server-side deadline applied to every SearchVertices attempt.",
	SearchMaxQueryBytes.Key():        "Maximum UTF-8 bytes accepted in one search query.",
	SearchMaxQueryTerms.Key():        "Maximum distinct analyzed terms in one search query.",
	SearchMaxDictionaryVisits.Key():  "Maximum dictionary candidates inspected by one search.",
	SearchMaxPostingVisits.Key():     "Maximum posting entries inspected by one search.",
	SearchMaxPositionVisits.Key():    "Maximum positional entries inspected by one search.",
	SearchMaxExpirationVisits.Key():  "Maximum expired documents purged by one search attempt.",
	SearchMaxInFlight.Key():          "Maximum concurrent fresh Search requests, including requests waiting for an active Snapshot or derived-index publication. Excess requests fail immediately. Cursor pages use retained session limits.",
	SearchCursorTTLSeconds.Key():     "Lifetime of an endpoint-sticky bounded search session and its signed cursors.",
	SearchMaxSessions.Key():          "Maximum live search pagination sessions retained by one endpoint; least-recently-used sessions are evicted.",
	SearchMaxSessionHits.Key():       "Maximum ranked hits retained by one search session; must exceed LANTERN_SEARCH_MAX_LIMIT.",
	SearchMaxSessionBytes.Key():      "Aggregate byte budget for retained search-session hits on one endpoint.",
	SearchMaxDocumentBytes.Key():     "Maximum UTF-8 bytes in one projected search document before analysis.",
	SearchMaxDocumentTokens.Key():    "Maximum analyzed tokens produced by one search document.",
	SearchMaxDocumentTerms.Key():     "Maximum distinct analyzed terms in one search document.",
	SearchMaxLiveTerms.Key():         "Maximum distinct terms retained across the live search index.",
	SearchMaxLivePostings.Key():      "Maximum live term-document posting entries.",
	SearchMaxPositionEntries.Key():   "Maximum live positional entries when search positions are enabled.",
	SearchTarpBTreeBudget.Key():      "Derived Search Tarp B+tree workspace in bytes. The minimum is 1 MiB. Zero selects the engine default (128 MiB).",
	SearchTarpValueBudget.Key():      "Derived Search Tarp logical value LRU budget in bytes. The minimum is 4 MiB plus 80 bytes to preserve record admission. Zero selects the engine default (128 MiB).",
	SearchCompactionRatio.Key():      "Retained-to-live high-water ratio that triggers index compaction.",
	SearchCompactionMinRetired.Key(): "Minimum retired term/ordinal slots before ratio-triggered compaction.",

	MutationLogCapacity.Key():             "Replication mutation-log ring capacity in entries; size for peak_cluster_rps x retention_seconds.",
	MutationLogRetainedBytes.Key():        "Logical key and value byte cap for the selected durable relay suffix. Zero uses only the entry limit. Positive values must be at least 33 MiB.",
	MutationLogSubscriberBuffer.Key():     "Per-subscriber outbound channel depth; a subscriber that falls further behind is gapped.",
	GraphSnapshotSpoolDir.Key():           "Canonical resolved absolute path to a pre-existing private 0700 directory owned by the server identity for graph-only Snapshot staging; symlink components are rejected. Required with the private peer plane in graph-only mode; configure a dedicated spool path. Pump and anti-entropy share one installer; each attempt takes the directory owner lease.",
	GraphSnapshotSpoolMaxDiskBytes.Key():  "Positive logical disk budget for graph-only Snapshot frame, index, sort and merge files, charged in 4096-byte extents plus 4096 bytes per file including the owner lease. Required with the spool directory; zero/empty settings disable staging only when graph-only HA is disabled. Staged data remains invisible until the active Tarp generation changes.",
	GraphSnapshotSpoolMaxFrameBytes.Key(): "Positive finite graph-only Snapshot protobuf frame limit, no larger than the configured disk allowance, required with an explicit spool directory and disk budget. Decoded frame, contribution rows and per-frame maps consume additional memory; this is not a whole-heap quota. Independent of public request/send caps.",
	ReceiptMode.Key():                     "Select graph-only (default), standalone fresh Receipt initialization or Receipt restart. Native peer mode initializes its Receipt ledger through stopped D4 author enrollment and serves with restart. GetReceiptCapability reports the operations enabled by the certified endpoint.",
	GraphMixedRowRunScratchBytes.Key():    "Optional logical byte limit for overlapping GraphStore sort-run files of a new local receipt-backed MutateGraph. Zero disables the limit. Applies to serving after fresh initialization or restart; ordinary in-memory coalescing remains available.",
	StorageVolumeBudgetBytes.Key():        "Per-filesystem cap on concurrent accounted scratch bytes within the Server process (0 disables shared admission). Covers the exact prepared native Backup image and cut metadata allowance, GraphOnly and Receipt Snapshot receive spools, and sort runs, staged input and candidate DATA for fresh prepared Graph and Receipt publication. Also covers relationship proof spills during namespaced native Receipt Snapshot receive, retired Receipt union proof spills and replay spools during installation, counted Resume donor proof sort runs, and overlapping Origin recovery images for fresh local and peer writers and fresh native Snapshot selection. An underfit Backup refuses before copy or pruning. Startup and repair of an accepted Original use separate Origin accounting. This cap is not physical preallocation: filesystem space for startup, index and publication metadata, other verification workspace, published data and retained backups have independent requirements.",
	GraphTarpBTreeBudget.Key():            "Node-owned Graph Tarp B+tree workspace in bytes, including maintenance. The minimum is 1 MiB. Zero selects the engine default (128 MiB). Used by serving and offline Graph commands.",
	GraphTarpValueBudget.Key():            "Node-owned Graph Tarp logical value LRU budget in bytes. The minimum is 33 MiB plus 80 bytes to preserve record admission. Zero selects the engine default (128 MiB). Used by serving and offline Graph commands.",
	DataAuthorCustodyFile.Key():           "Absolute independent checkpoint for a D4-enrolled Graph. Required for every configured native data peer listener, explicit enrolled restore, and stopped-node author commands. Keep it outside Graph, Search, and Backup storage.",
	DataAuthorSnapshotArtifactFile.Key():  "Absolute private file holding the exact operator-approved Snapshot of this donor's selected D4 successor. Set with LANTERN_DATA_AUTHOR_SNAPSHOT_SPOOL_DIR to publish over the private workload listener.",
	DataAuthorSnapshotSpoolDir.Key():      "Absolute resolved pre-existing 0700 directory reserved for sealing one authored Snapshot. Use a directory dedicated to donor publication. The ordinary Snapshot staging limit also bounds the exported artifact.",
	DataDir.Key():                         "Node-owned Tarp database directory for graph, replication and optional receipts. Reuse the same volume on restart. Each node needs a separate directory.",
	ReceiptEpoch.Key():                    "Nonzero 32-hex-character deployment epoch required by fresh/restart mode and immutable for restart.",
	ReceiptRetention.Key():                "Receipt retention policy required by fresh/restart mode: a millisecond-aligned Go duration from 1h through 720h, immutable for restart.",
	ReceiptMaxEntries.Key():               "Positive retained-receipt entry cap required by fresh/restart mode and immutable for restart.",
	ReceiptMaxBytes.Key():                 "Positive retained-receipt logical-byte cap required by fresh/restart mode and immutable for restart.",
	NodeID.Key():                          "Stable nonzero 32-hex-char (16-byte) Graph Origin. Native peer mode generates and binds it with data-author init. A supplied identity must match the native state. Standalone Receipt requires an explicit matching identity.",
	TombstoneTTL.Key():                    "Delete-tombstone retention window (D4) and upper bound on caller-supplied expirations. A tombstone consumes one causal-identity entry until expiration; an equal/newer write can transition the same identity between live floor, Put barrier, and tombstone without consuming another slot.",

	Peers.Key():                   "Legacy peer setting. HA uses the dedicated workload listener and signed membership; static/DNS origins and legacy credentials are rejected.",
	PeerDiscovery.Key():           "Legacy peer setting. HA uses the dedicated workload listener and signed membership; static/DNS origins and legacy credentials are rejected.",
	PeerDNSName.Key():             "Legacy peer setting. HA uses the dedicated workload listener and signed membership; static/DNS origins and legacy credentials are rejected.",
	PeerDefaultPort.Key():         "Legacy peer setting. HA uses the dedicated workload listener and signed membership; static/DNS origins and legacy credentials are rejected.",
	PeerDiscoveryIntervalMS.Key(): "Legacy peer setting. HA uses the dedicated workload listener and signed membership; static/DNS origins and legacy credentials are rejected.",
	PeerCAFile.Key():              "Legacy peer setting. HA uses the dedicated workload listener and signed membership; static/DNS origins and legacy credentials are rejected.",
	PeerClientCertFile.Key():      "Legacy peer setting. HA uses the dedicated workload listener and signed membership; static/DNS origins and legacy credentials are rejected.",
	PeerClientKeyFile.Key():       "Legacy peer setting. HA uses the dedicated workload listener and signed membership; static/DNS origins and legacy credentials are rejected.",
	PumpBackoffMinMS.Key():        "Initial reconnect backoff after a peer session error, in milliseconds.",
	PumpBackoffMaxMS.Key():        "Reconnect backoff ceiling, in milliseconds.",

	AntiEntropyIntervalMS.Key():         "Anti-entropy sweep cadence in milliseconds.",
	AntiEntropySubscribeTimeoutMS.Key(): "Per-peer anti-entropy catch-up subscribe timeout in milliseconds.",
	AntiEntropyGapWarnThreshold.Key():   "Origin-seq gap size above which the anti-entropy sweep logs a warning.",

	MaxReplicationLag.Key(): "Readiness gate: maximum tolerated replication lag (entries) before /readyz reports not ready.",

	CORSAllowedOrigins.Key(): "Comma-separated browser origins allowed by CORS (e.g. the admin SPA origin); empty disables CORS.",

	BackupEnabled.Key():         "Periodically produce private recovery points containing a native Tarp image and a verified cut. Requires LANTERN_BACKUP_DIR.",
	BackupDir.Key():             "Destination directory for private recovery points.",
	BackupInterval.Key():        "Backup production cadence (Go duration).",
	BackupRetain.Key():          "How many valid backups owned by this instance to keep, newest first (0 keeps all).",
	BackupInstanceID.Key():      "Stable producer identity for backup discovery and retention. Defaults to the hostname.",
	BackupRestoreOnStart.Key():  "Allow standalone GraphOnly startup to recover a missing data directory from this instance’s newest private point. Replicated GraphOnly startup and Receipt restart require an existing Graph store. Use restore-graph-store with an independent final cut for destructive loss.",
	BackupRestoreRequired.Key(): "In standalone GraphOnly mode, require an initialized Graph store, including one restored from a private recovery point. Receipt fresh initialization rejects required restore.",

	StrictConfig.Key(): "Refuse to boot when any LANTERN_* value is malformed or an unknown LANTERN_* variable is set.",

	TraversalMaxPushes.Key():        "Maximum PPR/PageRank-Nibble forward pushes per Illuminate call; exhaustion returns RESOURCE_EXHAUSTED, never a partial result.",
	TraversalMaxResults.Key():       "Maximum PPR star members or local-community members returned by Illuminate; wire top_n=0/max_size=0 resolve to this cap.",
	TraversalMaxTouchedEdges.Key():  "Maximum adjacency entries scanned by PPR/PageRank-Nibble per Illuminate call; exhaustion returns RESOURCE_EXHAUSTED.",
	TraversalTimeoutMS.Key():        "Server-side wall-clock budget for Illuminate traversals in milliseconds (default 5000; 0 explicitly disables it); expiry surfaces as DEADLINE_EXCEEDED.",
	SecurityConfigJSONKey:           "Required complete declarative OIDC input (at most 120 KiB) for provision-security, init-security and every start/restart: public origin, material_root, persistence root, target platform, fixed nodes, initial administrator and an explicit issuers array. Current Issuer profiles, secrets, TLS, roots/private origins and exact proxy boundaries come from this supplied input. Durable material stores identity/trust only; normal startup requires intact state and never falls back to a saved configuration. Issuer changes reconcile through certified native authority before readiness and add no Principals/Roles/grants. Never log this value or mix it with separate OIDC/security, TLS-file or CDC settings. OFF rejects any present input.",
	PeerListenAddr.Key():            "Dedicated private workload host:port. Enables only replication peer APIs, with TLS 1.3 and mutual certificates. Private OFF on Linux amd64/arm64 and Darwin arm64 also requires the declared read-only `/etc/ntp.conf` input (`server time.asia.apple.com`); OIDC borrows authority time. Standalone OFF has no source dependency.",
	PeerDeployment.Key():            "Nonzero deployment ID, exactly 32 lowercase hexadecimal characters, bound into signed membership.",
	PeerMembershipMode.Key():        "Private durable membership mode: fresh or resume. Retained floors prevent rollback.",
	PeerMembershipFile.Key():        "Absolute signed operator membership manifest; reloaded periodically. At most a ten-minute lifetime.",
	PeerMembershipStateFile.Key():   "Absolute owned membership floor/recovery path for this workload.",
	PeerOperatorPublicKeyFile.Key(): "Absolute pinned Ed25519 operator SPKI key verifying membership; serving nodes never need its private key.",
	PeerWorkloadID.Key():            "Exact operator-approved SPIFFE URI identity for this node; independent of HLC NodeID and public identities.",
	PeerCertFile.Key():              "Absolute workload certificate with the approved URI SAN and pinned SPKI. Separate from public TLS identity.",
	PeerKeyFile.Key():               "Absolute private workload key matching the admitted certificate.",
	PeerTrustCAFile.Key():           "Absolute CA bundle for the private mTLS domain; public credentials cannot grant workload membership.",
	CDCEnabled.Key():                "Exact true or false. Enables public scoped WatchChanges; never enables private Subscribe on the public listener.",
	CDCCursorKeyRingFile.Key():      "Absolute private JSON key ring with current_version and up to four versioned 32-byte lowercase-hex AEAD keys. Required for protected or HA CDC and shared across its replicas.",

	DataAuthorGenesisCertificateFile.Key(): "Absolute clean path to the signed empty genesis certificate for an explicitly enrolled native peer's first start. OIDC requires initialized provisioned authority. Requires the roster file. Both settings can be removed after activation. A retry with both settings requires the exact already selected genesis and roster.",
	DataAuthorGenesisRosterFile.Key():      "Absolute clean path to the exact signed data membership roster named by the first-start genesis certificate. Set both genesis files together.",
}
