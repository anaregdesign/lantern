package graphstore

import (
	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/lantern/core/graphstore/internal/topology"
	"github.com/anaregdesign/tarp"
)

// TopologyDegree counts structurally retained Edge buckets.
type TopologyDegree = topology.Degree

// TopologyStats describes the retained Edge corpus.
type TopologyStats = topology.Stats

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
