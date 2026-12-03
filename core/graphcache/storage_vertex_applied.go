package graphcache

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

type appliedVertexKind uint8

const (
	// A slot miss still means absence in the complete resident projection.
	// Only a proven owner can override a known committed row on a sparse cut.
	appliedVertexMissing appliedVertexKind = iota
	appliedVertexWarm
	appliedVertexOwnedAbsence
	appliedVertexCold
)

type appliedVertexSlot[T any] struct {
	kind       appliedVertexKind
	value      T
	expiration time.Time
}

func (k appliedVertexKind) requiresCut() bool {
	return k == appliedVertexCold || k == appliedVertexOwnedAbsence
}

// Resolve physical membership from the applied graph before consulting a
// payload row. A warm postimage takes priority over its committed preimage.
func (c *GraphCache[S, T]) appliedVertexSlotLocked(key S) appliedVertexSlot[T] {
	value, expiration, present, cold := c.vertices.PeekResident(key)
	return c.appliedVertexSlotFromResidentLocked(key, value, expiration, present, cold)
}

func (c *GraphCache[S, T]) appliedVertexSlotFromResidentLocked(key S, value T, expiration time.Time, present, cold bool) appliedVertexSlot[T] {
	switch {
	case cold:
		return appliedVertexSlot[T]{kind: appliedVertexCold, expiration: expiration}
	case present:
		return appliedVertexSlot[T]{kind: appliedVertexWarm, value: value, expiration: expiration}
	case c.pendingVertexAbsenceLocked(key) != nil:
		return appliedVertexSlot[T]{kind: appliedVertexOwnedAbsence}
	default:
		return appliedVertexSlot[T]{}
	}
}

// Read the physical pair for an eligible missing descriptor. Callers first
// resolve the resident slot and pending absence, then keep this cut pinned.
func (c *GraphCache[S, T]) readOmittedVertexLocked(ctx context.Context, cut *graphstore.ReadView, key S, before *storedVertexBefore, allowConnected bool) (graphstore.Vertex[[]byte], bool, error) {
	return c.readOmittedVertexOnCutLocked(ctx, cut, key, before, allowConnected, nil, false)
}

func (c *GraphCache[S, T]) readOmittedVertexOnCutLocked(ctx context.Context, cut *graphstore.ReadView, key S, before *storedVertexBefore, allowConnected bool, pending []protectedPendingHeader[S], normalizeSettledRetirements bool) (graphstore.Vertex[[]byte], bool, error) {
	if cut == nil || cut.Database() != c.storage.db {
		return graphstore.Vertex[[]byte]{}, false, graphstore.ErrGenerationChanged
	}
	var meta graphstore.VertexMetadata
	var present bool
	if before == nil {
		var err error
		meta, present, err = c.storage.rows.GetVertexMetadata(cut.Snapshot, cut.Generation, key)
		if err != nil {
			return graphstore.Vertex[[]byte]{}, false, err
		}
	} else {
		meta, present = before.meta, before.present
	}
	vertex, err := readVertexPrimaryMatching(c.storage.rows, cut.Snapshot, cut.Generation, key, meta, present)
	if err != nil || !present {
		return vertex, present, err
	}
	if c.storage.limitOmittedVertexPayload {
		_, retained := c.storage.largeVertexDescriptors[key]
		if retained || len(vertex.Value) > maxOmittedReceiptVertexPayload {
			return graphstore.Vertex[[]byte]{}, false, fmt.Errorf("%w: omitted Vertex requires a retained descriptor", graphstore.ErrInvalidRow)
		}
	}
	if c.canOmitVertexDescriptorLocked(key, meta.Expiration, c.storage.omitsFiniteIsolatedVertices) {
		return vertex, true, nil
	}
	if !allowConnected || c.isolatedVertexLocked(key) {
		return graphstore.Vertex[[]byte]{}, false, fmt.Errorf("%w: ineligible omitted Vertex descriptor", graphstore.ErrInvalidRow)
	}
	if err := c.checkConnectedVertexIncidenceCutLocked(ctx, cut, key, pending, normalizeSettledRetirements); err != nil {
		return graphstore.Vertex[[]byte]{}, false, err
	}
	return vertex, true, nil
}

// A connected slot may be omitted once both incidence and the settled Vertex
// floors are certified. Logical reads and the explicitly scoped local Put
// may borrow this proof from the same pinned storage cut.
func (c *GraphCache[S, T]) checkConnectedVertexReadLocked(ctx context.Context, cut *graphstore.ReadView, key S) error {
	err := c.checkConnectedVertexCutLocked(ctx, cut, key)
	if err != nil && !errors.Is(err, ErrStoredVertexPutPreimage) {
		return c.onlineStorageError(ctx, err)
	}
	return err
}

// A Snapshot's optional reuse probe can decline here while its caller
// still has the detached staging route available.
func (c *GraphCache[S, T]) checkConnectedVertexCutLocked(ctx context.Context, cut *graphstore.ReadView, key S) error {
	return c.checkConnectedVertexIncidenceCutLocked(ctx, cut, key, nil, false)
}

func (c *GraphCache[S, T]) checkConnectedVertexIncidenceCutLocked(ctx context.Context, cut *graphstore.ReadView, key S, pending []protectedPendingHeader[S], normalizeSettledRetirements bool) error {
	_, barrierPending := c.vertexBarrierEdits[key]
	_, tombstonePending := c.vertexTombstoneEdits[key]
	witness := c.AppliedVertexTombstoneWitness()
	if barrierPending || tombstonePending || c.vertexHLC[key] != (hlc.Timestamp{}) ||
		!c.storage.readsSettledVertexBarriers() || !c.readsSettledVertexTombstones() || !witness.Certified() {
		return ErrStoredVertexPutPreimage
	}
	got, err := cut.VertexTombstoneWitness(ctx)
	if err != nil {
		return err
	}
	if got != witness {
		return fmt.Errorf("%w: selected Vertex tombstone cut differs from the applied witness", graphstore.ErrInvalidRow)
	}
	degree, err := c.storedEndpointIncidenceWithPendingLocked(ctx, cut, key, pending, normalizeSettledRetirements)
	if err != nil {
		return err
	}
	if degree == (graphstore.TopologyDegree{}) {
		return fmt.Errorf("%w: omitted connected Vertex has no certified incidence", graphstore.ErrInvalidRow)
	}
	return nil
}

func (c *GraphCache[S, T]) permanentIsolatedVertexLocked(key S, expiration time.Time) bool {
	return c.canOmitVertexDescriptorLocked(key, expiration, false)
}

func (c *GraphCache[S, T]) canOmitVertexDescriptorLocked(key S, expiration time.Time, allowFinite bool) bool {
	if c.storage != nil && c.storage.limitOmittedVertexPayload {
		if _, large := c.storage.largeVertexDescriptors[key]; large {
			return false
		}
	}
	return (expiration.IsZero() || allowFinite) && c.isolatedVertexLocked(key)
}

func (c *GraphCache[S, T]) isolatedVertexLocked(key S) bool {
	_, incident := c.dict.lookup(key)
	return !incident
}

func readVertexPrimaryMatching[S comparable, T any](
	rows *graphstore.Rows[S, T], snap *tarp.Snapshot, gen uint64, key S, meta graphstore.VertexMetadata, present bool,
) (graphstore.Vertex[[]byte], error) {
	vertex, found, err := rows.GetVertexBytes(snap, gen, key)
	if err != nil {
		return graphstore.Vertex[[]byte]{}, err
	}
	if found != present || found && (vertex.HLC != meta.HLC || !vertex.Expiration.Equal(meta.Expiration)) {
		return graphstore.Vertex[[]byte]{}, fmt.Errorf("%w: Vertex primary differs from its projection", graphstore.ErrInvalidRow)
	}
	return vertex, nil
}

type storedLogicalEndpoint struct {
	before       storedEdgeEndpointBefore
	degree       *graphstore.TopologyDegree // Paired primary and incidence checked for a slot miss.
	promote      bool
	ownedAbsence bool
}

func (p storedLogicalEndpoint) liveAt(at time.Time) bool {
	return p.before.present && cache.IsLiveAt(p.before.meta.Expiration, at)
}

// Qualified connected endpoints already own their dictionary references.
// Protected replay can retain history for a non-live endpoint, so it proves
// those slot misses as well. Create stops once it proves an endpoint is dead.
func (c *GraphCache[S, T]) readStoredLogicalEndpointLocked(view *graphstore.ReadView, key S, at time.Time, retainDangling bool) (storedLogicalEndpoint, error) {
	var proof storedLogicalEndpoint
	if owner := c.pendingVertexAbsenceLocked(key); owner != nil {
		if !owner.matchesCut(view) {
			return proof, ErrStoredVertexAbsencePending
		}
		proof.ownedAbsence = true
		return proof, nil
	}
	slot := c.appliedVertexSlotLocked(key)
	_, barrierEdited := c.vertexBarrierEdits[key]
	_, tombstoneEdited := c.vertexTombstoneEdits[key]
	if slot.kind == appliedVertexWarm || barrierEdited || tombstoneEdited ||
		slot.kind == appliedVertexMissing && c.vertexHLC[key] != (hlc.Timestamp{}) {
		return proof, ErrStoredVertexPutPreimage
	}
	rows := c.storage.rows
	meta, present, err := rows.GetVertexMetadata(view.Snapshot, view.Generation, key)
	if err != nil {
		return proof, c.storage.fence(err)
	}
	proof.before = storedEdgeEndpointBefore{meta: meta, present: present}
	if slot.kind == appliedVertexCold {
		if !present || !slot.expiration.Equal(meta.Expiration) {
			return proof, c.storage.fence(fmt.Errorf("%w: stored Edge endpoint differs from its cold Vertex slot", graphstore.ErrInvalidRow))
		}
		return proof, nil
	}
	vertex, err := readVertexPrimaryMatching(rows, view.Snapshot, view.Generation, key, meta, present)
	if err != nil {
		return proof, c.storage.fence(err)
	}
	if !retainDangling && !proof.liveAt(at) {
		return proof, nil
	}
	if c.storage.limitOmittedVertexPayload && len(vertex.Value) > maxOmittedReceiptVertexPayload {
		return proof, c.storage.fence(fmt.Errorf("%w: large stored Edge endpoint has no cold slot", graphstore.ErrInvalidRow))
	}
	degree, err := c.checkStoredEndpointIncidenceLocked(view, key)
	if err != nil {
		return proof, err
	}
	proof.degree = &degree
	if !present {
		return proof, nil
	}
	if degree != (graphstore.TopologyDegree{}) {
		if !c.storage.readsSettledVertexBarriers() || !c.readsSettledVertexTombstones() || !c.AppliedVertexTombstoneWitness().Certified() {
			return proof, ErrStoredVertexPutPreimage
		}
		return proof, nil
	}
	if !c.storage.readsOmittedVertexSlots() || !c.canOmitVertexDescriptorLocked(key, meta.Expiration, c.storage.omitsFiniteIsolatedVertices) {
		return proof, c.storage.fence(fmt.Errorf("%w: isolated stored Edge endpoint has no cold slot", graphstore.ErrInvalidRow))
	}
	proof.promote = true
	return proof, nil
}

var errStoredEndpointIncidenceMismatch = fmt.Errorf("%w: stored Edge endpoint incidence differs from its committed cut", graphstore.ErrInvalidRow)

func (c *GraphCache[S, T]) checkStoredEndpointIncidenceLocked(view *graphstore.ReadView, key S) (graphstore.TopologyDegree, error) {
	degree, err := c.storedEndpointIncidenceOnCutLocked(view, key)
	if err != nil && !errors.Is(err, ErrStoredVertexPutPreimage) {
		return graphstore.TopologyDegree{}, c.storage.fence(err)
	}
	return degree, err
}

func (c *GraphCache[S, T]) storedEndpointIncidenceOnCutLocked(view *graphstore.ReadView, key S) (graphstore.TopologyDegree, error) {
	return c.storedEndpointIncidenceWithPendingLocked(context.Background(), view, key, nil, false)
}

func (c *GraphCache[S, T]) storedEndpointIncidenceWithPendingLocked(ctx context.Context, view *graphstore.ReadView, key S, pending []protectedPendingHeader[S], normalizeSettledRetirements bool) (graphstore.TopologyDegree, error) {
	if c.storage.hasDetachedReset.Load() {
		return graphstore.TopologyDegree{}, ErrStoredVertexPutPreimage
	}
	rows := c.storage.rows
	ready, err := rows.HasTopologyStats(view.Snapshot, view.Generation)
	if err != nil {
		return graphstore.TopologyDegree{}, err
	}
	if !ready || !c.dict.edgeOnly {
		return graphstore.TopologyDegree{}, fmt.Errorf("%w: stored Edge endpoint requires certified incidence", graphstore.ErrInvalidRow)
	}
	degree, err := rows.GetTopologyDegree(view.Snapshot, view.Generation, key)
	if err != nil {
		return graphstore.TopologyDegree{}, err
	}
	if len(pending) != 0 {
		degree, err = c.protectedEdgeIncidenceOnCut(ctx, view, key, degree, pending)
		if err != nil {
			return graphstore.TopologyDegree{}, err
		}
	}
	var applied graphstore.TopologyDegree
	id, connected := c.dict.lookup(key)
	if connected {
		applied.Out = uint64(c.edges.tf[id].count())
		refs := uint64(c.dict.endpointReferences(id))
		if refs < applied.Out {
			return graphstore.TopologyDegree{}, fmt.Errorf("%w: endpoint references are below outgoing degree", graphstore.ErrInvalidRow)
		}
		applied.In = refs - applied.Out
	}
	if applied != degree {
		if c.storage.omitsFiniteIsolatedVertices {
			settledRetirements, err := c.matchesSettledContributionRetirementIncidenceLocked(view, key, degree, applied)
			if err != nil {
				return graphstore.TopologyDegree{}, err
			}
			if settledRetirements {
				if normalizeSettledRetirements {
					return applied, nil
				}
				return graphstore.TopologyDegree{}, ErrStoredVertexPutPreimage
			}
		}
		return graphstore.TopologyDegree{}, errStoredEndpointIncidenceMismatch
	}
	return degree, nil
}

func (c *GraphCache[S, T]) appliedVertexPreimagesLocked(ctx context.Context, keys []S) (_ map[S]storedVertexBefore, err error) {
	if c.storage == nil || len(keys) == 0 {
		return nil, ctx.Err()
	}
	if err := c.StorageError(); err != nil {
		return nil, err
	}
	before := make(map[S]storedVertexBefore, len(keys))
	var cut *graphstore.ReadView
	defer func() {
		if cut != nil {
			if closeErr := cut.Close(); closeErr != nil {
				err = errors.Join(err, c.storage.fence(closeErr))
			}
		}
	}()
	for _, key := range keys {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if _, exists := before[key]; exists {
			continue
		}
		slot := c.appliedVertexSlotLocked(key)
		_, barrierEdited := c.vertexBarrierEdits[key]
		_, tombstoneEdited := c.vertexTombstoneEdits[key]
		_, tombstoneRetained := c.vertexTombstoneDeadlines.deadline(key)
		tombstoneNeedsCut := c.readsSettledVertexTombstones() && (tombstoneRetained || c.durableVertexTombstones.active) && !tombstoneEdited
		if cut == nil && (slot.kind.requiresCut() || tombstoneNeedsCut || c.storage.readsSettledVertexBarriers() && c.vertexBarrierCount != 0 && !barrierEdited) {
			cut, err = c.storage.read()
			if err != nil {
				return nil, c.storage.fence(err)
			}
		}
		item, err := c.appliedVertexBeforeLocked(cut, key, slot, nil)
		if err != nil {
			return nil, err
		}
		before[key] = item
	}
	return before, ctx.Err()
}

// Resolve an applied preimage without loading a cold payload. An exact peer
// writer already carries the committed preimage from this borrowed cut.
func (c *GraphCache[S, T]) appliedVertexBeforeLocked(cut *graphstore.ReadView, key S, slot appliedVertexSlot[T], committed *storedVertexBefore) (storedVertexBefore, error) {
	if slot.kind == appliedVertexOwnedAbsence {
		owner := c.pendingVertexAbsenceLocked(key)
		if owner == nil || !owner.matchesCut(cut) {
			return storedVertexBefore{}, graphstore.ErrGenerationChanged
		}
		after := owner.afterFloors(key)
		return storedVertexBefore{barrier: after.barrier, tombstone: after.tombstone}, nil
	}
	if slot.kind == appliedVertexCold && committed != nil &&
		(!committed.present || !slot.expiration.Equal(committed.meta.Expiration)) {
		return storedVertexBefore{}, ErrStoredVertexPutPreimage
	}

	var before storedVertexBefore
	var err error
	if committed == nil {
		before.barrier, err = c.appliedVertexBarrierFromCutLocked(cut, key)
		if err != nil {
			return storedVertexBefore{}, err
		}
		before.tombstone, err = c.appliedVertexTombstoneFromCutLocked(cut, key)
	} else {
		before.barrier = committed.barrier
		if c.storage.tracksReplayVertexBarriers() {
			before.barrier, err = c.appliedVertexBarrierFromCutLocked(cut, key)
			if err != nil {
				return storedVertexBefore{}, err
			}
		} else if barrier, overridden := c.appliedVertexBarrierOverrideLocked(key); overridden {
			before.barrier = barrier
		}
		before.tombstone, err = c.appliedVertexTombstoneFromCommittedLocked(key, committed.tombstone)
	}
	if err != nil {
		return storedVertexBefore{}, err
	}

	if slot.kind != appliedVertexCold {
		before.present = slot.kind == appliedVertexWarm
		before.meta = graphstore.VertexMetadata{HLC: c.vertexHLC[key], Expiration: slot.expiration}
		return before, nil
	}
	before.present = true
	if committed == nil {
		before.meta, err = c.storage.readColdVertexMetadata(cut, key, slot.expiration)
		if err != nil {
			return storedVertexBefore{}, err
		}
	} else {
		before.meta = committed.meta
	}
	before.coldClocked = before.meta.HLC != (hlc.Timestamp{})
	return before, nil
}
