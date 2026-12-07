package dataruntime

import (
	"context"
	"fmt"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graph"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/application/graphread"
	"github.com/anaregdesign/lantern/server/internal/rpcwire"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Illuminate returns a subgraph rooted at the seed. Weighting takes effect
// inside the walk. An optional reduction works on the detached result.
func (s *Executor) Illuminate(ctx context.Context, request *pb.IlluminateRequest) (_ *pb.IlluminateResponse, retErr error) {
	ctx = s.captureRequestPolicy(ctx)
	policy := s.requestPolicy(ctx)
	algoLabel, redLabel, objLabel, weightLabel := illuminateMetricLabels(request)
	phase := "validation"
	defer func() {
		code := "ok"
		if retErr != nil {
			code = connect.CodeOf(retErr).String()
		}
		s.metrics.OnIlluminateResult(algoLabel, redLabel, objLabel, weightLabel, phase, code)
	}()

	if err := ctx.Err(); err != nil {
		return nil, rpcwire.ContextError(err)
	}
	if policy.TraversalTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, policy.TraversalTimeout)
		defer cancel()
	}

	plan, err := illuminateReadPlan(request, policy.Traversal.MaxResults)
	if err != nil {
		return nil, err
	}
	phase = "traversal"
	started := time.Now()
	work := s.traversalResponseWorkspace(ctx)
	defer func() { _ = work.settle(0) }()
	var materialization *illuminateMaterialization
	if work.reserve != nil {
		materialization = &illuminateMaterialization{reserve: work.reserve}
	}
	borrow := s.borrowTraversalRead(weightingToCore(request.GetWeighting()), policy.Traversal.WorkBudget, materialization)
	result, err := graphread.Traverse(ctx, borrow, plan.walk)
	traversalDuration := time.Since(started)
	if err != nil {
		return nil, err
	}

	var reductionDuration time.Duration
	if plan.reduce != nil {
		phase = "reduction"
		started = time.Now()
		var workspace *graph.TreeWorkspace
		if materialization != nil {
			workspace = graph.NewTreeWorkspace(materialization.reserveReduction)
		}
		result, err = result.Reduce(ctx, request.GetSeed(), plan.reduce, plan.keepUnreachable, workspace)
		reductionDuration = time.Since(started)
		if err != nil {
			return nil, optimizerToConnect(err)
		}
		if materialization != nil {
			materialization.reductionBytes = workspace.ResultBytes()
		}
	}
	phase = "response"
	if err := ctx.Err(); err != nil {
		return nil, rpcwire.ContextError(err)
	}

	var retained uint64
	if materialization != nil {
		retained, err = materialization.reserveGraph(result.Graph)
		if err != nil {
			return nil, err
		}
	}
	vertices := make([]*pb.Vertex, 0, len(result.Graph.Vertices))
	for key, vertex := range result.Graph.Vertices {
		vertices = append(vertices, vertexReadResult(key, vertex))
	}
	var edges []*pb.Edge
	for tail, heads := range result.Graph.Edges {
		for head, weight := range heads {
			edge := &pb.Edge{Tail: tail, Head: head, Weight: weight}
			if expiration := result.Expirations[tail][head]; !expiration.IsZero() {
				edge.Expiration = timestamppb.New(expiration)
			}
			edges = append(edges, edge)
		}
	}

	response := &pb.IlluminateResponse{Graph: &pb.Graph{Vertices: vertices, Edges: edges}}
	if err := work.settle(retained); err != nil {
		return nil, err
	}
	s.metrics.OnIlluminate(algoLabel, redLabel, objLabel, weightLabel, len(vertices), len(edges), traversalDuration, reductionDuration)
	phase = "complete"
	return response, nil
}

type illuminatePlan struct {
	walk            graphread.Walk[*pb.Vertex]
	reduce          graphread.Reduction[*pb.Vertex]
	keepUnreachable bool
}

func illuminateReadPlan(request *pb.IlluminateRequest, maxResults int) (illuminatePlan, error) {
	seed, prefix := request.GetSeed(), request.GetVertexPrefix()
	switch params := request.GetParams().(type) {
	case *pb.IlluminateRequest_Ppr:
		if params.Ppr == nil {
			return illuminatePlan{}, invalidIlluminateParams("ppr params are required")
		}
		ppr := params.Ppr
		limit, err := effectiveTraversalResultLimit(ppr.GetTopN(), maxResults, "ppr.top_n")
		if err != nil {
			return illuminatePlan{}, err
		}
		alpha, epsilon := resolvePPRParams(ppr.GetRestartProb(), ppr.GetEpsilon())
		query := graphread.InfluenceQuery{Seed: seed, Prefix: prefix, Limit: limit, Alpha: alpha, Epsilon: epsilon}
		return illuminatePlan{
			walk: func(ctx context.Context, view graphread.TraversalView[*pb.Vertex]) (graphread.TraversalResult[*pb.Vertex], error) {
				return view.PageRank(ctx, query)
			},
		}, nil

	case *pb.IlluminateRequest_Community:
		if params.Community == nil {
			return illuminatePlan{}, invalidIlluminateParams("community params are required")
		}
		community := params.Community
		limit, err := effectiveTraversalResultLimit(community.GetMaxSize(), maxResults, "community.max_size")
		if err != nil {
			return illuminatePlan{}, err
		}
		alpha, epsilon := resolvePPRParams(community.GetRestartProb(), community.GetEpsilon())
		query := graphread.InfluenceQuery{Seed: seed, Prefix: prefix, Limit: limit, Alpha: alpha, Epsilon: epsilon}
		return illuminatePlan{
			walk: func(ctx context.Context, view graphread.TraversalView[*pb.Vertex]) (graphread.TraversalResult[*pb.Vertex], error) {
				return view.Community(ctx, query)
			},
			reduce:          resolveOptimizer(community.GetReduction(), community.GetObjective()),
			keepUnreachable: true,
		}, nil

	case *pb.IlluminateRequest_Bfs:
		if params.Bfs == nil {
			return illuminatePlan{}, invalidIlluminateParams("bfs params are required")
		}
		bfs := params.Bfs
		if bfs.GetStep() == 0 || bfs.GetFanOut() == 0 {
			return illuminatePlan{}, invalidIlluminateParams("bfs step and fan_out must both be positive")
		}
		query := graphread.NeighborhoodQuery{
			Seed: seed, Prefix: prefix, Step: int(bfs.GetStep()), FanOut: int(bfs.GetFanOut()),
			SelectSmallest: bfs.GetObjective() == pb.Objective_OBJECTIVE_MINIMIZE,
		}
		return illuminatePlan{
			walk: func(ctx context.Context, view graphread.TraversalView[*pb.Vertex]) (graphread.TraversalResult[*pb.Vertex], error) {
				return view.Neighborhood(ctx, query)
			},
			reduce: resolveOptimizer(bfs.GetReduction(), bfs.GetObjective()),
		}, nil
	case nil:
		return illuminatePlan{}, invalidIlluminateParams("traversal family is required")
	default:
		return illuminatePlan{}, invalidIlluminateParams("unknown traversal family")
	}
}

func invalidIlluminateParams(message string) error {
	return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("illuminate: %s", message))
}
