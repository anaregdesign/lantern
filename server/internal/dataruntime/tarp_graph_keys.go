package dataruntime

import (
	"fmt"

	"github.com/anaregdesign/lantern/core/graphcache"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
)

// tarpMutationKeys returns a conservative set of physical identities. A
// graph-first publication narrows it using the recorded decisions before
// reading applied graph rows. Prefix deletes are logged as their exact victims.
func tarpMutationKeys(m *pb.Mutation) (graphcache.StorageKeys[string], error) {
	keys := graphcache.StorageKeys[string]{SkipImplicitVertices: m.GetOp().GetNoEndpointCreation()}
	vertex := func(v *pb.Vertex) {
		if v != nil {
			keys.Vertices = append(keys.Vertices, v.GetKey())
		}
	}
	edge := func(tail, head string) {
		keys.Edges = append(keys.Edges, graphcache.EdgeKey[string]{Tail: tail, Head: head})
	}
	value := func(e *pb.Edge) {
		if e != nil {
			edge(e.GetTail(), e.GetHead())
		}
	}
	contribution := func(tail, head string, id []byte) {
		edge(tail, head)
		keys.Contributions = append(keys.Contributions, graphcache.EdgeContributionKey[string]{
			Tail: tail, Head: head, ContribID: graphcache.ContribIDFromBytes(id),
		})
	}
	switch op := m.GetOp().GetOp().(type) {
	case *pb.MutationOp_PutVertex:
		vertex(op.PutVertex.GetVertex())
	case *pb.MutationOp_PutVertices:
		for _, v := range op.PutVertices.GetVertices() {
			vertex(v)
		}
	case *pb.MutationOp_ReplicatedPutVertices:
		for _, item := range op.ReplicatedPutVertices.GetEntries() {
			vertex(item.GetLive())
			if barrier := item.GetCausalBarrier(); barrier != nil {
				keys.Vertices = append(keys.Vertices, barrier.GetKey())
			}
		}
	case *pb.MutationOp_DeleteVertex:
		keys.Vertices = append(keys.Vertices, op.DeleteVertex.GetKey())
	case *pb.MutationOp_DeleteVertices:
		keys.Vertices = append(keys.Vertices, op.DeleteVertices.GetKeys()...)
	case *pb.MutationOp_AddEdge:
		value(op.AddEdge.GetEdge())
	case *pb.MutationOp_AddEdges:
		for _, e := range op.AddEdges.GetEdges() {
			value(e)
		}
	case *pb.MutationOp_PutEdge:
		value(op.PutEdge.GetEdge())
	case *pb.MutationOp_PutEdges:
		for _, e := range op.PutEdges.GetEdges() {
			value(e)
		}
	case *pb.MutationOp_ReplicatedPutEdges:
		for _, item := range op.ReplicatedPutEdges.GetEntries() {
			value(item.GetLive())
			if barrier := item.GetCausalBarrier(); barrier != nil {
				edge(barrier.GetTail(), barrier.GetHead())
			}
		}
	case *pb.MutationOp_DeleteEdge:
		keys.SkipImplicitVertices = true
		edge(op.DeleteEdge.GetTail(), op.DeleteEdge.GetHead())
	case *pb.MutationOp_DeleteEdges:
		keys.SkipImplicitVertices = true
		for _, e := range op.DeleteEdges.GetEdges() {
			if e != nil {
				edge(e.GetTail(), e.GetHead())
			}
		}
	case *pb.MutationOp_DeleteEdgeContribution:
		keys.SkipImplicitVertices = true
		e := op.DeleteEdgeContribution
		contribution(e.GetTail(), e.GetHead(), e.GetContribId())
	case *pb.MutationOp_DeleteEdgeContributions:
		keys.SkipImplicitVertices = true
		for _, e := range op.DeleteEdgeContributions.GetContributions() {
			if e != nil {
				contribution(e.GetTail(), e.GetHead(), e.GetContribId())
			}
		}
	case *pb.MutationOp_ReplicatedReceiptEdgeDelete:
		keys.SkipImplicitVertices = true
		for _, item := range op.ReplicatedReceiptEdgeDelete.GetItems() {
			e := item.GetKey()
			edge(e.GetTail(), e.GetHead())
		}
	case *pb.MutationOp_ReplicatedReceiptEdgeContributionDelete:
		keys.SkipImplicitVertices = true
		for _, item := range op.ReplicatedReceiptEdgeContributionDelete.GetItems() {
			e := item.GetKey()
			contribution(e.GetTail(), e.GetHead(), e.GetContribId())
		}
	case *pb.MutationOp_ReplicatedReceiptVertexDelete:
		for _, item := range op.ReplicatedReceiptVertexDelete.GetItems() {
			keys.Vertices = append(keys.Vertices, item.GetKey())
		}
	case *pb.MutationOp_ReplicatedReceiptVertexPut:
		for _, item := range op.ReplicatedReceiptVertexPut.GetItems() {
			vertex(item.GetOriginal())
		}
	case *pb.MutationOp_ReplicatedReceiptEdgeAdd:
		for _, item := range op.ReplicatedReceiptEdgeAdd.GetItems() {
			value(item.GetOriginal())
		}
	case *pb.MutationOp_EdgeCreateEffect:
		keys.SkipImplicitVertices = true
		for _, item := range op.EdgeCreateEffect.GetItems() {
			if item.GetOutcome() == pb.CreateEdgeOutcome_CREATE_EDGE_OUTCOME_CREATED_AND_LIVE {
				value(item.GetOriginal())
			}
		}
	case *pb.MutationOp_GraphMutation:
		for _, item := range op.GraphMutation.GetItems() {
			vertex(item.GetOriginal().GetPutVertex())
			value(item.GetOriginal().GetAddEdge().GetEdge())
		}
	default:
		return keys, fmt.Errorf("unsupported stored mutation %T", op)
	}
	return keys, nil
}

// Graph-only Add, Put and exact Delete write only their accepted WAL positions.
// Refreshing a rejected key from the applied graph could publish another
// origin's pending update.
func graphOnlyAddStorageKeys(keys graphcache.StorageKeys[string], effect *graphAddEffectEnvelope) graphcache.StorageKeys[string] {
	if len(effect.AcceptedIndexes) == len(keys.Edges) {
		return keys
	}
	keys.Edges = keys.Edges[:0]
	// The original wire indexes can include nil slots omitted from keys.
	// A singular Add has at most one key and uses the fast path if accepted.
	edges := effect.GraphMutation().GetOp().GetAddEdges().GetEdges()
	for _, index := range effect.AcceptedIndexes {
		edge := edges[index]
		keys.Edges = append(keys.Edges, graphcache.EdgeKey[string]{Tail: edge.GetTail(), Head: edge.GetHead()})
	}
	return keys
}

func graphOnlyDeleteStorageKeys(keys graphcache.StorageKeys[string], effect *graphDeleteEffectEnvelope) graphcache.StorageKeys[string] {
	switch mutation := effect.GraphMutation().GetOp().GetOp().(type) {
	case *pb.MutationOp_DeleteVertex, *pb.MutationOp_DeleteVertices:
		original := keys.Vertices
		keys.Vertices = keys.Vertices[:0]
		for _, index := range effect.AcceptedIndexes {
			keys.Vertices = append(keys.Vertices, original[index])
		}
	case *pb.MutationOp_DeleteEdge:
		keys.Edges = keys.Edges[:len(effect.AcceptedIndexes)]
	case *pb.MutationOp_DeleteEdges:
		// Storage keys omit nil wire slots. Use the original positions from
		// the WAL rather than indexing into the compacted key slice.
		keys.Edges = keys.Edges[:0]
		for _, index := range effect.AcceptedIndexes {
			if edge := mutation.DeleteEdges.GetEdges()[index]; edge != nil {
				keys.Edges = append(keys.Edges, graphcache.EdgeKey[string]{Tail: edge.GetTail(), Head: edge.GetHead()})
			}
		}
	}
	return keys
}

func graphOnlyPutStorageKeys(keys graphcache.StorageKeys[string], effect *graphPutEffectEnvelope) (graphcache.StorageKeys[string], error) {
	if len(effect.Accepted) == len(keys.Vertices)+len(keys.Edges) {
		return keys, nil
	}
	if len(effect.Accepted) == 0 {
		keys.Vertices, keys.Edges = keys.Vertices[:0], keys.Edges[:0]
		return keys, nil
	}
	slots, err := graphPutSlots(effect.Mutation)
	if err != nil {
		return keys, err
	}
	if len(keys.Vertices) > 0 {
		keys.Vertices = acceptedPutStorageKeys(keys.Vertices, slots, effect.Accepted)
	} else {
		keys.Edges = acceptedPutStorageKeys(keys.Edges, slots, effect.Accepted)
	}
	return keys, nil
}

func acceptedPutStorageKeys[K any](keys []K, slots []graphPutSlotKind, accepted []graphPutAcceptedEffect) []K {
	selected := keys[:0]
	compact := 0
	for index, slot := range slots {
		if len(accepted) == 0 {
			break
		}
		if slot == graphPutSlotNil {
			continue
		}
		if accepted[0].Index == uint32(index) {
			selected = append(selected, keys[compact])
			accepted = accepted[1:]
		}
		compact++
	}
	return selected
}
