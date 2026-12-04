package graphstore

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/lantern/core/graphstore/internal/rowrun"
	"github.com/anaregdesign/lantern/core/graphstore/internal/topology"
	"github.com/anaregdesign/tarp"
)

func (p *rowUpdate) finishTopology(ctx context.Context, snap *tarp.Snapshot, planDir string) error {
	if !p.sorter.Spilled() {
		var changes topology.Changes
		p.sorter.VisitPending(func(key string, present bool) {
			changes.Note([]byte(key), present)
		})
		if err := changes.Apply(ctx, snap, p.generation, p); err != nil {
			return err
		}
		return p.err
	}
	return p.finishSpilledTopology(ctx, snap, planDir)
}

// A spilled graph plan can touch arbitrarily many endpoint keys. Sort each
// incoming-edge transition twice, once by each endpoint, then fold a single
// degree row at a time from the same preimage as the mutation.
func (p *rowUpdate) finishSpilledTopology(ctx context.Context, snap *tarp.Snapshot, planDir string) (result error) {
	const (
		increase = 1 << iota
		incoming
	)
	deltas := rowrun.New(ctx, planDir, maxRecordBytes, p.workspace)
	deltas.UseByteLease(p.byteLease)
	defer func() { result = errors.Join(result, deltas.Close()) }()
	var stats, initial TopologyStats
	var loaded bool
	var ordinal uint64
	writeDelta := func(endpoint string, direction byte) error {
		key, err := topology.Key(p.generation, endpoint)
		if err != nil {
			return err
		}
		if ordinal == math.MaxUint64 {
			return fmt.Errorf("%w: too many topology edits", ErrInvalidRow)
		}
		ordinal++
		return deltas.Set(binary.BigEndian.AppendUint64(key, ordinal), []byte{direction}, false)
	}
	for row, err := range p.sorter.Rows() {
		if err != nil {
			return err
		}
		if len(row.Key) <= 10 || row.Key[0] != rowcodec.GraphDomain || row.Key[9] != rowcodec.IncomingEdgeFamily {
			continue
		}
		if !loaded {
			var ready bool
			initial, ready, err = topology.ReadStats(snap, p.generation)
			if err != nil || !ready {
				return err
			}
			stats, loaded = initial, true
		}
		existed, err := rowExists(ctx, snap, row.Key)
		if err != nil {
			return err
		}
		present := !row.Deleted
		if existed == present {
			continue
		}
		reverse, err := rowcodec.EdgeTupleCodec.Decode([]byte(row.Key))
		if err != nil {
			return fmt.Errorf("%w: decode topology transition: %w", ErrInvalidRow, err)
		}
		var change byte
		if present {
			change = increase
		}
		if err := writeDelta(reverse.Head, change); err != nil {
			return err
		}
		if err := writeDelta(reverse.Tail, change|incoming); err != nil {
			return err
		}
		if err := topology.ChangeCount(&stats.Edges, present); err != nil {
			return err
		}
	}
	if ordinal == 0 {
		return ctx.Err()
	}
	if err := deltas.Seal(); err != nil {
		return err
	}
	var key string
	var degree TopologyDegree
	var wasNonempty bool
	finishVertex := func() error {
		if key == "" {
			return nil
		}
		if nonempty := degree.Out != 0; nonempty != wasNonempty {
			if err := topology.ChangeCount(&stats.NonemptyTails, nonempty); err != nil {
				return err
			}
		}
		if degree == (TopologyDegree{}) {
			p.Delete([]byte(key))
		} else {
			p.Put([]byte(key), topology.EncodeCounts(degree.In, degree.Out))
		}
		return p.err
	}
	for delta, err := range deltas.Rows() {
		if err != nil {
			return err
		}
		if len(delta.Key) <= 8 || delta.Deleted || len(delta.Value) != 1 || delta.Value[0] > increase|incoming {
			return ErrInvalidRow
		}
		if endpoint := delta.Key[:len(delta.Key)-8]; endpoint != key {
			if err := finishVertex(); err != nil {
				return err
			}
			degree, err = topology.ReadDegree(snap, []byte(endpoint))
			if err != nil {
				return err
			}
			if degree.In > initial.Edges || degree.Out > initial.Edges {
				return fmt.Errorf("%w: topology degree exceeds the retained Edge count", ErrInvalidRow)
			}
			key, wasNonempty = endpoint, degree.Out != 0
		}
		count := &degree.Out
		if delta.Value[0]&incoming != 0 {
			count = &degree.In
		}
		if err := topology.ChangeCount(count, delta.Value[0]&increase != 0); err != nil {
			return err
		}
	}
	if err := finishVertex(); err != nil {
		return err
	}
	if !stats.Valid() {
		return fmt.Errorf("%w: topology transitions produce inconsistent totals", ErrInvalidRow)
	}
	if stats != initial {
		total, err := rowcodec.FamilyPrefix(p.generation, rowcodec.TopologyFamily)
		if err != nil {
			return err
		}
		p.Put(total, topology.EncodeCounts(stats.NonemptyTails, stats.Edges))
	}
	return p.err
}
