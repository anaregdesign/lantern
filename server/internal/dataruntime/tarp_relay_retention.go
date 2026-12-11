package dataruntime

import (
	"context"
	"encoding/binary"
	"errors"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/mutationlog"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	"github.com/anaregdesign/tarp"
)

const (
	tarpRelayRetiring     byte = 29
	relayReclaimPerAppend      = 32
	relayReclaimPerTurn        = 1024
)

// MutationLogRetiredRowsPending counts positions outside replay that still
// have rows in the selected generation. Both boundaries come from the same
// immutable view. A runtime without durable relay returns zero.
func (r *ServingRuntime) MutationLogRetiredRowsPending(ctx context.Context) (rows uint64, err error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if r == nil || r.tarp == nil {
		return 0, nil
	}
	relay := r.tarp
	view, err := relay.db.Read()
	if err != nil {
		return 0, err
	}
	defer func() { err = errors.Join(err, view.Close()) }()
	cut, err := readTarpRelayCutContext(ctx, view.Snapshot, view.Generation, relay.namespace, relay.db.NodeID())
	if err != nil {
		return 0, err
	}
	physicalFirst, err := readRelayPhysicalFirst(ctx, view.Snapshot, view.Generation, cut.first)
	if err != nil {
		return 0, err
	}
	return cut.first - physicalFirst, nil
}

// The cursor is present only while selected Tarp still holds a contiguous
// obsolete prefix. The relay manifest's first position always governs replay.
func readRelayPhysicalFirst(ctx context.Context, snap *tarp.Snapshot, gen, first uint64) (uint64, error) {
	raw, err := tarpstorage.GraphRecords.Read(ctx, snap, tarpServiceKey(gen, tarpRelayRetiring), func(width int64) error {
		if width != 8 {
			return errors.New("invalid Tarp relay retirement cursor")
		}
		return nil
	})
	if errors.Is(err, tarp.ErrNotFound) {
		return first, nil
	}
	if err != nil {
		return 0, err
	}
	physicalFirst := binary.BigEndian.Uint64(raw)
	if physicalFirst == 0 || physicalFirst >= first {
		return 0, errors.New("Tarp relay retirement cursor outside obsolete prefix")
	}
	return physicalFirst, nil
}

// stageRelayReclaim advances the physical cursor only within the proved
// obsolete prefix. A write retires at most a fixed number of physical rows
// even if one new record advances the logical floor by many positions.
func (r *tarpRelay) stageRelayReclaim(ctx context.Context, snap *tarp.Snapshot, gen uint64, batch graphstore.Writer,
	physicalFirst, priorFirst, first, maxRows uint64,
) (bool, error) {
	if physicalFirst == first {
		return false, nil
	}
	through := physicalFirst + min(first-physicalFirst, maxRows)
	for seq := physicalFirst; seq < through; seq++ {
		if r.requiresOriginRecovery() {
			identity, err := checkRelayOriginalPair(ctx, snap, gen, seq)
			if err != nil {
				return false, err
			}
			batch.Delete(tarpOriginalKey(gen, identity))
			batch.Delete(tarpOriginalPositionKey(gen, seq))
		}
		batch.Delete(tarpEntryKey(gen, seq))
	}
	if through < first {
		markRelayRetirement(gen, batch, through)
	} else if physicalFirst < priorFirst {
		batch.Delete(tarpServiceKey(gen, tarpRelayRetiring))
	}
	return through < first, nil
}

func markRelayRetirement(gen uint64, batch graphstore.Writer, physicalFirst uint64) {
	batch.Put(tarpServiceKey(gen, tarpRelayRetiring), binary.BigEndian.AppendUint64(nil, physicalFirst))
}

// Startup installs the exact suffix already validated into the private Log.
// Only tighten the previously selected floor; a loose configuration never
// resurrects obsolete rows. Physical cleanup is owned by serving maintenance.
func (r *tarpRelay) selectStartupRelayRetention(ctx context.Context, log *mutationlog.Log) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	first, ok := log.FirstSeq()
	if !ok {
		first = 1
	}
	if first == r.startupFirst {
		return nil
	}
	tip, _ := log.LastSeq()
	err := r.db.UpdateServiceRows(ctx, func(gen uint64, snap *tarp.Snapshot, batch graphstore.Writer) error {
		cut, err := r.readCut(snap, gen)
		if err != nil {
			return err
		}
		if cut.first != r.startupFirst || first <= cut.first || cut.last != tip || first-1 > cut.last {
			return errors.New("recovered relay suffix differs from durable Tarp cut")
		}
		physicalFirst, err := readRelayPhysicalFirst(ctx, snap, gen, cut.first)
		if err != nil {
			return err
		}
		cut.first = first
		batch.Put(tarpServiceKey(gen, tarpRelayManifest), cut.encode(r.namespace))
		markRelayRetirement(gen, batch, physicalFirst)
		return ctx.Err()
	})
	if err == nil {
		r.reclaimPending.Store(new(byte))
	}
	return err
}

// Serving maintenance only reclaims already retired rows and leaves the
// logical cut unchanged.
func (r *tarpRelay) reclaimRelayTurn(ctx context.Context) (more bool, err error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	err = r.db.UpdateServiceRows(ctx, func(gen uint64, snap *tarp.Snapshot, batch graphstore.Writer) error {
		cut, err := r.readCut(snap, gen)
		if err != nil {
			return err
		}
		physicalFirst, err := readRelayPhysicalFirst(ctx, snap, gen, cut.first)
		if err != nil {
			return err
		}
		more, err = r.stageRelayReclaim(ctx, snap, gen, batch, physicalFirst, cut.first, cut.first, relayReclaimPerTurn)
		return err
	})
	return more, err
}

func (s *Executor) reclaimRelayMaintenanceTurn(ctx context.Context) error {
	relay := s.runtime.tarp
	hint := relay.reclaimPending.Load()
	if hint == nil || !s.replicationCutMu.TryRLock() {
		return nil
	}
	defer s.replicationCutMu.RUnlock()
	if s.runtime.closed.Load() || s.publicGraphFaultLocked() || s.snapshotInstallFaulted {
		return nil
	}
	more, err := relay.reclaimRelayTurn(ctx)
	if err == nil && !more {
		// Keep a notification that raced this cut and may name new debt.
		relay.reclaimPending.CompareAndSwap(hint, nil)
	}
	return err
}
