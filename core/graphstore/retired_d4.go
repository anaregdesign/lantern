package graphstore

import (
	"context"
	"crypto/sha256"
	"fmt"
	"slices"
	"strings"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

// The retirement synopsis has at most 65,536 cells per D4 family. It belongs
// to the database rather than a replaceable graph generation, so selecting a
// new generation cannot erase the local evidence.
const retiredD4Prefix = "HD4\x01"

func isRetiredD4Cell(key []byte) bool {
	if len(key) != len(retiredD4Prefix)+3 || !strings.HasPrefix(string(key), retiredD4Prefix) {
		return false
	}
	switch FloorKind(key[len(retiredD4Prefix)]) {
	case VertexTombstone, EdgeTombstone, ContributionTombstone:
		return true
	default:
		return false
	}
}

func rejectDirectOwnedRowEdit(key []byte) error {
	if isRetiredD4Cell(key) {
		return fmt.Errorf("%w: D4 retirement requires its typed writer", ErrInvalidManifest)
	}
	return rejectDirectSourceRetirementEdit(key)
}

func (b *boundedUpdate) putRetiredD4(key, value []byte) {
	b.put(key, value)
}

func (p *rowUpdate) putRetiredD4(key, value []byte) {
	p.hasRetiredD4Edits = true
	p.setOwned(key, value, false)
}

func (r *Rows[K, V]) retiredD4Cell(gen uint64, key FloorKey[K]) (string, error) {
	switch key.Kind {
	case VertexTombstone, EdgeTombstone, ContributionTombstone:
	default:
		return "", fmt.Errorf("%w: retirement requires a D4 identity", ErrInvalidRow)
	}
	physical, err := r.floorKey(gen, key)
	if err != nil {
		return "", err
	}
	// Exclude the ordered schema header. An identity maps to the same cell
	// before and after generation selection.
	digest := sha256.Sum256(physical[len(rowcodec.AppendHeader(nil, rowcodec.Header{})):])
	return retiredD4Prefix + string(byte(key.Kind)) + string(digest[:2]), nil
}

func readRetiredD4Cell(ctx context.Context, snap *tarp.Snapshot, cell string) (hlc.Timestamp, bool, error) {
	return rowcodec.ReadSized(ctx, snap, []byte(cell), func(data []byte) (hlc.Timestamp, error) {
		stamp := rowcodec.DecodeHLC(data)
		if stamp == (hlc.Timestamp{}) {
			return stamp, fmt.Errorf("%w: zero D4 retirement witness", ErrInvalidRow)
		}
		return stamp, nil
	}, nil, func(width int64) error {
		if width != rowcodec.HLCSize {
			return fmt.Errorf("%w: invalid D4 retirement witness width", ErrInvalidRow)
		}
		return nil
	})
}

// RetiredD4 reads the greatest exact stamp recorded in the identity's
// retirement cell on the selected cut. A hit can be from a colliding
// identity. It can justify a conservative refusal, never a Graph effect.
func (r *Rows[K, V]) RetiredD4(ctx context.Context, cut GenerationRows, key FloorKey[K]) (hlc.Timestamp, bool, error) {
	if cut.generationCut == nil || cut.snapshot == nil || cut.hidden {
		return hlc.Timestamp{}, false, ErrGenerationChanged
	}
	cell, err := r.retiredD4Cell(cut.generation, key)
	if err != nil {
		return hlc.Timestamp{}, false, err
	}
	return readRetiredD4Cell(ctx, cut.snapshot, cell)
}

// RetainedD4 reads the timed primary on the same selected history cut.
func (r *Rows[K, V]) RetainedD4(ctx context.Context, cut GenerationRows, key FloorKey[K]) (Floor, bool, error) {
	if cut.generationCut == nil || cut.snapshot == nil || cut.hidden {
		return Floor{}, false, ErrGenerationChanged
	}
	return r.getFloor(ctx, cut.snapshot, cut.generation, key)
}

// StageRetiredD4 records checked D4 expiry effects in the same transaction
// that removes the primary rows. Call it once per expiry page. The scratch
// map is bounded by that page and combines collisions before any cell write.
func (r *Rows[K, V]) StageRetiredD4(ctx context.Context, snap *tarp.Snapshot, writer Writer, generation uint64, floors []FloorExpiry[K]) error {
	if len(floors) == 0 {
		return nil
	}
	owner, ok := writer.(interface{ putRetiredD4(key, value []byte) })
	if !ok {
		return fmt.Errorf("%w: D4 retirement requires its active writer", ErrInvalidManifest)
	}
	proposed := make(map[string]hlc.Timestamp, len(floors))
	order := make([]string, 0, len(floors))
	for _, floor := range floors {
		if err := ctx.Err(); err != nil {
			return err
		}
		cell, err := r.retiredD4Cell(generation, floor.Key)
		if err != nil {
			return err
		}
		if err := validateFloor(floor.Key.Kind, floor.Floor); err != nil {
			return err
		}
		previous, found := proposed[cell]
		if !found {
			order = append(order, cell)
		}
		if !found || previous.Less(floor.Floor.HLC) {
			proposed[cell] = floor.Floor.HLC
		}
	}
	slices.Sort(order)
	for _, cell := range order {
		previous, found, err := readRetiredD4Cell(ctx, snap, cell)
		if err != nil {
			return err
		}
		if next := proposed[cell]; !found || previous.Less(next) {
			owner.putRetiredD4([]byte(cell), rowcodec.AppendHLC(nil, next))
		}
	}
	return ctx.Err()
}
