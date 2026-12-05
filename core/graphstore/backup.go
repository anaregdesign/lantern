package graphstore

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"iter"
	"syscall"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/lantern/core/storage/tarp"
	"github.com/anaregdesign/tarp"
)

// Backup copies this node's native Tarp image into a new destination. Bind
// borrows the exact validated image cut during the callback. Writes and
// generation switches can proceed during the copy and callback.
// If a volume budget is bound, it accounts for the encoded destination image
// during Tarp's copy. Verification workspace and later retention are separate.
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
	volume := db.volumeBudget.Load()
	db.mu.Unlock()

	var sequence uint64
	inspect := func(s *tarp.Snapshot) error {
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
	}
	var err error
	if volume == nil {
		err = db.raw.BackupWithSnapshot(ctx, destination, inspect)
	} else {
		err = db.raw.BackupWithDestinationLease(ctx, destination, inspect, func(ctx context.Context, directory syscall.RawConn, bytes uint64) (func(), error) {
			lease, err := volume.ReserveConnection(ctx, directory, bytes, 0)
			if err != nil {
				return nil, err
			}
			return lease.Release, nil
		})
	}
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
	head, err := readManifest(snap.Get)
	if err != nil {
		return [32]byte{}, err
	}
	if head.active != generation {
		return [32]byte{}, ErrInvalidManifest
	}
	debt, err := readSourceRetirementDebt(ctx, snap, head)
	if err != nil {
		return [32]byte{}, err
	}
	vertexHeaders, err := rowcodec.FamilyPrefix(generation, rowcodec.VertexMetadataFamily)
	if err != nil {
		return [32]byte{}, err
	}
	lower, upper := tarp.PrefixRange(vertexHeaders)
	nextHeader, stop := iter.Pull2(snap.ScanRange(ctx, lower, upper))
	defer stop()
	h := sha256.New()
	h.Write([]byte("Lantern graph state v2"))
	var lengths [16]byte
	binary.BigEndian.PutUint64(lengths[:8], head.sourceRetirement)
	h.Write(lengths[:8])
	hashRow := func(row tarp.Entry) {
		binary.BigEndian.PutUint64(lengths[:], uint64(len(row.Key)))
		binary.BigEndian.PutUint64(lengths[8:], uint64(len(row.Value)))
		h.Write(lengths[:])
		h.Write(row.Key)
		h.Write(row.Value)
	}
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
			hashRow(row)
		}
	}
	if _, err, more := nextHeader(); err != nil {
		return [32]byte{}, err
	} else if more {
		return [32]byte{}, fmt.Errorf("%w: backup Vertex header has no attachment", ErrInvalidRow)
	}
	if head.sourceRetirement != 0 {
		var inactiveRows func(tarp.Entry)
		if head.sourceRetirement != generation {
			key, err := sourceRetirementKey(head.sourceRetirement)
			if err != nil {
				return [32]byte{}, err
			}
			raw, err := snap.GetContext(ctx, key)
			if err != nil {
				return [32]byte{}, err
			}
			hashRow(tarp.Entry{Key: key, Value: raw})
			inactiveRows = hashRow
		}
		if err := debt.visitRows(ctx, snap, inactiveRows); err != nil {
			return [32]byte{}, err
		}
	}
	return [32]byte(h.Sum(nil)), ctx.Err()
}
