package graphstore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"iter"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	"github.com/anaregdesign/tarp"
)

var errBackupAdmissionRequired = errors.New("graphstore: budgeted backup requires destination admission")

// Backup copies this node's native Tarp image into a new destination. Admit
// receives the exact encoded size before copy and owns any reservation
// through publication or cleanup. It may be nil only without a volume budget.
// Bind borrows a read pin for the exact image cut before copy. Writes can
// proceed during admission, binding and copy.
func (db *DB) Backup(ctx context.Context, destination string, admit func(uint64) error, bind func(generation, revision uint64, s *tarp.Snapshot) error) (info tarp.BackupInfo, err error) {
	if err := ctx.Err(); err != nil {
		return tarp.BackupInfo{}, err
	}
	if bind == nil {
		return tarp.BackupInfo{}, errors.New("graphstore: backup cut binding is required")
	}
	db.mu.Lock()
	if err := db.available(); err != nil {
		db.mu.Unlock()
		return tarp.BackupInfo{}, err
	}
	if db.VolumeBudget() != nil && admit == nil {
		db.mu.Unlock()
		return tarp.BackupInfo{}, errBackupAdmissionRequired
	}
	db.interruptKeyOrder()
	// Both captures run under the GraphStore writer gate. Tarp maintenance
	// preserves their user sequence and committed byte view.
	prepared, err := db.raw.PrepareBackup(ctx)
	if err != nil {
		db.mu.Unlock()
		return tarp.BackupInfo{}, err
	}
	snap, pinErr := db.raw.Snapshot()
	db.mu.Unlock()
	defer func() {
		if closeErr := prepared.Close(); closeErr != nil {
			info = tarp.BackupInfo{}
			err = errors.Join(err, closeErr)
		}
	}()
	if pinErr != nil {
		return tarp.BackupInfo{}, pinErr
	}
	defer snap.Close()
	if admit != nil {
		if err := admit(prepared.EncodedBytes()); err != nil {
			return tarp.BackupInfo{}, err
		}
	}

	head, err := readManifest(ctx, snap)
	if err != nil {
		return tarp.BackupInfo{}, err
	}
	if head.node != db.node {
		db.fault.CompareAndSwap(nil, &admissionFailure{ErrInvalidManifest})
		return tarp.BackupInfo{}, ErrInvalidManifest
	}
	if err := bind(head.active, head.revision, snap); err != nil {
		return tarp.BackupInfo{}, err
	}
	sequence := snap.Sequence()
	if err := snap.Close(); err != nil {
		return tarp.BackupInfo{}, err
	}
	if err := prepared.CopyTo(ctx, destination, nil); err != nil {
		return tarp.BackupInfo{}, err
	}
	info, err = tarp.VerifyBackup(ctx, destination)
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
// attachments and selected Edge Source counts on the same cut. Length
// framing and ordered keys make the digest independent of Tarp compaction.
func StateDigest(ctx context.Context, generation uint64, snap *tarp.Snapshot) ([32]byte, error) {
	return selectedStateDigest(ctx, generation, snap, nil)
}

// StateDigestWithInsertedServiceRow computes the same ordered digest if one
// absent opaque service key were inserted into this exact pinned cut.
func StateDigestWithInsertedServiceRow(ctx context.Context, generation uint64, snap *tarp.Snapshot, key, value []byte) ([32]byte, error) {
	prefix := ServicePrefix(generation)
	if !bytes.HasPrefix(key, prefix) || len(key) <= len(prefix) || key[len(prefix)] >= edgeFloorCensusFamily {
		return [32]byte{}, ErrInvalidRow
	}
	if _, err := rowSize(generation, key, value); err != nil {
		return [32]byte{}, err
	}
	return selectedStateDigest(ctx, generation, snap, &tarp.Entry{Key: key, Value: value})
}

func selectedStateDigest(ctx context.Context, generation uint64, snap *tarp.Snapshot, inserted *tarp.Entry) ([32]byte, error) {
	head, err := readManifest(ctx, snap)
	if err != nil {
		return [32]byte{}, err
	}
	if head.active != generation {
		return [32]byte{}, ErrInvalidManifest
	}
	return stateDigest(ctx, snap, head, inserted)
}

// The selector can also supply the exact manifest it is about to commit.
// Selection only changes manifest and reservation records, which are outside
// the row streams. The inherited Source ledger is interpreted by this head.
func stateDigest(ctx context.Context, snap *tarp.Snapshot, head manifest, inserted *tarp.Entry) ([32]byte, error) {
	generation := head.active
	debt, err := readSourceRetirementLedger(ctx, snap, head)
	if err != nil {
		return [32]byte{}, err
	}
	edgeHeaders, err := rowcodec.FamilyPrefix(generation, rowcodec.EdgeFamily)
	if err != nil {
		return [32]byte{}, err
	}
	edgeWidth := rowcodec.RequireValueWidth(scopedEdgeValueBytes, "scoped Edge header")
	nextEdge, stopEdges := iter.Pull2(rowcodec.ScanSized(ctx, snap, snap.KeysPrefix(ctx, edgeHeaders), edgeWidth))
	defer stopEdges()
	census := backupSourceCensus{nextEdge: nextEdge}
	var retired retiredSourceFilter
	if head.sourceRetirement == generation {
		retired.ledger = debt
	}
	h := sha256.New()
	h.Write([]byte("Lantern graph state v4"))
	h.Write(head.nodeBinding[:])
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
	graphPrefix := binary.BigEndian.AppendUint64([]byte{rowcodec.GraphDomain}, generation)
	for row, err := range scanGraphImageRows(ctx, snap, generation, snap.KeysPrefix(ctx, graphPrefix), true, edgeWidth) {
		if err != nil {
			return [32]byte{}, err
		}
		if row.Key[graphImageFamilyOffset] == rowcodec.SourceFamily {
			masked, err := retired.matchesSource(ctx, snap, rowcodec.SourceFamily, row.Key)
			if err != nil {
				return [32]byte{}, err
			}
			if !masked {
				if err := census.visit(row.Key); err != nil {
					return [32]byte{}, err
				}
			}
		}
		hashRow(row)
	}
	for row, err := range scanGraphImageServices(ctx, snap, generation) {
		if err != nil {
			return [32]byte{}, err
		}
		if inserted != nil {
			switch bytes.Compare(inserted.Key, row.Key) {
			case 0:
				return [32]byte{}, fmt.Errorf("%w: prospective service row already exists", ErrInvalidRow)
			case -1:
				hashRow(*inserted)
				inserted = nil
			}
		}
		hashRow(row)
	}
	if inserted != nil {
		hashRow(*inserted)
	}
	if err := census.finish(); err != nil {
		return [32]byte{}, err
	}
	if head.sourceRetirement != 0 {
		var inactiveRows func(tarp.Entry)
		if head.sourceRetirement != generation {
			inactiveRows = hashRow
		}
		if err := debt.visitRows(ctx, snap, inactiveRows); err != nil {
			return [32]byte{}, err
		}
	}
	return [32]byte(h.Sum(nil)), ctx.Err()
}

// backupSourceCensus pairs the primary Sources already being hashed with one
// Edge header at a time. The physical digest still includes retired Sources.
type backupSourceCensus struct {
	nextEdge  func() (tarp.Entry, error, bool)
	prefix    []byte
	remaining uint64
}

func (c *backupSourceCensus) visit(source []byte) error {
	for c.prefix == nil || !bytes.HasPrefix(source, c.prefix) {
		more, err := c.advance()
		if err != nil {
			return err
		}
		if !more || bytes.Compare(source, c.prefix) < 0 {
			return fmt.Errorf("%w: backup Source has no selected Edge incarnation", ErrInvalidRow)
		}
	}
	if len(source) != len(c.prefix)+rowcodec.SourceIdentitySize {
		return fmt.Errorf("%w: invalid backup Source identity width", ErrInvalidRow)
	}
	if c.remaining == 0 {
		return fmt.Errorf("%w: backup Source count exceeds the selected Edge census", ErrInvalidRow)
	}
	c.remaining--
	return nil
}

func (c *backupSourceCensus) advance() (bool, error) {
	if c.remaining != 0 {
		return false, fmt.Errorf("%w: backup Source count is below the selected Edge census", ErrInvalidRow)
	}
	row, err, more := c.nextEdge()
	if err != nil || !more {
		return false, err
	}
	pair, err := rowcodec.EdgeTupleCodec.Decode(row.Key)
	if err != nil {
		return false, fmt.Errorf("%w: decode backup Edge owner: %w", ErrInvalidRow, err)
	}
	header, err := decodeScopedEdge(row.Value)
	if err != nil {
		return false, err
	}
	c.prefix, err = sourcePrefix(pair, rowcodec.SourceFamily, header.incarnation)
	c.remaining = header.sourcePairs
	return err == nil, err
}

func (c *backupSourceCensus) finish() error {
	for {
		more, err := c.advance()
		if err != nil || !more {
			return err
		}
	}
}
