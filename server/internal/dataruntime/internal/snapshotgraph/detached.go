package snapshotgraph

import (
	"context"
	"fmt"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	coregraph "github.com/anaregdesign/lantern/core/graph"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/dataruntime/internal/receiptsnapshot"
	"github.com/anaregdesign/lantern/server/internal/prototime"
	"github.com/anaregdesign/lantern/server/internal/rpcwire"
)

// DetachedCut groups data copied under a publication cut. Both
// graph-only and receipt captures clone mutable Vertex payloads before
// releasing their cuts so off-lock streaming cannot observe later writes.
type DetachedCut struct {
	NamespaceFormat string
	CutoffPerOrigin map[string]uint64
	CutoffHLC       hlc.Timestamp
	CutoffLocalSeq  uint64
	Barriers        graphcache.CausalBarrierSnapshot[string]
	Tombstones      graphcache.TombstoneSnapshot[string]
	Graph           graphcache.GraphSnapshot[string, *pb.Vertex]
}

// SendStoredDetachedReceipt materializes the archive's Graph frames from a
// caller-owned certified pin. It uses the same expiry and floor projection
// as native Snapshot, with the archive's single frame per Edge.
func SendStoredDetachedReceipt(
	ctx context.Context, cut DetachedCut, rows *graphstore.Rows[string, *pb.Vertex], view *graphstore.ReadView,
	sampledAt time.Time, retainDangling bool, bounds receiptsnapshot.CausalBounds, send func(*pb.SnapshotResponse) error,
) error {
	const format = pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT
	reader := NewNative(rows, view, sampledAt, format, cut.NamespaceFormat, receiptsnapshot.MaxFrameBytes, bounds)
	reader.requireLiveEndpoints = !retainDangling
	reader.singleEdgeFrame = true
	header := detachedHeader(cut, format)
	if err := receiptsnapshot.ValidateFrame(header); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return rpcwire.ContextError(err)
	}
	if err := send(header); err != nil {
		return err
	}
	footer := &pb.SnapshotFooter{}
	if err := reader.WalkCounted(ctx, footer, send); err != nil {
		return rpcwire.ContextError(err)
	}
	return send(&pb.SnapshotResponse{Entry: &pb.SnapshotResponse_Footer{Footer: footer}})
}

func detachedHeader(cut DetachedCut, format pb.SnapshotFormat) *pb.SnapshotResponse {
	return &pb.SnapshotResponse{Entry: &pb.SnapshotResponse_Header{Header: &pb.SnapshotHeader{
		NamespaceFormat:    cut.NamespaceFormat,
		CutoffSeqPerOrigin: cut.CutoffPerOrigin,
		CutoffHlc:          prototime.EncodeHLC(cut.CutoffHLC),
		CutoffLocalSeq:     cut.CutoffLocalSeq,
		Format:             format,
	}}}
}

// SendDetached projects a detached graph cut into graph frames. A
// RECEIPT capture uses these frames as an intermediate representation;
// PrepareReceiptSnapshotFrames adds the receipt metadata and rows before the
// public producer sends anything.
func SendDetached(ctx context.Context, cut DetachedCut, format pb.SnapshotFormat, send func(*pb.SnapshotResponse) error) error {
	barriers, tombstones, graph := cut.Barriers, cut.Tombstones, cut.Graph
	if err := send(detachedHeader(cut, format)); err != nil {
		return err
	}
	var vertexBarrierCount uint64
	for _, barrier := range barriers.Vertices {
		if err := ctx.Err(); err != nil {
			return rpcwire.ContextError(err)
		}
		entry := &pb.SnapshotResponse{
			Entry: &pb.SnapshotResponse_VertexCausalBarrier{
				VertexCausalBarrier: &pb.SnapshotVertexCausalBarrier{
					Key: barrier.Key,
					Hlc: prototime.EncodeHLC(barrier.HLC),
				},
			},
		}
		if err := send(entry); err != nil {
			return err
		}
		vertexBarrierCount++
	}

	var edgeBarrierCount uint64
	for _, barrier := range barriers.Edges {
		if err := ctx.Err(); err != nil {
			return rpcwire.ContextError(err)
		}
		entry := &pb.SnapshotResponse{
			Entry: &pb.SnapshotResponse_EdgeCausalBarrier{
				EdgeCausalBarrier: &pb.SnapshotEdgeCausalBarrier{
					Tail: barrier.Tail,
					Head: barrier.Head,
					Hlc:  prototime.EncodeHLC(barrier.HLC),
				},
			},
		}
		if err := send(entry); err != nil {
			return err
		}
		edgeBarrierCount++
	}

	var vertexTombstoneCount uint64
	for _, tombstone := range tombstones.Vertices {
		if err := ctx.Err(); err != nil {
			return rpcwire.ContextError(err)
		}
		if err := send(&pb.SnapshotResponse{Entry: &pb.SnapshotResponse_VertexTombstone{
			VertexTombstone: &pb.SnapshotVertexTombstone{
				Key: tombstone.Key, Hlc: prototime.EncodeHLC(tombstone.HLC),
				Expiration: timestamppb.New(tombstone.Expiration),
			},
		}}); err != nil {
			return err
		}
		vertexTombstoneCount++
	}
	var edgeTombstoneCount uint64
	for _, tombstone := range tombstones.Edges {
		if err := ctx.Err(); err != nil {
			return rpcwire.ContextError(err)
		}
		if err := send(&pb.SnapshotResponse{Entry: &pb.SnapshotResponse_EdgeTombstone{
			EdgeTombstone: &pb.SnapshotEdgeTombstone{
				Tail: tombstone.Tail, Head: tombstone.Head,
				Hlc: prototime.EncodeHLC(tombstone.HLC), Expiration: timestamppb.New(tombstone.Expiration),
			},
		}}); err != nil {
			return err
		}
		edgeTombstoneCount++
	}
	var edgeContributionTombstoneCount uint64
	for _, tombstone := range tombstones.EdgeContributions {
		if err := ctx.Err(); err != nil {
			return rpcwire.ContextError(err)
		}
		if tombstone.ContribID.IsZero() {
			return fmt.Errorf("snapshot: edge contribution tombstone has a zero ContribID")
		}
		if err := send(&pb.SnapshotResponse{Entry: &pb.SnapshotResponse_EdgeContributionTombstone{
			EdgeContributionTombstone: &pb.SnapshotEdgeContributionTombstone{
				Tail: tombstone.Tail, Head: tombstone.Head,
				ContribId:  tombstone.ContribID.Bytes(),
				Hlc:        prototime.EncodeHLC(tombstone.HLC),
				Expiration: timestamppb.New(tombstone.Expiration),
			},
		}}); err != nil {
			return err
		}
		edgeContributionTombstoneCount++
	}

	var vertexCount uint64
	vertices := graph.Vertices
	for _, v := range vertices {
		if err := ctx.Err(); err != nil {
			return rpcwire.ContextError(err)
		}
		entry := &pb.SnapshotResponse{
			Entry: &pb.SnapshotResponse_Vertex{
				Vertex: &pb.SnapshotVertex{
					Vertex: VertexValue(v.Key, v.Value, v.Expiration),
					Hlc:    prototime.EncodeHLC(v.HLC),
				},
			},
		}
		if err := send(entry); err != nil {
			return err
		}
		vertexCount++
	}

	var edgeCount uint64
	edges := graph.Edges
	for _, e := range edges {
		if err := ctx.Err(); err != nil {
			return rpcwire.ContextError(err)
		}
		entry, err := snapshotEdgeFrame(e, format, cut.NamespaceFormat)
		if err != nil {
			return err
		}
		if err := send(entry); err != nil {
			return err
		}
		edgeCount++
	}

	footer := &pb.SnapshotResponse{
		Entry: &pb.SnapshotResponse_Footer{
			Footer: &pb.SnapshotFooter{
				VertexCount:                    vertexCount,
				EdgeCount:                      edgeCount,
				VertexCausalBarrierCount:       vertexBarrierCount,
				EdgeCausalBarrierCount:         edgeBarrierCount,
				VertexTombstoneCount:           vertexTombstoneCount,
				EdgeTombstoneCount:             edgeTombstoneCount,
				EdgeContributionTombstoneCount: edgeContributionTombstoneCount,
			},
		},
	}
	return send(footer)
}

func snapshotEdgeFrame(e graphcache.SnapshotEdge[string], format pb.SnapshotFormat, namespace string) (*pb.SnapshotResponse, error) {
	if len(e.Contributions) == 0 {
		return nil, fmt.Errorf("snapshot: live edge %q->%q has no contributions", e.Tail, e.Head)
	}
	contribs := make([]*pb.SnapshotEdgeContribution, 0, len(e.Contributions))
	var aggregate *pb.SnapshotEdgeDerivedAggregate
	for _, c := range e.Contributions {
		if c.DerivedAggregate {
			if format != pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1 ||
				aggregate != nil || !c.ContribID.IsZero() ||
				c.HLC != (hlc.Timestamp{}) || e.HLC != (hlc.Timestamp{}) ||
				coregraph.IsFiniteEdgeSourceWeight(c.Weight) {
				return nil, fmt.Errorf("snapshot: invalid derived aggregate on edge %q->%q", e.Tail, e.Head)
			}
			aggregate = &pb.SnapshotEdgeDerivedAggregate{Weight: c.Weight}
			if !c.Expiration.IsZero() {
				aggregate.Expiration = timestamppb.New(c.Expiration)
			}
			continue
		}
		if !coregraph.IsFiniteEdgeSourceWeight(c.Weight) {
			return nil, fmt.Errorf("snapshot: non-finite source contribution on edge %q->%q", e.Tail, e.Head)
		}
		contribution := &pb.SnapshotEdgeContribution{
			Weight:    c.Weight,
			ContribId: c.ContribID.Bytes(),
			Hlc:       prototime.EncodeHLC(c.HLC),
		}
		if !c.Expiration.IsZero() {
			contribution.Expiration = timestamppb.New(c.Expiration)
		}
		contribs = append(contribs, contribution)
	}
	if aggregate != nil {
		for _, add := range contribs {
			if len(add.GetContribId()) == 0 || add.GetHlc() == nil {
				return nil, fmt.Errorf("snapshot: derived aggregate on edge %q->%q has an unidentified Add", e.Tail, e.Head)
			}
		}
		aggregate.Adds = contribs
		contribs = nil
	}
	entry := &pb.SnapshotResponse{
		Entry: &pb.SnapshotResponse_Edge{
			Edge: &pb.SnapshotEdge{
				NoEndpointCreation: namespace != "",
				Tail:               e.Tail,
				Head:               e.Head,
				Hlc:                prototime.EncodeHLC(e.HLC),
				Contributions:      contribs,
				DerivedAggregate:   aggregate,
			},
		},
	}
	return entry, nil
}

// VertexValue makes an implicit endpoint self-describing on both the
// public backup and private replication streams. An explicit protobuf already
// carries the validated row identity and expiration.
func VertexValue(key string, value *pb.Vertex, expiration time.Time) *pb.Vertex {
	if value != nil {
		return value
	}
	vertex := &pb.Vertex{Key: key, Value: &pb.Vertex_Nil{Nil: true}}
	if !expiration.IsZero() {
		vertex.Expiration = timestamppb.New(expiration)
	}
	return vertex
}
