package graphcache

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestStoredEdgeMutationsRequireMatchingSelectedProjection(t *testing.T) {
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	}()
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	key := EdgeKey[string]{Tail: "a", Head: "b"}
	physical := graphstore.EdgeKey[string](key)
	first, second := ContribID{1}, ContribID{2}
	write := func(g uint64, w graphstore.Writer) error {
		if err := rows.PutEdge(w, g, physical, graphstore.Edge{}); err != nil {
			return err
		}
		if err := rows.ReplaceSource(w, g, physical, graphstore.SourceID{ContribID: first}, nil, &graphstore.Source{
			HLC: hlc.Timestamp{WallNs: 1}, Weight: 7,
		}); err != nil {
			return err
		}
		if err := rows.ReplaceSource(w, g, physical, graphstore.SourceID{ContribID: second}, nil, &graphstore.Source{
			HLC: hlc.Timestamp{WallNs: 2}, Weight: -7,
		}); err != nil {
			return err
		}
		return errors.Join(rows.MarkIncomingEdgeIndex(w, g), rows.MarkSourceOrder(w, g))
	}
	if err := db.UpdateRows(ctx, func(g uint64, _ *tarp.Snapshot, w graphstore.Writer) error { return write(g, w) }); err != nil {
		t.Fatal(err)
	}
	hidden, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer hidden.Abort()
	if err := hidden.Apply(write); err != nil {
		t.Fatal(err)
	}
	if err := hidden.BuildTopologyStats(ctx); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(100, 0)
	stamp := hlc.Timestamp{WallNs: 3}
	tests := []struct {
		name string
		plan func(*GraphCache[string, string]) error
	}{
		{name: "Add", plan: func(graph *GraphCache[string, string]) error {
			tx, err := graph.TryStoredEdgeAppend(ctx, []EdgeItem[string]{{
				Tail: key.Tail, Head: key.Head, Weight: 3, ContribID: ContribID{3}, NoEndpointCreation: true,
			}}, stamp, nil)
			if tx != nil {
				tx.Abort()
			}
			return err
		}},
		{name: "EdgeDelete", plan: func(graph *GraphCache[string, string]) error {
			tx, err := graph.PrepareStoredEdgeDelete(ctx, []EdgeKey[string]{key}, stamp, now.Add(time.Hour), true)
			if tx != nil {
				tx.Abort()
			}
			return err
		}},
		{name: "ContributionDelete", plan: func(graph *GraphCache[string, string]) error {
			tx, err := graph.PrepareStoredEdgeContributionDelete(ctx, []EdgeContributionKey[string]{{
				Tail: key.Tail, Head: key.Head, ContribID: first,
			}}, stamp, now.Add(time.Hour))
			if tx != nil {
				tx.Abort()
			}
			return err
		}},
	}
	active, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := active.Close(); err != nil {
			t.Error(err)
		}
	}()
	newGraph := func() *GraphCache[string, string] {
		graph := NewGraphCacheWithStaging[string, string](time.Hour)
		graph.applicationClock = func() time.Time { return now }
		graph.RetainDanglingEdgeHistory()
		return graph
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			graph := newGraph()
			if err := graph.restoreStagedTestGraph(ctx, rows, hidden, now); err != nil {
				t.Fatal(err)
			}
			before := graph.edges.bucket(key.Tail, key.Head)
			if before == nil || before.fold.Count != 2 || before.fold.Weight != 0 {
				t.Fatalf("candidate missing retained zero-sum bucket: %+v", before)
			}
			// The selected graph has byte-identical header and Sources. These
			// bytes do not authorize mutation of the unselected projection.
			if err := test.plan(graph); !errors.Is(err, graphstore.ErrGenerationChanged) {
				t.Fatalf("stored Edge mutation used the wrong graph cut: %v", err)
			}
			if err := graph.StorageError(); !errors.Is(err, graphstore.ErrGenerationChanged) {
				t.Fatalf("wrong graph cut did not fence the candidate: %v", err)
			}
			serving := newGraph()
			if err := serving.RestoreStorage(ctx, rows, active); err != nil {
				t.Fatal(err)
			}
			if err := test.plan(serving); err != nil {
				t.Fatalf("selected zero-sum Edge failed planning: %v", err)
			}
			if bucket, _, _ := serving.edges.delete(key.Tail, key.Head); bucket == nil {
				t.Fatal("failed to simulate a missing complete-projection descriptor")
			}
			if err := test.plan(serving); !errors.Is(err, graphstore.ErrInvalidRow) {
				t.Fatalf("missing descriptor in a complete projection matched a committed Edge: %v", err)
			} else if !strings.Contains(err.Error(), "committed Edge has no applied topology descriptor") {
				t.Fatalf("checked primary with no descriptor was not distinguished: %v", err)
			}
			if _, present, err := rows.GetEdge(active.Snapshot, active.Generation, physical); err != nil || !present {
				t.Fatalf("retained zero-sum Edge missing from old pin: %t/%v", present, err)
			}
		})
	}
	t.Run("PendingTerminalOwner", func(t *testing.T) {
		graph := newGraph()
		if err := graph.RestoreStorage(ctx, rows, active); err != nil {
			t.Fatal(err)
		}
		owner, err := graph.TryApplyStoredTerminalEdgePut(ctx, EdgeItem[string]{
			Tail: key.Tail, Head: key.Head, NoEndpointCreation: true, CausalBarrier: true,
		}, hlc.Timestamp{WallNs: 2})
		if owner == nil || err != nil {
			t.Fatalf("failed to establish exact terminal owner: %v", err)
		}
		for _, test := range tests[1:] {
			if err := test.plan(graph); !errors.Is(err, errStoredEdgeAddNeedsOwner) {
				t.Fatalf("%s did not defer for the original owner: %v", test.name, err)
			}
			if err := graph.StorageError(); err != nil {
				t.Fatalf("%s fenced the original owner: %v", test.name, err)
			}
		}
		owners := StoredEdgeResetBatch[string, string]{owner}
		expected := graph.AppliedTombstoneWitnesses()
		published, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(g uint64, snapshot *tarp.Snapshot, w graphstore.Writer) error {
			return owners.StoreRows(ctx, rows, snapshot, w, g, StorageKeys[string]{Edges: []EdgeKey[string]{key}})
		}, nil, expected)
		if err != nil {
			t.Fatal(err)
		}
		if err := graph.StorageRetainedEdgeResetsPublished(expected.Edge, published.Edge, owners); err != nil {
			t.Fatal(err)
		}
		if graph.storage.detachedReset(physical) != nil {
			t.Fatal("acknowledged terminal owner remained detached")
		}
		if err := db.WithReadView(func(view *graphstore.ReadView) error {
			return rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, physical)
		}); err != nil {
			t.Fatal(err)
		}
		if _, present, err := rows.GetEdge(active.Snapshot, active.Generation, physical); err != nil || !present {
			t.Fatalf("original Edge disappeared from old pin: %t/%v", present, err)
		}
	})
}

func TestGraphFirstEdgeWriterPublishesOriginalCausalEffect(t *testing.T) {
	for _, mode := range []string{"born expired Put", "Delete with D4", "Delete with expired higher D4", "Delete without D4", "Add preserves floors"} {
		t.Run(mode, func(t *testing.T) {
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
			now := time.Unix(1000, 0).UTC()
			oldStamp, nextStamp := hlc.Timestamp{WallNs: 1}, hlc.Timestamp{WallNs: 5}
			oldHeader := graphstore.Edge{HLC: oldStamp, LastOrdinal: 3}
			oldD4 := graphstore.Floor{HLC: oldStamp, Expiration: now.Add(time.Hour)}
			if mode == "Delete with expired higher D4" {
				oldD4.HLC = hlc.Timestamp{WallNs: 9}
			}
			barrier := graphstore.FloorKey[string]{Kind: graphstore.EdgeBarrier, Tail: key.Tail, Head: key.Head}
			tombstone := graphstore.FloorKey[string]{Kind: graphstore.EdgeTombstone, Tail: key.Tail, Head: key.Head}
			source := graphstore.Source{Weight: 2, HLC: oldStamp}
			update := func(f func(uint64, *tarp.Snapshot, graphstore.Writer) error) {
				t.Helper()
				if err := db.UpdateRows(ctx, f); err != nil {
					t.Fatal(err)
				}
			}
			update(func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				return errors.Join(
					putTestResetEdge(rows, w, gen, physical, oldHeader, source),
					rows.PutFloor(w, gen, barrier, graphstore.Floor{HLC: oldStamp}),
					rows.PutFloor(w, gen, tombstone, oldD4),
					rows.MarkSourceOrder(w, gen),
				)
			})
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
			if mode == "Delete with expired higher D4" {
				now = oldD4.Expiration.Add(time.Second)
				graph.edgeTombstoneDeadlines.remove(key)
			}
			var removals AppliedEdgeRemovals[string]
			want := edgeCausalPreimage{}
			switch mode {
			case "born expired Put":
				item := EdgeItem[string]{Tail: key.Tail, Head: key.Head, CausalBarrier: true}
				cancelled, cancel := context.WithCancel(ctx)
				cancel()
				if _, _, err := graph.PutEdgesCapturingStorageEffects(cancelled, []EdgeItem[string]{item}, nextStamp, nil, true); !errors.Is(err, context.Canceled) {
					t.Fatalf("cancelled Put acquired causal ownership: %v", err)
				}
				outcomes, effects, err := graph.PutEdgesCapturingStorageEffects(t.Context(), []EdgeItem[string]{item, item}, nextStamp, nil, true)
				if err != nil || len(outcomes) != 2 || outcomes[0] != PutOutcomeExpired {
					t.Fatalf("graph-first Put = %v, %v", outcomes, err)
				}
				removals = effects.Removals
				want.barrier = nextStamp
			case "Add preserves floors":
				outcomes, effects, err := graph.AddEdgesCapturingStorageEffects(ctx, []EdgeItem[string]{
					{Tail: key.Tail, Head: key.Head, Weight: 12, ContribID: ContribID{2}},
				}, nextStamp, nil)
				if err != nil || len(outcomes) != 1 || !outcomes[0].Accepted {
					t.Fatalf("graph-first Add = %v/%v", outcomes, err)
				}
				removals = effects.Floors
				want = edgeCausalPreimage{present: true, header: oldHeader, barrier: oldStamp,
					tombstone: tombstoneEntry{ts: oldStamp, expiration: oldD4.Expiration}}
			default:
				deadline := time.Time{}
				want.tombstone = tombstoneEntry{ts: oldD4.HLC, expiration: oldD4.Expiration}
				if mode == "Delete with D4" || mode == "Delete with expired higher D4" {
					deadline = now.Add(2 * time.Hour)
					if mode == "Delete with D4" {
						want.tombstone = tombstoneEntry{ts: nextStamp, expiration: deadline}
					}
				}
				outcomes, ownership, err := graph.DeleteEdgesCapturingRemovals(t.Context(), []EdgeKey[string]{key, key}, nextStamp, deadline, true)
				if err != nil || len(outcomes) != 2 || !outcomes[0].Existed || outcomes[1].Existed {
					t.Fatalf("graph-first Delete = %v, %v", outcomes, err)
				}
				removals = ownership
			}
			write := func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
				return graph.StoreRows(ctx, rows, snap, w, gen, StorageKeys[string]{
					Edges: []EdgeKey[string]{key}, SkipImplicitVertices: true, EdgeRemovals: removals,
				})
			}
			update(func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				return rows.PutFloor(w, gen, barrier, graphstore.Floor{HLC: nextStamp})
			})
			if err := db.UpdateRows(ctx, write); !errors.Is(err, graphstore.ErrInvalidRow) {
				t.Fatalf("graph-first writer accepted a changed durable predecessor: %v", err)
			}
			update(func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				return rows.PutFloor(w, gen, barrier, graphstore.Floor{HLC: oldStamp})
			})
			// The fixture restored the original rows through two explicit
			// commits. Acknowledge the new witness before repairing the WAL.
			if err := db.WithReadView(func(view *graphstore.ReadView) error {
				witness, err := view.EdgeTombstoneWitness(ctx)
				if err != nil {
					return err
				}
				return graph.StorageEdgeTombstonesPublished(graph.appliedEdgeTombstoneWitness(), witness)
			}); err != nil {
				t.Fatal(err)
			}
			// Prove the WAL floor encoding comes from this operation's accepted
			// image, even when the mutable resident floor has different bytes.
			graph.mu.Lock()
			graph.setEdgeCausalBarrierLocked(key, hlc.Timestamp{WallNs: 9})
			graph.setEdgeTombstoneLocked(key.Tail, key.Head, hlc.Timestamp{WallNs: 9}, now.Add(3*time.Hour))
			graph.mu.Unlock()
			update(write)
			if err := db.WithReadView(func(view *graphstore.ReadView) error {
				got, err := readStoredEdgeCausalPreimage(ctx, rows, view, physical)
				if err != nil || !got.equal(want) {
					t.Fatalf("committed floors = %+v/%v, want %+v", got, err, want)
				}
				if want.present {
					id := graphstore.SourceID{ContribID: ContribID{2}}
					row, found, err := rows.GetSource(view.Snapshot, view.Generation, physical, id)
					if err != nil || !found || row.Weight != 12 || row.HLC != nextStamp {
						t.Fatalf("committed Add Source = %+v/%t/%v", row, found, err)
					}
					return nil
				}
				return rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, physical)
			}); err != nil {
				t.Fatal(err)
			}
			pinned, err := readStoredEdgeCausalPreimage(ctx, rows, old, physical)
			if err != nil || !pinned.present || pinned.header != oldHeader || pinned.barrier != oldStamp || !pinned.tombstone.matchesFloor(oldD4) {
				t.Fatalf("old pin lost the original causal rows: %+v/%v", pinned, err)
			}
		})
	}
}

func TestSettledEdgeWritesCheckAbsentBucketOnBothCuts(t *testing.T) {
	type stagedWrite interface {
		Abort()
		StoreRows(context.Context, *graphstore.Rows[string, string], *tarp.Snapshot, graphstore.Writer, uint64, StorageKeys[string]) error
	}
	for _, kind := range []string{"Add", "Delete", "ContributionDelete"} {
		for _, phase := range []string{"admission", "publication"} {
			t.Run(kind+"/"+phase, func(t *testing.T) {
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
				now := time.Unix(100, 0)
				key := EdgeKey[string]{Tail: "tail", Head: "head"}
				stamp := hlc.Timestamp{WallNs: 3}
				physical := graphstore.EdgeKey[string](key)
				d3 := graphstore.FloorKey[string]{Kind: graphstore.EdgeBarrier, Tail: key.Tail, Head: key.Head}
				d4 := graphstore.FloorKey[string]{Kind: graphstore.EdgeTombstone, Tail: key.Tail, Head: key.Head}
				oldFloor := graphstore.Floor{HLC: hlc.Timestamp{WallNs: 1}, Expiration: now.Add(time.Hour)}
				if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
					return errors.Join(
						rows.PutFloor(w, gen, d3, graphstore.Floor{HLC: oldFloor.HLC}),
						rows.PutFloor(w, gen, d4, oldFloor),
						rows.MarkSourceOrder(w, gen),
					)
				}); err != nil {
					t.Fatal(err)
				}
				if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
					t.Fatal(err)
				}
				if kind == "ContributionDelete" {
					if err := errors.Join(rows.EnsureIncomingEdgeIndex(ctx, db), db.EnsureTopologyStats(ctx)); err != nil {
						t.Fatal(err)
					}
				}
				oldCut, err := db.Read()
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = oldCut.Close() })
				graph := NewGraphCacheWithStaging[string, string](time.Hour)
				graph.applicationClock = func() time.Time { return now }
				if kind == "ContributionDelete" {
					graph.RetainDanglingEdgeHistory()
					if err := graph.EnableDurableContributionTombstoneRecovery(); err != nil {
						t.Fatal(err)
					}
					if err := graph.RestoreGraphOnlyStorageWithConnectedOmission(ctx, rows, oldCut); err != nil {
						t.Fatal(err)
					}
					if err := graph.CompleteStorageRecovery(ctx); err != nil {
						t.Fatal(err)
					}
					if err := errors.Join(graph.CertifyStorageVertexTombstones(ctx), graph.CertifyStorageContributionTombstones(ctx),
						graph.CertifyStorageEdgeTombstones(ctx)); err != nil {
						t.Fatal(err)
					}
					if !graph.UsesSettledUnprojectedEdgeHeaders() {
						t.Fatal("Contribution Delete requires the certified Edge cut")
					}
				} else {
					if err := graph.RestoreStorage(ctx, rows, oldCut); err != nil {
						t.Fatal(err)
					}
					if err := graph.CertifyStorageEdgeTombstones(ctx); err != nil {
						t.Fatal(err)
					}
				}
				orphan := graphstore.SourceID{ContribID: ContribID{1}}
				contribution := EdgeContributionKey[string]{Tail: key.Tail, Head: key.Head, ContribID: ContribID{2}}
				keys := StorageKeys[string]{Edges: []EdgeKey[string]{key}, SkipImplicitVertices: true}
				if kind == "ContributionDelete" {
					keys = StorageKeys[string]{Contributions: []EdgeContributionKey[string]{contribution}}
				}
				writeOrphan := func() {
					t.Helper()
					if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
						if err := rows.PutEdge(w, gen, physical, graphstore.Edge{}); err != nil {
							return err
						}
						return rows.ReplaceSource(w, gen, physical, orphan, nil, &graphstore.Source{HLC: stamp, Weight: 7})
					}); err != nil {
						t.Fatal(err)
					}
					// Drop only the header and incoming key from a valid scoped bucket.
					if err := db.Update(func(gen uint64, _ *tarp.Snapshot, b *tarp.WriteBatch) error {
						return rows.DeleteEdge(b, gen, physical)
					}); err != nil {
						t.Fatal(err)
					}
				}
				if phase == "admission" {
					writeOrphan()
				}
				begin := func() (stagedWrite, error) {
					if kind == "Add" {
						tx, err := graph.TryStoredEdgeAppend(ctx, []EdgeItem[string]{{
							Tail: key.Tail, Head: key.Head, ContribID: ContribID{2}, Weight: 2, NoEndpointCreation: true,
						}}, stamp, nil)
						if tx == nil {
							return nil, err
						}
						if outcome := tx.Result()[0]; !outcome.Accepted || outcome.Effective != 2 {
							t.Errorf("Add result = %+v", outcome)
						}
						return tx, err
					}
					if kind == "ContributionDelete" {
						tx, err := graph.TryPrepareStoredContributionDeleteOnAbsentEdges(ctx, keys.Contributions, stamp, now.Add(2*time.Hour), true)
						if tx == nil {
							return nil, err
						}
						if outcome := tx.Result()[0]; !outcome.Accepted || outcome.Existed {
							t.Errorf("Contribution Delete result = %+v", outcome)
						}
						tx.Apply()
						return tx, err
					}
					tx, err := graph.PrepareStoredEdgeDelete(ctx, []EdgeKey[string]{key}, stamp, now.Add(2*time.Hour), true)
					if tx == nil {
						return nil, err
					}
					if outcome := tx.Result()[0]; !outcome.Accepted || outcome.Existed {
						t.Errorf("Delete result = %+v", outcome)
					}
					tx.Apply()
					return tx, err
				}
				tx, err := begin()
				if tx != nil {
					t.Cleanup(tx.Abort)
				}
				if phase == "admission" {
					if tx != nil || !errors.Is(err, graphstore.ErrInvalidRow) ||
						!strings.Contains(err.Error(), "orphan Source rows without an Edge") ||
						!errors.Is(graph.StorageError(), graphstore.ErrInvalidRow) {
						t.Fatalf("orphan Source passed admission: transaction=%t, error=%v, storage=%v", tx != nil, err, graph.StorageError())
					}
				} else {
					if tx == nil || err != nil {
						t.Fatalf("clean absent bucket failed admission: transaction=%t, error=%v", tx != nil, err)
					}
					writeOrphan()
					if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
						return tx.StoreRows(ctx, rows, snap, w, gen, keys)
					}); !errors.Is(err, graphstore.ErrInvalidRow) || !strings.Contains(err.Error(), "orphan Source rows without an Edge") {
						t.Fatalf("publication did not reject the orphan Source: %v", err)
					}
					tx.Abort()
				}
				if graph.edges.bucket(key.Tail, key.Head) != nil {
					t.Fatal("rejected operation left a bucket in the applied topology")
				}
				if err := rows.VerifyNoEdgeRows(ctx, oldCut.Snapshot, oldCut.Generation, physical); err != nil {
					t.Fatalf("old pin changed: %v", err)
				}
				if err := db.WithReadView(func(current *graphstore.ReadView) error {
					before, err := readStoredEdgeCausalPreimage(ctx, rows, current, physical)
					if err == nil && (before.present || before.barrier != oldFloor.HLC || !before.tombstone.matchesFloor(oldFloor)) {
						t.Fatalf("failed edit published a primary or floor: %+v", before)
					}
					_, found, floorErr := rows.GetFloor(current.Snapshot, current.Generation, contributionDeleteFloor(contribution))
					if found {
						t.Fatal("failed write published a Contribution floor")
					}
					return errors.Join(err, floorErr)
				}); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}
