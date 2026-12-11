package dataruntime

import (
	"context"
	"errors"
	"fmt"

	"github.com/anaregdesign/lantern/core/hlc"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/dataruntime/internal/receiptsnapshot"
	"github.com/anaregdesign/lantern/server/internal/snapshotorigin"
)

// The same ReadView owns the Origin and body cut. Certification walks all
// Origin rows once before the header and does not retain a frontier in RAM.
type tarpSnapshotOriginSection struct {
	cut       tarpPublishedOriginCut
	manifest  tarpRelayCut
	graphOnly bool
	lookupErr error
}

func (s *tarpSnapshotOriginSection) certify(ctx context.Context, cutoff hlc.Timestamp) (*pb.SnapshotOriginSection, error) {
	proof := snapshotorigin.NewProof(cutoff)
	if s.graphOnly {
		proof = snapshotorigin.NewGraphProof()
	}
	err := s.cut.visitRows(ctx, s.manifest, func(state OriginState) error {
		var record [snapshotorigin.RowBytes]byte
		return proof.Add(s.appendRow(record[:0], state))
	})
	if err != nil {
		return nil, err
	}
	count, digest := proof.Witness()
	return &pb.SnapshotOriginSection{Count: count, Sha256: digest[:]}, nil
}

func (s *tarpSnapshotOriginSection) appendRow(dst []byte, state OriginState) []byte {
	if s.graphOnly {
		return snapshotorigin.AppendGraphRow(dst, state.Origin, state.LastSeq)
	}
	return snapshotorigin.AppendRow(dst, snapshotorigin.Row(state))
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
		raw, err := tarpstorage.GraphRecords.Read(ctx, view.Snapshot, tarpOriginKey(view.Generation, id), admitTarpOriginPrimaryWidth)
		if err != nil {
			if errors.Is(err, errInvalidTarpOriginPrimary) {
				s.lookupErr = err
			} else {
				s.lookupErr = graphReadError(err)
			}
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
	rowBytes := snapshotorigin.RowBytes
	if s.graphOnly {
		rowBytes = snapshotorigin.GraphRowBytes
	}
	rows := min(maxChunkRows, (maxFrame-frameOverhead)/rowBytes)
	if s.manifest.origins == 0 {
		return ctx.Err()
	}
	if rows <= 0 {
		return fmt.Errorf("Snapshot frame exceeds %d bytes", maxFrame)
	}
	var sent uint64
	size := rows * rowBytes
	raw := make([]byte, 0, size)
	flush := func() error {
		chunk := &pb.SnapshotOriginChunk{Start: sent, Rows: raw}
		frame := &pb.SnapshotResponse{Entry: &pb.SnapshotResponse_OriginChunk{OriginChunk: chunk}}
		if err := emit(frame); err != nil {
			return err
		}
		sent += uint64(len(raw) / rowBytes)
		raw = make([]byte, 0, size)
		return nil
	}
	if err := s.cut.visitRows(ctx, s.manifest, func(state OriginState) error {
		raw = s.appendRow(raw, state)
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
