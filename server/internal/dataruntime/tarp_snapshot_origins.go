package dataruntime

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"iter"
	"math/bits"
	"slices"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/server/replication"
	"github.com/anaregdesign/tarp"
)

const tarpOriginChunkRows = 256

var (
	errTarpSnapshotCutoffStamp = errors.New("tarp snapshot cutoff has no valid timestamp")
	errTarpSnapshotCutoffState = errors.New("tarp snapshot cutoffs require an active install without staged cutoffs")
)

type tarpGraphOriginUnion struct {
	count    uint64
	stamp    hlc.Timestamp
	cutoffs  []snapshotOriginCutoff
	advances snapshotOriginSelection
	pending  map[hlc.NodeID]snapshotPendingOrigin
	base     tarpGraphOriginBase
	proof    tarpOriginProofRef
	seal     tarpSealedOrigins
}

type tarpGraphOriginBase struct {
	db                            *graphstore.DB
	generation, revision, lineage uint64
	witness                       tarpOriginWitness
}

func (b *tarpGraphOriginBase) matches(cut tarpPublishedOriginCut) bool {
	view := cut.view
	return view != nil && view.Database() == b.db && view.Generation == b.generation &&
		view.Revision == b.revision && view.Lineage() == b.lineage && cut.relayTip == b.witness.tip &&
		cut.acknowledged != nil && cut.acknowledged.tarpOriginWitness == b.witness
}

// The pending proof is limited to Origins already admitted in the mutation
// queue. Its incoming cutoff can discard a queued effect even if the selected
// local cutoff was higher; it proves an applied repair only when it advanced.
type snapshotPendingOrigin struct {
	cutoff   uint64
	advanced bool
}

func (u tarpGraphOriginUnion) advance(id hlc.NodeID) (uint64, bool) {
	if cutoff, ok := u.pending[id]; ok {
		if cutoff.advanced {
			return cutoff.cutoff, true
		}
		return 0, false
	}
	index, found := slices.BinarySearchFunc(u.cutoffs, id, func(row snapshotOriginCutoff, id hlc.NodeID) int {
		return bytes.Compare(row.origin[:], id[:])
	})
	if !found || !u.advances.has(index) {
		return 0, false
	}
	return u.cutoffs[index].seq, true
}

// One bit per normalized incoming cutoff. An empty selection allocates no
// words, and iteration visits only the selected entries.
type snapshotOriginSelection []uint64

func (s *snapshotOriginSelection) mark(index, count int) {
	if *s == nil {
		*s = make(snapshotOriginSelection, (count-1)/64+1)
	}
	(*s)[index/64] |= uint64(1) << (index % 64)
}

func (s snapshotOriginSelection) has(index int) bool {
	return index/64 < len(s) && s[index/64]&(uint64(1)<<(index%64)) != 0
}

func (s snapshotOriginSelection) indices() iter.Seq[int] {
	return func(visit func(int) bool) {
		for word, mask := range s {
			for mask != 0 {
				if !visit(word*64 + bits.TrailingZeros64(mask)) {
					return
				}
				mask &= mask - 1
			}
		}
	}
}

// Normalize the owned wire vector once. Distinct hex spellings of an origin
// previously merged by their maximum sequence, so keep the same union rule.
func newGraphSnapshotWatermarks(cutoffs []snapshotOriginCutoff, stamp hlc.Timestamp) *graphSnapshotWatermarks {
	slices.SortFunc(cutoffs, func(a, b snapshotOriginCutoff) int {
		if order := bytes.Compare(a.origin[:], b.origin[:]); order != 0 {
			return order
		}
		return cmp.Compare(b.seq, a.seq)
	})
	cutoffs = slices.CompactFunc(cutoffs, func(a, b snapshotOriginCutoff) bool { return a.origin == b.origin })
	return &graphSnapshotWatermarks{cutoffs: cutoffs, stamp: stamp}
}

// ApplySnapshotOriginWatermarks owns the signed, sealed Origin section on the
// current native GraphOnly install. No point or row proof outlives that install.
func (s *Executor) ApplySnapshotOriginWatermarks(ctx context.Context, source *replication.GraphSnapshotOriginSource, stamp hlc.Timestamp) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if source == nil || s.runtime == nil || s.runtime.tarp == nil || s.runtime.ReceiptsEnabled() ||
		!s.runtime.tarp.requiresOriginRecovery() {
		return errors.New("counted Origin cutoffs require native namespaced GraphOnly storage")
	}
	if source.Count() != 0 && (stamp.WallNs <= 0 || stamp.NodeID == (hlc.NodeID{})) {
		return errTarpSnapshotCutoffStamp
	}

	s.replicationCutMu.Lock()
	defer s.replicationCutMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	attempt := s.activeSnapshotInstall.Load()
	if !s.snapshotInstallFaulted || attempt == nil || attempt.watermarks != nil || s.snapshotGenerationAttempted {
		return errTarpSnapshotCutoffState
	}
	if pending := s.pendingLocalMutation; pending != nil {
		local := s.clock.NodeID()
		cutoff, found, err := source.Point(ctx, local)
		if err != nil {
			return err
		}
		if found && cutoff >= pending.mutation.GetSeq() {
			return fmt.Errorf("snapshot cutoff for local origin %x would skip unpublished seq %d", local, pending.mutation.GetSeq())
		}
	}
	attempt.watermarks = &graphSnapshotWatermarks{source: source, stamp: stamp}
	return nil
}

func (w *graphSnapshotWatermarks) rows(ctx context.Context) iter.Seq2[snapshotOriginCutoff, error] {
	return func(yield func(snapshotOriginCutoff, error) bool) {
		if w == nil {
			return
		}
		if w.source != nil {
			for row, err := range w.source.Rows(ctx) {
				if !yield(snapshotOriginCutoff{origin: row.Origin, seq: row.LastSeq}, err) || err != nil {
					return
				}
			}
			return
		}
		for _, row := range w.cutoffs {
			if !yield(row, nil) {
				return
			}
		}
	}
}

// stageGraphOriginUnion inherits the reserved physical cut. It borrows the
// attempt's ordered input and keeps a fixed-size read page and proof workspace.
// The counted input records only cutoffs for already admitted pending Origins.
func (r *tarpRelay) stageGraphOriginUnion(ctx context.Context, target *graphstore.Generation,
	watermarks *graphSnapshotWatermarks, pending map[hlc.NodeID]snapshotPendingOrigin, repairingAccepted bool,
) (tarpGraphOriginUnion, error) {
	union := tarpGraphOriginUnion{pending: pending}
	view, err := target.PinBase(ctx)
	if err != nil {
		return union, err
	}
	defer func() { _ = view.Close() }()
	cut, err := r.readCut(view.Snapshot, view.Generation)
	if err != nil {
		return union, err
	}
	if !r.acknowledgesOrigins(cut) {
		return union, errInvalidTarpOriginProof
	}
	union.base = tarpGraphOriginBase{
		db: view.Database(), generation: view.Generation, revision: view.Revision, lineage: view.Lineage(),
		witness: cut.originWitness(),
	}
	if watermarks != nil {
		union.stamp = watermarks.stamp
		union.cutoffs = watermarks.cutoffs
	}
	next, stop := iter.Pull2(watermarks.rows(ctx))
	defer stop()
	var index int
	var incoming snapshotOriginCutoff
	var more bool
	readNext := func() error {
		var err error
		incoming, err, more = next()
		return err
	}
	if err := readNext(); err != nil {
		return union, err
	}

	lower, upper := tarp.PrefixRange(tarpServiceKey(view.Generation, tarpRelayOrigin))
	prefixLen := len(lower)
	page := make([]OriginState, 0, tarpOriginChunkRows)
	activeProof := verifyTarpOriginProofBuilder(ctx, view.Snapshot, view.Generation)
	staged := newTarpOriginStage(ctx, target)
	write := func(row OriginState) error {
		union.count++
		return staged.add(row)
	}
	apply := func(row OriginState) error {
		advanced := incoming.seq > row.LastSeq
		if _, queued := pending[row.Origin]; queued {
			pending[row.Origin] = snapshotPendingOrigin{cutoff: incoming.seq, advanced: advanced}
		}
		if union.cutoffs != nil {
			if advanced {
				union.advances.mark(index, len(union.cutoffs))
			}
			index++
		}
		if advanced {
			row.LastSeq, row.LastHLC = incoming.seq, union.stamp
		}
		if row.LastSeq != 0 {
			if err := write(row); err != nil {
				return err
			}
		}
		return readNext()
	}
	var activeCount uint64
	for {
		page = page[:0]
		for item, scanErr := range view.Snapshot.ScanRange(ctx, lower, upper) {
			if scanErr != nil {
				return union, scanErr
			}
			row, err := decodeTarpOriginEntry(item, prefixLen)
			if err != nil {
				return union, err
			}
			if err := activeProof.add(row.Origin, item.Value); err != nil {
				return union, err
			}
			page = append(page, row)
			if len(page) == tarpOriginChunkRows {
				// The next page begins strictly after this key. Release
				// the scan iterator before writing the hidden chunk.
				lower = append(tarpOriginKey(view.Generation, row.Origin), 0)
				break
			}
		}
		activeCount += uint64(len(page))
		for _, row := range page {
			for more && bytes.Compare(incoming.origin[:], row.Origin[:]) < 0 {
				if err := apply(OriginState{Origin: incoming.origin}); err != nil {
					return union, err
				}
			}
			var err error
			if more && incoming.origin == row.Origin {
				err = apply(row)
			} else {
				err = write(row)
			}
			if err != nil {
				return union, err
			}
		}
		if len(page) < tarpOriginChunkRows {
			break
		}
	}
	if activeCount != cut.origins {
		return union, errors.New("selected Tarp origin table differs from Snapshot base")
	}
	root, err := activeProof.finish()
	if err != nil {
		return union, err
	}
	if root != cut.originProof {
		return union, errInvalidTarpOriginProof
	}
	for more {
		if err := apply(OriginState{Origin: incoming.origin}); err != nil {
			return union, err
		}
	}
	union.proof, err = staged.finish()
	if err != nil {
		return union, err
	}
	union.seal, err = r.sealStagedOrigins(ctx, target, tarpRelayCut{origins: union.count, originProof: union.proof}, repairingAccepted)
	return union, err
}

func decodeTarpOriginEntry(item tarp.Entry, prefixLen int) (OriginState, error) {
	if len(item.Key) != prefixLen+len(hlc.NodeID{}) {
		return OriginState{}, errors.New("invalid Tarp origin key")
	}
	return readTarpOrigin(item.Value, hlc.NodeID(item.Key[prefixLen:]))
}
