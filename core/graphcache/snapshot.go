package graphcache

import (
	"context"
	"errors"
	"iter"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
)

// ErrSnapshotRequiresStoredRows reports that the exact Edge floors must be
// captured through the owner of a certified storage cut.
var ErrSnapshotRequiresStoredRows = errors.New("graphcache: Snapshot requires certified stored Edge floors")

// SnapshotVertex is one entry of GraphCache.SnapshotVertices. It carries
// the live vertex value, its expiration, and the last replication HLC the
// LWW apply path (#182) recorded for this key. HLC is the zero value when
// the vertex has never been touched by a replicated Put — that means
// "no causal floor", which is exactly what receivers feed back into
// PutVertexWithExpirationHLC.
type SnapshotVertex[S comparable, T any] struct {
	Key        S
	Value      T
	Expiration time.Time
	HLC        hlc.Timestamp
}

// SnapshotContribution mirrors a single live entry inside an edge's
// weight bucket. Snapshot deliberately preserves the per-contribution
// decomposition so that the receiver's ContribID dedup (#182) continues
// to suppress duplicates when the live tail re-delivers the same
// contribution after bootstrap.
type SnapshotContribution struct {
	Weight           float32
	Expiration       time.Time
	ContribID        ContribID
	HLC              hlc.Timestamp
	DerivedAggregate bool
}

// SnapshotEdge is one entry of GraphCache.SnapshotEdges. HLC carries the
// winning Put floor (zero when no Put has happened). A zero-ID contribution
// is the LWW Put row; non-zero-ID Add rows retain their own HLC and ContribID
// so reset filtering and replay dedup remain effective.
type SnapshotEdge[S comparable] struct {
	Tail          S
	Head          S
	HLC           hlc.Timestamp
	Contributions []SnapshotContribution
}

// GraphSnapshot is the result of GraphCache.SnapshotGraph: every live
// vertex and edge materialised under a single lock acquisition, so the two
// slices reflect one point-in-time. The type is named GraphSnapshot (not
// SnapshotGraph) so the SnapshotGraph name is free for the method.
type GraphSnapshot[S comparable, T any] struct {
	Vertices []SnapshotVertex[S, T]
	Edges    []SnapshotEdge[S]
}

// SnapshotVertexCausalBarrier / SnapshotEdgeCausalBarrier represent accepted
// HLC Put overwrites that were already expired at their final application
// sample. They carry no live value: only the identity and retained LWW floor
// needed to prevent a delayed older mutation from resurrecting it.
type SnapshotVertexCausalBarrier[S comparable] struct {
	Key S
	HLC hlc.Timestamp
}

type SnapshotEdgeCausalBarrier[S comparable] struct {
	Tail S
	Head S
	HLC  hlc.Timestamp
}

// CausalBarrierSnapshot is exported separately from GraphSnapshot because
// backup/ordinary snapshot readers consume live graph state only. Replication
// bootstrap streams these records ahead of live entries using explicit causal-
// barrier frames rather than overloading the live vertex/edge shapes.
type CausalBarrierSnapshot[S comparable] struct {
	Vertices []SnapshotVertexCausalBarrier[S]
	Edges    []SnapshotEdgeCausalBarrier[S]
}

// SnapshotVertexTombstone and SnapshotEdgeTombstone are active Delete floors.
// Expiration is the source's absolute D4 deadline, not a fresh receiver TTL.
type SnapshotVertexTombstone[S comparable] struct {
	Key        S
	HLC        hlc.Timestamp
	Expiration time.Time
}

type SnapshotEdgeTombstone[S comparable] struct {
	Tail       S
	Head       S
	HLC        hlc.Timestamp
	Expiration time.Time
}

type SnapshotEdgeContributionTombstone[S comparable] struct {
	EdgeContributionKey[S]
	HLC        hlc.Timestamp
	Expiration time.Time
}

type TombstoneSnapshot[S comparable] struct {
	Vertices          []SnapshotVertexTombstone[S]
	Edges             []SnapshotEdgeTombstone[S]
	EdgeContributions []SnapshotEdgeContributionTombstone[S]
}

// ReplicationSnapshot is one causal point-in-time image for replication
// bootstrap. Barriers, active Delete tombstones, and live state must be
// captured together: a separate barrier pass followed by a live pass can lose
// an LWW floor when TTL GC moves an expired live Put into the retained barrier
// store between the two calls.
type ReplicationSnapshot[S comparable, T any] struct {
	Barriers   CausalBarrierSnapshot[S]
	Tombstones TombstoneSnapshot[S]
	Graph      GraphSnapshot[S, T]
}

// SnapshotCausalBarriers returns an owned copy of the compatibility Put floors.
// It returns an empty result if the capture fails. Call
// SnapshotCausalBarriersContext to distinguish that outcome from an empty graph.
func (c *GraphCache[S, T]) SnapshotCausalBarriers() CausalBarrierSnapshot[S] {
	out, _ := c.SnapshotCausalBarriersContext(context.Background())
	return out
}

// SnapshotCausalBarriersContext captures retained Put floors without applying
// expiry. Stored-only Edge floors require their owning storage cut.
func (c *GraphCache[S, T]) SnapshotCausalBarriersContext(ctx context.Context) (CausalBarrierSnapshot[S], error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if err := c.checkCompatibilityEdgeCaptureLocked(ctx, false); err != nil {
		return CausalBarrierSnapshot[S]{}, err
	}
	out := c.snapshotCausalBarriersRLocked()
	if err := c.StorageError(); err != nil {
		return CausalBarrierSnapshot[S]{}, err
	}
	if err := ctx.Err(); err != nil {
		return CausalBarrierSnapshot[S]{}, err
	}
	return out, nil
}

func (c *GraphCache[S, T]) checkCompatibilityEdgeCaptureLocked(ctx context.Context, includeTombstones bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := c.StorageError(); err != nil {
		return err
	}
	if store := c.storage; store != nil {
		if store.omitsSettledEdgeBarriers || includeTombstones && store.omitsSettledEdgeTombstoneDeadlines {
			return ErrSnapshotRequiresStoredRows
		}
		if startup := store.startupEdgeFloors; startup != nil && (startup.omitBarriers || includeTombstones && startup.omitDeadlines) {
			return ErrSnapshotRequiresStoredRows
		}
	}
	return nil
}

func (c *GraphCache[S, T]) snapshotCausalBarriersRLocked() CausalBarrierSnapshot[S] {
	out := CausalBarrierSnapshot[S]{
		Vertices: make([]SnapshotVertexCausalBarrier[S], 0, c.vertexBarrierCount),
		Edges:    make([]SnapshotEdgeCausalBarrier[S], 0, len(c.edgeCausalBarriers)),
	}
	if err := c.visitVertexBarriersLocked(context.Background(), nil, func(key S, ts hlc.Timestamp) error {
		out.Vertices = append(out.Vertices, SnapshotVertexCausalBarrier[S]{Key: key, HLC: ts})
		return nil
	}); err != nil {
		return CausalBarrierSnapshot[S]{}
	}
	for key, ts := range c.edgeCausalBarriers {
		out.Edges = append(out.Edges, SnapshotEdgeCausalBarrier[S]{Tail: key.Tail, Head: key.Head, HLC: ts})
	}
	return out
}

// SnapshotReplication captures the compatibility replication image. It returns
// an empty image if capture fails. Call SnapshotReplicationContext to
// distinguish that outcome from an empty graph.
func (c *GraphCache[S, T]) SnapshotReplication() ReplicationSnapshot[S, T] {
	out, _ := c.SnapshotReplicationContext(context.Background())
	return out
}

// SnapshotReplicationContext captures retained floors and the live graph under
// one continuous write lock after migrating expired live Put floors. The migration
// closes the pre-GC window in which ordinary live snapshot helpers correctly
// filter an expired value/bucket while its HLC still resides only in live
// metadata. It deliberately does not run general TTL/dangling reclamation;
// bootstrap remains an infrequent O(N+E) operation and only causal metadata is
// moved before materialisation.
func (c *GraphCache[S, T]) SnapshotReplicationContext(ctx context.Context) (ReplicationSnapshot[S, T], error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.checkCompatibilityEdgeCaptureLocked(ctx, true); err != nil {
		return ReplicationSnapshot[S, T]{}, err
	}
	c.edges.pinWeights()
	defer c.edges.unpinWeights()
	now := time.Now()
	c.migrateExpiredVertexHLCToBarriersLocked(now, nil)
	c.migrateExpiredEdgeHLCToBarriersLocked(now)
	edges := c.snapshotEdgesModeRLocked(now, !c.retainDanglingEdgeHistory)
	out := ReplicationSnapshot[S, T]{
		Barriers:   c.snapshotReplicationCausalBarriersRLocked(),
		Tombstones: c.snapshotTombstonesRLocked(now),
		Graph: GraphSnapshot[S, T]{
			Vertices: c.snapshotVerticesRLocked(now),
			Edges:    edges,
		},
	}
	if err := c.StorageError(); err != nil {
		return ReplicationSnapshot[S, T]{}, err
	}
	if err := ctx.Err(); err != nil {
		return ReplicationSnapshot[S, T]{}, err
	}
	return out, nil
}

// MatchesUniqueReplicationTombstones checks exact active Delete floors at one
// application-time sample without materialising the expected or actual set.
// The caller must validate expected identities for uniqueness before this call;
// it must supply only tombstone rows and must not reenter the cache. Each live
// expected row must match by identity, HLC and deadline. Equal live counts then
// also prove that no additional active row was installed.
func (c *GraphCache[S, T]) MatchesUniqueReplicationTombstones(
	ctx context.Context,
	expected iter.Seq2[graphstore.FloorEntry[S], error],
) (matched bool, err error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	c.migrateExpiredVertexHLCToBarriersLocked(now, nil)
	c.migrateExpiredEdgeHLCToBarriersLocked(now)
	var view *graphstore.ReadView
	defer func() {
		if view != nil {
			if closeErr := view.Close(); closeErr != nil {
				matched, err = false, errors.Join(err, c.storage.fence(closeErr))
			}
		}
	}()
	wantCount := 0
	contributionsChecked := false
	for want, err := range expected {
		if err != nil {
			return false, err
		}
		live := now.Before(want.Floor.Expiration)
		var actual tombstoneEntry
		switch want.Key.Kind {
		case graphstore.VertexTombstone:
			if !live {
				continue
			}
			if view == nil && c.readsSettledVertexTombstones() && (c.durableVertexTombstones.active || c.vertexTombstoneCountLocked() != 0) {
				view, err = c.storage.read()
				if err != nil {
					return false, c.storage.fence(err)
				}
			}
			floor, err := c.appliedVertexTombstoneFromCutLocked(view, want.Key.Key)
			if err != nil {
				return false, err
			}
			actual = tombstoneEntry{ts: floor.HLC, expiration: floor.Expiration}
		case graphstore.EdgeTombstone:
			actual, _ = c.edgeTombstoneLocked(EdgeKey[S]{Tail: want.Key.Tail, Head: want.Key.Head})
		case graphstore.ContributionTombstone:
			if !live {
				continue
			}
			key := EdgeContributionKey[S]{Tail: want.Key.Tail, Head: want.Key.Head, ContribID: ContribID(want.Key.ContribID)}
			if c.durableContributionTombstones.active && view == nil {
				view, err = c.storage.read()
				if err != nil {
					return false, c.storage.fence(err)
				}
			}
			if c.durableContributionTombstones.active && !contributionsChecked {
				if err := c.checkContributionTombstoneWitness(ctx, view); err != nil {
					return false, c.onlineStorageError(ctx, err)
				}
				contributionsChecked = true
			}
			actual, _, err = c.contributionFloorOnCutLocked(ctx, view, key)
			if err != nil {
				return false, c.onlineStorageError(ctx, err)
			}
		default:
			return false, nil
		}
		if !live {
			continue
		}
		if !actual.matchesFloor(want.Floor) {
			return false, nil
		}
		wantCount++
	}
	var vertices int
	if err := c.rangeVertexTombstoneDeadlinesLocked(ctx, view, func(_ S, deadline time.Time) error {
		if now.Before(deadline) {
			vertices++
		}
		return ctx.Err()
	}); err != nil {
		return false, err
	}
	var edges int
	for _, entry := range c.edgeTombstoneDeadlines.entries {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if !entry.deadline.IsZero() && now.Before(entry.deadline) {
			edges++
		}
	}
	var contributions int
	if err := c.visitContributionTombstonesLocked(ctx, view, func(_ EdgeContributionKey[S], floor tombstoneEntry) error {
		if !floor.expiration.IsZero() && now.Before(floor.expiration) {
			contributions++
		}
		return nil
	}); err != nil {
		return false, err
	}
	return wantCount == vertices+edges+contributions, ctx.Err()
}

func (c *GraphCache[S, T]) snapshotTombstonesRLocked(now time.Time) TombstoneSnapshot[S] {
	out := TombstoneSnapshot[S]{
		Vertices:          make([]SnapshotVertexTombstone[S], 0, c.vertexTombstoneCountLocked()),
		Edges:             make([]SnapshotEdgeTombstone[S], 0, c.edgeTombstoneDeadlines.Len()),
		EdgeContributions: make([]SnapshotEdgeContributionTombstone[S], 0, c.contributionTombstoneCountLocked()),
	}
	if err := c.visitVertexTombstonesLocked(context.Background(), nil, func(key S, tombstone tombstoneEntry) error {
		if now.Before(tombstone.expiration) {
			out.Vertices = append(out.Vertices, SnapshotVertexTombstone[S]{Key: key, HLC: tombstone.ts, Expiration: tombstone.expiration})
		}
		return nil
	}); err != nil {
		return TombstoneSnapshot[S]{}
	}
	for _, entry := range c.edgeTombstoneDeadlines.entries {
		if !entry.deadline.IsZero() && now.Before(entry.deadline) {
			out.Edges = append(out.Edges, SnapshotEdgeTombstone[S]{
				Tail: entry.key.Tail, Head: entry.key.Head, HLC: entry.value, Expiration: entry.deadline,
			})
		}
	}
	if err := c.visitContributionTombstonesLocked(context.Background(), nil, func(key EdgeContributionKey[S], floor tombstoneEntry) error {
		if !floor.expiration.IsZero() && now.Before(floor.expiration) {
			out.EdgeContributions = append(out.EdgeContributions, SnapshotEdgeContributionTombstone[S]{
				EdgeContributionKey: key, HLC: floor.ts, Expiration: floor.expiration,
			})
		}
		return nil
	}); err != nil {
		return TombstoneSnapshot[S]{}
	}
	return out
}

// snapshotReplicationCausalBarriersRLocked extends the retained barrier maps
// with every non-zero Put floor still carried by a live edge bucket. A bucket
// may contain a short-lived Put row followed by longer-lived Add rows. Once
// the Put row expires, SnapshotEdge necessarily contains only Add rows; its
// bucket-level HLC lets those rows replay after a barrier, but does not itself
// persist the floor on the receiver. Emitting an explicit barrier frame first
// closes that hole. When the zero-ContribID Put row is still live, its replay
// supersedes the equal barrier again; when only Add rows survive, the barrier
// remains alongside them. The merge is output-only for live buckets so an
// infrequent Snapshot does not inflate the source's retained-capacity maps.
func (c *GraphCache[S, T]) snapshotReplicationCausalBarriersRLocked() CausalBarrierSnapshot[S] {
	out := c.snapshotCausalBarriersRLocked()
	edgeFloors := make(map[EdgeKey[S]]hlc.Timestamp, len(out.Edges))
	for _, barrier := range out.Edges {
		edgeFloors[EdgeKey[S]{Tail: barrier.Tail, Head: barrier.Head}] = barrier.HLC
	}
	c.edges.rangeBuckets(func(tail, head S, w *weight) bool {
		ts := w.lastPutTimestamp()
		if ts == (hlc.Timestamp{}) {
			return true
		}
		key := EdgeKey[S]{Tail: tail, Head: head}
		if existing, ok := edgeFloors[key]; !ok || existing.Less(ts) {
			edgeFloors[key] = ts
		}
		return true
	})
	out.Edges = make([]SnapshotEdgeCausalBarrier[S], 0, len(edgeFloors))
	for key, ts := range edgeFloors {
		out.Edges = append(out.Edges, SnapshotEdgeCausalBarrier[S]{Tail: key.Tail, Head: key.Head, HLC: ts})
	}
	return out
}

// SnapshotVertices returns a materialised snapshot of every live vertex
// in the cache. Since #843 the snapshot is taken under a READ lock:
// expired-but-unflushed entries are FILTERED (Range skips them) rather than
// physically flushed, so concurrent readers — point reads, scans,
// traversals — keep making progress while a backup or replication
// bootstrap materialises the graph. Physical reclamation of expired
// entries belongs solely to the GC tick. The returned slice is independent
// of the cache and safe to iterate without further locking.
//
// Memory cost is O(N) in the live vertex count — the API is intended for
// replication bootstrap (#184), which is a bounded, infrequent operation.
// Hot read paths should keep using GetVertex.
func (c *GraphCache[S, T]) SnapshotVertices() []SnapshotVertex[S, T] {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.snapshotVerticesRLocked(time.Now())
}

// snapshotVerticesRLocked captures live Vertex descriptors under the graph
// lock. Cold payloads and clocks come from the same durable rows. The resident
// walk prevents a warm unpublished slot from becoming cold after the pin opens.
func (c *GraphCache[S, T]) snapshotVerticesRLocked(now time.Time) []SnapshotVertex[S, T] {
	out := make([]SnapshotVertex[S, T], 0, c.vertices.Count())
	var cut *graphstore.ReadView
	var err error
	c.vertices.RangeResidentAt(now, func(key S, value T, expiration time.Time, cold bool) bool {
		stamp := c.vertexHLC[key]
		needsBarrier := c.storage.readsSettledVertexBarriers() && c.vertexBarrierCount != 0
		if cut == nil && (cold || needsBarrier) {
			cut, err = c.storage.read()
			if err != nil {
				return false
			}
		}
		if cold {
			var vertex graphstore.Vertex[T]
			vertex, err = c.storage.readColdVertex(cut.Snapshot, cut.Generation, key, expiration)
			if err != nil {
				return false
			}
			value, stamp = vertex.Value, vertex.HLC
		}
		if needsBarrier || !c.storage.readsSettledVertexBarriers() {
			var barrier graphstore.Floor
			barrier, err = c.appliedVertexBarrierFromCutLocked(cut, key)
			if err != nil {
				return false
			}
			if stamp.Less(barrier.HLC) {
				stamp = barrier.HLC
			}
		}
		out = append(out, SnapshotVertex[S, T]{Key: key, Value: value, Expiration: expiration, HLC: stamp})
		return true
	})
	if cut != nil {
		err = errors.Join(err, cut.Close())
	}
	if err != nil {
		_ = c.storage.fence(err)
		return nil
	}
	return out
}

// SnapshotEdges returns a materialised snapshot of every live edge in the
// cache, preserving the per-contribution weight decomposition. Taken under
// a READ lock since #843 (see SnapshotVertices); the returned slice is
// independent of the cache. Edges whose every contribution has decayed
// are skipped (they would otherwise show up as ghost entries with zero
// total weight).
//
// Memory cost is O(E + sum of bucket sizes). It returns no rows if capture
// fails. Call SnapshotEdgesContext to distinguish that outcome from no edges.
func (c *GraphCache[S, T]) SnapshotEdges() []SnapshotEdge[S] {
	out, _ := c.SnapshotEdgesContext(context.Background())
	return out
}

// SnapshotEdgesContext keeps each live Edge and its effective Put floor.
func (c *GraphCache[S, T]) SnapshotEdgesContext(ctx context.Context) ([]SnapshotEdge[S], error) {
	c.lockGraphRead()
	defer c.unlockGraphRead()
	if err := c.checkCompatibilityEdgeCaptureLocked(ctx, false); err != nil {
		return nil, err
	}
	out := c.snapshotEdgesRLocked(time.Now())
	if err := c.StorageError(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// snapshotEdgesRLocked materialises every live edge as of now. The caller
// must hold c.mu (read lock suffices — rangeBuckets takes the edgeCache
// RLock, snapshotEntry the per-weight mutex, and HasAt the
// inner vertex-cache lock; nothing here mutates).
func (c *GraphCache[S, T]) snapshotEdgesRLocked(now time.Time) []SnapshotEdge[S] {
	return c.snapshotEdgesModeRLocked(now, true)
}

func (c *GraphCache[S, T]) snapshotEdgesModeRLocked(now time.Time, requireLiveEndpoints bool) []SnapshotEdge[S] {
	out := make([]SnapshotEdge[S], 0, c.edges.count())
	c.edges.rangeBuckets(func(tail, head S, w *weight) bool {
		contribs, ts, nonEmpty := w.snapshotEntry(now, c.edges.edgeReader(tail, head).load)
		if !nonEmpty {
			return true
		}
		// Referential closure (#750): a snapshot must not stream an edge whose
		// tail or head vertex is not live. vertices.HasAt hides
		// expired-but-not-flushed endpoints without any prior flush (#843), so
		// no path leaks a dangling edge to a deleted or expired vertex ahead
		// of the GC sweep.
		if requireLiveEndpoints && (!c.vertices.HasAt(tail, now) || !c.vertices.HasAt(head, now)) {
			return true
		}
		// A retained accepted-expired Put floor may coexist with newer additive
		// contributions. Include that floor in the edge header; each Add retains
		// its own HLC for the receiver to replay above it.
		if barrier, ok := c.edgeCausalBarriers[EdgeKey[S]{Tail: tail, Head: head}]; ok && ts.Less(barrier) {
			ts = barrier
		}
		out = append(out, SnapshotEdge[S]{
			Tail:          tail,
			Head:          head,
			HLC:           ts,
			Contributions: contribs,
		})
		return true
	})
	return out
}

// SnapshotGraph returns a materialised whole-graph snapshot — every live
// vertex and edge — taken under a SINGLE continuous lock pass, so the
// vertex and edge sides reflect the same instant. Calling SnapshotVertices
// and SnapshotEdges separately locks twice and can observe a vertex/edge
// set that never co-existed; SnapshotGraph closes that window, which is
// what a whole-graph backup/restore needs.
//
// Concurrent readers share the graph and weight cut.
//
// The returned slices are independent of the cache and safe to iterate
// without further locking. Expired vertices and fully-decayed edges are
// skipped, identical to the single-kind methods. Memory cost is O(live
// vertices + live edges); like the single-kind snapshots it is intended for
// bounded, infrequent operations. Call SnapshotGraphContext to distinguish
// failure from the empty result returned here on a failed capture.
func (c *GraphCache[S, T]) SnapshotGraph() GraphSnapshot[S, T] {
	out, _ := c.SnapshotGraphContext(context.Background())
	return out
}

func (c *GraphCache[S, T]) snapshotGraphRLocked(now time.Time) GraphSnapshot[S, T] {
	return GraphSnapshot[S, T]{
		Vertices: c.snapshotVerticesRLocked(now),
		Edges:    c.snapshotEdgesRLocked(now),
	}
}
