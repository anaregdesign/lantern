package graphstore

import (
	"context"
	"encoding/binary"
	"fmt"
	"iter"

	"github.com/anaregdesign/tarp"
)

// GenerationRows borrows a single generation's rows from a pinned Snapshot.
// It is valid only for the lifetime of the owning view or inspection.
type GenerationRows struct {
	snapshot   *tarp.Snapshot
	generation uint64
	hidden     bool
}

// Rows binds row reads to this view's selected generation without another pin.
func (v *ReadView) Rows() GenerationRows {
	return v.rows
}

// Inspect pins active and hidden rows at the same physical cut. It releases the
// writer gate before invoking inspect. The owner finishes staging before this
// call; Publish still independently verifies the active revision at cutover.
func (g *Generation) Inspect(ctx context.Context, inspect func(active, staged GenerationRows) error) error {
	db := g.db
	db.mu.Lock()
	if db.staging != g {
		db.mu.Unlock()
		return ErrGenerationClosed
	}
	if err := ctx.Err(); err != nil {
		db.mu.Unlock()
		return err
	}
	active, err := db.Read()
	db.mu.Unlock()
	if err != nil {
		return err
	}
	defer func() { _ = active.Close() }()
	if err := inspect(active.Rows(), GenerationRows{snapshot: active.rows.snapshot, generation: g.id, hidden: true}); err != nil {
		return err
	}
	return ctx.Err()
}

// ID identifies this generation within its database.
func (v GenerationRows) ID() uint64 { return v.generation }

// ServiceRecord reads a service-owned family record on this cut.
func (v GenerationRows) ServiceRecord(family byte) ([]byte, error) {
	return v.snapshot.Get(append(ServicePrefix(v.generation), family))
}

// Records streams physical graph and service rows in canonical key order.
func (v GenerationRows) Records(ctx context.Context) iter.Seq2[tarp.Entry, error] {
	return func(yield func(tarp.Entry, error) bool) {
		for _, domain := range []byte{'G', 'S'} {
			prefix := binary.BigEndian.AppendUint64([]byte{domain}, v.generation)
			lo, hi := tarp.PrefixRange(prefix)
			for row, err := range v.snapshot.ScanRange(ctx, lo, hi) {
				if !yield(row, err) || err != nil {
					return
				}
			}
		}
	}
}

// VerifyGraphMetadata checks the generation builder's projection completion
// records and its reclaimed Vertex expiry watermark on the selected cut.
// It neither builds missing indexes nor reclaims rows in the serving database.
func (v GenerationRows) VerifyGraphMetadata(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	incoming, err := hasIncomingEdgeIndex(v.snapshot, v.generation)
	if err != nil {
		return err
	}
	ordered, err := hasSourceOrder(v.snapshot, v.generation)
	if err != nil {
		return err
	}
	_, topology, err := readTopologyStats(v.snapshot, v.generation)
	if err != nil {
		return err
	}
	if !incoming || !ordered || !topology {
		return fmt.Errorf("%w: staged graph projections incoming=%t sourceOrder=%t topology=%t", ErrInvalidRow, incoming, ordered, topology)
	}
	first, err := familyPrefix(v.generation, vertexFamily)
	if err != nil {
		return err
	}
	return verifyGraphFamilyBounds(ctx, v.snapshot, v.generation, first)
}
