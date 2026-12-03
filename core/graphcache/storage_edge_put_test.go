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

func TestCertifiedProtectedEdgePutUsesLogicalEndpoints(t *testing.T) {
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
	now := time.Unix(100, 0).UTC()
	initial := hlc.Timestamp{WallNs: 1}
	key := EdgeKey[string]{Tail: "tail", Head: "head"}
	dangling := EdgeKey[string]{Tail: key.Head, Head: "missing"}
	tail := graphstore.Vertex[string]{Value: "tail value", HLC: initial}
	head := graphstore.Vertex[string]{Value: "head value", HLC: initial, Expiration: now.Add(time.Hour)}
	physical := graphstore.EdgeKey[string](key)
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return errors.Join(
			rows.PutVertex(w, gen, key.Tail, tail),
			rows.PutVertex(w, gen, key.Head, head),
			putTestResetEdge(rows, w, gen, physical, graphstore.Edge{HLC: initial}, graphstore.Source{HLC: initial, Weight: 1}),
			putTestResetEdge(rows, w, gen, graphstore.EdgeKey[string]{Tail: key.Tail, Head: key.Tail}, graphstore.Edge{HLC: initial}, graphstore.Source{HLC: initial, Weight: 2}),
			putTestResetEdge(rows, w, gen, graphstore.EdgeKey[string]{Tail: key.Head, Head: key.Head}, graphstore.Edge{HLC: initial}, graphstore.Source{HLC: initial, Weight: 3}),
			rows.MarkSourceOrder(w, gen),
		)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	graph := NewGraphCacheWithStaging[string, string](0)
	graph.RetainDanglingEdgeHistory()
	graph.applicationClock = func() time.Time { return now }
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		return graph.RestoreGraphOnlyStorageForServing(ctx, rows, view)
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
	if !graph.vertices.Detach(key.Tail) || !graph.vertices.Detach(key.Head) {
		t.Fatal("expected both connected Vertex slots to be present before the test omission")
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	checkNoSlots := func() {
		t.Helper()
		for _, endpoint := range []string{key.Tail, key.Head, dangling.Head} {
			if _, _, resident, _ := graph.vertices.PeekResident(endpoint); resident {
				t.Fatalf("protected Put installed a descriptor for %q", endpoint)
			}
		}
		if graph.vertexCountLocked() != 2 {
			t.Fatal("protected Put changed Vertex membership")
		}
	}
	live := EdgeItem[string]{Tail: key.Tail, Head: key.Head, Weight: 4, NoEndpointCreation: true}
	expired := live
	expired.Expiration = now
	last := live
	last.Weight = 7
	late := EdgeItem[string]{Tail: dangling.Tail, Head: dangling.Head, Weight: 9, NoEndpointCreation: true}
	stamp := hlc.Timestamp{WallNs: 2}
	requireLive := &WriteAdmission{RequireLiveEndpoints: true}
	if _, _, err := graph.PutEdgesCapturingStorageEffectsOnCleanCut(ctx, []EdgeItem[string]{live, late}, stamp, requireLive, true); !errors.Is(err, ErrEdgeEndpointNotLive) ||
		graph.StorageError() != nil {
		t.Fatalf("local batch used the missing endpoint or fenced storage: %v", err)
	}
	checkNoSlots()
	result, effects, err := graph.PutEdgesCapturingStorageEffectsOnCleanCut(ctx, []EdgeItem[string]{live, expired, last}, stamp, requireLive, true)
	if err != nil || !slices.Equal(result, []PutOutcome{PutOutcomeAppliedAndLive, PutOutcomeExpired, PutOutcomeAppliedAndLive}) ||
		len(effects.Removals.protectedEndpoints) != 2 || len(effects.EndpointRevivals) != 0 {
		t.Fatalf("ordered protected Puts = %v/%v, effects %+v", result, err, effects)
	}
	checkNoSlots()
	publish := func(edge EdgeKey[string], effects EdgePutStorageEffects[string], refuse error) error {
		t.Helper()
		scope := StorageKeys[string]{Edges: []EdgeKey[string]{edge}, SkipImplicitVertices: true, EdgeRemovals: effects.Removals}
		expected := graph.AppliedTombstoneWitnesses()
		published, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, snap *tarp.Snapshot, writer graphstore.Writer) error {
			if err := graph.StoreRows(ctx, rows, snap, writer, gen, scope); err != nil {
				return err
			}
			return refuse
		}, nil, expected)
		if err != nil {
			return err
		}
		if err := graph.StorageEdgeWritePublished(expected.Edge, published.Edge, scope); err != nil {
			return err
		}
		graph.StoragePublished(scope)
		return nil
	}
	readSource := func(view *graphstore.ReadView, edge EdgeKey[string], stamp hlc.Timestamp, weight float32) {
		t.Helper()
		source, found, err := rows.GetSource(view.Snapshot, view.Generation, graphstore.EdgeKey[string](edge), graphstore.SourceID{})
		if err != nil || !found || source.HLC != stamp || source.Weight != weight {
			t.Fatalf("Reset Source for %+v = %+v/%t/%v, want HLC %v weight %v", edge, source, found, err, stamp, weight)
		}
	}
	refused := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("selector refused Put")}
	if err := publish(key, effects, refused); !errors.Is(err, refused) {
		t.Fatalf("selection did not reach definite refusal: %v", err)
	}
	putHead := func(value graphstore.Vertex[string]) {
		t.Helper()
		if err := db.UpdateRows(ctx, func(g uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
			return rows.PutVertex(w, g, key.Head, value)
		}); err != nil {
			t.Fatal(err)
		}
	}
	changed := head
	changed.Expiration = head.Expiration.Add(time.Hour)
	putHead(changed)
	var opErr *tarp.OpError
	if err := publish(key, effects, nil); !errors.Is(err, graphstore.ErrGenerationChanged) ||
		!errors.As(err, &opErr) || opErr.Outcome != tarp.NotApplied || graph.StorageError() != nil {
		t.Fatalf("stale endpoint proof selected rows or fenced storage: %v", err)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		readSource(view, key, initial, 1)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	putHead(head)
	now = head.Expiration
	if err := publish(key, effects, nil); err != nil {
		t.Fatal(err)
	}
	checkNoSlots()
	if _, _, err := graph.PutEdgesCapturingStorageEffectsOnCleanCut(ctx, []EdgeItem[string]{live}, hlc.Timestamp{WallNs: 3}, requireLive, true); !errors.Is(err, ErrEdgeEndpointNotLive) {
		t.Fatalf("local Put treated the endpoint as live at its deadline: %v", err)
	}
	lateStamp := hlc.Timestamp{WallNs: 3}
	result, effects, err = graph.PutEdgesCapturingStorageEffectsOnCleanCut(ctx, []EdgeItem[string]{late}, lateStamp, nil, false)
	if err != nil || !slices.Equal(result, []PutOutcome{PutOutcomeAppliedAndLive}) || len(effects.EndpointRevivals) != 0 {
		t.Fatalf("accepted late protected peer Put = %v/%v, effects %+v", result, err, effects)
	}
	if err := db.UpdateRows(ctx, func(g uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return rows.PutVertex(w, g, dangling.Head, tail)
	}); err != nil {
		t.Fatal(err)
	}
	if err := publish(dangling, effects, nil); !errors.Is(err, graphstore.ErrGenerationChanged) ||
		!errors.As(err, &opErr) || opErr.Outcome != tarp.NotApplied {
		t.Fatalf("protected peer Put reused obsolete endpoint absence: %v", err)
	}
	if err := db.UpdateRows(ctx, func(g uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return rows.DeleteVertex(w, g, dangling.Head)
	}); err != nil {
		t.Fatal(err)
	}
	if err := publish(dangling, effects, nil); err != nil {
		t.Fatal(err)
	}
	checkNoSlots()
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		readSource(view, key, stamp, last.Weight)
		readSource(view, dangling, lateStamp, late.Weight)
		for name, want := range map[string]graphstore.Vertex[string]{key.Tail: tail, key.Head: head} {
			if got, present, err := rows.GetVertex(view.Snapshot, view.Generation, name); err != nil || !present || got != want {
				t.Fatalf("protected Put changed %q = %+v/%t/%v", name, got, present, err)
			}
		}
		if _, present, err := rows.GetVertex(view.Snapshot, view.Generation, dangling.Head); err != nil || present {
			t.Fatalf("protected peer Put created the missing endpoint = %t/%v", present, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	readSource(old, key, initial, 1)
	if err := rows.VerifyNoEdgeRows(ctx, old.Snapshot, old.Generation, graphstore.EdgeKey[string](dangling)); err != nil {
		t.Fatalf("old pin observed the late peer Put: %v", err)
	}
	graph.storage.vertexD4.Store(nil)
	if _, _, err := graph.PutEdgesCapturingStorageEffectsOnCleanCut(ctx, []EdgeItem[string]{late}, hlc.Timestamp{WallNs: 4}, nil, false); !errors.Is(err, graphstore.ErrInvalidRow) {
		t.Fatalf("protected Put applied without a certified Vertex cut: %v", err)
	}
}
