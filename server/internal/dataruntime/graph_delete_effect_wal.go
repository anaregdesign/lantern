package dataruntime

import (
	"encoding/binary"
	"fmt"
	"math"
	"unsafe"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/mutationlog"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/dataruntime/internal/walwire"
)

// graphDeleteEffectEnvelope is private WAL evidence for one graph-only exact
// Delete. Mutation remains the original Subscribe/relay operation; the sidecar
// records which request positions the local GraphCache causally accepted.
// Existed alone cannot distinguish an accepted absent-key tombstone from a
// rejected Delete. Prefix RPCs already project accepted victims into an exact
// DeleteVertices/DeleteEdges Mutation before this envelope is constructed.
// Every serving graph Delete publication selects this payload.
type graphDeleteEffectEnvelope struct {
	Mutation        *pb.Mutation
	AcceptedIndexes []uint32

	// The receiver keeps this bounded row edit across an append-only retry.
	// Encoded relay evidence consists only of Mutation and AcceptedIndexes.
	contributionRows *graphcache.AppliedContributionDeletes[string, *pb.Vertex]
	edgeRemovals     graphcache.AppliedEdgeRemovals[string]
	ownedReset       graphcache.StoredEdgeResetBatch[string, *pb.Vertex]
	ownedVertices    *storedVertexEffects
	vertexAbsence    *graphcache.StoredVertexAbsence[string, *pb.Vertex]
}

func (e *graphDeleteEffectEnvelope) GraphMutation() *pb.Mutation {
	if e == nil {
		return nil
	}
	return e.Mutation
}

// newGraphDeleteEffectEnvelope detaches both pieces of the decision before a
// future WAL append or retry can observe caller mutation. The caller must get
// acceptedIndexes from the same GraphCache lock as its Delete effect.
func newGraphDeleteEffectEnvelope(m *pb.Mutation, acceptedIndexes []int) (*graphDeleteEffectEnvelope, error) {
	return buildGraphDeleteEffectEnvelope(m, acceptedIndexes, true)
}

// newOwnedGraphDeleteEffectEnvelope reuses the peer queue's immutable
// Mutation while detaching the receiver's exact accepted request indexes.
func newOwnedGraphDeleteEffectEnvelope(m *pb.Mutation, acceptedIndexes []int) (*graphDeleteEffectEnvelope, error) {
	return buildGraphDeleteEffectEnvelope(m, acceptedIndexes, false)
}

func buildGraphDeleteEffectEnvelope(m *pb.Mutation, acceptedIndexes []int, cloneMutation bool) (*graphDeleteEffectEnvelope, error) {
	if err := validateReceiptWALGraph(m); err != nil {
		return nil, err
	}
	if cloneMutation {
		m = cloneQueuedMutation(m)
	}
	e := &graphDeleteEffectEnvelope{Mutation: m, AcceptedIndexes: make([]uint32, len(acceptedIndexes))}
	for i, index := range acceptedIndexes {
		if index < 0 || uint64(index) > math.MaxUint32 {
			return nil, walwire.Invalidf("invalid accepted Delete index %d", index)
		}
		e.AcceptedIndexes[i] = uint32(index)
	}
	if err := validateGraphDeleteEffectEnvelope(e); err != nil {
		return nil, err
	}
	return e, nil
}

func graphDeleteRequestCount(m *pb.Mutation) (int, bool) {
	if m == nil || m.GetOp() == nil {
		return 0, false
	}
	switch op := m.GetOp().GetOp().(type) {
	case *pb.MutationOp_DeleteVertex:
		if op != nil && op.DeleteVertex != nil {
			return 1, true
		}
	case *pb.MutationOp_DeleteVertices:
		if op != nil && op.DeleteVertices != nil {
			return len(op.DeleteVertices.GetKeys()), true
		}
	case *pb.MutationOp_DeleteEdge:
		if op != nil && op.DeleteEdge != nil {
			return 1, true
		}
	case *pb.MutationOp_DeleteEdges:
		if op != nil && op.DeleteEdges != nil {
			return len(op.DeleteEdges.GetEdges()), true
		}
	case *pb.MutationOp_DeleteEdgeContribution:
		if op != nil && op.DeleteEdgeContribution != nil {
			return 1, true
		}
	case *pb.MutationOp_DeleteEdgeContributions:
		if op != nil && op.DeleteEdgeContributions != nil {
			return len(op.DeleteEdgeContributions.GetContributions()), true
		}
	}
	return 0, false
}

func isAnyGraphDelete(m *pb.Mutation) bool {
	if m == nil || m.GetOp() == nil {
		return false
	}
	switch m.GetOp().GetOp().(type) {
	case *pb.MutationOp_DeleteVertex, *pb.MutationOp_DeleteVertices,
		*pb.MutationOp_DeleteVerticesByPrefix, *pb.MutationOp_DeleteEdge,
		*pb.MutationOp_DeleteEdges, *pb.MutationOp_DeleteEdgesByPrefix,
		*pb.MutationOp_DeleteEdgeContribution, *pb.MutationOp_DeleteEdgeContributions:
		return true
	default:
		return false
	}
}

// validateGenericGraphReceiptContext prevents generic graph relay arms from
// stripping a public receipt context. Receipt-bearing mutations must use their
// evidence-preserving relay envelopes.
func validateGenericGraphReceiptContext(m *pb.Mutation) error {
	if m == nil || m.GetOp() == nil {
		return nil
	}
	switch op := m.GetOp().GetOp().(type) {
	case *pb.MutationOp_AddEdge:
		if op != nil && op.AddEdge != nil && op.AddEdge.GetReceiptContext() != nil {
			return walwire.Invalidf("generic AddEdge cannot carry receipt context")
		}
	case *pb.MutationOp_AddEdges:
		if op != nil && op.AddEdges != nil && op.AddEdges.GetReceiptContext() != nil {
			return walwire.Invalidf("generic AddEdges cannot carry receipt context")
		}
	case *pb.MutationOp_DeleteEdge:
		if op != nil && op.DeleteEdge != nil && op.DeleteEdge.GetReceiptContext() != nil {
			return walwire.Invalidf("generic DeleteEdge cannot carry receipt context")
		}
	case *pb.MutationOp_DeleteEdges:
		if op != nil && op.DeleteEdges != nil && op.DeleteEdges.GetReceiptContext() != nil {
			return walwire.Invalidf("generic DeleteEdges cannot carry receipt context")
		}
	case *pb.MutationOp_DeleteEdgeContribution:
		if op != nil && op.DeleteEdgeContribution != nil && op.DeleteEdgeContribution.GetReceiptContext() != nil {
			return walwire.Invalidf("generic DeleteEdgeContribution cannot carry receipt context")
		}
	case *pb.MutationOp_DeleteEdgeContributions:
		if op != nil && op.DeleteEdgeContributions != nil && op.DeleteEdgeContributions.GetReceiptContext() != nil {
			return walwire.Invalidf("generic DeleteEdgeContributions cannot carry receipt context")
		}
	}
	return nil
}

func validateGraphDeleteEffectEnvelope(e *graphDeleteEffectEnvelope) error {
	if e == nil {
		return walwire.Invalidf("nil graph Delete effect envelope")
	}
	if err := validateReceiptWALGraph(e.Mutation); err != nil {
		return err
	}
	if err := validateGenericGraphReceiptContext(e.Mutation); err != nil {
		return err
	}
	count, ok := graphDeleteRequestCount(e.Mutation)
	if !ok {
		return walwire.Invalidf("graph Delete effect requires an exact singular or plural Delete arm")
	}
	switch op := e.Mutation.GetOp().GetOp().(type) {
	case *pb.MutationOp_DeleteEdgeContribution:
		if op == nil || op.DeleteEdgeContribution == nil {
			return walwire.Invalidf("nil DeleteEdgeContribution")
		}
		if _, err := edgeContributionKeysFromWire([]*pb.EdgeContributionKey{{
			Tail: op.DeleteEdgeContribution.GetTail(), Head: op.DeleteEdgeContribution.GetHead(),
			ContribId: op.DeleteEdgeContribution.GetContribId(),
		}}); err != nil {
			return walwire.Invalidf("invalid DeleteEdgeContribution: %v", err)
		}
		if e.Mutation.GetTombstoneExpiration() == nil {
			return walwire.Invalidf("contribution Delete requires an absolute D4 deadline")
		}
	case *pb.MutationOp_DeleteEdgeContributions:
		if op == nil || op.DeleteEdgeContributions == nil {
			return walwire.Invalidf("nil DeleteEdgeContributions")
		}
		if _, err := edgeContributionKeysFromWire(op.DeleteEdgeContributions.GetContributions()); err != nil {
			return walwire.Invalidf("invalid DeleteEdgeContributions: %v", err)
		}
		if e.Mutation.GetTombstoneExpiration() == nil {
			return walwire.Invalidf("contribution Delete requires an absolute D4 deadline")
		}
	}
	if len(e.AcceptedIndexes) > count {
		return walwire.Invalidf("accepted Delete count exceeds request count")
	}
	if e.Mutation.GetTombstoneExpiration() == nil && len(e.AcceptedIndexes) != count {
		return walwire.Invalidf("non-tombstone Delete must accept every request position")
	}
	var previous uint32
	for i, index := range e.AcceptedIndexes {
		if uint64(index) >= uint64(count) || (i > 0 && index <= previous) {
			return walwire.Invalidf("accepted Delete index is out of range or unordered")
		}
		if e.Mutation.GetTombstoneExpiration() == nil && index != uint32(i) {
			return walwire.Invalidf("non-tombstone Delete accepted indexes must be complete and ordered")
		}
		previous = index
	}
	return nil
}

// The union version owns the kind/version boundary. The inner body stores the
// existing graph codec body followed by a length-checked indexed sidecar:
// graph length (u32), graph body, accepted count (u32), accepted indexes (u32).
// There is no second deadline: Mutation.tombstone_expiration is authoritative.
const graphDeleteEffectWALHeaderSize = 8

func encodeGraphDeleteEffectWAL(op mutationlog.MutationOp) ([]byte, error) {
	e, ok := op.(*graphDeleteEffectEnvelope)
	if !ok {
		return nil, walwire.Invalidf("unexpected graph Delete effect type %T", op)
	}
	if err := validateGraphDeleteEffectEnvelope(e); err != nil {
		return nil, err
	}
	graph, err := encodeReceiptWALGraph(e.Mutation)
	if err != nil {
		return nil, err
	}
	bodySize, err := graphEffectBodySize("Delete", len(graph), graphDeleteEffectWALHeaderSize, graphEffectIndexBytes, len(e.AcceptedIndexes))
	if err != nil {
		return nil, err
	}
	result := make([]byte, bodySize)
	binary.BigEndian.PutUint32(result[:4], uint32(len(graph)))
	copy(result[4:], graph)
	countOffset := 4 + len(graph)
	binary.BigEndian.PutUint32(result[countOffset:], uint32(len(e.AcceptedIndexes)))
	for i, index := range e.AcceptedIndexes {
		binary.BigEndian.PutUint32(result[countOffset+4+i*4:], index)
	}
	return result, nil
}

func decodeGraphDeleteEffectWAL(body []byte, delivery *relayDelivery) (*graphDeleteEffectEnvelope, error) {
	if len(body) < 8 {
		return nil, walwire.Invalidf("graph Delete effect body is truncated")
	}
	graphSize := uint64(binary.BigEndian.Uint32(body[:4]))
	if graphSize > uint64(len(body)-8) {
		return nil, walwire.Invalidf("graph Delete effect graph length exceeds body")
	}
	countOffset := 4 + int(graphSize)
	count := uint64(binary.BigEndian.Uint32(body[countOffset:]))
	if count > uint64((len(body)-countOffset-4)/4) || 8+graphSize+4*count != uint64(len(body)) {
		return nil, walwire.Invalidf("graph Delete effect index length mismatch")
	}
	var preflight func(walwire.GraphDecodeShape) error
	if delivery != nil {
		preflight = func(shape walwire.GraphDecodeShape) error {
			// The accepted indexes are decoded into uint32s. Contribution
			// Delete validation can also build one temporary key per slot;
			// reserve that upper bound for any Delete arm. Singular Delete
			// has one slot even without a repeated-slot table.
			indexBytes := int64(count) * int64(unsafe.Sizeof(uint32(0)))
			keyBytes := int64(max(1, shape.DeclaredSlots)) * int64(unsafe.Sizeof(graphcache.EdgeContributionKey[string]{}))
			return delivery.reserveGraph(shape, indexBytes+keyBytes)
		}
	}
	m, err := walwire.DecodeGraphWithPreflight(body[4:countOffset], false, preflight, validateReceiptWALGraph)
	if err != nil {
		return nil, err
	}
	e := &graphDeleteEffectEnvelope{Mutation: m, AcceptedIndexes: make([]uint32, int(count))}
	for i := range e.AcceptedIndexes {
		e.AcceptedIndexes[i] = binary.BigEndian.Uint32(body[countOffset+4+i*4:])
	}
	if err := validateGraphDeleteEffectEnvelope(e); err != nil {
		return nil, fmt.Errorf("graph Delete effect: %w", err)
	}
	return e, nil
}
