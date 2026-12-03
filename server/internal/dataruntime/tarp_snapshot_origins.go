package dataruntime

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"iter"
	"math/bits"
	"slices"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

const tarpOriginChunkRows = 256

type tarpGraphOriginUnion struct {
	count    uint64
	cutoffs  []snapshotOriginCutoff
	advances snapshotOriginSelection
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

func (u tarpGraphOriginUnion) advance(id hlc.NodeID) (uint64, bool) {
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

// stageGraphOriginUnion inherits the reserved physical cut. It borrows the
// attempt's normalized input and adds only its advance bits, a fixed-size
// read page, and bounded proof and write workspace.
func (r *tarpRelay) stageGraphOriginUnion(ctx context.Context, target *graphstore.Generation, watermarks *graphSnapshotWatermarks) (tarpGraphOriginUnion, error) {
	var union tarpGraphOriginUnion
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
	var stamp hlc.Timestamp
	if watermarks != nil {
		stamp = watermarks.stamp
		union.cutoffs = watermarks.cutoffs
	}
	var incoming int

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
		cutoff := union.cutoffs[incoming]
		if cutoff.seq > row.LastSeq {
			union.advances.mark(incoming, len(union.cutoffs))
			row.LastSeq, row.LastHLC = cutoff.seq, stamp
		}
		incoming++
		if row.LastSeq == 0 {
			return nil
		}
		return write(row)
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
			for incoming < len(union.cutoffs) && bytes.Compare(union.cutoffs[incoming].origin[:], row.Origin[:]) < 0 {
				if err := apply(OriginState{Origin: union.cutoffs[incoming].origin}); err != nil {
					return union, err
				}
			}
			var err error
			if incoming < len(union.cutoffs) && union.cutoffs[incoming].origin == row.Origin {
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
	for incoming < len(union.cutoffs) {
		if err := apply(OriginState{Origin: union.cutoffs[incoming].origin}); err != nil {
			return union, err
		}
	}
	union.proof, err = staged.finish()
	if err != nil {
		return union, err
	}
	union.seal, err = sealStagedTarpOrigins(ctx, target, tarpRelayCut{origins: union.count, originProof: union.proof}, r.requiresOriginRecovery())
	return union, err
}

func decodeTarpOriginEntry(item tarp.Entry, prefixLen int) (OriginState, error) {
	if len(item.Key) != prefixLen+len(hlc.NodeID{}) {
		return OriginState{}, errors.New("invalid Tarp origin key")
	}
	return readTarpOrigin(item.Value, hlc.NodeID(item.Key[prefixLen:]))
}
