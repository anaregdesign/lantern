package snapshotgraph

import (
	"context"
	"fmt"
	"math"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/anaregdesign/lantern/core/cache"
	coregraph "github.com/anaregdesign/lantern/core/graph"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/dataruntime/internal/receiptsnapshot"
	"github.com/anaregdesign/lantern/server/internal/prototime"
)

const nativeEdgePartMaxBytes = 1 << 20

// emitEdge streams ordered physical Sources from one immutable cut. Source IDs
// are already ordered by Rows.Sources, including the reset before every Add.
func (r *Native) emitEdge(ctx context.Context, row graphstore.EdgeEntry[string], emit func(*pb.SnapshotResponse) error) error {
	gen, snap := r.view.Generation, r.view.Snapshot
	key := row.Key
	if r.requireLiveEndpoints {
		for _, endpoint := range [...]string{key.Tail, key.Head} {
			_, live, err := r.rows.VertexAt(r.view.Rows(), endpoint, r.now)
			if err != nil || !live {
				return err
			}
		}
	}
	floor := graphstore.FloorKey[string]{Kind: graphstore.EdgeBarrier, Tail: key.Tail, Head: key.Head}
	barrier, ok, err := r.rows.GetFloor(snap, gen, floor)
	if err != nil {
		return err
	}
	putFloor := row.Edge.HLC
	if ok && putFloor.Less(barrier.HLC) {
		putFloor = barrier.HLC
	}
	receipt := r.format == pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT
	var tomb hlc.Timestamp
	if receipt {
		floor.Kind = graphstore.EdgeTombstone
		marker, found, err := r.rows.GetFloor(snap, gen, floor)
		if err != nil {
			return err
		}
		if found && cache.IsLiveAt(marker.Expiration, r.now) {
			tomb = marker.HLC
		}
	}
	parts := nativeEdgeParts{
		tail: key.Tail, head: key.Head, hlc: prototime.EncodeHLC(putFloor),
		protected: r.namespace != "", singleFrame: r.singleEdgeFrame,
		emit: func(frame *pb.SnapshotResponse) error {
			if receipt {
				if err := receiptsnapshot.ValidateCanonicalEdge(frame.GetEdge(), tomb, r.bounds); err != nil {
					return err
				}
			}
			return emit(frame)
		},
	}
	parts.open()
	parts.limit = r.maxFrame
	if !r.singleEdgeFrame {
		parts.limit = min(r.maxFrame, max(nativeEdgePartMaxBytes, parts.sizeWith(128)))
	}
	for entry, err := range r.rows.Sources(ctx, snap, gen, key) {
		if err != nil {
			return err
		}
		if entry.ID.Ordinal > row.Edge.LastOrdinal {
			return graphstore.ErrInvalidRow
		}
		value := entry.Source
		if !cache.IsLiveAt(value.Expiration, r.now) {
			continue
		}
		var expiration *timestamppb.Timestamp
		if !value.Expiration.IsZero() {
			expiration = timestamppb.New(value.Expiration)
		}
		if value.DerivedAggregate {
			if receipt || !entry.ID.IsReset() || value.HLC != (hlc.Timestamp{}) ||
				putFloor != (hlc.Timestamp{}) || coregraph.IsFiniteEdgeSourceWeight(value.Weight) || parts.count != 0 || parts.part != 0 {
				return fmt.Errorf("Snapshot contains an invalid derived aggregate on %q -> %q", key.Tail, key.Head)
			}
			parts.frame.DerivedAggregate = &pb.SnapshotEdgeDerivedAggregate{Weight: value.Weight, Expiration: expiration}
			parts.derivedBytes = proto.Size(parts.frame.DerivedAggregate)
			parts.count++
			continue
		}
		if !coregraph.IsFiniteEdgeSourceWeight(value.Weight) {
			return fmt.Errorf("Snapshot contains a non-finite Source on %q -> %q", key.Tail, key.Head)
		}
		if receipt && !entry.ID.IsReset() {
			floor.Kind, floor.ContribID = graphstore.ContributionTombstone, entry.ID.ContribID
			marker, found, err := r.rows.GetFloor(snap, gen, floor)
			if err != nil {
				return err
			}
			if found && cache.IsLiveAt(marker.Expiration, r.now) {
				return fmt.Errorf("Snapshot contains a deleted contribution on %q -> %q", key.Tail, key.Head)
			}
		}
		contribution := &pb.SnapshotEdgeContribution{
			Weight: value.Weight, Expiration: expiration, Hlc: prototime.EncodeHLC(value.HLC),
			ContribId: graphcache.ContribID(entry.ID.ContribID).Bytes(),
		}
		if err := parts.add(contribution); err != nil {
			return err
		}
	}
	if parts.count == 0 {
		return nil
	}
	return parts.send(parts.part != 0)
}

// nativeEdgeParts retains only the encoded-size budget's worth of Sources.
// Wire-size accounting is incremental and includes protobuf envelope growth.
type nativeEdgeParts struct {
	tail, head  string
	hlc         *pb.HLCTimestamp
	protected   bool
	singleFrame bool
	limit       int
	emit        func(*pb.SnapshotResponse) error

	frame                                               *pb.SnapshotEdge
	headerBytes, contributionBytes, derivedBytes, count int
	part                                                uint32
}

func (p *nativeEdgeParts) open() {
	p.frame = &pb.SnapshotEdge{Tail: p.tail, Head: p.head, Hlc: p.hlc, NoEndpointCreation: p.protected}
	p.headerBytes = proto.Size(p.frame)
	p.contributionBytes, p.derivedBytes, p.count = 0, 0, 0
}

func (p *nativeEdgeParts) sizeWith(additionalBytes int) int {
	// Reserve a full uint32 and the end marker on every frame to keep
	// grouping independent of the final part number and of lookahead.
	const partHeaderBytes = 8
	size := p.headerBytes
	if !p.singleFrame {
		size += partHeaderBytes
	}
	if p.frame.GetDerivedAggregate() != nil {
		size += protowire.SizeTag(5) + protowire.SizeBytes(p.derivedBytes+additionalBytes)
	} else {
		size += p.contributionBytes + additionalBytes
	}
	return protowire.SizeTag(3) + protowire.SizeBytes(size)
}

func (p *nativeEdgeParts) add(source *pb.SnapshotEdgeContribution) error {
	tag := protowire.Number(4)
	if p.frame.GetDerivedAggregate() != nil {
		tag = 3
		if len(source.GetContribId()) == 0 || source.GetHlc() == nil {
			return graphstore.ErrInvalidRow
		}
	}
	size := protowire.SizeTag(tag) + protowire.SizeBytes(proto.Size(source))
	if p.sizeWith(size) > p.limit {
		if p.singleFrame {
			return connect.NewError(connect.CodeResourceExhausted, fmt.Errorf("detached snapshot Edge frame exceeds %d bytes", p.limit))
		}
		if p.count > 0 {
			if p.part == 0 {
				p.part = 1
			}
			if err := p.send(false); err != nil {
				return err
			}
			p.part++
			p.open()
		}
	}
	if aggregate := p.frame.GetDerivedAggregate(); aggregate != nil {
		aggregate.Adds = append(aggregate.Adds, source)
		p.derivedBytes += size
	} else {
		p.frame.Contributions = append(p.frame.Contributions, source)
		p.contributionBytes += size
	}
	p.count++
	return nil
}

func (p *nativeEdgeParts) send(final bool) error {
	if p.part == math.MaxUint32 && !final {
		return fmt.Errorf("Snapshot Edge Source sequence exceeds %d parts", uint32(math.MaxUint32))
	}
	p.frame.SourcePart, p.frame.LastSourcePart = p.part, final
	frame := &pb.SnapshotResponse{Entry: &pb.SnapshotResponse_Edge{Edge: p.frame}}
	if proto.Size(frame) > p.limit {
		return connect.NewError(connect.CodeResourceExhausted, fmt.Errorf("Snapshot Edge frame exceeds %d bytes", p.limit))
	}
	return p.emit(frame)
}
