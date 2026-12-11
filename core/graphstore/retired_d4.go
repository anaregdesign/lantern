package graphstore

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"iter"
	"maps"
	"slices"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

const (
	retiredD4Family   byte = 249
	retiredD4KeySize       = 13
	retiredD4RowCost       = retiredD4KeySize + rowcodec.HLCSize + 48
	retiredD4PageRows      = 512
)

// Each generation has one cell per family and bucket. The fixed wire encoding
// is family, big-endian bucket and the exact total-order HLC.
const (
	RetiredD4CellSize = 3 + rowcodec.HLCSize
	MaxRetiredD4Cells = 3 * (1 << 16)
)

// RetiredD4Cell holds the greatest exact retired HLC for one fixed bucket.
type RetiredD4Cell struct {
	Family FloorKind
	Bucket uint16
	HLC    hlc.Timestamp
}

func isRetiredD4Kind(kind FloorKind) bool {
	return kind == VertexTombstone || kind == EdgeTombstone || kind == ContributionTombstone
}

func isRetiredD4Family(key []byte) bool {
	return len(key) >= 10 && key[0] == 'S' && key[9] == retiredD4Family
}

func (cell RetiredD4Cell) order() uint32 {
	return uint32(cell.Family)<<16 | uint32(cell.Bucket)
}

func (cell RetiredD4Cell) key(generation uint64) []byte {
	prefix := append(ServicePrefix(generation), retiredD4Family, byte(cell.Family))
	return binary.BigEndian.AppendUint16(prefix, cell.Bucket)
}

func (cell RetiredD4Cell) validate() error {
	if !isRetiredD4Kind(cell.Family) || cell.HLC == (hlc.Timestamp{}) {
		return fmt.Errorf("%w: invalid D4 retirement cell", ErrInvalidRow)
	}
	return nil
}

// AppendBinary appends one fixed-width cell without a generation identifier.
func (cell RetiredD4Cell) AppendBinary(dst []byte) ([]byte, error) {
	if err := cell.validate(); err != nil {
		return dst, err
	}
	dst = binary.BigEndian.AppendUint16(append(dst, byte(cell.Family)), cell.Bucket)
	return rowcodec.AppendHLC(dst, cell.HLC), nil
}

// ParseRetiredD4Cell checks the exact shape of a portable retirement cell.
func ParseRetiredD4Cell(raw []byte) (RetiredD4Cell, error) {
	if len(raw) != RetiredD4CellSize {
		return RetiredD4Cell{}, fmt.Errorf("%w: invalid D4 retirement cell width", ErrInvalidRow)
	}
	cell := RetiredD4Cell{Family: FloorKind(raw[0]), Bucket: binary.BigEndian.Uint16(raw[1:3]), HLC: rowcodec.DecodeHLC(raw[3:])}
	if err := cell.validate(); err != nil {
		return RetiredD4Cell{}, err
	}
	return cell, nil
}

func rejectDirectRetiredD4Edit(key []byte) error {
	if isRetiredD4Family(key) {
		return fmt.Errorf("%w: D4 retirement requires its typed writer", ErrInvalidManifest)
	}
	return nil
}

func rejectDirectOwnedRowEdit(key []byte) error {
	if err := rejectDirectRetiredD4Edit(key); err != nil {
		return err
	}
	return rejectDirectSourceRetirementEdit(key)
}

func (b *boundedUpdate) putRetiredD4(key, value []byte) { b.put(key, value) }
func (p *rowUpdate) putRetiredD4(key, value []byte)     { p.setOwned(key, value, false) }

// Used only when a verified generation copy carries an existing encoded row.
func (w *generationWriter) putRetiredD4(key, value []byte) {
	if w.err != nil {
		return
	}
	if !isRetiredD4Family(key) || len(key) != retiredD4KeySize || len(value) != rowcodec.HLCSize {
		w.err = fmt.Errorf("%w: invalid D4 retirement storage row", ErrInvalidRow)
		return
	}
	cell := RetiredD4Cell{Family: FloorKind(key[10]), HLC: rowcodec.DecodeHLC(value)}
	if w.err = cell.validate(); w.err == nil && w.accepts(key, value) {
		w.batch.Put(key, value)
	}
}

func (r *Rows[K, V]) d4RetirementBucket(key FloorKey[K]) (RetiredD4Cell, error) {
	if !isRetiredD4Kind(key.Kind) {
		return RetiredD4Cell{}, fmt.Errorf("%w: retirement requires a D4 identity", ErrInvalidRow)
	}
	physical, err := r.floorKey(1, key)
	if err != nil {
		return RetiredD4Cell{}, err
	}
	// Hash only the canonical identity. The same typed identity must use
	// the same cell regardless of the physical generation.
	digest := sha256.Sum256(physical[len(rowcodec.AppendHeader(nil, rowcodec.Header{})):])
	return RetiredD4Cell{Family: key.Kind, Bucket: binary.BigEndian.Uint16(digest[:2])}, nil
}

// D4RetirementCell converts an exact floor to its generation-independent cell.
func (r *Rows[K, V]) D4RetirementCell(key FloorKey[K], stamp hlc.Timestamp) (RetiredD4Cell, error) {
	cell, err := r.d4RetirementBucket(key)
	if err != nil {
		return RetiredD4Cell{}, err
	}
	cell.HLC = stamp
	return cell, cell.validate()
}

var checkRetiredD4Width = rowcodec.RequireValueWidth(rowcodec.HLCSize, "D4 retirement witness")

func decodeRetiredD4HLC(raw []byte) (hlc.Timestamp, error) {
	stamp := rowcodec.DecodeHLC(raw)
	if stamp == (hlc.Timestamp{}) {
		return stamp, fmt.Errorf("%w: zero D4 retirement witness", ErrInvalidRow)
	}
	return stamp, nil
}

func readRetiredD4Cell(ctx context.Context, snap *tarp.Snapshot, key []byte) (hlc.Timestamp, bool, error) {
	return rowcodec.ReadSized(ctx, snap, key, decodeRetiredD4HLC, nil, checkRetiredD4Width)
}

// RetiredD4 reads the greatest exact stamp recorded in the identity's
// retirement cell on the selected cut. A hit can be from a colliding
// identity. It can justify a conservative refusal, never a Graph effect.
func (r *Rows[K, V]) RetiredD4(ctx context.Context, cut GenerationRows, key FloorKey[K]) (hlc.Timestamp, bool, error) {
	if cut.generationCut == nil || cut.snapshot == nil || cut.hidden {
		return hlc.Timestamp{}, false, ErrGenerationChanged
	}
	cell, err := r.d4RetirementBucket(key)
	if err != nil {
		return hlc.Timestamp{}, false, err
	}
	return readRetiredD4Cell(ctx, cut.snapshot, cell.key(cut.generation))
}

// RetiredD4Cells streams nonempty cells from the pinned generation, ordered
// strictly by family and bucket. No cell borrows the underlying record data.
func (v GenerationRows) RetiredD4Cells(ctx context.Context) iter.Seq2[RetiredD4Cell, error] {
	return func(yield func(RetiredD4Cell, error) bool) {
		if v.generationCut == nil || v.snapshot == nil {
			yield(RetiredD4Cell{}, ErrGenerationChanged)
			return
		}
		prefix := append(ServicePrefix(v.generation), retiredD4Family)
		for row, err := range rowcodec.ScanSized(ctx, v.snapshot, v.snapshot.KeysPrefix(ctx, prefix), checkRetiredD4Width) {
			if err != nil {
				yield(RetiredD4Cell{}, err)
				return
			}
			if len(row.Key) != len(prefix)+3 {
				yield(RetiredD4Cell{}, fmt.Errorf("%w: invalid D4 retirement cell key", ErrInvalidRow))
				return
			}
			cell := RetiredD4Cell{
				Family: FloorKind(row.Key[len(prefix)]), Bucket: binary.BigEndian.Uint16(row.Key[len(prefix)+1:]),
				HLC: rowcodec.DecodeHLC(row.Value),
			}
			if err := cell.validate(); err != nil {
				yield(RetiredD4Cell{}, err)
				return
			}
			if !yield(cell, nil) {
				return
			}
		}
	}
}

// RetainedD4 reads the timed primary on the same selected history cut.
func (r *Rows[K, V]) RetainedD4(ctx context.Context, cut GenerationRows, key FloorKey[K]) (Floor, bool, error) {
	if cut.generationCut == nil || cut.snapshot == nil || cut.hidden {
		return Floor{}, false, ErrGenerationChanged
	}
	return r.getFloor(ctx, cut.snapshot, cut.generation, key)
}

// StageRetiredD4 records checked D4 expiry effects in the same transaction
// that removes the primary rows. Call it once per expiry page.
func (r *Rows[K, V]) StageRetiredD4(ctx context.Context, snap *tarp.Snapshot, writer Writer, generation uint64, floors []FloorExpiry[K]) error {
	if len(floors) == 0 {
		return nil
	}
	owner, ok := writer.(interface{ putRetiredD4(key, value []byte) })
	if !ok {
		return fmt.Errorf("%w: D4 retirement requires its active writer", ErrInvalidManifest)
	}
	cells := make([]RetiredD4Cell, 0, len(floors))
	for _, floor := range floors {
		if err := validateFloor(floor.Key.Kind, floor.Floor); err != nil {
			return err
		}
		cell, err := r.D4RetirementCell(floor.Key, floor.Floor.HLC)
		if err != nil {
			return err
		}
		cells = append(cells, cell)
	}
	return mergeRetiredD4Cells(ctx, snap, generation, cells, owner.putRetiredD4)
}

func mergeRetiredD4Cells(ctx context.Context, snap *tarp.Snapshot, generation uint64, cells []RetiredD4Cell, put func([]byte, []byte)) error {
	slices.SortFunc(cells, func(a, b RetiredD4Cell) int { return cmp.Compare(a.order(), b.order()) })
	for len(cells) > 0 {
		cell := cells[0]
		cells = cells[1:]
		for len(cells) > 0 && cells[0].order() == cell.order() {
			if cell.HLC.Less(cells[0].HLC) {
				cell.HLC = cells[0].HLC
			}
			cells = cells[1:]
		}
		key := cell.key(generation)
		previous, found, err := readRetiredD4Cell(ctx, snap, key)
		if err != nil {
			return err
		}
		if !found || previous.Less(cell.HLC) {
			put(key, rowcodec.AppendHLC(nil, cell.HLC))
		}
	}
	return ctx.Err()
}

type retiredD4ImportState uint8

const (
	retiredD4ImportIdle retiredD4ImportState = iota
	retiredD4ImportInProgress
	retiredD4ImportFailed
)

// MergeRetiredD4 stages retirement cells by maximum in bounded pages. The
// stream may use arbitrary order. Selection waits for a complete import, and
// a failed import makes the candidate unselectable.
func (g *Generation) MergeRetiredD4(ctx context.Context, cells iter.Seq2[RetiredD4Cell, error]) error {
	if err := g.beginRetiredD4Import(ctx); err != nil {
		return err
	}
	complete := false
	defer func() {
		g.db.mu.Lock()
		defer g.db.mu.Unlock()
		g.retiredD4Import = retiredD4ImportFailed
		if complete {
			g.retiredD4Import = retiredD4ImportIdle
		}
	}()
	if err := g.mergeRetiredD4(ctx, cells); err != nil {
		return err
	}
	complete = true
	return nil
}

func (g *Generation) beginRetiredD4Import(ctx context.Context) error {
	g.db.mu.Lock()
	defer g.db.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := g.checkBaseLocked(); err != nil {
		return err
	}
	switch g.retiredD4Import {
	case retiredD4ImportInProgress:
		return ErrGenerationBusy
	case retiredD4ImportFailed:
		return ErrGenerationServiceUnverified
	}
	g.retiredD4Import = retiredD4ImportInProgress
	return nil
}

func (g *Generation) mergeRetiredD4(ctx context.Context, cells iter.Seq2[RetiredD4Cell, error]) error {
	if cells == nil {
		return fmt.Errorf("%w: D4 retirement stream is missing", ErrInvalidRow)
	}
	batch := g.NewBatch(ctx, retiredD4PageRows, retiredD4PageRows*retiredD4RowCost)
	for cell, err := range cells {
		if err != nil {
			return err
		}
		if err := batch.MergeRetiredD4(cell); err != nil {
			return err
		}
	}
	return batch.Flush()
}

// InheritRetiredD4 copies the reserved predecessor into the hidden cut. The
// selector requires this step. Call it early to keep the work outside the
// final application publication latch.
func (g *Generation) InheritRetiredD4(ctx context.Context) (err error) {
	g.db.mu.Lock()
	inherited, err := g.retiredD4Inherited, g.checkBaseLocked()
	g.db.mu.Unlock()
	if err != nil {
		return err
	}
	if inherited {
		return ctx.Err()
	}
	base, err := g.PinBase(ctx)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, base.Close()) }()
	if err := g.mergeRetiredD4(ctx, base.Rows().RetiredD4Cells(ctx)); err != nil {
		return err
	}
	g.db.mu.Lock()
	defer g.db.mu.Unlock()
	if err := g.checkBaseLocked(); err != nil {
		return err
	}
	g.retiredD4Inherited = true
	return nil
}

// Apply the pending cells against the physical writer Snapshot so a later
// hidden page can never overwrite a stronger value from an earlier page.
func (g *Generation) mergeRetiredD4Locked(ctx context.Context, writer *generationWriter) error {
	if len(writer.retiredD4) == 0 {
		return nil
	}
	snap, err := g.db.raw.Snapshot()
	if err != nil {
		return err
	}
	defer snap.Close()
	cells := slices.Collect(maps.Values(writer.retiredD4))
	return mergeRetiredD4Cells(ctx, snap, g.id, cells, writer.batch.Put)
}
