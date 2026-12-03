package dataruntime

import (
	"context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/search"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/query"
	"github.com/anaregdesign/lantern/server/internal/rpcwire"
)

// SearchObservation keeps the executor's public metrics contract available to
// cross-module callers; query owns the terminal observation definition.
type SearchObservation = query.Observation

// SearchVertices delegates bounded execution and paging to query. The service
// retains graph publication cuts, namespace handling and authorization scopes.
func (s *Executor) SearchVertices(ctx context.Context, in *pb.SearchVerticesRequest) (*pb.SearchVerticesResponse, error) {
	var reserveOutput func(uint64) error
	if rt := s.runtime; in.GetProjection() == pb.SearchProjection_SEARCH_PROJECTION_FULL_VERTEX &&
		rt != nil && rt.tarp != nil && rt.tarp.diskSearch != nil {
		if reserve := rpcwire.ResponseMaterializationFrom(ctx); reserve != nil {
			reserveOutput = func(bytes uint64) error { return searchOutputRefusal(reserve(bytes)) }
		}
	}
	if s.searchPolicies != nil {
		var captureErr error
		ctx, captureErr = s.captureSearchPolicy(ctx)
		if captureErr != nil {
			return nil, captureErr
		}
	}
	record := func(observation query.Observation) {
		s.metrics.OnSearchExecution(observation)
		recordSearchSpan(ctx, observation)
	}
	page, err := s.searchEngineForRequest(ctx).SearchVertices(ctx, searchRequestFromProto(in), searchReader{service: s}, reserveOutput, record)
	// PublicAPI also checks the original data authority before output.
	if s.searchPolicies != nil {
		if checkErr := checkSearchPolicyOutput(ctx); checkErr != nil {
			return nil, checkErr
		}
	}
	if err != nil {
		return nil, searchRPCError(err)
	}
	return &pb.SearchVerticesResponse{
		Hits: page.Hits, NextCursor: page.NextCursor, EffectiveLimit: page.EffectiveLimit,
		Truncated: page.Truncated, ContinuationLimited: page.ContinuationLimited,
	}, nil
}

// The caller captures the managed Search policy before reserving or executing.
func (s *Executor) searchEngineForRequest(ctx context.Context) *searchEngine {
	if s.searchPolicies != nil {
		return ctx.Value(searchPolicyContextKey{}).(searchPolicyLease).effective.engine
	}
	return s.search
}

func recordSearchSpan(ctx context.Context, observation query.Observation) {
	trace.SpanFromContext(ctx).SetAttributes(
		attribute.String("lantern.search.mode", observation.Mode),
		attribute.Bool("lantern.search.phrase", observation.Phrase),
		attribute.String("lantern.search.fuzziness", observation.FuzzinessLabel()),
		attribute.Bool("lantern.search.prefix_terms", observation.PrefixTerms),
		attribute.Bool("lantern.search.prefix_present", observation.PrefixPresent),
		attribute.String("lantern.search.outcome", observation.Outcome),
		attribute.String("lantern.search.reason", observation.Reason),
		attribute.Int("lantern.search.results", observation.Results),
		attribute.Int64("lantern.search.query_bytes", observation.Stats.QueryBytes),
		attribute.Int64("lantern.search.query_tokens", observation.Stats.QueryTokens),
		attribute.Int64("lantern.search.query_clauses", observation.Stats.QueryClauses),
		attribute.Int64("lantern.search.query_terms", observation.Stats.QueryTerms),
		attribute.Int64("lantern.search.dictionary_visits", observation.Stats.DictionaryVisits),
		attribute.Int64("lantern.search.expansions_retained", observation.Stats.ExpansionRetained),
		attribute.Int64("lantern.search.posting_visits", observation.Stats.PostingVisits),
		attribute.Int64("lantern.search.position_visits", observation.Stats.PositionVisits),
		attribute.Int64("lantern.search.expiration_visits", observation.Stats.ExpirationVisits),
		attribute.Int64("lantern.search.candidate_visits", observation.Stats.CandidateVisits),
		attribute.Int64("lantern.search.candidate_skips", observation.Stats.CandidateSkips),
		attribute.Float64("lantern.search.analysis_duration_seconds", observation.Stats.AnalysisDuration.Seconds()),
		attribute.Float64("lantern.search.expansion_duration_seconds", observation.Stats.ExpansionDuration.Seconds()),
		attribute.Float64("lantern.search.selection_duration_seconds", observation.Stats.SelectionDuration.Seconds()),
		attribute.Float64("lantern.search.total_duration_seconds", observation.TotalDuration.Seconds()),
	)
}

// searchReader is the only query adapter allowed to read this executor's graph.
// Resolve the current backend on each capture so a runtime installed after
// construction retains the same publication and Snapshot ownership.
type searchReader struct{ service *Executor }

type searchGraphBackend interface {
	SearchVerticesMatchContext(ctx context.Context, query string, limit int, keyPrefix string, opts search.MatchOptions, phrase bool, budget search.Budget) ([]search.Result[string], search.Stats, error)
	SearchVerticesSnapshotContext(ctx context.Context, query string, limit int, keyPrefix string, opts search.MatchOptions, phrase bool, budget search.Budget) ([]graphcache.SearchSnapshotHit[string, *pb.Vertex], search.Stats, error)
}

func (r searchReader) Capture(ctx context.Context, spec query.Spec) (query.CaptureResult[*pb.SearchHit], error) {
	s := r.service
	rt := s.runtime
	if rt == nil || rt.tarp == nil || rt.tarp.diskSearch == nil {
		var captured query.CaptureResult[*pb.SearchHit]
		err := s.withPublicGraphReadRetry(ctx, func() error {
			// Keep backend failures separate from Graph publication failures.
			captured = captureRAMSearch(ctx, s.cache, spec)
			return nil
		})
		if err != nil {
			return query.CaptureResult[*pb.SearchHit]{}, err
		}
		captured.BackendError = searchOutputRefusal(captured.BackendError)
		return captured, nil
	}
	disk, db := rt.tarp.diskSearch, rt.tarp.db
	for {
		select {
		case <-searchPolicyInvalidated(ctx):
			return query.CaptureResult[*pb.SearchHit]{}, checkSearchPolicyOutput(ctx)
		default:
		}
		captured, err := s.capturePinnedDiskSearch(ctx, disk, db, spec)
		switch err {
		case nil:
			captured.BackendError = searchOutputRefusal(captured.BackendError)
			return captured, nil
		case errDiskSearchPublishing:
			// Wait outside the Graph and Snapshot latches, then recapture.
			if rt.closed.Load() {
				return query.CaptureResult[*pb.SearchHit]{BackendError: search.ErrIndexIncomplete}, nil
			}
			if err := disk.waitForPublication(ctx); err != nil {
				if ctx.Err() != nil {
					return query.CaptureResult[*pb.SearchHit]{BackendError: ctx.Err()}, nil
				}
				return query.CaptureResult[*pb.SearchHit]{}, err
			}
		default:
			return query.CaptureResult[*pb.SearchHit]{}, err
		}
	}
}

// Certify one exact Graph and Search pin under the publication gate.
// A successful later write leaves the pinned results valid. A fault, even
// one repaired before completion, still refuses the output.
func (s *Executor) capturePinnedDiskSearch(ctx context.Context, disk *tarpDiskSearchReader, db *graphstore.DB, spec query.Spec) (query.CaptureResult[*pb.SearchHit], error) {
	s.snapshotReadCutMu.RLock()
	defer s.snapshotReadCutMu.RUnlock()
	var pinned pinnedTarpDiskSearch
	defer pinned.close()
	var faulted <-chan struct{}
	var captured query.CaptureResult[*pb.SearchHit]
	err := s.withCommittedView(func() error {
		if err := ctx.Err(); err != nil {
			return rpcwire.ContextError(err)
		}
		var err error
		pinned, err = disk.tryPin(ctx, db)
		if err == errDiskSearchPublishing {
			return err
		}
		faulted = s.publicationFaultCh
		captured.BackendError = err
		return nil
	})
	if err != nil {
		return query.CaptureResult[*pb.SearchHit]{}, err
	}
	if pinned.view == nil {
		return captured, nil
	}
	// finish closes the pin and releases the disk reader before the Graph
	// recheck. A Graph writer may be waiting for the Search publisher.
	captured = pinned.finish(ctx, spec)
	gate := s.lockPublicationGate("generation_probe", true)
	defer gate.Unlock()
	if fault := s.storageFault(); fault != nil {
		return query.CaptureResult[*pb.SearchHit]{}, graphReadError(fault)
	}
	select {
	case <-faulted:
		return query.CaptureResult[*pb.SearchHit]{}, publicationGapError()
	default:
	}
	if s.publicGraphFaultLocked() {
		return query.CaptureResult[*pb.SearchHit]{}, publicationGapError()
	}
	if captured.BackendError == nil && ctx.Err() != nil {
		return query.CaptureResult[*pb.SearchHit]{BackendError: ctx.Err()}, nil
	}
	return captured, nil
}

// captureRAMSearch runs under the publication cut and detaches full Vertices
// before returning them to the query engine.
func captureRAMSearch(ctx context.Context, backend searchGraphBackend, spec query.Spec) query.CaptureResult[*pb.SearchHit] {
	var captured query.CaptureResult[*pb.SearchHit]
	if spec.FullVertex {
		snapshot, stats, err := backend.SearchVerticesSnapshotContext(ctx, spec.Query, spec.Limit, spec.Prefix, spec.Options, spec.Phrase, spec.Budget)
		captured.Stats, captured.BackendError = stats, err
		if err != nil {
			return captured
		}
		projection := newSearchProjectionCapture(spec, len(snapshot), &captured)
		for _, ranked := range snapshot[:projection.limit] {
			hit := &pb.SearchHit{Key: ranked.Result.ID, Score: ranked.Result.Score}
			if ranked.Found && ranked.Value != nil {
				hit.Vertex = ranked.Value
				hit.ProjectionStatus = pb.SearchHitProjectionStatus_SEARCH_HIT_PROJECTION_STATUS_SNAPSHOT
			} else {
				hit.ProjectionStatus = pb.SearchHitProjectionStatus_SEARCH_HIT_PROJECTION_STATUS_MISSING
			}
			if !projection.add(hit) {
				break
			}
			if hit.Vertex != nil {
				hit.Vertex = detachedGraphVertex(hit.Vertex)
			}
		}
		return captured
	}
	ranked, stats, err := backend.SearchVerticesMatchContext(ctx, spec.Query, spec.Limit, spec.Prefix, spec.Options, spec.Phrase, spec.Budget)
	captured.Stats, captured.BackendError = stats, err
	if err != nil {
		return captured
	}
	projection := newSearchProjectionCapture(spec, len(ranked), &captured)
	for _, result := range ranked[:projection.limit] {
		if !projection.add(&pb.SearchHit{
			Key: result.ID, Score: result.Score,
			ProjectionStatus: pb.SearchHitProjectionStatus_SEARCH_HIT_PROJECTION_STATUS_KEY_SCORE,
		}) {
			break
		}
	}
	return captured
}

func (r searchReader) ReadPage(capture func() error) error {
	return r.service.withPublicGraphRead(capture)
}
