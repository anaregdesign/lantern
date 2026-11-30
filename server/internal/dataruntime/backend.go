package dataruntime

import (
	"context"
	"time"

	coregraph "github.com/anaregdesign/lantern/core/graph"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/search"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
)

// Backend supplies the graph for the standalone executor and replication constructors.
type Backend interface {
	executorReadBackend
	graphMutationBackend
	snapshotBackend
}

type executorReadBackend interface {
	graphReadBackend
	searchGraphBackend
	GetVertex(key string) (*pb.Vertex, bool)

	// neighborhood traversal. selectSmallest steers the per-hop top-k
	// pruning: the k smallest-weight edges are kept when true, the k
	// largest when false (#560), so the caller's Objective governs which
	// edges survive both pruning and any later reduction. keep is an
	// optional frontier predicate (#601): when non-nil, a head is admitted
	// to the frontier only if keep(head) is true, evaluated BEFORE scoring
	// and the per-hop top-k prune so the surviving edges are the k strongest
	// *matching* neighbours. The seed is exempt. A nil keep accepts every
	// head (unfiltered traversal).
	NeighborWithExpirationsContext(
		ctx context.Context,
		seed string,
		step, k int,
		weighting graphcache.EdgeWeighting,
		selectSmallest bool,
		keep func(string) bool,
	) (*coregraph.Graph[string, *pb.Vertex], map[string]map[string]time.Time, error)

	// LocalCommunityWithWorkBudgetContext extracts the conductance-optimal local
	// community around seed (#845): the shared PPR forward-push followed by
	// a sweep cut (PageRank-Nibble). maxSize is an UPPER BOUND; the service
	// resolves wire zero to its configured result cap before calling this
	// backend. alpha/epsilon follow the PPR defaults; weighting steers
	// the walk and the sweep AND is applied to the returned edge weights
	// (WeightingRaw = the verbatim stored weight) — the returned graph is
	// the INDUCED SUBGRAPH on the selected members with those weights and
	// their expirations, in the same (graph, expirations) shape as the BFS
	// path. keep scopes both the walk and the community (seed exempt).
	LocalCommunityWithWorkBudgetContext(
		ctx context.Context,
		seed string,
		maxSize int,
		alpha, epsilon float64,
		weighting graphcache.EdgeWeighting,
		keep func(string) bool,
		budget graphcache.PPRWorkBudget,
	) (*coregraph.Graph[string, *pb.Vertex], map[string]map[string]time.Time, error)

	// PersonalizedPageRankWithWorkBudgetContext computes the seed-anchored Personalized
	// PageRank vector via Andersen–Chung–Lang forward-push (#801) and returns
	// it as a one-hop "relevance star": g.Edges[seed][v] carries v's PPR mass
	// pi[v] for the topN highest-mass vertices, with the seed excluded from its
	// own star. The service resolves wire top_n=0 to its configured result cap.
	// This is a distinct traversal path, NOT a post-traversal reduction of the BFS
	// neighbourhood — alpha is the restart/teleport-to-seed probability and
	// epsilon the residual threshold; out-of-range alpha (<=0 or >=1) and
	// non-positive epsilon fall back to the core defaults. weighting transforms
	// each out-edge BEFORE row-normalisation (so BM25-weighted PPR composes for
	// free, #800); keep is the same optional frontier predicate as the BFS path
	// (a non-matching head never accrues mass; the seed is exempt; nil accepts
	// every head). There is no expirations map — the star edges are synthetic
	// relevance weights, not stored edges.
	PersonalizedPageRankWithWorkBudgetContext(
		ctx context.Context,
		seed string,
		topN int,
		alpha, epsilon float64,
		weighting graphcache.EdgeWeighting,
		keep func(string) bool,
		budget graphcache.PPRWorkBudget,
	) (*coregraph.Graph[string, *pb.Vertex], error)

	// CountByPrefixContext counts only live matching vertices.
	CountByPrefixContext(ctx context.Context, prefix string) int

	// TopVerticesByDegreeContext ranks the live vertices whose key starts with
	// prefix by their degree in dir and returns the top k in descending
	// order of the ranking metric (weighted edge-weight sum when weighted,
	// else live edge count), breaking ties by ascending key bytes before
	// applying k. k <= 0 returns nil. Counts honour the
	// live-visibility rule (#750) at one graph cut and TTL instant.
	// The handler enforces the non-empty-prefix guard and the k clamp; this
	// method imposes neither.
	TopVerticesByDegreeContext(ctx context.Context, prefix string, k int, dir graphcache.DegreeDirection, weighted bool) []graphcache.DegreeEntry[string]

	// SnapshotGraphContext materialises both vertices and edges under a SINGLE
	// GraphCache lock (#689), so a whole-graph backup observes one
	// point-in-time. Used by BackupSnapshot.
	SnapshotGraphContext(ctx context.Context) (graphcache.GraphSnapshot[string, *pb.Vertex], error)

	// VertexCount and EdgeCount return the current number of live entries
	// in the underlying graph cache. Backed by index sizes — O(1) and
	// safe to call from any RPC. Returned values are eventually-consistent
	// snapshots (may include not-yet-GC'd expired entries, bounded by the
	// LANTERN_GC_INTERVAL_SECONDS tick). Used by GetServerStatus (#314)
	// to populate the admin UI's at-a-glance counters.
	VertexCount() int
	EdgeCount() int
	CapacityFootprint() (vertices, edges int)
	CausalMetadataStats() graphcache.CausalMetadataStats
	SearchIndexMemoryStats() search.IndexMemoryStats
}

// graphMutationBackend applies local writes and replicated graph effects.
// The executor owns their publication and the concrete storage transactions.
type graphMutationBackend interface {
	PutVerticesWithExpirationOutcomesChecked(items []graphcache.VertexItem[string, *pb.Vertex], admission *graphcache.WriteAdmission) ([]graphcache.PutOutcome, error)
	// Both conditional Put paths return one disposition per input. EXPIRED
	// replicates a delete-like effect. SUPERSEDED carries no effect.
	PutVerticesWithExpirationIfAbsentOutcomesChecked(items []graphcache.VertexItem[string, *pb.Vertex], admission *graphcache.WriteAdmission) ([]graphcache.PutOutcome, error)
	PutVerticesWithExpirationIfAbsentHLCOutcomesChecked(items []graphcache.VertexItem[string, *pb.Vertex], ts hlc.Timestamp, admission *graphcache.WriteAdmission) ([]graphcache.PutOutcome, error)
	DeleteVertices(keys []string) int
	DeleteVerticesOutcomes(keys []string) graphcache.DeleteOutcomes

	AddEdgesWithAdmission(items []graphcache.EdgeItem[string], ts hlc.Timestamp, admission *graphcache.WriteAdmission) (graphcache.EdgeAddOutcomes, error)
	PutEdgesWithExpirationOutcomesChecked(items []graphcache.EdgeItem[string], admission *graphcache.WriteAdmission) ([]graphcache.PutOutcome, error)
	DeleteEdges(keys []graphcache.EdgeKey[string]) int
	DeleteEdgesOutcomes(keys []graphcache.EdgeKey[string]) graphcache.DeleteOutcomes

	// Local publication and peer apply stamp a batch with the same HLC.
	// Put outcomes and Add acceptance retain the original input positions.
	PutVerticesWithExpirationHLCOutcomes(items []graphcache.VertexItem[string, *pb.Vertex], ts hlc.Timestamp) []graphcache.PutOutcome
	PutVerticesWithExpirationHLCOutcomesChecked(items []graphcache.VertexItem[string, *pb.Vertex], ts hlc.Timestamp, admission *graphcache.WriteAdmission) ([]graphcache.PutOutcome, error)
	PutEdgesWithExpirationHLCOutcomes(items []graphcache.EdgeItem[string], ts hlc.Timestamp) []graphcache.PutOutcome
	PutEdgesWithExpirationHLCOutcomesChecked(items []graphcache.EdgeItem[string], ts hlc.Timestamp, admission *graphcache.WriteAdmission) ([]graphcache.PutOutcome, error)
	AddEdgesWithExpirationContribHLC(items []graphcache.EdgeItem[string], ts hlc.Timestamp) graphcache.EdgeAddOutcomes

	// Exact Deletes retain causal acceptance separately from physical existence.
	DeleteVerticesHLCDecisions(keys []string, ts hlc.Timestamp, expiration time.Time) graphcache.DeleteOutcomes
	DeleteVerticesHLCDecisionsChecked(keys []string, ts hlc.Timestamp, expiration time.Time) (graphcache.DeleteOutcomes, error)
	DeleteEdgesHLCDecisions(keys []graphcache.EdgeKey[string], ts hlc.Timestamp, expiration time.Time) graphcache.DeleteOutcomes
	DeleteEdgesHLCDecisionsChecked(keys []graphcache.EdgeKey[string], ts hlc.Timestamp, expiration time.Time) (graphcache.DeleteOutcomes, error)
	DeleteEdgeContributionsHLCDecisionsChecked(keys []graphcache.EdgeContributionKey[string], ts hlc.Timestamp, expiration time.Time) (graphcache.DeleteOutcomes, error)
	DeleteEdgeContributionsHLCDecisions(keys []graphcache.EdgeContributionKey[string], ts hlc.Timestamp, expiration time.Time) (graphcache.DeleteOutcomes, error)

	// Replicated prefix Deletes preflight the exact identities under the graph's
	// write lock. Their callbacks cannot re-enter the graph.
	DeleteByPrefix(ctx context.Context, prefix string, limit int) int
	DeleteByPrefixKeysWithPreflight(ctx context.Context, prefix string, limit int, preflight func([]string) error) ([]string, error)
	DeleteByPrefixHLCCheckedKeysWithPreflight(ctx context.Context, prefix string, limit uint32, ts hlc.Timestamp, expiration time.Time, preflight func([]string) error) ([]string, error)
	DeleteEdgesByPrefix(ctx context.Context, tailPrefix, headPrefix string, limit int) int
	DeleteEdgesByPrefixKeysWithPreflight(ctx context.Context, tailPrefix, headPrefix string, limit int, preflight func([]graphcache.EdgeKey[string]) error) ([]graphcache.EdgeKey[string], error)
	DeleteEdgesByPrefixHLCCheckedKeysWithPreflight(ctx context.Context, tailPrefix, headPrefix string, limit int, ts hlc.Timestamp, expiration time.Time, preflight func([]graphcache.EdgeKey[string]) error) ([]graphcache.EdgeKey[string], error)
}
