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
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	"github.com/anaregdesign/tarp"
)

const (
	tarpSearchBase         byte = 26
	searchSelectorMaxBytes      = 8 << 10
)

var errTarpSearchGraphCommitDeferred = errors.New("Tarp Search Graph commit deferred by publication")

// tarpSearchGraphCommit fences selected Graph service rows only. Startup and
// detached tools can use the zero value before they expose a serving cut.
type tarpSearchGraphCommit func(context.Context, func() error) error

func (commit tarpSearchGraphCommit) run(ctx context.Context, write func() error) error {
	if commit != nil {
		return commit(ctx, write)
	}
	return write()
}

func (s *Executor) commitTarpSearchGraphRows(ctx context.Context, write func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// Ordinary writers can own publication while waiting for Search
	// admission. Borrow just the Snapshot cut for the Graph-row commit.
	// A waiting Snapshot can itself be behind an ordinary writer.
	if !s.snapshotReadCutMu.TryRLock() {
		return errTarpSearchGraphCommitDeferred
	}
	defer s.snapshotReadCutMu.RUnlock()
	if s.storageFault() != nil {
		return errTarpSearchGraphCommitDeferred
	}
	if s.snapshotInstallFaulted {
		// Internal Search rows may follow this attempt's confirmed Graph
		// selector while the local projection still fences public Search.
		attempt := s.activeSnapshotInstall.Load()
		if attempt == nil || !attempt.searchCommitOnSelectedGraph {
			return errTarpSearchGraphCommitDeferred
		}
	}
	return write()
}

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
	value, err := readTarpSearchSelector(ctx, snap, generation)
	if err != nil {
		return ref, err
	}
	if json.Unmarshal(value, &ref) != nil || ref.ID == 0 ||
		ref.Source.Watermark.IsZero() || ref.Source.Digest == ([32]byte{}) {
		return tarpSearchBaseRef{}, errTarpSearchCut
	}
	return ref, nil
}

func readTarpSearchSelector(ctx context.Context, snap *tarp.Snapshot, generation uint64) ([]byte, error) {
	return tarpstorage.GraphRecords.Read(ctx, snap, tarpServiceKey(generation, tarpSearchBase), func(width int64) error {
		if width > searchSelectorMaxBytes {
			return errTarpSearchCut
		}
		return nil
	})
}

// selectTarpSearchBase publishes an already durable derived base reference
// after verifying its identity and all intervening Graph changes. The graph
// head remains authoritative even if the detached index cannot reopen.
func selectTarpSearchBase(ctx context.Context, graph *graphstore.DB, derived *tarpstorage.SearchDB, ref tarpSearchBaseRef, analyzer search.Analyzer, scorer search.Scorer, maxBytes, maxKeys int, options ...search.IndexOption) error {
	return selectTarpSearchBaseWithRetry(ctx, graph, derived, ref, nil, nil, analyzer, scorer, maxBytes, maxKeys, options...)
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

func selectTarpSearchBaseWithRetry(ctx context.Context, graph *graphstore.DB, derived *tarpstorage.SearchDB, ref tarpSearchBaseRef, retry *tarpSearchAdvanceSelection, commit tarpSearchGraphCommit, analyzer search.Analyzer, scorer search.Scorer, maxBytes, maxKeys int, options ...search.IndexOption) error {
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
	if len(encoded) > searchSelectorMaxBytes {
		return errTarpSearchCut
	}
	prepare := func(gen, lineage uint64, snapshot *tarp.Snapshot, batch graphstore.Writer) error {
		if err := tarpSearchSelectorContextError(ctx); err != nil {
			return err
		}
		var alreadySelected bool
		if retry != nil {
			var err error
			alreadySelected, err = retry.checkGraph(ctx, gen, lineage, snapshot)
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
	}
	return commit.run(ctx, func() error { return graph.UpdateServiceRowsWithLineage(ctx, prepare) })
}

// checkGraph compares the admitted lineage and selector on the same writer cut.
func (pending *tarpSearchAdvanceSelection) checkGraph(ctx context.Context, gen, lineage uint64, snapshot *tarp.Snapshot) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if lineage != pending.lineage {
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

func openSelectedTarpSearchBase(ctx context.Context, graph *graphstore.ReadView, derived *tarpstorage.SearchDB, analyzer search.Analyzer, scorer search.Scorer, options ...search.IndexOption) (*search.DiskIndex, error) {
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

// reclaimChanges removes coverable changes after Graph durably
// selects their replacement base. Older already-pinned Graph snapshots keep
// their keys through Tarp's normal isolation. Each writer turn borrows the
// same admission as base selection and yields it between bounded batches.
func (reader *tarpDiskSearchReader) reclaimChanges(ctx context.Context, graph *graphstore.DB, activated tarpSearchBaseRef) error {
	expected, err := json.Marshal(activated)
	if err != nil {
		return err
	}
	for {
		release, err := reader.holdAdmission(ctx)
		if err != nil {
			return err
		}
		done := false
		prepare := func(gen uint64, snapshot *tarp.Snapshot, batch graphstore.Writer) error {
			selected, err := readTarpSearchSelector(ctx, snapshot, gen)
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
			next, err := cut.reclaim(ctx, snapshot, batch, gen, cut.first, activated.Source.Sequence)
			if err != nil {
				return err
			}
			cut.first = next
			if !cut.valid() {
				return errTarpSearchCut
			}
			batch.Put(tarpServiceKey(gen, tarpSearchSource), cut.encode())
			done = cut.first > activated.Source.Sequence
			return ctx.Err()
		}
		err = reader.commitGraph.run(ctx, func() error { return graph.UpdateServiceRows(ctx, prepare) })
		release()
		if err != nil || done {
			return err
		}
	}
}

// reclaimSearchMaintenanceTurn retires a suffix already invalidated on the
// Graph cut, even when the Search sidecar cannot open. It neither selects a
// derived base nor reads from the sidecar. Tarp keeps previously pinned cuts.
func (s *Executor) reclaimSearchMaintenanceTurn(ctx context.Context) error {
	r := s.runtime
	if r == nil || r.tarp == nil || r.closed.Load() || !s.replicationCutMu.TryRLock() {
		return nil
	}
	defer s.replicationCutMu.RUnlock()
	if s.publicGraphFaultLocked() || s.snapshotInstallFaulted {
		return nil
	}
	return r.tarp.db.UpdateServiceRows(ctx, func(gen uint64, snapshot *tarp.Snapshot, batch graphstore.Writer) error {
		cut, err := readTarpSearchCut(ctx, snapshot, gen)
		if errors.Is(err, tarp.ErrNotFound) {
			return nil
		}
		if err != nil || cut.retiring == 0 {
			return err
		}
		next, err := cut.reclaim(ctx, snapshot, batch, gen, cut.retiring, cut.retiredLast)
		if err != nil {
			return err
		}
		cut.retiring = next
		if cut.retiring > cut.retiredLast {
			cut.retiring, cut.retiredLast = 0, 0
		}
		if !cut.valid() {
			return errTarpSearchCut
		}
		batch.Put(tarpServiceKey(gen, tarpSearchSource), cut.encode())
		return ctx.Err()
	})
}

func (c *tarpSearchCut) reclaim(ctx context.Context, snapshot *tarp.Snapshot, batch graphstore.Writer, gen, first, through uint64) (uint64, error) {
	next, removed, err := stageTarpSearchReclaim(ctx, snapshot, batch, gen, first, through, searchJournalMaxRows)
	if err != nil {
		return 0, err
	}
	if removed.bytes > c.usage.bytes || removed.keys > c.usage.keys {
		return 0, errTarpSearchCut
	}
	c.usage.bytes -= removed.bytes
	c.usage.keys -= removed.keys
	return next, nil
}

// stageTarpSearchReclaim validates and deletes complete sequences in order.
// The requested interval contains only actual journal rows.
func stageTarpSearchReclaim(ctx context.Context, snapshot *tarp.Snapshot, batch graphstore.Writer, gen, first, through uint64, maxRows int) (uint64, tarpSearchJournalUsage, error) {
	lower := tarpSearchSequencePrefix(gen, first)
	next := through + 1 // readTarpSearchCut rejects MaxUint64
	upper := tarpSearchSequencePrefix(gen, next)
	sequence := first
	var footer tarpSearchChangeFooter
	var removed tarpSearchJournalUsage
	var chunk uint32
	rows := 0
	for key, err := range snapshot.KeysRange(ctx, lower, upper) {
		if err != nil {
			return 0, tarpSearchJournalUsage{}, err
		}
		if len(key) != len(lower)+4 || binary.BigEndian.Uint64(key[len(lower)-8:]) != sequence ||
			binary.BigEndian.Uint32(key[len(lower):]) != chunk {
			return 0, tarpSearchJournalUsage{}, errTarpSearchCut
		}
		if chunk == 0 {
			footer, err = readTarpSearchChangeFooter(ctx, snapshot, gen, sequence)
			if err != nil {
				return 0, tarpSearchJournalUsage{}, err
			}
			if int(footer.chunks)+1 > maxRows-rows {
				if rows == 0 {
					return 0, tarpSearchJournalUsage{}, errTarpSearchCut
				}
				return sequence, removed, ctx.Err()
			}
		}
		batch.Delete(key)
		rows++
		if chunk == footer.chunks {
			removed.bytes += footer.usage.bytes
			removed.keys += footer.usage.keys
			sequence++
			chunk = 0
		} else {
			chunk++
		}
	}
	if chunk != 0 || sequence != next {
		return 0, tarpSearchJournalUsage{}, errTarpSearchCut
	}
	return next, removed, ctx.Err()
}
