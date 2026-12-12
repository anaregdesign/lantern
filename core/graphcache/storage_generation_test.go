package graphcache

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestStorageChunkStagesVertexPairsAndLargeRow(t *testing.T) {
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateRows(ctx, func(g uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return rows.PutVertex(w, g, "a", graphstore.Vertex[string]{Value: "active"})
	}); err != nil {
		t.Fatal(err)
	}

	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	chunk := target.NewBatch(ctx, 512, 4<<20)
	payload := strings.Repeat("s", 1<<20)
	put := func(key, value string) {
		t.Helper()
		chunk.Check(rows.PutVertex(chunk, target.ID(), key, graphstore.Vertex[string]{Value: value}))
		if chunk.Err() != nil {
			t.Fatal(chunk.Err())
		}
	}
	for _, key := range []string{"a", "b", "c"} {
		put(key, payload)
	}
	// Each encoded value exceeds 1 MiB and has its own projection row.
	checkHidden := func(exists bool) {
		t.Helper()
		err := target.Inspect(ctx, func(_, staged graphstore.GenerationRows) error {
			_, found, err := rows.VertexAt(staged, "a", time.Time{})
			if err == nil && found != exists {
				t.Fatalf("first Vertex reached hidden storage = %v, want %v", found, exists)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	checkHidden(false)
	put("d", payload)
	checkHidden(true)
	large := strings.Repeat("l", 5<<20)
	put("large", large)
	if err := chunk.Flush(); err != nil {
		t.Fatal(err)
	}

	check := func(view *graphstore.ReadView, key, want string) {
		t.Helper()
		got, found, err := rows.GetVertex(view.Snapshot, view.Generation, key)
		if err != nil || !found || got.Value != want {
			t.Fatalf("Vertex %q: length=%d, found=%t, err=%v; want %d matching bytes", key, len(got.Value), found, err, len(want))
		}
		if live, err := rows.HasVertexAt(view.Rows(), key, time.Time{}); err != nil || !live {
			t.Fatalf("Vertex projection %q: live=%t, err=%v", key, live, err)
		}
	}
	before, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer before.Close()
	if before.Generation == target.ID() || before.Revision != 1 {
		t.Fatalf("staging changed the active cut: generation=%d, revision=%d", before.Generation, before.Revision)
	}
	check(before, "a", "active")
	if _, found, err := rows.GetVertex(before.Snapshot, before.Generation, "large"); err != nil || found {
		t.Fatalf("hidden Vertex visible before publication: found=%t, err=%v", found, err)
	}

	if err := target.Publish(ctx, nil); err != nil {
		t.Fatal(err)
	}
	after, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer after.Close()
	if after.Generation != target.ID() || after.Revision != before.Revision+1 {
		t.Fatalf("unexpected published cut: generation=%d, revision=%d", after.Generation, after.Revision)
	}
	for _, key := range []string{"a", "b", "c", "d"} {
		check(after, key, payload)
	}
	check(after, "large", large)
	check(before, "a", "active")
}

func TestWriteStorageGenerationStagesIncomingEdgeIndex(t *testing.T) {
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		if err := rows.PutEdge(w, gen, graphstore.EdgeKey[string]{Tail: "old", Head: "東"}, graphstore.Edge{}); err != nil {
			return err
		}
		return rows.MarkIncomingEdgeIndex(w, gen)
	}); err != nil {
		t.Fatal(err)
	}
	before, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer before.Close()

	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	const head = "東"
	candidate := NewGraphCache[string, string](time.Hour)
	candidate.PutEdgeWithExpiration("z", head, 3, time.Time{})
	candidate.PutEdgeWithExpiration("a\x00", head, 2, time.Time{})
	if err := candidate.WriteStorageGeneration(ctx, rows, target); err != nil {
		t.Fatal(err)
	}
	check := func(snap *tarp.Snapshot, gen uint64, want ...string) {
		t.Helper()
		if ready, err := rows.HasIncomingEdgeIndex(snap, gen); !ready || err != nil {
			t.Fatalf("generation %d incoming readiness = %v, %v", gen, ready, err)
		}
		var got []string
		for key, err := range rows.IncomingEdges(ctx, snap, gen, head) {
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, key.Tail)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("incoming %q in generation %d = %q, want %q", head, gen, got, want)
		}
	}
	if err := target.Publish(ctx, func(active, staged uint64, snap *tarp.Snapshot) error {
		check(snap, active, "old")
		check(snap, staged, "a\x00", "z")
		if stats, ready, err := rows.GetTopologyStats(snap, staged); err != nil || !ready || stats.Edges != 2 || stats.NonemptyTails != 2 {
			t.Fatalf("staged topology = %+v, ready=%t, err=%v", stats, ready, err)
		}
		if degree, err := rows.GetTopologyDegree(snap, staged, head); err != nil || degree.In != 2 || degree.Out != 0 {
			t.Fatalf("staged head degree = %+v, err=%v", degree, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	check(before.Snapshot, before.Generation, "old")
	if err := db.WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
		check(snap, gen, "a\x00", "z")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestWriteStorageGenerationRejectsUnselectedDetachedSource(t *testing.T) {
	ctx := t.Context()
	source, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	staged, err := source.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer staged.Abort()
	if err := staged.Apply(func(g uint64, w graphstore.Writer) error {
		return errors.Join(rows.MarkIncomingEdgeIndex(w, g), rows.MarkSourceOrder(w, g))
	}); err != nil {
		t.Fatal(err)
	}
	if err := staged.BuildTopologyStats(ctx); err != nil {
		t.Fatal(err)
	}
	c := NewGraphCacheWithStaging[string, string](time.Hour)
	if err := c.restoreStagedTestGraph(ctx, rows, staged, time.Unix(100, 0)); err != nil {
		t.Fatal(err)
	}
	other, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{2})
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	dest, err := other.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer dest.Abort()
	if err := c.WriteStorageGeneration(ctx, rows, dest); !errors.Is(err, graphstore.ErrGenerationChanged) {
		t.Fatalf("empty, unselected source unexpectedly copied: %v", err)
	}
	if err := c.StorageError(); !errors.Is(err, graphstore.ErrGenerationChanged) {
		t.Fatalf("wrong storage cut did not fence the projection: %v", err)
	}
	if err := dest.Inspect(ctx, func(_, staged graphstore.GenerationRows) error {
		for _, err := range staged.Records(ctx) {
			if err != nil {
				return err
			}
			t.Fatal("storage source refusal wrote to the destination")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestWriteStorageGenerationUsesPinnedColdVertexRows(t *testing.T) {
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(4000, 0)
	deadline := now.Add(time.Second)
	oldStamp := hlc.Timestamp{WallNs: 5, NodeID: hlc.NodeID{1}}
	warmStamp := hlc.Timestamp{WallNs: 6, NodeID: hlc.NodeID{2}}
	initial := map[string]graphstore.Vertex[string]{
		"cold":    {Value: "retained cold payload", HLC: oldStamp},
		"warm":    {Value: "old durable payload", HLC: oldStamp},
		"expired": {Value: "elapsed cold payload", HLC: oldStamp, Expiration: deadline},
		"deleted": {Value: "committed nil-clock payload"},
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		for key, vertex := range initial {
			if err := rows.PutVertex(w, gen, key, vertex); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	c := NewGraphCacheWithStaging[string, string](time.Hour)
	c.applicationClock = func() time.Time { return now }
	if err := c.RestoreStorage(ctx, rows, old); err != nil {
		t.Fatal(err)
	}
	// A verified overwrite accepts from readable cold metadata. Its warm
	// postimage must not require the superseded primary envelope to decode.
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return rows.PutVertex(&corruptVertexRowWriter{Writer: w, corruptAt: 1}, gen, "warm", initial["warm"])
	}); err != nil {
		t.Fatal(err)
	}
	if !c.PutVertexWithExpirationHLC("warm", "applied pending payload", time.Time{}, warmStamp) {
		t.Fatal("warm pending replacement was rejected")
	}
	if !c.PutVertexWithExpirationHLC("new", "applied fresh payload", deadline.Add(time.Hour), warmStamp) {
		t.Fatal("warm pending insertion was rejected")
	}
	if !c.DeleteVertex("deleted") {
		t.Fatal("applied zero-clock Delete did not remove its slot")
	}
	// The cold copy must succeed without a second hydration cut or a hot HLC.
	delete(c.vertexHLC, "cold")
	delete(c.vertexHLC, "expired")
	loads := 0
	c.vertices.SetValueLoader(func(key string, exp time.Time) (string, error) {
		loads++
		return c.storage.vertex(key, exp)
	})
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	now = deadline
	if err := c.WriteStorageGeneration(ctx, rows, target); err != nil {
		t.Fatal(err)
	}
	if loads != 0 {
		t.Fatalf("generation copy reopened %d per-key Vertex hydration cuts", loads)
	}
	// The applied graph keeps its expiry floor even while the target is hidden.
	if c.vertices.HasAt("expired", deadline.Add(-time.Nanosecond)) || c.vertexCausalBarriers["expired"] != oldStamp {
		t.Fatal("copy lost the existing source expiry fence across clock rollback")
	}
	assertStaged := func(staged uint64, snap *tarp.Snapshot) {
		t.Helper()
		for key, want := range map[string]graphstore.Vertex[string]{
			"cold": initial["cold"],
			"warm": {Value: "applied pending payload", HLC: warmStamp},
			"new":  {Value: "applied fresh payload", HLC: warmStamp, Expiration: deadline.Add(time.Hour).UTC()},
		} {
			got, found, err := rows.GetVertex(snap, staged, key)
			if err != nil || !found || got != want {
				t.Fatalf("staged %s = %+v/%t/%v, want %+v", key, got, found, err, want)
			}
			raw, found, err := rows.GetVertexBytes(snap, staged, key)
			if err != nil || !found || string(raw.Value) != want.Value || raw.HLC != want.HLC || !raw.Expiration.Equal(want.Expiration) {
				t.Fatalf("staged raw %s = %+v/%t/%v, want %+v", key, raw, found, err, want)
			}
		}
		for _, key := range []string{"expired", "deleted"} {
			if _, found, err := rows.GetVertex(snap, staged, key); err != nil || found {
				t.Fatalf("staged invisible Vertex %s: %t/%v", key, found, err)
			}
		}
		for _, kind := range []graphstore.FloorKind{graphstore.VertexBarrier, graphstore.VertexTombstone} {
			if _, found, err := rows.GetFloor(snap, staged, graphstore.FloorKey[string]{Kind: kind, Key: "deleted"}); err != nil || found {
				t.Fatalf("applied zero-clock Delete gained floor %d: %t/%v", kind, found, err)
			}
		}
		floor, found, err := rows.GetFloor(snap, staged, graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: "expired"})
		if err != nil || !found || floor != (graphstore.Floor{HLC: oldStamp}) {
			t.Fatalf("staged expiry floor = %+v/%t/%v", floor, found, err)
		}
	}
	refused := errors.New("selector refused the staged graph")
	if err := target.Publish(ctx, func(_, staged uint64, snap *tarp.Snapshot) error {
		assertStaged(staged, snap)
		return refused
	}); !errors.Is(err, refused) {
		t.Fatalf("unexpected selector result: %v", err)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		if view.Generation != old.Generation || view.Revision != old.Revision+1 {
			t.Fatalf("refused selection switched the cut: got %d/%d want %d/%d", view.Generation, view.Revision, old.Generation, old.Revision+1)
		}
		if _, found, err := rows.GetVertex(view.Snapshot, view.Generation, "warm"); found || !errors.Is(err, graphstore.ErrInvalidRow) {
			t.Fatalf("refused selection altered the superseded primary row: %t/%v", found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := target.Publish(ctx, func(_, staged uint64, snap *tarp.Snapshot) error {
		assertStaged(staged, snap)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"warm", "deleted"} {
		if got, found, err := rows.GetVertex(old.Snapshot, old.Generation, key); err != nil || !found || got != initial[key] {
			t.Fatalf("old pin lost original committed %s payload: %+v/%t/%v", key, got, found, err)
		}
	}
}

func TestWriteStorageGenerationRejectsLostColdVertexPreimage(t *testing.T) {
	for _, tc := range []string{"Missing", "ChangedDeadline", "MalformedProjection", "Canceled"} {
		t.Run(tc, func(t *testing.T) {
			ctx := t.Context()
			db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
			if err != nil {
				t.Fatal(err)
			}
			const key = "z-cold"
			now := time.Unix(4000, 0).UTC()
			original := graphstore.Vertex[string]{Value: "committed", Expiration: now.Add(time.Hour)}
			write := func(value graphstore.Vertex[string]) error {
				return db.UpdateRows(ctx, func(g uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
					return rows.PutVertex(w, g, key, value)
				})
			}
			if err := write(original); err != nil {
				t.Fatal(err)
			}
			if tc == "MalformedProjection" {
				// Valid ordered predecessors force a hidden chunk to flush
				// before the corrupt tail is encountered.
				if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
					for i := range 257 {
						if err := rows.PutVertex(w, gen, fmt.Sprintf("a/%03d", i), original); err != nil {
							return err
						}
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			old, err := db.Read()
			if err != nil {
				t.Fatal(err)
			}
			defer old.Close()
			c := NewGraphCacheWithStaging[string, string](time.Hour)
			c.applicationClock = func() time.Time { return now }
			if err := c.RestoreStorage(ctx, rows, old); err != nil {
				t.Fatal(err)
			}
			switch tc {
			case "Missing":
				if err := db.UpdateRows(ctx, func(g uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
					return rows.DeleteVertex(w, g, key)
				}); err != nil {
					t.Fatal(err)
				}
			case "ChangedDeadline":
				edited := original
				edited.Expiration = now.Add(2 * time.Hour)
				if err := write(edited); err != nil {
					t.Fatal(err)
				}
			case "MalformedProjection":
				if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
					return rows.PutVertex(&corruptVertexRowWriter{Writer: w, corruptAt: 2}, gen, key, original)
				}); err != nil {
					t.Fatal(err)
				}
			}
			target, err := db.BeginGeneration()
			if err != nil {
				t.Fatal(err)
			}
			defer target.Abort()
			copyContext, cancel := context.WithCancel(ctx)
			defer cancel()
			expected := graphstore.ErrInvalidRow
			if tc == "Canceled" {
				expected = context.Canceled
				cancel()
			}
			if err := c.WriteStorageGeneration(copyContext, rows, target); !errors.Is(err, expected) {
				t.Fatalf("generation copy error = %v, want %v", err, expected)
			}
			if tc == "Canceled" {
				if err := c.StorageError(); err != nil {
					t.Fatalf("cancellation fenced the active graph: %v", err)
				}
			} else if !errors.Is(c.StorageError(), graphstore.ErrInvalidRow) {
				t.Fatalf("inconsistent cold descriptor did not fence storage: %v", c.StorageError())
			}
			if err := target.Inspect(ctx, func(_ graphstore.GenerationRows, hidden graphstore.GenerationRows) error {
				if _, found, err := rows.VertexAt(hidden, key, now); found || err != nil {
					t.Fatalf("failed copy changed hidden Vertex: %t/%v", found, err)
				}
				if tc == "MalformedProjection" {
					if _, found, err := rows.VertexAt(hidden, "a/000", now); !found || err != nil {
						t.Fatalf("corrupt tail did not follow a durable hidden chunk: %t/%v", found, err)
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if tc == "MalformedProjection" {
				// The installation owner discards the hidden generation on
				// write failure just as prepareTarpGraphSnapshot does.
				target.Abort()
				if err := target.Publish(ctx, nil); !errors.Is(err, graphstore.ErrGenerationClosed) {
					t.Fatalf("aborted partial generation could reach the selector: %v", err)
				}
			}
			if got, found, err := rows.GetVertex(old.Snapshot, old.Generation, key); err != nil || !found || got != original {
				t.Fatalf("old pinned Vertex = %+v/%t/%v, want %+v", got, found, err, original)
			}
		})
	}
}

func TestWriteStorageGenerationStreamsColdContributions(t *testing.T) {
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(4000, 0)
	deadline := now.Add(time.Second)
	ts := hlc.Timestamp{WallNs: 5, NodeID: hlc.NodeID{1}}
	key := graphstore.EdgeKey[string]{Tail: "tail\x00", Head: "head"}
	id := graphstore.SourceID{ContribID: [24]byte{9}}
	const survivors = 520
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		for i := range survivors {
			local := graphstore.SourceID{Ordinal: uint64(i + 2)}
			if err := rows.PutSource(w, gen, key, local, graphstore.Source{Weight: 2}); err != nil {
				return err
			}
		}
		return errors.Join(
			rows.PutVertex(w, gen, key.Tail, graphstore.Vertex[string]{Value: "tail"}),
			rows.PutVertex(w, gen, key.Head, graphstore.Vertex[string]{Value: "head"}),
			putTestResetEdge(rows, w, gen, key, graphstore.Edge{HLC: ts, LastOrdinal: survivors + 3}, graphstore.Source{Weight: 1, HLC: ts, Expiration: deadline}),
			rows.PutSource(w, gen, key, graphstore.SourceID{Ordinal: 1}, graphstore.Source{Weight: 10, Expiration: deadline}),
			rows.PutSource(w, gen, key, id, graphstore.Source{Weight: 7, HLC: hlc.Timestamp{WallNs: 8, NodeID: hlc.NodeID{1}}}),
		)
	}); err != nil {
		t.Fatal(err)
	}
	if err := rows.BuildSourceOrder(ctx, db); err != nil {
		t.Fatal(err)
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	c := NewGraphCacheWithStaging[string, string](time.Hour)
	c.applicationClock = func() time.Time { return now }
	if err := c.RestoreStorage(ctx, rows, old); err != nil {
		t.Fatal(err)
	}
	bucket := c.edges.bucket(key.Tail, key.Head)
	if bucket == nil || !bucket.cold {
		t.Fatal("restored bucket must be cold")
	}
	bucket.reader = summaryOnlyReader{c.edges.edgeReader(key.Tail, key.Head).load(), t}
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	now = deadline
	if err := c.WriteStorageGeneration(ctx, rows, target); err != nil {
		t.Fatal(err)
	}
	if err := target.Publish(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if err := db.WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
		edge, found, err := rows.GetEdge(snap, gen, key)
		if err != nil || !found || edge != (graphstore.Edge{HLC: ts, LastOrdinal: survivors + 3}) {
			t.Fatalf("published Edge = %+v %v %v", edge, found, err)
		}
		var count int
		for source, err := range rows.Sources(ctx, snap, gen, key) {
			if err != nil || source.ID.Ordinal == 1 {
				t.Fatalf("published Source = %+v %v", source, err)
			}
			count++
		}
		if count != survivors+1 {
			t.Fatalf("published %d Sources, want %d", count, survivors+1)
		}
		explicit, found, err := rows.GetSource(snap, gen, key, id)
		if err != nil || !found || explicit.Weight != 7 || explicit.HLC.WallNs != 8 {
			t.Fatalf("explicit Contribution = %+v %v %v", explicit, found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if edge, found, err := rows.GetEdge(old.Snapshot, old.Generation, key); err != nil || !found || edge != (graphstore.Edge{HLC: ts, LastOrdinal: survivors + 3}) {
		t.Fatalf("pinned generation lost its edge metadata: %+v %v %v", edge, found, err)
	}
	if reset, found, err := rows.GetSource(old.Snapshot, old.Generation, key, graphstore.SourceID{}); err != nil || !found || !reset.Equal(graphstore.Source{Weight: 1, HLC: ts, Expiration: deadline}) {
		t.Fatalf("pinned reset source = %+v, %v, %v", reset, found, err)
	}

}

func TestWriteStorageGenerationIncludesOmittedVertexAndMasksPendingDelete(t *testing.T) {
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
	now := time.Unix(5000, 0)
	before := map[string]graphstore.Vertex[string]{
		"omitted": {Value: "old permanent", HLC: hlc.Timestamp{WallNs: 8}},
		"masked":  {Value: "old pending Delete"},
		"finite":  {Value: "old finite", Expiration: now.Add(time.Hour).UTC()},
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		for key, row := range before {
			if err := rows.PutVertex(w, gen, key, row); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	c := NewGraphCacheWithStaging[string, string](0)
	c.applicationClock = func() time.Time { return now }
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		return c.restoreActiveStorage(ctx, rows, view, restoreStorageSparseStartup)
	}); err != nil {
		t.Fatal(err)
	}
	if err := c.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	rejected := errors.New("reject original Vertex Delete WAL")
	stage, err := c.BeginStoredVertexDeleteWithoutTombstones(ctx, []string{"masked"})
	if err != nil {
		t.Fatal(err)
	}
	defer stage.Abort()
	scope := StorageKeys[string]{Vertices: []string{"masked"}}
	if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
		if err := stage.StoreRows(ctx, rows, snap, w, gen, scope); err != nil {
			return err
		}
		return rejected
	}); !errors.Is(err, rejected) || stage.StoredAbsence() == nil {
		t.Fatalf("pending owner = %v, WAL returned %v", stage.StoredAbsence(), err)
	}
	stage.Commit()
	if c.VertexCount() != 2 || c.vertices.Count() != 1 {
		t.Fatal("accepted Delete changed the retained and resident counts incorrectly")
	}
	pin, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pin.Close() }()
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	if err := c.WriteStorageGeneration(ctx, rows, target); err != nil {
		t.Fatal(err)
	}
	if err := target.Inspect(ctx, func(_, staged graphstore.GenerationRows) error {
		for _, key := range []string{"omitted", "finite"} {
			got, found, err := rows.VertexAt(staged, key, now)
			want := before[key]
			if err != nil || !found || got != want.Value {
				t.Fatalf("staged %s = %q/%t/%v, want %q", key, got, found, err, want.Value)
			}
			metadata, found, err := rows.Recovery(staged).GetVertexMetadata(key)
			if err != nil || !found || metadata.HLC != want.HLC || !metadata.Expiration.Equal(want.Expiration) {
				t.Fatalf("staged %s metadata = %+v/%t/%v, want %+v", key, metadata, found, err, want)
			}
		}
		if _, found, err := rows.VertexAt(staged, "masked", now); err != nil || found {
			t.Fatalf("pending accepted Delete returned to the hidden cut: %t/%v", found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got, found, err := rows.GetVertex(pin.Snapshot, pin.Generation, "masked"); err != nil || !found || got != before["masked"] {
		t.Fatalf("hidden export changed the pinned committed Vertex: %+v/%t/%v", got, found, err)
	}

	target.Abort()
	// A self-consistent missing primary/projection pair must still be
	// detectable by the applied census when it has no resident descriptor.
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return rows.DeleteVertex(w, gen, "omitted")
	}); err != nil {
		t.Fatal(err)
	}
	inconsistent, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer inconsistent.Abort()
	if err := c.WriteStorageGeneration(ctx, rows, inconsistent); !errors.Is(err, graphstore.ErrInvalidRow) {
		t.Fatalf("omitted pair disappeared without fencing export: %v", err)
	}
	if !errors.Is(c.StorageError(), graphstore.ErrInvalidRow) {
		t.Fatalf("missing pair was not recorded as a storage fault: %v", c.StorageError())
	}
}

type finiteExportProbeCodec struct {
	tarp.StringCodec
	beforeDecode func(string) error
}

func (c *finiteExportProbeCodec) Decode(data []byte) (string, error) {
	value := string(data)
	if c.beforeDecode == nil {
		return value, nil
	}
	return value, c.beforeDecode(value)
}

func TestWriteStorageGenerationFiniteOmittedVertices(t *testing.T) {
	ctx, dir, node := t.Context(), t.TempDir(), hlc.NodeID{1}
	open := func() *graphstore.DB {
		t.Helper()
		db, err := graphstore.Open(ctx, dir, node)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		return db
	}
	db := open()
	codec := new(finiteExportProbeCodec)
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, codec)
	if err != nil {
		t.Fatal(err)
	}
	cutoff := time.Now().UTC().Truncate(time.Second)
	inherited := cutoff.Add(-time.Hour)
	now := cutoff.Add(-time.Minute)
	clock := func(wall int64) hlc.Timestamp { return hlc.Timestamp{WallNs: wall, NodeID: node} }
	floorKey := func(key string) graphstore.FloorKey[string] {
		return graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: key}
	}
	future := cutoff.Add(time.Hour)
	seed := map[string]graphstore.Vertex[string]{
		"elapsed-raise":    {Value: "elapsed prior lower", Expiration: cutoff.Add(-time.Second), HLC: clock(12)},
		"elapsed-keep":     {Value: "elapsed prior higher", Expiration: cutoff.Add(-time.Second), HLC: clock(12)},
		"elapsed-zero":     {Value: "elapsed zero stamp", Expiration: cutoff},
		"elapsed-resident": {Value: "elapsed resident", Expiration: cutoff.Add(-time.Second), HLC: clock(14)},
		"future-isolated":  {Value: "live finite", Expiration: future, HLC: clock(16)},
		"permanent":        {Value: "live permanent", HLC: clock(18)},
		"z-cancel":         {Value: "cancel at live payload"},
	}
	const fillers = 260 // Forces a hidden batch flush before the last Vertex.
	if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
		for key, row := range seed {
			if err := rows.PutVertex(w, gen, key, row); err != nil {
				return err
			}
		}
		for i := range fillers {
			if err := rows.PutVertex(w, gen, fmt.Sprintf("a-live-%03d", i), graphstore.Vertex[string]{Value: "filler", Expiration: future}); err != nil {
				return err
			}
		}
		return errors.Join(
			rows.PutFloor(w, gen, floorKey("elapsed-raise"), graphstore.Floor{HLC: clock(10)}),
			rows.PutFloor(w, gen, floorKey("elapsed-keep"), graphstore.Floor{HLC: clock(20)}),
			graphstore.StageVertexExpiryWatermark(ctx, snap, w, gen, inherited),
		)
	}); err != nil {
		t.Fatal(err)
	}
	restore := func(db *graphstore.DB) *GraphCache[string, string] {
		t.Helper()
		graph := NewGraphCacheWithStaging[string, string](0)
		graph.applicationClock = func() time.Time { return now }
		if err := db.WithReadView(func(view *graphstore.ReadView) error {
			return graph.restoreActiveStorage(ctx, rows, view, restoreStorageSparseStartup)
		}); err != nil {
			t.Fatal(err)
		}
		if err := graph.CompleteStorageRecovery(ctx); err != nil {
			t.Fatal(err)
		}
		return graph
	}
	graph := restore(db)
	graph.storage.omitsFiniteIsolatedVertices = true
	for _, key := range []string{"elapsed-raise", "elapsed-keep", "elapsed-zero", "future-isolated"} {
		if !graph.vertices.Detach(key) {
			t.Fatalf("missing acknowledged finite slot %q", key)
		}
	}
	if !graph.PutVertexWithExpirationHLC("warm-only", "elapsed warm", cutoff.Add(time.Second), clock(22)) {
		t.Fatal("warm-only fixture was refused")
	}
	now = cutoff.Add(time.Second)
	applied, resident, causal := graph.VertexCount(), graph.vertices.Count(), graph.CausalMetadataStats()
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Close() }()
	assertUnchanged := func() {
		t.Helper()
		if graph.VertexCount() != applied || graph.vertices.Count() != resident || graph.CausalMetadataStats() != causal || graph.StorageError() != nil {
			t.Fatal("generation preparation changed its serving preimage")
		}
		if err := db.WithReadView(func(active *graphstore.ReadView) error {
			if active.Generation != old.Generation || active.Revision != old.Revision {
				t.Fatal("generation preparation changed the selected cut")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	begin := func() *graphstore.Generation {
		t.Helper()
		target, err := db.BeginGeneration()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(target.Abort)
		return target
	}
	cancelCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	codec.beforeDecode = func(value string) error {
		if strings.HasPrefix(value, "elapsed") {
			return errors.New("export decoded an elapsed payload")
		}
		if value == "cancel at live payload" {
			cancel()
		}
		return nil
	}
	canceled := begin()
	if err := graph.WriteStorageGeneration(cancelCtx, rows, canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("late export cancellation = %v", err)
	}
	if err := canceled.Inspect(ctx, func(_, staged graphstore.GenerationRows) error {
		if _, found, err := rows.Recovery(staged).GetVertexMetadata("a-live-000"); err != nil || !found {
			t.Fatalf("test did not flush a hidden batch before cancellation: %t/%v", found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	canceled.Abort()
	assertUnchanged()
	target := begin()
	if err := graph.WriteStorageGeneration(ctx, rows, target); err != nil {
		t.Fatal(err)
	}
	refused := errors.New("test: reject finite export selection")
	if err := target.Publish(ctx, func(_, _ uint64, _ *tarp.Snapshot) error { return refused }); !errors.Is(err, refused) {
		t.Fatalf("selector refusal = %v", err)
	}
	assertUnchanged()
	if err := target.Publish(ctx, nil); err != nil {
		t.Fatal(err)
	}
	codec.beforeDecode = nil
	for key, want := range seed {
		if got, found, err := rows.GetVertex(old.Snapshot, old.Generation, key); err != nil || !found || got != want {
			t.Fatalf("old pinned %q changed: %+v/%t/%v", key, got, found, err)
		}
	}
	if mark, err := graphstore.VertexExpiryWatermark(ctx, old.Snapshot, old.Generation); err != nil || !mark.Equal(inherited) {
		t.Fatalf("old expiry watermark = %v/%v", mark, err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := open()
	if err := reopened.WithReadView(func(active *graphstore.ReadView) error {
		for _, key := range []string{"elapsed-raise", "elapsed-keep", "elapsed-zero", "elapsed-resident", "warm-only"} {
			if _, found, err := rows.GetVertex(active.Snapshot, active.Generation, key); err != nil || found {
				t.Fatalf("elapsed Vertex %q selected: %t/%v", key, found, err)
			}
		}
		for _, key := range []string{"future-isolated", "permanent"} {
			if got, found, err := rows.GetVertex(active.Snapshot, active.Generation, key); err != nil || !found || got != seed[key] {
				t.Fatalf("live Vertex %q changed: %+v/%t/%v", key, got, found, err)
			}
		}
		for key, stamp := range map[string]hlc.Timestamp{"elapsed-raise": clock(12), "elapsed-keep": clock(20), "elapsed-zero": {}, "elapsed-resident": clock(14), "warm-only": clock(22)} {
			if floor, found, err := rows.GetFloor(active.Snapshot, active.Generation, floorKey(key)); err != nil || found != (stamp != (hlc.Timestamp{})) || floor.HLC != stamp {
				t.Fatalf("selected D3 %q = %+v/%t/%v, want %v", key, floor, found, err, stamp)
			}
		}
		if mark, err := graphstore.VertexExpiryWatermark(ctx, active.Snapshot, active.Generation); err != nil || !mark.Equal(cutoff) {
			t.Fatalf("selected expiry watermark = %v/%v, want latest committed deadline %v", mark, err, cutoff)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if restored := restore(reopened); restored.VertexCount() != fillers+3 || restored.storage.omitsFiniteIsolatedVertices {
		t.Fatalf("normal reopen census = %d, finite omission=%t", restored.VertexCount(), restored.storage.omitsFiniteIsolatedVertices)
	}
}

func TestWriteStorageGenerationFiniteOmittedRejectsMissingElapsedPair(t *testing.T) {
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
	deadline := time.Unix(5000, 0).UTC()
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return rows.PutVertex(w, gen, "omitted", graphstore.Vertex[string]{Value: "old", Expiration: deadline})
	}); err != nil {
		t.Fatal(err)
	}
	graph := NewGraphCacheWithStaging[string, string](0)
	at := deadline.Add(-time.Second)
	graph.applicationClock = func() time.Time { return at }
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		return graph.restoreActiveStorage(ctx, rows, view, restoreStorageSparseStartup)
	}); err != nil {
		t.Fatal(err)
	}
	graph.storage.omitsFiniteIsolatedVertices = true
	if !graph.vertices.Detach("omitted") {
		t.Fatal("fixture did not have a finite descriptor to omit")
	}
	at = deadline
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return rows.DeleteVertex(w, gen, "omitted")
	}); err != nil {
		t.Fatal(err)
	}
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	if err := graph.WriteStorageGeneration(ctx, rows, target); !errors.Is(err, graphstore.ErrInvalidRow) || !errors.Is(graph.StorageError(), graphstore.ErrInvalidRow) {
		t.Fatalf("missing elapsed pair escaped physical census: export=%v, fault=%v", err, graph.StorageError())
	}
}

func TestWriteStorageGenerationStreamsCertifiedEdgeDeadlinesAndPendingEdits(t *testing.T) {
	for _, tc := range []struct {
		name   string
		sparse bool
	}{
		{name: "Dense"},
		{name: "SparseFinite", sparse: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			node := hlc.NodeID{1}
			db, err := graphstore.Open(ctx, t.TempDir(), node)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
			if err != nil {
				t.Fatal(err)
			}
			key := func(head string) EdgeKey[string] { return EdgeKey[string]{Tail: "tail", Head: head} }
			floorKey := func(head string) graphstore.FloorKey[string] {
				return graphstore.FloorKey[string]{Kind: graphstore.EdgeTombstone, Tail: key(head).Tail, Head: head}
			}
			start := time.Unix(1000, 0).UTC()
			exportAt := start.Add(time.Hour)
			original := graphstore.Floor{HLC: hlc.Timestamp{WallNs: 1, NodeID: node}, Expiration: exportAt.Add(time.Hour)}
			elapsed := graphstore.Floor{HLC: original.HLC, Expiration: exportAt}
			// A newer HLC can replace the floor without changing its deadline.
			replacement := graphstore.Floor{HLC: hlc.Timestamp{WallNs: 2, NodeID: node}, Expiration: original.Expiration}
			barrier := hlc.Timestamp{WallNs: 3, NodeID: node}
			retained := map[string]graphstore.Floor{"unchanged": original, "replaced": original, "cleared": original, "elapsed": elapsed}
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				for head, floor := range retained {
					if err := rows.PutFloor(w, gen, floorKey(head), floor); err != nil {
						return err
					}
				}
				return errors.Join(
					rows.PutVertex(w, gen, "isolated", graphstore.Vertex[string]{Value: "isolated"}),
					rows.MarkSourceOrder(w, gen), rows.MarkIncomingEdgeIndex(w, gen),
				)
			}); err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(db.EnsureTopologyStats(ctx), db.EnsureTombstoneDeadlines(ctx)); err != nil {
				t.Fatal(err)
			}
			c := NewGraphCacheWithStaging[string, string](0)
			now := start
			c.applicationClock = func() time.Time { return now }
			if err := db.WithReadView(func(view *graphstore.ReadView) error {
				if tc.sparse {
					return c.restoreConnectedStorage(ctx, rows, view, 0)
				}
				return c.restoreActiveStorage(ctx, rows, view, restoreStorageStartup|restoreStorageOmitEdgeDeadlinesStartup)
			}); err != nil {
				t.Fatal(err)
			}
			if err := c.CompleteStorageRecovery(ctx); err != nil {
				t.Fatal(err)
			}
			if err := c.CertifyStorageEdgeTombstones(ctx); err != nil {
				t.Fatal(err)
			}

			deleted := []EdgeKey[string]{key("replaced"), key("inserted")}
			outcomes, removals, err := c.DeleteEdgesCapturingRemovals(ctx, deleted, replacement.HLC, replacement.Expiration, true)
			if err != nil || len(outcomes) != 2 || !outcomes[0].Accepted || !outcomes[1].Accepted {
				t.Fatalf("pending Delete outcomes = %v, %v", outcomes, err)
			}
			puts, effects, err := c.PutEdgesCapturingStorageEffects(ctx, []EdgeItem[string]{
				{Tail: key("cleared").Tail, Head: key("cleared").Head, CausalBarrier: true},
			}, barrier, nil, true)
			if err != nil || len(puts) != 1 || puts[0] != PutOutcomeExpired {
				t.Fatalf("pending expired Put outcomes = %v, %v", puts, err)
			}
			if c.storage.edgeFloorReplay != nil || !c.storage.omitsSettledEdgeTombstoneDeadlines ||
				c.edgeTombstoneDeadlines.Len() != 0 || len(c.storage.pendingEdgeFloors) != 3 {
				t.Fatal("test requires the ordinary bound export with three accepted D4 owners and an empty heap")
			}
			old, err := db.Read()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = old.Close() })
			now = exportAt

			assertExport := func() {
				t.Helper()
				target, err := db.BeginGeneration()
				if err != nil {
					t.Fatal(err)
				}
				defer target.Abort()
				if err := c.WriteStorageGeneration(ctx, rows, target); err != nil {
					t.Fatal(err)
				}
				if err := target.BuildTombstoneDeadlines(ctx); err != nil {
					t.Fatal(err)
				}
				if err := rows.SealStagedGraph(ctx, target, exportAt); err != nil {
					t.Fatal(err)
				}
				if err := target.Inspect(ctx, func(_, staged graphstore.GenerationRows) error {
					for _, head := range []string{"unchanged", "replaced", "cleared", "elapsed", "inserted"} {
						want, present := original, true
						switch head {
						case "replaced", "inserted":
							want = replacement
						case "cleared", "elapsed":
							want, present = graphstore.Floor{}, false
						}
						got, found, err := rows.Recovery(staged).GetFloor(floorKey(head))
						if err != nil || found != present || got.HLC != want.HLC || !got.Expiration.Equal(want.Expiration) {
							t.Fatalf("staged D4 %q = %+v/%t/%v, want %+v/%t", head, got, found, err, want, present)
						}
					}
					barrierKey := floorKey("cleared")
					barrierKey.Kind = graphstore.EdgeBarrier
					floor, found, err := rows.Recovery(staged).GetFloor(barrierKey)
					if err != nil || !found || floor.HLC != barrier {
						t.Fatalf("staged D3 from pending Put = %+v/%t/%v", floor, found, err)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			assertExport()
			if len(c.storage.pendingEdgeFloors) != 3 || c.edgeTombstoneDeadlines.Len() != 0 {
				t.Fatal("export changed the original D4 owners")
			}
			for head, want := range retained {
				got, found, err := rows.GetFloor(old.Snapshot, old.Generation, floorKey(head))
				if err != nil || !found || got.HLC != want.HLC || !got.Expiration.Equal(want.Expiration) {
					t.Fatalf("export changed pinned D4 %q: %+v/%t/%v", head, got, found, err)
				}
			}

			for _, keys := range []StorageKeys[string]{
				{Edges: deleted, EdgeRemovals: removals, SkipImplicitVertices: true},
				{Edges: []EdgeKey[string]{key("cleared")}, EdgeRemovals: effects.Removals, SkipImplicitVertices: true},
			} {
				before := c.AppliedTombstoneWitnesses()
				published, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
					return c.StoreRows(ctx, rows, snap, w, gen, keys)
				}, nil, before)
				if err != nil {
					t.Fatal(err)
				}
				if err := c.StorageEdgeWritePublished(before.Edge, published.Edge, keys); err != nil {
					t.Fatal(err)
				}
			}
			if len(c.storage.pendingEdgeFloors) != 0 || c.edgeTombstoneDeadlines.Len() != 0 {
				t.Fatal("original floor publications did not settle without allocating the heap")
			}
			assertExport()

			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				return rows.PutFloor(w, gen, floorKey("unchanged"), replacement)
			}); err != nil {
				t.Fatal(err)
			}
			target, err := db.BeginGeneration()
			if err != nil {
				t.Fatal(err)
			}
			defer target.Abort()
			if err := c.WriteStorageGeneration(ctx, rows, target); !errors.Is(err, graphstore.ErrInvalidRow) ||
				!errors.Is(c.StorageError(), graphstore.ErrInvalidRow) {
				t.Fatalf("unacknowledged D4 was eligible for export: %v/%v", err, c.StorageError())
			}
			if pins := db.StorageObservation().GraphReadViews; pins != 1 {
				t.Fatalf("export left %d pins, want just the caller's old pin", pins)
			}
		})
	}
}
