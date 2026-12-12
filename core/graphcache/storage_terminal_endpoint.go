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

type terminalEndpointMask uint8

const (
	terminalTail terminalEndpointMask = 1 << iota
	terminalHead
)

type terminalEndpointHandoff[S comparable] struct {
	edge  EdgeKey[S]
	scope terminalEndpointMask
}

type maintenanceEndpointRelease[S comparable] struct {
	endpoints []S // Non-nil when the certified writer owns endpoint isolation.
	handoffs  []terminalEndpointHandoff[S]
}

type terminalEndpointHandoffs[S comparable] struct {
	retiring map[EdgeKey[S]]struct{}
	next     []terminalEndpointHandoff[S]
}

// The maintenance gate excludes unpublished edits. The writer's complete
// degree delta identifies the potentially isolated endpoints. Verify their
// actual adjacency on the same cut before omitting any descriptor.
func (c *GraphCache[S, T]) planMaintenanceEndpointReleaseLocked(
	ctx context.Context, snap *tarp.Snapshot, gen uint64, topology terminalEdgeTopology[S],
	retirements []storedEdgeRetirement[S], ownsSettledGraph bool,
) (maintenanceEndpointRelease[S], error) {
	var plan maintenanceEndpointRelease[S]
	store := c.storage
	if !ownsSettledGraph || topology == nil || !store.topologyRequired || !c.readsCertifiedServingEdgeFloorsLocked() ||
		!store.omitsFiniteIsolatedVertices || store.receiptVertexHeaders && !c.usesSettledUnprojectedEdgeHeadersLocked() {
		return plan, nil
	}
	var handoffs *terminalEndpointHandoffs[S]
	if len(store.contributionEdgeRetirements) != 0 {
		handoffs = &terminalEndpointHandoffs[S]{retiring: make(map[EdgeKey[S]]struct{}, len(retirements))}
		for _, retirement := range retirements {
			handoffs.retiring[retirement.key] = struct{}{}
		}
	}
	candidates := func(yield func(S) bool) {
		for _, retirement := range retirements {
			// A previously masked edge can carry an earlier nomination.
			// Its own physical retirement does not nominate either endpoint.
			mask := store.contributionEdgeRetirements[retirement.key].endpointRelease
			if retirement.causal.before.present {
				mask = terminalTail | terminalHead
			}
			if mask&terminalTail != 0 && !yield(retirement.key.Tail) ||
				mask&terminalHead != 0 && !yield(retirement.key.Head) {
				return
			}
		}
	}
	err := store.withBorrowedRows(snap, gen, func(view *graphstore.ReadView) (err error) {
		plan.endpoints, err = c.planTerminalEndpointReleaseLocked(ctx, view, topology, candidates, handoffs)
		return err
	})
	if handoffs != nil {
		plan.handoffs = handoffs.next
	}
	return plan, err
}

func (c *GraphCache[S, T]) planCertifiedTerminalEndpointReleaseLocked(
	ctx context.Context, view *graphstore.ReadView, topology terminalEdgeTopology[S],
	appliedTerminal iter.Seq[graphstore.EdgeKey[S]],
) ([]S, error) {
	candidates := func(yield func(S) bool) {
		for edge := range appliedTerminal {
			if !yield(edge.Tail) || !yield(edge.Head) {
				return
			}
		}
	}
	return c.planTerminalEndpointReleaseLocked(ctx, view, topology, candidates, nil)
}

func (c *GraphCache[S, T]) planTerminalEndpointReleaseLocked(
	ctx context.Context, view *graphstore.ReadView, topology terminalEdgeTopology[S],
	candidates iter.Seq[S], handoffs *terminalEndpointHandoffs[S],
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
	for endpoint := range candidates {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		terminal := topology.permitsRetiringEndpoint(endpoint)
		if !terminal && handoffs == nil || len(store.pendingEdgeTopology.byEndpoint[endpoint]) != 0 {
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
		if !terminal {
			handoff, err := c.planTerminalEndpointHandoffLocked(ctx, view, endpoint, topology[endpoint], handoffs.retiring)
			if err != nil {
				return nil, err
			}
			if handoff.scope != 0 {
				handoffs.next = append(handoffs.next, handoff)
			}
			continue
		}
		release = append(release, endpoint)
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

// Look past the retiring rows in one incidence direction. The first
// remaining row either owns the handoff as an acknowledged retirement or
// can nominate this endpoint later through its own logical deletion.
func (c *GraphCache[S, T]) planTerminalEndpointHandoffLocked(
	ctx context.Context, view *graphstore.ReadView, endpoint S, degree storedEdgeDeleteDegree,
	retiring map[EdgeKey[S]]struct{},
) (terminalEndpointHandoff[S], error) {
	store := c.storage
	rows := store.rows
	snap, gen := view.Snapshot, view.Generation
	members := rows.IncomingEdgesWithReadAdmission(ctx, snap, gen, endpoint, admitStoredAdjacencyKey)
	if degree.before.Out > degree.removed.Out {
		members = func(yield func(graphstore.EdgeKey[S], error) bool) {
			for head, err := range rows.EdgeHeadsRangeWithReadAdmission(ctx, view.Rows(), endpoint, "", "", nil, admitStoredAdjacencyKey) {
				if !yield(graphstore.EdgeKey[S]{Tail: endpoint, Head: head}, err) {
					return
				}
			}
		}
	}
	var handoff terminalEndpointHandoff[S]
	for physical, err := range members {
		if err != nil {
			return handoff, err
		}
		key := EdgeKey[S](physical)
		if _, disappears := retiring[key]; disappears {
			continue
		}
		owner, owned := store.contributionEdgeRetirements[key]
		if !owned || !owner.before.present || owner.after.present || store.pendingContributionDeletes[key] != 0 {
			return handoff, nil
		}
		header, present, err := rows.GetEdge(snap, gen, physical)
		if err != nil {
			return handoff, err
		}
		if !present || header != owner.before.header || c.edges.bucket(key.Tail, key.Head) != nil {
			return handoff, fmt.Errorf("%w: terminal endpoint handoff differs from acknowledged Contribution retirement", graphstore.ErrInvalidRow)
		}
		if err := rows.CheckIncomingEdge(snap, gen, physical); err != nil {
			return handoff, err
		}
		// Retain the owner's already charged keys; the decoded lookup does
		// not add its potentially wide strings to this expiry page.
		handoff.edge = owner.key
		if endpoint == key.Tail {
			handoff.scope |= terminalTail
		}
		if endpoint == key.Head {
			handoff.scope |= terminalHead
		}
		return handoff, nil
	}
	return handoff, fmt.Errorf("%w: terminal endpoint has missing remaining adjacency", graphstore.ErrInvalidRow)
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

func (c *GraphCache[S, T]) installMaintenanceEndpointHandoffsLocked(handoffs []terminalEndpointHandoff[S]) error {
	for _, handoff := range handoffs {
		owner, retained := c.storage.contributionEdgeRetirements[handoff.edge]
		if !retained {
			return fmt.Errorf("%w: terminal endpoint handoff lost its Contribution retirement", graphstore.ErrInvalidRow)
		}
		owner.endpointRelease |= handoff.scope
		c.storage.contributionEdgeRetirements[handoff.edge] = owner
	}
	return nil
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
