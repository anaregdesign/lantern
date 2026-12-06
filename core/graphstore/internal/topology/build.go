package topology

import (
	"bytes"
	"context"
	"fmt"
	"iter"
	"math"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/tarp"
)

type topologyCount struct {
	key   []byte
	count uint64
}

// groupedTopology scans one ordered Edge family. The first encoded identity
// is the tail in the primary family and the head in the incoming family.
func groupedTopology(ctx context.Context, snap *tarp.Snapshot, gen uint64, family byte,
	degreePrefix []byte, checkPair func(first, second []byte) error,
) iter.Seq2[topologyCount, error] {
	return func(yield func(topologyCount, error) bool) {
		prefix, err := rowcodec.FamilyPrefix(gen, family)
		if err != nil {
			yield(topologyCount{}, err)
			return
		}
		lower, upper := tarp.PrefixRange(prefix)
		if family == rowcodec.IncomingEdgeFamily {
			// Advance past the family's completion marker.
			lower = append(lower, 0)
		}
		var current topologyCount
		for key, err := range snap.KeysRange(ctx, lower, upper) {
			if err != nil {
				yield(topologyCount{}, err)
				return
			}
			first, second, err := rowcodec.SplitEdgeKeyFields(key[len(prefix):])
			if err != nil {
				yield(topologyCount{}, fmt.Errorf("invalid topology Edge key: %w", err))
				return
			}
			if checkPair != nil {
				if err := checkPair(first, second); err != nil {
					yield(topologyCount{}, err)
					return
				}
			}
			if current.count == 0 || !bytes.Equal(current.key[len(degreePrefix):], first) {
				if current.count != 0 && !yield(current, nil) {
					return
				}
				// A yielded degree key must survive advancing this iterator
				// without keeping the entire Edge row as its backing.
				degreeKey := make([]byte, 0, len(degreePrefix)+len(first))
				current = topologyCount{key: append(append(degreeKey, degreePrefix...), first...)}
			}
			if err := ChangeCount(&current.count, true); err != nil {
				yield(topologyCount{}, err)
				return
			}
		}
		if current.count != 0 {
			yield(current, nil)
		}
	}
}

func BuildDegrees(ctx context.Context, snap *tarp.Snapshot, gen uint64, stage func([]byte, Degree) error) (Stats, error) {
	return buildDegrees(ctx, snap, gen, stage, nil)
}

// VerifyDegrees checks each primary's exact incoming companion while walking
// the same ordered degree streams. Equal totals then rule out orphan pairs.
func VerifyDegrees(ctx context.Context, snap *tarp.Snapshot, gen uint64, verify func([]byte, Degree) error) (Stats, error) {
	incomingPrefix, err := rowcodec.FamilyPrefix(gen, rowcodec.IncomingEdgeFamily)
	if err != nil {
		return Stats{}, err
	}
	return buildDegrees(ctx, snap, gen, verify, func(tail, head []byte) error {
		key := make([]byte, 0, len(incomingPrefix)+len(tail)+len(head))
		key = append(key, incomingPrefix...)
		key = append(key, head...)
		key = append(key, tail...)
		found, err := rowcodec.ReadEmpty(ctx, snap, key, "incoming Edge row")
		if err == nil && !found {
			return fmt.Errorf("%w: missing exact incoming Edge projection", rowcodec.ErrInvalidRow)
		}
		return err
	})
}

func buildDegrees(ctx context.Context, snap *tarp.Snapshot, gen uint64, stage func([]byte, Degree) error,
	checkPair func(first, second []byte) error,
) (Stats, error) {
	degreePrefix, err := rowcodec.FamilyPrefix(gen, rowcodec.TopologyFamily)
	if err != nil {
		return Stats{}, err
	}
	var stats Stats
	var incomingEdges uint64
	nextIn, stopIn := iter.Pull2(groupedTopology(ctx, snap, gen, rowcodec.IncomingEdgeFamily, degreePrefix, nil))
	defer stopIn()
	nextOut, stopOut := iter.Pull2(groupedTopology(ctx, snap, gen, rowcodec.EdgeFamily, degreePrefix, checkPair))
	defer stopOut()
	in, inErr, hasIn := nextIn()
	out, outErr, hasOut := nextOut()
	for hasIn || hasOut {
		if inErr != nil {
			return Stats{}, inErr
		}
		if outErr != nil {
			return Stats{}, outErr
		}
		key := out.key
		if !hasOut || hasIn && bytes.Compare(in.key, key) < 0 {
			key = in.key
		}
		var degree Degree
		if hasIn && bytes.Equal(in.key, key) {
			degree.In = in.count
			in, inErr, hasIn = nextIn()
		}
		if hasOut && bytes.Equal(out.key, key) {
			degree.Out = out.count
			out, outErr, hasOut = nextOut()
		}
		if math.MaxUint64-incomingEdges < degree.In || math.MaxUint64-stats.Edges < degree.Out {
			return Stats{}, fmt.Errorf("%w: topology total overflow", rowcodec.ErrInvalidRow)
		}
		incomingEdges += degree.In
		stats.Edges += degree.Out
		if degree.Out != 0 {
			// Each nonempty tail contributes at least one Edge.
			stats.NonemptyTails++
		}
		if err := stage(key, degree); err != nil {
			return Stats{}, err
		}
	}
	if incomingEdges != stats.Edges {
		return Stats{}, fmt.Errorf("%w: incoming and primary Edge counts differ", rowcodec.ErrInvalidRow)
	}
	return stats, ctx.Err()
}
