package graphcache

import (
	"context"
	"fmt"
	"math"

	"github.com/anaregdesign/lantern/core/graphstore"
)

// The accepted Edge batch owns the original and final header of each
// membership change. Incidence depends on presence even when D3/D4 agree.
type pendingEdgeTopologyEdit struct {
	pendingEdgeFloorEdit
	lineage uint64
}

func (e edgeCausalOverlay) changesTopology() bool {
	return e.before.present != e.after.present
}

// The graph lock covers registration, lookup and exact acknowledgment. The
// endpoint index contains only keys with accepted membership changes.
type pendingEdgeTopology[S comparable] struct {
	edits      map[EdgeKey[S]]pendingEdgeTopologyEdit
	byEndpoint map[S]map[EdgeKey[S]]struct{}
}

func (p *pendingEdgeTopology[S]) retain(key EdgeKey[S], edit pendingEdgeTopologyEdit) {
	old, exists := p.edits[key]
	if exists && old.owner != edit.owner {
		panic("graphcache: accepted Edge topology overlaps a pending WAL owner")
	}
	if !edit.changesTopology() {
		if exists {
			p.release(key)
		}
		return
	}
	if p.edits == nil {
		p.edits = make(map[EdgeKey[S]]pendingEdgeTopologyEdit)
		p.byEndpoint = make(map[S]map[EdgeKey[S]]struct{})
	}
	p.edits[key] = edit
	if exists {
		return
	}
	for _, endpoint := range [...]S{key.Tail, key.Head} {
		keys := p.byEndpoint[endpoint]
		if keys == nil {
			keys = make(map[EdgeKey[S]]struct{})
			p.byEndpoint[endpoint] = keys
		}
		keys[key] = struct{}{}
	}
}

func (p *pendingEdgeTopology[S]) release(key EdgeKey[S]) {
	delete(p.edits, key)
	if len(p.edits) == 0 {
		*p = pendingEdgeTopology[S]{}
		return
	}
	for _, endpoint := range [...]S{key.Tail, key.Head} {
		keys := p.byEndpoint[endpoint]
		delete(keys, key)
		if len(keys) == 0 {
			delete(p.byEndpoint, endpoint)
		}
	}
}

func (e pendingEdgeTopologyEdit) matchesTopology(other pendingEdgeTopologyEdit) bool {
	return e.lineage == other.lineage && e.matches(other.owner, other.edgeCausalOverlay)
}

func (c *GraphCache[S, T]) recordsPendingEdgeTopologyLocked() bool {
	s := c.storage
	return s != nil && s.topologyRequired && s.omitsFiniteIsolatedVertices &&
		(!s.receiptVertexHeaders || c.usesSettledUnprojectedEdgeHeadersLocked())
}

func (c *GraphCache[S, T]) verifyPublishedEdgeTopologyLocked(
	view *graphstore.ReadView, edits map[EdgeKey[S]]pendingEdgeTopologyEdit,
) error {
	ctx := context.Background()
	rows := c.storage.rows
	for key, edit := range edits {
		if view.Lineage() != edit.lineage {
			return graphstore.ErrGenerationChanged
		}
		physical := graphstore.EdgeKey[S](key)
		header, present, err := rows.GetEdge(view.Snapshot, view.Generation, physical)
		if err != nil {
			return err
		}
		if !matchesEdgeTopology(edit.after, header, present) {
			return fmt.Errorf("%w: selected Edge topology differs from the accepted WAL effect", graphstore.ErrInvalidRow)
		}
		if err := checkStoredEdgeTopology(ctx, rows, view, physical, present); err != nil {
			return err
		}
	}
	return nil
}

func matchesEdgeTopology(want edgeCausalPreimage, header graphstore.Edge, present bool) bool {
	return want.present == present && (!present || want.header == header)
}

func checkStoredEdgeTopology[S comparable, T any](
	ctx context.Context, rows *graphstore.Rows[S, T], view *graphstore.ReadView, key graphstore.EdgeKey[S], present bool,
) error {
	if present {
		return rows.CheckIncomingEdge(view.Snapshot, view.Generation, key)
	}
	return rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, key)
}

// A borrowed view can precede the WAL or include its already-selected rows.
// Only a selected predecessor contributes a pending incidence adjustment.
func (c *GraphCache[S, T]) pendingEdgeIncidenceOnCutLocked(ctx context.Context, view *graphstore.ReadView, endpoint S, degree graphstore.TopologyDegree) (graphstore.TopologyDegree, error) {
	store := c.storage
	var removed, inserted graphstore.TopologyDegree
	for key := range store.pendingEdgeTopology.byEndpoint[endpoint] {
		if err := ctx.Err(); err != nil {
			return graphstore.TopologyDegree{}, err
		}
		edit := store.pendingEdgeTopology.edits[key]
		if edit.owner == nil || view.Database() != store.db || view.Lineage() != edit.lineage {
			return graphstore.TopologyDegree{}, graphstore.ErrGenerationChanged
		}
		physical := graphstore.EdgeKey[S](key)
		header, present, err := store.rows.GetEdge(view.Snapshot, view.Generation, physical)
		if err != nil {
			return graphstore.TopologyDegree{}, err
		}
		selected := matchesEdgeTopology(edit.after, header, present)
		if !selected && !matchesEdgeTopology(edit.before, header, present) {
			return graphstore.TopologyDegree{}, fmt.Errorf("%w: selected Edge topology differs from both owned images", graphstore.ErrInvalidRow)
		}
		if err := checkStoredEdgeTopology(ctx, store.rows, view, physical, present); err != nil {
			return graphstore.TopologyDegree{}, err
		}
		if selected {
			continue
		}
		adjustment := &removed
		if edit.after.present {
			adjustment = &inserted
		}
		if key.Tail == endpoint {
			adjustment.Out++
		}
		if key.Head == endpoint {
			adjustment.In++
		}
	}
	out, err := applyEndpointIncidence(degree.Out, removed.Out, inserted.Out)
	if err != nil {
		return graphstore.TopologyDegree{}, err
	}
	in, err := applyEndpointIncidence(degree.In, removed.In, inserted.In)
	if err != nil {
		return graphstore.TopologyDegree{}, err
	}
	return graphstore.TopologyDegree{Out: out, In: in}, nil
}

func applyEndpointIncidence(degree, removed, inserted uint64) (uint64, error) {
	if removed <= degree && inserted <= math.MaxUint64-(degree-removed) {
		return degree - removed + inserted, nil
	}
	return 0, fmt.Errorf("%w: pending Edge incidence exceeds the committed degree range", graphstore.ErrInvalidRow)
}
