package dataruntime

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/dataruntime/internal/walwire"
	"github.com/anaregdesign/lantern/server/internal/protoschema"
	"github.com/anaregdesign/lantern/server/internal/prototime"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

const graphMutationMaxBytes = 1 << 20

var errGraphMutation = errors.New("service: invalid mixed graph mutation")

// graphMutationEnvelope keeps the originating request, its receipt decisions,
// and this replica's accepted projection. The generated WAL/relay message is detached.
type graphMutationEnvelope struct {
	admittedGraphHeader
	Original           []*pb.GraphMutationItem
	OriginEdgeAccepted []bool
	Receipts           []mutationreceipt.Receipt
	Projection         []*pb.GraphMutationProjection
	originOnly         bool // verified peer intent; the receiver has yet to choose a projection
}

func (e *graphMutationEnvelope) wire() (*pb.Mutation, error) {
	if e == nil || e.originOnly || len(e.Original) == 0 || len(e.Receipts) != len(e.Original) || len(e.OriginEdgeAccepted) != len(e.Original) {
		return nil, errGraphMutation
	}
	call := &pb.ReplicatedGraphMutation{
		Version: 1, DeploymentEpoch: e.Epoch[:], PolicyFingerprint: e.PolicyFingerprint[:],
		Items: make([]*pb.ReplicatedGraphMutationItem, len(e.Original)), Projection: e.Projection,
	}
	for i, item := range e.Original {
		receipt := e.Receipts[i]
		row, err := receiptStatusProto(receipt.ID, mutationreceipt.Observation{Status: mutationreceipt.Confirmed, Receipt: receipt})
		if err != nil {
			return nil, err
		}
		call.Items[i] = &pb.ReplicatedGraphMutationItem{
			Original: item, Receipt: row.Receipt,
			LifecycleReduced: receipt.LifecycleReduction, EdgeAccepted: e.OriginEdgeAccepted[i],
		}
	}
	return e.mutation(&pb.MutationOp{Op: &pb.MutationOp_GraphMutation{GraphMutation: call}}), nil
}

func (e *graphMutationEnvelope) GraphMutation() *pb.Mutation {
	m, err := e.ReplicationMutation()
	if err != nil {
		return nil
	}
	return m
}
func (e *graphMutationEnvelope) ReplicationMutation() (*pb.Mutation, error) {
	m, err := e.wire()
	if err != nil {
		return nil, err
	}
	return proto.Clone(m).(*pb.Mutation), nil
}
func (e *graphMutationEnvelope) replicationFrameSize() (int, error) {
	if e == nil || e.wireSize <= 0 {
		return 0, errGraphMutation
	}
	return protowire.SizeTag(1) + protowire.SizeBytes(e.wireSize), nil
}

func graphMutationDigest(item *pb.GraphMutationItem, namespace string) ([32]byte, mutationreceipt.Kind, error) {
	if item == nil || protoschema.IsNilPointer(item.GetOperation()) || protoschema.RejectUnknownFields(item.ProtoReflect()) != nil {
		return [32]byte{}, 0, errGraphMutation
	}
	var digest [32]byte
	var kind mutationreceipt.Kind
	var err error
	switch operation := item.GetOperation().(type) {
	case *pb.GraphMutationItem_PutVertex:
		kind = mutationreceipt.PutVertex
		digest, err = vertexPutDigest(operation.PutVertex, false, namespace)
	case *pb.GraphMutationItem_AddEdge:
		kind = mutationreceipt.AddEdge
		add := operation.AddEdge
		if add == nil || len(add.GetContribId()) != len(graphcache.ContribID{}) {
			return digest, kind, errGraphMutation
		}
		var id graphcache.ContribID
		copy(id[:], add.GetContribId())
		digest, err = receiptEdgeAddEffectDigest(add.GetEdge(), id, true, namespace)
	default:
		return digest, 0, errGraphMutation
	}
	if err != nil {
		return digest, kind, err
	}
	return mutationreceipt.IntentDigest(append([]byte("lantern/mixed-graph-item/v1\x00"), digest[:]...)), kind, nil
}

// During wire decode, record each original intent in its receipt slot. Admission
// uses the same shape checks and independently binds the prepared request.
func validateGraphMutationItems(items []*pb.GraphMutationItem, namespace string, receipts []mutationreceipt.Receipt) (int, error) {
	if len(items) < 2 || len(items) > graphcache.GraphMutationMaxItems {
		return 0, errGraphMutation
	}
	vertices := 0
	keys := make(map[string]bool, len(items))
	ids := make(map[graphcache.ContribID]bool, len(items))
	for i, item := range items {
		digest, kind, err := graphMutationDigest(item, namespace)
		if err != nil {
			return 0, err
		}
		if receipts != nil {
			receipts[i].Digest, receipts[i].Kind = digest, kind
		}
		if kind == mutationreceipt.PutVertex {
			key := item.GetPutVertex().GetKey()
			if vertices != i || keys[key] {
				return 0, errGraphMutation
			}
			keys[key] = true
			vertices++
		} else {
			var id graphcache.ContribID
			copy(id[:], item.GetAddEdge().GetContribId())
			if ids[id] {
				return 0, errGraphMutation
			}
			ids[id] = true
		}
	}
	if vertices == 0 || vertices == len(items) {
		return 0, errGraphMutation
	}
	return vertices, nil
}

func graphMutationResource(item *pb.GraphMutationItem, namespace string) (mutationreceipt.ResourceIdentity, error) {
	if v := item.GetPutVertex(); v != nil {
		return receiptResourceIdentity(namespace, v.GetKey(), "")
	}
	edge := item.GetAddEdge().GetEdge()
	return receiptResourceIdentity(namespace, edge.GetTail(), edge.GetHead())
}

func decodeGraphMutation(m *pb.Mutation) (*graphMutationEnvelope, error) {
	e, err := validateGraphMutationOrigin(m)
	if err != nil {
		return nil, err
	}
	e.detachOriginals()
	projection := m.GetOp().GetGraphMutation().GetProjection()
	e.Projection = make([]*pb.GraphMutationProjection, len(projection))
	for i, effect := range projection {
		e.Projection[i] = proto.Clone(effect).(*pb.GraphMutationProjection)
	}
	e.originOnly = false
	return e, nil
}

// takeGraphMutation validates an owned input and transfers its originals and
// recorded projection to the immutable envelope. The caller must relinquish
// any mutable references to the message on success.
func takeGraphMutation(m *pb.Mutation) (*graphMutationEnvelope, error) {
	e, err := validateGraphMutationOrigin(m)
	if err != nil {
		return nil, err
	}
	e.Projection = m.GetOp().GetGraphMutation().GetProjection()
	e.originOnly = false
	return e, nil
}

// validateGraphMutationOrigin verifies the complete incoming frame. The intent
// borrows the original items until a new pending slot owns them; the sender's
// projection is only used for validation and never becomes a receiver decision.
func validateGraphMutationOrigin(m *pb.Mutation) (*graphMutationEnvelope, error) {
	if m == nil || m.GetOp() == nil || protoschema.IsNilPointer(m.GetOp().GetOp()) || m.GetOp().GetNoEndpointCreation() || m.GetTombstoneExpiration() != nil ||
		protoschema.RejectUnknownFields(m.ProtoReflect()) != nil || validateDataFormat(m.GetNamespaceFormat()) != nil ||
		proto.Size(m) > graphMutationMaxBytes-walwire.RecordHeaderSize || m.GetSeq() == 0 || len(m.GetOrigin()) != 16 ||
		m.GetHlc() == nil || m.GetHlc().GetWallNs() <= 0 || !bytes.Equal(m.GetOrigin(), m.GetHlc().GetNodeId()) {
		return nil, errGraphMutation
	}
	call := m.GetOp().GetGraphMutation()
	if call == nil || call.GetVersion() != 1 || len(call.GetDeploymentEpoch()) != 16 || len(call.GetPolicyFingerprint()) != 32 ||
		len(call.GetItems()) < 2 || len(call.GetItems()) > graphcache.GraphMutationMaxItems {
		return nil, errGraphMutation
	}
	var epoch mutationreceipt.Epoch
	copy(epoch[:], call.GetDeploymentEpoch())
	var origin hlc.NodeID
	copy(origin[:], m.GetOrigin())
	var policy [32]byte
	copy(policy[:], call.GetPolicyFingerprint())
	if epoch == (mutationreceipt.Epoch{}) || origin == (hlc.NodeID{}) || policy == ([32]byte{}) {
		return nil, errGraphMutation
	}
	original := make([]*pb.GraphMutationItem, len(call.GetItems()))
	for i, item := range call.GetItems() {
		if item == nil {
			return nil, errGraphMutation
		}
		original[i] = item.GetOriginal()
	}
	receipts := make([]mutationreceipt.Receipt, len(original))
	vertexCount, err := validateGraphMutationItems(original, m.GetNamespaceFormat(), receipts)
	if err != nil {
		return nil, err
	}
	e := &graphMutationEnvelope{
		admittedGraphHeader: admittedGraphHeader{
			NamespaceFormat: m.GetNamespaceFormat(), Origin: origin, OriginSeq: m.GetSeq(),
			HLC: hlcFromProto(m.GetHlc()), Epoch: epoch, PolicyFingerprint: policy, wireSize: proto.Size(m),
		},
		Original:           original,
		OriginEdgeAccepted: make([]bool, len(original)),
		Receipts:           receipts,
		originOnly:         true,
	}

	var group mutationreceipt.GroupID
	seen := make(map[mutationreceipt.ID]bool, len(original))
	var retention int64
	for i, item := range call.GetItems() {
		wire := item.GetReceipt()
		if wire == nil || len(wire.GetOperationId()) != 49 || len(wire.GetLogicalCallId()) != 16 || len(wire.GetIntentSha256()) != 32 || wire.GetDeadlineUnixMs() > math.MaxInt64 {
			return nil, errGraphMutation
		}
		r := &e.Receipts[i]
		copy(r.ID[:], wire.GetOperationId())
		copy(r.Group[:], wire.GetLogicalCallId())
		r.Index, r.Count, r.DeadlineMillis = wire.GetItemIndex(), wire.GetItemCount(), int64(wire.GetDeadlineUnixMs())
		r.Resource, err = graphMutationResource(original[i], m.GetNamespaceFormat())
		if err != nil {
			return nil, err
		}
		r.LifecycleReduction = item.GetLifecycleReduced()
		e.OriginEdgeAccepted[i] = item.GetEdgeAccepted()
		if i == 0 {
			group = r.Group
		}
		if r.Group != group || seen[r.ID] {
			return nil, errGraphMutation
		}
		seen[r.ID] = true
		// The shared row validator handles ID/epoch/group/index/digest/deadline.
		horizon, err := validateReceiptVertexRow(*r, r.Kind, i, len(original), epoch, [32]byte(wire.GetIntentSha256()))
		if err != nil || (i > 0 && horizon != retention) {
			return nil, errGraphMutation
		}
		retention = horizon
		if i < vertexCount {
			result, ok := wire.GetOriginalResult().GetResult().(*pb.ReceiptResult_PutVertexOutcome)
			if !ok || result == nil || item.GetEdgeAccepted() {
				return nil, errGraphMutation
			}
			switch result.PutVertexOutcome {
			case pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE, pb.PutOutcome_PUT_OUTCOME_SUPERSEDED:
			case pb.PutOutcome_PUT_OUTCOME_EXPIRED:
				if original[i].GetPutVertex().GetExpiration() == nil {
					return nil, errGraphMutation
				}
			default:
				return nil, errGraphMutation
			}
			if r.LifecycleReduction && (m.GetNamespaceFormat() == "" || result.PutVertexOutcome == pb.PutOutcome_PUT_OUTCOME_SUPERSEDED) {
				return nil, errGraphMutation
			}
			if m.GetNamespaceFormat() != "" && result.PutVertexOutcome == pb.PutOutcome_PUT_OUTCOME_EXPIRED && !r.LifecycleReduction {
				return nil, errGraphMutation
			}
			r.Result = []byte{byte(result.PutVertexOutcome)}
		} else {
			result, ok := wire.GetOriginalResult().GetResult().(*pb.ReceiptResult_AddEdgeEffectiveWeight)
			if !ok || result == nil || r.LifecycleReduction {
				return nil, errGraphMutation
			}
			r.Result = binary.BigEndian.AppendUint32(nil, math.Float32bits(result.AddEdgeEffectiveWeight))
			r.HasContrib = true
			copy(r.ContribID[:], original[i].GetAddEdge().GetContribId())
		}
	}
	if err := e.validateProjection(call.GetProjection()); err != nil {
		return nil, err
	}
	return e, nil
}

func (e *graphMutationEnvelope) detachOriginals() {
	for i, item := range e.Original {
		e.Original[i] = proto.Clone(item).(*pb.GraphMutationItem)
	}
}

func (e *graphMutationEnvelope) validateProjection(projection []*pb.GraphMutationProjection) error {
	previous := -1
	for _, effect := range projection {
		if effect == nil || protoschema.IsNilPointer(effect.GetEffect()) {
			return errGraphMutation
		}
		i := int(effect.GetItemIndex())
		if i <= previous || i >= len(e.Original) {
			return errGraphMutation
		}
		previous = i
		switch applied := effect.GetEffect().(type) {
		case *pb.GraphMutationProjection_PutVertex:
			if e.Receipts[i].Kind != mutationreceipt.PutVertex || applied.PutVertex == nil || protoschema.IsNilPointer(applied.PutVertex.GetOutcome()) {
				return errGraphMutation
			}
			outcome := pb.PutOutcome(e.Receipts[i].Result[0])
			if outcome == pb.PutOutcome_PUT_OUTCOME_SUPERSEDED {
				return errGraphMutation
			}
			switch v := applied.PutVertex.GetOutcome().(type) {
			case *pb.ReplicatedPutVertex_Live:
				if outcome != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE || !proto.Equal(v.Live, e.Original[i].GetPutVertex()) {
					return errGraphMutation
				}
			case *pb.ReplicatedPutVertex_CausalBarrier:
				if v.CausalBarrier == nil || v.CausalBarrier.GetKey() != e.Original[i].GetPutVertex().GetKey() || (outcome == pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE && e.Original[i].GetPutVertex().GetExpiration() == nil) {
					return errGraphMutation
				}
			default:
				return errGraphMutation
			}
		case *pb.GraphMutationProjection_AddEdge:
			if e.Receipts[i].Kind != mutationreceipt.AddEdge || !applied.AddEdge || !e.OriginEdgeAccepted[i] {
				return errGraphMutation
			}
		default:
			return errGraphMutation
		}
	}
	return nil
}

// The receiver owns its new projection. The immutable origin evidence can be
// shared by retries and maximal-frame checks without redecoding the receipt group.
func (e *graphMutationEnvelope) withProjection(projection []*pb.GraphMutationProjection) (*graphMutationEnvelope, error) {
	if err := e.validateProjection(projection); err != nil {
		return nil, err
	}
	local := *e
	local.Projection = projection
	local.originOnly = false
	m, err := local.wire()
	if err != nil {
		return nil, err
	}
	local.wireSize = proto.Size(m)
	if local.wireSize > graphMutationMaxBytes-walwire.RecordHeaderSize {
		return nil, errGraphMutation
	}
	return &local, nil
}

func encodeGraphMutationWAL(op mutationlog.MutationOp) ([]byte, error) {
	e, ok := op.(*graphMutationEnvelope)
	if !ok || e == nil {
		return nil, errGraphMutation
	}
	m, err := e.wire()
	if err != nil {
		return nil, err
	}
	return (proto.MarshalOptions{Deterministic: true}).Marshal(m)
}

func decodeGraphMutationWAL(raw []byte) (mutationlog.MutationOp, error) {
	if len(raw) == 0 || len(raw) > graphMutationMaxBytes-walwire.RecordHeaderSize {
		return nil, errGraphMutation
	}
	count, err := preflightReceiptVertexWAL(raw, 24, "graph.v1.ReplicatedGraphMutation")
	if err != nil || count > graphcache.GraphMutationMaxItems {
		return nil, errGraphMutation
	}
	var m pb.Mutation
	if err := (proto.UnmarshalOptions{DiscardUnknown: false}).Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	e, err := takeGraphMutation(&m)
	if err != nil {
		return nil, err
	}
	canonical, err := encodeGraphMutationWAL(e)
	if err != nil || !bytes.Equal(raw, canonical) {
		return nil, errGraphMutation
	}
	return e, nil
}

func graphMutationEffects(e *graphMutationEnvelope, projection bool) ([]graphcache.VertexItem[string, *pb.Vertex], []int, []graphcache.EdgeItem[string], []int) {
	var vertices []graphcache.VertexItem[string, *pb.Vertex]
	var vi, ei []int
	var edges []graphcache.EdgeItem[string]
	next := 0
	for i, item := range e.Original {
		var effect *pb.GraphMutationProjection
		if projection {
			if next == len(e.Projection) || int(e.Projection[next].GetItemIndex()) != i {
				continue
			}
			effect = e.Projection[next]
			next++
		}
		if v := item.GetPutVertex(); v != nil {
			outcome := pb.PutOutcome(e.Receipts[i].Result[0])
			if outcome == pb.PutOutcome_PUT_OUTCOME_SUPERSEDED {
				continue
			}
			barrier := outcome == pb.PutOutcome_PUT_OUTCOME_EXPIRED
			if projection {
				barrier = effect.GetPutVertex().GetCausalBarrier() != nil
			}
			graph := graphcache.VertexItem[string, *pb.Vertex]{Key: v.GetKey(), CausalBarrier: barrier}
			if !barrier {
				graph.Value = v
				graph.Expiration = prototime.Expiration(v.GetExpiration())
			}
			vertices = append(vertices, graph)
			vi = append(vi, i)
		} else if e.OriginEdgeAccepted[i] {
			add := item.GetAddEdge()
			v := add.GetEdge()
			var id graphcache.ContribID
			copy(id[:], add.GetContribId())
			edges = append(edges, graphcache.EdgeItem[string]{
				Tail: v.GetTail(), Head: v.GetHead(), Weight: v.GetWeight(),
				Expiration: prototime.Expiration(v.GetExpiration()), ContribID: id, NoEndpointCreation: true,
			})
			ei = append(ei, i)
		}
	}
	return vertices, vi, edges, ei
}

func graphMutationProjection(result graphcache.GraphMutationResult, vertices []graphcache.VertexItem[string, *pb.Vertex], vi, ei []int) ([]*pb.GraphMutationProjection, error) {
	accepted, err := normalizedVertexPutAccepted(vertices, result.Vertices.Outcomes, vi)
	if err != nil {
		return nil, err
	}
	out := make([]*pb.GraphMutationProjection, 0, len(accepted)+len(result.Edges))
	for _, v := range accepted {
		effect := &pb.ReplicatedPutVertex{}
		if v.Item.CausalBarrier {
			effect.Outcome = &pb.ReplicatedPutVertex_CausalBarrier{CausalBarrier: &pb.VertexCausalBarrier{Key: v.Item.Key}}
		} else {
			effect.Outcome = &pb.ReplicatedPutVertex_Live{Live: v.Item.Value}
		}
		out = append(out, &pb.GraphMutationProjection{ItemIndex: uint32(v.Index), Effect: &pb.GraphMutationProjection_PutVertex{PutVertex: effect}})
	}
	if len(result.Edges) != len(ei) {
		return nil, fmt.Errorf("%w: Edge projection alignment", errGraphMutation)
	}
	for i, outcome := range result.Edges {
		if outcome.Accepted {
			out = append(out, &pb.GraphMutationProjection{ItemIndex: uint32(ei[i]), Effect: &pb.GraphMutationProjection_AddEdge{AddEdge: true}})
		}
	}
	return out, nil
}
