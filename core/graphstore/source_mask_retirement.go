package graphstore

import (
	"context"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graph"
	"github.com/anaregdesign/lantern/core/hlc"
)

// EdgeSourceRetirementBudget bounds the Source pairs examined and the encoded
// primary/order bytes covered by an operation's masked-retirement plans. One
// caller-owned budget covers all scopes, including any unsuccessful probe.
type EdgeSourceRetirementBudget struct {
	pairs uint64
	bytes uint64
}

// NewEdgeSourceRetirementBudget admits the same pair and encoded-byte envelope
// as one physical retirement page. Larger masks can use the streaming writer.
func NewEdgeSourceRetirementBudget() EdgeSourceRetirementBudget {
	return EdgeSourceRetirementBudget{pairs: sourceRetirementPagePairs, bytes: sourceRetirementPageBytes}
}

// MaskedEdgeSourceRetirement binds an admitted Source suffix to one selected
// incarnation, Source revision and application time. It owns no read pin.
type MaskedEdgeSourceRetirement[K comparable] struct {
	proof     *EdgeSourceRetirementCursor[K]
	through   hlc.Timestamp
	survivors []SourceEntry
}

// Summary folds the optional Reset followed by its exact ordered survivors.
func (p *MaskedEdgeSourceRetirement[K]) Summary(replacement *Source) graph.EdgeSummary {
	var summary graph.EdgeSummary
	if replacement != nil {
		summary.AddSource(replacement.Weight, replacement.Expiration, false)
	}
	for _, row := range p.survivors {
		summary.AddSource(row.Source.Weight, row.Source.Expiration, true)
	}
	return summary
}

// PrepareMaskedEdgeSourceRetirement seeks strictly past the complete HLC and
// copies live explicit survivors at the supplied sample. It charges all
// examined pairs before decoding them, including elapsed rows, and reads at
// most one additional order key to decide whether the suffix fits. A nil plan
// leaves the operation eligible for the ordinary streaming writer.
func (r *Rows[K, V]) PrepareMaskedEdgeSourceRetirement(ctx context.Context, view *ReadView, entry EdgeEntry[K],
	at time.Time, through hlc.Timestamp, budget *EdgeSourceRetirementBudget,
) (*MaskedEdgeSourceRetirement[K], error) {
	if budget == nil {
		return nil, ctx.Err()
	}
	proof, selected, pairBytes, err := r.captureSourceRetirement(ctx, view, entry, at)
	if err != nil || proof == nil {
		return nil, err
	}
	limit := int(min(budget.pairs, budget.bytes/pairBytes))
	plan := &MaskedEdgeSourceRetirement[K]{proof: proof, through: through}
	scan := edgeSourceRetirementScan{limit: &limit}
	fold := edgeSourceFold{retirement: &scan, visit: func(id SourceID, source Source) error {
		if id.ContribID != ([24]byte{}) && cache.IsLiveAt(source.Expiration, at) {
			plan.survivors = append(plan.survivors, SourceEntry{ID: id, Source: source})
		}
		return nil
	}}
	err = scanSelectedEdgeSourcesAfter(ctx, view.Snapshot, selected, entry.Edge.LastOrdinal, through, &fold)
	budget.pairs -= uint64(scan.seen)
	budget.bytes -= uint64(scan.seen) * pairBytes
	if err != nil || scan.deferred {
		return nil, err
	}
	if err := sealSourceRetirement(ctx, view, proof); err != nil {
		return nil, err
	}
	return plan, nil
}

// prepareWholeEdgeSourceRetirement is used when the causal effect removes
// every Source regardless of time or identity. It needs no suffix scan.
func (r *Rows[K, V]) prepareWholeEdgeSourceRetirement(ctx context.Context, view *ReadView, entry EdgeEntry[K], at time.Time) (*MaskedEdgeSourceRetirement[K], error) {
	proof, _, _, err := r.captureSourceRetirement(ctx, view, entry, at)
	if err != nil || proof == nil {
		return nil, err
	}
	if err := sealSourceRetirement(ctx, view, proof); err != nil {
		return nil, err
	}
	return &MaskedEdgeSourceRetirement[K]{proof: proof}, nil
}

// StageMaskedEdgeSourceRetirement copies the sealed survivors into a fresh
// incarnation and queues the old scope's debt in the same writer. The writer
// never scans the old Source prefix. A surviving Delete retains its Edge
// without a replacement. A nil after header requires an empty postimage.
func (r *Rows[K, V]) StageMaskedEdgeSourceRetirement(ctx context.Context, b Writer, entry EdgeEntry[K],
	plan *MaskedEdgeSourceRetirement[K], after *Edge, replacement *Source,
) error {
	if plan == nil || plan.proof == nil || (after == nil) != (replacement == nil && len(plan.survivors) == 0) {
		return ErrInvalidRow
	}
	if replacement != nil && (replacement.HLC != plan.through || !cache.IsLiveAt(replacement.Expiration, plan.proof.at)) {
		return ErrInvalidRow
	}
	return r.stageRetiredEdgeSourceScope(ctx, b, entry, plan.proof, after, func(stage *EdgeSourceEdits) error {
		if replacement != nil {
			if err := stage.Replace(SourceID{}, nil, replacement); err != nil {
				return err
			}
		}
		for _, row := range plan.survivors {
			if err := stage.Replace(row.ID, nil, &row.Source); err != nil {
				return err
			}
		}
		return nil
	})
}
