package config

import (
	"strings"
	"time"

	"github.com/anaregdesign/lantern/core/search"
	"github.com/anaregdesign/lantern/core/storage/tarp"
	"github.com/anaregdesign/lantern/server/internal/envconfig"
)

// SearchConfig governs the full-text SearchVertices RPC (#624). The server
// maintains the derived Tarp index while Search is enabled. Setting
// LANTERN_SEARCH_ENABLED=false stops indexing and makes the RPC return
// FAILED_PRECONDITION. DefaultLimit and MaxLimit bound ranked page size.
//   - LANTERN_SEARCH_ENABLED           (default true)
//   - LANTERN_SEARCH_POSITIONS         (default true)
//   - LANTERN_SEARCH_DEFAULT_LIMIT     (default 100)
//   - LANTERN_SEARCH_MAX_LIMIT         (default 1000)
//   - LANTERN_SEARCH_DEFAULT_MODE      (default "any": any|all|min-should)
//   - LANTERN_SEARCH_DEFAULT_MIN_SHOULD (default 1)
//   - LANTERN_SEARCH_TIMEOUT_MS         (default 5000)
//   - LANTERN_SEARCH_MAX_QUERY_BYTES    (default 16384)
//   - LANTERN_SEARCH_MAX_QUERY_TERMS    (default 1024)
//   - LANTERN_SEARCH_MAX_DICTIONARY_VISITS (default 1000000)
//   - LANTERN_SEARCH_MAX_POSTING_VISITS (default 10000000)
//   - LANTERN_SEARCH_MAX_POSITION_VISITS (default 10000000)
//   - LANTERN_SEARCH_MAX_EXPIRATION_VISITS (default 100000)
//   - LANTERN_SEARCH_MAX_IN_FLIGHT      (default 32)
//   - LANTERN_SEARCH_CURSOR_TTL_SECONDS (default 60)
//   - LANTERN_SEARCH_MAX_SESSIONS       (default 128)
//   - LANTERN_SEARCH_MAX_SESSION_HITS   (default 10000)
//   - LANTERN_SEARCH_MAX_SESSION_BYTES  (default 67108864)
//   - LANTERN_SEARCH_MAX_DOCUMENT_BYTES (default 1048576)
//   - LANTERN_SEARCH_MAX_DOCUMENT_TOKENS (default 250000)
//   - LANTERN_SEARCH_MAX_DOCUMENT_TERMS (default 100000)
//   - LANTERN_SEARCH_MAX_LIVE_TERMS     (default 5000000)
//   - LANTERN_SEARCH_MAX_LIVE_POSTINGS  (default 50000000)
//   - LANTERN_SEARCH_MAX_POSITION_ENTRIES (default 50000000)
//   - LANTERN_SEARCH_COMPACTION_RATIO   (default 2)
//   - LANTERN_SEARCH_COMPACTION_MIN_RETIRED (default 10000)
type SearchConfig struct {
	Enabled      bool
	DefaultLimit uint32
	MaxLimit     uint32
	// Positions is opt-out (LANTERN_SEARCH_POSITIONS, default true): when true
	// the search index records positional postings so phrase queries verify
	// adjacency and the proximity boost ranks tight matches higher. Setting it
	// false drops the per-(word term, vertex) position store. Phrase requests
	// then fail closed with SEARCH_POSITIONS_DISABLED because adjacency cannot
	// be verified; the proximity boost is inert. This trades the phrase feature
	// for a smaller index on large corpora (#908/#1054). Ignored when Enabled is
	// false.
	Positions bool
	// DefaultMode is the match mode applied when a SearchVertices request omits
	// options or leaves match_mode unspecified: "any" (OR), "all" (AND), or
	// "min-should". The value is validated at startup (Config.Validate);
	// an unrecognised spelling fails boot rather than silently defaulting (#911).
	DefaultMode string
	// DefaultMinShould is the minimum-should-match count applied when the mode
	// resolves to min-should but the request leaves min_should_match at 0.
	DefaultMinShould    uint32
	Timeout             time.Duration
	MaxQueryBytes       int
	MaxQueryTerms       int
	MaxDictionaryVisits int
	MaxPostingVisits    int
	MaxPositionVisits   int
	MaxExpirationVisits int
	MaxInFlight         int
	CursorTTL           time.Duration
	MaxSessions         int
	MaxSessionHits      int
	MaxSessionBytes     int64
	AnalysisLimits      search.SearchAnalysisLimits
	TarpBudgets         tarpstorage.Budgets
}

func loadSearch(reader *envconfig.Reader) SearchConfig {
	return SearchConfig{
		Enabled:             envconfig.SearchEnabled.Read(reader),
		Positions:           envconfig.SearchPositions.Read(reader),
		DefaultLimit:        envconfig.SearchDefaultLimit.Read(reader),
		MaxLimit:            envconfig.SearchMaxLimit.Read(reader),
		DefaultMode:         envconfig.SearchDefaultMode.Read(reader),
		DefaultMinShould:    envconfig.SearchDefaultMinShould.Read(reader),
		Timeout:             time.Duration(envconfig.SearchTimeoutMS.Read(reader)) * time.Millisecond,
		MaxQueryBytes:       envconfig.SearchMaxQueryBytes.Read(reader),
		MaxQueryTerms:       envconfig.SearchMaxQueryTerms.Read(reader),
		MaxDictionaryVisits: envconfig.SearchMaxDictionaryVisits.Read(reader),
		MaxPostingVisits:    envconfig.SearchMaxPostingVisits.Read(reader),
		MaxPositionVisits:   envconfig.SearchMaxPositionVisits.Read(reader),
		MaxExpirationVisits: envconfig.SearchMaxExpirationVisits.Read(reader),
		MaxInFlight:         envconfig.SearchMaxInFlight.Read(reader),
		CursorTTL:           time.Duration(envconfig.SearchCursorTTLSeconds.Read(reader)) * time.Second,
		MaxSessions:         envconfig.SearchMaxSessions.Read(reader),
		MaxSessionHits:      envconfig.SearchMaxSessionHits.Read(reader),
		MaxSessionBytes:     int64(envconfig.SearchMaxSessionBytes.Read(reader)),
		TarpBudgets: tarpstorage.Budgets{
			BTreeMemoryBytes: int64(envconfig.SearchTarpBTreeBudget.Read(reader)),
			ValueCacheBytes:  int64(envconfig.SearchTarpValueBudget.Read(reader)),
		},
		AnalysisLimits: search.SearchAnalysisLimits{
			MaxDocumentBytes:     envconfig.SearchMaxDocumentBytes.Read(reader),
			MaxDocumentTokens:    envconfig.SearchMaxDocumentTokens.Read(reader),
			MaxDocumentTerms:     envconfig.SearchMaxDocumentTerms.Read(reader),
			MaxLiveTerms:         envconfig.SearchMaxLiveTerms.Read(reader),
			MaxLivePostings:      int64(envconfig.SearchMaxLivePostings.Read(reader)),
			MaxPositionEntries:   int64(envconfig.SearchMaxPositionEntries.Read(reader)),
			CompactionRatio:      envconfig.SearchCompactionRatio.Read(reader),
			CompactionMinRetired: envconfig.SearchCompactionMinRetired.Read(reader),
		},
	}
}

// ParseMatchMode shares the accepted operational spellings with the query
// adapter. An empty value selects the default; unknown spellings return false.
func ParseMatchMode(s string) (search.MatchMode, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "any":
		return search.MatchAny, true
	case "all":
		return search.MatchAll, true
	case "min-should", "minshould", "min_should":
		return search.MatchMinShould, true
	default:
		return search.MatchAny, false
	}
}
