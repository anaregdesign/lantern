package provider

import (
	"os"

	"github.com/anaregdesign/lantern/core/storage/scratch"
	"github.com/anaregdesign/lantern/server/backup"
	"github.com/anaregdesign/lantern/server/internal/config"
	"github.com/anaregdesign/lantern/server/internal/envconfig"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
)

// NetConfig and the related aliases preserve focused provider injection while operational value
// definitions are owned exclusively by internal/config.
type NetConfig = config.NetConfig
type RateLimitConfig = config.RateLimitConfig
type ObservabilityConfig = config.ObservabilityConfig
type ShutdownConfig = config.ShutdownConfig
type TraversalConfig = config.TraversalConfig
type ScanConfig = config.ScanConfig
type SearchConfig = config.SearchConfig
type TracingConfig = config.TracingConfig

// CacheSettings names the operational cache values used by CacheConfig.
type CacheSettings = config.CacheConfig

// CacheConfig adds the private namespace selection to ordinary cache values.
// Namespace ownership remains a composition concern, not an operational knob.
type CacheConfig struct {
	CacheSettings
	// StorageVolumeBudget shares capacity across serving resources and
	// authenticated reopens made with the same configuration.
	StorageVolumeBudget *scratch.VolumeBudget
	namespaceFormat     string
	authorCustodyFile   string
	authorGenesis       dataAuthorGenesisStartup
	authorStartup       *dataAuthorStartup
}

// TLSConfig groups the all-or-nothing TLS / mTLS material.
//
//   - LANTERN_TLS_CERT_FILE              PEM cert path (enables TLS)
//   - LANTERN_TLS_KEY_FILE               PEM key  path
//   - LANTERN_TLS_CLIENT_CA_FILE         PEM client CA path (enables mTLS)
type TLSConfig struct {
	CertFile     string
	KeyFile      string
	ClientCAFile string
	CertPEM      string
	KeyPEM       string
	ClientCAPEM  string
}

// Config aggregates every focused sub-config. It is constructed once at
// startup from captured input and then projected into sub-configs that each provider
// consumes — providers MUST NOT take *Config when they only need one slice of
// it (SRP). main / App may keep *Config because they observe several aspects
// for startup logging.
type Config struct {
	Net                  NetConfig
	TLS                  TLSConfig
	RateLimit            RateLimitConfig
	Observability        ObservabilityConfig
	Tracing              TracingConfig
	Cache                CacheConfig
	Shutdown             ShutdownConfig
	Validation           ValidationLimits
	Traversal            TraversalConfig
	Security             SecurityConfig
	Changes              ChangeConfig
	LLM                  LLMConfig
	Scan                 ScanConfig
	Search               SearchConfig
	MutationLog          MutationLogConfig
	Receipts             ReceiptConfig
	GraphSnapshotSpool   GraphSnapshotSpoolConfig
	Replication          ReplicationConfig
	Peer                 PeerConfig
	PeerPlane            PeerPlaneConfig
	AntiEntropy          AntiEntropyConfig
	Readiness            ReadinessConfig
	CORS                 CORSConfig
	Backup               backup.Config
	operationalBootstrap OperationalBootstrapConfig
}

// NewConfig loads every sub-config from the captured environment, then validates the
// load (#847): set-but-malformed values and unknown LANTERN_* names are
// logged as warnings, and — when LANTERN_STRICT_CONFIG=true — turned into a
// boot failure so a typo is caught in staging instead of silently running on
// defaults. Strict mode turns those parser findings into a boot failure;
// semantic validation failures such as negative capacity budgets are rejected
// in every mode.
func NewConfig(environment []string) (*Config, error) {
	return LoadConfig(envconfig.NewReader(environment))
}

// LoadConfig composes all settings from one captured input and diagnostics context.
// Callers must provide a fresh Reader for each independent configuration load.
func LoadConfig(reader *envconfig.Reader) (*Config, error) {
	securityConfig, err := loadSecurityConfig(reader)
	if err != nil {
		return nil, err
	}
	peer := loadPeerConfig(reader)
	peerPlane, err := loadPeerPlaneConfig(reader, securityConfig, peer)
	if err != nil {
		return nil, err
	}
	changeConfig, err := loadChangeConfig(reader, securityConfig, peerPlane)
	if err != nil {
		return nil, err
	}
	receipts := loadReceiptConfig(reader)
	graphSnapshotSpool, err := selectGraphSnapshotSpoolForSecurity(reader, securityConfig, receipts.Mode)
	if err != nil {
		return nil, err
	}
	authorCustodyFile, err := ReadDataAuthorCustodyFile(reader)
	if err != nil {
		return nil, err
	}
	authorGenesis, err := readDataAuthorGenesisStartup(reader, peerPlane, authorCustodyFile)
	if err != nil {
		return nil, err
	}
	operational := config.Load(reader, securityConfig.Mode == "oidc")
	cfg := &Config{
		Security:           securityConfig,
		PeerPlane:          peerPlane,
		Changes:            changeConfig,
		GraphSnapshotSpool: graphSnapshotSpool,
		Net:                operational.Net,
		TLS: TLSConfig{
			CertFile:     envconfig.TLSCertFile.Read(reader),
			KeyFile:      envconfig.TLSKeyFile.Read(reader),
			ClientCAFile: envconfig.TLSClientCAFile.Read(reader),
		},
		RateLimit:     operational.RateLimit,
		Observability: operational.Observability,
		Cache:         CacheConfig{CacheSettings: operational.Cache, namespaceFormat: keyspace.Version, authorCustodyFile: authorCustodyFile, authorGenesis: authorGenesis},
		Shutdown:      operational.Shutdown,
		Validation:    operational.Validation,
		Traversal:     operational.Traversal,
		Tracing:       operational.Tracing,
		LLM:           loadLLMConfig(reader),
		Scan:          operational.Scan,
		Search:        operational.Search,
		MutationLog:   loadMutationLogConfig(reader),
		Receipts:      receipts,
		Replication:   loadReplicationConfig(reader, peerPlane),
		Readiness:     loadReadinessConfig(reader),
		Peer:          peer,
		AntiEntropy:   loadAntiEntropyConfig(reader),
		CORS:          loadCORSConfig(reader),
		Backup:        loadBackupConfig(reader),
	}
	cfg.PeerPlane.authorArtifact, err = loadAuthorSnapshotPublicationConfig(reader, cfg)
	if err != nil {
		return nil, err
	}
	if len(securityConfig.AuthorityJSON) != 0 {
		cfg.TLS.CertPEM = securityConfig.TLS.CertPEM
		cfg.TLS.KeyPEM = securityConfig.TLS.KeyPEM
		cfg.TLS.ClientCAPEM = securityConfig.TLS.ClientCAPEM
	}
	// Config validation runs before the composition root can install the
	// process-wide logger. Build the same configured logger here so bootstrap
	// records are structured (and keep their severity in collectors such as
	// GKE Cloud Logging) instead of falling back to slog's plain-text stderr
	// handler.
	if err := config.CheckEnvironment(reader, newLogger(cfg.Observability, os.Stderr)); err != nil {
		return nil, err
	}
	if err := operational.Validate(); err != nil {
		return nil, err
	}
	if err := cfg.MutationLog.validateRetainedBytes(); err != nil {
		return nil, err
	}
	if err := validateDataAuthorProfile(cfg.Replication, cfg.Receipts.Mode, authorCustodyFile); err != nil {
		return nil, err
	}
	if err := validateReceiptConfig(cfg.Receipts, cfg.Backup, cfg.Replication); err != nil {
		return nil, err
	}
	if cfg.Cache.authorGenesis.certificateFile != "" {
		cfg.Cache.authorGenesis.origin = cfg.Replication.NodeID
		if err := cfg.Cache.authorGenesis.setProfile(cfg.Receipts); err != nil {
			return nil, err
		}
	}
	if err := validateGraphSnapshotSpoolConfig(cfg.GraphSnapshotSpool, cfg.Receipts.Mode, cfg.PeerPlane); err != nil {
		return nil, err
	}
	if limit := cfg.Cache.StorageVolumeBudgetBytes; limit != 0 {
		cfg.Cache.StorageVolumeBudget = scratch.NewVolumeBudget(limit)
	}
	cfg.operationalBootstrap = captureOperationalBootstrap(reader, cfg.RateLimit, cfg.Backup)
	return cfg, nil
}

// Sub-config selectors. The composition root uses these to pass each focused struct to
// the providers that need it, so no provider has to depend on the full
// *Config aggregate.

func NewTracingConfig(c *Config) TracingConfig             { return c.Tracing }
func NewNetConfig(c *Config) NetConfig                     { return c.Net }
func NewTLSConfig(c *Config) TLSConfig                     { return c.TLS }
func NewRateLimitConfig(c *Config) RateLimitConfig         { return c.RateLimit }
func NewObservabilityConfig(c *Config) ObservabilityConfig { return c.Observability }
func NewCacheConfig(c *Config) CacheConfig {
	cache := c.Cache
	if cache.authorCustodyFile != "" {
		cache.authorStartup = &dataAuthorStartup{identityConfig: c.PeerPlane.Identity}
	}
	return cache
}
func NewShutdownConfig(c *Config) ShutdownConfig     { return c.Shutdown }
func NewValidationLimits(c *Config) ValidationLimits { return c.Validation }
func NewTraversalConfig(c *Config) TraversalConfig   { return c.Traversal }
func NewScanConfig(c *Config) ScanConfig             { return c.Scan }
func NewSearchConfig(c *Config) SearchConfig         { return c.Search }
