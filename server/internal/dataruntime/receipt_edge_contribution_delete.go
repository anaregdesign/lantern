package dataruntime

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/rpcwire"
)

type receiptEdgeContributionDeleteItem struct {
	ID        mutationreceipt.ID
	Tail      string
	Head      string
	ContribID graphcache.ContribID
}

type receiptEdgeContributionDeleteCall struct {
	Group mutationreceipt.GroupID
	Items []receiptEdgeContributionDeleteItem
}

type edgeContributionDeleteReceiptEnvelope struct {
	NamespaceFormat     string
	Origin              hlc.NodeID
	OriginSeq           uint64
	HLC                 hlc.Timestamp
	Epoch               mutationreceipt.Epoch
	PolicyFingerprint   [32]byte
	TombstoneExpiration time.Time
	OriginalKeys        []graphcache.EdgeContributionKey[string]
	Accepted            []graphcache.IndexedEdgeContributionDelete[string]
	Receipts            []mutationreceipt.Receipt
}

func (s *Executor) commitPublicReceiptEdgeContributionDelete(
	ctx context.Context,
	request *pb.DeleteEdgeContributionsRequest,
) (*pb.DeleteEdgeContributionsResponse, error) {
	runtime, release, err := s.acquirePublicReceiptRuntime()
	if err != nil {
		return nil, err
	}
	defer release()

	contributions := request.GetContributions()
	group, ids, err := s.validatePublicReceiptContext(
		runtime, request.GetReceiptContext(), len(contributions), "contributions",
	)
	if err != nil {
		return nil, err
	}
	items := make([]receiptEdgeContributionDeleteItem, len(contributions))
	for i, id := range ids {
		key := contributions[i]
		if key == nil {
			return nil, invalidReceiptRequest(fmt.Errorf("contributions[%d] is nil", i))
		}
		if len(key.GetContribId()) != len(graphcache.ContribID{}) {
			return nil, invalidReceiptRequest(fmt.Errorf("contributions[%d].contrib_id must be 24 bytes", i))
		}
		var contribID graphcache.ContribID
		copy(contribID[:], key.GetContribId())
		items[i] = receiptEdgeContributionDeleteItem{
			ID: id, Tail: key.GetTail(), Head: key.GetHead(), ContribID: contribID,
		}
	}
	return s.receipts.commitEdgeContributionDelete(ctx, receiptEdgeContributionDeleteCall{
		Group: group, Items: items,
	})
}

func edgeContributionDeleteDigest(key graphcache.EdgeContributionKey[string], namespace ...string) [32]byte {
	logical, err := receiptLogicalKey(key.Tail, namespace)
	if err != nil {
		return [32]byte{}
	}
	key.Tail = logical

	logical, err = receiptLogicalKey(key.Head, namespace)
	if err != nil {
		return [32]byte{}
	}
	key.Head = logical

	canonical := make([]byte, 0, 1+8+len(key.Tail)+8+len(key.Head)+8+len(key.ContribID))
	canonical = append(canonical, byte(mutationreceipt.DeleteEdgeContribution))
	canonical = appendReceiptCanonicalString(canonical, key.Tail)
	canonical = appendReceiptCanonicalString(canonical, key.Head)
	canonical = appendReceiptCanonicalBytes(canonical, key.ContribID[:])
	return mutationreceipt.IntentDigest(canonical)
}

func prepareEdgeContributionDeleteReceiptCall(
	call receiptEdgeContributionDeleteCall,
	namespace ...string,
) ([]graphcache.EdgeContributionKey[string], []mutationreceipt.Intent, error) {
	if len(call.Items) == 0 || len(call.Items) > math.MaxInt32 ||
		call.Group == (mutationreceipt.GroupID{}) {
		return nil, nil, invalidReceiptRequest(mutationreceipt.ErrInvalidBatch)
	}
	keys := make([]graphcache.EdgeContributionKey[string], len(call.Items))
	intents := make([]mutationreceipt.Intent, len(call.Items))
	for i, item := range call.Items {
		key := graphcache.EdgeContributionKey[string]{
			Tail: item.Tail, Head: item.Head, ContribID: item.ContribID,
		}
		if key.Tail == "" || key.Head == "" || !utf8.ValidString(key.Tail) ||
			!utf8.ValidString(key.Head) || key.ContribID.IsZero() {
			return nil, nil, invalidReceiptRequest(fmt.Errorf(
				"contributions[%d] must have nonempty UTF-8 endpoints and a nonzero 24-byte ContribID", i,
			))
		}
		keys[i] = key
		intents[i] = mutationreceipt.Intent{
			ID: item.ID, Group: call.Group, Index: uint32(i),
			Count: uint32(len(call.Items)), Kind: mutationreceipt.DeleteEdgeContribution,
			Digest: edgeContributionDeleteDigest(key, namespace...),
		}
		if len(namespace) > 0 {
			resource, err := receiptResourceIdentity(namespace[0], key.Tail, key.Head)
			if err != nil {
				return nil, nil, invalidReceiptRequest(err)
			}
			intents[i].Resource = resource
		}
	}
	return keys, intents, nil
}

func receiptEdgeContributionDeleteResponse(
	receipts []mutationreceipt.Receipt,
) (*pb.DeleteEdgeContributionsResponse, error) {
	outcomes := make([]bool, len(receipts))
	for i, receipt := range receipts {
		if receipt.Kind != mutationreceipt.DeleteEdgeContribution ||
			len(receipt.Result) != 1 || receipt.Result[0] > 1 {
			return nil, connect.NewError(connect.CodeInternal,
				fmt.Errorf("receipt contribution Delete item %d has invalid original result", i))
		}
		outcomes[i] = receipt.Result[0] == 1
	}
	deleted, err := checkedDeleteOutcomes(outcomes, len(receipts))
	if err != nil {
		return nil, err
	}
	return &pb.DeleteEdgeContributionsResponse{Deleted: deleted, Existed: outcomes}, nil
}

func (c *receiptCoordinator) commitEdgeContributionDelete(
	ctx context.Context,
	call receiptEdgeContributionDeleteCall,
	namespace ...string,
) (*pb.DeleteEdgeContributionsResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, rpcwire.ContextError(err)
	}
	keys, intents, err := prepareEdgeContributionDeleteReceiptCall(call, c.service.namespaceFormat)
	if err != nil {
		return nil, err
	}
	if err := validateReceiptEdgeContributionDeleteWALRequestCapacity(keys); err != nil {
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
		return receiptEdgeContributionDeleteResponse(prior)
	}
	origin, seq := pub.origin, pub.seq
	ts, expiration, err := s.sampleDeleteStamp()
	if err != nil {
		return nil, err
	}
	var graphTx *graphcache.EdgeContributionDeleteTransaction[string, *pb.Vertex]
	if s.storedEdgeGraphLocked() == c.cache {
		graphTx, err = c.cache.PrepareStoredEdgeContributionDelete(ctx, keys, ts, expiration)
	} else {
		graphTx, err = c.cache.PrepareEdgeContributionDelete(keys, ts, expiration)
	}
	if err != nil {
		return nil, writeError(err)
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
	envelope := &edgeContributionDeleteReceiptEnvelope{
		NamespaceFormat: s.namespaceFormat,
		Origin:          origin, OriginSeq: seq, HLC: ts,
		Epoch: c.store.Epoch(), PolicyFingerprint: c.store.PolicyFingerprint(),
		TombstoneExpiration: expiration,
		OriginalKeys:        append([]graphcache.EdgeContributionKey[string](nil), keys...),
		Accepted:            graphcache.AcceptedDeletes(keys, result),
		Receipts:            receipts,
	}
	if _, err := validateReceiptEdgeContributionDeleteWALEnvelope(envelope); err != nil {
		if errors.Is(err, errReceiptEdgeContributionDeleteWALCapacity) {
			return nil, connect.NewError(connect.CodeResourceExhausted, err)
		}
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	if err := s.validateReplicationFrame(envelope); err != nil {
		return nil, err
	}
	if err := s.validateReplicationRelayFrame(envelope); err != nil {
		return nil, err
	}
	if err := pub.publishReceipt(ctx, seq, ts, envelope, applyReceiptDelete(graphTx.Apply), nil); err != nil {
		return nil, err
	}
	return &pb.DeleteEdgeContributionsResponse{Deleted: deleted, Existed: existed}, nil
}

func (c *receiptCoordinator) validateReplicatedEdgeContributionDelete(
	e *edgeContributionDeleteReceiptEnvelope,
) error {
	if e == nil {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("replication contribution Delete receipt envelope is nil"))
	}
	localWall, err := c.validatePeerReceipts(e.Epoch, e.PolicyFingerprint, e.HLC, e.Receipts)
	if err != nil {
		return err
	}
	if err := c.service.validateReceiptTombstoneDeadline(e.HLC, e.TombstoneExpiration, localWall); err != nil {
		return connect.NewError(connect.CodeInvalidArgument,
			fmt.Errorf("replication contribution Delete tombstone: %w", err))
	}
	return nil
}

func (c *receiptCoordinator) commitReplicatedEdgeContributionDelete(
	ctx context.Context,
	origin hlc.NodeID,
	seq uint64,
	ts hlc.Timestamp,
	pending *pendingMutation,
) error {
	if err := ctx.Err(); err != nil {
		return rpcwire.ContextError(err)
	}
	e, ok := pending.receipt.(*edgeContributionDeleteReceiptEnvelope)
	if !ok || e == nil || e.Origin != origin || e.OriginSeq != seq || e.HLC != ts {
		return connect.NewError(connect.CodeInternal,
			errors.New("replication contribution Delete pending identity drift"))
	}
	s := c.service
	pub := stagedPublication{service: s}
	defer pub.leave()
	if err := pub.admitPeer(ctx, c.store, e, e.Receipts, ts); err != nil {
		return err
	}
	var err error
	var graphTx *graphcache.EdgeContributionDeleteTransaction[string, *pb.Vertex]
	if s.storedEdgeGraphLocked() == c.cache {
		graphTx, err = c.cache.PrepareStoredReplicatedEdgeContributionDelete(ctx, e.OriginalKeys, ts, e.TombstoneExpiration)
	} else {
		graphTx, err = c.cache.PrepareReplicatedEdgeContributionDelete(e.OriginalKeys, ts, e.TombstoneExpiration)
	}
	if err != nil {
		return writeError(err)
	}
	pub.graph = graphTx
	result := graphTx.Result()
	localEnvelope := &edgeContributionDeleteReceiptEnvelope{
		NamespaceFormat: e.NamespaceFormat,
		Origin:          origin, OriginSeq: seq, HLC: ts,
		Epoch: e.Epoch, PolicyFingerprint: e.PolicyFingerprint,
		TombstoneExpiration: e.TombstoneExpiration,
		OriginalKeys:        append([]graphcache.EdgeContributionKey[string](nil), e.OriginalKeys...),
		Accepted:            graphcache.AcceptedDeletes(e.OriginalKeys, result),
		Receipts:            cloneMutationReceipts(e.Receipts),
	}

	if _, err := validateReceiptEdgeContributionDeleteWALEnvelope(localEnvelope); err != nil {
		if errors.Is(err, errReceiptEdgeContributionDeleteWALCapacity) {
			return connect.NewError(connect.CodeResourceExhausted, err)
		}
		return connect.NewError(connect.CodeInternal,
			fmt.Errorf("replication contribution Delete receipt relay envelope: %w", err))
	}
	if err := s.validateReplicationFrame(localEnvelope); err != nil {
		return err
	}
	if prior, ok := pending.localReceipt.(*edgeContributionDeleteReceiptEnvelope); ok &&
		sameReceiptEdgeContributionDeleteIntent(prior, localEnvelope) &&
		slices.Equal(prior.Accepted, localEnvelope.Accepted) {
		localEnvelope = prior
	}
	return pub.publishReceipt(ctx, seq, ts, localEnvelope, applyReceiptDelete(graphTx.Apply), pending)
}

func maximalReceiptEdgeContributionDeleteEnvelope(
	e *edgeContributionDeleteReceiptEnvelope,
) *edgeContributionDeleteReceiptEnvelope {
	maximal := &edgeContributionDeleteReceiptEnvelope{
		NamespaceFormat: e.NamespaceFormat,
		Origin:          e.Origin, OriginSeq: e.OriginSeq, HLC: e.HLC,
		Epoch: e.Epoch, PolicyFingerprint: e.PolicyFingerprint,
		TombstoneExpiration: e.TombstoneExpiration,
		OriginalKeys:        append([]graphcache.EdgeContributionKey[string](nil), e.OriginalKeys...),
		Accepted:            make([]graphcache.IndexedEdgeContributionDelete[string], len(e.OriginalKeys)),
		Receipts:            cloneMutationReceipts(e.Receipts),
	}
	for i, key := range maximal.OriginalKeys {
		maximal.Accepted[i] = graphcache.IndexedEdgeContributionDelete[string]{Index: i, Key: key}
	}

	return maximal
}
