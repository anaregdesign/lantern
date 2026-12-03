package topology

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"math"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/tarp"
)

type topologyCount struct {
	identity string
	count    uint64
}

// groupedTopology scans one ordered Edge family. The first encoded identity
// is the tail in the primary family and the head in the incoming family.
func groupedTopology(ctx context.Context, snap *tarp.Snapshot, gen uint64, family byte,
	checkPair func(rowcodec.EdgeTuple) error,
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
			tuple, err := rowcodec.EdgeTupleCodec.Decode(key)
			if err != nil {
				yield(topologyCount{}, fmt.Errorf("%w: decode topology Edge: %w", rowcodec.ErrInvalidRow, err))
				return
			}
			if checkPair != nil {
				if err := checkPair(tuple); err != nil {
					yield(topologyCount{}, err)
					return
				}
			}
			if current.count != 0 && current.identity != tuple.Tail {
				if !yield(current, nil) {
					return
				}
				current.count = 0
			}
			current.identity = tuple.Tail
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
	return buildDegrees(ctx, snap, gen, verify, func(edge rowcodec.EdgeTuple) error {
		edge.Header.Family = rowcodec.IncomingEdgeFamily
		edge.Tail, edge.Head = edge.Head, edge.Tail
		key, err := rowcodec.EncodeEdgeKey(edge)
		if err != nil {
			return err
		}
		value, err := snap.GetContext(ctx, key)
		if errors.Is(err, tarp.ErrNotFound) || err == nil && len(value) != 0 {
			return fmt.Errorf("%w: missing or malformed exact incoming Edge projection", rowcodec.ErrInvalidRow)
		}
		return err
	})
}

func buildDegrees(ctx context.Context, snap *tarp.Snapshot, gen uint64, stage func([]byte, Degree) error,
	checkPair func(rowcodec.EdgeTuple) error,
) (Stats, error) {
	var stats Stats
	var incomingEdges uint64
	nextIn, stopIn := iter.Pull2(groupedTopology(ctx, snap, gen, rowcodec.IncomingEdgeFamily, nil))
	defer stopIn()
	nextOut, stopOut := iter.Pull2(groupedTopology(ctx, snap, gen, rowcodec.EdgeFamily, checkPair))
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
		identity := out.identity
		if !hasOut || hasIn && in.identity < identity {
			identity = in.identity
		}
		var degree Degree
		if hasIn && in.identity == identity {
			degree.In = in.count
			in, inErr, hasIn = nextIn()
		}
		if hasOut && out.identity == identity {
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
		key, err := Key(gen, identity)
		if err != nil {
			return Stats{}, err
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
