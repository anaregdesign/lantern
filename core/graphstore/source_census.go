package graphstore

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"iter"
	"maps"
	"math"
	"slices"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/lantern/core/graphstore/internal/rowrun"
	"github.com/anaregdesign/tarp"
)

type sourcePresenceDelta struct {
	key         string
	incarnation uint64
	added       uint64
	removed     uint64
}

func isGraphRowFamily(key string, family byte) bool {
	return len(key) > rowRunKeyHeaderBytes && key[0] == rowcodec.GraphDomain && key[rowRunKeyHeaderBytes-1] == family
}

// sourcePresenceDeltas consumes final primary edits in their existing physical
// order. Replacement at the same identity changes no pair count.
func sourcePresenceDeltas(ctx context.Context, snap *tarp.Snapshot, rows iter.Seq2[rowrun.Edit, error]) iter.Seq2[sourcePresenceDelta, error] {
	return func(yield func(sourcePresenceDelta, error) bool) {
		var delta sourcePresenceDelta
		for row, err := range rows {
			if err != nil {
				yield(sourcePresenceDelta{}, err)
				return
			}
			if !isGraphRowFamily(row.Key, rowcodec.SourceFamily) {
				continue
			}
			raw := []byte(row.Key)
			tuple, err := rowcodec.ScopedSourceTupleCodec.Decode(raw)
			if err != nil {
				// Standalone raw row fixtures may use the unscoped shape.
				// It has no certified incarnation to count.
				if _, unscoped := rowcodec.SourceTupleCodec.Decode(raw); unscoped == nil {
					continue
				}
				yield(sourcePresenceDelta{}, fmt.Errorf("%w: decode Source census key: %w", ErrInvalidRow, err))
				return
			}
			key := raw[:len(raw)-8-rowcodec.SourceIdentitySize]
			key[rowRunKeyHeaderBytes-1] = rowcodec.EdgeFamily
			if delta.key != string(key) || delta.incarnation != tuple.Incarnation {
				if delta.key != "" && !yield(delta, nil) {
					return
				}
				delta = sourcePresenceDelta{key: string(key), incarnation: tuple.Incarnation}
			}
			before, err := rowExists(ctx, snap, row.Key)
			if err != nil {
				yield(sourcePresenceDelta{}, err)
				return
			}
			switch {
			case before && row.Deleted:
				delta.removed++
			case !before && !row.Deleted:
				delta.added++
			}
		}
		if delta.key != "" {
			yield(delta, nil)
		}
	}
}

func sourceHeaderEdits(rows iter.Seq2[rowrun.Edit, error]) iter.Seq2[rowrun.Edit, error] {
	return func(yield func(rowrun.Edit, error) bool) {
		for row, err := range rows {
			if err == nil && !isGraphRowFamily(row.Key, rowcodec.EdgeFamily) {
				continue
			}
			if !yield(row, err) || err != nil {
				return
			}
		}
	}
}

// countedSourceHeaders merges two views of the same coalesced plan. It retains
// one Edge header and one Source delta regardless of the number of buckets.
func countedSourceHeaders(ctx context.Context, snap *tarp.Snapshot, rows func() iter.Seq2[rowrun.Edit, error], nextRevision uint64,
	seeds map[string]sourceRetirementDebt,
) iter.Seq2[rowrun.Edit, error] {
	return func(yield func(rowrun.Edit, error) bool) {
		nextEdit, stopEdits := iter.Pull2(sourceHeaderEdits(rows()))
		defer stopEdits()
		nextDelta, stopDeltas := iter.Pull2(sourcePresenceDeltas(ctx, snap, rows()))
		defer stopDeltas()
		edit, editErr, hasEdit := nextEdit()
		delta, deltaErr, hasDelta := nextDelta()
		for hasEdit || hasDelta {
			if err := errors.Join(editErr, deltaErr); err != nil {
				yield(rowrun.Edit{}, err)
				return
			}
			var plan rowrun.Edit
			key := delta.key
			if hasEdit && (!hasDelta || edit.Key <= key) {
				key, plan = edit.Key, edit
				edit, editErr, hasEdit = nextEdit()
			}
			before, _, countErr := readEdgeSourceHeader(ctx, snap, []byte(key), nil)
			if countErr != nil {
				yield(rowrun.Edit{}, countErr)
				return
			}
			after := before
			if plan.Key != "" {
				switch {
				case plan.Deleted:
					after = selectedSourceHeader{}
				default:
					after, countErr = decodeSourceSelectionHeader(plan.Value)
				}
			}
			if countErr != nil {
				yield(rowrun.Edit{}, countErr)
				return
			}
			scopeCount := uint64(0)
			if seed, found := seeds[key]; found {
				if after.incarnation != seed.incarnation || after.incarnation == before.incarnation {
					yield(rowrun.Edit{}, fmt.Errorf("%w: Source candidate census lacks its selector", ErrInvalidRow))
					return
				}
				scopeCount = seed.pairs
			} else if after.incarnation == before.incarnation {
				scopeCount = before.sourcePairs
			}
			for hasDelta && deltaErr == nil && delta.key == key {
				switch {
				case after.incarnation != 0 && delta.incarnation == after.incarnation:
					scopeCount, countErr = applySourceCount(scopeCount, delta)
				case after.incarnation == 0 && delta.incarnation == before.incarnation && delta.added == 0:
					var remaining uint64
					remaining, countErr = applySourceCount(before.sourcePairs, delta)
					if countErr == nil && remaining != 0 {
						countErr = fmt.Errorf("%w: Source census leaves rows behind a removed Edge", ErrInvalidRow)
					}
				default:
					countErr = fmt.Errorf("%w: Source census edit outside the selected incarnation", ErrInvalidRow)
				}
				if countErr != nil {
					yield(rowrun.Edit{}, countErr)
					return
				}
				delta, deltaErr, hasDelta = nextDelta()
			}
			if after.incarnation == 0 || after.sourcePairs == scopeCount {
				continue
			}
			after.sourcePairs = scopeCount
			after.revision = nextRevision
			if !yield(rowrun.Edit{Key: key, Value: encodeScopedEdge(after)}, nil) {
				return
			}
		}
	}
}

func applySourceCount(count uint64, delta sourcePresenceDelta) (uint64, error) {
	if delta.removed > count || delta.added > math.MaxUint64-(count-delta.removed) {
		return 0, fmt.Errorf("%w: Source census exceeds its count range", ErrInvalidRow)
	}
	return count - delta.removed + delta.added, nil
}

func (b *boundedUpdate) noteSourceCensus(key, value []byte, deleted bool) {
	switch {
	case isGraphRowFamily(string(key), rowcodec.EdgeFamily):
		value = bytes.Clone(value)
	case isGraphRowFamily(string(key), rowcodec.SourceFamily):
		value = nil
	default:
		return
	}
	if b.sourceCensus == nil {
		b.sourceCensus = make(map[string]rowrun.Edit)
	}
	encoded := string(key)
	b.sourceCensus[encoded] = rowrun.Edit{Key: encoded, Value: value, Deleted: deleted}
}

func (b *boundedUpdate) finishSourceCensus(nextRevision uint64) error {
	edits := b.sourceCensus
	b.sourceCensus = nil
	if len(edits) == 0 {
		return nil
	}
	keys := slices.Sorted(maps.Keys(edits))
	rows := func() iter.Seq2[rowrun.Edit, error] {
		return func(yield func(rowrun.Edit, error) bool) {
			for _, key := range keys {
				if !yield(edits[key], nil) {
					return
				}
			}
		}
	}
	for edit, err := range countedSourceHeaders(b.ctx, b.snapshot, rows, nextRevision, b.seeds) {
		if err != nil {
			return err
		}
		if !b.fits([]byte(edit.Key), edit.Value) {
			return b.err
		}
		b.batch.Put([]byte(edit.Key), edit.Value)
	}
	return b.ctx.Err()
}

func (p *rowUpdate) finishSourceCensus(ctx context.Context, nextRevision uint64) error {
	rows := countedSourceHeaders(ctx, p.snapshot, p.sorter.Rows, nextRevision, p.seeds)
	var small []rowrun.Edit
	spilled := p.sorter.Spilled()
	for edit, err := range rows {
		if err != nil {
			return err
		}
		if !spilled {
			// The bounded resident plan may be spilled by the correction.
			// Finish walking it before appending any new rows.
			small = append(small, edit)
			continue
		}
		// A sealed run remains immutable until the caller next seals it.
		p.Put([]byte(edit.Key), edit.Value)
		if p.err != nil {
			return p.err
		}
	}
	for _, edit := range small {
		p.Put([]byte(edit.Key), edit.Value)
		if p.err != nil {
			return p.err
		}
	}
	return ctx.Err()
}

// buildSourceCensus finalizes the hidden image on one pinned cut. The
// builder may flush an arbitrary number of chunks across a single Edge.
func (g *Generation) buildSourceCensus(ctx context.Context) error {
	db := g.db
	db.mu.Lock()
	if err := g.checkBaseLocked(); err != nil {
		db.mu.Unlock()
		return err
	}
	if g.sourceCensusReady {
		db.mu.Unlock()
		return ctx.Err()
	}
	if g.sourceCensusBuilding || g.graphSeal != generationGraphOpen {
		db.mu.Unlock()
		return ErrGenerationGraphUnverified
	}
	snap, err := db.derivedBuildSnapshot(ctx)
	if err != nil {
		db.mu.Unlock()
		return err
	}
	g.sourceCensusBuilding = true
	db.mu.Unlock()

	build := buildHiddenSourceCensus(ctx, snap, g.id, func(writer *generationWriter) error {
		writer.sourceCensus = true
		return g.applyBatch(ctx, writer)
	})
	build = errors.Join(build, snap.Close())
	db.mu.Lock()
	defer db.mu.Unlock()
	g.sourceCensusBuilding = false
	if build != nil {
		return build
	}
	if err := g.checkBaseLocked(); err != nil {
		return err
	}
	g.sourceCensusReady = true
	return ctx.Err()
}

func buildHiddenSourceCensus(ctx context.Context, snap *tarp.Snapshot, gen uint64, apply func(*generationWriter) error) error {
	edgePrefix, err := rowcodec.FamilyPrefix(gen, rowcodec.EdgeFamily)
	if err != nil {
		return err
	}
	sources, err := rowcodec.FamilyPrefix(gen, rowcodec.SourceFamily)
	if err != nil {
		return err
	}
	next, stop := iter.Pull2(snap.KeysPrefix(ctx, sources))
	defer stop()
	physical, sourceErr, more := next()
	builder := newGenerationBatch(ctx, gen, 512, 1<<20, apply)
	for row, err := range rowcodec.ScanSized(ctx, snap, snap.KeysPrefix(ctx, edgePrefix), checkEdgeValueWidth) {
		if err != nil {
			return err
		}
		// The cursors already matched the generation and family. Compare
		// the ordered tuple in place, followed by its optional incarnation.
		edge := row.Key[len(edgePrefix):]
		if err := rowcodec.ValidateEdgeKeyFields(edge); err != nil {
			return fmt.Errorf("invalid hidden Source census owner: %w", err)
		}
		header, err := decodeSourceSelectionHeader(row.Value)
		if err != nil {
			return err
		}
		var incarnation [8]byte
		scope := incarnation[:0]
		if header.incarnation != 0 {
			scope = binary.BigEndian.AppendUint64(scope, header.incarnation)
		}
		var count uint64
		for more && sourceErr == nil {
			source := physical[len(sources):]
			order := bytes.Compare(source[:min(len(source), len(edge))], edge)
			if order == 0 {
				rest := source[len(edge):]
				order = bytes.Compare(rest[:min(len(rest), len(scope))], scope)
			}
			if order > 0 {
				break
			}
			if order < 0 {
				return fmt.Errorf("%w: hidden Source without a selected incarnation", ErrInvalidRow)
			}
			if len(source) != len(edge)+len(scope)+rowcodec.SourceIdentitySize || count == math.MaxUint64 {
				return fmt.Errorf("%w: invalid hidden Source census row", ErrInvalidRow)
			}
			count++
			physical, sourceErr, more = next()
		}
		if sourceErr != nil {
			return sourceErr
		}
		if header.incarnation != 0 && count != header.sourcePairs {
			header.sourcePairs = count
			if err := builder.stage(row.Key, encodeScopedEdge(header), false); err != nil {
				return err
			}
		}
	}
	if sourceErr != nil {
		return sourceErr
	}
	if more {
		return fmt.Errorf("%w: hidden Source without an Edge", ErrInvalidRow)
	}
	return builder.Flush()
}
