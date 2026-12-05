package graphstore

import (
	"context"
	"fmt"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/lantern/core/graphstore/internal/topology"
	"github.com/anaregdesign/tarp"
)

// EnsureTopologyStats certifies the active generation before serving. This
// derived build does not advance the application revision.
func (db *DB) EnsureTopologyStats(ctx context.Context) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	snap, err := db.derivedBuildSnapshot(ctx)
	if err != nil {
		return err
	}
	defer snap.Close()
	return buildTopologyStats(ctx, snap, db.head.active, func(writer *generationWriter) error {
		return db.apply(&writer.batch)
	})
}

// BuildTopologyStats certifies a hidden generation after all of its Edge
// headers and incoming keys have been staged. The caller owns that graph
// image and must finish this build before publishing or changing its Edges.
func (g *Generation) BuildTopologyStats(ctx context.Context) error {
	if err := g.buildSourceCensus(ctx); err != nil {
		return err
	}
	db := g.db
	db.mu.Lock()
	if err := g.checkBaseLocked(); err != nil {
		db.mu.Unlock()
		return err
	}
	snap, err := db.derivedBuildSnapshot(ctx)
	db.mu.Unlock()
	if err != nil {
		return err
	}
	defer snap.Close()
	apply := func(writer *generationWriter) error {
		return g.applyBatch(ctx, writer)
	}
	return buildTopologyStats(ctx, snap, g.id, apply)
}

// Caller holds db.mu.
func (db *DB) derivedBuildSnapshot(ctx context.Context) (*tarp.Snapshot, error) {
	if err := db.available(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return db.raw.Snapshot()
}

func buildTopologyStats(ctx context.Context, snap *tarp.Snapshot, gen uint64, apply func(*generationWriter) error) error {
	if _, ready, err := topology.ReadStats(snap, gen); err != nil || ready {
		return err
	}
	incoming, err := hasIncomingEdgeIndex(snap, gen)
	if err != nil {
		return err
	}
	if !incoming {
		return fmt.Errorf("%w: topology build requires the incoming Edge projection", ErrInvalidRow)
	}
	totals, err := rowcodec.FamilyPrefix(gen, rowcodec.TopologyFamily)
	if err != nil {
		return err
	}
	builder := newGenerationBatch(ctx, gen, 512, 1<<20, apply)
	// An aborted startup can leave working rows. Remove them before rebuilding
	// so changes made by startup expiry cannot leave a stale endpoint count.
	lo, hi := tarp.PrefixRange(totals)
	for key, err := range snap.KeysRange(ctx, lo, hi) {
		if err != nil {
			return err
		}
		if err := builder.stage(key, nil, true); err != nil {
			return err
		}
	}
	stats, err := topology.BuildDegrees(ctx, snap, gen, func(key []byte, degree TopologyDegree) error {
		return builder.stage(key, topology.EncodeCounts(degree.In, degree.Out), false)
	})
	if err != nil {
		return err
	}
	if err := builder.stage(totals, topology.EncodeCounts(stats.NonemptyTails, stats.Edges), false); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return builder.Flush()
}
