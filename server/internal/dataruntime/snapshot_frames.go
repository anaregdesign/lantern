package dataruntime

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"iter"
	"math"
	"reflect"
	"sort"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/edgeweight"
	"github.com/anaregdesign/lantern/server/internal/prototime"
)

const receiptSnapshotMaxFrameBytes = 8 << 20

// replicationSnapshotCut groups data copied under a publication cut. Both
// graph-only and receipt captures clone mutable Vertex payloads before
// releasing their cuts so off-lock streaming cannot observe later writes.
type replicationSnapshotCut struct {
	namespaceFormat string
	cutoffPerOrigin map[string]uint64
	cutoffHLC       hlc.Timestamp
	cutoffLocalSeq  uint64
	barriers        graphcache.CausalBarrierSnapshot[string]
	tombstones      graphcache.TombstoneSnapshot[string]
	graph           graphcache.GraphSnapshot[string, *pb.Vertex]
}

// sendSnapshotFrames projects a detached graph cut into graph frames. A
// RECEIPT capture uses these frames as an intermediate representation;
// PrepareReceiptSnapshotFrames adds the receipt metadata and rows before the
// public producer sends anything.
func sendSnapshotFrames(ctx context.Context, cut replicationSnapshotCut, format pb.SnapshotFormat, stream Sender[pb.SnapshotResponse]) error {
	cutoffPerOrigin, cutoffHLC, cutoffLocalSeq := cut.cutoffPerOrigin, cut.cutoffHLC, cut.cutoffLocalSeq
	barriers, tombstones, graph := cut.barriers, cut.tombstones, cut.graph
	header := &pb.SnapshotResponse{
		Entry: &pb.SnapshotResponse_Header{
			Header: &pb.SnapshotHeader{
				NamespaceFormat:    cut.namespaceFormat,
				CutoffSeqPerOrigin: cutoffPerOrigin,
				CutoffHlc:          hlcToProto(cutoffHLC),
				CutoffLocalSeq:     cutoffLocalSeq,
				Format:             format,
			},
		},
	}
	if err := stream.Send(header); err != nil {
		return err
	}
	var vertexBarrierCount uint64
	for _, barrier := range barriers.Vertices {
		if err := ctx.Err(); err != nil {
			return ctxToConnect(err)
		}
		entry := &pb.SnapshotResponse{
			Entry: &pb.SnapshotResponse_VertexCausalBarrier{
				VertexCausalBarrier: &pb.SnapshotVertexCausalBarrier{
					Key: barrier.Key,
					Hlc: hlcToProto(barrier.HLC),
				},
			},
		}
		if err := stream.Send(entry); err != nil {
			return err
		}
		vertexBarrierCount++
	}

	var edgeBarrierCount uint64
	for _, barrier := range barriers.Edges {
		if err := ctx.Err(); err != nil {
			return ctxToConnect(err)
		}
		entry := &pb.SnapshotResponse{
			Entry: &pb.SnapshotResponse_EdgeCausalBarrier{
				EdgeCausalBarrier: &pb.SnapshotEdgeCausalBarrier{
					Tail: barrier.Tail,
					Head: barrier.Head,
					Hlc:  hlcToProto(barrier.HLC),
				},
			},
		}
		if err := stream.Send(entry); err != nil {
			return err
		}
		edgeBarrierCount++
	}

	var vertexTombstoneCount uint64
	for _, tombstone := range tombstones.Vertices {
		if err := ctx.Err(); err != nil {
			return ctxToConnect(err)
		}
		if err := stream.Send(&pb.SnapshotResponse{Entry: &pb.SnapshotResponse_VertexTombstone{
			VertexTombstone: &pb.SnapshotVertexTombstone{
				Key: tombstone.Key, Hlc: hlcToProto(tombstone.HLC),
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
			return ctxToConnect(err)
		}
		if err := stream.Send(&pb.SnapshotResponse{Entry: &pb.SnapshotResponse_EdgeTombstone{
			EdgeTombstone: &pb.SnapshotEdgeTombstone{
				Tail: tombstone.Tail, Head: tombstone.Head,
				Hlc: hlcToProto(tombstone.HLC), Expiration: timestamppb.New(tombstone.Expiration),
			},
		}}); err != nil {
			return err
		}
		edgeTombstoneCount++
	}
	var edgeContributionTombstoneCount uint64
	for _, tombstone := range tombstones.EdgeContributions {
		if err := ctx.Err(); err != nil {
			return ctxToConnect(err)
		}
		if tombstone.ContribID.IsZero() {
			return fmt.Errorf("snapshot: edge contribution tombstone has a zero ContribID")
		}
		if err := stream.Send(&pb.SnapshotResponse{Entry: &pb.SnapshotResponse_EdgeContributionTombstone{
			EdgeContributionTombstone: &pb.SnapshotEdgeContributionTombstone{
				Tail: tombstone.Tail, Head: tombstone.Head,
				ContribId:  contribIDBytes(tombstone.ContribID),
				Hlc:        hlcToProto(tombstone.HLC),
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
			return ctxToConnect(err)
		}
		entry := &pb.SnapshotResponse{
			Entry: &pb.SnapshotResponse_Vertex{
				Vertex: &pb.SnapshotVertex{
					Vertex: snapshotVertexValue(v.Key, v.Value, v.Expiration),
					Hlc:    hlcToProto(v.HLC),
				},
			},
		}
		if err := stream.Send(entry); err != nil {
			return err
		}
		vertexCount++
	}

	var edgeCount uint64
	edges := graph.Edges
	for _, e := range edges {
		if err := ctx.Err(); err != nil {
			return ctxToConnect(err)
		}
		entry, err := snapshotEdgeFrame(e, format, cut.namespaceFormat)
		if err != nil {
			return err
		}
		if err := stream.Send(entry); err != nil {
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
	return stream.Send(footer)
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
				edgeweight.IsFiniteSource(c.Weight) {
				return nil, fmt.Errorf("snapshot: invalid derived aggregate on edge %q->%q", e.Tail, e.Head)
			}
			aggregate = &pb.SnapshotEdgeDerivedAggregate{Weight: c.Weight}
			if !c.Expiration.IsZero() {
				aggregate.Expiration = timestamppb.New(c.Expiration)
			}
			continue
		}
		if !edgeweight.IsFiniteSource(c.Weight) {
			return nil, fmt.Errorf("snapshot: non-finite source contribution on edge %q->%q", e.Tail, e.Head)
		}
		contribution := &pb.SnapshotEdgeContribution{
			Weight:    c.Weight,
			ContribId: contribIDBytes(c.ContribID),
			Hlc:       hlcToProto(c.HLC),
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
				Hlc:                hlcToProto(e.HLC),
				Contributions:      contribs,
				DerivedAggregate:   aggregate,
			},
		},
	}
	return entry, nil
}

// PrepareReceiptSnapshotFrames converts one detached publication cut into a
// complete RECEIPT stream. It validates and owns the full frame sequence
// before the caller sends the header, so malformed source data cannot expose a
// success-shaped partial image.
func PrepareReceiptSnapshotFrames(capture ReceiptWholeStateCapture, requested mutationreceipt.Config) ([]*pb.SnapshotResponse, error) {
	if err := validateReceiptSnapshotCapture(capture, requested); err != nil {
		return nil, err
	}
	retiredConfig, _, err := retiredCatalogConfig(
		capture.Policy,
		capture.Receipts.ClockHighWaterMillis,
	)
	if err != nil {
		return nil, fmt.Errorf("receipt Snapshot has invalid retired catalog policy: %w", err)
	}

	rows := orderedReceiptSnapshotRows(capture)
	frameCapacity, err := receiptSnapshotFrameCapacity(len(capture.Graph), len(rows))
	if err != nil {
		return nil, err
	}
	frames := make([]*pb.SnapshotResponse, 0, frameCapacity)
	frames = append(frames, receiptSnapshotHeaderFrame(capture))
	for _, receipt := range rows {
		row, err := receiptSnapshotRow(receipt)
		if err != nil {
			return nil, err
		}
		frames = append(frames, &pb.SnapshotResponse{
			Entry: &pb.SnapshotResponse_Receipt{Receipt: row},
		})
	}
	graphBody := make([]*pb.SnapshotResponse, 0, len(capture.Graph)-2)
	for _, frame := range capture.Graph[1 : len(capture.Graph)-1] {
		owned := proto.Clone(frame).(*pb.SnapshotResponse)
		if edge := owned.GetEdge(); edge != nil {
			sort.Slice(edge.Contributions, func(i, j int) bool {
				return bytes.Compare(
					edge.Contributions[i].GetContribId(),
					edge.Contributions[j].GetContribId(),
				) < 0
			})
		}
		graphBody = append(graphBody, owned)
	}
	sort.Slice(graphBody, func(i, j int) bool {
		return graphFrameIdentity(graphBody[i]).compare(graphFrameIdentity(graphBody[j])) < 0
	})
	frames = append(frames, graphBody...)
	frames = append(frames, receiptSnapshotFooterFrame(capture, len(rows)))

	if err := validateReceiptSnapshotFrames(frames, requested, retiredConfig); err != nil {
		return nil, err
	}
	return frames, nil
}

func receiptSnapshotHeaderFrame(capture ReceiptWholeStateCapture) *pb.SnapshotResponse {
	frame := proto.Clone(capture.Graph[0]).(*pb.SnapshotResponse)
	metadata := &pb.SnapshotReceiptMetadata{
		ActivePolicy:         receiptSnapshotPolicy(capture.Policy, capture.Receipts.PolicyFingerprint),
		ClockHighWaterUnixMs: uint64(capture.Receipts.ClockHighWaterMillis),
		OriginCutoffs:        make([]*pb.OriginState, len(capture.Origins)),
		RetiredPolicies:      make([]*pb.ReceiptPolicy, len(capture.Retired.Epochs)),
	}
	for i, origin := range capture.Origins {
		metadata.OriginCutoffs[i] = &pb.OriginState{
			Origin:  append([]byte(nil), origin.Origin[:]...),
			LastSeq: origin.LastSeq,
			LastHlc: hlcToProto(origin.LastHLC),
		}
	}
	for i, member := range capture.Retired.Epochs {
		config := mutationreceipt.Config{
			Epoch:      member.Policy.Epoch,
			Retention:  member.Policy.Retention,
			MaxEntries: member.Policy.MaxEntries,
			MaxBytes:   member.Policy.MaxBytes,
		}
		metadata.RetiredPolicies[i] =
			receiptSnapshotPolicy(config, member.State.PolicyFingerprint)
	}
	frame.GetHeader().ReceiptMetadata = metadata
	return frame
}

func orderedReceiptSnapshotRows(capture ReceiptWholeStateCapture) []mutationreceipt.Receipt {
	rows := append([]mutationreceipt.Receipt(nil), capture.Receipts.Receipts...)
	for _, member := range capture.Retired.Epochs {
		rows = append(rows, member.State.Receipts...)
	}
	sort.Slice(rows, func(i, j int) bool {
		return bytes.Compare(rows[i].ID[:], rows[j].ID[:]) < 0
	})

	return rows
}

func receiptSnapshotFooterFrame(capture ReceiptWholeStateCapture, totalReceipts int) *pb.SnapshotResponse {
	frame := proto.Clone(capture.Graph[len(capture.Graph)-1]).(*pb.SnapshotResponse)
	footer := frame.GetFooter()
	footer.ActiveReceiptCount = uint64(len(capture.Receipts.Receipts))
	footer.RetiredEpochCount = uint64(len(capture.Retired.Epochs))
	footer.RetiredReceiptCount = uint64(totalReceipts - len(capture.Receipts.Receipts))
	footer.OriginCount = uint64(len(capture.Origins))
	return frame
}

func receiptSnapshotFrameCapacity(graphFrames, receiptRows int) (int, error) {
	if graphFrames < 0 || receiptRows < 0 ||
		graphFrames > int(^uint(0)>>1)-receiptRows {
		return 0, fmt.Errorf("receipt Snapshot frame count exceeds platform capacity")
	}
	return graphFrames + receiptRows, nil
}

func receiptSnapshotPolicy(config mutationreceipt.Config, fingerprint [32]byte) *pb.ReceiptPolicy {
	return &pb.ReceiptPolicy{
		DeploymentEpoch: append([]byte(nil), config.Epoch[:]...),
		Fingerprint:     append([]byte(nil), fingerprint[:]...),
		RetentionMs:     uint64(config.Retention / time.Millisecond),
		MaxEntries:      uint64(config.MaxEntries),
		MaxBytes:        config.MaxBytes,
	}
}

func validateReceiptSnapshotCapture(capture ReceiptWholeStateCapture, requested mutationreceipt.Config) error {
	if err := validateReceiptSnapshotLedger(capture, requested); err != nil {
		return err
	}
	if err := ValidateReceiptSnapshotGraphCapture(capture.Graph, capture.Origins); err != nil {
		return err
	}
	cutoff, _ := receiptSnapshotHLC(capture.Graph[0].GetHeader().GetCutoffHlc())
	if capture.Receipts.ClockHighWaterMillis > cutoff.WallNs/int64(time.Millisecond) {
		return fmt.Errorf("receipt Snapshot clock high-water exceeds graph cutoff: %w", mutationreceipt.ErrInvalidSnapshot)
	}
	return nil
}

func validateReceiptSnapshotLedger(capture ReceiptWholeStateCapture, requested mutationreceipt.Config) error {
	if _, err := mutationreceipt.New(requested); err != nil {
		return fmt.Errorf("receipt Snapshot has invalid requested policy: %w", err)
	}
	if capture.Policy.Epoch != requested.Epoch ||
		capture.Policy.Retention != requested.Retention ||
		capture.Policy.MaxEntries != requested.MaxEntries ||
		capture.Policy.MaxBytes != requested.MaxBytes ||
		(!requested.ClockHighWater.IsZero() &&
			requested.ClockHighWater.UnixMilli() > capture.Receipts.ClockHighWaterMillis) {
		return fmt.Errorf("receipt Snapshot capture policy differs from requested policy: %w", mutationreceipt.ErrInvalidSnapshot)
	}
	if capture.Policy.ClockHighWater.IsZero() ||
		capture.Policy.ClockHighWater.UnixMilli() != capture.Receipts.ClockHighWaterMillis {
		return fmt.Errorf("receipt Snapshot clock high-water mismatch: %w", mutationreceipt.ErrInvalidSnapshot)
	}
	active, err := mutationreceipt.NewFromSnapshot(capture.Policy, capture.Receipts)
	if err != nil {
		return fmt.Errorf("receipt Snapshot has invalid Store state: %w", err)
	}
	retiredConfig, _, err := retiredCatalogConfig(
		capture.Policy,
		capture.Receipts.ClockHighWaterMillis,
	)
	if err != nil {
		return fmt.Errorf("receipt Snapshot has invalid retired catalog policy: %w", err)
	}
	canonicalActive, err := active.Snapshot()
	if err != nil {
		return fmt.Errorf("receipt Snapshot canonicalize Store state: %w", err)
	}
	if !equalReceiptSnapshot(canonicalActive, capture.Receipts) {
		return fmt.Errorf("receipt Snapshot Store state is not lossless and canonical: %w", mutationreceipt.ErrInvalidSnapshot)
	}
	if capture.Retired.ClockHighWaterMillis != capture.Receipts.ClockHighWaterMillis {
		return fmt.Errorf("receipt Snapshot retired catalog metadata mismatch: %w", mutationreceipt.ErrInvalidRetiredCatalogSnapshot)
	}
	retired, err := mutationreceipt.NewRetiredCatalogFromSnapshot(retiredConfig, capture.Retired)
	if err != nil {
		return fmt.Errorf("receipt Snapshot has invalid retired catalog: %w", err)
	}
	canonicalRetired, err := retired.Snapshot(capture.Receipts.ClockHighWater())
	if err != nil {
		return fmt.Errorf("receipt Snapshot canonicalize retired catalog: %w", err)
	}
	if !equalRetiredCatalogSnapshot(canonicalRetired, capture.Retired) {
		return fmt.Errorf("receipt Snapshot retired catalog is not lossless and canonical: %w", mutationreceipt.ErrInvalidRetiredCatalogSnapshot)
	}
	return nil
}

func equalReceiptSnapshot(left, right mutationreceipt.Snapshot) bool {
	if len(left.Receipts) == 0 {
		left.Receipts = nil
	}
	if len(right.Receipts) == 0 {
		right.Receipts = nil
	}
	return reflect.DeepEqual(left, right)
}

func equalRetiredCatalogSnapshot(
	left,
	right mutationreceipt.RetiredCatalogSnapshot,
) bool {
	if len(left.Epochs) == 0 {
		left.Epochs = nil
	}
	if len(right.Epochs) == 0 {
		right.Epochs = nil
	}
	return reflect.DeepEqual(left, right)
}

// ValidateReceiptSnapshotGraphCapture validates the detached graph component
// shared by the receipt Snapshot and private archive producers. It rejects any
// frame sequence that a strict receiver could not install.
func ValidateReceiptSnapshotGraphCapture(frames []*pb.SnapshotResponse, origins []OriginState) error {
	if len(frames) < 2 {
		return fmt.Errorf("receipt Snapshot graph capture lacks header or footer")
	}
	var previous receiptGraphFrameIdentity
	canonical := true
	for i, frame := range frames {
		if !validReceiptSnapshotFrameOneofs(frame) {
			return fmt.Errorf("receipt Snapshot graph frame has a nil or unknown oneof")
		}
		if proto.Size(frame) > receiptSnapshotMaxFrameBytes {
			return fmt.Errorf("receipt Snapshot graph frame is nil or exceeds %d bytes", receiptSnapshotMaxFrameBytes)
		}
		if err := rejectProtoUnknownFields(frame.ProtoReflect()); err != nil {
			return fmt.Errorf("receipt Snapshot graph frame %v", err)
		}
		if canonical && i > 0 && i < len(frames)-1 {
			identity := graphFrameIdentity(frame)
			canonical = identity.rank > 0 && previous.compare(identity) < 0
			previous = identity
			if edge := frame.GetEdge(); canonical && edge != nil {
				adds := edge.GetContributions()
				for j := 1; j < len(adds); j++ {
					if bytes.Compare(adds[j-1].GetContribId(), adds[j].GetContribId()) >= 0 {
						canonical = false
						break
					}
				}
			}
		}
	}
	if frames[0].GetHeader() == nil || frames[len(frames)-1].GetFooter() == nil {
		return fmt.Errorf("receipt Snapshot graph capture lacks header or footer")
	}
	header := frames[0].GetHeader()
	if err := ValidateDataSnapshotNamespace(frames, header.GetNamespaceFormat()); err != nil {
		return err
	}
	footer := frames[len(frames)-1].GetFooter()
	if header.GetFormat() != pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT ||
		header.GetReceiptMetadata() != nil ||
		footer.GetActiveReceiptCount() != 0 || footer.GetRetiredEpochCount() != 0 ||
		footer.GetRetiredReceiptCount() != 0 || footer.GetOriginCount() != 0 {
		return fmt.Errorf("receipt Snapshot graph capture has invalid receipt framing")
	}
	cutoff, ok := receiptSnapshotHLC(header.GetCutoffHlc())
	if !ok {
		return fmt.Errorf("receipt Snapshot graph capture has invalid cutoff HLC")
	}
	originLast, err := validateReceiptSnapshotOrigins(header, origins, cutoff)
	if err != nil {
		return err
	}
	return validateReceiptSnapshotGraphBody(
		context.Background(),
		frames[1:len(frames)-1],
		footer,
		receiptSnapshotCausalBounds{cutoff: cutoff, originLast: originLast},
		header.GetNamespaceFormat(), canonical,
	)
}

type receiptSnapshotEdgeKey struct{ tail, head string }

type receiptSnapshotCausalBounds struct {
	cutoff     hlc.Timestamp
	originLast map[hlc.NodeID]hlc.Timestamp
}

func (b receiptSnapshotCausalBounds) parse(stamp *pb.HLCTimestamp) (hlc.Timestamp, bool) {
	value, ok := receiptSnapshotHLC(stamp)
	if !ok || b.cutoff.Less(value) {
		return hlc.Timestamp{}, false
	}
	last, ok := b.originLast[value.NodeID]
	if !ok || last.Less(value) {
		return hlc.Timestamp{}, false
	}
	return value, true
}

func validateReceiptSnapshotGraphBody(
	ctx context.Context,
	frames []*pb.SnapshotResponse,
	footer *pb.SnapshotFooter,
	bounds receiptSnapshotCausalBounds,
	namespace string,
	requireCanonical bool,
) error {
	return validateReceiptSnapshotGraphRecords(ctx, frames, nil, footer, bounds, namespace, requireCanonical)
}

func validateReceiptSnapshotGraphRecords(
	ctx context.Context,
	frames []*pb.SnapshotResponse,
	source ReceiptBaselineGraphSource,
	footer *pb.SnapshotFooter,
	bounds receiptSnapshotCausalBounds,
	namespace string,
	requireCanonical bool,
) error {
	requireEdgeOnly := namespace != ""
	var counts [7]uint64
	var previous receiptGraphFrameIdentity
	var vertexBarriers map[string]hlc.Timestamp
	var edgeBarriers map[receiptSnapshotEdgeKey]hlc.Timestamp
	var vertexTombstones map[string]struct{}
	var edgeTombstones map[receiptSnapshotEdgeKey]hlc.Timestamp
	var vertexBarrierForTombstone, vertexBarrierForVertex receiptOrderedSnapshotFloor
	var edgeBarrierForTombstone, edgeBarrierForEdge receiptOrderedSnapshotFloor
	var vertexTombstoneForVertex, edgeTombstoneForEdge receiptOrderedSnapshotFloor
	var contributionTombstones receiptContributionTombstones
	body := func(yield func(*pb.SnapshotResponse, error) bool) {
		for _, frame := range frames {
			if !yield(frame, nil) {
				return
			}
		}
	}
	if source != nil {
		body = source.Body(ctx)
		for _, binding := range []struct {
			kind  graphstore.FloorKind
			floor *receiptOrderedSnapshotFloor
		}{
			{graphstore.VertexBarrier, &vertexBarrierForTombstone},
			{graphstore.VertexBarrier, &vertexBarrierForVertex},
			{graphstore.EdgeBarrier, &edgeBarrierForTombstone},
			{graphstore.EdgeBarrier, &edgeBarrierForEdge},
			{graphstore.VertexTombstone, &vertexTombstoneForVertex},
			{graphstore.EdgeTombstone, &edgeTombstoneForEdge},
			{graphstore.ContributionTombstone, &contributionTombstones.ordered},
		} {
			next, stop := iter.Pull2(source.Floors(ctx, binding.kind))
			defer stop()
			binding.floor.next = next
		}
	}
	if !requireCanonical {
		vertexBarriers = make(map[string]hlc.Timestamp)
		edgeBarriers = make(map[receiptSnapshotEdgeKey]hlc.Timestamp)
		vertexTombstones = make(map[string]struct{})
		edgeTombstones = make(map[receiptSnapshotEdgeKey]hlc.Timestamp)
		contributionTombstones.unordered = make(map[graphcache.EdgeContributionKey[string]]struct{})
	}
	// Canonical order detects duplicates. A sealed logical source can test
	// Vertex membership directly while legacy frame slices use their set.
	var vertices map[string]struct{}
	if source == nil && (!requireCanonical || !requireEdgeOnly) {
		vertices = make(map[string]struct{})
	}
	containsVertex := func(key string) (bool, error) {
		if source != nil {
			return source.ContainsVertex(ctx, key)
		}
		_, found := vertices[key]
		return found, nil
	}
	var edges map[receiptSnapshotEdgeKey]struct{}
	if !requireCanonical {
		edges = make(map[receiptSnapshotEdgeKey]struct{})
	}
	i := -1
	for frame, err := range body {
		i++
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if frame == nil {
			return fmt.Errorf("nil graph frame")
		}
		if source != nil && requireEdgeOnly {
			if err := validatePhysicalDataIdentities(frame.ProtoReflect()); err != nil {
				return err
			}
		}
		identity := graphFrameIdentity(frame)
		rank := identity.rank
		if rank == 0 || rank < previous.rank {
			return fmt.Errorf("receipt Snapshot graph frames are malformed or reordered")
		}
		if requireCanonical && rank == previous.rank && previous.compare(identity) >= 0 {
			return fmt.Errorf("receipt Snapshot graph frames are not in strict canonical order")
		}
		previous = identity
		switch entry := frame.GetEntry().(type) {
		case *pb.SnapshotResponse_VertexCausalBarrier:
			barrier := entry.VertexCausalBarrier
			stamp, ok := bounds.parse(barrier.GetHlc())
			if barrier == nil || barrier.GetKey() == "" || !ok {
				return fmt.Errorf("invalid vertex causal barrier")
			}
			if requireCanonical {
				if source == nil {
					vertexBarrierForTombstone.frames = frames[i-int(counts[rank-1]) : i+1]
				}
				vertexBarrierForVertex.frames = vertexBarrierForTombstone.frames
			} else {
				if _, exists := vertexBarriers[barrier.GetKey()]; exists {
					return fmt.Errorf("duplicate vertex causal barrier")
				}
				vertexBarriers[barrier.GetKey()] = stamp
			}
		case *pb.SnapshotResponse_EdgeCausalBarrier:
			barrier := entry.EdgeCausalBarrier
			stamp, ok := bounds.parse(barrier.GetHlc())
			if barrier == nil || barrier.GetTail() == "" || barrier.GetHead() == "" ||
				!ok {
				return fmt.Errorf("invalid edge causal barrier")
			}
			key := receiptSnapshotEdgeKey{barrier.GetTail(), barrier.GetHead()}
			if requireCanonical {
				if source == nil {
					edgeBarrierForTombstone.frames = frames[i-int(counts[rank-1]) : i+1]
				}
				edgeBarrierForEdge.frames = edgeBarrierForTombstone.frames
			} else {
				if _, exists := edgeBarriers[key]; exists {
					return fmt.Errorf("duplicate edge causal barrier")
				}
				edgeBarriers[key] = stamp
			}
		case *pb.SnapshotResponse_VertexTombstone:
			marker := entry.VertexTombstone
			_, ok := bounds.parse(marker.GetHlc())
			if marker == nil || marker.GetKey() == "" || !ok ||
				!validReceiptSnapshotTombstoneExpiration(marker.GetExpiration()) {
				return fmt.Errorf("invalid vertex tombstone")
			}
			if requireCanonical {
				if vertexBarrierForTombstone.find(receiptGraphFrameIdentity{rank: receiptVertexBarrierRank, first: marker.GetKey()}) != nil {
					return fmt.Errorf("vertex causal barrier and tombstone overlap")
				}
				if source == nil {
					vertexTombstoneForVertex.frames = frames[i-int(counts[rank-1]) : i+1]
				}
			} else {
				if _, exists := vertexTombstones[marker.GetKey()]; exists {
					return fmt.Errorf("duplicate vertex tombstone")
				}
				if _, exists := vertexBarriers[marker.GetKey()]; exists {
					return fmt.Errorf("vertex causal barrier and tombstone overlap")
				}
				vertexTombstones[marker.GetKey()] = struct{}{}
			}
		case *pb.SnapshotResponse_EdgeTombstone:
			marker := entry.EdgeTombstone
			stamp, ok := bounds.parse(marker.GetHlc())
			if marker == nil || marker.GetTail() == "" || marker.GetHead() == "" ||
				!ok ||
				!validReceiptSnapshotTombstoneExpiration(marker.GetExpiration()) {
				return fmt.Errorf("invalid edge tombstone")
			}
			key := receiptSnapshotEdgeKey{marker.GetTail(), marker.GetHead()}
			if requireCanonical {
				if edgeBarrierForTombstone.find(receiptGraphFrameIdentity{rank: receiptEdgeBarrierRank, first: key.tail, second: key.head}) != nil {
					return fmt.Errorf("edge causal barrier and tombstone overlap")
				}
				if source == nil {
					edgeTombstoneForEdge.frames = frames[i-int(counts[rank-1]) : i+1]
				}
			} else {
				if _, exists := edgeTombstones[key]; exists {
					return fmt.Errorf("duplicate edge tombstone")
				}
				if _, exists := edgeBarriers[key]; exists {
					return fmt.Errorf("edge causal barrier and tombstone overlap")
				}
				edgeTombstones[key] = stamp
			}
		case *pb.SnapshotResponse_EdgeContributionTombstone:
			marker := entry.EdgeContributionTombstone
			_, ok := bounds.parse(marker.GetHlc())
			if marker == nil || marker.GetTail() == "" || marker.GetHead() == "" ||
				len(marker.GetContribId()) != len(graphcache.ContribID{}) || !ok ||
				!validReceiptSnapshotTombstoneExpiration(marker.GetExpiration()) {
				return fmt.Errorf("invalid edge contribution tombstone")
			}
			key := graphcache.EdgeContributionKey[string]{
				Tail: marker.GetTail(), Head: marker.GetHead(),
				ContribID: contribIDFromBytes(marker.GetContribId()),
			}
			if key.ContribID.IsZero() {
				return fmt.Errorf("zero edge contribution tombstone ContribID")
			}
			if requireCanonical {
				// This rank is contiguous. Borrow only validated markers,
				// including elapsed ones, regardless of the wire footer.
				if source == nil {
					contributionTombstones.ordered.frames = frames[i-int(counts[rank-1]) : i+1]
				}
			} else {
				if _, exists := contributionTombstones.unordered[key]; exists {
					return fmt.Errorf("duplicate edge contribution tombstone")
				}
				contributionTombstones.unordered[key] = struct{}{}
			}
		case *pb.SnapshotResponse_Vertex:
			item := entry.Vertex
			if item == nil || item.GetVertex() == nil || item.GetVertex().GetKey() == "" ||
				!validOptionalReceiptSnapshotTimestamp(item.GetVertex().GetExpiration()) ||
				!validReceiptSnapshotVertexValue(item.GetVertex()) {
				return fmt.Errorf("invalid live vertex")
			}
			var liveHLC hlc.Timestamp
			if item.GetHlc() != nil {
				var ok bool
				liveHLC, ok = bounds.parse(item.GetHlc())
				if !ok {
					return fmt.Errorf("invalid live vertex")
				}
			}
			key := item.GetVertex().GetKey()
			if vertices != nil {
				if _, exists := vertices[key]; exists {
					return fmt.Errorf("duplicate live vertex")
				}
				vertices[key] = struct{}{}
			}
			_, hasTombstone := vertexTombstones[key]
			barrier, hasBarrier := vertexBarriers[key]
			if requireCanonical {
				hasTombstone = vertexTombstoneForVertex.find(receiptGraphFrameIdentity{rank: receiptVertexTombstoneRank, first: key}) != nil
				floor := vertexBarrierForVertex.find(receiptGraphFrameIdentity{rank: receiptVertexBarrierRank, first: key})
				barrier, hasBarrier = receiptSnapshotHLC(floor.GetVertexCausalBarrier().GetHlc())
			}
			if hasTombstone {
				// AddEdge may recreate a structural endpoint after a Vertex
				// Delete. Its canonical nil marker has no Vertex Put HLC and
				// intentionally retains the tombstone floor; every explicit
				// vertex value must be disjoint from that tombstone.
				if item.GetHlc() != nil || !item.GetVertex().GetNil() {
					return fmt.Errorf("live vertex and tombstone overlap")
				}
			}
			// An explicit Put clears its barrier. A coexisting Vertex carries
			// the exact inherited barrier, even if it has expired in transit.
			if hasBarrier {
				if liveHLC.Less(barrier) {
					return fmt.Errorf("live vertex is older than its causal barrier")
				}
				if liveHLC != barrier {
					return fmt.Errorf("implicit vertex HLC differs from its barrier")
				}
			}
		case *pb.SnapshotResponse_Edge:
			item := entry.Edge
			if requireEdgeOnly && !item.GetNoEndpointCreation() {
				return fmt.Errorf("namespaced Snapshot requires an Edge-only effect")
			}
			key := receiptSnapshotEdgeKey{item.GetTail(), item.GetHead()}
			tombstone := edgeTombstones[key]
			barrier, hasBarrier := edgeBarriers[key]
			if requireCanonical {
				floor := edgeTombstoneForEdge.find(receiptGraphFrameIdentity{rank: receiptEdgeTombstoneRank, first: key.tail, second: key.head})
				tombstone, _ = receiptSnapshotHLC(floor.GetEdgeTombstone().GetHlc())
				floor = edgeBarrierForEdge.find(receiptGraphFrameIdentity{rank: receiptEdgeBarrierRank, first: key.tail, second: key.head})
				barrier, hasBarrier = receiptSnapshotHLC(floor.GetEdgeCausalBarrier().GetHlc())
			}
			putFloor, err := validateReceiptSnapshotEdge(
				item,
				tombstone,
				&contributionTombstones,
				bounds,
				requireCanonical,
			)
			if err != nil {
				return err
			}
			if edges != nil {
				if _, exists := edges[key]; exists {
					return fmt.Errorf("duplicate live edge")
				}
				edges[key] = struct{}{}
			}
			if hasBarrier {
				if putFloor != barrier {
					return fmt.Errorf("live edge Put floor differs from its causal barrier")
				}
			} else if putFloor != (hlc.Timestamp{}) {
				return fmt.Errorf("live edge Put floor lacks a causal barrier")
			}
			if !item.GetNoEndpointCreation() {
				if found, err := containsVertex(key.tail); err != nil {
					return err
				} else if !found {
					return fmt.Errorf("live edge tail is absent")
				}
				if found, err := containsVertex(key.head); err != nil {
					return err
				} else if !found {
					return fmt.Errorf("live edge head is absent")
				}
			}
		}
		counts[rank-1]++
	}
	if source != nil {
		for _, floor := range []*receiptOrderedSnapshotFloor{
			&vertexBarrierForTombstone, &vertexBarrierForVertex, &edgeBarrierForTombstone, &edgeBarrierForEdge,
			&vertexTombstoneForVertex, &edgeTombstoneForEdge, &contributionTombstones.ordered,
		} {
			if err := floor.finish(); err != nil {
				return err
			}
		}
	}
	if counts != [7]uint64{
		footer.GetVertexCausalBarrierCount(),
		footer.GetEdgeCausalBarrierCount(),
		footer.GetVertexTombstoneCount(),
		footer.GetEdgeTombstoneCount(),
		footer.GetEdgeContributionTombstoneCount(),
		footer.GetVertexCount(),
		footer.GetEdgeCount(),
	} {
		return fmt.Errorf("receipt Snapshot graph footer count mismatch")
	}
	return nil
}

func validReceiptSnapshotTimestamp(stamp *timestamppb.Timestamp) bool {
	return stamp != nil && stamp.CheckValid() == nil
}

func validReceiptSnapshotTombstoneExpiration(stamp *timestamppb.Timestamp) bool {
	return validReceiptSnapshotTimestamp(stamp) && stamp.AsTime().After(time.Unix(0, 0))
}

func validOptionalReceiptSnapshotTimestamp(stamp *timestamppb.Timestamp) bool {
	_, err := prototime.CheckedExpiration(stamp)
	return err == nil
}

func validReceiptSnapshotVertexValue(vertex *pb.Vertex) bool {
	value := vertex.GetValue()
	if value == nil || nilOneofWrapper(value) {
		return false
	}
	switch value := value.(type) {
	case *pb.Vertex_Timestamp:
		return validReceiptSnapshotTimestamp(value.Timestamp)
	case *pb.Vertex_Duration:
		return value.Duration != nil && value.Duration.CheckValid() == nil
	case *pb.Vertex_Nil:
		return value.Nil
	default:
		return true
	}
}

func nilOneofWrapper(value any) bool {
	if value == nil {
		return false
	}
	reflected := reflect.ValueOf(value)
	return reflected.Kind() == reflect.Pointer && reflected.IsNil()
}

func validReceiptSnapshotFrameOneofs(frame *pb.SnapshotResponse) bool {
	if frame == nil || frame.GetEntry() == nil || nilOneofWrapper(frame.GetEntry()) {
		return false
	}
	switch entry := frame.GetEntry().(type) {
	case *pb.SnapshotResponse_Header:
		return entry.Header != nil
	case *pb.SnapshotResponse_Receipt:
		return entry.Receipt != nil
	case *pb.SnapshotResponse_VertexCausalBarrier:
		return entry.VertexCausalBarrier != nil
	case *pb.SnapshotResponse_EdgeCausalBarrier:
		return entry.EdgeCausalBarrier != nil
	case *pb.SnapshotResponse_VertexTombstone:
		return entry.VertexTombstone != nil
	case *pb.SnapshotResponse_EdgeTombstone:
		return entry.EdgeTombstone != nil
	case *pb.SnapshotResponse_EdgeContributionTombstone:
		return entry.EdgeContributionTombstone != nil
	case *pb.SnapshotResponse_Vertex:
		return entry.Vertex != nil &&
			(entry.Vertex.Vertex == nil || !nilOneofWrapper(entry.Vertex.Vertex.GetValue()))
	case *pb.SnapshotResponse_Edge:
		return entry.Edge != nil
	case *pb.SnapshotResponse_Footer:
		return entry.Footer != nil
	default:
		return false
	}
}

const (
	receiptVertexBarrierRank = iota + 1
	receiptEdgeBarrierRank
	receiptVertexTombstoneRank
	receiptEdgeTombstoneRank
	receiptContributionTombstoneRank
	receiptLiveVertexRank
	receiptLiveEdgeRank
)

type receiptContributionTombstones struct {
	ordered   receiptOrderedSnapshotFloor
	unordered map[graphcache.EdgeContributionKey[string]]struct{}
}

func (c *receiptContributionTombstones) overlaps(key graphcache.EdgeContributionKey[string]) bool {
	if c == nil {
		return false
	}
	if c.unordered != nil {
		_, found := c.unordered[key]
		return found
	}
	// Both the validated tombstones and canonical Edge Adds advance by the
	// same (tail, head, raw ID) tuple.
	return c.ordered.find(receiptGraphFrameIdentity{
		rank: receiptContributionTombstoneRank, first: key.Tail, second: key.Head, contribution: key.ContribID,
	}) != nil
}

// A sealed floor range has its own verifier. Keep one lookahead frame and
// drain the range before admission, even when no body identity matched it.
type receiptOrderedSnapshotFloor struct {
	frames  []*pb.SnapshotResponse
	next    func() (*pb.SnapshotResponse, error, bool)
	current *pb.SnapshotResponse
	err     error
}

func (f *receiptOrderedSnapshotFloor) advance() {
	frame, err, ok := f.next()
	f.current, f.err = frame, err
	if !ok || err != nil {
		f.next = nil
	}
}

func (f *receiptOrderedSnapshotFloor) find(id receiptGraphFrameIdentity) *pb.SnapshotResponse {
	if f.next == nil {
		return advanceReceiptSnapshotFloor(&f.frames, id)
	}
	for f.next != nil {
		if f.current != nil {
			cmp := graphFrameIdentity(f.current).compare(id)
			if cmp == 0 {
				return f.current
			}
			if cmp > 0 {
				break
			}
		}
		f.advance()
	}
	return nil
}

func (f *receiptOrderedSnapshotFloor) finish() error {
	for f.next != nil {
		f.advance()
	}
	return f.err
}

// Each cursor borrows one already validated family. Dependent native
// families visit the same key order, so the total scan is linear.
func advanceReceiptSnapshotFloor(frames *[]*pb.SnapshotResponse, id receiptGraphFrameIdentity) *pb.SnapshotResponse {
	for len(*frames) > 0 {
		frame := (*frames)[0]
		cmp := graphFrameIdentity(frame).compare(id)
		if cmp >= 0 {
			if cmp == 0 {
				return frame
			}
			return nil
		}
		*frames = (*frames)[1:]
	}
	return nil
}

func validateReceiptSnapshotEdge(
	edge *pb.SnapshotEdge,
	tombstone hlc.Timestamp,
	contributionTombstones *receiptContributionTombstones,
	bounds receiptSnapshotCausalBounds,
	requireCanonical bool,
) (hlc.Timestamp, error) {
	if edge != nil && edge.GetDerivedAggregate() != nil {
		return hlc.Timestamp{}, fmt.Errorf("receipt Snapshot cannot contain a derived edge aggregate")
	}
	if edge == nil || edge.GetTail() == "" || edge.GetHead() == "" || len(edge.GetContributions()) == 0 {
		return hlc.Timestamp{}, fmt.Errorf("invalid live edge")
	}
	var putFloor hlc.Timestamp
	if edge.GetHlc() != nil {
		var ok bool
		putFloor, ok = bounds.parse(edge.GetHlc())
		if !ok {
			return hlc.Timestamp{}, fmt.Errorf("invalid live edge Put floor")
		}
	}
	var seenPut bool
	var seenAdds map[[24]byte]struct{}
	if !requireCanonical {
		seenAdds = make(map[[24]byte]struct{})
	}
	var previousID []byte
	for i, contribution := range edge.GetContributions() {
		if contribution == nil || !validOptionalReceiptSnapshotTimestamp(contribution.GetExpiration()) {
			return hlc.Timestamp{}, fmt.Errorf("invalid live edge contribution")
		}
		if !edgeweight.IsFiniteSource(contribution.GetWeight()) {
			return hlc.Timestamp{}, fmt.Errorf("non-finite live edge contribution weight")
		}
		idBytes := contribution.GetContribId()
		if requireCanonical && i != 0 && bytes.Compare(previousID, idBytes) >= 0 {
			return hlc.Timestamp{}, fmt.Errorf("live edge contributions are not in strict canonical order")
		}
		previousID = idBytes
		switch len(idBytes) {
		case 0:
			if tombstone != (hlc.Timestamp{}) {
				return hlc.Timestamp{}, fmt.Errorf("live edge Put contribution conflicts with tombstone")
			}
			if seenPut {
				return hlc.Timestamp{}, fmt.Errorf("duplicate live edge Put contribution")
			}
			seenPut = true
			if contribution.GetHlc() == nil {
				if putFloor != (hlc.Timestamp{}) {
					return hlc.Timestamp{}, fmt.Errorf("live edge Put contribution lacks its floor HLC")
				}
			} else {
				stamp, ok := bounds.parse(contribution.GetHlc())
				if !ok || stamp != putFloor {
					return hlc.Timestamp{}, fmt.Errorf("live edge Put contribution HLC mismatch")
				}
			}
		case 24:
			var id [24]byte
			copy(id[:], idBytes)
			if id == ([24]byte{}) {
				return hlc.Timestamp{}, fmt.Errorf("zero live edge Add ContribID")
			}
			if seenAdds != nil {
				if _, exists := seenAdds[id]; exists {
					return hlc.Timestamp{}, fmt.Errorf("duplicate live edge Add ContribID")
				}
				seenAdds[id] = struct{}{}
			}
			if contributionTombstones.overlaps(graphcache.EdgeContributionKey[string]{
				Tail: edge.GetTail(), Head: edge.GetHead(), ContribID: graphcache.ContribID(id),
			}) {
				return hlc.Timestamp{}, fmt.Errorf("live edge Add and contribution tombstone overlap")
			}
			addHLC, ok := bounds.parse(contribution.GetHlc())
			if !ok || (putFloor != (hlc.Timestamp{}) && !putFloor.Less(addHLC)) {
				return hlc.Timestamp{}, fmt.Errorf("invalid live edge Add HLC")
			}
			if tombstone != (hlc.Timestamp{}) && !tombstone.Less(addHLC) {
				return hlc.Timestamp{}, fmt.Errorf("live edge Add does not follow tombstone")
			}
		default:
			return hlc.Timestamp{}, fmt.Errorf("invalid live edge ContribID length")
		}
	}
	return putFloor, nil
}

// Native graph frames are ordered by family and then by their full identity.
type receiptGraphFrameIdentity struct {
	rank          int
	first, second string
	contribution  graphcache.ContribID
}

func graphFrameIdentity(frame *pb.SnapshotResponse) receiptGraphFrameIdentity {
	switch e := frame.GetEntry().(type) {
	case *pb.SnapshotResponse_VertexCausalBarrier:
		return receiptGraphFrameIdentity{rank: receiptVertexBarrierRank, first: e.VertexCausalBarrier.GetKey()}
	case *pb.SnapshotResponse_EdgeCausalBarrier:
		return receiptGraphFrameIdentity{rank: receiptEdgeBarrierRank, first: e.EdgeCausalBarrier.GetTail(), second: e.EdgeCausalBarrier.GetHead()}
	case *pb.SnapshotResponse_VertexTombstone:
		return receiptGraphFrameIdentity{rank: receiptVertexTombstoneRank, first: e.VertexTombstone.GetKey()}
	case *pb.SnapshotResponse_EdgeTombstone:
		return receiptGraphFrameIdentity{rank: receiptEdgeTombstoneRank, first: e.EdgeTombstone.GetTail(), second: e.EdgeTombstone.GetHead()}
	case *pb.SnapshotResponse_EdgeContributionTombstone:
		m := e.EdgeContributionTombstone
		return receiptGraphFrameIdentity{rank: receiptContributionTombstoneRank, first: m.GetTail(), second: m.GetHead(), contribution: contribIDFromBytes(m.GetContribId())}
	case *pb.SnapshotResponse_Vertex:
		return receiptGraphFrameIdentity{rank: receiptLiveVertexRank, first: e.Vertex.GetVertex().GetKey()}
	case *pb.SnapshotResponse_Edge:
		return receiptGraphFrameIdentity{rank: receiptLiveEdgeRank, first: e.Edge.GetTail(), second: e.Edge.GetHead()}
	default:
		return receiptGraphFrameIdentity{}
	}
}

func (a receiptGraphFrameIdentity) compare(b receiptGraphFrameIdentity) int {
	if a.rank != b.rank {
		return a.rank - b.rank
	}
	if c := strings.Compare(a.first, b.first); c != 0 {
		return c
	}
	if c := strings.Compare(a.second, b.second); c != 0 {
		return c
	}
	return bytes.Compare(a.contribution[:], b.contribution[:])
}

func receiptSnapshotRow(receipt mutationreceipt.Receipt) (*pb.SnapshotReceipt, error) {
	kind, err := receiptSnapshotKind(receipt.Kind)
	if err != nil {
		return nil, err
	}
	row := &pb.SnapshotReceipt{
		OperationId:      receipt.ID.Bytes(),
		LogicalCallId:    append([]byte(nil), receipt.Group[:]...),
		ItemIndex:        receipt.Index,
		ItemCount:        receipt.Count,
		Kind:             kind,
		IntentSha256:     append([]byte(nil), receipt.Digest[:]...),
		DeadlineUnixMs:   uint64(receipt.DeadlineMillis),
		OriginalResult:   append([]byte(nil), receipt.Result...),
		LifecycleReduced: receipt.LifecycleReduction,
	}
	if receipt.HasContrib {
		row.Contribution = &pb.SnapshotReceiptContribution{
			ContributionId: append([]byte(nil), receipt.ContribID[:]...),
		}
	}
	if receipt.Resource != (mutationreceipt.ResourceIdentity{}) {
		row.Resource = &pb.SnapshotReceiptResource{LogicalKey: receipt.Resource.Key, LogicalHead: receipt.Resource.Head}
	}
	return row, nil
}

func receiptSnapshotKind(kind mutationreceipt.Kind) (pb.SnapshotReceiptKind, error) {
	switch kind {
	case mutationreceipt.PutVertex:
		return pb.SnapshotReceiptKind_SNAPSHOT_RECEIPT_KIND_PUT_VERTEX, nil
	case mutationreceipt.PutEdge:
		return pb.SnapshotReceiptKind_SNAPSHOT_RECEIPT_KIND_PUT_EDGE, nil
	case mutationreceipt.AddEdge:
		return pb.SnapshotReceiptKind_SNAPSHOT_RECEIPT_KIND_ADD_EDGE, nil
	case mutationreceipt.DeleteVertex:
		return pb.SnapshotReceiptKind_SNAPSHOT_RECEIPT_KIND_DELETE_VERTEX, nil
	case mutationreceipt.DeleteEdge:
		return pb.SnapshotReceiptKind_SNAPSHOT_RECEIPT_KIND_DELETE_EDGE, nil
	case mutationreceipt.DeleteEdgeContribution:
		return pb.SnapshotReceiptKind_SNAPSHOT_RECEIPT_KIND_DELETE_EDGE_CONTRIBUTION, nil
	case mutationreceipt.CreateEdge:
		return pb.SnapshotReceiptKind_SNAPSHOT_RECEIPT_KIND_CREATE_EDGE, nil
	default:
		return pb.SnapshotReceiptKind_SNAPSHOT_RECEIPT_KIND_UNSPECIFIED,
			fmt.Errorf("receipt Snapshot has unknown receipt kind %d", kind)
	}
}

func receiptKindFromSnapshot(kind pb.SnapshotReceiptKind) (mutationreceipt.Kind, error) {
	switch kind {
	case pb.SnapshotReceiptKind_SNAPSHOT_RECEIPT_KIND_PUT_VERTEX:
		return mutationreceipt.PutVertex, nil
	case pb.SnapshotReceiptKind_SNAPSHOT_RECEIPT_KIND_PUT_EDGE:
		return mutationreceipt.PutEdge, nil
	case pb.SnapshotReceiptKind_SNAPSHOT_RECEIPT_KIND_ADD_EDGE:
		return mutationreceipt.AddEdge, nil
	case pb.SnapshotReceiptKind_SNAPSHOT_RECEIPT_KIND_DELETE_VERTEX:
		return mutationreceipt.DeleteVertex, nil
	case pb.SnapshotReceiptKind_SNAPSHOT_RECEIPT_KIND_DELETE_EDGE:
		return mutationreceipt.DeleteEdge, nil
	case pb.SnapshotReceiptKind_SNAPSHOT_RECEIPT_KIND_DELETE_EDGE_CONTRIBUTION:
		return mutationreceipt.DeleteEdgeContribution, nil
	case pb.SnapshotReceiptKind_SNAPSHOT_RECEIPT_KIND_CREATE_EDGE:
		return mutationreceipt.CreateEdge, nil
	default:
		return 0, fmt.Errorf("receipt Snapshot has unknown receipt kind %d", kind)
	}
}

// ValidateReceiptSnapshotFrame checks one decoded frame before a receiver
// serializes or stages it. It preserves typed-nil detection that protobuf
// marshaling would otherwise collapse into an empty message.
func ValidateReceiptSnapshotFrame(frame *pb.SnapshotResponse) error {
	if !validReceiptSnapshotFrameOneofs(frame) {
		return fmt.Errorf("receipt Snapshot frame has a nil or unknown oneof")
	}
	if proto.Size(frame) > receiptSnapshotMaxFrameBytes {
		return fmt.Errorf("receipt Snapshot frame is nil or exceeds %d bytes", receiptSnapshotMaxFrameBytes)
	}
	if err := rejectProtoUnknownFields(frame.ProtoReflect()); err != nil {
		return fmt.Errorf("receipt Snapshot frame %v", err)
	}
	return nil
}

type receiptSnapshotDecodeMode uint8

const (
	receiptSnapshotValidate receiptSnapshotDecodeMode = iota
	receiptSnapshotCloneFrames
	receiptSnapshotTakeFrames
)

// validateReceiptSnapshotFrames is the producer's final preflight.
func validateReceiptSnapshotFrames(
	frames []*pb.SnapshotResponse,
	expected mutationreceipt.Config,
	retiredConfig mutationreceipt.RetiredCatalogConfig,
) error {
	_, err := decodeReceiptSnapshotFrames(context.Background(), frames, expected, retiredConfig, receiptSnapshotValidate, nil)
	return err
}

// DecodeReceiptSnapshotFrames validates one complete RECEIPT stream and
// converts it into the detached capture shape consumed by the private
// whole-state archive/staging layer. The returned graph stream owns cloned
// frames and has receipt metadata/counts split back out of its header/footer.
// It installs nothing and returns no partial capture.
func DecodeReceiptSnapshotFrames(
	frames []*pb.SnapshotResponse,
	expected mutationreceipt.Config,
	retiredConfig mutationreceipt.RetiredCatalogConfig,
) (ReceiptWholeStateCapture, error) {
	return decodeReceiptSnapshotFrames(context.Background(), frames, expected, retiredConfig, receiptSnapshotCloneFrames, nil)
}

// DecodeOwnedReceiptSnapshotFrames validates canonical replay frames from a
// private receiver spool. On success it consumes the caller's frame slice and
// its graph body objects. The detached capture reuses the slice storage after
// it has verified the graph and the original receipt envelope. On error the
// original frame slice is unchanged.
func DecodeOwnedReceiptSnapshotFrames(
	ctx context.Context,
	frames []*pb.SnapshotResponse,
	expected mutationreceipt.Config,
	retiredConfig mutationreceipt.RetiredCatalogConfig,
) (ReceiptWholeStateCapture, error) {
	return decodeReceiptSnapshotFrames(ctx, frames, expected, retiredConfig, receiptSnapshotTakeFrames, nil)
}

type sealedReceiptSnapshotInput struct {
	graph ReceiptBaselineGraphSource
	rows  iter.Seq2[*pb.SnapshotResponse, error]
}

// DecodeSealedReceiptSnapshot validates the native Snapshot with one receipt
// frame at a time. The envelope holds the original header and footer, and
// the receipt, Graph and floor readers check their privately sealed spool.
func DecodeSealedReceiptSnapshot(
	ctx context.Context,
	envelope [2]*pb.SnapshotResponse,
	rows iter.Seq2[*pb.SnapshotResponse, error],
	source ReceiptBaselineGraphSource,
	expected mutationreceipt.Config,
	retiredConfig mutationreceipt.RetiredCatalogConfig,
) (ReceiptWholeStateCapture, error) {
	if source == nil || rows == nil {
		return ReceiptWholeStateCapture{}, fmt.Errorf("sealed receipt Snapshot requires receipt and graph sources")
	}
	return decodeReceiptSnapshotFrames(ctx, envelope[:], expected, retiredConfig, receiptSnapshotTakeFrames,
		&sealedReceiptSnapshotInput{graph: source, rows: rows})
}

func validateCanonicalReceiptEnvelope(ctx context.Context, capture ReceiptWholeStateCapture, frames []*pb.SnapshotResponse, bodyStart int) error {
	rows := orderedReceiptSnapshotRows(capture)
	if len(rows) != bodyStart-1 {
		return fmt.Errorf("canonical frame count changed after decode")
	}
	if !proto.Equal(receiptSnapshotHeaderFrame(capture), frames[0]) {
		return fmt.Errorf("frame 0 is not canonical")
	}
	for i, receipt := range rows {
		if err := ctx.Err(); err != nil {
			return err
		}
		row, err := receiptSnapshotRow(receipt)
		if err != nil {
			return err
		}
		if !proto.Equal(row, frames[i+1].GetReceipt()) {
			return fmt.Errorf("frame %d is not canonical", i+1)
		}
	}
	if !proto.Equal(receiptSnapshotFooterFrame(capture, len(rows)), frames[len(frames)-1]) {
		return fmt.Errorf("frame %d is not canonical", len(frames)-1)
	}
	return ctx.Err()
}

func decodeReceiptSnapshotFrames(
	ctx context.Context,
	frames []*pb.SnapshotResponse,
	expected mutationreceipt.Config,
	retiredConfig mutationreceipt.RetiredCatalogConfig,
	mode receiptSnapshotDecodeMode,
	sealed *sealedReceiptSnapshotInput,
) (ReceiptWholeStateCapture, error) {
	if err := ctx.Err(); err != nil {
		return ReceiptWholeStateCapture{}, err
	}
	if len(frames) < 2 {
		return ReceiptWholeStateCapture{}, fmt.Errorf("receipt Snapshot stream lacks header or footer")
	}
	for _, frame := range frames {
		if err := ctx.Err(); err != nil {
			return ReceiptWholeStateCapture{}, err
		}
		if err := ValidateReceiptSnapshotFrame(frame); err != nil {
			return ReceiptWholeStateCapture{}, err
		}
	}
	if frames[0].GetHeader() == nil || frames[len(frames)-1].GetFooter() == nil {
		return ReceiptWholeStateCapture{}, fmt.Errorf("receipt Snapshot stream lacks header or footer")
	}
	header := frames[0].GetHeader()
	if err := ValidateDataSnapshotNamespace(frames, header.GetNamespaceFormat()); err != nil {
		return ReceiptWholeStateCapture{}, err
	}
	footer := frames[len(frames)-1].GetFooter()
	if header.GetFormat() != pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT ||
		header.GetReceiptMetadata() == nil || header.GetReceiptMetadata().GetActivePolicy() == nil {
		return ReceiptWholeStateCapture{}, fmt.Errorf("receipt Snapshot header metadata is missing")
	}
	cutoff, ok := receiptSnapshotHLC(header.GetCutoffHlc())
	if !ok {
		return ReceiptWholeStateCapture{}, fmt.Errorf("receipt Snapshot cutoff HLC is invalid")
	}

	metadata := header.GetReceiptMetadata()
	config, state, err := receiptSnapshotStoreState(
		metadata.GetActivePolicy(),
		metadata.GetClockHighWaterUnixMs(),
	)
	if err != nil {
		return ReceiptWholeStateCapture{}, err
	}
	if config.Epoch != expected.Epoch ||
		config.Retention != expected.Retention ||
		config.MaxEntries != expected.MaxEntries ||
		config.MaxBytes != expected.MaxBytes ||
		(!expected.ClockHighWater.IsZero() &&
			expected.ClockHighWater.UnixMilli() > state.ClockHighWaterMillis) {
		return ReceiptWholeStateCapture{}, fmt.Errorf(
			"receipt Snapshot active policy differs from expected policy: %w",
			mutationreceipt.ErrInvalidSnapshot,
		)
	}
	if state.ClockHighWaterMillis > cutoff.WallNs/int64(time.Millisecond) {
		return ReceiptWholeStateCapture{}, fmt.Errorf("receipt Snapshot clock high-water exceeds cutoff HLC")
	}
	if retiredConfig.ActiveEpoch != config.Epoch ||
		retiredConfig.MaxEntries <= 0 || retiredConfig.MaxBytes == 0 ||
		(!retiredConfig.ClockHighWater.IsZero() &&
			retiredConfig.ClockHighWater.UnixMilli() != state.ClockHighWaterMillis) {
		return ReceiptWholeStateCapture{}, fmt.Errorf(
			"receipt Snapshot retired catalog policy differs from expected policy: %w",
			mutationreceipt.ErrInvalidRetiredCatalogConfig,
		)
	}
	retiredConfig.ClockHighWater = state.ClockHighWater()
	retiredState, retiredEpochs, err := receiptSnapshotRetiredState(
		metadata,
		config.Epoch,
		retiredConfig,
	)
	if err != nil {
		return ReceiptWholeStateCapture{}, err
	}
	originLast, origins, err := validateReceiptSnapshotWireOrigins(header, cutoff)
	if err != nil {
		return ReceiptWholeStateCapture{}, err
	}

	var activeReceiptCount, retiredReceiptCount uint64
	bodyStart := len(frames) - 1
	var previousID mutationreceipt.ID
	havePreviousID := false
	appendReceipt := func(row *pb.SnapshotReceipt) error {
		receipt, err := receiptFromSnapshotRow(row)
		if err != nil {
			return err
		}
		if havePreviousID && bytes.Compare(previousID[:], receipt.ID[:]) >= 0 {
			return fmt.Errorf("receipt Snapshot rows are not in strict epoch and ID order")
		}
		previousID = receipt.ID
		havePreviousID = true
		if sealed != nil {
			canonical, err := receiptSnapshotRow(receipt)
			if err != nil {
				return err
			}
			if !proto.Equal(canonical, row) {
				return fmt.Errorf("sealed receipt Snapshot row is not canonical")
			}
		}
		epoch := receiptSnapshotReceiptEpoch(receipt.ID)
		if epoch == state.Epoch {
			state.Receipts = append(state.Receipts, receipt)
			activeReceiptCount++
		} else if index, exists := retiredEpochs[epoch]; exists {
			retiredState.Epochs[index].State.Receipts =
				append(retiredState.Epochs[index].State.Receipts, receipt)
			retiredReceiptCount++
		} else {
			return fmt.Errorf("receipt Snapshot row belongs to an undeclared epoch")
		}
		return nil
	}
	var source ReceiptBaselineGraphSource
	if sealed != nil {
		source = sealed.graph
		for frame, err := range sealed.rows {
			if err != nil {
				return ReceiptWholeStateCapture{}, err
			}
			if err := ctx.Err(); err != nil {
				return ReceiptWholeStateCapture{}, err
			}
			if err := ValidateReceiptSnapshotFrame(frame); err != nil {
				return ReceiptWholeStateCapture{}, err
			}
			if header.GetNamespaceFormat() != "" {
				if err := validatePhysicalDataIdentities(frame.ProtoReflect()); err != nil {
					return ReceiptWholeStateCapture{}, fmt.Errorf("snapshot crosses physical data boundary: %w", err)
				}
			}
			if err := appendReceipt(frame.GetReceipt()); err != nil {
				return ReceiptWholeStateCapture{}, err
			}
		}
	} else {
		for i, frame := range frames[1 : len(frames)-1] {
			if err := ctx.Err(); err != nil {
				return ReceiptWholeStateCapture{}, err
			}
			if row := frame.GetReceipt(); row != nil {
				if bodyStart < len(frames)-1 {
					return ReceiptWholeStateCapture{}, fmt.Errorf("receipt Snapshot receipt row follows graph data")
				}
				if err := appendReceipt(row); err != nil {
					return ReceiptWholeStateCapture{}, err
				}
			} else if bodyStart == len(frames)-1 {
				bodyStart = i + 1
			}
		}
	}
	body := frames[bodyStart : len(frames)-1]
	wireRetired := retiredState
	retiredState, err = canonicalReceiptSnapshotRetiredState(retiredConfig, retiredState)
	if err != nil {
		return ReceiptWholeStateCapture{}, err
	}
	if sealed != nil && !equalRetiredCatalogSnapshot(retiredState, wireRetired) {
		return ReceiptWholeStateCapture{}, fmt.Errorf("sealed receipt Snapshot retired rows changed during canonicalization")
	}
	if activeReceiptCount != footer.GetActiveReceiptCount() ||
		retiredReceiptCount != footer.GetRetiredReceiptCount() ||
		uint64(len(retiredState.Epochs)) != footer.GetRetiredEpochCount() ||
		uint64(len(metadata.GetOriginCutoffs())) != footer.GetOriginCount() {
		return ReceiptWholeStateCapture{}, fmt.Errorf("receipt Snapshot footer count mismatch")
	}
	if err := validateReceiptSnapshotGraphRecords(
		ctx,
		body,
		source,
		footer,
		receiptSnapshotCausalBounds{cutoff: cutoff, originLast: originLast},
		header.GetNamespaceFormat(), true,
	); err != nil {
		return ReceiptWholeStateCapture{}, err
	}
	if _, err := mutationreceipt.NewFromSnapshot(config, state); err != nil {
		return ReceiptWholeStateCapture{}, fmt.Errorf("receipt Snapshot active rows are invalid: %w", err)
	}
	retiredCatalog, err := mutationreceipt.NewRetiredCatalogFromSnapshot(retiredConfig, retiredState)
	if err != nil {
		return ReceiptWholeStateCapture{}, fmt.Errorf("receipt Snapshot retired rows are invalid: %w", err)
	}
	canonicalRetired, err := retiredCatalog.Snapshot(state.ClockHighWater())
	if err != nil {
		return ReceiptWholeStateCapture{}, fmt.Errorf("receipt Snapshot canonicalize retired rows: %w", err)
	}
	if !equalRetiredCatalogSnapshot(canonicalRetired, retiredState) {
		return ReceiptWholeStateCapture{}, fmt.Errorf("receipt Snapshot retired rows cannot be reconstructed losslessly")
	}
	capture := ReceiptWholeStateCapture{
		Receipts: state, Policy: config,
		Retired: retiredState, Origins: origins,
	}
	// The wire pass already checked the graph body, origin cutoffs, namespace
	// and high-water bound before normalizing the envelope. Only the reconstructed
	// ledger still needs its independent lossless canonical check.
	if err := validateReceiptSnapshotLedger(capture, expected); err != nil {
		return ReceiptWholeStateCapture{}, err
	}
	if mode == receiptSnapshotValidate {
		return ReceiptWholeStateCapture{}, nil
	}
	headerFrame := proto.Clone(frames[0]).(*pb.SnapshotResponse)
	headerFrame.GetHeader().ReceiptMetadata = nil
	footerFrame := proto.Clone(frames[len(frames)-1]).(*pb.SnapshotResponse)
	footerFrame.GetFooter().ActiveReceiptCount = 0
	footerFrame.GetFooter().RetiredEpochCount = 0
	footerFrame.GetFooter().RetiredReceiptCount = 0
	footerFrame.GetFooter().OriginCount = 0
	if sealed != nil {
		capture.Graph = []*pb.SnapshotResponse{headerFrame, footerFrame}
		total := activeReceiptCount + retiredReceiptCount
		if total > uint64(math.MaxInt) ||
			!proto.Equal(receiptSnapshotHeaderFrame(capture), frames[0]) ||
			!proto.Equal(receiptSnapshotFooterFrame(capture, int(total)), frames[len(frames)-1]) {
			return ReceiptWholeStateCapture{}, fmt.Errorf("sealed receipt Snapshot envelope is not canonical")
		}
		if err := ctx.Err(); err != nil {
			return ReceiptWholeStateCapture{}, err
		}
		return capture, nil
	}
	if mode == receiptSnapshotTakeFrames {
		capture.Graph = []*pb.SnapshotResponse{headerFrame, footerFrame}
		if err := validateCanonicalReceiptEnvelope(ctx, capture, frames, bodyStart); err != nil {
			return ReceiptWholeStateCapture{}, err
		}
		// The canonical body is already contiguous. Reuse its adjacent
		// envelope slots and release all original receipt frame references.
		clear(frames[:bodyStart-1])
		capture.Graph = frames[bodyStart-1 : len(frames) : len(frames)]
		capture.Graph[0], capture.Graph[len(capture.Graph)-1] = headerFrame, footerFrame
		return capture, nil
	}
	capture.Graph = make([]*pb.SnapshotResponse, 0, len(body)+2)
	capture.Graph = append(capture.Graph, headerFrame)
	for _, frame := range body {
		if err := ctx.Err(); err != nil {
			return ReceiptWholeStateCapture{}, err
		}
		capture.Graph = append(capture.Graph, proto.CloneOf(frame))
	}
	capture.Graph = append(capture.Graph, footerFrame)
	return capture, nil
}

func receiptSnapshotStoreState(
	policy *pb.ReceiptPolicy,
	clockHighWater uint64,
) (mutationreceipt.Config, mutationreceipt.Snapshot, error) {
	maxInt := uint64(^uint(0) >> 1)
	if policy == nil ||
		len(policy.GetDeploymentEpoch()) != len(mutationreceipt.Epoch{}) ||
		len(policy.GetFingerprint()) != 32 ||
		policy.GetRetentionMs() > uint64(math.MaxInt64/int64(time.Millisecond)) ||
		policy.GetMaxEntries() == 0 || policy.GetMaxEntries() > maxInt ||
		policy.GetMaxBytes() == 0 ||
		clockHighWater > math.MaxInt64 {
		return mutationreceipt.Config{}, mutationreceipt.Snapshot{}, fmt.Errorf("receipt Snapshot policy metadata is invalid")
	}
	var epoch mutationreceipt.Epoch
	var fingerprint [32]byte
	copy(epoch[:], policy.GetDeploymentEpoch())
	copy(fingerprint[:], policy.GetFingerprint())
	highWater := int64(clockHighWater)
	config := mutationreceipt.Config{
		Epoch:          epoch,
		Retention:      time.Duration(policy.GetRetentionMs()) * time.Millisecond,
		MaxEntries:     int(policy.GetMaxEntries()),
		MaxBytes:       policy.GetMaxBytes(),
		ClockHighWater: time.UnixMilli(highWater),
	}
	store, err := mutationreceipt.New(config)
	if err != nil {
		return mutationreceipt.Config{}, mutationreceipt.Snapshot{},
			fmt.Errorf("receipt Snapshot policy metadata is invalid: %w", err)
	}
	state, err := store.Snapshot()
	if err != nil {
		return mutationreceipt.Config{}, mutationreceipt.Snapshot{}, err
	}
	if state.PolicyFingerprint != fingerprint {
		return mutationreceipt.Config{}, mutationreceipt.Snapshot{},
			fmt.Errorf("receipt Snapshot policy fingerprint is invalid")
	}
	return config, state, nil
}

func receiptSnapshotRetiredState(
	metadata *pb.SnapshotReceiptMetadata,
	active mutationreceipt.Epoch,
	retiredConfig mutationreceipt.RetiredCatalogConfig,
) (mutationreceipt.RetiredCatalogSnapshot, map[mutationreceipt.Epoch]int, error) {
	empty, err := mutationreceipt.NewRetiredCatalog(retiredConfig)
	if err != nil {
		return mutationreceipt.RetiredCatalogSnapshot{}, nil, err
	}
	state, err := empty.Snapshot(retiredConfig.ClockHighWater)
	if err != nil {
		return mutationreceipt.RetiredCatalogSnapshot{}, nil, err
	}
	state.Epochs = make([]mutationreceipt.RetiredEpochSnapshot, 0, len(metadata.GetRetiredPolicies()))
	byEpoch := make(map[mutationreceipt.Epoch]int, len(metadata.GetRetiredPolicies()))
	var previous mutationreceipt.Epoch
	for i, wirePolicy := range metadata.GetRetiredPolicies() {
		config, memberState, err := receiptSnapshotStoreState(
			wirePolicy,
			metadata.GetClockHighWaterUnixMs(),
		)
		if err != nil {
			return mutationreceipt.RetiredCatalogSnapshot{}, nil, err
		}
		if config.Epoch == active ||
			(i != 0 && bytes.Compare(previous[:], config.Epoch[:]) >= 0) {
			return mutationreceipt.RetiredCatalogSnapshot{}, nil,
				fmt.Errorf("receipt Snapshot retired policies are invalid or unordered")
		}
		previous = config.Epoch
		byEpoch[config.Epoch] = len(state.Epochs)
		state.Epochs = append(state.Epochs, mutationreceipt.RetiredEpochSnapshot{
			Policy: mutationreceipt.RetiredEpochPolicy{
				Epoch:      config.Epoch,
				Retention:  config.Retention,
				MaxEntries: config.MaxEntries,
				MaxBytes:   config.MaxBytes,
			},
			State: memberState,
		})
	}
	return state, byEpoch, nil
}

func canonicalReceiptSnapshotRetiredState(
	retiredConfig mutationreceipt.RetiredCatalogConfig,
	decoded mutationreceipt.RetiredCatalogSnapshot,
) (mutationreceipt.RetiredCatalogSnapshot, error) {
	empty, err := mutationreceipt.NewRetiredCatalog(retiredConfig)
	if err != nil {
		return mutationreceipt.RetiredCatalogSnapshot{}, err
	}
	canonical, err := empty.Snapshot(retiredConfig.ClockHighWater)
	if err != nil {
		return mutationreceipt.RetiredCatalogSnapshot{}, err
	}
	canonical.Epochs = make(
		[]mutationreceipt.RetiredEpochSnapshot,
		0,
		len(decoded.Epochs),
	)
	for _, member := range decoded.Epochs {
		memberConfig := mutationreceipt.Config{
			Epoch:          member.Policy.Epoch,
			Retention:      member.Policy.Retention,
			MaxEntries:     member.Policy.MaxEntries,
			MaxBytes:       member.Policy.MaxBytes,
			ClockHighWater: retiredConfig.ClockHighWater,
		}
		converted, err := mutationreceipt.RetiredCatalogSnapshotFromActive(
			memberConfig,
			member.State,
		)
		if err != nil {
			return mutationreceipt.RetiredCatalogSnapshot{},
				fmt.Errorf("receipt Snapshot retired policy has no valid rows: %w", err)
		}
		if len(converted.Epochs) != 1 {
			return mutationreceipt.RetiredCatalogSnapshot{},
				fmt.Errorf("receipt Snapshot retired policy has no valid rows: %w", mutationreceipt.ErrInvalidRetiredCatalogSnapshot)
		}
		canonical.Epochs = append(canonical.Epochs, converted.Epochs[0])
	}
	return canonical, nil
}

func receiptSnapshotReceiptEpoch(id mutationreceipt.ID) mutationreceipt.Epoch {
	var epoch mutationreceipt.Epoch
	copy(epoch[:], id[1:17])
	return epoch
}

func receiptFromSnapshotRow(row *pb.SnapshotReceipt) (mutationreceipt.Receipt, error) {
	if row == nil || len(row.GetOperationId()) != len(mutationreceipt.ID{}) ||
		len(row.GetLogicalCallId()) != len(mutationreceipt.GroupID{}) ||
		len(row.GetIntentSha256()) != 32 || row.GetDeadlineUnixMs() > math.MaxInt64 {
		return mutationreceipt.Receipt{}, fmt.Errorf("receipt Snapshot row metadata is invalid")
	}
	kind, err := receiptKindFromSnapshot(row.GetKind())
	if err != nil {
		return mutationreceipt.Receipt{}, err
	}
	id, err := mutationreceipt.DecodeID(row.GetOperationId())
	if err != nil {
		return mutationreceipt.Receipt{}, fmt.Errorf("receipt Snapshot operation ID is invalid: %w", err)
	}
	receipt := mutationreceipt.Receipt{
		Intent: mutationreceipt.Intent{
			ID:    id,
			Index: row.GetItemIndex(),
			Count: row.GetItemCount(),
			Kind:  kind,
		},
		Result:             append([]byte(nil), row.GetOriginalResult()...),
		DeadlineMillis:     int64(row.GetDeadlineUnixMs()),
		LifecycleReduction: row.GetLifecycleReduced(),
	}
	copy(receipt.Group[:], row.GetLogicalCallId())
	copy(receipt.Digest[:], row.GetIntentSha256())
	if row.GetResource() != nil {
		if row.GetResource().GetLogicalKey() == "" {
			return mutationreceipt.Receipt{}, fmt.Errorf("receipt Snapshot has empty resource provenance")
		}
		receipt.Resource = mutationreceipt.ResourceIdentity{Key: row.GetResource().GetLogicalKey(), Head: row.GetResource().GetLogicalHead()}
	}
	if row.GetContribution() != nil {
		if len(row.GetContribution().GetContributionId()) != len(mutationreceipt.ContribID{}) {
			return mutationreceipt.Receipt{}, fmt.Errorf("receipt Snapshot contribution metadata is invalid")
		}
		receipt.HasContrib = true
		copy(receipt.ContribID[:], row.GetContribution().GetContributionId())
	}
	return receipt, nil
}

func validateReceiptSnapshotOrigins(
	header *pb.SnapshotHeader,
	origins []OriginState,
	cutoff hlc.Timestamp,
) (map[hlc.NodeID]hlc.Timestamp, error) {
	if len(header.GetCutoffSeqPerOrigin()) != len(origins) {
		return nil, fmt.Errorf("receipt Snapshot origin cutoffs do not match graph header")
	}
	var previous hlc.NodeID
	lastByOrigin := make(map[hlc.NodeID]hlc.Timestamp, len(origins))
	for i, origin := range origins {
		if origin.Origin == (hlc.NodeID{}) || origin.LastSeq == 0 ||
			origin.LastHLC.NodeID != origin.Origin || origin.LastHLC.WallNs <= 0 ||
			(i != 0 && bytes.Compare(previous[:], origin.Origin[:]) >= 0) ||
			cutoff.Less(origin.LastHLC) ||
			header.GetCutoffSeqPerOrigin()[hex.EncodeToString(origin.Origin[:])] != origin.LastSeq {
			return nil, fmt.Errorf("receipt Snapshot origin cutoff is invalid")
		}
		lastByOrigin[origin.Origin] = origin.LastHLC
		previous = origin.Origin
	}
	return lastByOrigin, nil
}

func validateReceiptSnapshotWireOrigins(
	header *pb.SnapshotHeader,
	cutoff hlc.Timestamp,
) (map[hlc.NodeID]hlc.Timestamp, []OriginState, error) {
	metadata := header.GetReceiptMetadata()
	if len(header.GetCutoffSeqPerOrigin()) != len(metadata.GetOriginCutoffs()) {
		return nil, nil, fmt.Errorf("receipt Snapshot origin metadata count mismatch")
	}
	var previous hlc.NodeID
	lastByOrigin := make(map[hlc.NodeID]hlc.Timestamp, len(metadata.GetOriginCutoffs()))
	origins := make([]OriginState, 0, len(metadata.GetOriginCutoffs()))
	for i, row := range metadata.GetOriginCutoffs() {
		if row == nil || len(row.GetOrigin()) != len(hlc.NodeID{}) || row.GetLastSeq() == 0 {
			return nil, nil, fmt.Errorf("receipt Snapshot origin metadata is invalid")
		}
		var origin hlc.NodeID
		copy(origin[:], row.GetOrigin())
		last, ok := receiptSnapshotHLC(row.GetLastHlc())
		if !ok || origin == (hlc.NodeID{}) || last.NodeID != origin ||
			(i != 0 && bytes.Compare(previous[:], origin[:]) >= 0) ||
			cutoff.Less(last) ||
			header.GetCutoffSeqPerOrigin()[hex.EncodeToString(origin[:])] != row.GetLastSeq() {
			return nil, nil, fmt.Errorf("receipt Snapshot origin metadata is invalid")
		}
		lastByOrigin[origin] = last
		origins = append(origins, OriginState{
			Origin: origin, LastSeq: row.GetLastSeq(), LastHLC: last,
		})
		previous = origin
	}
	return lastByOrigin, origins, nil
}

func receiptSnapshotHLC(stamp *pb.HLCTimestamp) (hlc.Timestamp, bool) {
	if stamp == nil || stamp.GetWallNs() <= 0 || len(stamp.GetNodeId()) != len(hlc.NodeID{}) {
		return hlc.Timestamp{}, false
	}
	var nodeID hlc.NodeID
	copy(nodeID[:], stamp.GetNodeId())
	if nodeID == (hlc.NodeID{}) {
		return hlc.Timestamp{}, false
	}
	return hlc.Timestamp{
		WallNs: stamp.GetWallNs(), Logical: stamp.GetLogical(), NodeID: nodeID,
	}, true
}

// snapshotVertexValue makes an implicit endpoint self-describing on both the
// public backup and private replication streams. An explicit protobuf already
// carries the validated row identity and expiration.
func snapshotVertexValue(key string, value *pb.Vertex, expiration time.Time) *pb.Vertex {
	if value != nil {
		return value
	}
	vertex := &pb.Vertex{Key: key, Value: &pb.Vertex_Nil{Nil: true}}
	if !expiration.IsZero() {
		vertex.Expiration = timestamppb.New(expiration)
	}
	return vertex
}
