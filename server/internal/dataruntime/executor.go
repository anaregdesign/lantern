package dataruntime

import (
	"context"
	"crypto/cipher"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	coregraph "github.com/anaregdesign/lantern/core/graph"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	"github.com/anaregdesign/lantern/core/search"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/application/vertexread"
	"github.com/anaregdesign/lantern/server/internal/protoschema"
	"github.com/anaregdesign/lantern/server/internal/prototime"
	"github.com/anaregdesign/lantern/server/internal/query"
	"github.com/anaregdesign/lantern/server/internal/rpcwire"
	"github.com/anaregdesign/lantern/server/internal/security"
)

// ServiceName is the fully-qualified service name used for per-service
// health reporting (grpc.health.v1, the published wire surface) and as a
// logical metric label.
const ServiceName = "graph.v1.LanternService"

// Executor owns data execution, publication, receipt state and recovery.
// Its in-process methods use physical identities; Public supplies the logical
// admission boundary consumed by server/service/connect.go. Tests may exercise
// the trusted in-process methods directly.
//
// Per-call logging, metrics, recovery, tracing and validation are
// wired up via Connect interceptors in server/provider so handlers
// stay focused on business logic. Handlers honor the incoming
// context — short paths rely on the transport to propagate
// cancellation; the early ctx.Err() checks let us return a clean
// Canceled / DeadlineExceeded *connect.Error when a client already
// gave up.
//
// NewExecutor binds reads and mutations to the same graph. A ServingRuntime
// installs its owned GraphCache before any requests are served.
type Executor struct {
	edgeCreateHA           bool
	dataAuthorization      bool
	securityNow            func() time.Time
	namespaceFormat        string
	namespaceCursor        cipher.AEAD
	cache                  executorReadBackend
	mutations              graphMutationBackend
	runtime                *ServingRuntime
	scan                   ScanLimits
	requestPolicies        RequestPolicySource
	search                 *query.Engine
	searchPolicies         *SearchPolicyOwner
	log                    *mutationlog.Log
	clock                  *hlc.Clock
	origin                 []byte
	onAppend               func()
	logger                 *slog.Logger
	tombstoneTTL           time.Duration
	origins                *originStateTracker
	onApplied              func(origin string)
	onReplicationApply     func(op string)
	onValidationReject     func(reason string)
	onTombstoneClampReject func()
	frames                 *certifiedReplicationFrames
	metrics                HotPathMetrics
	publicationObserver    publicationObserver
	publicationWaiting     publicationWaitingCounters
	publicationClock       func() time.Time // optional test clock; observability only
	traversalTimeout       time.Duration
	traversalWorkBudget    graphcache.PPRWorkBudget
	traversalMaxResults    int
	capacity               atomic.Pointer[CapacityLimits]
	// replicationCutMu keeps a Snapshot cutoff from overtaking a remote
	// ApplyMutation or any local graph/log publication boundary.
	replicationCutMu publicationGate
	// receiptOriginCutMu covers the private receipt coordinator's staged
	// origin row through publication of its matching log entry. LocalSeq
	// readers share this cut without waiting on unrelated legacy WAL retries.
	receiptOriginCutMu sync.RWMutex
	// A peer Snapshot replay may change the graph without appending each
	// mutation to this replica's log. Serialize installs so a successful one
	// cannot clear another install's CDC gap while it is still applying.
	snapshotInstallMu sync.Mutex
	// Held under installer custody until the next admitted attempt.
	snapshotReplayStarted       func() bool
	snapshotGenerationAttempted bool
	snapshotDetachedStaging     bool
	snapshotRefusedRevision     uint64
	// Completion belongs to one admitted live install. Public unary callers
	// may wait for that attempt, then run their original admission checks.
	activeSnapshotInstall atomic.Pointer[snapshotInstallCompletion]
	// Readers hold the shared side while accessing GraphCache and detaching
	// results. Snapshot admission and verified fault-clear take the exclusive
	// side without blocking unrelated WAL publication for a long graph read.
	snapshotReadCutMu sync.RWMutex
	// pendingMutations and its accounting are guarded by replicationCutMu.
	pendingMutations map[hlc.NodeID]map[uint64]*pendingMutation
	pendingCount     int
	pendingBytes     int
	// One failed local graph-first mutation is kept for append-only repair
	// before any later local write can claim its origin seq.
	pendingLocalMutation *pendingMutation
	// publicationFaultCh closes on the first local or relay WAL failure. A fresh
	// channel is installed only after all failed frontiers are repaired, so
	// subscribers attached to the old generation cannot silently resume.
	publicationFaultCh     chan struct{}
	publicationFaultCount  int
	snapshotInstallFaulted bool
	// snapshotInstallSequence correlates local live-install diagnostics only.
	// It is advanced under replicationCutMu after checked admission succeeds.
	snapshotInstallSequence uint64
	// An indeterminate internal receipt WAL commit has no append-only repair
	// path. Keep admission stopped until a future certified restore.
	receiptCommitFaulted bool
	// The recovered ledger is available before certification installs its operations.
	ledger                 *receiptLedger
	receipts               *receiptCoordinator
	graphMutationAdmission sync.Mutex

	// statusInfo + startedAt + startedAtOnce back GetServerStatus
	// (#314). Populated by WithStatusInfo / MarkStarted from the
	// composition root; default zero values keep tests that construct
	// Executor directly compatible (the RPC still returns a
	// well-formed response, just with empty fields).
	statusInfo    StatusInfo
	startedAt     time.Time
	startedAtOnce sync.Once

	// replicationSnapshotter + replicationStatusInfo back
	// GetReplicationStatus (#315). Both nil/zero by default so tests
	// constructing Executor directly get a well-formed
	// "single-instance, no peers" response.
	replicationSnapshotter ReplicationSnapshotter
	replicationStatusInfo  ReplicationStatusInfo
}

// HotPathMetrics is the narrow observability surface consumed by the
// hot-path handlers (#220). Implemented by *server/metrics.DomainMetrics in
// production; tests can install a fake to assert per-RPC instrumentation
// fires.
//
// Implementations must be safe for concurrent use.
type HotPathMetrics interface {
	OnIlluminate(algorithm, reduction, objective, weighting string, visitedVertices, visitedEdges int, traversal, optimize time.Duration)
	OnIlluminateResult(algorithm, reduction, objective, weighting, phase, code string)
	OnScan(op string, results int, duration time.Duration)
	OnSearchExecution(observation SearchObservation)
	OnBatch(op string, size int)
	OnGetVertices(hits, misses int)
	OnGetEdges(hits, misses int)
	OnEdgeContribDeduped(n int)
}

type noopHotPathMetrics struct{}

func (noopHotPathMetrics) OnIlluminate(string, string, string, string, int, int, time.Duration, time.Duration) {
}
func (noopHotPathMetrics) OnIlluminateResult(string, string, string, string, string, string) {
}
func (noopHotPathMetrics) OnScan(string, int, time.Duration)   {}
func (noopHotPathMetrics) OnSearchExecution(SearchObservation) {}
func (noopHotPathMetrics) OnBatch(string, int)                 {}
func (noopHotPathMetrics) OnGetVertices(int, int)              {}
func (noopHotPathMetrics) OnGetEdges(int, int)                 {}
func (noopHotPathMetrics) OnEdgeContribDeduped(int)            {}

// ScanLimits caps the per-call pagination knobs for the prefix RPCs. It is
// a value type. The Server composition derives it from provider.ScanConfig;
// tests can construct an Executor directly.
type ScanLimits struct {
	ScanDefaultLimit           uint32
	ScanMaxLimit               uint32
	DeleteByPrefixDefaultLimit uint32
	DeleteByPrefixMaxLimit     uint32
}

func defaultScanLimits() ScanLimits {
	return ScanLimits{
		ScanDefaultLimit:           1000,
		ScanMaxLimit:               10000,
		DeleteByPrefixDefaultLimit: 10000,
		DeleteByPrefixMaxLimit:     100000,
	}
}

// SearchLimits configures the SearchVertices RPC. Enabled gates the RPC: a
// false value makes SearchVertices return FAILED_PRECONDITION, mirroring
// the composition root's decision NOT to call GraphCache.EnableSearchIndex
// (the core search backend returns nil for a disabled index, a no-match,
// and an empty query alike, so the gate cannot live in the cache — #624).
// PositionsEnabled records whether adjacency can be verified; phrase requests
// fail closed when false.
// DefaultLimit / MaxLimit cap the per-call ranked-hit count exactly like
// ScanLimits caps the prefix RPCs.
type SearchLimits = query.Limits

func NewExecutor(cache Backend) *Executor {
	s := &Executor{
		cache:               cache,
		mutations:           cache,
		scan:                defaultScanLimits(),
		search:              query.New(query.DefaultLimits()),
		origins:             newOriginStateTracker(),
		publicationFaultCh:  make(chan struct{}),
		metrics:             noopHotPathMetrics{},
		traversalTimeout:    5 * time.Second,
		traversalWorkBudget: graphcache.PPRWorkBudget{MaxPushes: 1_000_000, MaxTouchedEdges: 10_000_000},
		traversalMaxResults: 1024,
	}
	s.replicationCutMu.initialize(s)
	return s
}

// WithScanLimits returns s with its prefix-RPC limits replaced. Intended
// for the Server composition to pass provider.ScanConfig into
// the service without forcing every test caller to construct the struct.
func (s *Executor) WithScanLimits(l ScanLimits) *Executor {
	s.scan = l
	return s
}

// WithSearchLimits returns s with its SearchVertices configuration replaced.
// Intended for the Server composition to pass
// provider.SearchConfig into the service. Defaults leave search disabled so
// unit tests that construct Executor directly get the FAILED_PRECONDITION
// path until they opt in.
func (s *Executor) WithSearchLimits(l SearchLimits) *Executor {
	s.search = query.New(l)
	return s
}

// CapacityLimits carries the aggregate soft caps (#848). Zero (the default)
// means unlimited. Enforced only at the local write-RPC boundary — see
// checkVertexCapacity / checkEdgeCapacity for the conservative formulas and
// the deliberate slack in both directions. ApplyMutation and backup restore
// bypass the caps: rejecting writes peers already committed would break
// convergence, so the caps bound locally-originated growth and every HA node
// applies its own cap at its own RPC boundary.
type CapacityLimits struct {
	MaxVertices int
	MaxEdges    int
}

// WithCapacityLimits returns s with its aggregate capacity caps replaced.
// Intended for the Server composition to pass provider.CacheConfig into the
// service.
func (s *Executor) WithCapacityLimits(l CapacityLimits) *Executor {
	s.capacity.Store(&l)
	return s
}

// checkVertexCapacity rejects a local write that could push the live vertex
// count past the cap. newVertices is the worst-case number of NEW vertices
// the batch can create: len(items) for PutVertices, 2*len(items) for edge
// writes (every edge auto-creates up to two endpoint vertices).
//
// The check is deliberately approximate in both directions (soft cap): a
// batch whose keys mostly already exist can be over-rejected near the cap,
// and concurrent in-flight batches that each passed the check can overshoot
// by their combined size. Neither is an invariant violation — the cap exists
// to fail fast instead of growing until the kernel OOM-kills the process.
func (s *Executor) checkVertexCapacity(newVertices int) error {
	limits := s.capacityLimits()
	if limits.MaxVertices <= 0 {
		return nil
	}
	vertices, _ := s.cache.CapacityFootprint()
	if newVertices <= limits.MaxVertices && vertices <= limits.MaxVertices-newVertices {
		return nil
	}
	if s.onValidationReject != nil {
		s.onValidationReject("capacity")
	}
	return connect.NewError(connect.CodeResourceExhausted, fmt.Errorf(
		"vertex capacity: %d live-plus-Put-barrier footprint + up to %d new would exceed LANTERN_MAX_VERTICES=%d (soft cap, counted conservatively)",
		vertices, newVertices, limits.MaxVertices))
}

// checkEdgeCapacity is the edge-side sibling of checkVertexCapacity;
// newEdges is len(items) (each item writes exactly one (tail, head) bucket).
func (s *Executor) checkEdgeCapacity(newEdges int) error {
	limits := s.capacityLimits()
	if limits.MaxEdges <= 0 {
		return nil
	}
	_, edges := s.cache.CapacityFootprint()
	if newEdges <= limits.MaxEdges && edges <= limits.MaxEdges-newEdges {
		return nil
	}
	if s.onValidationReject != nil {
		s.onValidationReject("capacity")
	}
	return connect.NewError(connect.CodeResourceExhausted, fmt.Errorf(
		"edge capacity: %d live-plus-Put-barrier footprint + up to %d new would exceed LANTERN_MAX_EDGES=%d (soft cap, counted conservatively)",
		edges, newEdges, limits.MaxEdges))
}

// WithAppendObserver installs a metric callback before serving.
func (s *Executor) WithAppendObserver(observer func()) *Executor {
	s.onAppend = observer
	return s
}

// WithReplication wires a standalone executor before use. A ServingRuntime
// supplies its own log and clock when it assembles its primary executor.
func (s *Executor) WithReplication(log *mutationlog.Log, clock *hlc.Clock, onAppend func()) *Executor {
	if s.runtime != nil && (s.runtime.log != log || s.runtime.clock != clock) {
		panic("cannot replace serving runtime log or clock")
	}
	s.log = log
	s.clock = clock
	if clock != nil {
		id := clock.NodeID()
		s.origin = id[:]
	}
	s.onAppend = onAppend
	return s
}

// withReplicationSnapshotCut holds the executor commit boundary only while
// Snapshot copies its origin/log cutoffs and detached graph image, never while
// it sends frames to a potentially slow client. Lock order matches public
// graph reads and Snapshot fault transitions: admission latch, then commit cut.
func (s *Executor) withReplicationSnapshotCut(capture func()) error {
	s.snapshotReadCutMu.RLock()
	defer s.snapshotReadCutMu.RUnlock()
	return s.withCommittedViewNamed("source_cut", func() error {
		capture()
		return nil
	})
}

// withReplicationSubscribeCut pins the same publication boundary while a
// consumer registers its log tail (and, for identity CDC, captures its origin
// vector). The fault channel belongs to that cut's generation, so a transient
// publication failure still gaps the stream even if repair finishes quickly.
func (s *Executor) withReplicationSubscribeCut(capture func(<-chan struct{})) error {
	return s.withCommittedViewNamed("source_cut", func() error {
		capture(s.publicationFaultCh)
		return nil
	})
}

// publicationStatus returns one fault generation. A stream keeps this
// channel even after repair, so a relay publication gap always terminates
// that stream before it can be mistaken for a continuous CDC feed.
func (s *Executor) publicationStatus() (<-chan struct{}, bool) {
	s.replicationCutMu.RLock()
	defer s.replicationCutMu.RUnlock()
	return s.publicationFaultCh, s.publicationFaultCount != 0
}

// WithLogger replaces the slog handle used for local publication warnings
// (e.g. WAL write failures). Defaults to slog.Default() when unset.
func (s *Executor) WithLogger(l *slog.Logger) *Executor {
	s.logger = l
	return s
}

// WithHotPathMetrics installs the hot-path observability sink (#220).
// Defaults to a no-op so unit tests can construct the service without
// pulling in the metrics package.
func (s *Executor) WithHotPathMetrics(m HotPathMetrics) *Executor {
	if m == nil {
		s.metrics = noopHotPathMetrics{}
	} else {
		s.metrics = m
	}
	s.publicationObserver, _ = m.(publicationObserver)
	if sink, ok := m.(interface{ BindPublicationWaiters(func(string) int64) }); ok {
		sink.BindPublicationWaiters(s.publicationWaiting.count)
	}
	return s
}

// WithTombstoneTTL configures the maximum retention window for delete
// tombstones AND the upper bound on caller-supplied Expiration on the
// Add*/Put* RPCs (#183). When d <= 0 the clamp is disabled (legacy
// behaviour) and Delete handlers fall back to the non-HLC backend path.
// Wired from LANTERN_TOMBSTONE_TTL via provider.ReplicationConfig.
func (s *Executor) WithTombstoneTTL(d time.Duration) *Executor {
	s.tombstoneTTL = d
	return s
}

// WithAppliedHook registers a callback invoked after every successful
// remote-mutation apply (ApplyMutation path). The hook receives the
// lowercase-hex encoding of the originating HLC NodeID and is used by
// provider/metrics to bump lantern_replication_applied_total{origin}.
// A nil hook (the default) disables the callback. The hook MUST be
// non-blocking; the apply path holds no locks but synchronously waits
// for the callback to return.
func (s *Executor) WithAppliedHook(f func(origin string)) *Executor {
	s.onApplied = f
	return s
}

// WithReplicationApplyHook registers a callback invoked after every
// successful ApplyMutation, naming the MutationOp oneof variant
// (e.g. "PutVertex", "AddEdges"). Used by provider/metrics to bump
// lantern_replication_apply_total{op}. A nil hook disables the callback.
// The hook MUST be non-blocking.
func (s *Executor) WithReplicationApplyHook(f func(op string)) *Executor {
	s.onReplicationApply = f
	return s
}

// WithValidationRejectHook registers a callback invoked once per
// rejected request, naming the canonical reason (one of
// metrics.validationRejectReasons). Used by provider/metrics to bump
// lantern_validation_rejected_total{reason}. A nil hook disables the
// callback. The hook MUST be non-blocking — it runs synchronously on
// the RPC critical path. Called from validateExpiration (#183) and the
// prefix-scan cursor decode (server/internal/dataruntime/prefix.go).
func (s *Executor) WithValidationRejectHook(f func(reason string)) *Executor {
	s.onValidationReject = f
	return s
}

// WithTombstoneClampRejectHook registers a callback invoked once per
// ApplyMutation Put/Add operation that the tombstone-aware HLC path
// drops because the incoming HLC lost the LWW comparison (against a
// live tombstone OR against a strictly-newer existing entry). Used by
// provider/metrics to bump lantern_tombstone_clamp_rejected_total.
// A nil hook disables the callback. Only fires inside the s.tombstoneTTL > 0
// branch of apply.go — the non-HLC fast path never rejects.
func (s *Executor) WithTombstoneClampRejectHook(f func()) *Executor {
	s.onTombstoneClampReject = f
	return s
}

// WithTraversalTimeout installs the server-side wall-clock budget for the
// traversal-heavy Illuminate RPC (#842). By default every Illuminate runs
// under context.WithTimeout(ctx, d), so a deadline-less client cannot hold
// the graph read lock indefinitely with an expensive PPR or deep BFS; expiry
// surfaces as CodeDeadlineExceeded via the existing ctx polling inside the
// walks. Passing d <= 0 explicitly keeps deadlines client-owned. The budget only
// tightens: a shorter client deadline still wins. Streaming RPCs and scans
// are deliberately NOT covered — scans are collection-bounded by ScanLimits.
func (s *Executor) WithTraversalTimeout(d time.Duration) *Executor {
	s.traversalTimeout = d
	return s
}

// TraversalLimits are the server-owned ceilings for PPR and local-community
// work. The zero-valued wire sentinels top_n=0 and max_size=0 resolve to
// MaxResults, never an unbounded response. MaxPushes and MaxTouchedEdges are
// passed to the core push loop, which returns a typed exhaustion error rather
// than a partial result.
type TraversalLimits struct {
	WorkBudget graphcache.PPRWorkBudget
	MaxResults int
}

// WithTraversalLimits replaces the PPR/community work and result ceilings.
// Non-positive values retain the safe constructor defaults.
func (s *Executor) WithTraversalLimits(l TraversalLimits) *Executor {
	if l.WorkBudget.MaxPushes > 0 {
		s.traversalWorkBudget.MaxPushes = l.WorkBudget.MaxPushes
	}
	if l.WorkBudget.MaxTouchedEdges > 0 {
		s.traversalWorkBudget.MaxTouchedEdges = l.WorkBudget.MaxTouchedEdges
	}
	if l.MaxResults > 0 {
		s.traversalMaxResults = l.MaxResults
	}
	return s
}

func effectiveTraversalResultLimit(requested uint32, maxResults int, field string) (int, error) {
	if requested == 0 {
		return maxResults, nil
	}
	if int64(requested) > int64(maxResults) {
		return 0, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("%s %d exceeds traversal result cap %d", field, requested, maxResults))
	}
	return int(requested), nil
}

// validateExpiration enforces the LANTERN_TOMBSTONE_TTL clamp on
// caller-supplied per-entry expirations. An omitted wire expiration maps to
// Go zero time ("no expiration"); otherwise the
// expiration must not exceed now + tombstoneTTL, which is the longest
// window any tombstone could shadow a late replay. The error message
// names the env var so operators see the knob they need to adjust.
func (s *Executor) validateExpiration(exp time.Time) error {
	if s.tombstoneTTL <= 0 || exp.IsZero() {
		return nil
	}
	if exp.After(time.Now().Add(s.tombstoneTTL)) {
		if s.onValidationReject != nil {
			s.onValidationReject("bad_ttl")
		}
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf(
			"expiration %s exceeds LANTERN_TOMBSTONE_TTL=%s",
			exp.UTC().Format(time.RFC3339Nano), s.tombstoneTTL))
	}
	return nil
}

// tombstoneExpiration returns the wall-clock instant a tombstone stamped
// now would expire, or the zero time when the clamp is disabled.
func (s *Executor) tombstoneExpiration() time.Time {
	if s.tombstoneTTL <= 0 {
		return time.Time{}
	}
	return time.Now().Add(s.tombstoneTTL)
}

// remoteValidationWall preserves the historical wall-clock validation in
// graph-only mode. A durable receipt runtime additionally treats the Store's
// persisted clock high-water as trusted after wall-clock rollback.
func (s *Executor) remoteValidationWall() time.Time {
	localWall := time.Now()
	if s.ledger != nil {
		if highWater := s.ledger.store.Stats().HighWaterMillis; highWater > localWall.UnixMilli() {
			localWall = time.UnixMilli(highWater)
		}
	}
	return localWall
}

// tombstoneDeadlineBounds applies the same origin-HLC and receiver-clock D4
// limits to locally prepared Deletes and replicated Deletes. Local callers
// check it before changing the graph so a clock rollback between sampling
// the deadline and HLC cannot publish a row that peers will reject.
func (s *Executor) tombstoneDeadlineBounds(wallNs int64, expiration time.Time) error {
	return s.tombstoneDeadlineBoundsAt(wallNs, expiration, time.Now())
}

func (s *Executor) tombstoneDeadlineBoundsAt(wallNs int64, expiration, localWall time.Time) error {
	if expiration.IsZero() || s.tombstoneTTL <= 0 {
		return nil
	}
	if expiration.After(time.Unix(0, wallNs).Add(s.tombstoneTTL)) {
		return fmt.Errorf("delete tombstone expiration exceeds origin HLC plus LANTERN_TOMBSTONE_TTL")
	}
	if expiration.After(localWall.Add(s.tombstoneTTL).Add(hlc.DefaultMaxSkew)) {
		return fmt.Errorf("delete tombstone expiration exceeds LANTERN_TOMBSTONE_TTL plus maximum clock skew")
	}
	return nil
}

// sampleDeleteStamp samples the absolute deadline first, then one HLC for
// both the graph effect and published mutation. A clock rollback fails before
// the graph changes rather than making a mutation that followers reject.
func (s *Executor) sampleDeleteStamp() (hlc.Timestamp, time.Time, error) {
	expiration := s.tombstoneExpiration()
	ts := s.clock.Now()
	if err := s.tombstoneDeadlineBounds(ts.WallNs, expiration); err != nil {
		return hlc.Timestamp{}, time.Time{}, connect.NewError(connect.CodeFailedPrecondition, err)
	}
	return ts, expiration, nil
}

// OriginStates returns a snapshot of the per-origin (last_seq, hlc)
// watermark map maintained by local publication and ApplyMutation. Used by
// the PeerStatus RPC (#186). Returns nil when replication is unwired
// (the tracker is nil in test paths that construct Executor
// directly without going through NewExecutor).
func (s *Executor) OriginStates() []OriginState {
	if s.origins == nil {
		return nil
	}
	return s.origins.States()
}

// SubscribeResumeCursor captures the next expected sequence for every
// committed origin under the publication cut. Unlike a public read, this
// internal recovery cursor must remain available during a publication fault:
// a Pump can only retry its unapplied log entry after reconnecting to a peer.
func (s *Executor) SubscribeResumeCursor() (map[string]uint64, error) {
	cursor := make(map[string]uint64)
	add := func(state OriginState) error {
		if state.LastSeq == ^uint64(0) {
			return connect.NewError(connect.CodeResourceExhausted,
				fmt.Errorf("subscribe cursor exhausted for origin %x", state.Origin))
		}
		cursor[hex.EncodeToString(state.Origin[:])] = state.LastSeq + 1
		return nil
	}
	s.replicationCutMu.RLock()
	if s.runtime != nil && s.runtime.tarp != nil && s.snapshotInstallFaulted {
		ctx := context.Background()
		handled, err := s.readSnapshotOrigins(ctx, func(cut tarpPublishedOriginCut, prior bool) error {
			if prior {
				return cut.visit(ctx, add)
			}
			return s.visitAcknowledgedOrigins(ctx, cut, nil, add)
		})
		if handled {
			s.replicationCutMu.RUnlock()
			if err != nil {
				return nil, err
			}
			return cursor, nil
		}
	}
	if s.runtime != nil && s.runtime.tarp != nil && !s.publicGraphFaultLocked() {
		ctx := context.Background()
		cut, err := s.pinPublishedOrigins(ctx)
		s.replicationCutMu.RUnlock()
		if err != nil {
			return nil, err
		}
		defer cut.close()
		if err := cut.visit(ctx, add); err != nil {
			return nil, err
		}
		return cursor, nil
	}
	if handled, err := s.visitGraphFirstResumeOrigins(context.Background(), add); handled {
		s.replicationCutMu.RUnlock()
		if err != nil {
			return nil, err
		}
		return cursor, nil
	}
	// An interrupted publication can have a durable postimage ahead of this
	// process's published cut. Preserve the mirror's exact retry position.
	states := s.OriginStates()
	s.replicationCutMu.RUnlock()
	for _, state := range states {
		if err := add(state); err != nil {
			return nil, err
		}
	}
	return cursor, nil
}

// LocalSeq returns the contiguous committed per-origin cutoff (0 when the
// origin has never been seen, or the tracker is unwired). Used by the
// anti-entropy driver (#186) to compute its catch-up start seq. The receipt
// origin cut prevents a staged receipt publication from exposing its origin
// row before the matching log entry becomes visible, while a legacy WAL retry
// can still expose its prior committed cutoff.
func (s *Executor) LocalSeq(origin hlc.NodeID) uint64 {
	s.receiptOriginCutMu.RLock()
	defer s.receiptOriginCutMu.RUnlock()
	if s.origins == nil {
		return 0
	}
	return s.origins.LocalSeq(origin)
}

// CommittedOriginSequence returns the exact published origin position for
// replication decisions that can surface an invalid or unavailable cut.
func (s *Executor) CommittedOriginSequence(ctx context.Context, origin hlc.NodeID) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, rpcwire.ContextError(err)
	}
	s.replicationCutMu.RLock()
	defer s.replicationCutMu.RUnlock()
	if s.origins == nil {
		return 0, nil
	}
	return s.remoteOriginAtPublicationCut(ctx, origin)
}

type snapshotOriginCutoff struct {
	origin hlc.NodeID
	seq    uint64
}

// ApplySnapshotWatermarks binds the verified origin cutoffs to the install.
// For a durable graph the commit boundary advances the tracker and discards
// obsolete pending effects, so a failed install keeps the previous resume cut.
func (s *Executor) ApplySnapshotWatermarks(cutoffs map[string]uint64, ts hlc.Timestamp) error {
	if s.origins == nil {
		return nil
	}
	validated := make([]snapshotOriginCutoff, 0, len(cutoffs))
	for encoded, seq := range cutoffs {
		decoded, err := hex.DecodeString(encoded)
		if err != nil || len(decoded) != len(hlc.NodeID{}) {
			return fmt.Errorf("snapshot cutoff origin %q is not a 16-byte hex NodeID", encoded)
		}
		var origin hlc.NodeID
		copy(origin[:], decoded)
		if origin == (hlc.NodeID{}) {
			return fmt.Errorf("snapshot cutoff origin %q is a forbidden zero NodeID", encoded)
		}
		validated = append(validated, snapshotOriginCutoff{origin: origin, seq: seq})
	}
	tarpSnapshot := s.runtime != nil && s.runtime.tarp != nil
	var watermarks *graphSnapshotWatermarks
	if tarpSnapshot {
		watermarks = newGraphSnapshotWatermarks(validated, ts)
	}
	s.replicationCutMu.Lock()
	defer s.replicationCutMu.Unlock()
	if s.pendingLocalMutation != nil {
		local := s.clock.NodeID()
		for _, item := range validated {
			if item.origin == local && item.seq >= s.pendingLocalMutation.mutation.GetSeq() {
				return fmt.Errorf("snapshot cutoff for local origin %x would skip unpublished seq %d", local, s.pendingLocalMutation.mutation.GetSeq())
			}
		}
	}
	if tarpSnapshot {
		attempt := s.activeSnapshotInstall.Load()
		if !s.snapshotInstallFaulted || attempt == nil || attempt.watermarks != nil || s.snapshotGenerationAttempted {
			return errors.New("Tarp snapshot cutoffs require an active install without staged cutoffs")
		}
		for _, item := range validated {
			if item.seq != 0 && (ts.WallNs <= 0 || ts.NodeID == (hlc.NodeID{})) {
				return errors.New("Tarp snapshot cutoff has no valid timestamp")
			}
		}
		attempt.watermarks = watermarks
		return nil
	}
	for _, item := range validated {
		s.origins.AdvanceSnapshot(item.origin, item.seq, ts)
		for seq := range s.pendingMutations[item.origin] {
			if seq <= item.seq {
				s.dropPending(item.origin, seq)
			}
		}
	}
	for _, item := range validated {
		if err := s.drainRemoteOrigin(context.Background(), item.origin); err != nil {
			return err
		}
	}
	return nil
}

// OriginStatesCount returns the number of distinct origins currently
// recorded in the per-origin watermark table, or 0 when the tracker is
// unwired. Used by provider/metrics to sample lantern_origin_states_count.
func (s *Executor) OriginStatesCount() int {
	if s.origins == nil {
		return 0
	}
	return s.origins.OriginCount()
}

type searchIndexRecoveryBackend interface {
	BeginSearchIndexRecovery()
	CompleteSearchIndexRecovery() error
}

// BeginSearchIndexRecovery marks an optional derived index incomplete before
// snapshot or restore bulk replay. Backends without search support remain a
// no-op so the executor's narrow fake seams stay source-compatible.
func (s *Executor) BeginSearchIndexRecovery() {
	if recovery, ok := s.cache.(searchIndexRecoveryBackend); ok {
		recovery.BeginSearchIndexRecovery()
	}
}

// CompleteSearchIndexRecovery rebuilds the optional derived index from the
// complete live graph. Graph convergence is preserved even when the rebuild
// returns a configured search-limit error; callers decide how to surface it.
func (s *Executor) CompleteSearchIndexRecovery() error {
	if recovery, ok := s.cache.(searchIndexRecoveryBackend); ok {
		return recovery.CompleteSearchIndexRecovery()
	}
	return nil
}

// Caller holds replicationCutMu and has completed prepareLocalMutationLocked.
func (s *Executor) newLocalMutationLocked(op *pb.MutationOp, ts hlc.Timestamp) *pb.Mutation {
	origin := s.clock.NodeID()
	return &pb.Mutation{
		NamespaceFormat: s.namespaceFormat,
		Seq:             s.origins.LocalSeq(origin) + 1,
		Hlc: &pb.HLCTimestamp{
			WallNs:  ts.WallNs,
			Logical: ts.Logical,
			NodeId:  append([]byte(nil), ts.NodeID[:]...),
		},
		Origin: append([]byte(nil), s.origin...),
		Op:     op,
		// Seq is origin-local; mutationlog.Entry.Seq is the position in
		// this node's mixed local-and-relay stream. Holding the service
		// gate prevents concurrent local writes from claiming the same seq.
	}
}

// appendPreparedLocalMutationLocked never reapplies graph effects. Its owned
// effect envelope is reused verbatim after a graph-first WAL failure.
func (s *Executor) appendPreparedLocalMutationLocked(effect mutationlog.MutationOp) error {
	return s.appendLocalGraphWALLocked(effect, nil, nil)
}

var errLocalMutationOriginGap = errors.New("local mutation origin is not contiguous")

func (s *Executor) appendLocalGraphWALLocked(effect mutationlog.MutationOp, writer *localVertexWALWriter, release func(mutationlog.Entry)) error {
	mutation, err := graphEffectMutation(effect)
	if err != nil {
		return err
	}
	origin := s.clock.NodeID()
	ts := hlcFromProto(mutation.GetHlc())
	if writer == nil {
		if err := s.appendGraphLog(effect, ts); err != nil {
			return err
		}
		if !s.origins.Record(origin, mutation.GetSeq(), ts) {
			return connect.NewError(connect.CodeInternal, fmt.Errorf("mutation origin %x failed to record appended seq %d", origin, mutation.GetSeq()))
		}
	} else {
		originStage, ok := s.origins.stageNext(origin, mutation.GetSeq(), ts)
		if !ok {
			return connect.NewError(connect.CodeInternal, fmt.Errorf("%w: origin %x, seq %d", errLocalMutationOriginGap, origin, mutation.GetSeq()))
		}
		defer originStage.Abort()
		err := s.commitLocalVertexWALLocked(effect, ts, writer, func(entry mutationlog.Entry) {
			if release != nil {
				release(entry)
			}
			originStage.Commit()
		})
		if err != nil {
			return err
		}
	}
	if s.onAppend != nil {
		s.onAppend()
	}
	return nil
}

// Illuminate returns a subgraph rooted at the seed, optionally reduced via
// an (algorithm family, reduction, objective) triple after the traversal
// walk. Edge weighting (RAW vs TF-IDF) is applied BEFORE the walk and
// therefore feeds into both the frontier ranking and any subsequent
// reduction. See #410, #963.
func (s *Executor) Illuminate(ctx context.Context, request *pb.IlluminateRequest) (_ *pb.IlluminateResponse, retErr error) {
	ctx = s.captureRequestPolicy(ctx)
	policy := s.requestPolicy(ctx)
	algoLabel, redLabel, objLabel, weightLabel := illuminateMetricLabels(request)
	phase := "validation"
	defer func() {
		code := "ok"
		if retErr != nil {
			code = connect.CodeOf(retErr).String()
		}
		s.metrics.OnIlluminateResult(algoLabel, redLabel, objLabel, weightLabel, phase, code)
	}()

	if err := ctx.Err(); err != nil {
		return nil, rpcwire.ContextError(err)
	}
	// Server-side traversal budget (#842). Applied to BOTH arms (BFS and
	// PPR) at the top so the whole handler — walk plus any post-traversal
	// reduction — shares one deadline. WithTimeout only ever tightens, so a
	// client deadline shorter than the budget is unaffected.
	if policy.TraversalTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, policy.TraversalTimeout)
		defer cancel()
	}

	weighting := request.GetWeighting()
	// Map the wire weighting axis to the core edge-weight transform applied
	// BEFORE the per-hop top-k prune. RAW/UNSPECIFIED → verbatim weight, TFIDF
	// → the crude hub-suppressor, BM25 → Okapi BM25 over the out-edge
	// distribution (#800).
	coreWeighting := weightingToCore(weighting)
	// vertex_prefix (#602) scopes the traversal frontier to vertices whose key
	// carries the prefix. The server owns the concrete predicate (S = string
	// here); core only ever sees keep func(string) bool (#601). An empty prefix
	// leaves keep nil, i.e. an unfiltered walk. The closure is applied inside
	// the BFS BEFORE per-hop top-k and BEFORE any MST/SPT reduction below, so
	// the result is an induced subgraph (non-matching vertices are not
	// traversable bridges) and the seed stays as the anchor.
	var keep func(string) bool
	if p := request.GetVertexPrefix(); p != "" {
		keep = func(s string) bool { return strings.HasPrefix(s, p) }
	}

	var (
		g            *coregraph.Graph[string, *pb.Vertex]
		expirations  map[string]map[string]time.Time
		traversalDur time.Duration
		optimizeDur  time.Duration
		err          error
	)

	// Dispatch on the params oneof (#846): the selected case IS the traversal
	// family, and each arm reads only the knobs its family understands —
	// cross-algorithm misconfiguration is unrepresentable on the wire. Family
	// selection is required: an unset oneof (including a stale pre-#846 request
	// that only carries retired fields) is rejected rather than silently becoming
	// a zero-hop BFS walk.
	params := request.GetParams()
	if params == nil {
		return nil, invalidIlluminateParams("traversal family is required")
	}
	switch params := params.(type) {
	case *pb.IlluminateRequest_Ppr:
		if params.Ppr == nil {
			return nil, invalidIlluminateParams("ppr params are required")
		}
		// Personalized PageRank is a distinct traversal path, not a
		// post-traversal reduction (#801): it row-normalises the weighted
		// out-edges into a transition matrix and runs ACL forward-push from the
		// seed, returning a one-hop relevance star (seed→v carries pi[v]). It
		// is intrinsically a relevance maximiser with no per-hop step
		// semantics — which is why PprParams carries neither knob; top_n caps
		// the star by mass. There is no expirations map because the star
		// edges are synthetic.
		ppr := params.Ppr
		topN, limitErr := effectiveTraversalResultLimit(ppr.GetTopN(), policy.Traversal.MaxResults, "ppr.top_n")
		if limitErr != nil {
			return nil, limitErr
		}
		alpha, epsilon := resolvePPRParams(ppr.GetRestartProb(), ppr.GetEpsilon())
		phase = "traversal"
		traversalStart := time.Now()
		cached := func() error {
			g, err = s.cache.PersonalizedPageRankWithWorkBudgetContext(ctx, request.GetSeed(), topN, alpha, epsilon, coreWeighting, keep, policy.Traversal.WorkBudget)
			if err == nil {
				detachTraversalVertices(g)
			}
			return traversalToConnect(err, s.dataAuthorization)
		}
		viewErr := s.withTraversal(ctx, coreWeighting, policy.Traversal.WorkBudget, cached, func(read *graphcache.StoredTraversal[*pb.Vertex]) error {
			g, err = read.PageRank(ctx, request.GetSeed(), request.GetVertexPrefix(), topN, alpha, epsilon)
			return err
		})
		traversalDur = time.Since(traversalStart)
		if viewErr != nil {
			return nil, viewErr
		}
		phase = "response"

	case *pb.IlluminateRequest_Community:
		if params.Community == nil {
			return nil, invalidIlluminateParams("community params are required")
		}
		// Local community extraction (#845): PageRank-Nibble sweep cut over
		// the shared push. Membership is decided by conductance (max_size is
		// an upper bound, not a count) and the result is the induced
		// subgraph — real edges (weighting-transformed weights; RAW = the
		// verbatim stored weight) with their expirations, unlike the PPR
		// star. An optional Reduction renders a tree VIEW rooted at the
		// seed, reducing over those weighting-transformed weights; sweep
		// prefixes need not be connected, so members unreachable from the
		// seed within the community stay as ISOLATED vertices rather than
		// being dropped or wired up artificially.
		comm := params.Community
		maxSize, limitErr := effectiveTraversalResultLimit(comm.GetMaxSize(), policy.Traversal.MaxResults, "community.max_size")
		if limitErr != nil {
			return nil, limitErr
		}
		alpha, epsilon := resolvePPRParams(comm.GetRestartProb(), comm.GetEpsilon())
		phase = "traversal"
		traversalStart := time.Now()
		cached := func() error {
			g, expirations, err = s.cache.LocalCommunityWithWorkBudgetContext(ctx, request.GetSeed(), maxSize, alpha, epsilon, coreWeighting, keep, policy.Traversal.WorkBudget)
			if err == nil {
				detachTraversalVertices(g)
			}
			return traversalToConnect(err, s.dataAuthorization)
		}
		viewErr := s.withTraversal(ctx, coreWeighting, policy.Traversal.WorkBudget, cached, func(read *graphcache.StoredTraversal[*pb.Vertex]) error {
			g, expirations, err = read.Community(ctx, request.GetSeed(), request.GetVertexPrefix(), maxSize, alpha, epsilon)
			return err
		})
		traversalDur = time.Since(traversalStart)
		if viewErr != nil {
			return nil, viewErr
		}
		phase = "response"
		if opt := resolveOptimizer(comm.GetReduction(), comm.GetObjective()); opt != nil {
			phase = "reduction"
			optStart := time.Now()
			reduced, rerr := opt(ctx, g, request.GetSeed())
			if rerr != nil {
				return nil, optimizerToConnect(rerr)
			}
			// Keep unreachable community members as isolated vertices.
			// Response construction looks up expiration only for surviving edges.
			for k, v := range g.Vertices {
				if _, ok := reduced.Vertices[k]; !ok {
					reduced.Vertices[k] = v
				}
			}
			g = reduced
			optimizeDur = time.Since(optStart)
			phase = "response"
		}

	case *pb.IlluminateRequest_Bfs:
		if params.Bfs == nil {
			return nil, invalidIlluminateParams("bfs params are required")
		}
		bfs := params.Bfs
		if bfs.GetStep() == 0 || bfs.GetFanOut() == 0 {
			return nil, invalidIlluminateParams("bfs step and fan_out must both be positive")
		}
		// Objective steers the per-hop top-k pruning as well as the
		// post-traversal reduction (#560): a MINIMIZE caller keeps the
		// fan_out smallest-weight edges at each hop so the cost-minimiser is
		// not handed a candidate set pruned to the costliest edges.
		// UNSPECIFIED resolves to MAXIMIZE (strongest edges).
		objective := bfs.GetObjective()
		selectSmallest := objective == pb.Objective_OBJECTIVE_MINIMIZE
		phase = "traversal"
		traversalStart := time.Now()
		cached := func() error {
			g, expirations, err = s.cache.NeighborWithExpirationsContext(ctx, request.GetSeed(), int(bfs.GetStep()), int(bfs.GetFanOut()), coreWeighting, selectSmallest, keep)
			if err == nil {
				detachTraversalVertices(g)
			}
			return rpcwire.ContextError(err)
		}
		viewErr := s.withTraversal(ctx, coreWeighting, policy.Traversal.WorkBudget, cached, func(read *graphcache.StoredTraversal[*pb.Vertex]) error {
			g, expirations, err = read.Neighbor(ctx, request.GetSeed(), request.GetVertexPrefix(), int(bfs.GetStep()), int(bfs.GetFanOut()), selectSmallest)
			return err
		})
		traversalDur = time.Since(traversalStart)
		if viewErr != nil {
			return nil, viewErr
		}
		phase = "response"

		if opt := resolveOptimizer(bfs.GetReduction(), objective); opt != nil {
			phase = "reduction"
			optStart := time.Now()
			g, err = opt(ctx, g, request.GetSeed())
			optimizeDur = time.Since(optStart)
			if err != nil {
				return nil, optimizerToConnect(err)
			}
			phase = "response"
		}
	default:
		return nil, invalidIlluminateParams("unknown traversal family")
	}

	if err := ctx.Err(); err != nil {
		return nil, rpcwire.ContextError(err)
	}

	vertices := make([]*pb.Vertex, 0, len(g.Vertices))
	for k, v := range g.Vertices {
		if v == nil {
			vertices = append(vertices, &pb.Vertex{Key: k, Value: &pb.Vertex_Nil{Nil: true}})
		} else {
			vertices = append(vertices, v)
		}
	}

	var edges []*pb.Edge
	edgeCount := 0
	for tail, heads := range g.Edges {
		expRow := expirations[tail]
		for head, weight := range heads {
			edge := &pb.Edge{Tail: tail, Head: head, Weight: weight}
			if exp, ok := expRow[head]; ok && !exp.IsZero() {
				edge.Expiration = timestamppb.New(exp)
			}
			edges = append(edges, edge)
			edgeCount++
		}
	}

	s.metrics.OnIlluminate(algoLabel, redLabel, objLabel, weightLabel, len(vertices), edgeCount, traversalDur, optimizeDur)
	phase = "complete"

	return &pb.IlluminateResponse{
		Graph: &pb.Graph{Vertices: vertices, Edges: edges},
	}, nil
}

func invalidIlluminateParams(message string) error {
	return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("illuminate: %s", message))
}

func (s *Executor) GetVertex(ctx context.Context, request *pb.GetVertexRequest) (*pb.GetVertexResponse, error) {
	resp, err := s.GetVertices(ctx, &pb.GetVerticesRequest{Keys: []string{request.GetKey()}})
	if err != nil {
		return nil, err
	}
	if len(resp.GetMissing()) == 1 {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("vertex %q not found", request.GetKey()))
	}
	return &pb.GetVertexResponse{Vertex: resp.GetVertices()[0]}, nil
}

// GetVertices reads several vertices in one round trip. Keys present at call
// time are returned in Vertices; missing (or expired) keys are reported in
// Missing. Order within either slice is not guaranteed to follow request
// order — clients should match by Vertex.key.
func (s *Executor) GetVertices(ctx context.Context, request *pb.GetVerticesRequest) (*pb.GetVerticesResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, rpcwire.ContextError(err)
	}
	keys := request.GetKeys()
	s.metrics.OnBatch("GetVertices", len(keys))
	vertices, missing, err := vertexread.Get(ctx, borrowVertexRead(s.withPriorGraphRows), keys, vertexReadResult)
	if err != nil {
		return nil, err
	}
	s.metrics.OnGetVertices(len(vertices), len(missing))
	return &pb.GetVerticesResponse{Vertices: vertices, Missing: missing}, nil
}

func (s *Executor) PutVertex(ctx context.Context, request *pb.PutVertexRequest) (*pb.PutVertexResponse, error) {
	if request == nil {
		request = &pb.PutVertexRequest{}
	}
	if request.GetReceiptContext() != nil {
		if err := protoschema.RejectUnknownFields(request.ProtoReflect()); err != nil {
			return nil, invalidReceiptRequest(err)
		}
	}
	resp, err := s.PutVertices(ctx, &pb.PutVerticesRequest{
		Vertices:       []*pb.Vertex{request.GetVertex()},
		IfAbsent:       request.GetIfAbsent(),
		ReceiptContext: request.GetReceiptContext(),
	})
	if err != nil {
		return nil, err
	}
	if len(resp.GetOutcomes()) != 1 {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("PutVertices returned %d outcomes for singular request", len(resp.GetOutcomes())))
	}
	return &pb.PutVertexResponse{Outcome: resp.GetOutcomes()[0]}, nil
}

// RestoreVertices applies backup state for graph convergence while treating
// search as a rebuildable derived index. A value outside the local analysis
// budgets is still restored; GraphCache marks search incomplete so queries
// fail closed until a bounded rebuild succeeds.
func (s *Executor) RestoreVertices(ctx context.Context, request *pb.PutVerticesRequest) (*pb.PutVerticesResponse, error) {
	if s.namespaceFormat != "" {
		if err := validatePhysicalDataIdentities(request.ProtoReflect()); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, rpcwire.ContextError(err)
	}
	items := make([]graphcache.VertexItem[string, *pb.Vertex], 0, len(request.GetVertices()))
	for i, vertex := range request.GetVertices() {
		if vertex == nil {
			continue
		}
		expiration, err := checkedVertexExpiration(vertex)
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("vertices[%d]: %w", i, err))
		}
		items = append(items, graphcache.VertexItem[string, *pb.Vertex]{Key: vertex.GetKey(), Value: vertex, Expiration: expiration})
	}
	outcomes := s.mutations.PutVerticesWithExpirationHLCOutcomes(items, hlc.Timestamp{})
	wireOutcomes, err := putOutcomes(outcomes, len(items))
	if err != nil {
		return nil, err
	}
	return &pb.PutVerticesResponse{Outcomes: wireOutcomes}, nil
}

// RestoreEdges is the edge sibling of RestoreVertices. Backup replay uses the
// zero-HLC convergence path directly so it neither consumes local causal
// budget nor appends a new mutation-log entry. A destination floor newer than
// the backup still wins.
func (s *Executor) RestoreEdges(ctx context.Context, request *pb.PutEdgesRequest) (*pb.PutEdgesResponse, error) {
	if s.namespaceFormat != "" {
		if err := validatePhysicalDataIdentities(request.ProtoReflect()); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, rpcwire.ContextError(err)
	}
	items := make([]graphcache.EdgeItem[string], 0, len(request.GetEdges()))
	for i, edge := range request.GetEdges() {
		if edge == nil {
			continue
		}
		expiration, err := prototime.CheckedExpiration(edge.GetExpiration())
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("edges[%d]: %w", i, err))
		}
		items = append(items, graphcache.EdgeItem[string]{
			Tail:               edge.GetTail(),
			Head:               edge.GetHead(),
			Weight:             edge.GetWeight(),
			Expiration:         expiration,
			DerivedAggregate:   !coregraph.IsFiniteEdgeSourceWeight(edge.GetWeight()),
			NoEndpointCreation: s.namespaceFormat != "",
		})
	}
	outcomes := s.mutations.PutEdgesWithExpirationHLCOutcomes(items, hlc.Timestamp{})
	wireOutcomes, err := putOutcomes(outcomes, len(items))
	if err != nil {
		return nil, err
	}
	return &pb.PutEdgesResponse{Outcomes: wireOutcomes}, nil
}

func (s *Executor) PutVertices(ctx context.Context, request *pb.PutVerticesRequest) (*pb.PutVerticesResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, rpcwire.ContextError(err)
	}
	if request == nil {
		request = &pb.PutVerticesRequest{}
	}
	if request.GetReceiptContext() != nil {
		if err := protoschema.RejectUnknownFields(request.ProtoReflect()); err != nil {
			return nil, invalidReceiptRequest(err)
		}
	}
	in := request.GetVertices()
	s.metrics.OnBatch("PutVertices", len(in))
	if request.GetReceiptContext() != nil {
		return s.commitPublicReceiptVertexPut(ctx, request)
	}
	items := make([]graphcache.VertexItem[string, *pb.Vertex], 0, len(in))
	for i, v := range in {
		expiration, err := checkedVertexExpiration(v)
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("vertices[%d]: %w", i, err))
		}
		if err := s.validateExpiration(expiration); err != nil {
			return nil, err
		}
		items = append(items, graphcache.VertexItem[string, *pb.Vertex]{
			Key:        v.GetKey(),
			Value:      v,
			Expiration: expiration,
		})
	}
	admission := s.vertexWriteAdmission(ctx, items, false)
	gate := s.lockPublicationGate("local_put", false)
	defer gate.Unlock()
	s.inheritGraphReadCutLocked()
	if err := s.checkPublicGraphWriteFaultLocked(); err != nil {
		return nil, err
	}
	if err := s.checkVertexCapacity(len(items)); err != nil {
		return nil, err
	}
	// A replicated Put uses one HLC for application and its accepted events.
	// A born-expired item still publishes an overwrite barrier so peers remove
	// the previous value, and conditional skips retain request order in the response.
	if s.clock != nil {
		if err := s.prepareLocalMutationLocked(); err != nil {
			return nil, err
		}
		ts := s.clock.Now()
		if err := s.preflightLocalGraphPutVerticesLocked(in, ts); err != nil {
			return nil, err
		}
		return s.putLocalVerticesLocked(ctx, items, in, ts, request.GetIfAbsent(), admission)
	}
	var outcomes []graphcache.PutOutcome
	var err error
	if request.GetIfAbsent() {
		outcomes, err = s.mutations.PutVerticesWithExpirationIfAbsentOutcomesChecked(items, admission)
	} else {
		outcomes, err = s.mutations.PutVerticesWithExpirationOutcomesChecked(items, admission)
	}
	if err != nil {
		return nil, searchIndexWriteError(err)
	}
	wireOutcomes, err := putOutcomes(outcomes, len(in))
	if err != nil {
		return nil, err
	}
	return &pb.PutVerticesResponse{Outcomes: wireOutcomes}, nil
}

func putOutcomes(outcomes []graphcache.PutOutcome, want int) ([]pb.PutOutcome, error) {
	if len(outcomes) != want {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("backend returned %d Put outcomes for %d inputs", len(outcomes), want))
	}
	wire := make([]pb.PutOutcome, len(outcomes))
	for i, outcome := range outcomes {
		switch outcome {
		case graphcache.PutOutcomeAppliedAndLive:
			wire[i] = pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE
		case graphcache.PutOutcomeExpired:
			wire[i] = pb.PutOutcome_PUT_OUTCOME_EXPIRED
		case graphcache.PutOutcomeConditionNotMet:
			wire[i] = pb.PutOutcome_PUT_OUTCOME_CONDITION_NOT_MET
		case graphcache.PutOutcomeSuperseded:
			wire[i] = pb.PutOutcome_PUT_OUTCOME_SUPERSEDED
		default:
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("backend returned unknown Put outcome %d at index %d", outcome, i))
		}
	}
	return wire, nil
}

func replicatedPutVerticesMutation(in []*pb.Vertex, outcomes []graphcache.PutOutcome) *pb.MutationOp {
	entries := make([]*pb.ReplicatedPutVertex, 0, len(outcomes))
	for i, outcome := range outcomes {
		switch outcome {
		case graphcache.PutOutcomeAppliedAndLive:
			entries = append(entries, &pb.ReplicatedPutVertex{Outcome: &pb.ReplicatedPutVertex_Live{Live: in[i]}})
		case graphcache.PutOutcomeExpired:
			entries = append(entries, &pb.ReplicatedPutVertex{Outcome: &pb.ReplicatedPutVertex_CausalBarrier{CausalBarrier: &pb.VertexCausalBarrier{Key: in[i].GetKey()}}})
		}
	}
	if len(entries) == 0 {
		return nil
	}
	return &pb.MutationOp{Op: &pb.MutationOp_ReplicatedPutVertices{ReplicatedPutVertices: &pb.ReplicatedPutVertices{Entries: entries}}}
}

func replicatedPutEdgesMutation(in []*pb.Edge, outcomes []graphcache.PutOutcome, noEndpointCreation ...bool) *pb.MutationOp {
	entries := make([]*pb.ReplicatedPutEdge, 0, len(outcomes))
	for i, outcome := range outcomes {
		switch outcome {
		case graphcache.PutOutcomeAppliedAndLive:
			entries = append(entries, &pb.ReplicatedPutEdge{Outcome: &pb.ReplicatedPutEdge_Live{Live: in[i]}})
		case graphcache.PutOutcomeExpired:
			entries = append(entries, &pb.ReplicatedPutEdge{Outcome: &pb.ReplicatedPutEdge_CausalBarrier{CausalBarrier: &pb.EdgeCausalBarrier{Tail: in[i].GetTail(), Head: in[i].GetHead()}}})
		}
	}
	if len(entries) == 0 {
		return nil
	}
	return &pb.MutationOp{NoEndpointCreation: len(noEndpointCreation) != 0 && noEndpointCreation[0], Op: &pb.MutationOp_ReplicatedPutEdges{ReplicatedPutEdges: &pb.ReplicatedPutEdges{Entries: entries}}}
}

func acceptedPutOutcomes(outcomes []graphcache.PutOutcome) []graphcache.PutOutcome {
	accepted := make([]graphcache.PutOutcome, 0, len(outcomes))
	for _, outcome := range outcomes {
		if outcome == graphcache.PutOutcomeAppliedAndLive || outcome == graphcache.PutOutcomeExpired {
			accepted = append(accepted, outcome)
		}
	}
	return accepted
}

func (s *Executor) preflightLocalGraphPutVerticesLocked(in []*pb.Vertex, ts hlc.Timestamp) error {
	outcomes := make([]graphcache.PutOutcome, len(in))
	for i := range outcomes {
		outcomes[i] = graphcache.PutOutcomeAppliedAndLive
	}
	op := replicatedPutVerticesMutation(in, outcomes)
	if op == nil {
		return nil
	}
	mutation := s.newLocalMutationLocked(op, ts)
	if s.publicationFaultCount != 0 && s.stagedLocalVertexGraphLocked() == nil {
		if err := s.checkUnscopedOwnedEdgeOverlap(mutation); err != nil {
			return err
		}
	}
	if err := s.validateGraphPublicationShape(mutation); err != nil {
		return publicationShapeError("PutVertices", err)
	}
	return nil
}

func (s *Executor) preflightLocalGraphPutEdgesLocked(in []*pb.Edge, ts hlc.Timestamp) error {
	outcomes := make([]graphcache.PutOutcome, len(in))
	for i := range outcomes {
		outcomes[i] = graphcache.PutOutcomeAppliedAndLive
	}
	op := replicatedPutEdgesMutation(in, outcomes, s.dataAuthorization)
	if op == nil {
		return nil
	}
	mutation := s.newLocalMutationLocked(op, ts)
	if err := s.checkUnscopedOwnedEdgeOverlap(mutation); err != nil {
		return err
	}
	if err := s.validateGraphPublicationShape(mutation); err != nil {
		return publicationShapeError("PutEdges", err)
	}
	return nil
}

func (s *Executor) preflightLocalGraphDeleteLocked(op *pb.MutationOp, ts hlc.Timestamp, expiration time.Time) error {
	_, err := s.preflightLocalDeleteLocked(op, ts, expiration, false)
	return err
}

func (s *Executor) preflightLocalDeleteLocked(op *pb.MutationOp, ts hlc.Timestamp, expiration time.Time, exactVertex bool) (*pendingVertexPutCut, error) {
	mutation := s.newLocalMutationLocked(op, ts)
	if !expiration.IsZero() {
		mutation.TombstoneExpiration = timestamppb.New(expiration)
	}
	var cut *pendingVertexPutCut
	var err error
	if exactVertex {
		cut, err = s.exactVertexMutationCut(mutation, nil, s.tombstoneTTL > 0)
	} else {
		err = s.checkUnscopedOwnedEdgeOverlap(mutation)
	}
	if err != nil {
		return nil, err
	}
	if _, err := s.pendingVertexPutCut(context.Background(), mutation, false); err != nil {
		return nil, err
	}
	if err := s.validateGraphPublicationShape(mutation); err != nil {
		return nil, publicationShapeError("Delete", err)
	}
	return cut, nil
}

func writeError(err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return rpcwire.ContextError(err)
	}
	if errors.Is(err, graphcache.ErrReplicatedVertexPutExpired) ||
		errors.Is(err, errPendingVertexEndpointRepair) || errors.Is(err, errPendingVertexPutRepair) {
		return connect.NewError(connect.CodeUnavailable, err)
	}
	if errors.Is(err, graphcache.ErrEdgeEndpointNotLive) {
		return connect.NewError(connect.CodeFailedPrecondition, err)
	}
	if errors.Is(err, graphcache.ErrLifecycleEffectDenied) {
		return connect.NewError(connect.CodePermissionDenied, security.ErrPermissionDenied)
	}
	var capacity *graphcache.CausalMetadataCapacityError
	if errors.As(err, &capacity) {
		return connect.NewError(connect.CodeResourceExhausted, err)
	}
	if errors.Is(err, search.ErrIndexIncomplete) {
		return query.PreconditionError(pb.SearchErrorReason_SEARCH_INDEX_INCOMPLETE, err)
	}
	var limit *search.AnalysisLimitError
	if errors.As(err, &limit) {
		return query.ResourceError(pb.SearchErrorReason_SEARCH_INDEX_BUDGET_EXHAUSTED, string(limit.Kind), err)
	}
	return connect.NewError(connect.CodeInternal, err)
}

func searchIndexWriteError(err error) error { return writeError(err) }

func countExisted(outcomes []bool) int {
	count := 0
	for _, existed := range outcomes {
		if existed {
			count++
		}
	}
	return count
}

func checkedDeleteOutcomes(outcomes []bool, want int) (int32, error) {
	if len(outcomes) != want {
		return 0, connect.NewError(connect.CodeInternal,
			fmt.Errorf("backend returned %d Delete outcomes for %d inputs", len(outcomes), want))
	}
	return int32(countExisted(outcomes)), nil
}

func (s *Executor) DeleteVertex(ctx context.Context, in *pb.DeleteVertexRequest) (*pb.DeleteVertexResponse, error) {
	if in == nil {
		in = &pb.DeleteVertexRequest{}
	}
	if in.GetReceiptContext() != nil {
		if err := protoschema.RejectUnknownFields(in.ProtoReflect()); err != nil {
			return nil, invalidReceiptRequest(err)
		}
	}
	// Per the proto contract, deleting a vertex leaves its edges orphaned;
	// the periodic GC loop reaps any tf/df rows whose endpoints disappear.
	resp, err := s.DeleteVertices(ctx, &pb.DeleteVerticesRequest{
		Keys:           []string{in.GetKey()},
		ReceiptContext: in.GetReceiptContext(),
	})
	if err != nil {
		return nil, err
	}
	if len(resp.GetExisted()) != 1 {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("DeleteVertices returned %d outcomes for singular request", len(resp.GetExisted())))
	}
	return &pb.DeleteVertexResponse{Existed: resp.GetExisted()[0]}, nil
}

func (s *Executor) DeleteVertices(ctx context.Context, in *pb.DeleteVerticesRequest) (*pb.DeleteVerticesResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, rpcwire.ContextError(err)
	}
	if in == nil {
		in = &pb.DeleteVerticesRequest{}
	}
	if in.GetReceiptContext() != nil {
		if err := protoschema.RejectUnknownFields(in.ProtoReflect()); err != nil {
			return nil, invalidReceiptRequest(err)
		}
	}
	s.metrics.OnBatch("DeleteVertices", len(in.GetKeys()))
	if in.GetReceiptContext() != nil {
		return s.commitPublicReceiptVertexDelete(ctx, in)
	}
	var outcomes []bool
	if s.clock != nil {
		gate := s.lockPublicationGate("local_delete", false)
		defer gate.Unlock()
		if err := s.prepareLocalMutationLocked(); err != nil {
			return nil, err
		}
		ts, tombExp, err := s.sampleDeleteStamp()
		if err != nil {
			return nil, err
		}
		mutationOp := &pb.MutationOp{Op: &pb.MutationOp_DeleteVertices{DeleteVertices: in}}
		cut, err := s.preflightLocalDeleteLocked(mutationOp, ts, tombExp, true)
		if err != nil {
			return nil, err
		}
		if s.tombstoneTTL > 0 {
			// Replicated path: sample the commit HLC ONCE and stamp BOTH the
			// tombstone and the logged mutation with it. Sampling clock.Now()
			// separately for each (as the cache call and logMutation used to)
			// left a window where a concurrent Put with an HLC between the two
			// would lose to the delete on peers but beat the tombstone on the
			// origin — divergence. Local expiration is best-effort wall clock.
			return s.deleteLocalVerticesHLCLocked(ctx, mutationOp, ts, tombExp, cut)
		}
		return s.deleteLocalVerticesWithoutTombstonesLocked(ctx, mutationOp, ts)
	} else {
		gate := s.lockPublicationGate("local_delete", false)
		defer gate.Unlock()
		if err := s.checkPublicGraphWriteFaultLocked(); err != nil {
			return nil, err
		}
		outcomes = s.mutations.DeleteVerticesOutcomes(in.GetKeys()).Existed()
	}
	deleted, err := checkedDeleteOutcomes(outcomes, len(in.GetKeys()))
	if err != nil {
		return nil, err
	}
	return &pb.DeleteVerticesResponse{Deleted: deleted, Existed: outcomes}, nil
}

func (s *Executor) GetEdge(ctx context.Context, request *pb.GetEdgeRequest) (*pb.GetEdgeResponse, error) {
	resp, err := s.GetEdges(ctx, &pb.GetEdgesRequest{
		Edges: []*pb.EdgeKey{{Tail: request.GetTail(), Head: request.GetHead()}},
	})
	if err != nil {
		return nil, err
	}
	if len(resp.GetMissing()) == 1 {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("edge %q -> %q not found", request.GetTail(), request.GetHead()))
	}
	return &pb.GetEdgeResponse{Edge: resp.GetEdges()[0]}, nil
}

// GetEdges reads several edges in one round trip. Pairs present at call time
// are returned in Edges; missing (or expired) pairs are reported in Missing.
// Order within either slice is not guaranteed to follow request order.
func (s *Executor) GetEdges(ctx context.Context, request *pb.GetEdgesRequest) (*pb.GetEdgesResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, rpcwire.ContextError(err)
	}
	in := request.GetEdges()
	s.metrics.OnBatch("GetEdges", len(in))
	resp := &pb.GetEdgesResponse{
		Edges: make([]*pb.Edge, 0, len(in)),
	}
	keys := make([]graphcache.EdgeKey[string], len(in))
	for i, k := range in {
		keys[i] = graphcache.EdgeKey[string]{Tail: k.GetTail(), Head: k.GetHead()}
	}
	if err := s.withPriorGraphRows(ctx, func(read graphRead) error {
		resp.Edges = resp.Edges[:0]
		resp.Missing = resp.Missing[:0]
		details, err := read.edges(ctx, keys)
		if err != nil {
			return err
		}
		if len(details) != len(keys) {
			return connect.NewError(connect.CodeInternal, fmt.Errorf("edge batch read returned %d results for %d keys", len(details), len(keys)))
		}
		for i, detail := range details {
			k := keys[i]
			if !detail.Found {
				resp.Missing = append(resp.Missing, &pb.EdgeKey{Tail: k.Tail, Head: k.Head})
				continue
			}
			edge := &pb.Edge{Tail: k.Tail, Head: k.Head, Weight: detail.Weight}
			if !detail.Expiration.IsZero() {
				edge.Expiration = timestamppb.New(detail.Expiration)
			}
			resp.Edges = append(resp.Edges, edge)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	s.metrics.OnGetEdges(len(resp.Edges), len(resp.Missing))
	return resp, nil
}

func validatePublicEdgeSourceWeight(edge *pb.Edge, index int) error {
	if edge != nil && !coregraph.IsFiniteEdgeSourceWeight(edge.GetWeight()) {
		return connect.NewError(connect.CodeInvalidArgument,
			fmt.Errorf("edges[%d].weight must be finite", index))
	}
	return nil
}

func (s *Executor) AddEdge(ctx context.Context, request *pb.AddEdgeRequest) (*pb.AddEdgeResponse, error) {
	if request == nil {
		request = &pb.AddEdgeRequest{}
	}
	if request.GetReceiptContext() != nil {
		if err := protoschema.RejectUnknownFields(request.ProtoReflect()); err != nil {
			return nil, invalidReceiptRequest(err)
		}
	}
	batch := &pb.AddEdgesRequest{
		Edges:          []*pb.Edge{request.GetEdge()},
		ReceiptContext: request.GetReceiptContext(),
	}
	// Forward the optional idempotency key into the plural request's
	// index-aligned contrib_ids so the canonical AddEdges path applies the
	// same dedup (#588). An empty key stays absent (legacy additive path).
	if cid := request.GetContribId(); len(cid) > 0 || request.GetReceiptContext() != nil {
		batch.ContribIds = [][]byte{cid}
	}
	resp, err := s.AddEdges(ctx, batch)
	if err != nil {
		return nil, err
	}
	// Surface the single edge's post-accumulation live weight (#897) from the
	// canonical plural response's index-aligned slice.
	out := &pb.AddEdgeResponse{}
	if ew := resp.GetEffectiveWeights(); len(ew) > 0 {
		out.EffectiveWeight = ew[0]
	}
	return out, nil
}

func (s *Executor) AddEdges(ctx context.Context, request *pb.AddEdgesRequest) (*pb.AddEdgesResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, rpcwire.ContextError(err)
	}
	if request == nil {
		request = &pb.AddEdgesRequest{}
	}
	if request.GetReceiptContext() != nil {
		if err := protoschema.RejectUnknownFields(request.ProtoReflect()); err != nil {
			return nil, invalidReceiptRequest(err)
		}
	}
	in := request.GetEdges()
	s.metrics.OnBatch("AddEdges", len(in))
	if request.GetReceiptContext() != nil {
		for i, e := range in {
			if err := validatePublicEdgeSourceWeight(e, i); err != nil {
				return nil, err
			}
		}
		return s.commitPublicReceiptEdgeAdd(ctx, request)
	}
	contribIDs := request.GetContribIds()
	items := make([]graphcache.EdgeItem[string], 0, len(in))
	wireIndexes := make([]int, 0, len(in))
	for i, e := range in {
		if e == nil {
			continue
		}
		if err := validatePublicEdgeSourceWeight(e, i); err != nil {
			return nil, err
		}
		expiration, err := prototime.CheckedExpiration(e.GetExpiration())
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("edges[%d]: %w", i, err))
		}
		if err := s.validateExpiration(expiration); err != nil {
			return nil, err
		}
		item := graphcache.EdgeItem[string]{

			NoEndpointCreation: s.dataAuthorization,
			Tail:               e.GetTail(),
			Head:               e.GetHead(),
			Weight:             e.GetWeight(),
			Expiration:         expiration,
		}
		// contrib_ids is index-aligned and optional (#588): a shorter or
		// missing slot, or an empty/zero key, leaves ContribID zero — the
		// legacy additive path. A non-zero key deduplicates an identical
		// Add only while that contribution remains live. Delete or expiry
		// drops the key, so a receipt-less Add must not automatically retry
		// after an uncertain response.
		if i < len(contribIDs) {
			item.ContribID = graphcache.ContribIDFromBytes(contribIDs[i])
		}
		items = append(items, item)
		wireIndexes = append(wireIndexes, i)
	}
	// Additive merge converges via ContribID set semantics regardless of
	// delivery order, but when replication is enabled the contribution must
	// still be fenced by the edge tombstone at the SAME HLC it is logged
	// under, so a contribution older than a concurrent DeleteEdge is dropped
	// on the origin exactly as it is on every peer. The non-replicated path
	// (clock nil) keeps the cheaper tombstone-free method.
	var results graphcache.EdgeAddOutcomes
	var err error
	effective := make([]float32, len(in))
	if s.clock != nil {
		gate := s.lockPublicationGate("local_add", false)
		defer gate.Unlock()
		s.inheritGraphReadCutLocked()
		if err := s.checkPublicGraphWriteFaultLocked(); err != nil {
			return nil, err
		}
		// Check both capacity caps before pending WAL repair or graph apply.
		if err := s.checkEdgeEndpointCapacity(len(items), s.dataAuthorization); err != nil {
			return nil, err
		}
		if err := s.checkEdgeCapacity(len(items)); err != nil {
			return nil, err
		}
		if err := s.prepareLocalMutationLocked(); err != nil {
			return nil, err
		}
		seq := s.origins.LocalSeq(s.clock.NodeID()) + 1
		if err := validateSyntheticAddIDs(seq, len(in), contribIDs); err != nil {
			if errors.Is(err, errSyntheticContribSequence) {
				return nil, connect.NewError(connect.CodeResourceExhausted, err)
			}
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		ts := s.clock.Now()
		mutation := s.newLocalMutationLocked(&pb.MutationOp{NoEndpointCreation: s.dataAuthorization, Op: &pb.MutationOp_AddEdges{AddEdges: request}}, ts)
		if err := s.validateGraphPublicationShape(mutation); err != nil {
			return nil, publicationShapeError("AddEdges", err)
		}
		// Reserve the origin seq before apply, then synthesize a
		// (origin, seq, wire-index) ContribID for every unkeyed edge. This
		// makes the origin's own graphcache carry the SAME ContribID a peer
		// synthesizes in ApplyMutation (contribIDFor), so the contribution
		// is a G-Set element (§4/§6 of docs/replication.md) on every
		// replica. Without it the origin stores a zero ContribID, Snapshot
		// emits it verbatim, and a re-pulled snapshot re-adds it additively
		// — doubling edge weight without bound on a gapped follower (#733).
		// Mirrors the once-sampled HLC discipline PutVertices uses for LWW.
		for i := range items {
			if items[i].ContribID.IsZero() {
				items[i].ContribID = contribIDFor(s.origin, seq, uint16(wireIndexes[i]))
			}
		}
		results, err = s.publishLocalEdgeAdd(ctx, mutation, items, ts)
		if err != nil {
			return nil, err
		}
	} else {
		gate := s.lockPublicationGate("local_add", false)
		defer gate.Unlock()
		if err := s.checkPublicGraphWriteFaultLocked(); err != nil {
			return nil, err
		}
		if err := s.checkEdgeEndpointCapacity(len(items), s.dataAuthorization); err != nil {
			return nil, err
		}
		if err := s.checkEdgeCapacity(len(items)); err != nil {
			return nil, err
		}
		results, err = s.applyLocalEdgeAdd(items, hlc.Timestamp{})
		if err != nil {
			return nil, writeError(err)
		}
	}
	for i, wireIndex := range wireIndexes {
		effective[wireIndex] = results[i].Effective
	}
	s.metrics.OnEdgeContribDeduped(results.RejectedCount())
	// effective is the index-aligned post-accumulation live weight of each
	// edge (#897), a serving-node local view (a replication peer may hold
	// contributions not yet streamed in). It lets a client read back the
	// running total of a windowed counter without a second GetEdge.
	return &pb.AddEdgesResponse{Written: int32(len(items)), EffectiveWeights: effective}, nil
}

func (s *Executor) PutEdge(ctx context.Context, request *pb.PutEdgeRequest) (*pb.PutEdgeResponse, error) {
	resp, err := s.PutEdges(ctx, &pb.PutEdgesRequest{Edges: []*pb.Edge{request.GetEdge()}})
	if err != nil {
		return nil, err
	}
	if len(resp.GetOutcomes()) != 1 {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("PutEdges returned %d outcomes for singular request", len(resp.GetOutcomes())))
	}
	return &pb.PutEdgeResponse{Outcome: resp.GetOutcomes()[0]}, nil
}

func (s *Executor) PutEdges(ctx context.Context, request *pb.PutEdgesRequest) (*pb.PutEdgesResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, rpcwire.ContextError(err)
	}
	in := request.GetEdges()
	s.metrics.OnBatch("PutEdges", len(in))
	items := make([]graphcache.EdgeItem[string], 0, len(in))
	for i, e := range in {
		if err := validatePublicEdgeSourceWeight(e, i); err != nil {
			return nil, err
		}
		expiration, err := prototime.CheckedExpiration(e.GetExpiration())
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("edges[%d]: %w", i, err))
		}
		if err := s.validateExpiration(expiration); err != nil {
			return nil, err
		}
		items = append(items, graphcache.EdgeItem[string]{

			NoEndpointCreation: s.dataAuthorization,
			Tail:               e.GetTail(),
			Head:               e.GetHead(),
			Weight:             e.GetWeight(),
			Expiration:         expiration,
		})
	}
	admission := s.edgePutAdmission(ctx, items)
	s.replicationCutMu.Lock()
	defer s.replicationCutMu.Unlock()
	if err := s.checkPublicGraphWriteFaultLocked(); err != nil {
		return nil, err
	}
	if err := s.checkEdgeEndpointCapacity(len(items), s.dataAuthorization); err != nil {
		return nil, err
	}
	if err := s.checkEdgeCapacity(len(items)); err != nil {
		return nil, err
	}

	// PutEdges*WithExpiration takes the cache write lock once for the whole
	// batch, so concurrent GetEdge readers never observe a transient NotFound
	// between the per-edge delete and add. When replication is enabled the
	// *HLC method stamps every edge with the SAME HLC it is logged under so
	// PutEdge resolves as an LWW-Register on (tail, head) across replicas —
	// without the watermark a concurrently-written OLDER edge replayed from a
	// peer would clobber the origin's newer weight on the origin alone
	// (docs/replication.md "Higher HLC wins"). The non-replicated path (clock
	// nil) keeps the cheaper watermark-free method.
	if s.clock != nil {
		if err := s.prepareLocalMutationLocked(); err != nil {
			return nil, err
		}
		ts := s.clock.Now()
		if err := s.preflightLocalGraphPutEdgesLocked(in, ts); err != nil {
			return nil, err
		}
		outcomes, effects, err := s.applyGraphFirstEdgePuts(items, ts, admission, true)
		if err != nil {
			return nil, writeError(err)
		}
		wireOutcomes, err := putOutcomes(outcomes, len(in))
		if err != nil {
			return nil, err
		}
		if mutation := replicatedPutEdgesMutation(in, outcomes, s.dataAuthorization); mutation != nil {
			if err := s.publishLocalGraphPutLocked(mutation, ts, acceptedPutOutcomes(outcomes), effects); err != nil {
				return nil, err
			}
		}
		return &pb.PutEdgesResponse{Outcomes: wireOutcomes}, nil
	}
	outcomes, err := s.mutations.PutEdgesWithExpirationOutcomesChecked(items, admission)
	if err != nil {
		return nil, writeError(err)
	}
	wireOutcomes, err := putOutcomes(outcomes, len(in))
	if err != nil {
		return nil, err
	}
	return &pb.PutEdgesResponse{Outcomes: wireOutcomes}, nil
}

func (s *Executor) DeleteEdge(ctx context.Context, in *pb.DeleteEdgeRequest) (*pb.DeleteEdgeResponse, error) {
	if in == nil {
		in = &pb.DeleteEdgeRequest{}
	}
	if in.GetReceiptContext() != nil {
		if err := protoschema.RejectUnknownFields(in.ProtoReflect()); err != nil {
			return nil, invalidReceiptRequest(err)
		}
	}
	resp, err := s.DeleteEdges(ctx, &pb.DeleteEdgesRequest{
		Edges:          []*pb.EdgeKey{{Tail: in.GetTail(), Head: in.GetHead()}},
		ReceiptContext: in.GetReceiptContext(),
	})
	if err != nil {
		return nil, err
	}
	if len(resp.GetExisted()) != 1 {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("DeleteEdges returned %d outcomes for singular request", len(resp.GetExisted())))
	}
	return &pb.DeleteEdgeResponse{Existed: resp.GetExisted()[0]}, nil
}

func (s *Executor) DeleteEdges(ctx context.Context, in *pb.DeleteEdgesRequest) (*pb.DeleteEdgesResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, rpcwire.ContextError(err)
	}
	if in == nil {
		in = &pb.DeleteEdgesRequest{}
	}
	if in.GetReceiptContext() != nil {
		if err := protoschema.RejectUnknownFields(in.ProtoReflect()); err != nil {
			return nil, invalidReceiptRequest(err)
		}
	}
	inEdges := in.GetEdges()
	s.metrics.OnBatch("DeleteEdges", len(inEdges))
	if in.GetReceiptContext() != nil {
		return s.commitPublicReceiptEdgeDelete(ctx, in)
	}
	keys := make([]graphcache.EdgeKey[string], 0, len(inEdges))
	for _, e := range inEdges {
		keys = append(keys, graphcache.EdgeKey[string]{Tail: e.GetTail(), Head: e.GetHead()})
	}
	var outcomes []bool
	if s.clock != nil {
		s.replicationCutMu.Lock()
		defer s.replicationCutMu.Unlock()
		if err := s.prepareLocalMutationLocked(); err != nil {
			return nil, err
		}
		ts, tombExp, err := s.sampleDeleteStamp()
		if err != nil {
			return nil, err
		}
		mutationOp := &pb.MutationOp{Op: &pb.MutationOp_DeleteEdges{DeleteEdges: in}}
		if err := s.preflightLocalGraphDeleteLocked(mutationOp, ts, tombExp); err != nil {
			return nil, err
		}
		if s.tombstoneTTL > 0 {
			if graph := s.storedEdgeGraphLocked(); graph != nil {
				existed, deleted, err := s.commitLocalStoredDelete(ctx, graph, mutationOp, ts, tombExp)
				if err != nil {
					return nil, err
				}
				return &pb.DeleteEdgesResponse{Deleted: deleted, Existed: existed}, nil
			}
		}
		rows, removals, err := s.applyGraphFirstEdgeDeletes(keys, ts, tombExp, true)
		if err != nil {
			return nil, writeError(err)
		}
		outcomes = rows.Existed()
		deleted, err := checkedDeleteOutcomes(outcomes, len(keys))
		if err != nil {
			return nil, err
		}
		accepted := rows.AcceptedIndexes()
		if s.tombstoneTTL <= 0 {
			accepted = allAcceptedIndexes(len(keys))
		}
		effect, err := s.newLocalGraphDeleteEffectLocked(mutationOp, ts, tombExp, accepted)
		if err != nil {
			return nil, err
		}
		effect.edgeRemovals = removals
		if err := s.publishLocalGraphEffectLocked(effect); err != nil {
			return nil, err
		}
		return &pb.DeleteEdgesResponse{Deleted: deleted, Existed: outcomes}, nil
	} else {
		s.replicationCutMu.Lock()
		defer s.replicationCutMu.Unlock()
		if err := s.checkPublicGraphWriteFaultLocked(); err != nil {
			return nil, err
		}
		outcomes = s.mutations.DeleteEdgesOutcomes(keys).Existed()
	}
	deleted, err := checkedDeleteOutcomes(outcomes, len(keys))
	if err != nil {
		return nil, err
	}
	return &pb.DeleteEdgesResponse{Deleted: deleted, Existed: outcomes}, nil
}

func edgeContributionKeysFromWire(in []*pb.EdgeContributionKey) ([]graphcache.EdgeContributionKey[string], error) {
	if len(in) == 0 {
		return nil, errors.New("contributions must not be empty")
	}
	keys := make([]graphcache.EdgeContributionKey[string], len(in))
	for i, item := range in {
		if item == nil {
			return nil, fmt.Errorf("contributions[%d] is nil", i)
		}
		if item.GetTail() == "" || item.GetHead() == "" ||
			!utf8.ValidString(item.GetTail()) || !utf8.ValidString(item.GetHead()) {
			return nil, fmt.Errorf("contributions[%d] requires nonempty UTF-8 tail and head", i)
		}
		if len(item.GetContribId()) != len(graphcache.ContribID{}) {
			return nil, fmt.Errorf("contributions[%d].contrib_id must be 24 bytes", i)
		}
		id := graphcache.ContribIDFromBytes(item.GetContribId())
		if id.IsZero() {
			return nil, fmt.Errorf("contributions[%d].contrib_id must be nonzero", i)
		}
		keys[i] = graphcache.EdgeContributionKey[string]{
			Tail: item.GetTail(), Head: item.GetHead(), ContribID: id,
		}
	}
	return keys, nil
}

func (s *Executor) DeleteEdgeContribution(ctx context.Context, in *pb.DeleteEdgeContributionRequest) (*pb.DeleteEdgeContributionResponse, error) {
	if in == nil {
		in = &pb.DeleteEdgeContributionRequest{}
	}
	if in.GetReceiptContext() != nil {
		if err := protoschema.RejectUnknownFields(in.ProtoReflect()); err != nil {
			return nil, invalidReceiptRequest(err)
		}
	}
	resp, err := s.DeleteEdgeContributions(ctx, &pb.DeleteEdgeContributionsRequest{
		Contributions: []*pb.EdgeContributionKey{{
			Tail: in.GetTail(), Head: in.GetHead(), ContribId: in.GetContribId(),
		}},
		ReceiptContext: in.GetReceiptContext(),
	})
	if err != nil {
		return nil, err
	}
	if len(resp.GetExisted()) != 1 {
		return nil, connect.NewError(connect.CodeInternal,
			fmt.Errorf("DeleteEdgeContributions returned %d outcomes for singular request", len(resp.GetExisted())))
	}
	return &pb.DeleteEdgeContributionResponse{Existed: resp.GetExisted()[0]}, nil
}

func (s *Executor) DeleteEdgeContributions(ctx context.Context, in *pb.DeleteEdgeContributionsRequest) (*pb.DeleteEdgeContributionsResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, rpcwire.ContextError(err)
	}
	if in == nil {
		in = &pb.DeleteEdgeContributionsRequest{}
	}
	if in.GetReceiptContext() != nil {
		if err := protoschema.RejectUnknownFields(in.ProtoReflect()); err != nil {
			return nil, invalidReceiptRequest(err)
		}
	}
	keys, err := edgeContributionKeysFromWire(in.GetContributions())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	s.metrics.OnBatch("DeleteEdgeContributions", len(keys))
	if in.GetReceiptContext() != nil {
		return s.commitPublicReceiptEdgeContributionDelete(ctx, in)
	}
	if s.clock == nil || s.tombstoneTTL <= 0 {
		return nil, connect.NewError(connect.CodeFailedPrecondition,
			errors.New("contribution Delete requires replication and D4 tombstone retention"))
	}

	s.replicationCutMu.Lock()
	defer s.replicationCutMu.Unlock()
	if err := s.prepareLocalMutationLocked(); err != nil {
		return nil, err
	}
	ts, tombExp, err := s.sampleDeleteStamp()
	if err != nil {
		return nil, err
	}
	mutationOp := &pb.MutationOp{Op: &pb.MutationOp_DeleteEdgeContributions{DeleteEdgeContributions: in}}
	if err := s.preflightLocalGraphDeleteLocked(mutationOp, ts, tombExp); err != nil {
		return nil, err
	}
	if graph := s.storedEdgeGraphLocked(); graph != nil {
		existed, deleted, err := s.commitLocalStoredDelete(ctx, graph, mutationOp, ts, tombExp)
		if err != nil {
			return nil, err
		}
		return &pb.DeleteEdgeContributionsResponse{Deleted: deleted, Existed: existed}, nil
	}
	rows, storage, err := s.applyGraphFirstContributionDelete(keys, ts, tombExp, true)
	if err != nil {
		return nil, writeError(err)
	}
	outcomes, accepted := rows.Existed(), rows.AcceptedIndexes()
	deleted, err := checkedDeleteOutcomes(outcomes, len(keys))
	if err != nil {
		return nil, err
	}
	effect, err := s.newLocalGraphDeleteEffectLocked(mutationOp, ts, tombExp, accepted)
	if err != nil {
		return nil, err
	}
	effect.contributionRows = storage
	if err := s.publishLocalGraphEffectLocked(effect); err != nil {
		return nil, err
	}
	return &pb.DeleteEdgeContributionsResponse{Deleted: deleted, Existed: outcomes}, nil
}
