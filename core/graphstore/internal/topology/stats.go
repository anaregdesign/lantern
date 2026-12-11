// Package topology maintains stored graph counts from pinned row views.
package topology

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"math"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	"github.com/anaregdesign/tarp"
)

// Writer stages the derived row edits in the caller's active batch.
type Writer interface {
	Put(key, value []byte)
	Delete(key []byte)
}

// Degree counts structurally retained Edge buckets. Source weights,
// endpoint visibility and expiration at read time do not change the count.
type Degree struct {
	In, Out uint64
}

// Stats is the retained graph corpus used by Edge weighting.
type Stats struct {
	NonemptyTails, Edges uint64
}

// CountsSize is the encoded width of a topology total or degree row.
const CountsSize = 16

func (s Stats) Valid() bool {
	return s.NonemptyTails <= s.Edges && (s.NonemptyTails != 0 || s.Edges == 0)
}

func ReadStats(snap *tarp.Snapshot, gen uint64) (Stats, bool, error) {
	key, err := rowcodec.FamilyPrefix(gen, rowcodec.TopologyFamily)
	if err != nil {
		return Stats{}, false, err
	}
	return rowcodec.ReadSized(context.Background(), snap, key, func(value []byte) (Stats, error) {
		stats := Stats{binary.BigEndian.Uint64(value), binary.BigEndian.Uint64(value[8:])}
		if !stats.Valid() {
			return Stats{}, fmt.Errorf("%w: inconsistent topology totals", rowcodec.ErrInvalidRow)
		}
		return stats, nil
	}, nil, rowcodec.RequireValueWidth(CountsSize, "topology totals"))
}

func ReadDegree(snap *tarp.Snapshot, physical []byte) (Degree, error) {
	degree, _, err := rowcodec.ReadSized(context.Background(), snap, physical, func(value []byte) (Degree, error) {
		degree := Degree{binary.BigEndian.Uint64(value), binary.BigEndian.Uint64(value[8:])}
		if degree == (Degree{}) {
			return Degree{}, fmt.Errorf("%w: empty topology degree row", rowcodec.ErrInvalidRow)
		}
		return degree, nil
	}, nil, rowcodec.RequireValueWidth(CountsSize, "topology degree"))
	return degree, err
}

// VerifyDegree checks the matched row against its ordered Edge census on DATA,
// rather than relying on the point-read cache.
func VerifyDegree(ctx context.Context, snap *tarp.Snapshot, physical []byte, want Degree) error {
	value, err := tarpstorage.GraphRecords.Verify(ctx, snap, physical, rowcodec.RequireValueWidth(CountsSize, "topology degree"))
	if err != nil {
		return err
	}
	if !bytes.Equal(value, EncodeCounts(want.In, want.Out)) {
		return fmt.Errorf("%w: incorrect topology degree projection", rowcodec.ErrInvalidRow)
	}
	return nil
}

func Key(gen uint64, encoded string) ([]byte, error) {
	return rowcodec.VertexTupleCodec.Encode(rowcodec.VertexTuple{
		Header: rowcodec.Header{Domain: rowcodec.GraphDomain, Generation: gen, Family: rowcodec.TopologyFamily},
		Key:    encoded,
	})
}

func EncodeCounts(first, second uint64) []byte {
	var value [CountsSize]byte
	binary.BigEndian.PutUint64(value[:8], first)
	binary.BigEndian.PutUint64(value[8:], second)
	return value[:]
}

// Changes observes the incoming keys co-written with Edge headers.
// Header-only updates leave those keys untouched. The final state per pair
// handles repeated writes without counting intermediate operations.
type Changes struct {
	keys map[string]bool
}

func (t *Changes) Note(key []byte, present bool) {
	if len(key) <= 10 || key[0] != rowcodec.GraphDomain || key[9] != rowcodec.IncomingEdgeFamily {
		return
	}
	if t.keys == nil {
		t.keys = make(map[string]bool)
	}
	t.keys[string(key)] = present
}

type topologyDegreeChange struct {
	key []byte
	Degree
}

func (t *Changes) Apply(ctx context.Context, snap *tarp.Snapshot, gen uint64, w Writer) error {
	if len(t.keys) == 0 {
		return nil
	}
	stats, ready, err := ReadStats(snap, gen)
	if err != nil || !ready {
		return err
	}
	initial := stats
	degrees := make(map[string]topologyDegreeChange)
	load := func(encoded string) (topologyDegreeChange, error) {
		if change, ok := degrees[encoded]; ok {
			return change, nil
		}
		key, err := Key(gen, encoded)
		if err != nil {
			return topologyDegreeChange{}, err
		}
		degree, err := ReadDegree(snap, key)
		if err == nil && (degree.In > initial.Edges || degree.Out > initial.Edges) {
			err = fmt.Errorf("%w: topology degree exceeds the retained Edge count", rowcodec.ErrInvalidRow)
		}
		return topologyDegreeChange{key, degree}, err
	}
	for key, present := range t.keys {
		physical := []byte(key)
		existed := false
		for _, err := range snap.KeysRange(ctx, physical, append(bytes.Clone(physical), 0)) {
			if err != nil {
				return err
			}
			existed = true
			break
		}
		if existed == present {
			continue
		}
		reverse, err := rowcodec.EdgeTupleCodec.Decode(physical)
		if err != nil {
			return fmt.Errorf("%w: decode topology transition: %w", rowcodec.ErrInvalidRow, err)
		}
		tail, err := load(reverse.Head)
		if err != nil {
			return err
		}
		wasNonempty := tail.Out != 0
		if err := ChangeCount(&tail.Out, present); err != nil {
			return err
		}
		degrees[reverse.Head] = tail
		if nowNonempty := tail.Out != 0; nowNonempty != wasNonempty {
			if err := ChangeCount(&stats.NonemptyTails, nowNonempty); err != nil {
				return err
			}
		}
		// Load after recording the out-degree so self-loops update both
		// counters of the same Vertex row.
		head, err := load(reverse.Tail)
		if err != nil {
			return err
		}
		if err := ChangeCount(&head.In, present); err != nil {
			return err
		}
		degrees[reverse.Tail] = head
		if err := ChangeCount(&stats.Edges, present); err != nil {
			return err
		}
	}
	if !stats.Valid() {
		return fmt.Errorf("%w: topology transitions produce inconsistent totals", rowcodec.ErrInvalidRow)
	}
	for _, change := range degrees {
		if change.Degree == (Degree{}) {
			w.Delete(change.key)
		} else {
			w.Put(change.key, EncodeCounts(change.In, change.Out))
		}
	}
	if stats != initial {
		key, err := rowcodec.FamilyPrefix(gen, rowcodec.TopologyFamily)
		if err != nil {
			return err
		}
		w.Put(key, EncodeCounts(stats.NonemptyTails, stats.Edges))
	}
	return ctx.Err()
}

func ChangeCount(count *uint64, increase bool) error {
	if increase {
		if *count == math.MaxUint64 {
			return fmt.Errorf("%w: topology counter overflow", rowcodec.ErrInvalidRow)
		}
		*count++
	} else {
		if *count == 0 {
			return fmt.Errorf("%w: topology counter underflow", rowcodec.ErrInvalidRow)
		}
		*count--
	}
	return nil
}
