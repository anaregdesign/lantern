package dataruntime

import (
	"context"
	"strings"

	"github.com/anaregdesign/lantern/core/graph"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/application/graphread"
	"github.com/anaregdesign/lantern/server/internal/requestbudget"
	"github.com/anaregdesign/lantern/server/internal/rpcwire"
)

type traversalResponseWork struct {
	reserve requestbudget.ResponseMaterialization
	finish  func(uint64) error
}

func (s *Executor) traversalResponseWorkspace(ctx context.Context) traversalResponseWork {
	reserve := requestbudget.ResponseMaterializationFrom(ctx)
	if reserve == nil || s.runtime.GraphStore() == nil {
		return traversalResponseWork{}
	}
	if work := requestbudget.ResponseWorkspaceFrom(ctx); work.Reserve != nil && work.Finish != nil {
		return traversalResponseWork{reserve: work.Reserve, finish: work.Finish}
	}
	return traversalResponseWork{reserve: reserve}
}

func (work *traversalResponseWork) settle(retained uint64) error {
	finish := work.finish
	work.finish = nil
	if finish != nil {
		return finish(retained)
	}
	return nil
}

type degreeRead struct {
	graph      graphRead
	budget     graphcache.PPRWorkBudget
	redactWork bool
	reserve    requestbudget.ResponseMaterialization
	retain     func(uint64)
}

func (s *Executor) borrowDegreeRead(budget graphcache.PPRWorkBudget, reserve requestbudget.ResponseMaterialization, retain func(uint64)) graphread.BorrowDegree {
	return func(ctx context.Context, visit func(graphread.DegreeView) error) error {
		return s.withGraphRows(ctx, func(read graphRead) error {
			return visit(degreeRead{graph: read, budget: budget, redactWork: s.dataAuthorization, reserve: reserve, retain: retain})
		})
	}
}

func (r degreeRead) Degree(ctx context.Context, query graphread.DegreeQuery) ([]graph.DegreeEntry[string], error) {
	if r.graph.cut == nil {
		ranked := r.graph.backend.TopVerticesByDegreeContext(ctx, query.Prefix, query.Limit, query.Direction, query.Weighted)
		return ranked, rpcwire.ContextError(ctx.Err())
	}
	reader := r.graph.traversal(r.budget)
	if r.reserve != nil {
		reader.WithWorkspace(func(peak, _ uint64) error { return r.reserve(peak) }, r.retain)
	}
	ranked, err := reader.Degree(ctx, query.Prefix, query.Limit, query.Direction, query.Weighted)
	return ranked, storedTraversalError(err, r.redactWork)
}

type traversalRead struct {
	backend    graphQueryBackend
	weighting  graphcache.EdgeWeighting
	budget     graphcache.PPRWorkBudget
	stored     *graphcache.StoredTraversal[*pb.Vertex]
	redactWork bool
}

func (s *Executor) borrowTraversalRead(weighting graphcache.EdgeWeighting, budget graphcache.PPRWorkBudget, materialization *illuminateMaterialization) graphread.BorrowTraversal[*pb.Vertex] {
	return func(ctx context.Context, visit func(graphread.TraversalView[*pb.Vertex]) error) error {
		return s.withPriorGraphRows(ctx, func(read graphRead) error {
			view := traversalRead{backend: read.backend, weighting: weighting, budget: budget, redactWork: s.dataAuthorization}
			if read.cut != nil {
				view.stored = read.traversal(budget)
				if err := view.stored.PrepareWeighting(weighting); err != nil {
					return storedTraversalError(err, s.dataAuthorization)
				}
				if materialization != nil {
					// Traverse drops a discarded attempt before rebuilding.
					// The workspace keeps its high-water through assembly.
					materialization.vertexBytes, materialization.workspaceBytes, materialization.resultBytes = 0, 0, 0
					view.stored.WithVertexMaterialization(materialization.reserveVertex, materialization.retainVertex)
					view.stored.WithWorkspace(materialization.reserveWorkspace, materialization.retainWorkspaceResult)
				}
			} else if materialization != nil {
				return graphReadError(graphstore.ErrGenerationChanged)
			}
			return visit(view)
		})
	}
}

func (r traversalRead) Neighborhood(ctx context.Context, query graphread.NeighborhoodQuery) (graphread.TraversalResult[*pb.Vertex], error) {
	var result graphread.TraversalResult[*pb.Vertex]
	var err error
	if r.stored != nil {
		result.Graph, result.Expirations, err = r.stored.Neighbor(ctx, query.Seed, query.Prefix, query.Step, query.FanOut, query.SelectSmallest)
		return result, storedTraversalError(err, r.redactWork)
	}
	result.Graph, result.Expirations, err = r.backend.NeighborWithExpirationsContext(ctx, query.Seed, query.Step, query.FanOut, r.weighting, query.SelectSmallest, traversalPrefix(query.Prefix))
	if err == nil {
		detachTraversalVertices(result.Graph)
	}
	return result, rpcwire.ContextError(err)
}

func (r traversalRead) PageRank(ctx context.Context, query graphread.InfluenceQuery) (graphread.TraversalResult[*pb.Vertex], error) {
	var result graphread.TraversalResult[*pb.Vertex]
	var err error
	if r.stored != nil {
		result.Graph, err = r.stored.PageRank(ctx, query.Seed, query.Prefix, query.Limit, query.Alpha, query.Epsilon)
		return result, storedTraversalError(err, r.redactWork)
	}
	result.Graph, err = r.backend.PersonalizedPageRankWithWorkBudgetContext(ctx, query.Seed, query.Limit, query.Alpha, query.Epsilon, r.weighting, traversalPrefix(query.Prefix), r.budget)
	if err == nil {
		detachTraversalVertices(result.Graph)
	}
	return result, traversalToConnect(err, r.redactWork)
}

func (r traversalRead) Community(ctx context.Context, query graphread.InfluenceQuery) (graphread.TraversalResult[*pb.Vertex], error) {
	var result graphread.TraversalResult[*pb.Vertex]
	var err error
	if r.stored != nil {
		result.Graph, result.Expirations, err = r.stored.Community(ctx, query.Seed, query.Prefix, query.Limit, query.Alpha, query.Epsilon)
		return result, storedTraversalError(err, r.redactWork)
	}
	result.Graph, result.Expirations, err = r.backend.LocalCommunityWithWorkBudgetContext(ctx, query.Seed, query.Limit, query.Alpha, query.Epsilon, r.weighting, traversalPrefix(query.Prefix), r.budget)
	if err == nil {
		detachTraversalVertices(result.Graph)
	}
	return result, traversalToConnect(err, r.redactWork)
}

func traversalPrefix(prefix string) func(string) bool {
	if prefix == "" {
		return nil
	}
	return func(key string) bool { return strings.HasPrefix(key, prefix) }
}
