package graphcache

import (
	"context"
	"fmt"
	"iter"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	"github.com/anaregdesign/tarp"
)

// The maintenance gate excludes unpublished edits. The writer's complete
// degree delta identifies the potentially isolated endpoints. Verify their
// actual adjacency on the same cut before omitting any descriptor. Return nil
// only for the compatibility projection.
func (c *GraphCache[S, T]) planMaintenanceEndpointReleaseLocked(
	ctx context.Context, snap *tarp.Snapshot, gen uint64, topology terminalEdgeTopology[S],
	appliedTerminal iter.Seq[graphstore.EdgeKey[S]], ownsSettledGraph bool,
) ([]S, error) {
	store := c.storage
	if !ownsSettledGraph || topology == nil || !store.topologyRequired || !c.readsCertifiedServingEdgeFloorsLocked() ||
		!store.omitsFiniteIsolatedVertices || store.receiptVertexHeaders && !c.usesSettledUnprojectedEdgeHeadersLocked() {
		return nil, nil
	}
	var release []S
	err := store.withBorrowedRows(snap, gen, func(view *graphstore.ReadView) (err error) {
		release, err = c.planCertifiedTerminalEndpointReleaseLocked(ctx, view, topology, appliedTerminal)
		return err
	})
	return release, err
}

func (c *GraphCache[S, T]) planCertifiedTerminalEndpointReleaseLocked(
	ctx context.Context, view *graphstore.ReadView, topology terminalEdgeTopology[S],
	appliedTerminal iter.Seq[graphstore.EdgeKey[S]],
) ([]S, error) {
	if topology == nil {
		return nil, fmt.Errorf("%w: terminal endpoint release requires a writer topology proof", graphstore.ErrInvalidRow)
	}
	store := c.storage
	snap, gen := view.Snapshot, view.Generation
	// A core caller can retain an exact owner independently of publication.
	// Preserve those descriptors until the owner is acknowledged.
	release := make([]S, 0)
	if len(store.pendingEdgeFloors) != 0 || len(store.pendingContributionWriters) != 0 ||
		store.hasDetachedReset.Load() || c.hasPendingVertexAbsencesLocked() {
		return release, nil
	}
	incidence := &store.pendingProtectedIncidence
	incidence.mu.RLock()
	hasPendingHeaders := len(incidence.byEndpoint) != 0
	incidence.mu.RUnlock()
	if hasPendingHeaders {
		return release, nil
	}

	startup := store.startupEdgeFloors
	allowNormalization := startup != nil && startup.topology != nil && startup.topology.matches(view)
	var checked map[S]struct{}
	for edge := range appliedTerminal {
		for _, endpoint := range [...]S{edge.Tail, edge.Head} {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if !topology.permitsRetiringEndpoint(endpoint) || len(store.pendingEdgeTopology.byEndpoint[endpoint]) != 0 {
				continue
			}
			if _, seen := checked[endpoint]; seen {
				continue
			}
			expiration, eligible := c.retirableStoredEndpointLocked(endpoint, allowNormalization)
			if !eligible {
				continue
			}
			meta, found, err := store.rows.GetVertexMetadata(snap, gen, endpoint)
			if err != nil {
				return nil, err
			}
			if !found || !meta.Expiration.Equal(expiration) {
				return nil, fmt.Errorf("%w: terminal endpoint descriptor differs from the writer cut", graphstore.ErrInvalidRow)
			}
			if checked == nil {
				checked = make(map[S]struct{})
			}
			checked[endpoint] = struct{}{}
			release = append(release, endpoint)
		}
	}
	if len(release) == 0 {
		return release, nil
	}
	ready, err := store.rows.HasIncomingEdgeIndex(snap, gen)
	if err != nil {
		return nil, err
	}
	if !ready {
		return nil, fmt.Errorf("%w: terminal endpoint has no certified incoming index", graphstore.ErrInvalidRow)
	}
	for _, endpoint := range release {
		degree := topology[endpoint].removed
		if err := checkMaintenanceIncidenceCount(store.rows.EdgeHeadsRangeWithReadAdmission(ctx, view.Rows(), endpoint, "", "", nil, admitStoredAdjacencyKey), degree.Out); err != nil {
			return nil, err
		}
		if err := checkMaintenanceIncidenceCount(store.rows.IncomingEdgesWithReadAdmission(ctx, snap, gen, endpoint, admitStoredAdjacencyKey), degree.In); err != nil {
			return nil, err
		}
	}
	return release, nil
}

// Admit one indexed key before reconstruction, independently of discovery.
func admitStoredAdjacencyKey(width int) error {
	if width > tarpstorage.GraphMaxRecordBytes {
		return fmt.Errorf("%w: Edge adjacency key width %d exceeds the Graph record envelope", graphstore.ErrInvalidRow, width)
	}
	return nil
}

// A terminal endpoint scan visits only this chunk's retiring memberships and
// stops immediately at any extra row.
func checkMaintenanceIncidenceCount[K any](members iter.Seq2[K, error], remaining uint64) error {
	for _, err := range members {
		if err != nil {
			return err
		}
		if remaining == 0 {
			return fmt.Errorf("%w: terminal endpoint has additional adjacency", graphstore.ErrInvalidRow)
		}
		remaining--
	}
	if remaining != 0 {
		return fmt.Errorf("%w: terminal endpoint has missing adjacency", graphstore.ErrInvalidRow)
	}
	return nil
}

func (c *GraphCache[S, T]) releaseMaintenanceEndpointsLocked(endpoints []S) {
	for _, endpoint := range endpoints {
		c.vertices.Detach(endpoint)
	}
}

func (c *GraphCache[S, T]) retireIsolatedStoredEndpointLocked(endpoint S) (time.Time, bool) {
	if c.storage != nil && c.storage.settledEdgeHeaderLineage != 0 {
		return time.Time{}, false
	}
	expiry, eligible := c.retirableStoredEndpointLocked(endpoint, false)
	if !eligible || !c.isolatedVertexLocked(endpoint) {
		return time.Time{}, false
	}
	// Drop only the descriptor. The untouched primary row still owns the
	// physical Vertex count and causal identity. Delete retains the original
	// deadline for rollback after WAL selection.
	return expiry, c.vertices.Detach(endpoint)
}

func (c *GraphCache[S, T]) retirableStoredEndpointLocked(endpoint S, allowNormalization bool) (time.Time, bool) {
	store := c.storage
	// A detached pending reset can still own committed incidence outside
	// the settled dictionary. Leave its endpoint descriptors in place.
	if !store.readsOmittedVertexSlots() || store.hasDetachedReset.Load() {
		return time.Time{}, false
	}
	_, expiry, present, cold := c.vertices.PeekResident(endpoint)
	_, pendingClock := c.vertexHLC[endpoint]
	if !present || !cold || pendingClock || c.pendingVertexAbsenceLocked(endpoint) != nil ||
		!expiry.IsZero() && !store.omitsFiniteIsolatedVertices {
		return time.Time{}, false
	}
	if !expiry.IsZero() {
		_, barrierEdited := c.vertexBarrierEdits[endpoint]
		_, tombstoneEdited := c.vertexTombstoneEdits[endpoint]
		if store.expectedGeneration != 0 || store.recoveryExpired && !allowNormalization || barrierEdited || tombstoneEdited {
			return time.Time{}, false
		}
	}
	return expiry, true
}
