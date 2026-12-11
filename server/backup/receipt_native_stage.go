package backup

import (
	"context"
	"errors"
	"iter"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/internal/graphstorage"
	"github.com/anaregdesign/lantern/server/internal/prototime"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func prepareNativeReceiptGraph(ctx context.Context, source *sealedReceiptGraph, target *graphstore.Generation, allowImplicitEndpoints bool) (time.Time, error) {
	rows, err := graphstorage.Rows()
	if err != nil {
		return time.Time{}, err
	}
	now := dataruntime.AuthoredSnapshotApplicationTime(ctx)
	if now.IsZero() {
		now = time.Now()
	}
	if source.retirement != nil && source.retirement.section.GetCount() != 0 {
		if err := graphstorage.MergeSnapshotRetiredD4(ctx, target, source.retiredD4(ctx)); err != nil {
			return time.Time{}, err
		}
	}
	return now, stageNativeReceiptRows(ctx, source, rows, target, now, allowImplicitEndpoints)
}

// The sealed native source already passed receipt envelope and cross-frame
// causal checks. Replay it into one hidden generation using one application
// time. Its derived projections are built only after all rows are verified.
func stageNativeReceiptRows(ctx context.Context, source *sealedReceiptGraph, rows *graphstore.Rows[string, *pb.Vertex], target *graphstore.Generation, now time.Time, allowImplicitEndpoints bool) error {
	var barriers, tombstones archiveVertexFloorStream
	stopBarriers := barriers.start(source.Floors(ctx, graphstore.VertexBarrier))
	stopTombstones := tombstones.start(source.Floors(ctx, graphstore.VertexTombstone))
	defer stopBarriers()
	defer stopTombstones()
	nextBody, stopBody := iter.Pull2(source.Body(ctx))
	defer stopBody()
	batch := target.NewBatch(ctx, 512, 4<<20)
	gen := target.ID()
	writeFloor := func(key graphstore.FloorKey[string], stamp *pb.HLCTimestamp, deadline *timestamppb.Timestamp) error {
		expiration := prototime.Expiration(deadline)
		ts, ok := archiveHLC(stamp)
		if !ok {
			return wholeStateArchiveError("invalid staged graph floor")
		}
		if !cache.IsLiveAt(expiration, now) {
			cell, err := rows.D4RetirementCell(key, ts)
			if err != nil {
				return err
			}
			return batch.MergeRetiredD4(cell)
		}
		return rows.PutFloor(batch, gen, key, graphstore.Floor{HLC: ts, Expiration: expiration})
	}
frames:
	for frame, err, ok := nextBody(); ok; frame, err, ok = nextBody() {
		if err != nil {
			return err
		}
		switch x := frame.GetEntry().(type) {
		case *pb.SnapshotResponse_VertexCausalBarrier:
			floor := x.VertexCausalBarrier
			err = writeFloor(graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: floor.GetKey()}, floor.GetHlc(), nil)
		case *pb.SnapshotResponse_EdgeCausalBarrier:
			floor := x.EdgeCausalBarrier
			err = writeFloor(graphstore.FloorKey[string]{Kind: graphstore.EdgeBarrier, Tail: floor.GetTail(), Head: floor.GetHead()}, floor.GetHlc(), nil)
		case *pb.SnapshotResponse_VertexTombstone:
			floor := x.VertexTombstone
			err = writeFloor(graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: floor.GetKey()}, floor.GetHlc(), floor.GetExpiration())
		case *pb.SnapshotResponse_EdgeTombstone:
			floor := x.EdgeTombstone
			err = writeFloor(graphstore.FloorKey[string]{Kind: graphstore.EdgeTombstone, Tail: floor.GetTail(), Head: floor.GetHead()}, floor.GetHlc(), floor.GetExpiration())
		case *pb.SnapshotResponse_EdgeContributionTombstone:
			floor := x.EdgeContributionTombstone
			var id graphstore.SourceID
			if len(floor.GetContribId()) != len(id.ContribID) {
				return wholeStateArchiveError("invalid staged contribution tombstone")
			}
			copy(id.ContribID[:], floor.GetContribId())
			err = writeFloor(graphstore.FloorKey[string]{
				Kind: graphstore.ContributionTombstone, Tail: floor.GetTail(), Head: floor.GetHead(), ContribID: id.ContribID,
			}, floor.GetHlc(), floor.GetExpiration())
		case *pb.SnapshotResponse_Vertex:
			item, vertex := x.Vertex, x.Vertex.GetVertex()
			key := vertex.GetKey()
			barrier, err := barriers.get(key)
			if err != nil {
				return err
			}
			tombstone, err := tombstones.get(key)
			if err != nil {
				return err
			}
			ts, _, err := receiptArchiveVertexStamp(item, barrier, tombstone)
			if err != nil {
				return err
			}
			expiration := prototime.Expiration(vertex.GetExpiration())
			if cache.IsLiveAt(expiration, now) {
				batch.Check(rows.PutVertex(batch, gen, key, graphstore.Vertex[*pb.Vertex]{Value: vertex, Expiration: expiration, HLC: ts}))
			} else if ts != (hlc.Timestamp{}) {
				batch.Check(rows.PutFloor(batch, gen, graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: key}, graphstore.Floor{HLC: ts}))
			}
		case *pb.SnapshotResponse_Edge:
			if allowImplicitEndpoints {
				if err := batch.Flush(); err != nil {
					return err
				}
				if err := stageNativeReceiptEdgeSection(ctx, rows, target, batch, now, x.Edge, nextBody); err != nil {
					return err
				}
				break frames
			}
			err = stageNativeReceiptEdge(rows, batch, x.Edge, nextBody, now, nil)
		default:
			return wholeStateArchiveError("unexpected staged graph frame")
		}
		if err != nil {
			return err
		}
		if err := batch.Err(); err != nil {
			return err
		}
	}
	if err := errors.Join(barriers.finish(), tombstones.finish()); err != nil {
		return err
	}
	batch.Check(rows.MarkIncomingEdgeIndex(batch, gen))
	batch.Check(rows.MarkSourceOrder(batch, gen))
	if err := batch.Flush(); err != nil {
		return err
	}
	return target.BuildTopologyStats(ctx)
}

// Process logical Edges on successive stable hidden cuts. Newly created
// endpoints shadow that cut until the batch is flushed. The first live
// Source's endpoint lifetime is therefore retained across Edge frames.
func stageNativeReceiptEdgeSection(
	ctx context.Context, rows *graphstore.Rows[string, *pb.Vertex], target *graphstore.Generation,
	batch *graphstore.GenerationBatch, now time.Time, edge *pb.SnapshotEdge,
	next func() (*pb.SnapshotResponse, error, bool),
) error {
	const maxFrames, maxEndpointBytes = 128, 4 << 20
	for edge != nil {
		err := target.Inspect(ctx, func(_, staged graphstore.GenerationRows) error {
			liveEndpoints := make(map[string]struct{})
			ensure := func(tail, head string, expiration time.Time) error {
				for _, key := range [...]string{tail, head} {
					if _, live := liveEndpoints[key]; live {
						continue
					}
					live, err := rows.HasVertexAt(staged, key, now)
					if err != nil {
						return err
					}
					if !live {
						if err := rows.PutVertex(batch, batch.ID(), key, graphstore.Vertex[*pb.Vertex]{Expiration: expiration}); err != nil {
							return err
						}
					}
					liveEndpoints[key] = struct{}{}
				}
				return batch.Err()
			}
			var frames, endpointBytes int
			for edge != nil {
				cost := len(edge.GetTail()) + len(edge.GetHead())
				if frames > 0 && (frames == maxFrames || cost > maxEndpointBytes-endpointBytes) {
					break
				}
				if err := stageNativeReceiptEdge(rows, batch, edge, next, now, ensure); err != nil {
					return err
				}
				frames++
				endpointBytes += cost
				frame, err, ok := next()
				if err != nil {
					return err
				}
				edge = nil
				if ok {
					edge = frame.GetEdge()
					if edge == nil {
						return wholeStateArchiveError("unexpected non-Edge frame after live Edges")
					}
				}
			}
			return batch.Flush()
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// Stage one logical Edge with a single header across all validated Source parts.
func stageNativeReceiptEdge(
	rows *graphstore.Rows[string, *pb.Vertex], batch *graphstore.GenerationBatch,
	edge *pb.SnapshotEdge, next func() (*pb.SnapshotResponse, error, bool),
	now time.Time, ensure func(string, string, time.Time) error,
) error {
	protected := edge.GetNoEndpointCreation()
	if !protected && ensure == nil {
		return wholeStateArchiveError("native direct graph requires protected Edges")
	}
	gen := batch.ID()
	key := graphstore.EdgeKey[string]{Tail: edge.GetTail(), Head: edge.GetHead()}
	floor := graphstore.FloorKey[string]{Kind: graphstore.EdgeBarrier, Tail: key.Tail, Head: key.Head}
	var header graphstore.Edge
	var zeroReset graphstore.Source
	deferReset, liveSource := false, false

	for {
		for _, contribution := range edge.GetContributions() {
			expiration := prototime.Expiration(contribution.GetExpiration())
			ts, _ := archiveHLC(contribution.GetHlc())
			var id graphstore.SourceID
			switch len(contribution.GetContribId()) {
			case 0:
				if !cache.IsLiveAt(expiration, now) {
					// The sealed input pairs a stamped reset with an equal D3
					// barrier, already staged before the Edge section. Leave it
					// in place and continue with the strictly newer Adds.
					continue
				}
				header.HLC, _ = archiveHLC(edge.GetHlc())
			case len(id.ContribID):
				copy(id.ContribID[:], contribution.GetContribId())
				if !cache.IsLiveAt(expiration, now) {
					continue
				}
			default:
				return wholeStateArchiveError("invalid staged contribution identity")
			}
			if !protected && ensure != nil {
				// The first live Source alone may create implicit endpoints.
				if err := ensure(key.Tail, key.Head, expiration); err != nil {
					return err
				}
				ensure = nil
			}
			source := graphstore.Source{HLC: ts, Weight: contribution.GetWeight(), Expiration: expiration}
			if id.IsReset() && source.Weight == 0 {
				// Keep an isolated zero reset as a floor only. A later live
				// Add can make its physical reset Source necessary.
				zeroReset, deferReset = source, true
				continue
			}
			if deferReset {
				batch.Check(rows.ReplaceSource(batch, gen, key, graphstore.SourceID{}, nil, &zeroReset))
				deferReset = false
				batch.Check(rows.DeleteFloor(batch, gen, floor))
			}
			if id.IsReset() {
				batch.Check(rows.DeleteFloor(batch, gen, floor))
			}
			liveSource = true
			batch.Check(rows.ReplaceSource(batch, gen, key, id, nil, &source))
			if err := batch.Err(); err != nil {
				return err
			}
		}
		if edge.GetSourcePart() == 0 || edge.GetLastSourcePart() {
			break
		}
		frame, err, ok := next()
		if err != nil {
			return err
		}
		if !ok || frame.GetEdge() == nil {
			return wholeStateArchiveError("incomplete staged Edge Source sequence")
		}
		edge = frame.GetEdge()
	}
	if !liveSource {
		return nil
	}
	batch.Check(rows.PutEdge(batch, gen, key, header))
	return batch.Err()
}
