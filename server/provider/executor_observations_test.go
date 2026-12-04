package provider

import (
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/search"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/internal/query"
	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestExecutorObservationsRecordsTerminalSearch(t *testing.T) {
	registry := prometheus.NewRegistry()
	observations := ExecutorObservations{DomainMetrics: NewDomainMetrics(registry, ObservabilityConfig{})}
	executor := dataruntime.NewExecutor(graphcache.NewGraphCache[string, *pb.Vertex](0)).WithHotPathMetrics(observations)
	recorder := tracetest.NewSpanRecorder()
	tracer := trace.NewTracerProvider(trace.WithSpanProcessor(recorder))
	ctx, span := tracer.Tracer("test").Start(t.Context(), "SearchVertices")
	request := &pb.SearchVerticesRequest{Query: "private-query", Prefix: "private-prefix"}
	_, err := executor.Public().SearchVertices(ctx, request)
	span.End()
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("disabled Search returned %v", err)
	}
	ended := recorder.Ended()
	if len(ended) != 1 {
		t.Fatalf("recorded %d spans, want 1", len(ended))
	}
	attributes := make(map[string]any)
	for _, attribute := range ended[0].Attributes() {
		attributes[string(attribute.Key)] = attribute.Value.AsInterface()
		if value := attribute.Value.String(); strings.Contains(value, request.GetQuery()) || strings.Contains(value, request.GetPrefix()) {
			t.Fatalf("trace exposed private input through %s", attribute.Key)
		}
	}
	if attributes["lantern.search.outcome"] != "failed_precondition" || attributes["lantern.search.reason"] != "disabled" ||
		attributes["lantern.search.prefix_present"] != true {
		t.Fatalf("original request span lost its terminal Search attributes: %v", attributes)
	}
	metrics, err := registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, metric := range metrics {
		if metric.GetName() == "lantern_search_calls_total" {
			var total float64
			for _, series := range metric.GetMetric() {
				total += series.GetCounter().GetValue()
			}
			if total != 1 {
				t.Fatalf("terminal Search counter = %v, want one sample", total)
			}
			return
		}
	}
	t.Fatal("missing terminal Search counter")
}

func TestExecutorObservationsRecordsBoundedSearchTraceWork(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	tracer := trace.NewTracerProvider(trace.WithSpanProcessor(recorder))
	ctx, span := tracer.Tracer("test").Start(t.Context(), "SearchVertices")
	observations := ExecutorObservations{DomainMetrics: NewDomainMetrics(prometheus.NewRegistry(), ObservabilityConfig{})}
	observations.OnSearchExecution(ctx, query.Observation{
		Mode: "all", Outcome: "ok", Reason: "no_hits",
		Stats: search.Stats{QueryTerms: 2, DictionaryVisits: 3, PostingVisits: 5, PositionVisits: 7, CandidateVisits: 11, CandidateSkips: 4},
	})
	span.End()

	ended := recorder.Ended()
	if len(ended) != 1 {
		t.Fatalf("ended spans = %d, want 1", len(ended))
	}
	attrs := map[string]any{}
	for _, attr := range ended[0].Attributes() {
		attrs[string(attr.Key)] = attr.Value.AsInterface()
	}
	for key, want := range map[string]any{
		"lantern.search.outcome":           "ok",
		"lantern.search.reason":            "no_hits",
		"lantern.search.query_terms":       int64(2),
		"lantern.search.dictionary_visits": int64(3),
		"lantern.search.posting_visits":    int64(5),
		"lantern.search.position_visits":   int64(7),
		"lantern.search.candidate_visits":  int64(11),
		"lantern.search.candidate_skips":   int64(4),
	} {
		if got := attrs[key]; got != want {
			t.Errorf("attribute %s = %#v, want %#v", key, got, want)
		}
	}
}
