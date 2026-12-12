package dataruntime

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
)

// ServingRuntime is the single process-owned state cut installed before any
// listener or replication worker is constructed. Constructing a durable
// runtime alone does not enable receipt capability, status, or receipt-bearing
// mutation RPCs; production activation requires the final certified barrier.
type ServingRuntime struct {
	assembleOnce    sync.Once
	primary         *Executor
	replication     *Replication
	tarp            *tarpRelay
	graph           *graphcache.GraphCache[string, *pb.Vertex]
	log             *mutationlog.Log
	clock           *hlc.Clock
	origins         *originStateTracker
	receipt         *receiptServingRuntime
	owner           io.Closer
	namespaceFormat string
	managedGraph    bool
	frames          *certifiedReplicationFrames
	exportWork      exportWorkAdmission
	closed          atomic.Bool
	close           sync.Once
	closeErr        error
	graphPolicy     atomic.Pointer[GraphPolicyOwner]

	vertexDecodeCache *vertexDecodeCache
}

// All three serving surfaces receive the same proof after retained frames and
// receiver-local relay projections fit the configured send limit.
type certifiedReplicationFrames struct{ maxBytes int }

type receiptLedger struct {
	store *mutationreceipt.Store
	// The detached, standalone executor may bind a memory catalog. Certified
	// Tarp runtimes borrow retired evidence from the selected generation.
	retired *retiredReceiptCatalogSlot
}

type receiptServingRuntime struct {
	*receiptLedger
	policy                  mutationreceipt.Config
	epoch                   mutationreceipt.Epoch
	generation              [16]byte
	committedBaseline       [32]byte
	operationAdmission      *receiptOperationAdmission
	baselineCodec           ReceiptBaselineArchiveCodec
	retiredSpoolPath        string
	defaultTTL              time.Duration
	mixedRowRunScratchBytes uint64
	configureGraph          func(*graphcache.GraphCache[string, *pb.Vertex]) error
	installFault            func(receiptBaselineInstallFaultPoint) error
	backupSource            *ReceiptWholeStateSource
	publicExecutor          atomic.Pointer[Executor]
	noLongerProvableLookups atomic.Uint64
	retiredPrune            tarpRetiredReceiptPruneCursor // guarded by store.WithClock

	requiresSelectedSnapshotGraph bool
}

// ReceiptDatabaseConfig is the validated input for a fresh or
// same-epoch restart. The caller supplies the production graph policy before
// replay; all durable ownership remains inside the returned ServingRuntime.
type ReceiptDatabaseConfig struct {
	Path            string
	NamespaceFormat string
	Receipt         mutationreceipt.Config
	Log             mutationlog.Options
	DefaultTTL      time.Duration
	ConfigureGraph  func(*graphcache.GraphCache[string, *pb.Vertex]) error
	NodeID          hlc.NodeID
	Now             time.Time
	BaselineCodec   ReceiptBaselineArchiveCodec
	AuthorCustody   *AuthorCustodyRuntime

	// Zero disables the sort-run limit for new local mixed writes.
	MixedRowRunScratchBytes uint64
}

// newGraphRuntime assembles the shared graph, clock and origin tracker.
// The storage constructor binds and owns the durable journal before publication.
func newGraphRuntime(
	graph *graphcache.GraphCache[string, *pb.Vertex],
	log *mutationlog.Log,
	clock *hlc.Clock,
	namespaceFormat ...string,
) (*ServingRuntime, error) {
	if graph == nil || log == nil || clock == nil {
		return nil, errors.New("service: graph-only runtime requires graph, log, and clock")
	}
	format := ""
	if len(namespaceFormat) > 1 {
		return nil, errors.New("service: multiple namespace formats")
	}
	if len(namespaceFormat) == 1 {
		format = namespaceFormat[0]
	}
	if err := validateDataFormat(format); err != nil {
		return nil, err
	}
	if err := ensureRuntimeEdgeHistory(graph, format); err != nil {
		return nil, err
	}
	return &ServingRuntime{
		graph: graph, log: log, clock: clock, origins: newOriginStateTracker(), owner: log,
		namespaceFormat: format,
	}, nil
}

func validateReceiptDatabaseConfig(config ReceiptDatabaseConfig) error {
	if err := validateDataFormat(config.NamespaceFormat); err != nil {
		return err
	}
	if config.Path == "" || !filepath.IsAbs(config.Path) ||
		config.ConfigureGraph == nil || config.Log.WAL != nil {
		return errors.New("service: receipt database requires an absolute path, graph policy, and no preconfigured journal")
	}

	if config.NodeID == (hlc.NodeID{}) {
		return errors.New("service: receipt database requires a nonzero node ID")
	}
	if _, err := mutationreceipt.New(config.Receipt); err != nil {
		return fmt.Errorf("service: receipt database policy: %w", err)
	}
	return nil
}

func ensureRuntimeEdgeHistory(graph *graphcache.GraphCache[string, *pb.Vertex], namespace string) error {
	if namespace == "" || graph.RetainsDanglingEdgeHistory() {
		return nil
	}
	if graph.VertexCount() != 0 || graph.EdgeCount() != 0 {
		return errors.New("service: namespaced graph must select retained Edge history before writes")
	}
	graph.RetainDanglingEdgeHistory()
	return nil
}

func durableRuntimeGraphPolicy(config ReceiptDatabaseConfig) func(*graphcache.GraphCache[string, *pb.Vertex]) error {
	return func(graph *graphcache.GraphCache[string, *pb.Vertex]) error {
		if err := ensureRuntimeEdgeHistory(graph, config.NamespaceFormat); err != nil {
			return err
		}
		return config.ConfigureGraph(graph)
	}
}

func clearReceiptClockHighWater(config mutationreceipt.Config) mutationreceipt.Config {
	config.ClockHighWater = time.Time{}
	return config
}

func newReceiptRuntimeGeneration() ([16]byte, error) {
	var generation [16]byte
	if _, err := io.ReadFull(rand.Reader, generation[:]); err != nil {
		return generation, fmt.Errorf("service: receipt runtime generation: %w", err)
	}
	if generation == ([16]byte{}) {
		return generation, errors.New("service: receipt runtime generation is zero")
	}
	return generation, nil
}

// NodeID is the origin used by both local mutation stamps and replication.
func (r *ServingRuntime) NodeID() hlc.NodeID { return r.clock.NodeID() }

// GraphCache exposes the shared graph for provider wiring and snapshot installation.
// Serving mutations go through Executor so the graph, durable rows, and log advance together.
func (r *ServingRuntime) GraphCache() *graphcache.GraphCache[string, *pb.Vertex] {
	return r.graph
}

func (r *ServingRuntime) DataNamespaceFormat() string {
	if r == nil {
		return ""
	}
	return r.namespaceFormat
}

// SharesServingRuntime is a trusted composition check, never a public grant.
func (s *Executor) SharesServingRuntime(runtime *ServingRuntime) bool {
	graph, ok := s.cache.(*graphcache.GraphCache[string, *pb.Vertex])
	return runtime != nil && s.runtime == runtime && ok && graph == runtime.graph
}

// ReceiptsEnabled reports whether this runtime owns the durable receipt ledger.
// Serving public receipt requests also requires the native activation barrier.
func (r *ServingRuntime) ReceiptsEnabled() bool {
	return r != nil && r.receipt != nil
}

// MutationLogStats samples the exact Log installed into both execution surfaces.
func (r *ServingRuntime) MutationLogStats() (length, capacity int, evicted uint64) {
	return r.log.Len(), r.log.Cap(), r.log.Evicted()
}

// MutationLogRetainedStorageBytes samples the published durable suffix.
func (r *ServingRuntime) MutationLogRetainedStorageBytes() uint64 {
	return r.log.RetainedStorageBytes()
}

// ReceiptStats samples the selected durable ledger with its Store counters.
// A graph-only runtime returns the zero value.
func (r *ServingRuntime) ReceiptStats() mutationreceipt.Stats {
	if r == nil || r.receipt == nil || r.receipt.store == nil {
		return mutationreceipt.Stats{}
	}
	stats := r.receipt.store.Stats()
	if r.tarp != nil {
		_ = r.receipt.store.WithStats(func(sample mutationreceipt.Stats) error {
			if err := r.tarp.receiptUsage(r.receipt, &sample); err != nil {
				return err
			}
			stats = sample
			return nil
		})
	}
	stats.NoLongerProvableLookups = r.receipt.noLongerProvableLookups.Load()
	return stats
}

// Executor returns the primary executor for the recovered cut. All callers
// share its publication gates, origin tracker and storage maintenance callback.
func (r *ServingRuntime) Executor() *Executor {
	r.assembleOnce.Do(func() {
		svc := NewExecutor(r.graph).WithReplication(r.log, r.clock, nil)
		svc.origins = r.origins
		svc.runtime = r
		if r.GraphStore() != nil {
			r.graph.SetStorageMaintenance(func(tick func() error) error {
				gate := svc.lockPublicationGate("gc", false)
				defer gate.Unlock()
				if svc.publicGraphFaultLocked() {
					return publicationGapError()
				}
				return tick()
			})
		}
		if r.namespaceFormat != "" {
			svc.WithDataNamespace()
		}
		if r.receipt != nil {
			svc.ledger = r.receipt.receiptLedger
		}
		r.primary = svc
		r.replication = NewReplication(r.log, r.graph, r.clock).WithOriginStates(svc)
		r.replication.runtime = r
	})
	return r.primary
}

// Replication returns the peer surface paired with the runtime's primary executor.
func (r *ServingRuntime) Replication() *Replication {
	r.Executor()
	return r.replication
}

// ownsSurfaces checks the externally supplied execution pair before it can
// certify a frame limit or access a durable backup.
func (r *ServingRuntime) ownsSurfaces(primary *Executor, replication *Replication) bool {
	return r != nil && !r.closed.Load() && primary != nil && primary == r.primary &&
		replication != nil && replication == r.replication &&
		primary.namespaceFormat == r.namespaceFormat && replication.namespaceFormat == r.namespaceFormat
}

// CertifyInstallation verifies that both execution surfaces use this runtime's
// exact state instances, then atomically activates the private follower
// coordinator and receipt Snapshot producer for durable mode. It is the narrow
// cross-package barrier used before any network consumer is constructed.
func (r *ServingRuntime) CertifyInstallation(
	primary *Executor,
	replication *Replication,
) error {
	return r.CertifyInstallationWithReplicationSendLimit(primary, replication, 0)
}

// CertifyInstallationWithReplicationSendLimit additionally binds mutation
// admission and the replication handler to one immutable protobuf message
// limit. A zero limit is explicitly unlimited.
func (r *ServingRuntime) CertifyInstallationWithReplicationSendLimit(
	primary *Executor,
	replication *Replication,
	maxSendBytes int,
) error {
	return r.certifyInstallation(primary, replication, maxSendBytes, false)
}

// CertifyStartupInstallation is the managed composition barrier. Neither
// surface may admit mutations while it runs. Initial namespaced Tarp
// certification can therefore verify the stable retained suffix in place.
func (r *ServingRuntime) CertifyStartupInstallation(
	primary *Executor,
	replication *Replication,
	maxSendBytes int,
) error {
	return r.certifyInstallation(primary, replication, maxSendBytes, true)
}

// RequireManagedGraphProjection binds the Server provider's durable writer
// contract before it hands the runtime to any borrower.
func (r *ServingRuntime) RequireManagedGraphProjection() {
	r.managedGraph = true
}

func (r *ServingRuntime) certifyInstallation(
	primary *Executor,
	replication *Replication,
	maxSendBytes int,
	startup bool,
) error {
	if !r.ownsSurfaces(primary, replication) {
		return errors.New("service: runtime installation requires both surfaces from the same live serving runtime")
	}
	if r.tarp != nil && r.tarp.author != nil && r.tarp.author.stopped != nil {
		return errors.New("service: stopped author selection cannot install listeners")
	}
	if maxSendBytes < 0 {
		return errors.New("service: replication send limit must be zero (unlimited) or positive")
	}
	if r.namespaceFormat != "" && !r.graph.RetainsDanglingEdgeHistory() {
		return errors.New("service: private runtime lacks retained Edge history policy")
	}
	if r.managedGraph && (r.tarp == nil || r.namespaceFormat == "" || !r.graph.UsesSettledUnprojectedEdgeHeaders()) {
		return errors.New("service: managed GraphStore lacks the certified durable projection")
	}
	if r.receipt == nil {
		if primary.ledger != nil || primary.receipts != nil {
			return errors.New("service: graph-only runtime installed receipt state")
		}
		if replication.receiptSnapshotRequired || replication.receiptSnapshotSource != nil {
			return errors.New("service: graph-only runtime installed receipt Snapshot state")
		}
	} else if primary.ledger != r.receipt.receiptLedger {
		return errors.New("service: durable runtime receipt state is not installed")
	}
	if r.frames != nil && (r.frames.maxBytes != maxSendBytes || primary.frames != r.frames || replication.frames != r.frames) {
		return errors.New("service: replication send limit differs from the certified serving runtime")
	}
	visitRetained := r.log.VisitRetained
	if startup && r.frames == nil && r.tarp != nil && r.namespaceFormat != "" {
		visitRetained = r.log.VisitStableRetained
	}
	if err := visitRetained(func(entry mutationlog.Entry) error {
		if _, err := validateReplicationFrameSize(entry.Op, maxSendBytes); err != nil {
			return fmt.Errorf(
				"service: retained replication frame at local log seq %d is not streamable: %w",
				entry.Seq,
				err,
			)
		}
		if _, err := validateReplicationRelayFrameSize(entry.Op, maxSendBytes); err != nil {
			return fmt.Errorf(
				"service: retained replication frame at local log seq %d has an unstreamable receiver-local relay: %w",
				entry.Seq,
				err,
			)
		}
		return nil
	}); err != nil {
		return err
	}
	if r.receipt != nil {
		if _, err := primary.bindReceiptStore(r.receipt.store); err != nil {
			return fmt.Errorf("service: bind durable receipt coordinator: %w", err)
		}
		if replication.receiptSnapshotSource == nil {
			source, err := primary.ReceiptWholeStateSource()
			if err != nil {
				return err
			}
			if err := replication.ConfigureReceiptSnapshot(source, r.receipt.policy); err != nil {
				return fmt.Errorf("service: configure durable receipt Snapshot: %w", err)
			}
		} else if !replication.receiptSnapshotRequired ||
			!replication.receiptSnapshotSource.belongsTo(replication) ||
			replication.receiptSnapshotPolicy != r.receipt.policy {
			return errors.New("service: durable receipt Snapshot configuration differs from the serving runtime")
		}
	}
	if r.frames == nil {
		r.frames = &certifiedReplicationFrames{maxBytes: maxSendBytes}
		primary.frames = r.frames
		replication.frames = r.frames
	}
	return nil
}

// ReceiptWholeStateBackupSource returns the exact source installed during
// runtime certification. It exposes no receipt mutation or status surface.
func (r *ServingRuntime) ReceiptWholeStateBackupSource(
	primary *Executor,
	replication *Replication,
) (*ReceiptWholeStateSource, mutationreceipt.Config, error) {
	if !r.ownsSurfaces(primary, replication) || r.receipt == nil ||
		primary.ledger != r.receipt.receiptLedger ||
		!replication.receiptSnapshotRequired ||
		replication.receiptSnapshotSource == nil ||
		!replication.receiptSnapshotSource.belongsTo(replication) ||
		replication.receiptSnapshotPolicy != r.receipt.policy ||
		r.frames == nil || primary.frames != r.frames || replication.frames != r.frames {
		return nil, mutationreceipt.Config{}, errors.New(
			"service: receipt backup source requires the exact certified serving runtime",
		)
	}
	if r.clock.NodeID() == (hlc.NodeID{}) || r.receipt.generation == ([16]byte{}) {
		return nil, mutationreceipt.Config{}, errors.New("service: certified receipt backup identity is invalid")
	}
	return replication.receiptSnapshotSource, r.receipt.policy, nil
}

// CertifyReceiptBackup binds the exact runtime/executor/replication cut to the
// production whole-state backup source. Public receipts remain disabled until
// this proof and bearer-auth activation both complete.
func (r *ServingRuntime) CertifyReceiptBackup(
	primary *Executor,
	replication *Replication,
) error {
	if _, _, err := r.ReceiptWholeStateBackupSource(primary, replication); err != nil {
		return err
	}
	r.receipt.backupSource = replication.receiptSnapshotSource
	return nil
}

// ActivatePublicReceipts enables capability, status, and receipt-bearing Vertex
// Put, exact Vertex Delete, exact Edge Delete, and contribution-keyed Edge Add
// only for the durable cut certified for recovery, replication, and backup.
func (r *ServingRuntime) ActivatePublicReceipts(
	primary *Executor,
	replication *Replication,
) error {
	if r == nil || r.closed.Load() || r.receipt == nil ||
		replication == nil || r.receipt.backupSource == nil || r.receipt.backupSource != replication.receiptSnapshotSource {
		return errors.New("service: public receipts require a live recovery- and backup-certified durable runtime")
	}
	if _, _, err := r.ReceiptWholeStateBackupSource(primary, replication); err != nil {
		return err
	}
	r.receipt.publicExecutor.Store(primary)
	return nil
}

// Close drains the relay and releases the backing store exactly once.
func (r *ServingRuntime) Close() error {
	if r == nil {
		return nil
	}
	r.close.Do(func() {
		r.closed.Store(true)
		r.vertexDecodeCache.close()
		if r.tarp != nil {
			r.tarp.snapshotOrigins.close()
			r.tarp.uncertainOrigins.close()
		}
		if r.tarp != nil && r.tarp.searchRefresh != nil {
			r.tarp.searchRefresh.stop()
		}
		if r.owner != nil {
			r.closeErr = r.owner.Close()
		}
		if r.tarp != nil && r.tarp.searchRefresh != nil {
			r.closeErr = errors.Join(r.closeErr, r.tarp.searchRefresh.closeDerived())
		}
		if r.tarp != nil && r.tarp.author != nil {
			r.closeErr = errors.Join(r.closeErr, r.tarp.author.Owner.Close())
		}
	})
	return r.closeErr
}
