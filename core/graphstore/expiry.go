package graphstore

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/lantern/core/hlc"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	"github.com/anaregdesign/tarp"
)

const (
	expiryChunkRows  = 128
	expiryChunkBytes = 1 << 20
)

var (
	errExpiryPageFull      = errors.New("graphstore: expiry discovery page full")
	errExpirySourcePresent = errors.New("graphstore: expiry found a selected Source")
)

// Visit Sources before Edge headers so finding any remaining Add in a bucket
// needs just one keys-only seek. Permanent causal barriers have no deadline.
var expiryFamilies = [...]byte{
	rowcodec.VertexMetadataFamily, rowcodec.SourceFamily, rowcodec.EdgeFamily,
	byte(VertexTombstone), byte(EdgeTombstone), byte(ContributionTombstone),
}

// ExpiryCursor resumes an ordered scan. Its zero value starts a pass.
// A cursor is ephemeral and restarts at the beginning after a generation switch.
type ExpiryCursor struct {
	generation       uint64
	family           int
	after            []byte
	afterSourceScope bool // after is the inclusive upper bound of a checked retired scope.
	online           *onlineExpiryRound
}

type onlineExpiryRound struct {
	completed uint8
	positions [len(expiryFamilies)]struct {
		after            []byte
		afterSourceScope bool
	}
}

// NewOnlineExpiryCursor interleaves bounded pages across unfinished families.
// Startup and standalone scans use the zero cursor's sequential order.
func NewOnlineExpiryCursor() ExpiryCursor {
	return ExpiryCursor{online: &onlineExpiryRound{}}
}

func (c ExpiryCursor) restart(generation uint64) ExpiryCursor {
	next := ExpiryCursor{generation: generation}
	if c.online != nil {
		next.online = &onlineExpiryRound{}
	}
	return next
}

func (c *ExpiryCursor) rotateAfterPage(scanned int) {
	// A plan may be refused, so never mutate the input cursor's round.
	round := *c.online
	position := &round.positions[scanned]
	position.after, position.afterSourceScope = c.after, c.afterSourceScope
	if c.family != scanned {
		round.completed |= 1 << scanned
		position.after, position.afterSourceScope = nil, false
	}
	c.online = &round
	c.family, c.after, c.afterSourceScope = len(expiryFamilies), nil, false
	for offset := 1; offset <= len(expiryFamilies); offset++ {
		family := (scanned + offset) % len(expiryFamilies)
		if round.completed&(1<<family) != 0 {
			continue
		}
		// Classify empty Edges only after the Vertex and Source passes
		// finish. Deadline reclamation need not wait for those passes.
		if prior := uint8(1<<family) - 1; expiryFamilies[family] == rowcodec.EdgeFamily && round.completed&prior != prior {
			continue
		}
		position := round.positions[family]
		c.family, c.after, c.afterSourceScope = family, position.after, position.afterSourceScope
		return
	}
}

// Done reports completion of the current pass.
func (c ExpiryCursor) Done() bool { return c.family == len(expiryFamilies) }

// Generation identifies the graph generation visited by this cursor.
func (c ExpiryCursor) Generation() uint64 { return c.generation }

// ExpiryPlan holds at most one chunk of candidate rows found on a read cut.
// A writer rechecks plans with candidates before advancing the cursor.
type ExpiryPlan struct {
	db      *DB
	start   ExpiryCursor
	next    ExpiryCursor
	rows    []tarp.Entry
	family  byte
	scanned int
}

func (p ExpiryPlan) Pending() bool { return len(p.rows) != 0 }

// Next returns progress from an empty plan or the original cursor while pending.
func (p ExpiryPlan) Next() ExpiryCursor {
	if p.Pending() {
		return p.start
	}
	return p.next
}
func (p ExpiryPlan) ScannedEdges() int {
	if p.family == rowcodec.EdgeFamily {
		return p.scanned
	}
	return 0
}
func (p ExpiryPlan) ScannedSources() int {
	if p.family == rowcodec.SourceFamily {
		return p.scanned
	}
	return 0
}

type expiryDiscoveryPage struct {
	plan      *ExpiryPlan
	remaining int64
	visited   int
	deadline  time.Time
}

func (p *expiryDiscoveryPage) admit(width int64) error {
	// The first row or scope must make progress even with a wide encoded key.
	if p.visited != 0 && (width > p.remaining || !p.deadline.IsZero() && !time.Now().Before(p.deadline)) {
		return errExpiryPageFull
	}
	p.remaining -= width
	return nil
}

func (p *expiryDiscoveryPage) readValue(ctx context.Context, snap *tarp.Snapshot, key []byte, family byte) ([]byte, error) {
	minWidth, checkWidth := expiryValueWidth(family)
	if p.visited != 0 && minWidth > p.remaining {
		return nil, errExpiryPageFull
	}
	return tarpstorage.GraphRecords.Verify(ctx, snap, key, func(width int64) error {
		if err := p.admit(width); err != nil {
			return err
		}
		return checkWidth(width)
	})
}

func expiryValueWidth(family byte) (int64, func(int64) error) {
	switch family {
	case rowcodec.VertexMetadataFamily:
		return vertexHeaderSize, checkVertexHeaderSize
	case rowcodec.SourceFamily:
		return sourceSize, checkSourceValueWidth
	case rowcodec.EdgeFamily:
		return logicalEdgeValueBytes, checkEdgeValueWidth
	default:
		return rowcodec.MetadataSize, checkFloorWidth
	}
}

func (p *expiryDiscoveryPage) visit(key []byte, row tarp.Entry, due bool) bool {
	if due {
		p.plan.rows = append(p.plan.rows, row)
	}
	p.plan.next.after = key
	p.plan.next.afterSourceScope = false
	p.plan.scanned++
	p.visited++
	return p.full()
}

func (p *expiryDiscoveryPage) skipSourceScope(upper []byte) bool {
	p.plan.next.after = upper
	p.plan.next.afterSourceScope = true
	p.visited++
	return !p.full()
}

func (p *expiryDiscoveryPage) full() bool {
	return p.visited >= expiryChunkRows || (p.visited > 0 && p.remaining <= 0)
}

func expiryDiscoveryError(ctx context.Context, err error) error {
	if errors.Is(err, errExpiryPageFull) {
		return ctx.Err()
	}
	return err
}

// ExpiryEffects describes exact preimages of rows changed by a durable chunk.
// A deleted Vertex or Edge header retains its nonzero HLC as a causal barrier.
type ExpiryEffects[K comparable] struct {
	Vertices []VertexExpiryEffect[K]
	Sources  []SourceExpiry[K]
	Edges    []EdgeExpiry[K]
	Floors   []FloorExpiry[K]
}

type VertexExpiry[K comparable] struct {
	Key      K
	Metadata VertexMetadata
}

// VertexExpiryEffect is the committed expiry of one Vertex. For a nonzero
// Vertex HLC, the writer also proves the preceding and resulting D3 stamps.
// A zero Vertex HLC never changes or reads the D3 row.
type VertexExpiryEffect[K comparable] struct {
	VertexExpiry[K]
	BarrierBefore, BarrierAfter hlc.Timestamp
}

type SourceExpiry[K comparable] struct {
	Key    EdgeKey[K]
	Source SourceEntry
}

type EdgeExpiry[K comparable] struct {
	Key                         EdgeKey[K]
	Before                      Edge
	BarrierBefore, BarrierAfter hlc.Timestamp
	Tombstone                   Floor
}

// FloorExpiry records the deleted floor and the relevant causal identities
// that survive it on the same writer cut.
type FloorExpiry[K comparable] struct {
	FloorEntry[K]
	RetainedVertexClock   bool
	RetainedVertexBarrier bool
	RetainedEdge          Edge
	RetainedEdgePresent   bool
	RetainedEdgeBarrier   hlc.Timestamp
}

// ReclaimExpired removes expired payloads and tombstones at a fixed instant.
// The caller owns the standalone sweep. An interrupted sweep can restart from
// the beginning because chunks are idempotent.
func (r *Rows[K, V]) ReclaimExpired(ctx context.Context, db *DB, now time.Time) error {
	return r.ReclaimExpiredWithEffects(ctx, db, now, nil)
}

// ReclaimExpiredWithEffects runs the standalone sweep and reports nonempty
// effects only after their chunk commits.
func (r *Rows[K, V]) ReclaimExpiredWithEffects(ctx context.Context, db *DB, now time.Time, observe func(ExpiryEffects[K])) error {
	var cursor ExpiryCursor
	for !cursor.Done() {
		plan, err := r.DiscoverExpiryChunk(ctx, db, now, cursor)
		if err != nil {
			return err
		}
		var effects ExpiryEffects[K]
		cursor, effects, err = r.ReclaimExpiredChunk(ctx, db, now, plan)
		if err != nil {
			return err
		}
		if observe != nil && len(effects.Vertices)+len(effects.Sources)+len(effects.Edges)+len(effects.Floors) != 0 {
			observe(effects)
		}
	}
	return nil
}

// DiscoverExpiryChunk reads one bounded chunk on the active snapshot without
// taking the writer gate.
func (r *Rows[K, V]) DiscoverExpiryChunk(ctx context.Context, db *DB, now time.Time, cursor ExpiryCursor) (ExpiryPlan, error) {
	return r.DiscoverExpiryChunkUntil(ctx, db, now, cursor, time.Time{})
}

// DiscoverExpiryChunkUntil cooperatively yields at deadline, after one
// progress item. It does not cancel a DATA read or the subsequent writer.
func (r *Rows[K, V]) DiscoverExpiryChunkUntil(ctx context.Context, db *DB, now time.Time, cursor ExpiryCursor, deadline time.Time) (ExpiryPlan, error) {
	plan := ExpiryPlan{db: db, start: cursor, next: cursor}
	if err := ctx.Err(); err != nil {
		return plan, err
	}
	err := db.WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
		if cursor.generation != gen {
			plan.next = cursor.restart(gen)
		}
		if plan.next.Done() {
			return nil
		}
		family := plan.next.family
		if err := r.discoverExpiryRows(ctx, snap, now, deadline, &plan); err != nil {
			return err
		}
		if plan.next.online != nil {
			plan.next.rotateAfterPage(family)
		}
		return nil
	})
	if err != nil {
		return ExpiryPlan{start: cursor, next: cursor}, err
	}
	return plan, nil
}

func (r *Rows[K, V]) discoverExpiryRows(ctx context.Context, snap *tarp.Snapshot, now, deadline time.Time, plan *ExpiryPlan) error {
	cursor := &plan.next
	family := expiryFamilies[cursor.family]
	plan.family = family
	page := expiryDiscoveryPage{plan: plan, remaining: expiryChunkBytes, deadline: deadline}
	if id, indexed := deadlineIndexForPrimary(family); indexed {
		index := tombstoneDeadlineIndexes[id]
		ready, err := index.ready(ctx, snap, cursor.generation)
		if err != nil {
			return err
		}
		if ready {
			return index.discover(ctx, snap, now, &page)
		}
	}
	prefix, err := rowcodec.FamilyPrefix(cursor.generation, family)
	if err != nil {
		return err
	}
	bounds := prefixBounds(prefix)
	if cursor.after != nil {
		if cursor.afterSourceScope {
			bounds = bounds.intersect(scanBounds{lower: cursor.after})
		} else {
			bounds = bounds.after(cursor.after, false)
		}
	}
	ranges := oneSourceRange(bounds)
	if family == rowcodec.SourceFamily {
		ranges, err = sourceRangesWithProgress(ctx, snap, cursor.generation, family, bounds,
			&sourceRangeProgress{resumeAfterScope: cursor.afterSourceScope, admit: page.admit, skip: page.skipSourceScope})
		if err != nil {
			return err
		}
	}
	for bounds, err := range ranges {
		if err != nil {
			return expiryDiscoveryError(ctx, err)
		}
		for key, err := range tarpstorage.GraphRecords.Keys(ctx, snap, bounds.lower, bounds.upper, func(width int) error {
			return page.admit(int64(width))
		}) {
			if err != nil {
				return expiryDiscoveryError(ctx, err)
			}
			value, err := page.readValue(ctx, snap, key, family)
			if err != nil {
				return expiryDiscoveryError(ctx, err)
			}
			row := tarp.Entry{Key: key, Value: value}
			due, err := r.expiryRowDue(ctx, snap, now, family, row, page.admit)
			if err != nil {
				return expiryDiscoveryError(ctx, err)
			}
			if page.visit(key, row, due) {
				return ctx.Err()
			}
		}
	}
	if page.full() {
		return ctx.Err()
	}
	cursor.family++
	cursor.after = nil
	cursor.afterSourceScope = false
	return ctx.Err()
}

func (r *Rows[K, V]) expiryRowDue(ctx context.Context, snap *tarp.Snapshot, now time.Time, family byte, row tarp.Entry, admit func(int64) error) (bool, error) {
	switch family {
	case rowcodec.VertexMetadataFamily:
		expiry, _, err := parseVertexProjection(row.Value)
		return !cache.IsLiveAt(expiry, now), err
	case rowcodec.SourceFamily:
		_, entry, err := decodeSourceRow(row)
		return !cache.IsLiveAt(entry.Source.Expiration, now), err
	case rowcodec.EdgeFamily:
		header, err := decodeSourceSelectionHeader(row.Value)
		if err != nil {
			return false, err
		}
		if _, err := r.expiryEdgeKey(row.Key); err != nil {
			return false, err
		}
		hasSources, err := expiryEdgeHasSources(ctx, snap, row.Key, header.incarnation, admit)
		return !hasSources, err
	default:
		floor, err := decodeFloor(FloorKind(family), row.Value)
		return !cache.IsLiveAt(floor.Expiration, now), err
	}
}

// ReclaimExpiredChunk rechecks one plan on the latest writer cut. A missing,
// replaced or renewed row is left alone. A generation change restarts the
// cursor without writing. Effects and cursor progress are returned only on
// success. Empty plans do not acquire the writer gate.
func (r *Rows[K, V]) ReclaimExpiredChunk(ctx context.Context, db *DB, now time.Time, plan ExpiryPlan) (ExpiryCursor, ExpiryEffects[K], error) {
	next, effects, _, err := r.reclaimExpiredChunk(ctx, db, now, plan, nil, nil, false)
	return next, effects, err
}

// ReclaimExpiredChunkWithVertexTombstoneWitness extends ReclaimExpiredChunk
// with the guarded D4 publication handshake. A caller can advance its
// applied witness after installing the exact returned effects.
func (r *Rows[K, V]) ReclaimExpiredChunkWithVertexTombstoneWitness(ctx context.Context, db *DB, now time.Time, plan ExpiryPlan, expected VertexTombstoneWitness) (ExpiryCursor, ExpiryEffects[K], VertexTombstoneWitness, error) {
	next, effects, published, err := r.ReclaimExpiredChunkWithTombstoneWitnesses(ctx, db, now, plan, TombstoneWitnesses{Vertex: expected})
	return next, effects, published.Vertex, err
}

// ReclaimExpiredChunkWithTombstoneWitnesses advances the caller-owned floor
// cuts only after the complete durable expiry chunk commits.
func (r *Rows[K, V]) ReclaimExpiredChunkWithTombstoneWitnesses(ctx context.Context, db *DB, now time.Time, plan ExpiryPlan, expected TombstoneWitnesses) (ExpiryCursor, ExpiryEffects[K], TombstoneWitnesses, error) {
	return r.reclaimExpiredChunk(ctx, db, now, plan, &expected, nil, false)
}

// ReclaimExpiredChunkChecked lets the serving owner check Edge effects on
// the writer cut before its batch is applied. The borrowed snapshot is only
// valid during check. Check must be read-only and may run again on a spooled batch.
func (r *Rows[K, V]) ReclaimExpiredChunkChecked(ctx context.Context, db *DB, now time.Time, plan ExpiryPlan,
	expected TombstoneWitnesses, check func(uint64, *tarp.Snapshot, ExpiryEffects[K]) error,
) (ExpiryCursor, ExpiryEffects[K], TombstoneWitnesses, error) {
	return r.reclaimCheckedExpiryChunk(ctx, db, now, plan, expected, check, false)
}

// ReclaimStartupExpiryChunkChecked commits a private startup page together
// with the sweep cutoff. The caller excludes serving writes until recovery
// finishes. A restarted sweep begins at the first key on the selected cut.
func (r *Rows[K, V]) ReclaimStartupExpiryChunkChecked(ctx context.Context, db *DB, now time.Time, plan ExpiryPlan,
	expected TombstoneWitnesses, check func(uint64, *tarp.Snapshot, ExpiryEffects[K]) error,
) (ExpiryCursor, ExpiryEffects[K], TombstoneWitnesses, error) {
	return r.reclaimCheckedExpiryChunk(ctx, db, now, plan, expected, check, true)
}

func (r *Rows[K, V]) reclaimCheckedExpiryChunk(ctx context.Context, db *DB, now time.Time, plan ExpiryPlan,
	expected TombstoneWitnesses, check func(uint64, *tarp.Snapshot, ExpiryEffects[K]) error, startup bool,
) (ExpiryCursor, ExpiryEffects[K], TombstoneWitnesses, error) {
	var witness *TombstoneWitnesses
	if expected.Certified() {
		witness = &expected
	}
	return r.reclaimExpiredChunk(ctx, db, now, plan, witness, check, startup)
}

func (r *Rows[K, V]) reclaimExpiredChunk(ctx context.Context, db *DB, now time.Time, plan ExpiryPlan,
	expected *TombstoneWitnesses, check func(uint64, *tarp.Snapshot, ExpiryEffects[K]) error, startup bool,
) (ExpiryCursor, ExpiryEffects[K], TombstoneWitnesses, error) {
	if !plan.Pending() {
		var unchanged TombstoneWitnesses
		if expected != nil {
			unchanged = *expected
		}
		return plan.next, ExpiryEffects[K]{}, unchanged, nil
	}
	if plan.db != db {
		return plan.start, ExpiryEffects[K]{}, TombstoneWitnesses{}, ErrInvalidRow
	}
	var next ExpiryCursor
	var effects ExpiryEffects[K]
	prepare := func(gen uint64, snap *tarp.Snapshot, b Writer) error {
		effects = ExpiryEffects[K]{}
		next = plan.next
		if gen != plan.next.generation {
			next = plan.next.restart(gen)
			return nil
		}
		var reclaimedDeadline time.Time
		_, checkWidth := expiryValueWidth(plan.family)
		for _, row := range plan.rows {
			value, err := tarpstorage.GraphRecords.Read(ctx, snap, row.Key, checkWidth)
			if errors.Is(err, tarp.ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			if !bytes.Equal(value, row.Value) {
				continue
			}
			if err := r.reclaimExpiryRow(ctx, snap, b, now, gen, plan.family, row, &reclaimedDeadline, &effects); err != nil {
				return err
			}
		}
		if check != nil {
			if err := check(gen, snap, effects); err != nil {
				return err
			}
		}
		if err := r.StageRetiredD4(ctx, snap, b, gen, effects.Floors); err != nil {
			return err
		}
		if startup && len(effects.Vertices)+len(effects.Sources)+len(effects.Edges)+len(effects.Floors) != 0 {
			// The writer gate protects this predecessor through either batch
			// preparation. updateRows publishes both the page and next revision.
			next := db.head
			if err := next.advance(); err != nil {
				return err
			}
			value := binary.BigEndian.AppendUint64(nil, next.revision)
			value = binary.BigEndian.AppendUint64(value, uint64(now.Unix()))
			value = binary.BigEndian.AppendUint32(value, uint32(now.Nanosecond()))
			b.Put(startupExpiryCutoffKey(gen), value)
		}
		if !reclaimedDeadline.IsZero() {
			return StageVertexExpiryWatermark(ctx, snap, b, gen, reclaimedDeadline)
		}
		return nil
	}
	var before, witness TombstoneWitnesses
	var published *TombstoneWitnesses
	if expected != nil {
		before, published = *expected, &witness
	}
	if err := db.updateRows(ctx, prepare, nil, before, published, rowUpdateLimits{finitePage: true}); err != nil {
		return plan.start, ExpiryEffects[K]{}, TombstoneWitnesses{}, err
	}
	return next, effects, witness, nil
}

const (
	startupExpiryCutoffFamily byte = 251
	startupExpiryCutoffSize        = 8 + 8 + 4
)

func startupExpiryCutoffKey(gen uint64) []byte {
	return append(ServicePrefix(gen), startupExpiryCutoffFamily)
}

// StartupExpiryCutoff returns the cutoff owned by the last selected startup
// expiry page. A completed sweep on an unchanged cut can reuse this cutoff.
// Once a different application write commits, its revision invalidates it.
func (v *ReadView) StartupExpiryCutoff(ctx context.Context) (time.Time, error) {
	value, err := tarpstorage.GraphRecords.Read(ctx, v.Snapshot, startupExpiryCutoffKey(v.Generation),
		rowcodec.RequireValueWidth(startupExpiryCutoffSize, "startup expiry cutoff"))
	if errors.Is(err, tarp.ErrNotFound) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	if binary.BigEndian.Uint32(value[16:]) >= 1e9 {
		return time.Time{}, ErrInvalidRow
	}
	revision := binary.BigEndian.Uint64(value[:8])
	if revision == 0 || revision > v.Revision {
		return time.Time{}, ErrInvalidRow
	}
	if revision != v.Revision {
		return time.Time{}, nil
	}
	return time.Unix(int64(binary.BigEndian.Uint64(value[8:16])), int64(binary.BigEndian.Uint32(value[16:]))).UTC(), nil
}

func (r *Rows[K, V]) reclaimExpiryRow(ctx context.Context, snap *tarp.Snapshot, b Writer, now time.Time, gen uint64, family byte, row tarp.Entry, reclaimedDeadline *time.Time, effects *ExpiryEffects[K]) error {
	switch family {
	case rowcodec.VertexMetadataFamily:
		expiry, ts, err := parseVertexProjection(row.Value)
		if err != nil || cache.IsLiveAt(expiry, now) {
			return err
		}
		key, err := r.decodeVertexKey(row.Key)
		if err != nil {
			return err
		}
		before, after, err := r.preserveExpiryBarrier(snap, b, gen, FloorKey[K]{Kind: VertexBarrier, Key: key}, ts)
		if err != nil {
			return err
		}
		if expiry.After(*reclaimedDeadline) {
			*reclaimedDeadline = expiry
		}
		effects.Vertices = append(effects.Vertices, VertexExpiryEffect[K]{
			VertexExpiry:  VertexExpiry[K]{Key: key, Metadata: VertexMetadata{Expiration: expiry, HLC: ts}},
			BarrierBefore: before, BarrierAfter: after,
		})
		return r.DeleteVertex(b, gen, key)
	case rowcodec.SourceFamily:
		tuple, entry, err := decodeSourceRow(row)
		if err != nil || cache.IsLiveAt(entry.Source.Expiration, now) {
			return err
		}
		key, err := r.decodeEdgeKey(tuple.Edge)
		if err != nil {
			return err
		}
		if tuple.Incarnation != 0 {
			selected, err := r.edgeSourceScopeOnCut(ctx, snap, gen, key)
			if err != nil {
				return err
			}
			if !selected.found || selected.header.incarnation != tuple.Incarnation {
				head, err := readManifest(ctx, snap)
				if err != nil {
					return err
				}
				debt, err := readSourceRetirementLedger(ctx, snap, head)
				if err != nil {
					return err
				}
				pair := tuple.Edge
				pair.Header.Family = rowcodec.EdgeFamily
				owned, err := debt.ownsScope(ctx, snap, pair, tuple.Incarnation)
				if err != nil {
					return err
				}
				if owned {
					return nil
				}
				return fmt.Errorf("%w: expiring Source outside selected incarnation", ErrInvalidRow)
			}
			if err := r.stageSelectedSourceExpiry(ctx, snap, b, key, selected, row.Key, entry); err != nil {
				return err
			}
			effects.Sources = append(effects.Sources, SourceExpiry[K]{Key: key, Source: entry})
			return nil
		}
		effects.Sources = append(effects.Sources, SourceExpiry[K]{Key: key, Source: entry})
		primary, err := tuple.PrimaryKey()
		if err != nil {
			return err
		}
		return replaceSourceRow(b, tuple.Kind, primary, tuple.OrderKey, &entry.Source, nil)
	case rowcodec.EdgeFamily:
		return r.reclaimExpiredEdge(ctx, snap, b, gen, row, effects)
	default:
		kind := FloorKind(family)
		floor, err := decodeFloor(kind, row.Value)
		if err != nil || cache.IsLiveAt(floor.Expiration, now) {
			return err
		}
		key, err := r.decodeFloorKey(kind, row.Key)
		if err != nil {
			return err
		}
		effect, err := r.expiredFloorEffect(snap, gen, key, floor)
		if err != nil {
			return err
		}
		effects.Floors = append(effects.Floors, effect)
		b.Delete(row.Key)
		return nil
	}
}

func (r *Rows[K, V]) stageSelectedSourceExpiry(ctx context.Context, snap *tarp.Snapshot, b Writer, key EdgeKey[K],
	selected EdgeSourceSelection, primary []byte, entry SourceEntry,
) error {
	gen := selected.pair.Header.Generation
	certified, err := hasSourceOrder(snap, gen)
	if err != nil {
		return err
	}
	if certified {
		certified, err = hasIncomingEdgeIndex(snap, gen)
		if err != nil {
			return err
		}
	}
	if !certified {
		return r.StageEdgeSources(ctx, b, key, nil, &selected.header.edge, func(edits *EdgeSourceEdits) error {
			return edits.Replace(entry.ID, &entry.Source, nil)
		})
	}
	head, err := readManifest(ctx, snap)
	if err != nil {
		return err
	}
	if head.active != gen || head.revision == math.MaxUint64 {
		return ErrGenerationChanged
	}
	if selected.header.revision > head.revision {
		return fmt.Errorf("%w: Source revision is ahead of the writer cut", ErrInvalidRow)
	}
	order := rowcodec.SourceOrderKeyFromPrimary(primary, entry.Source.HLC)
	found, err := rowcodec.ReadEmpty(ctx, snap, order, "Source order row")
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("%w: expiring Source has no matching order row", ErrInvalidRow)
	}
	// Source census publishes the new count and revision on the same cut.
	// Neither the logical Edge header nor its incoming membership changes.
	b.Delete(primary)
	b.Delete(order)
	return nil
}

// StageExpiredFloor removes a still-expired floor on the writer's cut. The
// returned effect is valid for the serving projection only after commit.
func (r *Rows[K, V]) StageExpiredFloor(snap *tarp.Snapshot, b Writer, gen uint64, key FloorKey[K], now time.Time) (FloorExpiry[K], bool, error) {
	floor, found, err := r.GetFloor(snap, gen, key)
	if err != nil || !found || cache.IsLiveAt(floor.Expiration, now) {
		return FloorExpiry[K]{}, false, err
	}
	effect, err := r.expiredFloorEffect(snap, gen, key, floor)
	if err != nil {
		return FloorExpiry[K]{}, false, err
	}
	if err := r.DeleteFloor(b, gen, key); err != nil {
		return FloorExpiry[K]{}, false, err
	}
	return effect, true, nil
}

func (r *Rows[K, V]) expiredFloorEffect(snap *tarp.Snapshot, gen uint64, key FloorKey[K], floor Floor) (FloorExpiry[K], error) {
	effect := FloorExpiry[K]{FloorEntry: FloorEntry[K]{Key: key, Floor: floor}}
	if key.Kind == EdgeTombstone {
		edge, found, err := r.GetEdge(snap, gen, EdgeKey[K]{Tail: key.Tail, Head: key.Head})
		if err != nil {
			return effect, err
		}
		barrier, _, err := r.GetFloor(snap, gen, FloorKey[K]{Kind: EdgeBarrier, Tail: key.Tail, Head: key.Head})
		effect.RetainedEdge = edge
		effect.RetainedEdgePresent = found
		effect.RetainedEdgeBarrier = barrier.HLC
		return effect, err
	}
	if key.Kind != VertexTombstone {
		return effect, nil
	}
	// Even an elapsed payload still owns a clock until the Vertex expiry
	// pass transfers it to a barrier or physically removes the row.
	metadata, found, err := r.GetVertexMetadata(snap, gen, key.Key)
	effect.RetainedVertexClock = found && metadata.HLC != (hlc.Timestamp{})
	if err == nil && !effect.RetainedVertexClock {
		_, effect.RetainedVertexBarrier, err = r.GetFloor(snap, gen, FloorKey[K]{Kind: VertexBarrier, Key: key.Key})
	}
	return effect, err
}

func (r *Rows[K, V]) reclaimExpiredEdge(ctx context.Context, snap *tarp.Snapshot, b Writer, gen uint64, row tarp.Entry, effects *ExpiryEffects[K]) error {
	header, err := decodeSourceSelectionHeader(row.Value)
	if err != nil {
		return err
	}
	key, err := r.expiryEdgeKey(row.Key)
	if err != nil {
		return err
	}
	hasSources, err := expiryEdgeHasSources(ctx, snap, row.Key, header.incarnation, nil)
	if err != nil {
		return err
	}
	if hasSources {
		return nil
	}
	effect, err := r.stageEdgeRetirement(ctx, snap, b, gen, key, header.edge)
	if err != nil {
		return err
	}
	effects.Edges = append(effects.Edges, effect)
	return nil
}

// EdgeRetirementBarrier carries a retired bucket's nonzero HLC into D3
// without lowering an existing barrier. Zero marks an absent clock.
func EdgeRetirementBarrier(barrier, watermark hlc.Timestamp) hlc.Timestamp {
	if watermark != (hlc.Timestamp{}) && (barrier == (hlc.Timestamp{}) || barrier.Less(watermark)) {
		return watermark
	}
	return barrier
}

// StageEdgeRetirement checks and removes the named header on the writer
// snapshot. The caller owns Source absence, exact deletions or retirement debt.
// The retained D4 deadline companion is verified on a certified cut.
func (r *Rows[K, V]) StageEdgeRetirement(ctx context.Context, snap *tarp.Snapshot, b Writer, gen uint64, key EdgeKey[K], edge Edge) (EdgeExpiry[K], error) {
	header, found, err := r.GetEdge(snap, gen, key)
	if err != nil {
		return EdgeExpiry[K]{}, err
	}
	if !found || header != edge {
		return EdgeExpiry[K]{}, ErrInvalidRow
	}
	return r.stageEdgeRetirement(ctx, snap, b, gen, key, edge)
}

func (r *Rows[K, V]) stageEdgeRetirement(ctx context.Context, snap *tarp.Snapshot, b Writer, gen uint64, key EdgeKey[K], edge Edge) (EdgeExpiry[K], error) {
	floors, err := r.readEdgeCausalFloors(ctx, snap, gen, key)
	if err != nil {
		return EdgeExpiry[K]{}, err
	}
	after := EdgeRetirementBarrier(floors.Barrier, edge.HLC)
	if after != floors.Barrier {
		floor := FloorKey[K]{Kind: EdgeBarrier, Tail: key.Tail, Head: key.Head}
		if err := r.PutFloor(b, gen, floor, Floor{HLC: after}); err != nil {
			return EdgeExpiry[K]{}, err
		}
	}
	if err := r.DeleteEdge(b, gen, key); err != nil {
		return EdgeExpiry[K]{}, err
	}
	return EdgeExpiry[K]{
		Key: key, Before: edge, BarrierBefore: floors.Barrier, BarrierAfter: after, Tombstone: floors.Tombstone,
	}, nil
}

func (r *Rows[K, V]) expiryEdgeKey(raw []byte) (EdgeKey[K], error) {
	tuple, err := rowcodec.EdgeTupleCodec.Decode(raw)
	if err != nil {
		return EdgeKey[K]{}, err
	}
	return r.decodeEdgeKey(tuple)
}

func expiryEdgeHasSources(ctx context.Context, snap *tarp.Snapshot, edgeKey []byte, incarnation uint64, admit func(int64) error) (bool, error) {
	width := len(edgeKey)
	if incarnation != 0 {
		width += 8
	}
	if admit != nil {
		// The candidate is already admitted. Reserve the derived prefix and
		// both bounds cloned by Tarp before building them.
		if err := admit(3 * int64(width)); err != nil {
			return false, err
		}
	}
	prefix := make([]byte, width)
	copy(prefix, edgeKey)
	prefix[1+8] = rowcodec.SourceFamily // Change only the family of the validated Edge tuple.
	if incarnation != 0 {
		binary.BigEndian.PutUint64(prefix[len(edgeKey):], incarnation)
	}
	lower, upper := tarp.PrefixRange(prefix)
	// Indexed presence is enough; do not reconstruct the first Source key.
	for _, err := range tarpstorage.GraphRecords.Keys(ctx, snap, lower, upper, func(int) error {
		return errExpirySourcePresent
	}) {
		if err != nil && !errors.Is(err, errExpirySourcePresent) {
			return false, err
		}
		return true, ctx.Err()
	}
	return false, ctx.Err()
}

func (r *Rows[K, V]) preserveExpiryBarrier(snap *tarp.Snapshot, b Writer, gen uint64, key FloorKey[K], ts hlc.Timestamp) (before, after hlc.Timestamp, err error) {
	if ts == (hlc.Timestamp{}) {
		return ts, ts, nil
	}
	old, found, err := r.GetFloor(snap, gen, key)
	if err != nil || found && !old.HLC.Less(ts) {
		return old.HLC, old.HLC, err
	}
	return old.HLC, ts, r.PutFloor(b, gen, key, Floor{HLC: ts})
}

// VertexExpiryWatermark is the latest deadline of a physically reclaimed
// Vertex. Derived views cannot resurrect reclaimed rows
// when their wall clock steps back before this cut.
func VertexExpiryWatermark(ctx context.Context, snap *tarp.Snapshot, generation uint64) (time.Time, error) {
	key, err := rowcodec.FamilyPrefix(generation, rowcodec.VertexExpiryFamily)
	if err != nil {
		return time.Time{}, err
	}
	value, err := tarpstorage.GraphRecords.Read(ctx, snap, key, func(width int64) error {
		if width != vertexDeadlineTimeBytes {
			return ErrInvalidRow
		}
		return nil
	})
	if errors.Is(err, tarp.ErrNotFound) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	if binary.BigEndian.Uint32(value[8:]) >= 1e9 {
		return time.Time{}, ErrInvalidRow
	}
	return time.Unix(int64(binary.BigEndian.Uint64(value[:8])), int64(binary.BigEndian.Uint32(value[8:]))).UTC(), nil
}

// InheritVertexExpiryWatermark carries the selected base's reclaimed Vertex
// deadline into a hidden generation without lowering a newer staged deadline.
func (g *Generation) InheritVertexExpiryWatermark(ctx context.Context) (err error) {
	base, err := g.PinBase(ctx)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, base.Close()) }()
	deadline, err := VertexExpiryWatermark(ctx, base.Snapshot, base.Generation)
	if err != nil || deadline.IsZero() {
		return err
	}
	return g.ApplyContext(ctx, func(gen uint64, writer Writer) error {
		return StageVertexExpiryWatermark(ctx, base.Snapshot, writer, gen, deadline)
	})
}

// StageVertexExpiryWatermark advances the watermark in the same batch as
// physically reclaimed Vertex rows.
func StageVertexExpiryWatermark(ctx context.Context, snap *tarp.Snapshot, writer Writer, generation uint64, now time.Time) error {
	previous, err := VertexExpiryWatermark(ctx, snap, generation)
	if err != nil || !now.After(previous) {
		return err
	}
	key, err := rowcodec.FamilyPrefix(generation, rowcodec.VertexExpiryFamily)
	if err != nil {
		return err
	}
	value := binary.BigEndian.AppendUint64(nil, uint64(now.Unix()))
	writer.Put(key, binary.BigEndian.AppendUint32(value, uint32(now.Nanosecond())))
	return nil
}
