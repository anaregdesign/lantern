package graphcache

import (
	"context"
	"errors"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

type vertexPreimageReader[S comparable] func() (map[S]storedVertexBefore, error)

func (r vertexPreimageReader[S]) read() (map[S]storedVertexBefore, error) {
	if r == nil {
		return nil, nil
	}
	return r()
}

// PutVerticesFromCommittedCut admits local Put items using the active Tarp
// projection. The serving publisher must hold its write gate and have no
// graph effects awaiting WAL repair. This changes only preimage authority.
func (c *GraphCache[S, T]) PutVerticesFromCommittedCut(ctx context.Context, items []VertexItem[S, T], ts hlc.Timestamp, ifAbsent bool, admission *WriteAdmission) ([]PutOutcome, error) {
	outcomes := make([]PutOutcome, len(items))
	readBefore := c.vertexPreimageReader(ctx, vertexItemKeys(items))
	if ifAbsent {
		_, _, err := c.putVerticesIfAbsentChecked(items, ts, true, nil, outcomes, readBefore, admission)
		return outcomes, err
	}
	_, err := c.putVerticesWithExpirationHLC(items, ts, checkedVertexPutHLC, outcomes, readBefore, admission, nil)
	return outcomes, err
}

// ApplyVertexPutsFromCommittedCut applies already sequenced peer effects
// using the active Tarp projection and the existing replica admission and
// search behavior. It requires the same clean write cut as a local Put.
func (c *GraphCache[S, T]) ApplyVertexPutsFromCommittedCut(ctx context.Context, items []VertexItem[S, T], ts hlc.Timestamp) ([]PutOutcome, error) {
	outcomes := make([]PutOutcome, len(items))
	_, err := c.putVerticesWithExpirationHLC(items, ts, replicatedVertexPutHLC, outcomes, c.vertexPreimageReader(ctx, vertexItemKeys(items)), nil, nil)
	return outcomes, err
}

// DeleteVerticesFromCommittedCut plans exact HLC deletes on a clean Tarp
// cut. Replicated effects bypass local admission limits as on the RAM path.
func (c *GraphCache[S, T]) DeleteVerticesFromCommittedCut(ctx context.Context, keys []S, ts hlc.Timestamp, expiration time.Time, local bool) (DeleteOutcomes, error) {
	_, outcomes, err := c.deleteVerticesHLC(keys, ts, expiration, local, false, true, c.vertexPreimageReader(ctx, keys))
	return outcomes, err
}

func (c *GraphCache[S, T]) vertexPreimageReader(ctx context.Context, keys []S) vertexPreimageReader[S] {
	return func() (map[S]storedVertexBefore, error) {
		if c.storage == nil {
			return nil, errors.New("graphcache: committed Vertex planning requires bound storage")
		}
		before, err := c.storedVertexPreimagesLocked(ctx, keys)
		if err != nil {
			return nil, err
		}
		for key, row := range before {
			if c.hasStoredVertexClockLocked(key, row) {
				row.coldClocked = true
				before[key] = row
			}
		}
		return before, nil
	}
}

type storedVertexBefore struct {
	meta           graphstore.VertexMetadata
	present        bool
	omitted        bool // A checked Vertex is present with no resident descriptor.
	connected      *storedConnectedVertexPreimage
	receiptHeader  *graphstore.VertexHeader
	physicalDegree *graphstore.TopologyDegree // Selected physical incidence, including zero.

	// A pinned preimage may refer to a counted cold clock without requiring
	// a resident watermark entry.
	ownerWritable bool
	coldClocked   bool
	barrier       graphstore.Floor
	tombstone     graphstore.Floor
}

func (b storedVertexBefore) physicalOnly() storedVertexBefore {
	b.omitted = false
	b.connected = nil
	b.receiptHeader = nil
	b.physicalDegree = nil
	return b
}

func (b storedVertexBefore) matchesMetadata(meta graphstore.VertexMetadata, present bool) bool {
	return b.present == present && (!present || b.meta.HLC == meta.HLC && b.meta.Expiration.Equal(meta.Expiration))
}

func (b storedVertexBefore) causalState() causalState {
	return causalState{watermark: b.meta.HLC, barrier: b.barrier.HLC, tombstone: tombstoneEntry{ts: b.tombstone.HLC, expiration: b.tombstone.Expiration}}
}

func (b storedVertexBefore) lifetime(now time.Time) lifetimeBefore {
	return lifetimeBefore{expiration: b.meta.Expiration, live: b.present && cache.IsLiveAt(b.meta.Expiration, now)}
}

func (b storedVertexBefore) hasFloors() bool {
	return b.barrier.HLC != (hlc.Timestamp{}) || b.tombstone.HLC != (hlc.Timestamp{})
}

// A connected omitted slot carries only its physical proof through the
// stage. Mixed Add also retains incidence from before either family applies.
type storedConnectedVertexPreimage struct {
	payload storedVertexPayloadIdentity
	degree  graphstore.TopologyDegree
}

// An elapsed Vertex or tombstone still owns its causal slot until its
// physical record is reclaimed.
func (b storedVertexBefore) hasRetainedCausalState() bool {
	return b.meta.HLC != (hlc.Timestamp{}) || b.hasFloors()
}

func (c *GraphCache[S, T]) hasStoredVertexClockLocked(key S, row storedVertexBefore) bool {
	if !row.present || row.meta.HLC == (hlc.Timestamp{}) {
		return false
	}
	_, expiry, present, cold := c.vertices.PeekResident(key)
	return present && cold && expiry.Equal(row.meta.Expiration)
}

// An application can consume the prior clock only once. Later slots for the
// same key use the preceding applied state.
func takeStoredVertexClock[S comparable](before map[S]storedVertexBefore, key S) bool {
	if state := before[key]; state.coldClocked {
		state.coldClocked = false
		before[key] = state
		return true
	}
	return false
}

type storedVertexCut struct {
	generation uint64
	revision   uint64
	lineage    uint64
}

func vertexCutOf(view *graphstore.ReadView) storedVertexCut {
	return storedVertexCut{generation: view.Generation, revision: view.Revision, lineage: view.Lineage()}
}

// Read only the touched Vertex metadata and floors from one committed cut.
// The caller holds the graph lock and the serving publisher serializes
// durable graph changes. Search preparation may release the graph lock and
// then retry against a new cut.
func (c *GraphCache[S, T]) storedVertexPreimagesLocked(ctx context.Context, keys []S) (map[S]storedVertexBefore, error) {
	return c.storedVertexPreimagesWithCutLocked(ctx, keys, nil, false, vertexOmissionIsolated)
}

func (c *GraphCache[S, T]) storedVertexPreimagesWithCutLocked(ctx context.Context, keys []S, cut *storedVertexCut, checkOmitted bool, scope vertexOmissionScope) (map[S]storedVertexBefore, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c.storage == nil || len(keys) == 0 {
		return nil, nil
	}
	if err := c.StorageError(); err != nil {
		return nil, err
	}
	if scope == vertexOmissionReceiptTopology {
		// Keep the protected ownership census stable from pin acquisition
		// through the affected endpoint preimage checks.
		incidence := &c.storage.pendingProtectedIncidence
		incidence.mu.RLock()
		defer incidence.mu.RUnlock()
	}
	var before map[S]storedVertexBefore
	err := c.storage.db.WithReadView(func(view *graphstore.ReadView) error {
		if cut != nil {
			*cut = vertexCutOf(view)
		}
		var err error
		if checkOmitted {
			before, err = c.exactVertexPreimagesWithOmissionLocked(ctx, view, keys, scope, nil)
			if before == nil && err == nil {
				err = ErrStoredVertexPutPreimage
			}
		} else {
			before, err = c.readStoredVertexPreimagesOnCutLocked(ctx, view, keys, false, vertexOmissionIsolated, nil)
		}
		return err
	})
	if errors.Is(err, ErrStoredVertexPutPreimage) || errors.Is(err, ErrStoredVertexAbsencePending) {
		return nil, err
	}
	if err != nil && err != ctx.Err() {
		return nil, c.storage.fence(err)
	}
	return before, ctx.Err()
}

func (c *GraphCache[S, T]) readStoredVertexPreimagesOnCutLocked(ctx context.Context, view *graphstore.ReadView, keys []S, checkOmitted bool, scope vertexOmissionScope, charge func(uint64) error) (map[S]storedVertexBefore, error) {
	before := make(map[S]storedVertexBefore, len(keys))
	for _, key := range keys {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if _, ok := before[key]; ok {
			continue
		}
		entry, err := c.storage.readStoredVertexBefore(view.Snapshot, view.Generation, key)
		if err != nil {
			return nil, err
		}
		if checkOmitted {
			missing := c.appliedVertexSlotLocked(key).kind == appliedVertexMissing
			switch {
			case scope == vertexOmissionReceiptTopology:
				entry, err = c.readReceiptTopologyVertexPreimageLocked(ctx, view, key, entry, missing)
			case missing && scope == vertexOmissionPermanentConnected &&
				(c.readsCommittedEndpointIncidenceLocked() || entry.present && !entry.meta.Expiration.IsZero() && c.usesSettledUnprojectedEdgeHeadersLocked()):
				entry, err = c.readNativeOmittedVertexPreimageLocked(ctx, view, key, entry)
			case missing:
				entry, err = c.readOmittedVertexPreimageLocked(ctx, view, key, entry, scope, charge)
			}
		}
		if err != nil {
			return nil, err
		}
		if _, edited := c.vertexTombstoneEdits[key]; c.readsSettledVertexTombstones() && !edited &&
			!c.matchesSettledVertexTombstoneLocked(key, entry.tombstone) {
			return nil, graphstore.ErrInvalidRow
		}
		before[key] = entry
	}
	return before, nil
}

func (c *GraphCache[S, T]) exactVertexPreimagesWithOmissionLocked(ctx context.Context, view *graphstore.ReadView, keys []S, scope vertexOmissionScope, charge func(uint64) error) (map[S]storedVertexBefore, error) {
	before, err := c.readStoredVertexPreimagesOnCutLocked(ctx, view, keys, c.storage.omitsPermanentIsolatedVertices, scope, charge)
	if err != nil {
		return nil, err
	}
	if c.hasPendingVertexAbsencesLocked() {
		// Exact absence ownership takes precedence over an unrelated warm
		// postimage, regardless of preimage map iteration order.
		for _, key := range keys {
			if c.pendingVertexAbsenceLocked(key) != nil {
				return nil, ErrStoredVertexAbsencePending
			}
		}
	}
	for key, row := range before {
		slot := c.appliedVertexSlotLocked(key)
		if _, barrierEdited := c.vertexBarrierEdits[key]; barrierEdited {
			return nil, nil
		}
		if _, tombstoneEdited := c.vertexTombstoneEdits[key]; tombstoneEdited ||
			slot.kind == appliedVertexWarm ||
			row.present != (slot.kind == appliedVertexCold || row.omitted) ||
			slot.kind == appliedVertexCold && !row.meta.Expiration.Equal(slot.expiration) {
			return nil, nil
		}
	}
	return before, nil
}

func (s *storageResidency[S, T]) readStoredVertexBefore(snap *tarp.Snapshot, gen uint64, key S) (storedVertexBefore, error) {
	meta, present, err := s.rows.GetVertexMetadata(snap, gen, key)
	if err != nil {
		return storedVertexBefore{}, err
	}
	return s.readVertexFloors(snap, gen, key, storedVertexBefore{meta: meta, present: present})
}

func (s *storageResidency[S, T]) readVertexFloors(snap *tarp.Snapshot, gen uint64, key S, before storedVertexBefore) (storedVertexBefore, error) {
	barrier, _, err := s.rows.GetFloor(snap, gen, graphstore.FloorKey[S]{Kind: graphstore.VertexBarrier, Key: key})
	if err != nil {
		return storedVertexBefore{}, err
	}
	tombstone, _, err := s.rows.GetFloor(snap, gen, graphstore.FloorKey[S]{Kind: graphstore.VertexTombstone, Key: key})
	if err != nil {
		return storedVertexBefore{}, err
	}
	before.barrier, before.tombstone = barrier, tombstone
	return before, nil
}

func (c *GraphCache[S, T]) vertexLifetimeReaderLocked(before map[S]storedVertexBefore, now time.Time) func(S) lifetimeBefore {
	if before != nil {
		return func(key S) lifetimeBefore { return before[key].lifetime(now) }
	}
	return func(key S) lifetimeBefore {
		_, expiration, present, _ := c.vertices.PeekResident(key)
		return lifetimeBefore{expiration: expiration, live: present && cache.IsLiveAt(expiration, now)}
	}
}

func (c *GraphCache[S, T]) vertexStateAtCut(key S, before map[S]storedVertexBefore) causalState {
	if before != nil {
		return before[key].causalState()
	}
	return c.vertexCausalStateLocked(key)
}

type vertexOmissionScope uint8

const (
	vertexOmissionIsolated vertexOmissionScope = iota
	vertexOmissionPermanentConnected
	vertexOmissionConnected
	vertexOmissionReceiptMixed
	vertexOmissionReceiptTopology
)

func (c *GraphCache[S, T]) isGraphOnlyPermanentConnectedVertexLocked(key S, expiration time.Time) bool {
	return c.storage.topologyRequired && !c.storage.receiptVertexHeaders &&
		expiration.IsZero() && !c.isolatedVertexLocked(key)
}

// Detached Reset can leave an applied incidence change outside the active
// projection. GraphOnly checks settled Contribution retirements per endpoint.
func (c *GraphCache[S, T]) canProveCleanConnectedVertexLocked() bool {
	return c.storage.topologyRequired && !c.storage.hasDetachedReset.Load() &&
		(c.storage.omitsFiniteIsolatedVertices || len(c.storage.contributionEdgeRetirements) == 0)
}

type stagedVertexPreimageView uint8

const (
	vertexPreimageCommitted stagedVertexPreimageView = iota
	vertexPreimageExactCommitted
	vertexPreimageExactConnected
	vertexPreimageExactPermanentConnected
	vertexPreimageExactReceipt
	vertexPreimageApplied
)

func (v stagedVertexPreimageView) exactCommitted() bool {
	return v == vertexPreimageExactCommitted || v == vertexPreimageExactConnected ||
		v == vertexPreimageExactPermanentConnected || v == vertexPreimageExactReceipt
}

func (v stagedVertexPreimageView) receiptTopology() bool {
	return v == vertexPreimageExactConnected || v == vertexPreimageExactReceipt
}

// vertexStagePreimagesLocked checks omitted descriptors only for a publisher
// that owns the exact committed view. The applied view can have pending WALs.
func (c *GraphCache[S, T]) vertexStagePreimagesLocked(ctx context.Context, keys []S, view stagedVertexPreimageView, cut *storedVertexCut) (map[S]storedVertexBefore, error) {
	sparse := c.storage != nil && c.storage.omitsPermanentIsolatedVertices
	if sparse && (!view.exactCommitted() || !c.supportsStagedVertexTerminalLocked()) {
		return nil, ErrStoredVertexPutPreimage
	}
	if sparse {
		for _, key := range keys {
			if c.pendingVertexAbsenceLocked(key) != nil {
				return nil, ErrStoredVertexAbsencePending
			}
		}
	}
	if view == vertexPreimageApplied {
		return c.appliedVertexPreimagesLocked(ctx, keys)
	}
	scope := vertexOmissionIsolated
	switch view {
	case vertexPreimageExactConnected:
		scope = vertexOmissionConnected
	case vertexPreimageExactPermanentConnected:
		scope = vertexOmissionPermanentConnected
	}
	if view.receiptTopology() && c.usesSettledUnprojectedEdgeHeadersLocked() {
		scope = vertexOmissionReceiptTopology
	}
	return c.storedVertexPreimagesWithCutLocked(ctx, keys, cut, sparse, scope)
}

func (s *storageResidency[S, T]) readColdVertexMetadata(cut *graphstore.ReadView, key S, expiration time.Time) (graphstore.VertexMetadata, error) {
	meta, exists, err := s.rows.GetVertexMetadata(cut.Snapshot, cut.Generation, key)
	if err != nil {
		return graphstore.VertexMetadata{}, s.fence(err)
	}
	if !exists || !meta.Expiration.Equal(expiration) {
		return graphstore.VertexMetadata{}, s.fence(graphstore.ErrInvalidRow)
	}
	return meta, nil
}

// coldVertexClocksLocked reads clocks for slots about to become warm without
// a Vertex HLC of their own. An endpoint sample excludes live endpoints,
// which the implicit write leaves in place. Warm and absent slots need no pin.
func (c *GraphCache[S, T]) coldVertexClocksLocked(keys []S, endpointAt *time.Time) (_ map[S]hlc.Timestamp, err error) {
	if c.storage == nil {
		return nil, nil
	}
	var cut *graphstore.ReadView
	defer func() {
		if cut != nil {
			if closeErr := cut.Close(); closeErr != nil {
				err = errors.Join(err, c.storage.fence(closeErr))
			}
		}
	}()
	var clocks map[S]hlc.Timestamp
	for _, key := range keys {
		if _, found := clocks[key]; found {
			continue
		}
		_, expiration, _, cold := c.vertices.PeekResident(key)
		if !cold || endpointAt != nil && cache.IsLiveAt(expiration, *endpointAt) {
			continue
		}
		if cut == nil {
			if err := c.StorageError(); err != nil {
				return nil, err
			}
			cut, err = c.storage.read()
			if err != nil {
				return nil, c.storage.fence(err)
			}
			clocks = make(map[S]hlc.Timestamp)
		}
		metadata, err := c.storage.readColdVertexMetadata(cut, key, expiration)
		if err != nil {
			return nil, err
		}
		clocks[key] = metadata.HLC
	}
	return clocks, nil
}

func (c *GraphCache[S, T]) retainColdVertexClocksLocked(clocks map[S]hlc.Timestamp) {
	for key, stamp := range clocks {
		c.retainColdVertexClockLocked(key, stamp)
	}
}

func (c *GraphCache[S, T]) retainColdVertexClockLocked(key S, stamp hlc.Timestamp) {
	if stamp != (hlc.Timestamp{}) {
		// The pin proved an identity already included in causal accounting.
		c.recordVertexHLCWithKnownClockLocked(key, stamp, true)
	}
}

// StoredVertexPutWitness identifies the exact applied payload of a pending
// WAL owner. A missing witness permits only a clean durable preimage.
type StoredVertexPutWitness[T any] struct {
	Stamp      hlc.Timestamp
	Expiration time.Time
	Matches    func(T) bool
}

// ErrStoredVertexPutPreimage reports that a live peer batch needs WAL owner
// repair before its applied preimages can be proved. No item was applied.
var ErrStoredVertexPutPreimage = errors.New("graphcache: unproved stored Vertex Put preimage")

// ApplyStoredReplicatedVertexPuts certifies a live peer batch or an explicit
// singleton permanent barrier against one committed lineage and its applied
// WAL owners. The serving publisher serializes graph writes while the effects
// await WAL append. The final indexes contain one accepted effect per key.
func (c *GraphCache[S, T]) ApplyStoredReplicatedVertexPuts(ctx context.Context, items []VertexItem[S, T], stamp hlc.Timestamp, lineage uint64, owners map[S]StoredVertexPutWitness[T]) ([]PutOutcome, []int, error) {
	outcomes := make([]PutOutcome, len(items))
	mode := replicatedLiveVertexPutHLC
	if len(items) == 1 && items[0].CausalBarrier {
		mode = replicatedVertexPutHLC
	}
	readBefore := c.ownedStoredVertexPreimages(ctx, vertexItemKeys(items), stamp, lineage, owners)
	var final []int
	_, err := c.putVerticesWithExpirationHLC(items, stamp, mode, outcomes, readBefore, nil, func(indexes []int, before map[S]storedVertexBefore) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		for _, i := range indexes {
			if !before[items[i].Key].ownerWritable {
				return ErrStoredVertexPutPreimage
			}
		}
		final = indexes
		return nil
	})
	return outcomes, final, err
}

// VertexPutsSupersededByAppliedFloors checks stable no-ops on one applied cut.
// A tombstone's deadline may pass before application, so only the applied
// Vertex watermark or the permanent barrier can prove this classification.
func (c *GraphCache[S, T]) VertexPutsSupersededByAppliedFloors(ctx context.Context, keys []S, stamp hlc.Timestamp) (bool, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	before, err := c.appliedVertexPreimagesLocked(ctx, keys)
	if err != nil {
		return false, err
	}
	for _, key := range keys {
		state := c.vertexStateAtCut(key, before)
		if !stamp.Less(state.watermark) && !stamp.Less(state.barrier) {
			return false, nil
		}
	}
	return true, nil
}

// ApplyVertexPutsFromAppliedCut uses the exact currently applied Vertex
// effects while an unrelated WAL owner remains pending.
func (c *GraphCache[S, T]) ApplyVertexPutsFromAppliedCut(ctx context.Context, items []VertexItem[S, T], stamp hlc.Timestamp) ([]PutOutcome, error) {
	keys := vertexItemKeys(items)
	outcomes := make([]PutOutcome, len(items))
	read := func() (map[S]storedVertexBefore, error) {
		return c.appliedVertexPreimagesLocked(ctx, keys)
	}
	_, err := c.putVerticesWithExpirationHLC(items, stamp, replicatedVertexPutHLC, outcomes, read, nil, nil)
	return outcomes, err
}

// DeleteVerticesFromAppliedCut is the corresponding exact Delete path.
func (c *GraphCache[S, T]) DeleteVerticesFromAppliedCut(ctx context.Context, keys []S, stamp hlc.Timestamp, expiration time.Time, local bool) (DeleteOutcomes, error) {
	read := func() (map[S]storedVertexBefore, error) {
		return c.appliedVertexPreimagesLocked(ctx, keys)
	}
	_, outcomes, err := c.deleteVerticesHLC(keys, stamp, expiration, local, false, true, read)
	return outcomes, err
}

// ApplyStoredReplicatedVertexDeletes plans an exact peer Delete on a durable
// cut overlaid with the witnessed postimages of older pending Put owners.
// The serving publisher serializes this call with owner repair and excludes
// other graph-changing effects on the request keys.
func (c *GraphCache[S, T]) ApplyStoredReplicatedVertexDeletes(ctx context.Context, keys []S, stamp hlc.Timestamp, expiration time.Time, lineage uint64, owners map[S]StoredVertexPutWitness[T]) (DeleteOutcomes, error) {
	return c.applyStoredVertexDeletes(ctx, keys, stamp, expiration, lineage, owners, false)
}

// ApplyStoredLocalVertexDeletes admits exact local Delete effects when the
// serving owner has proved that other pending effects cannot edit their
// Vertex rows. Local causal capacity limits still apply.
func (c *GraphCache[S, T]) ApplyStoredLocalVertexDeletes(ctx context.Context, keys []S, stamp hlc.Timestamp, expiration time.Time, lineage uint64) (DeleteOutcomes, error) {
	return c.applyStoredVertexDeletes(ctx, keys, stamp, expiration, lineage, nil, true)
}

func (c *GraphCache[S, T]) applyStoredVertexDeletes(ctx context.Context, keys []S, stamp hlc.Timestamp, expiration time.Time, lineage uint64, owners map[S]StoredVertexPutWitness[T], strict bool) (DeleteOutcomes, error) {
	readOwned := c.ownedStoredVertexPreimages(ctx, keys, stamp, lineage, owners)
	readBefore := func() (map[S]storedVertexBefore, error) {
		before, err := readOwned()
		if err != nil {
			return nil, err
		}
		for _, key := range keys {
			if !before[key].ownerWritable {
				return nil, ErrStoredVertexPutPreimage
			}
		}
		return before, nil
	}
	_, outcomes, err := c.deleteVerticesHLC(keys, stamp, expiration, strict, false, true, readBefore)
	return outcomes, err
}

func (c *GraphCache[S, T]) ownedStoredVertexPreimages(ctx context.Context, keys []S, stamp hlc.Timestamp, lineage uint64, owners map[S]StoredVertexPutWitness[T]) vertexPreimageReader[S] {
	return func() (map[S]storedVertexBefore, error) {
		preimages := make(map[S]storedVertexBefore, len(keys))
		err := c.withStoredVertexPreimageCut(ctx, lineage, func(view *graphstore.ReadView) error {
			for _, key := range keys {
				if err := ctx.Err(); err != nil {
					return err
				}
				if _, seen := preimages[key]; seen {
					continue
				}
				before, err := c.appliedStoredVertexBeforeLocked(view, key, stamp, owners[key])
				if err != nil {
					return err
				}
				preimages[key] = before
			}
			return ctx.Err()
		})
		return preimages, err
	}
}

func (c *GraphCache[S, T]) withStoredVertexPreimageCut(ctx context.Context, lineage uint64, read func(*graphstore.ReadView) error) (err error) {
	if c.storage == nil || lineage == 0 {
		return ErrStoredVertexPutPreimage
	}
	if err := c.StorageError(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	view, err := c.storage.read()
	if err != nil {
		return c.storage.fence(err)
	}
	defer func() {
		if closeErr := view.Close(); closeErr != nil {
			err = errors.Join(err, c.storage.fence(closeErr))
		}
	}()
	if view.Lineage() != lineage {
		return ErrStoredVertexPutPreimage
	}
	return read(view)
}

// The same applied preimage decides supersession and whether an accepted
// effect can use its own row writer. A superseded slot needs no writer.
func (c *GraphCache[S, T]) appliedStoredVertexBeforeLocked(view *graphstore.ReadView, key S, stamp hlc.Timestamp, owner StoredVertexPutWitness[T]) (storedVertexBefore, error) {
	committed, err := c.storage.readStoredVertexBefore(view.Snapshot, view.Generation, key)
	if err != nil {
		return storedVertexBefore{}, c.storage.fence(err)
	}
	slot := c.appliedVertexSlotLocked(key)
	before, err := c.appliedVertexBeforeLocked(view, key, slot, &committed)
	if err != nil {
		return storedVertexBefore{}, err
	}
	// A different WAL cannot write a Vertex while the floor-free owner
	// holds its applied absence, even when the committed key is also absent.
	if slot.kind == appliedVertexOwnedAbsence || committed.hasFloors() ||
		(committed.present && !committed.meta.HLC.Less(stamp)) || before.hasFloors() {
		return before, nil
	}
	if slot.kind == appliedVertexCold || (!before.present && !committed.present && before.meta.HLC == (hlc.Timestamp{})) {
		before.ownerWritable = true
	} else if owner.Matches != nil && owner.Stamp.Less(stamp) && !owner.Stamp.Less(committed.meta.HLC) {
		before.ownerWritable = c.matchesStoredLiveVertexPutLocked(key, owner.Stamp, owner.Expiration, owner.Matches)
	}
	return before, nil
}

// OwnStoredLiveVertexPuts binds the final Graph-applied value for each key
// to one committed floor-free lineage after a definite rejection. Exact
// accepted deadlines may already have elapsed. The publisher serializes
// Graph writes while the batch takes ownership of its immutable WAL values.
func (c *GraphCache[S, T]) OwnStoredLiveVertexPuts(ctx context.Context, items []VertexItem[S, T], stamp hlc.Timestamp, equal func(T, T) bool) (uint64, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(items) == 0 {
		return 0, false, nil
	}
	for _, item := range items {
		if !c.matchesStoredLiveVertexPutLocked(item.Key, stamp, item.Expiration, func(value T) bool {
			return equal(item.Value, value)
		}) {
			return 0, false, nil
		}
	}
	if err := ctx.Err(); err != nil {
		return 0, false, err
	}
	view, err := c.storage.read()
	if err != nil {
		return 0, false, c.storage.fence(err)
	}
	eligible := true
	var readErr error
	for _, item := range items {
		var before storedVertexBefore
		before, readErr = c.storage.readStoredVertexBefore(view.Snapshot, view.Generation, item.Key)
		if readErr != nil || ctx.Err() != nil {
			break
		}
		if before.hasFloors() || before.present && !before.meta.HLC.Less(stamp) {
			eligible = false
			break
		}
	}
	if err := errors.Join(readErr, view.Close()); err != nil {
		return 0, false, c.storage.fence(err)
	}
	if err := ctx.Err(); err != nil {
		return 0, false, err
	}
	if !eligible {
		return 0, false, nil
	}
	for _, item := range items {
		c.vertices.PutWithExpiration(item.Key, item.Value, item.Expiration)
	}
	return view.Lineage(), true, nil
}

// StorageLiveVertexPutPublished releases the value only if the caller's
// exact committed postimage still owns the applied Vertex. It reports which
// keys the service can settle after the floor acknowledgements.
func (c *GraphCache[S, T]) StorageLiveVertexPutPublished(key S, stamp hlc.Timestamp, expiration time.Time, matches func(T) bool) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.matchesStoredLiveVertexPutLocked(key, stamp, expiration, matches) {
		return false
	}
	c.releasePublishedVerticesLocked([]S{key})
	return true
}

func (c *GraphCache[S, T]) matchesStoredLiveVertexPutLocked(key S, stamp hlc.Timestamp, expiration time.Time, matches func(T) bool) bool {
	if c.storage == nil || stamp == (hlc.Timestamp{}) || c.vertexHLC[key] != stamp || c.vertexHasFloorsLocked(key) {
		return false
	}
	value, expiry, present, cold := c.vertices.PeekResident(key)
	return present && !cold && expiry.Equal(expiration) && matches(value)
}
