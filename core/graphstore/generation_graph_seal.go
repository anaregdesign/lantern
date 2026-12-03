package graphstore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"iter"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/lantern/core/graphstore/internal/topology"
	"github.com/anaregdesign/tarp"
)

type generationGraphSeal uint8

const (
	generationGraphOpen generationGraphSeal = iota
	generationGraphFrozen
	generationGraphVerified
)

// SealStagedGraph freezes Graph writes and verifies the hidden Graph on its
// reserved cut without building a serving projection. Service rows may still
// be staged, including while verification runs. The caller aborts on failure.
func (r *Rows[K, V]) SealStagedGraph(ctx context.Context, target *Generation, at time.Time) error {
	if r == nil || target == nil || at.IsZero() {
		return fmt.Errorf("%w: staged Graph verification requires a generation and application time", ErrInvalidRow)
	}
	return target.sealGraph(ctx, func(cut GenerationRows) error {
		return r.Recovery(cut).verifyGraph(ctx, at)
	})
}

// PublishAndPinSealedGraph holds the writer gate until the selected revision
// has a read pin. A later service-row commit cannot change that cut. Selected
// remains true if publication succeeded and obtaining the pin then failed.
func (g *Generation) PublishAndPinSealedGraph(
	ctx context.Context, validate func(active, staged uint64, snap *tarp.Snapshot) error,
) (view *ReadView, selected bool, err error) {
	db := g.db
	db.mu.Lock()
	defer db.mu.Unlock()
	if g.graphSeal != generationGraphVerified {
		return nil, false, ErrGenerationGraphUnverified
	}
	if err := g.publishLocked(ctx, validate); err != nil {
		return nil, false, err
	}
	view, err = g.pinSelectedSealedGraphLocked()
	return view, true, err
}

// PublishAndPinSealedGraphWithVertexTombstoneWitness obtains the selected
// cut's D4 witness and its exact read pin under the same writer gate.
// A failed pin can follow confirmed selection; that returns selected=true.
func (g *Generation) PublishAndPinSealedGraphWithVertexTombstoneWitness(ctx context.Context,
	validate func(active, staged uint64, snap *tarp.Snapshot) error, expected VertexTombstoneWitness,
) (*ReadView, VertexTombstoneWitness, bool, error) {
	view, published, selected, err := g.PublishAndPinSealedGraphWithTombstoneWitnesses(ctx, validate, TombstoneWitnesses{Vertex: expected})
	return view, published.Vertex, selected, err
}

// PublishAndPinSealedGraphWithTombstoneWitnesses returns the selected pin and
// both certified floor witnesses from the same serialized selection.
func (g *Generation) PublishAndPinSealedGraphWithTombstoneWitnesses(ctx context.Context,
	validate func(active, staged uint64, snap *tarp.Snapshot) error, expected TombstoneWitnesses,
) (view *ReadView, witness TombstoneWitnesses, selected bool, err error) {
	view, selected, err = g.PublishAndPinSealedGraph(ctx, g.tombstoneSelection(ctx, validate, expected, &witness))
	if !selected {
		return nil, TombstoneWitnesses{}, false, err
	}
	return view, witness, true, err
}

// PinSelectedSealedGraph borrows the exact active revision produced by this
// generation's selector. It refuses an unpublished, unsealed, or changed cut.
func (g *Generation) PinSelectedSealedGraph(ctx context.Context) (*ReadView, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	db := g.db
	db.mu.Lock()
	defer db.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return g.pinSelectedSealedGraphLocked()
}

func (g *Generation) pinSelectedSealedGraphLocked() (*ReadView, error) {
	db := g.db
	if g.graphSeal != generationGraphVerified || db.head.active != g.id || db.staging == g ||
		db.head.revision != g.baseRevision+1 {
		return nil, ErrGenerationChanged
	}
	return db.Read()
}

// MatchesSelectedRead verifies the immutable cut bound by this selector.
// The active revision may already have moved after this view was pinned.
func (g *Generation) MatchesSelectedRead(view *ReadView) bool {
	return view != nil && view.db == g.db && view.Snapshot == view.rows.snapshot &&
		view.Generation == g.id && view.rows.generation == g.id && view.Revision == g.baseRevision+1
}

func (g *Generation) sealGraph(ctx context.Context, verify func(GenerationRows) error) error {
	db := g.db
	db.mu.Lock()
	err := g.freezeGraphLocked(ctx)
	db.mu.Unlock()
	if err != nil {
		return err
	}
	if err := g.InspectBase(ctx, func(_ *ReadView, staged GenerationRows) error {
		return verify(staged)
	}); err != nil {
		return err
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := db.available(); err != nil {
		return err
	}
	if err := g.checkBaseLocked(); err != nil {
		return err
	}
	g.graphSeal = generationGraphVerified
	return nil
}

func (g *Generation) freezeGraphLocked(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := g.db.available(); err != nil {
		return err
	}
	if err := g.checkBaseLocked(); err != nil {
		return err
	}
	if g.graphSeal != generationGraphOpen {
		return ErrGenerationGraphSealed
	}
	g.graphSeal = generationGraphFrozen
	return nil
}

// Use the same row streams as descriptor recovery. Exhaust the Edge stream
// to prove complete Source coverage, including physical rows past expiry.
func (r RecoveryRows[K, V]) verifyGraph(ctx context.Context, at time.Time) error {
	if err := r.cut.VerifyGraphMetadata(ctx); err != nil {
		return err
	}
	snap, gen := r.cut.snapshot, r.cut.generation
	if err := verifyTombstoneDeadlines(ctx, snap, gen, true); err != nil {
		return err
	}
	for edge, err := range r.Edges(ctx, at) {
		if err != nil {
			return err
		}
		_, incoming, err := r.rows.edgeKeys(gen, edge.Key)
		if err != nil {
			return err
		}
		value, err := snap.GetContext(ctx, incoming)
		if errors.Is(err, tarp.ErrNotFound) || err == nil && len(value) != 0 {
			return fmt.Errorf("%w: missing or malformed exact incoming Edge projection", ErrInvalidRow)
		}
		if err != nil {
			return err
		}
	}
	for kind := EdgeBarrier; kind <= ContributionTombstone; kind++ {
		for _, err := range r.FloorsOfKind(ctx, kind) {
			if err != nil {
				return err
			}
		}
	}
	if err := r.VisitVerticesWithBarriers(ctx, func(VertexEntry[K, V], bool) error { return nil }, func(FloorEntry[K]) error { return nil }); err != nil {
		return err
	}
	return verifyTopologyRows(ctx, snap, gen)
}

// The ordered builder also proves equal physical Edge totals, so the exact
// incoming key check above and the totals together rule out any orphan.
func verifyTopologyRows(ctx context.Context, snap *tarp.Snapshot, gen uint64) error {
	prefix, err := rowcodec.FamilyPrefix(gen, rowcodec.TopologyFamily)
	if err != nil {
		return err
	}
	bounds := prefixBounds(prefix).after(prefix, false)
	next, stop := iter.Pull2(snap.ScanRange(ctx, bounds.lower, bounds.upper))
	defer stop()
	want, err := topology.BuildDegrees(ctx, snap, gen, func(key []byte, degree TopologyDegree) error {
		row, err, found := next()
		if err != nil {
			return err
		}
		if !found || !bytes.Equal(row.Key, key) || !bytes.Equal(row.Value, topology.EncodeCounts(degree.In, degree.Out)) {
			return fmt.Errorf("%w: incorrect topology degree projection", ErrInvalidRow)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if _, err, more := next(); err != nil {
		return err
	} else if more {
		return fmt.Errorf("%w: orphan topology degree projection", ErrInvalidRow)
	}
	actual, found, err := topology.ReadStats(snap, gen)
	if err != nil {
		return err
	}
	if !found || actual != want {
		return fmt.Errorf("%w: incorrect topology totals", ErrInvalidRow)
	}
	return ctx.Err()
}
