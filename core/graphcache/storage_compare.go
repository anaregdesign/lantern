package graphcache

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"iter"
	"math"
	"time"

	"github.com/anaregdesign/lantern/core/graph"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
)

// MatchesStorageGeneration verifies the complete retained graph against a
// pinned cut before retrying a failed Snapshot. A deadline can pass while the
// attempt is faulted; elapsed rows still participate until GC has committed
// their removal. This check never compacts, hydrates or changes the graph.
func (c *GraphCache[S, T]) MatchesStorageGeneration(ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView) (bool, error) {
	return c.matchesStorageGeneration(ctx, rows, view, false, nil, nil, nil)
}

// MatchesCleanStorageGeneration verifies a clean applied view for direct
// Snapshot staging. The ordered Edge proof uses constant Source workspace
// regardless of the largest retained bucket.
func (c *GraphCache[S, T]) MatchesCleanStorageGeneration(ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView) (bool, error) {
	return c.matchesStorageGeneration(ctx, rows, view, true, nil, nil, nil)
}

type coldSnapshotProjection struct {
	vertices bool
	topology *snapshotEdgePartition
}

type snapshotEdgePartition struct {
	lineage     uint64
	projected   int
	unprojected int
}

func (c *GraphCache[S, T]) supportsUnprojectedEdgeSnapshotLocked() bool {
	store := c.storage
	return c.usesSettledUnprojectedEdgeHeadersLocked() && c.searchIndex == nil && c.hasReusableVertexStorageLocked() &&
		!store.hasDetachedReset.Load() && !c.hasPendingVertexAbsencesLocked() &&
		len(store.pendingEdgeFloors) == 0 && len(store.pendingEdgeTopology.edits) == 0 &&
		len(store.pendingExistingEdgeAppends) == 0 && len(store.pendingContributionDeletes) == 0 &&
		len(store.contributionEdgeRetirements) == 0
}

func (c *GraphCache[S, T]) cleanUnprojectedEdgeSnapshotLocked() bool {
	return c.supportsUnprojectedEdgeSnapshotLocked() && c.storage.pendingProtectedIncidence.coveredBySnapshot(nil)
}

func (c *GraphCache[S, T]) matchesStorageGeneration(ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView,
	clean bool, adds map[EdgeContributionKey[S]]StoredEdgeAddSnapshotSource[S, T], reuse *coveredSnapshotAddReuse[S, T],
	coldProjection *coldSnapshotProjection,
) (bool, error) {
	if coldProjection != nil {
		*coldProjection = coldSnapshotProjection{}
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if view == nil || rows == nil {
		return false, errors.New("graphcache: missing storage comparison cut")
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.publicationGate != nil {
		c.publicationGate.Lock()
		defer c.publicationGate.Unlock()
	}
	if err := c.StorageError(); err != nil {
		return false, err
	}
	if clean && (c.storage == nil || view.Database() != c.storage.db) {
		return false, nil
	}
	// A stale pin remains readable, but it cannot certify the current
	// descriptor projection or its applied witnesses.
	if c.storage != nil && (view.Database() != c.storage.db || view.Revision != c.storage.db.CommittedRevision()) {
		return false, nil
	}
	if c.hasPendingVertexAbsencesLocked() {
		return false, nil
	}
	if c.storage != nil && c.storage.hasDetachedReset.Load() {
		// An absent Edge after its Delete commits still has an applied
		// original owner to repair, even when its visible graph matches.
		return false, nil
	}
	var settledEdge *appliedEdgeFloorCut
	if c.storage != nil && !c.storage.graphSnapshotReplay {
		if len(c.storage.pendingEdgeFloors) != 0 || len(c.storage.pendingContributionDeletes) != 0 || len(c.storage.contributionEdgeRetirements) != 0 {
			return false, nil
		}
		settledEdge = c.storage.edgeFloors.Load()
	}
	replayFloors := c.hasEdgeFloorReplayLocked()
	if replayFloors {
		census, err := view.EdgeFloorCensus(ctx)
		if err != nil {
			return false, err
		}
		matched, err := matchReplayEdgeFloors(ctx, rows.Recovery(view.Rows()), c.storage.edgeFloorReplay, census, time.Time{})
		if err != nil || !matched {
			return false, err
		}
	}
	if settledEdge != nil {
		witness, err := view.EdgeTombstoneWitness(ctx)
		if err != nil || witness != settledEdge.witness {
			return false, err
		}
		census, err := view.EdgeFloorCensus(ctx)
		if err != nil {
			return false, err
		}
		if census != settledEdge.census {
			return false, fmt.Errorf("%w: compared Edge census differs from the applied cut", graphstore.ErrInvalidRow)
		}
	}
	var topology *snapshotEdgePartition
	if clean && c.storage.settledEdgeHeaderLineage != 0 {
		if !c.supportsUnprojectedEdgeSnapshotLocked() ||
			c.storage.settledEdgeHeaderLineage != view.Lineage() || c.storage.unprojectedEdgeCount < 0 {
			return false, nil
		}
		stats, err := view.Rows().VerifyTopology(ctx)
		if err != nil {
			return false, err
		}
		topology = &snapshotEdgePartition{lineage: view.Lineage(), projected: c.edges.count(), unprojected: c.storage.unprojectedEdgeCount}
		if stats.Edges < uint64(topology.unprojected) || stats.Edges > uint64(topology.projected)+uint64(topology.unprojected) {
			return false, nil
		}
	}
	var addEndpoints map[S]struct{}
	if topology != nil && len(adds) != 0 {
		addEndpoints = make(map[S]struct{}, len(adds))
		for key := range adds {
			addEndpoints[key.Tail] = struct{}{}
			addEndpoints[key.Head] = struct{}{}
		}
	}
	var vertices, clocks int
	allCold := coldProjection != nil && c.hasReusableVertexStorageLocked()
	for row, err := range rows.VerifiedVertexBytes(ctx, view.Snapshot, view.Generation) {
		if err != nil {
			return false, err
		}
		value, expiry, present, cold := c.vertices.PeekResident(row.Key)
		if !present {
			if !c.storage.readsOmittedVertexSlots() {
				return false, nil
			}
			if topology != nil {
				// The verified topology owns incidence even for keys with
				// no projected Edge or dictionary reference. A repaired
				// protected Add can leave a finite endpoint unprojected.
				if !row.Vertex.Expiration.IsZero() {
					degree, err := rows.GetTopologyDegree(view.Snapshot, view.Generation, row.Key)
					if err != nil {
						return false, err
					}
					if degree != (graphstore.TopologyDegree{}) {
						// The complete topology still owns incidence for Vertices
						// that no accepted Source can touch.
						if _, affected := addEndpoints[row.Key]; affected || !c.storage.omitsPermanentConnectedVertices {
							return false, nil
						}
						err := c.checkConnectedVertexFloorsOnCutLocked(ctx, view, row.Key)
						if errors.Is(err, ErrStoredVertexPutPreimage) {
							return false, nil
						}
						if err != nil {
							return false, err
						}
					}
				}
			} else if !c.canOmitVertexDescriptorLocked(row.Key, row.Vertex.Expiration, c.storage.omitsFiniteIsolatedVertices) {
				// Source-owning pending Adds can already have changed the
				// applied incidence. Their separate reuse proof is narrower.
				if len(adds) != 0 {
					return false, nil
				}
				if err := c.checkOmittedConnectedSnapshotVertexLocked(ctx, view, row.Key, row.Vertex); err != nil {
					if errors.Is(err, graphstore.ErrGenerationChanged) {
						return false, nil
					}
					return false, err
				}
			}
			// This payload is committed and verified even without a slot.
			// Only the narrow payload replacement claim can use that fact.
			cold = true
		} else if !expiry.Equal(row.Vertex.Expiration) {
			return false, nil
		}
		// The exact active cut certifies an acknowledged cold watermark.
		// An applied warm slot must prove its own stamp and payload.
		stamp, residentClock := c.vertexHLC[row.Key]
		if (residentClock || !cold) && stamp != row.Vertex.HLC {
			return false, nil
		}
		if !cold {
			allCold = false
			if equal, err := rows.ValueMatches(value, row.Vertex.Value); !equal || err != nil {
				return false, err
			}
		}
		vertices++
		if residentClock {
			clocks++
		}
	}
	if vertices != c.vertexCountLocked() || clocks != len(c.vertexHLC) {
		return false, nil
	}

	var matched bool
	var err error
	if clean {
		matched, err = c.matchesCleanStorageEdges(ctx, rows, view, adds, reuse, topology)
	} else {
		matched, err = c.matchesStorageEdges(ctx, rows, view)
	}
	if err != nil || !matched {
		return false, err
	}

	if c.durableContributionTombstones.active {
		if err := c.checkContributionTombstoneWitness(ctx, view); err != nil {
			return false, err
		}
	}
	var floors int
	var edgeBarriers, edgeTombstones uint64
	for row, err := range rows.Floors(ctx, view.Snapshot, view.Generation) {
		if err != nil {
			return false, err
		}
		if replayFloors && (row.Key.Kind == graphstore.EdgeBarrier || row.Key.Kind == graphstore.EdgeTombstone) {
			continue
		}
		if settledEdge != nil && row.Key.Kind == graphstore.EdgeBarrier {
			edgeBarriers++
			continue
		}
		if settledEdge != nil && row.Key.Kind == graphstore.EdgeTombstone {
			edge := graphstore.EdgeKey[S]{Tail: row.Key.Tail, Head: row.Key.Head}
			if _, err := rows.ReadEdgeCausalFloors(ctx, view.Rows(), edge); err != nil {
				return false, err
			}
			edgeTombstones++
			continue
		}
		var expected tombstoneEntry
		var ok bool
		if row.Key.Kind == graphstore.ContributionTombstone && c.durableContributionTombstones.active {
			key := EdgeContributionKey[S]{row.Key.Tail, row.Key.Head, row.Key.ContribID}
			expected, ok = c.residentContributionFloorLocked(key)
			if !ok {
				expected, ok = tombstoneEntry{ts: row.Floor.HLC, expiration: row.Floor.Expiration}, true
			}
		} else {
			expected, ok = c.retainedFloor(row.Key)
		}
		if row.Key.Kind == graphstore.VertexBarrier && c.storage.readsSettledVertexBarriers() {
			barrier := row.Floor.HLC
			if stamp, edited := c.vertexBarrierEdits[row.Key.Key]; edited {
				barrier = stamp
			}
			expected, ok = tombstoneEntry{ts: barrier}, barrier != (hlc.Timestamp{})
		}
		if row.Key.Kind == graphstore.VertexTombstone && c.readsSettledVertexTombstones() {
			if edit, edited := c.vertexTombstoneEdits[row.Key.Key]; edited {
				expected, ok = edit, edit.ts != (hlc.Timestamp{})
			} else {
				expected = tombstoneEntry{ts: row.Floor.HLC, expiration: row.Floor.Expiration}
				ok = c.matchesSettledVertexTombstoneLocked(row.Key.Key, row.Floor)
			}
		}
		if !ok || expected.ts != row.Floor.HLC || !expected.expiration.Equal(row.Floor.Expiration) {
			return false, nil
		}
		floors++
	}
	wantFloors := c.vertexBarrierCount + c.vertexTombstoneCountLocked() + c.contributionTombstoneCountLocked()
	if !replayFloors {
		if settledEdge == nil {
			wantFloors += len(c.edgeCausalBarriers) + c.edgeTombstoneDeadlines.Len()
		} else if edgeBarriers != settledEdge.census.Barriers || edgeTombstones != settledEdge.census.Tombstones {
			return false, fmt.Errorf("%w: compared Edge floors differ from their confirmed census", graphstore.ErrInvalidRow)
		}
	}
	if floors != wantFloors {
		return false, nil
	}
	// Nonresident payloads belong to the active durable revision. A retired
	// generation, a superseded same-generation read cut or a different DB
	// cannot vouch for those descriptors.
	if c.storage != nil {
		if view.Database() != c.storage.db {
			return false, nil
		}
		current, err := c.storage.db.Read()
		if err != nil {
			return false, err
		}
		same := current.Generation == view.Generation && current.Revision == view.Revision
		if err := current.Close(); err != nil || !same {
			return false, err
		}
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if coldProjection != nil {
		*coldProjection = coldSnapshotProjection{vertices: allCold, topology: topology}
	}
	return true, nil
}

func (c *GraphCache[S, T]) hasReusableVertexStorageLocked() bool {
	return c.storage != nil && c.storage.expectedGeneration == 0 && !c.storage.recoveryExpired && len(c.vertexHLC) == 0
}

func (c *GraphCache[S, T]) matchesCleanStorageEdges(ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView,
	adds map[EdgeContributionKey[S]]StoredEdgeAddSnapshotSource[S, T], reuse *coveredSnapshotAddReuse[S, T], topology *snapshotEdgePartition,
) (bool, error) {
	if !c.storage.ownsEdgeReaders(c.edges) {
		return false, nil
	}
	recovery := rows.Recovery(view.Rows())
	ordered, err := recovery.HasSourceOrder()
	if err != nil || !ordered {
		return false, err
	}
	var matchedAdds, newBuckets int
	var newOwners map[EdgeKey[S]]*storedEdgeAddOwnership
	for key, add := range adds {
		if add.owner == nil || add.owner.cache != c || add.owner.storage != c.storage || view.Lineage() != add.owner.lineage {
			return false, nil
		}
		actualKey, source, _ := add.Source()
		if actualKey.Tail != key.Tail || actualKey.Head != key.Head || source.ID.ContribID != key.ContribID {
			return false, nil
		}
		if add.CreatesBucket() {
			matches, err := c.matchesSnapshotNewAddBucket(ctx, rows, view, actualKey, source, add)
			if err != nil || !matches {
				return false, err
			}
			newBuckets++
			matchedAdds++
			if topology != nil {
				if newOwners == nil {
					newOwners = make(map[EdgeKey[S]]*storedEdgeAddOwnership)
				}
				newOwners[EdgeKey[S](actualKey)] = add.owner.token
			}
		}
	}
	var edges, unprojected int
	for row, err := range recovery.Edges(ctx, time.Time{}) {
		if err != nil {
			return false, err
		}
		bucket := c.edges.bucket(row.Key.Tail, row.Key.Head)
		if bucket == nil {
			if topology == nil {
				return false, nil
			}
			unprojected++
			continue
		}
		bucket.mu.Lock()
		matches := bucket.cold && bucket.reader == nil && len(bucket.changes) == 0 &&
			bucket.lastHLC == row.Edge.HLC && bucket.lastOrdinal == row.Edge.LastOrdinal && bucket.fold.Count == row.Retained.Count &&
			(bucket.storedSummaryInvalid || matchesStoredSummary(bucket.fold, row.Retained))
		if pending, dirty := bucket.reader.(*pendingStoredEdgeReader[S, T]); dirty && len(adds) != 0 {
			matches, err = c.matchesSnapshotAddBucket(ctx, rows, view, row, bucket, pending, adds, reuse)
			matchedAdds += len(pending.sources)
		}
		bucket.mu.Unlock()
		if err != nil || !matches {
			return false, err
		}
		edges++
	}
	if topology != nil && (unprojected != topology.unprojected || edges+newBuckets != topology.projected ||
		!c.storage.pendingProtectedIncidence.coveredBySnapshot(newOwners)) {
		return false, nil
	}
	return edges+newBuckets == c.edges.count() && matchedAdds == len(adds), nil
}

// Recheck the resident overlay under the final Graph lock. Unchanged durable
// rows already belong to the exact revision checked by the whole-state gate.
func (c *GraphCache[S, T]) matchesCoveredAddProjectionLocked(
	base *ColdVertexSnapshotBase, adds map[EdgeContributionKey[S]]StoredEdgeAddSnapshotSource[S, T],
) bool {
	if !c.supportsUnprojectedEdgeSnapshotLocked() || !completeSelectedTopologyWitnesses(c.AppliedTombstoneWitnesses()) {
		return false
	}
	newOwners := make(map[EdgeKey[S]]*storedEdgeAddOwnership)
	matched := 0
	valid := true
	c.edges.rangeBuckets(func(tail, head S, bucket *weight) bool {
		bucket.mu.Lock()
		defer bucket.mu.Unlock()
		pending, ok := bucket.reader.(*pendingStoredEdgeReader[S, T])
		if !ok {
			valid = bucket.cold && bucket.reader == nil && len(bucket.changes) == 0
			return valid
		}
		key := EdgeKey[S]{Tail: tail, Head: head}
		valid = bucket.cold && pending.base != nil && pending.base.store == c.storage &&
			pending.base.key == graphstore.EdgeKey[S](key) && pending.generation == base.generation &&
			pending.lineage == base.lineage && pending.revision <= base.revision &&
			pending.reset == nil && !pending.resetPending && !pending.pruneExpired && pending.expiryOwner == nil &&
			pending.ordinaryEdit == nil && pending.created == pending.sharedHeader &&
			bucket.lastHLC == pending.header.HLC && bucket.lastOrdinal == pending.header.LastOrdinal &&
			len(pending.sources) != 0 && len(pending.sources) == len(bucket.changes) &&
			(!pending.created || len(pending.sources) == 1)
		if !valid {
			return false
		}
		for index, edit := range pending.sources {
			if index != 0 {
				prev := pending.sources[index-1]
				if edit.Source.HLC.Less(prev.Source.HLC) ||
					(edit.Source.HLC == prev.Source.HLC && bytes.Compare(prev.ID.ContribID[:], edit.ID.ContribID[:]) >= 0) {
					valid = false
					return false
				}
			}
			add, found := adds[EdgeContributionKey[S]{Tail: tail, Head: head, ContribID: edit.ID.ContribID}]
			if !found || add.owner.cache != c || add.owner.storage != c.storage || add.CreatesBucket() != pending.created ||
				!add.MatchesHeader(pending.header) || !add.matchesPendingEdit(bucket, edit) {
				valid = false
				return false
			}
			if pending.created {
				newOwners[key] = add.owner.token
			}
			matched++
		}
		return true
	})
	return valid && matched == len(adds) && c.storage.pendingProtectedIncidence.coveredBySnapshot(newOwners)
}

// A new bucket accounts for one resident Edge absent from the active cut.
// Require its sole overlay Source and an empty physical and causal preimage.
func (c *GraphCache[S, T]) matchesSnapshotNewAddBucket(ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView,
	key graphstore.EdgeKey[S], source graphstore.SourceEntry, add StoredEdgeAddSnapshotSource[S, T],
) (bool, error) {
	bucket := c.edges.bucket(key.Tail, key.Head)
	if bucket == nil {
		return false, nil
	}
	bucket.mu.Lock()
	defer bucket.mu.Unlock()
	pending, ok := bucket.reader.(*pendingStoredEdgeReader[S, T])
	if !ok || !bucket.cold || pending.base == nil || pending.base.store != c.storage || pending.base.key != key ||
		pending.generation != view.Generation || pending.lineage != view.Lineage() || pending.revision > view.Revision ||
		pending.reset != nil || pending.resetPending || pending.pruneExpired || pending.expiryOwner != nil ||
		!pending.created || !pending.sharedHeader || !add.MatchesHeader(pending.header) ||
		bucket.lastHLC != pending.header.HLC || bucket.lastOrdinal != pending.header.LastOrdinal ||
		len(pending.sources) != 1 || len(bucket.changes) != 1 || !add.matchesPendingEdit(bucket, pending.sources[0]) {
		return false, nil
	}
	var expected graph.EdgeSummary
	expected.AddSource(source.Source.Weight, source.Source.Expiration, true)
	if bucket.storedSummaryInvalid || bucket.fold.Count != expected.Count || !matchesStoredSummary(bucket.fold, expected) {
		return false, nil
	}
	for _, endpoint := range [...]S{key.Tail, key.Head} {
		meta, found, err := rows.GetVertexMetadata(view.Snapshot, view.Generation, endpoint)
		if err != nil || !found || !meta.Expiration.IsZero() {
			return false, err
		}
	}
	floor := graphstore.FloorKey[S]{Tail: key.Tail, Head: key.Head}
	for _, kind := range [...]graphstore.FloorKind{graphstore.EdgeBarrier, graphstore.EdgeTombstone, graphstore.ContributionTombstone} {
		floor.Kind = kind
		if kind == graphstore.ContributionTombstone {
			floor.ContribID = source.ID.ContribID
		}
		if _, found, err := rows.GetFloor(view.Snapshot, view.Generation, floor); err != nil || found {
			return false, err
		}
	}
	err := rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, key)
	return err == nil, err
}

// The caller holds the bucket and graph locks. A trailing ordered suffix on
// a permanent bucket lets the retained fold reuse the verified summary.
// Snapshot staging evaluates Source liveness separately at its frozen time.
func (c *GraphCache[S, T]) matchesSnapshotAddBucket(ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView,
	row graphstore.EdgeRecoverySummary[S], bucket *weight, pending *pendingStoredEdgeReader[S, T],
	adds map[EdgeContributionKey[S]]StoredEdgeAddSnapshotSource[S, T], reuse *coveredSnapshotAddReuse[S, T],
) (bool, error) {
	if !bucket.cold || pending.base == nil || pending.base.store != c.storage || pending.base.key != row.Key ||
		pending.generation != view.Generation || pending.lineage != view.Lineage() || pending.revision > view.Revision ||
		pending.reset != nil || pending.resetPending || pending.pruneExpired || pending.expiryOwner != nil ||
		pending.created || pending.sharedHeader || pending.header != row.Edge ||
		bucket.lastHLC != row.Edge.HLC || bucket.lastOrdinal != row.Edge.LastOrdinal ||
		len(pending.sources) == 0 || len(pending.sources) != len(bucket.changes) ||
		row.Retained.Count == 0 || !row.Retained.Earliest.IsZero() {
		return false, nil
	}
	first := pending.sources[0]
	tail, err := rows.SourceFollowsBucket(ctx, view, row.Key, first.ID, first.Source.HLC)
	if err != nil || !tail {
		return false, err
	}
	expected := row.Retained
	for i, edit := range pending.sources {
		if i != 0 {
			prev := pending.sources[i-1]
			if edit.Source.HLC.Less(prev.Source.HLC) ||
				(edit.Source.HLC == prev.Source.HLC && bytes.Compare(prev.ID.ContribID[:], edit.ID.ContribID[:]) >= 0) {
				return false, nil
			}
		}
		add, ok := adds[EdgeContributionKey[S]{Tail: row.Key.Tail, Head: row.Key.Head, ContribID: edit.ID.ContribID}]
		if !ok || add.CreatesBucket() || !add.MatchesHeader(row.Edge) || !add.matchesPendingEdit(bucket, edit) {
			return false, nil
		}
		if _, found, err := rows.GetSource(view.Snapshot, view.Generation, row.Key, edit.ID); err != nil || found {
			return false, err
		}
		expected.AddSource(edit.Source.Weight, edit.Source.Expiration, true)
	}
	matches := bucket.fold.Count == expected.Count && (bucket.storedSummaryInvalid || matchesStoredSummary(bucket.fold, expected))
	if matches && reuse != nil && !bucket.storedSummaryInvalid &&
		math.Float32bits(bucket.fold.Weight) == math.Float32bits(expected.Weight) {
		if index, covered := reuse.byKey[row.Key]; covered {
			proof := &reuse.buckets[index]
			proof.bucket, proof.pending, proof.fold = bucket, pending, expected
		}
	}
	return matches, nil
}

func (c *GraphCache[S, T]) matchesStorageEdges(ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView) (bool, error) {
	recovery := rows.Recovery(view.Rows())
	ordered, err := recovery.HasSourceOrder()
	if err != nil {
		return false, err
	}
	if ordered {
		return c.matchesOrderedStorageEdges(ctx, rows, view, recovery)
	}
	var edges int
	var scratch []graphstore.SourceEntry
	for row, err := range rows.EdgeBuckets(ctx, view.Snapshot, view.Generation, "") {
		if err != nil {
			return false, err
		}
		bucket := c.edges.bucket(row.Key.Tail, row.Key.Head)
		if bucket == nil || !matchesStorageWeight(bucket, row, &scratch) {
			return false, nil
		}
		edges++
	}
	return edges == c.edges.count(), nil
}

// Snapshot repair can compare a warm replayed bucket, but the normal settled
// portion is covered by the checked Source stream without collecting payloads.
func (c *GraphCache[S, T]) matchesOrderedStorageEdges(ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView,
	recovery graphstore.RecoveryRows[S, T],
) (bool, error) {
	var edges int
	for row, err := range recovery.Edges(ctx, time.Time{}) {
		if err != nil {
			return false, err
		}
		bucket := c.edges.bucket(row.Key.Tail, row.Key.Head)
		if bucket == nil {
			return false, nil
		}
		matched, err := matchesOrderedStorageWeight(ctx, rows, view, bucket, row)
		if err != nil || !matched {
			return false, err
		}
		edges++
	}
	return edges == c.edges.count(), nil
}

func matchesOrderedStorageWeight[S comparable, T any](ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView,
	w *weight, row graphstore.EdgeRecoverySummary[S],
) (bool, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.lastHLC != row.Edge.HLC || w.lastOrdinal != row.Edge.LastOrdinal {
		return false, nil
	}
	if w.cold {
		if w.fold.Count != row.Retained.Count || !w.storedSummaryInvalid && !matchesStoredSummary(w.fold, row.Retained) {
			return false, nil
		}
		for id, pending := range w.changes {
			if pending.deleted {
				return false, nil
			}
			stored, found, err := rows.GetSource(view.Snapshot, view.Generation, row.Key, id)
			if err != nil || !found || !stored.Equal(pending.source) {
				return false, err
			}
		}
		return true, ctx.Err()
	}
	if len(w.values) != row.Retained.Count {
		return false, nil
	}
	// Verify each applied Original's identity and bytes before spilling its
	// fixed-width identity into an ordered run. Keep duplicate detection
	// bounded without reordering the accepted Source slice.
	if len(w.values) == 0 {
		return true, ctx.Err()
	}
	const sourceIDBytes = 24 + 8
	matches := true
	err := view.Database().WithOrderedScratchKeys(ctx, sourceIDBytes, uint64(len(w.values)),
		func(add func([]byte) error) (bool, error) {
			var identity [sourceIDBytes]byte
			for _, value := range w.values {
				if err := ctx.Err(); err != nil {
					return false, err
				}
				entry := value.sourceEntry()
				stored, found, err := rows.GetSource(view.Snapshot, view.Generation, row.Key, entry.ID)
				if err != nil {
					return false, err
				}
				if !found || !stored.Equal(entry.Source) {
					matches = false
					return false, nil
				}
				copy(identity[:24], entry.ID.ContribID[:])
				binary.BigEndian.PutUint64(identity[24:], entry.ID.Ordinal)
				if err := add(identity[:]); err != nil {
					return false, err
				}
			}
			return true, nil
		}, func(identities iter.Seq2[string, error]) error {
			var previous [sourceIDBytes]byte
			havePrevious := false
			for identity, err := range identities {
				if err != nil {
					return err
				}
				if havePrevious && identity == string(previous[:]) {
					matches = false
					return nil
				}
				copy(previous[:], identity)
				havePrevious = true
			}
			return nil
		})
	return matches && err == nil, err
}

func matchesStorageWeight[K comparable](w *weight, row graphstore.EdgeBucket[K], scratch *[]graphstore.SourceEntry) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	edge, sources := row.Edge, row.Sources
	if w.lastHLC != edge.HLC || w.lastOrdinal != edge.LastOrdinal {
		return false
	}
	want := len(sources)
	if w.cold {
		if w.fold.Count != want {
			return false
		}
		if len(w.changes) > 0 {
			matched := 0
			for _, source := range sources {
				if pending, ok := w.changes[source.ID]; ok {
					if pending.deleted || !source.Source.Equal(pending.source) {
						return false
					}
					matched++
				}
			}
			if matched != len(w.changes) {
				return false
			}
		}
		// Online reclamation can invalidate a derived summary without
		// retaining a second copy of the bucket. The outer comparison
		// also verifies that this is the active committed storage cut.
		if w.storedSummaryInvalid {
			return true
		}
		summary, folded := row.RetainedSummary(*scratch)
		*scratch = folded
		return matchesStoredSummary(w.fold, summary)
	}
	if len(w.values) != want {
		return false
	}
	// Hot rows may have been changed by the failed attempt. Their causal
	// fold order differs from their physical order, so match by source ID.
	retained := make(map[graphstore.SourceID]graphstore.Source, want)
	for _, item := range sources {
		retained[item.ID] = item.Source
	}
	for _, v := range w.values {
		entry := v.sourceEntry()
		if stored, ok := retained[entry.ID]; !ok || !entry.Source.Equal(stored) {
			return false
		}
		delete(retained, entry.ID)
	}
	return len(retained) == 0
}

func matchesStoredSummary(cached, summary graph.EdgeSummary) bool {
	sameWeight := cached.Weight == summary.Weight || math.IsNaN(float64(cached.Weight)) && math.IsNaN(float64(summary.Weight))
	return sameWeight && cached.Explicit == summary.Explicit && cached.Permanent == summary.Permanent &&
		cached.Earliest.Equal(summary.Earliest) && cached.Latest.Equal(summary.Latest)
}

func (c *GraphCache[S, T]) retainedFloor(k graphstore.FloorKey[S]) (tombstoneEntry, bool) {
	edge := EdgeKey[S]{Tail: k.Tail, Head: k.Head}
	switch k.Kind {
	case graphstore.VertexBarrier:
		ts, ok := c.vertexCausalBarriers[k.Key]
		return tombstoneEntry{ts: ts}, ok
	case graphstore.EdgeBarrier:
		ts, ok := c.edgeCausalBarriers[edge]
		return tombstoneEntry{ts: ts}, ok
	case graphstore.VertexTombstone:
		v, ok := c.vertexTombstones[k.Key]
		return v, ok
	case graphstore.EdgeTombstone:
		v, ok := c.edgeTombstoneLocked(edge)
		return v, ok
	case graphstore.ContributionTombstone:
		v, ok := c.edgeContributionTombstoneLocked(EdgeContributionKey[S]{Tail: k.Tail, Head: k.Head, ContribID: k.ContribID})
		return v, ok
	}
	return tombstoneEntry{}, false
}
