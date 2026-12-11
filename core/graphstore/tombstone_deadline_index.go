package graphstore

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"iter"
	"math"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/lantern/core/hlc"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	"github.com/anaregdesign/tarp"
)

const vertexDeadlineTimeBytes = 12

// The revision families are GraphStore-owned local publication evidence.
const (
	vertexTombstoneRevisionFamily       byte = 255
	contributionTombstoneRevisionFamily byte = 254
	edgeTombstoneRevisionFamily         byte = 253
)

type tombstoneDeadlineIndex struct {
	kind                   FloorKind
	family, revisionFamily byte
	marker                 string
}

var tombstoneDeadlineIndexes = [...]tombstoneDeadlineIndex{
	{kind: VertexTombstone, family: rowcodec.VertexTombstoneDeadlineFamily, revisionFamily: vertexTombstoneRevisionFamily, marker: "vertex-tombstone-deadline-v1"},
	{kind: ContributionTombstone, family: rowcodec.ContributionTombstoneDeadlineFamily, revisionFamily: contributionTombstoneRevisionFamily, marker: "contribution-tombstone-deadline-v1"},
	{kind: EdgeTombstone, family: rowcodec.EdgeTombstoneDeadlineFamily, revisionFamily: edgeTombstoneRevisionFamily, marker: "edge-tombstone-deadline-v1"},
}

const (
	vertexDeadlineIndex = iota
	contributionDeadlineIndex
	edgeDeadlineIndex
)

func (i tombstoneDeadlineIndex) name() string {
	switch i.kind {
	case VertexTombstone:
		return "Vertex"
	case EdgeTombstone:
		return "Edge"
	default:
		return "Contribution"
	}
}

func deadlineRowPrefix(gen uint64, family byte) []byte {
	return rowcodec.AppendHeader(nil, rowcodec.Header{Domain: rowcodec.GraphDomain, Generation: gen, Family: family})
}

func appendDeadlineTime(dst []byte, deadline time.Time) []byte {
	// Flipping the seconds sign bit gives byte order the same order as time.
	// UnixNano cannot represent the domain of the primary metadata codec.
	dst = binary.BigEndian.AppendUint64(dst, uint64(deadline.Unix())^(1<<63))
	return binary.BigEndian.AppendUint32(dst, uint32(deadline.Nanosecond()))
}

func (i tombstoneDeadlineIndex) key(gen uint64, primary []byte, deadline time.Time) ([]byte, error) {
	prefix := deadlineRowPrefix(gen, i.family)
	if len(primary) <= len(prefix) {
		return nil, fmt.Errorf("%w: invalid %s tombstone deadline key width", ErrInvalidRow, i.name())
	}
	if len(primary) > maxRecordBytes-stagedInputRecordHeaderBytes-vertexDeadlineTimeBytes {
		return nil, fmt.Errorf("graphstore: oversized %s tombstone deadline key: %w", i.name(), tarp.ErrTooLarge)
	}
	key := append(make([]byte, 0, len(primary)+vertexDeadlineTimeBytes), prefix...)
	return append(appendDeadlineTime(key, deadline), primary[len(prefix):]...), nil
}

func (i tombstoneDeadlineIndex) checkProjectedWidth(width int64) error {
	if width != 0 {
		return fmt.Errorf("%w: malformed %s tombstone deadline", ErrInvalidRow, i.name())
	}
	return nil
}

func (i tombstoneDeadlineIndex) scanDeadlines(ctx context.Context, snap *tarp.Snapshot, gen uint64) iter.Seq2[tarp.Entry, error] {
	prefix := deadlineRowPrefix(gen, i.family)
	lower, upper := tarp.PrefixRange(prefix)
	keys := tarpstorage.GraphRecords.Keys(ctx, snap, append(lower, 0), upper, func(width int) error {
		if width <= len(prefix)+vertexDeadlineTimeBytes || width > maxRecordBytes {
			return fmt.Errorf("%w: invalid %s tombstone deadline key width", ErrInvalidRow, i.name())
		}
		return nil
	})
	return rowcodec.ScanSized(ctx, snap, keys, i.checkProjectedWidth)
}

// oldestWithScratch merges the leading deadlines of a selected family and
// its unpublished replay edits. Each scratch primary masks its base row.
func (i tombstoneDeadlineIndex) oldestWithScratch(ctx context.Context, snap *tarp.Snapshot, selected, scratch uint64) (time.Time, error) {
	var oldest time.Time
	for row, err := range i.scanDeadlines(ctx, snap, scratch) {
		if err != nil {
			return time.Time{}, err
		}
		_, oldest, err = i.readPinnedPrimary(ctx, snap, scratch, row)
		if err != nil {
			return time.Time{}, err
		}
		break
	}
	for row, err := range i.scanDeadlines(ctx, snap, selected) {
		if err != nil {
			return time.Time{}, err
		}
		primary, deadline, err := i.readPinnedPrimary(ctx, snap, selected, row)
		if err != nil {
			return time.Time{}, err
		}
		if !oldest.IsZero() && !deadline.Before(oldest) {
			break
		}
		key := deadlineRowPrefix(scratch, byte(i.kind))
		key = append(key, primary.Key[len(key):]...)
		if _, err := tarpstorage.GraphRecords.Read(ctx, snap, key, checkReplayFloorWidth); errors.Is(err, tarp.ErrNotFound) {
			oldest = deadline
			break
		} else if err != nil {
			return time.Time{}, err
		}
	}
	return oldest, ctx.Err()
}

func (i tombstoneDeadlineIndex) ready(ctx context.Context, snap *tarp.Snapshot, gen uint64) (bool, error) {
	revision, err := i.revision(ctx, snap, gen)
	return revision != 0, err
}

func (i tombstoneDeadlineIndex) revisionKey(gen uint64) []byte {
	return append(ServicePrefix(gen), i.revisionFamily)
}

func (i tombstoneDeadlineIndex) revision(ctx context.Context, snap *tarp.Snapshot, gen uint64) (uint64, error) {
	key := deadlineRowPrefix(gen, i.family)
	value, err := tarpstorage.GraphRecords.Read(ctx, snap, key, func(width int64) error {
		if width != int64(len(i.marker)) {
			return ErrInvalidRow
		}
		return nil
	})
	switch {
	case errors.Is(err, tarp.ErrNotFound):
		return 0, nil
	case errors.Is(err, ErrInvalidRow), err == nil && string(value) != i.marker:
		return 0, fmt.Errorf("%w: invalid %s tombstone deadline marker", ErrInvalidRow, i.name())
	case err != nil:
		return 0, err
	}
	value, err = tarpstorage.GraphRecords.Read(ctx, snap, i.revisionKey(gen), func(width int64) error {
		if width != 8 {
			return ErrInvalidRow
		}
		return nil
	})
	if err != nil && !errors.Is(err, tarp.ErrNotFound) && !errors.Is(err, ErrInvalidRow) {
		return 0, err
	}
	if err != nil || binary.BigEndian.Uint64(value) == 0 {
		return 0, fmt.Errorf("%w: invalid %s tombstone revision", ErrInvalidRow, i.name())
	}
	return binary.BigEndian.Uint64(value), nil
}

func (i tombstoneDeadlineIndex) stageNextRevision(writer Writer, gen, revision uint64) error {
	if revision == math.MaxUint64 {
		return fmt.Errorf("%w: exhausted %s tombstone revisions", ErrInvalidRow, i.name())
	}
	writer.Put(i.revisionKey(gen), binary.BigEndian.AppendUint64(nil, revision+1))
	return nil
}

func (i tombstoneDeadlineIndex) checkCompanion(ctx context.Context, snap *tarp.Snapshot, gen uint64, primary []byte, deadline time.Time) error {
	key, err := i.key(gen, primary, deadline)
	if err != nil {
		return err
	}
	found, err := rowcodec.ReadEmpty(ctx, snap, key, "tombstone deadline")
	if errors.Is(err, ErrInvalidRow) || err == nil && !found {
		return fmt.Errorf("%w: %s tombstone has no exact deadline row", ErrInvalidRow, i.name())
	}
	return err
}

// The primary key determines the logical identity. In particular, a
// Contribution floor requires the explicit Source variant and a nonzero ID.
func (i tombstoneDeadlineIndex) checkIdentity(key []byte) error {
	const headerBytes = 1 + 8 + 1
	if len(key) < headerBytes {
		return ErrInvalidRow
	}
	// The scan or reconstruction already fixes the domain, generation and family.
	fields := key[headerBytes:]
	switch i.kind {
	case VertexTombstone:
		return rowcodec.ValidateVertexKeyField(fields)
	case EdgeTombstone:
		return rowcodec.ValidateEdgeKeyFields(fields)
	}
	suffixAt := len(fields) - rowcodec.SourceIdentitySize
	if suffixAt < 0 {
		return ErrInvalidRow
	}
	suffix := fields[suffixAt:]
	if suffix[0] != rowcodec.ExplicitSource || [24]byte(suffix[1:]) == ([24]byte{}) {
		return ErrInvalidRow
	}
	return rowcodec.ValidateEdgeKeyFields(fields[:suffixAt])
}

func (i tombstoneDeadlineIndex) readPinnedPrimary(ctx context.Context, snap *tarp.Snapshot, gen uint64, projected tarp.Entry) (tarp.Entry, time.Time, error) {
	return i.readPrimary(ctx, func(ctx context.Context, key []byte) ([]byte, error) {
		return tarpstorage.GraphRecords.Read(ctx, snap, key, checkFloorWidth)
	}, gen, projected)
}

// readPrimary returns the exact primary row for a projected deadline.
// The primary still owns the HLC and all causality and retention semantics.
func (i tombstoneDeadlineIndex) readPrimary(ctx context.Context, read func(context.Context, []byte) ([]byte, error), gen uint64, projected tarp.Entry) (tarp.Entry, time.Time, error) {
	var row tarp.Entry
	prefix := deadlineRowPrefix(gen, i.family)
	if len(projected.Value) != 0 || len(projected.Key) <= len(prefix)+vertexDeadlineTimeBytes || !bytes.HasPrefix(projected.Key, prefix) {
		return row, time.Time{}, fmt.Errorf("%w: malformed %s tombstone deadline", ErrInvalidRow, i.name())
	}
	encodedTime := projected.Key[len(prefix):]
	seconds := int64(binary.BigEndian.Uint64(encodedTime) ^ (1 << 63))
	nanos := binary.BigEndian.Uint32(encodedTime[8:])
	if nanos >= 1e9 {
		return row, time.Time{}, fmt.Errorf("%w: malformed %s tombstone deadline time", ErrInvalidRow, i.name())
	}
	deadline := time.Unix(seconds, int64(nanos)).UTC()
	primary := rowcodec.AppendHeader(make([]byte, 0, len(projected.Key)-vertexDeadlineTimeBytes),
		rowcodec.Header{Domain: rowcodec.GraphDomain, Generation: gen, Family: byte(i.kind)})
	row.Key = append(primary, encodedTime[vertexDeadlineTimeBytes:]...)
	if err := i.checkIdentity(row.Key); err != nil {
		return row, deadline, fmt.Errorf("%w: invalid %s tombstone deadline identity: %w", ErrInvalidRow, i.name(), err)
	}
	value, err := read(ctx, row.Key)
	if errors.Is(err, tarp.ErrNotFound) {
		return row, deadline, fmt.Errorf("%w: %s tombstone deadline has no primary row", ErrInvalidRow, i.name())
	}
	if err != nil {
		return row, deadline, err
	}
	floor, err := decodeFloor(i.kind, value)
	if err != nil {
		return row, deadline, err
	}
	if !floor.Expiration.Equal(deadline) {
		return row, deadline, fmt.Errorf("%w: %s tombstone deadline differs from primary row", ErrInvalidRow, i.name())
	}
	row.Value = value
	return row, deadline, nil
}

// The plan retains primary rows so the publication path still checks the
// exact HLC and deadline against its writer cut before applying reclamation.
func (i tombstoneDeadlineIndex) discover(ctx context.Context, snap *tarp.Snapshot, now time.Time, page *expiryDiscoveryPage) error {
	cursor := &page.plan.next
	prefix := deadlineRowPrefix(cursor.generation, i.family)
	lower := append(bytes.Clone(prefix), 0)
	if bytes.HasPrefix(cursor.after, prefix) {
		lower = append(bytes.Clone(cursor.after), 0)
	}
	_, upper := tarp.PrefixRange(appendDeadlineTime(prefix, now))
	readPrimary := func(ctx context.Context, key []byte) ([]byte, error) {
		return page.readValue(ctx, snap, key, byte(i.kind))
	}
	for key, err := range tarpstorage.GraphRecords.Keys(ctx, snap, lower, upper, func(width int) error {
		// The primary key coexists with the projected key and has only the
		// deadline field removed.
		return page.admit(int64(width) + int64(max(0, width-vertexDeadlineTimeBytes)))
	}) {
		if err != nil {
			return expiryDiscoveryError(ctx, err)
		}
		value, err := tarpstorage.GraphRecords.Verify(ctx, snap, key, i.checkProjectedWidth)
		if err != nil {
			return err
		}
		row, _, err := i.readPrimary(ctx, readPrimary, cursor.generation, tarp.Entry{Key: key, Value: value})
		if err != nil {
			return expiryDiscoveryError(ctx, err)
		}
		if page.visit(key, row, true) {
			return ctx.Err()
		}
	}
	cursor.family++
	cursor.after = nil
	return ctx.Err()
}

// Verify both directions on a single cut. A full table or a table-sized
// membership set need not be retained during startup or generation selection.
func (i tombstoneDeadlineIndex) verify(ctx context.Context, snap *tarp.Snapshot, gen uint64, hidden bool) error {
	revision, err := i.revision(ctx, snap, gen)
	if err != nil {
		return err
	}
	if revision == 0 {
		// Interrupted active builds can resume on the next startup. An
		// unpublished generation must either finish its build or have no
		// projection rows before it becomes the selected generation.
		if hidden {
			_, err := tarpstorage.GraphRecords.Read(ctx, snap, i.revisionKey(gen), rowcodec.RequireValueWidth(8, "tombstone revision"))
			if !errors.Is(err, tarp.ErrNotFound) {
				if err != nil && !errors.Is(err, ErrInvalidRow) {
					return err
				}
				return fmt.Errorf("%w: %s tombstone revision without a deadline marker", ErrInvalidRow, i.name())
			}
			if i.kind == EdgeTombstone {
				_, err := tarpstorage.GraphRecords.Read(ctx, snap, edgeFloorCensusKey(gen), rowcodec.RequireValueWidth(edgeFloorCensusBytes, "Edge floor census"))
				if !errors.Is(err, tarp.ErrNotFound) {
					if err != nil && !errors.Is(err, ErrInvalidRow) {
						return err
					}
					return fmt.Errorf("%w: Edge floor census without a deadline marker", ErrInvalidRow)
				}
			}
			prefix := deadlineRowPrefix(gen, i.family)
			for _, err := range snap.KeysPrefix(ctx, prefix) {
				if err != nil {
					return err
				}
				return fmt.Errorf("%w: partial %s tombstone deadline projection", ErrInvalidRow, i.name())
			}
		}
		return ctx.Err()
	}
	primary := deadlineRowPrefix(gen, byte(i.kind))
	var tombstones uint64
	for row, err := range scanFloorRows(ctx, snap, primary) {
		if err != nil {
			return err
		}
		floor, err := decodeFloor(i.kind, row.Value)
		if err != nil {
			return err
		}
		if err := i.checkCompanion(ctx, snap, gen, row.Key, floor.Expiration); err != nil {
			return err
		}
		tombstones++
	}
	for row, err := range i.scanDeadlines(ctx, snap, gen) {
		if err != nil {
			return err
		}
		if _, _, err := i.readPinnedPrimary(ctx, snap, gen, row); err != nil {
			return err
		}
	}
	if i.kind == EdgeTombstone {
		census, err := readEdgeFloorCensus(ctx, snap, gen, revision)
		if err != nil {
			return err
		}
		barriers, err := countEdgeBarriers(ctx, snap, gen)
		if err != nil {
			return err
		}
		if census.Barriers != barriers || census.Tombstones != tombstones {
			return fmt.Errorf("%w: Edge floor census differs from the canonical rows", ErrInvalidRow)
		}
	}
	return ctx.Err()
}

func (i tombstoneDeadlineIndex) build(ctx context.Context, snap *tarp.Snapshot, gen uint64, apply func(*generationWriter) error) error {
	ready, err := i.ready(ctx, snap, gen)
	if err != nil {
		return err
	}
	if ready {
		return i.verify(ctx, snap, gen, false)
	}
	batch := newGenerationBatch(ctx, gen, expiryChunkRows, expiryChunkBytes, apply)
	prefix := deadlineRowPrefix(gen, i.family)
	for key, err := range snap.KeysPrefix(ctx, prefix) {
		if err != nil {
			return err
		}
		batch.Delete(key)
		if err := batch.Err(); err != nil {
			return err
		}
	}
	primary := deadlineRowPrefix(gen, byte(i.kind))
	var tombstones uint64
	for row, err := range scanFloorRows(ctx, snap, primary) {
		if err != nil {
			return err
		}
		if err := i.checkIdentity(row.Key); err != nil {
			return fmt.Errorf("%w: invalid %s tombstone identity: %w", ErrInvalidRow, i.name(), err)
		}
		floor, err := decodeFloor(i.kind, row.Value)
		if err != nil {
			return err
		}
		key, err := i.key(gen, row.Key, floor.Expiration)
		if err != nil {
			return err
		}
		batch.Put(key, nil)
		tombstones++
		if err := batch.Err(); err != nil {
			return err
		}
	}
	// Flush data first. Completion and its starting revision must become
	// visible together, including when the last data chunk filled the batch.
	if err := batch.Flush(); err != nil {
		return err
	}
	if err := i.stageNextRevision(batch, gen, 0); err != nil {
		return err
	}
	if i.kind == EdgeTombstone {
		barriers, err := countEdgeBarriers(ctx, snap, gen)
		if err != nil {
			return err
		}
		putEdgeFloorCensus(batch, gen, 1, EdgeFloorCensus{Barriers: barriers, Tombstones: tombstones})
	}
	batch.Put(prefix, []byte(i.marker))
	return batch.Flush()
}

// Stage secondary edits from a final primary row and its exact writer
// preimage. Distinct primary keys cannot produce the same secondary row.
func (i tombstoneDeadlineIndex) stage(ctx context.Context, snap *tarp.Snapshot, gen uint64, writer Writer, key, value []byte, remove bool) (bool, int64, error) {
	kind := FloorKind(key[9])
	var next Floor
	var err error
	if !remove {
		next, err = decodeFloor(kind, value)
		if err != nil {
			return false, 0, err
		}
	}
	old, found, err := readFloor(ctx, snap, key, kind)
	if err != nil {
		return false, 0, err
	}
	if found && kind != VertexTombstone && kind != EdgeBarrier {
		// A stored Edge floor cannot silently repair a damaged
		// certified companion while changing its primary row.
		if err := i.checkCompanion(ctx, snap, gen, key, old.Expiration); err != nil {
			return false, 0, err
		}
	}
	var delta int64
	if old.HLC != (hlc.Timestamp{}) {
		delta--
	}
	if next.HLC != (hlc.Timestamp{}) {
		delta++
	}
	if old.Expiration.Equal(next.Expiration) {
		return old.HLC != next.HLC, delta, nil
	}
	if !old.Expiration.IsZero() {
		prior, err := i.key(gen, key, old.Expiration)
		if err != nil {
			return false, 0, err
		}
		writer.Delete(prior)
	}
	if !next.Expiration.IsZero() {
		projected, err := i.key(gen, key, next.Expiration)
		if err != nil {
			return false, 0, err
		}
		writer.Put(projected, nil)
	}
	return true, delta, nil
}

// EnsureTombstoneDeadlines builds or verifies the serving graph's ordered
// tombstone projections before consumers begin discovering due work.
func (db *DB) EnsureTombstoneDeadlines(ctx context.Context) error {
	return db.ensureTombstoneDeadlines(ctx, tombstoneDeadlineIndexes[:])
}

func (db *DB) ensureTombstoneDeadlines(ctx context.Context, indexes []tombstoneDeadlineIndex) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	snap, err := db.derivedBuildSnapshot(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = snap.Close() }()
	for _, index := range indexes {
		if err := index.build(ctx, snap, db.head.active, func(writer *generationWriter) error {
			return db.apply(&writer.batch)
		}); err != nil {
			return err
		}
	}
	return nil
}

// BuildTombstoneDeadlines builds the ordered projections of the hidden
// generation. The caller keeps primary floors immutable through selection.
func (g *Generation) BuildTombstoneDeadlines(ctx context.Context) error {
	return g.buildTombstoneDeadlines(ctx, tombstoneDeadlineIndexes[:])
}

func (g *Generation) buildTombstoneDeadlines(ctx context.Context, indexes []tombstoneDeadlineIndex) error {
	return g.Inspect(ctx, func(_, staged GenerationRows) error {
		for _, index := range indexes {
			if err := index.build(ctx, staged.snapshot, g.id, func(writer *generationWriter) error {
				return g.applyBatch(ctx, writer)
			}); err != nil {
				return err
			}
		}
		return nil
	})
}

func verifyTombstoneDeadlines(ctx context.Context, snap *tarp.Snapshot, gen uint64, hidden bool) error {
	for _, index := range tombstoneDeadlineIndexes {
		if err := index.verify(ctx, snap, gen, hidden); err != nil {
			return err
		}
	}
	return nil
}

func verifySelectedEdgeDeadlines(ctx context.Context, snap *tarp.Snapshot, active, staged uint64) error {
	for _, id := range [...]int{contributionDeadlineIndex, edgeDeadlineIndex} {
		index := tombstoneDeadlineIndexes[id]
		ready, err := index.ready(ctx, snap, active)
		if err != nil {
			return err
		}
		if !ready {
			continue
		}
		ready, err = index.ready(ctx, snap, staged)
		if err != nil {
			return err
		}
		if !ready {
			return fmt.Errorf("%w: selected Graph has no %s tombstone deadline index", ErrInvalidRow, index.name())
		}
	}
	return nil
}

func (i tombstoneDeadlineIndex) oldest(ctx context.Context, v GenerationRows, skip func(tarp.Entry) (bool, error)) (time.Time, bool, error) {
	if v.generationCut == nil || v.snapshot == nil {
		return time.Time{}, false, ErrGenerationChanged
	}
	revision, err := i.revision(ctx, v.snapshot, v.generation)
	if err != nil || revision == 0 {
		return time.Time{}, false, err
	}
	for row, err := range i.scanDeadlines(ctx, v.snapshot, v.generation) {
		if err != nil {
			return time.Time{}, true, err
		}
		primary, deadline, err := i.readPinnedPrimary(ctx, v.snapshot, v.generation, row)
		if err != nil {
			return time.Time{}, true, err
		}
		if skip != nil {
			masked, err := skip(primary)
			if err != nil {
				return time.Time{}, true, err
			}
			if masked {
				continue
			}
		}
		return deadline, true, nil
	}
	return time.Time{}, true, ctx.Err()
}
