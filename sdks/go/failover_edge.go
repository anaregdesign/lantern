package client

import (
	"context"
	"fmt"
	"time"
)

// AddEdge sends once to the current endpoint and returns the
// post-accumulation effective weight (#897). An unavailable response leaves
// the result ambiguous, even with WithIdempotentAdds.
func (f *Failover) AddEdge(ctx context.Context, tail, head string, weight float32, ttl time.Duration) (float32, error) {
	return f.AddEdgeAt(ctx, tail, head, weight, expirationFromTTL(ttl))
}

// AddEdgeAt sends once to the current endpoint. It mints the contrib id
// once for this call but does not replay after an ambiguous response.
func (f *Failover) AddEdgeAt(ctx context.Context, tail, head string, weight float32, expiration time.Time) (float32, error) {
	ids := f.nextContribIDs(1)
	var effective float32
	err := f.call(ctx, "AddEdgeAt", func(l failoverNode) error {
		w, e := l.addEdgeAtWithIDs(ctx, tail, head, weight, expiration, ids)
		effective = w
		return e
	})
	return effective, err
}

// AddEdges sends each batch chunk once to the current endpoint. Per-edge
// contrib ids are minted once for the call, but cannot prove the original
// result after an intervening Delete. The returned effective weights (#897)
// are index-aligned with inputs.
func (f *Failover) AddEdges(ctx context.Context, inputs []EdgeInput) ([]float32, error) {
	ids := f.nextContribIDs(len(inputs))
	var effective []float32
	err := f.call(ctx, "AddEdges", func(l failoverNode) error {
		w, e := l.addEdgesWithIDs(ctx, inputs, ids)
		effective = w
		return e
	})
	return effective, err
}

// AddEdgesWithIDs sends caller-owned IDs once on the current endpoint.
// Neither an unavailable response nor the IDs themselves prove the original
// effective weights; this path never rotates or automatically retries.
func (f *Failover) AddEdgesWithIDs(ctx context.Context, inputs []EdgeAddInput) ([]float32, error) {
	edges, ids, err := explicitAddInputs(inputs)
	if err != nil {
		return nil, err
	}
	if len(inputs) == 0 {
		return []float32{}, nil
	}
	var effective []float32
	err = f.call(ctx, "AddEdgesWithIDs", func(node failoverNode) error {
		var callErr error
		effective, callErr = node.addEdgesWithIDs(ctx, edges, ids)
		return callErr
	})
	if err != nil {
		return nil, err
	}
	if len(effective) != len(inputs) {
		return nil, fmt.Errorf("lantern: server returned %d Add outcomes for %d contributions", len(effective), len(inputs))
	}
	return effective, nil
}

// AddEdgeWithID is the one-item relative-TTL facade over AddEdgesWithIDs.
func (f *Failover) AddEdgeWithID(ctx context.Context, tail, head string, weight float32, ttl time.Duration, id ContribID) (float32, error) {
	return f.AddEdgeAtWithID(ctx, tail, head, weight, expirationFromTTL(ttl), id)
}

// AddEdgeAtWithID is the one-item absolute-expiration facade over AddEdgesWithIDs.
func (f *Failover) AddEdgeAtWithID(ctx context.Context, tail, head string, weight float32, expiration time.Time, id ContribID) (float32, error) {
	effective, err := f.AddEdgesWithIDs(ctx, []EdgeAddInput{{
		Edge:      EdgeInput{Tail: tail, Head: head, Weight: weight, Expiration: expiration},
		ContribID: id,
	}})
	if err != nil {
		return 0, err
	}
	return effective[0], nil
}

// AddDecayingEdge forwards the geometric decay staircase (see the *Lantern
// method of the same name) on the current endpoint. The curve is expanded
// ONCE — one base time and one mint of the per-contribution ids. An
// unavailable response does not trigger replay because an intervening
// Delete can remove those ids. It returns the edge's post-add effective
// (live-sum) weight.
func (f *Failover) AddDecayingEdge(ctx context.Context, tail, head string, opts DecayOpts) (float32, error) {
	inputs, err := DecayContributions(tail, head, opts, time.Now())
	if err != nil {
		return 0, err
	}
	ids := f.nextContribIDs(len(inputs))
	var effective []float32
	err = f.call(ctx, "AddDecayingEdge", func(l failoverNode) error {
		w, e := l.addEdgesWithIDs(ctx, inputs, ids)
		effective = w
		return e
	})
	if err != nil {
		return 0, err
	}
	if len(effective) == 0 {
		return 0, nil
	}
	return effective[len(effective)-1], nil
}

// nextContribIDs mints n contrib ids from the failover-level generator, or
// nil when idempotent adds are disabled (contribIDs is nil). The keys
// identify this contribution while it remains live; they do not authorize
// automatic failover after an ambiguous Add result.
func (f *Failover) nextContribIDs(n int) [][]byte {
	if f.contribIDs == nil {
		return nil
	}
	return f.contribIDs.Next(n)
}

// PutEdge resolves ttl once, then forwards the same absolute expiration to
// each endpoint's PutEdgeAt while failing over on ErrUnavailable.
func (f *Failover) PutEdge(ctx context.Context, tail, head string, weight float32, ttl time.Duration) (PutOutcome, error) {
	observedAt := f.now()
	expiration := expirationFromTTLAt(ttl, observedAt)
	return f.putEdgeAt(ctx, "PutEdge", tail, head, weight, expiration, initiallyLiveAt(expiration, observedAt))
}

func (f *Failover) putEdgeAt(ctx context.Context, method, tail, head string, weight float32, expiration time.Time, initiallyLive bool) (PutOutcome, error) {
	var outcome PutOutcome
	err := f.call(ctx, method, func(l failoverNode) error {
		var err error
		outcome, err = l.PutEdgeAt(ctx, tail, head, weight, expiration)
		return err
	})
	return clientBoundedPutOutcome(outcome, initiallyLive, expiration, f.now()), err
}

// PutEdgeAt forwards to the current endpoint's PutEdgeAt, failing over on
// ErrUnavailable.
func (f *Failover) PutEdgeAt(ctx context.Context, tail, head string, weight float32, expiration time.Time) (PutOutcome, error) {
	return f.putEdgeAt(ctx, "PutEdgeAt", tail, head, weight, expiration, initiallyLiveAt(expiration, f.now()))
}

// PutEdges forwards to the current endpoint's PutEdges, failing over on
// ErrUnavailable.
func (f *Failover) PutEdges(ctx context.Context, inputs []EdgeInput) ([]EdgePutResult, error) {
	initiallyLive := edgeInitialLiveness(inputs, f.now())
	var results []EdgePutResult
	err := f.call(ctx, "PutEdges", func(l failoverNode) error {
		var err error
		results, err = l.PutEdges(ctx, inputs)
		return err
	})
	return clientBoundedEdgePutResults(results, inputs[:len(results)], initiallyLive[:len(results)], f.now()), err
}

// GetEdge forwards to the current endpoint's GetEdge, failing over on
// ErrUnavailable.
func (f *Failover) GetEdge(ctx context.Context, tail, head string) (*Edge, error) {
	var out *Edge
	err := f.call(ctx, "GetEdge", func(l failoverNode) error {
		e, ie := l.GetEdge(ctx, tail, head)
		out = e
		return ie
	})
	return out, err
}

// GetEdges forwards to the current endpoint's GetEdges, failing over on
// ErrUnavailable.
func (f *Failover) GetEdges(ctx context.Context, refs []EdgeRef) (found []*Edge, missing []EdgeRef, err error) {
	e := f.call(ctx, "GetEdges", func(l failoverNode) error {
		var ie error
		found, missing, ie = l.GetEdges(ctx, refs)
		return ie
	})
	return found, missing, e
}

// ScanEdges forwards to the current endpoint's ScanEdges, failing over on
// ErrUnavailable. As with ScanVertices the cursor is a shared-keyspace
// radix position, so a mid-scan rotation resumes correctly.
func (f *Failover) ScanEdges(ctx context.Context, opts ...EdgeScanOption) (edges []*Edge, nextCursor []byte, err error) {
	e := f.call(ctx, "ScanEdges", func(l failoverNode) error {
		var ie error
		edges, nextCursor, ie = l.ScanEdges(ctx, opts...)
		return ie
	})
	return edges, nextCursor, e
}

// DeleteEdgesByPrefix sends once to the current endpoint; replay could
// delete the next capped set of edges.
func (f *Failover) DeleteEdgesByPrefix(ctx context.Context, opts ...DeleteEdgesByPrefixOption) (uint64, error) {
	var deleted uint64
	err := f.call(ctx, "DeleteEdgesByPrefix", func(l failoverNode) error {
		d, e := l.DeleteEdgesByPrefix(ctx, opts...)
		deleted = d
		return e
	})
	return deleted, err
}

// DeleteEdge sends once to the current endpoint; an unavailable response
// leaves the original existed result unknown and is never replayed.
func (f *Failover) DeleteEdge(ctx context.Context, tail, head string) (bool, error) {
	var existed bool
	err := f.call(ctx, "DeleteEdge", func(l failoverNode) error {
		b, e := l.DeleteEdge(ctx, tail, head)
		existed = b
		return e
	})
	return existed, err
}

// DeleteEdges sends once per chunk to the current endpoint; an
// unavailable response leaves the current chunk's result unknown.
func (f *Failover) DeleteEdges(ctx context.Context, refs []EdgeRef) (int, error) {
	var deleted int
	err := f.call(ctx, "DeleteEdges", func(l failoverNode) error {
		d, e := l.DeleteEdges(ctx, refs)
		deleted = d
		return e
	})
	return deleted, err
}

// DeleteEdgeContributions sends once to the current endpoint; an uncertain
// response is not retried or rotated because the original existed values
// could change even when the supplied IDs are the same.
func (f *Failover) DeleteEdgeContributions(ctx context.Context, refs []EdgeContributionRef) ([]bool, int, error) {
	if _, err := edgeContributionKeys(refs); err != nil {
		return nil, 0, err
	}
	if len(refs) == 0 {
		return []bool{}, 0, nil
	}
	var existed []bool
	var deleted int
	err := f.call(ctx, "DeleteEdgeContributions", func(node failoverNode) error {
		var callErr error
		existed, deleted, callErr = node.DeleteEdgeContributions(ctx, refs)
		return callErr
	})
	return existed, deleted, err
}

// DeleteEdgeContribution is the one-item plural facade.
func (f *Failover) DeleteEdgeContribution(ctx context.Context, tail, head string, id ContribID) (bool, error) {
	existed, _, err := f.DeleteEdgeContributions(ctx, []EdgeContributionRef{{Tail: tail, Head: head, ContribID: id}})
	if err != nil {
		return false, err
	}
	if len(existed) != 1 {
		return false, fmt.Errorf("lantern: server returned %d outcomes for one contribution", len(existed))
	}
	return existed[0], nil
}
