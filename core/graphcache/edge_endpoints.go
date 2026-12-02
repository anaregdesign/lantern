package graphcache

import (
	"errors"
	"fmt"
	"time"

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

func (c *GraphCache[S, T]) validateEdgeEndpointsFromPlanLocked(items []EdgeItem[S], now time.Time, admission *WriteAdmission, omitted map[S]bool) error {
	if admission == nil || !admission.RequireLiveEndpoints {
		return nil
	}
	for _, item := range items {
		for _, key := range [...]S{item.Tail, item.Head} {
			if !omitted[key] && !c.vertices.HasAt(key, now) {
				return ErrEdgeEndpointNotLive
			}
		}
	}
	return nil
}

// Check every potentially omitted endpoint on one cut before applying this batch.
// An exact pending Delete has no live endpoint to materialize.
func (c *GraphCache[S, T]) prepareOmittedEdgeEndpointsLocked(items []EdgeItem[S]) (_ map[S]bool, err error) {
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
	var omitted map[S]bool
	for _, item := range items {
		for _, key := range [...]S{item.Tail, item.Head} {
			if _, checked := omitted[key]; checked || c.appliedVertexSlotLocked(key).kind != appliedVertexMissing {
				continue
			}
			if view == nil {
				view, err = c.storage.read()
				if err != nil {
					return nil, c.storage.fence(err)
				}
				omitted = make(map[S]bool)
			}
			_, present, err := c.readOmittedVertexLocked(view, key, nil)
			if err != nil {
				return nil, c.storage.fence(err)
			}
			omitted[key] = present
		}
	}
	return omitted, nil
}

// Once an Edge is retained, its endpoints need resident liveness descriptors.
// The primary rows already belong to the applied count and keep their payloads.
func (c *GraphCache[S, T]) promoteOmittedEdgeEndpointsLocked(tail, head S, omitted map[S]bool) {
	for _, key := range [...]S{tail, head} {
		if omitted[key] {
			c.materializePermanentEndpointLocked(key)
			delete(omitted, key)
		}
	}
}

func (c *GraphCache[S, T]) materializePermanentEndpointLocked(key S) {
	key = c.dict.canonicalKey(key)
	var zero T
	c.vertices.UpsertWithExpiration(key, zero, time.Time{})
	c.vertices.ReleaseValue(key)
}

// Check whether one committed permanent Vertex may be missing its cache
// descriptor before a newly retained bucket makes it an endpoint.
func (c *GraphCache[S, T]) checkStoredFirstBucketEndpointLocked(
	view *graphstore.ReadView, key S, kind appliedVertexKind, before storedEdgeEndpointBefore,
) error {
	if !c.storage.omitsPermanentIsolatedVertices || kind != appliedVertexMissing || !before.present || !before.meta.Expiration.IsZero() {
		return fmt.Errorf("%w: new Edge endpoint has no applied Vertex slot", graphstore.ErrInvalidRow)
	}
	if _, incident := c.dict.lookup(key); incident {
		return fmt.Errorf("%w: retained Edge endpoint has no applied Vertex slot", graphstore.ErrInvalidRow)
	}
	return checkStoredIsolatedEndpoint(c.storage.rows, view.Snapshot, view.Generation, key, before)
}

func checkStoredIsolatedEndpoint[S comparable, T any](rows *graphstore.Rows[S, T], snap *tarp.Snapshot, gen uint64, key S, before storedEdgeEndpointBefore) error {
	if _, err := readVertexPrimaryMatching(rows, snap, gen, key, before.meta, before.present); err != nil {
		return err
	}
	ready, err := rows.HasTopologyStats(snap, gen)
	if err != nil {
		return err
	}
	if !ready {
		return fmt.Errorf("%w: topology is uncertified for an isolated Vertex", graphstore.ErrInvalidRow)
	}
	degree, err := rows.GetTopologyDegree(snap, gen, key)
	if err != nil {
		return err
	}
	if degree != (graphstore.TopologyDegree{}) {
		return fmt.Errorf("%w: stored Edge endpoint has no applied Vertex slot", graphstore.ErrInvalidRow)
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
