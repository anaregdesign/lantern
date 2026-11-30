package graphstore

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"

	"github.com/anaregdesign/tarp"
)

func (p *rowUpdate) finishTopology(ctx context.Context, snap *tarp.Snapshot) error {
	if p.run == nil {
		var changes topologyChanges
		for key, change := range p.pending {
			changes.note([]byte(key), !change.deleted)
		}
		if err := changes.finish(ctx, snap, p.generation, p); err != nil {
			return err
		}
		return p.err
	}
	return p.finishSpilledTopology(ctx, snap)
}

// A spilled graph plan can touch arbitrarily many endpoint keys. Sort each
// incoming-edge transition twice, once by each endpoint, then fold a single
// degree row at a time from the same preimage as the mutation.
func (p *rowUpdate) finishSpilledTopology(ctx context.Context, snap *tarp.Snapshot) (result error) {
	const (
		increase = 1 << iota
		incoming
	)
	deltas := rowSort{ctx: ctx, dir: p.dir}
	defer func() { result = errors.Join(result, deltas.close()) }()
	var stats, initial TopologyStats
	var loaded bool
	var ordinal uint64
	writeDelta := func(endpoint string, direction byte) error {
		key, err := topologyKey(p.generation, endpoint)
		if err != nil {
			return err
		}
		if ordinal == math.MaxUint64 {
			return fmt.Errorf("%w: too many topology edits", ErrInvalidRow)
		}
		ordinal++
		return deltas.set(binary.BigEndian.AppendUint64(key, ordinal), rowChange{value: []byte{direction}})
	}
	for row, err := range p.rows() {
		if err != nil {
			return err
		}
		if len(row.key) <= 10 || row.key[0] != graphDomain || row.key[9] != incomingEdgeFamily {
			continue
		}
		if !loaded {
			var ready bool
			initial, ready, err = readTopologyStats(snap, p.generation)
			if err != nil || !ready {
				return err
			}
			stats, loaded = initial, true
		}
		existed, err := rowExists(ctx, snap, row.key)
		if err != nil {
			return err
		}
		present := !row.deleted
		if existed == present {
			continue
		}
		reverse, err := edgeTupleCodec.Decode([]byte(row.key))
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
		if err := changeTopologyCount(&stats.Edges, present); err != nil {
			return err
		}
	}
	if ordinal == 0 {
		return ctx.Err()
	}
	if err := deltas.seal(); err != nil {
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
			if err := changeTopologyCount(&stats.NonemptyTails, nonempty); err != nil {
				return err
			}
		}
		if degree == (TopologyDegree{}) {
			p.Delete([]byte(key))
		} else {
			p.Put([]byte(key), encodeTopologyCounts(degree.In, degree.Out))
		}
		return p.err
	}
	for delta, err := range deltas.rows() {
		if err != nil {
			return err
		}
		if len(delta.key) <= 8 || delta.deleted || len(delta.value) != 1 || delta.value[0] > increase|incoming {
			return ErrInvalidRow
		}
		if endpoint := delta.key[:len(delta.key)-8]; endpoint != key {
			if err := finishVertex(); err != nil {
				return err
			}
			degree, err = readTopologyDegree(snap, []byte(endpoint))
			if err != nil {
				return err
			}
			if degree.In > initial.Edges || degree.Out > initial.Edges {
				return fmt.Errorf("%w: topology degree exceeds the retained Edge count", ErrInvalidRow)
			}
			key, wasNonempty = endpoint, degree.Out != 0
		}
		count := &degree.Out
		if delta.value[0]&incoming != 0 {
			count = &degree.In
		}
		if err := changeTopologyCount(count, delta.value[0]&increase != 0); err != nil {
			return err
		}
	}
	if err := finishVertex(); err != nil {
		return err
	}
	if !stats.valid() {
		return fmt.Errorf("%w: topology transitions produce inconsistent totals", ErrInvalidRow)
	}
	if stats != initial {
		total, err := familyPrefix(p.generation, topologyFamily)
		if err != nil {
			return err
		}
		p.Put(total, encodeTopologyCounts(stats.NonemptyTails, stats.Edges))
	}
	return p.err
}
