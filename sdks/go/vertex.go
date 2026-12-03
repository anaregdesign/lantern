package client

import (
	"context"
	"time"

	pb "github.com/anaregdesign/lantern/pb/graph/v1"
)

// VertexInput describes one vertex for the batch PutVertices API.
type VertexInput struct {
	Key        string
	Value      any
	Expiration time.Time
}

// VertexPutResult identifies one vertex and its application outcome.
type VertexPutResult struct {
	Key     string
	Outcome PutOutcome
}

// GetVertex fetches the vertex at key.
//
// Presence vs. nil-value semantics:
//   - Absent key  → returns (nil, err) where errors.Is(err, ErrNotFound) is true.
//   - Present key holding an explicit nil value (the proto Vertex_Nil tombstone,
//     written by passing a Go nil to PutVertex/PutVertexAt) → returns a
//     non-nil *Vertex whose Kind() reports VertexKindNil and a nil error.
//
// Callers that need to distinguish "missing" from "present-but-nil" must
// check errors.Is(err, ErrNotFound) rather than only the returned pointer.
func (l *Lantern) GetVertex(ctx context.Context, key string) (*Vertex, error) {
	ctx, cancel := l.applyTimeout(ctx)
	defer cancel()
	resp, err := unary(ctx, l, &pb.GetVertexRequest{Key: key}, l.client.GetVertex)
	if err != nil {
		return nil, err
	}
	return resp.Vertex, nil
}

// PutVertex upserts a single vertex with a relative TTL and returns the
// server-authoritative outcome. A non-positive ttl stores the vertex
// permanently (no decay); see expirationFromTTL.
func (l *Lantern) PutVertex(ctx context.Context, key string, value any, ttl time.Duration) (PutOutcome, error) {
	observedAt := l.now()
	expiration := expirationFromTTLAt(ttl, observedAt)
	return l.putVertexAt(ctx, key, value, expiration, initiallyLiveAt(expiration, observedAt))
}

// PutVertexAt upserts a single vertex with an absolute expiration time and
// returns its bounded, server-authoritative outcome.
func (l *Lantern) PutVertexAt(ctx context.Context, key string, value any, expiration time.Time) (PutOutcome, error) {
	return l.putVertexAt(ctx, key, value, expiration, initiallyLiveAt(expiration, l.now()))
}

func (l *Lantern) putVertexAt(ctx context.Context, key string, value any, expiration time.Time, initiallyLive bool) (PutOutcome, error) {
	v, err := nativeVertex{key: key, value: value, expiration: expiration}.asVertex()
	if err != nil {
		return 0, err
	}
	ctx, cancel := l.applyTimeout(ctx)
	defer cancel()
	resp, err := unary(ctx, l, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{v}}, l.client.PutVertices)
	if err != nil {
		return 0, err
	}
	if err := mutationAcceptanceFromProto(resp); err != nil {
		return 0, err
	}
	inputs := []VertexInput{{Key: key, Expiration: expiration}}
	results, err := vertexPutResults(inputs, resp.GetOutcomes())
	if err != nil {
		return 0, err
	}
	return clientBoundedVertexPutResults(results, inputs, []bool{initiallyLive}, l.now())[0].Outcome, nil
}

// PutVertexIfAbsent conditionally upserts a single vertex with a relative TTL,
// applying the write only when no live vertex already exists at key (SET NX,
// #896). It returns the server-authoritative outcome;
// PutOutcomeConditionNotMet means an existing live vertex left the stored
// value and expiration untouched. "Live" follows the
// server's #750 visibility rule, so an expired-but-uncollected vertex does not
// block the write. Because the server performs the existence check and the
// store atomically, this closes the check-then-act race that a
// GetVertex-then-PutVertex sequence has.
func (l *Lantern) PutVertexIfAbsent(ctx context.Context, key string, value any, ttl time.Duration) (PutOutcome, error) {
	observedAt := l.now()
	expiration := expirationFromTTLAt(ttl, observedAt)
	return l.putVertexIfAbsentAt(ctx, key, value, expiration, initiallyLiveAt(expiration, observedAt))
}

// PutVertexIfAbsentAt is PutVertexIfAbsent with an absolute expiration time.
func (l *Lantern) PutVertexIfAbsentAt(ctx context.Context, key string, value any, expiration time.Time) (PutOutcome, error) {
	return l.putVertexIfAbsentAt(ctx, key, value, expiration, initiallyLiveAt(expiration, l.now()))
}

func (l *Lantern) putVertexIfAbsentAt(ctx context.Context, key string, value any, expiration time.Time, initiallyLive bool) (PutOutcome, error) {
	v, err := nativeVertex{key: key, value: value, expiration: expiration}.asVertex()
	if err != nil {
		return 0, err
	}
	ctx, cancel := l.applyTimeout(ctx)
	defer cancel()
	resp, err := unary(ctx, l, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{v}, IfAbsent: true}, l.client.PutVertices)
	if err != nil {
		return 0, err
	}
	if err := mutationAcceptanceFromProto(resp); err != nil {
		return 0, err
	}
	results, err := vertexPutResults([]VertexInput{{Key: key}}, resp.GetOutcomes())
	if err != nil {
		return 0, err
	}
	inputs := []VertexInput{{Key: key, Expiration: expiration}}
	return clientBoundedVertexPutResults(results, inputs, []bool{initiallyLive}, l.now())[0].Outcome, nil
}

// PutVertices upserts a batch of vertices. Large batches are automatically
// chunked according to WithBatchChunkSize (default 1000).
//
// Partial-write semantics: chunks are sent sequentially. If chunk N fails,
// the responses from chunks 0..N-1 have been fully observed and validated.
// The returned error is a *BatchError whose Written field records that input
// prefix length, so callers can resume with
// inputs[err.Written:]. errors.Is / errors.As continue to work against the
// wrapped SDK sentinel.
func (l *Lantern) PutVertices(ctx context.Context, inputs []VertexInput) ([]VertexPutResult, error) {
	if len(inputs) == 0 {
		return []VertexPutResult{}, nil
	}
	initiallyLive := vertexInitialLiveness(inputs, l.now())
	vs := make([]*pb.Vertex, 0, len(inputs))
	for _, in := range inputs {
		v, err := nativeVertex{key: in.Key, value: in.Value, expiration: in.Expiration}.asVertex()
		if err != nil {
			return nil, err
		}
		vs = append(vs, v)
	}
	var results []VertexPutResult
	offset, undisclosed := 0, false
	_, err := runBatchWrite(ctx, l, vs, func(ctx context.Context, chunk []*pb.Vertex) (int32, error) {
		resp, err := unary(ctx, l, &pb.PutVerticesRequest{Vertices: chunk}, l.client.PutVertices)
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
		chunkResults, err := vertexPutResults(chunkInputs, resp.GetOutcomes())
		if err != nil {
			return 0, err
		}
		results = append(results, chunkResults...)
		return int32(len(chunk)), nil
	})
	if undisclosed {
		return nil, err
	}
	return clientBoundedVertexPutResults(results, inputs[:len(results)], initiallyLive[:len(results)], l.now()), err
}

// PutVerticesIfAbsent conditionally upserts a batch of vertices, applying each
// write only when no live vertex already exists at its key (SET NX, #896).
// Large batches are automatically chunked according to WithBatchChunkSize.
//
// It returns one request-index-aligned VertexPutResult for every input.
// PutOutcomeConditionNotMet identifies keys left untouched because a live
// vertex already existed. "Live" follows the server's #750 visibility rule,
// so expired-but-uncollected vertices do not block writes. Each key's
// existence check and store happen atomically server-side, closing the
// check-then-act race of a GetVertices-then-PutVertices sequence.
//
// Partial-write semantics match PutVertices: chunks are sent sequentially and
// on failure the returned error is a *BatchError whose Written field records
// the number of inputs in fully observed prior chunks. The failed current
// chunk may already have committed without a usable response. Its original
// outcomes cannot be recovered by replay: an explicit retry performs a new
// condition evaluation and may return PutOutcomeConditionNotMet. Reconcile
// current state before choosing whether to retry inputs[err.Written:].
func (l *Lantern) PutVerticesIfAbsent(ctx context.Context, inputs []VertexInput) ([]VertexPutResult, error) {
	if len(inputs) == 0 {
		return []VertexPutResult{}, nil
	}
	initiallyLive := vertexInitialLiveness(inputs, l.now())
	vs := make([]*pb.Vertex, 0, len(inputs))
	for _, in := range inputs {
		v, verr := nativeVertex{key: in.Key, value: in.Value, expiration: in.Expiration}.asVertex()
		if verr != nil {
			return nil, verr
		}
		vs = append(vs, v)
	}
	var results []VertexPutResult
	offset, undisclosed := 0, false
	_, err := runBatchWrite(ctx, l, vs, func(ctx context.Context, chunk []*pb.Vertex) (int32, error) {
		resp, rerr := unary(ctx, l, &pb.PutVerticesRequest{Vertices: chunk, IfAbsent: true}, l.client.PutVertices)
		if rerr != nil {
			return 0, rerr
		}
		chunkInputs := inputs[offset : offset+len(chunk)]
		offset += len(chunk)
		if err := mutationAcceptanceFromProto(resp); err != nil {
			if _, accepted := err.(*MutationAcceptance); accepted {
				undisclosed = true
			}
			return 0, err
		}
		chunkResults, rerr := vertexPutResults(chunkInputs, resp.GetOutcomes())
		if rerr != nil {
			return 0, rerr
		}
		results = append(results, chunkResults...)
		return int32(len(chunk)), nil
	})
	if undisclosed {
		return nil, err
	}
	return clientBoundedVertexPutResults(results, inputs[:len(results)], initiallyLive[:len(results)], l.now()), err
}

// DeleteVertex removes the vertex identified by key. The returned
// bool reports whether the vertex existed (and was therefore removed
// by this call).
func (l *Lantern) DeleteVertex(ctx context.Context, key string) (bool, error) {
	ctx, cancel := l.applyTimeout(ctx)
	defer cancel()
	resp, err := unary(ctx, l, &pb.DeleteVertexRequest{Key: key}, l.client.DeleteVertex)
	if err != nil {
		return false, err
	}
	if err := mutationAcceptanceFromProto(resp); err != nil {
		return false, err
	}
	return resp.GetExisted(), nil
}

// DeleteVertices removes a batch of vertices. Automatically chunked to
// respect the server's MaxBatchSize cap. Edges incident to removed vertices
// are reaped lazily by the server's GC loop.
//
// Returns the number of keys that actually existed and were therefore
// removed (summed across chunks). Keys absent at call time are silently
// skipped — they do not appear in the count and do not produce errors.
// An unavailable response leaves the current chunk's original count
// unknown; WithRetry and Failover do not automatically replay it.
//
// Partial-write semantics: chunks are sent sequentially. On failure the
// returned error is a *BatchError whose Written field records the input-prefix
// length whose chunk responses were fully observed. Reconcile the failed
// chunk before explicitly deciding whether to send keys[err.Written:].
func (l *Lantern) DeleteVertices(ctx context.Context, keys []string) (int, error) {
	return runBatchWrite(ctx, l, keys, func(ctx context.Context, chunk []string) (int32, error) {
		resp, err := unary(ctx, l, &pb.DeleteVerticesRequest{Keys: chunk}, l.client.DeleteVertices)
		if err != nil {
			return 0, err
		}
		if err := mutationAcceptanceFromProto(resp); err != nil {
			return 0, err
		}
		return resp.GetDeleted(), nil
	})
}

// GetVertices reads a batch of vertices in one (or a few chunked) round
// trips. Vertices present at call time are returned in found; keys that did
// not exist (or had expired) are returned in missing. Order is unspecified;
// callers should match by Vertex.Key. Automatically chunked to respect the
// server's MaxBatchSize cap.
func (l *Lantern) GetVertices(ctx context.Context, keys []string) (found []*Vertex, missing []string, err error) {
	err = runBatchRead(ctx, l, keys, func(ctx context.Context, chunk []string) error {
		resp, rerr := unary(ctx, l, &pb.GetVerticesRequest{Keys: chunk}, l.client.GetVertices)
		if rerr != nil {
			return rerr
		}
		found = append(found, resp.GetVertices()...)
		missing = append(missing, resp.GetMissing()...)
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return found, missing, nil
}
