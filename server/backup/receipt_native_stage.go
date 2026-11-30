package backup

import (
	"context"
	"errors"
	"iter"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/graphstorage"
	"github.com/anaregdesign/lantern/server/internal/prototime"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func prepareNativeReceiptGraph(ctx context.Context, source *sealedReceiptGraph, graph *graphcache.GraphCache[string, *pb.Vertex], target *graphstore.Generation, allowImplicitEndpoints bool) (*graphcache.GraphCache[string, *pb.Vertex], error) {
	rows, err := graphstorage.Rows()
	if err != nil {
		return nil, err
	}
	now := time.Now()
	if err := stageNativeReceiptRows(ctx, source, rows, target, now, allowImplicitEndpoints); err != nil {
		return nil, err
	}
	if err := graph.RestoreStagedStorage(ctx, rows, target, now); err != nil {
		return nil, err
	}
	return graph, nil
}

// The sealed native source already passed receipt envelope and cross-frame
// causal checks. Replay it into one hidden generation using one application
// time. Its derived projections are built only after all rows are verified.
func stageNativeReceiptRows(ctx context.Context, source *sealedReceiptGraph, rows *graphstore.Rows[string, *pb.Vertex], target *graphstore.Generation, now time.Time, allowImplicitEndpoints bool) error {
	nextBarrier, stopBarriers := iter.Pull2(source.Floors(ctx, graphstore.VertexBarrier))
	nextTombstone, stopTombstones := iter.Pull2(source.Floors(ctx, graphstore.VertexTombstone))
	defer stopBarriers()
	defer stopTombstones()
	barriers := archiveVertexFloorStream{next: nextBarrier}
	tombstones := archiveVertexFloorStream{next: nextTombstone}
	nextBody, stopBody := iter.Pull2(source.Body(ctx))
	defer stopBody()
	batch := target.NewBatch(ctx, 512, 4<<20)
	gen := target.ID()
	writeFloor := func(key graphstore.FloorKey[string], stamp *pb.HLCTimestamp, deadline *timestamppb.Timestamp) error {
		expiration := prototime.Expiration(deadline)
		if !cache.IsLiveAt(expiration, now) {
			return nil
		}
		ts, ok := archiveHLC(stamp)
		if !ok {
			return wholeStateArchiveError("invalid staged graph floor")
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
			err = stageNativeReceiptEdge(rows, batch, x.Edge, now, nil)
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
				if err := stageNativeReceiptEdge(rows, batch, edge, now, ensure); err != nil {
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

func stageNativeReceiptEdge(rows *graphstore.Rows[string, *pb.Vertex], batch *graphstore.GenerationBatch, edge *pb.SnapshotEdge, now time.Time, ensure func(string, string, time.Time) error) error {
	if !edge.GetNoEndpointCreation() && ensure == nil {
		return wholeStateArchiveError("native direct graph requires protected Edges")
	}
	gen := batch.ID()
	key := graphstore.EdgeKey[string]{Tail: edge.GetTail(), Head: edge.GetHead()}
	var header graphstore.Edge
	contributions := edge.GetContributions()
	liveSource := false
	for i, contribution := range contributions {
		expiration := prototime.Expiration(contribution.GetExpiration())
		ts, _ := archiveHLC(contribution.GetHlc())
		var id graphstore.SourceID
		switch len(contribution.GetContribId()) {
		case 0:
			if !cache.IsLiveAt(expiration, now) {
				return wholeStateArchiveError("staged edge Put was causally rejected")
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
		if !edge.GetNoEndpointCreation() && ensure != nil {
			if err := ensure(key.Tail, key.Head, expiration); err != nil {
				return err
			}
			// Later Sources on this Edge cannot renew an already-live endpoint.
			ensure = nil
		}
		if id.IsReset() {
			// Archive replay reclaims a lone live zero reset but still
			// creates its implicit endpoints and keeps the input Put floor.
			if contribution.GetWeight() == 0 && !hasLiveReceiptAdds(contributions[i+1:], now) {
				return nil
			}
			batch.Check(rows.DeleteFloor(batch, gen, graphstore.FloorKey[string]{Kind: graphstore.EdgeBarrier, Tail: key.Tail, Head: key.Head}))
		}
		liveSource = true
		source := graphstore.Source{HLC: ts, Weight: contribution.GetWeight(), Expiration: expiration}
		batch.Check(rows.ReplaceSource(batch, gen, key, id, nil, &source))
		if err := batch.Err(); err != nil {
			return err
		}
	}
	if !liveSource {
		// Preserve independent causal floors for buckets with no live
		// Sources. Replay does not publish their empty Edge header.
		return nil
	}
	return rows.PutEdge(batch, gen, key, header)
}

func hasLiveReceiptAdds(contributions []*pb.SnapshotEdgeContribution, now time.Time) bool {
	for _, contribution := range contributions {
		if cache.IsLiveAt(prototime.Expiration(contribution.GetExpiration()), now) {
			return true
		}
	}
	return false
}
