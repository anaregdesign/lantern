package dataruntime

import (
	"context"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/search"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/query"
)

// SearchObservation keeps the executor's public metrics contract available to
// cross-module callers; query owns the terminal observation definition.
type SearchObservation = query.Observation

// SearchVertices delegates bounded execution and paging to query. The service
// retains graph publication cuts, namespace handling and authorization scopes.
func (s *Executor) SearchVertices(ctx context.Context, in *pb.SearchVerticesRequest) (*pb.SearchVerticesResponse, error) {
	if s.searchPolicies != nil {
		var captureErr error
		ctx, captureErr = s.captureSearchPolicy(ctx)
		if captureErr != nil {
			return nil, captureErr
		}
		lease := ctx.Value(searchPolicyContextKey{}).(searchPolicyLease)
		response, err := lease.effective.engine.SearchVertices(ctx, in, searchReader{service: s}, s.metrics.OnSearchExecution)
		// Refuse output if authority or effective engine changed during the
		// capture/page. Existing PublicAPI ACL/output checks still run too.
		if checkErr := checkSearchPolicyOutput(ctx); checkErr != nil {
			return nil, checkErr
		}
		return response, err
	}
	return s.search.SearchVertices(ctx, in, searchReader{service: s}, s.metrics.OnSearchExecution)
}

// searchReader is the only query adapter allowed to read this executor's graph.
// Resolve the current backend on each capture so a runtime installed after
// construction retains the same publication and Snapshot ownership.
type searchReader struct{ service *Executor }

type searchGraphBackend interface {
	SearchVerticesMatchContext(ctx context.Context, query string, limit int, keyPrefix string, opts search.MatchOptions, phrase bool, budget search.Budget) ([]search.Result[string], search.Stats, error)
	SearchVerticesSnapshotContext(ctx context.Context, query string, limit int, keyPrefix string, opts search.MatchOptions, phrase bool, budget search.Budget) ([]graphcache.SearchSnapshotHit[string, *pb.Vertex], search.Stats, error)
}

func (r searchReader) Capture(ctx context.Context, spec query.Spec) (query.CaptureResult, error) {
	rt := r.service.runtime
	var disk *tarpDiskSearchReader
	if rt != nil && rt.tarp != nil {
		disk = rt.tarp.diskSearch
	}
	var captured query.CaptureResult
	capture := func() error {
		if disk != nil {
			var err error
			captured, err = disk.tryCapture(ctx, rt.tarp.db, spec)
			return err
		}
		// Keep backend errors separate: a publication fault or conflict must
		// still be checked before that error is exposed to the caller.
		captured = captureRAMSearch(ctx, r.service.cache, spec)
		return nil
	}
	for {
		err := r.service.withPublicGraphReadRetry(ctx, capture)
		switch err {
		case nil:
			return captured, nil
		case errDiskSearchPublishing:
			// The fallback may hold the Graph publication read gate. Wait
			// for the refresh only after leaving that cut, then recapture.
			if rt.closed.Load() {
				return query.CaptureResult{BackendError: search.ErrIndexIncomplete}, nil
			}
			release, err := disk.holdAdmission(ctx)
			if err != nil {
				return query.CaptureResult{BackendError: err}, nil
			}
			release()
		default:
			return query.CaptureResult{}, err
		}
	}
}

// captureRAMSearch runs under the publication cut and detaches full Vertices
// before returning them to the query engine.
func captureRAMSearch(ctx context.Context, backend searchGraphBackend, spec query.Spec) query.CaptureResult {
	var captured query.CaptureResult
	if spec.Projection == pb.SearchProjection_SEARCH_PROJECTION_FULL_VERTEX {
		snapshot, stats, err := backend.SearchVerticesSnapshotContext(ctx, spec.Query, spec.Limit, spec.Prefix, spec.Options, spec.Phrase, spec.Budget)
		captured.Stats, captured.BackendError = stats, err
		if err != nil {
			return captured
		}
		captured.Hits = make([]*pb.SearchHit, 0, len(snapshot))
		for _, ranked := range snapshot {
			hit := &pb.SearchHit{Key: ranked.Result.ID, Score: ranked.Result.Score}
			if ranked.Found && ranked.Value != nil {
				hit.Vertex = detachedGraphVertex(ranked.Value)
				hit.ProjectionStatus = pb.SearchHitProjectionStatus_SEARCH_HIT_PROJECTION_STATUS_SNAPSHOT
			} else {
				hit.ProjectionStatus = pb.SearchHitProjectionStatus_SEARCH_HIT_PROJECTION_STATUS_MISSING
			}
			captured.Hits = append(captured.Hits, hit)
		}
		return captured
	}
	ranked, stats, err := backend.SearchVerticesMatchContext(ctx, spec.Query, spec.Limit, spec.Prefix, spec.Options, spec.Phrase, spec.Budget)
	captured.Stats, captured.BackendError = stats, err
	if err != nil {
		return captured
	}
	captured.Hits = make([]*pb.SearchHit, 0, len(ranked))
	for _, result := range ranked {
		captured.Hits = append(captured.Hits, &pb.SearchHit{
			Key: result.ID, Score: result.Score,
			ProjectionStatus: pb.SearchHitProjectionStatus_SEARCH_HIT_PROJECTION_STATUS_KEY_SCORE,
		})
	}
	return captured
}

func (r searchReader) ReadPage(capture func() error) error {
	return r.service.withPublicGraphRead(capture)
}
