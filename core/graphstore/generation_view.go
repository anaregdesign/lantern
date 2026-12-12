package graphstore

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"iter"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/lantern/core/graphstore/internal/topology"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	"github.com/anaregdesign/tarp"
)

// GenerationRows borrows a single generation's rows from a pinned Snapshot.
// It is valid only for the lifetime of the owning view or inspection.
type GenerationRows struct {
	*generationCut
}

// Copies of GenerationRows share the marker proof for this exact snapshot
// and generation. Active and hidden rows in one Snapshot own separate proofs.
type generationCut struct {
	snapshot      *tarp.Snapshot
	generation    uint64
	hidden        bool
	orderVerified atomic.Bool
	orderMu       sync.Mutex
}

// Rows binds row reads to this view's selected generation without another pin.
func (v *ReadView) Rows() GenerationRows {
	return GenerationRows{&v.rows}
}

// PinBase borrows the active revision this generation reserved. The caller
// closes the view after using it to stage the replacement.
func (g *Generation) PinBase(ctx context.Context) (*ReadView, error) {
	db := g.db
	db.mu.Lock()
	defer db.mu.Unlock()
	if err := g.checkBaseLocked(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return db.Read()
}

func (g *Generation) checkBaseLocked() error {
	if g.db.staging != g {
		return ErrGenerationClosed
	}
	if g.db.head.revision != g.baseRevision {
		return ErrGenerationChanged
	}
	return nil
}

// InspectBase lends the reserved active revision and staged rows from one
// physical Snapshot. Both are valid only during inspect. The owner finishes
// staging before inspection. No writer gate is held during the callback, and
// a successful callback still fails if the reserved revision has drifted.
// Publish independently rechecks the revision at cutover.
func (g *Generation) InspectBase(ctx context.Context, inspect func(active *ReadView, staged GenerationRows) error) (err error) {
	active, err := g.PinBase(ctx)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := active.Close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
	}()
	if err := inspect(active, g.stagedRows(active)); err != nil {
		return err
	}
	g.db.mu.Lock()
	defer g.db.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	return g.checkBaseLocked()
}

func (g *Generation) stagedRows(active *ReadView) GenerationRows {
	return GenerationRows{&generationCut{snapshot: active.rows.snapshot, generation: g.id, hidden: true}}
}

// Inspect pins active and hidden rows at the same physical cut. It releases the
// writer gate before invoking inspect. The owner finishes staging before this
// call. InspectBase additionally certifies the reserved active revision.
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
	if err := inspect(active.Rows(), g.stagedRows(active)); err != nil {
		return err
	}
	return ctx.Err()
}

// Share only positive evidence. Callers handle a missing marker according to
// their fold requirements, and failed storage reads can be retried.
func (v GenerationRows) hasSourceOrder() (bool, error) {
	if v.orderVerified.Load() {
		return true, nil
	}
	v.orderMu.Lock()
	defer v.orderMu.Unlock()
	if v.orderVerified.Load() {
		return true, nil
	}
	found, err := hasSourceOrder(v.snapshot, v.generation)
	if found && err == nil {
		v.orderVerified.Store(true)
	}
	return found, err
}

// ID identifies this generation within its database.
func (v GenerationRows) ID() uint64 { return v.generation }

// ServiceRecord reads a service-owned family record on this cut.
func (v GenerationRows) ServiceRecord(family byte) ([]byte, error) {
	return v.snapshot.Get(append(ServicePrefix(v.generation), family))
}

// ReadServiceRecord checks the exact encoded width before returning a service record from this cut.
func (v GenerationRows) ReadServiceRecord(ctx context.Context, family byte, admit func(int64) error) ([]byte, error) {
	return tarpstorage.GraphRecords.Read(ctx, v.snapshot, append(ServicePrefix(v.generation), family), admit)
}

// EmptyGraph proves this cut has no graph state to merge. Only the normal
// empty-index markers and zero topology totals may be present. Physical
// expiry watermarks and causal floors prevent replacement, even if no
// Vertex or Edge is currently visible.
func (v GenerationRows) EmptyGraph(ctx context.Context) (bool, error) {
	prefix := binary.BigEndian.AppendUint64([]byte{rowcodec.GraphDomain}, v.generation)
	lower, upper := tarp.PrefixRange(prefix)
	for key, err := range v.snapshot.KeysRange(ctx, lower, upper) {
		if err != nil {
			return false, err
		}
		if len(key) != len(prefix)+1 {
			return false, nil
		}
		var marker bool
		switch key[len(prefix)] {
		case rowcodec.IncomingEdgeFamily:
			marker, err = hasIncomingEdgeIndex(v.snapshot, v.generation)
		case rowcodec.SourceOrderFamily:
			marker, err = v.hasSourceOrder()
		case rowcodec.VertexTombstoneDeadlineFamily:
			marker, err = vertexDeadlineReady(ctx, v.snapshot, v.generation)
		case rowcodec.ContributionTombstoneDeadlineFamily:
			marker, err = tombstoneDeadlineIndexes[contributionDeadlineIndex].ready(ctx, v.snapshot, v.generation)
		case rowcodec.EdgeTombstoneDeadlineFamily:
			marker, err = tombstoneDeadlineIndexes[edgeDeadlineIndex].ready(ctx, v.snapshot, v.generation)
		case rowcodec.TopologyFamily:
			var stats TopologyStats
			stats, marker, err = topology.ReadStats(v.snapshot, v.generation)
			marker = marker && stats == (TopologyStats{})
		default:
			return false, nil
		}
		if err != nil || !marker {
			return false, err
		}
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return true, nil
}

// EmptyBootstrap checks an exact first application cut. Only empty Graph
// projections, their initial revision markers, and the explicitly named
// application service rows may be present. It also accepts a partial build of
// those empty projections so interrupted bootstrap can be retried safely.
func (v *ReadView) EmptyBootstrap(ctx context.Context, serviceFamilies ...byte) (bool, error) {
	if v == nil || v.Snapshot == nil || v.Generation != 1 || v.Revision != 1 {
		return false, nil
	}
	empty, err := v.Rows().EmptyGraph(ctx)
	if err != nil || !empty {
		return false, err
	}
	edgeRevision, err := tombstoneDeadlineIndexes[edgeDeadlineIndex].revision(ctx, v.Snapshot, v.Generation)
	if err != nil || edgeRevision > 1 {
		return false, err
	}
	if edgeRevision == 1 {
		census, err := readEdgeFloorCensus(ctx, v.Snapshot, v.Generation, edgeRevision)
		if err != nil || census != (EdgeFloorCensus{}) {
			return false, err
		}
	}
	prefix := ServicePrefix(v.Generation)
	for key, err := range v.Snapshot.KeysPrefix(ctx, prefix) {
		if err != nil {
			return false, err
		}
		if len(key) != len(prefix)+1 {
			return false, nil
		}
		family := key[len(prefix)]
		if family == edgeFloorCensusFamily {
			if edgeRevision != 1 {
				return false, nil
			}
			continue
		}
		derived := slices.IndexFunc(tombstoneDeadlineIndexes[:], func(index tombstoneDeadlineIndex) bool {
			return family == index.revisionFamily
		})
		if derived >= 0 {
			revision, err := tombstoneDeadlineIndexes[derived].revision(ctx, v.Snapshot, v.Generation)
			if err != nil || revision != 1 {
				return false, err
			}
			continue
		}
		if !slices.Contains(serviceFamilies, family) {
			return false, nil
		}
	}
	return true, ctx.Err()
}

// VertexOnlyGraph proves a physical cut contains only Vertex payloads,
// metadata, Vertex floors, and complete empty Edge projections.
func (v GenerationRows) VertexOnlyGraph(ctx context.Context) (bool, error) {
	prefix := binary.BigEndian.AppendUint64([]byte{rowcodec.GraphDomain}, v.generation)
	whole := prefixBounds(prefix)
	family := func(id byte) []byte {
		return append(append([]byte(nil), prefix...), id)
	}
	for _, bounds := range []scanBounds{
		{whole.lower, family(rowcodec.VertexFamily)},
		{family(rowcodec.EdgeFamily), family(byte(VertexBarrier))},
		{family(byte(EdgeBarrier)), family(byte(VertexTombstone))},
		{family(byte(EdgeTombstone)), family(rowcodec.VertexMetadataFamily)},
		{append(family(rowcodec.IncomingEdgeFamily), 0), family(rowcodec.TopologyFamily)},
		{append(family(rowcodec.TopologyFamily), 0), family(rowcodec.SourceOrderFamily)},
		{append(family(rowcodec.SourceOrderFamily), 0), family(rowcodec.VertexExpiryFamily)},
		{append(family(rowcodec.ContributionTombstoneDeadlineFamily), 0), family(rowcodec.ContributionTombstoneDeadlineFamily + 1)},
		{append(family(rowcodec.EdgeTombstoneDeadlineFamily), 0), family(rowcodec.EdgeTombstoneDeadlineFamily + 1)},
	} {
		for _, err := range v.snapshot.KeysRange(ctx, bounds.lower, bounds.upper) {
			return false, err
		}
	}
	stats, found, err := topology.ReadStats(v.snapshot, v.generation)
	if err != nil || !found || stats != (TopologyStats{}) {
		return false, err
	}
	if err := v.VerifyGraphMetadata(ctx); err != nil {
		return false, err
	}
	return true, nil
}

// Records streams physical graph and service rows in canonical key order.
func (v GenerationRows) Records(ctx context.Context) iter.Seq2[tarp.Entry, error] {
	return func(yield func(tarp.Entry, error) bool) {
		for _, domain := range []byte{rowcodec.GraphDomain, 'S'} {
			for row, err := range v.domainRecords(ctx, domain) {
				if !yield(row, err) || err != nil {
					return
				}
			}
		}
	}
}

func (v GenerationRows) domainRecords(ctx context.Context, domain byte) iter.Seq2[tarp.Entry, error] {
	if domain == rowcodec.GraphDomain {
		prefix := binary.BigEndian.AppendUint64([]byte{domain}, v.generation)
		return scanGraphImageRows(ctx, v.snapshot, v.generation, v.snapshot.KeysPrefix(ctx, prefix), true, checkEdgeValueWidth)
	}
	return scanGraphImageServices(ctx, v.snapshot, v.generation)
}

// EqualGraph compares the Graph rows and their projection records. Comparing
// two cuts of one physical generation also requires the same Source custody.
// A replacement generation has its own local incarnations and revisions.
func (v GenerationRows) EqualGraph(ctx context.Context, other GenerationRows) (bool, error) {
	return v.compareGraphRecords(ctx, other, nil, nil)
}

// VisitRecordsComparingGraph visits the same ordered Graph and service rows
// as Records while comparing Graph rows with another cut. A difference ends
// the comparison, but the visitor still receives every remaining record.
func (v GenerationRows) VisitRecordsComparingGraph(ctx context.Context, other GenerationRows, visit func(tarp.Entry)) (bool, error) {
	return v.VisitRecordsComparingGraphWithSourceInsertions(ctx, other, nil, visit)
}

// VisitRecordsComparingGraphWithSourceInsertions compares the staged Graph
// with the other cut plus the exact supplied Source inserts. Hashing visitors
// still see every physical record in their original order on a difference.
func (v GenerationRows) VisitRecordsComparingGraphWithSourceInsertions(ctx context.Context, other GenerationRows, inserts *GraphSourceInsertions, visit func(tarp.Entry)) (bool, error) {
	equal, err := v.compareGraphRecords(ctx, other, inserts, visit)
	if err != nil {
		return false, err
	}
	for row, err := range v.domainRecords(ctx, 'S') {
		if err != nil {
			return false, err
		}
		visit(row)
	}
	return equal, ctx.Err()
}

func (v GenerationRows) compareGraphRecords(ctx context.Context, other GenerationRows, inserts *GraphSourceInsertions, visit func(tarp.Entry)) (bool, error) {
	staged, active := v.domainRecords(ctx, rowcodec.GraphDomain), other.domainRecords(ctx, rowcodec.GraphDomain)
	if v.generation != other.generation {
		if visit == nil {
			staged = v.snapshotGraphDomain(ctx)
		} else {
			staged = v.snapshotGraphRecords(ctx, staged, visit)
		}
		active = other.snapshotGraphDomain(ctx)
	} else if visit != nil {
		physical := staged
		staged = func(yield func(tarp.Entry, error) bool) {
			for row, err := range physical {
				if err == nil {
					visit(row)
				}
				if !yield(row, err) || err != nil {
					return
				}
			}
		}
	}
	return compareGraphRecords(ctx, staged, active, inserts, visit != nil)
}

func (v GenerationRows) snapshotGraphDomain(ctx context.Context) iter.Seq2[tarp.Entry, error] {
	bounds := prefixBounds(binary.BigEndian.AppendUint64([]byte{rowcodec.GraphDomain}, v.generation))
	return v.snapshotGraphRecords(ctx, v.logicalGraphRange(ctx, bounds, true), nil)
}

// Logical scans seek past retired Source ranges. A physical visitor still
// receives every underlying row, including those ranges and their ledger.
func (v GenerationRows) logicalGraphRange(ctx context.Context, bounds scanBounds, includeVertices bool) iter.Seq2[tarp.Entry, error] {
	return func(yield func(tarp.Entry, error) bool) {
		head, err := readManifest(ctx, v.snapshot)
		if err != nil {
			yield(tarp.Entry{}, err)
			return
		}
		scan := func(span scanBounds) iter.Seq2[[]byte, error] {
			return v.snapshot.KeysRange(ctx, span.lower, span.upper)
		}
		keys := scan(bounds)
		if !v.hidden && head.sourceRetirement == v.generation {
			ledger, err := readSourceRetirementLedger(ctx, v.snapshot, head)
			if err != nil {
				yield(tarp.Entry{}, err)
				return
			}
			keys = scanOutsideSourceRetirement(ctx, v.snapshot, ledger, bounds, scan)
		}
		scanGraphImageRows(ctx, v.snapshot, v.generation, keys, includeVertices, checkEdgeValueWidth)(yield)
	}
}

func scanOutsideSourceRetirement[T any](ctx context.Context, snap *tarp.Snapshot, ledger sourceRetirementLedger, bounds scanBounds,
	read func(scanBounds) iter.Seq2[T, error],
) iter.Seq2[T, error] {
	return func(yield func(T, error) bool) {
		var zero T
		scan := func(span scanBounds) bool {
			for row, err := range read(span) {
				if !yield(row, err) || err != nil {
					return false
				}
			}
			return true
		}
		lower := bounds.lower
		for _, family := range [...]byte{rowcodec.SourceFamily, rowcodec.SourceOrderFamily} {
			prefix, err := rowcodec.FamilyPrefix(ledger.generation, family)
			if err != nil {
				yield(zero, err)
				return
			}
			scoped := bounds.intersect(prefixBounds(prefix))
			if bytes.Compare(scoped.lower, scoped.upper) >= 0 {
				continue
			}
			if bytes.Compare(lower, scoped.lower) < 0 && !scan(scanBounds{lower, scoped.lower}) {
				return
			}
			ranges, err := sourcesOutsideRetirement(ctx, snap, ledger, family, scoped, nil)
			if err != nil {
				yield(zero, err)
				return
			}
			for span, err := range ranges {
				if err != nil {
					yield(zero, err)
					return
				}
				if !scan(span) {
					return
				}
			}
			lower = scoped.upper
		}
		if bytes.Compare(lower, bounds.upper) < 0 {
			scan(scanBounds{lower, bounds.upper})
		}
	}
}

// snapshotGraphRecords compares logical rows in the same tuple order. Source
// ownership is local to one generation. Its exact durable debt stays visible
// to physical hashing and Backup readers.
func (v GenerationRows) snapshotGraphRecords(ctx context.Context, records iter.Seq2[tarp.Entry, error], visit func(tarp.Entry)) iter.Seq2[tarp.Entry, error] {
	return func(yield func(tarp.Entry, error) bool) {
		head, err := readManifest(ctx, v.snapshot)
		if err != nil {
			yield(tarp.Entry{}, err)
			return
		}
		var retired retiredSourceFilter
		if head.sourceRetirement == v.generation && !v.hidden {
			retired.ledger, err = readSourceRetirementLedger(ctx, v.snapshot, head)
			if err != nil {
				yield(tarp.Entry{}, err)
				return
			}
		}
		var sourceScope snapshotSourceScope
		for row, err := range records {
			if err != nil {
				yield(tarp.Entry{}, err)
				return
			}
			if visit != nil {
				visit(row)
			}
			const familyOffset = 1 + 8
			if len(row.Key) <= familyOffset {
				yield(tarp.Entry{}, ErrInvalidRow)
				return
			}
			family := row.Key[familyOffset]
			switch family {
			case rowcodec.EdgeFamily:
				if len(row.Value) == scopedEdgeValueBytes {
					header, err := decodeScopedEdge(row.Value)
					if err != nil {
						yield(tarp.Entry{}, err)
						return
					}
					row.Value = encodeEdge(header.edge)
				}
			case rowcodec.SourceRetirementFamily:
				if retired.ledger.generation == 0 {
					yield(tarp.Entry{}, fmt.Errorf("%w: unowned Source retirement row", ErrInvalidManifest))
					return
				}
				if len(row.Key) == familyOffset+1 {
					_, err = decodeSourceRetirementLedger(row.Value, v.generation)
				} else {
					_, err = decodeSourceRetirementDebt(row.Key, row.Value, v.generation)
				}
				if err != nil {
					yield(tarp.Entry{}, err)
					return
				}
				continue
			case rowcodec.SourceFamily, rowcodec.SourceOrderFamily:
				if family == rowcodec.SourceOrderFamily && len(row.Key) == familyOffset+1 {
					break
				}
				logicalKey, err := sourceScope.logicalKey(ctx, v.snapshot, family, row.Key)
				if visit != nil {
					masked, lookupErr := retired.matchesSource(ctx, v.snapshot, family, row.Key)
					if lookupErr != nil {
						yield(tarp.Entry{}, lookupErr)
						return
					}
					if masked {
						if err == nil {
							yield(tarp.Entry{}, fmt.Errorf("%w: Snapshot Edge still selects its retired Sources", ErrInvalidManifest))
							return
						}
						if errors.Is(err, errUnmatchedSnapshotSource) || errors.Is(err, errInactiveSnapshotSource) {
							continue
						}
					}
				}
				if errors.Is(err, errUnmatchedSnapshotSource) || errors.Is(err, errInactiveSnapshotSource) {
					if !v.hidden || errors.Is(err, errInactiveSnapshotSource) {
						yield(tarp.Entry{}, fmt.Errorf("%w: %v", ErrInvalidRow, err))
						return
					}
					if !yield(tarp.Entry{}, err) {
						return
					}
					continue
				}
				if err != nil {
					yield(tarp.Entry{}, err)
					return
				}
				row.Key = logicalKey
			}
			if !yield(row, nil) {
				return
			}
		}
	}
}

type snapshotSourceScope struct {
	prefix      []byte
	incarnation uint64
}

func (s *snapshotSourceScope) logicalKey(ctx context.Context, snap *tarp.Snapshot, family byte, raw []byte) ([]byte, error) {
	suffix := rowcodec.SourceIdentitySize
	if family == rowcodec.SourceOrderFamily {
		suffix += rowcodec.HLCSize
	}
	if len(raw) <= suffix {
		return nil, fmt.Errorf("%w: short Snapshot Source key", ErrInvalidRow)
	}
	prefix := raw[:len(raw)-suffix]
	if !bytes.Equal(s.prefix, prefix) {
		incarnation, err := snapshotSourceIncarnation(ctx, snap, prefix)
		if err != nil {
			return nil, err
		}
		s.prefix = append(s.prefix[:0], prefix...)
		s.incarnation = incarnation
	}
	if s.incarnation == 0 {
		return raw, nil
	}
	logical := make([]byte, 0, len(raw)-8)
	logical = append(logical, prefix[:len(prefix)-8]...)
	return append(logical, raw[len(prefix):]...), nil
}

// A staged Source without an Edge cannot prove reuse. A hashing caller
// still needs the complete staged image.
var (
	errUnmatchedSnapshotSource = errors.New("snapshot Source has no selected Edge")
	errInactiveSnapshotSource  = errors.New("snapshot Source is outside its selected incarnation")
)

func snapshotSourceIncarnation(ctx context.Context, snap *tarp.Snapshot, prefix []byte) (uint64, error) {
	pair, err := rowcodec.EdgeTupleCodec.Decode(prefix)
	var incarnation uint64
	if err != nil && len(prefix) > 8 {
		pair, err = rowcodec.EdgeTupleCodec.Decode(prefix[:len(prefix)-8])
		incarnation = binary.BigEndian.Uint64(prefix[len(prefix)-8:])
		if incarnation == 0 {
			return 0, fmt.Errorf("%w: zero incarnation on a scoped Snapshot Source", ErrInvalidRow)
		}
	}
	if err != nil {
		return 0, fmt.Errorf("%w: malformed Snapshot Source prefix", ErrInvalidRow)
	}
	pair.Header.Family = rowcodec.EdgeFamily
	key, err := rowcodec.EncodeEdgeKey(pair)
	if err != nil {
		return 0, err
	}
	header, found, err := readEdgeSourceHeader(ctx, snap, key, nil)
	if err != nil {
		return 0, err
	}
	if !found {
		return 0, errUnmatchedSnapshotSource
	}
	if header.incarnation != incarnation {
		return 0, fmt.Errorf("%w: %w", ErrInvalidRow, errInactiveSnapshotSource)
	}
	return incarnation, nil
}

func compareGraphRecords(
	ctx context.Context, staged, active iter.Seq2[tarp.Entry, error], inserts *GraphSourceInsertions, consumeAll bool,
) (bool, error) {
	return compareGraphRecordsWithChange(ctx, staged, active, inserts, consumeAll, nil)
}

func compareGraphRecordsWithChange(
	ctx context.Context, staged, active iter.Seq2[tarp.Entry, error], inserts *GraphSourceInsertions, consumeAll bool,
	allowChange func(staged, active tarp.Entry) (bool, error),
) (bool, error) {
	next, stop := iter.Pull2(active)
	defer stop()
	const prefixSize = 1 + 8
	var right tarp.Entry
	var loaded, more bool
	var inserted int
	equal := true
	for left, err := range staged {
		if errors.Is(err, errUnmatchedSnapshotSource) {
			equal = false
			stop()
			if !consumeAll {
				return false, ctx.Err()
			}
			continue
		}
		if err != nil {
			return false, err
		}
		if equal {
			if !loaded {
				right, err, more = next()
				if errors.Is(err, errUnmatchedSnapshotSource) {
					equal = false
					stop()
					if !consumeAll {
						return false, ctx.Err()
					}
					continue
				}
				if err != nil {
					return false, err
				}
				loaded = true
			}
			switch {
			case more && bytes.Equal(left.Key[prefixSize:], right.Key[prefixSize:]):
				equal = bytes.Equal(left.Value, right.Value)
				if !equal && allowChange != nil {
					equal, err = allowChange(left, right)
					if err != nil {
						return false, err
					}
				}
				loaded = false
			case inserts != nil && inserted < inserts.count && (!more || bytes.Compare(left.Key[prefixSize:], right.Key[prefixSize:]) < 0) && inserts.matches(left):
				inserted++
			default:
				equal = false
			}
			if !equal {
				stop()
				if !consumeAll {
					return false, ctx.Err()
				}
			}
		}
	}
	if !equal {
		return false, ctx.Err()
	}
	if !loaded {
		var err error
		_, err, more = next()
		if errors.Is(err, errUnmatchedSnapshotSource) {
			return false, ctx.Err()
		}
		if err != nil {
			return false, err
		}
	}
	if more {
		return false, ctx.Err()
	}
	if inserts == nil {
		return true, ctx.Err()
	}
	if inserts.complete != nil {
		return inserts.complete(), ctx.Err()
	}
	return inserted == inserts.count, ctx.Err()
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
	ordered, err := v.hasSourceOrder()
	if err != nil {
		return err
	}
	_, topology, err := topology.ReadStats(v.snapshot, v.generation)
	if err != nil {
		return err
	}
	if !incoming || !ordered || !topology {
		return fmt.Errorf("%w: staged graph projections incoming=%t sourceOrder=%t topology=%t", ErrInvalidRow, incoming, ordered, topology)
	}
	first, err := rowcodec.FamilyPrefix(v.generation, rowcodec.VertexFamily)
	if err != nil {
		return err
	}
	return verifyGraphFamilyBounds(ctx, v.snapshot, v.generation, first)
}
