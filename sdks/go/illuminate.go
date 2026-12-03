package client

import (
	"context"
	"errors"
	"fmt"

	pb "github.com/anaregdesign/lantern/pb/graph/v1"
)

// ErrConflictingIlluminateFamilies reports that an Illuminate call supplied
// more than one traversal family. It is joined with ErrInvalidArgument before
// the SDK sends an RPC.
var ErrConflictingIlluminateFamilies = errors.New("conflicting illuminate traversal families")

// Reduction re-exports the server-side post-traversal tree-view enum so SDK
// callers do not need to import the generated proto package directly. Per
// the #846 oneof redesign, MST/SPT are a knob of the BFS family
// (BFSOpts.Reduction) — not sibling algorithms. MST is a rooted directed
// arborescence over Lantern's directed edges, and Personalized PageRank is
// selected by passing WithPPR instead.
type Reduction = pb.Reduction

const (
	ReductionNone                = pb.Reduction_REDUCTION_UNSPECIFIED
	ReductionMinimumSpanningTree = pb.Reduction_REDUCTION_MINIMUM_SPANNING_TREE
	ReductionShortestPathTree    = pb.Reduction_REDUCTION_SHORTEST_PATH_TREE
)

// Objective is the direction of the weight-sensitive optimisation. It
// governs both the per-hop top-k pruning and the post-traversal reduction
// (#560): MINIMIZE treats edge weights as costs (keeps the k smallest-weight
// edges per hop, smallest directed arborescence wins), MAXIMIZE treats them
// as relevance (keeps the k largest-weight edges per hop, largest directed
// arborescence wins). Server
// resolves ObjectiveUnspecified to ObjectiveMaximize.
type Objective = pb.Objective

const (
	ObjectiveUnspecified = pb.Objective_OBJECTIVE_UNSPECIFIED
	ObjectiveMinimize    = pb.Objective_OBJECTIVE_MINIMIZE
	ObjectiveMaximize    = pb.Objective_OBJECTIVE_MAXIMIZE
)

// Weighting is the edge-weight transform applied BEFORE the BFS walk.
// RAW uses the stored edge.weight verbatim; TFIDF re-scores using TF-IDF
// over the per-vertex out-edge distribution; BM25 re-scores using Okapi
// BM25 (k1=1.2, b=0.75) over the same distribution, adding IDF saturation
// and out-degree length-normalisation on top of TF-IDF. Server resolves
// WeightingUnspecified to WeightingRaw.
type Weighting = pb.Weighting

const (
	WeightingUnspecified = pb.Weighting_WEIGHTING_UNSPECIFIED
	WeightingRaw         = pb.Weighting_WEIGHTING_RAW
	WeightingTFIDF       = pb.Weighting_WEIGHTING_TFIDF
	WeightingBM25        = pb.Weighting_WEIGHTING_BM25
)

// Graph is the SDK-native representation of an Illuminate response. It mirrors
// the field layout (and JSON shape) of core/graph.Graph[string, *Vertex] so
// callers that need richer graph algorithms can adapt it trivially, but the
// SDK itself stays free of any non-proto dependency.
type Graph struct {
	Vertices map[string]*Vertex            `json:"vertices,omitempty"`
	Edges    map[string]map[string]float32 `json:"edges,omitempty"`
}

// NewGraph returns an empty Graph with both maps initialized.
func NewGraph() *Graph {
	return &Graph{
		Vertices: make(map[string]*Vertex),
		Edges:    make(map[string]map[string]float32),
	}
}

// IlluminateOption configures a single Illuminate call. Every call must select
// exactly one traversal family with WithBFS / WithPPR / WithLocalCommunity;
// omitting the family returns ErrInvalidArgument, while supplying more than one
// also wraps ErrConflictingIlluminateFamilies. Both fail before any RPC.
// Combine the family with WithWeighting / WithVertexPrefix. Per-family knobs
// live on BFSOpts / PPROpts, so a knob that another family would ignore is not
// expressible (#846).
type IlluminateOption func(*illuminateConfig)

type illuminateConfig struct {
	weighting    Weighting
	vertexPrefix string
	bfs          *BFSOpts
	ppr          *PPROpts
	community    *LocalCommunityOpts
	family       string
	conflictWith string
}

func (c *illuminateConfig) selectFamily(family string) bool {
	if c.family != "" {
		c.conflictWith = family
		return false
	}
	c.family = family
	return true
}

// BFSOpts tunes the greedy per-hop top-k BFS walk and its optional
// post-traversal tree reduction. Step and FanOut must both be positive; zero
// is rejected as ErrInvalidArgument rather than ambiguously requesting a
// server default.
type BFSOpts struct {
	// Step is the BFS depth and must be positive.
	Step uint32
	// FanOut is the per-hop top-k prune: at each hop only the FanOut
	// strongest (or cheapest, under ObjectiveMinimize) edges survive.
	// It must be positive. (Formerly the overloaded "k".)
	FanOut uint32
	// Objective governs both the per-hop pruning and the Reduction
	// direction (#560). Unspecified = ObjectiveMaximize.
	Objective Objective
	// Reduction optionally reduces the discovered neighbourhood to a tree
	// rooted at the seed (ReductionMinimumSpanningTree /
	// ReductionShortestPathTree). ReductionNone = raw subgraph.
	Reduction Reduction
}

// PPROpts runs seed-anchored Personalized PageRank (#801) instead of the
// BFS walk, returning a relevance star (seed→v carries v's PPR mass). PPR
// is intrinsically a relevance maximiser with no per-hop step semantics,
// which is why neither knob exists here.
type PPROpts struct {
	// TopN caps the number of non-seed vertices ranked by mass.
	// Zero uses the configured server traversal result limit.
	TopN uint32
	// RestartProb is the teleport-to-seed probability α — the locality
	// knob: higher α (≈0.5) yields a tighter, seed-proximate set, lower α
	// (≈0.15) a broader one. Honoured only in (0,1); 0/unset or
	// out-of-range falls back to the server default (0.15).
	RestartProb float32
	// Epsilon is the forward-push residual threshold ε. Smaller ε pushes
	// mass to more vertices (higher recall, more work); larger ε stops
	// sooner (sparser star, faster). Honoured only when > 0; 0/unset falls
	// back to the server default (1e-4).
	Epsilon float32
}

// LocalCommunityOpts extracts the conductance-optimal local community
// around the seed (#845): PageRank-Nibble — the PPR forward-push followed
// by a sweep cut. Unlike WithPPR's relevance star, the response preserves
// structure: it is the induced subgraph on the selected members, with
// weighting-transformed edge weights (WeightingRaw, the default, returns
// the verbatim stored weight) and expirations.
type LocalCommunityOpts struct {
	// MaxSize is an UPPER BOUND on community size — not an exact count.
	// The sweep stops at the conductance minimum, which may come earlier.
	// 0 = unbounded (the sweep alone decides).
	MaxSize uint32
	// RestartProb is the locality knob α, same semantics/defaults as
	// PPROpts.RestartProb.
	RestartProb float32
	// Epsilon is the push accuracy/work budget ε, same semantics/defaults
	// as PPROpts.Epsilon.
	Epsilon float32
	// Reduction optionally renders a tree VIEW of the community rooted at
	// the seed. Members unreachable from the seed within the community are
	// returned as isolated vertices (membership preserved). ReductionNone
	// (default) returns the full induced subgraph.
	Reduction Reduction
	// Objective sets the direction/cost mapping for the Reduction only;
	// ignored when Reduction is ReductionNone.
	Objective Objective
}

// WithBFS selects the BFS traversal family with the supplied knobs.
// Combining it with any other family option is rejected before the RPC.
func WithBFS(o BFSOpts) IlluminateOption {
	return func(c *illuminateConfig) {
		if c.selectFamily("bfs") {
			c.bfs = &o
		}
	}
}

// WithPPR selects the Personalized PageRank traversal family with the
// supplied knobs. Combining it with any other family option is rejected
// before the RPC.
func WithPPR(o PPROpts) IlluminateOption {
	return func(c *illuminateConfig) {
		if c.selectFamily("pagerank") {
			c.ppr = &o
		}
	}
}

// WithLocalCommunity selects the local community extraction family (#845)
// with the supplied knobs. Combining it with any other family option is
// rejected before the RPC.
func WithLocalCommunity(o LocalCommunityOpts) IlluminateOption {
	return func(c *illuminateConfig) {
		if c.selectFamily("community") {
			c.community = &o
		}
	}
}

// WithWeighting toggles the edge-weight transform applied BEFORE the
// walk (any family). WeightingRaw (the default) uses edge.weight verbatim;
// WeightingTFIDF re-scores edges using TF-IDF over the per-vertex
// out-edge distribution; WeightingBM25 re-scores using Okapi BM25
// (k1=1.2, b=0.75), adding IDF saturation and out-degree length-
// normalisation on top of TF-IDF.
func WithWeighting(w Weighting) IlluminateOption {
	return func(c *illuminateConfig) { c.weighting = w }
}

// WithVertexPrefix restricts the Illuminate traversal frontier to vertices
// whose key has the given prefix (any family). The seed is always retained
// as the anchor even if it does not match. Empty (the default) = no filter.
// The filter is applied server-side BEFORE per-hop top-k and before any
// reduction: the result is the prefix-induced subgraph. Note that
// WithVertexPrefix together with an MST/SPT reduction yields a tree over
// that induced subgraph, NOT a true shortest path in the full graph — a
// matching vertex reachable only via a non-matching bridge vertex is
// excluded.
func WithVertexPrefix(prefix string) IlluminateOption {
	return func(c *illuminateConfig) { c.vertexPrefix = prefix }
}

// Illuminate cuts the neighbourhood subgraph around seed. Select exactly one
// traversal family with WithBFS / WithPPR / WithLocalCommunity and combine it
// with shared axes WithWeighting / WithVertexPrefix. Family omission,
// conflicting families, and zero BFS step/fan-out return ErrInvalidArgument
// without sending an ambiguous request. See #846 for the per-family design
// and #801 for the Personalized PageRank semantics.
func (l *Lantern) Illuminate(ctx context.Context, seed string, opts ...IlluminateOption) (*Graph, error) {
	var cfg illuminateConfig
	for _, opt := range opts {
		opt(&cfg)
	}
	if cfg.conflictWith != "" {
		return nil, errors.Join(
			ErrInvalidArgument,
			fmt.Errorf("%w: %s and %s", ErrConflictingIlluminateFamilies, cfg.family, cfg.conflictWith),
		)
	}
	if cfg.family == "" {
		return nil, fmt.Errorf("%w: Illuminate requires exactly one traversal family", ErrInvalidArgument)
	}
	if cfg.bfs != nil && (cfg.bfs.Step == 0 || cfg.bfs.FanOut == 0) {
		return nil, fmt.Errorf("%w: BFSOpts.Step and BFSOpts.FanOut must both be positive", ErrInvalidArgument)
	}
	ctx, cancel := l.applyTimeout(ctx)
	defer cancel()
	req := &pb.IlluminateRequest{
		Seed:         seed,
		Weighting:    cfg.weighting,
		VertexPrefix: cfg.vertexPrefix,
	}
	switch {
	case cfg.community != nil:
		req.Params = &pb.IlluminateRequest_Community{Community: &pb.LocalCommunityParams{
			MaxSize:     cfg.community.MaxSize,
			RestartProb: cfg.community.RestartProb,
			Epsilon:     cfg.community.Epsilon,
			Reduction:   cfg.community.Reduction,
			Objective:   cfg.community.Objective,
		}}
	case cfg.ppr != nil:
		req.Params = &pb.IlluminateRequest_Ppr{Ppr: &pb.PprParams{
			TopN:        cfg.ppr.TopN,
			RestartProb: cfg.ppr.RestartProb,
			Epsilon:     cfg.ppr.Epsilon,
		}}
	case cfg.bfs != nil:
		req.Params = &pb.IlluminateRequest_Bfs{Bfs: &pb.BfsParams{
			Step:      cfg.bfs.Step,
			FanOut:    cfg.bfs.FanOut,
			Objective: cfg.bfs.Objective,
			Reduction: cfg.bfs.Reduction,
		}}
	}
	resp, err := unary(ctx, l, req, l.client.Illuminate)
	if err != nil {
		return nil, err
	}
	g := NewGraph()
	for _, v := range resp.Graph.Vertices {
		g.Vertices[v.Key] = v
	}
	for _, e := range resp.Graph.Edges {
		if _, ok := g.Edges[e.Tail]; !ok {
			g.Edges[e.Tail] = make(map[string]float32)
		}
		g.Edges[e.Tail][e.Head] = e.Weight
	}
	return g, nil
}
