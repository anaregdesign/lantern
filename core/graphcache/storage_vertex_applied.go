package graphcache

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"iter"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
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

type omittedVertexReadScope struct {
	connected        bool
	point            bool
	pendingIncidence bool
}

// Read the physical pair for an eligible missing descriptor. Callers first
// resolve the resident slot and pending absence, then keep this cut pinned.
func (c *GraphCache[S, T]) readOmittedVertexOnCutLocked(ctx context.Context, cut *graphstore.ReadView, key S, before *storedVertexBefore, scope omittedVertexReadScope, pending []protectedPendingHeader[S], normalizeSettledRetirements bool) (graphstore.Vertex[[]byte], bool, error) {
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
	if err := c.checkOmittedVertexIncidenceLocked(ctx, cut, key, meta, scope, pending, normalizeSettledRetirements); err != nil {
		return graphstore.Vertex[[]byte]{}, false, err
	}
	return vertex, true, nil
}

func (c *GraphCache[S, T]) checkOmittedVertexIncidenceLocked(ctx context.Context, cut *graphstore.ReadView, key S,
	meta graphstore.VertexMetadata, scope omittedVertexReadScope, pending []protectedPendingHeader[S], normalizeSettledRetirements bool,
) error {
	if c.usesSettledUnprojectedEdgeHeadersLocked() {
		if scope.connected && scope.point && !meta.Expiration.IsZero() {
			degree, err := c.settledFiniteVertexPointDegreeLocked(ctx, cut, key, scope.pendingIncidence, normalizeSettledRetirements)
			if err != nil || degree == (graphstore.TopologyDegree{}) {
				return err
			}
			return c.checkConnectedVertexFloorsOnCutLocked(ctx, cut, key)
		}
		degree, err := c.storedEndpointIncidenceWithPendingLocked(ctx, cut, key, pending, normalizeSettledRetirements)
		if err != nil || degree == (graphstore.TopologyDegree{}) {
			return err
		}
		if !scope.connected || !meta.Expiration.IsZero() {
			return fmt.Errorf("%w: ineligible omitted connected Vertex descriptor", graphstore.ErrInvalidRow)
		}
		return c.checkConnectedVertexFloorsOnCutLocked(ctx, cut, key)
	}
	if c.canOmitVertexDescriptorLocked(key, meta.Expiration, c.storage.omitsFiniteIsolatedVertices) {
		return nil
	}
	if !scope.connected || c.isolatedVertexLocked(key) {
		return fmt.Errorf("%w: ineligible omitted Vertex descriptor", graphstore.ErrInvalidRow)
	}
	return c.checkConnectedVertexIncidenceCutLocked(ctx, cut, key, pending, normalizeSettledRetirements)
}

// A repaired protected Add can leave a finite endpoint unprojected. Exact
// operations may use its selected incidence while no pending owner can
// change that endpoint on the admitted cut.
func (c *GraphCache[S, T]) checkSettledFiniteVertexIncidenceScopeLocked(view *graphstore.ReadView, key S, pendingProtected, allowDisjointDetached bool) error {
	store := c.storage
	if pendingProtected || len(store.pendingEdgeTopology.byEndpoint[key]) != 0 {
		return ErrStoredVertexPutPreimage
	}
	// A terminal Reset can keep a detached bucket for masked Sources even
	// after its topology edit was acknowledged. Check the owner itself.
	if store.hasDetachedReset.Load() &&
		(!allowDisjointDetached || store.receiptVertexHeaders || !c.releasesFiniteConnectedVerticesLocked() || store.detachedResetTouchesVertex(key)) {
		return ErrStoredVertexPutPreimage
	}
	ready, err := store.rows.HasIncomingEdgeIndex(view.Snapshot, view.Generation)
	if err == nil && !ready {
		return fmt.Errorf("%w: finite Vertex has no certified incoming Edge index", graphstore.ErrInvalidRow)
	}
	return err
}

func (c *GraphCache[S, T]) settledFiniteVertexPointDegreeLocked(
	ctx context.Context, view *graphstore.ReadView, key S, pendingProtected, normalizeSettledRetirements bool,
) (graphstore.TopologyDegree, error) {
	if err := c.checkSettledFiniteVertexIncidenceScopeLocked(view, key, pendingProtected, true); err != nil {
		return graphstore.TopologyDegree{}, err
	}
	physical, err := c.storedTopologyDegreeOnCutLocked(view, key)
	if err != nil {
		return graphstore.TopologyDegree{}, err
	}
	// A point read can pin between selection and acknowledgement. Check
	// the selected witness before interpreting its adjacency as applied.
	degree, err := c.settledEndpointIncidenceLocked(ctx, view, key, physical, normalizeSettledRetirements)
	if err != nil {
		return graphstore.TopologyDegree{}, err
	}
	if err := c.checkCommittedEndpointAdjacencyLocked(ctx, view, key, physical); err != nil {
		return graphstore.TopologyDegree{}, err
	}
	return degree, nil
}

// Receipt endpoint and mutation owners need the canonical header and its
// attachment key, while value-producing reads still fetch the full payload.
func (c *GraphCache[S, T]) readOmittedEndpointPreimageLocked(ctx context.Context, cut *graphstore.ReadView, key S,
	before *storedVertexBefore, allowConnected bool, pending []protectedPendingHeader[S], normalizeSettledRetirements bool,
) (storedEdgeEndpointBefore, error) {
	if !c.storage.receiptVertexHeaders {
		row, present, err := c.readOmittedVertexOnCutLocked(ctx, cut, key, before, omittedVertexReadScope{connected: allowConnected}, pending, normalizeSettledRetirements)
		return storedEdgeEndpointBefore{meta: graphstore.VertexMetadata{HLC: row.HLC, Expiration: row.Expiration}, present: present}, err
	}
	if cut == nil || cut.Database() != c.storage.db {
		return storedEdgeEndpointBefore{}, graphstore.ErrGenerationChanged
	}
	header, found, err := c.storage.rows.GetVertexHeader(ctx, cut.Snapshot, cut.Generation, key)
	if err != nil {
		return storedEdgeEndpointBefore{}, err
	}
	if before != nil && !before.matchesMetadata(header.Metadata, found) {
		return storedEdgeEndpointBefore{}, fmt.Errorf("%w: Vertex header differs from its admitted preimage", graphstore.ErrInvalidRow)
	}
	if found {
		if err := c.checkOmittedVertexIncidenceLocked(ctx, cut, key, header.Metadata, omittedVertexReadScope{connected: allowConnected}, pending, normalizeSettledRetirements); err != nil {
			return storedEdgeEndpointBefore{}, err
		}
	}
	return storedEdgeEndpointBefore{meta: header.Metadata, present: found, receiptHeader: &header}, nil
}

func (c *GraphCache[S, T]) readOmittedVertexPreimageLocked(ctx context.Context, view *graphstore.ReadView, key S, entry storedVertexBefore, scope vertexOmissionScope, charge func(uint64) error) (storedVertexBefore, error) {
	if scope == vertexOmissionReceiptMixed && c.usesSettledUnprojectedEdgeHeadersLocked() {
		return c.readMixedTopologyVertexPreimageLocked(ctx, view, key, entry, charge)
	}
	permanentConnected := entry.present && c.storage.topologyRequired && entry.meta.Expiration.IsZero() && !c.isolatedVertexLocked(key)
	mixedConnected := permanentConnected && c.storage.receiptVertexHeaders && scope == vertexOmissionReceiptMixed
	graphOnlyConnected := permanentConnected && !c.storage.receiptVertexHeaders
	if graphOnlyConnected && scope != vertexOmissionPermanentConnected ||
		(mixedConnected || graphOnlyConnected) && !c.canProveCleanConnectedVertexLocked() {
		return storedVertexBefore{}, ErrStoredVertexPutPreimage
	}
	allowConnected := mixedConnected || graphOnlyConnected || scope == vertexOmissionConnected && c.storage.topologyRequired
	if c.storage.receiptVertexHeaders {
		if charge != nil {
			// Keep the bounded header proof in the admission and writer maps.
			if err := charge(512); err != nil {
				return storedVertexBefore{}, err
			}
		}
		proof, err := c.readOmittedEndpointPreimageLocked(ctx, view, key, &entry, allowConnected, nil, false)
		if err != nil {
			return storedVertexBefore{}, err
		}
		entry.omitted, entry.receiptHeader = proof.present, proof.receiptHeader
		if mixedConnected {
			degree, err := c.storage.rows.GetTopologyDegree(view.Snapshot, view.Generation, key)
			if err != nil {
				return storedVertexBefore{}, err
			}
			entry.connected = &storedConnectedVertexPreimage{degree: degree, payload: storedVertexPayloadIdentity{
				digest: proof.receiptHeader.PayloadDigest, bytes: proof.receiptHeader.PayloadBytes,
			}}
		}
		return entry, nil
	}
	raw, omitted, err := c.readOmittedVertexOnCutLocked(ctx, view, key, &entry, omittedVertexReadScope{connected: allowConnected}, nil, graphOnlyConnected)
	if err != nil {
		return storedVertexBefore{}, err
	}
	if charge != nil {
		if err := charge(uint64(len(raw.Value))); err != nil {
			return storedVertexBefore{}, err
		}
	}
	entry.omitted = omitted
	if graphOnlyConnected {
		entry.connected = &storedConnectedVertexPreimage{payload: storedVertexPayloadIdentity{digest: sha256.Sum256(raw.Value), bytes: uint64(len(raw.Value))}}
	}
	return entry, nil
}

// A stored mixed stage may touch omitted endpoints of existing durable Edges.
// Admission uses logical incidence; the writer rechecks the original physical
// degree plus the canonical Vertex header and attachment key.
func (c *GraphCache[S, T]) readMixedTopologyVertexPreimageLocked(ctx context.Context, view *graphstore.ReadView, key S, entry storedVertexBefore, charge func(uint64) error) (storedVertexBefore, error) {
	if charge != nil {
		if err := charge(512); err != nil {
			return storedVertexBefore{}, err
		}
	}
	header, err := readVertexHeaderMatching(ctx, c.storage.rows, view.Snapshot, view.Generation, key,
		storedEdgeEndpointBefore{meta: entry.meta, present: entry.present})
	if err != nil {
		return storedVertexBefore{}, err
	}
	entry.omitted, entry.receiptHeader = entry.present, &header
	if !entry.present {
		return entry, nil
	}
	physical, err := c.committedEndpointIncidenceLocked(ctx, view, key)
	if err != nil {
		return storedVertexBefore{}, err
	}
	protected := len(c.storage.pendingProtectedIncidence.byEndpoint[key])
	if charge != nil {
		edits := len(c.storage.pendingEdgeTopology.byEndpoint[key])
		if err := charge((uint64(protected) + uint64(edits)) * 256); err != nil {
			return storedVertexBefore{}, err
		}
	}
	pending := c.capturePendingEndpointHeadersLocked(key)
	if len(pending) != protected {
		return storedVertexBefore{}, ErrStoredVertexPutPreimage
	}
	applied, err := c.appliedEndpointIncidenceLocked(ctx, view, key, physical, pending, false)
	if err != nil {
		return storedVertexBefore{}, err
	}
	entry.physicalDegree = &physical
	if applied == (graphstore.TopologyDegree{}) {
		return entry, nil
	}
	finite := !entry.meta.Expiration.IsZero()
	if !c.storage.omitsPermanentConnectedVertices {
		return storedVertexBefore{}, fmt.Errorf("%w: ineligible omitted connected Vertex descriptor", graphstore.ErrInvalidRow)
	}
	if finite {
		if err := c.checkSettledFiniteVertexIncidenceScopeLocked(view, key, protected != 0, false); err != nil {
			return storedVertexBefore{}, err
		}
		// The mixed writer borrows the same header, attachment and physical
		// degree even when an untouched finite endpoint gains another Edge.
		entry.connected = &storedConnectedVertexPreimage{degree: physical, payload: storedVertexPayloadIdentity{
			digest: header.PayloadDigest, bytes: header.PayloadBytes,
		}}
	}
	if err := c.checkConnectedVertexFloorsOnCutLocked(ctx, view, key); err != nil {
		return storedVertexBefore{}, err
	}
	return entry, nil
}

// Receipt stages own a settled publication cut. Refuse incident structural
// owners and deferred C2 retirements before using the committed degree.
func (c *GraphCache[S, T]) readReceiptTopologyVertexPreimageLocked(ctx context.Context, view *graphstore.ReadView, key S, entry storedVertexBefore, missing bool) (storedVertexBefore, error) {
	store := c.storage
	if !c.canProveCleanConnectedVertexLocked() || len(store.pendingEdgeTopology.byEndpoint[key]) != 0 ||
		len(store.pendingProtectedIncidence.byEndpoint[key]) != 0 {
		return storedVertexBefore{}, ErrStoredVertexPutPreimage
	}
	header, err := readVertexHeaderMatching(ctx, store.rows, view.Snapshot, view.Generation, key,
		storedEdgeEndpointBefore{meta: entry.meta, present: entry.present})
	if err != nil {
		return storedVertexBefore{}, err
	}
	physical, err := c.committedEndpointIncidenceLocked(ctx, view, key)
	if err != nil {
		return storedVertexBefore{}, err
	}
	if _, err := c.settledEndpointIncidenceLocked(ctx, view, key, physical, false); err != nil {
		return storedVertexBefore{}, err
	}
	entry.omitted, entry.receiptHeader, entry.physicalDegree = missing && entry.present, &header, &physical
	if entry.omitted && physical != (graphstore.TopologyDegree{}) {
		if !store.omitsPermanentConnectedVertices {
			return storedVertexBefore{}, fmt.Errorf("%w: ineligible omitted connected Vertex descriptor", graphstore.ErrInvalidRow)
		}
		if !entry.meta.Expiration.IsZero() {
			if err := c.checkSettledFiniteVertexIncidenceScopeLocked(view, key, false, false); err != nil {
				return storedVertexBefore{}, err
			}
		}
		if err := c.checkConnectedVertexFloorsOnCutLocked(ctx, view, key); err != nil {
			return storedVertexBefore{}, err
		}
	}
	return entry, nil
}

// The publisher pins the selected cut and holds the protected incidence
// read latch. Finite point and prefix writers accept only settled incidence.
func (c *GraphCache[S, T]) settledFiniteVertexWriterDegreeLocked(ctx context.Context, view *graphstore.ReadView, key S, allowDisjointDetached bool) (graphstore.TopologyDegree, error) {
	pending := len(c.storage.pendingProtectedIncidence.byEndpoint[key]) != 0
	if err := c.checkSettledFiniteVertexIncidenceScopeLocked(view, key, pending, allowDisjointDetached); err != nil {
		return graphstore.TopologyDegree{}, err
	}
	degree, err := c.committedEndpointIncidenceLocked(ctx, view, key)
	if err != nil {
		return graphstore.TopologyDegree{}, err
	}
	return c.settledEndpointIncidenceLocked(ctx, view, key, degree, false)
}

func (c *GraphCache[S, T]) readNativeOmittedVertexPreimageLocked(ctx context.Context, view *graphstore.ReadView, key S, entry storedVertexBefore) (storedVertexBefore, error) {
	finite := entry.present && !entry.meta.Expiration.IsZero()
	settledFinite := finite && c.usesSettledUnprojectedEdgeHeadersLocked()
	var degree graphstore.TopologyDegree
	if settledFinite {
		incidence := &c.storage.pendingProtectedIncidence
		incidence.mu.RLock()
		defer incidence.mu.RUnlock()
		var err error
		degree, err = c.settledFiniteVertexWriterDegreeLocked(ctx, view, key, true)
		if err != nil {
			return entry, err
		}
	}
	raw, err := readVertexPrimaryMatching(c.storage.rows, view.Snapshot, view.Generation, key, entry.meta, entry.present)
	if err != nil || !entry.present {
		return entry, err
	}
	if !settledFinite {
		degree, err = c.committedEndpointIncidenceLocked(ctx, view, key)
		if err != nil {
			return entry, err
		}
		if finite && degree != (graphstore.TopologyDegree{}) {
			return entry, fmt.Errorf("%w: finite connected Vertex requires a cold slot", graphstore.ErrInvalidRow)
		}
	}
	if degree != (graphstore.TopologyDegree{}) {
		if err := c.checkConnectedVertexFloorsOnCutLocked(ctx, view, key); err != nil {
			return entry, err
		}
		entry.connected = &storedConnectedVertexPreimage{degree: degree, payload: storedVertexPayloadIdentity{digest: sha256.Sum256(raw.Value), bytes: uint64(len(raw.Value))}}
	}
	entry.omitted = true
	return entry, nil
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
	if err := c.checkConnectedVertexFloorsOnCutLocked(ctx, cut, key); err != nil {
		return err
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

func (c *GraphCache[S, T]) checkConnectedVertexFloorsOnCutLocked(ctx context.Context, cut *graphstore.ReadView, key S) error {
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
	return nil
}

func (c *GraphCache[S, T]) permanentIsolatedVertexLocked(key S, expiration time.Time) bool {
	return c.canOmitVertexDescriptorLocked(key, expiration, false)
}

func (c *GraphCache[S, T]) canOmitVertexDescriptorLocked(key S, expiration time.Time, allowFinite bool) bool {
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

func readVertexHeaderMatching[S comparable, T any](ctx context.Context, rows *graphstore.Rows[S, T], snap *tarp.Snapshot,
	gen uint64, key S, before storedEdgeEndpointBefore,
) (graphstore.VertexHeader, error) {
	header, found, err := rows.GetVertexHeader(ctx, snap, gen, key)
	if err != nil {
		return graphstore.VertexHeader{}, err
	}
	if !before.matches(header.Metadata, found) || before.receiptHeader != nil && header != *before.receiptHeader {
		return graphstore.VertexHeader{}, fmt.Errorf("%w: Vertex header differs from its admitted preimage", graphstore.ErrInvalidRow)
	}
	return header, nil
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

// Protected replay can retain history for a non-live endpoint, so it proves
// those slot misses as well. Create stops once it proves an endpoint is dead.
func (c *GraphCache[S, T]) readStoredLogicalEndpointLocked(ctx context.Context, view *graphstore.ReadView, key S, at time.Time, retainDangling bool, incidence endpointIncidenceView) (storedLogicalEndpoint, error) {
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
	disjointReset := incidence == endpointIncidenceDisjointReset
	if disjointReset {
		pending := &c.storage.pendingProtectedIncidence
		pending.mu.RLock()
		defer pending.mu.RUnlock()
		if err := c.checkSettledFiniteVertexIncidenceScopeLocked(view, key, len(pending.byEndpoint[key]) != 0, true); err != nil {
			if errors.Is(err, ErrStoredVertexPutPreimage) {
				return proof, err
			}
			return proof, c.onlineStorageError(ctx, err)
		}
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
	if c.storage.receiptVertexHeaders {
		header, err := readVertexHeaderMatching(ctx, rows, view.Snapshot, view.Generation, key, proof.before)
		if err != nil {
			return proof, c.storage.fence(err)
		}
		proof.before.receiptHeader = &header
	} else if _, err := readVertexPrimaryMatching(rows, view.Snapshot, view.Generation, key, meta, present); err != nil {
		return proof, c.storage.fence(err)
	}
	if !retainDangling && !proof.liveAt(at) {
		return proof, nil
	}
	committed := disjointReset || incidence == endpointIncidenceCommitted && c.readsCommittedEndpointIncidenceLocked()
	var degree graphstore.TopologyDegree
	if committed {
		degree, err = c.committedEndpointIncidenceLocked(ctx, view, key)
		if err == nil && disjointReset {
			degree, err = c.settledEndpointIncidenceLocked(ctx, view, key, degree, false)
		}
	} else {
		degree, err = c.storedEndpointIncidenceWithPendingLocked(ctx, view, key, nil, false)
	}
	if err != nil {
		if errors.Is(err, ErrStoredVertexPutPreimage) {
			return proof, err
		}
		return proof, c.onlineStorageError(ctx, err)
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
	eligible := c.storage.omitsFiniteIsolatedVertices || meta.Expiration.IsZero()
	if !committed {
		eligible = c.canOmitVertexDescriptorLocked(key, meta.Expiration, c.storage.omitsFiniteIsolatedVertices)
	}
	if !c.storage.readsOmittedVertexSlots() || !eligible {
		return proof, c.storage.fence(fmt.Errorf("%w: isolated stored Edge endpoint has no cold slot", graphstore.ErrInvalidRow))
	}
	proof.promote = true
	return proof, nil
}

var errStoredEndpointIncidenceMismatch = fmt.Errorf("%w: stored Edge endpoint incidence differs from its committed cut", graphstore.ErrInvalidRow)

type endpointIncidenceView uint8

const (
	endpointIncidenceApplied endpointIncidenceView = iota
	// The publication owner has excluded unacknowledged effects at the endpoint.
	endpointIncidenceCommitted
	// A certified GraphOnly Put can prove settled incidence outside a detached Reset.
	endpointIncidenceDisjointReset
)

func (c *GraphCache[S, T]) readsCommittedEndpointIncidenceLocked() bool {
	store := c.storage
	return c.readsCertifiedServingEdgeFloorsLocked() && store.readsOmittedVertexSlots() &&
		store.topologyRequired && store.omitsFiniteIsolatedVertices &&
		(!store.receiptVertexHeaders || c.usesSettledUnprojectedEdgeHeadersLocked()) &&
		!store.hasDetachedReset.Load() && len(store.contributionEdgeRetirements) == 0
}

func (c *GraphCache[S, T]) committedEndpointIncidenceLocked(ctx context.Context, view *graphstore.ReadView, key S) (graphstore.TopologyDegree, error) {
	if err := c.storage.checkReadView(view); err != nil {
		return graphstore.TopologyDegree{}, err
	}
	if err := c.storage.checkAppliedEdgeTombstoneCut(ctx, view); err != nil {
		return graphstore.TopologyDegree{}, err
	}
	degree, err := c.storedTopologyDegreeOnCutLocked(view, key)
	if err != nil {
		return graphstore.TopologyDegree{}, err
	}
	if err := c.checkCommittedEndpointAdjacencyLocked(ctx, view, key, degree); err != nil {
		return graphstore.TopologyDegree{}, err
	}
	return degree, nil
}

func (c *GraphCache[S, T]) checkCommittedEndpointAdjacencyLocked(ctx context.Context, view *graphstore.ReadView, key S, degree graphstore.TopologyDegree) error {
	rows := c.storage.rows
	// Each direction needs just one key. Admit its separate record envelope
	// before reconstruction so the B+tree yields one owned key without an
	// intermediate full key copy, even for a wide neighbor.
	admit := func(width int) error {
		if width > tarpstorage.GraphMaxRecordBytes {
			return fmt.Errorf("%w: Edge adjacency key width %d exceeds the Graph record envelope", graphstore.ErrInvalidRow, width)
		}
		return nil
	}
	if err := checkStoredIncidencePresence(rows.EdgeHeadsRangeWithReadAdmission(ctx, view.Rows(), key, "", "", nil, admit), degree.Out); err != nil {
		return err
	}
	return checkStoredIncidencePresence(rows.IncomingEdgesWithReadAdmission(ctx, view.Snapshot, view.Generation, key, admit), degree.In)
}

// A zero degree can represent a missing derived row. Check the first
// adjacency in each direction before using zero as proof of isolation.
func checkStoredIncidencePresence[K any](members iter.Seq2[K, error], degree uint64) error {
	for _, err := range members {
		if err != nil {
			return err
		}
		if degree == 0 {
			return errStoredEndpointIncidenceMismatch
		}
		return nil
	}
	if degree != 0 {
		return errStoredEndpointIncidenceMismatch
	}
	return nil
}

func (c *GraphCache[S, T]) storedEndpointIncidenceOnCutLocked(view *graphstore.ReadView, key S) (graphstore.TopologyDegree, error) {
	return c.storedEndpointIncidenceWithPendingLocked(context.Background(), view, key, nil, false)
}

func (c *GraphCache[S, T]) storedTopologyDegreeOnCutLocked(view *graphstore.ReadView, key S) (graphstore.TopologyDegree, error) {
	rows := c.storage.rows
	ready, err := rows.HasTopologyStats(view.Snapshot, view.Generation)
	if err != nil {
		return graphstore.TopologyDegree{}, err
	}
	if !ready {
		return graphstore.TopologyDegree{}, fmt.Errorf("%w: stored Edge endpoint requires certified incidence", graphstore.ErrInvalidRow)
	}
	return rows.GetTopologyDegree(view.Snapshot, view.Generation, key)
}

func (c *GraphCache[S, T]) storedEndpointIncidenceWithPendingLocked(ctx context.Context, view *graphstore.ReadView, key S, pending []protectedPendingHeader[S], normalizeSettledRetirements bool) (graphstore.TopologyDegree, error) {
	if c.storage.hasDetachedReset.Load() {
		return graphstore.TopologyDegree{}, ErrStoredVertexPutPreimage
	}
	if !c.dict.edgeOnly {
		return graphstore.TopologyDegree{}, fmt.Errorf("%w: stored Edge endpoint requires certified incidence", graphstore.ErrInvalidRow)
	}
	degree, err := c.storedTopologyDegreeOnCutLocked(view, key)
	if err != nil {
		return graphstore.TopologyDegree{}, err
	}
	return c.appliedEndpointIncidenceLocked(ctx, view, key, degree, pending, normalizeSettledRetirements)
}

func (c *GraphCache[S, T]) appliedEndpointIncidenceLocked(ctx context.Context, view *graphstore.ReadView, key S, physical graphstore.TopologyDegree, pending []protectedPendingHeader[S], normalizeSettledRetirements bool) (graphstore.TopologyDegree, error) {
	degree, err := c.pendingEdgeIncidenceOnCutLocked(ctx, view, key, physical)
	if err != nil {
		return graphstore.TopologyDegree{}, err
	}
	degree, err = c.protectedEdgeIncidenceOnCut(ctx, view, key, degree, pending)
	if err != nil {
		return graphstore.TopologyDegree{}, err
	}
	if c.usesSettledUnprojectedEdgeHeadersLocked() {
		return c.settledEndpointIncidenceLocked(ctx, view, key, degree, normalizeSettledRetirements)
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
		if waiting, err := c.hasUnacknowledgedAppendRetirementLocked(ctx, view, key); err != nil {
			return graphstore.TopologyDegree{}, err
		} else if waiting {
			return graphstore.TopologyDegree{}, ErrStoredVertexPutPreimage
		}
		return graphstore.TopologyDegree{}, errStoredEndpointIncidenceMismatch
	}
	return degree, nil
}

// The selected topology owns settled incidence. Only acknowledged physical
// retirements can subtract edges outside the bounded pending WAL proof.
func (c *GraphCache[S, T]) settledEndpointIncidenceLocked(ctx context.Context, view *graphstore.ReadView, key S, degree graphstore.TopologyDegree, normalize bool) (graphstore.TopologyDegree, error) {
	store := c.storage
	if view.Database() != store.db || view.Lineage() != store.settledEdgeHeaderLineage {
		return graphstore.TopologyDegree{}, graphstore.ErrGenerationChanged
	}
	witness, err := view.EdgeTombstoneWitness(ctx)
	if err != nil {
		return graphstore.TopologyDegree{}, err
	}
	if witness != c.appliedEdgeTombstoneWitness() {
		return graphstore.TopologyDegree{}, ErrStoredVertexPutPreimage
	}
	for owner := range store.pendingContributionWriters {
		if !owner.FloorOnly() && owner.TouchesEdges(func(edge EdgeKey[S]) bool {
			return edge.Tail == key || edge.Head == key
		}) {
			return graphstore.TopologyDegree{}, ErrStoredVertexPutPreimage
		}
	}
	retired, err := c.settledContributionRetirementIncidenceLocked(view, key)
	if err != nil {
		return graphstore.TopologyDegree{}, err
	}
	if retired.In > degree.In || retired.Out > degree.Out {
		return graphstore.TopologyDegree{}, errStoredEndpointIncidenceMismatch
	}
	if retired != (graphstore.TopologyDegree{}) && !normalize {
		return graphstore.TopologyDegree{}, ErrStoredVertexPutPreimage
	}
	return graphstore.TopologyDegree{In: degree.In - retired.In, Out: degree.Out - retired.Out}, nil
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
