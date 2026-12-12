package graphstore

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graph"
	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

// EdgeSourceRetirementBudget owns the bounded resident prefix and any sealed
// disk sections for one operation. Its plans borrow it until Abort or selected
// publication. If retaining an Original, transfer the same owner through repair.
type EdgeSourceRetirementBudget struct {
	pairs, bytes               uint64
	stagedEntries, stagedBytes uint64
	spool                      sourceSurvivorSpool
	db                         *DB
	candidate                  *sourceCandidate
	promoting                  bool
	closed                     bool
}

// NewEdgeSourceRetirementBudget starts with one retirement page in memory.
// Larger eligible suffixes share one lazily opened, charged anonymous file.
func NewEdgeSourceRetirementBudget() *EdgeSourceRetirementBudget {
	return &EdgeSourceRetirementBudget{pairs: sourceRetirementPagePairs, bytes: sourceRetirementPageBytes}
}

// HasSpilled reports whether the operation owns a scratch file through its plans.
func (b *EdgeSourceRetirementBudget) HasSpilled() bool { return b != nil && b.spool.file != nil }

// HasCandidate reports whether this fresh operation owns unpublished Sources.
func (b *EdgeSourceRetirementBudget) HasCandidate() bool { return b != nil && b.candidate != nil }

// BeginCandidatePromotion reserves an unselected incarnation for the exact
// survivors prepared by this operation. The existing sections remain available
// until every copied scope is promoted or the operation closes.
func (b *EdgeSourceRetirementBudget) BeginCandidatePromotion(ctx context.Context, db *DB) error {
	if b == nil || b.closed || b.candidate != nil || b.stagedEntries == 0 || db == nil || b.db != db {
		return ErrInvalidRow
	}
	owner, err := db.beginEdgeSourceCandidate(ctx)
	if err != nil {
		return err
	}
	b.candidate, b.promoting = owner, true
	return nil
}

// FinishCandidatePromotion releases the survivor spool after every copying plan
// has been promoted. The candidate is still owned until Close, including if
// the caller cannot publish or the spool close fails.
func (b *EdgeSourceRetirementBudget) FinishCandidatePromotion() error {
	if b == nil || b.closed || !b.promoting {
		return ErrInvalidRow
	}
	b.promoting = false
	return b.spool.Close()
}

// Close releases every section and its shared volume charge after the final
// writer replay, or after aborting the operation. A nil owner can be closed.
func (b *EdgeSourceRetirementBudget) Close() error {
	if b == nil || b.closed {
		return nil
	}
	b.closed = true
	if b.candidate != nil {
		b.candidate.close()
	}
	return b.spool.Close()
}

const sourceSurvivorStagedPairFrames = 2 * stagedInputRecordHeaderBytes

func (b *EdgeSourceRetirementBudget) stagedPairRoom(pairBytes uint64) uint64 {
	return min((tarp.MaxStagedApplyEntries-b.stagedEntries)/2,
		(tarp.MaxStagedApplyBytes-b.stagedBytes)/(pairBytes+sourceSurvivorStagedPairFrames))
}

func (b *EdgeSourceRetirementBudget) noteStagedPairs(pairBytes, count uint64) {
	b.stagedEntries += 2 * count
	b.stagedBytes += (pairBytes + sourceSurvivorStagedPairFrames) * count
}

// MaskedEdgeSourceRetirement binds an admitted Source suffix to one selected
// incarnation, Source revision and application time. It owns no read pin.
type MaskedEdgeSourceRetirement[K comparable] struct {
	proof     *EdgeSourceRetirementCursor[K]
	budget    *EdgeSourceRetirementBudget
	through   hlc.Timestamp
	survivors []SourceEntry
	section   *sourceSurvivorSection
	candidate *sourceCandidateScope
}

// HasSurvivors reports whether the selected mask retains an explicit Source.
func (p *MaskedEdgeSourceRetirement[K]) HasSurvivors() bool {
	return p != nil && (len(p.survivors) != 0 || p.section != nil && p.section.count != 0 || p.candidate != nil)
}

// CopiesSurvivors reports whether this plan still emits its survivors in the
// final staged publication.
func (p *MaskedEdgeSourceRetirement[K]) CopiesSurvivors() bool {
	return p.HasSurvivors() && p.candidate == nil
}

// PromoteMaskedEdgeSourceRetirement prewrites the exact sealed survivor rows.
// The candidate verifies the originally selected Source scope before writing
// each page. Plans without copied survivors need no change.
func (r *Rows[K, V]) PromoteMaskedEdgeSourceRetirement(ctx context.Context, b *EdgeSourceRetirementBudget,
	plan *MaskedEdgeSourceRetirement[K],
) error {
	if !plan.CopiesSurvivors() {
		return nil
	}
	if b == nil || b.closed || !b.promoting || plan.budget != b {
		return ErrInvalidRow
	}
	proof := plan.proof
	owner := b.candidate
	if proof == nil || !proof.complete || proof.rows != r || proof.db != owner.db || proof.generation != owner.generation {
		return ErrGenerationChanged
	}
	pair, err := r.edgeTuple(proof.generation, rowcodec.EdgeFamily, proof.entry.Key)
	if err != nil {
		return err
	}
	selected := EdgeSourceSelection{pair: pair, header: proof.selected, found: true}
	candidate, err := owner.capture(ctx, selected, proof.rawRevision, func(visit func(SourceID, Source) error) error {
		return plan.visit(ctx, visit)
	})
	if err != nil {
		return err
	}
	if candidate == nil {
		return ErrInvalidRow
	}
	plan.candidate, plan.section, plan.survivors = candidate, nil, nil
	return nil
}

// Summary folds the optional Reset followed by its exact ordered survivors.
func (p *MaskedEdgeSourceRetirement[K]) Summary(ctx context.Context, replacement *Source) (graph.EdgeSummary, error) {
	var summary graph.EdgeSummary
	if replacement != nil {
		summary.AddSource(replacement.Weight, replacement.Expiration, false)
	}
	if err := p.visit(ctx, func(_ SourceID, source Source) error {
		summary.AddSource(source.Weight, source.Expiration, true)
		return nil
	}); err != nil {
		return graph.EdgeSummary{}, err
	}
	return summary, nil
}

func (p *MaskedEdgeSourceRetirement[K]) visit(ctx context.Context, visit func(SourceID, Source) error) error {
	if p.section != nil {
		return p.section.visit(ctx, visit)
	}
	if p.candidate != nil {
		return p.candidate.visit(ctx, visit)
	}
	for _, row := range p.survivors {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := visit(row.ID, row.Source); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// ErrSourceRetirementStagedLimit reports that copying survivors would
// exceed the hard staged input envelope. The prepared outcome can use an
// unselected Source incarnation before the selector commit.
var ErrSourceRetirementStagedLimit = errors.New("Source survivor copy exceeds the staged operation limit")

// PrepareMaskedEdgeSourceRetirement seeks strictly past the complete HLC and
// captures live explicit survivors at the supplied sample. When the resident
// allowance ends, it counts the exact survivor output before reserving the
// compact ordered disk section. A hard staged limit returns
// ErrSourceRetirementStagedLimit. An uncertified scope declines this
// optimization. Scratch pressure returns a reversible refusal.
func (r *Rows[K, V]) PrepareMaskedEdgeSourceRetirement(ctx context.Context, view *ReadView, entry EdgeEntry[K],
	at time.Time, through hlc.Timestamp, budget *EdgeSourceRetirementBudget,
) (*MaskedEdgeSourceRetirement[K], error) {
	if budget == nil {
		return nil, ctx.Err()
	}
	if budget.closed || budget.db != nil && budget.db != view.db {
		return nil, ErrInvalidRow
	}
	proof, selected, pairBytes, err := r.captureSourceRetirement(ctx, view, entry, at)
	if err != nil || proof == nil {
		return nil, err
	}
	plan := &MaskedEdgeSourceRetirement[K]{proof: proof, budget: budget, through: through}
	visitSuffix := func(bound *edgeSourceRetirementScan, visit func(SourceID, Source) error) error {
		fold := edgeSourceFold{retirement: bound, visit: func(id SourceID, source Source) error {
			if id.ContribID != ([24]byte{}) && cache.IsLiveAt(source.Expiration, at) {
				return visit(id, source)
			}
			return nil
		}}
		return scanSelectedEdgeSourcesAfter(ctx, view.Snapshot, selected, entry.Edge.LastOrdinal, through, &fold)
	}
	if budget.candidate != nil {
		if budget.candidate.db != view.db || budget.candidate.generation != view.Generation {
			return nil, ErrGenerationChanged
		}
		if err := sealSourceRetirement(ctx, view, proof); err != nil {
			return nil, err
		}
		plan.candidate, err = budget.candidate.capture(ctx, selected, proof.rawRevision, func(visit func(SourceID, Source) error) error {
			return visitSuffix(nil, visit)
		})
		if err != nil {
			return nil, err
		}
		return plan, nil
	}
	limit := int(min(budget.pairs, budget.bytes/pairBytes))
	scan := edgeSourceRetirementScan{limit: &limit}
	err = visitSuffix(&scan, func(id SourceID, source Source) error {
		plan.survivors = append(plan.survivors, SourceEntry{ID: id, Source: source})
		return nil
	})
	budget.pairs -= uint64(scan.seen)
	budget.bytes -= uint64(scan.seen) * pairBytes
	if err != nil {
		return nil, err
	}
	room := budget.stagedPairRoom(pairBytes)
	count := uint64(len(plan.survivors))
	var section sourceSurvivorSection
	if scan.deferred {
		plan.survivors = nil
		fingerprint := sha256.New()
		var record sourceSurvivorRecord
		err = visitSuffix(nil, func(id SourceID, source Source) error {
			if section.count == room {
				return ErrSourceRetirementStagedLimit
			}
			if err := record.set(id, source); err != nil {
				return err
			}
			fingerprint.Write(record[:])
			section.count++
			return nil
		})
		if err != nil {
			return nil, err
		}
		fingerprint.Sum(section.digest[:0])
		count = section.count
	}
	if count > room {
		return nil, ErrSourceRetirementStagedLimit
	}
	if err := sealSourceRetirement(ctx, view, proof); err != nil {
		return nil, err
	}
	if section.count != 0 {
		plan.section, err = budget.spool.append(ctx, view.db, section, func(visit func(SourceID, Source) error) error {
			return visitSuffix(nil, visit)
		})
		if err != nil {
			return nil, err
		}
	}
	budget.noteStagedPairs(pairBytes, count)
	if count != 0 {
		budget.db = view.db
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

var errLiveEdgeCreateSource = errors.New("Edge Create found a live Source")

// PlanEdgeCreateSourceReplacement proves Create's Source collision or absence
// on one certified cut. A positive witness can stop immediately. Absence
// requires complete Source coverage and may produce a retirement plan that
// installs the new Reset without deleting each elapsed Source in the writer.
func (r *Rows[K, V]) PlanEdgeCreateSourceReplacement(ctx context.Context, view *ReadView, entry EdgeEntry[K], at time.Time,
	stamp hlc.Timestamp, admit func(int) error,
) (bool, *MaskedEdgeSourceRetirement[K], error) {
	selected, err := r.edgeSourceScopeOnCut(ctx, view.Snapshot, view.Generation, entry.Key)
	if err != nil {
		return false, nil, err
	}
	if !selected.found || selected.header.edge != entry.Edge {
		return false, nil, ErrGenerationChanged
	}
	ready, err := view.Rows().hasSourceOrder()
	if err != nil {
		return false, nil, err
	}
	if !ready {
		return false, nil, fmt.Errorf("%w: Source order missing at Create cut", ErrInvalidRow)
	}
	prefix, err := selected.prefix(rowcodec.SourceOrderFamily)
	if err != nil {
		return false, nil, err
	}
	scan := edgeSourceRetirementScan{admit: admit}
	fold := edgeSourceFold{retirement: &scan, visit: func(_ SourceID, source Source) error {
		if cache.IsLiveAt(source.Expiration, at) {
			return errLiveEdgeCreateSource
		}
		return nil
	}}
	err = fold.scanRange(ctx, view.Snapshot, prefix, prefixBounds(prefix), entry.Edge.LastOrdinal, nil)
	if err == errLiveEdgeCreateSource {
		return true, nil, ctx.Err()
	}
	if err != nil {
		return false, nil, err
	}
	if selected.header.incarnation != 0 && view.db.lastRawRevision.Load() == 0 {
		if uint64(scan.seen) != selected.header.sourcePairs {
			return false, nil, fmt.Errorf("%w: Create Source membership differs from its order index", ErrInvalidRow)
		}
	} else if err := r.checkEdgeSourceRetirementCoverage(ctx, view.Snapshot, view.Generation, entry.Key, scan.seen, admit); err != nil {
		return false, nil, err
	}
	plan, err := r.prepareWholeEdgeSourceRetirement(ctx, view, entry, at)
	if plan != nil {
		plan.through = stamp
	}
	return false, plan, err
}

// StageMaskedEdgeSourceRetirement copies the sealed survivors into a fresh
// incarnation and queues the old scope's debt in the same writer. The writer
// never scans the old Source prefix. A surviving Delete retains its Edge
// without a replacement. A nil after header requires an empty postimage.
func (r *Rows[K, V]) StageMaskedEdgeSourceRetirement(ctx context.Context, b Writer, entry EdgeEntry[K],
	plan *MaskedEdgeSourceRetirement[K], after *Edge, replacement *Source,
) error {
	if plan == nil || plan.proof == nil || (after == nil) != (replacement == nil && !plan.HasSurvivors()) {
		return ErrInvalidRow
	}
	if plan.budget != nil && plan.budget.promoting {
		return ErrInvalidRow
	}
	if replacement != nil && (replacement.HLC != plan.through || !cache.IsLiveAt(replacement.Expiration, plan.proof.at)) {
		return ErrInvalidRow
	}
	return r.stageRetiredEdgeSourceScope(ctx, b, entry, plan.proof, after, plan.candidate, plan.CopiesSurvivors(), func(stage *EdgeSourceEdits) error {
		if replacement != nil {
			if err := stage.Replace(SourceID{}, nil, replacement); err != nil {
				return err
			}
		}
		if plan.candidate != nil {
			return nil
		}
		return plan.visit(ctx, func(id SourceID, source Source) error {
			return stage.Replace(id, nil, &source)
		})
	})
}
