package client

import (
	"context"
	"time"

	pb "github.com/anaregdesign/lantern/pb/graph/v1"
)

// Edge re-exports the generated protobuf Edge type so SDK callers do not
// need to import the pb package directly. It is a true Go type alias, not a
// parallel struct: client.Edge and pb.Edge are the same type, freely
// interchangeable without conversion.
//
// Use EdgeExpiration to read the Expiration field as a Go time.Time.
type Edge = pb.Edge

// EdgeExpiration returns the absolute expiration carried by e, or the zero
// time if no expiration was set on the server response.
func EdgeExpiration(e *Edge) time.Time {
	if e == nil || e.Expiration == nil {
		return time.Time{}
	}
	return e.Expiration.AsTime()
}

// EdgeInput describes one edge for the batch AddEdges / PutEdges APIs.
type EdgeInput struct {
	Tail       string
	Head       string
	Weight     float32
	Expiration time.Time
}

// EdgeRef identifies an edge by its (tail, head) pair without weight.
// Used by DeleteEdges.
type EdgeRef struct {
	Tail string
	Head string
}

// EdgePutResult identifies one edge and its application outcome.
type EdgePutResult struct {
	Tail    string
	Head    string
	Outcome PutOutcome
}

// GetEdge fetches the edge weight (and any expiration) between tail and head.
func (l *Lantern) GetEdge(ctx context.Context, tail string, head string) (*Edge, error) {
	ctx, cancel := l.applyTimeout(ctx)
	defer cancel()
	resp, err := unary(ctx, l, &pb.GetEdgeRequest{Tail: tail, Head: head}, l.client.GetEdge)
	if err != nil {
		return nil, err
	}
	return resp.Edge, nil
}

// AddEdge accumulates weight onto the (tail, head) pair: repeated calls with
// the same endpoints sum their weights. A non-positive ttl stores the edge
// permanently (no decay); see expirationFromTTL.
//
// It returns the edge's post-accumulation effective weight (#897): the live
// weight sum after this contribution was folded in, so an additive write can
// read back its own running total without a follow-up GetEdge. This is a
// serving-node local view — under active replication a peer may hold
// contributions not yet streamed in — so treat it as a fast local estimate,
// not a cluster-wide total.
//
// WithIdempotentAdds attaches a per-call ContribID so identical re-delivery
// is ignored while the contribution remains live. A Delete or expiration
// removes that protection, so WithRetry and Failover never automatically
// replay an ambiguous plain Add. Calling AddEdge twice yourself still sums.
// On a dedup no-op the returned weight is the current live sum.
func (l *Lantern) AddEdge(ctx context.Context, tail string, head string, weight float32, ttl time.Duration) (float32, error) {
	return l.AddEdgeAt(ctx, tail, head, weight, expirationFromTTL(ttl))
}

// AddEdgeAt is AddEdge with an absolute expiration.
func (l *Lantern) AddEdgeAt(ctx context.Context, tail string, head string, weight float32, expiration time.Time) (float32, error) {
	return l.addEdgeAtWithIDs(ctx, tail, head, weight, expiration, l.nextContribIDs(1))
}

// addEdgeAtWithIDs is AddEdgeAt with caller-supplied contrib ids (or nil for
// the legacy additive path). Splitting the id source out of the request
// builder lets the failover wrapper mint ids once for each logical call.
func (l *Lantern) addEdgeAtWithIDs(ctx context.Context, tail string, head string, weight float32, expiration time.Time, ids [][]byte) (float32, error) {
	ctx, cancel := l.applyTimeout(ctx)
	defer cancel()
	resp, err := unary(ctx, l, &pb.AddEdgesRequest{
		Edges:      []*pb.Edge{{Tail: tail, Head: head, Weight: weight, Expiration: expirationTimestamp(expiration)}},
		ContribIds: ids,
	}, l.client.AddEdges)
	if err != nil {
		return 0, err
	}
	if err := mutationAcceptanceFromProto(resp); err != nil {
		return 0, err
	}
	if ew := resp.GetEffectiveWeights(); len(ew) > 0 {
		return ew[0], nil
	}
	return 0, nil
}

// AddEdges accumulates weight onto a batch of edges. Automatically chunked.
//
// It returns the per-edge post-accumulation effective weights (#897),
// index-aligned with inputs — the live weight sum of each edge after its
// contribution was applied. As with AddEdge this is a serving-node local
// view. On error the slice is nil; use the *BatchError's Written field to
// identify the confirmed prefix (see below).
//
// Partial-write semantics: chunks are sent sequentially. On failure the
// returned error is a *BatchError whose Written field records the number of
// edges whose chunk responses were fully observed. The failed chunk may
// already have committed, so reconcile before choosing whether to resend
// inputs[err.Written:].
//
// With WithIdempotentAdds the SDK stamps each contribution with a per-call
// ContribID. Its deduplication lasts only while that contribution is live;
// it cannot recover the original result after Delete or expiration. IDs
// are regenerated on each AddEdges invocation, so an application-level
// resume is not idempotent either. For replay-safe results use
// AddEdgesWithReceipt with persisted operation IDs.
func (l *Lantern) AddEdges(ctx context.Context, inputs []EdgeInput) ([]float32, error) {
	return l.addEdgesWithIDs(ctx, inputs, l.nextContribIDs(len(inputs)))
}

// addEdgesWithIDs is AddEdges with caller-supplied contrib ids (or nil for
// the legacy additive path). When ids is non-nil it must be index-aligned
// with inputs; each chunk receives its contiguous sub-slice. Minting the ids
// once here preserves contribution identity within one logical call but
// does not authorize retry after an ambiguous response.
func (l *Lantern) addEdgesWithIDs(ctx context.Context, inputs []EdgeInput, ids [][]byte) ([]float32, error) {
	if len(inputs) == 0 {
		return nil, nil
	}
	effective := make([]float32, 0, len(inputs))
	sent := 0
	_, err := runBatchWrite(ctx, l, edgesFrom(inputs), func(ctx context.Context, chunk []*pb.Edge) (int32, error) {
		var chunkIDs [][]byte
		if ids != nil {
			chunkIDs = ids[sent : sent+len(chunk)]
		}
		resp, err := unary(ctx, l, &pb.AddEdgesRequest{Edges: chunk, ContribIds: chunkIDs}, l.client.AddEdges)
		if err != nil {
			return 0, err
		}
		sent += len(chunk)
		if err := mutationAcceptanceFromProto(resp); err != nil {
			return 0, err
		}
		// effective_weights is index-aligned per chunk; appending in chunk
		// order keeps the aggregate aligned with inputs.
		effective = append(effective, resp.GetEffectiveWeights()...)
		return 0, nil
	})
	if err != nil {
		return nil, err
	}
	return effective, nil
}

// nextContribIDs returns n per-edge idempotency keys for one Add* request,
// or nil when WithIdempotentAdds is not set (nil → the wire carries no
// contrib_ids, i.e. the legacy additive path). It delegates to the client's
// contribution ID generator, whose byte layout is pinned by #922's golden vectors.
func (l *Lantern) nextContribIDs(n int) [][]byte {
	if !l.opts.idempotentAdds {
		return nil
	}
	return l.contribIDs.Next(n)
}

// PutEdge overwrites the (tail, head) pair. A non-positive ttl stores the
// edge permanently (no decay); see expirationFromTTL.
func (l *Lantern) PutEdge(ctx context.Context, tail string, head string, weight float32, ttl time.Duration) (PutOutcome, error) {
	observedAt := l.now()
	expiration := expirationFromTTLAt(ttl, observedAt)
	return l.putEdgeAt(ctx, tail, head, weight, expiration, initiallyLiveAt(expiration, observedAt))
}

// PutEdgeAt is PutEdge with an absolute expiration.
func (l *Lantern) PutEdgeAt(ctx context.Context, tail string, head string, weight float32, expiration time.Time) (PutOutcome, error) {
	return l.putEdgeAt(ctx, tail, head, weight, expiration, initiallyLiveAt(expiration, l.now()))
}

func (l *Lantern) putEdgeAt(ctx context.Context, tail string, head string, weight float32, expiration time.Time, initiallyLive bool) (PutOutcome, error) {
	ctx, cancel := l.applyTimeout(ctx)
	defer cancel()
	resp, err := unary(ctx, l, &pb.PutEdgesRequest{
		Edges: []*pb.Edge{{Tail: tail, Head: head, Weight: weight, Expiration: expirationTimestamp(expiration)}},
	}, l.client.PutEdges)
	if err != nil {
		return 0, err
	}
	if err := mutationAcceptanceFromProto(resp); err != nil {
		return 0, err
	}
	inputs := []EdgeInput{{Tail: tail, Head: head, Expiration: expiration}}
	results, err := edgePutResults(inputs, resp.GetOutcomes())
	if err != nil {
		return 0, err
	}
	return clientBoundedEdgePutResults(results, inputs, []bool{initiallyLive}, l.now())[0].Outcome, nil
}

// PutEdges overwrites a batch of edges and returns one request-index-aligned
// authoritative outcome per input. Automatically chunked.
//
// Partial-write semantics: chunks are sent sequentially. On failure the
// returned error is a *BatchError whose Written field records the input-prefix
// length whose outcome vectors were fully observed and validated, so callers
// can resume with inputs[err.Written:].
// Unlike AddEdges, PutEdges is idempotent, so a full retry from index 0 is
// also safe (it will overwrite the already-committed prefix).
func (l *Lantern) PutEdges(ctx context.Context, inputs []EdgeInput) ([]EdgePutResult, error) {
	if len(inputs) == 0 {
		return []EdgePutResult{}, nil
	}
	initiallyLive := edgeInitialLiveness(inputs, l.now())
	var results []EdgePutResult
	offset, undisclosed := 0, false
	_, err := runBatchWrite(ctx, l, edgesFrom(inputs), func(ctx context.Context, chunk []*pb.Edge) (int32, error) {
		resp, err := unary(ctx, l, &pb.PutEdgesRequest{Edges: chunk}, l.client.PutEdges)
		if err != nil {
			return 0, err
		}
		chunkInputs := inputs[offset : offset+len(chunk)]
		offset += len(chunk)
		if err := mutationAcceptanceFromProto(resp); err != nil {
			if _, accepted := err.(*MutationAcceptance); accepted {
				undisclosed = true
			}
			return 0, err
		}
		chunkResults, err := edgePutResults(chunkInputs, resp.GetOutcomes())
		if err != nil {
			return 0, err
		}
		results = append(results, chunkResults...)
		return int32(len(chunk)), nil
	})
	if undisclosed {
		return nil, err
	}
	return clientBoundedEdgePutResults(results, inputs[:len(results)], initiallyLive[:len(results)], l.now()), err
}

// DeleteEdge removes the (tail, head) edge. The returned bool reports
// whether the edge existed (and was therefore removed by this call).
func (l *Lantern) DeleteEdge(ctx context.Context, tail string, head string) (bool, error) {
	ctx, cancel := l.applyTimeout(ctx)
	defer cancel()
	resp, err := unary(ctx, l, &pb.DeleteEdgeRequest{Tail: tail, Head: head}, l.client.DeleteEdge)
	if err != nil {
		return false, err
	}
	if err := mutationAcceptanceFromProto(resp); err != nil {
		return false, err
	}
	return resp.GetExisted(), nil
}

// DeleteEdges removes a batch of edges. Automatically chunked.
//
// Returns the number of edges that actually existed and were therefore
// removed (summed across chunks). Edges absent at call time are silently
// skipped — they do not appear in the count and do not produce errors.
// An unavailable response leaves the current chunk's original count
// unknown; WithRetry and Failover do not automatically replay it.
//
// Partial-write semantics: chunks are sent sequentially. On failure the
// returned error is a *BatchError whose Written field records the input-prefix
// length whose chunk responses were fully observed. Reconcile the failed
// chunk before explicitly deciding whether to send refs[err.Written:].
func (l *Lantern) DeleteEdges(ctx context.Context, refs []EdgeRef) (int, error) {
	if len(refs) == 0 {
		return 0, nil
	}
	keys := make([]*pb.EdgeKey, 0, len(refs))
	for _, r := range refs {
		keys = append(keys, &pb.EdgeKey{Tail: r.Tail, Head: r.Head})
	}
	return runBatchWrite(ctx, l, keys, func(ctx context.Context, chunk []*pb.EdgeKey) (int32, error) {
		resp, err := unary(ctx, l, &pb.DeleteEdgesRequest{Edges: chunk}, l.client.DeleteEdges)
		if err != nil {
			return 0, err
		}
		if err := mutationAcceptanceFromProto(resp); err != nil {
			return 0, err
		}
		return resp.GetDeleted(), nil
	})
}

// GetEdges reads a batch of edges in one (or a few chunked) round trips.
// Pairs present at call time are returned in found; pairs that did not exist
// (or had expired) are returned in missing. Order is unspecified; callers
// should match by (Edge.Tail, Edge.Head). Automatically chunked to respect
// the server's MaxBatchSize cap.
func (l *Lantern) GetEdges(ctx context.Context, refs []EdgeRef) (found []*Edge, missing []EdgeRef, err error) {
	if len(refs) == 0 {
		return nil, nil, nil
	}
	keys := make([]*pb.EdgeKey, 0, len(refs))
	for _, r := range refs {
		keys = append(keys, &pb.EdgeKey{Tail: r.Tail, Head: r.Head})
	}
	err = runBatchRead(ctx, l, keys, func(ctx context.Context, chunk []*pb.EdgeKey) error {
		resp, rerr := unary(ctx, l, &pb.GetEdgesRequest{Edges: chunk}, l.client.GetEdges)
		if rerr != nil {
			return rerr
		}
		found = append(found, resp.GetEdges()...)
		for _, m := range resp.GetMissing() {
			missing = append(missing, EdgeRef{Tail: m.GetTail(), Head: m.GetHead()})
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return found, missing, nil
}

func edgesFrom(inputs []EdgeInput) []*pb.Edge {
	edges := make([]*pb.Edge, 0, len(inputs))
	for _, in := range inputs {
		edges = append(edges, &pb.Edge{
			Tail:       in.Tail,
			Head:       in.Head,
			Weight:     in.Weight,
			Expiration: expirationTimestamp(in.Expiration),
		})
	}
	return edges
}
