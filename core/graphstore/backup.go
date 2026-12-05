package graphstore

import (
	"bytes"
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
		head, err := readManifest(ctx, s)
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
// attachments and selected Edge Source counts on the same cut. Length
// framing and ordered keys make the digest independent of Tarp compaction.
func StateDigest(ctx context.Context, generation uint64, snap *tarp.Snapshot) ([32]byte, error) {
	head, err := readManifest(ctx, snap)
	if err != nil {
		return [32]byte{}, err
	}
	if head.active != generation {
		return [32]byte{}, ErrInvalidManifest
	}
	debt, err := readSourceRetirementLedger(ctx, snap, head)
	if err != nil {
		return [32]byte{}, err
	}
	vertexHeaders, err := rowcodec.FamilyPrefix(generation, rowcodec.VertexMetadataFamily)
	if err != nil {
		return [32]byte{}, err
	}
	nextHeader, stop := iter.Pull2(projectedEntries(ctx, snap, prefixBounds(vertexHeaders), false, nil, true))
	defer stop()
	edgeHeaders, err := rowcodec.FamilyPrefix(generation, rowcodec.EdgeFamily)
	if err != nil {
		return [32]byte{}, err
	}
	edgeWidth := rowcodec.RequireValueWidth(scopedEdgeValueBytes, "scoped Edge header")
	orderWidth := rowcodec.RequireValueWidth(0, "Source order row")
	nextEdge, stopEdges := iter.Pull2(rowcodec.ScanSized(ctx, snap, snap.KeysPrefix(ctx, edgeHeaders), edgeWidth))
	defer stopEdges()
	census := backupSourceCensus{nextEdge: nextEdge}
	var retired retiredSourceFilter
	if head.sourceRetirement == generation {
		retired.ledger = debt
	}
	h := sha256.New()
	h.Write([]byte("Lantern graph state v3"))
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
	for key, err := range snap.KeysPrefix(ctx, graphPrefix) {
		if err != nil {
			return [32]byte{}, err
		}
		if len(key) <= len(graphPrefix) {
			return [32]byte{}, ErrInvalidManifest
		}
		family := key[len(graphPrefix)]
		var value []byte
		if family == rowcodec.VertexFamily {
			header, err, found := nextHeader()
			if err != nil {
				return [32]byte{}, err
			}
			if !found {
				return [32]byte{}, fmt.Errorf("%w: Vertex attachment has no backup header", ErrInvalidRow)
			}
			proof, err := matchVertexHeader(key, header, len(vertexHeaders))
			if err != nil {
				return [32]byte{}, err
			}
			value, err = readAdmittedVertexAttachment(ctx, snap, key, proof.PayloadBytes)
			if err != nil {
				return [32]byte{}, err
			}
			if _, err := matchVertexAttachment(proof, value); err != nil {
				return [32]byte{}, err
			}
		} else {
			value, err = snap.GetDataWithAdmission(ctx, key, func(width int64) error {
				switch family {
				case rowcodec.EdgeFamily:
					return edgeWidth(width)
				case rowcodec.SourceFamily:
					return checkSourceValueWidth(width)
				case rowcodec.SourceOrderFamily:
					return orderWidth(width)
				case rowcodec.VertexMetadataFamily:
					return checkVertexHeaderSize(width)
				default:
					// Other physical families retain their engine record limit.
					return nil
				}
			})
			if err != nil {
				return [32]byte{}, err
			}
		}
		if family == rowcodec.SourceFamily {
			masked, err := retired.matchesSource(ctx, snap, rowcodec.SourceFamily, key)
			if err != nil {
				return [32]byte{}, err
			}
			if !masked {
				if err := census.visit(key); err != nil {
					return [32]byte{}, err
				}
			}
		}
		hashRow(tarp.Entry{Key: key, Value: value})
	}
	for row, err := range snap.ScanPrefix(ctx, ServicePrefix(generation)) {
		if err != nil {
			return [32]byte{}, err
		}
		if len(row.Key) <= len(graphPrefix) {
			return [32]byte{}, ErrInvalidManifest
		}
		hashRow(row)
	}
	if _, err, more := nextHeader(); err != nil {
		return [32]byte{}, err
	} else if more {
		return [32]byte{}, fmt.Errorf("%w: backup Vertex header has no attachment", ErrInvalidRow)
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
