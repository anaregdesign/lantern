package graphcache

import (
	"encoding/binary"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestSparseSnapshotStorageCertifiesOmittedConnectedVertex(t *testing.T) {
	for _, mode := range []struct {
		name    string
		restore storageRestoreMode
	}{
		{name: "permanent sparse writer", restore: restoreStorageSparseStartup},
		{name: "finite sparse writer", restore: restoreStorageSparseStartup | restoreStorageOmitFinite},
	} {
		t.Run(mode.name, func(t *testing.T) {
			checkSparseSnapshotConnectedVertex(t, mode.restore)
		})
	}
}

func checkSparseSnapshotConnectedVertex(t *testing.T, mode storageRestoreMode) {
	t.Helper()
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
	at := time.Unix(200, 0).UTC()
	stamp := hlc.Timestamp{WallNs: 2}
	shape := graphstore.EdgeKey[string]{Tail: "middle", Head: "isolated"}
	original := graphstore.Vertex[string]{Value: "permanent bridge", HLC: stamp}
	oldEdge := graphstore.EdgeKey[string]{Tail: "anchor", Head: shape.Tail}
	floorKey := graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: "retired"}
	floor := graphstore.Floor{HLC: stamp, Expiration: at.Add(time.Hour)}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return errors.Join(
			rows.PutVertex(w, gen, shape.Tail, original),
			rows.PutVertex(w, gen, shape.Head, graphstore.Vertex[string]{Value: "isolated"}),
			rows.PutVertex(w, gen, oldEdge.Tail, graphstore.Vertex[string]{Value: "anchor"}),
			putTestResetEdge(rows, w, gen, oldEdge, graphstore.Edge{HLC: stamp}, graphstore.Source{HLC: stamp, Weight: 1}),
			rows.PutFloor(w, gen, floorKey, floor),
			rows.MarkSourceOrder(w, gen),
		)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	graph := NewGraphCacheWithStaging[string, string](0)
	graph.applicationClock = func() time.Time { return at }
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		return graph.restoreActiveStorage(ctx, rows, view, mode)
	}); err != nil {
		t.Fatal(err)
	}
	if err := graph.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	if err := graph.CertifyStorageVertexTombstones(ctx); err != nil {
		t.Fatal(err)
	}
	if err := graph.CertifyStorageEdgeTombstones(ctx); err != nil {
		t.Fatal(err)
	}
	if !graph.vertices.Detach(shape.Tail) {
		t.Fatal("test requires an omitted, already connected endpoint")
	}
	checkSlots := func(promoted bool) {
		t.Helper()
		_, _, present, _ := graph.vertices.PeekResident(shape.Tail)
		_, expiry, isolated, cold := graph.vertices.PeekResident(shape.Head)
		if present || isolated != promoted || promoted && (!cold || !expiry.IsZero()) ||
			graph.vertexCountLocked() != 3 || (graph.edges.bucket(shape.Tail, shape.Head) != nil) != promoted {
			t.Fatal("Snapshot changed endpoint custody outside the selected new bucket")
		}
	}
	checkSlots(false)
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	base, err := graph.CertifyColdVertexSnapshotBase(ctx, rows, old)
	if err != nil || !base.CanReuseSparseColdProjection(old) {
		t.Fatalf("cannot certify the connected omission: %v/%v", base, err)
	}
	exported, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer exported.Abort()
	if err := graph.WriteStorageGeneration(ctx, rows, exported); err != nil {
		t.Fatal(err)
	}
	checkSlots(false)
	if err := exported.BuildTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	if err := exported.InspectBase(ctx, func(active *graphstore.ReadView, staged graphstore.GenerationRows) error {
		equal, err := staged.VisitRecordsComparingGraph(ctx, active.Rows(), func(tarp.Entry) {})
		if err != nil || !equal {
			t.Fatalf("export changed Vertex, floor or Edge rows: equal=%t/%v", equal, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	exported.Abort()

	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	replay, eligible, err := BeginVertexGraphSnapshot(ctx, rows, target, at, base)
	if err != nil || !eligible {
		t.Fatalf("cannot begin exact Snapshot merge: %t/%v", eligible, err)
	}
	defer func() { _ = replay.Close() }()
	if err := replay.Seed(graph); err != nil {
		t.Fatal(err)
	}
	sourceID := graphstore.SourceID{ContribID: [24]byte{9}}
	source := graphstore.Source{Weight: 7, HLC: stamp}
	if err := replay.Edge(EdgeKey[string](shape), true, func(yield func(SnapshotContribution) error) error {
		return yield(SnapshotContribution{ContribID: sourceID.ContribID, Weight: source.Weight, HLC: source.HLC})
	}); err != nil {
		t.Fatal(err)
	}
	if err := replay.Finish(); err != nil {
		t.Fatal(err)
	}
	if err := target.BuildTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	if err := rows.SealStagedGraph(ctx, target, at); err != nil {
		t.Fatal(err)
	}
	var insertion *graphstore.SnapshotEdgeInsertions[string]
	var plan *SparseSnapshotEdgeInsertion[string, string]
	if err := target.InspectBase(ctx, func(active *graphstore.ReadView, staged graphstore.GenerationRows) error {
		edits, changed, err := replay.CompareProtectedGraphInsertions(active.Rows(), staged)
		if err != nil || !changed || edits == nil || edits.Insertions == nil {
			t.Fatalf("exact protected Source proof = %v/%t/%v", edits, changed, err)
		}
		insertion = edits.Insertions
		plan, err = graph.PrepareSparseSnapshotEdgeInsertion(ctx, active, base, target, edits)
		return err
	}); err != nil || plan == nil {
		t.Fatalf("sparse first Edge proof = %v/%v", plan, err)
	}
	candidate := graph.NewStorageSnapshotCandidate()
	graph.vertexBarrierEdits = map[string]hlc.Timestamp{shape.Tail: {WallNs: 4}}
	if stage, err := plan.Begin(ctx, graph, candidate, target, insertion); !errors.Is(err, graphstore.ErrGenerationChanged) || stage != nil ||
		graph.StorageError() != nil {
		stage.Abort()
		t.Fatalf("pending Vertex floor authorized reuse: %v/%v", stage, err)
	}
	graph.vertexBarrierEdits = nil
	checkSlots(false)

	stage, err := plan.Begin(ctx, graph, candidate, target, insertion)
	if err != nil {
		t.Fatal(err)
	}
	refused := errors.New("selector refused sparse insertion")
	unselected, ok, err := target.PublishAndPinSealedGraph(ctx, func(_, _ uint64, _ *tarp.Snapshot) error { return refused })
	stage.Abort()
	if !errors.Is(err, refused) || ok || unselected != nil || db.CommittedRevision() != old.Revision {
		t.Fatalf("definite refusal selected a different cut: %v", err)
	}
	checkSlots(false)
	stage, err = plan.Begin(ctx, graph, candidate, target, insertion)
	if err != nil {
		t.Fatal(err)
	}
	defer stage.Abort()
	previous := graph.AppliedTombstoneWitnesses()
	selected, ok, err := target.PublishAndPinSealedGraph(ctx, nil)
	if err != nil || !ok {
		t.Fatalf("selector retry = %t/%v", ok, err)
	}
	t.Cleanup(func() { _ = selected.Close() })
	stage.CommitStorageGeneration()
	vertexWitness, err := selected.VertexTombstoneWitness(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := graph.StorageVertexTombstoneGenerationPublished(previous.Vertex, vertexWitness); err != nil {
		t.Fatal(err)
	}
	edgeWitness, err := selected.EdgeTombstoneWitness(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := graph.StorageEdgeTombstonesPublished(previous.Edge, edgeWitness); err != nil {
		t.Fatal(err)
	}
	checkSlots(true)
	if value, found, err := graph.ReadVertex(shape.Tail); err != nil || !found || value != original.Value {
		t.Fatalf("selected omitted endpoint = %q/%t/%v", value, found, err)
	}
	if stale, err := graph.BeginEquivalentStorageGenerationInstall(candidate, base); !errors.Is(err, graphstore.ErrGenerationChanged) || stale != nil {
		stale.Abort()
		t.Fatalf("old reusable pin authorized another selection: %v", err)
	}
	if matches, err := graph.MatchesStorageGeneration(ctx, rows, old); err != nil || matches || graph.StorageError() != nil {
		t.Fatalf("comparison accepted an old pin or fenced the current cut: %t/%v", matches, err)
	}
	checkPinned := func(view *graphstore.ReadView, selected bool) {
		t.Helper()
		got, found, err := rows.GetVertex(view.Snapshot, view.Generation, shape.Tail)
		if err != nil || !found || got != original {
			t.Fatalf("retained primary = %+v/%t/%v", got, found, err)
		}
		retired, found, err := rows.GetFloor(view.Snapshot, view.Generation, floorKey)
		if err != nil || !found || retired.HLC != floor.HLC || !retired.Expiration.Equal(floor.Expiration) {
			t.Fatalf("retained floor = %+v/%t/%v", retired, found, err)
		}
		want := graphstore.TopologyDegree{In: 1}
		if selected {
			want.Out = 1
		}
		if degree, err := rows.GetTopologyDegree(view.Snapshot, view.Generation, shape.Tail); err != nil || degree != want {
			t.Fatalf("retained endpoint incidence = %+v/%v, want %+v", degree, err, want)
		}
		if got, found, err := rows.GetSource(view.Snapshot, view.Generation, shape, sourceID); err != nil ||
			found != selected || selected && !got.Equal(source) {
			t.Fatalf("inserted Source = %+v/%t/%v", got, found, err)
		}
	}
	checkPinned(old, false)
	checkPinned(selected, true)
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, writer graphstore.Writer) error {
		stale := graphstore.EdgeKey[string]{Tail: shape.Tail, Head: oldEdge.Tail}
		return putTestResetEdge(rows, writer, gen, stale, graphstore.Edge{HLC: stamp}, graphstore.Source{HLC: stamp, Weight: 1})
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		probe, err := graph.CertifyColdVertexSnapshotBase(ctx, rows, view)
		if !errors.Is(err, graphstore.ErrInvalidRow) || probe != nil || graph.StorageError() != nil {
			t.Fatalf("optional reuse did not decline unsettled incidence safely: %v/%v", probe, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestSnapshotAddedSourceProofIsBoundedAndRejectsUnsupportedChanges(t *testing.T) {
	good := graphstore.SourceEntry{ID: graphstore.SourceID{ContribID: [24]byte{1}}}
	key := EdgeKey[string]{Tail: "tail", Head: "head"}
	at := time.Unix(1, 0)
	for _, tc := range []struct {
		name              string
		row               graphstore.SourceEntry
		originalProtected bool
		want              bool
	}{
		{name: "explicit permanent in existing protected bucket", originalProtected: true, row: good, want: true},
		{name: "implicit or new bucket", row: good},
		{name: "reset Source", originalProtected: true},
		{name: "live finite Source", originalProtected: true, want: true,
			row: graphstore.SourceEntry{ID: good.ID, Source: graphstore.Source{Expiration: at.Add(time.Nanosecond)}}},
		{name: "Source elapsed at equality", originalProtected: true,
			row: graphstore.SourceEntry{ID: good.ID, Source: graphstore.Source{Expiration: at}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := VertexGraphSnapshot[string, string]{addedSources: &snapshotAddedSources[string]{}, now: at}
			s.recordAddedSource(key, tc.row, tc.originalProtected, true)
			if (s.addedSources != nil) != tc.want {
				t.Fatalf("eligible = %t, want %t", s.addedSources != nil, tc.want)
			}
		})
	}
	t.Run("identities are unique per bucket", func(t *testing.T) {
		s := VertexGraphSnapshot[string, string]{addedSources: &snapshotAddedSources[string]{}}
		other := EdgeKey[string]{Tail: "other", Head: key.Head}
		s.recordAddedSource(key, good, true, true)
		s.recordAddedSource(other, good, true, true)
		s.recordAddedSource(key, graphstore.SourceEntry{ID: graphstore.SourceID{ContribID: [24]byte{2}}}, true, true)
		if s.addedSources == nil || len(s.addedSources.sources) != 3 ||
			s.addedSources.counts[key] != 2 || s.addedSources.counts[other] != 1 {
			t.Fatal("proof did not retain three distinct Edge and Source combinations")
		}
		s.recordAddedSource(key, good, true, true)
		if s.addedSources != nil {
			t.Fatal("duplicate Source identity within the same bucket retained the proof")
		}
	})
	t.Run("Source limit includes a single bucket", func(t *testing.T) {
		s := VertexGraphSnapshot[string, string]{addedSources: &snapshotAddedSources[string]{}}
		for i := range maxSnapshotAddedSources {
			var id [24]byte
			binary.BigEndian.PutUint64(id[:8], uint64(i+1))
			s.recordAddedSource(key, graphstore.SourceEntry{ID: graphstore.SourceID{ContribID: id}}, true, true)
		}
		if s.addedSources == nil || s.addedSources.counts[key] != maxSnapshotAddedSources {
			t.Fatal("bounded proof disabled below its Source limit")
		}
		s.recordAddedSource(EdgeKey[string]{Tail: "other", Head: key.Head}, good, true, true)
		if s.addedSources != nil {
			t.Fatal("proof remained eligible above its total Source limit")
		}
	})
	t.Run("endpoint byte limit includes every Source", func(t *testing.T) {
		key := EdgeKey[string]{Tail: strings.Repeat("k", maxSnapshotAddedBytes/2-1), Head: "h"}
		s := VertexGraphSnapshot[string, string]{addedSources: &snapshotAddedSources[string]{}}
		for i := byte(1); i <= 2; i++ {
			s.recordAddedSource(key, graphstore.SourceEntry{ID: graphstore.SourceID{ContribID: [24]byte{i}}}, true, true)
		}
		if s.addedSources == nil || s.addedSources.bytes != maxSnapshotAddedBytes {
			t.Fatal("proof did not use the exact byte budget")
		}
		s.recordAddedSource(key, graphstore.SourceEntry{ID: graphstore.SourceID{ContribID: [24]byte{3}}}, true, true)
		if s.addedSources != nil {
			t.Fatal("proof remained eligible above its key byte limit")
		}
	})
}
