package dataruntime

import (
	"context"
	"slices"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/dataruntime/internal/walwire"
	"google.golang.org/protobuf/proto"
)

func (s *Executor) validateReplicatedGraphMutation(e *graphMutationEnvelope) error {
	if s.receipts == nil {
		return connect.NewError(connect.CodeUnimplemented, errGraphMutation)
	}

	_, err := s.receipts.validatePeerReceipts(e.Epoch, e.PolicyFingerprint, e.HLC, e.Receipts)
	return err
}

func sameGraphMutationIntent(a, b *graphMutationEnvelope) bool {
	if a == nil || b == nil {
		return false
	}
	if a.Origin != b.Origin || a.OriginSeq != b.OriginSeq || a.NamespaceFormat != b.NamespaceFormat || !a.HLC.Equal(b.HLC) || a.Epoch != b.Epoch || a.PolicyFingerprint != b.PolicyFingerprint || len(a.Original) != len(b.Original) {
		return false
	}
	for i, item := range a.Original {
		if !proto.Equal(item, b.Original[i]) || a.OriginEdgeAccepted[i] != b.OriginEdgeAccepted[i] || !sameReceiptWALDecision(a.Receipts[i], b.Receipts[i]) {
			return false
		}
	}
	return true
}

func (s *Executor) commitReplicatedGraphMutation(ctx context.Context, origin hlc.NodeID, seq uint64, ts hlc.Timestamp, pending *pendingMutation) error {
	e, ok := pending.receipt.(*graphMutationEnvelope)
	if !ok || e == nil || e.Origin != origin || e.OriginSeq != seq || !e.HLC.Equal(ts) {
		return connect.NewError(connect.CodeInternal, errGraphMutation)
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	pub := stagedPublication{service: s}
	defer pub.leave()
	if err := pub.admitPeer(ctx, s.ledger.store, e, e.Receipts, ts); err != nil {
		return err
	}
	// A healthy retry has no durable local decision. Other origins may have
	// advanced since a rejected preflight or definite WAL abort, so reconsider
	// the immutable origin effects rather than the last provisional projection.
	vertices, vi, edges, ei := graphMutationEffects(e, false)
	begin := s.receipts.cache.BeginReplicatedGraphMutation
	if s.sparseReceiptVertexGraph() != nil {
		if s.cleanStoredGraphLocked() != s.receipts.cache {
			return publicationGapError()
		}
		begin = s.receipts.cache.BeginStoredReplicatedGraphMutation
	}
	graphTx, err := begin(ctx, vertices, edges, ts, uint64(4*e.wireSize))
	if err != nil {
		return graphMutationError(err)
	}
	pub.graph = graphTx
	projection, err := graphMutationProjection(graphTx.Result(), vertices, vi, ei)
	if err != nil {
		return connect.NewError(connect.CodeInternal, err)
	}
	local, err := e.withProjection(projection)
	if err != nil {
		return connect.NewError(connect.CodeInternal, err)
	}
	if prior, ok := pending.localReceipt.(*graphMutationEnvelope); ok && sameGraphMutationProjection(prior.Projection, local.Projection) && sameGraphMutationIntent(prior, local) {
		local = prior
	}
	if err := s.validateReplicationFrame(local); err != nil {
		return err
	}
	beforeWAL := func() error {
		if err := graphTx.CheckBeforeWAL(); err != nil {
			return graphMutationError(err)
		}
		return nil
	}
	return pub.publishReceipt(ctx, seq, ts, local, beforeWAL, pending)
}

func maximalGraphMutationEnvelope(e *graphMutationEnvelope) (*graphMutationEnvelope, error) {
	vertices, vi, edges, ei := graphMutationEffects(e, false)
	result := graphcache.GraphMutationResult{}
	for _, v := range vertices {
		outcome := graphcache.PutOutcomeAppliedAndLive
		if v.CausalBarrier {
			outcome = graphcache.PutOutcomeExpired
		}
		result.Vertices.Outcomes = append(result.Vertices.Outcomes, outcome)
	}
	result.Edges = make([]graphcache.EdgeAddOutcome, len(edges))
	for i := range result.Edges {
		result.Edges[i].Accepted = true
	}
	projection, err := graphMutationProjection(result, vertices, vi, ei)
	if err != nil {
		return nil, err
	}
	return e.withProjection(projection)
}

func sameGraphMutationProjection(a, b []*pb.GraphMutationProjection) bool {
	return slices.EqualFunc(a, b, func(x, y *pb.GraphMutationProjection) bool { return proto.Equal(x, y) })
}

// Committed WAL replay may expire a previously live Vertex, but may neither
// re-admit effects nor change immutable origin decisions.
func graphMutationReplayProjectionMatches(recorded, replayed []*pb.GraphMutationProjection) bool {
	if len(recorded) != len(replayed) {
		return false
	}
	for i, left := range recorded {
		right := replayed[i]
		if proto.Equal(left, right) {
			continue
		}
		if left.GetItemIndex() != right.GetItemIndex() {
			return false
		}
		live, barrier := left.GetPutVertex().GetLive(), right.GetPutVertex().GetCausalBarrier()
		if live == nil || live.GetExpiration() == nil || live.GetExpiration().CheckValid() != nil || barrier == nil || barrier.GetKey() != live.GetKey() {
			return false
		}
	}
	return true
}

func replayGraphMutation(graph *graphcache.GraphCache[string, *pb.Vertex], e *graphMutationEnvelope) error {
	vertices, vi, edges, ei := graphMutationEffects(e, true)
	tx, err := graph.BeginReplicatedGraphMutation(context.Background(), vertices, edges, e.HLC, uint64(4*e.wireSize))
	if err != nil {
		return err
	}
	defer tx.Abort()
	replayed, err := graphMutationProjection(tx.Result(), vertices, vi, ei)
	if err != nil {
		return err
	}
	if !graphMutationReplayProjectionMatches(e.Projection, replayed) {
		return walwire.Invalidf("mixed graph projection drift")
	}
	tx.Commit()
	return nil
}
