package graphstore

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	"github.com/anaregdesign/tarp"
)

// EnsureSourceOrder builds or verifies the derived order on the active cut.
// It is called before serving. Interrupted work is retryable, and publishing
// the projection marker does not advance the application revision.
func (r *Rows[K, V]) EnsureSourceOrder(ctx context.Context, db *DB) error {
	return r.buildSourceOrder(ctx, db, true)
}

// BuildSourceOrder builds a missing order projection before recovery pins
// a read cut. A marked generation is validated by EdgeRecoverySummaries.
// An empty Source family in an uninitialized cut needs no marker before
// runtime certification. Existing cuts need proof of empty Source order.
func (r *Rows[K, V]) BuildSourceOrder(ctx context.Context, db *DB) error {
	return r.buildSourceOrder(ctx, db, false)
}

func (r *Rows[K, V]) buildSourceOrder(ctx context.Context, db *DB, verifyReady bool) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	snap, err := db.derivedBuildSnapshot(ctx)
	if err != nil {
		return err
	}
	defer snap.Close()
	gen := db.head.active
	ready, err := hasSourceOrder(snap, gen)
	if err != nil {
		return err
	}
	if ready && !verifyReady {
		return nil
	}
	fromPrimary := !verifyReady
	if !ready {
		db.interruptKeyOrder()
		builder := newGenerationBatch(ctx, gen, 512, 1<<20, func(writer *generationWriter) error {
			return db.apply(&writer.batch)
		})
		count, err := walkExpectedSourceOrder(ctx, snap, gen, fromPrimary, func(key []byte) error {
			return builder.stage(key, nil, false)
		})
		if err != nil {
			return err
		}
		if count == 0 && !verifyReady && db.head.revision == 0 {
			return ctx.Err()
		}
		if err := builder.Flush(); err != nil {
			return err
		}
		if err := snap.Close(); err != nil {
			return err
		}
		snap, err = db.derivedBuildSnapshot(ctx)
		if err != nil {
			return err
		}
		defer snap.Close()
	}
	if err := verifySourceOrder(ctx, snap, gen, fromPrimary); err != nil || ready {
		return err
	}
	var batch tarp.WriteBatch
	if err := r.MarkSourceOrder(&batch, gen); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return db.apply(&batch)
}

// Canonical Source identities are unique. If each expected key is present,
// the projection is exact when its key count agrees.
func verifySourceOrder(ctx context.Context, snap *tarp.Snapshot, gen uint64, fromPrimary bool) error {
	checkWidth := rowcodec.RequireValueWidth(0, "Source order key")
	want, err := walkExpectedSourceOrder(ctx, snap, gen, fromPrimary, func(key []byte) error {
		_, err := tarpstorage.GraphRecords.Verify(ctx, snap, key, checkWidth)
		if errors.Is(err, tarp.ErrNotFound) {
			return fmt.Errorf("%w: missing Source order key", ErrInvalidRow)
		}
		return err
	})
	if err != nil {
		return err
	}
	marker, err := rowcodec.FamilyPrefix(gen, rowcodec.SourceOrderFamily)
	if err != nil {
		return err
	}
	bounds := prefixBounds(marker).after(marker, false)
	for _, err := range snap.KeysRange(ctx, bounds.lower, bounds.upper) {
		if err != nil {
			return err
		}
		if want == 0 {
			return fmt.Errorf("%w: unexpected Source order key", ErrInvalidRow)
		}
		want--
	}
	if want != 0 {
		return fmt.Errorf("%w: inconsistent Source order count", ErrInvalidRow)
	}
	return ctx.Err()
}

func walkExpectedSourceOrder(ctx context.Context, snap *tarp.Snapshot, gen uint64, fromPrimary bool, visit func([]byte) error) (uint64, error) {
	prefix, err := rowcodec.FamilyPrefix(gen, rowcodec.SourceFamily)
	if err != nil {
		return 0, err
	}
	bounds := prefixBounds(prefix)
	var count uint64
	keys := snap.KeysRange(ctx, bounds.lower, bounds.upper)
	for row, err := range rowcodec.ScanSized(ctx, snap, keys, checkSourceValueWidth) {
		if err != nil {
			return 0, err
		}
		key, err := expectedSourceOrderKey(row, len(prefix), fromPrimary)
		if err != nil {
			return 0, err
		}
		if err := visit(key); err != nil {
			return 0, err
		}
		count++
	}
	return count, nil
}

func expectedSourceOrderKey(row tarp.Entry, headerBytes int, fromPrimary bool) ([]byte, error) {
	if fromPrimary {
		idAt := len(row.Key) - rowcodec.SourceIdentitySize
		scopeAt := idAt - 8
		// Two complete fields identify the scoped shape unambiguously.
		// The caller's range already fixes the generation and row family.
		if scopeAt >= headerBytes && rowcodec.ValidateEdgeKeyFields(row.Key[headerBytes:scopeAt]) == nil {
			if binary.BigEndian.Uint64(row.Key[scopeAt:idAt]) == 0 {
				return nil, fmt.Errorf("%w: zero scoped Source incarnation", ErrInvalidRow)
			}
			id, err := sourceIdentity(row.Key[idAt], [24]byte(row.Key[idAt+1:]))
			if err != nil {
				return nil, err
			}
			source, err := id.decode(row.Value)
			if err != nil {
				return nil, err
			}
			return rowcodec.SourceOrderKeyFromPrimary(row.Key, source.HLC), nil
		}
	}
	tuple, entry, err := decodeSourceRow(row)
	if err != nil {
		return nil, err
	}
	return tuple.OrderKey(entry.Source.HLC)
}
