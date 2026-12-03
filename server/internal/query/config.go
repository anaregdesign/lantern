package query

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/anaregdesign/lantern/core/search"
	"github.com/anaregdesign/lantern/server/internal/config"
)

const (
	MaxFuzziness      = uint32(2)
	AnalyzerVersion   = "script-aware-v2"
	ProjectionVersion = "vertex-fields-v2"
)

// Limits configures the SearchVertices RPC. Enabled gates the RPC: a
// false value makes SearchVertices return FAILED_PRECONDITION, mirroring
// the composition root's decision NOT to call GraphCache.EnableSearchIndex
// (the core search backend returns nil for a disabled index, a no-match,
// and an empty query alike, so the gate cannot live in the cache — #624).
// PositionsEnabled records whether adjacency can be verified; phrase requests
// fail closed when false.
// DefaultLimit / MaxLimit cap the per-call ranked-hit count.
type Limits struct {
	Enabled          bool
	PositionsEnabled bool
	DefaultLimit     uint32
	MaxLimit         uint32
	// DefaultMode is the match mode applied when a request leaves match_mode
	// unspecified (#892); the zero value is MatchAny (the OR-union default).
	DefaultMode search.MatchMode
	// DefaultMinShould is the minimum-should-match count applied when the mode
	// is MatchMinShould but the request leaves min_should_match at 0.
	DefaultMinShould uint32
	Timeout          time.Duration
	MaxQueryBytes    int
	WorkBudget       search.Budget
	MaxInFlight      int
	CursorTTL        time.Duration
	MaxSessions      int
	MaxSessionHits   int
	MaxSessionBytes  int64
	AnalysisLimits   search.SearchAnalysisLimits
}

// DefaultLimits returns the constructor defaults. Search remains opt-in.
func DefaultLimits() Limits {
	return Limits{
		Enabled:       false,
		DefaultLimit:  100,
		MaxLimit:      1000,
		Timeout:       5 * time.Second,
		MaxQueryBytes: 16 * 1024,
		WorkBudget: search.Budget{
			MaxQueryTerms:       1024,
			MaxDictionaryVisits: 1_000_000,
			MaxPostingVisits:    10_000_000,
			MaxPositionVisits:   10_000_000,
			MaxExpirationVisits: 100_000,
		},
		MaxInFlight:     32,
		CursorTTL:       time.Minute,
		MaxSessions:     128,
		MaxSessionHits:  10_000,
		MaxSessionBytes: 64 << 20,
	}
}

// NormalizeLimits fills only the defaults historically applied by WithSearchLimits.
// Zero timeout, work, admission and query-byte limits retain their explicit meaning.
func NormalizeLimits(l Limits) Limits {
	defaults := DefaultLimits()
	if l.DefaultLimit == 0 {
		l.DefaultLimit = defaults.DefaultLimit
	}
	if l.MaxLimit == 0 {
		l.MaxLimit = defaults.MaxLimit
	}
	if l.CursorTTL <= 0 {
		l.CursorTTL = defaults.CursorTTL
	}
	if l.MaxSessions <= 0 {
		l.MaxSessions = defaults.MaxSessions
	}
	if l.MaxSessionHits <= 0 {
		l.MaxSessionHits = defaults.MaxSessionHits
	}
	if l.MaxSessionBytes <= 0 {
		l.MaxSessionBytes = defaults.MaxSessionBytes
	}
	return l
}

func resolveMatchMode(m MatchMode, fallback search.MatchMode) search.MatchMode {
	switch m {
	case MatchAny:
		return search.MatchAny
	case MatchAll:
		return search.MatchAll
	case MatchMinShould:
		return search.MatchMinShould
	default:
		return fallback
	}
}

// ConfiguredMatchMode identifies the active default mode for capabilities and
// the established Search configuration fingerprint.
func ConfiguredMatchMode(m search.MatchMode) MatchMode {
	switch m {
	case search.MatchAll:
		return MatchAll
	case search.MatchMinShould:
		return MatchMinShould
	default:
		return MatchAny
	}
}

// ParseMatchMode maps a LANTERN_SEARCH_DEFAULT_MODE value to a core match mode.
// It is deliberately tolerant — the empty string and any unrecognised value
// resolve to MatchAny — because the provider validates the value at startup
// (config.Config.Validate) before this wire seam converts provider config to service
// config, so an unrecognised value can no longer reach it in a booted server.
// Exported for that seam in package main.
func ParseMatchMode(s string) search.MatchMode {
	mode, _ := config.ParseMatchMode(s)
	return mode
}

// IndexFormatFingerprint binds the analyzer, projection, and index limits.
// A change to request policy leaves the selected disk index reusable.
func IndexFormatFingerprint(namespace string, positions bool, limits search.SearchAnalysisLimits) string {
	canonical := fmt.Sprintf("lexical-v1/%s/%s/%q/%t/%d/%d/%d/%d/%d/%d", AnalyzerVersion, ProjectionVersion, namespace, positions,
		limits.MaxDocumentBytes, limits.MaxDocumentTokens, limits.MaxDocumentTerms,
		limits.MaxLiveTerms, limits.MaxLivePostings, limits.MaxPositionEntries)
	return fmt.Sprintf("%x", sha256.Sum256([]byte(canonical)))
}

// ConfigFingerprint binds the exact search capability contract used by peers and cursors.
func ConfigFingerprint(limits Limits) string {
	analysis := limits.AnalysisLimits
	canonical := fmt.Sprintf(
		"enabled=%t\npositions=%t\ndefault_limit=%d\nmax_limit=%d\ndefault_match_mode=%d\ndefault_min_should_match=%d\nmax_fuzziness=%d\nanalyzer=%s\nprojection=%s\ntimeout_ms=%d\nmax_query_bytes=%d\nmax_query_terms=%d\nmax_dictionary_visits=%d\nmax_posting_visits=%d\nmax_position_visits=%d\nmax_expiration_visits=%d\nmax_in_flight=%d\ncursor_ttl_seconds=%d\nmax_sessions=%d\nmax_session_hits=%d\nmax_session_bytes=%d\nmax_document_bytes=%d\nmax_document_tokens=%d\nmax_document_terms=%d\nmax_live_terms=%d\nmax_live_postings=%d\nmax_position_entries=%d\ncompaction_ratio=%g\ncompaction_min_retired=%d\n",
		limits.Enabled,
		limits.PositionsEnabled,
		limits.DefaultLimit,
		limits.MaxLimit,
		ConfiguredMatchMode(limits.DefaultMode),
		limits.DefaultMinShould,
		MaxFuzziness,
		AnalyzerVersion,
		ProjectionVersion,
		limits.Timeout.Milliseconds(),
		limits.MaxQueryBytes,
		limits.WorkBudget.MaxQueryTerms,
		limits.WorkBudget.MaxDictionaryVisits,
		limits.WorkBudget.MaxPostingVisits,
		limits.WorkBudget.MaxPositionVisits,
		limits.WorkBudget.MaxExpirationVisits,
		limits.MaxInFlight,
		limits.CursorTTL/time.Second,
		limits.MaxSessions,
		limits.MaxSessionHits,
		limits.MaxSessionBytes,
		analysis.MaxDocumentBytes,
		analysis.MaxDocumentTokens,
		analysis.MaxDocumentTerms,
		analysis.MaxLiveTerms,
		analysis.MaxLivePostings,
		analysis.MaxPositionEntries,
		analysis.CompactionRatio,
		analysis.CompactionMinRetired,
	)
	sum := sha256.Sum256([]byte(canonical))
	return hex.EncodeToString(sum[:])
}
