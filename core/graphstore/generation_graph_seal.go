package graphstore

import (
	"context"
	"fmt"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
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
	return r.sealStagedGraph(ctx, target, at, false)
}

// SealNormalizedStagedGraph requires the hidden Graph to need no TTL
// normalization. A physical Edge header without Sources remains valid.
func (r *Rows[K, V]) SealNormalizedStagedGraph(ctx context.Context, target *Generation, at time.Time) error {
	return r.sealStagedGraph(ctx, target, at, true)
}

func (r *Rows[K, V]) sealStagedGraph(ctx context.Context, target *Generation, at time.Time, normalized bool) error {
	if r == nil || target == nil || at.IsZero() {
		return fmt.Errorf("%w: staged Graph verification requires a generation and application time", ErrInvalidRow)
	}
	var normalizedAt time.Time
	if normalized {
		normalizedAt = at
	}
	return target.sealGraph(ctx, normalizedAt, func(cut GenerationRows) error {
		return r.Recovery(cut).verifyGraph(ctx, at, normalized)
	})
}

// PublishAndPinSealedGraph holds the writer gate until the selected revision
// has a read pin. A later service-row commit cannot change that cut. Selected
// remains true if publication succeeded and obtaining the pin then failed.
func (g *Generation) PublishAndPinSealedGraph(
	ctx context.Context, validate func(active, staged uint64, snap *tarp.Snapshot) error,
) (view *ReadView, selected bool, err error) {
	return g.publishAndPinSealedGraph(ctx, validate, nil)
}

func (g *Generation) publishAndPinSealedGraph(ctx context.Context,
	validate func(active, staged uint64, snap *tarp.Snapshot) error,
	beforeSelect func(GenerationSelectionWitness) error,
) (view *ReadView, selected bool, err error) {
	if err := g.InheritRetiredD4(ctx); err != nil {
		return nil, false, err
	}
	db := g.db
	db.mu.Lock()
	defer db.mu.Unlock()
	if g.graphSeal != generationGraphVerified {
		return nil, false, ErrGenerationGraphUnverified
	}
	if err := g.publishLocked(ctx, validate, beforeSelect); err != nil {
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
// the certified floor witnesses from the same serialized selection.
func (g *Generation) PublishAndPinSealedGraphWithTombstoneWitnesses(ctx context.Context,
	validate func(active, staged uint64, snap *tarp.Snapshot) error, expected TombstoneWitnesses,
) (view *ReadView, witness TombstoneWitnesses, selected bool, err error) {
	return g.PublishAndPinSealedGraphWithSelectionWitness(ctx, validate, expected, nil)
}

// PublishAndPinSealedGraphWithSelectionWitness runs the exact-cut hook before
// selecting and returns the new read pin and floor witnesses after selection.
func (g *Generation) PublishAndPinSealedGraphWithSelectionWitness(ctx context.Context,
	validate func(active, staged uint64, snap *tarp.Snapshot) error, expected TombstoneWitnesses,
	beforeSelect func(GenerationSelectionWitness) error,
) (view *ReadView, witness TombstoneWitnesses, selected bool, err error) {
	view, selected, err = g.publishAndPinSealedGraph(ctx, g.tombstoneSelection(ctx, validate, expected, &witness), beforeSelect)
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
	view, err := db.Read()
	if err == nil {
		view.graphNormalizedAt = g.graphNormalizedAt
	}
	return view, err
}

// MatchesSelectedRead verifies the immutable sealed Graph cut bound by this
// selector. The active revision may have moved after this view was pinned.
func (g *Generation) MatchesSelectedRead(view *ReadView) bool {
	if view == nil || view.db != g.db || view.Snapshot != view.rows.snapshot ||
		view.Generation != g.id || view.rows.generation != g.id || view.Revision != g.baseRevision+1 {
		return false
	}
	g.db.mu.Lock()
	defer g.db.mu.Unlock()
	return g.graphSeal == generationGraphVerified
}

// GraphSealedNormalizedAt reports whether this hidden Graph was verified at
// the required application sample before the selector can begin.
func (g *Generation) GraphSealedNormalizedAt(at time.Time) bool {
	g.db.mu.Lock()
	defer g.db.mu.Unlock()
	return g.graphSeal == generationGraphVerified && g.graphNormalizedAt != nil && g.graphNormalizedAt.Equal(at)
}

// SelectedGraphNormalizedAt reports whether this generation's selection pin
// carries a successful normalized seal at the same application sample.
func (g *Generation) SelectedGraphNormalizedAt(view *ReadView, at time.Time) bool {
	return view != nil && view.graphNormalizedAt != nil && view.graphNormalizedAt.Equal(at) && g.MatchesSelectedRead(view)
}

func (g *Generation) sealGraph(ctx context.Context, normalizedAt time.Time, verify func(GenerationRows) error) error {
	if err := g.buildSourceCensus(ctx); err != nil {
		return err
	}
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
	if !normalizedAt.IsZero() {
		// Stored expirations compare wall time, not a monotonic reading.
		at := normalizedAt.Round(0)
		g.graphNormalizedAt = &at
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
	if !g.sourceCensusReady {
		return ErrGenerationGraphUnverified
	}
	g.graphSeal = generationGraphFrozen
	return nil
}

// Use the same row streams as descriptor recovery. Exhaust the Edge stream
// to prove complete Source coverage, including physical rows past expiry.
func (r RecoveryRows[K, V]) verifyGraph(ctx context.Context, at time.Time, normalized bool) error {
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
		if normalized && edge.Expired {
			return fmt.Errorf("%w: normalized staged Graph contains an elapsed Source", ErrInvalidRow)
		}
	}
	// The seal verifies both streams without joining their identities.
	for floor, err := range r.Floors(ctx) {
		if err != nil {
			return err
		}
		if normalized && !cache.IsLiveAt(floor.Floor.Expiration, at) {
			return fmt.Errorf("%w: normalized staged Graph contains an elapsed floor", ErrInvalidRow)
		}
	}
	for entry, err := range r.Vertices(ctx) {
		if err != nil {
			return err
		}
		if normalized && !cache.IsLiveAt(entry.Vertex.Expiration, at) {
			return fmt.Errorf("%w: normalized staged Graph contains an elapsed Vertex", ErrInvalidRow)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err := r.cut.VerifyTopology(ctx)
	return err
}
