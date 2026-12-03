package dataruntime

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/prototime"
	"github.com/anaregdesign/lantern/server/internal/rpcwire"
)

type receiptEdgeAddItem struct {
	ID        mutationreceipt.ID
	Edge      *pb.Edge
	ContribID graphcache.ContribID
}

type receiptEdgeAddCall struct {
	NoEndpointCreation bool
	Group              mutationreceipt.GroupID
	Items              []receiptEdgeAddItem
}

func (s *Executor) commitPublicReceiptEdgeAdd(
	ctx context.Context,
	request *pb.AddEdgesRequest,
) (*pb.AddEdgesResponse, error) {
	runtime, release, err := s.acquirePublicReceiptRuntime()
	if err != nil {
		return nil, err
	}
	defer release()

	edges := request.GetEdges()
	contribIDs := request.GetContribIds()
	if len(edges) > receiptVertexWALMaxItems {
		return nil, invalidReceiptRequest(fmt.Errorf(
			"receipt Edge Add batch exceeds %d items",
			receiptVertexWALMaxItems,
		))
	}
	if len(contribIDs) != len(edges) {
		return nil, invalidReceiptRequest(errors.New(
			"receipt ContribIDs must be explicit and index-aligned with every edge",
		))
	}
	group, ids, err := s.validatePublicReceiptContext(
		runtime,
		request.GetReceiptContext(),
		len(edges),
		"edges",
	)
	if err != nil {
		return nil, err
	}

	items := make([]receiptEdgeAddItem, len(edges))
	seenContribs := make(map[graphcache.ContribID]struct{}, len(edges))
	for i, id := range ids {
		if len(contribIDs[i]) != len(graphcache.ContribID{}) {
			return nil, invalidReceiptRequest(fmt.Errorf(
				"contrib_ids[%d] must be exactly %d bytes",
				i,
				len(graphcache.ContribID{}),
			))
		}
		var contribID graphcache.ContribID
		copy(contribID[:], contribIDs[i])
		if contribID.IsZero() {
			return nil, invalidReceiptRequest(fmt.Errorf("contrib_ids[%d] must be nonzero", i))
		}
		if _, duplicate := seenContribs[contribID]; duplicate {
			return nil, invalidReceiptRequest(fmt.Errorf("contrib_ids[%d] duplicates an earlier item", i))
		}
		seenContribs[contribID] = struct{}{}
		edge := edges[i]
		if edge == nil {
			return nil, invalidReceiptRequest(fmt.Errorf("edges[%d] is nil", i))
		}
		items[i] = receiptEdgeAddItem{ID: id, Edge: edge, ContribID: contribID}
	}
	return s.receipts.commitEdgeAdd(ctx, receiptEdgeAddCall{
		Group:              group,
		Items:              items,
		NoEndpointCreation: s.dataAuthorization,
	})
}

func prepareEdgeAddReceiptCall(
	s *Executor,
	call receiptEdgeAddCall,
) ([]*pb.Edge, []graphcache.EdgeItem[string], []mutationreceipt.Intent, error) {
	if s == nil || len(call.Items) == 0 || len(call.Items) > receiptVertexWALMaxItems ||
		call.Group == (mutationreceipt.GroupID{}) {
		return nil, nil, nil, connect.NewError(connect.CodeInvalidArgument, mutationreceipt.ErrInvalidBatch)
	}
	original := make([]*pb.Edge, len(call.Items))
	for i, item := range call.Items {
		original[i] = item.Edge
	}
	if err := validateReceiptEdgeAddWALRequestCapacity(original); err != nil {
		return nil, nil, nil, connect.NewError(connect.CodeResourceExhausted, err)
	}
	items := make([]graphcache.EdgeItem[string], len(call.Items))
	intents := make([]mutationreceipt.Intent, len(call.Items))
	for i, item := range call.Items {
		digest, err := receiptEdgeAddEffectDigest(item.Edge, item.ContribID, call.NoEndpointCreation, s.namespaceFormat)
		if err != nil {
			return nil, nil, nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		expiration, err := prototime.CheckedExpiration(item.Edge.GetExpiration())
		if err != nil {
			return nil, nil, nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		if err := s.validateExpiration(expiration); err != nil {
			return nil, nil, nil, err
		}
		items[i] = graphcache.EdgeItem[string]{
			Tail: item.Edge.GetTail(), Head: item.Edge.GetHead(), Weight: item.Edge.GetWeight(),
			Expiration: expiration, ContribID: item.ContribID,
			NoEndpointCreation: call.NoEndpointCreation,
		}
		var receiptContrib mutationreceipt.ContribID
		copy(receiptContrib[:], item.ContribID[:])
		intents[i] = mutationreceipt.Intent{
			ID: item.ID, Group: call.Group, Index: uint32(i), Count: uint32(len(call.Items)),
			Kind: mutationreceipt.AddEdge, Digest: digest,
			HasContrib: true, ContribID: receiptContrib,
		}
		intents[i].Resource, err = receiptResourceIdentity(s.namespaceFormat, item.Edge.GetTail(), item.Edge.GetHead())
		if err != nil {
			return nil, nil, nil, invalidReceiptRequest(err)
		}
	}
	for i, edge := range original {
		cloned := proto.Clone(edge).(*pb.Edge)
		original[i] = cloned
		items[i].Tail = cloned.GetTail()
		items[i].Head = cloned.GetHead()
	}
	return original, items, intents, nil
}

func receiptEdgeAddResponse(receipts []mutationreceipt.Receipt) (*pb.AddEdgesResponse, error) {
	effective := make([]float32, len(receipts))
	for i, receipt := range receipts {
		if receipt.Kind != mutationreceipt.AddEdge || len(receipt.Result) != 4 {
			return nil, connect.NewError(connect.CodeInternal,
				fmt.Errorf("receipt Edge Add item %d has invalid original result", i))
		}
		effective[i] = math.Float32frombits(binary.BigEndian.Uint32(receipt.Result))
	}
	return &pb.AddEdgesResponse{Written: int32(len(receipts)), EffectiveWeights: effective}, nil
}

func receiptEdgeAddResults(outcomes []graphcache.EdgeAddOutcome) [][]byte {
	results := make([][]byte, len(outcomes))
	for i, outcome := range outcomes {
		results[i] = make([]byte, 4)
		binary.BigEndian.PutUint32(results[i], math.Float32bits(outcome.Effective))
	}
	return results
}

func edgeAddAcceptedIndexes(outcomes []graphcache.EdgeAddOutcome) []uint32 {
	var indexes []uint32
	for i, outcome := range outcomes {
		if outcome.Accepted {
			indexes = append(indexes, uint32(i))
		}
	}
	return indexes
}

func (c *receiptCoordinator) commitEdgeAdd(
	ctx context.Context,
	call receiptEdgeAddCall,
) (*pb.AddEdgesResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, rpcwire.ContextError(err)
	}
	original, items, intents, err := prepareEdgeAddReceiptCall(c.service, call)
	if err != nil {
		return nil, err
	}
	s := c.service
	pub := stagedPublication{service: s}
	defer pub.leave()
	endpointCapacity := 0
	if !call.NoEndpointCreation {
		endpointCapacity = 2 * len(items)
	}
	prior, err := pub.admitLocal(ctx, c.store, intents, endpointCapacity, len(items))
	if err != nil {
		return nil, err
	}
	if prior != nil {
		return receiptEdgeAddResponse(prior)
	}
	origin, seq := pub.origin, pub.seq
	ts := s.clock.Now()
	releaseSearch, err := s.holdDiskSearchAdmission(ctx)
	if err != nil {
		return nil, rpcwire.ContextError(err)
	}
	pub.releaseSearch = releaseSearch
	graphTx, err := c.beginReceiptEdgeAdd(ctx, items, ts, &graphcache.WriteAdmission{RequireLiveEndpoints: call.NoEndpointCreation})
	if err != nil {
		return nil, writeError(err)
	}
	pub.graph = graphTx
	result := graphTx.Result()
	if len(result) != len(items) {
		return nil, connect.NewError(connect.CodeInternal,
			errors.New("staged Edge Add result alignment drift"))
	}
	results := receiptEdgeAddResults(result)
	receipts, err := pub.recordResults(results, nil)
	if err != nil {
		return nil, err
	}
	contribIDs := make([]graphcache.ContribID, len(items))
	for i := range items {
		contribIDs[i] = items[i].ContribID
	}
	envelope := &graphAddEffectEnvelope{
		NamespaceFormat:    s.namespaceFormat,
		NoEndpointCreation: call.NoEndpointCreation,
		Origin:             origin, OriginSeq: seq, HLC: ts,
		Epoch: c.store.Epoch(), PolicyFingerprint: c.store.PolicyFingerprint(),
		Original: original, ContribIDs: contribIDs,
		AcceptedIndexes: edgeAddAcceptedIndexes(result), Receipts: receipts,
	}

	if err := validateGraphAddEffectEnvelope(envelope); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	if err := s.validateReplicationFrame(envelope); err != nil {
		return nil, err
	}
	if err := s.validateReplicationRelayFrame(envelope); err != nil {
		return nil, err
	}
	if err := pub.publishReceipt(ctx, seq, ts, envelope, nil, nil); err != nil {
		return nil, err
	}
	return receiptEdgeAddResponse(receipts)
}

func (c *receiptCoordinator) validateReplicatedEdgeAdd(e *graphAddEffectEnvelope) error {
	if _, err := validateReceiptEdgeAddEnvelope(e); err != nil {
		return connect.NewError(connect.CodeInvalidArgument, err)
	}
	_, err := c.validatePeerReceipts(e.Epoch, e.PolicyFingerprint, e.HLC, e.Receipts)
	return err
}

func receiptEdgeAddGraphItems(e *graphAddEffectEnvelope) []graphcache.EdgeItem[string] {
	items := make([]graphcache.EdgeItem[string], len(e.Original))
	for i, edge := range e.Original {
		items[i] = graphcache.EdgeItem[string]{
			Tail: edge.GetTail(), Head: edge.GetHead(), Weight: edge.GetWeight(),
			Expiration:         prototime.Expiration(edge.GetExpiration()),
			ContribID:          e.ContribIDs[i],
			NoEndpointCreation: e.NoEndpointCreation,
		}
	}
	return items
}

func cloneReceiptEdges(edges []*pb.Edge) []*pb.Edge {
	cloned := make([]*pb.Edge, len(edges))
	for i, edge := range edges {
		if edge != nil {
			cloned[i] = proto.Clone(edge).(*pb.Edge)
		}
	}
	return cloned
}

func (c *receiptCoordinator) commitReplicatedEdgeAdd(
	ctx context.Context,
	origin hlc.NodeID,
	seq uint64,
	ts hlc.Timestamp,
	pending *pendingMutation,
) error {
	if err := ctx.Err(); err != nil {
		return rpcwire.ContextError(err)
	}
	e, ok := pending.receipt.(*graphAddEffectEnvelope)
	if !ok || e == nil || !e.receiptBearing() ||
		e.Origin != origin || e.OriginSeq != seq || e.HLC != ts {
		return connect.NewError(connect.CodeInternal,
			errors.New("replication Edge Add receipt pending identity drift"))
	}
	s := c.service
	pub := stagedPublication{service: s}
	defer pub.leave()
	if err := pub.admitPeer(ctx, c.store, e, e.Receipts, ts); err != nil {
		return err
	}
	graphTx, err := c.beginReceiptEdgeAdd(ctx, receiptEdgeAddGraphItems(e), ts, nil)
	if err != nil {
		return searchIndexWriteError(err)
	}
	pub.graph = graphTx
	localEnvelope := &graphAddEffectEnvelope{
		NamespaceFormat:    e.NamespaceFormat,
		NoEndpointCreation: e.NoEndpointCreation,
		Origin:             origin, OriginSeq: seq, HLC: ts, Epoch: e.Epoch,
		PolicyFingerprint: e.PolicyFingerprint,
		Original:          cloneReceiptEdges(e.Original),
		ContribIDs:        append([]graphcache.ContribID(nil), e.ContribIDs...),
		AcceptedIndexes:   edgeAddAcceptedIndexes(graphTx.Result()),
		Receipts:          cloneMutationReceipts(e.Receipts),
	}

	if err := validateGraphAddEffectEnvelope(localEnvelope); err != nil {
		return connect.NewError(connect.CodeInternal,
			fmt.Errorf("replication Edge Add receipt relay envelope: %w", err))
	}
	if err := s.validateReplicationFrame(localEnvelope); err != nil {
		return err
	}
	if prior, ok := pending.localReceipt.(*graphAddEffectEnvelope); ok &&
		prior.receiptBearing() && slices.Equal(prior.AcceptedIndexes, localEnvelope.AcceptedIndexes) {
		localEnvelope = prior
	}
	return pub.publishReceipt(ctx, seq, ts, localEnvelope, nil, pending)
}

func (c *receiptCoordinator) beginReceiptEdgeAdd(ctx context.Context, items []graphcache.EdgeItem[string], ts hlc.Timestamp, admission *graphcache.WriteAdmission) (*graphcache.EdgeAddTransaction[string, *pb.Vertex], error) {
	if c.service.cleanStoredGraphLocked() == c.cache {
		return c.cache.BeginStoredEdgeAdd(ctx, items, ts, admission)
	}
	if admission == nil {
		return c.cache.BeginReplicatedEdgeAdd(items, ts)
	}
	return c.cache.BeginEdgeAdd(items, ts, admission)
}
