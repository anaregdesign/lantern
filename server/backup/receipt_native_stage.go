package backup

import (
	"context"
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

func prepareNativeReceiptGraph(ctx context.Context, source *sealedReceiptGraph, graph *graphcache.GraphCache[string, *pb.Vertex], target *graphstore.Generation) (*graphcache.GraphCache[string, *pb.Vertex], error) {
	rows, err := graphstorage.Rows()
	if err != nil {
		return nil, err
	}
	now := time.Now()
	if err := stageNativeReceiptRows(ctx, source, rows, target, now); err != nil {
		return nil, err
	}
	if err := graph.RestoreStagedStorage(ctx, rows, target, now); err != nil {
		return nil, err
	}
	return graph, nil
}

// The sealed native source already passed receipt envelope and cross-frame
// causal checks. Protected Edge frames cannot create
// or renew endpoints. Write the same effects to one hidden generation using
// one application-time sample, then build the serving projections there.
func stageNativeReceiptRows(ctx context.Context, source *sealedReceiptGraph, rows *graphstore.Rows[string, *pb.Vertex], target *graphstore.Generation, now time.Time) error {
	next, stop := iter.Pull2(source.Floors(ctx, graphstore.VertexBarrier))
	defer stop()
	barriers := archiveVertexFloorStream{next: next}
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
	for frame, err := range source.Body(ctx) {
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
			ts, _ := archiveHLC(item.GetHlc())
			barrier, err := barriers.get(key)
			if err != nil {
				return err
			}
			if barrier != nil {
				inherited, _ := archiveHLC(barrier.GetVertexCausalBarrier().GetHlc())
				if inherited != ts {
					return wholeStateArchiveError("implicit vertex HLC differs from its barrier")
				}
				// The original stamp stays in the independent barrier row.
				ts = hlc.Timestamp{}
			}
			expiration := prototime.Expiration(vertex.GetExpiration())
			if cache.IsLiveAt(expiration, now) {
				batch.Check(rows.PutVertex(batch, gen, key, graphstore.Vertex[*pb.Vertex]{Value: vertex, Expiration: expiration, HLC: ts}))
			} else if ts != (hlc.Timestamp{}) {
				batch.Check(rows.PutFloor(batch, gen, graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: key}, graphstore.Floor{HLC: ts}))
			}
		case *pb.SnapshotResponse_Edge:
			err = stageNativeReceiptEdge(rows, batch, x.Edge, now)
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
	if err := barriers.finish(); err != nil {
		return err
	}
	batch.Check(rows.MarkIncomingEdgeIndex(batch, gen))
	batch.Check(rows.MarkSourceOrder(batch, gen))
	if err := batch.Flush(); err != nil {
		return err
	}
	return target.BuildTopologyStats(ctx)
}

func stageNativeReceiptEdge(rows *graphstore.Rows[string, *pb.Vertex], batch *graphstore.GenerationBatch, edge *pb.SnapshotEdge, now time.Time) error {
	if !edge.GetNoEndpointCreation() {
		return wholeStateArchiveError("native direct graph requires protected Edges")
	}
	gen := batch.ID()
	key := graphstore.EdgeKey[string]{Tail: edge.GetTail(), Head: edge.GetHead()}
	var header graphstore.Edge
	for _, contribution := range edge.GetContributions() {
		expiration := prototime.Expiration(contribution.GetExpiration())
		ts, _ := archiveHLC(contribution.GetHlc())
		var id graphstore.SourceID
		switch len(contribution.GetContribId()) {
		case 0:
			if !cache.IsLiveAt(expiration, now) {
				return wholeStateArchiveError("staged edge Put was causally rejected")
			}
			header.HLC, _ = archiveHLC(edge.GetHlc())
			batch.Check(rows.DeleteFloor(batch, gen, graphstore.FloorKey[string]{Kind: graphstore.EdgeBarrier, Tail: key.Tail, Head: key.Head}))
		case len(id.ContribID):
			copy(id.ContribID[:], contribution.GetContribId())
			if !cache.IsLiveAt(expiration, now) {
				continue
			}
		default:
			return wholeStateArchiveError("invalid staged contribution identity")
		}
		source := graphstore.Source{HLC: ts, Weight: contribution.GetWeight(), Expiration: expiration}
		batch.Check(rows.ReplaceSource(batch, gen, key, id, nil, &source))
		if err := batch.Err(); err != nil {
			return err
		}
	}
	return rows.PutEdge(batch, gen, key, header)
}
