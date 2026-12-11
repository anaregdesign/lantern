package graphstore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"iter"
	"math"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/lantern/core/hlc"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	"github.com/anaregdesign/tarp"
)

// EdgeSourceSelection captures the selected local Source namespace and its
// revision on a pinned cut. An absent Edge is also an exact selection.
type EdgeSourceSelection struct {
	db     *DB
	pair   rowcodec.EdgeTuple
	header selectedSourceHeader
	found  bool
}

// Header returns the logical header witnessed by the Source selection.
func (s EdgeSourceSelection) Header() (Edge, bool) { return s.header.edge, s.found }

// SelectedEdgeSources captures an Edge without reading Sources. The caller
// retains the read pin while using the selection for point or ordered reads.
func (r *Rows[K, V]) SelectedEdgeSources(ctx context.Context, view *ReadView, key EdgeKey[K]) (EdgeSourceSelection, error) {
	pair, err := r.edgeTuple(view.Generation, rowcodec.EdgeFamily, key)
	if err != nil {
		return EdgeSourceSelection{}, err
	}
	return readEdgeSourceSelection(ctx, view.db, view.Snapshot, pair)
}

// GetSelectedSource reads one identity from the Edge selected by the read pin.
func (r *Rows[K, V]) GetSelectedSource(ctx context.Context, view *ReadView, key EdgeKey[K], id SourceID) (Source, bool, error) {
	selection, err := r.SelectedEdgeSources(ctx, view, key)
	if err != nil || !selection.found {
		return Source{}, false, err
	}
	tuple, err := scopedSourceTuple(selection.pair, selection.header.incarnation, id)
	if err != nil {
		return Source{}, false, err
	}
	primary, err := tuple.PrimaryKey()
	if err != nil {
		return Source{}, false, err
	}
	value, err := tarpstorage.GraphRecords.Read(ctx, view.Snapshot, primary, func(n int64) error {
		if n != sourceSize {
			return fmt.Errorf("%w: invalid scoped Source size", ErrInvalidRow)
		}
		return nil
	})
	if errors.Is(err, tarp.ErrNotFound) {
		return Source{}, false, nil
	}
	if err != nil {
		return Source{}, false, err
	}
	source, err := id.decode(value)
	return source, err == nil, err
}

func readEdgeSourceSelection(ctx context.Context, db *DB, snap *tarp.Snapshot, pair rowcodec.EdgeTuple) (EdgeSourceSelection, error) {
	physical, err := rowcodec.EncodeEdgeKey(pair)
	if err != nil {
		return EdgeSourceSelection{}, err
	}
	header, found, err := readScopedEdgeSourceHeader(ctx, snap, physical)
	if err != nil {
		return EdgeSourceSelection{}, err
	}
	return EdgeSourceSelection{db: db, pair: pair, header: header, found: found}, nil
}

func readScopedEdgeSourceHeader(ctx context.Context, snap *tarp.Snapshot, key []byte) (selectedSourceHeader, bool, error) {
	return rowcodec.ReadSized(ctx, snap, key, decodeScopedEdge, nil, rowcodec.RequireValueWidth(scopedEdgeValueBytes, "scoped Edge header"))
}

// edgeSourceScopeOnCut accepts both shapes while the isolated format cutover
// is assembled. The legacy shape is removed when all writers are scoped.
func (r *Rows[K, V]) edgeSourceScopeOnCut(ctx context.Context, snap *tarp.Snapshot, generation uint64, key EdgeKey[K]) (EdgeSourceSelection, error) {
	return r.edgeSourceProbeScopeOnCut(ctx, snap, generation, key, nil)
}

func (r *Rows[K, V]) edgeSourceProbeScopeOnCut(ctx context.Context, snap *tarp.Snapshot, generation uint64, key EdgeKey[K], admit func(int) error) (EdgeSourceSelection, error) {
	pair, err := r.edgeTuple(generation, rowcodec.EdgeFamily, key)
	if err != nil {
		return EdgeSourceSelection{}, err
	}
	if admit != nil {
		width := rowcodec.EdgeKeyBytes(pair)
		// The header lookup and both seek bounds, including the scoped
		// incarnation and optional local-ordinal prefix byte.
		if err := admit(width + scopedEdgeValueBytes + 2*(width+8+1)); err != nil {
			return EdgeSourceSelection{}, err
		}
	}
	physical, err := rowcodec.EncodeEdgeKey(pair)
	if err != nil {
		return EdgeSourceSelection{}, err
	}
	selected := EdgeSourceSelection{pair: pair}
	selected.header, selected.found, err = readEdgeSourceHeader(ctx, snap, physical, nil)
	return selected, err
}

func readEdgeSourceHeader(ctx context.Context, snap *tarp.Snapshot, key []byte, charge func(int) error) (selectedSourceHeader, bool, error) {
	return rowcodec.ReadSized(ctx, snap, key, decodeSourceSelectionHeader, charge, checkEdgeValueWidth)
}

func decodeSourceSelectionHeader(value []byte) (selectedSourceHeader, error) {
	if len(value) == scopedEdgeValueBytes {
		return decodeScopedEdge(value)
	}
	edge, err := decodeEdge(value)
	return selectedSourceHeader{edge: edge}, err
}

func sourcePrefix(pair rowcodec.EdgeTuple, family byte, incarnation uint64) ([]byte, error) {
	if incarnation != 0 {
		return rowcodec.SourceScopePrefix(pair, family, incarnation)
	}
	pair.Header.Family = family
	return rowcodec.EncodeEdgeKey(pair)
}

func (s EdgeSourceSelection) prefix(family byte) ([]byte, error) {
	return sourcePrefix(s.pair, family, s.header.incarnation)
}

// physicalSourceTuple is also used to decode the primary family in order
// builds and Snapshot comparison. Contribution tombstone keys stay unchanged.
type physicalSourceTuple struct{ rowcodec.ScopedSourceTuple }

func (t physicalSourceTuple) PrimaryKey() ([]byte, error) {
	if t.Incarnation == 0 {
		legacy := rowcodec.SourceTuple{Edge: t.Edge, Kind: t.Kind, Identity: t.Identity}
		legacy.Edge.Header.Family = rowcodec.SourceFamily
		return rowcodec.SourceTupleCodec.Encode(legacy)
	}
	return t.ScopedSourceTuple.PrimaryKey()
}

func (t physicalSourceTuple) OrderKey(stamp hlc.Timestamp) ([]byte, error) {
	if t.Incarnation == 0 {
		legacy := rowcodec.SourceTuple{Edge: t.Edge, Kind: t.Kind, Identity: t.Identity}
		return legacy.OrderKey(stamp)
	}
	return t.ScopedSourceTuple.OrderKey(stamp)
}

func (s EdgeSourceSelection) sourceTuple(id SourceID) (physicalSourceTuple, error) {
	tuple, err := scopedSourceTuple(s.pair, s.header.incarnation, id)
	return physicalSourceTuple{tuple}, err
}

func oneSourceRange(bounds scanBounds) iter.Seq2[scanBounds, error] {
	return func(yield func(scanBounds, error) bool) {
		yield(bounds, nil)
	}
}

// sourceRanges subtracts detached scopes in physical order. Seek to the
// first candidate descriptor and also check its predecessor, which can
// contain a resumed lower bound inside its Source scope.
func sourceRanges(ctx context.Context, snap *tarp.Snapshot, gen uint64, family byte, bounds scanBounds) (iter.Seq2[scanBounds, error], error) {
	return sourceRangesWithProgress(ctx, snap, gen, family, bounds, nil)
}

type sourceRangeProgress struct {
	resumeAfterScope bool
	admit            func(int64) error
	skip             func(upper []byte) bool
}

func sourceRangesWithProgress(ctx context.Context, snap *tarp.Snapshot, gen uint64, family byte, bounds scanBounds, progress *sourceRangeProgress) (iter.Seq2[scanBounds, error], error) {
	head, err := readManifest(ctx, snap)
	if err != nil {
		return nil, err
	}
	if head.sourceRetirement != gen {
		return oneSourceRange(bounds), nil
	}
	ledger, err := readSourceRetirementLedger(ctx, snap, head)
	if err != nil {
		return nil, err
	}
	return sourcesOutsideRetirement(ctx, snap, ledger, family, bounds, progress)
}

func sourcesOutsideRetirement(ctx context.Context, snap *tarp.Snapshot, ledger sourceRetirementLedger, family byte, bounds scanBounds, progress *sourceRangeProgress) (iter.Seq2[scanBounds, error], error) {
	prefix, err := sourceRetirementPrefix(ledger.generation)
	if err != nil {
		return nil, err
	}
	_, upper := tarp.PrefixRange(prefix)
	start := bytes.Clone(bounds.lower)
	start[9] = rowcodec.SourceRetirementFamily
	if bytes.Equal(start, prefix) {
		start = append(start, 0)
	}
	admit := retireDescriptorKeyAdmission
	if progress != nil {
		admit = func(width int) error {
			if err := retireDescriptorKeyAdmission(width); err != nil {
				return err
			}
			// The descriptor, translated prefix and both range bounds
			// can coexist with the descriptor value.
			return progress.admit(4*int64(width) + sourceRetirementFieldsBytes)
		}
	}
	return func(yield func(scanBounds, error) bool) {
		lower := bounds.lower
		exclude := func(key []byte) bool {
			masked := bytes.Clone(key)
			masked[9] = family
			retired := prefixBounds(masked)
			if bytes.Compare(retired.lower, bounds.upper) >= 0 {
				return false
			}
			if bytes.Compare(retired.upper, lower) <= 0 {
				return true
			}
			if err := checkRetiredSourceScope(ctx, snap, ledger.generation, key, progress); err != nil {
				yield(scanBounds{}, err)
				lower = bounds.upper
				return false
			}
			if bytes.Compare(lower, retired.lower) < 0 && !yield(scanBounds{lower, retired.lower}, nil) {
				lower = bounds.upper
				return false
			}
			lower = retired.upper
			if progress != nil && !progress.skip(lower) {
				lower = bounds.upper
				return false
			}
			return bytes.Compare(lower, bounds.upper) < 0
		}
		// Source scope prefixes are disjoint. An inclusive continuation at
		// a skipped scope's upper bound is never inside a preceding scope.
		if progress == nil || !progress.resumeAfterScope {
			for key, err := range tarpstorage.GraphRecords.Keys(ctx, snap, append(prefix, 0), start, admit, tarp.WithReverse()) {
				if err != nil {
					yield(scanBounds{}, err)
					return
				}
				if !exclude(key) {
					return
				}
				break
			}
		}
		for key, err := range tarpstorage.GraphRecords.Keys(ctx, snap, start, upper, admit) {
			if err != nil {
				yield(scanBounds{}, err)
				return
			}
			if !exclude(key) {
				break
			}
		}
		if bytes.Compare(lower, bounds.upper) < 0 {
			yield(scanBounds{lower, bounds.upper}, nil)
		}
	}, nil
}

func checkRetiredSourceScope(ctx context.Context, snap *tarp.Snapshot, generation uint64, key []byte, progress *sourceRangeProgress) error {
	value, err := tarpstorage.GraphRecords.Read(ctx, snap, key, retirementRecordAdmission)
	if err != nil {
		return err
	}
	debt, err := decodeSourceRetirementDebt(key, value, generation)
	if err != nil {
		return err
	}
	edgeTuple := key[:len(key)-8]
	if progress != nil {
		if err := progress.admit(int64(len(edgeTuple)) + scopedEdgeValueBytes); err != nil {
			return err
		}
	}
	edgeKey := bytes.Clone(edgeTuple)
	edgeKey[1+8] = rowcodec.EdgeFamily
	header, found, err := readScopedEdgeSourceHeader(ctx, snap, edgeKey)
	if err != nil {
		return err
	}
	if found && header.incarnation == debt.incarnation {
		return fmt.Errorf("%w: Edge still selects its retired Sources", ErrInvalidManifest)
	}
	return nil
}

type activeSourceWriter interface {
	Writer
	sourceWriteCut() (*DB, *tarp.Snapshot, uint64)
}

// unwrapGraphWriter locates storage ownership through observation adapters.
// Actual row edits still use the outer writer.
func unwrapGraphWriter(writer Writer) Writer {
	for {
		adapter, ok := writer.(interface{ underlyingGraphWriter() Writer })
		if !ok {
			return writer
		}
		writer = adapter.underlyingGraphWriter()
	}
}

func (b *boundedUpdate) sourceWriteCut() (*DB, *tarp.Snapshot, uint64) {
	return b.db, b.snapshot, b.generation
}

func (p *rowUpdate) sourceWriteCut() (*DB, *tarp.Snapshot, uint64) {
	return p.db, p.snapshot, p.generation
}

// activeSourceRevision binds ordinary row helpers to the same manifest and
// selected header as StageEdgeSources. A hidden generation builds each Edge
// in its own fixed initial incarnation.
func (r *Rows[K, V]) activeSourceRevision(ctx context.Context, writer Writer, generation uint64, key EdgeKey[K]) (EdgeSourceSelection, uint64, error) {
	bound := unwrapGraphWriter(writer)
	owner, ok := bound.(activeSourceWriter)
	if !ok {
		pair, err := r.edgeTuple(generation, rowcodec.EdgeFamily, key)
		if err != nil {
			return EdgeSourceSelection{}, 0, err
		}
		selected := EdgeSourceSelection{pair: pair}
		if hidden, ok := bound.(interface{ sourceGeneration() uint64 }); ok {
			if hidden.sourceGeneration() != generation {
				return EdgeSourceSelection{}, 0, ErrGenerationChanged
			}
			selected.header.incarnation = 1
			return selected, 1, nil
		}
		return selected, 0, nil
	}
	_, snap, actual := owner.sourceWriteCut()
	if snap == nil || actual != generation {
		return EdgeSourceSelection{}, 0, ErrGenerationChanged
	}
	selected, err := r.edgeSourceScopeOnCut(ctx, snap, generation, key)
	if err != nil {
		return EdgeSourceSelection{}, 0, err
	}
	head, err := readManifest(ctx, snap)
	if err != nil {
		return EdgeSourceSelection{}, 0, err
	}
	if head.active != generation || head.revision == math.MaxUint64 || selected.header.revision > head.revision {
		return EdgeSourceSelection{}, 0, ErrGenerationChanged
	}
	revision := head.revision + 1
	if !selected.found {
		selected.header.incarnation = revision
	}
	if selected.header.incarnation == 0 {
		revision = 0
	}
	return selected, revision, nil
}

func (b *GenerationBatch) sourceGeneration() uint64  { return b.ID() }
func (w *generationWriter) sourceGeneration() uint64 { return w.id }

func (r *Rows[K, V]) sourceTupleForWriter(writer Writer, generation uint64, key EdgeKey[K], id SourceID) (physicalSourceTuple, error) {
	selected, _, err := r.activeSourceRevision(context.Background(), writer, generation, key)
	if err != nil {
		return physicalSourceTuple{}, err
	}
	return selected.sourceTuple(id)
}

func (r *Rows[K, V]) edgeValueForWriter(writer Writer, generation uint64, key EdgeKey[K], edge Edge) ([]byte, error) {
	selected, revision, err := r.activeSourceRevision(context.Background(), writer, generation, key)
	if err != nil {
		return nil, err
	}
	if revision == 0 {
		return encodeEdge(edge), nil
	}
	selected.header.edge, selected.header.revision = edge, revision
	return encodeScopedEdge(selected.header), nil
}

// TouchEdgeSourceRevision co-stages the unchanged logical header after a
// primary/order change when the caller will not otherwise write that header.
// Existing ownership rules may rebase a logical effect before calling this
// method. The revision belongs to the selected writer cut, not that effect's
// original read or WAL record.
func (r *Rows[K, V]) TouchEdgeSourceRevision(ctx context.Context, writer Writer, generation uint64, key EdgeKey[K], expected Edge) error {
	selected, revision, err := r.activeSourceRevision(ctx, writer, generation, key)
	if err != nil || revision == 0 {
		return err
	}
	if !selected.found || selected.header.edge != expected {
		return ErrGenerationChanged
	}
	physical, err := rowcodec.EncodeEdgeKey(selected.pair)
	if err != nil {
		return err
	}
	selected.header.revision = revision
	writer.Put(physical, encodeScopedEdge(selected.header))
	return nil
}

// EdgeSourceEdits lends one exact Source incarnation for the current writer
// callback. SourceID retains its logical meaning within that incarnation.
type EdgeSourceEdits struct {
	writer      Writer
	pair        rowcodec.EdgeTuple
	incarnation uint64
}

// Replace writes the exact primary and derived order change within this scope.
func (b *EdgeSourceEdits) Replace(id SourceID, before, after *Source) error {
	if b.writer == nil {
		return fmt.Errorf("%w: Source write scope released", ErrInvalidRow)
	}
	tuple, err := scopedSourceTuple(b.pair, b.incarnation, id)
	if err != nil {
		return err
	}
	primary, err := tuple.PrimaryKey()
	if err != nil {
		return err
	}
	return replaceSourceRow(b.writer, tuple.Kind, primary, tuple.OrderKey, before, after)
}

func scopedSourceTuple(pair rowcodec.EdgeTuple, incarnation uint64, id SourceID) (rowcodec.ScopedSourceTuple, error) {
	kind, identity, err := id.diskIdentity()
	return rowcodec.ScopedSourceTuple{Edge: pair, Incarnation: incarnation, Kind: kind, Identity: identity}, err
}

// StageEdgeSources binds the Source edits to the physical writer preimage.
// The nil expected value accepts this writer cut, while a prior selection
// must still describe the same database, generation, Edge and Source revision.
// A nil after removes the Edge header after the caller stages Source removal.
func (r *Rows[K, V]) StageEdgeSources(ctx context.Context, writer Writer, key EdgeKey[K], expected *EdgeSourceSelection, after *Edge, edit func(*EdgeSourceEdits) error) error {
	owner, ok := unwrapGraphWriter(writer).(activeSourceWriter)
	if !ok {
		return fmt.Errorf("%w: Source changes require an active graph writer", ErrInvalidRow)
	}
	db, snap, generation := owner.sourceWriteCut()
	if db == nil || snap == nil {
		return fmt.Errorf("%w: Source writer has no selected cut", ErrInvalidRow)
	}
	pair, err := r.edgeTuple(generation, rowcodec.EdgeFamily, key)
	if err != nil {
		return err
	}
	selected, err := readEdgeSourceSelection(ctx, db, snap, pair)
	if err != nil {
		return err
	}
	if expected != nil && selected != *expected {
		return ErrGenerationChanged
	}
	head, err := readManifest(ctx, snap)
	if err != nil {
		return err
	}
	if head.active != generation || head.revision == math.MaxUint64 {
		return ErrGenerationChanged
	}
	incarnation, revision := selected.header.incarnation, head.revision+1
	if selected.found && selected.header.revision > head.revision {
		return fmt.Errorf("%w: Source revision is ahead of the writer cut", ErrInvalidRow)
	}
	if !selected.found {
		if after == nil {
			return fmt.Errorf("%w: Source deletion has no selected Edge", ErrInvalidRow)
		}
		incarnation = revision
	}
	return r.stageEdgeSourceRows(writer, key, pair, incarnation, revision, after, edit)
}

func (r *Rows[K, V]) stageEdgeSourceRows(writer Writer, key EdgeKey[K], pair rowcodec.EdgeTuple, incarnation, revision uint64, after *Edge, edit func(*EdgeSourceEdits) error) error {
	stage := EdgeSourceEdits{writer: writer, pair: pair, incarnation: incarnation}
	defer func() { stage.writer = nil }()
	if edit != nil {
		if err := edit(&stage); err != nil {
			return err
		}
	}
	generation := pair.Header.Generation
	if after == nil {
		return r.DeleteEdge(writer, generation, key)
	}
	primary, incoming, err := r.edgeKeys(generation, key)
	if err != nil {
		return err
	}
	writer.Put(primary, encodeScopedEdge(selectedSourceHeader{edge: *after, incarnation: incarnation, revision: revision}))
	writer.Put(incoming, nil)
	return nil
}
