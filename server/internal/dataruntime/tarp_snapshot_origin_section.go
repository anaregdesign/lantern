package dataruntime

import (
	"context"
	"fmt"

	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/dataruntime/internal/receiptsnapshot"
	"github.com/anaregdesign/lantern/server/internal/snapshotorigin"
)

// The same ReadView owns the Origin and body cut. Certification walks all
// Origin rows once before the header and does not retain a frontier in RAM.
type tarpSnapshotOriginSection struct {
	cut       tarpPublishedOriginCut
	manifest  tarpRelayCut
	lookupErr error
}

func (s *tarpSnapshotOriginSection) certify(ctx context.Context, cutoff hlc.Timestamp) (*pb.SnapshotOriginSection, error) {
	proof := snapshotorigin.NewProof(cutoff)
	err := s.cut.visitRows(ctx, s.manifest, func(state OriginState) error {
		var record [snapshotorigin.RowBytes]byte
		return proof.Add(snapshotorigin.AppendRow(record[:0], snapshotorigin.Row(state)))
	})
	if err != nil {
		return nil, err
	}
	count, digest := proof.Witness()
	return &pb.SnapshotOriginSection{Count: count, Sha256: digest[:]}, nil
}

func (s *tarpSnapshotOriginSection) bounds(ctx context.Context, cutoff hlc.Timestamp) receiptsnapshot.CausalBounds {
	var previous OriginState
	return receiptsnapshot.NewCausalBoundsWithLookup(cutoff, func(id hlc.NodeID) (hlc.Timestamp, bool) {
		if s.lookupErr != nil {
			return hlc.Timestamp{}, false
		}
		if previous.Origin == id {
			return previous.LastHLC, true
		}
		view := s.cut.view
		raw, err := view.Snapshot.GetContext(ctx, tarpOriginKey(view.Generation, id))
		if err != nil {
			s.lookupErr = graphReadError(err)
			return hlc.Timestamp{}, false
		}
		row, err := readTarpOrigin(raw, id)
		if err != nil {
			s.lookupErr = err
			return hlc.Timestamp{}, false
		}
		previous = row
		return row.LastHLC, true
	})
}

func (s *tarpSnapshotOriginSection) send(ctx context.Context, maxFrame int, emit func(*pb.SnapshotResponse) error) error {
	const frameOverhead = 32 // outer tag and length, uint64 position, and row bytes tag and length
	const maxChunkRows = 256
	rows := min(maxChunkRows, (maxFrame-frameOverhead)/snapshotorigin.RowBytes)
	if s.manifest.origins == 0 {
		return ctx.Err()
	}
	if rows <= 0 {
		return fmt.Errorf("Snapshot frame exceeds %d bytes", maxFrame)
	}
	var sent uint64
	size := rows * snapshotorigin.RowBytes
	raw := make([]byte, 0, size)
	flush := func() error {
		chunk := &pb.SnapshotOriginChunk{Start: sent, Rows: raw}
		frame := &pb.SnapshotResponse{Entry: &pb.SnapshotResponse_OriginChunk{OriginChunk: chunk}}
		if err := emit(frame); err != nil {
			return err
		}
		sent += uint64(len(raw) / snapshotorigin.RowBytes)
		raw = make([]byte, 0, size)
		return nil
	}
	if err := s.cut.visitRows(ctx, s.manifest, func(state OriginState) error {
		raw = snapshotorigin.AppendRow(raw, snapshotorigin.Row(state))
		if len(raw) == size {
			return flush()
		}
		return nil
	}); err != nil {
		return err
	}
	if len(raw) != 0 {
		return flush()
	}
	return nil
}
