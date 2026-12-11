package dataruntime

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/search"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/prototime"
	"github.com/anaregdesign/lantern/server/internal/query"
	"github.com/anaregdesign/lantern/server/replication"
	"github.com/anaregdesign/tarp"
)

func TestTarpSearchGracefulCloseFinishesOnlyCommittedAdvance(t *testing.T) {
	t.Run("before derived commit", func(t *testing.T) {
		checkTarpSearchGracefulClose(t, false)
	})
	t.Run("after derived commit", func(t *testing.T) {
		checkTarpSearchGracefulClose(t, true)
	})
}

// The selector's timer may still be waiting to deliver its deadline even
// though the originating refresh timer has already notified its caller.
type tarpSearchLateDeadlineContext struct {
	context.Context
	deadline time.Time
}

func (c tarpSearchLateDeadlineContext) Deadline() (time.Time, bool) {
	return c.deadline, true
}

func TestTarpSearchAdvanceDeadlineAfterDerivedCommit(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	dir := t.TempDir()
	cfg := durableRuntimeTestConfig("")
	runtime, executor := openTarpReceiptTestRuntime(t, filepath.Join(dir, "graph"), cfg, true)
	derived, err := tarpstorage.OpenSearch(ctx, filepath.Join(dir, "search"), searchStorageOptions(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := derived.Close(); err != nil {
			t.Error(err)
		}
	})
	request := func(seed byte, key, word string) *pb.PutVerticesRequest {
		return &pb.PutVerticesRequest{
			Vertices:       []*pb.Vertex{{Key: key, Value: &pb.Vertex_String_{String_: word}}},
			ReceiptContext: publicReceiptContext(t, runtime, seed, 1),
		}
	}
	put := func(req *pb.PutVerticesRequest) {
		t.Helper()
		if _, err := executor.PutVertices(ctx, req); err != nil {
			t.Fatal(err)
		}
	}
	wait := func(done <-chan struct{}, step string) {
		t.Helper()
		select {
		case <-done:
		case <-ctx.Done():
			t.Fatalf("%s: %v", step, ctx.Err())
		}
	}
	const existing, changed = "docs:alpha", "docs:omega"
	projecting, projectionGate := make(chan struct{}), make(chan struct{})
	signalProjection := sync.OnceFunc(func() { close(projecting) })
	releaseProjection := sync.OnceFunc(func() { close(projectionGate) })
	defer releaseProjection()
	var existingProjections atomic.Int64
	config := tarpSearchStartup{
		corpus: "vertices", fingerprint: "deadline/v1", analyzer: search.NewScriptAwareAnalyzer(),
		scorer: search.DefaultLexicalScorer(), maxChangeBytes: 8 << 20, maxChangeKeys: 4096,
		project: func(key string, v *pb.Vertex) search.Document {
			if key == existing {
				existingProjections.Add(1)
			}
			if key == changed {
				signalProjection()
				<-projectionGate
			}
			return search.Text(v.GetString_())
		},
	}
	put(request(0x21, existing, "original"))
	id, err := runtime.tarp.openDiskSearch(ctx, derived, config)
	if err != nil {
		t.Fatal(err)
	}
	reader := runtime.tarp.diskSearch
	oldIndex := reader.base.Load()
	old := tarpSearchBaseRef{ID: id, Source: oldIndex.Source()}
	oldDerived, err := oldIndex.PinAdmission(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := oldDerived.Close(); err != nil {
			t.Error(err)
		}
	}()
	put(request(0x31, changed, "addedword"))
	oldGraph, err := runtime.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := oldGraph.Close(); err != nil {
			t.Error(err)
		}
	}()
	runtime.tarp.diskAdmission = true
	existingProjections.Store(0)
	worker := tarpSearchRefresh{relay: runtime.tarp, config: config, active: id}
	worker.derived.Store(derived)
	sample := func() tarpSearchBaseRef {
		t.Helper()
		view, err := runtime.GraphStore().Read()
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := view.Close(); err != nil {
				t.Error(err)
			}
		}()
		ref, err := readTarpSearchBaseRef(ctx, view)
		if err != nil {
			t.Fatal(err)
		}
		return ref
	}
	attempt, cancelAttempt := context.WithTimeout(ctx, 2*time.Second)
	defer cancelAttempt()
	refreshDone := make(chan error, 1)
	go func() { refreshDone <- worker.refreshWithin(attempt, ctx) }()
	wait(projecting, "incremental refresh pinned its Graph cut")
	if pins := runtime.GraphStore().StorageObservation().GraphReadViews; pins != 2 {
		t.Fatalf("incremental projection should keep its source and admitted old view, got %d Graph pins", pins)
	}
	writerEntered, writerGate := make(chan struct{}), make(chan struct{})
	releaseWriter := sync.OnceFunc(func() { close(writerGate) })
	defer releaseWriter()
	writerDone := make(chan error, 1)
	go func() {
		writerDone <- runtime.GraphStore().Update(func(uint64, *tarp.Snapshot, *tarp.WriteBatch) error {
			close(writerEntered)
			<-writerGate
			return nil
		})
	}()
	wait(writerEntered, "Graph selector writer blocked")
	releaseProjection()
	awaitSearchRefresh(t, func() bool {
		_, err := search.OpenDiskIndex(ctx, derived, id, old.Source, config.analyzer, config.scorer)
		if err == nil {
			return false
		}
		if !errors.Is(err, search.ErrDiskIndex) || !strings.Contains(err.Error(), "incompatible commit footer") {
			t.Fatalf("checking committed same-ID footer: %v", err)
		}
		return runtime.GraphStore().StorageObservation().GraphReadViews == 1
	})
	if got := sample(); got != old || attempt.Err() != nil {
		t.Fatalf("wanted old Graph selector and committed newer footer before deadline: selector=%+v, deadline=%v", got, attempt.Err())
	}
	wait(attempt.Done(), "real refresh deadline")
	releaseWriter()
	if err := <-writerDone; err != nil {
		t.Fatal(err)
	}
	if err := <-refreshDone; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("refresh after committed footer = %v, expected deadline", err)
	}
	if got := sample(); got != old || existingProjections.Load() != 0 {
		t.Fatalf("first refresh unexpectedly changed selector or rebuilt the corpus: %+v, existing=%d", got, existingProjections.Load())
	}
	retry := worker.advanceRetry
	if retry == nil || retry.before != old || retry.lineage != oldGraph.Lineage() ||
		retry.after.ID != old.ID || retry.after.Source.Sequence != old.Source.Sequence+1 {
		t.Fatalf("lost the exact committed advance: %+v", retry)
	}

	proposed := request(0x41, "docs:rejected", "retryword")
	resp, err := executor.PutVertices(ctx, proposed)
	if resp != nil || connect.CodeOf(err) != connect.CodeFailedPrecondition ||
		searchErrorDetail(t, err).GetReason() != pb.SearchErrorReason_SEARCH_INDEX_INCOMPLETE {
		t.Fatalf("receipt admission with superseded selected footer = %v, %v", resp, err)
	}
	status, err := executor.GetReceiptStatuses(ctx, &pb.GetReceiptStatusesRequest{OperationIds: proposed.ReceiptContext.OperationIds})
	if err != nil || len(status.GetStatuses()) != 1 || status.GetStatuses()[0].GetReceipt() != nil ||
		executor.LocalSeq(cfg.NodeID) != 2 || executor.receiptCommitFaulted || sample() != old {
		t.Fatalf("refused receipt escaped rollback: %v, %v", status, err)
	}
	if reader.badBase.Load() != nil || existingProjections.Load() != 0 {
		t.Fatal("admission, rather than the next refresh, changed rebuild state")
	}

	deadline, _ := attempt.Deadline()
	late := tarpSearchLateDeadlineContext{Context: ctx, deadline: deadline}
	if late.Err() != nil {
		t.Fatal("fixture must keep deadline notification pending")
	}
	if err := worker.refreshWithin(late, ctx); !errors.Is(err, context.DeadlineExceeded) ||
		sample() != old || worker.advanceRetry != retry || reader.base.Load() != oldIndex {
		t.Fatalf("elapsed but unnotified deadline changed the pending selector: %v", err)
	}

	if err := worker.refreshWithin(ctx, ctx); err != nil {
		t.Fatal(err)
	}
	got := sample()
	if got.ID != retry.after.ID || !sameTarpDiskSource(got.Source, retry.after.Source) ||
		worker.advanceRetry != nil || reader.base.Load() != retry.index || existingProjections.Load() != 0 {
		t.Fatalf("retry did not reuse the exact committed footer: selector=%+v, existing=%d", got, existingProjections.Load())
	}
	oldRef, err := readTarpSearchBaseRef(ctx, oldGraph)
	if err != nil || oldRef != old {
		t.Fatalf("pinned Graph selector changed after retry: %+v, %v", oldRef, err)
	}
	if _, err := oldGraph.Snapshot.GetContext(ctx, tarpSearchChangeKey(oldGraph.Generation, retry.after.Source.Sequence, 0)); err != nil {
		t.Fatalf("pinned Graph lost reclaimed journal: %v", err)
	}
	if err := oldDerived.Validate(ctx, old.Source.Watermark, nil, nil, search.Budget{}); err != nil {
		t.Fatalf("old derived pin was invalidated: %v", err)
	}
	if _, err := search.OpenDiskIndex(ctx, derived, got.ID, got.Source, config.analyzer, config.scorer); err != nil {
		t.Fatalf("selected footer did not reopen: %v", err)
	}
	put(proposed)
	status, err = executor.GetReceiptStatuses(ctx, &pb.GetReceiptStatusesRequest{OperationIds: proposed.ReceiptContext.OperationIds})
	if err != nil || len(status.GetStatuses()) != 1 || status.GetStatuses()[0].GetReceipt() == nil ||
		executor.LocalSeq(cfg.NodeID) != 3 {
		t.Fatalf("original receipt retry did not commit once: %v, %v", status, err)
	}
}

func checkTarpSearchGracefulClose(t *testing.T, committed bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	dir := t.TempDir()
	graphDir, indexDir := filepath.Join(dir, "graph"), filepath.Join(dir, "search")
	runtime, executor := openTarpTestRuntime(t, graphDir, 16)
	defer runtime.Close()
	put := func(key, value string) {
		t.Helper()
		_, err := executor.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{
			Key: key, Value: &pb.Vertex_String_{String_: value},
		}})
		if err != nil {
			t.Fatal(err)
		}
	}
	gate := func() (chan struct{}, func()) {
		done := make(chan struct{})
		return done, sync.OnceFunc(func() { close(done) })
	}
	wait := func(done <-chan struct{}, step string) {
		t.Helper()
		select {
		case <-done:
		case <-ctx.Done():
			t.Fatalf("%s: %v", step, ctx.Err())
		}
	}
	const key = "docs:omega"
	enteredProjection, signalProjection := gate()
	projectionGate, releaseProjection := gate()
	defer releaseProjection()
	project := func(_ string, v *pb.Vertex) search.Document { return search.Text(v.GetString_()) }
	blockingProject := func(keyName string, v *pb.Vertex) search.Document {
		if keyName == key {
			signalProjection()
			<-projectionGate
		}
		return project(keyName, v)
	}
	put("docs:alpha", "original")
	derived, err := tarpstorage.OpenSearch(ctx, indexDir, searchStorageOptions(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = derived.Close() })
	limits := search.SearchAnalysisLimits{}
	config := tarpSearchStartup{
		corpus: "vertices", fingerprint: query.IndexFormatFingerprint(runtime.tarp.namespace, false, limits),
		project: blockingProject, analyzer: search.NewScriptAwareAnalyzer(), scorer: search.DefaultLexicalScorer(),
		options: []search.IndexOption{search.WithAnalysisLimits(limits)}, maxChangeBytes: 8 << 20, maxChangeKeys: 4096,
	}
	id, err := runtime.tarp.openDiskSearch(ctx, derived, config)
	if err != nil {
		t.Fatal(err)
	}
	old := runtime.tarp.diskSearch.base.Load()
	put(key, "addedword")
	runtime.startSearchWorker(derived, config, id, indexDir, searchStorageOptions(t), time.Millisecond, 12*time.Second)
	canceled, signalCanceled := gate()
	oldCancel := runtime.tarp.searchRefresh.cancel
	runtime.tarp.searchRefresh.cancel = func() {
		oldCancel()
		signalCanceled()
	}
	wait(enteredProjection, "worker captured Graph source")

	// Hold Graph's writer only after the worker pinned the source. In the
	// committed case the old footer becomes incompatible while this writer
	// still prevents selection. In the other case cancellation reaches the
	// worker before it can apply any derived rows.
	writerEntered, signalWriter := gate()
	writerGate, releaseWriter := gate()
	defer releaseWriter()
	writerDone := make(chan error, 1)
	if committed {
		go func() {
			writerDone <- runtime.GraphStore().Update(func(uint64, *tarp.Snapshot, *tarp.WriteBatch) error {
				signalWriter()
				<-writerGate
				return nil
			})
		}()
		wait(writerEntered, "Graph selector blocked")
		releaseProjection()
		awaitSearchRefresh(t, func() bool {
			_, err := search.OpenDiskIndex(ctx, derived, id, old.Source(), config.analyzer, config.scorer, config.options...)
			if err == nil {
				return false
			}
			if !errors.Is(err, search.ErrDiskIndex) || !strings.Contains(err.Error(), "incompatible commit footer") {
				t.Fatalf("check same-ID advance: %v", err)
			}
			return true
		})
	}
	closeResult := make(chan error, 1)
	go func() { closeResult <- runtime.Close() }()
	wait(canceled, "runtime canceled its Search worker")
	releaseProjection()
	releaseWriter()
	if committed {
		if err := <-writerDone; err != nil {
			t.Fatal(err)
		}
	}
	select {
	case err := <-closeResult:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	reopened, public := openTarpTestRuntime(t, graphDir, 16)
	public.WithSearchLimits(SearchLimits{Enabled: true})
	after, err := tarpstorage.OpenSearch(ctx, indexDir, searchStorageOptions(t))
	if err != nil {
		t.Fatal(err)
	}
	cut, err := reopened.GraphStore().Read()
	if err != nil {
		_ = after.Close()
		t.Fatal(err)
	}
	ref, refErr := readTarpSearchBaseRef(ctx, cut)
	_, derivedErr := openSelectedTarpSearchBase(ctx, cut, after, config.analyzer, config.scorer, config.options...)
	_ = cut.Close()
	if err := after.Close(); err != nil {
		t.Fatal(err)
	}
	wantSeq := old.Source().Sequence
	if committed {
		wantSeq++
	}
	if refErr != nil || ref.ID != id || ref.Source.Sequence != wantSeq || derivedErr != nil {
		t.Fatalf("reopened selector %v (%v) with derived error %v, expected base %d source sequence %d", ref, refErr, derivedErr, id, wantSeq)
	}
	if err := reopened.StartDiskSearch(ctx, indexDir, false, limits, project); err != nil {
		t.Fatal(err)
	}
	if base := reopened.tarp.diskSearch.base.Load(); base == nil || base.BaseID() != id {
		t.Fatal("lazy startup did not reopen the original same-ID base")
	}
	request := &pb.SearchVerticesRequest{
		Query: "addedword", Limit: 1, Projection: pb.SearchProjection_SEARCH_PROJECTION_FULL_VERTEX,
	}
	result, err := public.SearchVertices(ctx, request)
	if err != nil || len(result.GetHits()) != 1 ||
		result.GetHits()[0].GetKey() != key || result.GetHits()[0].GetVertex().GetString_() != "addedword" {
		t.Fatalf("Search did not recover the acknowledged Vertex immediately: %v/%v", result, err)
	}
}

func TestOwnedTarpSearchRefreshRebuildsAfterNativeGeneration(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	graphDir, indexDir := filepath.Join(dir, "graph"), filepath.Join(dir, "search")
	runtime, executor := openTarpTestRuntime(t, graphDir, 16)
	project := func(_ string, v *pb.Vertex) search.Document { return search.Text(v.GetString_()) }
	config := tarpSearchStartup{
		corpus: "test", fingerprint: "search/v1", project: project,
		analyzer:       search.NewAnalyzer(nil, search.WhitespaceTokenizer{}, nil),
		maxChangeBytes: 1 << 20, maxChangeKeys: 64,
	}
	derived, err := tarpstorage.OpenSearch(context.Background(), indexDir, tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := runtime.startOwnedDiskSearch(ctx, derived, config, 25*time.Millisecond, 4*time.Second); err != nil {
		_ = derived.Close()
		t.Fatal(err)
	}
	old := runtime.tarp.diskSearch.base.Load()
	if _, err := executor.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{
		Key: "docs:local", Value: &pb.Vertex_String_{String_: "local"},
	}}); err != nil {
		t.Fatal(err)
	}
	awaitSearchRefresh(t, func() bool {
		fresh := runtime.tarp.diskSearch.base.Load()
		return fresh != nil && fresh.BaseID() == old.BaseID() && fresh.Source().Sequence == old.Source().Sequence+1
	})
	beforeSnapshot := runtime.tarp.diskSearch.base.Load()
	finish, err := executor.BeginSnapshotInstallChecked(ctx, func() error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	peer := hlc.NodeID{2}
	stamp := hlc.Timestamp{NodeID: peer, WallNs: time.Now().UnixNano()}
	runtime.graph.PutVertexWithExpirationHLC("docs:peer", &pb.Vertex{
		Key: "docs:peer", Value: &pb.Vertex_String_{String_: "native"},
	}, time.Time{}, stamp)
	if err := executor.ApplySnapshotWatermarks(map[string]uint64{"02000000000000000000000000000000": 1}, stamp); err != nil {
		_ = finish(false)
		t.Fatal(err)
	}
	if err := finish(true); err != nil {
		t.Fatal(err)
	}
	awaitSearchRefresh(t, func() bool {
		fresh := runtime.tarp.diskSearch.base.Load()
		return fresh != nil && fresh.BaseID() != beforeSnapshot.BaseID() && fresh.Source().Epoch != beforeSnapshot.Source().Epoch
	})
	fresh := runtime.tarp.diskSearch.base.Load()
	awaitSearchRefresh(t, func() bool {
		_, err := search.OpenDiskIndex(ctx, derived, beforeSnapshot.BaseID(), beforeSnapshot.Source(), config.analyzer, nil)
		return errors.Is(err, search.ErrDiskIndex)
	})
	spec := query.Spec{Query: "native", Limit: 5, FullVertex: true}
	got, err := (searchReader{service: executor}).Capture(ctx, spec)
	if err != nil || got.BackendError != nil || len(got.Hits) != 1 || got.Hits[0].GetKey() != "docs:peer" ||
		got.Hits[0].GetVertex().GetString_() != "native" {
		t.Fatalf("rebuilt Search lost the authoritative native cut: %+v %v", got, err)
	}
	if err := runtime.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-runtime.tarp.searchRefresh.done:
	default:
		t.Fatal("Graph runtime closed before joining the Search worker")
	}
	// The derived Tarp LOCK was released by the runtime, not by the test.
	reopened, err := tarpstorage.OpenExistingSearch(ctx, indexDir, tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	runtime, executor = openTarpTestRuntime(t, graphDir, 16)
	id, err := runtime.tarp.openDiskSearch(ctx, reopened, config)
	if err != nil || id != fresh.BaseID() || !sameTarpDiskSource(runtime.tarp.diskSearch.base.Load().Source(), fresh.Source()) {
		t.Fatalf("restart did not reopen the selected new epoch: %d %v", id, err)
	}
	got, err = (searchReader{service: executor}).Capture(ctx, spec)
	if err != nil || got.BackendError != nil || len(got.Hits) != 1 || got.Hits[0].GetKey() != "docs:peer" {
		t.Fatalf("restart could not serve the native cut: %+v %v", got, err)
	}
	if err := runtime.Close(); err != nil {
		t.Fatal(err)
	}
	if err := reopened.Close(); err != nil {
		t.Fatal(err)
	}
	// An empty replacement sidecar models loss of derived files. Graph's
	// certified cut remains intact even though it names a missing base.
	runtime, executor = openTarpTestRuntime(t, graphDir, 16)
	replacement, err := tarpstorage.OpenSearch(context.Background(), filepath.Join(dir, "replacement-search"), tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := runtime.startOwnedDiskSearch(ctx, replacement, config, time.Hour, 4*time.Second); err != nil {
		_ = replacement.Close()
		t.Fatal(err)
	}
	restored := runtime.tarp.diskSearch.base.Load().Source()
	if restored.Epoch != fresh.Source().Epoch || restored.Sequence != fresh.Source().Sequence || restored.Digest != fresh.Source().Digest {
		t.Fatalf("lost-sidecar recovery detached Graph authority: %+v", restored)
	}
	got, err = (searchReader{service: executor}).Capture(ctx, spec)
	if err != nil || got.BackendError != nil || len(got.Hits) != 1 || got.Hits[0].GetKey() != "docs:peer" {
		t.Fatalf("replacement sidecar did not reconstruct Graph: %+v %v", got, err)
	}

}

func TestTarpSearchRebuildReleasesGraphPinBeforeSelectorAdmission(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	dir := t.TempDir()
	runtime, executor := openTarpTestRuntime(t, filepath.Join(dir, "graph"), 16)
	derived, err := tarpstorage.OpenSearch(ctx, filepath.Join(dir, "search"), searchStorageOptions(t))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = derived.Close() }()
	const key = "docs:prior"
	if _, err := executor.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{
		Key: key, Value: &pb.Vertex_String_{String_: "prior"},
	}}); err != nil {
		t.Fatal(err)
	}
	var rebuilding atomic.Bool
	buildStarted, allowBuild := make(chan struct{}), make(chan struct{})
	signalBuild := sync.OnceFunc(func() { close(buildStarted) })
	releaseBuild := sync.OnceFunc(func() { close(allowBuild) })
	defer releaseBuild()
	config := tarpSearchStartup{
		corpus: "vertices", fingerprint: "pin-lifetime/v1", maxChangeBytes: 1 << 20, maxChangeKeys: 64,
		analyzer: search.NewScriptAwareAnalyzer(), scorer: search.DefaultLexicalScorer(),
		project: func(_ string, value *pb.Vertex) search.Document {
			if rebuilding.Load() {
				signalBuild()
				<-allowBuild
			}
			return search.Text(value.GetString_())
		},
	}
	id, err := runtime.tarp.openDiskSearch(ctx, derived, config)
	if err != nil {
		t.Fatal(err)
	}
	db, reader := runtime.GraphStore(), runtime.tarp.diskSearch
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Close() }()
	admission, err := reader.holdAdmission(ctx)
	if err != nil {
		t.Fatal(err)
	}
	releaseAdmission := sync.OnceFunc(admission)
	defer releaseAdmission()
	worker := tarpSearchRefresh{relay: runtime.tarp, config: config, active: id}
	worker.derived.Store(derived)
	reader.badBase.Store(reader.base.Load())
	rebuilding.Store(true)
	done, stopped := make(chan error, 1), make(chan struct{})
	go func() {
		defer close(stopped)
		done <- worker.refreshWithin(ctx, ctx)
	}()
	defer func() {
		cancel()
		releaseBuild()
		releaseAdmission()
		<-stopped
	}()
	select {
	case <-buildStarted:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if got := db.StorageObservation().GraphReadViews; got != 2 {
		t.Fatalf("Search build and admitted reader should pin the source, got %d pins", got)
	}

	releaseBuild()
	awaitSearchRefresh(t, func() bool { return db.StorageObservation().GraphReadViews == 1 })
	select {
	case err := <-done:
		t.Fatalf("rebuild exited through occupied Search selector admission: %v", err)
	default:
	}

	finish, err := executor.BeginSnapshotInstallChecked(ctx, func() error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	peer := hlc.NodeID{2}
	stamp := hlc.Timestamp{NodeID: peer, WallNs: time.Now().UnixNano()}
	runtime.graph.PutVertexWithExpirationHLC("docs:peer", &pb.Vertex{
		Key: "docs:peer", Value: &pb.Vertex_String_{String_: "peer"},
	}, time.Time{}, stamp)
	if err := executor.ApplySnapshotWatermarks(map[string]uint64{"02000000000000000000000000000000": 1}, stamp); err != nil {
		_ = finish(false)
		t.Fatal(err)
	}
	if err := finish(true); err != nil {
		t.Fatal(err)
	}
	if got := db.StorageObservation(); got.GraphRetiredReadViews != 1 || got.GraphRetiredPinnedGenerations != 1 {
		t.Fatalf("only the admitted reader should keep the previous generation alive: %+v", got)
	}
	rows, err := diskRows()
	if err != nil {
		t.Fatal(err)
	}
	if vertex, ok, err := rows.GetVertex(old.Snapshot, old.Generation, key); err != nil || !ok || vertex.Value.GetString_() != "prior" {
		t.Fatalf("older admitted cut lost its row after selection: %+v/%t/%v", vertex, ok, err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	if err := db.Reclaim(ctx); err != nil {
		t.Fatal(err)
	}
	if got := db.StorageObservation().GraphRetiredReadViews; got != 0 {
		t.Fatalf("replaced generation still has %d read pins", got)
	}
	releaseAdmission()
	select {
	case err := <-done:
		if !errors.Is(err, tarp.ErrNotFound) && !errors.Is(err, errTarpSearchCut) {
			t.Fatalf("selector accepted a base from the retired Search source: %v", err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

type searchRetirementContext struct {
	context.Context
	check func()
}

func (c searchRetirementContext) Err() error {
	c.check()
	return c.Context.Err()
}

func TestTarpSearchRefreshResolvesPendingSelectorBeforeRetirement(t *testing.T) {
	ctx := t.Context()
	runtime := openDurableD3SnapshotTestRuntime(t, t.TempDir(), 1)
	executor, graph := runtime.Executor(), runtime.GraphStore()
	executor.WithSearchLimits(SearchLimits{Enabled: true})
	derived, err := tarpstorage.OpenSearch(ctx, t.TempDir(), tarp.Options{
		IndexMode: tarp.IndexBTree, OpenValidation: tarp.Indexed,
		MaxRecordBytes: 2 << 10, TargetSegmentBytes: 4 << 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = derived.Close() }()
	config := tarpSearchStartup{
		corpus: "test", fingerprint: "v1",
		project:        func(_ string, v *pb.Vertex) search.Document { return search.Text(v.GetString_()) },
		analyzer:       search.NewAnalyzer(nil, search.WhitespaceTokenizer{}, nil),
		scorer:         search.DefaultLexicalScorer(),
		options:        []search.IndexOption{search.WithPositions()},
		maxChangeBytes: 1 << 20, maxChangeKeys: 64,
	}
	// Keep enough legal keys to require multiple sidecar deletion pages.
	docs := make([]*pb.Vertex, 24)
	suffix := strings.Repeat("x", 900)
	for i := range docs {
		docs[i] = &pb.Vertex{Key: fmt.Sprintf("docs:prior:%02d:%s", i, suffix), Value: &pb.Vertex_String_{String_: "alpha beta"}}
	}
	if _, err := executor.Public().PutVertices(ctx, &pb.PutVerticesRequest{Vertices: docs}); err != nil {
		t.Fatal(err)
	}
	id, err := runtime.tarp.openDiskSearch(ctx, derived, config)
	if err != nil {
		t.Fatal(err)
	}
	reader := runtime.tarp.diskSearch
	reader.commitGraph = executor.commitTarpSearchGraphRows
	old := reader.base.Load()
	initial := derived.Stats()
	independent, err := graph.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = independent.Close() }()
	if _, err := executor.Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{
		Key: "docs:new", Value: &pb.Vertex_String_{String_: "selected"},
	}}); err != nil {
		t.Fatal(err)
	}
	cut, err := graph.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cut.Close() }()
	input, err := captureTarpDiskSearchInput(ctx, cut, config.corpus, config.fingerprint, time.Now(), config.project)
	if err != nil {
		t.Fatal(err)
	}
	newID, _, err := runtime.tarp.buildTarpSearchBase(ctx, input, derived, config, id)
	if err != nil {
		t.Fatal(err)
	}
	worker := tarpSearchRefresh{relay: runtime.tarp, config: config, active: id, pending: newID}
	worker.derived.Store(derived)
	// This is the durable state after a selector commit whose outcome was
	// not delivered to the worker. Resolve from Graph before deleting rows.
	before := derived.Stats()
	if err := worker.refreshWithin(ctx, ctx); err != nil {
		t.Fatal(err)
	}
	if worker.active != newID || worker.pending != id || reader.base.Load().BaseID() != newID ||
		derived.Stats().WriteCommits != before.WriteCommits {
		t.Fatal("pending resolution did not adopt Graph's proven selected base")
	}
	afterCommit := func(ctx context.Context, commits uint64, observe func()) context.Context {
		once := sync.OnceFunc(observe)
		return searchRetirementContext{ctx, func() {
			if derived.Stats().WriteCommits >= commits {
				once()
			}
		}}
	}
	// Stop after the footer and one delete page commit, at the next
	// production retirement context check. Only the caller's pin may remain.
	revision := graph.CommittedRevision()
	interrupt, cancel := context.WithCancel(ctx)
	defer cancel()
	var pins uint64
	stop := afterCommit(interrupt, before.WriteCommits+2, func() {
		pins = graph.StorageObservation().GraphReadViews
		cancel()
	})
	if err := worker.refreshWithin(stop, stop); !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted pending retirement = %v", err)
	}
	partial := derived.Stats()
	replacementRows := before.LiveKeys - initial.LiveKeys
	// The replacement's rows, the shared allocator counter and the first
	// base's marker alone cannot account for all remaining keys.
	t.Logf("after first retirement page: graph pins=%d sidecar commits=%d live rows=%d->%d replacement rows=%d",
		pins, partial.WriteCommits-before.WriteCommits, before.LiveKeys, partial.LiveKeys, replacementRows)
	if worker.pending != id || partial.WriteCommits != before.WriteCommits+2 ||
		partial.LiveKeys <= replacementRows+2 || partial.LiveKeys >= before.LiveKeys ||
		graph.CommittedRevision() != revision {
		t.Fatalf("interruption did not leave only partially retired debt: pending=%d stats=%+v", worker.pending, partial)
	}
	if pins != 1 {
		t.Fatalf("obsolete Search retirement held %d Graph views, want only the independent reader", pins)
	}
	if _, err := search.OpenDiskIndex(ctx, derived, id, old.Source(), config.analyzer, config.scorer, config.options...); !errors.Is(err, search.ErrDiskIndex) {
		t.Fatalf("obsolete base still opens after withdrawing its footer: %v", err)
	}
	if _, err := search.OpenDiskIndex(ctx, derived, newID, input.source, config.analyzer, config.scorer, config.options...); err != nil {
		t.Fatalf("worker damaged Graph's selected base: %v", err)
	}

	donor := openDurableD3SnapshotTestRuntime(t, t.TempDir(), 2)
	incoming := &pb.Vertex{Key: "docs:incoming", Value: &pb.Vertex_String_{String_: "recaptured"}}
	if _, err := donor.Executor().Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: incoming}); err != nil {
		t.Fatal(err)
	}
	sink := new(snapshotFrameSink)
	if err := donor.Replication().Snapshot(ctx, &pb.SnapshotRequest{
		NamespaceFormat: keyspace.Version, RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1,
	}, sink); err != nil {
		t.Fatal(err)
	}
	scratch, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(scratch, 0700); err != nil {
		t.Fatal(err)
	}
	installer := replication.NewCertifiedGraphOnlySnapshotInstaller(executor, replication.GraphSnapshotSpoolConfig{
		Directory: scratch, MaxDiskBytes: 8 << 20, MaxFrameBytes: 1 << 20,
	}, nil)
	var epoch uint64
	// Change the selected source after retry admission but before the old
	// base is gone. The same refresh must rebuild from this new generation.
	retry := afterCommit(ctx, partial.WriteCommits+1, func() {
		page := derived.Stats()
		if page.WriteCommits != partial.WriteCommits+1 || page.LiveKeys <= replacementRows+2 {
			t.Fatalf("retry did not stop at another partial retirement page: %+v", page)
		}
		if _, err := installer.Install(ctx, &initialSnapshotTestStream{frames: sink.frames}); err != nil {
			t.Fatal(err)
		}
		if err := graph.WithReadView(func(view *graphstore.ReadView) error {
			if _, err := readTarpSearchBaseRef(ctx, view); !errors.Is(err, tarp.ErrNotFound) {
				return fmt.Errorf("new Graph generation retained a Search selector: %v", err)
			}
			epoch = view.Generation
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		got := graph.StorageObservation()
		t.Logf("Graph replaced during retry: generation=%d retired read views=%d sidecar live rows=%d",
			epoch, got.GraphRetiredReadViews, page.LiveKeys)
		if epoch == independent.Generation || got.GraphRetiredReadViews != 1 || got.GraphReadViews != 1 {
			t.Fatalf("only the independent reader should pin the replaced Graph: %+v", got)
		}
	})
	if err := worker.refreshWithin(retry, retry); err != nil {
		t.Fatal(err)
	}
	if next, err := search.NextDiskBase(ctx, derived, 0); err != nil || next != newID {
		t.Fatalf("retry left the obsolete base or retired the next pending base: next=%d err=%v", next, err)
	}
	current := reader.base.Load()
	if epoch == 0 || current == nil || worker.active <= newID || worker.pending != newID ||
		current.BaseID() != worker.active || current.Source().Epoch != epoch {
		t.Fatalf("retry did not select the fresh Graph cut: epoch=%d active=%d pending=%d", epoch, worker.active, worker.pending)
	}
	if got, err := readTarpSearchBaseRef(ctx, independent); err != nil || got.ID != id || !sameTarpDiskSource(got.Source, old.Source()) {
		t.Fatalf("retirement changed the independent reader's selector: %+v/%v", got, err)
	}
	result, err := executor.Public().SearchVertices(ctx, &pb.SearchVerticesRequest{
		Query: "recaptured", Projection: pb.SearchProjection_SEARCH_PROJECTION_FULL_VERTEX,
	})
	hits := result.GetHits()
	if err != nil || len(hits) != 1 || hits[0].GetKey() != incoming.GetKey() ||
		hits[0].GetVertex().GetString_() != incoming.GetString_() {
		t.Fatalf("retry did not index the newly selected Graph value: %v/%v", result, err)
	}
	if err := independent.Close(); err != nil {
		t.Fatal(err)
	}
	if got := graph.StorageObservation(); got.GraphReadViews != 0 || got.GraphRetiredReadViews != 0 {
		t.Fatalf("Graph views did not drain: %+v", got)
	}
}

func awaitSearchRefresh(t *testing.T, ready func() bool) {
	t.Helper()
	deadline := time.NewTimer(6 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for !ready() {
		select {
		case <-deadline.C:
			t.Fatal("bounded Search refresh did not complete")
		case <-tick.C:
		case <-t.Context().Done():
			t.Fatal(t.Context().Err())
		}
	}
}

func TestOwnedTarpSearchRefreshRecoversBoundedLagAndRetiresCrashArtifacts(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	graphDir, indexDir := filepath.Join(dir, "graph"), filepath.Join(dir, "search")
	runtime, _ := openTarpTestRuntime(t, graphDir, 16)
	config := tarpSearchStartup{
		corpus: "test", fingerprint: "lag/v1",
		project:        func(_ string, v *pb.Vertex) search.Document { return search.Text(v.GetString_()) },
		analyzer:       search.NewAnalyzer(nil, search.WhitespaceTokenizer{}, nil),
		maxChangeBytes: 1 << 20, maxChangeKeys: 1,
	}
	derived, err := tarpstorage.OpenSearch(context.Background(), indexDir, tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runtime.tarp.openDiskSearch(ctx, derived, config); err != nil {
		t.Fatal(err)
	}
	base := runtime.tarp.diskSearch.base.Load()
	abandoned, err := reserveTarpSearchBase(ctx, derived, base.BaseID())
	if err != nil {
		t.Fatal(err)
	}
	docs := func(yield func(search.DiskDocument, error) bool) {
		yield(search.DiskDocument{Key: "abandoned", Document: search.Text("partial")}, nil)
	}
	if err := search.BuildDiskBase(ctx, derived, abandoned, base.Source(), docs, config.analyzer); err != nil {
		t.Fatal(err)
	}
	if err := derived.Close(); err != nil {
		t.Fatal(err)
	}
	if err := runtime.Close(); err != nil {
		t.Fatal(err)
	}

	runtime, executor := openTarpTestRuntime(t, graphDir, 16)
	derived, err = tarpstorage.OpenSearch(context.Background(), indexDir, tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := runtime.startOwnedDiskSearch(ctx, derived, config, 25*time.Millisecond, 2*time.Second); err != nil {
		_ = derived.Close()
		t.Fatal(err)
	}
	awaitSearchRefresh(t, func() bool {
		id, err := search.NextDiskBase(ctx, derived, base.BaseID())
		return err == nil && id == 0
	})
	_, err = executor.PutVertices(ctx, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{
		{Key: "docs:a", Value: &pb.Vertex_String_{String_: "lagged"}},
		{Key: "docs:b", Value: &pb.Vertex_String_{String_: "lagged"}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	awaitSearchRefresh(t, func() bool {
		fresh := runtime.tarp.diskSearch.base.Load()
		return fresh != nil && fresh.BaseID() != base.BaseID() && fresh.Source().Sequence > base.Source().Sequence
	})
	result, err := (searchReader{service: executor}).Capture(ctx, query.Spec{Query: "lagged", Limit: 10})
	if err != nil || result.BackendError != nil || len(result.Hits) != 2 {
		t.Fatalf("rebuild lost authoritative rows: %+v, %v", result, err)
	}
}

func TestTarpSearchRefreshAdvancesSelectedBaseDuringStartupCleanup(t *testing.T) {
	ctx := t.Context()
	runtime, executor := openTarpTestRuntime(t, t.TempDir(), 16)
	derived, err := tarpstorage.OpenSearch(context.Background(), t.TempDir(), tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer derived.Close()
	config := tarpSearchStartup{
		corpus: "test", fingerprint: "advance-with-cleanup/v1",
		project:        func(_ string, v *pb.Vertex) search.Document { return search.Text(v.GetString_()) },
		analyzer:       search.NewAnalyzer(nil, search.WhitespaceTokenizer{}, nil),
		maxChangeBytes: 1 << 20, maxChangeKeys: 64,
	}
	selected, err := runtime.tarp.openDiskSearch(ctx, derived, config)
	if err != nil {
		t.Fatal(err)
	}
	reader := runtime.tarp.diskSearch
	reader.commitGraph = executor.commitTarpSearchGraphRows
	previous := reader.base.Load().Source()
	var abandoned [2]uint64
	for i := range abandoned {
		abandoned[i], err = reserveTarpSearchBase(ctx, derived, selected)
		if err != nil {
			t.Fatal(err)
		}
		if err := search.BuildDiskBase(ctx, derived, abandoned[i], previous, func(yield func(search.DiskDocument, error) bool) {
			yield(search.DiskDocument{Key: "orphan", Document: search.Text("never-selected")}, nil)
		}, config.analyzer); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := executor.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{
		Key: "docs:current", Value: &pb.Vertex_String_{String_: "current"},
	}}); err != nil {
		t.Fatal(err)
	}
	worker := tarpSearchRefresh{relay: runtime.tarp, config: config, active: selected}
	worker.derived.Store(derived)
	if err := worker.refreshWithin(ctx, ctx); err != nil {
		t.Fatal(err)
	}
	if worker.cleanupDone || worker.cleanupAfter != abandoned[0] {
		t.Fatal("first refresh should retire only the first abandoned base")
	}
	current := reader.base.Load()
	if current == nil {
		t.Fatal("startup cleanup cleared the selected base")
	}
	if current.BaseID() != selected || current.Source().Sequence != previous.Sequence+1 {
		t.Fatalf("selected base and sequence = %d/%d, want %d/%d", current.BaseID(), current.Source().Sequence, selected, previous.Sequence+1)
	}
	if err := runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		ref, err := readTarpSearchBaseRef(ctx, view)
		if err != nil || ref.ID != selected || !sameTarpDiskSource(ref.Source, current.Source()) {
			return fmt.Errorf("Graph did not select the advanced footer: %+v, %v", ref, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := worker.refreshWithin(ctx, ctx); err != nil {
		t.Fatal(err)
	}
	if worker.cleanupAfter != abandoned[1] || reader.base.Load() != current {
		t.Fatal("a no-op refresh should retire the next abandoned base without publishing a new footer")
	}
	counter, err := derived.GetContext(ctx, []byte(diskSearchBaseCounter))
	if err != nil || len(counter) != 8 || binary.BigEndian.Uint64(counter) != abandoned[1] {
		t.Fatalf("same-ID advance changed the durable allocator: %x, %v", counter, err)
	}
}

func TestTarpSearchRefreshRetiresRestartDebtBeforeReservingReplacement(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	graphDir, indexDir := filepath.Join(dir, "graph"), filepath.Join(dir, "search")
	storage := searchStorageOptions(t)
	config := tarpSearchStartup{
		corpus: "test", fingerprint: "restart-debt/v1",
		project:        func(_ string, v *pb.Vertex) search.Document { return search.Text(v.GetString_()) },
		analyzer:       search.NewAnalyzer(nil, search.WhitespaceTokenizer{}, nil),
		maxChangeBytes: 1 << 20, maxChangeKeys: 1,
	}
	open := func() (*ServingRuntime, *tarpstorage.SearchDB) {
		t.Helper()
		runtime, _ := openTarpTestRuntime(t, graphDir, 16)
		derived, err := tarpstorage.OpenSearch(context.Background(), indexDir, storage)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = derived.Close() })
		return runtime, derived
	}
	close := func(runtime *ServingRuntime, derived *tarpstorage.SearchDB) {
		t.Helper()
		if err := errors.Join(runtime.Close(), derived.Close()); err != nil {
			t.Fatal(err)
		}
	}
	put := func(runtime *ServingRuntime, keys []string, value string) {
		t.Helper()
		var vertices []*pb.Vertex
		for _, key := range keys {
			vertices = append(vertices, &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: value}})
		}
		if _, err := runtime.Executor().PutVertices(ctx, &pb.PutVerticesRequest{Vertices: vertices}); err != nil {
			t.Fatal(err)
		}
	}
	runtime, derived := open()
	put(runtime, []string{"docs:one"}, "before")
	selectedID, err := runtime.tarp.openDiskSearch(ctx, derived, config)
	if err != nil {
		t.Fatal(err)
	}
	original := tarpSearchBaseRef{ID: selectedID, Source: runtime.tarp.diskSearch.base.Load().Source()}
	const batchSize = 64
	const completed = 2*batchSize + 2
	lastRetired := selectedID + completed
	var history tarp.WriteBatch
	for id := selectedID + 1; id <= lastRetired; id++ {
		// The old v3 base marker remained as the only row after retirement.
		key, err := tarp.EncodeOrderedTuplePrefix(uint8(0xc4), uint8(3), id, uint8(3))
		if err != nil {
			t.Fatal(err)
		}
		history.Put(key, []byte{1})
	}
	history.Put([]byte(diskSearchBaseCounter), binary.BigEndian.AppendUint64(nil, lastRetired))
	if err := derived.Apply(&history); err != nil {
		t.Fatal(err)
	}
	var abandoned [2]uint64
	for slot := range abandoned {
		id, err := reserveTarpSearchBase(ctx, derived, selectedID)
		if err != nil {
			t.Fatal(err)
		}
		abandoned[slot] = id
		if err := search.BuildDiskBase(ctx, derived, id, original.Source, func(yield func(search.DiskDocument, error) bool) {
			yield(search.DiskDocument{Key: "orphan", Document: search.Text("never-selected")}, nil)
		}, config.analyzer); err != nil {
			t.Fatal(err)
		}
	}
	put(runtime, []string{"docs:one", "docs:two"}, "after")
	close(runtime, derived)

	reopen := func() (*ServingRuntime, *tarpstorage.SearchDB, *tarpSearchRefresh) {
		t.Helper()
		runtime, derived := open()
		startup := config
		startup.lazyBoot = true
		if _, err := runtime.tarp.openDiskSearch(ctx, derived, startup); !errors.Is(err, search.ErrIndexIncomplete) {
			t.Fatalf("restart should wait for a new base: %v", err)
		}
		runtime.tarp.diskSearch = &tarpDiskSearchReader{
			project: config.project, maxChangeBytes: config.maxChangeBytes, maxChangeKeys: config.maxChangeKeys,
			commitGraph: runtime.Executor().commitTarpSearchGraphRows,
		}
		worker := &tarpSearchRefresh{relay: runtime.tarp, config: config}
		worker.derived.Store(derived)
		return runtime, derived, worker
	}
	checkDebt := func(db *tarpstorage.SearchDB, wantBase uint64) {
		t.Helper()
		counter, err := db.GetContext(ctx, []byte(diskSearchBaseCounter))
		if err != nil || len(counter) != 8 || binary.BigEndian.Uint64(counter) != abandoned[1] {
			t.Fatalf("replacement reserved an ID before cleanup: %x, %v", counter, err)
		}
		id, err := search.NextDiskBase(ctx, db, selectedID)
		if err != nil || id != wantBase {
			t.Fatalf("remaining abandoned base = %d, %v, want %d", id, err, wantBase)
		}
	}
	runtime, derived, worker := reopen()
	if err := worker.refreshWithin(ctx, ctx); err != nil {
		t.Fatal(err)
	}
	checkDebt(derived, selectedID+batchSize+1)
	close(runtime, derived)

	runtime, derived, worker = reopen()
	checkDebt(derived, selectedID+batchSize+1)
	empty := func(func(search.DiskDocument, error) bool) {}
	if err := search.BuildDiskBase(ctx, derived, selectedID+1, original.Source, empty, config.analyzer); !errors.Is(err, search.ErrDiskIndex) {
		t.Fatalf("reopened sidecar reused a compacted ID: %v", err)
	}
	oldGraph, err := runtime.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	defer oldGraph.Close()
	oldIndex, err := search.OpenDiskIndex(ctx, derived, original.ID, original.Source, config.analyzer, nil)
	if err != nil {
		t.Fatalf("restarted cleanup retired the selected base: %v", err)
	}
	oldDerived, err := oldIndex.PinAdmission(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer oldDerived.Close()
	for _, next := range []uint64{selectedID + 2*batchSize + 1, abandoned[0], abandoned[1], 0} {
		if err := worker.refreshWithin(ctx, ctx); err != nil {
			t.Fatal(err)
		}
		checkDebt(derived, next)
	}
	if err := worker.refreshWithin(ctx, ctx); err != nil {
		t.Fatal(err)
	}
	if worker.active != abandoned[1]+1 || worker.pending != original.ID {
		t.Fatalf("replacement did not take ownership of the old selector: %d, %d", worker.active, worker.pending)
	}
	if err := worker.refreshWithin(ctx, ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := search.OpenDiskIndex(ctx, derived, original.ID, original.Source, config.analyzer, nil); !errors.Is(err, search.ErrDiskIndex) {
		t.Fatalf("old selected base remained live after replacement: %v", err)
	}
	if got, err := readTarpSearchBaseRef(ctx, oldGraph); err != nil || got != original {
		t.Fatalf("old Graph pin changed through cleanup: %+v, %v", got, err)
	}
	if err := oldDerived.Validate(ctx, original.Source.Watermark, nil, func(yield func(search.DiskDocument, error) bool) {
		yield(search.DiskDocument{Key: "docs:one"}, nil)
	}, search.Budget{}); err != nil {
		t.Fatalf("old derived pin lost its selected rows: %v", err)
	}
	result, err := (searchReader{service: runtime.Executor()}).Capture(ctx, query.Spec{Query: "after", Limit: 10})
	if err != nil || result.BackendError != nil || len(result.Hits) != 2 ||
		result.Hits[0].GetKey() != "docs:one" || result.Hits[1].GetKey() != "docs:two" {
		t.Fatalf("rebuilt Search did not serve the current Graph: %+v, %v", result, err)
	}
}

func TestTarpSearchFallbackRebuildRecapturesOnlyTheSelectedCut(t *testing.T) {
	ctx := t.Context()
	runtime, executor := openTarpTestRuntime(t, t.TempDir(), 16)
	derived, err := tarpstorage.OpenSearch(context.Background(), t.TempDir(), tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = derived.Close() }()
	config := tarpSearchStartup{
		corpus: "vertices", fingerprint: "fallback-cut/v1", maxChangeBytes: 1 << 20, maxChangeKeys: 1,
		analyzer: search.NewScriptAwareAnalyzer(), scorer: search.DefaultLexicalScorer(),
		project: func(_ string, value *pb.Vertex) search.Document { return search.Text(value.GetString_()) },
	}
	id, err := runtime.tarp.openDiskSearch(ctx, derived, config)
	if err != nil {
		t.Fatal(err)
	}
	graph, reader := runtime.GraphStore(), runtime.tarp.diskSearch
	old, err := graph.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Close() }()
	expected, err := readTarpSearchBaseRef(ctx, old)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := executor.PutVertices(ctx, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{
		{Key: "docs:first", Value: &pb.Vertex_String_{String_: "new frontier"}},
		{Key: "docs:second", Value: &pb.Vertex_String_{String_: "new frontier"}},
	}}); err != nil {
		t.Fatal(err)
	}
	worker := tarpSearchRefresh{relay: runtime.tarp, config: config, active: id}
	worker.derived.Store(derived)
	if err := worker.rebuildSelected(ctx, expected); err != nil {
		t.Fatal(err)
	}
	selected := reader.base.Load()
	if selected.BaseID() == id || selected.Source().Sequence != expected.Source.Sequence+1 ||
		selected.Source().Epoch != expected.Source.Epoch {
		t.Fatalf("fallback did not rebuild the fresh cut of the expected epoch: %+v", selected.Source())
	}
	if err := worker.rebuildSelected(ctx, expected); !errors.Is(err, errTarpSearchCut) || reader.base.Load() != selected {
		t.Fatalf("stale fallback attempt overrode the new selected base: %v", err)
	}
	if got, err := readTarpSearchBaseRef(ctx, old); err != nil || got != expected {
		t.Fatalf("fallback changed the independent old pin: %+v/%v", got, err)
	}
}

func TestTarpSearchDerivedReadFaultRebuildsOnlyTheSelectedBase(t *testing.T) {
	ctx := t.Context()
	runtime, _ := openTarpTestRuntime(t, t.TempDir(), 16)
	derived, err := tarpstorage.OpenSearch(context.Background(), t.TempDir(), tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = derived.Close() }()
	config := tarpSearchStartup{
		corpus: "test", fingerprint: "read-fault/v1",
		project:        func(_ string, v *pb.Vertex) search.Document { return search.Text(v.GetString_()) },
		analyzer:       search.NewAnalyzer(nil, search.WhitespaceTokenizer{}, nil),
		maxChangeBytes: 1 << 20, maxChangeKeys: 64,
	}
	id, err := runtime.tarp.openDiskSearch(ctx, derived, config)
	if err != nil {
		t.Fatal(err)
	}
	reader := runtime.tarp.diskSearch
	base := reader.base.Load()
	worker := tarpSearchRefresh{relay: runtime.tarp, config: config, active: id}
	worker.derived.Store(derived)
	if reader.noteDerivedFault(base, errors.Join(search.ErrIndexIncomplete, tarp.ErrDataUnavailable)) {
		t.Fatal("Graph-stream read failure scheduled a derived rebuild")
	}
	if !reader.noteDerivedFault(base, tarp.ErrDataUnavailable) || !reader.noteDerivedFault(base, tarp.ErrCorrupt) {
		t.Fatal("derived storage faults did not request a rebuild")
	}
	graph, err := runtime.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = graph.Close() }()
	if _, _, err := reader.readInput(ctx, graph, time.Now()); !errors.Is(err, search.ErrIndexIncomplete) {
		t.Fatalf("Search reused the known damaged base: %v", err)
	}
	if err := reader.validateAdmission(ctx, base, nil, graph.Snapshot, graph.Generation, tarpSearchCut{}, time.Now(), searchPostimages{}); !errors.Is(err, search.ErrIndexIncomplete) {
		t.Fatalf("admission reused the known damaged base: %v", err)
	}
	if err := worker.refreshWithin(ctx, ctx); err != nil {
		t.Fatal(err)
	}
	fresh := reader.base.Load()
	if fresh == nil || fresh.BaseID() == id || fresh.Source().Sequence != base.Source().Sequence {
		t.Fatal("worker did not rebuild the same committed source")
	}
	if !reader.noteDerivedFault(base, tarp.ErrDataUnavailable) || reader.badBase.Load() != nil {
		t.Fatal("an obsolete handle requested rebuild of the new selection")
	}
}

func TestTarpSearchRefreshRetriesInterruptedReplacementAfterSidecarLoss(t *testing.T) {
	ctx := t.Context()
	graphDir := t.TempDir()
	runtime, executor := openTarpTestRuntime(t, graphDir, 16)
	project := func(_ string, v *pb.Vertex) search.Document { return search.Text(v.GetString_()) }
	if _, err := executor.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{
		Key: "docs:kept", Value: &pb.Vertex_String_{String_: "original accepted value exceeds the new limit"},
	}}); err != nil {
		t.Fatal(err)
	}
	if err := runtime.StartDiskSearch(ctx, t.TempDir(), false, search.SearchAnalysisLimits{}, project); err != nil {
		t.Fatal(err)
	}
	awaitSearchRefresh(t, func() bool { return runtime.tarp.diskSearch.base.Load() != nil })
	originalID := runtime.tarp.diskSearch.base.Load().BaseID()
	if err := runtime.Close(); err != nil {
		t.Fatal(err)
	}

	// The fresh sidecar must rebuild the selected graph. Its first pinned
	// postimage exceeds the new limit, so the build stops after its marker.
	reopened, executor := openTarpTestRuntime(t, graphDir, 16)
	var rebuilding atomic.Bool
	observe := func(key string, v *pb.Vertex) search.Document {
		if reopened.tarp.diskSearch != nil {
			rebuilding.Store(true)
		}
		return project(key, v)
	}
	limits := search.SearchAnalysisLimits{MaxDocumentBytes: 16}
	if err := reopened.StartDiskSearch(ctx, t.TempDir(), false, limits, observe); err != nil {
		t.Fatal(err)
	}
	awaitSearchRefresh(t, rebuilding.Load)

	// An accepted peer update fixes the postimage. The same worker must be
	// able to retire the incomplete build and publish this newer Graph cut.
	peer := hlc.NodeID{2}
	stamp := hlc.Timestamp{WallNs: time.Now().UnixNano(), NodeID: peer}
	if err := executor.ApplyMutation(ctx, &pb.Mutation{
		Origin: peer[:], Seq: 1, Hlc: prototime.EncodeHLC(stamp),
		Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{
			Vertex: &pb.Vertex{Key: "docs:kept", Value: &pb.Vertex_String_{String_: "retained"}},
		}}},
	}); err != nil {
		t.Fatal(err)
	}
	awaitSearchRefresh(t, func() bool { return reopened.tarp.diskSearch.base.Load() != nil })
	if id := reopened.tarp.diskSearch.base.Load().BaseID(); id == originalID {
		t.Fatalf("replacement sidecar reused the lost base ID %d", id)
	}
	result, err := (searchReader{service: executor}).Capture(ctx, query.Spec{
		Query: "retained", Limit: 5, FullVertex: true,
	})
	if err != nil || result.BackendError != nil || len(result.Hits) != 1 ||
		result.Hits[0].GetKey() != "docs:kept" || result.Hits[0].GetVertex().GetString_() != "retained" {
		t.Fatalf("recovered Search lost the authoritative vertex: %+v %v", result, err)
	}
}

func searchStorageOptions(t *testing.T) tarp.Options {
	t.Helper()
	options, err := (tarpstorage.Budgets{}).SearchOptions()
	if err != nil {
		t.Fatal(err)
	}
	return options
}

func TestSearchTarpBudgetAppliesToInitialAndDeferredOpen(t *testing.T) {
	for _, mode := range []string{"initial", "deferred"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			runtime, _ := openTarpTestRuntime(t, t.TempDir(), 16)
			project := func(_ string, v *pb.Vertex) search.Document { return search.Text(v.GetString_()) }
			indexDir := filepath.Join(t.TempDir(), "index")
			budgets := tarpstorage.Budgets{ValueCacheBytes: 6 << 20, BTreeMemoryBytes: 2 << 20}
			if err := runtime.StartDiskSearchWithBudgets(ctx, indexDir, false, search.SearchAnalysisLimits{}, project,
				tarpstorage.Budgets{ValueCacheBytes: 1}); !errors.Is(err, tarp.ErrInvalidOptions) {
				t.Fatalf("invalid startup budget = %v", err)
			}
			var blocker *tarpstorage.SearchDB
			if mode == "deferred" {
				var err error
				blocker, err = tarpstorage.OpenSearch(ctx, indexDir, searchStorageOptions(t))
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = blocker.Close() })
			}
			if err := runtime.StartDiskSearchWithBudgets(ctx, indexDir, false, search.SearchAnalysisLimits{}, project, budgets); err != nil {
				t.Fatal(err)
			}
			worker := runtime.tarp.searchRefresh
			worker.stop()
			if blocker != nil {
				graph, search := runtime.TarpStorageObservations()
				if !graph.Open || search.Open {
					t.Fatalf("deferred observations: Graph=%+v, Search=%+v", graph, search)
				}
				if err := blocker.Close(); err != nil {
					t.Fatal(err)
				}
				if err := worker.refreshWithin(ctx, ctx); err != nil {
					t.Fatal(err)
				}
			}
			graph, search := runtime.TarpStorageObservations()
			if !graph.Open || !search.Open || search.BTreeMemoryBudgetBytes != uint64(budgets.BTreeMemoryBytes) ||
				search.Engine.ValueCache.LimitBytes != uint64(budgets.ValueCacheBytes) {
				t.Fatalf("open observations: Graph=%+v, Search=%+v", graph, search)
			}
		})
	}
}

func TestTarpSearchJournalDrainsWhileSidecarCannotOpen(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	runtime, executor := openTarpTestRuntime(t, filepath.Join(dir, "graph"), 16)
	indexDir := filepath.Join(dir, "index")
	blocker, err := tarpstorage.OpenSearch(ctx, indexDir, searchStorageOptions(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = blocker.Close() })
	project := func(_ string, vertex *pb.Vertex) search.Document { return search.Text(vertex.GetString_()) }
	limits := search.SearchAnalysisLimits{}
	if err := runtime.StartDiskSearch(ctx, indexDir, false, limits, project); err != nil {
		t.Fatal(err)
	}
	worker := runtime.tarp.searchRefresh
	worker.stop() // Drive deterministic maintenance turns while the sidecar is held elsewhere.
	if worker.derived.Load() != nil {
		t.Fatal("the fixture opened the blocked sidecar")
	}
	read := func(runtime *ServingRuntime) (*graphstore.ReadView, tarpSearchCut) {
		t.Helper()
		view, err := runtime.GraphStore().Read()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = view.Close() })
		cut, err := readTarpSearchCut(ctx, view.Snapshot, view.Generation)
		if err != nil {
			t.Fatal(err)
		}
		return view, cut
	}
	assertUsage := func(view *graphstore.ReadView, cut tarpSearchCut) {
		t.Helper()
		lower, upper := tarp.PrefixRange(tarpServiceKey(view.Generation, tarpSearchChange))
		var actual uint64
		for row, err := range view.Snapshot.ScanRange(ctx, lower, upper) {
			if err != nil {
				t.Fatal(err)
			}
			actual += uint64(len(row.Key) + len(row.Value))
		}
		if actual != cut.usage.bytes || actual > searchJournalMaxBytes || cut.usage.keys > searchJournalMaxKeys {
			t.Fatalf("selected journal budget disagrees with its rows: cut=%+v actual=%d", cut, actual)
		}
	}
	peer := hlc.NodeID{2}
	stamp := hlc.Timestamp{WallNs: time.Now().UnixNano(), NodeID: peer}
	apply := func(seq uint64, vertices ...*pb.Vertex) {
		t.Helper()
		stamp.WallNs++
		if err := executor.ApplyMutation(ctx, &pb.Mutation{
			Origin: peer[:], Seq: seq, Hlc: prototime.EncodeHLC(stamp),
			Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertices{PutVertices: &pb.PutVerticesRequest{Vertices: vertices}}},
		}); err != nil {
			t.Fatalf("accepted peer mutation %d: %v", seq, err)
		}
	}
	assertValue := func(executor *Executor, key, value string) {
		t.Helper()
		res, err := executor.GetVertex(ctx, &pb.GetVertexRequest{Key: key})
		if err != nil || res.GetVertex().GetString_() != value {
			t.Fatalf("Graph forgot %s=%s: %v, %v", key, value, res, err)
		}
	}

	_, baseline := read(runtime)
	vertices := make([]*pb.Vertex, searchJournalMaxKeys)
	for i := range vertices {
		vertices[i] = &pb.Vertex{Key: fmt.Sprintf("corpus:%04d", i)}
	}
	apply(1, vertices...)
	old, filled := read(runtime)
	if filled.usage.keys != searchJournalMaxKeys || filled.last != 1 || filled.retiring != 0 {
		t.Fatalf("the oldest cut must still have its complete suffix: %+v", filled)
	}
	assertUsage(old, filled)
	apply(2, &pb.Vertex{Key: "target", Value: &pb.Vertex_String_{String_: "before"}})
	apply(3, &pb.Vertex{Key: "target", Value: &pb.Vertex_String_{String_: "needle"}})
	assertValue(executor, "target", "needle")
	limitedView, limited := read(runtime)
	if limited.last != 3 || limited.first != 4 || limited.retiring != filled.first || limited.retiredLast != filled.last || limited.usage != filled.usage {
		t.Fatalf("continued accepted writes changed retiring bytes: %+v", limited)
	}
	assertUsage(limitedView, limited)
	if err := visitTarpSearchChanges(ctx, limitedView.Snapshot, limitedView.Generation, limited, baseline.last, baseline.digest,
		searchJournalMaxBytes, searchJournalMaxKeys, func(uint64, string) error {
			t.Fatal("stale Search base emitted a partial history")
			return nil
		}); !errors.Is(err, errTarpSearchCut) {
		t.Fatalf("stale Search base crossed a rebuild boundary: %v", err)
	}

	archive := filepath.Join(dir, "backup")
	if _, err := runtime.GraphStore().Backup(ctx, archive, nil, func(gen, _ uint64, snap *tarp.Snapshot) error {
		cut, err := readTarpSearchCut(ctx, snap, gen)
		if err != nil {
			return err
		}
		if cut != limited {
			return fmt.Errorf("in-flight retirement in Backup = %+v, want %+v", cut, limited)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := executor.reclaimSearchMaintenanceTurn(ctx); err != nil {
		t.Fatal(err)
	}
	current, drained := read(runtime)
	if drained.retiring != 0 || drained.usage != (tarpSearchJournalUsage{}) || drained.first != limited.first || drained.digest != limited.digest || worker.derived.Load() != nil {
		t.Fatalf("independent reclamation changed the certified boundary or sidecar: %+v", drained)
	}
	assertUsage(current, drained)
	seen := 0
	if err := visitTarpSearchChanges(ctx, old.Snapshot, old.Generation, filled, baseline.last, baseline.digest,
		searchJournalMaxBytes, searchJournalMaxKeys, func(uint64, string) error { seen++; return nil }); err != nil || seen != len(vertices) {
		t.Fatalf("physical retirement changed an old pin: keys=%d err=%v", seen, err)
	}

	apply(4, &pb.Vertex{Key: "latest", Value: &pb.Vertex_String_{String_: "fresh"}})
	resumedView, resumed := read(runtime)
	if resumed.first != 4 || resumed.last != 4 || resumed.usage.keys != 1 || resumed.retiring != 0 {
		t.Fatalf("drained journal did not restart while the sidecar was unavailable: %+v", resumed)
	}
	assertUsage(resumedView, resumed)
	if err := blocker.Close(); err != nil {
		t.Fatal(err)
	}
	if err := worker.refreshWithin(ctx, ctx); err != nil {
		t.Fatal(err)
	}
	result, err := (searchReader{service: executor}).Capture(ctx, query.Spec{Query: "needle", Limit: 5, FullVertex: true})
	if err != nil || result.BackendError != nil || len(result.Hits) != 1 || result.Hits[0].GetKey() != "target" ||
		result.Hits[0].GetVertex().GetString_() != "needle" {
		t.Fatalf("Search rebuild did not read the exact Graph postimage: %+v %v", result, err)
	}

	restoredDir := filepath.Join(dir, "restored")
	if err := graphstore.Restore(ctx, archive, restoredDir); err != nil {
		t.Fatal(err)
	}
	restored, restoredExecutor := openTarpTestRuntime(t, restoredDir, 16)
	assertValue(restoredExecutor, "target", "needle")
	if pos := requireCommittedOriginSequence(t, restoredExecutor, peer); pos != 3 {
		t.Fatalf("restored accepted Origin = %d", pos)
	}
	_, restoredCut := read(restored)
	if restoredCut != limited {
		t.Fatalf("Full reopen lost the durable retirement boundary: %+v", restoredCut)
	}
	if err := restored.ClearDiskSearchSelection(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := restoredExecutor.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{
		Key: "target", Value: &pb.Vertex_String_{String_: "disabled"},
	}}); err != nil {
		t.Fatal(err)
	}
	if err := restoredExecutor.reclaimSearchMaintenanceTurn(ctx); err != nil {
		t.Fatal(err)
	}
	_, disabled := read(restored)
	if !disabled.disabled || disabled.retiring != 0 || disabled.usage != (tarpSearchJournalUsage{}) {
		t.Fatalf("disabled Search kept unreachable journal rows: %+v", disabled)
	}
	if err := restored.tarp.ensureTarpSearchSource(ctx); err != nil {
		t.Fatal(err)
	}
	_, reenabled := read(restored)
	if reenabled.disabled || reenabled.digest == disabled.digest || reenabled.last != disabled.last || reenabled.usage != disabled.usage {
		t.Fatalf("re-enabled source was not rooted in the current Graph cut: %+v", reenabled)
	}
	assertValue(restoredExecutor, "target", "disabled")
}

func TestTarpSearchRefreshRebuildsAfterAdvanceOperationRefusal(t *testing.T) {
	ctx := t.Context()
	runtime, executor := openTarpTestRuntime(t, t.TempDir(), 16)
	derived, err := tarpstorage.OpenSearch(ctx, t.TempDir(), searchStorageOptions(t))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = derived.Close() }()
	cfg := tarpSearchStartup{
		corpus: "vertices", fingerprint: "advance-operation-fallback/v1",
		maxChangeBytes: searchJournalMaxBytes, maxChangeKeys: searchJournalMaxKeys,
		analyzer: search.NewAnalyzer(nil, search.WhitespaceTokenizer{}, nil), scorer: search.DefaultLexicalScorer(),
		project: func(_ string, vertex *pb.Vertex) search.Document { return search.Text(vertex.GetString_()) },
	}
	put := func(vertices ...*pb.Vertex) {
		t.Helper()
		if _, err := executor.PutVertices(ctx, &pb.PutVerticesRequest{Vertices: vertices}); err != nil {
			t.Fatal(err)
		}
	}
	put(&pb.Vertex{Key: "stable", Value: &pb.Vertex_String_{String_: "previous"}})
	rt := runtime.tarp
	id, err := rt.openDiskSearch(ctx, derived, cfg)
	if err != nil {
		t.Fatal(err)
	}
	reader := rt.diskSearch
	original := reader.base.Load()
	originalRef := tarpSearchBaseRef{ID: id, Source: original.Source()}
	graph := runtime.GraphStore()
	pin, err := graph.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pin.Close() }()
	oldDerived, err := original.PinAdmission(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = oldDerived.Close() }()

	// The journal admits these small postimages. Their forward postings
	// exceed the independent atomic operation window before staging.
	for start := 0; start < 384; start += 32 {
		batch := make([]*pb.Vertex, 32)
		for i := range batch {
			text := "advance documents exact"
			if i == 0 && start == 0 {
				text += " lighthouse"
			}
			batch[i] = &pb.Vertex{Key: fmt.Sprintf("fresh:%04d", start+i), Value: &pb.Vertex_String_{String_: text}}
		}
		put(batch...)
	}
	var accepted tarpSearchCut
	if err := graph.WithReadView(func(view *graphstore.ReadView) error {
		var err error
		accepted, err = readTarpSearchCut(ctx, view.Snapshot, view.Generation)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	commits := derived.Stats().WriteCommits
	published, retry, err := reader.advance(ctx, graph, derived, id, cfg.analyzer, cfg.scorer, search.Budget{})
	var exceeded *search.BudgetExceededError
	if !errors.As(err, &exceeded) || exceeded.Kind != search.WorkDiskAdvancePlanOperations ||
		published.ID != 0 || retry != nil || derived.Stats().WriteCommits != commits || reader.base.Load() != original {
		t.Fatalf("operation refusal changed either cut: published=%+v retry=%+v err=%v", published, retry, err)
	}
	if err := graph.WithReadView(func(view *graphstore.ReadView) error {
		ref, err := readTarpSearchBaseRef(ctx, view)
		if err != nil || ref != originalRef {
			return fmt.Errorf("refused advance changed the live selector: %+v/%v", ref, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	worker := tarpSearchRefresh{relay: rt, config: cfg, active: id}
	worker.derived.Store(derived)
	if err := worker.refreshWithin(ctx, ctx); err != nil {
		t.Fatal(err)
	}
	selected := reader.base.Load()
	if selected == nil || selected.BaseID() <= id || selected.Source().Sequence != accepted.last || selected.Source().Digest != accepted.digest {
		t.Fatalf("ordinary refresh did not select the checked rebuild: %+v", selected)
	}
	hits, _, err := selected.Search(ctx, "lighthouse", 2, nil, search.MatchOptions{}, false, search.Budget{})
	if err != nil || len(hits) != 1 || hits[0].ID != "fresh:0000" {
		t.Fatalf("checked rebuild lost the accepted postimage: %+v/%v", hits, err)
	}
	if ref, err := readTarpSearchBaseRef(ctx, pin); err != nil || ref != originalRef {
		t.Fatalf("rebuild changed the pinned selector: %+v/%v", ref, err)
	}
	if err := oldDerived.Validate(ctx, originalRef.Source.Watermark, nil, nil, search.Budget{}); err != nil {
		t.Fatalf("rebuild invalidated the previous derived pin: %v", err)
	}
}
func TestSearchSidecarPhysicalENOSPC(t *testing.T) {
	volume := requirePhysicalENOSPCVolume(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	const graphEnv = "LANTERN_TEST_PHYSICAL_SEARCH_COLD_GRAPH"
	const indexEnv = "LANTERN_TEST_PHYSICAL_SEARCH_COLD_INDEX"
	const key, value = "retained-key", "preserved postimage"
	project := func(_ string, v *pb.Vertex) search.Document { return search.Text(v.GetString_()) }
	request := &pb.SearchVerticesRequest{Query: "preserved", Limit: 5, Projection: pb.SearchProjection_SEARCH_PROJECTION_FULL_VERTEX}
	checkSearch := func(executor *Executor) {
		t.Helper()
		got, err := executor.Public().SearchVertices(ctx, request)
		hits := got.GetHits()
		if err != nil || len(hits) != 1 || hits[0].GetKey() != key || hits[0].GetVertex().GetString_() != value {
			t.Fatalf("Search did not publish the exact retained Graph postimage: %v, %v", got, err)
		}
	}
	if graphDir, cold := os.LookupEnv(graphEnv); cold {
		indexDir := os.Getenv(indexEnv)
		if !filepath.IsAbs(graphDir) || filepath.Clean(graphDir) != graphDir ||
			filepath.Dir(filepath.Dir(indexDir)) != volume.root || filepath.Base(indexDir) != "search" {
			t.Fatal("invalid physical Search reopen paths")
		}
		for _, dir := range []string{graphDir, indexDir} {
			if _, err := os.Stat(filepath.Join(dir, "CURRENT")); err != nil {
				t.Fatal(err)
			}
		}
		runtime, executor := openNamespacedStoredPrefixRuntime(t, graphDir)
		executor.WithSearchLimits(SearchLimits{Enabled: true})
		if err := runtime.StartDiskSearch(ctx, indexDir, false, search.SearchAnalysisLimits{}, project); err != nil {
			t.Fatal(err)
		}
		awaitSearchRefresh(t, func() bool { return runtime.tarp.diskSearch.base.Load() != nil })
		checkSearch(executor)
		return
	}
	volume.requireEmpty(t)
	workspace := volume.workspace(t)
	graphDir, indexDir := t.TempDir(), filepath.Join(workspace, "search")
	runtime, executor := openNamespacedStoredPrefixRuntime(t, graphDir)
	executor.WithSearchLimits(SearchLimits{Enabled: true})
	if err := runtime.StartDiskSearch(ctx, indexDir, false, search.SearchAnalysisLimits{}, project); err != nil {
		t.Fatal(err)
	}
	worker := runtime.tarp.searchRefresh
	worker.stop()
	old := worker.derived.Load()
	if old == nil || runtime.tarp.diskSearch.base.Load() == nil {
		t.Fatal("fresh Search sidecar did not select its initial base")
	}
	vertex := &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: value}}
	put, err := executor.Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: vertex})
	if err != nil || put.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
		t.Fatalf("accept Graph postimage: %v, %v", put, err)
	}
	selected := func() tarpSearchBaseRef {
		t.Helper()
		view, err := runtime.GraphStore().Read()
		if err != nil {
			t.Fatal(err)
		}
		defer view.Close()
		ref, err := readTarpSearchBaseRef(ctx, view)
		if err != nil {
			t.Fatal(err)
		}
		return ref
	}
	previous := selected()
	release := volume.exhaust(t, workspace)
	failure := requirePhysicalCapacityFailure(t, worker.refreshWithin(ctx, ctx))
	if failure.Outcome != tarp.NotApplied {
		t.Fatalf("derived advance outcome: %s", failure.Outcome)
	}
	if got := selected(); got.ID != previous.ID || !sameTarpDiskSource(got.Source, previous.Source) {
		t.Fatalf("sidecar failure changed the selected Search cut: before=%v after=%v", previous, got)
	}
	if got, err := executor.Public().GetVertex(ctx, &pb.GetVertexRequest{Key: key}); err != nil ||
		got.GetVertex().GetString_() != value {
		t.Fatalf("sidecar failure fenced or changed the Graph postimage: %v, %v", got, err)
	}
	got, err := executor.Public().SearchVertices(ctx, request)
	if got != nil || connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("want typed Search refusal without hits: %v, %v", got, err)
	}
	if worker.derived.Load() != nil || runtime.tarp.diskSearch.base.Load() != nil {
		t.Fatal("Search retained the unhealthy engine handle or reader base")
	}
	release()

	if err := worker.refreshWithin(ctx, ctx); err != nil {
		t.Fatal("resume Search from the existing sidecar and Graph journal:", err)
	}
	if current := worker.derived.Load(); current == nil || current == old {
		t.Fatal("Search recovery did not open a new storage handle")
	}
	checkSearch(executor)
	if err := runtime.Close(); err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	child := exec.CommandContext(ctx, executable, "-test.run=^TestSearchSidecarPhysicalENOSPC$", "-test.v")
	child.Env = append(os.Environ(), graphEnv+"="+graphDir, indexEnv+"="+indexDir)
	out, err := child.CombinedOutput()
	if err != nil {
		t.Fatalf("cold Search reopen: %v\n%s", err, out)
	}
	t.Logf("restored the exact Search result in PID %d:\n%s", child.ProcessState.Pid(), out)
}
