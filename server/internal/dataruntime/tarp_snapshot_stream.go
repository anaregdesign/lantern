package dataruntime

import (
	"cmp"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"iter"
	"maps"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/dataruntime/internal/receiptsnapshot"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// A Snapshot sends application rows from one immutable generation. The
// publication gate is held only while pinning and registering the tail.
type tarpSnapshotReader struct {
	view      *graphstore.ReadView
	rows      *graphstore.Rows[string, *pb.Vertex]
	now       time.Time
	format    pb.SnapshotFormat
	maxFrame  int
	namespace string
	bounds    receiptsnapshot.CausalBounds
}

func (s *Replication) streamTarpSnapshot(ctx context.Context, format pb.SnapshotFormat, requestedFrameBytes uint32, reserve func(uint64, map[string]uint64, <-chan struct{}) error, stream Sender[pb.SnapshotResponse]) error {
	owner, ok := s.origins.(*Executor)
	if !ok || owner.runtime != s.runtime {
		return errors.New("Tarp Snapshot requires its serving publication owner")
	}
	rows, err := diskRows()
	if err != nil {
		return err
	}
	maxFrame := 16 << 20
	if s.frames != nil && s.frames.maxBytes > 0 {
		maxFrame = s.frames.maxBytes
	}
	if format == pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT {
		maxFrame = min(maxFrame, receiptsnapshot.MaxFrameBytes)
	}
	if requestedFrameBytes > 0 {
		maxFrame = int(min(uint64(maxFrame), uint64(requestedFrameBytes)))
	}
	reader := tarpSnapshotReader{rows: rows, format: format, namespace: s.namespaceFormat, maxFrame: maxFrame}
	defer func() {
		if reader.view != nil {
			_ = reader.view.Close()
		}
	}()
	var origins []OriginState
	var header pb.SnapshotHeader
	header.Format = format
	header.NamespaceFormat = s.namespaceFormat
	err = owner.withExclusiveCommittedView(func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		view, err := s.runtime.tarp.db.Read()
		if err != nil {
			return err
		}
		reader.view = view
		reader.now = time.Now()
		durable, err := s.runtime.tarp.readCut(view.Snapshot, view.Generation)
		if err != nil {
			return err
		}
		local, _ := s.log.LastSeq()
		if local != durable.last {
			return errors.New("Snapshot relay position differs from its committed cut")
		}
		header.CutoffLocalSeq = local
		origins = s.origins.OriginStates()
		header.CutoffSeqPerOrigin = make(map[string]uint64, len(origins))
		for _, o := range origins {
			header.CutoffSeqPerOrigin[hex.EncodeToString(o.Origin[:])] = o.LastSeq
		}
		if durable.receipts {
			ledger, err := readTarpReceiptCut(view.Snapshot, view.Generation)
			if err != nil {
				return err
			}
			if err = s.clock.RestoreFloor(hlc.Timestamp{WallNs: ledger.highWater * int64(time.Millisecond), NodeID: s.clock.NodeID()}); err != nil {
				return err
			}
		}
		ts := s.clock.Now()
		header.CutoffHlc = hlcToProto(ts)
		if reserve != nil {
			return reserve(local, maps.Clone(header.CutoffSeqPerOrigin), owner.publicationFaultCh)
		}
		return nil
	})
	if err != nil {
		return err
	}
	footer := &pb.SnapshotFooter{}
	hdr := &pb.SnapshotResponse{Entry: &pb.SnapshotResponse_Header{Header: &header}}
	end := &pb.SnapshotResponse{Entry: &pb.SnapshotResponse_Footer{Footer: footer}}
	var ledger *tarpReceiptTable
	if format == pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT {
		ledger, err = openTarpReceiptTable(ctx, reader.view.Generation, reader.view.Snapshot, s.receiptSnapshotPolicy)
		if err != nil {
			return err
		}
		if err = ledger.prepareFrames(ctx, &header, footer, origins); err != nil {
			return err
		}
		cutoff := hlcFromProto(header.CutoffHlc)
		originLast, err := validateReceiptSnapshotOrigins(&header, origins, cutoff)
		if err != nil {
			return err
		}
		reader.bounds = receiptsnapshot.NewCausalBounds(cutoff, originLast)
		// Fail before the header on invalid stored graph rows. The second
		// pass walks exactly the same immutable rows and expiry sample.
		if err = reader.body(ctx, func(*pb.SnapshotResponse) error { return nil }); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	send := func(frame *pb.SnapshotResponse) error {
		if err := reader.checkFrameSize(frame); err != nil {
			return err
		}
		return stream.Send(frame)
	}
	if err := send(hdr); err != nil {
		return err
	}
	if ledger != nil {
		_, err = ledger.scan(ctx, func(_ mutationreceipt.Epoch, rec mutationreceipt.Receipt) error {
			f, err := ledger.frame(rec)
			if err != nil {
				return err
			}
			return send(f)
		})
		if err != nil {
			return err
		}
	}
	err = reader.body(ctx, func(frame *pb.SnapshotResponse) error {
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
		return stream.Send(frame)
	})
	if err != nil {
		return err
	}
	return send(end)
}

func (r *tarpSnapshotReader) body(ctx context.Context, send func(*pb.SnapshotResponse) error) error {
	emit := func(f *pb.SnapshotResponse) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if r.namespace != "" {
			if err := validatePhysicalDataIdentities(f.ProtoReflect()); err != nil {
				return err
			}
		}
		if err := r.checkFrameSize(f); err != nil {
			return err
		}
		if r.format == pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT {
			if err := ValidateReceiptSnapshotFrame(f); err != nil {
				return err
			}
		}
		return send(f)
	}
	gen, snap := r.view.Generation, r.view.Snapshot
	for kind := graphstore.VertexBarrier; kind <= graphstore.ContributionTombstone; kind++ {
		floors := r.rows.FloorsOfKind(ctx, snap, gen, kind)
		if kind == graphstore.VertexBarrier || kind == graphstore.EdgeBarrier {
			floors = mergeSnapshotFloors(floors, r.implicitFloors(ctx, kind))
		}
		for row, err := range floors {
			if err != nil {
				return err
			}
			if !cache.IsLiveAt(row.Floor.Expiration, r.now) {
				continue
			}
			k, h := row.Key, hlcToProto(row.Floor.HLC)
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

// A durable implicit Vertex inherits its wire HLC from the separate barrier
// row on this pinned cut. Both families are ordered by the same Vertex key.
func (r *tarpSnapshotReader) sendVertices(ctx context.Context, emit func(*pb.SnapshotResponse) error) error {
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
		data := snapshotVertexValue(row.Key, v.Value, v.Expiration)
		item := &pb.SnapshotVertex{Vertex: data, Hlc: hlcToProto(v.HLC)}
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

func (r *tarpSnapshotReader) implicitFloors(ctx context.Context, kind graphstore.FloorKind) iter.Seq2[graphstore.FloorEntry[string], error] {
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

func (r *tarpSnapshotReader) checkFrameSize(frame *pb.SnapshotResponse) error {
	if proto.Size(frame) > r.maxFrame {
		return connect.NewError(connect.CodeResourceExhausted, fmt.Errorf("Snapshot frame exceeds %d bytes", r.maxFrame))
	}
	return nil
}
