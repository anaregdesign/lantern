package graphstore

import (
	"context"
	"encoding/binary"
	"fmt"

	"github.com/anaregdesign/tarp"
)

// UpdateServiceRows commits one batch of the active generation's application
// service rows. The callback borrows the selected snapshot and writer until
// it returns. An invalid key or failed preparation discards the entire batch.
func (db *DB) UpdateServiceRows(ctx context.Context, prepare func(uint64, *tarp.Snapshot, Writer) error) error {
	return db.updateBatch(ctx, func(generation uint64, snapshot *tarp.Snapshot, batch *tarp.WriteBatch) error {
		writer := serviceRowWriter{generation: generation, batch: batch}
		if err := prepare(generation, snapshot, &writer); err != nil {
			return err
		}
		return writer.err
	}, false)
}

// UpdateServiceRowsWithLineage also lends the exact Graph image identity
// to a selector that must distinguish a retry from a generation replacement.
func (db *DB) UpdateServiceRowsWithLineage(ctx context.Context, prepare func(uint64, uint64, *tarp.Snapshot, Writer) error) error {
	return db.UpdateServiceRows(ctx, func(generation uint64, snapshot *tarp.Snapshot, writer Writer) error {
		if err := db.checkWriterManifest(generation, snapshot); err != nil {
			return err
		}
		// Whole-image publication uses the same gate when changing lineage.
		return prepare(generation, db.lineage, snapshot, writer)
	})
}

type serviceRowWriter struct {
	generation uint64
	batch      *tarp.WriteBatch
	err        error
}

func (w *serviceRowWriter) accepts(key []byte) bool {
	if w.err != nil {
		return false
	}
	if len(key) < 10 || key[0] != 'S' || binary.BigEndian.Uint64(key[1:9]) != w.generation || (key[9] >= startupExpiryCutoffFamily || key[9] == retiredD4Family) {
		w.err = fmt.Errorf("%w: key outside active application service rows", ErrInvalidRow)
		return false
	}
	return true
}

func (w *serviceRowWriter) Put(key, value []byte) {
	if w.accepts(key) {
		w.batch.Put(key, value)
	}
}

func (w *serviceRowWriter) Delete(key []byte) {
	if w.accepts(key) {
		w.batch.Delete(key)
	}
}
