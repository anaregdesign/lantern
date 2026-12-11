package dataruntime

import (
	"context"
	"errors"
	"runtime"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/search"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/replicationstatus"
	"github.com/anaregdesign/lantern/server/internal/requestbudget"
	"github.com/anaregdesign/tarp"
)

type statusBackend struct {
	*fakeBackend
	causalStats graphcache.CausalMetadataStats
}

func (b *statusBackend) CausalMetadataStats() graphcache.CausalMetadataStats {
	return b.causalStats
}

type statusWithoutResidentEdgeCount struct{ executorReadBackend }

func (statusWithoutResidentEdgeCount) EdgeCount() int {
	panic("durable status consulted the resident Edge count")
}

func TestGetServerStatusUsesCommittedTopology(t *testing.T) {
	_, executor := openTarpTestRuntime(t, t.TempDir(), 16)
	ctx := t.Context()
	executor.cache = statusWithoutResidentEdgeCount{executor.cache}
	read := func(want uint64) {
		t.Helper()
		response, err := executor.GetServerStatus(ctx, &pb.GetServerStatusRequest{})
		if err != nil || response.GetEdgeCount() != want {
			t.Fatalf("retained Edge count = %d, error = %v, want %d", response.GetEdgeCount(), err, want)
		}
	}
	read(0)
	if _, err := executor.PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: "self", Head: "self", Weight: 1}}); err != nil {
		t.Fatal(err)
	}
	read(1)
	if _, err := executor.DeleteEdge(ctx, &pb.DeleteEdgeRequest{Tail: "self", Head: "self"}); err != nil {
		t.Fatal(err)
	}
	read(0)
}

func TestLanternService_GetServerStatus(t *testing.T) {
	t.Run("EchoesConfigAndLiveCounts", func(t *testing.T) {
		deadline := time.Date(2027, 2, 3, 4, 5, 6, 0, time.UTC)
		fb := &statusBackend{
			fakeBackend: newFakeBackend(),
			causalStats: graphcache.CausalMetadataStats{
				MaxVertexEntries:              100,
				MaxEdgeEntries:                200,
				VertexEntries:                 12,
				EdgeEntries:                   23,
				VertexEstimatedBytes:          1200,
				EdgeEstimatedBytes:            4600,
				VertexEntriesHighWater:        18,
				EdgeEntriesHighWater:          29,
				VertexEstimatedBytesHighWater: 1800,
				EdgeEstimatedBytesHighWater:   5800,
				VertexRejected:                3,
				EdgeRejected:                  4,
				VertexOverLimit:               true,
				OldestVertexRetentionDeadline: deadline,
			},
		}
		fb.vertices["a"] = &pb.Vertex{Key: "a"}
		fb.vertices["b"] = &pb.Vertex{Key: "b"}
		fb.edges["a"] = map[string]float32{"b": 1, "c": 2}

		startedAt := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
		svc := NewExecutor(fb).WithStatusInfo(StatusInfo{
			Version:            "1.2.3",
			DefaultTTL:         60 * time.Second,
			MaxBatchSize:       1000,
			MaxKeyBytes:        256,
			ScanDefaultLimit:   500,
			ScanMaxLimit:       5000,
			TLSEnabled:         true,
			ReplicationEnabled: true,
		})
		svc.MarkStarted(startedAt)

		resp, err := svc.GetServerStatus(context.Background(), &pb.GetServerStatusRequest{})
		if err != nil {
			t.Fatalf("GetServerStatus: %v", err)
		}
		if got, want := resp.GetVersion(), "1.2.3"; got != want {
			t.Errorf("Version: got %q want %q", got, want)
		}
		if resp.GetGoVersion() != runtime.Version() {
			t.Errorf("GoVersion: got %q want %q", resp.GetGoVersion(), runtime.Version())
		}
		if resp.GetStartedAt() == nil || !resp.GetStartedAt().AsTime().Equal(startedAt) {
			t.Errorf("StartedAt: got %v want %v", resp.GetStartedAt(), startedAt)
		}
		if resp.GetUptime() == nil || resp.GetUptime().AsDuration() <= 0 {
			t.Errorf("Uptime: got %v want >0", resp.GetUptime())
		}
		if resp.GetDefaultTtl().AsDuration() != 60*time.Second {
			t.Errorf("DefaultTtl: got %v want 60s", resp.GetDefaultTtl().AsDuration())
		}
		if resp.GetMaxBatchSize() != 1000 {
			t.Errorf("MaxBatchSize: got %d want 1000", resp.GetMaxBatchSize())
		}
		if resp.GetMaxKeyBytes() != 256 {
			t.Errorf("MaxKeyBytes: got %d want 256", resp.GetMaxKeyBytes())
		}
		if resp.GetScanDefaultLimit() != 500 {
			t.Errorf("ScanDefaultLimit: got %d want 500", resp.GetScanDefaultLimit())
		}
		if resp.GetScanMaxLimit() != 5000 {
			t.Errorf("ScanMaxLimit: got %d want 5000", resp.GetScanMaxLimit())
		}
		if !resp.GetTlsEnabled() {
			t.Errorf("TlsEnabled: got false want true")
		}
		if !resp.GetReplicationEnabled() {
			t.Errorf("ReplicationEnabled: got false want true")
		}
		if got, want := resp.GetVertexCount(), uint64(2); got != want {
			t.Errorf("VertexCount: got %d want %d", got, want)
		}
		if got, want := resp.GetEdgeCount(), uint64(2); got != want {
			t.Errorf("EdgeCount: got %d want %d", got, want)
		}
		causal := resp.GetCausalMetadata()
		if causal == nil || causal.GetVertices() == nil || causal.GetEdges() == nil {
			t.Fatalf("CausalMetadata: got %+v, want typed vertex and edge snapshots", causal)
		}
		vertices := causal.GetVertices()
		if vertices.GetLimit() != 100 || vertices.GetEntries() != 12 || vertices.GetEstimatedBytes() != 1200 ||
			vertices.GetEntriesHighWater() != 18 || vertices.GetEstimatedBytesHighWater() != 1800 ||
			vertices.GetRejectedTotal() != 3 || !vertices.GetOverLimit() {
			t.Errorf("vertex causal metadata mapping incomplete: %+v", vertices)
		}
		if got := vertices.GetOldestRetentionDeadline(); got == nil || !got.AsTime().Equal(deadline) {
			t.Errorf("vertex oldest retention deadline = %v, want %v", got, deadline)
		}
		edges := causal.GetEdges()
		if edges.GetLimit() != 200 || edges.GetEntries() != 23 || edges.GetEstimatedBytes() != 4600 ||
			edges.GetEntriesHighWater() != 29 || edges.GetEstimatedBytesHighWater() != 5800 ||
			edges.GetRejectedTotal() != 4 || edges.GetOverLimit() {
			t.Errorf("edge causal metadata mapping incomplete: %+v", edges)
		}
		if edges.GetOldestRetentionDeadline() != nil {
			t.Errorf("edge oldest retention deadline = %v, want absent", edges.GetOldestRetentionDeadline())
		}
	})

	t.Run("DefaultsWhenStatusInfoNotWired", func(t *testing.T) {
		// Hitting the test path that constructs Executor without
		// WithStatusInfo / MarkStarted must still produce a well-formed
		// response — guards the "additive builder, never required" rule.
		fb := newFakeBackend()
		svc := NewExecutor(fb)

		resp, err := svc.GetServerStatus(context.Background(), &pb.GetServerStatusRequest{})
		if err != nil {
			t.Fatalf("GetServerStatus: %v", err)
		}
		if resp.GetVersion() == "" {
			t.Errorf("Version: got empty, want fallback to runtime build info or 'dev'")
		}
		if resp.GetStartedAt() != nil {
			t.Errorf("StartedAt: got %v, want nil when MarkStarted was not called", resp.GetStartedAt())
		}
		if resp.GetUptime() != nil {
			t.Errorf("Uptime: got %v, want nil when MarkStarted was not called", resp.GetUptime())
		}
		if resp.GetGoVersion() == "" {
			t.Errorf("GoVersion: got empty, want runtime.Version()")
		}
		if resp.GetSearch() == nil || resp.GetSearch().GetConfigFingerprint() == "" {
			t.Errorf("Search: got %+v, want a discoverable capability snapshot", resp.GetSearch())
		}
		causal := resp.GetCausalMetadata()
		if causal == nil || causal.GetVertices() == nil || causal.GetEdges() == nil {
			t.Fatalf("CausalMetadata: got %+v, want present zero snapshot", causal)
		}
		if got := causal.GetVertices(); got.GetLimit() != 0 || got.GetEntries() != 0 || got.GetOldestRetentionDeadline() != nil {
			t.Errorf("default vertex causal metadata = %+v, want zero/unlimited", got)
		}
		if got := causal.GetEdges(); got.GetLimit() != 0 || got.GetEntries() != 0 || got.GetOldestRetentionDeadline() != nil {
			t.Errorf("default edge causal metadata = %+v, want zero/unlimited", got)
		}
	})

	t.Run("ReportsSearchCapabilitiesAndConfigFingerprint", func(t *testing.T) {
		fb := newFakeBackend()
		limits := SearchLimits{
			Enabled:          true,
			PositionsEnabled: true,
			DefaultLimit:     25,
			MaxLimit:         250,
			DefaultMode:      search.MatchMinShould,
			DefaultMinShould: 2,
			Timeout:          1500 * time.Millisecond,
			MaxQueryBytes:    4096,
			WorkBudget: search.Budget{
				MaxQueryTerms:       12,
				MaxDictionaryVisits: 34,
				MaxPostingVisits:    56,
				MaxPositionVisits:   78,
				MaxExpirationVisits: 90,
			},
			MaxInFlight:     9,
			CursorTTL:       2 * time.Minute,
			MaxSessions:     7,
			MaxSessionHits:  500,
			MaxSessionBytes: 123456,
			AnalysisLimits: search.SearchAnalysisLimits{
				MaxDocumentBytes: 100, MaxDocumentTokens: 90, MaxDocumentTerms: 80,
				MaxLiveTerms: 70, MaxLivePostings: 60, MaxPositionEntries: 50,
				CompactionRatio: 2.5, CompactionMinRetired: 40,
			},
		}
		fb.searchStats = search.IndexMemoryStats{Health: search.IndexHealthy, Documents: 3, PhysicalDocuments: 5, ExpiredDocuments: 2, ExpirationQueueEntries: 2, ExpirationPurged: 9, LastExpirationPurge: 12 * time.Millisecond, LiveTerms: 4, RetainedTermSlots: 5, EstimatedLiveBytes: 100, EstimatedRetainedBytes: 120, RebuildCount: 2, Generation: 7}
		withPositions := NewExecutor(fb).WithSearchLimits(limits)
		resp, err := withPositions.GetServerStatus(context.Background(), &pb.GetServerStatusRequest{})
		if err != nil {
			t.Fatalf("GetServerStatus: %v", err)
		}
		got := resp.GetSearch()
		if !got.GetEnabled() || !got.GetPositionsEnabled() {
			t.Errorf("search booleans = enabled:%t positions:%t, want true/true", got.GetEnabled(), got.GetPositionsEnabled())
		}
		if got.GetDefaultLimit() != 25 || got.GetMaxLimit() != 250 {
			t.Errorf("search limits = %d/%d, want 25/250", got.GetDefaultLimit(), got.GetMaxLimit())
		}
		if got.GetDefaultMatchMode() != pb.MatchMode_MATCH_MODE_MIN_SHOULD || got.GetDefaultMinShouldMatch() != 2 {
			t.Errorf("search defaults = %v/%d, want MIN_SHOULD/2", got.GetDefaultMatchMode(), got.GetDefaultMinShouldMatch())
		}
		if got.GetMaxFuzziness() != 2 || got.GetAnalyzerVersion() != "script-aware-v2" || got.GetProjectionVersion() != "vertex-fields-v2" {
			t.Errorf("search implementation capabilities incomplete: %+v", got)
		}
		if got.GetTimeoutMs() != 1500 || got.GetMaxQueryBytes() != 4096 || got.GetMaxQueryTerms() != 12 ||
			got.GetMaxDictionaryVisits() != 34 || got.GetMaxPostingVisits() != 56 ||
			got.GetMaxPositionVisits() != 78 || got.GetMaxExpirationVisits() != 90 || got.GetMaxInFlight() != 9 {
			t.Errorf("search execution capabilities incomplete: %+v", got)
		}
		if got.GetCursorTtlSeconds() != 120 || got.GetMaxSessions() != 7 || got.GetMaxSessionHits() != 500 || got.GetMaxSessionBytes() != 123456 {
			t.Errorf("search pagination capabilities incomplete: %+v", got)
		}
		if len(got.GetConfigFingerprint()) != 64 {
			t.Errorf("fingerprint length = %d, want 64 hex chars", len(got.GetConfigFingerprint()))
		}
		if got.GetMaxDocumentBytes() != 100 || got.GetMaxLivePostings() != 60 || got.GetCompactionRatio() != 2.5 {
			t.Errorf("analysis capabilities incomplete: %+v", got)
		}
		if got.GetIndexStats().GetHealth() != pb.SearchIndexHealth_SEARCH_INDEX_HEALTH_HEALTHY || got.GetIndexStats().GetDocuments() != 3 || got.GetIndexStats().GetPhysicalDocuments() != 5 || got.GetIndexStats().GetExpiredDocuments() != 2 || got.GetIndexStats().GetExpirationQueueEntries() != 2 || got.GetIndexStats().GetExpirationPurged() != 9 || got.GetIndexStats().GetLastExpirationPurgeDuration().AsDuration() != 12*time.Millisecond || got.GetIndexStats().GetEstimatedRetainedBytes() != 120 || got.GetIndexStats().GetRebuildCount() != 2 || got.GetIndexStats().GetGeneration() != 7 {
			t.Errorf("index stats incomplete: %+v", got.GetIndexStats())
		}

		limits.PositionsEnabled = false
		withoutPositions := NewExecutor(fb).WithSearchLimits(limits)
		other, err := withoutPositions.GetServerStatus(context.Background(), &pb.GetServerStatusRequest{})
		if err != nil {
			t.Fatalf("GetServerStatus positions off: %v", err)
		}
		if other.GetSearch().GetPositionsEnabled() {
			t.Error("positions_enabled = true, want false")
		}
		if other.GetSearch().GetConfigFingerprint() == got.GetConfigFingerprint() {
			t.Error("heterogeneous search configs reported the same fingerprint")
		}
		limits.PositionsEnabled = true
		limits.AnalysisLimits.MaxDocumentBytes++
		differentBudget, err := NewExecutor(fb).WithSearchLimits(limits).GetServerStatus(context.Background(), &pb.GetServerStatusRequest{})
		if err != nil {
			t.Fatal(err)
		}
		if differentBudget.GetSearch().GetConfigFingerprint() == got.GetConfigFingerprint() {
			t.Error("heterogeneous analysis budgets reported the same fingerprint")
		}
		limits.AnalysisLimits.MaxDocumentBytes--
		limits.WorkBudget.MaxExpirationVisits++
		differentExpirationBudget, err := NewExecutor(fb).WithSearchLimits(limits).GetServerStatus(context.Background(), &pb.GetServerStatusRequest{})
		if err != nil {
			t.Fatal(err)
		}
		if differentExpirationBudget.GetSearch().GetConfigFingerprint() == got.GetConfigFingerprint() {
			t.Error("heterogeneous expiration budgets reported the same fingerprint")
		}
		limits.WorkBudget.MaxExpirationVisits--
		limits.MaxSessions++
		differentSessionCap, err := NewExecutor(fb).WithSearchLimits(limits).GetServerStatus(context.Background(), &pb.GetServerStatusRequest{})
		if err != nil {
			t.Fatal(err)
		}
		if differentSessionCap.GetSearch().GetConfigFingerprint() == got.GetConfigFingerprint() {
			t.Error("heterogeneous search session caps reported the same fingerprint")
		}
	})

	t.Run("MarkStartedIsIdempotent", func(t *testing.T) {
		fb := newFakeBackend()
		svc := NewExecutor(fb)

		first := time.Date(2024, 6, 1, 0, 0, 0, 0, time.UTC)
		second := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
		svc.MarkStarted(first)
		svc.MarkStarted(second)

		resp, err := svc.GetServerStatus(context.Background(), &pb.GetServerStatusRequest{})
		if err != nil {
			t.Fatalf("GetServerStatus: %v", err)
		}
		if !resp.GetStartedAt().AsTime().Equal(first) {
			t.Errorf("StartedAt: got %v, want first call %v (later calls must be no-ops)", resp.GetStartedAt().AsTime(), first)
		}
	})

	t.Run("RecentBootReportsUptime", func(t *testing.T) {
		// #943 regression at the service layer: once App.Run marks the
		// server started at the ready-to-serve edge, GetServerStatus must
		// surface a non-nil StartedAt and a positive Uptime. A server that
		// booted one second ago reports StartedAt at that instant and an
		// Uptime of at least ~1s — never the absent fields that make the
		// admin Ops card fall back to "—".
		fb := newFakeBackend()
		svc := NewExecutor(fb)

		bootedAt := time.Now().Add(-time.Second)
		svc.MarkStarted(bootedAt)

		resp, err := svc.GetServerStatus(context.Background(), &pb.GetServerStatusRequest{})
		if err != nil {
			t.Fatalf("GetServerStatus: %v", err)
		}
		if resp.GetStartedAt() == nil || !resp.GetStartedAt().AsTime().Equal(bootedAt) {
			t.Errorf("StartedAt: got %v want %v", resp.GetStartedAt(), bootedAt)
		}
		if resp.GetUptime() == nil || resp.GetUptime().AsDuration() < time.Second {
			t.Errorf("Uptime: got %v want >= 1s for a server booted 1s ago", resp.GetUptime())
		}
	})

	t.Run("HonorsCanceledContext", func(t *testing.T) {
		fb := newFakeBackend()
		svc := NewExecutor(fb)

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := svc.GetServerStatus(ctx, &pb.GetServerStatusRequest{}); err == nil {
			t.Errorf("GetServerStatus: got nil err, want context.Canceled propagation")
		}
	})
}

func TestGetServerStatusWaitsForSearchOutsideGraphPublication(t *testing.T) {
	for _, name := range []string{"recapture", "probe deadline", "publication fault"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			rt, executor := openTarpTestRuntime(t, t.TempDir(), 16)
			executor.WithSearchLimits(SearchLimits{Enabled: true})
			put := func(key string) {
				t.Helper()
				_, err := executor.PutVertex(ctx, &pb.PutVertexRequest{
					Vertex: &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: key}},
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			put("first")
			derived, err := tarpstorage.OpenSearch(ctx, t.TempDir(), tarp.Options{})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = derived.Close() }()
			config := tarpSearchStartup{
				corpus: "docs", fingerprint: "test",
				project:        func(_ string, v *pb.Vertex) search.Document { return search.Text(v.GetString_()) },
				analyzer:       search.NewAnalyzer(nil, search.WhitespaceTokenizer{}, nil),
				maxChangeBytes: 1 << 20, maxChangeKeys: 32,
			}
			if _, err := rt.tarp.openDiskSearch(ctx, derived, config); err != nil {
				t.Fatal(err)
			}
			observer := &publicationReleaseObserver{category: "committed_view", released: make(chan struct{}, 1)}
			executor.WithHotPathMetrics(observer)
			releaseRefresh := holdTestSearchPublication(t, ctx, rt.tarp.diskSearch)
			defer releaseRefresh()

			type result struct {
				response *pb.GetServerStatusResponse
				err      error
			}
			finished := make(chan result, 1)
			go func() {
				response, err := executor.GetServerStatus(ctx, &pb.GetServerStatusRequest{})
				finished <- result{response, err}
			}()
			select {
			case <-observer.released:
			case <-ctx.Done():
				t.Fatal("GetServerStatus retained the Graph publication gate while Search refresh was held")
			}

			// A Put needs the publication gate, and a Snapshot install needs both
			// latches. Wait for the function to leave its outer latch as well.
			cutAvailable := make(chan struct{})
			go func() {
				executor.snapshotReadCutMu.Lock()
				executor.replicationCutMu.Lock()
				if name == "publication fault" {
					executor.markPublicationFault(&pendingMutation{})
				}
				executor.replicationCutMu.Unlock()
				executor.snapshotReadCutMu.Unlock()
				close(cutAvailable)
			}()
			select {
			case <-cutAvailable:
			case <-ctx.Done():
				t.Fatal("GetServerStatus retained a Graph read latch during refresh")
			}

			switch name {
			case "recapture":
				put("second")
				releaseRefresh()
			case "publication fault":
				releaseRefresh()
			}
			var got result
			select {
			case got = <-finished:
			case <-ctx.Done():
				t.Fatal("GetServerStatus did not finish after refresh or the probe deadline")
			}
			if name == "publication fault" {
				gap, detailErr := replicationstatus.IsTransientGap(got.err)
				if got.response != nil || !gap || detailErr != nil {
					t.Fatalf("publication fault: response=%v err=%v detail=%v", got.response, got.err, detailErr)
				}
				return
			}
			stats := got.response.GetSearch().GetIndexStats()
			if name == "probe deadline" {
				if got.err != nil || got.response.GetVertexCount() != 1 ||
					stats.GetHealth() != pb.SearchIndexHealth_SEARCH_INDEX_HEALTH_INCOMPLETE || stats.GetDocuments() != 0 {
					t.Fatalf("timed out probe did not retain Graph status with an incomplete index: response=%v err=%v", got.response, got.err)
				}
				return
			}
			if got.err != nil || got.response.GetVertexCount() != 2 ||
				stats.GetHealth() != pb.SearchIndexHealth_SEARCH_INDEX_HEALTH_HEALTHY || stats.GetDocuments() != 2 {
				t.Fatalf("status did not recapture a single Graph/Search cut: response=%v err=%v", got.response, got.err)
			}
		})
	}
}

func TestGetServerStatusReturnsSearchWorkspaceWithoutPoisoningSelectedBase(t *testing.T) {
	ctx := t.Context()
	rt, executor := openTarpTestRuntime(t, t.TempDir(), 16)
	executor.WithSearchLimits(SearchLimits{Enabled: true})
	put := func(key string, data []byte) {
		t.Helper()
		if _, err := executor.PutVertex(ctx, &pb.PutVertexRequest{
			Vertex: &pb.Vertex{Key: key, Value: &pb.Vertex_Bytes{Bytes: data}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	put("base", []byte("base"))
	derived, err := tarpstorage.OpenSearch(ctx, t.TempDir(), searchStorageOptions(t))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = derived.Close() }()
	var projected int
	if _, err := rt.tarp.openDiskSearch(ctx, derived, tarpSearchStartup{
		corpus: "docs", fingerprint: "status-workspace/v1",
		analyzer: search.NewScriptAwareAnalyzer(), maxChangeBytes: searchJournalMaxBytes, maxChangeKeys: searchJournalMaxKeys,
		project: func(key string, _ *pb.Vertex) search.Document {
			projected++
			return search.Text(key)
		},
	}); err != nil {
		t.Fatal(err)
	}
	reader := rt.tarp.diskSearch
	base := reader.base.Load()
	put("wide", make([]byte, 384<<10))
	collect := func(limit uint64) (*pb.SearchIndexStats, int) {
		t.Helper()
		projected = 0
		var highWater uint64
		var finishes int
		bounded := requestbudget.WithResponseWorkspace(ctx, nil, requestbudget.ResponseWorkspace{
			Reserve: func(bytes uint64) error {
				if bytes > limit {
					return errors.New("test status workspace exhausted")
				}
				highWater = max(highWater, bytes)
				return nil
			},
			Finish: func(retained uint64) error {
				if retained != 0 || highWater == 0 {
					t.Errorf("unexpected settlement: kept=%d quoted=%d", retained, highWater)
				}
				highWater = 0
				finishes++
				return nil
			},
		})
		status, err := executor.GetServerStatus(bounded, &pb.GetServerStatusRequest{})
		if err != nil || status.GetVertexCount() != 2 || finishes != 1 || highWater != 0 ||
			reader.base.Load() != base || reader.badBase.Load() != nil || rt.GraphStore().StorageObservation().GraphReadViews != 0 {
			t.Fatalf("status poisoned the selected base, leaked workspace or lost Graph counters: status=%v err=%v finishes=%d", status, err, finishes)
		}
		return status.GetSearch().GetIndexStats(), projected
	}
	stats, documents := collect(64 << 10)
	if stats.GetHealth() != pb.SearchIndexHealth_SEARCH_INDEX_HEALTH_INCOMPLETE || documents != 0 {
		t.Fatalf("status read a wide postimage despite its workspace refusal: stats=%v projections=%d", stats, documents)
	}
	if metrics := rt.SearchIndexStats(ctx); metrics.Health != search.IndexHealthy || metrics.Documents != 2 {
		t.Fatalf("metrics failed to sample the same cut with its own fixed workspace: %+v", metrics)
	}
	stats, documents = collect(3 << 20)
	if stats.GetHealth() != pb.SearchIndexHealth_SEARCH_INDEX_HEALTH_HEALTHY || stats.GetDocuments() != 2 ||
		stats.GetPhysicalDocuments() != 1 || documents != 1 {
		t.Fatalf("retry changed the effective or stored cut: stats=%v projections=%d", stats, documents)
	}
}
