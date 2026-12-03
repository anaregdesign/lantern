package dataruntime

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"
	"unicode/utf8"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/protoschema"
	"github.com/anaregdesign/lantern/server/internal/prototime"
	"github.com/anaregdesign/lantern/server/internal/rpcwire"
)

type receiptVertexPutItem struct {
	ID     mutationreceipt.ID
	Vertex *pb.Vertex
}

type receiptVertexPutCall struct {
	Group    mutationreceipt.GroupID
	Items    []receiptVertexPutItem
	IfAbsent bool
}

type vertexPutReceiptEnvelope struct {
	NamespaceFormat   string
	Origin            hlc.NodeID
	OriginSeq         uint64
	HLC               hlc.Timestamp
	Epoch             mutationreceipt.Epoch
	PolicyFingerprint [32]byte
	IfAbsent          bool
	Original          []*pb.Vertex
	Accepted          []admittedVertexPut
	Receipts          []mutationreceipt.Receipt
}

func (s *Executor) commitPublicReceiptVertexPut(
	ctx context.Context,
	request *pb.PutVerticesRequest,
) (*pb.PutVerticesResponse, error) {
	runtime, release, err := s.acquirePublicReceiptRuntime()
	if err != nil {
		return nil, err
	}
	defer release()

	vertices := request.GetVertices()
	group, ids, err := s.validatePublicReceiptContext(
		runtime,
		request.GetReceiptContext(),
		len(vertices),
		"vertices",
	)
	if err != nil {
		return nil, err
	}
	items := make([]receiptVertexPutItem, len(vertices))
	for i, id := range ids {
		items[i] = receiptVertexPutItem{ID: id, Vertex: vertices[i]}
	}
	return s.receipts.commitVertexPut(ctx, receiptVertexPutCall{
		Group: group, Items: items, IfAbsent: request.GetIfAbsent(),
	})
}

// Canonical receipt encoders grow this scratch buffer as fields are appended.
const receiptCanonicalScratchBytes = 128

func appendReceiptCanonicalU64(dst []byte, value uint64) []byte {
	return binary.BigEndian.AppendUint64(dst, value)
}

func appendReceiptCanonicalBytes(dst, value []byte) []byte {
	dst = appendReceiptCanonicalU64(dst, uint64(len(value)))
	return append(dst, value...)
}

func appendReceiptCanonicalString(dst []byte, value string) []byte {
	return appendReceiptCanonicalBytes(dst, []byte(value))
}

func appendReceiptCanonicalTime(dst []byte, seconds int64, nanos int32) []byte {
	dst = appendReceiptCanonicalU64(dst, uint64(seconds))
	return binary.BigEndian.AppendUint32(dst, uint32(nanos))
}

func vertexPutDigest(vertex *pb.Vertex, ifAbsent bool, namespace ...string) ([32]byte, error) {
	if err := validateReceiptVertex(vertex); err != nil {
		return [32]byte{}, err
	}
	logicalKey, err := receiptLogicalKey(vertex.GetKey(), namespace)
	if err != nil {
		return [32]byte{}, err
	}
	canonical := make([]byte, 0, receiptCanonicalScratchBytes)
	canonical = append(canonical, byte(mutationreceipt.PutVertex))
	canonical = appendReceiptCanonicalString(canonical, logicalKey)
	switch value := vertex.GetValue().(type) {
	case nil:
		canonical = append(canonical, 0)
	case *pb.Vertex_Float64:
		canonical = append(canonical, 10)
		canonical = appendReceiptCanonicalU64(canonical, math.Float64bits(value.Float64))
	case *pb.Vertex_Float32:
		canonical = append(canonical, 11)
		canonical = binary.BigEndian.AppendUint32(canonical, math.Float32bits(value.Float32))
	case *pb.Vertex_Int32:
		canonical = append(canonical, 12)
		canonical = binary.BigEndian.AppendUint32(canonical, uint32(value.Int32))
	case *pb.Vertex_Int64:
		canonical = append(canonical, 13)
		canonical = appendReceiptCanonicalU64(canonical, uint64(value.Int64))
	case *pb.Vertex_Uint32:
		canonical = append(canonical, 14)
		canonical = binary.BigEndian.AppendUint32(canonical, value.Uint32)
	case *pb.Vertex_Uint64:
		canonical = append(canonical, 15)
		canonical = appendReceiptCanonicalU64(canonical, value.Uint64)
	case *pb.Vertex_Bool:
		canonical = append(canonical, 16)
		if value.Bool {
			canonical = append(canonical, 1)
		} else {
			canonical = append(canonical, 0)
		}
	case *pb.Vertex_String_:
		canonical = append(canonical, 17)
		canonical = appendReceiptCanonicalString(canonical, value.String_)
	case *pb.Vertex_Bytes:
		canonical = append(canonical, 18)
		canonical = appendReceiptCanonicalBytes(canonical, value.Bytes)
	case *pb.Vertex_Timestamp:
		canonical = append(canonical, 19)
		canonical = appendReceiptCanonicalTime(canonical, value.Timestamp.Seconds, value.Timestamp.Nanos)
	case *pb.Vertex_Duration:
		canonical = append(canonical, 20)
		canonical = appendReceiptCanonicalTime(canonical, value.Duration.Seconds, value.Duration.Nanos)
	case *pb.Vertex_Nil:
		canonical = append(canonical, 30)
	default:
		return [32]byte{}, errors.New("vertex Put has an unknown value kind")
	}
	if vertex.GetExpiration() == nil {
		canonical = append(canonical, 0)
	} else {
		canonical = append(canonical, 1)
		canonical = appendReceiptCanonicalTime(
			canonical,
			vertex.GetExpiration().GetSeconds(),
			vertex.GetExpiration().GetNanos(),
		)
	}
	if ifAbsent {
		canonical = append(canonical, 1)
	} else {
		canonical = append(canonical, 0)
	}
	return mutationreceipt.IntentDigest(canonical), nil
}

func validateReceiptVertex(vertex *pb.Vertex) error {
	if vertex == nil || vertex.GetKey() == "" || !utf8.ValidString(vertex.GetKey()) ||
		len(vertex.GetKey()) > receiptVertexWALMaxBytes {
		return errors.New("vertex Put identity must be nonempty UTF-8")
	}
	if err := protoschema.RejectUnknownFields(vertex.ProtoReflect()); err != nil {
		return fmt.Errorf("vertex Put %w", err)
	}
	if protoschema.IsNilPointer(vertex.GetValue()) {
		return errors.New("vertex Put value has a typed-nil oneof")
	}
	switch value := vertex.GetValue().(type) {
	case *pb.Vertex_String_:
		if !utf8.ValidString(value.String_) {
			return errors.New("vertex Put string value must be UTF-8")
		}
	case *pb.Vertex_Timestamp:
		if value.Timestamp == nil || value.Timestamp.CheckValid() != nil {
			return errors.New("vertex Put timestamp value is invalid")
		}
	case *pb.Vertex_Duration:
		if value.Duration == nil || value.Duration.CheckValid() != nil {
			return errors.New("vertex Put duration value is invalid")
		}
	case *pb.Vertex_Nil:
		if !value.Nil {
			return errors.New("vertex Put nil marker must be true")
		}
	}
	if _, err := prototime.CheckedExpiration(vertex.GetExpiration()); err != nil {
		return fmt.Errorf("vertex Put %w", err)
	}
	return nil
}

func prepareVertexPutReceiptCall(
	s *Executor,
	call receiptVertexPutCall,
) ([]*pb.Vertex, []graphcache.VertexItem[string, *pb.Vertex], []mutationreceipt.Intent, error) {
	if s == nil || len(call.Items) == 0 || len(call.Items) > receiptVertexWALMaxItems ||
		call.Group == (mutationreceipt.GroupID{}) {
		return nil, nil, nil, connect.NewError(connect.CodeInvalidArgument, mutationreceipt.ErrInvalidBatch)
	}
	original := make([]*pb.Vertex, len(call.Items))
	items := make([]graphcache.VertexItem[string, *pb.Vertex], len(call.Items))
	intents := make([]mutationreceipt.Intent, len(call.Items))
	for i, item := range call.Items {
		digest, err := vertexPutDigest(item.Vertex, call.IfAbsent, s.namespaceFormat)
		if err != nil {
			return nil, nil, nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		expiration, err := prototime.CheckedExpiration(item.Vertex.GetExpiration())
		if err != nil {
			return nil, nil, nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		if err := s.validateExpiration(expiration); err != nil {
			return nil, nil, nil, err
		}
		original[i] = item.Vertex
		items[i] = graphcache.VertexItem[string, *pb.Vertex]{
			Key: item.Vertex.GetKey(), Value: item.Vertex, Expiration: expiration,
		}
		intents[i] = mutationreceipt.Intent{
			ID: item.ID, Group: call.Group, Index: uint32(i), Count: uint32(len(call.Items)),
			Kind: mutationreceipt.PutVertex, Digest: digest,
		}
		intents[i].Resource, err = receiptResourceIdentity(s.namespaceFormat, item.Vertex.GetKey(), "")
		if err != nil {
			return nil, nil, nil, invalidReceiptRequest(err)
		}
	}
	if err := validateReceiptVertexPutWALRequestCapacity(original); err != nil {
		return nil, nil, nil, connect.NewError(connect.CodeResourceExhausted, err)
	}
	for i, vertex := range original {
		cloned := proto.Clone(vertex).(*pb.Vertex)
		original[i] = cloned
		items[i].Value = cloned
	}
	return original, items, intents, nil
}

func receiptVertexPutResponse(receipts []mutationreceipt.Receipt) (*pb.PutVerticesResponse, error) {
	outcomes := make([]pb.PutOutcome, len(receipts))
	for i, receipt := range receipts {
		if len(receipt.Result) != 1 {
			return nil, connect.NewError(connect.CodeInternal,
				fmt.Errorf("receipt Vertex Put item %d has invalid original result", i))
		}
		outcome := pb.PutOutcome(receipt.Result[0])
		if outcome < pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE ||
			outcome > pb.PutOutcome_PUT_OUTCOME_SUPERSEDED {
			return nil, connect.NewError(connect.CodeInternal,
				fmt.Errorf("receipt Vertex Put item %d has invalid original result", i))
		}
		outcomes[i] = outcome
	}
	return &pb.PutVerticesResponse{Outcomes: outcomes}, nil
}

type admittedVertexPut struct {
	Index   int
	Item    graphcache.VertexItem[string, *pb.Vertex]
	Outcome graphcache.PutOutcome
}

// Project only the live writes and causal barriers accepted on this cut.
// indexes maps compacted graph inputs back to their original wire positions.
func normalizedVertexPutAccepted(items []graphcache.VertexItem[string, *pb.Vertex], outcomes []graphcache.PutOutcome, indexes []int) ([]admittedVertexPut, error) {
	if len(items) != len(outcomes) || len(items) != len(indexes) {
		return nil, errors.New("staged Vertex Put result alignment drift")
	}
	accepted := 0
	for _, outcome := range outcomes {
		if outcome == graphcache.PutOutcomeAppliedAndLive || outcome == graphcache.PutOutcomeExpired {
			accepted++
		}
	}
	result := make([]admittedVertexPut, 0, accepted)
	for i, outcome := range outcomes {
		item := items[i]
		switch outcome {
		case graphcache.PutOutcomeAppliedAndLive:
			if item.CausalBarrier || item.Value == nil {
				return nil, errors.New("staged Vertex Put live effect drift")
			}
			item.Value = proto.Clone(item.Value).(*pb.Vertex)
		case graphcache.PutOutcomeExpired:
			item = graphcache.VertexItem[string, *pb.Vertex]{Key: item.Key, CausalBarrier: true}
		case graphcache.PutOutcomeSuperseded, graphcache.PutOutcomeConditionNotMet:
			continue
		default:
			return nil, errors.New("staged Vertex Put outcome drift")
		}
		result = append(result, admittedVertexPut{Index: indexes[i], Item: item, Outcome: outcome})
	}
	return result, nil
}

func identityIndexes(count int) []int {
	indexes := make([]int, count)
	for i := range indexes {
		indexes[i] = i
	}
	return indexes
}

// originVertexPutEffects visits original accepted mutations in request order.
// Values are borrowed from the envelope. A caller publishing graph state takes
// its own copy; sizing a possible relay only borrows the values.
func originVertexPutEffects(e *vertexPutReceiptEnvelope, visit func(admittedVertexPut)) error {
	if len(e.Receipts) != len(e.Original) {
		return errors.New("receipt Vertex Put original alignment drift")
	}
	for i, receipt := range e.Receipts {
		if len(receipt.Result) != 1 {
			return errors.New("receipt Vertex Put original result is malformed")
		}
		vertex := e.Original[i]
		effect := admittedVertexPut{Index: i}
		effect.Item.Key = vertex.GetKey()
		switch pb.PutOutcome(receipt.Result[0]) {
		case pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE:
			if vertex == nil {
				return errors.New("receipt Vertex Put live original is missing")
			}
			effect.Outcome = graphcache.PutOutcomeAppliedAndLive
			effect.Item.Value = vertex
			effect.Item.Expiration = prototime.Expiration(vertex.GetExpiration())
		case pb.PutOutcome_PUT_OUTCOME_EXPIRED:
			effect.Outcome = graphcache.PutOutcomeExpired
			effect.Item.CausalBarrier = true
		case pb.PutOutcome_PUT_OUTCOME_CONDITION_NOT_MET, pb.PutOutcome_PUT_OUTCOME_SUPERSEDED:
			continue
		default:
			return errors.New("receipt Vertex Put original result is invalid")
		}
		visit(effect)
	}
	return nil
}

func (c *receiptCoordinator) commitVertexPut(
	ctx context.Context,
	call receiptVertexPutCall,
) (*pb.PutVerticesResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, rpcwire.ContextError(err)
	}
	original, items, intents, err := prepareVertexPutReceiptCall(c.service, call)
	if err != nil {
		return nil, err
	}

	s := c.service
	pub := stagedPublication{service: s}
	defer pub.leave()
	prior, err := pub.admitLocal(ctx, c.store, intents, len(items), 0)
	if err != nil {
		return nil, err
	}
	if prior != nil {
		return receiptVertexPutResponse(prior)
	}
	origin, seq := pub.origin, pub.seq
	ts := s.clock.Now()
	releaseSearch, err := s.holdDiskSearchAdmission(ctx)
	if err != nil {
		return nil, rpcwire.ContextError(err)
	}
	pub.releaseSearch = releaseSearch
	begin := c.cache.BeginVertexPutContext
	if s.cleanStoredGraphLocked() == c.cache && c.cache.OmitsPermanentIsolatedVertices() {
		begin = c.cache.BeginStoredVertexPutContext
	}
	graphTx, err := begin(ctx, items, ts, call.IfAbsent, s.vertexWriteAdmission(ctx, items, s.namespaceFormat != ""))
	if err != nil {
		return nil, localVertexStageWriteError(err)
	}
	pub.graph = graphTx
	result := graphTx.Result()
	wireOutcomes, err := putOutcomes(result.Outcomes, len(items))
	if err != nil {
		return nil, err
	}
	results := make([][]byte, len(wireOutcomes))
	for i, outcome := range wireOutcomes {
		results[i] = []byte{byte(outcome)}
	}
	receipts, err := pub.recordResults(results, result.LifecycleReductions)
	if err != nil {
		return nil, err
	}
	accepted, err := normalizedVertexPutAccepted(items, result.Outcomes, identityIndexes(len(items)))
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	envelope := &vertexPutReceiptEnvelope{
		NamespaceFormat: s.namespaceFormat,
		Origin:          origin, OriginSeq: seq, HLC: ts,
		Epoch: c.store.Epoch(), PolicyFingerprint: c.store.PolicyFingerprint(),
		IfAbsent: call.IfAbsent, Original: original, Accepted: accepted, Receipts: receipts,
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
	return &pb.PutVerticesResponse{Outcomes: wireOutcomes}, nil
}

func (c *receiptCoordinator) validateReplicatedVertexPut(e *vertexPutReceiptEnvelope) error {
	if e == nil {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("replication receipt envelope is nil"))
	}
	_, err := c.validatePeerReceipts(e.Epoch, e.PolicyFingerprint, e.HLC, e.Receipts)
	return err
}

func (c *receiptCoordinator) commitReplicatedVertexPut(
	ctx context.Context,
	origin hlc.NodeID,
	seq uint64,
	ts hlc.Timestamp,
	pending *pendingMutation,
) error {
	if err := ctx.Err(); err != nil {
		return rpcwire.ContextError(err)
	}
	e, ok := pending.receipt.(*vertexPutReceiptEnvelope)
	if !ok || e == nil || e.Origin != origin || e.OriginSeq != seq || e.HLC != ts {
		return connect.NewError(connect.CodeInternal,
			errors.New("replication Vertex Put receipt pending identity drift"))
	}
	s := c.service
	pub := stagedPublication{service: s}
	defer pub.leave()
	if err := pub.admitPeer(ctx, c.store, e, e.Receipts, ts); err != nil {
		return err
	}
	items := make([]graphcache.VertexItem[string, *pb.Vertex], 0, len(e.Receipts))
	indexes := make([]int, 0, len(e.Receipts))
	err := originVertexPutEffects(e, func(effect admittedVertexPut) {
		item := effect.Item
		if item.Value != nil {
			item.Value = proto.Clone(item.Value).(*pb.Vertex)
		}
		items = append(items, item)
		indexes = append(indexes, effect.Index)
	})
	if err != nil {
		return connect.NewError(connect.CodeInternal, err)
	}
	begin := c.cache.BeginReplicatedVertexPutContext
	if c.cache.OmitsPermanentIsolatedVertices() && s.cleanStoredGraphLocked() == c.cache {
		begin = c.cache.BeginStoredReplicatedVertexPutContext
	}
	graphTx, err := begin(ctx, items, ts)
	if err != nil {
		return localVertexStageWriteError(err)
	}
	pub.graph = graphTx
	accepted, err := normalizedVertexPutAccepted(items, graphTx.Result().Outcomes, indexes)
	if err != nil {
		return connect.NewError(connect.CodeInternal, err)
	}
	localEnvelope := &vertexPutReceiptEnvelope{
		NamespaceFormat: e.NamespaceFormat,
		Origin:          origin, OriginSeq: seq, HLC: ts, Epoch: e.Epoch,
		PolicyFingerprint: e.PolicyFingerprint, IfAbsent: e.IfAbsent,
		Original: cloneReceiptVertices(e.Original),
		Accepted: accepted,
		Receipts: cloneMutationReceipts(e.Receipts),
	}

	if _, err := validateReceiptVertexPutWALEnvelope(localEnvelope); err != nil {
		return connect.NewError(connect.CodeInternal,
			fmt.Errorf("replication Vertex Put receipt relay envelope: %w", err))
	}
	if err := s.validateReplicationFrame(localEnvelope); err != nil {
		return err
	}
	if prior, ok := pending.localReceipt.(*vertexPutReceiptEnvelope); ok &&
		sameVertexPutAccepted(prior.Accepted, localEnvelope.Accepted) {
		localEnvelope = prior
	}

	return pub.publishReceipt(ctx, seq, ts, localEnvelope, nil, pending)
}

func maximalReceiptVertexPutEnvelope(
	e *vertexPutReceiptEnvelope,
) (*vertexPutReceiptEnvelope, error) {
	// Frame admission only reads this projection. Keep the origin evidence
	// borrowed and allocate only the receiver-specific accepted projection.
	maximal := *e
	maximal.Accepted = make([]admittedVertexPut, 0, len(e.Receipts))
	err := originVertexPutEffects(e, func(effect admittedVertexPut) {
		maximal.Accepted = append(maximal.Accepted, effect)
	})
	if err != nil {
		return nil, err
	}
	return &maximal, nil
}

func cloneReceiptVertices(vertices []*pb.Vertex) []*pb.Vertex {
	cloned := make([]*pb.Vertex, len(vertices))
	for i, vertex := range vertices {
		cloned[i] = proto.Clone(vertex).(*pb.Vertex)
	}
	return cloned
}

func cloneMutationReceipts(receipts []mutationreceipt.Receipt) []mutationreceipt.Receipt {
	cloned := make([]mutationreceipt.Receipt, len(receipts))
	for i, receipt := range receipts {
		cloned[i] = receipt
		cloned[i].Result = append([]byte(nil), receipt.Result...)
	}
	return cloned
}

func sameVertexPutAccepted(
	a, b []admittedVertexPut,
) bool {
	return slices.EqualFunc(a, b, func(left, right admittedVertexPut) bool {
		return left.Index == right.Index && left.Outcome == right.Outcome &&
			left.Item.Key == right.Item.Key && left.Item.Expiration.Equal(right.Item.Expiration) &&
			left.Item.CausalBarrier == right.Item.CausalBarrier &&
			sameVertexPutCanonicalValue(left.Item.Value, right.Item.Value)
	})
}

func sameVertexPutCanonicalValue(left, right *pb.Vertex) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	leftDigest, leftErr := vertexPutDigest(left, false)
	rightDigest, rightErr := vertexPutDigest(right, false)
	return leftErr == nil && rightErr == nil && leftDigest == rightDigest
}

func sameReceiptVertexPutIntent(a, b *vertexPutReceiptEnvelope) bool {
	if a == nil || b == nil || a.Origin != b.Origin || a.OriginSeq != b.OriginSeq ||
		a.HLC != b.HLC || a.Epoch != b.Epoch || a.PolicyFingerprint != b.PolicyFingerprint ||
		a.IfAbsent != b.IfAbsent || len(a.Original) != len(b.Original) ||
		len(a.Receipts) != len(b.Receipts) {
		return false
	}
	for i := range a.Original {
		if !sameVertexPutCanonicalValue(a.Original[i], b.Original[i]) {
			return false
		}
		ar, br := a.Receipts[i], b.Receipts[i]
		if ar.Intent != br.Intent || ar.DeadlineMillis != br.DeadlineMillis || ar.LifecycleReduction != br.LifecycleReduction ||
			!bytes.Equal(ar.Result, br.Result) {
			return false
		}
	}
	return true
}
