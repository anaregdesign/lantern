package dataruntime

import (
	"errors"

	"google.golang.org/protobuf/proto"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
)

type admittedVertexPut struct {
	Index   int
	Item    graphcache.VertexItem[string, *pb.Vertex]
	Outcome graphcache.PutOutcome
}

// visitAcceptedVertexPuts projects the decision already made by Core. Values
// are borrowed during the visit. A nil index mapping uses request order.
func visitAcceptedVertexPuts(
	items []graphcache.VertexItem[string, *pb.Vertex], outcomes []graphcache.PutOutcome, indexes []int,
	visit func(admittedVertexPut),
) error {
	if len(items) != len(outcomes) || (indexes != nil && len(items) != len(indexes)) {
		return errors.New("staged Vertex Put result alignment drift")
	}
	for i, outcome := range outcomes {
		item := items[i]
		switch outcome {
		case graphcache.PutOutcomeAppliedAndLive:
			if item.CausalBarrier || item.Value == nil {
				return errors.New("staged Vertex Put live effect drift")
			}
		case graphcache.PutOutcomeExpired:
			item = graphcache.VertexItem[string, *pb.Vertex]{Key: item.Key, CausalBarrier: true}
		case graphcache.PutOutcomeSuperseded, graphcache.PutOutcomeConditionNotMet:
			continue
		default:
			return errors.New("staged Vertex Put outcome drift")
		}
		index := i
		if indexes != nil {
			index = indexes[i]
		}
		visit(admittedVertexPut{Index: index, Item: item, Outcome: outcome})
	}
	return nil
}

func normalizedVertexPutAccepted(items []graphcache.VertexItem[string, *pb.Vertex], outcomes []graphcache.PutOutcome, indexes []int) ([]admittedVertexPut, error) {
	accepted := 0
	for _, outcome := range outcomes {
		if outcome == graphcache.PutOutcomeAppliedAndLive || outcome == graphcache.PutOutcomeExpired {
			accepted++
		}
	}
	result := make([]admittedVertexPut, 0, accepted)
	err := visitAcceptedVertexPuts(items, outcomes, indexes, func(effect admittedVertexPut) {
		result = append(result, effect)
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func (v admittedVertexPut) replicationEffect(detach bool) *pb.ReplicatedPutVertex {
	switch v.Outcome {
	case graphcache.PutOutcomeAppliedAndLive:
		value := v.Item.Value
		if detach {
			value = proto.Clone(value).(*pb.Vertex)
		}
		return &pb.ReplicatedPutVertex{Outcome: &pb.ReplicatedPutVertex_Live{Live: value}}
	case graphcache.PutOutcomeExpired:
		return &pb.ReplicatedPutVertex{Outcome: &pb.ReplicatedPutVertex_CausalBarrier{CausalBarrier: &pb.VertexCausalBarrier{Key: v.Item.Key}}}
	default:
		return nil
	}
}

// The ordinary relay contains only accepted writes. Its indexes refer to
// this compact projection, while Receipt evidence retains request indexes.
// The envelope owns its payload even when the exact WAL attempt needs repair.
func (s *Executor) localVertexPutEffectLocked(
	items []graphcache.VertexItem[string, *pb.Vertex], outcomes []graphcache.PutOutcome, ts hlc.Timestamp,
) (*graphPutEffectEnvelope, error) {
	batch := &pb.ReplicatedPutVertices{}
	effect := &graphPutEffectEnvelope{}
	err := visitAcceptedVertexPuts(items, outcomes, nil, func(accepted admittedVertexPut) {
		kind := graphPutEffectLive
		if accepted.Item.CausalBarrier {
			kind = graphPutEffectBarrier
		}
		effect.Accepted = append(effect.Accepted, graphPutAcceptedEffect{Index: uint32(len(batch.Entries)), Kind: kind})
		batch.Entries = append(batch.Entries, accepted.replicationEffect(true))
	})
	if err != nil || len(batch.Entries) == 0 {
		return nil, err
	}
	effect.Mutation = s.newLocalMutationLocked(&pb.MutationOp{
		Op: &pb.MutationOp_ReplicatedPutVertices{ReplicatedPutVertices: batch},
	}, ts)
	if err := validateGraphPutEffectEnvelope(effect); err != nil {
		return nil, err
	}
	return effect, nil
}
