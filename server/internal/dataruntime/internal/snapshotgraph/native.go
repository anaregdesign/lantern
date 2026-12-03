package snapshotgraph

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"iter"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/dataruntime/internal/receiptsnapshot"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/prototime"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Native projects graph rows from a caller-owned immutable read view.
type Native struct {
	view                 *graphstore.ReadView
	rows                 *graphstore.Rows[string, *pb.Vertex]
	now                  time.Time
	format               pb.SnapshotFormat
	maxFrame             int
	namespace            string
	bounds               receiptsnapshot.CausalBounds
	requireLiveEndpoints bool
	singleEdgeFrame      bool
}

// NewNative keeps the same view and expiry sample for preflight and emission.
// The caller keeps the view alive until both walks have finished.
func NewNative(rows *graphstore.Rows[string, *pb.Vertex], view *graphstore.ReadView, sampledAt time.Time,
	format pb.SnapshotFormat, namespace string, maxFrame int, bounds receiptsnapshot.CausalBounds,
) *Native {
	return &Native{
		rows: rows, view: view, now: sampledAt, format: format, namespace: namespace, maxFrame: maxFrame, bounds: bounds,
		requireLiveEndpoints: namespace == "",
	}
}

// Walk visits each graph frame in canonical native order.
func (r *Native) Walk(ctx context.Context, send func(*pb.SnapshotResponse) error) error {
	emit := func(f *pb.SnapshotResponse) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if r.namespace != "" {
			if err := keyspace.ValidatePhysicalGraphMessage(f.ProtoReflect()); err != nil {
				return err
			}
		}
		if err := r.CheckFrameSize(f); err != nil {
			return err
		}
		if r.format == pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT {
			if err := receiptsnapshot.ValidateFrame(f); err != nil {
				return err
			}
		}
		return send(f)
	}
	gen, snap := r.view.Generation, r.view.Snapshot
	for kind := graphstore.VertexBarrier; kind <= graphstore.ContributionTombstone; kind++ {
		floors := r.rows.FloorsOfKind(ctx, snap, gen, kind)
		switch kind {
		case graphstore.VertexBarrier:
			floors = mergeSnapshotFloors(floors, r.implicitFloors(ctx, kind))
		case graphstore.EdgeBarrier:
			floors = mergeSnapshotFloors(r.rows.VerifiedEdgeBarriers(ctx, r.view.Rows(), nil), r.implicitFloors(ctx, kind))
		case graphstore.EdgeTombstone:
			floors = r.rows.VerifiedEdgeTombstones(ctx, r.view.Rows())
		}
		for row, err := range floors {
			if err != nil {
				return err
			}
			if !cache.IsLiveAt(row.Floor.Expiration, r.now) {
				continue
			}
			k, h := row.Key, prototime.EncodeHLC(row.Floor.HLC)
			if r.format == pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT {
				if _, ok := r.bounds.Parse(h); !ok {
					return errors.New("invalid Snapshot floor HLC")
				}
			}
			var f pb.SnapshotResponse
			switch kind {
			case graphstore.VertexBarrier:
				f.Entry = &pb.SnapshotResponse_VertexCausalBarrier{VertexCausalBarrier: &pb.SnapshotVertexCausalBarrier{Key: k.Key, Hlc: h}}
			case graphstore.EdgeBarrier:
				f.Entry = &pb.SnapshotResponse_EdgeCausalBarrier{EdgeCausalBarrier: &pb.SnapshotEdgeCausalBarrier{Tail: k.Tail, Head: k.Head, Hlc: h}}
			case graphstore.VertexTombstone:
				f.Entry = &pb.SnapshotResponse_VertexTombstone{VertexTombstone: &pb.SnapshotVertexTombstone{Key: k.Key, Hlc: h, Expiration: timestamppb.New(row.Floor.Expiration)}}
			case graphstore.EdgeTombstone:
				f.Entry = &pb.SnapshotResponse_EdgeTombstone{EdgeTombstone: &pb.SnapshotEdgeTombstone{Tail: k.Tail, Head: k.Head, Hlc: h, Expiration: timestamppb.New(row.Floor.Expiration)}}
			case graphstore.ContributionTombstone:
				f.Entry = &pb.SnapshotResponse_EdgeContributionTombstone{EdgeContributionTombstone: &pb.SnapshotEdgeContributionTombstone{Tail: k.Tail, Head: k.Head, ContribId: k.ContribID[:], Hlc: h, Expiration: timestamppb.New(row.Floor.Expiration)}}
			}
			if err := emit(&f); err != nil {
				return err
			}
		}
	}
	if err := r.sendVertices(ctx, emit); err != nil {
		return err
	}
	for row, err := range r.rows.Edges(ctx, snap, gen, "", "", nil, false) {
		if err != nil {
			return err
		}
		if err := r.emitEdge(ctx, row, emit); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// WalkCounted emits the same body as Walk and counts logical graph entries
// in the caller's footer. Multiple Source parts belong to one Edge.
func (r *Native) WalkCounted(ctx context.Context, footer *pb.SnapshotFooter, send func(*pb.SnapshotResponse) error) error {
	return r.Walk(ctx, func(frame *pb.SnapshotResponse) error {
		switch frame.Entry.(type) {
		case *pb.SnapshotResponse_VertexCausalBarrier:
			footer.VertexCausalBarrierCount++
		case *pb.SnapshotResponse_EdgeCausalBarrier:
			footer.EdgeCausalBarrierCount++
		case *pb.SnapshotResponse_VertexTombstone:
			footer.VertexTombstoneCount++
		case *pb.SnapshotResponse_EdgeTombstone:
			footer.EdgeTombstoneCount++
		case *pb.SnapshotResponse_EdgeContributionTombstone:
			footer.EdgeContributionTombstoneCount++
		case *pb.SnapshotResponse_Vertex:
			footer.VertexCount++
		case *pb.SnapshotResponse_Edge:
			if frame.GetEdge().GetSourcePart() <= 1 {
				footer.EdgeCount++
			}
		}
		return send(frame)
	})
}

// A durable implicit Vertex inherits its wire HLC from the separate barrier
// row on this pinned cut. Both families are ordered by the same Vertex key.
func (r *Native) sendVertices(ctx context.Context, emit func(*pb.SnapshotResponse) error) error {
	gen, snap := r.view.Generation, r.view.Snapshot
	var nextBarrier func() (graphstore.FloorEntry[string], error, bool)
	var barrier graphstore.FloorEntry[string]
	var haveBarrier bool
	if r.format == pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT {
		var stop func()
		nextBarrier, stop = iter.Pull2(r.rows.FloorsOfKind(ctx, snap, gen, graphstore.VertexBarrier))
		defer stop()
		var err error
		barrier, err, haveBarrier = nextBarrier()
		if err != nil {
			return err
		}
	}
	for row, err := range r.rows.Vertices(ctx, snap, gen, "", nil, false) {
		if err != nil {
			return err
		}
		v := row.Vertex
		if !cache.IsLiveAt(v.Expiration, r.now) {
			continue
		}
		for haveBarrier && barrier.Key.Key < row.Key {
			barrier, err, haveBarrier = nextBarrier()
			if err != nil {
				return err
			}
		}
		if haveBarrier && barrier.Key.Key == row.Key {
			if barrier.Floor.HLC.Less(v.HLC) {
				return errors.New("stored Snapshot Vertex HLC exceeds its causal barrier")
			}
			v.HLC = barrier.Floor.HLC
		}
		data := VertexValue(row.Key, v.Value, v.Expiration)
		item := &pb.SnapshotVertex{Vertex: data, Hlc: prototime.EncodeHLC(v.HLC)}
		if r.format == pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT {
			if !receiptsnapshot.ValidVertex(data) {
				return errors.New("invalid stored Snapshot Vertex")
			}
			if item.Hlc != nil {
				if _, ok := r.bounds.Parse(item.Hlc); !ok {
					return errors.New("invalid stored Snapshot Vertex HLC")
				}
			}
		}
		if err = emit(&pb.SnapshotResponse{Entry: &pb.SnapshotResponse_Vertex{Vertex: item}}); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func (r *Native) implicitFloors(ctx context.Context, kind graphstore.FloorKind) iter.Seq2[graphstore.FloorEntry[string], error] {
	return func(yield func(graphstore.FloorEntry[string], error) bool) {
		gen, snap := r.view.Generation, r.view.Snapshot
		if kind == graphstore.VertexBarrier {
			for row, err := range r.rows.Vertices(ctx, snap, gen, "", nil, false) {
				if err != nil {
					yield(graphstore.FloorEntry[string]{}, err)
					return
				}
				if cache.IsLiveAt(row.Vertex.Expiration, r.now) || row.Vertex.HLC == (hlc.Timestamp{}) {
					continue
				}
				if !yield(graphstore.FloorEntry[string]{Key: graphstore.FloorKey[string]{Kind: kind, Key: row.Key}, Floor: graphstore.Floor{HLC: row.Vertex.HLC}}, nil) {
					return
				}
			}
			return
		}
		for row, err := range r.rows.Edges(ctx, snap, gen, "", "", nil, false) {
			if err != nil {
				yield(graphstore.FloorEntry[string]{}, err)
				return
			}
			if row.Edge.HLC == (hlc.Timestamp{}) {
				continue
			}
			k := graphstore.FloorKey[string]{Kind: kind, Tail: row.Key.Tail, Head: row.Key.Head}
			if !yield(graphstore.FloorEntry[string]{Key: k, Floor: graphstore.Floor{HLC: row.Edge.HLC}}, nil) {
				return
			}
		}
	}
}

// Merge explicit expired-Put history with floors still held by committed
// Vertex/Edge rows. Both iterators use ordered physical identity keys.
func mergeSnapshotFloors(stored, derived iter.Seq2[graphstore.FloorEntry[string], error]) iter.Seq2[graphstore.FloorEntry[string], error] {
	return func(yield func(graphstore.FloorEntry[string], error) bool) {
		a, stopA := iter.Pull2(stored)
		defer stopA()
		b, stopB := iter.Pull2(derived)
		defer stopB()
		x, errA, hasA := a()
		y, errB, hasB := b()
		for hasA || hasB {
			if err := errors.Join(errA, errB); err != nil {
				yield(graphstore.FloorEntry[string]{}, err)
				return
			}
			order := cmp.Or(cmp.Compare(x.Key.Key, y.Key.Key), cmp.Compare(x.Key.Tail, y.Key.Tail), cmp.Compare(x.Key.Head, y.Key.Head))
			switch {
			case !hasB || hasA && order < 0:
				if !yield(x, nil) {
					return
				}
				x, errA, hasA = a()
			case !hasA || order > 0:
				if !yield(y, nil) {
					return
				}
				y, errB, hasB = b()
			default:
				if x.Floor.HLC.Less(y.Floor.HLC) {
					x = y
				}
				if !yield(x, nil) {
					return
				}
				x, errA, hasA = a()
				y, errB, hasB = b()
			}
		}
	}
}

// CheckFrameSize enforces the configured encoded frame limit.
func (r *Native) CheckFrameSize(frame *pb.SnapshotResponse) error {
	if proto.Size(frame) > r.maxFrame {
		return connect.NewError(connect.CodeResourceExhausted, fmt.Errorf("Snapshot frame exceeds %d bytes", r.maxFrame))
	}
	return nil
}
