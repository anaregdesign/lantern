package dataruntime

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/search"
	"github.com/anaregdesign/tarp"
)

const tarpSearchBase byte = 26

type tarpSearchBaseRef struct {
	ID     uint64
	Source search.DiskSource
}

type tarpSearchAdvanceSelection struct {
	before, after tarpSearchBaseRef
	lineage       uint64
	index         *search.DiskIndex
}

func readTarpSearchBaseRef(ctx context.Context, view *graphstore.ReadView) (tarpSearchBaseRef, error) {
	return readTarpSearchBaseRefAt(ctx, view.Snapshot, view.Generation)
}

func readTarpSearchBaseRefAt(ctx context.Context, snap *tarp.Snapshot, generation uint64) (tarpSearchBaseRef, error) {
	var ref tarpSearchBaseRef
	value, err := snap.GetContext(ctx, tarpServiceKey(generation, tarpSearchBase))
	if err != nil {
		return ref, err
	}
	if len(value) > 8<<10 || json.Unmarshal(value, &ref) != nil || ref.ID == 0 ||
		ref.Source.Watermark.IsZero() || ref.Source.Digest == ([32]byte{}) {
		return tarpSearchBaseRef{}, errTarpSearchCut
	}
	return ref, nil
}

// selectTarpSearchBase publishes an already durable derived base reference
// after verifying its identity and all intervening Graph changes. The graph
// head remains authoritative even if the detached index cannot reopen.
func selectTarpSearchBase(ctx context.Context, graph *graphstore.DB, derived *tarp.DB, ref tarpSearchBaseRef, analyzer search.Analyzer, scorer search.Scorer, maxBytes, maxKeys int, options ...search.IndexOption) error {
	return selectTarpSearchBaseWithRetry(ctx, graph, derived, ref, nil, analyzer, scorer, maxBytes, maxKeys, options...)
}

// The committed advance can finish during shutdown under a detached context.
// Its timer may notify later than the original one, so the absolute deadline
// also gates selector admission.
func tarpSearchSelectorContextError(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
		return context.DeadlineExceeded
	}
	return nil
}

func selectTarpSearchBaseWithRetry(ctx context.Context, graph *graphstore.DB, derived *tarp.DB, ref tarpSearchBaseRef, retry *tarpSearchAdvanceSelection, analyzer search.Analyzer, scorer search.Scorer, maxBytes, maxKeys int, options ...search.IndexOption) error {
	if err := tarpSearchSelectorContextError(ctx); err != nil {
		return err
	}
	if ref.ID == 0 || ref.Source.Watermark.IsZero() || ref.Source.Digest == ([32]byte{}) {
		return errTarpSearchCut
	}
	node := graph.NodeID()
	if ref.Source.Store != hex.EncodeToString(node[:]) {
		return errTarpSearchCut
	}
	if _, err := search.OpenDiskIndex(ctx, derived, ref.ID, ref.Source, analyzer, scorer, options...); err != nil {
		if retry != nil && !errors.Is(err, tarp.ErrUnhealthy) && isDerivedSearchFault(err) {
			return errors.Join(errTarpSearchCut, err)
		}
		return err
	}
	encoded, err := json.Marshal(ref)
	if err != nil {
		return err
	}
	if len(encoded) > 8<<10 {
		return errTarpSearchCut
	}
	return graph.Update(func(gen uint64, snapshot *tarp.Snapshot, batch *tarp.WriteBatch) error {
		if err := tarpSearchSelectorContextError(ctx); err != nil {
			return err
		}
		var alreadySelected bool
		if retry != nil {
			var err error
			alreadySelected, err = retry.checkGraph(ctx, graph, gen, snapshot)
			if err != nil {
				return err
			}
		}
		cut, err := readTarpSearchCut(ctx, snapshot, gen)
		if err != nil {
			return err
		}
		if cut.epoch != ref.Source.Epoch {
			return errTarpSearchCut
		}
		if err := visitTarpSearchChanges(ctx, snapshot, gen, cut, ref.Source.Sequence, ref.Source.Digest, maxBytes, maxKeys, func(uint64, string) error {
			return nil
		}); err != nil {
			return err
		}
		if err := tarpSearchSelectorContextError(ctx); err != nil {
			return err
		}
		if !alreadySelected {
			batch.Put(tarpServiceKey(gen, tarpSearchBase), encoded)
		}
		return nil
	})
}

// checkGraph runs under the Graph writer. ReadView supplies the lineage while
// the borrowed writer snapshot supplies the durable selection to compare.
func (pending *tarpSearchAdvanceSelection) checkGraph(ctx context.Context, graph *graphstore.DB, gen uint64, snapshot *tarp.Snapshot) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	active, err := graph.Read()
	if err != nil {
		return false, err
	}
	sameLineage := active.Generation == gen && active.Lineage() == pending.lineage
	if err := active.Close(); err != nil {
		return false, err
	}
	if !sameLineage {
		return false, errTarpSearchCut
	}
	selected, err := readTarpSearchBaseRefAt(ctx, snapshot, gen)
	if errors.Is(err, tarp.ErrNotFound) {
		return false, errTarpSearchCut
	}
	if err != nil {
		return false, err
	}
	if selected.ID != pending.before.ID {
		return false, errTarpSearchCut
	}
	if sameTarpDiskSource(selected.Source, pending.after.Source) {
		return true, nil
	}
	if !sameTarpDiskSource(selected.Source, pending.before.Source) {
		return false, errTarpSearchCut
	}
	return false, nil
}

func openSelectedTarpSearchBase(ctx context.Context, graph *graphstore.ReadView, derived *tarp.DB, analyzer search.Analyzer, scorer search.Scorer, options ...search.IndexOption) (*search.DiskIndex, error) {
	ref, err := readTarpSearchBaseRef(ctx, graph)
	if err != nil {
		return nil, errors.Join(search.ErrIndexIncomplete, err)
	}
	node := graph.Database().NodeID()
	if ref.Source.Store != hex.EncodeToString(node[:]) {
		return nil, errors.Join(search.ErrIndexIncomplete, errTarpSearchCut)
	}
	index, err := search.OpenDiskIndex(ctx, derived, ref.ID, ref.Source, analyzer, scorer, options...)
	if err != nil {
		return nil, errors.Join(search.ErrIndexIncomplete, err)
	}
	return index, nil
}

// reclaimTarpSearchChanges removes coverable changes after Graph durably
// selects their replacement base. Older already-pinned Graph snapshots keep
// their keys through Tarp's normal isolation.
func reclaimTarpSearchChanges(ctx context.Context, graph *graphstore.DB, activated tarpSearchBaseRef) error {
	expected, err := json.Marshal(activated)
	if err != nil {
		return err
	}
	for {
		done := false
		err := graph.Update(func(gen uint64, snapshot *tarp.Snapshot, batch *tarp.WriteBatch) error {
			selected, err := snapshot.GetContext(ctx, tarpServiceKey(gen, tarpSearchBase))
			if err != nil {
				return err
			}
			if !bytes.Equal(selected, expected) {
				return errTarpSearchCut
			}
			cut, err := readTarpSearchCut(ctx, snapshot, gen)
			if err != nil {
				return err
			}
			if cut.epoch != activated.Source.Epoch || cut.last < activated.Source.Sequence {
				return errTarpSearchCut
			}
			if cut.first > activated.Source.Sequence {
				done = true
				return nil
			}
			// Reserve one entry each for the Search source and Graph manifest.
			cut.first, err = stageTarpSearchReclaim(ctx, snapshot, batch, gen, cut.first, activated.Source.Sequence, tarp.MaxWriteBatchEntries-2)
			if err != nil {
				return err
			}
			batch.Put(tarpServiceKey(gen, tarpSearchSource), cut.encode())
			done = cut.first > activated.Source.Sequence
			return ctx.Err()
		})
		if err != nil || done {
			return err
		}
	}
}

// stageTarpSearchReclaim deletes a prefix of whole covered sequences. Every
// delete key has a fixed size, so even a full batch fits the Graph segment.
func stageTarpSearchReclaim(ctx context.Context, snapshot *tarp.Snapshot, batch *tarp.WriteBatch, gen, first, through uint64, maxRows int) (uint64, error) {
	lower := tarpSearchSequencePrefix(gen, first)
	next := through + 1 // readTarpSearchCut rejects MaxUint64
	upper := tarpSearchSequencePrefix(gen, next)
	var keys [][]byte
	var sequence uint64
	var start int
	for key, err := range snapshot.KeysRange(ctx, lower, upper) {
		if err != nil {
			return 0, err
		}
		if len(key) != len(lower)+4 {
			return 0, errTarpSearchCut
		}
		seq := binary.BigEndian.Uint64(key[len(lower)-8:])
		if seq != sequence {
			sequence, start = seq, len(keys)
		}
		if len(keys) == maxRows {
			if start == 0 {
				return 0, errTarpSearchCut // One sequence exceeds an entire batch.
			}
			next, keys = seq, keys[:start]
			break
		}
		keys = append(keys, key)
	}
	for _, key := range keys {
		batch.Delete(key)
	}
	return next, ctx.Err()
}
