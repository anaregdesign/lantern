package dataruntime

import (
	"context"
	"encoding/binary"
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

// receiptCoordinator is the receipt commit infrastructure. The
// certified durable runtime binds it after the service has its tombstone
// policy; the final activation barrier controls public access.
type receiptEdgeDeleteItem struct {
	ID   mutationreceipt.ID
	Tail string
	Head string
}

type receiptEdgeDeleteCall struct {
	Group mutationreceipt.GroupID
	Items []receiptEdgeDeleteItem
}

func (s *Executor) commitPublicReceiptEdgeDelete(
	ctx context.Context,
	request *pb.DeleteEdgesRequest,
) (*pb.DeleteEdgesResponse, error) {
	runtime, release, err := s.acquirePublicReceiptRuntime()
	if err != nil {
		return nil, err
	}
	defer release()

	edges := request.GetEdges()
	group, ids, err := s.validatePublicReceiptContext(
		runtime,
		request.GetReceiptContext(),
		len(edges),
		"edges",
	)
	if err != nil {
		return nil, err
	}

	items := make([]receiptEdgeDeleteItem, len(edges))
	for i, id := range ids {
		edge := edges[i]
		if edge == nil {
			return nil, invalidReceiptRequest(fmt.Errorf("edges[%d] is nil", i))
		}
		items[i] = receiptEdgeDeleteItem{
			ID: id, Tail: edge.GetTail(), Head: edge.GetHead(),
		}
	}
	return s.receipts.commitEdgeDelete(ctx, receiptEdgeDeleteCall{
		Group: group,
		Items: items,
	})
}

// edgeDeleteReceiptEnvelope is one owned WAL payload. OriginalKeys and
// Receipts retain request index and original result; Accepted records only
// causally admitted graph transitions. GraphMutation projects those transitions
// for the coordinator. Subscribe projects the full owned
// envelope as a receipt-bearing wire arm and refuses unadvertised full-stream
// consumers. Peer apply consumes the envelope when this private coordinator is
// bound. Graph-only Snapshot/BackupSnapshot remain receipt-unaware; the
// certified RECEIPT source captures this state through its separate path.
type edgeDeleteReceiptEnvelope struct {
	NamespaceFormat     string
	Origin              hlc.NodeID
	OriginSeq           uint64
	HLC                 hlc.Timestamp
	Epoch               mutationreceipt.Epoch
	PolicyFingerprint   [32]byte
	TombstoneExpiration time.Time
	OriginalKeys        []graphcache.EdgeKey[string]
	Accepted            []graphcache.IndexedEdgeDelete[string]
	Receipts            []mutationreceipt.Receipt
}

// edgeDeleteDigest encodes the validated semantic intent, independent of
// protobuf serialization and unknown fields. The Store separately binds the
// logical-call group, index, and count to each operation ID.
func edgeDeleteDigest(tail, head string, namespace ...string) [32]byte {
	logical, err := receiptLogicalKey(tail, namespace)
	if err != nil {
		return [32]byte{}
	}
	tail = logical

	logical, err = receiptLogicalKey(head, namespace)
	if err != nil {
		return [32]byte{}
	}
	head = logical

	canonical := make([]byte, 0, 1+8+len(tail)+8+len(head))
	canonical = append(canonical, byte(mutationreceipt.DeleteEdge))
	var length [8]byte
	binary.BigEndian.PutUint64(length[:], uint64(len(tail)))
	canonical = append(canonical, length[:]...)
	canonical = append(canonical, tail...)
	binary.BigEndian.PutUint64(length[:], uint64(len(head)))
	canonical = append(canonical, length[:]...)
	canonical = append(canonical, head...)
	return mutationreceipt.IntentDigest(canonical)
}

func prepareEdgeDeleteReceiptCall(call receiptEdgeDeleteCall, namespace ...string) ([]graphcache.EdgeKey[string], []mutationreceipt.Intent, error) {
	if len(call.Items) == 0 || len(call.Items) > math.MaxInt32 || call.Group == (mutationreceipt.GroupID{}) {
		return nil, nil, connect.NewError(connect.CodeInvalidArgument, mutationreceipt.ErrInvalidBatch)
	}
	keys := make([]graphcache.EdgeKey[string], len(call.Items))
	intents := make([]mutationreceipt.Intent, len(call.Items))
	for i, item := range call.Items {
		if item.Tail == "" || item.Head == "" || !utf8.ValidString(item.Tail) || !utf8.ValidString(item.Head) {
			return nil, nil, connect.NewError(connect.CodeInvalidArgument, errors.New("edge Delete identity must be nonempty UTF-8"))
		}
		keys[i] = graphcache.EdgeKey[string]{Tail: item.Tail, Head: item.Head}
		intents[i] = mutationreceipt.Intent{
			ID: item.ID, Group: call.Group, Index: uint32(i), Count: uint32(len(call.Items)),
			Kind: mutationreceipt.DeleteEdge, Digest: edgeDeleteDigest(item.Tail, item.Head, namespace...),
		}
		if len(namespace) > 0 {
			resource, err := receiptResourceIdentity(namespace[0], item.Tail, item.Head)
			if err != nil {
				return nil, nil, invalidReceiptRequest(err)
			}
			intents[i].Resource = resource
		}
	}
	return keys, intents, nil
}

func receiptDeleteResponse(receipts []mutationreceipt.Receipt) (*pb.DeleteEdgesResponse, error) {
	outcomes := make([]bool, len(receipts))
	for i, receipt := range receipts {
		if len(receipt.Result) != 1 || receipt.Result[0] > 1 {
			return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("receipt Edge Delete item %d has invalid original result", i))
		}
		outcomes[i] = receipt.Result[0] == 1
	}
	deleted, err := checkedDeleteOutcomes(outcomes, len(receipts))
	if err != nil {
		return nil, err
	}
	return &pb.DeleteEdgesResponse{Deleted: deleted, Existed: outcomes}, nil
}

func receiptStoreError(err error) error {
	switch {
	case errors.Is(err, mutationreceipt.ErrInvalidID), errors.Is(err, mutationreceipt.ErrInvalidBatch),
		errors.Is(err, mutationreceipt.ErrIntentConflict), errors.Is(err, mutationreceipt.ErrContributionConflict):
		return connect.NewError(connect.CodeInvalidArgument, err)
	case errors.Is(err, mutationreceipt.ErrNoLongerProvable), errors.Is(err, mutationreceipt.ErrNotFresh),
		errors.Is(err, mutationreceipt.ErrPartialEnvelope), errors.Is(err, mutationreceipt.ErrInvalidClock):
		return connect.NewError(connect.CodeFailedPrecondition, err)
	case errors.Is(err, mutationreceipt.ErrCapacity):
		return connect.NewError(connect.CodeResourceExhausted, err)
	default:
		return connect.NewError(connect.CodeInternal, err)
	}
}

func receiptClockFloor(tx *mutationreceipt.Tx) (hlc.Timestamp, error) {
	millis, err := tx.ClockHighWaterMillis()
	if err != nil {
		return hlc.Timestamp{}, err
	}
	if millis < 0 || millis > math.MaxInt64/int64(time.Millisecond) {
		return hlc.Timestamp{}, mutationreceipt.ErrInvalidClock
	}
	return hlc.Timestamp{WallNs: millis * int64(time.Millisecond)}, nil
}

// commitEdgeDelete serializes one logical call under the executor publication cut. The
// lock order is executor -> receipt origin cut -> Store -> GraphCache -> origin
// tracker -> Log. Every allocating/fallible graph and receipt step completes
// before WAL.Write. The post-ring callback only releases already-staged
// locks, after the matching log entry is installed and before dispatcher
// handoff can block. The service gate releases last. LocalSeq shares the
// receipt origin cut. This is an in-process prerequisite, not a durable or
// multi-replica guarantee; raw Core APIs cannot fail closed on an
// indeterminate WAL outcome because most return no error.
func (c *receiptCoordinator) commitEdgeDelete(ctx context.Context, call receiptEdgeDeleteCall) (*pb.DeleteEdgesResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, rpcwire.ContextError(err)
	}
	keys, intents, err := prepareEdgeDeleteReceiptCall(call, c.service.namespaceFormat)
	if err != nil {
		return nil, err
	}
	if err := validateReceiptEdgeDeleteWALRequestCapacity(keys); err != nil {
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
		return receiptDeleteResponse(prior)
	}
	origin, seq := pub.origin, pub.seq
	ts, expiration, err := s.sampleDeleteStamp()
	if err != nil {
		return nil, err
	}
	graphTx, err := c.prepareReceiptEdgeDelete(ctx, keys, ts, expiration, true)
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
	envelope := &edgeDeleteReceiptEnvelope{
		NamespaceFormat: s.namespaceFormat,
		Origin:          origin, OriginSeq: seq, HLC: ts,
		Epoch: c.store.Epoch(), PolicyFingerprint: c.store.PolicyFingerprint(),
		TombstoneExpiration: expiration,
		OriginalKeys:        append([]graphcache.EdgeKey[string](nil), keys...),
		Accepted:            graphcache.AcceptedDeletes(keys, result),
		Receipts:            receipts,
	}
	if _, err := validateReceiptEdgeDeleteWALEnvelope(envelope); err != nil {
		if errors.Is(err, errReceiptEdgeDeleteWALCapacity) {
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
	return &pb.DeleteEdgesResponse{Deleted: deleted, Existed: existed}, nil
}

func (c *receiptCoordinator) validateReplicatedEdgeDelete(e *edgeDeleteReceiptEnvelope) error {
	if e == nil {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("replication receipt envelope is nil"))
	}
	localWall, err := c.validatePeerReceipts(e.Epoch, e.PolicyFingerprint, e.HLC, e.Receipts)
	if err != nil {
		return err
	}
	if err := c.service.validateReceiptTombstoneDeadline(e.HLC, e.TombstoneExpiration, localWall); err != nil {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("replication receipt tombstone: %w", err))
	}
	return nil
}

// commitReplicated runs under replicationCutMu and pendingMu for the next
// contiguous origin sequence. Store admission precedes graph staging, so a
// capacity stall leaves the exact queued envelope untouched and retryable.
// The incoming accepted bits are deliberately ignored: this receiver stages
// every original key and relays the accepted set returned by that local cut.
func (c *receiptCoordinator) commitReplicatedEdgeDelete(
	ctx context.Context,
	origin hlc.NodeID,
	seq uint64,
	ts hlc.Timestamp,
	pending *pendingMutation,
) error {
	if err := ctx.Err(); err != nil {
		return rpcwire.ContextError(err)
	}
	e, ok := pending.receipt.(*edgeDeleteReceiptEnvelope)
	if !ok || e == nil || e.Origin != origin || e.OriginSeq != seq || e.HLC != ts {
		return connect.NewError(connect.CodeInternal, errors.New("replication receipt pending identity drift"))
	}
	s := c.service
	pub := stagedPublication{service: s}
	defer pub.leave()
	if err := pub.admitPeer(ctx, c.store, e, e.Receipts, ts); err != nil {
		return err
	}
	graphTx, err := c.prepareReceiptEdgeDelete(ctx, e.OriginalKeys, ts, e.TombstoneExpiration, false)
	if err != nil {
		return writeError(err)
	}
	pub.graph = graphTx
	result := graphTx.Result()
	localEnvelope := &edgeDeleteReceiptEnvelope{
		NamespaceFormat:     e.NamespaceFormat,
		Origin:              origin,
		OriginSeq:           seq,
		HLC:                 ts,
		Epoch:               e.Epoch,
		PolicyFingerprint:   e.PolicyFingerprint,
		TombstoneExpiration: e.TombstoneExpiration,
		OriginalKeys:        append([]graphcache.EdgeKey[string](nil), e.OriginalKeys...),
		Accepted:            graphcache.AcceptedDeletes(e.OriginalKeys, result),
		Receipts:            make([]mutationreceipt.Receipt, len(e.Receipts)),
	}
	for i, receipt := range e.Receipts {
		localEnvelope.Receipts[i] = receipt
		localEnvelope.Receipts[i].Result = append([]byte(nil), receipt.Result...)
	}

	if _, err := validateReceiptEdgeDeleteWALEnvelope(localEnvelope); err != nil {
		if errors.Is(err, errReceiptEdgeDeleteWALCapacity) {
			return connect.NewError(connect.CodeResourceExhausted, err)
		}
		return connect.NewError(connect.CodeInternal, fmt.Errorf("replication receipt relay envelope: %w", err))
	}
	if err := s.validateReplicationFrame(localEnvelope); err != nil {
		return err
	}
	if prior, ok := pending.localReceipt.(*edgeDeleteReceiptEnvelope); ok &&
		slices.Equal(prior.Accepted, localEnvelope.Accepted) {
		localEnvelope = prior
	}

	return pub.publishReceipt(ctx, seq, ts, localEnvelope, applyReceiptDelete(graphTx.Apply), pending)
}

func maximalReceiptEdgeDeleteEnvelope(
	e *edgeDeleteReceiptEnvelope,
) *edgeDeleteReceiptEnvelope {
	maximal := &edgeDeleteReceiptEnvelope{
		NamespaceFormat:     e.NamespaceFormat,
		Origin:              e.Origin,
		OriginSeq:           e.OriginSeq,
		HLC:                 e.HLC,
		Epoch:               e.Epoch,
		PolicyFingerprint:   e.PolicyFingerprint,
		TombstoneExpiration: e.TombstoneExpiration,
		OriginalKeys:        append([]graphcache.EdgeKey[string](nil), e.OriginalKeys...),
		Accepted:            make([]graphcache.IndexedEdgeDelete[string], len(e.OriginalKeys)),
		Receipts:            cloneMutationReceipts(e.Receipts),
	}
	for i, key := range maximal.OriginalKeys {
		maximal.Accepted[i] = graphcache.IndexedEdgeDelete[string]{Index: i, Key: key}
	}

	return maximal
}

func (c *receiptCoordinator) prepareReceiptEdgeDelete(ctx context.Context, keys []graphcache.EdgeKey[string], ts hlc.Timestamp, expiration time.Time, local bool) (*graphcache.EdgeDeleteTransaction[string, *pb.Vertex], error) {
	if c.service.cleanStoredGraphLocked() == c.cache {
		return c.cache.PrepareStoredEdgeDelete(ctx, keys, ts, expiration, local)
	}
	if local {
		return c.cache.PrepareEdgeDelete(keys, ts, expiration)
	}
	return c.cache.PrepareReplicatedEdgeDelete(keys, ts, expiration)
}
