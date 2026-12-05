package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/anaregdesign/lantern/cli/parser"
	cliservice "github.com/anaregdesign/lantern/cli/service"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/search"
	"github.com/anaregdesign/lantern/core/search/relevance"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
	client "github.com/anaregdesign/lantern/sdks/go"
	servermetrics "github.com/anaregdesign/lantern/server/metrics"
	"github.com/anaregdesign/lantern/server/provider"
	"github.com/anaregdesign/lantern/server/service"
)

type searchConformanceManifest struct {
	Version      string                    `json:"version"`
	Vertices     []searchConformanceVertex `json:"vertices"`
	Queries      []searchConformanceCase   `json:"queries"`
	Invalid      []searchConformanceCase   `json:"invalid"`
	Cancellation searchConformanceCase     `json:"cancellation"`
	TypedErrors  []searchConformanceError  `json:"typed_errors"`
}

type searchConformanceVertex struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

type searchConformanceCase struct {
	Name     string                   `json:"name"`
	Query    string                   `json:"query"`
	Options  searchConformanceOptions `json:"options"`
	WantKeys []string                 `json:"want_keys"`
}

type searchConformanceOptions struct {
	Limit          uint32 `json:"limit"`
	Prefix         string `json:"prefix"`
	MatchMode      string `json:"match_mode"`
	MinShouldMatch uint32 `json:"min_should_match"`
	Phrase         bool   `json:"phrase"`
	Fuzziness      uint32 `json:"fuzziness"`
	PrefixTerms    bool   `json:"prefix_terms"`
}

type searchConformanceError struct {
	Name        string                   `json:"name"`
	Environment string                   `json:"environment"`
	Query       string                   `json:"query"`
	Options     searchConformanceOptions `json:"options"`
	Reason      string                   `json:"reason"`
}

func loadSearchConformanceManifest(t *testing.T) searchConformanceManifest {
	t.Helper()
	raw, err := os.ReadFile("../../testdata/search/conformance.json")
	if err != nil {
		t.Fatal(err)
	}
	var manifest searchConformanceManifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		t.Fatal(err)
	}
	if manifest.Version != "search-conformance-v1" || len(manifest.Vertices) == 0 || len(manifest.Queries) == 0 || len(manifest.Invalid) == 0 || manifest.Cancellation.Name == "" || len(manifest.TypedErrors) == 0 {
		t.Fatalf("invalid search conformance manifest: %+v", manifest)
	}
	return manifest
}

func conformancePBOptions(options searchConformanceOptions) *pb.SearchOptions {
	mode := pb.MatchMode_MATCH_MODE_UNSPECIFIED
	switch options.MatchMode {
	case "any":
		mode = pb.MatchMode_MATCH_MODE_ANY
	case "all":
		mode = pb.MatchMode_MATCH_MODE_ALL
	case "min-should":
		mode = pb.MatchMode_MATCH_MODE_MIN_SHOULD
	}
	if mode == pb.MatchMode_MATCH_MODE_UNSPECIFIED && options.MinShouldMatch == 0 && !options.Phrase && options.Fuzziness == 0 && !options.PrefixTerms {
		return nil
	}
	return &pb.SearchOptions{MatchMode: mode, MinShouldMatch: options.MinShouldMatch, Phrase: options.Phrase, Fuzziness: options.Fuzziness, PrefixTerms: options.PrefixTerms}
}

func conformanceSDKOptions(options searchConformanceOptions) []client.SearchOption {
	var out []client.SearchOption
	if options.Limit != 0 {
		out = append(out, client.WithSearchLimit(options.Limit))
	}
	if options.Prefix != "" {
		out = append(out, client.WithSearchPrefix(options.Prefix))
	}
	switch options.MatchMode {
	case "any":
		out = append(out, client.WithMatchMode(client.MatchAny))
	case "all":
		out = append(out, client.WithMatchMode(client.MatchAll))
	case "min-should":
		out = append(out, client.WithMatchMode(client.MatchMinShould))
	}
	if options.MinShouldMatch != 0 {
		out = append(out, client.WithMinShouldMatch(options.MinShouldMatch))
	}
	if options.Phrase {
		out = append(out, client.WithPhrase())
	}
	if options.Fuzziness != 0 {
		out = append(out, client.WithFuzziness(options.Fuzziness))
	}
	if options.PrefixTerms {
		out = append(out, client.WithPrefixTerms())
	}
	return out
}

func wireSearchErrorReason(t *testing.T, err error) pb.SearchErrorReason {
	t.Helper()
	return wireSearchErrorDetail(t, err).GetReason()
}

func wireSearchErrorDetail(t *testing.T, err error) *pb.SearchErrorDetail {
	t.Helper()
	var connectErr *connect.Error
	if !errors.As(err, &connectErr) {
		t.Fatalf("error %T is not *connect.Error", err)
	}
	for _, detail := range connectErr.Details() {
		value, valueErr := detail.Value()
		if valueErr != nil {
			t.Fatalf("decode error detail: %v", valueErr)
		}
		if searchDetail, ok := value.(*pb.SearchErrorDetail); ok {
			return searchDetail
		}
	}
	t.Fatalf("SearchErrorDetail missing from wire error: %v", err)
	return nil
}

// newSearchRawClient stands up a Connect server whose GraphCache has the
// search index enabled (or not) and whose service gates SearchVertices on
// the matching SearchLimits.Enabled flag — the same two-sided agreement the
// production composition root makes.
func newSearchRawClient(t *testing.T, enabled bool) graphv1connect.LanternServiceClient {
	t.Helper()
	return newSearchRawClientWithLimits(t, service.SearchLimits{
		Enabled:          enabled,
		PositionsEnabled: enabled,
		DefaultLimit:     100,
		MaxLimit:         1000,
	})
}

func newSearchRawClientWithLimits(t *testing.T, limits service.SearchLimits) graphv1connect.LanternServiceClient {
	t.Helper()
	cache := newProductionSearchCache(time.Minute, limits.Enabled, limits.PositionsEnabled, limits.AnalysisLimits)
	svc := service.NewLanternService(cache).WithSearchLimits(limits)
	srv := newConnectTestServer(t, svc, nil)
	return graphv1connect.NewLanternServiceClient(h2cClient(), srv.url)
}

func TestSearchIndexWriteBudgetsOverWire(t *testing.T) {
	limits := service.SearchLimits{
		Enabled: true, PositionsEnabled: true, DefaultLimit: 10, MaxLimit: 100,
		AnalysisLimits: search.SearchAnalysisLimits{
			MaxDocumentBytes: 8, MaxDocumentTokens: 20, MaxDocumentTerms: 20,
			MaxLiveTerms: 20, MaxLivePostings: 20, MaxPositionEntries: 20,
			CompactionRatio: 2, CompactionMinRetired: 1,
		},
	}
	c := newSearchRawClientWithLimits(t, limits)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	exp := timestamppb.New(time.Now().Add(time.Hour))
	_, err := c.PutVertices(ctx, connect.NewRequest(&pb.PutVerticesRequest{Vertices: []*pb.Vertex{
		{Key: "a", Value: &pb.Vertex_String_{String_: "ok"}, Expiration: exp},
		{Key: "b", Value: &pb.Vertex_String_{String_: "oversized"}, Expiration: exp},
	}}))
	if got := connect.CodeOf(err); got != connect.CodeResourceExhausted {
		t.Fatalf("code = %v, want ResourceExhausted (err=%v)", got, err)
	}
	detail := wireSearchErrorDetail(t, err)
	if detail.GetReason() != pb.SearchErrorReason_SEARCH_INDEX_BUDGET_EXHAUSTED || detail.GetWorkKind() != string(search.LimitDocumentBytes) {
		t.Fatalf("detail = %+v", detail)
	}
	for _, key := range []string{"a", "b"} {
		_, getErr := c.GetVertex(ctx, connect.NewRequest(&pb.GetVertexRequest{Key: key}))
		if connect.CodeOf(getErr) != connect.CodeNotFound {
			t.Fatalf("GetVertex(%q) err = %v, batch was not atomic", key, getErr)
		}
	}
	if _, err := c.PutVertex(ctx, connect.NewRequest(&pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "c", Value: &pb.Vertex_String_{String_: "ok"}, Expiration: exp}})); err != nil {
		t.Fatalf("small PutVertex: %v", err)
	}
}

func TestSearchIndexRestoreConvergenceOverWire(t *testing.T) {
	analysis := search.SearchAnalysisLimits{
		MaxDocumentBytes: 8, MaxDocumentTokens: 20, MaxDocumentTerms: 20,
		MaxLiveTerms: 20, MaxLivePostings: 20, MaxPositionEntries: 20,
		CompactionRatio: 2, CompactionMinRetired: 1,
	}
	cache := newProductionSearchCache(time.Minute, true, true, analysis)
	svc := service.NewLanternService(cache).WithSearchLimits(service.SearchLimits{Enabled: true, PositionsEnabled: true, DefaultLimit: 10, MaxLimit: 100, AnalysisLimits: analysis})
	exp := timestamppb.New(time.Now().Add(time.Hour))
	if _, err := svc.RestoreVertices(context.Background(), &pb.PutVerticesRequest{Vertices: []*pb.Vertex{{Key: "legacy", Value: &pb.Vertex_String_{String_: "oversized"}, Expiration: exp}}}); err != nil {
		t.Fatal(err)
	}

	srv := newConnectTestServer(t, svc, nil)
	c := graphv1connect.NewLanternServiceClient(h2cClient(), srv.url)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if got, err := c.GetVertex(ctx, connect.NewRequest(&pb.GetVertexRequest{Key: "legacy"})); err != nil || got.Msg.GetVertex().GetString_() != "oversized" {
		t.Fatalf("restored graph value = %+v err=%v", got, err)
	}
	_, err := c.SearchVertices(ctx, connect.NewRequest(&pb.SearchVerticesRequest{Query: "legacy"}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || wireSearchErrorReason(t, err) != pb.SearchErrorReason_SEARCH_INDEX_INCOMPLETE {
		t.Fatalf("incomplete search err = %v", err)
	}
	if _, err := c.DeleteVertex(ctx, connect.NewRequest(&pb.DeleteVertexRequest{Key: "legacy"})); err != nil {
		t.Fatal(err)
	}
	if _, err := c.SearchVertices(ctx, connect.NewRequest(&pb.SearchVerticesRequest{Query: "legacy"})); err != nil {
		t.Fatalf("search after automatic bounded rebuild: %v", err)
	}
}

type wireSearchMetrics struct {
	executions chan service.SearchObservation
}

func (m *wireSearchMetrics) OnIlluminate(string, string, string, string, int, int, time.Duration, time.Duration) {
}
func (m *wireSearchMetrics) OnIlluminateResult(string, string, string, string, string, string) {
}
func (m *wireSearchMetrics) OnScan(string, int, time.Duration) {}
func (m *wireSearchMetrics) OnSearchExecution(_ context.Context, observation service.SearchObservation) {
	m.executions <- observation
}
func (m *wireSearchMetrics) OnBatch(string, int)      {}
func (m *wireSearchMetrics) OnGetVertices(int, int)   {}
func (m *wireSearchMetrics) OnGetEdges(int, int)      {}
func (m *wireSearchMetrics) OnEdgeContribDeduped(int) {}

// TestSearchVertices_OptionsContract proves the #1055 decision table over the
// real Connect/h2c path. In particular, adding fuzziness must not turn an
// omitted match mode into ANY when this server is configured for ALL.
func TestSearchVertices_OptionsContract(t *testing.T) {
	c := newSearchRawClientWithLimits(t, service.SearchLimits{
		Enabled:          true,
		PositionsEnabled: true,
		DefaultLimit:     100,
		MaxLimit:         1000,
		DefaultMode:      search.MatchAll,
		DefaultMinShould: 2,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	exp := timestamppb.New(time.Now().Add(time.Hour))
	if _, err := c.PutVertices(ctx, connect.NewRequest(&pb.PutVerticesRequest{Vertices: []*pb.Vertex{
		{Key: "doc.both", Value: &pb.Vertex_String_{String_: "alpha beta"}, Expiration: exp},
		{Key: "doc.alpha", Value: &pb.Vertex_String_{String_: "alpha"}, Expiration: exp},
		{Key: "doc.beta", Value: &pb.Vertex_String_{String_: "beta"}, Expiration: exp},
	}})); err != nil {
		t.Fatalf("PutVertices: %v", err)
	}

	keys := func(query string, options *pb.SearchOptions) []string {
		t.Helper()
		resp, err := c.SearchVertices(ctx, connect.NewRequest(&pb.SearchVerticesRequest{Query: query, Options: options}))
		if err != nil {
			t.Fatalf("SearchVertices(%q, %+v): %v", query, options, err)
		}
		got := make([]string, len(resp.Msg.GetHits()))
		for i, hit := range resp.Msg.GetHits() {
			got[i] = hit.GetKey()
		}
		sort.Strings(got)
		return got
	}
	assertKeys := func(name string, got, want []string) {
		t.Helper()
		if !slices.Equal(got, want) {
			t.Errorf("%s keys = %v, want %v", name, got, want)
		}
	}

	assertKeys("omitted uses ALL", keys("alpha beta", nil), []string{"doc.both"})
	assertKeys("fuzziness preserves omitted ALL", keys("alpga beta", &pb.SearchOptions{Fuzziness: 1}), []string{"doc.both"})
	assertKeys("explicit ANY", keys("alpha beta", &pb.SearchOptions{MatchMode: pb.MatchMode_MATCH_MODE_ANY}), []string{"doc.alpha", "doc.beta", "doc.both"})
	assertKeys("MIN zero uses server threshold", keys("alpha beta", &pb.SearchOptions{MatchMode: pb.MatchMode_MATCH_MODE_MIN_SHOULD}), []string{"doc.both"})
	assertKeys("MIN explicit one", keys("alpha beta", &pb.SearchOptions{MatchMode: pb.MatchMode_MATCH_MODE_MIN_SHOULD, MinShouldMatch: 1}), []string{"doc.alpha", "doc.beta", "doc.both"})

	invalid := []struct {
		name string
		opts *pb.SearchOptions
	}{
		{"unknown mode", &pb.SearchOptions{MatchMode: pb.MatchMode(99)}},
		{"minimum without explicit MIN", &pb.SearchOptions{MinShouldMatch: 1}},
		{"minimum with ANY", &pb.SearchOptions{MatchMode: pb.MatchMode_MATCH_MODE_ANY, MinShouldMatch: 1}},
		{"fuzziness out of range", &pb.SearchOptions{Fuzziness: 3}},
		{"phrase with explicit mode", &pb.SearchOptions{Phrase: true, MatchMode: pb.MatchMode_MATCH_MODE_ALL}},
		{"phrase with fuzziness", &pb.SearchOptions{Phrase: true, Fuzziness: 1}},
		{"phrase with prefix terms", &pb.SearchOptions{Phrase: true, PrefixTerms: true}},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			_, err := c.SearchVertices(ctx, connect.NewRequest(&pb.SearchVerticesRequest{Query: "alpha beta", Options: tc.opts}))
			if got := connect.CodeOf(err); got != connect.CodeInvalidArgument {
				t.Fatalf("code = %v, want InvalidArgument (err=%v)", got, err)
			}
		})
	}
}

func TestSearchVertices_ExecutionBudgetsOverWire(t *testing.T) {
	tests := []struct {
		name     string
		limits   service.SearchLimits
		query    string
		options  *pb.SearchOptions
		seed     []string
		workKind string
	}{
		{
			name:     "query bytes",
			limits:   service.SearchLimits{Enabled: true, PositionsEnabled: true, DefaultLimit: 10, MaxLimit: 100, MaxQueryBytes: 4},
			query:    "12345",
			workKind: "query_bytes",
		},
		{
			name:     "query terms",
			limits:   service.SearchLimits{Enabled: true, PositionsEnabled: true, DefaultLimit: 10, MaxLimit: 100, WorkBudget: search.Budget{MaxQueryTerms: 1}},
			query:    "alpha beta",
			workKind: string(search.WorkQueryTerms),
		},
		{
			name:     "dictionary visits",
			limits:   service.SearchLimits{Enabled: true, PositionsEnabled: true, DefaultLimit: 10, MaxLimit: 100, WorkBudget: search.Budget{MaxDictionaryVisits: 1}},
			query:    "zzzzz",
			options:  &pb.SearchOptions{Fuzziness: 1},
			seed:     []string{"alpha", "bravo", "charlie"},
			workKind: string(search.WorkDictionaryVisits),
		},
		{
			name:     "posting visits",
			limits:   service.SearchLimits{Enabled: true, PositionsEnabled: true, DefaultLimit: 10, MaxLimit: 100, WorkBudget: search.Budget{MaxPostingVisits: 1}},
			query:    "alpha",
			seed:     []string{"alpha", "alpha", "alpha"},
			workKind: string(search.WorkPostingVisits),
		},
		{
			name:     "position visits",
			limits:   service.SearchLimits{Enabled: true, PositionsEnabled: true, DefaultLimit: 10, MaxLimit: 100, WorkBudget: search.Budget{MaxPositionVisits: 1}},
			query:    "alpha beta",
			options:  &pb.SearchOptions{Phrase: true},
			seed:     []string{"alpha beta"},
			workKind: string(search.WorkPositionVisits),
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := newSearchRawClientWithLimits(t, tc.limits)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if len(tc.seed) > 0 {
				vertices := make([]*pb.Vertex, len(tc.seed))
				for i, value := range tc.seed {
					vertices[i] = &pb.Vertex{
						Key:        fmt.Sprintf("budget/%s/%d", strings.ReplaceAll(tc.name, " ", "-"), i),
						Value:      &pb.Vertex_String_{String_: value},
						Expiration: timestamppb.New(time.Now().Add(time.Hour)),
					}
				}
				if _, err := c.PutVertices(ctx, connect.NewRequest(&pb.PutVerticesRequest{Vertices: vertices})); err != nil {
					t.Fatalf("PutVertices: %v", err)
				}
			}

			resp, err := c.SearchVertices(ctx, connect.NewRequest(&pb.SearchVerticesRequest{Query: tc.query, Options: tc.options}))
			if resp != nil {
				t.Fatalf("response = %+v, want nil on budget exhaustion", resp)
			}
			if got := connect.CodeOf(err); got != connect.CodeResourceExhausted {
				t.Fatalf("code = %v, want ResourceExhausted (err=%v)", got, err)
			}
			detail := wireSearchErrorDetail(t, err)
			if detail.GetReason() != pb.SearchErrorReason_SEARCH_WORK_BUDGET_EXHAUSTED || detail.GetWorkKind() != tc.workKind {
				t.Fatalf("detail = %+v, want work-budget/%s", detail, tc.workKind)
			}
		})
	}
}

func TestSearchVertices_ServerTimeoutOverWire(t *testing.T) {
	c := newSearchRawClientWithLimits(t, service.SearchLimits{
		Enabled:          true,
		PositionsEnabled: true,
		DefaultLimit:     10,
		MaxLimit:         100,
		Timeout:          time.Nanosecond,
	})
	_, err := c.SearchVertices(context.Background(), connect.NewRequest(&pb.SearchVerticesRequest{Query: "alpha"}))
	if got := connect.CodeOf(err); got != connect.CodeDeadlineExceeded {
		t.Fatalf("code = %v, want DeadlineExceeded (err=%v)", got, err)
	}

	statusClient := newSearchRawClientWithLimits(t, service.SearchLimits{
		Enabled:          true,
		PositionsEnabled: true,
		DefaultLimit:     10,
		MaxLimit:         100,
		Timeout:          1500 * time.Millisecond,
		MaxQueryBytes:    123,
		WorkBudget: search.Budget{
			MaxQueryTerms:       12,
			MaxDictionaryVisits: 34,
			MaxPostingVisits:    56,
			MaxPositionVisits:   78,
			MaxExpirationVisits: 90,
		},
		MaxInFlight: 9,
	})
	status, err := statusClient.GetServerStatus(context.Background(), connect.NewRequest(&pb.GetServerStatusRequest{}))
	if err != nil {
		t.Fatalf("GetServerStatus: %v", err)
	}
	got := status.Msg.GetSearch()
	if got.GetTimeoutMs() != 1500 || got.GetMaxQueryBytes() != 123 || got.GetMaxQueryTerms() != 12 ||
		got.GetMaxDictionaryVisits() != 34 || got.GetMaxPostingVisits() != 56 ||
		got.GetMaxPositionVisits() != 78 || got.GetMaxExpirationVisits() != 90 || got.GetMaxInFlight() != 9 {
		t.Fatalf("execution capabilities = %+v, want configured limits", got)
	}
}

func TestSearchVertices_ExpirationOverWire(t *testing.T) {
	t.Run("ranking and expansion use only the live corpus", func(t *testing.T) {
		withExpired := newSearchRawClient(t, true)
		baseline := newSearchRawClient(t, true)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		liveExpiration := timestamppb.New(time.Now().Add(time.Hour))
		expiration := time.Now().Add(100 * time.Millisecond)
		for _, c := range []graphv1connect.LanternServiceClient{withExpired, baseline} {
			_, err := c.PutVertex(ctx, connect.NewRequest(&pb.PutVertexRequest{Vertex: &pb.Vertex{
				Key: "live", Value: &pb.Vertex_String_{String_: "alpha beta"}, Expiration: liveExpiration,
			}}))
			if err != nil {
				t.Fatalf("PutVertex live: %v", err)
			}
		}
		_, err := withExpired.PutVertex(ctx, connect.NewRequest(&pb.PutVertexRequest{Vertex: &pb.Vertex{
			Key: "expired", Value: &pb.Vertex_String_{String_: "alpha alpha zzuniqueonly"}, Expiration: timestamppb.New(expiration),
		}}))
		if err != nil {
			t.Fatalf("PutVertex expired: %v", err)
		}
		time.Sleep(time.Until(expiration) + 20*time.Millisecond)

		searchRequest := connect.NewRequest(&pb.SearchVerticesRequest{Query: "alpha"})
		got, err := withExpired.SearchVertices(ctx, searchRequest)
		if err != nil {
			t.Fatalf("SearchVertices with expired: %v", err)
		}
		want, err := baseline.SearchVertices(ctx, connect.NewRequest(&pb.SearchVerticesRequest{Query: "alpha"}))
		if err != nil {
			t.Fatalf("SearchVertices baseline: %v", err)
		}
		if len(got.Msg.GetHits()) != 1 || len(want.Msg.GetHits()) != 1 || got.Msg.GetHits()[0].GetKey() != "live" || math.Float64bits(got.Msg.GetHits()[0].GetScore()) != math.Float64bits(want.Msg.GetHits()[0].GetScore()) {
			t.Fatalf("live-corpus ranking = %+v, baseline = %+v", got.Msg.GetHits(), want.Msg.GetHits())
		}
		expanded, err := withExpired.SearchVertices(ctx, connect.NewRequest(&pb.SearchVerticesRequest{
			Query: "zzuniq", Options: &pb.SearchOptions{PrefixTerms: true},
		}))
		if err != nil {
			t.Fatalf("SearchVertices expired-only prefix: %v", err)
		}
		if len(expanded.Msg.GetHits()) != 0 {
			t.Fatalf("expired-only expansion hits = %+v", expanded.Msg.GetHits())
		}
		status, err := withExpired.GetServerStatus(ctx, connect.NewRequest(&pb.GetServerStatusRequest{}))
		if err != nil {
			t.Fatalf("GetServerStatus: %v", err)
		}
		stats := status.Msg.GetSearch().GetIndexStats()
		if stats.GetDocuments() != 1 || stats.GetPhysicalDocuments() != 1 || stats.GetExpiredDocuments() != 0 || stats.GetExpirationQueueEntries() != 1 || stats.GetExpirationPurged() != 1 || stats.GetLastExpirationPurgeDuration() == nil {
			t.Fatalf("post-purge index stats = %+v", stats)
		}
	})

	t.Run("expiration work is bounded and retryable", func(t *testing.T) {
		c := newSearchRawClientWithLimits(t, service.SearchLimits{
			Enabled: true, PositionsEnabled: true, DefaultLimit: 10, MaxLimit: 100,
			WorkBudget: search.Budget{MaxExpirationVisits: 1, MaxPostingVisits: 100},
		})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		expiration := time.Now().Add(100 * time.Millisecond)
		vertices := []*pb.Vertex{
			{Key: "dead-a", Value: &pb.Vertex_String_{String_: "alpha"}, Expiration: timestamppb.New(expiration)},
			{Key: "dead-b", Value: &pb.Vertex_String_{String_: "alpha"}, Expiration: timestamppb.New(expiration)},
		}
		if _, err := c.PutVertices(ctx, connect.NewRequest(&pb.PutVerticesRequest{Vertices: vertices})); err != nil {
			t.Fatalf("PutVertices: %v", err)
		}
		time.Sleep(time.Until(expiration) + 20*time.Millisecond)
		_, err := c.SearchVertices(ctx, connect.NewRequest(&pb.SearchVerticesRequest{Query: "alpha"}))
		if got := connect.CodeOf(err); got != connect.CodeResourceExhausted {
			t.Fatalf("first purge code = %v, want ResourceExhausted (err=%v)", got, err)
		}
		detail := wireSearchErrorDetail(t, err)
		if detail.GetReason() != pb.SearchErrorReason_SEARCH_WORK_BUDGET_EXHAUSTED || detail.GetWorkKind() != string(search.WorkExpirationVisits) {
			t.Fatalf("detail = %+v, want expiration budget exhaustion", detail)
		}
		second, err := c.SearchVertices(ctx, connect.NewRequest(&pb.SearchVerticesRequest{Query: "alpha"}))
		if err != nil {
			t.Fatalf("retry after bounded progress: %v", err)
		}
		if len(second.Msg.GetHits()) != 0 {
			t.Fatalf("retry hits = %+v, want none", second.Msg.GetHits())
		}
	})
}

func TestSearchVertices_CancellationAndAdmissionOverWire(t *testing.T) {
	const query = "candidatx"
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	requestContext := make(chan context.Context, 1)
	ranking := make(chan struct{})
	waitForCancellation := sync.OnceFunc(func() {
		request := <-requestContext
		close(ranking)
		select {
		case <-ctx.Done():
		case <-request.Done():
		}
	})
	cache := graphcache.NewGraphCache[string, *pb.Vertex](time.Minute)
	cache.EnableSearchIndex(func(_ string, v *pb.Vertex) search.Document {
		return search.Text(v.GetString_())
	}, func(a, b string) int {
		// Equal scores reach this tie-breaker after real dictionary and posting work.
		waitForCancellation()
		return strings.Compare(a, b)
	})
	expiration := time.Now().Add(time.Hour)
	items := make([]graphcache.VertexItem[string, *pb.Vertex], 32)
	for i := range items {
		key := fmt.Sprintf("load/%05d", i)
		items[i] = graphcache.VertexItem[string, *pb.Vertex]{
			Key:        key,
			Value:      &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: "candidate"}},
			Expiration: expiration,
		}
	}
	if err := cache.PutVerticesWithExpiration(items); err != nil {
		t.Fatalf("PutVerticesWithExpiration: %v", err)
	}

	metrics := &wireSearchMetrics{executions: make(chan service.SearchObservation, 32)}
	svc := service.NewLanternService(cache).WithSearchLimits(service.SearchLimits{
		Enabled:          true,
		PositionsEnabled: true,
		DefaultLimit:     10,
		MaxLimit:         100,
		Timeout:          5 * time.Second,
		MaxInFlight:      1,
	}).WithHotPathMetrics(metrics)
	capture := connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			if input, ok := req.Any().(*pb.SearchVerticesRequest); ok && input.GetQuery() == query {
				requestContext <- ctx
			}
			return next(ctx, req)
		}
	})
	srv := newConnectTestServer(t, svc, nil, capture)
	c := graphv1connect.NewLanternServiceClient(h2cClient(), srv.url)
	heavy := &pb.SearchVerticesRequest{Query: query, Options: &pb.SearchOptions{Fuzziness: 1}}
	heavyCtx, cancelHeavy := context.WithCancel(ctx)
	defer cancelHeavy()
	heavyDone := make(chan error, 1)
	go func() {
		_, err := c.SearchVertices(heavyCtx, connect.NewRequest(heavy))
		heavyDone <- err
	}()
	select {
	case <-ranking:
	case err := <-heavyDone:
		t.Fatalf("search ended before ranking: %v", err)
	case <-ctx.Done():
		t.Fatal("search did not reach ranking", ctx.Err())
	}
	_, admissionErr := c.SearchVertices(ctx, connect.NewRequest(&pb.SearchVerticesRequest{Query: "probe"}))
	if connect.CodeOf(admissionErr) != connect.CodeResourceExhausted {
		t.Fatalf("probe while the only execution slot is occupied: %v", admissionErr)
	}
	admissionDetail := wireSearchErrorDetail(t, admissionErr)
	if admissionDetail.GetReason() != pb.SearchErrorReason_SEARCH_ADMISSION_SATURATED {
		t.Fatalf("admission detail = %+v, want SEARCH_ADMISSION_SATURATED", admissionDetail)
	}

	cancelHeavy()
	if err := <-heavyDone; connect.CodeOf(err) != connect.CodeCanceled {
		t.Fatalf("heavy search error = %v, want Canceled", err)
	}

	metricDeadline := time.NewTimer(2 * time.Second)
	defer metricDeadline.Stop()
	for {
		select {
		case observation := <-metrics.executions:
			if observation.Outcome != "canceled" {
				continue
			}
			if observation.Reason != "canceled" || observation.Stats.DictionaryVisits == 0 {
				t.Fatalf("canceled observation = %+v, want dictionary work before cancellation", observation)
			}
			return
		case <-metricDeadline.C:
			t.Fatal("server did not publish the canceled execution observation")
		}
	}
}

func TestSearchVertices_TerminalMetricsOverRealH2C(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := servermetrics.New(reg, servermetrics.Options{SampleInterval: time.Hour})
	cache := newProductionSearchCache(time.Hour, true, true, search.SearchAnalysisLimits{})
	expiration := time.Now().Add(time.Hour)
	if err := cache.PutVerticesWithExpiration([]graphcache.VertexItem[string, *pb.Vertex]{
		{
			Key: "private-prefix/doc",
			Value: &pb.Vertex{
				Key: "private-prefix/doc",
				Value: &pb.Vertex_String_{
					String_: "private-query-value",
				},
			},
			Expiration: expiration,
		},
	}); err != nil {
		t.Fatalf("seed search cache: %v", err)
	}
	svc := service.NewLanternService(cache).WithSearchLimits(service.SearchLimits{
		Enabled: true, PositionsEnabled: true, DefaultLimit: 10, MaxLimit: 100,
	}).WithHotPathMetrics(provider.ExecutorObservations{DomainMetrics: m})
	srv := newConnectTestServer(t, svc, nil)
	c := graphv1connect.NewLanternServiceClient(h2cClient(), srv.url)
	scrape := httptest.NewServer(promhttp.HandlerFor(reg, promhttp.HandlerOpts{}))
	t.Cleanup(scrape.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	if _, err := c.SearchVertices(ctx, connect.NewRequest(&pb.SearchVerticesRequest{
		Query: "private-query-value", Prefix: "private-prefix/",
		Options: &pb.SearchOptions{MatchMode: pb.MatchMode_MATCH_MODE_ALL},
	})); err != nil {
		t.Fatalf("successful search: %v", err)
	}
	if _, err := c.SearchVertices(ctx, connect.NewRequest(&pb.SearchVerticesRequest{
		Query: "private-query-value", Prefix: "missing-prefix/",
	})); err != nil {
		t.Fatalf("no-hit search: %v", err)
	}
	_, err := c.SearchVertices(ctx, connect.NewRequest(&pb.SearchVerticesRequest{
		Query: "invalid", Options: &pb.SearchOptions{Phrase: true, Fuzziness: 1},
	}))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("invalid search code = %v, want InvalidArgument", connect.CodeOf(err))
	}

	body := scrapeMetrics(t, scrape.URL)
	for _, want := range []struct {
		labels map[string]string
	}{
		{map[string]string{
			"mode": "all", "phrase": "no", "fuzziness": "0",
			"prefix_terms": "no", "prefix_present": "yes", "outcome": "ok", "reason": "none",
		}},
		{map[string]string{
			"mode": "server", "phrase": "no", "fuzziness": "0",
			"prefix_terms": "no", "prefix_present": "yes", "outcome": "ok", "reason": "no_hits",
		}},
		{map[string]string{
			"mode": "server", "phrase": "yes", "fuzziness": "1",
			"prefix_terms": "no", "prefix_present": "no", "outcome": "invalid_argument", "reason": "invalid_options",
		}},
	} {
		if got, ok := metricSeriesValue(t, body, "lantern_search_calls_total", want.labels); !ok || got != 1 {
			t.Errorf("search_calls_total%v = %v (present=%v), want exactly 1", want.labels, got, ok)
		}
	}
	if !strings.Contains(body, "lantern_search_phase_duration_seconds_count") ||
		!strings.Contains(body, "lantern_search_work_count") {
		t.Error("search phase/work histogram families missing from scrape")
	}
	if strings.Contains(body, "private-query-value") || strings.Contains(body, "private-prefix/") {
		t.Fatal("Prometheus scrape leaked user-controlled query or prefix")
	}
}

func TestSearchVertices_PrefixCandidatePushdownOverRealH2C(t *testing.T) {
	cache := newProductionSearchCache(time.Hour, true, true, search.SearchAnalysisLimits{})
	expiration := time.Now().Add(time.Hour)
	items := make([]graphcache.VertexItem[string, *pb.Vertex], 0, 2010)
	for i := 0; i < 2000; i++ {
		key := fmt.Sprintf("other/%04d", i)
		items = append(items, graphcache.VertexItem[string, *pb.Vertex]{
			Key: key, Value: &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: "shared payload"}}, Expiration: expiration,
		})
	}
	for i := 0; i < 10; i++ {
		key := fmt.Sprintf("scope/%02d", i)
		items = append(items, graphcache.VertexItem[string, *pb.Vertex]{
			Key: key, Value: &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: "shared payload"}}, Expiration: expiration,
		})
	}
	if err := cache.PutVerticesWithExpiration(items); err != nil {
		t.Fatal(err)
	}

	metrics := &wireSearchMetrics{executions: make(chan service.SearchObservation, 4)}
	svc := service.NewLanternService(cache).WithSearchLimits(service.SearchLimits{
		Enabled: true, PositionsEnabled: true, DefaultLimit: 10, MaxLimit: 100,
	}).WithHotPathMetrics(metrics)
	srv := newConnectTestServer(t, svc, nil)
	c := graphv1connect.NewLanternServiceClient(h2cClient(), srv.url)

	resp, err := c.SearchVertices(context.Background(), connect.NewRequest(&pb.SearchVerticesRequest{
		Query: "shared", Prefix: "scope/", Limit: 5,
	}))
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Msg.GetHits()) != 5 {
		t.Fatalf("scoped hits=%d, want 5", len(resp.Msg.GetHits()))
	}
	for _, hit := range resp.Msg.GetHits() {
		if !strings.HasPrefix(hit.GetKey(), "scope/") {
			t.Fatalf("out-of-scope hit %q", hit.GetKey())
		}
	}
	if observation := <-metrics.executions; observation.Outcome != "ok" || observation.Stats.CandidateVisits != 10 {
		t.Fatalf("scoped execution=%+v, want 10 candidate visits", observation)
	}

	empty, err := c.SearchVertices(context.Background(), connect.NewRequest(&pb.SearchVerticesRequest{
		Query: "shared", Prefix: "missing/", Limit: 5,
	}))
	if err != nil {
		t.Fatal(err)
	}
	if len(empty.Msg.GetHits()) != 0 {
		t.Fatalf("missing-prefix hits=%d, want 0", len(empty.Msg.GetHits()))
	}
	if observation := <-metrics.executions; observation.Outcome != "ok" || observation.Stats.CandidateVisits != 0 {
		t.Fatalf("missing-prefix execution=%+v, want zero candidate visits", observation)
	}
}

func TestSearchVertices_ProductionStructuredFieldsOverRealH2C(t *testing.T) {
	cache := provider.NewGraphCache(provider.CacheConfig{CacheSettings: provider.CacheSettings{TTL: time.Hour}}, provider.SearchConfig{Enabled: true, Positions: true})
	checkStructuredSearchOverRealH2C(t, service.NewLanternService(cache))
}

func TestSearchVertices_TarpStructuredFieldsOverRealH2C(t *testing.T) {
	t.Setenv("LANTERN_DATA_DIR", filepath.Join(t.TempDir(), "graph"))
	t.Setenv("LANTERN_SEARCH_MAX_DOCUMENT_BYTES", "1048576")
	cfg, err := provider.NewConfig(os.Environ())
	if err != nil {
		t.Fatal(err)
	}
	cfg.Search.Enabled = true
	cfg.Search.Positions = true
	runtime, cleanup, err := provider.NewServingRuntime(cfg.Receipts, cfg.Cache, cfg.Search, cfg.MutationLog, cfg.Replication, cfg.Backup, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	raw := checkStructuredSearchOverRealH2C(t, runtime.Executor().WithTombstoneTTL(time.Hour))
	const key = "wide-json"
	const empty = `{"a":"lantern workspace","b":""}`
	text := strings.Replace(empty, `""`, `"`+strings.Repeat(".", (1<<20)-len(empty)-len(key)-1)+`"`, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if _, err := raw.PutVertex(ctx, connect.NewRequest(&pb.PutVertexRequest{Vertex: &pb.Vertex{
		Key: key, Value: &pb.Vertex_String_{String_: text}, Expiration: timestamppb.New(time.Now().Add(time.Hour)),
	}})); err != nil {
		t.Fatalf("put at the Search document-byte limit: %v", err)
	}
	wide, err := raw.SearchVertices(ctx, connect.NewRequest(&pb.SearchVerticesRequest{
		Query: "lantern workspace", Limit: 1, Options: &pb.SearchOptions{Phrase: true},
		Projection: pb.SearchProjection_SEARCH_PROJECTION_KEY_SCORE,
	}))
	if err != nil || len(wide.Msg.GetHits()) != 1 || wide.Msg.GetHits()[0].GetKey() != key {
		t.Fatalf("maximum-width Tarp JSON lost the phrase: %v, %v", wide, err)
	}
	const binaryKey = "wide-binary"
	if _, err := raw.PutVertex(ctx, connect.NewRequest(&pb.PutVertexRequest{Vertex: &pb.Vertex{
		Key: binaryKey, Value: &pb.Vertex_Bytes{Bytes: bytes.Repeat([]byte{0xff}, 7<<20)},
	}})); err != nil {
		t.Fatalf("wide binary postimage exceeded the separate Graph workspace: %v", err)
	}
	binary, err := raw.SearchVertices(ctx, connect.NewRequest(&pb.SearchVerticesRequest{
		Query: binaryKey, Prefix: binaryKey, Limit: 1, Projection: pb.SearchProjection_SEARCH_PROJECTION_KEY_SCORE,
	}))
	if err != nil || len(binary.Msg.GetHits()) != 1 || binary.Msg.GetHits()[0].GetKey() != binaryKey {
		t.Fatalf("wide binary postimage lost key-only search: %v, %v", binary, err)
	}
	if stats := runtime.GraphCache().SearchIndexMemoryStats(); stats.Documents != 0 || stats.Postings != 0 {
		t.Fatalf("durable serving retained the RAM index: %+v", stats)
	}
}

func checkStructuredSearchOverRealH2C(t *testing.T, svc *service.LanternService) graphv1connect.LanternServiceClient {
	t.Helper()
	svc.WithSearchLimits(service.SearchLimits{
		Enabled: true, PositionsEnabled: true, DefaultLimit: 20, MaxLimit: 100,
	})
	srv := newConnectTestServer(t, svc, nil)
	raw := graphv1connect.NewLanternServiceClient(h2cClient(), srv.url)
	sdk := newConnectClientFor(t, srv.url)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	expiration := time.Now().Add(time.Hour)
	if _, err := sdk.PutVertices(ctx, []client.VertexInput{
		{Key: "alpha", Value: "beta", Expiration: expiration},
		{Key: "json-boundaries", Value: `{"a":"alpha","b":"beta"}`, Expiration: expiration},
		{Key: "within-value", Value: "alpha beta", Expiration: expiration},
		{Key: "two-rune-exact", Value: "ar", Expiration: expiration},
		{Key: "two-rune-carrier", Value: "search", Expiration: expiration},
		{Key: "case-fold", Value: "Straße", Expiration: expiration},
		{Key: "thai-plain", Value: "กา", Expiration: expiration},
		{Key: "thai-tone", Value: "ก่า", Expiration: expiration},
		{Key: "emoji-developer", Value: "👩‍💻", Expiration: expiration},
		{Key: "emoji-scientist", Value: "👩‍🔬", Expiration: expiration},
	}); err != nil {
		t.Fatal(err)
	}
	phrase, err := raw.SearchVertices(ctx, connect.NewRequest(&pb.SearchVerticesRequest{
		Query: "alpha beta", Limit: 20, Options: &pb.SearchOptions{Phrase: true},
	}))
	if err != nil {
		t.Fatal(err)
	}
	if hits := phrase.Msg.GetHits(); len(hits) != 1 || hits[0].GetKey() != "within-value" {
		t.Fatalf("phrase hits = %+v, want only within-value", hits)
	}
	if _, err := sdk.AddEdge(ctx, "implicit-tail-key", "implicit-head-key", 1, time.Hour); err != nil {
		t.Fatal(err)
	}
	endpoint, err := sdk.SearchVertices(ctx, "implicit-tail-key")
	if err != nil {
		t.Fatal(err)
	}
	if len(endpoint) == 0 || endpoint[0].Key != "implicit-tail-key" {
		t.Fatalf("implicit endpoint hits = %+v", endpoint)
	}
	twoRune, err := sdk.SearchVertices(ctx, "ar")
	if err != nil {
		t.Fatal(err)
	}
	if len(twoRune) < 2 || twoRune[0].Key != "two-rune-exact" || !searchHitsContain(twoRune, "two-rune-carrier") {
		t.Fatalf("two-rune hits = %+v, want exact first and infix carrier present", twoRune)
	}
	caseFold, err := sdk.SearchVertices(ctx, "STRASSE")
	if err != nil || len(caseFold) == 0 || caseFold[0].Key != "case-fold" {
		t.Fatalf("case-fold hits = %+v err=%v", caseFold, err)
	}
	thai, err := sdk.SearchVertices(ctx, "ก่า")
	if err != nil || len(thai) == 0 || thai[0].Key != "thai-tone" {
		t.Fatalf("Thai mark hits = %+v err=%v", thai, err)
	}
	emoji, err := sdk.SearchVertices(ctx, "👩‍💻")
	if err != nil || len(emoji) != 1 || emoji[0].Key != "emoji-developer" {
		t.Fatalf("emoji ZWJ hits = %+v err=%v", emoji, err)
	}
	status, err := raw.GetServerStatus(ctx, connect.NewRequest(&pb.GetServerStatusRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if got := status.Msg.GetSearch().GetProjectionVersion(); got != relevance.BaselineProjectionVersion {
		t.Fatalf("projection version = %q", got)
	}
	if got := status.Msg.GetSearch().GetAnalyzerVersion(); got != relevance.BaselineAnalyzerVersion {
		t.Fatalf("analyzer version = %q", got)
	}
	if got := status.Msg.GetSearch().GetConfigFingerprint(); len(got) != 64 {
		t.Fatalf("config fingerprint = %q, want 64 hex chars", got)
	}
	return raw
}

func TestSearchVertices_SharedConformanceManifest(t *testing.T) {
	manifest := loadSearchConformanceManifest(t)
	newClients := func(searchConfig provider.SearchConfig, limits service.SearchLimits) (graphv1connect.LanternServiceClient, *client.Lantern) {
		cache := provider.NewGraphCache(provider.CacheConfig{CacheSettings: provider.CacheSettings{TTL: time.Hour}}, searchConfig)
		svc := service.NewLanternService(cache).WithSearchLimits(limits)
		srv := newConnectTestServer(t, svc, nil)
		return graphv1connect.NewLanternServiceClient(h2cClient(), srv.url), newConnectClientFor(t, srv.url)
	}
	limits := service.SearchLimits{Enabled: true, PositionsEnabled: true, DefaultLimit: 100, MaxLimit: 1000}
	raw, sdk := newClients(provider.SearchConfig{Enabled: true, Positions: true}, limits)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	expiration := timestamppb.New(time.Now().Add(time.Hour))
	vertices := make([]*pb.Vertex, len(manifest.Vertices))
	for i, fixture := range manifest.Vertices {
		vertices[i] = &pb.Vertex{Key: fixture.Key, Value: &pb.Vertex_String_{String_: fixture.Value}, Expiration: expiration}
	}
	if _, err := raw.PutVertices(ctx, connect.NewRequest(&pb.PutVerticesRequest{Vertices: vertices})); err != nil {
		t.Fatal(err)
	}
	for _, tc := range manifest.Queries {
		t.Run(tc.Name, func(t *testing.T) {
			response, err := raw.SearchVertices(ctx, connect.NewRequest(&pb.SearchVerticesRequest{
				Query: tc.Query, Limit: tc.Options.Limit, Prefix: tc.Options.Prefix, Options: conformancePBOptions(tc.Options),
			}))
			if err != nil {
				t.Fatal(err)
			}
			rawKeys := make([]string, len(response.Msg.GetHits()))
			for i, hit := range response.Msg.GetHits() {
				rawKeys[i] = hit.GetKey()
			}
			if !slices.Equal(rawKeys, tc.WantKeys) {
				t.Fatalf("raw keys = %v, want %v", rawKeys, tc.WantKeys)
			}
			sdkHits, err := sdk.SearchVertices(ctx, tc.Query, conformanceSDKOptions(tc.Options)...)
			if err != nil {
				t.Fatal(err)
			}
			sdkKeys := make([]string, len(sdkHits))
			for i, hit := range sdkHits {
				sdkKeys[i] = hit.Key
				if math.Float64bits(hit.Score) != math.Float64bits(response.Msg.GetHits()[i].GetScore()) {
					t.Fatalf("score bits at %d differ: raw=%v SDK=%v", i, response.Msg.GetHits()[i].GetScore(), hit.Score)
				}
			}
			if !slices.Equal(sdkKeys, tc.WantKeys) {
				t.Fatalf("SDK keys = %v, want %v", sdkKeys, tc.WantKeys)
			}
		})
	}
	for _, tc := range manifest.Invalid {
		t.Run("invalid/"+tc.Name, func(t *testing.T) {
			_, rawErr := raw.SearchVertices(ctx, connect.NewRequest(&pb.SearchVerticesRequest{
				Query: tc.Query, Limit: tc.Options.Limit, Prefix: tc.Options.Prefix, Options: conformancePBOptions(tc.Options),
			}))
			if connect.CodeOf(rawErr) != connect.CodeInvalidArgument {
				t.Fatalf("raw error = %v, want InvalidArgument", rawErr)
			}
			_, sdkErr := sdk.SearchVertices(ctx, tc.Query, conformanceSDKOptions(tc.Options)...)
			if !errors.Is(sdkErr, client.ErrInvalidArgument) {
				t.Fatalf("SDK error = %v, want ErrInvalidArgument", sdkErr)
			}
		})
	}
	t.Run("cancellation/"+manifest.Cancellation.Name, func(t *testing.T) {
		canceled, stop := context.WithCancel(context.Background())
		stop()
		tc := manifest.Cancellation
		_, rawErr := raw.SearchVertices(canceled, connect.NewRequest(&pb.SearchVerticesRequest{
			Query: tc.Query, Limit: tc.Options.Limit, Prefix: tc.Options.Prefix, Options: conformancePBOptions(tc.Options),
		}))
		if connect.CodeOf(rawErr) != connect.CodeCanceled {
			t.Fatalf("raw cancellation error = %v, want Canceled", rawErr)
		}
		_, sdkErr := sdk.SearchVertices(canceled, tc.Query, conformanceSDKOptions(tc.Options)...)
		if connect.CodeOf(sdkErr) != connect.CodeCanceled {
			t.Fatalf("SDK cancellation error = %v, want Canceled", sdkErr)
		}
	})

	for _, tc := range manifest.TypedErrors {
		t.Run("typed/"+tc.Name, func(t *testing.T) {
			searchConfig := provider.SearchConfig{Enabled: true, Positions: true}
			errorLimits := limits
			switch tc.Environment {
			case "disabled":
				searchConfig.Enabled = false
				errorLimits.Enabled = false
			case "positions-disabled":
				searchConfig.Positions = false
				errorLimits.PositionsEnabled = false
			case "query-budget":
				errorLimits.MaxQueryBytes = 4
			}
			_, errorSDK := newClients(searchConfig, errorLimits)
			_, err := errorSDK.SearchVertices(ctx, tc.Query, conformanceSDKOptions(tc.Options)...)
			switch tc.Reason {
			case "search-disabled":
				if !errors.Is(err, client.ErrSearchDisabled) {
					t.Fatalf("error = %v, want search disabled", err)
				}
			case "positions-disabled":
				if !errors.Is(err, client.ErrSearchPositionsDisabled) {
					t.Fatalf("error = %v, want positions disabled", err)
				}
			case "query_bytes":
				if !errors.Is(err, client.ErrSearchWorkBudget) || client.SearchFailureWorkKind(err) != "query_bytes" {
					t.Fatalf("error = %v, want query_bytes budget", err)
				}
			}
		})
	}
}

func TestSearchVertices_LifecycleConvergenceOverProductionComposition(t *testing.T) {
	cache := newProductionSearchCache(time.Minute, true, true, search.SearchAnalysisLimits{})
	svc := service.NewLanternService(cache).WithSearchLimits(service.SearchLimits{
		Enabled: true, PositionsEnabled: true, DefaultLimit: 100, MaxLimit: 1000,
	})
	srv := newConnectTestServer(t, svc, nil)
	raw := graphv1connect.NewLanternServiceClient(h2cClient(), srv.url)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	expiration := timestamppb.New(time.Now().Add(time.Hour))

	searchKeys := func(query string) []string {
		t.Helper()
		response, err := raw.SearchVertices(ctx, connect.NewRequest(&pb.SearchVerticesRequest{
			Query: query, Limit: 100, Options: &pb.SearchOptions{MatchMode: pb.MatchMode_MATCH_MODE_ALL},
		}))
		if err != nil {
			t.Fatalf("SearchVertices(%q): %v", query, err)
		}
		keys := make([]string, len(response.Msg.GetHits()))
		for i, hit := range response.Msg.GetHits() {
			keys[i] = hit.GetKey()
		}
		return keys
	}
	assertKeys := func(query string, want ...string) {
		t.Helper()
		if got := searchKeys(query); !slices.Equal(got, want) {
			t.Fatalf("SearchVertices(%q) keys = %v, want %v", query, got, want)
		}
	}

	vertices := []*pb.Vertex{
		{Key: "lifecycle/overwrite", Value: &pb.Vertex_String_{String_: "oldlifecycletoken"}, Expiration: expiration},
		{Key: "lifecycle/delete-one", Value: &pb.Vertex_String_{String_: "singledeletetoken"}, Expiration: expiration},
		{Key: "lifecycle/delete-batch/a", Value: &pb.Vertex_String_{String_: "batchdeletetoken"}, Expiration: expiration},
		{Key: "lifecycle/delete-batch/b", Value: &pb.Vertex_String_{String_: "batchdeletetoken"}, Expiration: expiration},
		{Key: "lifecycle/delete-prefix/a", Value: &pb.Vertex_String_{String_: "prefixdeletetoken"}, Expiration: expiration},
		{Key: "lifecycle/delete-prefix/b", Value: &pb.Vertex_String_{String_: "prefixdeletetoken"}, Expiration: expiration},
	}
	if _, err := raw.PutVertices(ctx, connect.NewRequest(&pb.PutVerticesRequest{Vertices: vertices})); err != nil {
		t.Fatal(err)
	}
	assertKeys("oldlifecycletoken", "lifecycle/overwrite")
	if _, err := raw.PutVertex(ctx, connect.NewRequest(&pb.PutVertexRequest{Vertex: &pb.Vertex{
		Key: "lifecycle/overwrite", Value: &pb.Vertex_String_{String_: "newlifecycletoken"}, Expiration: expiration,
	}})); err != nil {
		t.Fatal(err)
	}
	assertKeys("oldlifecycletoken")
	assertKeys("newlifecycletoken", "lifecycle/overwrite")

	if _, err := raw.DeleteVertex(ctx, connect.NewRequest(&pb.DeleteVertexRequest{Key: "lifecycle/delete-one"})); err != nil {
		t.Fatal(err)
	}
	assertKeys("singledeletetoken")
	if _, err := raw.DeleteVertices(ctx, connect.NewRequest(&pb.DeleteVerticesRequest{Keys: []string{
		"lifecycle/delete-batch/a", "lifecycle/delete-batch/b",
	}})); err != nil {
		t.Fatal(err)
	}
	assertKeys("batchdeletetoken")
	deleted, err := raw.DeleteVerticesByPrefix(ctx, connect.NewRequest(&pb.DeleteVerticesByPrefixRequest{Prefix: "lifecycle/delete-prefix/"}))
	if err != nil {
		t.Fatal(err)
	}
	if deleted.Msg.GetDeleted() != 2 {
		t.Fatalf("DeleteVerticesByPrefix deleted = %d, want 2", deleted.Msg.GetDeleted())
	}
	assertKeys("prefixdeletetoken")

	origin := []byte("search-replica01")
	replicated := &pb.Vertex{
		Key: "lifecycle/replicated", Value: &pb.Vertex_String_{String_: "replicatedapplytoken"}, Expiration: expiration,
	}
	if err := svc.ApplyMutation(ctx, &pb.Mutation{
		Seq: 1, Origin: origin,
		Hlc: &pb.HLCTimestamp{WallNs: time.Now().UnixNano(), NodeId: origin},
		Op:  &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{Vertex: replicated}}},
	}); err != nil {
		t.Fatal(err)
	}
	assertKeys("replicatedapplytoken", "lifecycle/replicated")
}

func searchHitsContain(hits []client.SearchHit, key string) bool {
	for _, hit := range hits {
		if hit.Key == key {
			return true
		}
	}
	return false
}

// newSearchSDKClient mirrors newSearchRawClient but returns the high-level
// *client.Lantern so the SDK SearchVertices forwarder (#625) is exercised
// against the real service handler — the SDK package itself keeps only
// white-box request/response tests.
func newSearchSDKClient(t *testing.T, enabled bool) *client.Lantern {
	t.Helper()
	cache := newProductionSearchCache(time.Minute, enabled, enabled, search.SearchAnalysisLimits{})
	svc := service.NewLanternService(cache).WithSearchLimits(service.SearchLimits{
		Enabled:          enabled,
		PositionsEnabled: enabled,
		DefaultLimit:     100,
		MaxLimit:         1000,
	})
	srv := newConnectTestServer(t, svc, nil)
	return newConnectClientFor(t, srv.url)
}

func TestSearchVertices_EndToEnd(t *testing.T) {
	c := newSearchRawClient(t, true)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	exp := timestamppb.New(time.Now().Add(time.Hour))
	seed := []*pb.Vertex{
		{Key: "user.preferences.tone", Value: &pb.Vertex_String_{String_: "calm and concise"}, Expiration: exp},
		{Key: "user.preferences.format", Value: &pb.Vertex_String_{String_: "calm bullet points"}, Expiration: exp},
		{Key: "project.lantern.stack", Value: &pb.Vertex_String_{String_: "go and react"}, Expiration: exp},
	}
	if _, err := c.PutVertices(ctx, connect.NewRequest(&pb.PutVerticesRequest{Vertices: seed})); err != nil {
		t.Fatalf("PutVertices: %v", err)
	}

	// Content query matches the two "calm" preference vertices, ranked.
	resp, err := c.SearchVertices(ctx, connect.NewRequest(&pb.SearchVerticesRequest{Query: "calm"}))
	if err != nil {
		t.Fatalf("SearchVertices: %v", err)
	}
	hits := resp.Msg.GetHits()
	if len(hits) != 2 {
		t.Fatalf("hits = %d, want 2 (%+v)", len(hits), hits)
	}
	for _, h := range hits {
		if !strings.HasPrefix(h.GetKey(), "user.preferences.") {
			t.Errorf("unexpected hit key %q", h.GetKey())
		}
		if h.GetScore() <= 0 {
			t.Errorf("hit %q score = %v, want > 0", h.GetKey(), h.GetScore())
		}
	}

	// Prefix scopes the same query to a single namespace branch.
	scoped, err := c.SearchVertices(ctx, connect.NewRequest(&pb.SearchVerticesRequest{
		Query:  "calm",
		Prefix: "user.preferences.tone",
	}))
	if err != nil {
		t.Fatalf("SearchVertices scoped: %v", err)
	}
	if got := scoped.Msg.GetHits(); len(got) != 1 || got[0].GetKey() != "user.preferences.tone" {
		t.Fatalf("scoped hits = %+v, want only user.preferences.tone", got)
	}

	// Empty query is a zero-hit success, not an error.
	empty, err := c.SearchVertices(ctx, connect.NewRequest(&pb.SearchVerticesRequest{Query: ""}))
	if err != nil {
		t.Fatalf("SearchVertices empty query: %v", err)
	}
	if got := empty.Msg.GetHits(); len(got) != 0 {
		t.Fatalf("empty-query hits = %d, want 0", len(got))
	}
}

func TestSearchCLISharedGrammarOverRealH2C(t *testing.T) {
	type pageOutput struct {
		Hits []struct {
			Key string `json:"key"`
		} `json:"hits"`
		NextCursor string `json:"next_cursor"`
	}
	decodePage := func(t *testing.T, output []byte) pageOutput {
		t.Helper()
		var page pageOutput
		if err := json.Unmarshal(output, &page); err != nil {
			t.Fatalf("decode CLI page %q: %v", output, err)
		}
		return page
	}
	newCLI := func(t *testing.T, limits service.SearchLimits) (graphv1connect.LanternServiceClient, *client.Lantern) {
		t.Helper()
		cache := newProductionSearchCache(time.Minute, limits.Enabled, limits.PositionsEnabled, search.SearchAnalysisLimits{})
		svc := service.NewLanternService(cache).WithSearchLimits(limits)
		srv := newConnectTestServer(t, svc, nil)
		return graphv1connect.NewLanternServiceClient(h2cClient(), srv.url), newConnectClientFor(t, srv.url)
	}

	t.Run("built CLI help explains every search parameter", func(t *testing.T) {
		binary := buildLanternCLI(t)
		stdout, stderr, exitCode := runLanternCLI(t, binary, "127.0.0.1:1", "search", "--help")
		if exitCode != 0 || stderr != "" {
			t.Fatalf("search --help exit=%d stderr=%q", exitCode, stderr)
		}
		for _, want := range []string{
			"query:", "limit:", "prefix:", "mode:", "min_should:",
			"phrase:", "fuzziness:", "prefix_terms:", "cursor:", "all:",
			"projection:", "format:", "Compatibility:",
		} {
			if !strings.Contains(stdout, want) {
				t.Errorf("search --help missing %q:\n%s", want, stdout)
			}
		}
	})

	t.Run("Cobra model and raw REPL grammar return the same request result", func(t *testing.T) {
		raw, sdk := newCLI(t, service.SearchLimits{
			Enabled: true, PositionsEnabled: true, DefaultLimit: 1, MaxLimit: 1,
			CursorTTL: time.Minute, MaxSessions: 8, MaxSessionHits: 16, MaxSessionBytes: 1 << 20,
		})
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		expiration := timestamppb.New(time.Now().Add(time.Hour))
		losslessKey := "eq/tab\tnewline\nquote\"slash\\"
		vertices := []*pb.Vertex{
			{Key: losslessKey, Value: &pb.Vertex_String_{String_: "cliequalitytoken"}, Expiration: expiration},
			{Key: "stream/01", Value: &pb.Vertex_String_{String_: "clistreamtoken"}, Expiration: expiration},
			{Key: "stream/02", Value: &pb.Vertex_String_{String_: "clistreamtoken"}, Expiration: expiration},
			{Key: "stream/03", Value: &pb.Vertex_String_{String_: "clistreamtoken"}, Expiration: expiration},
		}
		if _, err := raw.PutVertices(ctx, connect.NewRequest(&pb.PutVerticesRequest{Vertices: vertices})); err != nil {
			t.Fatal(err)
		}

		model := parser.Search{Query: "cliequalitytoken", Limit: 1, Prefix: "eq/", Mode: "server", Projection: "full-vertex"}
		var cobraOut bytes.Buffer
		if err := cliservice.NewCLIService(sdk, cliservice.WithOutput(&cobraOut)).RunSearch(ctx, model); err != nil {
			t.Fatal(err)
		}
		var replOut bytes.Buffer
		if err := cliservice.NewCLIService(sdk, cliservice.WithOutput(&replOut)).Run(ctx, "search cliequalitytoken limit=1 prefix=eq/ mode=server projection=full-vertex"); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(cobraOut.Bytes(), replOut.Bytes()) {
			t.Fatalf("Cobra-model output = %s\nREPL output = %s", cobraOut.Bytes(), replOut.Bytes())
		}
		page := decodePage(t, replOut.Bytes())
		if len(page.Hits) != 1 || page.Hits[0].Key != losslessKey {
			t.Fatalf("lossless CLI page = %+v", page)
		}

		var allOut bytes.Buffer
		if err := cliservice.NewCLIService(sdk, cliservice.WithOutput(&allOut)).Run(ctx, "search clistreamtoken prefix=stream/ limit=1 all=true"); err != nil {
			t.Fatal(err)
		}
		decoder := json.NewDecoder(&allOut)
		var got []string
		for {
			var hit struct {
				Key string `json:"key"`
			}
			if err := decoder.Decode(&hit); errors.Is(err, io.EOF) {
				break
			} else if err != nil {
				t.Fatal(err)
			}
			got = append(got, hit.Key)
		}
		if !slices.Equal(got, []string{"stream/01", "stream/02", "stream/03"}) {
			t.Fatalf("streamed keys = %v", got)
		}

		var emptyOut bytes.Buffer
		if err := cliservice.NewCLIService(sdk, cliservice.WithOutput(&emptyOut)).Run(ctx, `search ""`); err != nil {
			t.Fatal(err)
		}
		if hits := decodePage(t, emptyOut.Bytes()).Hits; len(hits) != 0 {
			t.Fatalf("no-hit output = %+v", hits)
		}

		var invalidOut bytes.Buffer
		err := cliservice.NewCLIService(sdk, cliservice.WithOutput(&invalidOut)).Run(ctx, "search alpha phrase=true fuzziness=1")
		if !errors.Is(err, cliservice.ErrSearch) || invalidOut.Len() != 0 {
			t.Fatalf("invalid combination err=%v output=%q", err, invalidOut.String())
		}

		canceled, cancelNow := context.WithCancel(ctx)
		cancelNow()
		var canceledOut bytes.Buffer
		err = cliservice.NewCLIService(sdk, cliservice.WithOutput(&canceledOut)).Run(canceled, "search cliequalitytoken")
		if !errors.Is(err, context.Canceled) || canceledOut.Len() != 0 {
			t.Fatalf("canceled JSON err=%v output=%q", err, canceledOut.String())
		}
	})

	t.Run("disabled and stale errors stay typed and actionable", func(t *testing.T) {
		_, disabled := newCLI(t, service.SearchLimits{Enabled: false, DefaultLimit: 1, MaxLimit: 1})
		var disabledOut bytes.Buffer
		err := cliservice.NewCLIService(disabled, cliservice.WithOutput(&disabledOut)).Run(context.Background(), "search alpha")
		if !errors.Is(err, client.ErrSearchDisabled) || !strings.Contains(err.Error(), "LANTERN_SEARCH_ENABLED=true") || disabledOut.Len() != 0 {
			t.Fatalf("disabled err=%v output=%q", err, disabledOut.String())
		}

		raw, sdk := newCLI(t, service.SearchLimits{
			Enabled: true, PositionsEnabled: true, DefaultLimit: 1, MaxLimit: 1,
			CursorTTL: time.Second, MaxSessions: 4, MaxSessionHits: 8, MaxSessionBytes: 1 << 20,
		})
		expiration := timestamppb.New(time.Now().Add(time.Hour))
		if _, err := raw.PutVertices(context.Background(), connect.NewRequest(&pb.PutVerticesRequest{Vertices: []*pb.Vertex{
			{Key: "stale/a", Value: &pb.Vertex_String_{String_: "clicursorstaletoken"}, Expiration: expiration},
			{Key: "stale/b", Value: &pb.Vertex_String_{String_: "clicursorstaletoken"}, Expiration: expiration},
		}})); err != nil {
			t.Fatal(err)
		}
		var firstOut bytes.Buffer
		if err := cliservice.NewCLIService(sdk, cliservice.WithOutput(&firstOut)).Run(context.Background(), "search clicursorstaletoken limit=1"); err != nil {
			t.Fatal(err)
		}
		cursor := decodePage(t, firstOut.Bytes()).NextCursor
		if cursor == "" {
			t.Fatal("first CLI page did not return a cursor")
		}
		time.Sleep(1100 * time.Millisecond)
		var staleOut bytes.Buffer
		err = cliservice.NewCLIService(sdk, cliservice.WithOutput(&staleOut)).Run(context.Background(), "search clicursorstaletoken limit=1 cursor="+cursor)
		if !errors.Is(err, client.ErrSearchCursorStale) || !strings.Contains(err.Error(), "restart explicitly") || staleOut.Len() != 0 {
			t.Fatalf("stale err=%v output=%q", err, staleOut.String())
		}
	})
}

// TestSearchVertices_PluralWriteVisibilityOverWire pins #1051's batch
// visibility contract over the real Connect/h2c path: a search concurrent with
// PutVertices/DeleteVertices observes the complete pre-batch or post-batch hit
// set, never the midpoint between the prepared index update and vertex commit.
// An overlapping publication may instead return a bounded retryable
// Unavailable; persistent unavailability is not a successful read.
func TestSearchVertices_PluralWriteVisibilityOverWire(t *testing.T) {
	const (
		documents                        = 128
		maxConsecutivePublicationRetries = 32
	)
	c := newSearchRawClient(t, true)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	exp := timestamppb.New(time.Now().Add(time.Hour))
	vertices := make([]*pb.Vertex, documents)
	keys := make([]string, documents)
	for i := range vertices {
		key := fmt.Sprintf("wire-batch-%03d", i)
		keys[i] = key
		vertices[i] = &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: "wireatomicterm"}, Expiration: exp}
	}
	put := func() error {
		_, err := c.PutVertices(ctx, connect.NewRequest(&pb.PutVerticesRequest{Vertices: vertices}))
		return err
	}
	del := func() error {
		_, err := c.DeleteVertices(ctx, connect.NewRequest(&pb.DeleteVerticesRequest{Keys: keys}))
		return err
	}
	searchCount := func() (int, error) {
		resp, err := c.SearchVertices(ctx, connect.NewRequest(&pb.SearchVerticesRequest{Query: "wireatomicterm", Limit: documents + 1}))
		if err != nil {
			return 0, err
		}
		return len(resp.Msg.GetHits()), nil
	}

	if err := put(); err != nil {
		t.Fatalf("initial PutVertices: %v", err)
	}
	if got, err := searchCount(); err != nil || got != documents {
		t.Fatalf("post-batch hits=%d err=%v, want %d", got, err, documents)
	}
	if err := del(); err != nil {
		t.Fatalf("initial DeleteVertices: %v", err)
	}

	var stop atomic.Bool
	var reads atomic.Int64
	var partial atomic.Int64
	var publicationRetries atomic.Int64
	errCh := make(chan error, 1)
	var reader sync.WaitGroup
	reader.Add(1)
	go func() {
		defer reader.Done()
		consecutiveRetries := 0
		for !stop.Load() {
			got, err := searchCount()
			if err != nil {
				if connect.CodeOf(err) == connect.CodeUnavailable &&
					strings.Contains(err.Error(), "graph publication changed during read; retry") {
					consecutiveRetries++
					publicationRetries.Add(1)
					if consecutiveRetries <= maxConsecutivePublicationRetries {
						continue
					}
					err = fmt.Errorf("SearchVertices stayed unavailable across %d consecutive publication changes: %w", consecutiveRetries, err)
				}
				select {
				case errCh <- err:
				default:
				}
				return
			}
			consecutiveRetries = 0
			reads.Add(1)
			if got != 0 && got != documents {
				partial.Add(1)
			}
		}
	}()
	for range 20 {
		if err := put(); err != nil {
			t.Fatalf("PutVertices: %v", err)
		}
		if err := del(); err != nil {
			t.Fatalf("DeleteVertices: %v", err)
		}
	}
	stop.Store(true)
	reader.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("SearchVertices: %v", err)
	}
	if reads.Load() == 0 {
		t.Fatal("wire reader never executed")
	}
	if retries, successful := publicationRetries.Load(), reads.Load(); retries >= 10 && retries > 3*successful {
		t.Fatalf("concurrent Search was unavailable %d times for only %d complete observations", retries, successful)
	}
	if got := partial.Load(); got != 0 {
		t.Fatalf("wire search observed %d partial plural-write snapshots", got)
	}
}

func TestSearchVertices_DisabledReturnsFailedPrecondition(t *testing.T) {
	c := newSearchRawClient(t, false)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	_, err := c.SearchVertices(ctx, connect.NewRequest(&pb.SearchVerticesRequest{Query: "calm"}))
	if err == nil {
		t.Fatalf("expected FAILED_PRECONDITION when search disabled")
	}
	if got := connect.CodeOf(err); got != connect.CodeFailedPrecondition {
		t.Fatalf("code = %v, want FailedPrecondition", got)
	}
	if got := wireSearchErrorReason(t, err); got != pb.SearchErrorReason_SEARCH_DISABLED {
		t.Fatalf("reason = %v, want SEARCH_DISABLED", got)
	}
}

// TestSearchVertices_SDKForwarder drives the SDK's high-level SearchVertices
// against the live handler: ranked SearchHit mapping, WithSearchPrefix
// scoping, the empty-query zero-hit success, and the disabled-server path
// surfacing as the client.ErrFailedPrecondition sentinel (#625).
func TestSearchVertices_SDKForwarder(t *testing.T) {
	t.Run("ranked hits, prefix scope and empty query", func(t *testing.T) {
		l := newSearchSDKClient(t, true)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		seed := []client.VertexInput{
			{Key: "user.preferences.tone", Value: "calm and concise", Expiration: time.Now().Add(time.Hour)},
			{Key: "user.preferences.format", Value: "calm bullet points", Expiration: time.Now().Add(time.Hour)},
			{Key: "project.lantern.stack", Value: "go and react", Expiration: time.Now().Add(time.Hour)},
		}
		if _, err := l.PutVertices(ctx, seed); err != nil {
			t.Fatalf("PutVertices: %v", err)
		}

		hits, err := l.SearchVertices(ctx, "calm")
		if err != nil {
			t.Fatalf("SearchVertices: %v", err)
		}
		if len(hits) != 2 {
			t.Fatalf("hits = %d, want 2 (%+v)", len(hits), hits)
		}
		for _, h := range hits {
			if !strings.HasPrefix(h.Key, "user.preferences.") {
				t.Errorf("unexpected hit key %q", h.Key)
			}
			if h.Score <= 0 {
				t.Errorf("hit %q score = %v, want > 0", h.Key, h.Score)
			}
		}

		scoped, err := l.SearchVertices(ctx, "calm", client.WithSearchPrefix("user.preferences.tone"))
		if err != nil {
			t.Fatalf("SearchVertices scoped: %v", err)
		}
		if len(scoped) != 1 || scoped[0].Key != "user.preferences.tone" {
			t.Fatalf("scoped hits = %+v, want only user.preferences.tone", scoped)
		}

		empty, err := l.SearchVertices(ctx, "")
		if err != nil {
			t.Fatalf("empty query must be a zero-hit success: %v", err)
		}
		if len(empty) != 0 {
			t.Fatalf("empty-query hits = %d, want 0", len(empty))
		}
	})

	t.Run("disabled server surfaces ErrFailedPrecondition", func(t *testing.T) {
		l := newSearchSDKClient(t, false)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		hits, err := l.SearchVertices(ctx, "calm")
		if hits != nil {
			t.Errorf("want nil hits when disabled, got %+v", hits)
		}
		if !errors.Is(err, client.ErrFailedPrecondition) {
			t.Fatalf("want errors.Is(err, client.ErrFailedPrecondition), got %v", err)
		}
		if !errors.Is(err, client.ErrSearchDisabled) {
			t.Fatalf("want errors.Is(err, client.ErrSearchDisabled), got %v", err)
		}
		if got := client.SearchFailureReason(err); got != client.SearchErrorReasonDisabled {
			t.Fatalf("SearchFailureReason = %v, want SEARCH_DISABLED", got)
		}
	})
}

func TestSearchVertices_SDKExecutionError(t *testing.T) {
	cache := newProductionSearchCache(time.Minute, true, true, search.SearchAnalysisLimits{})
	svc := service.NewLanternService(cache).WithSearchLimits(service.SearchLimits{
		Enabled:          true,
		PositionsEnabled: true,
		DefaultLimit:     10,
		MaxLimit:         100,
		MaxQueryBytes:    4,
	})
	srv := newConnectTestServer(t, svc, nil)
	l := newConnectClientFor(t, srv.url)

	hits, err := l.SearchVertices(context.Background(), "12345")
	if hits != nil {
		t.Fatalf("hits = %+v, want nil", hits)
	}
	if !errors.Is(err, client.ErrResourceExhausted) || !errors.Is(err, client.ErrSearchWorkBudget) {
		t.Fatalf("error = %v, want resource + search-budget sentinels", err)
	}
	if got := client.SearchFailureReason(err); got != client.SearchErrorReasonWorkBudget {
		t.Fatalf("SearchFailureReason = %v, want work budget", got)
	}
	if got := client.SearchFailureWorkKind(err); got != "query_bytes" {
		t.Fatalf("SearchFailureWorkKind = %q, want query_bytes", got)
	}
}

// TestSearchVertices_IncrementalLatestInputWins drives the Go SDK's
// search-as-you-type orchestration over the real Connect/h2c path. The final
// query in a burst is the only result exposed, and an empty input invalidates
// pending debounce work immediately without a later stale delivery (#1052).
func TestSearchVertices_IncrementalLatestInputWins(t *testing.T) {
	l := newSearchSDKClient(t, true)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if _, err := l.PutVertices(ctx, []client.VertexInput{
		{Key: "doc.alpha", Value: "alpha", Expiration: time.Now().Add(time.Hour)},
		{Key: "doc.beta", Value: "beta", Expiration: time.Now().Add(time.Hour)},
	}); err != nil {
		t.Fatalf("PutVertices: %v", err)
	}

	const debounce = 30 * time.Millisecond
	incremental := l.NewIncrementalSearch(ctx, client.WithDebounce(debounce))
	defer func() {
		if err := incremental.Close(); err != nil {
			t.Errorf("Close incremental search: %v", err)
		}
	}()

	incremental.Search("alpha")
	incremental.Search("beta")
	select {
	case update := <-incremental.Updates():
		if update.Err != nil {
			t.Fatalf("incremental beta: %v", update.Err)
		}
		if update.Query != "beta" || len(update.Hits) != 1 || update.Hits[0].Key != "doc.beta" {
			t.Fatalf("update = %+v, want beta/doc.beta", update)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for incremental beta result")
	}

	incremental.Search("alpha")
	incremental.Search("")
	select {
	case update := <-incremental.Updates():
		if update.Query != "" || update.Err != nil || len(update.Hits) != 0 {
			t.Fatalf("empty reset = %+v, want synchronous empty update", update)
		}
	default:
		t.Fatal("empty input did not reset synchronously")
	}
	select {
	case update := <-incremental.Updates():
		t.Fatalf("pending alpha search delivered after empty input: %+v", update)
	case <-time.After(2 * debounce):
	}
}

// TestSearchVertices_Options drives the #892 SearchOptions end to end through
// the raw Connect handler: match mode, phrase adjacency, fuzzy/prefix term
// expansion, and minimum-should-match, each over a live index.
func TestSearchVertices_Options(t *testing.T) {
	c := newSearchRawClient(t, true)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	exp := timestamppb.New(time.Now().Add(time.Hour))
	seed := []*pb.Vertex{
		{Key: "doc.both", Value: &pb.Vertex_String_{String_: "alpha beta gamma"}, Expiration: exp},
		{Key: "doc.alpha", Value: &pb.Vertex_String_{String_: "alpha delta"}, Expiration: exp},
		{Key: "doc.beta", Value: &pb.Vertex_String_{String_: "beta epsilon"}, Expiration: exp},
		{Key: "doc.phrase", Value: &pb.Vertex_String_{String_: "the alpha beta end"}, Expiration: exp},
		{Key: "doc.split", Value: &pb.Vertex_String_{String_: "beta stands well before the word alpha"}, Expiration: exp},
	}
	if _, err := c.PutVertices(ctx, connect.NewRequest(&pb.PutVerticesRequest{Vertices: seed})); err != nil {
		t.Fatalf("PutVertices: %v", err)
	}
	keys := func(q string, o *pb.SearchOptions) map[string]bool {
		resp, err := c.SearchVertices(ctx, connect.NewRequest(&pb.SearchVerticesRequest{Query: q, Options: o}))
		if err != nil {
			t.Fatalf("SearchVertices(%q): %v", q, err)
		}
		got := map[string]bool{}
		for _, h := range resp.Msg.GetHits() {
			got[h.GetKey()] = true
		}
		return got
	}

	t.Run("match_mode ALL requires every term", func(t *testing.T) {
		all := keys("alpha beta", &pb.SearchOptions{MatchMode: pb.MatchMode_MATCH_MODE_ALL})
		if all["doc.alpha"] || all["doc.beta"] {
			t.Errorf("MatchAll kept a single-term doc: %v", all)
		}
		for _, k := range []string{"doc.both", "doc.phrase", "doc.split"} {
			if !all[k] {
				t.Errorf("MatchAll dropped %q which has both terms: %v", k, all)
			}
		}
	})

	t.Run("phrase requires adjacency", func(t *testing.T) {
		got := keys("alpha beta", &pb.SearchOptions{Phrase: true})
		if !got["doc.both"] || !got["doc.phrase"] {
			t.Errorf("phrase dropped an adjacent doc: %v", got)
		}
		if got["doc.split"] {
			t.Errorf("phrase kept the scattered doc.split: %v", got)
		}
	})

	t.Run("fuzziness tolerates a typo", func(t *testing.T) {
		got := keys("alpga beta", &pb.SearchOptions{Fuzziness: 1}) // alpga is one edit from alpha
		if !got["doc.both"] {
			t.Errorf("fuzzy query did not reach doc.both: %v", got)
		}
	})

	t.Run("prefix_terms match an extending word", func(t *testing.T) {
		got := keys("gam", &pb.SearchOptions{PrefixTerms: true}) // gam -> gamma
		if !got["doc.both"] {
			t.Errorf("prefix_terms did not reach doc.both (gamma): %v", got)
		}
	})

	t.Run("min_should_match tunes coverage", func(t *testing.T) {
		msm := keys("alpha beta gamma", &pb.SearchOptions{
			MatchMode:      pb.MatchMode_MATCH_MODE_MIN_SHOULD,
			MinShouldMatch: 2,
		})
		if !msm["doc.both"] {
			t.Errorf("msm(2) dropped doc.both (has all three terms): %v", msm)
		}
		if msm["doc.alpha"] || msm["doc.beta"] {
			t.Errorf("msm(2) kept a single-term doc: %v", msm)
		}
	})
}

// TestSearchVertices_DeterministicAcrossHistories drives cap-overflow prefix
// and fuzzy expansion through independent real Connect/h2c servers whose final
// corpora are identical but whose document/term ordinal histories differ. The
// complete protobuf bytes (ordered keys and float bits) must agree on every
// repeated call.
func TestSearchVertices_DeterministicAcrossHistories(t *testing.T) {
	type document struct {
		key   string
		value string
	}
	var documents []document
	var prefixWant []string
	for i := 0; i < 80; i++ {
		key := fmt.Sprintf("docp-%03d", i)
		documents = append(documents, document{key: key, value: fmt.Sprintf("pr%03d", i)})
		if i < search.MaxTermExpansions {
			prefixWant = append(prefixWant, key)
		}
	}
	var fuzzyTerms []string
	for ch := byte('b'); ch <= 'z'; ch++ {
		fuzzyTerms = append(fuzzyTerms, string([]byte{ch, 'a'}), string([]byte{'a', ch}))
	}
	for digit := byte('0'); digit <= '9'; digit++ {
		fuzzyTerms = append(fuzzyTerms, string([]byte{'a', digit, 'a'}))
	}
	sort.Strings(fuzzyTerms)
	var fuzzyWant []string
	for i, term := range fuzzyTerms {
		key := fmt.Sprintf("docf-%03d", i)
		documents = append(documents, document{key: key, value: term})
		if i < search.MaxTermExpansions {
			fuzzyWant = append(fuzzyWant, key)
		}
	}

	seed := func(t *testing.T, c graphv1connect.LanternServiceClient, order []int, churn bool) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		exp := timestamppb.New(time.Now().Add(time.Hour))
		if churn {
			var transient []*pb.Vertex
			for i := 0; i < len(documents); i += 3 {
				transient = append(transient, &pb.Vertex{
					Key:        documents[i].key,
					Value:      &pb.Vertex_String_{String_: fmt.Sprintf("temporary%03d", i)},
					Expiration: exp,
				})
			}
			if _, err := c.PutVertices(ctx, connect.NewRequest(&pb.PutVerticesRequest{Vertices: transient})); err != nil {
				t.Fatalf("PutVertices transient: %v", err)
			}
		}
		vertices := make([]*pb.Vertex, 0, len(order))
		for _, i := range order {
			vertices = append(vertices, &pb.Vertex{
				Key:        documents[i].key,
				Value:      &pb.Vertex_String_{String_: documents[i].value},
				Expiration: exp,
			})
		}
		if _, err := c.PutVertices(ctx, connect.NewRequest(&pb.PutVerticesRequest{Vertices: vertices})); err != nil {
			t.Fatalf("PutVertices final: %v", err)
		}
	}

	forward := make([]int, len(documents))
	for i := range forward {
		forward[i] = i
	}
	reverse := append([]int(nil), forward...)
	for i, j := 0, len(reverse)-1; i < j; i, j = i+1, j-1 {
		reverse[i], reverse[j] = reverse[j], reverse[i]
	}
	random := append([]int(nil), forward...)
	rand.New(rand.NewSource(1056)).Shuffle(len(random), func(i, j int) {
		random[i], random[j] = random[j], random[i]
	})
	histories := []struct {
		name  string
		order []int
		churn bool
	}{
		{"forward", forward, false},
		{"reverse", reverse, false},
		{"random", random, false},
		{"release-reuse", reverse, true},
	}
	tests := []struct {
		name    string
		query   string
		options *pb.SearchOptions
		want    []string
	}{
		{"prefix", "pr", &pb.SearchOptions{PrefixTerms: true}, prefixWant},
		{"fuzzy", "aa", &pb.SearchOptions{Fuzziness: 1}, fuzzyWant},
	}

	baseline := make(map[string][]byte, len(tests))
	for _, history := range histories {
		t.Run(history.name, func(t *testing.T) {
			c := newSearchRawClient(t, true)
			seed(t, c, history.order, history.churn)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			for _, tc := range tests {
				t.Run(tc.name, func(t *testing.T) {
					for repeat := 0; repeat < 100; repeat++ {
						resp, err := c.SearchVertices(ctx, connect.NewRequest(&pb.SearchVerticesRequest{
							Query:   tc.query,
							Limit:   100,
							Options: tc.options,
						}))
						if err != nil {
							t.Fatalf("repeat %d SearchVertices: %v", repeat, err)
						}
						gotKeys := make([]string, len(resp.Msg.GetHits()))
						for i, hit := range resp.Msg.GetHits() {
							gotKeys[i] = hit.GetKey()
						}
						if !slices.Equal(gotKeys, tc.want) {
							t.Fatalf("repeat %d keys = %v, want %v", repeat, gotKeys, tc.want)
						}
						wire, err := proto.MarshalOptions{Deterministic: true}.Marshal(resp.Msg)
						if err != nil {
							t.Fatalf("marshal response: %v", err)
						}
						if want, ok := baseline[tc.name]; !ok {
							baseline[tc.name] = append([]byte(nil), wire...)
						} else if !bytes.Equal(wire, want) {
							t.Fatalf("repeat %d response bytes differ across calls/histories", repeat)
						}
					}
				})
			}
		})
	}
}

// TestSearchVertices_PositionsOff verifies that the wire service fails closed:
// without positions it cannot prove adjacency, so it must never silently
// reinterpret phrase=true as an unordered AND query.
func TestSearchVertices_PositionsOff(t *testing.T) {
	// Build a search-enabled service whose cache index tracks no positions.
	cache := newProductionSearchCache(time.Minute, true, false, search.SearchAnalysisLimits{})
	svc := service.NewLanternService(cache).WithSearchLimits(service.SearchLimits{
		Enabled:          true,
		PositionsEnabled: false,
		DefaultLimit:     100,
		MaxLimit:         1000,
	})
	srv := newConnectTestServer(t, svc, nil)
	c := graphv1connect.NewLanternServiceClient(h2cClient(), srv.url)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	exp := timestamppb.New(time.Now().Add(time.Hour))
	seed := []*pb.Vertex{
		{Key: "doc.phrase", Value: &pb.Vertex_String_{String_: "the alpha beta end"}, Expiration: exp},
		{Key: "doc.split", Value: &pb.Vertex_String_{String_: "beta stands well before the word alpha"}, Expiration: exp},
	}
	if _, err := c.PutVertices(ctx, connect.NewRequest(&pb.PutVerticesRequest{Vertices: seed})); err != nil {
		t.Fatalf("PutVertices: %v", err)
	}

	_, err := c.SearchVertices(ctx, connect.NewRequest(&pb.SearchVerticesRequest{
		Query:   "alpha beta",
		Options: &pb.SearchOptions{Phrase: true},
	}))
	if got := connect.CodeOf(err); got != connect.CodeFailedPrecondition {
		t.Fatalf("code = %v, want FailedPrecondition", got)
	}
	if got := wireSearchErrorReason(t, err); got != pb.SearchErrorReason_SEARCH_POSITIONS_DISABLED {
		t.Fatalf("reason = %v, want SEARCH_POSITIONS_DISABLED", got)
	}
	status, statusErr := c.GetServerStatus(ctx, connect.NewRequest(&pb.GetServerStatusRequest{}))
	if statusErr != nil {
		t.Fatalf("GetServerStatus: %v", statusErr)
	}
	capabilities := status.Msg.GetSearch()
	if !capabilities.GetEnabled() || capabilities.GetPositionsEnabled() {
		t.Fatalf("search capabilities = %+v, want enabled with positions off", capabilities)
	}
	if capabilities.GetConfigFingerprint() == "" {
		t.Fatal("search config fingerprint is empty")
	}
	withPositions := newSearchRawClient(t, true)
	peerStatus, peerErr := withPositions.GetServerStatus(ctx, connect.NewRequest(&pb.GetServerStatusRequest{}))
	if peerErr != nil {
		t.Fatalf("GetServerStatus positions-enabled peer: %v", peerErr)
	}
	if peerStatus.Msg.GetSearch().GetConfigFingerprint() == capabilities.GetConfigFingerprint() {
		t.Fatal("mixed search configuration is invisible: peer fingerprints match")
	}
}

// TestSearchVertices_SDKOptions drives the #892 options through the high-level
// SDK: WithMatchMode(MatchAll) narrows the OR-union to the document holding
// every term.
func TestSearchVertices_SDKOptions(t *testing.T) {
	l := newSearchSDKClient(t, true)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	seed := []client.VertexInput{
		{Key: "doc.both", Value: "alpha beta gamma", Expiration: time.Now().Add(time.Hour)},
		{Key: "doc.alpha", Value: "alpha delta", Expiration: time.Now().Add(time.Hour)},
		{Key: "doc.beta", Value: "beta epsilon", Expiration: time.Now().Add(time.Hour)},
	}
	if _, err := l.PutVertices(ctx, seed); err != nil {
		t.Fatalf("PutVertices: %v", err)
	}

	any, err := l.SearchVertices(ctx, "alpha beta")
	if err != nil {
		t.Fatalf("SearchVertices any: %v", err)
	}
	all, err := l.SearchVertices(ctx, "alpha beta", client.WithMatchMode(client.MatchAll))
	if err != nil {
		t.Fatalf("SearchVertices all: %v", err)
	}
	if len(all) >= len(any) {
		t.Errorf("WithMatchMode(MatchAll) should narrow: any=%d all=%d", len(any), len(all))
	}
	got := map[string]bool{}
	for _, h := range all {
		got[h.Key] = true
	}
	if !got["doc.both"] || got["doc.alpha"] || got["doc.beta"] {
		t.Errorf("MatchAll hits = %v, want only doc.both", got)
	}
}

func TestSearchVertices_PaginationProjectionAndSnapshotOverRealH2C(t *testing.T) {
	limits := service.SearchLimits{
		Enabled:          true,
		PositionsEnabled: true,
		DefaultLimit:     2,
		MaxLimit:         2,
		CursorTTL:        time.Minute,
		MaxSessions:      8,
		MaxSessionHits:   16,
		MaxSessionBytes:  1 << 20,
	}
	cache := newProductionSearchCache(time.Minute, true, true, search.SearchAnalysisLimits{})
	svc := service.NewLanternService(cache).WithSearchLimits(limits)
	srv := newConnectTestServer(t, svc, nil)
	raw := graphv1connect.NewLanternServiceClient(h2cClient(), srv.url)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	expiration := timestamppb.New(time.Now().Add(time.Hour))
	vertices := make([]*pb.Vertex, 0, 6)
	for i := 6; i >= 1; i-- {
		vertices = append(vertices, &pb.Vertex{
			Key:        fmt.Sprintf("page/%02d", i),
			Value:      &pb.Vertex_String_{String_: "shared paginationtoken"},
			Expiration: expiration,
		})
	}
	if _, err := raw.PutVertices(ctx, connect.NewRequest(&pb.PutVerticesRequest{Vertices: vertices})); err != nil {
		t.Fatal(err)
	}

	keyScore, err := raw.SearchVertices(ctx, connect.NewRequest(&pb.SearchVerticesRequest{
		Query: "paginationtoken", Limit: 2,
		Projection: pb.SearchProjection_SEARCH_PROJECTION_KEY_SCORE,
	}))
	if err != nil {
		t.Fatal(err)
	}
	for _, hit := range keyScore.Msg.GetHits() {
		if hit.GetVertex() != nil || hit.GetProjectionStatus() != pb.SearchHitProjectionStatus_SEARCH_HIT_PROJECTION_STATUS_KEY_SCORE {
			t.Fatalf("lightweight hit = %+v", hit)
		}
	}

	request := &pb.SearchVerticesRequest{
		Query: "paginationtoken", Limit: 2,
		Projection: pb.SearchProjection_SEARCH_PROJECTION_FULL_VERTEX,
	}
	first, err := raw.SearchVertices(ctx, connect.NewRequest(request))
	if err != nil {
		t.Fatal(err)
	}
	if !first.Msg.GetTruncated() || first.Msg.GetEffectiveLimit() != 2 || len(first.Msg.GetNextCursor()) == 0 {
		t.Fatalf("first page metadata = %+v", first.Msg)
	}
	for _, hit := range first.Msg.GetHits() {
		if hit.GetProjectionStatus() != pb.SearchHitProjectionStatus_SEARCH_HIT_PROJECTION_STATUS_SNAPSHOT || hit.GetVertex().GetString_() != "shared paginationtoken" {
			t.Fatalf("full hit = %+v", hit)
		}
	}

	tampered := append([]byte(nil), first.Msg.GetNextCursor()...)
	tampered[len(tampered)-1] ^= 0xff
	_, tamperErr := raw.SearchVertices(ctx, connect.NewRequest(&pb.SearchVerticesRequest{
		Query: request.GetQuery(), Limit: request.GetLimit(), Projection: request.GetProjection(), Cursor: tampered,
	}))
	if connect.CodeOf(tamperErr) != connect.CodeInvalidArgument || wireSearchErrorReason(t, tamperErr) != pb.SearchErrorReason_SEARCH_CURSOR_INVALID {
		t.Fatalf("tampered cursor error = %v", tamperErr)
	}
	_, mismatchErr := raw.SearchVertices(ctx, connect.NewRequest(&pb.SearchVerticesRequest{
		Query: "other", Limit: request.GetLimit(), Projection: request.GetProjection(), Cursor: first.Msg.GetNextCursor(),
	}))
	if connect.CodeOf(mismatchErr) != connect.CodeInvalidArgument || wireSearchErrorReason(t, mismatchErr) != pb.SearchErrorReason_SEARCH_CURSOR_INVALID {
		t.Fatalf("request-mismatched cursor error = %v", mismatchErr)
	}

	// Mutations after page 1 do not alter the admitted bounded snapshot: no
	// duplicate/gap, and FULL_VERTEX never pairs an old score with new content.
	if _, err := raw.PutVertex(ctx, connect.NewRequest(&pb.PutVertexRequest{Vertex: &pb.Vertex{
		Key: "page/03", Value: &pb.Vertex_String_{String_: "replacement"}, Expiration: expiration,
	}})); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.DeleteVertex(ctx, connect.NewRequest(&pb.DeleteVertexRequest{Key: "page/04"})); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.PutVertex(ctx, connect.NewRequest(&pb.PutVertexRequest{Vertex: &pb.Vertex{
		Key: "page/00", Value: &pb.Vertex_String_{String_: "shared paginationtoken"}, Expiration: expiration,
	}})); err != nil {
		t.Fatal(err)
	}

	all := append([]*pb.SearchHit(nil), first.Msg.GetHits()...)
	cursor := first.Msg.GetNextCursor()
	for len(cursor) > 0 {
		page, pageErr := raw.SearchVertices(ctx, connect.NewRequest(&pb.SearchVerticesRequest{
			Query: request.GetQuery(), Limit: request.GetLimit(), Projection: request.GetProjection(), Cursor: cursor,
		}))
		if pageErr != nil {
			t.Fatal(pageErr)
		}
		all = append(all, page.Msg.GetHits()...)
		cursor = page.Msg.GetNextCursor()
		if len(cursor) == 0 && (page.Msg.GetTruncated() || page.Msg.GetContinuationLimited()) {
			t.Fatalf("final page metadata = %+v", page.Msg)
		}
	}
	wantKeys := []string{"page/01", "page/02", "page/03", "page/04", "page/05", "page/06"}
	gotKeys := make([]string, len(all))
	for i, hit := range all {
		gotKeys[i] = hit.GetKey()
		if hit.GetVertex().GetString_() != "shared paginationtoken" || hit.GetProjectionStatus() != pb.SearchHitProjectionStatus_SEARCH_HIT_PROJECTION_STATUS_SNAPSHOT {
			t.Fatalf("snapshot hit[%d] = %+v", i, hit)
		}
	}
	if !slices.Equal(gotKeys, wantKeys) {
		t.Fatalf("paged keys = %v, want %v", gotKeys, wantKeys)
	}

	status, err := raw.GetServerStatus(ctx, connect.NewRequest(&pb.GetServerStatusRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	capabilities := status.Msg.GetSearch()
	if capabilities.GetCursorTtlSeconds() != 60 || capabilities.GetMaxSessions() != 8 || capabilities.GetMaxSessionHits() != 16 || capabilities.GetIndexStats().GetGeneration() == 0 {
		t.Fatalf("pagination capabilities = %+v", capabilities)
	}
}

func TestSearchVertices_SDKPaginationAndStaleCursorOverRealH2C(t *testing.T) {
	newClients := func(t *testing.T, ttl time.Duration) (graphv1connect.LanternServiceClient, *client.Lantern) {
		t.Helper()
		cache := newProductionSearchCache(time.Minute, true, true, search.SearchAnalysisLimits{})
		svc := service.NewLanternService(cache).WithSearchLimits(service.SearchLimits{
			Enabled: true, PositionsEnabled: true, DefaultLimit: 2, MaxLimit: 2,
			CursorTTL: ttl, MaxSessions: 8, MaxSessionHits: 16, MaxSessionBytes: 1 << 20,
		})
		srv := newConnectTestServer(t, svc, nil)
		return graphv1connect.NewLanternServiceClient(h2cClient(), srv.url), newConnectClientFor(t, srv.url)
	}

	t.Run("page and iterator enumerate beyond server max", func(t *testing.T) {
		raw, sdk := newClients(t, time.Minute)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		expiration := timestamppb.New(time.Now().Add(time.Hour))
		vertices := make([]*pb.Vertex, 5)
		for i := range vertices {
			vertices[i] = &pb.Vertex{Key: fmt.Sprintf("sdk/%02d", i+1), Value: &pb.Vertex_String_{String_: "sdkpaginationtoken"}, Expiration: expiration}
		}
		if _, err := raw.PutVertices(ctx, connect.NewRequest(&pb.PutVerticesRequest{Vertices: vertices})); err != nil {
			t.Fatal(err)
		}
		first, err := sdk.SearchVerticesPage(ctx, "sdkpaginationtoken", client.WithSearchLimit(2), client.WithFullVertex())
		if err != nil {
			t.Fatal(err)
		}
		if len(first.Hits) != 2 || first.Hits[0].Vertex.GetString_() != "sdkpaginationtoken" || len(first.NextCursor) == 0 {
			t.Fatalf("first SDK page = %+v", first)
		}
		keys := []string{first.Hits[0].Key, first.Hits[1].Key}
		for hit, iterErr := range sdk.SearchVerticesIter(ctx, "sdkpaginationtoken", client.WithSearchLimit(2), client.WithFullVertex(), client.WithSearchCursor(first.NextCursor)) {
			if iterErr != nil {
				t.Fatal(iterErr)
			}
			keys = append(keys, hit.Key)
		}
		if !slices.Equal(keys, []string{"sdk/01", "sdk/02", "sdk/03", "sdk/04", "sdk/05"}) {
			t.Fatalf("SDK paged keys = %v", keys)
		}
	})

	t.Run("expired endpoint session is typed aborted", func(t *testing.T) {
		raw, sdk := newClients(t, time.Second)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		expiration := timestamppb.New(time.Now().Add(time.Hour))
		vertices := []*pb.Vertex{
			{Key: "stale/1", Value: &pb.Vertex_String_{String_: "stalecursortoken"}, Expiration: expiration},
			{Key: "stale/2", Value: &pb.Vertex_String_{String_: "stalecursortoken"}, Expiration: expiration},
			{Key: "stale/3", Value: &pb.Vertex_String_{String_: "stalecursortoken"}, Expiration: expiration},
		}
		if _, err := raw.PutVertices(ctx, connect.NewRequest(&pb.PutVerticesRequest{Vertices: vertices})); err != nil {
			t.Fatal(err)
		}
		first, err := sdk.SearchVerticesPage(ctx, "stalecursortoken", client.WithSearchLimit(2))
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(1100 * time.Millisecond)
		_, err = sdk.SearchVerticesPage(ctx, "stalecursortoken", client.WithSearchLimit(2), client.WithSearchCursor(first.NextCursor))
		if !errors.Is(err, client.ErrSearchCursorStale) || connect.CodeOf(err) != connect.CodeAborted {
			t.Fatalf("expired cursor error = %v", err)
		}
	})
}

func BenchmarkSearchVerticesProjectionOverRealH2C(b *testing.B) {
	cache := newProductionSearchCache(time.Minute, true, true, search.SearchAnalysisLimits{})
	svc := service.NewLanternService(cache).WithSearchLimits(service.SearchLimits{
		Enabled: true, PositionsEnabled: true, DefaultLimit: 100, MaxLimit: 100,
		CursorTTL: time.Minute, MaxSessions: 8, MaxSessionHits: 200, MaxSessionBytes: 8 << 20,
	})
	srv := newConnectTestServer(b, svc, nil)
	raw := graphv1connect.NewLanternServiceClient(h2cClient(), srv.url)
	expiration := timestamppb.New(time.Now().Add(time.Hour))
	vertices := make([]*pb.Vertex, 100)
	for i := range vertices {
		vertices[i] = &pb.Vertex{Key: fmt.Sprintf("bench/%03d", i), Value: &pb.Vertex_String_{String_: strings.Repeat("projectionbenchmark ", 8)}, Expiration: expiration}
	}
	if _, err := raw.PutVertices(context.Background(), connect.NewRequest(&pb.PutVerticesRequest{Vertices: vertices})); err != nil {
		b.Fatal(err)
	}
	for _, projection := range []pb.SearchProjection{
		pb.SearchProjection_SEARCH_PROJECTION_KEY_SCORE,
		pb.SearchProjection_SEARCH_PROJECTION_FULL_VERTEX,
	} {
		b.Run(projection.String(), func(b *testing.B) {
			var wireBytes int64
			b.ResetTimer()
			for range b.N {
				resp, err := raw.SearchVertices(context.Background(), connect.NewRequest(&pb.SearchVerticesRequest{
					Query: "projectionbenchmark", Limit: 100, Projection: projection,
				}))
				if err != nil {
					b.Fatal(err)
				}
				wireBytes += int64(proto.Size(resp.Msg))
			}
			b.ReportMetric(float64(wireBytes)/float64(b.N), "wire_bytes/op")
		})
	}
}
