package dataruntime

import (
	"context"
	"crypto/sha256"
	"errors"
	"log/slog"
	"math"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	"github.com/anaregdesign/lantern/server/internal/dataruntime/internal/receiptdeadline"
	"github.com/anaregdesign/tarp"
)

const (
	tarpReceiptPruneRows  = 256
	tarpReceiptPruneBytes = 4 << 20
)

var errTarpReceiptPrunePageFull = errors.New("tarp receipt prune page full")
var errTarpRetiredReceiptCut = errors.New("invalid retired Tarp receipt cut")

// advanceReceiptClock linearizes time observation independently of reclaim.
// It also serves read-only status and capability requests.
func (r *tarpRelay) advanceReceiptClock(ms int64) error {
	if ms < 0 || ms > maxTarpReceiptClockMillis {
		return mutationreceipt.ErrInvalidClock
	}
	err := r.db.UpdateServiceRows(context.Background(), func(gen uint64, snap *tarp.Snapshot, b graphstore.Writer) error {
		cut, err := readTarpReceiptCut(snap, gen)
		if err != nil {
			return err
		}
		if ms < cut.highWater {
			return mutationreceipt.ErrInvalidClock
		}
		if ms > cut.highWater {
			cut.highWater = ms
			b.Put(tarpServiceKey(gen, tarpReceiptManifest), cut.encode())
		}
		return nil
	})
	return r.receiptClockWriteError(err)
}

func (r *tarpRelay) receiptClockWriteError(err error) error {
	op, ok := err.(*tarp.OpError)
	if !ok || op.Operation != "apply" || op.Outcome != tarp.NotApplied || !errors.Is(err, tarp.ErrNoSpace) ||
		errors.Is(err, tarp.ErrUnhealthy) || errors.Is(err, tarp.ErrCommitUncertain) || errors.Is(err, tarp.ErrCorrupt) {
		return err
	}
	// A Tarp failure can leave the engine unhealthy even when this Apply was
	// not selected. A new pin checks both the engine and GraphStore fences.
	view, healthErr := r.db.Read()
	if healthErr == nil {
		healthErr = view.Close()
	}
	if healthErr != nil {
		return errors.Join(err, healthErr)
	}
	return errors.Join(mutationreceipt.ErrHighWaterRetryable, err)
}

// receiptPhysicalLimit caps the count and logical bytes of retained physical
// rows before adding the authenticated reservation.
type receiptPhysicalLimit struct {
	entries uint64
	bytes   uint64
}

func (l *receiptPhysicalLimit) fits(cut tarpReceiptCut) bool {
	return l != nil && cut.count <= l.entries && cut.bytes <= l.bytes
}

// reserveReceiptPhysicalCapacity runs after logical reservation under the Store
// and publication gates, before graph ownership. It advances only physical
// expiry. The normal WAL still publishes every new result and graph effect.
func (r *tarpRelay) reserveReceiptPhysicalCapacity(ctx context.Context, runtime *receiptServingRuntime, tx *mutationreceipt.Tx) error {
	entries, bytes, err := tx.ReservedUsage()
	if err != nil || entries == 0 {
		return err
	}
	highWater, err := tx.ClockHighWaterMillis()
	if err != nil {
		return err
	}
	if entries > uint64(runtime.policy.MaxEntries) || bytes > runtime.policy.MaxBytes {
		return errTarpReceiptIndex
	}
	limit := receiptPhysicalLimit{entries: uint64(runtime.policy.MaxEntries) - entries, bytes: runtime.policy.MaxBytes - bytes}
	for {
		more, err := r.pruneExpiredReceiptTurn(ctx, runtime, highWater, &limit)
		if err != nil || !more {
			return err
		}
	}
}

// pruneExpiredReceiptTurn removes one bounded chronological prefix from the
// selected ledger. Bindings, deadline aggregates and physical usage move in
// the same WAL write, while older pinned views keep their own rows and clock.
// A nil limit uses the whole maintenance turn.
func (r *tarpRelay) pruneExpiredReceiptTurn(ctx context.Context, runtime *receiptServingRuntime, highWater int64, limit *receiptPhysicalLimit) (more bool, err error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	err = r.db.UpdateServiceRows(ctx, func(gen uint64, snap *tarp.Snapshot, b graphstore.Writer) error {
		cut, err := readTarpReceiptCut(snap, gen)
		if err != nil {
			return err
		}
		if !cut.matchesPublished(runtime) || cut.highWater != highWater {
			return errTarpReceiptIndex
		}
		if limit.fits(cut) {
			return nil
		}
		prior := cut.deadlineWitness()
		prefix := tarpServiceKey(gen, tarpReceiptRow)
		var effects []receiptdeadline.Effect
		var bytesRead int
		indexes := tarpReceiptIndexChanges{
			tarpReceiptAdmission: tarpReceiptAdmission{gen: gen, snap: snap, policy: runtime.policy, highWater: highWater},
			writer:               b,
		}
		for key, err := range snap.KeysPrefix(ctx, prefix) {
			if err != nil {
				return err
			}
			id, err := mutationreceipt.DecodeID(key[len(prefix):])
			if err != nil {
				return errors.Join(errTarpReceiptIndex, err)
			}
			deadline, err := indexes.deadline(id)
			if err != nil {
				return err
			}
			if deadline > highWater {
				break
			}
			if len(effects) == tarpReceiptPruneRows {
				more = true
				break
			}
			raw, err := tarpstorage.GraphRecords.Read(ctx, snap, key, func(width int64) error {
				// The first expired row may exceed the soft page budget.
				if len(effects) > 0 && width > int64(tarpReceiptPruneBytes-bytesRead) {
					return errTarpReceiptPrunePageFull
				}
				return nil
			})
			if err == errTarpReceiptPrunePageFull {
				more = true
				break
			}
			if err != nil {
				return err
			}
			row, err := decodeTarpReceipt(raw, id[:])
			if err != nil {
				return err
			}
			if row.DeadlineMillis != deadline {
				return errTarpReceiptIndex
			}
			cost := row.LogicalBytes()
			if cut.count == 0 || cut.bytes < cost {
				return errors.New("tarp receipt usage underflow")
			}
			if err := indexes.remove(row); err != nil {
				return err
			}
			b.Delete(key)
			cut.count--
			cut.bytes -= cost
			digest := sha256.Sum256(raw)
			cut.xorRowHash(digest)
			effects = append(effects, receiptdeadline.Effect{Entry: receiptDeadlineEntry(row, digest), Remove: true})
			bytesRead += len(raw)
			if limit.fits(cut) {
				break
			}
		}
		if limit != nil && !more && !limit.fits(cut) {
			return errTarpReceiptIndex
		}
		if len(effects) == 0 {
			return nil
		}
		indexes.flushGroups()
		if err := stageTarpReceiptDeadlineEffects(ctx, gen, snap, b, prior, &cut, effects); err != nil {
			return err
		}
		b.Put(tarpServiceKey(gen, tarpReceiptManifest), cut.encode())
		return nil
	})
	return more, err
}

type tarpRetiredReceiptPruneCursor struct {
	lineage uint64
	after   mutationreceipt.Epoch
}

// pruneRetiredReceiptTurn visits one epoch in round-robin order. Ordinary row
// commits preserve lineage, and a replacement restarts the walk. The cursor is
// only a scheduling hint: every deletion is decided from the selected cut.
func (r *tarpRelay) pruneRetiredReceiptTurn(ctx context.Context, runtime *receiptServingRuntime, highWater int64) error {
	next := runtime.retiredPrune
	err := r.db.UpdateServiceRowsWithLineage(ctx, func(gen, lineage uint64, snap *tarp.Snapshot, b graphstore.Writer) error {
		cut, err := readTarpReceiptCutContext(ctx, snap, gen)
		if err != nil {
			return err
		}
		if !cut.matchesPublished(runtime) || cut.highWater != highWater {
			return errTarpRetiredReceiptCut
		}
		if next.lineage != lineage || cut.retiredCount == 0 {
			next = tarpRetiredReceiptPruneCursor{lineage: lineage}
		}
		if cut.retiredCount == 0 {
			return nil
		}
		prefix, upper := tarp.PrefixRange(tarpServiceKey(gen, tarpRetiredPolicy))
		lower := prefix
		if next.after != (mutationreceipt.Epoch{}) {
			// The trailing zero seeks strictly beyond this fixed-width key.
			lower = append(prefix, next.after[:]...)
			lower = append(lower, 0)
		}
		for key, err := range snap.KeysRange(ctx, lower, upper) {
			if err != nil {
				return err
			}
			if len(key) != len(prefix)+len(next.after) {
				return errTarpRetiredReceiptCut
			}
			epoch := mutationreceipt.Epoch(key[len(prefix):])
			next.after = epoch
			return stageExpiredRetiredReceipts(ctx, gen, snap, b, cut, key, epoch, r.namespace != "")
		}
		if next.after == (mutationreceipt.Epoch{}) {
			return errTarpRetiredReceiptCut
		}
		next.after = mutationreceipt.Epoch{}
		return nil
	})
	if err == nil {
		runtime.retiredPrune = next
	}
	return err
}

// Within an epoch, the ID's big-endian issue time and the immutable retention
// policy order deadlines. One lookahead key proves when the prefix is done.
// An exhausted epoch loses its policy in the same commit as its last receipt.
func stageExpiredRetiredReceipts(ctx context.Context, gen uint64, snap *tarp.Snapshot, b graphstore.Writer, cut tarpReceiptCut, policyKey []byte, epoch mutationreceipt.Epoch, requireResource bool) error {
	policyRaw, err := readTarpReceiptValue(ctx, snap, policyKey, tarpReceiptPolicyBytes)
	if err != nil {
		return err
	}
	policy, err := decodeTarpReceiptPolicy(policyRaw, cut.highWater)
	if err != nil || policy.Epoch != epoch || epoch == cut.epoch {
		return errors.Join(errTarpRetiredReceiptCut, err)
	}
	retention := policy.Retention.Milliseconds()
	family := tarpServiceKey(gen, tarpRetiredRow)
	prefix := append(family, epoch[:]...)
	rows, bytesRead := 0, 0
	remaining := false
	for key, err := range snap.KeysPrefix(ctx, prefix) {
		if err != nil {
			return err
		}
		id, err := mutationreceipt.DecodeID(key[len(prefix):])
		if err != nil {
			return errors.Join(errTarpRetiredReceiptCut, err)
		}
		rowEpoch, issued, err := id.EpochAndIssuedMillis()
		if err != nil || rowEpoch != epoch || issued > math.MaxInt64-retention {
			return errors.Join(errTarpRetiredReceiptCut, err)
		}
		if issued+retention > cut.highWater || rows == tarpReceiptPruneRows {
			remaining = true
			break
		}
		raw, err := tarpstorage.GraphRecords.Read(ctx, snap, key, func(width int64) error {
			if rows > 0 && width > int64(tarpReceiptPruneBytes-bytesRead) {
				return errTarpReceiptPrunePageFull
			}
			return nil
		})
		if err == errTarpReceiptPrunePageFull {
			remaining = true
			break
		}
		if err != nil {
			return err
		}
		row, err := decodeTarpReceipt(raw, id[:])
		if err != nil {
			return err
		}
		if requireResource && row.Resource.Key == "" {
			return errUnprovenReceiptResource
		}
		if err := mutationreceipt.ValidateStoredActiveReceiptRow(policy.Config, cut.highWater, row); err != nil {
			return errors.Join(errTarpRetiredReceiptCut, err)
		}
		position := tarpRetiredPositionKey(gen, epoch, row)
		if err := checkTarpRetiredReceiptRelationship(ctx, snap, position, row.ID); err != nil {
			return err
		}
		b.Delete(position)
		if row.HasContrib {
			contribution := tarpRetiredContributionKey(gen, epoch, row.ContribID)
			if err := checkTarpRetiredReceiptRelationship(ctx, snap, contribution, row.ID); err != nil {
				return err
			}
			b.Delete(contribution)
		}
		cut.toggleRetired(tarpRetiredRow, key[len(family):], raw)
		b.Delete(key)
		rows++
		bytesRead += len(raw)
	}
	removed := uint64(rows)
	if !remaining {
		cut.toggleRetired(tarpRetiredPolicy, epoch[:], policyRaw)
		b.Delete(policyKey)
		removed++
	}
	if removed == 0 {
		return nil
	}
	if removed > cut.retiredCount || (remaining && removed == cut.retiredCount) {
		return errTarpRetiredReceiptCut
	}
	cut.retiredCount -= removed
	if cut.retiredCount == 0 && cut.retiredDigest != ([sha256.Size]byte{}) {
		return errTarpRetiredReceiptCut
	}
	b.Put(tarpServiceKey(gen, tarpReceiptManifest), cut.encode())
	return nil
}

// StartStorageMaintenance enables the same joined GraphStore maintenance
// worker in the provider and embedded runtime.
func (r *ServingRuntime) StartStorageMaintenance() {
	db := r.GraphStore()
	if db == nil || r.closed.Load() {
		return
	}
	executor := r.Executor()
	db.StartMaintenanceWithApplicationTurn(func(ctx context.Context) {
		if err := executor.reclaimSearchMaintenanceTurn(ctx); err != nil && ctx.Err() == nil && !r.closed.Load() {
			slog.Default().WarnContext(ctx, "reclaim obsolete Tarp Search journal", "error", err)
		}
		if err := executor.reclaimRelayMaintenanceTurn(ctx); err != nil && ctx.Err() == nil && !r.closed.Load() {
			slog.Default().WarnContext(ctx, "reclaim retired Tarp relay", "error", err)
		}
		if r.receipt != nil {
			if err := executor.pruneReceiptMaintenanceTurn(ctx); err != nil && ctx.Err() == nil && !r.closed.Load() {
				slog.Default().WarnContext(ctx, "prune expired Tarp receipts", "error", err)
			}
		}
	})
}

func (s *Executor) pruneReceiptMaintenanceTurn(ctx context.Context) error {
	r := s.runtime
	if r == nil || r.tarp == nil || r.receipt == nil {
		return nil
	}
	if r.closed.Load() {
		return tarp.ErrClosed
	}
	release, ok := r.receipt.operationAdmission.tryAcquireShared()
	if !ok {
		return nil
	}
	defer release()
	if !s.replicationCutMu.TryRLock() {
		return nil
	}
	defer s.replicationCutMu.RUnlock()
	if s.publicGraphFaultLocked() || s.snapshotInstallFaulted {
		return nil
	}
	return r.receipt.store.WithClock(func(highWater int64) error {
		if r.closed.Load() {
			return tarp.ErrClosed
		}
		if _, err := r.tarp.pruneExpiredReceiptTurn(ctx, r.receipt, highWater, nil); err != nil {
			return err
		}
		return r.tarp.pruneRetiredReceiptTurn(ctx, r.receipt, highWater)
	})
}
