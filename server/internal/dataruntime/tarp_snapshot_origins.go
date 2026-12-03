package dataruntime

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"slices"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

const tarpOriginChunkRows = 256

type tarpGraphOriginUnion struct {
	count    uint64
	advances []snapshotOriginAdvance
	proof    tarpOriginProofRef
	seal     tarpSealedOrigins
}

type snapshotOriginAdvance struct {
	origin   hlc.NodeID
	previous originRow
	seq      uint64
}

func (u tarpGraphOriginUnion) advance(id hlc.NodeID) (snapshotOriginAdvance, bool) {
	index, found := slices.BinarySearchFunc(u.advances, id, func(row snapshotOriginAdvance, id hlc.NodeID) int {
		return bytes.Compare(row.origin[:], id[:])
	})
	if !found {
		return snapshotOriginAdvance{}, false
	}
	return u.advances[index], true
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

// stageGraphOriginUnion inherits the reserved physical cut. Only incoming
// advances, one fixed-size read page, and a bounded proof path and write
// batch are added to the wire vector.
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
	var stamp hlc.Timestamp
	var incoming []snapshotOriginCutoff
	if watermarks != nil {
		stamp = watermarks.stamp
		incoming = watermarks.cutoffs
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
		cutoff := incoming[0]
		incoming = incoming[1:]
		if cutoff.seq > row.LastSeq {
			union.advances = append(union.advances, snapshotOriginAdvance{
				origin: row.Origin, previous: originRow{seq: row.LastSeq, hlc: row.LastHLC}, seq: cutoff.seq,
			})
			row.LastSeq, row.LastHLC = cutoff.seq, stamp
		}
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
			for len(incoming) > 0 && bytes.Compare(incoming[0].origin[:], row.Origin[:]) < 0 {
				if err := apply(OriginState{Origin: incoming[0].origin}); err != nil {
					return union, err
				}
			}
			var err error
			if len(incoming) > 0 && incoming[0].origin == row.Origin {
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
	for len(incoming) > 0 {
		if err := apply(OriginState{Origin: incoming[0].origin}); err != nil {
			return union, err
		}
	}
	union.proof, err = staged.finish()
	if err != nil {
		return union, err
	}
	union.seal, err = sealStagedTarpOrigins(ctx, target, tarpRelayCut{origins: union.count, originProof: union.proof})
	return union, err
}

func decodeTarpOriginEntry(item tarp.Entry, prefixLen int) (OriginState, error) {
	if len(item.Key) != prefixLen+len(hlc.NodeID{}) {
		return OriginState{}, errors.New("invalid Tarp origin key")
	}
	return readTarpOrigin(item.Value, hlc.NodeID(item.Key[prefixLen:]))
}
