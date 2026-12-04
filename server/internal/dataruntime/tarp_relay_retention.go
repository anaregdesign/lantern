package dataruntime

import (
	"context"
	"encoding/binary"
	"errors"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/mutationlog"
	"github.com/anaregdesign/tarp"
)

const (
	tarpRelayRetiring     byte = 29
	relayReclaimPerAppend      = 32
	relayReclaimPerTurn        = 1024
)

// The cursor is present only while selected Tarp still holds a contiguous
// obsolete prefix. The relay manifest's first position always governs replay.
func readRelayPhysicalFirst(ctx context.Context, snap *tarp.Snapshot, gen, first uint64) (uint64, error) {
	raw, err := snap.GetContext(ctx, tarpServiceKey(gen, tarpRelayRetiring))
	if errors.Is(err, tarp.ErrNotFound) {
		return first, nil
	}
	if err != nil {
		return 0, err
	}
	if len(raw) != 8 {
		return 0, errors.New("invalid Tarp relay retirement cursor")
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
func stageRelayReclaim(gen uint64, batch graphstore.Writer, physicalFirst, priorFirst, first, maxRows uint64) bool {
	if physicalFirst == first {
		return false
	}
	through := physicalFirst + min(first-physicalFirst, maxRows)
	for seq := physicalFirst; seq < through; seq++ {
		batch.Delete(tarpEntryKey(gen, seq))
	}
	key := tarpServiceKey(gen, tarpRelayRetiring)
	if through < first {
		batch.Put(key, binary.BigEndian.AppendUint64(nil, through))
	} else if physicalFirst < priorFirst {
		batch.Delete(key)
	}
	return through < first
}

// Startup installs the exact suffix already validated into the private Log.
// Only tighten the previously selected floor; a loose configuration never
// resurrects records awaiting physical reclamation.
func (r *tarpRelay) trimRelay(ctx context.Context, log *mutationlog.Log) error {
	first, ok := log.FirstSeq()
	if !ok {
		first = 1
	}
	for {
		more, err := r.reclaimRelayTurn(ctx, first)
		if err != nil || !more {
			return err
		}
	}
}

// A nonzero first belongs to the private startup handoff. Serving maintenance
// only reclaims already retired rows and leaves the public cut unchanged.
func (r *tarpRelay) reclaimRelayTurn(ctx context.Context, first uint64) (more bool, err error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	err = r.db.Update(func(gen uint64, snap *tarp.Snapshot, batch *tarp.WriteBatch) error {
		cut, err := r.readCut(snap, gen)
		if err != nil {
			return err
		}
		if first != 0 && (first < cut.first || first-1 > cut.last) {
			return errors.New("recovered relay suffix differs from durable Tarp cut")
		}
		physicalFirst, err := readRelayPhysicalFirst(ctx, snap, gen, cut.first)
		if err != nil {
			return err
		}
		priorFirst := cut.first
		if first != 0 && first > cut.first {
			cut.first = first
			batch.Put(tarpServiceKey(gen, tarpRelayManifest), cut.encode(r.namespace))
		}
		more = stageRelayReclaim(gen, batch, physicalFirst, priorFirst, cut.first, relayReclaimPerTurn)
		return ctx.Err()
	})
	return more, err
}

func (s *Executor) reclaimRelayMaintenanceTurn(ctx context.Context) error {
	if !s.replicationCutMu.TryRLock() {
		return nil
	}
	defer s.replicationCutMu.RUnlock()
	if s.runtime.closed.Load() || s.publicGraphFaultLocked() || s.snapshotInstallFaulted {
		return nil
	}
	_, err := s.runtime.tarp.reclaimRelayTurn(ctx, 0)
	return err
}
