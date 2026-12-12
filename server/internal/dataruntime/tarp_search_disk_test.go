package dataruntime

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"iter"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/search"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/query"
	"github.com/anaregdesign/lantern/server/internal/replicationstatus"
	"github.com/anaregdesign/lantern/server/internal/requestbudget"
	"github.com/anaregdesign/tarp"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type refusedSearchPreparationDocument struct{ search.Text }

func (d refusedSearchPreparationDocument) PreparationSizeHint() (int, int) { return len(d.Text), 1 }

func (d refusedSearchPreparationDocument) SearchFields() []search.DocumentField {
	return []search.DocumentField{{Text: string(d.Text)}}
}

func (d refusedSearchPreparationDocument) SearchFieldsWithWorkspace(reserve func(uint64) error) ([]search.DocumentField, uint64, error) {
	// Refuse this finite quote without allocating its backing.
	if err := reserve(1 << 40); err != nil {
		return nil, 0, err
	}
	return d.SearchFields(), 0, nil
}

func TestTarpDiskSearchBuildReleasesOnlyItsDocumentView(t *testing.T) {
	ctx := t.Context()
	runtime, executor := openTarpTestRuntime(t, t.TempDir(), 16)
	graph := runtime.GraphStore()
	derived, err := tarpstorage.OpenSearch(context.Background(), t.TempDir(), searchStorageOptions(t))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = derived.Close() }()
	const key = "docs:pinned"
	put := func(text string) {
		t.Helper()
		if _, err := executor.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{
			Key: key, Value: &pb.Vertex_String_{String_: text},
		}}); err != nil {
			t.Fatal(err)
		}
	}
	put("original")
	old, err := graph.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Close() }()
	put("current")
	if err := runtime.tarp.ensureTarpSearchSource(ctx); err != nil {
		t.Fatal(err)
	}
	textProjection := func(_ string, vertex *pb.Vertex) search.Document { return search.Text(vertex.GetString_()) }
	readBuildInput := func(t *testing.T, project func(string, *pb.Vertex) search.Document) tarpDiskSearchInput {
		t.Helper()
		view, err := graph.Read()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = view.Close() })
		input, err := captureTarpDiskSearchInput(ctx, view, "vertices", "build-release/v1", time.Now(), project)
		if err != nil {
			t.Fatal(err)
		}
		return input
	}
	requireOnlyOldView := func(t *testing.T, input tarpDiskSearchInput) {
		t.Helper()
		if pins := graph.StorageObservation().GraphReadViews; pins != 1 {
			t.Fatalf("retained %d Graph read views, want just the independent reader", pins)
		}
		vertex, found, err := input.rows.GetVertex(old.Snapshot, old.Generation, key)
		if err != nil || !found || vertex.Value.GetString_() != "original" {
			t.Fatalf("independent reader lost the original row: %+v, %t, %v", vertex, found, err)
		}
	}
	analyzer := search.NewScriptAwareAnalyzer()
	t.Run("before derived verification", func(t *testing.T) {
		input := readBuildInput(t, textProjection)
		documents := input.buildDocuments(ctx)
		read := documents.Read
		visited := false
		documents.Read = func(reserve func(uint64) error) iter.Seq2[search.DiskDocument, error] {
			return func(yield func(search.DiskDocument, error) bool) {
				read(reserve)(func(document search.DiskDocument, err error) bool {
					visited = true
					if pins := graph.StorageObservation().GraphReadViews; pins != 2 {
						t.Fatalf("consuming a borrowed document with %d Graph read views", pins)
					}
					return yield(document, err)
				})
				// The derived build still has to flush, construct terms, and verify.
				requireOnlyOldView(t, input)
			}
		}
		err := search.BuildDiskBaseWithWorkspace(ctx, derived, 1, input.source, documents, analyzer, nil)
		if err != nil || !visited {
			t.Fatalf("build completed with document visited=%t, err=%v", visited, err)
		}
		if _, err := search.OpenDiskIndex(ctx, derived, 1, input.source, analyzer, nil); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("stopped document iteration", func(t *testing.T) {
		input := readBuildInput(t, textProjection)
		for _, err := range input.buildDocuments(ctx).Read(nil) {
			if err != nil {
				t.Fatal(err)
			}
			break
		}
		requireOnlyOldView(t, input)
	})
	t.Run("failure before documents", func(t *testing.T) {
		input := readBuildInput(t, textProjection)
		if err := input.build(ctx, derived, 1, analyzer); !errors.Is(err, search.ErrDiskIndex) {
			t.Fatalf("reusing the existing base ID = %v", err)
		}
		requireOnlyOldView(t, input)
	})
	t.Run("refused document workspace", func(t *testing.T) {
		input := readBuildInput(t, func(_ string, vertex *pb.Vertex) search.Document {
			return refusedSearchPreparationDocument{Text: search.Text(vertex.GetString_())}
		})
		if err := input.build(ctx, derived, 2, analyzer); !errors.Is(err, search.ErrPreparationScratch) {
			t.Fatalf("oversized preparation = %v, want workspace refusal", err)
		}
		requireOnlyOldView(t, input)
		if id, err := search.NextDiskBase(ctx, derived, 1); err != nil || id != 2 {
			t.Fatalf("refused candidate lost its reservation: %d/%v", id, err)
		}
		if _, err := search.OpenDiskIndex(ctx, derived, 2, input.source, analyzer, nil); !errors.Is(err, search.ErrDiskIndex) {
			t.Fatalf("refused candidate was sealed: %v", err)
		}
	})
	t.Run("source row overlaps queued writes", func(t *testing.T) {
		var terms strings.Builder
		for i := range 160 {
			fmt.Fprintf(&terms, "term%04d ", i)
		}
		put(terms.String())
		const wideKey = "docs:wide"
		const wideTextBytes = 512 << 10
		if _, err := executor.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{
			Key: wideKey, Value: &pb.Vertex_String_{String_: "alpha beta" + strings.Repeat(".", wideTextBytes)},
		}}); err != nil {
			t.Fatal(err)
		}
		var projected []string
		input := readBuildInput(t, func(key string, vertex *pb.Vertex) search.Document {
			projected = append(projected, key)
			return textProjection(key, vertex)
		})
		var own, limit, refusedOwn, refusedTotal, held, peak uint64
		source := input.buildDocuments(ctx)
		read := source.Read
		source.Read = func(reserve func(uint64) error) iter.Seq2[search.DiskDocument, error] {
			return read(func(bytes uint64) error {
				own = bytes
				defer func() { own = 0 }()
				return reserve(bytes)
			})
		}
		err := search.BuildDiskBaseWithWorkspace(ctx, derived, 3, input.source, source, analyzer, func(total uint64) error {
			// Admit the wide source row in isolation. Choose the limit at its
			// raw reservation to test the overlap independent of posting sizes.
			if limit == 0 && own > wideTextBytes {
				limit = own
				if peak > limit {
					t.Fatalf("fixture filled %d bytes before the wide row's %d-byte reservation", peak, limit)
				}
			}
			if limit != 0 && total > limit {
				refusedOwn, refusedTotal = own, total
				return search.ErrPreparationScratch
			}
			held = total
			peak = max(peak, held)
			return nil
		}, search.WithPositions())
		if !errors.Is(err, search.ErrPreparationScratch) || refusedOwn == 0 || refusedOwn > limit ||
			refusedTotal <= limit || held != 0 || !slices.Equal(projected, []string{key}) {
			t.Fatalf("later source row escaped pending batch admission: source=%d total=%d projected=%v err=%v",
				refusedOwn, refusedTotal, projected, err)
		}
		requireOnlyOldView(t, input)
		if _, err := search.OpenDiskIndex(ctx, derived, 3, input.source, analyzer, nil, search.WithPositions()); !errors.Is(err, search.ErrDiskIndex) {
			t.Fatalf("refused Graph input reached a sealed base: %v", err)
		}
		retry := readBuildInput(t, textProjection)
		if err := retry.build(ctx, derived, 4, analyzer, search.WithPositions()); err != nil {
			t.Fatal(err)
		}
		requireOnlyOldView(t, retry)
		index, err := search.OpenDiskIndex(ctx, derived, 4, retry.source, analyzer, nil, search.WithPositions())
		if err != nil {
			t.Fatal(err)
		}
		hits, _, err := index.Search(ctx, "alpha beta", 1, nil, search.MatchOptions{}, true, search.Budget{})
		if err != nil || len(hits) != 1 || hits[0].ID != wideKey {
			t.Fatalf("admitted rebuild lost the phrase: %v, %v", hits, err)
		}
	})
}

func TestTarpDiskSearchAdvanceWorkspaceRefusalPreservesSelectedCut(t *testing.T) {
	ctx := t.Context()
	runtime, executor := openTarpTestRuntime(t, t.TempDir(), 16)
	graph := runtime.GraphStore()
	derived, err := tarpstorage.OpenSearch(context.Background(), t.TempDir(), searchStorageOptions(t))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = derived.Close() }()
	const key = "docs:advance"
	put := func(text string) {
		t.Helper()
		if _, err := executor.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{
			Key: key, Value: &pb.Vertex_String_{String_: text},
		}}); err != nil {
			t.Fatal(err)
		}
	}
	refuse := false
	cfg := tarpSearchStartup{
		corpus: "vertices", fingerprint: "advance-workspace/v1", maxChangeBytes: searchJournalMaxBytes, maxChangeKeys: searchJournalMaxKeys,
		analyzer: search.NewScriptAwareAnalyzer(),
		options:  []search.IndexOption{search.WithPositions(), search.WithAnalysisLimits(search.SearchAnalysisLimits{MaxDocumentBytes: 32})},
		project: func(_ string, vertex *pb.Vertex) search.Document {
			text := search.Text(vertex.GetString_())
			if len(vertex.GetBytes()) != 0 {
				text = "alpha beta"
			}
			if refuse {
				return refusedSearchPreparationDocument{Text: text}
			}
			return text
		},
	}
	put("original")
	id, err := runtime.tarp.openDiskSearch(ctx, derived, cfg)
	if err != nil {
		t.Fatal(err)
	}
	reader := runtime.tarp.diskSearch
	oldIndex := reader.base.Load()
	oldRef := tarpSearchBaseRef{ID: id, Source: oldIndex.Source()}
	oldGraph, err := graph.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = oldGraph.Close() }()
	oldDerived, err := oldIndex.PinAdmission(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = oldDerived.Close() }()

	// Only the small projection fits the analysis limit. The wider legal
	// Graph postimage must not consume the old derived-only ceiling.
	binaryValue := make([]byte, 7<<20)
	binaryValue[0] = 0xff
	if _, err := executor.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{
		Key: key, Value: &pb.Vertex_Bytes{Bytes: binaryValue},
	}}); err != nil {
		t.Fatal(err)
	}
	commits := derived.Stats().WriteCommits
	refuse = true
	published, retry, err := reader.advance(ctx, graph, derived, id, cfg.analyzer, nil, search.Budget{}, cfg.options...)
	if !errors.Is(err, search.ErrBudgetExceeded) || !errors.Is(err, search.ErrPreparationScratch) ||
		published.ID != 0 || retry != nil {
		t.Fatalf("advance ran without preparation admission: published=%+v retry=%+v err=%v", published, retry, err)
	}
	if reader.base.Load() != oldIndex || derived.Stats().WriteCommits != commits || graph.StorageObservation().GraphReadViews != 1 {
		t.Fatal("refused advance changed the derived cut or retained its Graph pin")
	}
	view, err := graph.Read()
	if err != nil {
		t.Fatal(err)
	}
	ref, refErr := readTarpSearchBaseRef(ctx, view)
	cut, cutErr := readTarpSearchCut(ctx, view.Snapshot, view.Generation)
	_ = view.Close()
	if refErr != nil || ref != oldRef || cutErr != nil || cut.first > oldRef.Source.Sequence+1 || cut.last != oldRef.Source.Sequence+1 {
		t.Fatalf("refusal changed the Graph selector or lost the accepted suffix: ref=%+v cut=%+v errors=%v/%v", ref, cut, refErr, cutErr)
	}

	refuse = false
	published, retry, err = reader.advance(ctx, graph, derived, id, cfg.analyzer, nil, search.Budget{}, cfg.options...)
	if err != nil || retry != nil || published.ID != id || published.Source.Sequence != cut.last ||
		published.Source.Digest != cut.digest || derived.Stats().WriteCommits != commits+1 {
		t.Fatalf("retry did not publish the same accepted suffix: published=%+v retry=%+v err=%v", published, retry, err)
	}
	hits, _, err := reader.base.Load().Search(ctx, "alpha beta", 1, nil, search.MatchOptions{}, true, search.Budget{})
	if err != nil || len(hits) != 1 || hits[0].ID != key {
		t.Fatalf("retry lost the changed phrase: %v/%v", hits, err)
	}
	if got, err := readTarpSearchBaseRef(ctx, oldGraph); err != nil || got != oldRef {
		t.Fatalf("retry changed the pinned Graph selector: %+v/%v", got, err)
	}
	if err := oldDerived.Validate(ctx, oldRef.Source.Watermark, nil, func(yield func(search.DiskDocument, error) bool) {
		yield(search.DiskDocument{Key: key}, nil)
	}, search.Budget{}); err != nil {
		t.Fatalf("retry invalidated the old derived pin: %v", err)
	}
}

func TestTarpDiskSearchPublicationWaitIgnoresMutationAdmission(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	reader := &tarpDiskSearchReader{}
	releaseAdmission, err := reader.holdAdmission(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseAdmission()
	if err := reader.waitForPublication(ctx); err != nil {
		t.Fatalf("waiting for a derived publisher was blocked by a staged mutation: %v", err)
	}
}

func TestTarpDiskSearchWaitsForRefreshOutsideGraphPublication(t *testing.T) {
	for _, test := range []struct {
		name string
		code connect.Code
	}{
		{name: "recapture new postimage"},
		{name: "publication fault", code: connect.CodeFailedPrecondition},
		{name: "canceled", code: connect.CodeCanceled},
		{name: "deadline", code: connect.CodeDeadlineExceeded},
		{name: "staged policy invalidates its wait", code: connect.CodeUnavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			runtime, executor := openTarpTestRuntime(t, t.TempDir(), 16)
			limits := SearchLimits{Enabled: true}
			if test.code == connect.CodeDeadlineExceeded {
				limits.Timeout = time.Second
			}
			executor.WithSearchLimits(limits)
			var owner *SearchPolicyOwner
			var nextPolicy SearchPolicySnapshot
			if test.code == connect.CodeUnavailable {
				var initial SearchPolicySnapshot
				owner, initial = newSearchPolicyFixture(t, nil)
				nextPolicy = nextSearchPolicy(t, owner, initial)
				executor.WithSearchPolicyOwner(owner)
			}
			put := func(value string) {
				t.Helper()
				_, err := executor.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{
					Key: "docs:current", Value: &pb.Vertex_String_{String_: value},
				}})
				if err != nil {
					t.Fatal(err)
				}
			}
			put("current")
			derived, err := tarpstorage.OpenSearch(context.Background(), t.TempDir(), tarp.Options{})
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
			if _, err := runtime.tarp.openDiskSearch(ctx, derived, config); err != nil {
				t.Fatal(err)
			}
			observer := &publicationReleaseObserver{category: "committed_view", released: make(chan struct{}, 1)}
			executor.WithHotPathMetrics(observer)
			waiting := publicationReadWaitBarrier(executor, "committed_view")
			releaseRefresh := holdTestSearchPublication(t, ctx, runtime.tarp.diskSearch)
			defer releaseRefresh()

			type result struct {
				response *pb.SearchVerticesResponse
				err      error
			}
			searchCtx, cancelSearch := context.WithCancel(ctx)
			defer cancelSearch()
			graphCut := &executor.replicationCutMu
			graphCut.Lock()
			searchDone := make(chan result, 1)
			go func() {
				response, err := executor.SearchVertices(searchCtx, &pb.SearchVerticesRequest{
					Query: "current", Limit: 4, Projection: pb.SearchProjection_SEARCH_PROJECTION_FULL_VERTEX,
				})
				searchDone <- result{response, err}
			}()
			select {
			case <-waiting:
				graphCut.Unlock()
			case <-ctx.Done():
				graphCut.Unlock()
				t.Fatal("Search did not reach Graph pin capture")
			}
			select {
			case <-observer.released:
			case <-ctx.Done():
				t.Fatal("Search retained the Graph publication gate while refresh was held")
			}
			if !graphCut.TryLock() {
				t.Fatal("a waiting Search kept the Graph writer out")
			}
			if test.code == connect.CodeFailedPrecondition {
				executor.markPublicationFault(&pendingMutation{})
			}
			graphCut.Unlock()
			switch test.code {
			case 0:
				put("current replacement")
				releaseRefresh()
			case connect.CodeFailedPrecondition:
				releaseRefresh()
			case connect.CodeCanceled:
				cancelSearch()
			case connect.CodeUnavailable:
				if err := owner.StageDesired(nextPolicy); err != nil {
					t.Fatal(err)
				}
			}
			var got result
			select {
			case got = <-searchDone:
			case <-ctx.Done():
				t.Fatal("Search did not complete with its own cancellation, deadline or recaptured cut")
			}
			releaseRefresh()
			if test.code == 0 {
				hits := got.response.GetHits()
				if got.err != nil || len(hits) != 1 || hits[0].GetKey() != "docs:current" || hits[0].GetVertex().GetString_() != "current replacement" {
					t.Fatalf("Search did not recapture the published postimage: %v, %v", got.response, got.err)
				}
				return
			}
			if got.response != nil || connect.CodeOf(got.err) != test.code {
				t.Fatalf("Search wait returned %v, %v; want %s with no response", got.response, got.err, test.code)
			}
			if test.code == connect.CodeFailedPrecondition {
				if gap, detailErr := replicationstatus.IsTransientGap(got.err); !gap || detailErr != nil {
					t.Fatalf("Search did not recheck the publication fault: %v, %v", got.err, detailErr)
				}
			}
		})
	}
}

func TestTarpDiskSearchPairsWithPinnedGraphSource(t *testing.T) {
	ctx := t.Context()
	now := time.Unix(1_800_000_000, 0)
	graph, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = graph.Close() })
	rows, err := diskRows()
	if err != nil {
		t.Fatal(err)
	}
	index, err := tarpstorage.OpenSearch(context.Background(), t.TempDir(), tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = index.Close() })
	baseline := tarpSearchCut{epoch: 1, first: 1, digest: sha256.Sum256([]byte("first source"))}
	write := func(value string) {
		t.Helper()
		if err := graph.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, b graphstore.Writer) error {
			cut, err := readTarpSearchCut(ctx, snap, gen)
			if errors.Is(err, tarp.ErrNotFound) {
				cut, err = baseline, nil
			}
			if err != nil {
				return err
			}
			v := &pb.Vertex{Key: "test", Value: &pb.Vertex_String_{String_: value}}
			if err := rows.PutVertex(b, gen, "test", graphstore.Vertex[*pb.Vertex]{Value: v}); err != nil {
				return err
			}
			_, err = stageTarpSearchChanges(b, gen, cut, sha256.Sum256([]byte(value)), []string{"test"})
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}

	capture := func() tarpDiskSearchInput {
		t.Helper()
		view, err := graph.Read()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = view.Close() })
		project := func(_ string, vertex *pb.Vertex) search.Document {
			return search.Text(vertex.GetString_())
		}
		bound, err := captureTarpDiskSearchInput(ctx, view, "test corpus", "text/v1", now, project)
		if err != nil {
			t.Fatal(err)
		}
		return bound
	}
	write("old")
	old := capture()
	// A newer graph commit does not move the input view.
	write("intermediate")
	write("new")
	newer := capture()
	var postimages []search.DiskDocument
	for doc, err := range newer.changes(ctx, old.source, 1024, 8) {
		if err != nil {
			t.Fatal(err)
		}
		postimages = append(postimages, doc)
	}
	if len(postimages) != 1 || postimages[0].Key != "test" || postimages[0].Document.String() != "new" {
		t.Fatalf("changed postimages do not match current Graph: %v", postimages)
	}
	analyzer := search.NewScriptAwareAnalyzer()
	if err := old.build(ctx, index, 1, analyzer); err != nil {
		t.Fatal(err)
	}
	if _, err := search.OpenDiskIndex(ctx, index, 1, newer.source, analyzer, nil); !errors.Is(err, search.ErrDiskIndex) {
		t.Fatalf("old index certified against newer graph cut: %v", err)
	}
	disk, err := search.OpenDiskIndex(ctx, index, 1, old.source, analyzer, nil)
	if err != nil {
		t.Fatal(err)
	}
	for term, wanted := range map[string]int{"old": 1, "new": 0} {
		results, _, err := disk.SearchAt(ctx, term, 5, nil, search.MatchOptions{}, false, search.Budget{}, now)
		if err != nil || len(results) != wanted {
			t.Fatalf("%s: %v, %v", term, results, err)
		}
	}
}

func TestTarpDiskSearchCaptureUsesCommittedChangesAndAdmittedKeys(t *testing.T) {
	ctx := t.Context()
	runtime, executor := openTarpTestRuntime(t, t.TempDir(), 16)
	runtime.tarp.trackSearch = true
	put := func(key, value string) {
		t.Helper()
		_, err := executor.PutVertex(ctx, &pb.PutVertexRequest{
			Vertex: &pb.Vertex{Key: key, Value: &pb.Vertex_Bytes{Bytes: []byte(value)}},
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	put("docs:allowed", "old")
	put("docs:denied", "hidden")
	open, err := runtime.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = open.Close() })
	project := func(_ string, v *pb.Vertex) search.Document { return search.Text(string(v.GetBytes())) }
	source, err := captureTarpDiskSearchInput(ctx, open, "docs", "text/v1", time.Now(), project)
	if err != nil {
		t.Fatal(err)
	}
	index, err := tarpstorage.OpenSearch(context.Background(), t.TempDir(), tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = index.Close() })
	analyzer := search.NewScriptAwareAnalyzer()
	if err := source.build(ctx, index, 1, analyzer); err != nil {
		t.Fatal(err)
	}
	if err := selectTarpSearchBase(ctx, runtime.GraphStore(), index, tarpSearchBaseRef{ID: 1, Source: source.source}, analyzer, nil, 1<<20, 32); err != nil {
		t.Fatal(err)
	}
	selected, err := runtime.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = selected.Close() })
	base, err := openSelectedTarpSearchBase(ctx, selected, index, analyzer, nil)
	if err != nil {
		t.Fatal(err)
	}
	runtime.tarp.diskSearch = &tarpDiskSearchReader{project: project, maxChangeBytes: 1 << 20, maxChangeKeys: 32}
	runtime.tarp.diskSearch.base.Store(base)
	put("docs:allowed", "replacement")
	put("docs:denied", "replacement")
	admitted, err := graphcache.NewQueryView([]graphcache.KeyRange{{Lower: "docs:allowed", Upper: "docs:allowed\x00"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx = graphcache.WithQueryView(ctx, admitted)
	reader := searchReader{service: executor}
	spec := query.Spec{Limit: 4, Prefix: "docs:", Query: "replacement", FullVertex: true}
	got, err := reader.Capture(ctx, spec)
	if err != nil || got.BackendError != nil || len(got.Hits) != 1 ||
		got.Hits[0].GetKey() != "docs:allowed" || string(got.Hits[0].GetVertex().GetBytes()) != "replacement" {
		t.Fatalf("capture did not read the same committed, permitted postimage: %+v, %v", got, err)
	}
	got.Hits[0].GetVertex().GetBytes()[0] = 0
	got, err = reader.Capture(ctx, spec)
	if err != nil || got.BackendError != nil || len(got.Hits) != 1 || string(got.Hits[0].GetVertex().GetBytes()) != "replacement" {
		t.Fatalf("changing a previous hit changed a newly hydrated Vertex: %+v, %v", got, err)
	}
	spec.Query = "old"
	got, err = reader.Capture(ctx, spec)
	if err != nil || got.BackendError != nil || len(got.Hits) != 0 {
		t.Fatalf("stale search result: %+v, %v", got, err)
	}
	published, retry, err := runtime.tarp.diskSearch.advance(ctx, runtime.GraphStore(), index, 1, analyzer, nil, search.Budget{})
	if err != nil || retry != nil {
		t.Fatalf("advance retry=%+v err=%v", retry, err)
	}
	if err := runtime.tarp.diskSearch.reclaimChanges(ctx, runtime.GraphStore(), published); err != nil {
		t.Fatal(err)
	}
	advanced, err := runtime.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = advanced.Close() }()
	ref, err := readTarpSearchBaseRef(ctx, advanced)
	if err != nil {
		t.Fatal(err)
	}
	durable, err := readTarpSearchCut(ctx, advanced.Snapshot, advanced.Generation)
	if err != nil || ref.Source.Sequence != durable.last || durable.first != durable.last+1 {
		t.Fatalf("wrong durable search base/change boundary: %v %v %v", ref, durable, err)
	}
	reopened, err := openSelectedTarpSearchBase(ctx, advanced, index, analyzer, nil)
	if err != nil {
		t.Fatal(err)
	}
	runtime.tarp.diskSearch.base.Store(reopened)
	spec.Query = "replacement"
	got, err = reader.Capture(ctx, spec)
	if err != nil || got.BackendError != nil || len(got.Hits) != 1 || got.Hits[0].GetKey() != "docs:allowed" {
		t.Fatalf("materialized search result diverged after retiring deltas: %+v, %v", got, err)
	}

	// Replacing the authoritative graph with a peer cut does not carry
	// forward the receiver's old Search epoch.
	finish, err := executor.BeginSnapshotInstallChecked(ctx, func() error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	peer := hlc.NodeID{2}
	stamp := hlc.Timestamp{NodeID: peer, WallNs: time.Now().UnixNano()}
	runtime.graph.PutVertexWithExpirationHLC("docs:peer", &pb.Vertex{Key: "docs:peer"}, time.Time{}, stamp)
	if err := executor.ApplySnapshotWatermarks(map[string]uint64{"02000000000000000000000000000000": 1}, stamp); err != nil {
		_ = finish(false)
		t.Fatal(err)
	}
	if err := finish(true); err != nil {
		t.Fatal(err)
	}
	got, err = reader.Capture(ctx, spec)
	if err != nil || !errors.Is(got.BackendError, search.ErrIndexIncomplete) || len(got.Hits) != 0 {
		t.Fatalf("replaced graph served an old Search epoch: %+v, %v", got, err)
	}
	gotPeer, err := executor.GetVertex(t.Context(), &pb.GetVertexRequest{Key: "docs:peer"})
	if err != nil || gotPeer.GetVertex().GetKey() != "docs:peer" {
		t.Fatalf("derived failure affected authoritative graph readiness: %+v, %v", gotPeer, err)
	}

}

func TestTarpDiskSearchFencesClockRollbackAfterPhysicalVertexExpiry(t *testing.T) {
	ctx := t.Context()
	now := time.Unix(1_800_000_000, 0)
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	rows, err := diskRows()
	if err != nil {
		t.Fatal(err)
	}
	deadline := now.Add(time.Minute)
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, writer graphstore.Writer) error {
		return rows.PutVertex(writer, gen, "ttl", graphstore.Vertex[*pb.Vertex]{
			Value: &pb.Vertex{Key: "ttl", Expiration: timestamppb.New(deadline)}, Expiration: deadline,
		})
	}); err != nil {
		t.Fatal(err)
	}
	if err := rows.ReclaimExpired(ctx, db, deadline.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	view, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = view.Close() }()
	if err := checkTarpSearchTime(ctx, view.Snapshot, view.Generation, now); !errors.Is(err, search.ErrIndexIncomplete) {
		t.Fatalf("rollback could resurrect reclaimed postings: %v", err)
	}
	if err := checkTarpSearchTime(ctx, view.Snapshot, view.Generation, deadline); err != nil {
		t.Fatalf("equal expiry cutoff is already outside the live corpus: %v", err)
	}
}

func TestTarpDiskSearchRanksOnceOnCommittedGraphPin(t *testing.T) {
	for _, tc := range []struct {
		name    string
		code    connect.Code
		receipt bool
	}{
		{name: "writes progress"},
		{name: "repaired publication fault", code: connect.CodeFailedPrecondition},
		{name: "storage fault", code: connect.CodeDataLoss},
		{name: "receipt writes progress", receipt: true},
		{name: "receipt commit fault", code: connect.CodeFailedPrecondition, receipt: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			var runtime *ServingRuntime
			var executor *Executor
			if tc.receipt {
				runtime, executor = openTarpReceiptTestRuntime(t, t.TempDir(), durableRuntimeTestConfig(""), true)
			} else {
				runtime, executor = openTarpTestRuntime(t, t.TempDir(), 16)
			}
			executor.WithSearchLimits(SearchLimits{Enabled: true})
			vertex := func(key, value string) *pb.Vertex {
				return &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: value}}
			}
			request := func(value string, seed byte) *pb.PutVerticesRequest {
				req := &pb.PutVerticesRequest{Vertices: []*pb.Vertex{vertex("doc:hit", value)}}
				if tc.receipt {
					req.ReceiptContext = publicReceiptContext(t, runtime, seed, 1)
				}
				return req
			}
			if _, err := executor.PutVertices(ctx, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{
				vertex("doc:hit", "original"), vertex("edge:tail", "tail"), vertex("edge:head", "head"),
			}}); err != nil {
				t.Fatal(err)
			}
			derived, err := tarpstorage.OpenSearch(context.Background(), t.TempDir(), tarp.Options{})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = derived.Close() }()
			var pause atomic.Bool
			ranking := make(chan struct{})
			resume := make(chan struct{})
			entered := sync.OnceFunc(func() { close(ranking) })
			release := sync.OnceFunc(func() { close(resume) })
			if _, err := runtime.tarp.openDiskSearch(ctx, derived, tarpSearchStartup{
				corpus: "docs", fingerprint: "pinned/v1",
				project: func(key string, v *pb.Vertex) search.Document {
					if pause.Load() && key == "doc:hit" {
						entered()
						<-resume
					}
					return search.Text(v.GetString_())
				},
				analyzer:       search.NewAnalyzer(nil, search.WhitespaceTokenizer{}, nil),
				maxChangeBytes: 1 << 20, maxChangeKeys: 32,
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := executor.PutVertices(ctx, request("needle before", 1)); err != nil {
				t.Fatal(err)
			}
			putAfter := request("needle after", 2)
			pause.Store(true)
			type searchResult struct {
				response *pb.SearchVerticesResponse
				err      error
			}
			searchDone := make(chan searchResult, 1)
			searchFinished := make(chan struct{})
			defer func() {
				release()
				<-searchFinished
			}()
			var settled []uint64
			searchCtx := requestbudget.WithResponseWorkspace(ctx, nil, requestbudget.ResponseWorkspace{
				Reserve: func(uint64) error { return nil },
				Finish: func(bytes uint64) error {
					settled = append(settled, bytes)
					return nil
				},
			})
			go func() {
				defer close(searchFinished)
				response, err := executor.SearchVertices(searchCtx, &pb.SearchVerticesRequest{
					Query: "needle", Limit: 4, Projection: pb.SearchProjection_SEARCH_PROJECTION_FULL_VERTEX,
				})
				searchDone <- searchResult{response, err}
			}()
			select {
			case <-ranking:
			case <-ctx.Done():
				t.Fatal("Search did not rank the pinned overlay")
			}
			if executor.snapshotReadCutMu.TryLock() {
				executor.snapshotReadCutMu.Unlock()
				t.Fatal("ranking released the Snapshot read latch")
			}
			concurrent := make(chan error, 1)
			concurrentFinished := make(chan struct{})
			defer func() {
				release()
				<-concurrentFinished
			}()
			go func() {
				defer close(concurrentFinished)
				switch tc.code {
				case connect.CodeFailedPrecondition:
					executor.replicationCutMu.Lock()
					if tc.receipt {
						executor.markReceiptCommitFaultLocked()
					} else {
						pending := &pendingMutation{}
						executor.markPublicationFault(pending)
						executor.clearPublicationFault(pending)
					}
					executor.replicationCutMu.Unlock()
				case connect.CodeDataLoss:
					fault := tarp.ErrCorrupt
					runtime.tarp.replayReadFault.Store(&fault)
				default:
					add, err := executor.AddEdges(ctx, &pb.AddEdgesRequest{
						Edges: []*pb.Edge{{Tail: "edge:tail", Head: "edge:head", Weight: 3}},
					})
					if err != nil {
						concurrent <- err
						return
					}
					weights := add.GetEffectiveWeights()
					if add.GetWritten() != 1 || len(weights) != 1 || weights[0] != 3 {
						concurrent <- errors.New("unexpected AddEdges postimage")
						return
					}
					_, err = executor.PutVertices(ctx, putAfter)
					concurrent <- err
					return
				}
				concurrent <- nil
			}()
			select {
			case err := <-concurrent:
				if err != nil {
					t.Fatalf("write while Search was ranking: %v", err)
				}
			case <-ctx.Done():
				t.Fatal("Search ranking held the Graph publication gate")
			}
			release()
			select {
			case got := <-searchDone:
				if tc.code != 0 {
					if got.response != nil || connect.CodeOf(got.err) != tc.code || len(settled) != 1 || settled[0] != 0 {
						t.Fatalf("fault overlapping rank = %v, %v, settled %v, want %v and no retained bytes", got.response, got.err, settled, tc.code)
					}
					return
				}
				hits := got.response.GetHits()
				if got.err != nil || len(hits) != 1 || hits[0].GetVertex().GetString_() != "needle before" || len(settled) != 1 || settled[0] == 0 {
					t.Fatalf("pinned Search result = %v, %v", got.response, got.err)
				}
			case <-ctx.Done():
				t.Fatal("Search did not finish after releasing ranking")
			}
			latest, err := executor.SearchVertices(ctx, &pb.SearchVerticesRequest{
				Query: "needle", Limit: 4, Projection: pb.SearchProjection_SEARCH_PROJECTION_FULL_VERTEX,
			})
			if hits := latest.GetHits(); err != nil || len(hits) != 1 || hits[0].GetVertex().GetString_() != "needle after" {
				t.Fatalf("next Search did not capture the selected postimage: %v, %v", latest, err)
			}
		})
	}
}

func TestTarpDiskSearchWorkspaceSettlesFirstPageAndKeepsOldCursor(t *testing.T) {
	ctx := t.Context()
	runtime, executor := openTarpTestRuntime(t, t.TempDir(), 16)
	executor.WithSearchLimits(SearchLimits{Enabled: true, PositionsEnabled: true})
	text := strings.Repeat("alpha beta ", 2050)
	if _, err := executor.PutVertices(ctx, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{
		{Key: "doc:a", Value: &pb.Vertex_String_{String_: text}},
		{Key: "doc:b", Value: &pb.Vertex_String_{String_: text}},
	}}); err != nil {
		t.Fatal(err)
	}
	derived, err := tarpstorage.OpenSearch(context.Background(), t.TempDir(), tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = derived.Close() })
	if _, err := runtime.tarp.openDiskSearch(ctx, derived, tarpSearchStartup{
		corpus: "docs", fingerprint: "position-work/v1",
		project:  func(_ string, v *pb.Vertex) search.Document { return search.Text(v.GetString_()) },
		analyzer: search.NewScriptAwareAnalyzer(), options: []search.IndexOption{search.WithPositions()},
		maxChangeBytes: 1 << 20, maxChangeKeys: 32,
	}); err != nil {
		t.Fatal(err)
	}
	projection := pb.SearchProjection_SEARCH_PROJECTION_FULL_VERTEX
	request := &pb.SearchVerticesRequest{Query: "alpha beta", Options: &pb.SearchOptions{Phrase: true}, Limit: 1, Projection: projection}
	for _, test := range []struct {
		name  string
		code  connect.Code
		limit uint64
	}{
		{"AnalysisRefused", connect.CodeResourceExhausted, 1},
		{"PositionRefused", connect.CodeResourceExhausted, 150 << 10},
		{"PositionCanceled", connect.CodeCanceled, 150 << 10},
		{"ExactRetryAndOldCursor", 0, 150 << 10},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			var inUse bool
			var reserves, finishes, pageClones int
			var peak, settled uint64
			requestCtx := requestbudget.WithResponseWorkspace(ctx, func(uint64) error {
				if inUse {
					t.Fatal("fresh ranking used an independent output reservation")
				}
				pageClones++
				return nil
			}, requestbudget.ResponseWorkspace{
				Reserve: func(bytes uint64) error {
					inUse = true
					reserves++
					peak = max(peak, bytes)
					if bytes > test.limit {
						switch test.code {
						case connect.CodeResourceExhausted:
							return connect.NewError(test.code, errors.New("shared search capacity"))
						case connect.CodeCanceled:
							cancel()
							return ctx.Err()
						}
					}
					return nil
				},
				Finish: func(retained uint64) error {
					if !inUse {
						t.Fatal("settled a workspace without an owner")
					}
					settled = retained
					inUse = false
					finishes++
					return nil
				},
			})
			response, err := executor.SearchVertices(requestCtx, request)
			if (test.limit == 1 && reserves != 1) || (test.limit > 1 && reserves < 3) || finishes != 1 || inUse {
				t.Fatalf("position workspace reserves=%d finishes=%d", reserves, finishes)
			}
			if !runtime.tarp.diskSearch.mu.TryLock() {
				t.Fatal("ranking leaked its selected disk reader")
			}
			runtime.tarp.diskSearch.mu.Unlock()
			if test.code != 0 {
				if response != nil || connect.CodeOf(err) != test.code || pageClones != 0 || settled != 0 {
					t.Fatalf("ranking refusal projected results: %v, %v, page clone calls %d", response, err, pageClones)
				}
				return
			}
			if err != nil || settled <= uint64(len(text)) || settled >= peak || pageClones != 0 || len(response.GetHits()) != 1 || response.GetHits()[0].GetKey() != "doc:a" ||
				response.GetHits()[0].GetVertex().GetString_() != text || len(response.GetNextCursor()) == 0 {
				t.Fatalf("admitted phrase rank lost its first page: %v", err)
			}

			if _, err := executor.PutVertex(ctx, &pb.PutVertexRequest{
				Vertex: &pb.Vertex{Key: "doc:b", Value: &pb.Vertex_String_{String_: "replacement"}},
			}); err != nil {
				t.Fatal(err)
			}
			reservesBefore, finishesBefore := reserves, finishes
			request.Cursor = response.GetNextCursor()
			response, err = executor.SearchVertices(requestCtx, request)
			if err != nil || len(response.GetHits()) != 1 || response.GetHits()[0].GetKey() != "doc:b" ||
				response.GetHits()[0].GetVertex().GetString_() != text || len(response.GetNextCursor()) != 0 ||
				reserves != reservesBefore || finishes != finishesBefore || pageClones == 0 {
				t.Fatalf("old cursor reranked or changed its retained result: %v", err)
			}
		})
	}
}

func TestTarpDiskSearchCheckpointWorkspaceKeepsVerifiedSuffix(t *testing.T) {
	ctx := t.Context()
	runtime, executor := openTarpTestRuntime(t, t.TempDir(), 16)
	executor.WithSearchLimits(SearchLimits{Enabled: true})
	const key = "doc:changed"
	put := func(value string) {
		t.Helper()
		if _, err := executor.PutVertex(ctx, &pb.PutVertexRequest{
			Vertex: &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: value}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	put("original")
	derived, err := tarpstorage.OpenSearch(context.Background(), t.TempDir(), tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = derived.Close() })
	if _, err := runtime.tarp.openDiskSearch(ctx, derived, tarpSearchStartup{
		corpus: "docs", fingerprint: "checkpoint-work/v1",
		project:        func(_ string, v *pb.Vertex) search.Document { return search.Text(v.GetString_()) },
		analyzer:       search.NewScriptAwareAnalyzer(),
		maxChangeBytes: 1 << 20, maxChangeKeys: 32,
	}); err != nil {
		t.Fatal(err)
	}
	// The same key in successive accepted publications must be ranked by
	// its latest postimage, using one retained checkpoint membership.
	put("intermediate")
	put("selected")
	// One unique changed key: the membership shell, entry and key text.
	// The checkpoint would fit by itself but must also cover live query tokens.
	const checkpointOnly = 512 + 128 + uint64(len(key))
	track := func(allow bool) (*pb.SearchVerticesResponse, []uint64, error) {
		t.Helper()
		var quotes []uint64
		var finishes int
		var settled uint64
		ctx := requestbudget.WithResponseWorkspace(ctx, func(uint64) error { return nil }, requestbudget.ResponseWorkspace{
			Reserve: func(bytes uint64) error {
				quotes = append(quotes, bytes)
				if !allow && bytes > checkpointOnly {
					return connect.NewError(connect.CodeResourceExhausted, errors.New("shared search capacity"))
				}
				return nil
			},
			Finish: func(retained uint64) error {
				settled = retained
				finishes++
				return nil
			},
		})
		out, err := executor.SearchVertices(ctx, &pb.SearchVerticesRequest{Query: "selected", Limit: 1})
		if err == nil && settled == 0 || err != nil && settled != 0 {
			t.Fatalf("checkpoint settled %d bytes for outcome %v", settled, err)
		}
		if finishes != 1 || !runtime.tarp.diskSearch.mu.TryLock() {
			t.Fatal("Search did not return its workspace and disk reader")
		}
		runtime.tarp.diskSearch.mu.Unlock()
		return out, quotes, err
	}
	out, refusalQuotes, err := track(false)
	if out != nil || connect.CodeOf(err) != connect.CodeResourceExhausted || len(refusalQuotes) < 2 {
		t.Fatalf("verified refused checkpoint returned %v, %v, with quotes %v", out, err, refusalQuotes)
	}
	last := len(refusalQuotes) - 1
	if liveQuery := refusalQuotes[last-1]; liveQuery == 0 || refusalQuotes[last] != checkpointOnly+liveQuery {
		t.Fatalf("checkpoint did not compose with the live query, quotes %v", refusalQuotes)
	}
	out, quotes, err := track(true)
	if err != nil || len(out.GetHits()) != 1 || out.GetHits()[0].GetKey() != key {
		t.Fatalf("admitted checkpoint lost the latest postimage: %v, %v", out, err)
	}
	// The small old-document reads can quote first; the first quote
	// reaching the overlay map allowance must still include the checkpoint.
	overlay := slices.IndexFunc(quotes, func(n uint64) bool { return n >= 2048 })
	if len(quotes) <= last+1 || !slices.Equal(quotes[:last+1], refusalQuotes) ||
		overlay <= last || quotes[overlay] <= quotes[last]+2048 {
		t.Fatalf("overlay growth did not join the single deduplicated checkpoint charge: %v", quotes)
	}

	if err := runtime.GraphStore().Update(func(gen uint64, snap *tarp.Snapshot, batch *tarp.WriteBatch) error {
		cut, err := readTarpSearchCut(ctx, snap, gen)
		if err != nil {
			return err
		}
		key := tarpSearchChangeKey(gen, cut.last, 1)
		chunk, err := snap.GetContext(ctx, key)
		if err != nil {
			return err
		}
		// Keep the later chunk's framing and usage valid; only the chained
		// digest can distinguish these bytes from the accepted suffix.
		chunk[len(chunk)-1] ^= 1
		batch.Put(key, chunk)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	out, quotes, err = track(false)
	if out != nil || connect.CodeOf(err) != connect.CodeFailedPrecondition || !slices.Equal(quotes, refusalQuotes) {
		t.Fatalf("pressure masked the later broken checkpoint proof: %v, %v, quotes %v", out, err, quotes)
	}
}

func TestTarpDiskSearchChangedPreparationSharesCheckpointWorkspace(t *testing.T) {
	ctx := t.Context()
	runtime, executor := openTarpTestRuntime(t, t.TempDir(), 16)
	executor.WithSearchLimits(SearchLimits{Enabled: true, PositionsEnabled: true})
	derived, err := tarpstorage.OpenSearch(context.Background(), t.TempDir(), tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = derived.Close() })
	var observeProjection func()
	if _, err := runtime.tarp.openDiskSearch(ctx, derived, tarpSearchStartup{
		corpus: "docs", fingerprint: "changed-preparation/v1",
		project: func(_ string, v *pb.Vertex) search.Document {
			observeProjection()
			return search.Text(v.GetString_())
		},
		analyzer: search.NewScriptAwareAnalyzer(), options: []search.IndexOption{search.WithPositions()},
		maxChangeBytes: 1 << 20, maxChangeKeys: 32,
	}); err != nil {
		t.Fatal(err)
	}
	const key = "doc:changed"
	text := "alpha beta" + strings.Repeat(".", 96<<10)
	if _, err := executor.PutVertex(ctx, &pb.PutVertexRequest{
		Vertex: &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: text}},
	}); err != nil {
		t.Fatal(err)
	}
	reader := runtime.tarp.diskSearch
	base := reader.base.Load()
	const checkpoint = 512 + 128 + uint64(len(key))
	run := func(limit uint64) (*pb.SearchVerticesResponse, []uint64, int, error) {
		t.Helper()
		var quotes []uint64
		projectedAt := -1
		observeProjection = func() { projectedAt = len(quotes) }
		var finishes int
		var settled uint64
		searchCtx := requestbudget.WithResponseWorkspace(ctx, nil, requestbudget.ResponseWorkspace{
			Reserve: func(bytes uint64) error {
				quotes = append(quotes, bytes)
				if bytes > limit {
					return connect.NewError(connect.CodeResourceExhausted, errors.New("shared search capacity"))
				}
				return nil
			},
			Finish: func(retained uint64) error {
				finishes++
				settled = retained
				return nil
			},
		})
		out, err := executor.SearchVertices(searchCtx, &pb.SearchVerticesRequest{
			Query: "alpha beta", Options: &pb.SearchOptions{Phrase: true}, Limit: 1,
			Projection: pb.SearchProjection_SEARCH_PROJECTION_KEY_SCORE,
		})
		if finishes != 1 || (settled != 0) != (err == nil) || reader.base.Load() != base || reader.badBase.Load() != nil ||
			!reader.mu.TryLock() {
			t.Fatalf("preparation did not settle on the same readable base: finishes=%d settled=%d error=%v", finishes, settled, err)
		}
		reader.mu.Unlock()
		return out, quotes, projectedAt, err
	}
	out, refused, projectedAt, err := run(uint64(len(text)) + checkpoint)
	if out != nil || connect.CodeOf(err) != connect.CodeResourceExhausted || projectedAt >= 0 {
		t.Fatalf("unadmitted Graph postimage reached projection: %v, %v (quotes %v)", out, err, refused)
	}
	out, quotes, projectedAt, err := run(1 << 20)
	if err != nil || len(out.GetHits()) != 1 || out.GetHits()[0].GetKey() != key ||
		projectedAt < len(refused) || !slices.Equal(quotes[:len(refused)], refused) ||
		projectedAt >= len(quotes) || quotes[len(quotes)-1] >= uint64(len(text)) {
		t.Fatalf("admitted analysis did not release its scratch and return the phrase hit: %v, %v (quotes %v)", out, err, quotes)
	}
	const analysisLimit = 600 << 10
	at := slices.IndexFunc(quotes, func(bytes uint64) bool { return bytes > analysisLimit })
	out, limited, projected, err := run(analysisLimit)
	if at <= projectedAt || projected != projectedAt || out != nil || connect.CodeOf(err) != connect.CodeResourceExhausted ||
		!slices.Equal(limited, quotes[:at+1]) {
		t.Fatalf("the postimage fit but its analysis escaped the shared workspace: %v, %v (quotes %v)", out, err, limited)
	}
}
