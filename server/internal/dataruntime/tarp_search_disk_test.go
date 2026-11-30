package dataruntime

import (
	"context"
	"crypto/sha256"
	"errors"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/search"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/query"
	"github.com/anaregdesign/lantern/server/internal/replicationstatus"
	"github.com/anaregdesign/tarp"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type searchFallbackObserver struct {
	testPublicationObserver
	released chan struct{}
}

func (o *searchFallbackObserver) OnPublicationGate(category string, _, _, _ time.Duration) {
	if category == "read_fallback" {
		select {
		case o.released <- struct{}{}:
		default:
		}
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
			derived, err := tarp.Open(t.TempDir(), tarp.Options{})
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
			observer := &searchFallbackObserver{released: make(chan struct{}, 1)}
			executor.WithHotPathMetrics(observer)
			waiting := publicationReadWaitBarrier(executor, "read_fallback")
			publishing, release := make(chan struct{}), make(chan struct{})
			releaseRefresh := sync.OnceFunc(func() { close(release) })
			defer releaseRefresh()
			published := make(chan error, 1)
			go func() {
				published <- runtime.tarp.diskSearch.publishBase(ctx, func() error {
					close(publishing)
					select {
					case <-release:
						return nil
					case <-ctx.Done():
						return ctx.Err()
					}
				})
			}()
			select {
			case <-publishing:
			case err := <-published:
				t.Fatalf("refresh stopped before publication: %v", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}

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
				t.Fatal("Search did not reach Graph read fallback")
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
			}
			var got result
			select {
			case got = <-searchDone:
			case <-ctx.Done():
				t.Fatal("Search did not complete with its own cancellation, deadline or recaptured cut")
			}
			releaseRefresh()
			if err := <-published; err != nil {
				t.Fatal(err)
			}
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
	index, err := tarp.Open(t.TempDir(), tarp.Options{})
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
	index, err := tarp.Open(t.TempDir(), tarp.Options{})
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
	spec := query.Spec{Limit: 4, Prefix: "docs:", Query: "replacement", Projection: pb.SearchProjection_SEARCH_PROJECTION_FULL_VERTEX}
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
	published, err := runtime.tarp.diskSearch.advance(ctx, runtime.GraphStore(), index, 1, analyzer, nil, search.Budget{})
	if err != nil {
		t.Fatal(err)
	}
	if err := reclaimTarpSearchChanges(ctx, runtime.GraphStore(), published); err != nil {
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
