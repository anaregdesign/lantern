package provider

import (
	"context"

	"github.com/anaregdesign/lantern/server/internal/query"
	domainmetrics "github.com/anaregdesign/lantern/server/metrics"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// ExecutorObservations binds terminal data-runtime observations to the
// serving metrics and the trace admitted with the request.
type ExecutorObservations struct {
	*domainmetrics.DomainMetrics
}

// OnSearchExecution records the same terminal observation in both sinks.
func (o ExecutorObservations) OnSearchExecution(ctx context.Context, observation query.Observation) {
	o.DomainMetrics.OnSearchExecution(observation)
	trace.SpanFromContext(ctx).SetAttributes(
		attribute.String("lantern.search.mode", observation.Mode),
		attribute.Bool("lantern.search.phrase", observation.Phrase),
		attribute.String("lantern.search.fuzziness", observation.FuzzinessLabel()),
		attribute.Bool("lantern.search.prefix_terms", observation.PrefixTerms),
		attribute.Bool("lantern.search.prefix_present", observation.PrefixPresent),
		attribute.String("lantern.search.outcome", observation.Outcome),
		attribute.String("lantern.search.reason", observation.Reason),
		attribute.Int("lantern.search.results", observation.Results),
		attribute.Int64("lantern.search.query_bytes", observation.Stats.QueryBytes),
		attribute.Int64("lantern.search.query_tokens", observation.Stats.QueryTokens),
		attribute.Int64("lantern.search.query_clauses", observation.Stats.QueryClauses),
		attribute.Int64("lantern.search.query_terms", observation.Stats.QueryTerms),
		attribute.Int64("lantern.search.dictionary_visits", observation.Stats.DictionaryVisits),
		attribute.Int64("lantern.search.expansions_retained", observation.Stats.ExpansionRetained),
		attribute.Int64("lantern.search.posting_visits", observation.Stats.PostingVisits),
		attribute.Int64("lantern.search.position_visits", observation.Stats.PositionVisits),
		attribute.Int64("lantern.search.expiration_visits", observation.Stats.ExpirationVisits),
		attribute.Int64("lantern.search.candidate_visits", observation.Stats.CandidateVisits),
		attribute.Int64("lantern.search.candidate_skips", observation.Stats.CandidateSkips),
		attribute.Float64("lantern.search.analysis_duration_seconds", observation.Stats.AnalysisDuration.Seconds()),
		attribute.Float64("lantern.search.expansion_duration_seconds", observation.Stats.ExpansionDuration.Seconds()),
		attribute.Float64("lantern.search.selection_duration_seconds", observation.Stats.SelectionDuration.Seconds()),
		attribute.Float64("lantern.search.total_duration_seconds", observation.TotalDuration.Seconds()),
	)
}
