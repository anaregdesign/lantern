package config

import (
	"fmt"
	"math"
	"time"

	"github.com/anaregdesign/lantern/server/internal/envconfig"
)

// Validate checks operational value relationships only. It does not certify
// runtime ownership, inspect material, report parser findings, or start resources.
func (c Config) Validate() error {
	if c.Net.invalidBackupSnapshotLifetime || c.Net.BackupSnapshotMaxLifetime < 0 {
		return fmt.Errorf("%s must be zero (unlimited) or a positive duration", envconfig.BackupSnapshotMaxLifetime.Key())
	}
	if _, ok := ParseMatchMode(c.Search.DefaultMode); !ok {
		return fmt.Errorf("LANTERN_SEARCH_DEFAULT_MODE=%q: must be one of any|all|min-should", c.Search.DefaultMode)
	}
	if c.Cache.MaxVertexCausalEntries < 0 {
		return fmt.Errorf("LANTERN_MAX_VERTEX_CAUSAL_ENTRIES must be zero (unlimited) or positive")
	}
	if c.Cache.MaxEdgeCausalEntries < 0 {
		return fmt.Errorf("LANTERN_MAX_EDGE_CAUSAL_ENTRIES must be zero (unlimited) or positive")
	}
	if c.Cache.GCEdgeBudget < 0 {
		return fmt.Errorf("LANTERN_GC_EDGE_BUDGET must be zero (full sweep) or positive")
	}
	if c.Cache.MixedRowRunScratchBytes < 0 {
		return fmt.Errorf("%s must be zero (unlimited) or positive", envconfig.GraphMixedRowRunScratchBytes.Key())
	}
	if _, err := c.Cache.TarpBudgets.GraphOptions(); err != nil {
		return fmt.Errorf("%s / %s: %w", envconfig.GraphTarpBTreeBudget.Key(), envconfig.GraphTarpValueBudget.Key(), err)
	}
	if _, err := c.Search.TarpBudgets.SearchOptions(); err != nil {
		return fmt.Errorf("%s / %s: %w", envconfig.SearchTarpBTreeBudget.Key(), envconfig.SearchTarpValueBudget.Key(), err)
	}
	return validateSearchConfig(c.Search)
}

func validateSearchConfig(c SearchConfig) error {
	if c.DefaultLimit == 0 || c.MaxLimit == 0 || c.DefaultLimit > c.MaxLimit {
		return fmt.Errorf("search limits require 0 < default_limit <= max_limit")
	}
	if c.DefaultMinShould == 0 {
		return fmt.Errorf("LANTERN_SEARCH_DEFAULT_MIN_SHOULD must be positive")
	}
	if c.MaxSessionHits <= 0 || uint64(c.MaxSessionHits) <= uint64(c.MaxLimit) {
		return fmt.Errorf("LANTERN_SEARCH_MAX_SESSION_HITS must exceed LANTERN_SEARCH_MAX_LIMIT")
	}
	values := []struct {
		name  string
		value int64
	}{
		{envconfig.SearchTimeoutMS.Key(), c.Timeout.Milliseconds()},
		{envconfig.SearchMaxQueryBytes.Key(), int64(c.MaxQueryBytes)},
		{envconfig.SearchMaxQueryTerms.Key(), int64(c.MaxQueryTerms)},
		{envconfig.SearchMaxDictionaryVisits.Key(), int64(c.MaxDictionaryVisits)},
		{envconfig.SearchMaxPostingVisits.Key(), int64(c.MaxPostingVisits)},
		{envconfig.SearchMaxPositionVisits.Key(), int64(c.MaxPositionVisits)},
		{envconfig.SearchMaxExpirationVisits.Key(), int64(c.MaxExpirationVisits)},
		{envconfig.SearchMaxInFlight.Key(), int64(c.MaxInFlight)},
		{envconfig.SearchCursorTTLSeconds.Key(), int64(c.CursorTTL / time.Second)},
		{envconfig.SearchMaxSessions.Key(), int64(c.MaxSessions)},
		{envconfig.SearchMaxSessionHits.Key(), int64(c.MaxSessionHits)},
		{envconfig.SearchMaxSessionBytes.Key(), c.MaxSessionBytes},
		{envconfig.SearchMaxDocumentBytes.Key(), int64(c.AnalysisLimits.MaxDocumentBytes)},
		{envconfig.SearchMaxDocumentTokens.Key(), int64(c.AnalysisLimits.MaxDocumentTokens)},
		{envconfig.SearchMaxDocumentTerms.Key(), int64(c.AnalysisLimits.MaxDocumentTerms)},
		{envconfig.SearchMaxLiveTerms.Key(), int64(c.AnalysisLimits.MaxLiveTerms)},
		{envconfig.SearchMaxLivePostings.Key(), c.AnalysisLimits.MaxLivePostings},
		{envconfig.SearchMaxPositionEntries.Key(), c.AnalysisLimits.MaxPositionEntries},
		{envconfig.SearchCompactionMinRetired.Key(), int64(c.AnalysisLimits.CompactionMinRetired)},
	}
	if c.AnalysisLimits.CompactionRatio <= 1 || math.IsNaN(c.AnalysisLimits.CompactionRatio) || math.IsInf(c.AnalysisLimits.CompactionRatio, 0) {
		return fmt.Errorf("LANTERN_SEARCH_COMPACTION_RATIO must be greater than 1")
	}
	for _, item := range values {
		if item.value <= 0 {
			return fmt.Errorf("%s must be positive", item.name)
		}
	}
	if c.MaxQueryTerms > c.MaxQueryBytes {
		return fmt.Errorf("LANTERN_SEARCH_MAX_QUERY_TERMS must not exceed LANTERN_SEARCH_MAX_QUERY_BYTES")
	}
	return nil
}
