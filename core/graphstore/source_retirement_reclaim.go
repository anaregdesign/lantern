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

// DeferSourceReclaim keeps detached Source cleanup from advancing the revision
// during an exact-cut operation. The caller still owns its other writer gates
// and must call the returned release exactly once.
func (db *DB) DeferSourceReclaim() func() {
	db.mu.Lock()
	db.sourceReclaimHolds++
	db.mu.Unlock()
	return func() {
		db.mu.Lock()
		defer db.mu.Unlock()
		db.sourceReclaimHolds--
		if db.sourceReclaimHolds == 0 && db.head.sourceRetirement != 0 {
			db.requestReclamation()
		}
	}
}

func (s retiredSourceRows) reclaimPagePairs() uint64 {
	pairBytes := s.pairBytes()
	pairs := min(s.debt.pairs, sourceRetirementPagePairs, max(1, sourceRetirementPageBytes/pairBytes))
	if pairs == s.debt.pairs && pairs > 1 &&
		(3*pairs > 2*sourceRetirementPagePairs || pairs*(pairBytes+uint64(s.orderKeyBytes())) > sourceRetirementPageBytes) {
		// The last turn also certifies order coverage. Leave one pair
		// for it if that pass would not fit alongside the deletions.
		return pairs - 1
	}
	return pairs
}

// reclaimSourceRetirementPage owns one writer cut. It bounds the primary and
// order row work, allowing progress for one valid maximum-sized pair.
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
	if head.sourceRetirement == 0 || db.sourceCandidate != nil || db.sourceReclaimHolds != 0 {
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

	rows, err := debt.inactiveRows(ctx, snap)
	if err != nil {
		return false, false, err
	}
	removed := rows.reclaimPagePairs()
	removedBytes := removed * rows.pairBytes()
	edits := make([]tarp.StagedMutation, 0, 2*removed+3)
	for pair, err := range rows.pairsAt(ctx, snap, removed) {
		if err != nil {
			return false, false, err
		}
		edits = append(edits,
			tarp.StagedMutation{Key: pair.primary.Key, Delete: true},
			tarp.StagedMutation{Key: pair.order, Delete: true},
		)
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
	remaining.encodedBytes -= removedBytes
	ledger.pairs -= removed
	ledger.encodedBytes -= removedBytes
	if remaining.pairs == 0 {
		if err := rows.visitOrder(ctx, snap, nil); err != nil {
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
