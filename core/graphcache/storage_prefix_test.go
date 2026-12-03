package graphcache

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestStoredPrefixesReplaceBothRadixIndexes(t *testing.T) {
	db, err := graphstore.Open(t.Context(), t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateRows(t.Context(), func(g uint64, _ *tarp.Snapshot, b graphstore.Writer) error {
		for _, key := range []string{"a", "a\x00", "b", "c"} {
			if err := rows.PutVertex(b, g, key, graphstore.Vertex[string]{Value: "searchable"}); err != nil {
				return err
			}
		}
		for _, head := range []string{"a", "a\x00", "b", "c"} {
			if err := putTestResetEdge(rows, b, g, graphstore.EdgeKey[string]{Tail: "a", Head: head}, graphstore.Edge{}, graphstore.Source{Weight: 1}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	view, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	c := NewGraphCacheWithStaging[string, string](time.Hour)
	EnableStorageKeyPrefixIndex(c)
	c.EnableSearchIndex(textExtract, compareStringID)
	if err := errors.Join(c.RestoreStorage(t.Context(), rows, view), view.Close()); err != nil {
		t.Fatal(err)
	}
	if c.prefixIndex != nil || c.headByTail != nil {
		t.Fatal("stored prefix or head index still has a resident radix")
	}
	ranges := []KeyRange{{Lower: "a", Upper: "b"}, {Lower: "c", Upper: "d"}}
	scope, err := NewQueryView(ranges, ranges)
	if err != nil {
		t.Fatal(err)
	}
	ctx := WithQueryView(t.Context(), scope)
	if got := c.CountByPrefixContext(ctx, ""); got != 3 {
		t.Fatalf("scoped count = %d", got)
	}
	var keys []string
	if result, err := c.ScanByPrefixPage(ctx, "", "c", 3, true, func(_ string, k, _ string) bool {
		keys = append(keys, k)
		return true
	}); result != PrefixScanComplete || err != nil || !reflect.DeepEqual(keys, []string{"a\x00", "a"}) {
		t.Fatalf("reverse cursor scan = %q, result=%v err=%v", keys, result, err)
	}
	var heads []string
	if more, ok := c.ScanEdgesByPrefixPage(ctx, "a", "", "a", "a", 4, func(_ string, _ string, _ string, head string, _ float32, _ time.Time) bool {
		heads = append(heads, head)
		return true
	}); more || !ok || !reflect.DeepEqual(heads, []string{"a\x00", "c"}) {
		t.Fatalf("exclusive head cursor = %q, more=%v ok=%v", heads, more, ok)
	}
	if results := c.SearchVertices("searchable", 5, "a"); len(results) != 2 {
		t.Fatalf("search with stored prefix = %+v", results)
	}
	victims, err := c.DeleteByPrefixKeysWithPreflight(ctx, "a", 1, func([]string) error { return nil })
	if err != nil || !reflect.DeepEqual(victims, []string{"a"}) {
		t.Fatalf("prefix delete = %q, %v", victims, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	result, err := c.ScanByPrefixPage(ctx, "a", "", 1, false, func(_, _, _ string) bool {
		t.Fatal("closed storage yielded a vertex")
		return true
	})
	if result != 0 || !errors.Is(err, tarp.ErrClosed) {
		t.Fatalf("closed prefix storage = %v, %v", result, err)
	}
}

func TestStoredPrefixDeleteCapsLiveCandidatesBeforeCausalFiltering(t *testing.T) {
	t.Run("generic writer", func(t *testing.T) { checkStoredPrefixDeleteCandidateCap(t, false) })
	t.Run("exact WAL owner", func(t *testing.T) { checkStoredPrefixDeleteCandidateCap(t, true) })
}

func checkStoredPrefixDeleteCandidateCap(t *testing.T, owned bool) {
	t.Helper()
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
	expiration := time.Now().Add(time.Hour)
	old, incoming := hlc.Timestamp{WallNs: 9}, hlc.Timestamp{WallNs: 10}
	newer := hlc.Timestamp{WallNs: 11}
	const first, second, third = "p:a", "p:a\x00", "p:b"
	if err := db.UpdateRows(ctx, func(g uint64, _ *tarp.Snapshot, b graphstore.Writer) error {
		for _, key := range []string{first, second, third} {
			if err := rows.PutVertex(b, g, key, graphstore.Vertex[string]{Value: key, HLC: old}); err != nil {
				return err
			}
		}
		return rows.PutFloor(b, g, graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: first}, graphstore.Floor{HLC: newer})
	}); err != nil {
		t.Fatal(err)
	}
	c := NewGraphCacheWithStaging[string, string](time.Hour)
	EnableStorageKeyPrefixIndex(c)
	view, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	restore := c.RestoreStorage
	if owned {
		restore = c.RestoreStorageForServing
	}
	if err := errors.Join(restore(ctx, rows, view), view.Close()); err != nil {
		t.Fatal(err)
	}
	if owned {
		if err := c.CompleteStorageRecovery(ctx); err != nil {
			t.Fatal(err)
		}
	}
	// Leave only the durable floor to decide the first row and only the
	// durable clock to account for the accepted second row.
	delete(c.vertexCausalBarriers, first)
	delete(c.vertexHLC, second)
	c.SetCausalMetadataLimits(CausalMetadataLimits{MaxVertexEntries: 3})
	preflight := func(keys []string) {
		t.Helper()
		if !slices.Equal(keys, []string{second}) {
			t.Fatalf("preflight victims = %q, want %q", keys, second)
		}
	}
	cancelled, cancel := context.WithCancel(ctx)
	defer cancel()
	apply := func(ctx context.Context, before func([]string) error) ([]string, *StoredVertexAbsence[string, string], error) {
		if !owned {
			keys, err := c.DeleteByPrefixFromCommittedCut(ctx, "p:", 2, incoming, expiration, before)
			return keys, nil, err
		}
		keys, owner, handled, err := c.TryOwnedPrefixDelete(ctx, "p:", 2, incoming, expiration, before)
		if !handled {
			t.Fatal("clean causal prefix Delete declined exact ownership")
		}
		return keys, owner, err
	}
	if victims, owner, err := apply(cancelled, func(keys []string) error {
		preflight(keys)
		cancel()
		return nil
	}); victims != nil || owner != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled prefix apply = %q, %v", victims, err)
	}
	if _, ok := c.GetVertex(second); !ok {
		t.Fatal("preflight cancellation deleted a Vertex")
	}
	victims, owner, err := apply(ctx, func(keys []string) error {
		preflight(keys)
		return nil
	})
	if err != nil || !slices.Equal(victims, []string{second}) || (owner != nil) != owned {
		t.Fatalf("prefix HLC victims = %q, %v", victims, err)
	}
	if stats := c.CausalMetadataStats(); stats.VertexEntries != 3 || stats.VertexRejected != 0 {
		t.Fatalf("prefix tombstone counted the existing key as new: %+v", stats)
	}
	keys := StorageKeys[string]{Vertices: victims}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		return db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
			if !owned {
				return c.StoreRows(ctx, rows, snap, w, gen, keys)
			}
			return owner.StoreTerminalRows(ctx, view, rows, w, keys, graphstore.Floor{HLC: incoming, Expiration: expiration})
		})
	}); err != nil {
		t.Fatal(err)
	}
	if owned {
		owner.StorageVerticesPublished(keys)
		if c.hasPendingVertexAbsencesLocked() || c.StorageError() != nil {
			t.Fatalf("exact acknowledgement did not release prefix victims: %v", c.StorageError())
		}
	}
	if err := db.WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
		for _, key := range []string{first, third} {
			if _, found, err := rows.GetVertexMetadata(snap, gen, key); !found || err != nil {
				t.Fatalf("retained %q: found=%t err=%v", key, found, err)
			}
		}
		floor, found, err := rows.GetFloor(snap, gen, graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: second})
		if !found || err != nil || floor.HLC != incoming || !floor.Expiration.Equal(expiration) {
			t.Fatalf("deleted Vertex floor = %+v, found=%t err=%v", floor, found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	delete(c.vertexHLC, third)
	victims, err = c.DeleteByPrefixFromCommittedCut(ctx, third, 1, incoming, time.Time{}, func(keys []string) error {
		if !slices.Equal(keys, []string{third}) {
			t.Fatalf("uncausal preflight victims = %q, want %q", keys, third)
		}
		return nil
	})
	if err != nil || !slices.Equal(victims, []string{third}) {
		t.Fatalf("uncausal victims = %q, %v", victims, err)
	}
	if stats := c.CausalMetadataStats(); stats.VertexEntries != 2 || stats.VertexRejected != 0 {
		t.Fatalf("no-D4 prefix Delete did not remove the cold causal identity: %+v", stats)
	}
}

func TestOwnedStoredPrefixDeleteIncludesOmittedVictims(t *testing.T) {
	t.Run("permanent", func(t *testing.T) { testOwnedStoredPrefixDeleteIncludesOmittedVictims(t, false) })
	t.Run("finite", func(t *testing.T) { testOwnedStoredPrefixDeleteIncludesOmittedVictims(t, true) })
}

func testOwnedStoredPrefixDeleteIncludesOmittedVictims(t *testing.T, finite bool) {
	type testCase struct {
		name    string
		causal  bool
		pending bool
	}
	cases := []testCase{{"floor-free", false, false}, {"D4", true, false}, {"pending D4", true, true}}
	if finite {
		cases = append(cases, testCase{"floor-free with pending D4", false, true})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = db.Close() }()
			rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
			if err != nil {
				t.Fatal(err)
			}
			const omitted, resident, untouched, masked = "target:a", "target:b", "other:a", "target:0"
			const elapsed, later = "target:!", "target:c"
			initial := []string{omitted, resident, untouched}
			omissions := []string{omitted, untouched}
			if tc.pending {
				initial = append(initial, masked)
				omissions = append(omissions, masked)
			}
			at := time.Now().UTC()
			before := graphstore.Vertex[string]{Value: "original", HLC: hlc.Timestamp{WallNs: 2}}
			if finite {
				before.Expiration = at.Add(time.Hour)
				initial = append(initial, elapsed, later)
				omissions = append(omissions, elapsed, later)
			}
			elapsedBefore := before
			elapsedBefore.Expiration = at.Add(-time.Hour)
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				for _, key := range initial {
					row := before
					if key == elapsed {
						row = elapsedBefore
					}
					if err := rows.PutVertex(w, gen, key, row); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			graph := NewGraphCacheWithStaging[string, string](time.Hour)
			EnableStorageKeyPrefixIndex(graph)
			if finite {
				// Keep the elapsed key physically retained, as it would be
				// between its deadline and the normal online GC cut.
				graph.applicationClock = func() time.Time { return at.Add(-2 * time.Hour) }
			}
			if err := db.WithReadView(func(view *graphstore.ReadView) error {
				return graph.RestoreStorageForServing(ctx, rows, view)
			}); err != nil {
				t.Fatal(err)
			}
			if err := graph.CompleteStorageRecovery(ctx); err != nil {
				t.Fatal(err)
			}
			graph.applicationClock = nil
			graph.storage.omitsPermanentIsolatedVertices = true
			graph.storage.omitsFiniteIsolatedVertices = finite
			for _, key := range omissions {
				if !graph.vertices.Detach(key) {
					t.Fatalf("missing original descriptor for %s", key)
				}
			}
			old, err := db.Read()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = old.Close() }()
			if finite {
				firstLive := omitted
				if tc.pending {
					firstLive = masked
				}
				for _, sample := range []struct {
					at   time.Time
					want string
				}{{elapsedBefore.Expiration.Add(-time.Nanosecond), elapsed}, {elapsedBefore.Expiration, firstLive}} {
					graph.mu.Lock()
					plan, err := graph.storedPrefixDeleteVictimsOnCutLocked(ctx, old, "target:", 1, nil, sample.at, nil)
					graph.mu.Unlock()
					if err != nil || !slices.Equal(plan.keys, []string{sample.want}) {
						t.Fatalf("oldest cutoff at %v = %q/%v, want %q", sample.at, plan.keys, err, sample.want)
					}
				}
			}
			var floor graphstore.Floor
			wantCausal, wantPhysical := 1, 1
			if finite {
				wantCausal += 2
				wantPhysical += 2
			}
			if tc.causal {
				floor = graphstore.Floor{HLC: hlc.Timestamp{WallNs: 3}, Expiration: at.Add(time.Hour)}
				wantCausal += 2
			}
			var pending *StoredVertexAbsence[string, string]
			var pendingFloor graphstore.Floor
			if tc.pending {
				pendingFloor = graphstore.Floor{HLC: hlc.Timestamp{WallNs: 4}, Expiration: at.Add(time.Hour)}
				outcomes, owner, err := graph.TryApplyOwnedPeerVertexDeletes(ctx, []string{masked}, pendingFloor.HLC, pendingFloor.Expiration)
				if err != nil || owner == nil || !slices.Equal(outcomes, DeleteOutcomes{{Accepted: true, Existed: true}}) {
					t.Fatalf("original pending mask = %v/%v/%v", outcomes, owner, err)
				}
				pending = owner
				wantCausal++
			}
			scope := StorageKeys[string]{Vertices: []string{omitted, resident}}
			victims, owner, used, err := graph.TryOwnedPrefixDelete(ctx, "target:", 2, floor.HLC, floor.Expiration, func(keys []string) error {
				if !slices.Equal(keys, scope.Vertices) {
					t.Fatalf("admitted prefix victims = %q, want %q", keys, scope.Vertices)
				}
				return nil
			})
			if err != nil || !used || owner == nil || !slices.Equal(victims, scope.Vertices) {
				t.Fatalf("prefix owner = %v/%t/%v, victims %q", owner, used, err, victims)
			}
			if graph.VertexCount() != wantPhysical || graph.vertices.Count() != 0 || graph.CausalMetadataStats().VertexEntries != wantCausal {
				t.Fatal("prefix victims changed the physical/resident census or the retained causal union incorrectly")
			}
			for _, key := range scope.Vertices {
				if _, found, err := graph.ReadVertex(key); err != nil || found {
					t.Fatalf("accepted prefix victim %s was exposed while awaiting its WAL: %t/%v", key, found, err)
				}
			}
			if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
				if floor.Expiration.IsZero() {
					return owner.StoreRows(ctx, rows, snap, w, gen, scope)
				}
				return owner.StoreTerminalRows(ctx, old, rows, w, scope, floor)
			}); err != nil {
				t.Fatal(err)
			}
			owner.StorageVerticesPublished(scope)
			if graph.StorageError() != nil || graph.hasPendingVertexAbsencesLocked() != (pending != nil) {
				t.Fatalf("acknowledging exact prefix victims left invalid state: %v", graph.StorageError())
			}
			if err := db.WithReadView(func(view *graphstore.ReadView) error {
				if pending != nil {
					row, found, err := rows.GetVertex(view.Snapshot, view.Generation, masked)
					if err != nil || !found || row != before || graph.pendingVertexAbsenceLocked(masked) != pending {
						t.Fatalf("new prefix WAL changed the earlier pending owner: %+v/%t/%v", row, found, err)
					}
				}
				if finite {
					for key, want := range map[string]graphstore.Vertex[string]{elapsed: elapsedBefore, later: before} {
						row, found, err := rows.GetVertex(view.Snapshot, view.Generation, key)
						if err != nil || !found || row != want {
							t.Fatalf("uncaptured finite key %s = %+v/%t/%v, want %+v", key, row, found, err, want)
						}
					}
				}
				for _, key := range scope.Vertices {
					if got, found, err := rows.GetVertex(old.Snapshot, old.Generation, key); err != nil || !found || got != before {
						t.Fatalf("old pinned victim %s = %+v/%t/%v", key, got, found, err)
					}
					if _, found, err := rows.GetVertex(view.Snapshot, view.Generation, key); err != nil || found {
						t.Fatalf("published victim %s remains present: %t/%v", key, found, err)
					}
					fk := graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: key}
					if got, found, err := rows.GetFloor(view.Snapshot, view.Generation, fk); err != nil || found == floor.Expiration.IsZero() || !equalStoredVertexFloor(got, floor) {
						t.Fatalf("published victim %s floor = %+v/%t/%v, want %+v", key, got, found, err, floor)
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if pending != nil {
				pendingScope := StorageKeys[string]{Vertices: []string{masked}}
				if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
					return graph.storage.withBorrowedRows(snap, gen, func(view *graphstore.ReadView) error {
						return pending.StoreTerminalRows(ctx, view, rows, w, pendingScope, pendingFloor)
					})
				}); err != nil {
					t.Fatal(err)
				}
				pending.StorageVerticesPublished(pendingScope)
				if graph.hasPendingVertexAbsencesLocked() || graph.StorageError() != nil {
					t.Fatalf("original D4 could not settle: %v", graph.StorageError())
				}
			}
			if value, found, err := graph.ReadVertex(untouched); err != nil || !found || value != before.Value {
				t.Fatalf("out-of-scope omitted Vertex was changed: %q/%t/%v", value, found, err)
			}
			if finite {
				if _, found, err := graph.ReadVertex(elapsed); err != nil || found {
					t.Fatalf("elapsed physical row was exposed: %t/%v", found, err)
				}
				if value, found, err := graph.ReadVertex(later); err != nil || !found || value != before.Value {
					t.Fatalf("later omitted Vertex failed to survive victim cap: %q/%t/%v", value, found, err)
				}
			}
		})
	}
}

func TestGraphOnlyPrefixDeleteOwnsPermanentConnectedPreimage(t *testing.T) {
	for _, name := range []string{"floor_free", "causal"} {
		t.Run(name, func(t *testing.T) {
			f := newGraphOnlyVertexFixture(t)
			ctx := t.Context()
			floor := graphstore.Floor{}
			if name == "causal" {
				floor = graphstore.Floor{HLC: hlc.Timestamp{WallNs: 2}, Expiration: time.Now().Add(time.Hour)}
			}
			scope := StorageKeys[string]{Vertices: []string{f.key}}
			preflight := func(keys []string) error {
				if !slices.Equal(keys, scope.Vertices) {
					t.Fatalf("bounded preflight keys = %q", keys)
				}
				return nil
			}
			if _, extra, _, err := f.graph.TryOwnedPrefixDelete(ctx, "target:", 1, floor.HLC, floor.Expiration, preflight); extra != nil ||
				!errors.Is(err, ErrStoredVertexPutPreimage) || f.graph.StorageError() != nil {
				t.Fatalf("unqualified Prefix Delete = %v/%v", extra, err)
			}
			keys, owner, handled, err := f.graph.TryGraphOnlyPrefixDelete(ctx, "target:", 1, floor.HLC, floor.Expiration, preflight)
			if err != nil || owner == nil || !handled || !slices.Equal(keys, scope.Vertices) || f.graph.VertexCount() != 1 {
				t.Fatalf("owned prefix = %q/%v/%t/%v, count=%d", keys, owner, handled, err, f.graph.VertexCount())
			}
			refused := errors.New("definite prefix WAL refusal")
			if err := f.writeAbsence(t, owner, floor, refused); !errors.Is(err, refused) {
				t.Fatalf("initial prefix WAL = %v", err)
			}
			if err := f.writeAbsence(t, owner, floor, nil); err != nil {
				t.Fatal(err)
			}
			owner.StorageVerticesPublished(scope)
			f.checkSelected(t, "", false, floor)
		})
	}
}
