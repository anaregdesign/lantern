package graphstore

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"iter"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/lantern/core/storage/tarp"
	"github.com/anaregdesign/tarp"
)

// Backup copies this node's native Tarp image into a new destination. Bind
// borrows the exact validated image cut during the callback. Writes and
// generation switches can proceed during the copy and callback.
func (db *DB) Backup(ctx context.Context, destination string, bind func(generation, revision uint64, s *tarp.Snapshot) error) (tarp.BackupInfo, error) {
	if err := ctx.Err(); err != nil {
		return tarp.BackupInfo{}, err
	}
	db.mu.Lock()
	if err := db.available(); err != nil {
		db.mu.Unlock()
		return tarp.BackupInfo{}, err
	}
	db.interruptKeyOrder()
	db.mu.Unlock()

	var sequence uint64
	err := db.raw.BackupWithSnapshot(ctx, destination, func(s *tarp.Snapshot) error {
		head, err := readManifest(s.Get)
		if err != nil {
			return err
		}
		if head.node != db.node {
			db.fault.CompareAndSwap(nil, &admissionFailure{ErrInvalidManifest})
			return ErrInvalidManifest
		}
		sequence = s.Sequence()
		return bind(head.active, head.revision, s)
	})
	if err != nil {
		return tarp.BackupInfo{}, err
	}
	info, err := tarp.VerifyBackup(ctx, destination)
	if err != nil {
		return tarp.BackupInfo{}, err
	}
	if info.LastUserSequence != sequence {
		return tarp.BackupInfo{}, ErrInvalidManifest
	}
	return info, nil
}

// Restore copies and verifies an immutable native image to a new directory.
// Call OpenExisting and verify the application cut before selecting the image.
func Restore(ctx context.Context, source, destination string) error {
	return RestoreWithBudgets(ctx, source, destination, tarpstorage.Budgets{})
}

// RestoreWithBudgets verifies a private image against the destination Graph budgets before installation.
func RestoreWithBudgets(ctx context.Context, source, destination string, budgets tarpstorage.Budgets) error {
	options, err := budgets.GraphOptions()
	if err != nil {
		return err
	}
	return tarp.Restore(ctx, tarp.RestoreRequest{Source: source, Destination: destination, Limits: options.RestoreLimits()})
}

// StateDigest binds graph rows, persisted projections, causal metadata and
// private service rows in the selected generation. It verifies Vertex
// attachments on the same cut. Length framing and ordered keys make the
// streaming digest independent of Tarp layout and compaction.
func StateDigest(ctx context.Context, generation uint64, snap *tarp.Snapshot) ([32]byte, error) {
	vertexHeaders, err := rowcodec.FamilyPrefix(generation, rowcodec.VertexMetadataFamily)
	if err != nil {
		return [32]byte{}, err
	}
	lower, upper := tarp.PrefixRange(vertexHeaders)
	nextHeader, stop := iter.Pull2(snap.ScanRange(ctx, lower, upper))
	defer stop()
	h := sha256.New()
	h.Write([]byte("Lantern graph state v1"))
	var lengths [16]byte
	for _, domain := range []byte{'G', 'S'} {
		prefix := binary.BigEndian.AppendUint64([]byte{domain}, generation)
		lo, hi := tarp.PrefixRange(prefix)
		for row, err := range snap.ScanRange(ctx, lo, hi) {
			if err != nil {
				return [32]byte{}, err
			}
			if len(row.Key) < 10 {
				return [32]byte{}, ErrInvalidManifest
			}
			if domain == rowcodec.GraphDomain && row.Key[9] == rowcodec.VertexFamily {
				header, err, found := nextHeader()
				if err != nil {
					return [32]byte{}, err
				}
				if !found {
					return [32]byte{}, fmt.Errorf("%w: Vertex attachment has no backup header", ErrInvalidRow)
				}
				if _, err := matchVertexPair(row, header, len(vertexHeaders)); err != nil {
					return [32]byte{}, err
				}
			}
			binary.BigEndian.PutUint64(lengths[:], uint64(len(row.Key)))
			binary.BigEndian.PutUint64(lengths[8:], uint64(len(row.Value)))
			h.Write(lengths[:])
			h.Write(row.Key)
			h.Write(row.Value)
		}
	}
	if _, err, more := nextHeader(); err != nil {
		return [32]byte{}, err
	} else if more {
		return [32]byte{}, fmt.Errorf("%w: backup Vertex header has no attachment", ErrInvalidRow)
	}
	return [32]byte(h.Sum(nil)), ctx.Err()
}
