package graphcache

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graphcache/internal/radix"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/search"
)

// NewStorageSnapshotCandidate returns a detached, empty projection with the
// receiver's graph and Search policy. Serving state, locks and hooks remain
// owned by the receiver.
func (c *GraphCache[S, T]) NewStorageSnapshotCandidate() *GraphCache[S, T] {
	c.mu.RLock()
	defer c.mu.RUnlock()
	candidate := NewGraphCacheWithStaging[S, T](c.defaultTTL)
	candidate.retainDanglingEdgeHistory = c.retainDanglingEdgeHistory
	candidate.restoreDurableContributionTombstones = c.restoreDurableContributionTombstones
	candidate.causalLimits = c.causalLimits
	candidate.gcEdgeBudget = c.gcEdgeBudget
	if c.prefixKeys != nil {
		candidate.prefixKeys = c.prefixKeys
		candidate.storagePrefixOrder = c.storagePrefixOrder
		candidate.prefixIndex = radix.New()
		candidate.headByTail = make(map[vertexID]*headIndex)
	}
	if c.searchIndex != nil {
		candidate.searchIndex = c.searchIndex.EmptyClone()
		candidate.searchExtract = c.searchExtract
	}
	return candidate
}

// RestoreStorage rebuilds the derived graph indexes from one pinned generation.
// The caller owns a fresh, private cache and discards it on any failure.
func (c *GraphCache[S, T]) RestoreStorage(ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView) error {
	return c.restoreActiveStorage(ctx, rows, view, restoreStorageDefault)
}

// RestoreStorageForServing validates the active cut before startup prepares
// its receipt and relay state. The caller keeps the graph private and admits
// no graph writes until CompleteStorageRecovery has succeeded.
func (c *GraphCache[S, T]) RestoreStorageForServing(ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView) error {
	return c.restoreActiveStorage(ctx, rows, view, restoreStorageStartup)
}

// RestoreGraphOnlyStorageForServing validates a private startup cut for a
// GraphOnly runtime with storage-backed queries. Isolated Vertex primaries
// stay on disk. CompleteStorageRecovery must succeed before serving.
func (c *GraphCache[S, T]) RestoreGraphOnlyStorageForServing(ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView) error {
	return c.restoreGraphOnlyStorageForServing(ctx, rows, view, false)
}

// RestoreGraphOnlyStorageWithConnectedOmission serves live Vertex primaries,
// including finite connected Vertices, and settled Edge topology from a
// certified durable cut. Startup owns any required expiry normalization.
func (c *GraphCache[S, T]) RestoreGraphOnlyStorageWithConnectedOmission(ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView) error {
	return c.restoreGraphOnlyConnectedStorage(ctx, rows, view, true)
}

func (c *GraphCache[S, T]) restoreGraphOnlyConnectedStorage(ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView, durableTopology bool) error {
	var mode storageRestoreMode
	if durableTopology {
		mode |= restoreStorageOmitStartupEdgeHeaders | restoreStorageOmitFiniteConnected
	}
	return c.restoreConnectedStorage(ctx, rows, view, mode)
}

// RestoreReceiptStorageWithConnectedOmission qualifies durable Edge topology
// and canonical Vertex headers, including finite connected Vertices, on one private startup cut.
// An existing cut must already have the supporting durable projections.
func (c *GraphCache[S, T]) RestoreReceiptStorageWithConnectedOmission(ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView) error {
	return c.restoreConnectedStorage(ctx, rows, view,
		restoreStorageReceiptVertexHeaders|restoreStorageOmitStartupEdgeHeaders|restoreStorageOmitFiniteConnected)
}

// RestoreStoppedSnapshotSeed rebuilds the omitted topology from an exact
// stopped Graph cut. The persisted startup sample, or the zero cut when no
// current sample is retained, keeps physically present rows in the seed.
func (c *GraphCache[S, T]) RestoreStoppedSnapshotSeed(ctx context.Context, rows *graphstore.Rows[S, T],
	view *graphstore.ReadView, receipt bool) error {
	if view == nil || view.Revision == 0 {
		return graphstore.ErrGenerationChanged
	}
	mode := restoreStorageOmitStartupEdgeHeaders | restoreStorageOmitFiniteConnected | restoreStorageStoppedSeed
	if receipt {
		mode |= restoreStorageReceiptVertexHeaders
	}
	return c.restoreConnectedStorage(ctx, rows, view, mode)
}

// CertifyStoppedSnapshotSeed completes the private read-only Edge floor
// handoff. The stopped cut must already own its native projections. The
// selector subsequently certifies Vertex, Contribution, and Edge witnesses.
func (c *GraphCache[S, T]) CertifyStoppedSnapshotSeed(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	store := c.storage
	if store == nil || store.recoveryExpired || store.graphSnapshotReplay ||
		store.startupEdgeFloors == nil || store.startupEdgeFloors.topology == nil ||
		!store.sourceOrderVerified.Load() || c.hasPendingVertexAbsencesLocked() {
		return graphstore.ErrGenerationChanged
	}
	if err := c.StorageError(); err != nil {
		return err
	}
	if err := c.finishStartupEdgeFloorRecoveryLocked(ctx); err != nil {
		return err
	}
	store.topologyRequired = true
	return nil
}

func (c *GraphCache[S, T]) restoreConnectedStorage(ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView, mode storageRestoreMode) error {
	mode |= restoreStorageSparseStartup | restoreStorageOmitFinite | restoreStorageOmitConnectedStartup | restoreStorageOmitEdgeBarriersStartup
	if view != nil && view.Revision != 0 {
		ordered, err := rows.Recovery(view.Rows()).HasSourceOrder()
		if err != nil {
			return err
		}
		omitDeadlines := ordered
		// An explicit topology trial may still use ordinary restore
		// when this cut needs its first deadline certification.
		if omitDeadlines && mode&restoreStorageOmitStartupEdgeHeaders != 0 {
			witness, err := view.EdgeTombstoneWitness(ctx)
			if err != nil {
				return err
			}
			omitDeadlines = witness.Certified()
		}
		if omitDeadlines {
			mode |= restoreStorageOmitEdgeDeadlinesStartup
		}
	}
	return c.restoreActiveStorage(ctx, rows, view, mode)
}

// This option belongs to the private GraphOnly startup restore. The
// requested policy is retained separately from certification of any cut.
func (c *GraphCache[S, T]) restoreGraphOnlyStorageForServing(
	ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView, omitConnected bool,
) error {
	mode := restoreStorageSparseStartup | restoreStorageOmitFinite
	if omitConnected {
		mode |= restoreStorageOmitConnectedStartup
	}
	return c.restoreActiveStorage(ctx, rows, view, mode)
}

// RestoreReceiptStorageForServing uses sparse descriptors and checks Vertex
// mutation preimages using canonical headers on the bound Tarp cut.
// CompleteStorageRecovery must succeed before the private cache can serve.
func (c *GraphCache[S, T]) RestoreReceiptStorageForServing(ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView) error {
	return c.restoreActiveStorage(ctx, rows, view, restoreStorageSparseStartup|restoreStorageOmitFinite|restoreStorageReceiptVertexHeaders)
}

type storageRestoreMode uint16

const (
	restoreStorageStartup storageRestoreMode = 1 << iota
	restoreStorageGraphOnlySnapshot
	restoreStorageOmitPermanent
	restoreStorageOmitFinite
	restoreStorageReceiptVertexHeaders
	// Private startup certification. Serving readers still require migration.
	restoreStorageOmitEdgeDeadlinesStartup
	restoreStorageOmitConnectedStartup
	// Serving GraphOnly uses certified durable Edge barriers.
	restoreStorageOmitEdgeBarriersStartup
	// A clean selected cut owns the complete Edge topology.
	restoreStorageOmitSelectedEdgeHeaders
	// Startup qualification remains private until the serving owner elects it.
	restoreStorageOmitStartupEdgeHeaders
	// Serving policy for finite Vertices on a certified topology.
	restoreStorageOmitFiniteConnected
	restoreStorageStoppedSeed

	restoreStorageDefault                 storageRestoreMode = 0
	restoreStorageSparseStartup                              = restoreStorageStartup | restoreStorageOmitPermanent
	restoreStorageSparseGraphOnlySnapshot                    = restoreStorageGraphOnlySnapshot | restoreStorageOmitPermanent
)

func (m storageRestoreMode) sparse() bool {
	return m&restoreStorageOmitPermanent != 0
}

func (m storageRestoreMode) finite() bool {
	return m&restoreStorageOmitFinite != 0
}

// vertexOmissionPolicy is read under the graph lock. Only the policy travels
// between startup, snapshot preparation and the durable selector.
func (s *storageResidency[S, T]) vertexOmissionPolicy() storageRestoreMode {
	var mode storageRestoreMode
	if s != nil {
		if s.omitsPermanentIsolatedVertices {
			mode |= restoreStorageOmitPermanent
		}
		if s.omitsFiniteIsolatedVertices {
			mode |= restoreStorageOmitFinite
		}
		if s.receiptVertexHeaders {
			mode |= restoreStorageReceiptVertexHeaders
		}
		if s.requestsFiniteConnectedOmission {
			mode |= restoreStorageOmitFiniteConnected
		}
	}
	return mode
}

func (c *GraphCache[S, T]) supportsSparseStorageRestore() bool {
	return c.searchIndex == nil && (c.prefixIndex == nil || c.storagePrefixOrder)
}

func (m storageRestoreMode) startup() bool {
	return m&restoreStorageStartup != 0
}

func (c *GraphCache[S, T]) restoreActiveStorage(ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView, mode storageRestoreMode) error {
	if c.hasPendingVertexAbsencesLocked() {
		return ErrStoredVertexAbsencePending
	}
	if c.vertexCountLocked() != 0 || c.edges.count() != 0 {
		return errors.New("graphcache: recovery requires an empty cache")
	}
	if mode.sparse() && !c.supportsSparseStorageRestore() {
		return errors.New("graphcache: sparse recovery requires storage-backed query projections")
	}
	if view == nil {
		return errors.New("graphcache: recovery requires an active read view")
	}
	omitEdgeDeadlines := mode&restoreStorageOmitEdgeDeadlinesStartup != 0
	omitEdgeBarriers := mode&restoreStorageOmitEdgeBarriersStartup != 0
	if (omitEdgeDeadlines || omitEdgeBarriers) && !mode.startup() {
		return graphstore.ErrGenerationChanged
	}
	connectedStartup := mode&restoreStorageOmitConnectedStartup != 0
	if (connectedStartup || omitEdgeBarriers) && view.Revision != view.Database().CommittedRevision() {
		return graphstore.ErrGenerationChanged
	}
	if err := c.bindStorage(rows, view.Database()); err != nil {
		return err
	}
	c.BeginSearchIndexRecovery()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.storage.trackVertexBarrierEdits = mode.startup()
	recovery := rows.Recovery(view.Rows())
	stopped := mode&restoreStorageStoppedSeed != 0
	var now time.Time
	if !stopped {
		now = c.applicationTime()
	}
	if mode.startup() {
		cutoff, err := view.StartupExpiryCutoff(ctx)
		if err != nil {
			return err
		}
		if stopped || now.Before(cutoff) {
			now = cutoff
		}
		if err := c.beginStartupEdgeFloorRecovery(ctx, view, recovery, omitEdgeDeadlines, omitEdgeBarriers); err != nil {
			return err
		}
	}
	if mode&restoreStorageOmitStartupEdgeHeaders != 0 {
		receiptTopology := mode&restoreStorageReceiptVertexHeaders != 0
		if receiptTopology && (!c.dict.edgeOnly || !c.restoreDurableContributionTombstones) {
			return fmt.Errorf("%w: Receipt topology requires durable incidence and Contribution recovery", graphstore.ErrGenerationChanged)
		}
		topology, err := c.qualifyStartupEdgeTopologyLocked(ctx, view)
		if err != nil {
			return err
		}
		if topology != nil {
			c.storage.startupEdgeFloors.topology = topology
			mode |= restoreStorageOmitSelectedEdgeHeaders
		} else if stopped {
			return fmt.Errorf("%w: stopped Snapshot seed requires certified durable projections", graphstore.ErrGenerationChanged)
		} else if receiptTopology && view.Revision != 0 {
			return fmt.Errorf("%w: Receipt topology requires certified durable projections", graphstore.ErrGenerationChanged)
		}
	}
	var err error
	if connectedStartup {
		err = c.restoreStorageRowsFromCut(ctx, recovery, now, mode, nil, view, restoreEdgeFloorDeferral{})
	} else {
		err = c.restoreStorageLocked(ctx, recovery, now, mode)
	}
	if err != nil {
		return err
	}
	if c.storage.startupEdgeFloors != nil {
		if err := c.prepareStartupEdgeFloorCensusLocked(ctx, view); err != nil {
			return err
		}
	}
	if (connectedStartup || omitEdgeBarriers) && view.Revision != view.Database().CommittedRevision() {
		return graphstore.ErrGenerationChanged
	}
	c.storage.omitsPermanentIsolatedVertices = mode.sparse()
	c.storage.omitsFiniteIsolatedVertices = mode.finite()
	c.storage.omitsPermanentConnectedVertices = connectedStartup
	// Native initialization must first prove that the revision-zero database
	// contains no application rows. Elect omission at certification.
	c.storage.requestsSettledEdgeBarrierOmission = omitEdgeBarriers && (view.Revision == 0 || c.storage.startupEdgeFloors != nil)
	c.storage.requestsSettledEdgeTombstoneDeadlineOmission = connectedStartup && view.Revision == 0
	if mode&restoreStorageOmitStartupEdgeHeaders != 0 && view.Revision == 0 && c.dict.edgeOnly && c.restoreDurableContributionTombstones {
		if c.storage.recoveryExpired || c.vertexCountLocked() != 0 || c.edges.count() != 0 ||
			c.vertexCausalIdentityCount != 0 || c.edgeCausalEntriesLocked() != 0 {
			return fmt.Errorf("%w: uninitialized GraphOnly storage contains graph state", graphstore.ErrInvalidRow)
		}
		c.storage.startupEmptyEdgeTopology = &startupEmptyEdgeTopology{generation: view.Generation, lineage: view.Lineage()}
	}
	return nil
}

// PrepareReceiptStorageSnapshotCandidate restores native rows at their fixed
// application sample using the receiver's storage policy. A zero sample
// denotes a materialized archive: export it at one sample and retain the dense
// candidate only when the receiver also uses dense descriptors.
func (c *GraphCache[S, T]) PrepareReceiptStorageSnapshotCandidate(
	ctx context.Context, candidate *GraphCache[S, T], rows *graphstore.Rows[S, T], target *graphstore.Generation, at time.Time,
) (*GraphCache[S, T], error) {
	if candidate == nil || candidate == c {
		return nil, graphstore.ErrGenerationChanged
	}
	c.mu.RLock()
	mode := c.storage.vertexOmissionPolicy()
	partitioned := c.storage != nil && c.storage.settledEdgeHeaderLineage != 0
	c.mu.RUnlock()
	if partitioned {
		// The selector requires the durable partition's proof. Materializing
		// a candidate here cannot make it eligible for selection.
		return nil, graphstore.ErrGenerationChanged
	}
	if mode.sparse() && !candidate.supportsSparseStorageRestore() {
		return nil, errors.New("graphcache: sparse recovery requires storage-backed query projections")
	}
	if at.IsZero() {
		if !mode.sparse() {
			return candidate, candidate.WriteStorageGeneration(ctx, rows, target)
		}
		if err := candidate.writeStorageGeneration(ctx, rows, target, &at, false); err != nil {
			return nil, err
		}
		if err := target.InheritVertexExpiryWatermark(ctx); err != nil {
			return nil, err
		}
		// The archive's original candidate can be used again after drift.
		// Only the fresh projection belongs to this reservation.
		candidate = candidate.NewStorageSnapshotCandidate()
	}
	if err := candidate.restoreStagedStorage(ctx, rows, target, func(recovery graphstore.RecoveryRows[S, T]) error {
		if err := candidate.restoreStorageLocked(ctx, recovery, at, mode); err != nil {
			return err
		}
		candidate.storage.omitsPermanentIsolatedVertices = mode.sparse()
		candidate.storage.omitsFiniteIsolatedVertices = mode.finite()
		return nil
	}); err != nil {
		return nil, err
	}
	return candidate, nil
}

// PrepareGraphOnlyStorageSnapshotCandidate restores the exact hidden cut with
// the receiver's projection policy. A local Search limit can leave the detached
// index incomplete; a graph or storage error rejects the whole candidate.
func (c *GraphCache[S, T]) PrepareGraphOnlyStorageSnapshotCandidate(
	ctx context.Context, rows *graphstore.Rows[S, T], target *graphstore.Generation, now time.Time,
) (candidate *GraphCache[S, T], searchErr, err error) {
	c.mu.RLock()
	mode := restoreStorageGraphOnlySnapshot | c.storage.vertexOmissionPolicy()
	partitioned := c.storage != nil && c.storage.settledEdgeHeaderLineage != 0
	c.mu.RUnlock()
	if partitioned {
		return nil, nil, graphstore.ErrGenerationChanged
	}
	candidate = c.NewStorageSnapshotCandidate()
	searchErr, err = candidate.restoreStagedGraphOnlyStorage(ctx, rows, target, now, mode)
	if err != nil {
		return nil, nil, err
	}
	return candidate, searchErr, nil
}

func (c *GraphCache[S, T]) restoreStagedGraphOnlyStorage(ctx context.Context, rows *graphstore.Rows[S, T], target *graphstore.Generation, now time.Time, mode storageRestoreMode) (searchErr, err error) {
	if mode.sparse() && !c.supportsSparseStorageRestore() {
		return nil, errors.New("graphcache: sparse recovery requires storage-backed query projections")
	}
	err = c.restoreStagedStorage(ctx, rows, target, func(recovery graphstore.RecoveryRows[S, T]) error {
		if c.searchIndex == nil {
			if err := c.restoreStorageRows(ctx, recovery, now, mode, nil); err != nil {
				return err
			}
			c.storage.omitsPermanentIsolatedVertices = mode.sparse()
			c.storage.omitsFiniteIsolatedVertices = mode.finite()
			return nil
		}
		c.searchCommitMu.Lock()
		defer c.searchCommitMu.Unlock()
		var graphErr error
		searchErr = c.searchIndex.RebuildDocuments(func(yield func(S, search.Document, time.Time) error) error {
			var indexingErr error
			graphErr = c.restoreStorageRows(ctx, recovery, now, mode, func(key S, doc search.Document, expiration time.Time) error {
				if indexingErr == nil {
					indexingErr = yield(key, doc, expiration)
				}
				return nil
			})
			return errors.Join(graphErr, indexingErr)
		})
		if graphErr != nil {
			searchErr = nil
			return graphErr
		}
		return nil
	})
	return searchErr, err
}

func (c *GraphCache[S, T]) restoreStagedStorage(ctx context.Context, rows *graphstore.Rows[S, T], target *graphstore.Generation, restore func(graphstore.RecoveryRows[S, T]) error) error {
	return c.restoreStagedStorageFromCut(ctx, rows, target, func(cut graphstore.GenerationRows) error {
		return restore(rows.Recovery(cut))
	})
}

func (c *GraphCache[S, T]) restoreStagedStorageFromCut(ctx context.Context, rows *graphstore.Rows[S, T], target *graphstore.Generation, restore func(graphstore.GenerationRows) error) error {
	if c.vertices.Count() != 0 || c.edges.count() != 0 || c.storage != nil {
		return errors.New("graphcache: staged recovery requires an unbound empty cache")
	}
	if target == nil {
		return errors.New("graphcache: staged recovery requires a generation")
	}
	return target.Inspect(ctx, func(_, staged graphstore.GenerationRows) error {
		if err := staged.VerifyGraphMetadata(ctx); err != nil {
			return err
		}
		if err := c.bindStorage(rows, target.Database()); err != nil {
			return err
		}
		c.storage.expectedGeneration = staged.ID()
		c.BeginSearchIndexRecovery()
		c.mu.Lock()
		defer c.mu.Unlock()
		return restore(staged)
	})
}

// The row walk uses only this cut, including the payloads passed to Search.
func (c *GraphCache[S, T]) restoreStorageLocked(ctx context.Context, recovery graphstore.RecoveryRows[S, T], now time.Time, mode storageRestoreMode) error {
	if c.searchIndex == nil {
		return c.restoreStorageRows(ctx, recovery, now, mode, nil)
	}
	c.searchCommitMu.Lock()
	defer c.searchCommitMu.Unlock()
	return c.searchIndex.RebuildDocuments(func(yield func(S, search.Document, time.Time) error) error {
		return c.restoreStorageRows(ctx, recovery, now, mode, yield)
	})
}

// Recover Edge endpoints first so connected Vertex descriptors can share
// their key storage. Install retained floors before counting live Vertex
// clocks from this cut, then build descriptors and Search documents from
// the same verified Vertex rows.
func (c *GraphCache[S, T]) restoreStorageRows(ctx context.Context, recovery graphstore.RecoveryRows[S, T], now time.Time, mode storageRestoreMode, indexDocument func(S, search.Document, time.Time) error) error {
	return c.restoreStorageRowsFromCut(ctx, recovery, now, mode, indexDocument, nil, restoreEdgeFloorDeferral{})
}

// A verified selector may defer Edge floors until the candidate has
// determined whether the selected rows need normalization.
type restoreEdgeFloorDeferral struct {
	barriers, deadlines bool
}

func (c *GraphCache[S, T]) restoreStorageRowsFromCut(
	ctx context.Context, recovery graphstore.RecoveryRows[S, T], now time.Time, mode storageRestoreMode,
	indexDocument func(S, search.Document, time.Time) error, connectedCut *graphstore.ReadView, deferEdgeFloors restoreEdgeFloorDeferral,
) error {
	omitEdgeHeaders := mode&restoreStorageOmitSelectedEdgeHeaders != 0
	if omitEdgeHeaders && connectedCut == nil && c.storage.expectedGeneration == 0 {
		return graphstore.ErrGenerationChanged
	}
	c.storage.recoveryAt = now
	c.storage.receiptVertexHeaders = mode&restoreStorageReceiptVertexHeaders != 0
	c.storage.requestsFiniteConnectedOmission = mode&restoreStorageOmitFiniteConnected != 0
	startup := mode.startup()
	if startup || c.storage.expectedGeneration != 0 {
		c.vertexDeadlinesOwnMembership = true
		oldest, certified, err := recovery.OldestVertexTombstoneDeadline(ctx)
		if err != nil {
			return err
		}
		// Startup reclaims pre-existing elapsed rows before admission. A
		// hidden candidate that still contains an elapsed D4 instead owns a
		// normalized materialized image until its physical rows are selected.
		if certified && (startup || oldest.IsZero() || oldest.After(now)) {
			c.durableVertexTombstones.active = true
			c.storage.recoveryVertexTombstones = &recovery
			defer func() { c.storage.recoveryVertexTombstones = nil }()
		}
	}
	if c.restoreDurableContributionTombstones && (startup || c.storage.expectedGeneration != 0 && mode != restoreStorageDefault) {
		oldest, certified, err := recovery.OldestContributionTombstoneDeadline(ctx)
		if err != nil {
			return err
		}
		c.durableContributionTombstones.active = certified && (startup || oldest.IsZero() || now.Before(oldest))
	}
	if startup := c.storage.startupEdgeFloors; omitEdgeHeaders && startup != nil && startup.topology != nil {
		// The startup census will consume the ordered Sources once, while
		// merging the header HLCs and D3/D4 at this same application sample.
		if !startup.topology.matches(connectedCut) {
			return graphstore.ErrGenerationChanged
		}
	} else if err := c.restoreStorageEdges(ctx, recovery, now, mode&restoreStorageGraphOnlySnapshot != 0, omitEdgeHeaders); err != nil {
		return err
	}
	var unnormalizedHiddenD4 bool
	for kind := graphstore.EdgeBarrier; kind <= graphstore.ContributionTombstone; kind++ {
		if c.storage.startupEdgeFloors != nil && (kind == graphstore.EdgeBarrier || kind == graphstore.EdgeTombstone) ||
			deferEdgeFloors.barriers && kind == graphstore.EdgeBarrier ||
			deferEdgeFloors.deadlines && kind == graphstore.EdgeTombstone {
			continue
		}
		for entry, err := range recovery.FloorsOfKind(ctx, kind) {
			if err != nil {
				return err
			}
			if !cache.IsLiveAt(entry.Floor.Expiration, now) {
				c.storage.recoveryExpired = true
				if kind == graphstore.VertexTombstone && c.storage.expectedGeneration != 0 {
					unnormalizedHiddenD4 = true
				}
				continue
			}
			if kind == graphstore.VertexTombstone && c.durableVertexTombstones.active {
				c.setVertexTombstoneDeadlineLocked(entry.Key.Key, time.Time{}, entry.Floor.Expiration, true)
				c.updateVertexCausalIdentityLocked(entry.Key.Key, false, true)
				continue
			}
			if kind == graphstore.ContributionTombstone && c.durableContributionTombstones.active {
				key := EdgeContributionKey[S]{entry.Key.Tail, entry.Key.Head, entry.Key.ContribID}
				c.accountNewContributionFloorLocked(key)
				c.durableContributionTombstones.oldest = earlierContributionDeadline(c.durableContributionTombstones.oldest, entry.Floor.Expiration)
				continue
			}
			c.restoreStorageFloor(entry.Key, entry.Floor, now)
		}
	}
	if unnormalizedHiddenD4 {
		c.storage.materializedVertexFloors.tombstones = true
		// An unnormalized hidden cut needs its legacy applied HLCs. Do
		// this pass while the candidate is private, before selection.
		c.vertexTombstones = make(map[S]tombstoneEntry, c.vertexTombstoneDeadlines.Len())
		for entry, err := range recovery.FloorsOfKind(ctx, graphstore.VertexTombstone) {
			if err != nil {
				return err
			}
			if cache.IsLiveAt(entry.Floor.Expiration, now) {
				c.vertexTombstones[entry.Key.Key] = tombstoneEntry{ts: entry.Floor.HLC, expiration: entry.Floor.Expiration}
			}
		}
	}
	if connectedCut != nil && !omitEdgeHeaders {
		eligible, err := c.qualifiesConnectedOmissionAfterRestore(ctx, recovery, now, connectedCut, startup)
		if err != nil {
			return err
		}
		if !eligible {
			connectedCut = nil
		}
	}
	err := recovery.VisitVerticesWithBarriers(ctx, func(entry graphstore.VertexEntry[S, T], hasBarrier bool) error {
		v := entry.Vertex
		if !cache.IsLiveAt(v.Expiration, now) {
			c.storage.recoveryExpired = true
			if startup {
				// Complete recovery consumes the exact D3 effects after each
				// bounded expiry chunk. No expired key survives validation here.
				c.storage.recoveryVertexFloorsPending = c.storage.recoveryVertexFloorsPending || v.HLC != (hlc.Timestamp{})
			} else {
				key := c.dict.canonicalKey(entry.Key)
				if c.storage.expectedGeneration != 0 && c.vertexCausalBarriers[key].Less(v.HLC) {
					c.storage.materializedVertexFloors.barriers = true
				}
				c.recordVertexCausalBarrierLocked(key, v.HLC)
			}
			return nil
		}
		key := entry.Key
		var omit bool
		if omitEdgeHeaders {
			omit = v.Expiration.IsZero() || c.storage.requestsFiniteConnectedOmission
			if !omit {
				degree, err := recovery.GetTopologyDegree(key)
				if err != nil {
					return err
				}
				omit = mode.finite() && degree == (graphstore.TopologyDegree{})
			}
		} else {
			omit = mode.sparse() && c.canOmitVertexDescriptorLocked(key, v.Expiration, mode.finite())
		}
		if !omitEdgeHeaders && !omit && connectedCut != nil && v.Expiration.IsZero() && !c.isolatedVertexLocked(key) {
			// The paired Vertex/metadata walk has already verified this
			// permanent primary on the exact same pin.
			if err := c.checkRestoredConnectedIncidence(ctx, connectedCut, key); err != nil {
				return err
			}
			omit = true
		}
		if omit {
			// The verified row contributes to the applied census and clock
			// union without a descriptor.
			c.storage.vertexCount++
		} else {
			key = c.dict.canonicalKey(key)
			var zero T
			c.upsertVertexStorageLocked(key, zero, v.Expiration)
			c.vertices.ReleaseValue(key)
		}
		// The committed row already owns this cold clock. Count it once
		// in the causal union without adding a resident watermark.
		_, hasTombstone := c.vertexTombstoneDeadlineLocked(key)
		if v.HLC != (hlc.Timestamp{}) && !hasBarrier && !hasTombstone {
			c.updateVertexCausalIdentityLocked(key, false, true)
		}
		if indexDocument != nil {
			if err := indexDocument(key, c.searchExtract(key, v.Value), v.Expiration); err != nil {
				return err
			}
		}
		return nil
	}, func(entry graphstore.FloorEntry[S]) error {
		c.installSettledVertexBarrierLocked(entry.Key.Key, hlc.Timestamp{}, entry.Floor.HLC, false)
		return nil
	})
	return errors.Join(err, c.StorageError())
}

// Qualify the exact topology before the paired Vertex walk can skip a
// descriptor. A hidden image that needs expiry normalization retains its
// compatibility projection. Startup derives its own floor proof.
func (c *GraphCache[S, T]) qualifiesConnectedOmissionAfterRestore(
	ctx context.Context, recovery graphstore.RecoveryRows[S, T], at time.Time, view *graphstore.ReadView, startup bool,
) (bool, error) {
	if c.storage.recoveryExpired {
		return false, nil
	}
	if startup {
		if c.storage.startupEdgeFloors == nil {
			return false, nil
		}
		witness, err := view.VertexTombstoneWitness(ctx)
		if err != nil || !witness.Certified() {
			return false, err
		}
	} else {
		// Expiring a Vertex later in the walk can materialize a D3 that
		// is not on the selected cut. Keep descriptors in this case.
		for _, err := range recovery.ExpiredVertices(ctx, at) {
			return false, err
		}
	}
	return c.qualifiesRestoredConnectedTopology(view)
}

func (c *GraphCache[S, T]) qualifiesRestoredConnectedTopology(view *graphstore.ReadView) (bool, error) {
	if view.Revision == 0 || !c.dict.edgeOnly || !c.storage.sourceOrderVerified.Load() {
		return false, nil
	}
	rows := c.storage.rows
	incoming, err := rows.HasIncomingEdgeIndex(view.Snapshot, view.Generation)
	if err != nil || !incoming {
		return false, err
	}
	stats, ready, err := rows.GetTopologyStats(view.Snapshot, view.Generation)
	if err != nil || !ready {
		return false, err
	}
	tails, edges := c.edges.corpusStats()
	if stats != (graphstore.TopologyStats{NonemptyTails: uint64(tails), Edges: uint64(edges)}) {
		return false, fmt.Errorf("%w: restored Edge totals differ from certified topology", graphstore.ErrInvalidRow)
	}
	return true, nil
}

// Verify the physical degree against the private adjacency and dictionary
// before eliding its Vertex descriptor. The incoming stream also proves that
// each counted reference names an actual restored bucket.
func (c *GraphCache[S, T]) checkRestoredConnectedIncidence(ctx context.Context, view *graphstore.ReadView, key S) error {
	degree, err := c.storedEndpointIncidenceOnCutLocked(view, key)
	if err != nil {
		return err
	}
	var incoming uint64
	for edge, err := range c.storage.rows.IncomingEdges(ctx, view.Snapshot, view.Generation, key) {
		if err != nil {
			return err
		}
		if edge.Head != key || c.edges.bucket(edge.Tail, key) == nil {
			return fmt.Errorf("%w: restored incoming Edge has no matching bucket", graphstore.ErrInvalidRow)
		}
		incoming++
	}
	if incoming != degree.In || degree == (graphstore.TopologyDegree{}) {
		return fmt.Errorf("%w: restored incoming Edge count differs from certified degree", graphstore.ErrInvalidRow)
	}
	return ctx.Err()
}

func (c *GraphCache[S, T]) restoreStorageEdges(ctx context.Context, recovery graphstore.RecoveryRows[S, T],
	now time.Time, keepEmptyEdges, omitHeaders bool,
) error {
	ordered, err := recovery.HasSourceOrder()
	if err != nil {
		return err
	}
	if !ordered {
		if omitHeaders {
			return graphstore.ErrGenerationChanged
		}
		return c.restoreLegacyStorageEdges(ctx, recovery, now)
	}
	for entry, err := range recovery.Edges(ctx, now) {
		if err != nil {
			return err
		}
		// Mutable GraphOnly replay retains physical empty buckets. Carry
		// their exact header through staging without making an expired
		// Source live or changing startup reclamation.
		if entry.Count == 0 && (!keepEmptyEdges || entry.Retained.Count != 0) {
			c.storage.recoveryExpired = true
			if startup := c.storage.startupEdgeFloors; startup != nil {
				startup.omittedHeaders++
			} else {
				c.recordEdgeCausalBarrierLocked(entry.Key.Tail, entry.Key.Head, entry.Edge.HLC)
			}
			continue
		}
		c.storage.recoveryExpired = c.storage.recoveryExpired || entry.Expired
		if omitHeaders {
			c.storage.unprojectedEdgeCount++
			continue
		}
		bucket := newStoredWeight(entry.Edge, entry.EdgeSummary)
		bucket.makeCold()
		c.installRecoveredBucket(entry.Key, bucket)
	}
	c.storage.sourceOrderVerified.Store(true)
	return nil
}

// An already pinned legacy cut cannot observe a new projection. Retain the
// original recovery path for these callers. Serving builds before pinning.
func (c *GraphCache[S, T]) restoreLegacyStorageEdges(ctx context.Context, recovery graphstore.RecoveryRows[S, T], now time.Time) error {
	for entry, err := range recovery.LegacyEdgeBuckets(ctx) {
		if err != nil {
			return err
		}
		bucket := &weight{lastHLC: entry.Edge.HLC, lastOrdinal: entry.Edge.LastOrdinal, needsSort: true}
		for _, s := range entry.Sources {
			v := s.Source
			if cache.IsLiveAt(v.Expiration, now) {
				bucket.values = append(bucket.values, weightFromSource(s))
			} else {
				c.storage.recoveryExpired = true
			}
		}
		bucket.flushLockedAt(now)
		if len(bucket.values) == 0 {
			c.storage.recoveryExpired = true
			c.recordEdgeCausalBarrierLocked(entry.Key.Tail, entry.Key.Head, bucket.lastHLC)
			continue
		}
		bindWeight(bucket)
		c.installRecoveredBucket(entry.Key, bucket)
	}
	return ctx.Err()
}

func (c *GraphCache[S, T]) installRecoveredBucket(key graphstore.EdgeKey[S], bucket *weight) {
	canonical := c.installEdgeBucketProjection(key, bucket)
	c.updateEdgeWatermarkUsageLocked(canonical, hlc.Timestamp{}, bucket.lastPutTimestamp())
}

func (c *GraphCache[S, T]) installEdgeBucketProjection(key graphstore.EdgeKey[S], bucket *weight) EdgeKey[S] {
	tail, head, canonical := c.dict.internPair(key.Tail, key.Head)
	c.edges.insertBucketLocked(tail, head, bucket)
	c.edges.edgeCount++
	c.edges.noteIncomingEdgeLocked(head)
	c.onEdgeAddedLocked(true, tail, head, canonical.Head)
	return canonical
}

func (c *GraphCache[S, T]) restoreStorageFloor(k graphstore.FloorKey[S], f graphstore.Floor, now time.Time) {
	switch k.Kind {
	case graphstore.EdgeBarrier:
		c.recordEdgeCausalBarrierLocked(k.Tail, k.Head, f.HLC)
	case graphstore.VertexTombstone:
		c.installVertexTombstoneLocked(k.Key, tombstoneEntry{ts: f.HLC, expiration: f.Expiration}, false)
	case graphstore.EdgeTombstone:
		c.setEdgeTombstoneLocked(k.Tail, k.Head, f.HLC, f.Expiration)
	case graphstore.ContributionTombstone:
		c.setEdgeContributionTombstoneLocked(EdgeContributionKey[S]{k.Tail, k.Head, k.ContribID}, f.HLC, f.Expiration, now)
	}
}
