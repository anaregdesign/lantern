package search

import (
	"slices"
	"strings"
	"time"

	"github.com/anaregdesign/lantern/core/search/internal/analysis"
)

// IndexOption configures a Search index at construction time.
type IndexOption func(*indexConfig)

// analysisConfig contains only the immutable analysis and scoring rules used
// by both indexes. The RAM index also owns a clock for expiration decisions.
type analysisConfig struct {
	analyzer        Analyzer
	scorer          Scorer
	positions       bool
	proximityWeight float64
	limits          SearchAnalysisLimits
}

type indexConfig struct {
	analysisConfig
	clock func() time.Time
}

func newIndexConfig(analyzer Analyzer, scorer Scorer, opts []IndexOption) indexConfig {
	if scorer == nil {
		scorer = BM25{K1: DefaultBM25K1, B: DefaultBM25B}
	}
	config := indexConfig{
		analysisConfig: analysisConfig{analyzer: analyzer, scorer: scorer, proximityWeight: proximityBoostWeight},
		clock:          time.Now,
	}
	for _, opt := range opts {
		opt(&config)
	}
	return config
}

// WithPositions makes the index record each term's token positions on the
// primary word channel (ClassWord), which SearchPhrase and the proximity boost
// need to tell an exact phrase from scattered term matches. It costs one
// ascending []uint32 per (word term, document); an index left without it ranks
// by the OR-union BM25 alone and stores no positions. The auxiliary gram
// channel never carries positions: phrase and proximity are word-level, and a
// CJK run's adjacency is already encoded by its overlapping bigrams on the
// word channel, so pos+1 verification works there too (#889).
func WithPositions() IndexOption {
	return func(c *indexConfig) { c.positions = true }
}

// WithProximityWeight overrides the multiplier the proximity boost applies to a
// multi-term query's OR-union scores (default proximityBoostWeight). It is the
// injection point the relevance harness sweeps to justify the shipped value:
// with it the boost's contribution is a measured number, not an unguarded
// constant (#910). A weight of 0 disables the boost, making ranking pure
// OR-union BM25 even under WithPositions; it is only meaningful together with
// WithPositions, since the boost needs the positional postings.
func WithProximityWeight(w float64) IndexOption {
	return func(c *indexConfig) { c.proximityWeight = w }
}

// WithAnalysisLimits installs hard per-document and aggregate index budgets.
func WithAnalysisLimits(limits SearchAnalysisLimits) IndexOption {
	return func(c *indexConfig) { c.limits = limits }
}

// WithIndexClock overrides the wall clock used for expiration decisions. It is
// primarily useful for deterministic tests; production callers normally use
// the default time.Now clock.
func WithIndexClock(clock func() time.Time) IndexOption {
	if clock == nil {
		panic("search: WithIndexClock clock must not be nil")
	}
	return func(c *indexConfig) { c.clock = clock }
}

func (config *analysisConfig) analyzeQuery(query string) []Token {
	if analyzer, ok := config.analyzer.(QueryAnalyzer); ok {
		return analyzer.AnalyzeQuery(query)
	}
	return config.analyzer.Analyze(query)
}

// prepareDocument keeps the caller's document type through analysis, including
// sized and fielded projections. It requires no mutable index state.
func prepareDocument[D Document](config *analysisConfig, doc D) (PreparedDocument, AnalysisStats, error) {
	return prepareDocumentInWorkspace(config, doc, nil)
}

func prepareDocumentInWorkspace[D Document](config *analysisConfig, doc D, workspace *preparationWorkspace) (PreparedDocument, AnalysisStats, error) {
	if sized, ok := any(doc).(SizedDocument); ok {
		hint := sized.SizeHint()
		if err := limitError(LimitDocumentBytes, int64(hint), int64(config.limits.MaxDocumentBytes)); err != nil {
			return PreparedDocument{}, AnalysisStats{ProjectedBytes: hint}, err
		}
	}
	var fields []DocumentField
	if workspace != nil {
		var err error
		fields, err = workspace.project(doc)
		if err != nil {
			return PreparedDocument{}, AnalysisStats{}, err
		}
	} else {
		fields = []DocumentField{{ID: FieldDefault, Text: doc.String()}}
		if fielded, ok := any(doc).(FieldedDocument); ok {
			fields = fielded.SearchFields()
		}
	}
	var stats AnalysisStats
	for _, field := range fields {
		if field.ID >= numDocumentFields {
			panic("search: document with undefined FieldID")
		}
		stats.ProjectedBytes += len(field.Text)
	}
	if err := limitError(LimitDocumentBytes, int64(stats.ProjectedBytes), int64(config.limits.MaxDocumentBytes)); err != nil {
		return PreparedDocument{}, stats, err
	}
	prepared := PreparedDocument{}
	var occurrences []preparedOccurrence
	var fieldInstances [numDocumentFields]uint32
	for _, field := range fields {
		instance := fieldInstances[field.ID]
		fieldInstances[field.ID]++
		remaining := 0
		if config.limits.MaxDocumentTokens > 0 {
			remaining = config.limits.MaxDocumentTokens - stats.Tokens
			if remaining < 1 {
				remaining = 1
			}
		}
		var tokens []Token
		var textBytes uint64
		var exceeded bool
		if workspace != nil {
			var err error
			tokens, textBytes, exceeded, err = workspace.analyzer.AnalyzeBoundedWithWorkspace(field.Text, remaining, workspace.admit)
			if err != nil {
				return PreparedDocument{}, stats, err
			}
		} else if analyzer, ok := config.analyzer.(analysis.BoundedAnalyzer); ok {
			tokens, exceeded = analyzer.AnalyzeBounded(field.Text, remaining)
		} else {
			tokens = config.analyzer.Analyze(field.Text)
		}
		if exceeded {
			return PreparedDocument{}, stats, &AnalysisLimitError{Kind: LimitDocumentTokens, Got: int64(config.limits.MaxDocumentTokens + 1), Limit: int64(config.limits.MaxDocumentTokens)}
		}
		stats.Tokens += len(tokens)
		if err := limitError(LimitDocumentTokens, int64(stats.Tokens), int64(config.limits.MaxDocumentTokens)); err != nil {
			return PreparedDocument{}, stats, err
		}
		if workspace != nil {
			workspace.text += textBytes
			var err error
			occurrences, err = workspace.growOccurrences(occurrences, tokens, config.limits.MaxDocumentTokens)
			if err != nil {
				return PreparedDocument{}, stats, err
			}
		}
		var wordPosition uint32
		for _, token := range tokens {
			if int(token.Class) >= numTokenClasses {
				panic("search: token with undefined TokenClass")
			}
			occurrence := preparedOccurrence{token: token, field: field.ID}
			if config.positions && token.Class == ClassWord {
				occurrence.position = uint64(instance)<<32 | uint64(wordPosition)
				wordPosition++
				prepared.positionEntries++
			}
			occurrences = append(occurrences, occurrence)
			prepared.classes[token.Class].length++
			prepared.classes[token.Class].fieldLengths[field.ID]++
		}
	}
	slices.SortFunc(occurrences, func(a, b preparedOccurrence) int {
		if a.token.Class < b.token.Class {
			return -1
		}
		if a.token.Class > b.token.Class {
			return 1
		}
		if cmp := strings.Compare(a.token.Term, b.token.Term); cmp != 0 {
			return cmp
		}
		if a.field < b.field {
			return -1
		}
		if a.field > b.field {
			return 1
		}
		if a.position < b.position {
			return -1
		}
		if a.position > b.position {
			return 1
		}
		return 0
	})
	// Every output term owns a comparatively large field tuple. Count the
	// already sorted Token groups before constructing them, avoiding repeated
	// backing-array growth/copies while keeping grouping and admission intact.
	var distinctTerms [numTokenClasses]int
	for i := range occurrences {
		if i == 0 || occurrences[i].token != occurrences[i-1].token {
			distinctTerms[occurrences[i].token.Class]++
		}
	}
	for _, count := range distinctTerms {
		stats.UniqueTerms += count
	}
	if err := limitError(LimitDocumentTerms, int64(stats.UniqueTerms), int64(config.limits.MaxDocumentTerms)); err != nil {
		stats.PositionEntries = prepared.positionEntries
		for i, occurrence := range occurrences {
			if i == 0 || occurrence.token != occurrences[i-1].token || occurrence.field != occurrences[i-1].field {
				stats.Postings++
			}
		}
		return PreparedDocument{}, stats, err
	}
	if workspace != nil {
		if err := workspace.admitPrepared(stats.UniqueTerms, prepared.positionEntries); err != nil {
			return PreparedDocument{}, stats, err
		}
	}
	for class, count := range distinctTerms {
		if count > 0 {
			prepared.classes[class].terms = make([]preparedTerm, 0, count)
		}
	}
	for i := 0; i < len(occurrences); {
		j := i + 1
		for j < len(occurrences) && occurrences[j].token == occurrences[i].token {
			j++
		}
		class := occurrences[i].token.Class
		term := preparedTerm{term: occurrences[i].token.Term, frequency: j - i}
		for k := i; k < j; {
			end := k + 1
			for end < j && occurrences[end].field == occurrences[k].field {
				end++
			}
			fieldTerm := &term.fields[occurrences[k].field]
			fieldTerm.frequency = end - k
			if config.positions && class == ClassWord {
				fieldTerm.positions = make([]uint64, 0, end-k)
				for _, occurrence := range occurrences[k:end] {
					fieldTerm.positions = append(fieldTerm.positions, occurrence.position)
				}
			}
			prepared.postings++
			k = end
		}
		prepared.classes[class].terms = append(prepared.classes[class].terms, term)
		i = j
	}
	stats.Postings = prepared.postings
	stats.PositionEntries = prepared.positionEntries
	return prepared, stats, nil
}

// resultOrder defines the ascending typed ID tie-breaker for both indexes.
type resultOrder[S comparable] func(S, S) int

// betterResult is the single external ranking contract: score descending,
// then the caller-supplied document ID order ascending.
func (order resultOrder[S]) betterResult(a, b Result[S]) bool {
	if a.Score != b.Score {
		return a.Score > b.Score
	}
	return order(a.ID, b.ID) < 0
}
