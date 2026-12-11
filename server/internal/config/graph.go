package config

import (
	"fmt"
	"time"

	"github.com/anaregdesign/lantern/core/storage/tarp"
	"github.com/anaregdesign/lantern/server/internal/envconfig"
)

// CacheConfig sizes the GraphCache TTL and its GC tick, plus the optional
// aggregate capacity caps (#848).
//
//   - LANTERN_DATA_DIR             (default tarp.db) — node-owned graph database directory
//   - LANTERN_DEFAULT_TTL_SECONDS        (default 60)
//   - LANTERN_GC_INTERVAL_SECONDS        (default 60) — GraphCache.Watch tick
//   - LANTERN_GC_EDGE_BUDGET             (default 0) — zero-weight/dangling Edge tails per tick; 0 = full sweep
//   - LANTERN_MAX_VERTICES               (default 0 = unlimited)
//   - LANTERN_MAX_EDGES                  (default 0 = unlimited)
//   - LANTERN_MAX_VERTEX_CAUSAL_ENTRIES  (default 0 = unlimited)
//   - LANTERN_MAX_EDGE_CAUSAL_ENTRIES    (default 0 = unlimited)
//
// The legacy caps are SOFT, enforced at the local write-RPC boundary over the
// conservative live-plus-Put-barrier footprint. A live additive edge that also
// has a barrier can count twice; charging born-expired Put barriers is
// intentional so they cannot bypass the legacy caps. The causal caps are
// separate atomic budgets over the exact causal-identity union (one slot for a
// live HLC floor, Put barrier, or Delete tombstone). Replication apply and
// backup restore bypass both cap families — rejecting writes peers already
// committed would break convergence — so in HA a node may report causal
// over-limit after convergence. TTL decay frees legacy capacity only where no
// Put barrier remains; causal capacity is freed only when the identity has no
// retained floor. There is deliberately no eviction policy. Pair with
// GOMEMLIMIT as the second line of defense.
type CacheConfig struct {
	DataDir                string
	TarpBudgets            tarpstorage.Budgets
	TTL                    time.Duration
	GCInterval             time.Duration
	GCEdgeBudget           int
	MaxVertices            int
	MaxEdges               int
	MaxVertexCausalEntries int
	MaxEdgeCausalEntries   int

	MixedRowRunScratchBytes  int64
	StorageVolumeBudgetBytes uint64
	VertexDecodeCacheBytes   uint64
}

// TraversalConfig bounds the wall-clock budget of the traversal-heavy
// Illuminate RPC (#842). A deadline-less client running an expensive PPR or
// deep BFS holds GraphCache.mu.RLock for the whole walk, stalling every
// writer and the GC tick; this knob lets the SERVER cap that hold time
// regardless of client behaviour. The non-zero default protects a server even
// when clients omit deadlines; 0 is an explicit opt-out. The budget only ever
// tightens: a client deadline shorter than the budget still wins.
//
//   - LANTERN_TRAVERSAL_TIMEOUT_MS                (default 5000)
//   - LANTERN_TRAVERSAL_MAX_PUSHES                 (default 1000000)
//   - LANTERN_TRAVERSAL_MAX_TOUCHED_EDGES          (default 10000000)
//   - LANTERN_TRAVERSAL_MAX_RESULTS                (default 1024)
type TraversalConfig struct {
	Timeout         time.Duration
	MaxPushes       int
	MaxTouchedEdges int
	MaxResults      int
}

// ScanConfig caps the per-call pagination knobs for the prefix RPCs.
// Defaults aim at "safe to leave unconfigured": small enough that a buggy
// client cannot trivially exhaust the server, large enough to make a
// reasonable single page useful. Operators can lift the ceilings via env
// when the workload warrants it.
//
//   - LANTERN_SCAN_DEFAULT_LIMIT                    (default 1000)
//   - LANTERN_SCAN_MAX_LIMIT                        (default 10000)
//   - LANTERN_GRAPH_READ_WORK_LIMIT                  (default 1000000)
//   - LANTERN_DELETE_BY_PREFIX_DEFAULT_LIMIT        (default 10000)
//   - LANTERN_DELETE_BY_PREFIX_MAX_LIMIT            (default 100000)
type ScanConfig struct {
	ScanDefaultLimit           uint32
	ScanMaxLimit               uint32
	GraphReadWorkLimit         uint64
	DeleteByPrefixDefaultLimit uint32
	DeleteByPrefixMaxLimit     uint32
}

// ValidationLimits caps user-controllable request dimensions so a single
// caller can't exhaust server resources before the rate limiter or message
// size cap kicks in.
type ValidationLimits struct {
	MaxKeyLen         int
	MaxBatchSize      int
	IlluminateMaxStep int
	IlluminateMaxK    int
}

func loadCache(reader *envconfig.Reader) CacheConfig {
	return CacheConfig{
		DataDir:                envconfig.DataDir.Read(reader),
		TarpBudgets:            ReadGraphTarpBudgets(reader),
		TTL:                    time.Duration(envconfig.DefaultTTLSeconds.Read(reader)) * time.Second,
		GCInterval:             time.Duration(envconfig.GCIntervalSeconds.Read(reader)) * time.Second,
		GCEdgeBudget:           envconfig.GCEdgeBudget.Read(reader),
		MaxVertices:            envconfig.MaxVertices.Read(reader),
		MaxEdges:               envconfig.MaxEdges.Read(reader),
		MaxVertexCausalEntries: envconfig.MaxVertexCausalEntries.Read(reader),
		MaxEdgeCausalEntries:   envconfig.MaxEdgeCausalEntries.Read(reader),

		MixedRowRunScratchBytes:  int64(envconfig.GraphMixedRowRunScratchBytes.Read(reader)),
		StorageVolumeBudgetBytes: envconfig.StorageVolumeBudgetBytes.Read(reader),
		VertexDecodeCacheBytes:   envconfig.GraphVertexDecodeCacheBudget.Read(reader),
	}
}

// ReadGraphTarpBudgets registers and reads the Graph options shared by serving and offline commands.
func ReadGraphTarpBudgets(reader *envconfig.Reader) tarpstorage.Budgets {
	return tarpstorage.Budgets{
		BTreeMemoryBytes: int64(envconfig.GraphTarpBTreeBudget.Read(reader)),
		ValueCacheBytes:  int64(envconfig.GraphTarpValueBudget.Read(reader)),
	}
}

func loadValidation(reader *envconfig.Reader) ValidationLimits {
	return ValidationLimits{
		MaxKeyLen:         envconfig.MaxKeyLen.Read(reader),
		MaxBatchSize:      envconfig.MaxBatchSize.Read(reader),
		IlluminateMaxStep: envconfig.IlluminateMaxStep.Read(reader),
		IlluminateMaxK:    envconfig.IlluminateMaxK.Read(reader),
	}
}

func loadScan(reader *envconfig.Reader) ScanConfig {
	readWork := envconfig.GraphReadWorkLimit.Read(reader)
	if readWork == 0 {
		reader.Malformed(envconfig.GraphReadWorkLimit.Key(), "0", "must be positive")
		readWork = envconfig.GraphReadWorkLimit.Default()
	}
	return ScanConfig{
		ScanDefaultLimit:           envconfig.ScanDefaultLimit.Read(reader),
		ScanMaxLimit:               envconfig.ScanMaxLimit.Read(reader),
		GraphReadWorkLimit:         readWork,
		DeleteByPrefixDefaultLimit: envconfig.DeleteByPrefixDefaultLimit.Read(reader),
		DeleteByPrefixMaxLimit:     envconfig.DeleteByPrefixMaxLimit.Read(reader),
	}
}

func loadTraversal(reader *envconfig.Reader) TraversalConfig {
	timeoutMS := envconfig.TraversalTimeoutMS.Read(reader)
	if timeoutMS < 0 {
		reader.Malformed(envconfig.TraversalTimeoutMS.Key(), fmt.Sprint(timeoutMS), "must be zero or a positive millisecond duration")
		timeoutMS = envconfig.TraversalTimeoutMS.Default()
	}
	positive := func(setting envconfig.Setting[int]) int {
		v := setting.Read(reader)
		if v <= 0 {
			reader.Malformed(setting.Key(), fmt.Sprint(v), "must be positive")
			return setting.Default()
		}
		return v
	}
	return TraversalConfig{
		Timeout:         time.Duration(timeoutMS) * time.Millisecond,
		MaxPushes:       positive(envconfig.TraversalMaxPushes),
		MaxTouchedEdges: positive(envconfig.TraversalMaxTouchedEdges),
		MaxResults:      positive(envconfig.TraversalMaxResults),
	}
}
