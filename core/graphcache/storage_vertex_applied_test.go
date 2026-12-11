package graphcache

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestCertifiedCreateOwnsLogicalConnectedEndpointsWithoutColdSlots(t *testing.T) {
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	stamp := hlc.Timestamp{WallNs: 1}
	start := time.Unix(100, 0).UTC()
	now, deadline := start, start.Add(time.Hour)
	tail := graphstore.Vertex[string]{Value: "original tail", Expiration: deadline, HLC: stamp}
	head := graphstore.Vertex[string]{Value: "original head", Expiration: deadline, HLC: stamp}
	key := graphstore.EdgeKey[string]{Tail: "tail", Head: "head"}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return errors.Join(
			rows.PutVertex(w, gen, key.Tail, tail),
			rows.PutVertex(w, gen, key.Head, head),
			rows.PutVertex(w, gen, "anchor", graphstore.Vertex[string]{Value: "anchor"}),
			putTestResetEdge(rows, w, gen, graphstore.EdgeKey[string]{Tail: "tail", Head: "anchor"}, graphstore.Edge{HLC: stamp}, graphstore.Source{Weight: 1, HLC: stamp}),
			putTestResetEdge(rows, w, gen, graphstore.EdgeKey[string]{Tail: "head", Head: "head"}, graphstore.Edge{HLC: stamp}, graphstore.Source{Weight: 1, HLC: stamp}),
			rows.MarkSourceOrder(w, gen),
		)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	graph := NewGraphCacheWithStaging[string, string](time.Hour)
	graph.applicationClock = func() time.Time { return now }
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		return graph.RestoreGraphOnlyStorageForServing(ctx, rows, view)
	}); err != nil {
		t.Fatal(err)
	}
	if err := graph.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	if err := graph.CertifyStorageEdgeTombstones(ctx); err != nil {
		t.Fatal(err)
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	if !graph.vertices.Detach(key.Tail) || !graph.vertices.Detach(key.Head) {
		t.Fatal("expected both connected cold slots before exercising logical endpoint ownership")
	}
	if tx, err := graph.BeginEdgeCreate(t.Context(), []EdgeItem[string]{{Tail: key.Tail, Head: key.Head, Weight: 1}}, hlc.Timestamp{WallNs: 2}, 0); !errors.Is(err, ErrStoredVertexPutPreimage) || tx != nil {
		tx.Abort()
		t.Fatalf("Create accepted omitted endpoints before Vertex certification: %v/%v", tx, err)
	}
	if err := graph.CertifyStorageVertexTombstones(ctx); err != nil {
		t.Fatal(err)
	}
	checkApplied := func(wantCreated bool) {
		t.Helper()
		tailID, headID, ok := graph.edges.lookupIDs(key.Tail, key.Head)
		if !ok {
			t.Fatal("Create lost an existing dictionary reference")
		}
		wantTail, wantHead := uint32(1), uint32(2)
		if wantCreated {
			wantTail++
			wantHead++
		}
		if graph.dict.endpointReferences(tailID) != wantTail || graph.dict.endpointReferences(headID) != wantHead ||
			graph.edges.docFreq(headID) != int(wantHead-1) || graph.vertexCountLocked() != 3 {
			t.Fatal("Create reference counts, incoming degree or physical Vertex count drifted")
		}
		for _, endpoint := range []string{key.Tail, key.Head} {
			if _, _, present, _ := graph.vertices.PeekResident(endpoint); present {
				t.Fatalf("Create promoted connected endpoint %q", endpoint)
			}
		}
		if exists := graph.edges.bucket(key.Tail, key.Head) != nil; exists != wantCreated {
			t.Fatalf("applied Edge exists=%t, want %t", exists, wantCreated)
		}
	}
	begin := func(want CreateOutcome) *EdgeCreateTransaction[string, string] {
		t.Helper()
		tx, err := graph.BeginEdgeCreate(t.Context(), []EdgeItem[string]{{Tail: key.Tail, Head: key.Head, Weight: 3}}, hlc.Timestamp{WallNs: 2}, 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(tx.Abort)
		if got := tx.Result(); !slices.Equal(got, []CreateOutcome{want}) {
			t.Fatalf("logical Create result = %v, want %v", got, want)
		}
		return tx
	}
	now = deadline
	begin(CreateOutcomeEndpointNotLive).Abort()
	checkApplied(false)
	now = start
	stage := begin(CreateOutcomeCreatedAndLive)
	checkApplied(true)
	updateHead := func(vertex graphstore.Vertex[string]) {
		t.Helper()
		if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, writer graphstore.Writer) error {
			return rows.PutVertex(writer, gen, key.Head, vertex)
		}); err != nil {
			t.Fatal(err)
		}
	}
	publish := func(tx *EdgeCreateTransaction[string, string]) error {
		return db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, writer graphstore.Writer) error {
			return tx.StoreRows(ctx, rows, snap, writer, gen, StorageKeys[string]{Edges: []EdgeKey[string]{key}, SkipImplicitVertices: true})
		})
	}
	changed := head
	changed.Expiration = start
	updateHead(changed)
	var refusal *tarp.OpError
	if err := publish(stage); !errors.Is(err, graphstore.ErrGenerationChanged) || !errors.As(err, &refusal) || refusal.Outcome != tarp.NotApplied {
		t.Fatalf("Create published from obsolete endpoint lifetime: %v", err)
	}
	stage.Abort()
	checkApplied(false)
	updateHead(head)
	stage = begin(CreateOutcomeCreatedAndLive)
	if err := publish(stage); err != nil {
		t.Fatal(err)
	}
	graph.StoragePublished(StorageKeys[string]{Edges: []EdgeKey[string]{key}, SkipImplicitVertices: true})
	stage.Commit()
	checkApplied(true)
	checkRows := func(view *graphstore.ReadView, wantEdge bool, wantTail, wantHead graphstore.TopologyDegree) {
		t.Helper()
		for _, want := range []struct {
			key    string
			vertex graphstore.Vertex[string]
			degree graphstore.TopologyDegree
		}{{key.Tail, tail, wantTail}, {key.Head, head, wantHead}} {
			got, found, err := rows.GetVertex(view.Snapshot, view.Generation, want.key)
			if err != nil || !found || got != want.vertex {
				t.Fatalf("Create changed Vertex %q: %+v/%t/%v", want.key, got, found, err)
			}
			degree, err := rows.GetTopologyDegree(view.Snapshot, view.Generation, want.key)
			if err != nil || degree != want.degree {
				t.Fatalf("Vertex %q degree=%+v/%v, want %+v", want.key, degree, err, want.degree)
			}
		}
		got, err := rows.OrderedEdgeAt(ctx, view.Rows(), key, now)
		if err != nil || got.Found != wantEdge || wantEdge && got.Weight != 3 {
			t.Fatalf("durable Create read=%+v/%v, want present=%t", got, err, wantEdge)
		}
	}
	checkRows(old, false, graphstore.TopologyDegree{Out: 1}, graphstore.TopologyDegree{In: 1, Out: 1})
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		checkRows(view, true, graphstore.TopologyDegree{Out: 2}, graphstore.TopologyDegree{In: 2, Out: 1})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// A hidden resident write or unapplied physical topology is not the
	// certified logical endpoint even if its persisted Vertex is still live.
	graph.vertices.UpsertWithExpiration(key.Head, "pending", head.Expiration)
	items := []EdgeItem[string]{{Tail: key.Tail, Head: key.Head, Weight: 4}}
	if tx, err := graph.BeginEdgeCreate(t.Context(), items, hlc.Timestamp{WallNs: 3}, 0); !errors.Is(err, ErrStoredVertexPutPreimage) || tx != nil {
		tx.Abort()
		t.Fatalf("Create crossed a warm endpoint: %v/%v", tx, err)
	}
	graph.vertices.Detach(key.Head)
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, writer graphstore.Writer) error {
		unapplied := graphstore.EdgeKey[string]{Tail: "anchor", Head: key.Tail}
		return putTestResetEdge(rows, writer, gen, unapplied, graphstore.Edge{HLC: stamp}, graphstore.Source{Weight: 1, HLC: stamp})
	}); err != nil {
		t.Fatal(err)
	}
	if tx, err := graph.BeginEdgeCreate(t.Context(), items, hlc.Timestamp{WallNs: 3}, 0); !errors.Is(err, graphstore.ErrInvalidRow) || tx != nil {
		tx.Abort()
		t.Fatalf("Create admitted inconsistent endpoint incidence: %v/%v", tx, err)
	}
	checkApplied(true)
}

func TestOmittedVertexReadsAndExactLocalStages(t *testing.T) {
	t.Run("permanent", func(t *testing.T) { testOmittedVertexReadsAndExactLocalStages(t, false) })
	t.Run("finite", func(t *testing.T) { testOmittedVertexReadsAndExactLocalStages(t, true) })
}

func testOmittedVertexReadsAndExactLocalStages(t *testing.T, finite bool) {
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	clock := func(wall int64) hlc.Timestamp { return hlc.Timestamp{WallNs: wall} }
	original := map[string]graphstore.Vertex[string]{
		"live": {Value: "old live", HLC: clock(1)},
		"d4":   {Value: "old D4", HLC: clock(2)},
		"zero": {Value: "old zero"},
	}
	now := time.Now()
	deadline := now.Add(time.Hour)
	if finite {
		for key, row := range original {
			row.Expiration = deadline
			original[key] = row
		}
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		for key, row := range original {
			if err := rows.PutVertex(w, gen, key, row); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	graph := NewGraphCacheWithStaging[string, string](0)
	graph.applicationClock = func() time.Time { return now }
	if err := db.WithReadView(func(view *graphstore.ReadView) error { return graph.RestoreStorageForServing(ctx, rows, view) }); err != nil {
		t.Fatal(err)
	}
	if err := graph.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	graph.storage.omitsPermanentIsolatedVertices = true
	graph.storage.omitsFiniteIsolatedVertices = finite
	for key := range original {
		if !graph.vertices.Detach(key) {
			t.Fatalf("expected cold slot for %q", key)
		}
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Close() }()
	checkPoint := func(key, want string, present bool) {
		t.Helper()
		got, found, err := graph.ReadVertex(key)
		if err != nil || found != present || got != want {
			t.Fatalf("point %q = %q/%t/%v", key, got, found, err)
		}
	}
	checkBatch := func(keys, want []string) {
		t.Helper()
		var got []string
		if err := graph.VisitVertices(ctx, keys, func(_ string, v string, present bool) {
			if !present {
				v = "<absent>"
			}
			got = append(got, v)
		}); err != nil || !slices.Equal(got, want) {
			t.Fatalf("batch %q = %q/%v", keys, got, err)
		}
	}
	checkPoint("live", "old live", true)
	checkBatch([]string{"zero", "missing", "live", "zero"}, []string{"old zero", "<absent>", "old live", "old zero"})
	if finite {
		for _, sample := range []struct {
			at   time.Time
			live bool
		}{{deadline.Add(-time.Nanosecond), true}, {deadline, false}} {
			graph.mu.RLock()
			err := graph.visitStoredVerticesLocked(ctx, []string{"live", "zero"}, sample.at, func(key, value string, found bool) {
				if found != sample.live || found && value != original[key].Value {
					t.Errorf("omitted Vertex %q at %v = %q/%t, expected live=%t", key, sample.at, value, found, sample.live)
				}
			})
			graph.mu.RUnlock()
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	item := VertexItem[string, string]{Key: "live", Value: "new live"}
	skip, err := graph.BeginVertexPutContext(ctx, []VertexItem[string, string]{item}, clock(3), true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if out := skip.Result().Outcomes; !slices.Equal(out, []PutOutcome{PutOutcomeConditionNotMet}) {
		t.Fatalf("ifAbsent did not see checked live primary: %v", out)
	}
	skip.Abort()
	if finite {
		started := now
		now = deadline
		resurrect, err := graph.BeginVertexPutContext(ctx, []VertexItem[string, string]{item}, clock(3), true, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(resurrect.Abort)
		if out := resurrect.Result().Outcomes; !slices.Equal(out, []PutOutcome{PutOutcomeAppliedAndLive}) || graph.vertexCountLocked() != 3 {
			t.Fatalf("ifAbsent at deadline = %v/%d, want replacement of existing physical row", out, graph.vertexCountLocked())
		}
		resurrect.Abort()
		now = started
		checkPoint("live", "old live", true)
	}
	applyPut := func() *VertexPutTransaction[string, string] {
		t.Helper()
		tx, err := graph.BeginVertexPutContext(ctx, []VertexItem[string, string]{{Key: "live", Expiration: now.Add(-time.Second)}, item}, clock(3), false, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(tx.Abort)
		if out := tx.Result().Outcomes; !slices.Equal(out, []PutOutcome{PutOutcomeExpired, PutOutcomeAppliedAndLive}) ||
			graph.vertexCountLocked() != 3 {
			t.Fatalf("duplicate D3 then live recounted its old primary: %v", out)
		}
		return tx
	}
	put := applyPut()
	put.Abort()
	if graph.vertices.Count() != 0 || graph.VertexCount() != 3 {
		t.Fatal("rollback left a descriptor or altered the retained census")
	}
	checkPoint("live", "old live", true)
	put = applyPut()
	putScope := StorageKeys[string]{Vertices: []string{"live", "live"}}
	if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
		return put.StoreRows(ctx, rows, snap, w, gen, putScope)
	}); err != nil {
		t.Fatal(err)
	}
	put.StorageVerticesPublished(putScope)
	put.Commit()
	checkPoint("live", "new live", true)

	for _, key := range []string{"zero", "d4"} {
		floor := graphstore.Floor{}
		duplicates := []string{key, key}
		var stage *VertexDeleteTransaction[string, string]
		if key == "zero" {
			stage, err = graph.BeginStoredVertexDeleteWithoutTombstones(ctx, duplicates)
		} else {
			floor = graphstore.Floor{HLC: clock(4), Expiration: now.Add(time.Hour)}
			stage, err = graph.BeginVertexDeleteContext(ctx, duplicates, floor.HLC, floor.Expiration)
		}
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(stage.Abort)
		if out := stage.Result(); !slices.Equal(out, DeleteOutcomes{{Accepted: true, Existed: true}, {Accepted: true}}) {
			t.Fatalf("duplicate logical Delete results for %q = %v", key, out)
		}
		rejected := errors.New("reject exact staged Vertex removal")
		scope := StorageKeys[string]{Vertices: duplicates}
		if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
			if err := stage.StoreRows(ctx, rows, snap, w, gen, scope); err != nil {
				return err
			}
			return rejected
		}); !errors.Is(err, rejected) {
			t.Fatalf("staged rejection for %q = %v", key, err)
		}
		owner := stage.StoredAbsence()
		if key == "d4" {
			owner, err = stage.OwnRejectedTombstones(ctx, []string{key}, floor)
		}
		if err != nil || owner == nil {
			t.Fatalf("negative custody for %q = %v/%v", key, owner, err)
		}
		stage.Commit()
		checkPoint(key, "", false)
		checkBatch([]string{key, "live", key}, []string{"<absent>", "new live", "<absent>"})
		overlap, err := graph.BeginVertexPutContext(ctx, []VertexItem[string, string]{{Key: key, Value: "premature"}}, clock(5), false, nil)
		if overlap != nil {
			overlap.Abort()
		}
		if !errors.Is(err, ErrStoredVertexAbsencePending) {
			t.Fatalf("staged Put bypassed the pending Delete for %q: %v", key, err)
		}
		if err := db.WithReadView(func(view *graphstore.ReadView) error {
			return db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
				if key == "zero" {
					return owner.StoreRows(ctx, rows, snap, w, gen, scope)
				}
				return owner.StoreTerminalRows(ctx, view, rows, w, scope, floor)
			})
		}); err != nil {
			t.Fatal(err)
		}
		owner.StorageVerticesPublished(scope)
		checkPoint(key, "", false)
	}
	if stats := graph.CausalMetadataStats(); graph.StorageError() != nil || graph.VertexCount() != 1 ||
		graph.VertexHLCCount() != 0 || stats.VertexEntries != 2 {
		t.Fatalf("selected sparse census or causal accounting is inconsistent: %+v/%v", stats, graph.StorageError())
	}
	for key, want := range original {
		if got, present, err := rows.GetVertex(old.Snapshot, old.Generation, key); err != nil || !present ||
			got.Value != want.Value || got.HLC != want.HLC || !got.Expiration.Equal(want.Expiration) {
			t.Fatalf("old pin changed for %q: %+v/%t/%v", key, got, present, err)
		}
	}
	// The omission policy cannot treat an unrepresented finite Vertex as
	// a valid sparse positive or silently hide the inconsistent projection.
	graph.storage.omitsFiniteIsolatedVertices = false
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return rows.PutVertex(w, gen, "finite without slot", graphstore.Vertex[string]{Value: "finite", Expiration: now.Add(time.Hour)})
	}); err != nil {
		t.Fatal(err)
	}
	if _, found, err := graph.ReadVertex("finite without slot"); found || !errors.Is(err, graphstore.ErrInvalidRow) {
		t.Fatalf("ineligible missing finite slot = %t/%v", found, err)
	}
}

func TestCommittedEndpointIncidenceWithoutAdjacencyProjection(t *testing.T) {
	ctx := t.Context()
	graph, db, rows := newStoredEdgeReadTestGraph(t, time.Time{}, nil)
	if err := graph.CertifyStorageVertexTombstones(ctx); err != nil {
		t.Fatal(err)
	}
	if err := graph.CertifyStorageEdgeTombstones(ctx); err != nil {
		t.Fatal(err)
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := old.Close(); err != nil {
			t.Error(err)
		}
	})
	// Remove only the compatibility projections. The original selected Edge
	// still connects both endpoints and owns its physical topology.
	graph.mu.Lock()
	graph.removeEdgeBucketLocked("a", "b")
	graph.vertices.Detach("a")
	graph.vertices.Detach("b")
	_, resident := graph.dict.lookup("a")
	graph.mu.Unlock()
	if resident {
		t.Fatal("fixture retained the original endpoint reference")
	}

	item := EdgeItem[string]{Tail: "a", Head: "a", Weight: 3, ContribID: ContribID{1}, NoEndpointCreation: true}
	stage, err := graph.TryStoredEdgeAppend(ctx, []EdgeItem[string]{item}, hlc.Timestamp{WallNs: 2}, &WriteAdmission{RequireLiveEndpoints: true})
	if err != nil || stage == nil {
		t.Fatalf("protected Add with an unprojected incident Edge = %v/%v", stage, err)
	}
	t.Cleanup(stage.Abort)
	if got := stage.Result(); !slices.Equal(got, EdgeAddOutcomes{{Accepted: true, Effective: 3}}) {
		t.Fatalf("protected Add result = %v", got)
	}
	if _, _, present, _ := graph.vertices.PeekResident("a"); present {
		t.Fatal("protected Add promoted an already connected Vertex")
	}
	key := graphstore.EdgeKey[string]{Tail: "a", Head: "a"}
	keys := StorageKeys[string]{Edges: []EdgeKey[string]{EdgeKey[string](key)}, SkipImplicitVertices: true}
	if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, writer graphstore.Writer) error {
		return stage.StoreRows(ctx, rows, snap, writer, gen, keys)
	}); err != nil {
		t.Fatal(err)
	}
	graph.StoragePublished(keys)
	stage.Commit()
	if _, present, err := rows.GetEdge(old.Snapshot, old.Generation, key); err != nil || present {
		t.Fatalf("older pin observed Add = %t/%v", present, err)
	}
	if degree, err := rows.GetTopologyDegree(old.Snapshot, old.Generation, "a"); err != nil || degree != (graphstore.TopologyDegree{Out: 1}) {
		t.Fatalf("older pin incidence = %+v/%v", degree, err)
	}

	preparePut := func() *VertexPutTransaction[string, string] {
		t.Helper()
		put, err := graph.BeginGraphOnlyVertexPut(ctx, []VertexItem[string, string]{{Key: "b", Value: "updated"}}, hlc.Timestamp{WallNs: 3}, false, nil)
		if err != nil || put == nil {
			t.Fatalf("Vertex Put with an unprojected incoming Edge = %v/%v", put, err)
		}
		t.Cleanup(put.Abort)
		if got, found := put.stage.checkedVertexBefore["b"]; !found || got.degree != (graphstore.TopologyDegree{In: 1}) {
			t.Fatalf("Vertex Put did not retain the checked incoming degree: %+v/%t", got, found)
		}
		return put
	}
	vertexKeys := StorageKeys[string]{Vertices: []string{"b"}}
	publishPut := func(put *VertexPutTransaction[string, string]) error {
		return db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, writer graphstore.Writer) error {
			return put.StoreRows(ctx, rows, snap, writer, gen, vertexKeys)
		})
	}

	put := preparePut()
	drift := graphstore.EdgeKey[string]{Tail: "b", Head: "b"}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, writer graphstore.Writer) error {
		return rows.PutEdge(writer, gen, drift, graphstore.Edge{})
	}); err != nil {
		t.Fatal(err)
	}
	if err := publishPut(put); !errors.Is(err, ErrStoredVertexWriterPreimage) {
		t.Fatalf("Vertex Put selected after its endpoint degree changed: %v", err)
	}
	put.Abort()
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, writer graphstore.Writer) error {
		return rows.DeleteEdge(writer, gen, drift)
	}); err != nil {
		t.Fatal(err)
	}

	put = preparePut()
	if err := publishPut(put); err != nil {
		t.Fatal(err)
	}
	put.StorageVerticesPublished(vertexKeys)
	put.Commit()
	if got, found, err := graph.ReadVertex("b"); err != nil || !found || got != "updated" {
		t.Fatalf("new Vertex = %q/%t/%v", got, found, err)
	}
	if got, found, err := rows.GetVertex(old.Snapshot, old.Generation, "b"); err != nil || !found || got.Value != "" {
		t.Fatalf("older pin Vertex = %+v/%t/%v", got, found, err)
	}
}
