package graphstore

import (
	"bytes"
	"context"
	"iter"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/tarp"
)

// EdgeCausalRecord joins a bucket with its retained D3 and D4 on one cut.
// A floor can outlive its bucket, and a present bucket can have a zero HLC.
type EdgeCausalRecord[K comparable] struct {
	Key           EdgeKey[K]
	Header        Edge
	HeaderPresent bool
	Floors        EdgeCausalFloors
}

type edgeCausalCursor struct {
	family byte
	prefix int
	row    tarp.Entry
	next   func() (tarp.Entry, error, bool)
}

func (c *edgeCausalCursor) advance() error {
	row, err, more := c.next()
	c.row = row
	if !more {
		c.row = tarp.Entry{}
	}
	return err
}

func (c *edgeCausalCursor) tuple() []byte { return c.row.Key[c.prefix:] }

// EdgeCausalRecords visits the union of the three primary families in their
// common key order. It holds one row per family and checks each D4 companion
// when the owning cut carries a certified deadline index.
func (r *Rows[K, V]) EdgeCausalRecords(ctx context.Context, cut GenerationRows) iter.Seq2[EdgeCausalRecord[K], error] {
	return func(yield func(EdgeCausalRecord[K], error) bool) {
		if err := r.walkEdgeCausalRecords(ctx, cut, yield); err != nil {
			yield(EdgeCausalRecord[K]{}, err)
		}
	}
}

func (r *Rows[K, V]) walkEdgeCausalRecords(ctx context.Context, cut GenerationRows, yield func(EdgeCausalRecord[K], error) bool) error {
	if cut.generationCut == nil || cut.snapshot == nil {
		return ErrGenerationChanged
	}
	index := tombstoneDeadlineIndexes[edgeDeadlineIndex]
	certified, err := index.ready(ctx, cut.snapshot, cut.generation)
	if err != nil {
		return err
	}
	families := [...]byte{rowcodec.EdgeFamily, byte(EdgeBarrier), byte(EdgeTombstone)}
	var cursors [len(families)]edgeCausalCursor
	for i, family := range families {
		prefix := deadlineRowPrefix(cut.generation, family)
		checkWidth := checkFloorWidth
		if family == rowcodec.EdgeFamily {
			checkWidth = checkEdgeValueWidth
		}
		keys := cut.snapshot.KeysPrefix(ctx, prefix)
		next, stop := iter.Pull2(rowcodec.ScanSized(ctx, cut.snapshot, keys, checkWidth))
		defer stop()
		cursors[i] = edgeCausalCursor{family: family, prefix: len(prefix), next: next}
		if err := cursors[i].advance(); err != nil {
			return err
		}
	}
	for {
		lowest := -1
		for i := range cursors {
			if cursors[i].row.Key != nil && (lowest < 0 || bytes.Compare(cursors[i].tuple(), cursors[lowest].tuple()) < 0) {
				lowest = i
			}
		}
		if lowest < 0 {
			return ctx.Err()
		}
		key, err := r.expiryEdgeKey(cursors[lowest].row.Key)
		if err != nil {
			return err
		}
		record := EdgeCausalRecord[K]{Key: key}
		var consumed [len(cursors)]bool
		for i, cursor := range cursors {
			if cursor.row.Key == nil || !bytes.Equal(cursor.tuple(), cursors[lowest].tuple()) {
				continue
			}
			if err := r.readEdgeCausalRecordRow(ctx, cut, index, certified, cursor, &record); err != nil {
				return err
			}
			consumed[i] = true
		}
		if !yield(record, nil) {
			return nil
		}
		for i, advance := range consumed {
			if advance {
				if err := cursors[i].advance(); err != nil {
					return err
				}
			}
		}
	}
}

func (r *Rows[K, V]) readEdgeCausalRecordRow(ctx context.Context, cut GenerationRows, index tombstoneDeadlineIndex,
	certified bool, cursor edgeCausalCursor, record *EdgeCausalRecord[K],
) error {
	if cursor.family == rowcodec.EdgeFamily {
		header, err := decodeEdge(cursor.row.Value)
		record.Header, record.HeaderPresent = header, true
		return err
	}
	floor, err := decodeFloor(FloorKind(cursor.family), cursor.row.Value)
	if err != nil {
		return err
	}
	if cursor.family == byte(EdgeBarrier) {
		record.Floors.Barrier = floor.HLC
		return nil
	}
	record.Floors.Tombstone = floor
	if certified {
		return index.checkCompanion(ctx, cut.snapshot, cut.generation, cursor.row.Key, floor.Expiration)
	}
	return nil
}
