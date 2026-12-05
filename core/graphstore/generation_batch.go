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

// NewBatch bounds each write by row count and encoded row cost. A single legal
// row larger than maxBytes occupies its own batch and is never split.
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
	if err := b.Err(); err != nil {
		return err
	}
	cost, err := rowSize(b.ID(), key, value)
	if err != nil {
		return err
	}
	if b.rows.batch.Len() != 0 && (b.rows.batch.Len() >= b.maxRows || b.rows.bytes+cost > uint64(b.maxBytes)) {
		if err := b.Flush(); err != nil {
			return err
		}
	}
	if del {
		b.rows.Delete(key)
	} else {
		b.rows.Put(key, value)
	}
	return b.rows.err
}

// Flush persists the pending rows without changing the active generation.
func (b *GenerationBatch) Flush() error {
	if err := b.Err(); err != nil || b.rows.batch.Len() == 0 {
		return err
	}
	if err := b.apply(&b.rows); err != nil {
		b.Check(err)
		return err
	}
	// Reset retains Tarp's backing arena. Drop a single oversized row's
	// arena before accepting the rest of the stream.
	if b.rows.bytes > uint64(b.maxBytes) {
		b.rows.batch = tarp.WriteBatch{}
	} else {
		b.rows.batch.Reset()
	}
	b.rows.bytes = 0
	b.rows.graph = false
	b.rows.sources = false
	b.rows.service = serviceFamilySet{}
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
	return g.applyWriterLocked(writer)
}
