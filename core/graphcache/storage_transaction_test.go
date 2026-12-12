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

func TestStorageVertexAcknowledgementDistinguishesCommitAndWAL(t *testing.T) {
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
	c := NewGraphCacheWithStaging[string, string](time.Hour)
	view, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(c.RestoreStorage(ctx, rows, view), view.Close()); err != nil {
		t.Fatal(err)
	}
	publish := func(stage StorageRowWriter[string, string], keys StorageKeys[string], reject error) error {
		return db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
			if err := stage.StoreRows(ctx, rows, snap, w, gen, keys); err != nil {
				return err
			}
			return reject
		})
	}

	stamp := hlc.Timestamp{WallNs: 2, NodeID: hlc.NodeID{1}}
	tx, err := c.BeginVertexPut([]VertexItem[string, string]{{Key: "item", Value: "pending"}}, stamp, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Abort()
	keys := StorageKeys[string]{Vertices: []string{"item"}}
	reject := errors.New("definite pre-publication rejection")
	if err := publish(tx, keys, reject); !errors.Is(err, reject) {
		t.Fatalf("rejected WAL = %v", err)
	}
	tx.Commit()
	if value, _, present, cold := c.vertices.PeekResident("item"); !present || cold || value != "pending" || c.vertexHLC["item"] != stamp {
		t.Fatal("ordinary Commit dropped an applied uncommitted payload or its HLC")
	}
	if err := db.WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
		if _, found, err := rows.GetVertex(snap, gen, "item"); err != nil || found {
			t.Fatalf("rejected payload reached disk: %t/%v", found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	add, err := c.BeginEdgeAdd([]EdgeItem[string]{{Tail: "other", Head: "implicit", Weight: 3, ContribID: ContribID{1}}}, stamp, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer add.Abort()
	keys = StorageKeys[string]{Vertices: []string{"item"}, Edges: []EdgeKey[string]{{Tail: "other", Head: "implicit"}}}
	// The actual authorized key scope contains only the Edge and its two
	// implicit endpoints. A conservative acknowledgement may also name item.
	if err := publish(add, StorageKeys[string]{Edges: keys.Edges}, nil); err != nil {
		t.Fatal(err)
	}
	add.StorageVerticesPublished(keys)
	add.Commit()
	if value, _, present, cold := c.vertices.PeekResident("item"); !present || cold || value != "pending" || c.vertexHLC["item"] != stamp {
		t.Fatal("unrelated Edge publication acknowledged the rejected Vertex")
	}
	for _, key := range []string{"other", "implicit"} {
		if _, _, present, cold := c.vertices.PeekResident(key); !present || !cold {
			t.Fatalf("published implicit endpoint %q present=%t cold=%t", key, present, cold)
		}
	}
	if err := db.WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
		for _, key := range []string{"other", "implicit"} {
			v, found, err := rows.GetVertex(snap, gen, key)
			if err != nil || !found || v.HLC != (hlc.Timestamp{}) {
				t.Fatalf("implicit endpoint %q = %+v/%t/%v", key, v, found, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	put, err := c.BeginVertexPut([]VertexItem[string, string]{
		{Key: "other", Value: "skipped"},
		{Key: "new", Value: "selected"},
		{Key: "new", Value: "duplicate"},
	}, stamp, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer put.Abort()
	if got := put.Result().Outcomes; !slices.Equal(got, []PutOutcome{PutOutcomeConditionNotMet, PutOutcomeAppliedAndLive, PutOutcomeConditionNotMet}) {
		t.Fatalf("duplicate Put outcomes = %v", got)
	}
	keys = StorageKeys[string]{Vertices: []string{"other", "new", "new"}}
	if err := publish(put, keys, nil); err != nil {
		t.Fatal(err)
	}
	put.StorageVerticesPublished(keys)
	put.Commit()
	if _, _, present, cold := c.vertices.PeekResident("new"); !present || !cold || c.vertexHLC["new"] != (hlc.Timestamp{}) {
		t.Fatal("confirmed Put failed to release the exact accepted Vertex payload and clock")
	}
	if !c.PutVertexWithExpirationHLC("ordinary", "stored directly", time.Time{}, stamp) {
		t.Fatal("ordinary Put was not applied")
	}
	keys = StorageKeys[string]{Vertices: []string{"ordinary"}}
	if err := publish(c, keys, nil); err != nil {
		t.Fatal(err)
	}
	c.StorageVertexRowsPublished(keys.Vertices)
	captured := vertexByKey(c.SnapshotVertices())
	if captured["new"].HLC != stamp || captured["ordinary"].HLC != stamp ||
		captured["item"].HLC != stamp || c.VertexHLCCount() != 1 ||
		c.CausalMetadataStats().VertexEntries != 3 {
		t.Fatalf("acknowledgements changed exact clocks or accounting: %+v, resident=%d", captured, c.VertexHLCCount())
	}
}

func TestStagedVertexWALOwnsOnlyFinalAcceptedRemovals(t *testing.T) {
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
	now := time.Unix(4000, 0)
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, writer graphstore.Writer) error {
		for _, key := range []string{"unowned", "live", "expired"} {
			if err := rows.PutVertex(writer, gen, key, graphstore.Vertex[string]{Value: "committed " + key}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	c := NewGraphCacheWithStaging[string, string](time.Hour)
	c.applicationClock = func() time.Time { return now }
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		return c.RestoreStorageForServing(ctx, rows, view)
	}); err != nil {
		t.Fatal(err)
	}
	if !c.ApplyVertexCausalBarrierHLC("unowned", hlc.Timestamp{WallNs: 9, NodeID: hlc.NodeID{1}}) {
		t.Fatal("independent graph-first expiration did not apply")
	}

	write := func(stage StorageRowWriter[string, string], keys StorageKeys[string]) {
		t.Helper()
		if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, writer graphstore.Writer) error {
			return stage.StoreRows(ctx, rows, snap, writer, gen, keys)
		}); err != nil {
			t.Fatal(err)
		}
	}
	stamp := hlc.Timestamp{WallNs: 5, NodeID: hlc.NodeID{1}}
	put, err := c.BeginVertexPutInAppliedViewContext(ctx, []VertexItem[string, string]{
		{Key: "live", Expiration: now}, {Key: "live", Value: "last live"},
		{Key: "expired", Value: "first live"}, {Key: "expired", Expiration: now},
		{Key: "unowned", Expiration: now},
	}, stamp, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer put.Abort()
	wantOutcomes := []PutOutcome{PutOutcomeExpired, PutOutcomeAppliedAndLive, PutOutcomeAppliedAndLive, PutOutcomeExpired, PutOutcomeSuperseded}
	if got := put.Result().Outcomes; !slices.Equal(got, wantOutcomes) {
		t.Fatalf("staged Put outcomes = %v, want %v", got, wantOutcomes)
	}
	if put.stage.ownsVertexRemoval("live") || !put.stage.ownsVertexRemoval("expired") || put.stage.ownsVertexRemoval("unowned") {
		t.Fatal("removal authority does not match final accepted request order")
	}
	putKeys := StorageKeys[string]{Vertices: []string{"unowned", "live", "expired", "live", "expired"}}
	write(put, putKeys)
	put.StorageVerticesPublished(putKeys)
	put.Commit()

	check := func(wantLive bool, floorKey graphstore.FloorKey[string], floorStamp hlc.Timestamp) {
		t.Helper()
		if err := db.WithReadView(func(view *graphstore.ReadView) error {
			gen, snap := view.Generation, view.Snapshot
			untouched, found, err := rows.GetVertex(snap, gen, "unowned")
			if err != nil || !found || untouched.Value != "committed unowned" {
				t.Fatalf("stage published another operation's absence: %+v/%t/%v", untouched, found, err)
			}
			unownedFloor := graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: "unowned"}
			if _, found, err := rows.GetFloor(snap, gen, unownedFloor); err != nil || found {
				t.Fatalf("stage published another operation's floor: %t/%v", found, err)
			}
			live, found, err := rows.GetVertex(snap, gen, "live")
			if err != nil || found != wantLive || found && live.Value != "last live" {
				t.Fatalf("duplicate Put wrote the wrong final payload: %+v/%t/%v", live, found, err)
			}
			if _, found, err := rows.GetVertex(snap, gen, "expired"); err != nil || found {
				t.Fatalf("accepted terminal Put left its payload behind: %t/%v", found, err)
			}
			if floor, found, err := rows.GetFloor(snap, gen, floorKey); err != nil || !found || floor.HLC != floorStamp {
				t.Fatalf("accepted absence lost its causal floor: %+v/%t/%v", floor, found, err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	check(true, graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: "expired"}, stamp)

	stamp.WallNs++
	remove, err := c.BeginVertexDeleteInAppliedViewContext(ctx, []string{"live", "live", "missing", "unowned"}, stamp, now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	defer remove.Abort()
	if got := remove.Result().Existed(); !slices.Equal(got, []bool{true, false, false, false}) {
		t.Fatalf("Delete existed = %v", got)
	}
	if got := remove.Result().AcceptedIndexes(); !slices.Equal(got, []int{0, 1, 2}) {
		t.Fatalf("Delete accepted = %v", got)
	}
	if !remove.stage.ownsVertexRemoval("live") || !remove.stage.ownsVertexRemoval("missing") || remove.stage.ownsVertexRemoval("unowned") {
		t.Fatal("accepted Delete did not retain its exact removals")
	}
	deleteKeys := StorageKeys[string]{Vertices: []string{"unowned", "live", "missing", "live"}}
	write(remove, deleteKeys)
	remove.StorageVerticesPublished(deleteKeys)
	remove.Commit()
	check(false, graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: "missing"}, stamp)
}

func TestFiniteVertexPublicationReleasesOnlySelectedIsolatedDescriptors(t *testing.T) {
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
	at := time.Now().UTC()
	deadline := at.Add(time.Hour)
	original := graphstore.Vertex[string]{Value: "original", Expiration: deadline, HLC: hlc.Timestamp{WallNs: 1, NodeID: node}}
	edge := graphstore.EdgeKey[string]{Tail: "incident", Head: "head"}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		for _, key := range []string{"pending", edge.Tail, edge.Head} {
			if err := rows.PutVertex(w, gen, key, original); err != nil {
				return err
			}
		}
		source := graphstore.Source{Weight: 2, HLC: original.HLC}
		return putTestResetEdge(rows, w, gen, edge, graphstore.Edge{HLC: original.HLC}, source)
	}); err != nil {
		t.Fatal(err)
	}
	if err := rows.BuildSourceOrder(ctx, db); err != nil {
		t.Fatal(err)
	}
	c := NewGraphCacheWithStaging[string, string](0)
	c.applicationClock = func() time.Time { return at }
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		return c.RestoreGraphOnlyStorageForServing(ctx, rows, view)
	}); err != nil {
		t.Fatal(err)
	}
	if err := c.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	publish := func(stage StorageRowWriter[string, string], keys StorageKeys[string], reject error) error {
		return db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
			return errors.Join(stage.StoreRows(ctx, rows, snap, w, gen, keys), reject)
		})
	}
	stamp := hlc.Timestamp{WallNs: 2, NodeID: node}
	selectedDeadline := deadline.Add(time.Hour)
	pending := VertexItem[string, string]{Key: "pending", Value: "repair", Expiration: selectedDeadline}
	pendingKeys := StorageKeys[string]{Vertices: []string{pending.Key}}
	rejected, err := c.BeginVertexPut([]VertexItem[string, string]{pending}, stamp, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer rejected.Abort()
	refusal := errors.New("refuse original WAL")
	if err := publish(rejected, pendingKeys, refusal); !errors.Is(err, refusal) {
		t.Fatalf("original WAL refusal = %v", err)
	}
	rejected.Commit()
	assertWarmPending := func() {
		t.Helper()
		value, expiry, present, cold := c.vertices.PeekResident(pending.Key)
		if !present || cold || value != pending.Value || !expiry.Equal(pending.Expiration) || c.vertexHLC[pending.Key] != stamp {
			t.Fatalf("pending postimage lost exact warm ownership: %s/%v/%t/%t", value, expiry, present, cold)
		}
	}
	assertWarmPending()

	items := []VertexItem[string, string]{
		{Key: "new", Value: "isolated WAL", Expiration: selectedDeadline},
		{Key: edge.Tail, Value: "incident WAL", Expiration: selectedDeadline},
	}
	tx, err := c.BeginVertexPut(items, stamp, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Abort()
	if err := publish(tx, StorageKeys[string]{Vertices: []string{items[0].Key, items[1].Key}}, nil); err != nil {
		t.Fatal(err)
	}
	tx.StorageVerticesPublished(StorageKeys[string]{Vertices: []string{items[0].Key, items[1].Key, pending.Key}})
	tx.Commit()
	assertWarmPending()
	if _, _, present, _ := c.vertices.PeekResident(items[0].Key); present {
		t.Fatal("selected isolated Vertex retained a descriptor")
	}
	if _, expiry, present, cold := c.vertices.PeekResident(edge.Tail); !present || !cold || !expiry.Equal(selectedDeadline) {
		t.Fatalf("selected incident Vertex lost its exact cold descriptor: %v/%t/%t", expiry, present, cold)
	}

	if err := publish(c, pendingKeys, nil); err != nil {
		t.Fatal(err)
	}
	if c.StorageLiveVertexPutPublished(pending.Key, stamp, pending.Expiration, func(value string) bool { return value == "other operation" }) {
		t.Fatal("nonmatching owner was offered for descriptor settlement")
	}
	assertWarmPending()
	if !c.StorageLiveVertexPutPublished(pending.Key, stamp, pending.Expiration, func(value string) bool { return value == pending.Value }) {
		t.Fatal("exact live postimage was not acknowledged")
	}
	if _, _, present, _ := c.vertices.PeekResident(pending.Key); present ||
		c.VertexCount() != 4 || c.vertices.Count() != 2 || c.VertexHLCCount() != 0 || c.CausalMetadataStats().VertexEntries != 4 {
		t.Fatalf("exact WAL left mismatched applied ownership: present=%t count=%d slots=%d clocks=%d causal=%+v",
			present, c.VertexCount(), c.vertices.Count(), c.VertexHLCCount(), c.CausalMetadataStats())
	}

	if value, found, err := rows.GetVertex(old.Snapshot, old.Generation, pending.Key); err != nil || !found || value != original {
		t.Fatalf("old pin changed: %+v/%t/%v", value, found, err)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		for _, item := range append(items, pending) {
			value, found, err := rows.GetVertex(view.Snapshot, view.Generation, item.Key)
			if err != nil || !found || value.Value != item.Value || !value.Expiration.Equal(item.Expiration) || value.HLC != stamp {
				t.Fatalf("selected primary %q = %+v/%t/%v", item.Key, value, found, err)
			}
			meta, found, err := rows.GetVertexMetadata(view.Snapshot, view.Generation, item.Key)
			if err != nil || !found || !meta.Expiration.Equal(item.Expiration) || meta.HLC != stamp {
				t.Fatalf("selected projection %q = %+v/%t/%v", item.Key, meta, found, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestStagedEdgeDeleteRequiresAppliedRemovalForCommittedRows(t *testing.T) {
	for _, label := range []string{"AppliedRemoval", "MissingDescriptor", "Unbound"} {
		t.Run(label, func(t *testing.T) {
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
			key := EdgeKey[string]{Tail: "tail", Head: "head"}
			physical := graphstore.EdgeKey[string](key)
			oldStamp, stamp := hlc.Timestamp{WallNs: 1}, hlc.Timestamp{WallNs: 2}
			source := graphstore.Source{Weight: 5, HLC: oldStamp}
			if err := db.UpdateRows(ctx, func(g uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				return putTestResetEdge(rows, w, g, physical, graphstore.Edge{HLC: oldStamp}, source)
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
			t.Cleanup(func() { _ = old.Close() })
			graph := NewGraphCacheWithStaging[string, string](time.Hour)
			graph.RetainDanglingEdgeHistory()
			now := time.Unix(100, 0)
			graph.applicationClock = func() time.Time { return now }
			if label != "Unbound" {
				if err := graph.RestoreStorage(ctx, rows, old); err != nil {
					t.Fatal(err)
				}
			}
			if label == "MissingDescriptor" {
				// Keep the actual committed Edge and remove its descriptor.
				// This simulates a future omitted Edge on an unqualified lane.
				if bucket, _, _ := graph.edges.delete(key.Tail, key.Head); bucket == nil {
					t.Fatal("missing setup Edge descriptor")
				}
			}
			absent := EdgeKey[string]{Tail: "unseen", Head: "head"}
			keys := []EdgeKey[string]{key, absent}
			deadline := now.Add(time.Hour)
			stage, err := graph.PrepareEdgeDelete(keys, stamp, deadline)
			if err != nil {
				t.Fatal(err)
			}
			defer stage.Abort()
			outcomes := stage.Result()
			if !outcomes[0].Accepted || outcomes[0].Existed != (label == "AppliedRemoval") || !outcomes[1].Accepted || outcomes[1].Existed {
				t.Fatalf("staged outcomes %+v", outcomes)
			}
			stage.Apply()
			err = db.UpdateRows(ctx, func(g uint64, cut *tarp.Snapshot, w graphstore.Writer) error {
				return stage.StoreRows(ctx, rows, cut, w, g, StorageKeys[string]{Edges: keys, SkipImplicitVertices: true})
			})
			wantRemoval := label != "MissingDescriptor"
			if wantRemoval && err != nil || !wantRemoval && !errors.Is(err, graphstore.ErrInvalidRow) {
				t.Fatalf("store applied removal=%t, got %v", wantRemoval, err)
			}
			if wantRemoval {
				stage.Commit()
			} else {
				stage.Abort()
			}
			if err := db.WithReadView(func(selected *graphstore.ReadView) error {
				_, present, err := rows.GetEdge(selected.Snapshot, selected.Generation, physical)
				if err != nil || present == wantRemoval {
					t.Fatalf("selected Edge present=%t, err %v", present, err)
				}
				got, found, err := rows.GetSource(selected.Snapshot, selected.Generation, physical, graphstore.SourceID{})
				if err != nil || found != present || found && !got.Equal(source) {
					t.Fatalf("selected Source %+v/%t/%v", got, found, err)
				}
				for _, k := range keys {
					floor, found, err := rows.GetFloor(selected.Snapshot, selected.Generation, graphstore.FloorKey[string]{Kind: graphstore.EdgeTombstone, Tail: k.Tail, Head: k.Head})
					if err != nil || found != wantRemoval || found && (floor.HLC != stamp || !floor.Expiration.Equal(deadline)) {
						t.Fatalf("D4 for %+v = %+v/%t/%v", k, floor, found, err)
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if got, present, err := rows.GetSource(old.Snapshot, old.Generation, physical, graphstore.SourceID{}); err != nil || !present || !got.Equal(source) {
				t.Fatalf("old pinned Source %+v/%t/%v", got, present, err)
			}
		})
	}
}

func TestStagedContributionFallbackOwnsLastBucketFloors(t *testing.T) {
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
	key := EdgeContributionKey[string]{Tail: "tail", Head: "head", ContribID: ContribID{1}}
	edge := graphstore.EdgeKey[string]{Tail: key.Tail, Head: key.Head}
	history := graphstore.FloorKey[string]{Kind: graphstore.EdgeTombstone, Tail: key.Tail, Head: key.Head}
	barrier := graphstore.FloorKey[string]{Kind: graphstore.EdgeBarrier, Tail: key.Tail, Head: key.Head}
	id := graphstore.SourceID{ContribID: key.ContribID}
	now := time.Unix(100, 0).UTC()
	stamp := func(n int64) hlc.Timestamp { return hlc.Timestamp{WallNs: n} }
	source := graphstore.Source{Weight: 7, HLC: stamp(5)}
	row := graphstore.Edge{HLC: stamp(4)}
	floor := graphstore.Floor{HLC: stamp(2), Expiration: now.Add(time.Hour)}
	if err := db.UpdateRows(ctx, func(g uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return errors.Join(
			rows.PutEdge(w, g, edge, row),
			rows.ReplaceSource(w, g, edge, id, nil, &source),
			rows.PutFloor(w, g, history, floor),
			rows.MarkSourceOrder(w, g),
		)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	graph := NewGraphCacheWithStaging[string, string](time.Hour)
	graph.applicationClock = func() time.Time { return now }
	if err := graph.RestoreStorage(ctx, rows, old); err != nil {
		t.Fatal(err)
	}
	if err := graph.CertifyStorageEdgeTombstones(ctx); err != nil {
		t.Fatal(err)
	}
	keys := []EdgeContributionKey[string]{key}
	tx, err := graph.PrepareReplicatedEdgeContributionDelete(keys, stamp(6), now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Abort()
	tx.Apply()
	write := func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
		return tx.StoreRows(ctx, rows, snap, w, gen, StorageKeys[string]{Contributions: keys, SkipImplicitVertices: true})
	}
	if err := db.UpdateRows(ctx, func(g uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return rows.PutFloor(w, g, barrier, graphstore.Floor{HLC: stamp(5)})
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateRows(ctx, write); !errors.Is(err, graphstore.ErrInvalidRow) {
		t.Fatalf("fallback Delete accepted a different D3: %v", err)
	}
	if err := db.UpdateRows(ctx, func(g uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return rows.DeleteFloor(w, g, barrier)
	}); err != nil {
		t.Fatal(err)
	}
	// The synthetic injection and its reversal restored the same floors,
	// but advanced the durable witness. Acknowledge the repaired fixture cut.
	expected := graph.AppliedTombstoneWitnesses()
	var restored graphstore.EdgeTombstoneWitness
	if err := db.WithReadView(func(view *graphstore.ReadView) (err error) {
		restored, err = view.EdgeTombstoneWitness(ctx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := graph.StorageEdgeTombstonesPublished(expected.Edge, restored); err != nil {
		t.Fatal(err)
	}
	expected = graph.AppliedTombstoneWitnesses()
	published, err := db.UpdateRowsWithTombstoneWitnesses(ctx, write, nil, expected)
	if err != nil {
		t.Fatal(err)
	}
	if err := graph.StorageEdgeTombstonesPublished(expected.Edge, published.Edge); err != nil {
		t.Fatal(err)
	}
	tx.Commit()
	if tx.stage.base.fallback.causal != nil {
		t.Fatal("the closed fallback stage kept its causal proof")
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		got, err := readStoredEdgeCausalPreimage(ctx, rows, view, edge)
		if err != nil || got.present || got.barrier != row.HLC || !got.tombstone.matchesFloor(floor) {
			t.Fatalf("retired Edge = %+v/%v", got, err)
		}
		return rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, edge)
	}); err != nil {
		t.Fatal(err)
	}
	got, found, err := rows.GetSource(old.Snapshot, old.Generation, edge, id)
	if err != nil || !found || !got.Equal(source) {
		t.Fatalf("old Source pin = %+v/%t/%v", got, found, err)
	}
}

func TestStagedConnectedVertexWriterRejectsChangedPrimary(t *testing.T) {
	f := newGraphOnlyVertexFixture(t)
	ctx := t.Context()
	item := VertexItem[string, string]{Key: f.key, Value: "staged"}
	tx, err := f.graph.BeginGraphOnlyVertexPut(ctx, []VertexItem[string, string]{item}, hlc.Timestamp{WallNs: 2}, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Abort()
	// Write directly to the test database to contradict the stage's accepted
	// predecessor. Keep both HLC and TTL identical so metadata agrees.
	intervening := f.before
	intervening.Value = "unexpected predecessor"
	if err := f.db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return f.rows.PutVertex(w, gen, f.key, intervening)
	}); err != nil {
		t.Fatal(err)
	}
	keys := StorageKeys[string]{Vertices: []string{f.key}}
	if err := f.db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
		return tx.StoreRows(ctx, f.rows, snap, w, gen, keys)
	}); !errors.Is(err, ErrStoredVertexWriterPreimage) {
		t.Fatalf("contradictory predecessor was accepted: %v", err)
	}
	tx.Abort()
	_, _, resident, _ := f.graph.vertices.PeekResident(f.key)
	if resident {
		t.Fatal("refusing the stage retained a new descriptor")
	}
	f.checkSelected(t, intervening.Value, true, graphstore.Floor{})
}

func TestStagedVertexPutRetiresOnlySettledPermanentConnectedDescriptor(t *testing.T) {
	for _, permanent := range []bool{true, false} {
		name := "finite"
		if permanent {
			name = "permanent"
		}
		t.Run(name, func(t *testing.T) {
			f := newGraphOnlyVertexFixture(t)
			ctx := t.Context()
			if err := f.graph.CertifyStorageEdgeTombstones(ctx); err != nil {
				t.Fatal(err)
			}
			f.graph.storage.omitsPermanentConnectedVertices = true
			item := VertexItem[string, string]{Key: f.key, Value: "selected"}
			if !permanent {
				item.Expiration = time.Now().Add(time.Hour)
			}
			tx, err := f.graph.BeginGraphOnlyVertexPut(ctx, []VertexItem[string, string]{item}, hlc.Timestamp{WallNs: 2}, false, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Abort()
			keys := StorageKeys[string]{Vertices: []string{f.key}}
			if err := tx.StorageVerticesSettled(ctx, keys.Vertices); err != nil {
				t.Fatal(err)
			}
			if _, _, present, cold := f.graph.vertices.PeekResident(f.key); !present || cold {
				t.Fatal("unpublished Put lost its warm descriptor")
			}
			expected := f.graph.AppliedTombstoneWitnesses()
			published, err := f.db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
				return tx.StoreRows(ctx, f.rows, snap, w, gen, keys)
			}, nil, expected)
			if err != nil {
				t.Fatal(err)
			}
			tx.StorageVerticesPublished(keys)
			if err := errors.Join(
				f.graph.StorageVertexTombstonesPublished(expected.Vertex, published.Vertex),
				f.graph.StorageEdgeWritePublished(expected.Edge, published.Edge, keys),
			); err != nil {
				t.Fatal(err)
			}
			if err := tx.StorageVerticesSettled(ctx, []string{f.key, f.other}); err != nil {
				t.Fatal(err)
			}
			tx.Commit()
			if _, _, present, cold := f.graph.vertices.PeekResident(f.key); present == permanent || present && !cold {
				t.Fatalf("selected descriptor present=%t cold=%t, permanent=%t", present, cold, permanent)
			}
			if _, _, present, _ := f.graph.vertices.PeekResident(f.other); !present {
				t.Fatal("Put retired an independently held descriptor")
			}
			if value, found, err := f.graph.ReadVertex(f.key); err != nil || !found || value != item.Value || f.graph.VertexCount() != 2 {
				t.Fatalf("selected Vertex = %q/%t/%v, count=%d", value, found, err, f.graph.VertexCount())
			}
			f.checkSelected(t, item.Value, true, graphstore.Floor{})
		})
	}
}

func TestStagedVertexReleaseWithUnprojectedEdgeTopology(t *testing.T) {
	f := newGraphOnlyVertexFixture(t)
	ctx := t.Context()
	if err := f.graph.CertifyStorageEdgeTombstones(ctx); err != nil {
		t.Fatal(err)
	}
	f.graph.storage.omitsPermanentConnectedVertices = true
	// Start with an ordinary compatible cold descriptor. Dropping the
	// Edge bucket removes both endpoints from the dictionary.
	f.graph.vertices.PutWithExpiration(f.key, f.before.Value, f.before.Expiration)
	f.graph.vertices.ReleaseValue(f.key)
	edge := EdgeKey[string]{Tail: f.key, Head: f.other}
	if err := f.db.WithReadView(func(view *graphstore.ReadView) error {
		prepareTestUnprojectedEdges(t, f.graph, view, edge)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !f.graph.isolatedVertexLocked(f.key) || !f.graph.isolatedVertexLocked(f.other) {
		t.Fatal("fixture retained dictionary incidence")
	}
	const isolated = "isolated"
	finite := time.Now().Add(time.Hour)
	publish := func(items []VertexItem[string, string], wall int64) {
		t.Helper()
		tx, err := f.graph.BeginGraphOnlyVertexPut(ctx, items, hlc.Timestamp{WallNs: wall}, false, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Abort()
		var keys StorageKeys[string]
		for _, item := range items {
			keys.Vertices = append(keys.Vertices, item.Key)
		}
		expected := f.graph.AppliedTombstoneWitnesses()
		published, err := f.db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
			return tx.StoreRows(ctx, f.rows, snap, w, gen, keys)
		}, nil, expected)
		if err != nil {
			t.Fatal(err)
		}
		tx.StorageVerticesPublished(keys)
		if err := errors.Join(
			f.graph.StorageVertexTombstonesPublished(expected.Vertex, published.Vertex),
			f.graph.StorageEdgeWritePublished(expected.Edge, published.Edge, keys),
		); err != nil {
			t.Fatal(err)
		}
		if err := tx.StorageVerticesSettled(ctx, keys.Vertices); err != nil {
			t.Fatal(err)
		}
		tx.Commit()
	}
	check := func(key, value string, wantResident bool) {
		t.Helper()
		if _, _, resident, cold := f.graph.vertices.PeekResident(key); resident != wantResident || resident && !cold {
			t.Fatalf("Vertex %q descriptor = %t/%t, want resident=%t cold", key, resident, cold, wantResident)
		}
		if got, found, err := f.graph.ReadVertex(key); err != nil || !found || got != value {
			t.Fatalf("Vertex %q = %q/%t/%v, want %q", key, got, found, err, value)
		}
	}
	publish([]VertexItem[string, string]{
		{Key: f.key, Value: "outgoing finite", Expiration: finite},
		{Key: f.other, Value: "incoming finite", Expiration: finite},
		{Key: isolated, Value: "finite isolated", Expiration: finite},
	}, 2)
	check(f.key, "outgoing finite", true)
	check(f.other, "incoming finite", true)
	check(isolated, "finite isolated", false)

	publish([]VertexItem[string, string]{{Key: f.other, Value: "incoming permanent"}}, 3)
	check(f.other, "incoming permanent", false)
	check(f.key, "outgoing finite", true)

	cut, err := f.db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cut.Close() })
	tx, err := f.graph.PrepareStoredEdgeDelete(ctx, []EdgeKey[string]{edge}, hlc.Timestamp{WallNs: 4}, time.Time{}, true)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Abort()
	tx.Apply()
	keys := StorageKeys[string]{Edges: []EdgeKey[string]{edge}, SkipImplicitVertices: true}
	expected := f.graph.AppliedTombstoneWitnesses()
	published, err := f.db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
		return tx.StoreRows(ctx, f.rows, snap, w, gen, keys)
	}, nil, expected)
	if err != nil {
		t.Fatal(err)
	}
	tx.StorageEdgesPublished()
	if err := f.graph.StorageEdgeWritePublished(expected.Edge, published.Edge, keys); err != nil {
		t.Fatal(err)
	}
	tx.Commit()
	check(f.key, "outgoing finite", false)
	if f.graph.EdgeCount() != 0 || f.graph.VertexCount() != 3 || f.graph.VertexHLCCount() != 0 {
		t.Fatal("descriptor release changed logical occupancy or retained acknowledged clocks")
	}
	if _, found, err := f.rows.GetEdge(cut.Snapshot, cut.Generation, graphstore.EdgeKey[string](edge)); err != nil || !found {
		t.Fatalf("old topology pin lost the Edge: %t/%v", found, err)
	}
	if previous, found, err := f.rows.GetVertex(f.old.Snapshot, f.old.Generation, f.key); err != nil || !found || previous != f.before {
		t.Fatalf("original Vertex pin changed: %+v/%t/%v", previous, found, err)
	}
	if err := f.db.WithReadView(func(view *graphstore.ReadView) error {
		for _, key := range []string{f.key, f.other, isolated} {
			if degree, err := f.rows.GetTopologyDegree(view.Snapshot, view.Generation, key); err != nil || degree != (graphstore.TopologyDegree{}) {
				t.Fatalf("terminal degree for %q = %+v/%v", key, degree, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestReceiptFiniteConnectedPublicationSettlement(t *testing.T) {
	for _, trial := range []struct {
		name   string
		enable bool
		order  [2]int
	}{
		{name: "default", order: [2]int{0, 1}},
		{name: "promoting owner first", enable: true, order: [2]int{0, 1}},
		{name: "promoting owner last", enable: true, order: [2]int{1, 0}},
	} {
		t.Run(trial.name, func(t *testing.T) { testReceiptFiniteConnectedPublicationSettlement(t, trial.enable, trial.order) })
	}
}

func testReceiptFiniteConnectedPublicationSettlement(t *testing.T, enable bool, order [2]int) {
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
	const left, point, dormant, protected, clean = "left", "point", "dormant", "protected", "clean"
	now := time.Now().UTC().Truncate(time.Second)
	deadline := now.Add(2 * time.Hour)
	stamp := func(n int64) hlc.Timestamp { return hlc.Timestamp{WallNs: n, NodeID: hlc.NodeID{2}} }
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		if err := rows.PutVertex(w, gen, left, graphstore.Vertex[string]{HLC: stamp(1)}); err != nil {
			return err
		}
		for _, key := range []string{point, protected, clean} {
			if err := rows.PutVertex(w, gen, key, graphstore.Vertex[string]{Value: key, HLC: stamp(1), Expiration: deadline}); err != nil {
				return err
			}
		}
		for _, key := range []string{point, dormant} {
			if err := putTestResetEdge(rows, w, gen, graphstore.EdgeKey[string]{Tail: left, Head: key},
				graphstore.Edge{HLC: stamp(1)}, graphstore.Source{Weight: 1, HLC: stamp(1)}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(rows.EnsureSourceOrder(ctx, db), rows.EnsureIncomingEdgeIndex(ctx, db), db.EnsureTopologyStats(ctx), db.EnsureTombstoneDeadlines(ctx)); err != nil {
		t.Fatal(err)
	}
	graph := NewGraphCacheWithStaging[string, string](time.Hour)
	graph.RetainDanglingEdgeHistory()
	graph.applicationClock = func() time.Time { return now }
	EnableStorageKeyPrefixIndex(graph)
	if err := graph.EnableDurableContributionTombstoneRecovery(); err != nil {
		t.Fatal(err)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		if enable {
			return graph.RestoreReceiptStorageWithConnectedOmission(ctx, rows, view)
		}
		return graph.restoreConnectedStorage(ctx, rows, view, restoreStorageReceiptVertexHeaders|restoreStorageOmitStartupEdgeHeaders)
	}); err != nil {
		t.Fatal(err)
	}
	if err := graph.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(graph.CertifyStorageVertexTombstones(ctx), graph.CertifyStorageContributionTombstones(ctx), graph.CertifyStorageEdgeTombstones(ctx)); err != nil {
		t.Fatal(err)
	}
	if !graph.UsesSettledUnprojectedEdgeHeaders() || graph.storage.requestsFiniteConnectedOmission != enable {
		t.Fatal("Receipt restore did not select the requested policy")
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	checkResident := func(key string, want bool) {
		t.Helper()
		_, _, resident, cold := graph.vertices.PeekResident(key)
		if resident != want || resident && !cold || graph.StorageError() != nil {
			t.Fatalf("%q descriptor present=%t cold=%t, want present=%t, fault=%v", key, resident, cold, want, graph.StorageError())
		}
	}
	write := func(writer StorageRowWriter[string, string], keys StorageKeys[string], beforeFloors func() error, refused error) error {
		expected := graph.AppliedTombstoneWitnesses()
		published, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
			if err := writer.StoreRows(ctx, rows, snap, w, gen, keys); err != nil {
				return err
			}
			return refused
		}, nil, expected)
		if err != nil {
			return err
		}
		if err := beforeFloors(); err != nil {
			return err
		}
		return errors.Join(graph.StorageVertexTombstonesPublished(expected.Vertex, published.Vertex),
			graph.StorageEdgeWritePublished(expected.Edge, published.Edge, keys),
			graph.StorageContributionTombstonesPublished(expected.Contribution, published.Contribution, nil))
	}
	put, err := graph.BeginStoredVertexPutContext(ctx, []VertexItem[string, string]{{Key: point, Value: "updated", Expiration: deadline}}, stamp(2), false, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(put.Abort)
	putKeys := StorageKeys[string]{Vertices: []string{point}}
	if err := write(put, putKeys, func() error { put.StorageVerticesPublished(putKeys); return nil }, nil); err != nil {
		t.Fatal(err)
	}
	checkResident(point, true)
	if err := put.StorageVerticesSettled(ctx, putKeys.Vertices); err != nil {
		t.Fatal(err)
	}
	put.Commit()
	checkResident(point, !enable)
	beginAdd := func(key string, i int64, protected, overlap bool) (*EdgeAddTransaction[string, string], StorageKeys[string]) {
		t.Helper()
		item := EdgeItem[string]{Tail: left, Head: key, ContribID: ContribID{byte(i)}, Weight: 2, NoEndpointCreation: protected}
		if key == dormant {
			item.Expiration = now.Add(time.Hour)
		}
		var tx *EdgeAddTransaction[string, string]
		var err error
		if overlap {
			tx, err = graph.TryStoredEdgeBatchAppendOverPending(ctx, []EdgeItem[string]{item}, stamp(i))
		} else {
			tx, err = graph.TryStoredEdgeAppend(ctx, []EdgeItem[string]{item}, stamp(i), nil)
		}
		if err != nil || tx == nil {
			t.Fatalf("stage Add to %q = %v/%v", key, tx, err)
		}
		t.Cleanup(tx.Abort)
		if got := tx.Result(); len(got) != 1 || !got[0].Accepted {
			t.Fatalf("stage Add to %q did not accept its original: %+v", key, got)
		}
		return tx, StorageKeys[string]{Edges: []EdgeKey[string]{{Tail: left, Head: key}}, SkipImplicitVertices: protected}
	}
	for _, key := range []string{dormant, clean} {
		tx, keys := beginAdd(key, 3, key == clean, false)
		if err := write(tx, keys, func() error {
			tx.StorageVerticesPublished(keys)
			ack := keys
			ack.SkipImplicitVertices = true
			graph.StoragePublished(ack)
			return nil
		}, nil); err != nil {
			t.Fatal(err)
		}
		checkResident(key, true)
		if err := tx.StorageNewEdgesSettled(ctx); err != nil {
			t.Fatal(err)
		}
		tx.Commit()
		checkResident(key, !enable)
	}
	refusal := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("refuse original protected Add")}
	var owners [2]*StoredEdgeAddOwner[string, string]
	var keys StorageKeys[string]
	for i := range owners {
		var tx *EdgeAddTransaction[string, string]
		tx, keys = beginAdd(protected, int64(4+i), true, i != 0)
		if err := write(tx, keys, func() error { t.Fatal("refused WAL reached acknowledgement"); return nil }, refusal); !errors.Is(err, refusal) {
			t.Fatalf("original %d refusal = %v", i, err)
		}
		if err := tx.RetainStoredEdgeAppend(true); err != nil {
			t.Fatal(err)
		}
		owners[i] = tx.StoredEdgeAddOwner()
		if owners[i] == nil || !owners[i].RequiresIsolatedStorage() {
			t.Fatalf("original %d lost its independent row owner", i)
		}
		tx.Commit()
		checkResident(protected, true)
	}
	for step, which := range order {
		owner := owners[which]
		if err := write(owner, keys, owner.StorageRepairPublished, nil); err != nil {
			t.Fatal(err)
		}
		checkResident(protected, true)
		if err := owner.StorageFiniteEndpointsSettled(ctx); err != nil {
			t.Fatal(err)
		}
		checkResident(protected, step == 0 || !enable)
	}
	if graph.VertexCount() != 5 || graph.EdgeCount() != 4 || graph.ResidentEdgeCount() != 0 {
		t.Fatal("descriptor release changed logical occupancy")
	}
	for key, want := range map[string]string{point: "updated", dormant: "", protected: protected, clean: clean} {
		if got, found, err := graph.ReadVertex(key); err != nil || !found || got != want {
			t.Fatalf("Vertex %q = %q/%t/%v, want %q", key, got, found, err, want)
		}
	}
	if before, found, err := rows.GetVertex(old.Snapshot, old.Generation, point); err != nil || !found || before.Value != point || !before.Expiration.Equal(deadline) {
		t.Fatalf("old explicit Vertex = %+v/%t/%v", before, found, err)
	}
	if _, found, err := rows.GetVertex(old.Snapshot, old.Generation, dormant); err != nil || found {
		t.Fatalf("old pin acquired the revived Vertex: %t/%v", found, err)
	}
	if _, found, err := rows.GetEdge(old.Snapshot, old.Generation, graphstore.EdgeKey[string]{Tail: left, Head: protected}); err != nil || found {
		t.Fatalf("old pin acquired the protected Edge: %t/%v", found, err)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		for _, key := range []string{point, dormant, protected, clean} {
			header, found, err := rows.GetVertexHeader(ctx, view.Snapshot, view.Generation, key)
			want := deadline
			if key == dormant {
				want = now.Add(time.Hour)
			}
			if err != nil || !found || !header.Metadata.Expiration.Equal(want) {
				t.Fatalf("selected Vertex %q = %+v/%t/%v, want expiry %v", key, header, found, err, want)
			}
		}
		return view.Rows().VerifyGraphMetadata(ctx)
	}); err != nil {
		t.Fatal(err)
	}
}
