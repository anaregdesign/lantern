package provider

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/backup"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/internal/envconfig"
	domainmetrics "github.com/anaregdesign/lantern/server/metrics"
)

// ReceiptMode selects the process state owner before any listener or
// replication worker is constructed.
type ReceiptMode string

const (
	ReceiptModeGraphOnly ReceiptMode = "graph-only"
	ReceiptModeFresh     ReceiptMode = "fresh"
	ReceiptModeRestart   ReceiptMode = "restart"
)

// ReceiptConfig is the durable-runtime contract.
//
//   - LANTERN_RECEIPT_MODE            graph-only (default), fresh, or restart
//   - LANTERN_RECEIPT_EPOCH           nonzero 32-hex-character deployment epoch
//   - LANTERN_RECEIPT_RETENTION       immutable one-hour to 30-day Go duration
//   - LANTERN_RECEIPT_MAX_ENTRIES     positive retained-receipt entry cap
//   - LANTERN_RECEIPT_MAX_BYTES       positive retained-receipt logical byte cap
//   - LANTERN_NODE_ID                 optional native peer Origin assertion, required for standalone Receipt
//
// Durable construction alone does not enable a public receipt surface. Final
// activation additionally requires runtime, backup, recovery, and bearer-auth
// certification. Fresh never overwrites existing bytes; restart requires the
// matching Tarp database and receipt policy.
type ReceiptConfig struct {
	Mode       ReceiptMode
	Epoch      mutationreceipt.Epoch
	Retention  time.Duration
	MaxEntries int
	MaxBytes   int
}

func loadReceiptConfig(reader *envconfig.Reader) ReceiptConfig {
	mode := ReceiptMode(strings.TrimSpace(envconfig.ReceiptMode.Read(reader)))
	epochText := strings.TrimSpace(envconfig.ReceiptEpoch.Read(reader))
	retention := envconfig.ReceiptRetention.Read(reader)
	maxEntries := envconfig.ReceiptMaxEntries.Read(reader)
	maxBytes := envconfig.ReceiptMaxBytes.Read(reader)

	var epoch mutationreceipt.Epoch
	if epochText != "" {
		decoded, err := hex.DecodeString(epochText)
		if err != nil || len(decoded) != len(epoch) {
			reader.Malformed(envconfig.ReceiptEpoch.Key(), epochText, "must be exactly 32 hexadecimal characters")
		} else {
			copy(epoch[:], decoded)
		}
	}
	return ReceiptConfig{
		Mode: mode, Epoch: epoch, Retention: retention,
		MaxEntries: maxEntries, MaxBytes: maxBytes,
	}
}

func validateReceiptConfig(
	config ReceiptConfig,
	backups backup.Config,
	replication ReplicationConfig,
) error {
	if replication.nodeIDExplicit && replication.NodeID == (hlc.NodeID{}) {
		return errors.New("LANTERN_NODE_ID must be a nonzero 32-hex-character value")
	}
	switch config.Mode {
	case ReceiptModeGraphOnly:
		if config.Epoch != (mutationreceipt.Epoch{}) ||
			config.Retention != 0 || config.MaxEntries != 0 || config.MaxBytes != 0 {
			return errors.New("LANTERN_RECEIPT_MODE=graph-only cannot be combined with receipt policy settings")
		}
		return nil
	case ReceiptModeFresh, ReceiptModeRestart:
	default:
		return fmt.Errorf("LANTERN_RECEIPT_MODE must be exactly graph-only, fresh, or restart")
	}
	if config.Epoch == (mutationreceipt.Epoch{}) {
		return errors.New("LANTERN_RECEIPT_EPOCH must be a nonzero 32-hex-character value in receipt mode")
	}
	if !replication.nativePeerPlane && !replication.nodeIDExplicit {
		return errors.New("LANTERN_NODE_ID must be explicitly set to a nonzero 32-hex-character value in standalone receipt mode")
	}
	if config.MaxBytes <= 0 {
		return errors.New("LANTERN_RECEIPT_MAX_BYTES must be positive in receipt mode")
	}
	if _, err := mutationreceipt.New(config.receiptConfig(time.Time{})); err != nil {
		return fmt.Errorf("durable receipt policy: %w", err)
	}
	if backups.RestoreRequired && !backups.RestoreOnStart {
		return errors.New("LANTERN_BACKUP_RESTORE_REQUIRED requires LANTERN_BACKUP_RESTORE_ON_START in receipt mode")
	}
	return nil
}

func (c ReceiptConfig) receiptConfig(clockHighWater time.Time) mutationreceipt.Config {
	return mutationreceipt.Config{
		Epoch:          c.Epoch,
		Retention:      c.Retention,
		MaxEntries:     c.MaxEntries,
		MaxBytes:       uint64(c.MaxBytes),
		ClockHighWater: clockHighWater,
	}
}

// NewReceiptConfig returns the ReceiptConfig slice of Config.
func NewReceiptConfig(c *Config) ReceiptConfig { return c.Receipts }

// NewServingRuntime is the sole production state-composition boundary. It
// opens the node-owned graph database and binds the selected receipt policy
// before any selector exposes state.
func NewServingRuntime(
	config ReceiptConfig,
	cacheConfig CacheConfig,
	searchConfig SearchConfig,
	logConfig MutationLogConfig,
	replicationConfig ReplicationConfig,
	backups backup.Config,
	metrics *domainmetrics.DomainMetrics,
) (_ *dataruntime.ServingRuntime, cleanup func(), err error) {
	if err := validateReceiptConfig(config, backups, replicationConfig); err != nil {
		return nil, nil, err
	}
	if err := logConfig.validateRetainedBytes(); err != nil {
		return nil, nil, err
	}
	options := mutationlog.Options{
		Capacity:                 logConfig.Capacity,
		SubscriberBuffer:         logConfig.SubscriberBuffer,
		RetainedStorageByteLimit: uint64(logConfig.RetainedBytes),
	}
	if metrics != nil {
		options.OnDrop = metrics.OnMutationLogSubscriberDropped
		metrics.SetMutationLogCapacity(logConfig.Capacity)
	}

	runtime, err := newTarpServingRuntime(context.Background(), config, cacheConfig, searchConfig, replicationConfig, options, backups)
	if err != nil {
		return nil, nil, err
	}
	return runtime, func() { _ = runtime.Close() }, nil
}

func receiptGraphConfigurator(
	cacheConfig CacheConfig,
	searchConfig SearchConfig,
) func(*graphcache.GraphCache[string, *pb.Vertex]) error {
	return func(graph *graphcache.GraphCache[string, *pb.Vertex]) error {
		ConfigureGraphCache(graph, cacheConfig, searchConfig)
		return nil
	}
}

// runtimeCertified is an identity-bearing ordering marker that cannot be
// constructed outside this package. Listener and replication providers
// require it to verify their dependencies belong to the certified runtime.
type runtimeCertified struct {
	valid                   bool
	runtime                 *dataruntime.ServingRuntime
	primary                 *dataruntime.Executor
	replication             *dataruntime.Replication
	replicationSendMaxBytes int
}

// publicReceiptsCertified is the final pre-listener activation barrier.
// Its constructor requires the exact certified runtime and its production
// backup path.
type publicReceiptsCertified struct {
	valid bool
}

// NewRuntimeCertified completes the production composition barrier.
func NewRuntimeCertified(
	runtime *dataruntime.ServingRuntime,
	primary *dataruntime.Executor,
	replication *dataruntime.Replication,
	netConfig NetConfig,
) (runtimeCertified, error) {
	if err := runtime.CertifyStartupInstallation(
		primary,
		replication,
		netConfig.MaxSendMsgBytes,
	); err != nil {
		return runtimeCertified{}, fmt.Errorf("certify serving runtime: %w", err)
	}
	return runtimeCertified{
		valid:                   true,
		runtime:                 runtime,
		primary:                 primary,
		replication:             replication,
		replicationSendMaxBytes: netConfig.MaxSendMsgBytes,
	}, nil
}

// NewOIDCPublicReceiptsCertified activates receipts only after the exact data
// service has its native Principal/Role boundary installed.
func NewOIDCPublicReceiptsCertified(config ReceiptConfig, security *SecurityRuntime, runtime *dataruntime.ServingRuntime, primary *dataruntime.Executor, backupper *backup.Backupper, certified runtimeCertified, public publicSecurityCertified) (publicReceiptsCertified, error) {
	if security == nil || public.runtime != security || security.data != runtime {
		return publicReceiptsCertified{}, errors.New("receipt activation requires the exact public security runtime")
	}
	if public.backup != backupper || backupper == nil || !backupper.UsesExecutor(primary) {
		return publicReceiptsCertified{}, errors.New("receipt activation requires the exact managed backup producer")
	}
	return certifyPublicReceipts(config, security.mode == "oidc", runtime, primary, certified)
}

func certifyPublicReceipts(config ReceiptConfig, authenticated bool, runtime *dataruntime.ServingRuntime, primary *dataruntime.Executor, certified runtimeCertified) (publicReceiptsCertified, error) {
	if !certified.valid || runtime == nil || primary == nil ||
		certified.runtime != runtime || certified.primary != primary ||
		certified.replication == nil {
		return publicReceiptsCertified{}, errors.New("public receipt activation requires the exact certified serving runtime")
	}
	switch config.Mode {
	case ReceiptModeGraphOnly:
		if runtime.ReceiptsEnabled() {
			return publicReceiptsCertified{}, errors.New("public receipt activation mode differs from the serving runtime")
		}
	case ReceiptModeFresh, ReceiptModeRestart:
		if !runtime.ReceiptsEnabled() {
			return publicReceiptsCertified{}, errors.New("public receipt activation mode differs from the serving runtime")
		}
		if authenticated {
			if err := runtime.ActivatePublicReceipts(primary, certified.replication); err != nil {
				return publicReceiptsCertified{}, fmt.Errorf("activate public receipts: %w", err)
			}
		}
	default:
		return publicReceiptsCertified{}, errors.New("public receipt activation received an invalid runtime mode")
	}
	return publicReceiptsCertified{valid: true}, nil
}

func NewRuntimeGraph(runtime *dataruntime.ServingRuntime) *graphcache.GraphCache[string, *pb.Vertex] {
	return runtime.GraphCache()
}
