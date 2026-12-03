package graphcache

import (
	"context"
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
func (c *GraphCache[S, T]) prepareOmittedEdgeEndpointsLocked(items []EdgeItem[S]) (_ omittedEdgeEndpoints[S], err error) {
	if !c.storage.readsOmittedVertexSlots() {
		return nil, nil
	}
	var view *graphstore.ReadView
	defer func() {
		if view != nil {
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
			if view == nil {
				// Keep shared Add ownership stable from pin acquisition
				// until all of this batch's endpoint proofs are captured.
				incidence := &c.storage.pendingProtectedIncidence
				incidence.mu.RLock()
				defer incidence.mu.RUnlock()
				view, err = c.storage.read()
				if err != nil {
					return nil, c.storage.fence(err)
				}
				omitted = make(omittedEdgeEndpoints[S])
			}
			allowConnected := c.storage.topologyRequired && c.retainDanglingEdgeHistory
			pending := c.capturePendingEndpointHeadersLocked(key)
			row, err := c.readOmittedEndpointPreimageLocked(context.Background(), view, key, nil, allowConnected, pending, false)
			if errors.Is(err, ErrStoredVertexPutPreimage) {
				return nil, err
			}
			if err != nil {
				return nil, c.storage.fence(err)
			}
			if row.present && !row.meta.Expiration.IsZero() {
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
// disk-only finite Vertex. Borrow its settled physical incidence and keep
// the compatibility promotion scoped to this Append.
func (c *GraphCache[S, T]) checkStoredAppendFirstBucketEndpointLocked(
	ctx context.Context, view *graphstore.ReadView, key S, kind appliedVertexKind, before *storedEdgeEndpointBefore,
	checkedVertex storedVertexBefore, live bool,
) error {
	store := c.storage
	if kind == appliedVertexMissing && live && before.present && !before.meta.Expiration.IsZero() &&
		store.readsOmittedVertexSlots() && store.omitsFiniteIsolatedVertices &&
		c.usesSettledUnprojectedEdgeHeadersLocked() && !store.receiptVertexHeaders {
		degree, err := store.rows.GetTopologyDegree(view.Snapshot, view.Generation, key)
		if err != nil {
			return err
		}
		if degree != (graphstore.TopologyDegree{}) {
			// A repaired protected Add can leave a finite endpoint without a
			// slot. Borrow the actual selected incidence and keep that degree
			// for the writer. The ordinary Add still promotes a cold slot.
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
			before.promotionDegree = &degree
			return checkStoredPromotedEndpoint(ctx, store.rows, view.Snapshot, view.Generation, key, *before)
		}
	}
	return c.checkStoredFirstBucketEndpointLocked(ctx, view, key, kind, *before, checkedVertex)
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
