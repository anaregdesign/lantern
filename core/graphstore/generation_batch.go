package graphstore

import (
	"context"
	"errors"

	"github.com/anaregdesign/tarp"
)

// GenerationBatch stages a stream of rows in bounded durable writes. Only
// Publish selects the generation. The owner discards it on any stream error.
type GenerationBatch struct {
	ctx               context.Context
	apply             func(*generationWriter) error
	maxRows, maxBytes int
	rows              generationWriter
	err               error
}

// NewBatch bounds each write by row count and encoded row cost. Put or Delete
// immediately applies a legal row larger than maxBytes in its own batch.
func (g *Generation) NewBatch(ctx context.Context, maxRows, maxBytes int) *GenerationBatch {
	return newGenerationBatch(ctx, g.id, maxRows, maxBytes, func(writer *generationWriter) error {
		return g.applyBatch(ctx, writer)
	})
}

func newGenerationBatch(ctx context.Context, id uint64, maxRows, maxBytes int, apply func(*generationWriter) error) *GenerationBatch {
	b := &GenerationBatch{ctx: ctx, maxRows: maxRows, maxBytes: maxBytes, rows: generationWriter{id: id}, apply: apply}
	if maxRows <= 0 || maxRows > tarp.MaxWriteBatchEntries || maxBytes <= 0 || maxBytes > maxGenerationChunkBytes {
		b.err = errors.New("graphstore: invalid generation batch limits")
	}
	return b
}

// ID is the generation whose rows this batch accepts.
func (b *GenerationBatch) ID() uint64 { return b.rows.id }

// Err reports the first producer, write or cancellation error.
func (b *GenerationBatch) Err() error {
	b.Check(b.ctx.Err())
	return b.err
}

// Check records an encoding or input error alongside any earlier write error.
func (b *GenerationBatch) Check(err error) {
	if b.err == nil {
		b.err = err
	}
}

// Put copies key and value before returning. A streaming decoder can reuse both.
func (b *GenerationBatch) Put(key, value []byte) { b.Check(b.stage(key, value, false)) }

// Delete copies the key of a row to remove from this generation.
func (b *GenerationBatch) Delete(key []byte) { b.Check(b.stage(key, nil, true)) }

func (b *GenerationBatch) stage(key, value []byte, del bool) error {
	return b.stageRow(key, value, del, false)
}

func (b *GenerationBatch) stageRow(key, value []byte, del, ownedD4 bool) error {
	if err := b.Err(); err != nil {
		return err
	}
	cost, err := rowSize(b.ID(), key, value)
	if err != nil {
		return err
	}
	if err := b.makeRoom(cost); err != nil {
		return err
	}
	switch {
	case del:
		b.rows.Delete(key)
	case ownedD4:
		b.rows.putRetiredD4(key, value)
	default:
		b.rows.Put(key, value)
	}
	if b.rows.err != nil || cost <= uint64(b.maxBytes) {
		return b.rows.err
	}
	err = b.Flush()
	// Drop the singleton's arena even on failure, before the producer advances.
	b.rows = generationWriter{id: b.ID()}
	return err
}

func (b *GenerationBatch) rowCount() int {
	return b.rows.batch.Len() + len(b.rows.retiredD4)
}

func (b *GenerationBatch) makeRoom(cost uint64) error {
	if rows := b.rowCount(); rows != 0 && (rows >= b.maxRows || b.rows.bytes+cost > uint64(b.maxBytes)) {
		return b.Flush()
	}
	return nil
}

func (b *GenerationBatch) putRetiredD4(key, value []byte) {
	b.Check(b.stageRow(key, value, false, true))
}

// MergeRetiredD4 stages an exact retirement stamp for this hidden generation.
// The flush takes the greatest HLC seen in this page and all earlier pages.
func (b *GenerationBatch) MergeRetiredD4(cell RetiredD4Cell) error {
	b.Check(cell.validate())
	if err := b.Err(); err != nil {
		return err
	}
	key := cell.order()
	if previous, found := b.rows.retiredD4[key]; found {
		if previous.HLC.Less(cell.HLC) {
			b.rows.retiredD4[key] = cell
		}
		return nil
	}
	if err := b.makeRoom(retiredD4RowCost); err != nil {
		return err
	}
	if b.rows.retiredD4 == nil {
		b.rows.retiredD4 = make(map[uint32]RetiredD4Cell)
	}
	b.rows.retiredD4[key] = cell
	b.rows.bytes += retiredD4RowCost
	b.rows.service.add(retiredD4Family)
	if retiredD4RowCost > b.maxBytes {
		return b.Flush()
	}
	return nil
}

// Flush persists the pending rows without changing the active generation.
func (b *GenerationBatch) Flush() error {
	if err := b.Err(); err != nil || b.rowCount() == 0 {
		return err
	}
	if err := b.apply(&b.rows); err != nil {
		b.Check(err)
		return err
	}
	b.rows.batch.Reset()
	b.rows.bytes = 0
	b.rows.graph = false
	b.rows.sources = false
	b.rows.service = serviceFamilySet{}
	clear(b.rows.retiredD4)
	return nil
}

func (g *Generation) applyBatch(ctx context.Context, writer *generationWriter) error {
	db := g.db
	db.mu.Lock()
	defer db.mu.Unlock()
	if err := db.available(); err != nil {
		return err
	}
	if err := g.checkBaseLocked(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return g.applyWriterLocked(ctx, writer)
}
