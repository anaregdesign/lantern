package graphstore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graph"
	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/lantern/core/hlc"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	"github.com/anaregdesign/tarp"
)

// GraphSourceInsertions describes exact explicit Source inserts. The caller
// must keep their lookup stable until comparison ends.
type GraphSourceInsertions struct {
	count    int
	matches  func(tarp.Entry) bool
	complete func() bool
}

// SourceInsertions binds the canonical primary and order rows for count
// distinct Contribution identities on one existing Edge.
func (r *Rows[K, V]) SourceInsertions(gen uint64, key EdgeKey[K], count int, lookup func([24]byte) (Source, bool)) (*GraphSourceInsertions, error) {
	if lookup == nil {
		return nil, ErrInvalidRow
	}
	return r.SourceInsertionsForEdges(gen, []EdgeKey[K]{key}, count, func(_ EdgeKey[K], id [24]byte) (Source, bool) {
		return lookup(id)
	})
}

// SourceInsertionsForEdges binds only the affected Edge prefixes. Count is
// the number of distinct (Edge, Contribution) identities across those keys.
func (r *Rows[K, V]) SourceInsertionsForEdges(gen uint64, keys []EdgeKey[K], count int, lookup func(EdgeKey[K], [24]byte) (Source, bool)) (*GraphSourceInsertions, error) {
	if len(keys) == 0 || count < len(keys) || count > math.MaxInt/2 || lookup == nil {
		return nil, ErrInvalidRow
	}
	prefixes := make(map[string]EdgeKey[K], len(keys)*2)
	for _, key := range keys {
		for _, family := range [...]byte{rowcodec.SourceFamily, rowcodec.SourceOrderFamily} {
			raw, err := r.edgeKey(gen, family, key)
			if err != nil {
				return nil, err
			}
			prefix := string(raw)
			if _, duplicate := prefixes[prefix]; duplicate {
				return nil, ErrInvalidRow
			}
			prefixes[prefix] = key
		}
	}
	return &GraphSourceInsertions{count: 2 * count, matches: func(row tarp.Entry) bool {
		const familyOffset = 1 + 8 // graph domain followed by the generation ID
		if len(row.Key) <= familyOffset {
			return false
		}
		family := row.Key[familyOffset]
		suffix := rowcodec.SourceIdentitySize
		switch family {
		case rowcodec.SourceFamily:
		case rowcodec.SourceOrderFamily:
			suffix += rowcodec.HLCSize
			if len(row.Value) != 0 {
				return false
			}
		default:
			return false
		}
		if len(row.Key) <= familyOffset+suffix {
			return false
		}
		prefix, id := row.Key[:len(row.Key)-suffix], row.Key[len(row.Key)-rowcodec.SourceIdentitySize:]
		key, bound := prefixes[string(prefix)]
		if !bound || id[0] != rowcodec.ExplicitSource {
			return false
		}
		contribution := [24]byte(id[1:])
		if contribution == ([24]byte{}) {
			return false
		}
		want, ok := lookup(key, contribution)
		if !ok || want.DerivedAggregate {
			return false
		}
		if family == rowcodec.SourceFamily {
			return bytes.Equal(row.Value, encodeSource(want))
		}
		stamp := row.Key[len(prefix) : len(prefix)+rowcodec.HLCSize]
		var scratch [rowcodec.HLCSize]byte
		return bytes.Equal(stamp, rowcodec.AppendSourceOrderStamp(scratch[:0], want.HLC))
	}}, nil
}

// Snapshot Source-append proofs are deliberately small. Exceeding either
// limit leaves the ordinary detached Snapshot restore available.
const (
	MaxSnapshotSourceAppends        = 512
	MaxSnapshotSourceAppendKeyBytes = 4 << 20
)

func snapshotSourceAppendPairBytes(primaryKeyBytes int) int {
	return primaryKeyBytes*2 + rowcodec.HLCSize
}

type snapshotSourceProofBudget struct {
	count, keyBytes int
}

func (b *snapshotSourceProofBudget) reserve(keyBytes int) bool {
	if b.count == MaxSnapshotSourceAppends || keyBytes > MaxSnapshotSourceAppendKeyBytes-b.keyBytes {
		return false
	}
	b.count++
	b.keyBytes += keyBytes
	return true
}

// CompareGraphSourceAppends compares staged with active, allowing only exact
// canonical primary/order pairs for additional explicit Sources that are
// still live at the Snapshot application time.
// Counts are per Edge and are populated only on complete equality. The
// caller must separately certify the active projection and unchanged headers.
func (r *Rows[K, V]) CompareGraphSourceAppends(
	ctx context.Context, staged, active GenerationRows, at time.Time,
) (map[EdgeKey[K]]int, bool, error) {
	return r.compareWithGraphSourceAppends(staged.ID(), at, nil, func(inserts *GraphSourceInsertions) (bool, error) {
		return staged.compareGraphRecords(ctx, active, inserts, nil)
	})
}

func (r *Rows[K, V]) compareWithGraphSourceAppends(
	generation uint64, at time.Time, accept func(EdgeKey[K], SourceEntry) bool, compare func(*GraphSourceInsertions) (bool, error),
) (map[EdgeKey[K]]int, bool, error) {
	return r.compareWithGraphSourceAppendBudget(generation, at, &snapshotSourceProofBudget{}, accept, compare)
}

func (r *Rows[K, V]) compareWithGraphSourceAppendBudget(
	generation uint64, at time.Time, budget *snapshotSourceProofBudget,
	accept func(EdgeKey[K], SourceEntry) bool, compare func(*GraphSourceInsertions) (bool, error),
) (map[EdgeKey[K]]int, bool, error) {
	var counts map[EdgeKey[K]]int
	var pending map[string]struct{}
	const familyOffset = 1 + 8 // domain + generation prefix
	insertions := &GraphSourceInsertions{
		count:    MaxSnapshotSourceAppends * 2,
		complete: func() bool { return len(pending) == 0 },
		matches: func(row tarp.Entry) bool {
			if len(row.Key) <= familyOffset {
				return false
			}
			switch row.Key[familyOffset] {
			case rowcodec.SourceFamily:
				if !budget.reserve(snapshotSourceAppendPairBytes(len(row.Key))) {
					return false
				}
				tuple, entry, err := decodeSourceRow(row)
				if err != nil || entry.ID.ContribID == ([24]byte{}) || !cache.IsLiveAt(entry.Source.Expiration, at) ||
					entry.Source.HLC == (hlc.Timestamp{}) || math.IsNaN(float64(entry.Source.Weight)) ||
					math.IsInf(float64(entry.Source.Weight), 0) || !bytes.Equal(row.Value, encodeSource(entry.Source)) {
					return false
				}
				key, err := r.decodeEdgeKey(tuple.Edge)
				if err != nil {
					return false
				}
				pair, err := r.edgeTuple(generation, rowcodec.SourceFamily, key)
				if err != nil || pair != tuple.Edge {
					return false
				}
				primary, err := tuple.PrimaryKey()
				if err != nil || !bytes.Equal(primary, row.Key) {
					return false
				}
				order, err := tuple.OrderKey(entry.Source.HLC)
				if err != nil {
					return false
				}
				if accept != nil && !accept(key, entry) {
					return false
				}
				if pending == nil {
					pending = make(map[string]struct{})
					counts = make(map[EdgeKey[K]]int)
				}
				pending[string(order)] = struct{}{}
				counts[key]++
				return true
			case rowcodec.SourceOrderFamily:
				if _, expected := pending[string(row.Key)]; !expected || len(row.Value) != 0 {
					return false
				}
				delete(pending, string(row.Key))
				return true
			default:
				return false
			}
		},
	}
	matches, err := compare(insertions)
	if err != nil || !matches {
		return nil, false, err
	}
	return counts, true, nil
}

// ReplaceSource co-stages a canonical Source and its ordering key. Before
// describes this identity on the read cut. A nil value means absence.
// On the active cut the caller must publish or retire the Edge header, or
// touch its Source revision in the same transaction. StageEdgeSources owns
// both the Source edits and the header when they can be prepared together.
func (r *Rows[K, V]) ReplaceSource(b Writer, gen uint64, key EdgeKey[K], id SourceID, before, after *Source) error {
	tuple, err := r.sourceTupleForWriter(b, gen, key, id)
	if err != nil {
		return err
	}
	primary, err := tuple.PrimaryKey()
	if err != nil {
		return err
	}
	return replaceSourceRow(b, tuple.Kind, primary, tuple.OrderKey, before, after)
}

func replaceSourceRow(b Writer, kind byte, primary []byte, orderKey func(hlc.Timestamp) ([]byte, error), before, after *Source) error {
	if after != nil && after.DerivedAggregate && kind != rowcodec.ResetSource {
		return fmt.Errorf("%w: aggregate provenance on Add", ErrInvalidRow)
	}
	if before != nil && (after == nil || before.HLC != after.HLC) {
		oldOrder, err := orderKey(before.HLC)
		if err != nil {
			return err
		}
		b.Delete(oldOrder)
	}
	if after == nil {
		b.Delete(primary)
		return nil
	}
	b.Put(primary, encodeSource(*after))
	if before != nil && before.HLC == after.HLC {
		return nil
	}
	order, err := orderKey(after.HLC)
	if err != nil {
		return err
	}
	b.Put(order, nil)
	return nil
}

// MarkSourceOrder certifies a complete projection after all Sources in a new
// hidden generation have been staged through ReplaceSource.
func (r *Rows[K, V]) MarkSourceOrder(b Writer, gen uint64) error {
	marker, err := rowcodec.FamilyPrefix(gen, rowcodec.SourceOrderFamily)
	if err != nil {
		return err
	}
	b.Put(marker, nil)
	return nil
}

func hasSourceOrder(snap *tarp.Snapshot, gen uint64) (bool, error) {
	marker, err := rowcodec.FamilyPrefix(gen, rowcodec.SourceOrderFamily)
	if err != nil {
		return false, err
	}
	return rowcodec.ReadEmpty(context.Background(), snap, marker, "Source order marker")
}

// HasSourceOrder reports whether the pinned generation advertises an ordered
// Source projection. Recovery verifies its contents on that same cut.
func (r *Rows[K, V]) HasSourceOrder(snap *tarp.Snapshot, gen uint64) (bool, error) {
	return hasSourceOrder(snap, gen)
}

// SourceAbsentAtOrder checks absence of the canonical Source and its exact
// known HLC's projection key. The caller has certified the order projection.
func (r *Rows[K, V]) SourceAbsentAtOrder(ctx context.Context, snap *tarp.Snapshot, gen uint64, key EdgeKey[K], id SourceID, stamp hlc.Timestamp) (bool, error) {
	selected, err := r.edgeSourceScopeOnCut(ctx, snap, gen, key)
	if err != nil {
		return false, err
	}
	tuple, err := selected.sourceTuple(id)
	if err != nil {
		return false, err
	}
	primary, err := tuple.PrimaryKey()
	if err != nil {
		return false, err
	}
	order, err := tuple.OrderKey(stamp)
	if err != nil {
		return false, err
	}
	if _, err := tarpstorage.GraphRecords.Read(ctx, snap, primary, checkSourceValueWidth); !errors.Is(err, tarp.ErrNotFound) {
		return false, err
	}
	present, err := rowcodec.ReadEmpty(ctx, snap, order, "Source order row")
	return err == nil && !present, err
}

// SourceFollowsBucket checks whether a proposed Source sorts after every row
// in a verified order projection. The range needs at most its first key.
func (r *Rows[K, V]) SourceFollowsBucket(ctx context.Context, view *ReadView, key EdgeKey[K], id SourceID, stamp hlc.Timestamp) (bool, error) {
	cut := view.Rows()
	ready, err := cut.hasSourceOrder()
	if err != nil {
		return false, err
	}
	if !ready {
		return false, fmt.Errorf("%w: Source order missing at append cut", ErrInvalidRow)
	}
	selected, err := r.edgeSourceScopeOnCut(ctx, cut.snapshot, cut.generation, key)
	if err != nil {
		return false, err
	}
	if !selected.found {
		err := r.VerifyNoEdgeRows(ctx, cut.snapshot, cut.generation, key)
		return err == nil, err
	}
	tuple, err := selected.sourceTuple(id)
	if err != nil {
		return false, err
	}
	lower, err := tuple.OrderKey(stamp)
	if err != nil {
		return false, err
	}
	prefix := lower[:len(lower)-rowcodec.HLCSize-rowcodec.SourceIdentitySize]
	_, upper := tarp.PrefixRange(prefix)
	for _, err := range cut.snapshot.KeysRange(ctx, lower, upper) {
		return false, err
	}
	return true, ctx.Err()
}

// SummarizeEdgeWithAdd folds a new, absent identified Source into the
// committed bucket at its encoded order key. The caller checks the identity
// on this same pinned view before planning its row edit.
func (r *Rows[K, V]) SummarizeEdgeWithAdd(ctx context.Context, view *ReadView, key EdgeKey[K], edge Edge, row SourceEntry, now time.Time) (graph.EdgeSummary, error) {
	ready, err := hasSourceOrder(view.Snapshot, view.Generation)
	if err != nil {
		return graph.EdgeSummary{}, err
	}
	if !ready {
		return graph.EdgeSummary{}, fmt.Errorf("%w: Source order missing at Add cut", ErrInvalidRow)
	}
	selected, err := r.edgeSourceScopeOnCut(ctx, view.Snapshot, view.Generation, key)
	if err != nil {
		return graph.EdgeSummary{}, err
	}
	tuple, err := selected.sourceTuple(row.ID)
	if err != nil {
		return graph.EdgeSummary{}, err
	}
	if tuple.Kind != rowcodec.ExplicitSource || row.Source.DerivedAggregate {
		return graph.EdgeSummary{}, fmt.Errorf("%w: expected an identified Add", ErrInvalidRow)
	}
	if !selected.found {
		if err := r.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, key); err != nil {
			return graph.EdgeSummary{}, err
		}
		fold := edgeSourceFold{now: now}
		fold.addSource(row.Source, true)
		return fold.live, nil
	}
	order, err := tuple.OrderKey(row.Source.HLC)
	if err != nil {
		return graph.EdgeSummary{}, err
	}
	prefix := order[:len(order)-rowcodec.HLCSize-rowcodec.SourceIdentitySize]
	bounds := prefixBounds(prefix)
	fold := edgeSourceFold{now: now}
	if err := fold.scanRange(ctx, view.Snapshot, prefix, scanBounds{bounds.lower, order}, edge.LastOrdinal, nil); err != nil {
		return graph.EdgeSummary{}, err
	}
	fold.addSource(row.Source, true)
	if err := fold.scanRange(ctx, view.Snapshot, prefix, scanBounds{order, bounds.upper}, edge.LastOrdinal, nil); err != nil {
		return graph.EdgeSummary{}, err
	}
	return fold.live, nil
}

// SummarizeEdgeSources streams live weights and retained row counts for the
// pinned Edge header, including sources accepted by keep (all if nil). The cut must have
// a verified Source order. Endpoint liveness is independent of retained rows.
func (r *Rows[K, V]) SummarizeEdgeSources(ctx context.Context, snap *tarp.Snapshot, gen uint64, key EdgeKey[K], edge Edge, now time.Time, keep func(SourceID, Source) bool) (EdgeRecoverySummary[K], error) {
	var stats edgeRecoveryStats
	fold := edgeSourceFold{now: now, recovery: &stats, keep: keep}
	if err := r.scanVerifiedEdgeSources(ctx, snap, gen, key, edge, &fold); err != nil {
		return EdgeRecoverySummary[K]{}, err
	}
	return orderedEdgeSummary(EdgeEntry[K]{Key: key, Edge: edge}, fold.live, stats), nil
}

// EdgeSourcesReclaimable checks the exact live fold at now. A caller that
// retains dangling history may stop at the first verified live explicit
// Source, which proves the bucket must stay regardless of its full weight.
// Retirement also requires that the fold covered every primary Source.
func (r *Rows[K, V]) EdgeSourcesReclaimable(ctx context.Context, snap *tarp.Snapshot, gen uint64, entry EdgeEntry[K], now time.Time, stopOnLiveExplicit bool) (bool, error) {
	scan := edgeSourceRetirementScan{}
	fold := edgeSourceFold{now: now, stopOnLiveExplicit: stopOnLiveExplicit, retirement: &scan}
	if err := r.scanVerifiedEdgeSources(ctx, snap, gen, entry.Key, entry.Edge, &fold); err != nil || !fold.live.Reclaimable() {
		return false, err
	}
	if err := r.checkEdgeSourceRetirementCoverage(ctx, snap, gen, entry.Key, scan.seen, nil); err != nil {
		return false, err
	}
	return true, nil
}

// HasLocalEdgeSources checks the physical local ordinal prefix without decoding
// any Source. The Edge header's high-water may outlive the local rows. A
// non-nil admit reserves the probe and any returned key before reading them.
func (r *Rows[K, V]) HasLocalEdgeSources(ctx context.Context, snap *tarp.Snapshot, gen uint64, key EdgeKey[K], admit func(int) error) (bool, error) {
	selected, err := r.edgeSourceProbeScopeOnCut(ctx, snap, gen, key, admit)
	if err != nil || !selected.found {
		return false, err
	}
	prefix, err := selected.prefix(rowcodec.SourceFamily)
	if err != nil {
		return false, err
	}
	bounds := prefixBounds(append(prefix, rowcodec.LocalSource))
	keys := snap.KeysRange(ctx, bounds.lower, bounds.upper)
	if admit != nil {
		keys = tarpstorage.GraphRecords.Keys(ctx, snap, bounds.lower, bounds.upper, admit)
	}
	for _, err := range keys {
		return err == nil, err
	}
	return false, ctx.Err()
}

// CheckBoundedEdgeSourceRetirement checks up to one expiry chunk of ordered
// Sources. The proof admits both the fold and its primary coverage work.
// A live explicit Source proves retention. With a writer, only a complete,
// reclaimable fold can stage Source deletions. A non-nil admit shares the
// discovery turn's read allowance; its refusal does not classify the bucket.
func (r *Rows[K, V]) CheckBoundedEdgeSourceRetirement(ctx context.Context, snap *tarp.Snapshot, gen uint64, entry EdgeEntry[K], now time.Time, writer Writer, admit func(int) error) (reclaimable, deferred bool, err error) {
	return r.checkBoundedEdgeSourceRetirement(ctx, snap, gen, entry, now, writer, false, admit)
}

// CheckBoundedDanglingEdgeSourceRetirement checks pair coverage for an Edge
// whose endpoint was established as missing or dead on snap at now. A
// complete fold stages the verified deletes when writer is non-nil. Its first
// result distinguishes weight-based reclaim from dangling-only reclaim. Read
// admission is the same as for CheckBoundedEdgeSourceRetirement.
func (r *Rows[K, V]) CheckBoundedDanglingEdgeSourceRetirement(ctx context.Context, snap *tarp.Snapshot, gen uint64, entry EdgeEntry[K], now time.Time, writer Writer, admit func(int) error) (reclaimableByWeight, deferred bool, err error) {
	return r.checkBoundedEdgeSourceRetirement(ctx, snap, gen, entry, now, writer, true, admit)
}

func (r *Rows[K, V]) checkBoundedEdgeSourceRetirement(ctx context.Context, snap *tarp.Snapshot, gen uint64, entry EdgeEntry[K], now time.Time, writer Writer, dangling bool, admit func(int) error) (bool, bool, error) {
	limit := expiryChunkRows
	retirement := edgeSourceRetirementScan{limit: &limit, admitCoverage: true, capture: writer != nil, admit: admit}
	fold := edgeSourceFold{now: now, stopOnLiveExplicit: !dangling, retirement: &retirement}
	if err := r.scanVerifiedEdgeSources(ctx, snap, gen, entry.Key, entry.Edge, &fold); err != nil {
		return false, false, err
	}
	reclaimable := fold.live.Reclaimable()
	if retirement.deferred || !dangling && !reclaimable {
		return false, retirement.deferred, nil
	}
	if writer != nil {
		if err := r.checkEdgeSourceRetirementCoverage(ctx, snap, gen, entry.Key, retirement.seen, nil); err != nil {
			return false, false, err
		}
	}
	for _, row := range retirement.retained {
		if err := r.ReplaceSource(writer, gen, entry.Key, row.ID, &row.Source, nil); err != nil {
			return false, false, err
		}
	}
	return reclaimable, false, ctx.Err()
}

type edgeSourceRetirementScan struct {
	limit         *int // nil scans without a limit; zero admits only lookahead.
	admit         func(int) error
	seen          int
	admitCoverage bool // use the same one-turn proof allowance with or without a writer
	deferred      bool
	capture       bool
	retained      []SourceEntry
}

// Every visited order row already matched its unique primary. An additional
// canonical key would be missing from the completed retirement fold.
func (r *Rows[K, V]) checkEdgeSourceRetirementCoverage(ctx context.Context, snap *tarp.Snapshot, gen uint64, key EdgeKey[K], ordered int, admit func(int) error) error {
	selected, err := r.edgeSourceScopeOnCut(ctx, snap, gen, key)
	if err != nil {
		return err
	}
	var count int
	if selected.found {
		prefix, err := selected.prefix(rowcodec.SourceFamily)
		if err != nil {
			return err
		}
		bounds := prefixBounds(prefix)
		for _, err := range tarpstorage.GraphRecords.Keys(ctx, snap, bounds.lower, bounds.upper, func(width int) error {
			if count == ordered {
				return fmt.Errorf("%w: Source missing from retirement order", ErrInvalidRow)
			}
			if width != len(prefix)+rowcodec.SourceIdentitySize {
				return fmt.Errorf("%w: invalid retirement Source key size", ErrInvalidRow)
			}
			if admit != nil {
				return admit(width)
			}
			return nil
		}) {
			if err != nil {
				return err
			}
			count++
		}
	}
	if count != ordered {
		return fmt.Errorf("%w: Source missing from retirement order", ErrInvalidRow)
	}
	return ctx.Err()
}

func (r *Rows[K, V]) scanVerifiedEdgeSources(ctx context.Context, snap *tarp.Snapshot, gen uint64, key EdgeKey[K], edge Edge, fold *edgeSourceFold) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	ready, err := hasSourceOrder(snap, gen)
	if err != nil {
		return err
	}
	if !ready {
		return fmt.Errorf("%w: Source order missing at Edge summary cut", ErrInvalidRow)
	}
	return r.scanOrderedEdgeSources(ctx, snap, gen, key, edge.LastOrdinal, nil, fold)
}

// CountEdgeSourcesUpTo counts canonical Source keys, including expired
// Sources, on the caller's pinned cut. It stops at limit and reads no payloads.
func (r *Rows[K, V]) CountEdgeSourcesUpTo(ctx context.Context, view GenerationRows, key EdgeKey[K], limit int) (int, error) {
	if limit <= 0 {
		return 0, ctx.Err()
	}
	return r.countEdgeSourcesUpTo(ctx, view.snapshot, view.generation, key, limit)
}

func (r *Rows[K, V]) countEdgeSourcesUpTo(ctx context.Context, snap *tarp.Snapshot, gen uint64, key EdgeKey[K], limit int) (int, error) {
	selected, err := r.edgeSourceScopeOnCut(ctx, snap, gen, key)
	if err != nil || !selected.found {
		return 0, err
	}
	prefix, err := selected.prefix(rowcodec.SourceFamily)
	if err != nil {
		return 0, err
	}
	count := 0
	for _, err := range snap.KeysPrefix(ctx, prefix) {
		if err != nil {
			return 0, err
		}
		count++
		if count == limit {
			break
		}
	}
	return count, ctx.Err()
}

// VisitOrderedEdgeSources visits retained Sources in their certified fold
// order on view, including expired rows. A visitor error stops the scan.
func (r *Rows[K, V]) VisitOrderedEdgeSources(ctx context.Context, view *ReadView, key EdgeKey[K], edge Edge, visit func(SourceID, Source) error) error {
	cut := view.Rows()
	ready, err := cut.hasSourceOrder()
	if err != nil {
		return err
	}
	if !ready {
		return fmt.Errorf("%w: Source order missing at visit cut", ErrInvalidRow)
	}
	return r.scanOrderedEdgeSources(ctx, cut.snapshot, cut.generation, key, edge.LastOrdinal, nil, &edgeSourceFold{visit: visit})
}

// VisitOrderedEdgeSourcesAfter visits only Sources strictly newer than the
// supplied HLC. It seeks past the entire equal-HLC order-key prefix.
func (r *Rows[K, V]) VisitOrderedEdgeSourcesAfter(ctx context.Context, view *ReadView, key EdgeKey[K], edge Edge, after hlc.Timestamp, visit func(SourceID, Source) error) error {
	cut := view.Rows()
	ready, err := cut.hasSourceOrder()
	if err != nil {
		return err
	}
	if !ready {
		return fmt.Errorf("%w: Source order missing at reset cut", ErrInvalidRow)
	}
	selected, err := r.edgeSourceScopeOnCut(ctx, cut.snapshot, cut.generation, key)
	if err != nil {
		return err
	}
	if !selected.found {
		return ctx.Err()
	}
	return scanSelectedEdgeSourcesAfter(ctx, cut.snapshot, selected, edge.LastOrdinal, after, &edgeSourceFold{visit: visit})
}

func scanSelectedEdgeSourcesAfter(ctx context.Context, snap *tarp.Snapshot, selected EdgeSourceSelection, lastOrdinal uint64, after hlc.Timestamp, fold *edgeSourceFold) error {
	prefix, err := selected.prefix(rowcodec.SourceOrderFamily)
	if err != nil {
		return err
	}
	after.WallNs ^= math.MinInt64
	_, lower := tarp.PrefixRange(rowcodec.AppendHLC(slices.Grow(prefix, rowcodec.HLCSize), after))
	bounds := prefixBounds(prefix)
	if lower == nil || bytes.Compare(lower, bounds.upper) >= 0 {
		return ctx.Err()
	}
	bounds.lower = lower
	return fold.scanRange(ctx, snap, prefix, bounds, lastOrdinal, nil)
}

func (r *Rows[K, V]) scanOrderedEdgeSources(ctx context.Context, snap *tarp.Snapshot, gen uint64, key EdgeKey[K], lastOrdinal uint64, charge func(int) error, fold *edgeSourceFold) error {
	var admit func(int) error
	if fold.retirement != nil {
		admit = fold.retirement.admit
	}
	selected, err := r.edgeSourceProbeScopeOnCut(ctx, snap, gen, key, admit)
	if err != nil {
		return err
	}
	if !selected.found {
		return ctx.Err()
	}
	prefix, err := selected.prefix(rowcodec.SourceOrderFamily)
	if err != nil {
		return err
	}
	return fold.scanRange(ctx, snap, prefix, prefixBounds(prefix), lastOrdinal, charge)
}

func (f *edgeSourceFold) scanRange(ctx context.Context, snap *tarp.Snapshot, prefix []byte, bounds scanBounds, lastOrdinal uint64, charge func(int) error) error {
	var primary []byte
	orderKeyBytes := len(prefix) + rowcodec.HLCSize + rowcodec.SourceIdentitySize
	scan := f.retirement
	bounded := scan != nil && scan.limit != nil
	var limit int
	if bounded {
		limit = *scan.limit
		if scan.admitCoverage {
			proofBytes := sourceRetirementPairBytes(len(prefix)) + len(prefix) + rowcodec.SourceIdentitySize
			limit = min(limit, sourceRetirementProofLimit(proofBytes))
		}
	}
	keys := tarpstorage.GraphRecords.Keys(ctx, snap, bounds.lower, bounds.upper, func(keyBytes int) error {
		if bounded && scan.seen >= limit {
			return errExpiryPageFull
		}
		if keyBytes != orderKeyBytes {
			return fmt.Errorf("%w: invalid Source order key size", ErrInvalidRow)
		}
		if scan != nil && scan.admit != nil {
			return scan.admit(sourceRetirementPairBytes(len(prefix)))
		}
		return nil
	})
	for physical, err := range keys {
		if bounded && errors.Is(err, errExpiryPageFull) {
			scan.deferred = true
			break
		}
		if err != nil {
			return err
		}
		if scan != nil {
			if scan.seen == math.MaxInt {
				return fmt.Errorf("%w: Source count exceeds the retirement limit", ErrInvalidRow)
			}
			scan.seen++
		}
		if primary == nil {
			primary = sourceKeyBuffer(prefix)
		}
		if err := f.add(ctx, snap, primary, physical[len(prefix):], lastOrdinal, charge); err != nil {
			return err
		}
		if f.stopOnLiveExplicit && f.live.Explicit {
			break
		}
	}
	return ctx.Err()
}

type edgeSourceFold struct {
	now                time.Time
	live               graph.EdgeSummary
	recovery           *edgeRecoveryStats
	keep               func(SourceID, Source) bool
	visit              func(SourceID, Source) error
	stopOnLiveExplicit bool
	retirement         *edgeSourceRetirementScan
}

// sourceKeyBuffer reuses the encoded endpoints and reserves the canonical
// key's final (kind, identity) fields for each lookup in the bucket.
func sourceKeyBuffer(orderPrefix []byte) []byte {
	primary := make([]byte, len(orderPrefix), len(orderPrefix)+rowcodec.SourceIdentitySize)
	copy(primary, orderPrefix)
	primary[9] = rowcodec.SourceFamily // rowcodec.Header's family follows domain and generation.
	return primary
}

func (f *edgeSourceFold) add(ctx context.Context, snap *tarp.Snapshot, primary, suffix []byte, lastOrdinal uint64, charge func(int) error) error {
	if len(suffix) != rowcodec.HLCSize+rowcodec.SourceIdentitySize {
		return fmt.Errorf("%w: invalid Source order key size", ErrInvalidRow)
	}
	stamp := rowcodec.DecodeHLC(suffix)
	stamp.WallNs ^= math.MinInt64
	identity := suffix[rowcodec.HLCSize:]
	id, err := sourceIdentity(identity[0], [24]byte(identity[1:]))
	if err != nil {
		return err
	}
	if id.Ordinal > lastOrdinal {
		return fmt.Errorf("%w: Add ordinal exceeds Edge high-water mark", ErrInvalidRow)
	}
	primary = append(primary, identity...)
	source, found, err := rowcodec.ReadSized(ctx, snap, primary, id.decode, charge, checkSourceValueWidth)
	if err != nil {
		return err
	}
	if !found || source.HLC != stamp {
		return fmt.Errorf("%w: Source order does not match primary", ErrInvalidRow)
	}
	if f.visit != nil {
		return f.visit(id, source)
	}
	if f.keep == nil || f.keep(id, source) {
		f.addSource(source, id.ContribID != ([24]byte{}))
	}
	if scan := f.retirement; scan != nil && scan.capture {
		scan.retained = append(scan.retained, SourceEntry{ID: id, Source: source})
	}
	return nil
}

func (f *edgeSourceFold) addSource(source Source, explicit bool) {
	stats := f.recovery
	if stats != nil {
		stats.retained.AddSource(source.Weight, source.Expiration, explicit)
	}
	if !cache.IsLiveAt(source.Expiration, f.now) {
		if stats != nil {
			stats.expired = true
		}
		return
	}
	f.live.AddSource(source.Weight, source.Expiration, explicit)
}
