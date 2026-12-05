package graphstore

import (
	"bytes"
	"context"
	"fmt"
	"iter"
	"slices"
	"syscall"

	"github.com/anaregdesign/tarp"
)

const (
	sourceRetirementPagePairs = 128
	sourceRetirementPageBytes = 1 << 20
)

// reclaimSourceRetirementPage owns one writer cut. It bounds ordinary work
// by rows and encoded bytes, with progress for one valid maximum-sized pair.
func (db *DB) reclaimSourceRetirementPage(ctx context.Context) (applied, more bool, err error) {
	db.mu.Lock()
	defer db.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return false, false, err
	}
	if err := db.available(); err != nil {
		return false, false, err
	}
	head := db.head
	if head.sourceRetirement == 0 || db.sourceCandidate != nil {
		return false, false, nil
	}
	snap, err := db.raw.Snapshot()
	if err != nil {
		return false, false, err
	}
	defer func() { _ = snap.Close() }()
	ledger, err := readSourceRetirementLedger(ctx, snap, head)
	if err != nil {
		return false, false, err
	}
	nextRecord, stop := iter.Pull2(ledger.records(ctx, snap))
	defer stop()
	record, err, found := nextRecord()
	if err != nil {
		return false, false, err
	}
	if !found {
		return false, false, ErrInvalidManifest
	}
	debt := record.debt

	var edits []tarp.StagedMutation
	var removed, bytes uint64
	for pair, err := range debt.pairsAt(ctx, snap) {
		if err != nil {
			return false, false, err
		}
		if removed == debt.pairs || pair.encodedBytes() > debt.encodedBytes-bytes {
			return false, false, ErrInvalidManifest
		}
		if removed != 0 && (removed == sourceRetirementPagePairs || bytes+pair.encodedBytes() > sourceRetirementPageBytes) {
			break
		}
		edits = append(edits,
			tarp.StagedMutation{Key: pair.primary.Key, Delete: true},
			tarp.StagedMutation{Key: pair.order, Delete: true},
		)
		removed++
		bytes += pair.encodedBytes()
	}
	if removed == 0 {
		return false, false, fmt.Errorf("%w: retired Source page made no progress", ErrInvalidManifest)
	}
	key, err := sourceRetirementPrefix(head.sourceRetirement)
	if err != nil {
		return false, false, err
	}
	next := head
	if err := next.advance(); err != nil {
		return false, false, err
	}
	remaining := debt
	remaining.pairs -= removed
	remaining.encodedBytes -= bytes
	ledger.pairs -= removed
	ledger.encodedBytes -= bytes
	if remaining.pairs == 0 {
		if remaining.encodedBytes != 0 {
			return false, false, ErrInvalidManifest
		}
		// All remaining pairs fit in this page. Verify that no extra order
		// row would be left when clearing the descriptor.
		if err := debt.visitOrder(ctx, snap, nil); err != nil {
			return false, false, err
		}
		ledger.scopes--
		edits = append(edits, tarp.StagedMutation{Key: record.Key, Delete: true})
	} else {
		row, err := remaining.descriptor()
		if err != nil {
			return false, false, err
		}
		edits = append(edits, tarp.StagedMutation{Key: row.Key, Value: row.Value})
	}
	if ledger.scopes == 0 {
		_, err, extra := nextRecord()
		if err != nil {
			return false, false, err
		}
		if extra || ledger.pairs != 0 || ledger.encodedBytes != 0 {
			return false, false, fmt.Errorf("%w: invalid final Source retirement descriptor", ErrInvalidManifest)
		}
		next.sourceRetirement = 0
		edits = append(edits, tarp.StagedMutation{Key: key, Delete: true})
	} else {
		if !ledger.valid() {
			return false, false, ErrInvalidManifest
		}
		edits = append(edits, tarp.StagedMutation{Key: key, Value: ledger.encode()})
	}
	if err := db.commitSourceRetirementPage(ctx, next, edits); err != nil {
		return false, false, err
	}
	db.setSourceRetirementSample(ledger.sourceRetirementSample)
	if next.sourceRetirement == 0 && head.sourceRetirement != head.active {
		db.requestReclamation()
	}
	return true, next.sourceRetirement != 0, nil
}

func (db *DB) commitSourceRetirementPage(ctx context.Context, next manifest, edits []tarp.StagedMutation) error {
	sizer := db.raw.WriteBatchSizer()
	if err := sizer.Add(uint64(len(manifestKey)), uint64(len(next.encode()))); err != nil {
		return err
	}
	for _, edit := range edits {
		if err := sizer.Add(uint64(len(edit.Key)), uint64(len(edit.Value))); err != nil {
			if canCoalesce(err) {
				return db.stageSourceRetirementPage(ctx, next, edits)
			}
			return err
		}
	}
	var batch tarp.WriteBatch
	for _, edit := range edits {
		if edit.Delete {
			batch.Delete(edit.Key)
		} else {
			batch.Put(edit.Key, edit.Value)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return db.commit(next, &batch)
}

// A valid maximum-width pair can exceed the ordinary aggregate batch limit.
// Its bounded page still publishes as one staged commit.
func (db *DB) stageSourceRetirementPage(ctx context.Context, next manifest, edits []tarp.StagedMutation) error {
	edits = append(edits, tarp.StagedMutation{Key: []byte(manifestKey), Value: next.encode()})
	slices.SortFunc(edits, func(a, b tarp.StagedMutation) int { return bytes.Compare(a.Key, b.Key) })
	stream := func(yield func(tarp.StagedMutation, error) bool) {
		for _, edit := range edits {
			if !yield(edit, nil) {
				return
			}
		}
	}
	var leases tarp.StagedApplyLeases
	if volume := db.volumeBudget.Load(); volume != nil {
		size, err := stagedInputBytes(stream)
		if err != nil {
			return err
		}
		leases = tarp.StagedApplyLeases{
			MaxInputBytes: size,
			AcquireInput: func(ctx context.Context, file syscall.RawConn, encoded uint64) (func(), error) {
				lease, err := volume.ReserveConnection(ctx, file, encoded, 1)
				if err != nil {
					return nil, err
				}
				return lease.Release, nil
			},
			AcquireData: db.stagedDataLease,
		}
	}
	if err := db.observeWrite(db.raw.ApplyStagedWithLeases(ctx, stream, leases)); err != nil {
		return err
	}
	db.setCommittedHead(next)
	return nil
}
