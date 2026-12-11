package dataruntime

import (
	"context"
	"crypto/sha256"
	"iter"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/graphstorage"
	"github.com/anaregdesign/lantern/server/internal/snapshotretirement"
)

const retirementBucketsPerFamily = 1 << 16

// The producer can hold three dense arrays during fold and emission. Each
// HLC occupies at most 40 bytes including alignment on supported targets.
const snapshotRetiredD4Workspace = 3 * retirementBucketsPerFamily * 40

type snapshotRetiredD4 struct {
	families [3][]hlc.Timestamp
}

// A replacement can omit a local timed primary entirely. Preserve its
// exact D4 stamp unless the same or a higher stamp remains on the selected
// candidate. The iterator borrows one predecessor cut across bounded pages.
func preserveSnapshotPredecessorD4(ctx context.Context, target *graphstore.Generation) error {
	rows, err := graphstorage.Rows()
	if err != nil {
		return err
	}
	return target.MergeRetiredD4(ctx, func(yield func(graphstore.RetiredD4Cell, error) bool) {
		stopped := false
		err := target.InspectBase(ctx, func(active *graphstore.ReadView, staged graphstore.GenerationRows) error {
			prior, candidate := rows.Recovery(active.Rows()), rows.Recovery(staged)
			for family := graphstore.VertexTombstone; family <= graphstore.ContributionTombstone; family++ {
				for row, err := range prior.FloorsOfKind(ctx, family) {
					if err != nil {
						return err
					}
					floor, found, err := candidate.GetFloor(row.Key)
					if err != nil {
						return err
					}
					if found && !floor.HLC.Less(row.Floor.HLC) {
						continue
					}
					cell, err := rows.D4RetirementCell(row.Key, row.Floor.HLC)
					if err != nil {
						return err
					}
					if !yield(cell, nil) {
						stopped = true
						return nil
					}
				}
			}
			return nil
		})
		if err != nil && !stopped {
			yield(graphstore.RetiredD4Cell{}, err)
		}
	})
}

// The same read pin owns previously selected retirement cells and timed rows
// omitted by the native Snapshot's normalization at sampledAt.
func collectSnapshotRetiredD4(ctx context.Context, rows *graphstore.Rows[string, *pb.Vertex],
	view *graphstore.ReadView, sampledAt time.Time,
) (*snapshotRetiredD4, error) {
	retired := new(snapshotRetiredD4)
	cut := view.Rows()
	for cell, err := range cut.RetiredD4Cells(ctx) {
		if err != nil {
			return nil, err
		}
		retired.add(cell)
	}
	for family := graphstore.VertexTombstone; family <= graphstore.ContributionTombstone; family++ {
		for floor, err := range rows.Recovery(cut).FloorsOfKind(ctx, family) {
			if err != nil {
				return nil, err
			}
			if floor.Floor.Expiration.After(sampledAt) {
				continue
			}
			cell, err := rows.D4RetirementCell(floor.Key, floor.Floor.HLC)
			if err != nil {
				return nil, err
			}
			retired.add(cell)
		}
	}
	return retired, ctx.Err()
}

func (s *snapshotRetiredD4) add(cell graphstore.RetiredD4Cell) {
	family := &s.families[cell.Family-graphstore.VertexTombstone]
	if *family == nil {
		*family = make([]hlc.Timestamp, retirementBucketsPerFamily)
	}
	slot := &(*family)[cell.Bucket]
	if slot.Less(cell.HLC) {
		*slot = cell.HLC
	}
}

func (s *snapshotRetiredD4) rows(ctx context.Context) iter.Seq2[graphstore.RetiredD4Cell, error] {
	return func(yield func(graphstore.RetiredD4Cell, error) bool) {
		for i, family := range s.families {
			for bucket, stamp := range family {
				if err := ctx.Err(); err != nil {
					yield(graphstore.RetiredD4Cell{}, err)
					return
				}
				if stamp != (hlc.Timestamp{}) && !yield(graphstore.RetiredD4Cell{
					Family: graphstore.VertexTombstone + graphstore.FloorKind(i), Bucket: uint16(bucket), HLC: stamp,
				}, nil) {
					return
				}
			}
		}
	}
}

func (s *snapshotRetiredD4) describe(ctx context.Context, cutoff hlc.Timestamp) (*pb.SnapshotRetiredD4Section, error) {
	digest := sha256.New()
	var count uint64
	var scratch [graphstore.RetiredD4CellSize]byte
	for cell, err := range s.rows(ctx) {
		if err != nil {
			return nil, err
		}
		if cutoff.Less(cell.HLC) {
			return nil, snapshotretirement.ErrInvalid
		}
		raw, err := cell.AppendBinary(scratch[:0])
		if err != nil {
			return nil, err
		}
		_, _ = digest.Write(raw)
		count++
	}
	return &pb.SnapshotRetiredD4Section{Count: count, Sha256: digest.Sum(nil)}, nil
}

func (s *snapshotRetiredD4) send(ctx context.Context, maxFrame int, send func(*pb.SnapshotResponse) error) error {
	const record = graphstore.RetiredD4CellSize
	limit := (min(maxFrame-32, snapshotretirement.MaxChunkBytes) / record) * record
	if limit < record {
		return snapshotretirement.ErrInvalid
	}
	var start uint64
	raw := make([]byte, 0, limit)
	write := func() error {
		frame := &pb.SnapshotResponse{Entry: &pb.SnapshotResponse_RetiredD4Chunk{
			RetiredD4Chunk: &pb.SnapshotRetiredD4Chunk{Start: start, Rows: raw},
		}}
		if err := send(frame); err != nil {
			return err
		}
		start += uint64(len(raw) / record)
		raw = make([]byte, 0, limit)
		return nil
	}
	for cell, err := range s.rows(ctx) {
		if err != nil {
			return err
		}
		raw, err = cell.AppendBinary(raw)
		if err != nil {
			return err
		}
		if len(raw) == limit {
			if err := write(); err != nil {
				return err
			}
		}
	}
	if len(raw) != 0 {
		return write()
	}
	return ctx.Err()
}
