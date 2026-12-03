package graphstore

import (
	"bytes"
	"context"
	"fmt"
	"iter"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/lantern/core/graphstore/internal/topology"
	"github.com/anaregdesign/tarp"
)

// TopologyDegree counts structurally retained Edge buckets.
type TopologyDegree = topology.Degree

// TopologyStats describes the retained Edge corpus.
type TopologyStats = topology.Stats

// VerifyTopology proves the exact incoming pair, endpoint degrees and corpus
// totals of all retained Edge headers on one active or hidden cut. It walks
// ordered structural rows with bounded workspace and depends on no cache
// projection. Payloads and Source order are checked by graph recovery.
func (v GenerationRows) VerifyTopology(ctx context.Context) (TopologyStats, error) {
	if v.generationCut == nil || v.snapshot == nil {
		return TopologyStats{}, ErrGenerationChanged
	}
	if err := ctx.Err(); err != nil {
		return TopologyStats{}, err
	}
	snap, gen := v.snapshot, v.generation
	incoming, err := hasIncomingEdgeIndex(snap, gen)
	if err != nil {
		return TopologyStats{}, err
	}
	if !incoming {
		return TopologyStats{}, fmt.Errorf("%w: missing incoming Edge completion marker", ErrInvalidRow)
	}
	prefix, err := rowcodec.FamilyPrefix(gen, rowcodec.TopologyFamily)
	if err != nil {
		return TopologyStats{}, err
	}
	bounds := prefixBounds(prefix).after(prefix, false)
	next, stop := iter.Pull2(snap.ScanRange(ctx, bounds.lower, bounds.upper))
	defer stop()
	want, err := topology.VerifyDegrees(ctx, snap, gen, func(key []byte, degree TopologyDegree) error {
		row, err, found := next()
		if err != nil {
			return err
		}
		if !found || !bytes.Equal(row.Key, key) || !bytes.Equal(row.Value, topology.EncodeCounts(degree.In, degree.Out)) {
			return fmt.Errorf("%w: incorrect topology degree projection", ErrInvalidRow)
		}
		return nil
	})
	if err != nil {
		return TopologyStats{}, err
	}
	if _, err, more := next(); err != nil {
		return TopologyStats{}, err
	} else if more {
		return TopologyStats{}, fmt.Errorf("%w: orphan topology degree projection", ErrInvalidRow)
	}
	actual, found, err := topology.ReadStats(snap, gen)
	if err != nil {
		return TopologyStats{}, err
	}
	if !found || actual != want {
		return TopologyStats{}, fmt.Errorf("%w: incorrect topology totals", ErrInvalidRow)
	}
	return actual, ctx.Err()
}

// GetTopologyStats returns the corpus totals on one pinned cut. An absent
// totals row means this generation has no certified topology projection.
func (r *Rows[K, V]) GetTopologyStats(snap *tarp.Snapshot, gen uint64) (TopologyStats, bool, error) {
	return topology.ReadStats(snap, gen)
}

// HasTopologyStats checks the completion record on the same pinned cut.
func (r *Rows[K, V]) HasTopologyStats(snap *tarp.Snapshot, gen uint64) (bool, error) {
	_, found, err := topology.ReadStats(snap, gen)
	return found, err
}

// GetTopologyDegree returns the structurally retained counts for key. A
// missing row represents zero counts on a cut with certified topology stats.
func (r *Rows[K, V]) GetTopologyDegree(snap *tarp.Snapshot, gen uint64, key K) (TopologyDegree, error) {
	physical, err := r.vertexKey(gen, rowcodec.TopologyFamily, key)
	if err != nil {
		return TopologyDegree{}, err
	}
	return topology.ReadDegree(snap, physical)
}
