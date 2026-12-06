package graphcache

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/tarp"
)

// ErrEdgeEndpointNotLive rejects a complete constrained local batch before any
// Edge or endpoint changes. It carries no endpoint identity or stored value.
var ErrEdgeEndpointNotLive = errors.New("graphcache: edge endpoint not live")

// RetainDanglingEdgeHistory keeps accepted Edge sources until their own expiry
// even when an endpoint has not arrived or is no longer visible. Public reads
// and snapshots still require live endpoints; private replication snapshots
// retain these sources. Capacity limits continue to account for their buckets.
// Select this generic storage mode before storing any graph state.
func (c *GraphCache[S, T]) RetainDanglingEdgeHistory() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.vertices.Count() != 0 || c.edges.count() != 0 {
		panic("graphcache: retained Edge history must be selected before writes")
	}
	c.retainDanglingEdgeHistory = true
}

func (c *GraphCache[S, T]) validateEdgeEndpointsLocked(items []EdgeItem[S], now time.Time, admission *WriteAdmission) error {
	return c.validateEdgeEndpointsFromPlanLocked(items, now, admission, nil)
}

func (c *GraphCache[S, T]) validateEdgeEndpointsFromPlanLocked(items []EdgeItem[S], now time.Time, admission *WriteAdmission, omitted omittedEdgeEndpoints[S]) error {
	if admission == nil || !admission.RequireLiveEndpoints {
		return nil
	}
	for _, item := range items {
		for _, key := range [...]S{item.Tail, item.Head} {
			if !c.edgeEndpointLiveLocked(key, omitted, now) {
				return ErrEdgeEndpointNotLive
			}
		}
	}
	return nil
}

// An omitted endpoint's stored expiration and clock travel with its presence
// proof. The same application sample controls admission and implicit revival.
type omittedEdgeEndpoints[S comparable] map[S]storedEdgeEndpointBefore

func (c *GraphCache[S, T]) edgeEndpointLiveLocked(key S, omitted omittedEdgeEndpoints[S], now time.Time) bool {
	if row := omitted[key]; row.present {
		return cache.IsLiveAt(row.meta.Expiration, now)
	}
	return c.vertices.HasAt(key, now)
}

// Check every potentially omitted endpoint on one cut before applying this batch.
// An exact pending Delete has no live endpoint to materialize.
func (c *GraphCache[S, T]) prepareOmittedEdgeEndpointsLocked(items []EdgeItem[S]) (omittedEdgeEndpoints[S], error) {
	return c.prepareOmittedEdgeEndpointsOnCutLocked(context.Background(), nil, items, false, nil, nil)
}

// A checked ordinary Edge write may qualify finite connected predecessors. The
// disjoint route retains their exact physical preimages for its original WAL.
func (c *GraphCache[S, T]) prepareOmittedEdgeEndpointsOnCutLocked(
	ctx context.Context, view *graphstore.ReadView, items []EdgeItem[S], settledEndpoints bool, endpointPreimages *map[S]storedVertexPhysicalRow, owners []*StoredEdgeAddOwner[S, T],
) (_ omittedEdgeEndpoints[S], err error) {
	if !c.storage.readsOmittedVertexSlots() {
		return nil, nil
	}
	borrowed, err := c.borrowProtectedEdgeWriteIncidenceLocked(view, items, owners)
	if err != nil {
		return nil, err
	}
	var ownsView bool
	defer func() {
		if ownsView {
			if closeErr := view.Close(); closeErr != nil {
				err = errors.Join(err, c.storage.fence(closeErr))
			}
		}
	}()
	var omitted omittedEdgeEndpoints[S]
	for _, item := range items {
		for _, key := range [...]S{item.Tail, item.Head} {
			if _, checked := omitted[key]; checked || c.appliedVertexSlotLocked(key).kind != appliedVertexMissing {
				continue
			}
			if omitted == nil {
				// Keep shared Add ownership stable while checking every
				// affected endpoint on the original or borrowed cut.
				incidence := &c.storage.pendingProtectedIncidence
				incidence.mu.RLock()
				defer incidence.mu.RUnlock()
				if view == nil {
					view, err = c.storage.read()
					if err != nil {
						return nil, c.storage.fence(err)
					}
					ownsView = true
				}
				omitted = make(omittedEdgeEndpoints[S])
			}
			allowConnected := c.storage.topologyRequired && c.retainDanglingEdgeHistory
			row, settledFinite, err := c.readOmittedEdgeEndpointForWriteLocked(ctx, view, key, allowConnected, settledEndpoints, endpointPreimages, borrowed[key])
			if err != nil {
				if errors.Is(err, ErrStoredVertexPutPreimage) || errors.Is(err, ctx.Err()) {
					return nil, err
				}
				return nil, c.storage.fence(err)
			}
			if row.present && !row.meta.Expiration.IsZero() && !settledFinite {
				if err := checkStoredEndpointIsolation(c.storage.rows, view.Snapshot, view.Generation, key); err != nil {
					return nil, c.storage.fence(err)
				}
			}
			retainOmission := allowConnected && row.present && row.meta.Expiration.IsZero()
			if retainOmission && !c.usesSettledUnprojectedEdgeHeadersLocked() {
				retainOmission = !c.isolatedVertexLocked(key)
			}
			row.retainOmission = retainOmission
			omitted[key] = row
		}
	}
	return omitted, nil
}

func (c *GraphCache[S, T]) readOmittedEdgeEndpointForWriteLocked(
	ctx context.Context, view *graphstore.ReadView, key S, allowConnected, settledEndpoints bool, endpointPreimages *map[S]storedVertexPhysicalRow, borrowed protectedEdgeHeaderOwners[S],
) (storedEdgeEndpointBefore, bool, error) {
	store := c.storage
	var prior *storedVertexBefore
	if settledEndpoints && allowConnected && store.omitsFiniteIsolatedVertices && c.usesSettledUnprojectedEdgeHeadersLocked() {
		meta, present, err := store.rows.GetVertexMetadata(view.Snapshot, view.Generation, key)
		if err != nil {
			return storedEdgeEndpointBefore{}, false, err
		}
		prior = &storedVertexBefore{meta: meta, present: present}
		if present && !meta.Expiration.IsZero() {
			degree, err := c.omittedFiniteEdgeEndpointDegreeLocked(ctx, view, key, borrowed)
			if err != nil {
				return storedEdgeEndpointBefore{}, false, err
			}
			if degree != (graphstore.TopologyDegree{}) {
				// The borrowed cut owns the physical predecessor even after
				// its deadline. The ordered reducer decides whether to revive
				// it at the original application sample.
				if err := c.checkConnectedVertexFloorsOnCutLocked(ctx, view, key); err != nil {
					return storedEdgeEndpointBefore{}, false, err
				}
				if err := store.checkOmittedFiniteEndpointPreimage(ctx, view, key, *prior, endpointPreimages); err != nil {
					return storedEdgeEndpointBefore{}, false, err
				}
				return storedEdgeEndpointBefore{meta: meta, present: true}, true, nil
			}
		}
	}
	pending := c.capturePendingEndpointHeadersLocked(key)
	row, err := c.readOmittedEndpointPreimageLocked(ctx, view, key, prior, allowConnected, pending, false)
	return row, false, err
}

func (c *GraphCache[S, T]) omittedFiniteEdgeEndpointDegreeLocked(ctx context.Context, view *graphstore.ReadView, key S, borrowed protectedEdgeHeaderOwners[S]) (graphstore.TopologyDegree, error) {
	if len(borrowed) != 0 {
		_, degree, err := c.protectedEdgeWriteEndpointDegreesLocked(ctx, view, key, borrowed, nil)
		return degree, err
	}
	degree, err := c.storage.rows.GetTopologyDegree(view.Snapshot, view.Generation, key)
	if err != nil || degree == (graphstore.TopologyDegree{}) {
		return degree, err
	}
	return c.settledFiniteVertexWriterDegreeLocked(ctx, view, key, true)
}

func (s *storageResidency[S, T]) checkOmittedFiniteEndpointPreimage(ctx context.Context, view *graphstore.ReadView, key S,
	prior storedVertexBefore, endpointPreimages *map[S]storedVertexPhysicalRow,
) error {
	if endpointPreimages == nil {
		_, err := readVertexPrimaryMatching(s.rows, view.Snapshot, view.Generation, key, prior.meta, true)
		return err
	}
	prior, err := s.readVertexFloors(view.Snapshot, view.Generation, key, prior)
	if err != nil {
		return err
	}
	physical, err := s.checkedVertexRowFromMetadata(ctx, view, key, prior)
	if err != nil {
		return err
	}
	if *endpointPreimages == nil {
		*endpointPreimages = make(map[S]storedVertexPhysicalRow)
	}
	(*endpointPreimages)[key] = physical
	return nil
}

func (s *storageResidency[S, T]) checkedAbsentEdgeEndpoint(ctx context.Context, view *graphstore.ReadView, key S) (storedVertexPhysicalRow, error) {
	// A previously absent endpoint only needs the paired row identities.
	// If a Vertex now exists, reject before reading its attachment DATA.
	_, present, err := s.rows.GetVertexHeader(ctx, view.Snapshot, view.Generation, key)
	if err != nil {
		return storedVertexPhysicalRow{}, err
	}
	if present {
		return storedVertexPhysicalRow{}, fmt.Errorf("%w: disjoint Edge write Vertex preimage changed", graphstore.ErrInvalidRow)
	}
	floors, err := s.readVertexFloors(view.Snapshot, view.Generation, key, storedVertexBefore{})
	if err != nil {
		return storedVertexPhysicalRow{}, err
	}
	return storedVertexPhysicalRow{preimage: floors, payload: storedVertexPayloadIdentity{digest: sha256.Sum256(nil)}}, nil
}

func (c *GraphCache[S, T]) checkStoredDisjointEdgeEndpoints(ctx context.Context, view *graphstore.ReadView,
	keys map[EdgeKey[S]]struct{}, endpointPreimages map[S]storedVertexPhysicalRow,
) error {
	if err := c.checkAppliedVertexTombstoneWitness(ctx, view); err != nil {
		return err
	}
	checked := make(map[S]struct{}, len(endpointPreimages))
	for edge := range keys {
		for _, key := range [...]S{edge.Tail, edge.Head} {
			expected, retained := endpointPreimages[key]
			if _, done := checked[key]; !retained || done {
				continue
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			var before storedVertexPhysicalRow
			var err error
			if expected.preimage.present {
				before, err = c.storage.checkedVertexRow(ctx, view, key)
			} else {
				before, err = c.storage.checkedAbsentEdgeEndpoint(ctx, view, key)
			}
			if err != nil {
				return err
			}
			if before != expected {
				return fmt.Errorf("%w: disjoint Edge write Vertex preimage changed", graphstore.ErrInvalidRow)
			}
			// Another accepted Edge write can change the degree while repair
			// waits. The WAL owns this Vertex predecessor and its Edge.
			if _, err := c.committedEndpointIncidenceLocked(ctx, view, key); err != nil {
				return err
			}
			checked[key] = struct{}{}
		}
	}
	return nil
}

// Attaching an isolated endpoint installs its existing compatibility slot.
// A qualified connected endpoint leaves its primary and omission intact.
func (c *GraphCache[S, T]) promoteOmittedEdgeEndpointsLocked(tail, head S, omitted omittedEdgeEndpoints[S]) {
	for _, key := range [...]S{tail, head} {
		if row := omitted[key]; row.present && !row.retainOmission {
			c.materializeOmittedEndpointLocked(key, row.meta.Expiration)
			delete(omitted, key)
		}
	}
}

func (c *GraphCache[S, T]) materializeOmittedEndpointLocked(key S, expiration time.Time) {
	key = c.dict.canonicalKey(key)
	var zero T
	c.vertices.UpsertWithExpiration(key, zero, expiration)
	c.vertices.ReleaseValue(key)
}

// Check whether one committed isolated Vertex may be missing its cache
// descriptor before a newly retained bucket makes it an endpoint.
func (c *GraphCache[S, T]) checkStoredFirstBucketEndpointLocked(
	ctx context.Context, view *graphstore.ReadView, key S, kind appliedVertexKind, before storedEdgeEndpointBefore, checkedVertex storedVertexBefore,
) error {
	allowFinite := c.storage.omitsFiniteIsolatedVertices
	if !c.storage.readsOmittedVertexSlots() || kind != appliedVertexMissing || !before.present ||
		!before.meta.Expiration.IsZero() && !allowFinite {
		return fmt.Errorf("%w: new Edge endpoint has no applied Vertex slot", graphstore.ErrInvalidRow)
	}
	if !c.canOmitVertexDescriptorLocked(key, before.meta.Expiration, allowFinite) {
		return fmt.Errorf("%w: retained Edge endpoint has no applied Vertex slot", graphstore.ErrInvalidRow)
	}
	// Mixed mutation preparation has already checked the omitted Vertex's
	// primary on this exact borrowed cut. First bucket creation still needs
	// the independent incidence proof. The later writer checks both again.
	if checkedVertex.omitted && before.matches(checkedVertex.meta, checkedVertex.present) {
		return checkStoredEndpointIsolation(c.storage.rows, view.Snapshot, view.Generation, key)
	}
	return checkStoredPromotedEndpoint(ctx, c.storage.rows, view.Snapshot, view.Generation, key, before)
}

// A normal stored Append can follow a protected original that attached a
// disk-only finite Vertex. Borrow its settled physical incidence. A live
// Receipt endpoint keeps its omission and lends its canonical header.
func (c *GraphCache[S, T]) checkStoredAppendFirstBucketEndpointLocked(
	ctx context.Context, view *graphstore.ReadView, key S, kind appliedVertexKind, before *storedEdgeEndpointBefore,
	checkedVertex storedVertexBefore, allowReceiptFinite bool,
) error {
	store := c.storage
	receiptFinite := allowReceiptFinite && store.receiptVertexHeaders && store.omitsPermanentConnectedVertices && before.receiptHeader != nil
	if kind == appliedVertexMissing && before.present && !before.meta.Expiration.IsZero() &&
		store.readsOmittedVertexSlots() && store.omitsFiniteIsolatedVertices &&
		c.usesSettledUnprojectedEdgeHeadersLocked() && (!store.receiptVertexHeaders || receiptFinite) {
		degree, err := store.rows.GetTopologyDegree(view.Snapshot, view.Generation, key)
		if err != nil {
			return err
		}
		if degree != (graphstore.TopologyDegree{}) {
			// The exact selected degree also owns a physically retained
			// endpoint whose lifetime has ended. The Vertex stage owns any
			// accepted revival, including replacement of that old slot.
			selected, err := c.selectedVertexReleaseDegreeLocked(ctx, view, key)
			if err != nil {
				return err
			}
			if selected != degree {
				return errStoredEndpointIncidenceMismatch
			}
			if err := c.checkConnectedVertexFloorsOnCutLocked(ctx, view, key); err != nil {
				return err
			}
			if receiptFinite {
				before.retainOmission = true
				return c.captureStoredReceiptAppendEndpoint(view, key, before, degree)
			}
			before.promotionDegree = &degree
			return checkStoredPromotedEndpoint(ctx, store.rows, view.Snapshot, view.Generation, key, *before)
		}
	}
	return c.checkStoredFirstBucketEndpointLocked(ctx, view, key, kind, *before, checkedVertex)
}

// Transfer the omitted physical preimage to the Add writer and undo stage.
// Its applied slot and local clock may change before the original is written.
func (c *GraphCache[S, T]) captureStoredReceiptAppendEndpoint(
	view *graphstore.ReadView, key S, before *storedEdgeEndpointBefore, degree graphstore.TopologyDegree,
) error {
	prior := storedVertexBefore{meta: before.meta, present: true, omitted: true}
	prior, err := c.storage.readVertexFloors(view.Snapshot, view.Generation, key, prior)
	if err != nil {
		return err
	}
	before.promotionDegree = &degree
	before.receiptOmitted = &prior
	return nil
}

func checkStoredPromotedEndpoint[S comparable, T any](
	ctx context.Context, rows *graphstore.Rows[S, T], snap *tarp.Snapshot, gen uint64, key S, before storedEdgeEndpointBefore,
) error {
	if before.receiptHeader != nil {
		if _, err := readVertexHeaderMatching(ctx, rows, snap, gen, key, before); err != nil {
			return err
		}
	} else if _, err := readVertexPrimaryMatching(rows, snap, gen, key, before.meta, before.present); err != nil {
		return err
	}
	if degree := before.promotionDegree; degree != nil {
		return checkStoredEndpointDegree(rows, snap, gen, key, *degree)
	}
	return checkStoredEndpointIsolation(rows, snap, gen, key)
}

func checkStoredEndpointIsolation[S comparable, T any](rows *graphstore.Rows[S, T], snap *tarp.Snapshot, gen uint64, key S) error {
	return checkStoredEndpointDegree(rows, snap, gen, key, graphstore.TopologyDegree{})
}

func checkStoredEndpointDegree[S comparable, T any](rows *graphstore.Rows[S, T], snap *tarp.Snapshot, gen uint64, key S, want graphstore.TopologyDegree) error {
	ready, err := rows.HasTopologyStats(snap, gen)
	if err != nil {
		return err
	}
	if !ready {
		return fmt.Errorf("%w: topology is uncertified for the omitted Vertex", graphstore.ErrInvalidRow)
	}
	degree, err := rows.GetTopologyDegree(snap, gen, key)
	if err != nil {
		return err
	}
	if degree != want {
		return fmt.Errorf("%w: stored Edge endpoint incidence changed", graphstore.ErrInvalidRow)
	}
	return nil
}

// RetainsDanglingEdgeHistory reports the immutable private snapshot/GC policy.
// Startup composition can certify it without inspecting or changing graph data.
func (c *GraphCache[S, T]) RetainsDanglingEdgeHistory() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.retainDanglingEdgeHistory
}
