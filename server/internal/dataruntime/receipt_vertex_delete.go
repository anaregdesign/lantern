package dataruntime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/prototime"
	"github.com/anaregdesign/lantern/server/internal/rpcwire"
)

type receiptVertexDeleteItem struct {
	ID  mutationreceipt.ID
	Key string
}

type receiptVertexDeleteCall struct {
	Group mutationreceipt.GroupID
	Items []receiptVertexDeleteItem
}

type vertexDeleteReceiptEnvelope struct {
	NamespaceFormat     string
	Origin              hlc.NodeID
	OriginSeq           uint64
	HLC                 hlc.Timestamp
	Epoch               mutationreceipt.Epoch
	PolicyFingerprint   [32]byte
	TombstoneExpiration time.Time
	OriginalKeys        []string
	Accepted            []graphcache.IndexedVertexDelete[string]
	Receipts            []mutationreceipt.Receipt
}

func (s *Executor) commitPublicReceiptVertexDelete(
	ctx context.Context,
	request *pb.DeleteVerticesRequest,
) (*pb.DeleteVerticesResponse, error) {
	runtime, release, err := s.acquirePublicReceiptRuntime()
	if err != nil {
		return nil, err
	}
	defer release()

	keys := request.GetKeys()
	group, ids, err := s.validatePublicReceiptContext(
		runtime,
		request.GetReceiptContext(),
		len(keys),
		"keys",
	)
	if err != nil {
		return nil, err
	}
	items := make([]receiptVertexDeleteItem, len(keys))
	for i, id := range ids {
		items[i] = receiptVertexDeleteItem{ID: id, Key: keys[i]}
	}
	return s.receipts.commitVertexDelete(ctx, receiptVertexDeleteCall{
		Group: group, Items: items,
	})
}

func vertexDeleteDigest(key string, namespace ...string) [32]byte {
	logical, err := receiptLogicalKey(key, namespace)
	if err != nil {
		return [32]byte{}
	}
	key = logical

	canonical := []byte{byte(mutationreceipt.DeleteVertex)}
	canonical = appendReceiptCanonicalString(canonical, key)
	return mutationreceipt.IntentDigest(canonical)
}

func prepareVertexDeleteReceiptCall(
	call receiptVertexDeleteCall,
	namespace ...string,
) ([]string, []mutationreceipt.Intent, error) {
	if len(call.Items) == 0 || len(call.Items) > receiptVertexWALMaxItems ||
		call.Group == (mutationreceipt.GroupID{}) {
		return nil, nil, connect.NewError(connect.CodeInvalidArgument, mutationreceipt.ErrInvalidBatch)
	}
	keys := make([]string, len(call.Items))
	intents := make([]mutationreceipt.Intent, len(call.Items))
	for i, item := range call.Items {
		if item.Key == "" || !utf8.ValidString(item.Key) || len(item.Key) > receiptVertexWALMaxBytes {
			return nil, nil, connect.NewError(connect.CodeInvalidArgument,
				errors.New("vertex Delete identity must be nonempty UTF-8"))
		}
		keys[i] = item.Key
		intents[i] = mutationreceipt.Intent{
			ID: item.ID, Group: call.Group, Index: uint32(i), Count: uint32(len(call.Items)),
			Kind: mutationreceipt.DeleteVertex, Digest: vertexDeleteDigest(item.Key, namespace...),
		}
		if len(namespace) > 0 {
			resource, err := receiptResourceIdentity(namespace[0], item.Key, "")
			if err != nil {
				return nil, nil, invalidReceiptRequest(err)
			}
			intents[i].Resource = resource
		}
	}
	return keys, intents, nil
}

func receiptVertexDeleteResponse(
	receipts []mutationreceipt.Receipt,
) (*pb.DeleteVerticesResponse, error) {
	outcomes := make([]bool, len(receipts))
	for i, receipt := range receipts {
		if len(receipt.Result) != 1 || receipt.Result[0] > 1 {
			return nil, connect.NewError(connect.CodeInternal,
				fmt.Errorf("receipt Vertex Delete item %d has invalid original result", i))
		}
		outcomes[i] = receipt.Result[0] == 1
	}
	deleted, err := checkedDeleteOutcomes(outcomes, len(receipts))
	if err != nil {
		return nil, err
	}
	return &pb.DeleteVerticesResponse{Deleted: deleted, Existed: outcomes}, nil
}

func (c *receiptCoordinator) commitVertexDelete(
	ctx context.Context,
	call receiptVertexDeleteCall,
	namespace ...string,
) (*pb.DeleteVerticesResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, rpcwire.ContextError(err)
	}
	keys, intents, err := prepareVertexDeleteReceiptCall(call, c.service.namespaceFormat)
	if err != nil {
		return nil, err
	}
	if err := validateReceiptVertexDeleteWALRequestCapacity(keys); err != nil {
		return nil, connect.NewError(connect.CodeResourceExhausted, err)
	}
	s := c.service
	pub := stagedPublication{service: s}
	defer pub.leave()
	prior, err := pub.admitLocal(ctx, c.store, intents, 0, 0)
	if err != nil {
		return nil, err
	}
	if prior != nil {
		return receiptVertexDeleteResponse(prior)
	}
	origin, seq := pub.origin, pub.seq
	ts, expiration, err := s.sampleDeleteStamp()
	if err != nil {
		return nil, err
	}
	releaseSearch, err := s.holdDiskSearchAdmission(ctx)
	if err != nil {
		return nil, rpcwire.ContextError(err)
	}
	pub.releaseSearch = releaseSearch
	begin := c.cache.BeginVertexDeleteContext
	if s.cleanStoredGraphLocked() == c.cache && c.cache.UsesSettledUnprojectedEdgeHeaders() {
		begin = c.cache.BeginStoredVertexDeleteContext
	}
	graphTx, err := begin(ctx, keys, ts, expiration)
	if err != nil {
		return nil, localVertexStageWriteError(err)
	}
	pub.graph = graphTx
	result := graphTx.Result()
	existed := result.Existed()
	deleted, err := checkedDeleteOutcomes(existed, len(keys))
	if err != nil {
		return nil, err
	}
	results := make([][]byte, len(keys))
	for i, existed := range existed {
		if existed {
			results[i] = []byte{1}
		} else {
			results[i] = []byte{0}
		}
	}
	receipts, err := pub.recordResults(results, nil)
	if err != nil {
		return nil, err
	}
	envelope := &vertexDeleteReceiptEnvelope{
		NamespaceFormat: s.namespaceFormat,
		Origin:          origin, OriginSeq: seq, HLC: ts,
		Epoch: c.store.Epoch(), PolicyFingerprint: c.store.PolicyFingerprint(),
		TombstoneExpiration: expiration,
		OriginalKeys:        append([]string(nil), keys...),
		Accepted:            graphcache.AcceptedDeletes(keys, result),
		Receipts:            receipts,
	}

	if _, err := validateReceiptVertexDeleteWALEnvelope(envelope); err != nil {
		if errors.Is(err, errReceiptVertexDeleteWireCapacity) {
			return nil, s.replicationFrameCapacityError(err)
		}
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
	return &pb.DeleteVerticesResponse{Deleted: deleted, Existed: existed}, nil
}

func (c *receiptCoordinator) validateReplicatedVertexDelete(
	e *vertexDeleteReceiptEnvelope,
) error {
	if e == nil {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("replication receipt envelope is nil"))
	}
	localWall, err := c.validatePeerReceipts(e.Epoch, e.PolicyFingerprint, e.HLC, e.Receipts)
	if err != nil {
		return err
	}
	if err := c.service.validateReceiptTombstoneDeadline(e.HLC, e.TombstoneExpiration, localWall); err != nil {
		return connect.NewError(connect.CodeInvalidArgument,
			fmt.Errorf("replication receipt tombstone: %w", err))
	}
	return nil
}

func (c *receiptCoordinator) commitReplicatedVertexDelete(
	ctx context.Context,
	origin hlc.NodeID,
	seq uint64,
	ts hlc.Timestamp,
	pending *pendingMutation,
) error {
	if err := ctx.Err(); err != nil {
		return rpcwire.ContextError(err)
	}
	e, ok := pending.receipt.(*vertexDeleteReceiptEnvelope)
	if !ok || e == nil || e.Origin != origin || e.OriginSeq != seq || e.HLC != ts {
		return connect.NewError(connect.CodeInternal,
			errors.New("replication Vertex Delete receipt pending identity drift"))
	}
	s := c.service
	pub := stagedPublication{service: s}
	defer pub.leave()
	if err := pub.admitPeer(ctx, c.store, e, e.Receipts, ts); err != nil {
		return err
	}
	begin := c.cache.BeginReplicatedVertexDeleteContext
	if c.cache.OmitsPermanentIsolatedVertices() && s.cleanStoredGraphLocked() == c.cache {
		begin = c.cache.BeginStoredReplicatedVertexDeleteContext
	}
	graphTx, err := begin(ctx, e.OriginalKeys, ts, e.TombstoneExpiration)
	if err != nil {
		return localVertexStageWriteError(err)
	}
	pub.graph = graphTx
	result := graphTx.Result()
	localEnvelope := &vertexDeleteReceiptEnvelope{
		NamespaceFormat: e.NamespaceFormat,
		Origin:          origin, OriginSeq: seq, HLC: ts, Epoch: e.Epoch,
		PolicyFingerprint: e.PolicyFingerprint, TombstoneExpiration: e.TombstoneExpiration,
		OriginalKeys: append(make([]string, 0, len(e.OriginalKeys)), e.OriginalKeys...),
		Accepted:     graphcache.AcceptedDeletes(e.OriginalKeys, result),
		Receipts:     cloneMutationReceipts(e.Receipts),
	}

	if _, err := validateReceiptVertexDeleteWALEnvelope(localEnvelope); err != nil {
		return connect.NewError(connect.CodeInternal,
			fmt.Errorf("replication Vertex Delete receipt relay envelope: %w", err))
	}
	if err := s.validateReplicationFrame(localEnvelope); err != nil {
		return err
	}
	if prior, ok := pending.localReceipt.(*vertexDeleteReceiptEnvelope); ok &&
		slices.Equal(prior.Accepted, localEnvelope.Accepted) {
		localEnvelope = prior
	}

	return pub.publishReceipt(ctx, seq, ts, localEnvelope, nil, pending)
}

func maximalReceiptVertexDeleteEnvelope(
	e *vertexDeleteReceiptEnvelope,
) *vertexDeleteReceiptEnvelope {
	maximal := &vertexDeleteReceiptEnvelope{
		NamespaceFormat:     e.NamespaceFormat,
		Origin:              e.Origin,
		OriginSeq:           e.OriginSeq,
		HLC:                 e.HLC,
		Epoch:               e.Epoch,
		PolicyFingerprint:   e.PolicyFingerprint,
		TombstoneExpiration: e.TombstoneExpiration,
		OriginalKeys:        append([]string(nil), e.OriginalKeys...),
		Accepted:            make([]graphcache.IndexedVertexDelete[string], len(e.OriginalKeys)),
		Receipts:            cloneMutationReceipts(e.Receipts),
	}
	for i, key := range maximal.OriginalKeys {
		maximal.Accepted[i] = graphcache.IndexedVertexDelete[string]{Index: i, Key: key}
	}

	return maximal
}

func sameReceiptVertexDeleteIntent(a, b *vertexDeleteReceiptEnvelope) bool {
	if a == nil || b == nil || a.Origin != b.Origin || a.OriginSeq != b.OriginSeq ||
		a.HLC != b.HLC || a.Epoch != b.Epoch || a.PolicyFingerprint != b.PolicyFingerprint ||
		!a.TombstoneExpiration.Equal(b.TombstoneExpiration) ||
		!slices.Equal(a.OriginalKeys, b.OriginalKeys) || len(a.Receipts) != len(b.Receipts) {
		return false
	}
	for i := range a.Receipts {
		ar, br := a.Receipts[i], b.Receipts[i]
		if ar.Intent != br.Intent || ar.DeadlineMillis != br.DeadlineMillis ||
			!bytes.Equal(ar.Result, br.Result) {
			return false
		}
	}
	return true
}

func (e *vertexDeleteReceiptEnvelope) GraphMutation() *pb.Mutation {
	keys := make([]string, len(e.Accepted))
	for i, item := range e.Accepted {
		keys[i] = item.Key
	}
	return &pb.Mutation{
		NamespaceFormat: e.NamespaceFormat,
		Origin:          append([]byte(nil), e.Origin[:]...), Seq: e.OriginSeq, Hlc: prototime.EncodeHLC(e.HLC),
		Op: &pb.MutationOp{Op: &pb.MutationOp_DeleteVertices{
			DeleteVertices: &pb.DeleteVerticesRequest{Keys: keys},
		}},
		TombstoneExpiration: timestamppb.New(e.TombstoneExpiration),
	}
}
