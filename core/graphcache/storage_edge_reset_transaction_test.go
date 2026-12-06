package graphcache

import (
	"context"
	"errors"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/storage/scratch"
	"github.com/anaregdesign/tarp"
)

func TestEdgeResetTransactionStagesBeforePublishing(t *testing.T) {
	for _, name := range []string{"GraphOnly", "Receipt", "Receipt projected terminal"} {
		t.Run(name, func(t *testing.T) {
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
			now := time.Now()
			key := graphstore.EdgeKey[string]{Tail: "a", Head: "b"}
			other := graphstore.EdgeKey[string]{Tail: key.Tail, Head: "other"}
			oldStamp := hlc.Timestamp{WallNs: 2}
			floorStamp := hlc.Timestamp{WallNs: 1}
			first, next := now.Add(time.Hour).UTC(), now.Add(2*time.Hour).UTC()
			if err := db.UpdateRows(ctx, func(g uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				return errors.Join(
					rows.PutVertex(w, g, key.Tail, graphstore.Vertex[string]{Value: "tail"}),
					rows.PutVertex(w, g, key.Head, graphstore.Vertex[string]{Value: "head"}),
					putTestResetEdge(rows, w, g, key, graphstore.Edge{HLC: oldStamp}, graphstore.Source{HLC: oldStamp, Weight: 3}),
					rows.PutFloor(w, g, graphstore.FloorKey[string]{Kind: graphstore.EdgeTombstone, Tail: key.Tail, Head: key.Head}, graphstore.Floor{HLC: floorStamp, Expiration: first}),
					rows.PutFloor(w, g, graphstore.FloorKey[string]{Kind: graphstore.EdgeTombstone, Tail: other.Tail, Head: other.Head}, graphstore.Floor{HLC: floorStamp, Expiration: next}),
					rows.MarkSourceOrder(w, g),
				)
			}); err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(db.EnsureTombstoneDeadlines(ctx), rows.EnsureIncomingEdgeIndex(ctx, db), db.EnsureTopologyStats(ctx)); err != nil {
				t.Fatal(err)
			}
			var c *GraphCache[string, string]
			projectedReceipt := name == "Receipt projected terminal"
			if name == "Receipt" {
				c = recoverTestReceiptTopology(t, db, rows, func() time.Time { return now })
			} else {
				c = NewGraphCacheWithStaging[string, string](time.Hour)
				c.applicationClock = func() time.Time { return now }
				restore := c.RestoreGraphOnlyStorageForServing
				if projectedReceipt {
					if err := c.EnableDurableContributionTombstoneRecovery(); err != nil {
						t.Fatal(err)
					}
					restore = c.RestoreReceiptStorageForServing
				}
				if err := db.WithReadView(func(view *graphstore.ReadView) error {
					return restore(ctx, rows, view)
				}); err != nil {
					t.Fatal(err)
				}
				if err := c.CompleteStorageRecovery(ctx); err != nil {
					t.Fatal(err)
				}
				if err := errors.Join(c.CertifyStorageVertexTombstones(ctx), c.CertifyStorageEdgeTombstones(ctx)); err != nil {
					t.Fatal(err)
				}
				if projectedReceipt {
					if err := c.CertifyStorageContributionTombstones(ctx); err != nil {
						t.Fatal(err)
					}
				}
			}
			old, err := db.Read()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = old.Close() })
			if !projectedReceipt && !c.UsesSettledUnprojectedEdgeHeaders() {
				prepareTestUnprojectedEdges(t, c, old, EdgeKey[string](key))
			}
			priorBucket := c.edges.bucket(key.Tail, key.Head)
			if projectedReceipt != (priorBucket != nil) {
				t.Fatal("fixture does not have the expected Edge projection")
			}
			item := EdgeItem[string]{Tail: key.Tail, Head: key.Head, Weight: 7, NoEndpointCreation: true}
			outcome := PutOutcomeAppliedAndLive
			if projectedReceipt {
				item.Expiration = now
				outcome = PutOutcomeExpired
			}
			stamp := hlc.Timestamp{WallNs: 3}
			begin := func() *EdgeResetTransaction[string, string] {
				t.Helper()
				tx, err := c.BeginStoredLocalEdgePuts(ctx, []EdgeItem[string]{item}, stamp, &WriteAdmission{RequireLiveEndpoints: true})
				if err != nil || tx == nil || !slices.Equal(tx.Result(), []PutOutcome{outcome}) {
					t.Fatalf("begin existing Reset = %+v/%v", tx, err)
				}
				return tx
			}
			priorOccupancy := c.storage.unprojectedEdgeCount
			checkUnapplied := func() {
				t.Helper()
				if c.edges.bucket(key.Tail, key.Head) != priorBucket || c.storage.unprojectedEdgeCount != priorOccupancy ||
					priorBucket != nil && priorBucket.lastPutTimestamp() != oldStamp {
					t.Fatal("prepared Reset changed the Edge projection")
				}
			}
			write := func(tx *EdgeResetTransaction[string, string], refuse error) error {
				t.Helper()
				expected := c.AppliedTombstoneWitnesses()
				published, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(g uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
					if err := tx.StoreRows(ctx, rows, snap, w, g, StorageKeys[string]{}); err != nil {
						return err
					}
					checkUnapplied()
					return refuse
				}, nil, expected)
				if err != nil {
					return err
				}
				checkUnapplied()
				return tx.StorageEdgeResetsPublished(expected.Edge, published.Edge)
			}
			func() {
				tx := begin()
				defer tx.Abort()
				before := db.CommittedRevision()
				assertTransactionPanics(t, tx.Commit)
				canceled, cancel := context.WithCancel(ctx)
				cancel()
				if err := tx.StoreRows(canceled, rows, old.Snapshot, nil, old.Generation, StorageKeys[string]{}); !errors.Is(err, context.Canceled) {
					t.Fatalf("an already canceled writer = %v", err)
				}
				decisions := tx.Result()
				decisions[0] = PutOutcomeSuperseded
				if !slices.Equal(tx.Result(), []PutOutcome{outcome}) {
					t.Fatal("the returned decisions changed the original transaction")
				}
				refusal := errors.New("refuse prepared Reset")
				for range 2 {
					if err := write(tx, refusal); !errors.Is(err, refusal) || db.CommittedRevision() != before {
						t.Fatalf("refused Reset advanced its cut: %v", err)
					}
				}
				checkUnapplied()
				tx.Abort()
				if err := tx.StoreRows(ctx, rows, old.Snapshot, nil, old.Generation, StorageKeys[string]{}); !errors.Is(err, errStorageStageClosed) {
					t.Fatalf("aborted writer = %v", err)
				}
				assertTransactionPanics(t, func() { tx.RetainForRepair() })
			}()
			func() {
				tx := begin()
				defer tx.Abort()
				err := db.UpdateRows(ctx, func(g uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
					return tx.StoreRows(ctx, rows, snap, w, g+1, StorageKeys[string]{})
				})
				if !errors.Is(err, ErrStoredEdgeResetPreimage) {
					t.Fatalf("wrong writer cut was accepted: %v", err)
				}
				checkUnapplied()
			}()
			if name == "Receipt" {
				func() {
					tx := begin()
					defer tx.Abort()
					original := graphstore.Source{HLC: oldStamp, Weight: 3}
					foreign := graphstore.Source{HLC: oldStamp, Weight: 18}
					if err := db.UpdateRows(ctx, func(g uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
						return rows.ReplaceSource(w, g, key, graphstore.SourceID{}, &original, &foreign)
					}); err != nil {
						t.Fatal(err)
					}
					before := db.CommittedRevision()
					if err := write(tx, nil); !errors.Is(err, ErrStoredEdgeResetPreimage) || db.CommittedRevision() != before {
						t.Fatalf("different Source at the original HLC advanced the cut: %v", err)
					}

					// Lend the selected physical key directly so the fixture
					// corrupts the current Source incarnation and leaves its
					// order row and Edge header intact.
					primary := testPhysicalSourceRow(t, old, rows, key, graphstore.SourceID{}, original)
					writePrimary := func(payload []byte) {
						t.Helper()
						if err := db.Update(func(gen uint64, snap *tarp.Snapshot, batch *tarp.WriteBatch) error {
							if gen != old.Generation {
								return graphstore.ErrGenerationChanged
							}
							if _, err := snap.Get(primary.Key); err != nil {
								return err
							}
							batch.Put(primary.Key, payload)
							return nil
						}); err != nil {
							t.Fatal(err)
						}
					}
					writePrimary(nil)
					before = db.CommittedRevision()
					if err := write(tx, nil); !errors.Is(err, graphstore.ErrInvalidRow) || errors.Is(err, ErrStoredEdgeResetPreimage) || db.CommittedRevision() != before {
						t.Fatalf("malformed Source must surface a storage failure: %v", err)
					}
					checkUnapplied()
					writePrimary(primary.Value)
				}()
			}
			func() {
				tx := begin()
				defer tx.Abort()
				if err := write(tx, nil); err != nil {
					t.Fatal(err)
				}
				if c.edges.bucket(key.Tail, key.Head) != nil || c.storage.unprojectedEdgeCount != priorOccupancy ||
					c.storage.detachedReset(key) != nil {
					t.Fatal("publication retained the temporary Reset projection")
				}
				tx.Commit()
			}()
			if got, found := c.GetWeight(key.Tail, key.Head); found == projectedReceipt || found && got != item.Weight {
				t.Fatalf("selected Reset weight = %v/%t, terminal=%t", got, found, projectedReceipt)
			}
			if cut := c.storage.edgeFloors.Load(); cut.census.Tombstones != 1 || !cut.oldest.Equal(next) || c.StorageError() != nil {
				t.Fatalf("selected Reset did not acknowledge its new oldest deadline: %+v/%v", cut, c.StorageError())
			}
			if projectedReceipt {
				if err := db.WithReadView(func(view *graphstore.ReadView) error {
					floors, err := rows.ReadEdgeCausalFloors(ctx, view.Rows(), key)
					if err != nil || floors.Barrier != stamp {
						t.Fatalf("terminal Reset has no selected D3: %+v/%v", floors, err)
					}
					return rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, key)
				}); err != nil {
					t.Fatal(err)
				}
			}
			if !projectedReceipt {
				if err := db.WithReadView(func(view *graphstore.ReadView) error {
					header, found, err := rows.GetEdge(view.Snapshot, view.Generation, key)
					if err != nil || !found || header != (graphstore.Edge{HLC: stamp}) {
						t.Fatalf("selected Reset Edge header = %+v/%t/%v", header, found, err)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			source, found, err := rows.GetSource(old.Snapshot, old.Generation, key, graphstore.SourceID{})
			if err != nil || !found || source.Weight != 3 {
				t.Fatalf("old pin observed a new Reset: %+v/%t/%v", source, found, err)
			}
		})
	}
}

func TestEdgeResetTransactionRequiresOriginalCut(t *testing.T) {
	ctx := t.Context()
	key := graphstore.EdgeKey[string]{Tail: "a", Head: "b"}
	id := graphstore.SourceID{ContribID: ContribID{7}}
	named := graphstore.Source{HLC: hlc.Timestamp{WallNs: 3}, Weight: 11}
	c, db, rows := newStoredEdgeReadTestGraph(t, time.Time{}, func(rows *graphstore.Rows[string, string], g uint64, w graphstore.Writer, edge graphstore.EdgeKey[string]) error {
		return errors.Join(rows.ReplaceSource(w, g, edge, id, nil, &named), rows.MarkSourceOrder(w, g))
	})
	if err := errors.Join(rows.EnsureIncomingEdgeIndex(ctx, db), db.EnsureTopologyStats(ctx),
		c.CertifyStorageVertexTombstones(ctx), c.CertifyStorageEdgeTombstones(ctx)); err != nil {
		t.Fatal(err)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		prepareTestUnprojectedEdges(t, c, view, EdgeKey[string](key))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	begin := func(barrier bool) *EdgeResetTransaction[string, string] {
		t.Helper()
		item := EdgeItem[string]{Tail: key.Tail, Head: key.Head, Weight: 5, CausalBarrier: barrier, NoEndpointCreation: true}
		tx, err := c.BeginStoredPeerEdgePuts(ctx, []EdgeItem[string]{item}, hlc.Timestamp{WallNs: 2})
		if err != nil || tx == nil || len(tx.owners) != 1 {
			t.Fatalf("prepare Reset, barrier=%t: %v/%v", barrier, tx, err)
		}
		return tx
	}
	write := func(writer StorageRowWriter[string, string]) (graphstore.EdgeTombstoneWitness, error) {
		witnesses, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(g uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
			return writer.StoreRows(ctx, rows, snap, w, g, StorageKeys[string]{})
		}, nil, c.AppliedTombstoneWitnesses())
		return witnesses.Edge, err
	}

	func() {
		tx := begin(true)
		defer tx.Abort()
		if tx.owners[0].effect.removeHeader {
			t.Fatal("the planned barrier must preserve the newer Source")
		}
		editNamed := func(before, after *graphstore.Source) {
			t.Helper()
			if err := db.UpdateRows(ctx, func(g uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				return rows.ReplaceSource(w, g, key, id, before, after)
			}); err != nil {
				t.Fatal(err)
			}
		}
		editNamed(&named, nil)
		before := db.CommittedRevision()
		if _, err := write(tx); !errors.Is(err, ErrStoredEdgeResetPreimage) || db.CommittedRevision() != before {
			t.Fatalf("the barrier accepted a cut missing its required survivor: %v", err)
		}
		editNamed(nil, &named)
	}()

	tx := begin(false)
	defer tx.Abort()
	previous := c.AppliedTombstoneWitnesses().Edge
	if _, err := write(tx); err != nil {
		t.Fatal(err)
	}
	selected := db.CommittedRevision()
	if _, err := write(tx); !errors.Is(err, ErrStoredEdgeResetPreimage) || db.CommittedRevision() != selected {
		t.Fatalf("a fresh writer accepted its own selected postimage: %v", err)
	}
	owners := tx.RetainForRepair()
	tx.Commit()
	published, err := write(owners)
	if err != nil {
		t.Fatalf("exact repair rejected its original selected postimage: %v", err)
	}
	if err := c.StorageRetainedEdgeResetsPublished(previous, published, owners); err != nil {
		t.Fatal(err)
	}
	if got, found := c.GetWeight(key.Tail, key.Head); !found || got != 16 || c.StorageError() != nil {
		t.Fatalf("expected one replacement and one surviving Source, got %g/%t/%v", got, found, c.StorageError())
	}
}

func TestEdgeResetTransactionFoldsOrderedSlotsOverSelectedRows(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC()
	stamp := func(n int64) hlc.Timestamp { return hlc.Timestamp{WallNs: n} }
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	edge := func(head string) graphstore.EdgeKey[string] {
		return graphstore.EdgeKey[string]{Tail: "tail", Head: head}
	}
	withoutSuffix, withSuffix := edge("recreate"), edge("retain")
	created, floorOnly, blocked := edge("new"), edge("terminal"), edge("blocked")
	newer := [2]graphstore.SourceID{{ContribID: ContribID{1}}, {ContribID: ContribID{2}}}
	tombstone := func(key graphstore.EdgeKey[string]) graphstore.FloorKey[string] {
		return graphstore.FloorKey[string]{Kind: graphstore.EdgeTombstone, Tail: key.Tail, Head: key.Head}
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		for _, key := range []string{"tail", withoutSuffix.Head, withSuffix.Head, created.Head, floorOnly.Head, blocked.Head} {
			if err := rows.PutVertex(w, gen, key, graphstore.Vertex[string]{Value: key}); err != nil {
				return err
			}
		}
		for _, key := range []graphstore.EdgeKey[string]{withoutSuffix, withSuffix} {
			if err := putTestResetEdge(rows, w, gen, key, graphstore.Edge{HLC: stamp(5), LastOrdinal: 17}, graphstore.Source{HLC: stamp(5), Weight: 9}); err != nil {
				return err
			}
		}
		return errors.Join(
			rows.ReplaceSource(w, gen, withSuffix, newer[0], nil, &graphstore.Source{HLC: stamp(6), Weight: 1e20}),
			rows.ReplaceSource(w, gen, withSuffix, newer[1], nil, &graphstore.Source{HLC: stamp(7), Weight: -1e20}),
			rows.PutFloor(w, gen, tombstone(floorOnly), graphstore.Floor{HLC: stamp(4), Expiration: now.Add(time.Hour)}),
			rows.PutFloor(w, gen, tombstone(blocked), graphstore.Floor{HLC: stamp(8), Expiration: now.Add(2 * time.Hour)}),
			rows.MarkSourceOrder(w, gen),
		)
	}); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(db.EnsureTombstoneDeadlines(ctx), rows.EnsureIncomingEdgeIndex(ctx, db), db.EnsureTopologyStats(ctx)); err != nil {
		t.Fatal(err)
	}
	c := recoverTestReceiptTopology(t, db, rows, func() time.Time { return now })
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })

	item := func(key graphstore.EdgeKey[string], weight float32) EdgeItem[string] {
		return EdgeItem[string]{Tail: key.Tail, Head: key.Head, Weight: weight, NoEndpointCreation: true}
	}
	barrier := func(key graphstore.EdgeKey[string]) EdgeItem[string] {
		out := item(key, 0)
		out.CausalBarrier = true
		return out
	}
	expired := item(floorOnly, 5)
	expired.Expiration = now
	finiteCreation := item(created, 4)
	finiteCreation.Expiration = now.Add(15 * time.Minute)
	items := []EdgeItem[string]{
		item(withoutSuffix, 1), item(withSuffix, 1), barrier(withoutSuffix), item(created, 2), barrier(withSuffix),
		item(blocked, 7), expired, item(withoutSuffix, 6), finiteCreation, item(withSuffix, 3),
	}
	want := []PutOutcome{
		PutOutcomeAppliedAndLive, PutOutcomeAppliedAndLive, PutOutcomeExpired, PutOutcomeAppliedAndLive, PutOutcomeExpired,
		PutOutcomeSuperseded, PutOutcomeExpired, PutOutcomeAppliedAndLive, PutOutcomeAppliedAndLive, PutOutcomeAppliedAndLive,
	}
	tx, err := c.BeginStoredPeerEdgePuts(ctx, items, stamp(5))
	if err != nil || tx == nil {
		t.Fatalf("ordered stage = %v/%v", tx, err)
	}
	defer tx.Abort()
	if got := tx.Result(); !slices.Equal(got, want) || len(tx.owners) != 4 {
		t.Fatalf("ordered results = %v, owners = %d, want %v/4", got, len(tx.owners), want)
	}
	if c.storage.unprojectedEdgeCount != 2 || c.edges.count() != 0 {
		t.Fatal("planning changed residency")
	}

	expected := c.AppliedTombstoneWitnesses()
	refusal := errors.New("refuse ordered write")
	if _, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(g uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
		if err := tx.StoreRows(ctx, rows, snap, w, g, StorageKeys[string]{}); err != nil {
			return err
		}
		return refusal
	}, nil, expected); !errors.Is(err, refusal) {
		t.Fatalf("first ordered write = %v", err)
	}
	owners := tx.RetainForRepair()
	tx.Commit()
	if c.storage.unprojectedEdgeCount != 0 || c.edges.count() != 3 || c.storage.detachedReset(floorOnly) != nil {
		t.Fatal("a floor-only accepted Put created a temporary Edge projection")
	}
	if got, live := c.GetWeight(created.Tail, created.Head); !live || got != 4 {
		t.Fatalf("retained creation weight = %v/%t", got, live)
	}
	createdBucket := c.edges.bucket(created.Tail, created.Head)
	entries, _, ok := createdBucket.snapshotEntry(now, c.edges.edgeReader(created.Tail, created.Head).load)
	if !ok || len(entries) != 1 || entries[0].Weight != 4 {
		t.Fatalf("retained creation Sources = %+v/%t, storage fault %v", entries, ok, c.StorageError())
	}
	createdBucket.mu.Lock()
	atDeadline, readErr := createdBucket.coldSummaryLocked(finiteCreation.Expiration, c.edges.edgeReader(created.Tail, created.Head).load)
	createdBucket.mu.Unlock()
	if readErr != nil || atDeadline.Count != 0 || c.StorageError() != nil {
		t.Fatalf("expired retained creation = %+v/%v, storage fault %v", atDeadline, readErr, c.StorageError())
	}
	retained := c.edges.bucket(withSuffix.Tail, withSuffix.Head)
	if retained == nil || retained.fold.Weight != 0 || retained.fold.Count != 3 {
		t.Fatalf("canonical replacement-first fold = %+v, want a zero sum over three Sources", retained)
	}

	published, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(g uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
		return owners.StoreRows(ctx, rows, snap, w, g, StorageKeys[string]{})
	}, nil, expected)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.StorageRetainedEdgeResetsPublished(expected.Edge, published.Edge, owners); err != nil {
		t.Fatal(err)
	}
	if c.storage.unprojectedEdgeCount != 3 || c.edges.count() != 0 || c.StorageError() != nil {
		t.Fatalf("final residency = %d/%d/%v", c.storage.unprojectedEdgeCount, c.edges.count(), c.StorageError())
	}
	if got, visible := c.GetWeight(withSuffix.Tail, withSuffix.Head); visible || got != 0 {
		t.Fatalf("selected zero-sum Edge visibility = %v/%t", got, visible)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		for i, key := range []graphstore.EdgeKey[string]{withoutSuffix, withSuffix, created} {
			header, present, err := rows.GetEdge(view.Snapshot, view.Generation, key)
			wantOrdinal := []uint64{0, 17, 0}[i]
			if err != nil || !present || header != (graphstore.Edge{HLC: stamp(5), LastOrdinal: wantOrdinal}) {
				t.Fatalf("final Edge %v = %+v/%t/%v", key, header, present, err)
			}
			source, present, err := rows.GetSource(view.Snapshot, view.Generation, key, graphstore.SourceID{})
			if err != nil || !present || source.Weight != []float32{6, 3, 4}[i] {
				t.Fatalf("final replacement %v = %+v/%t/%v", key, source, present, err)
			}
		}
		for i, key := range []graphstore.EdgeKey[string]{floorOnly, blocked} {
			if err := rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, key); err != nil {
				return err
			}
			floors, err := rows.ReadEdgeCausalFloors(ctx, view.Rows(), key)
			if err != nil || floors.Barrier != []hlc.Timestamp{stamp(5), {}}[i] || floors.Tombstone.HLC != []hlc.Timestamp{{}, stamp(8)}[i] {
				t.Fatalf("final floors %v = %+v/%v", key, floors, err)
			}
		}
		return view.Rows().VerifyGraphMetadata(ctx)
	}); err != nil {
		t.Fatal(err)
	}
	if err := rows.VerifyNoEdgeRows(ctx, old.Snapshot, old.Generation, created); err != nil {
		t.Fatalf("old pinned cut acquired creation: %v", err)
	}
}

func TestEdgeResetTransactionDefersFullSourceRetirement(t *testing.T) {
	for _, tc := range []struct {
		name    string
		newer   bool
		second  bool
		ordered bool
		spill   bool
	}{
		{name: "complete mask"},
		{name: "two complete masks in request order", second: true},
		{name: "newer Source survives", newer: true},
		{name: "partial mask retains exact HLC order and TTL", ordered: true},
		{name: "ordered suffix spills and retries with the same stamp", ordered: true, spill: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			node := hlc.NodeID{1}
			db, err := graphstore.Open(ctx, dir, node)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
			if err != nil {
				t.Fatal(err)
			}
			now := time.Unix(5200, 0).UTC()
			key := graphstore.EdgeKey[string]{Tail: "tail", Head: "head"}
			keys := []graphstore.EdgeKey[string]{key}
			if tc.second {
				keys = append(keys, graphstore.EdgeKey[string]{Tail: "other-tail", Head: "other-head"})
			}
			base := graphstore.Source{HLC: hlc.Timestamp{WallNs: 1}, Weight: 1}
			older := graphstore.Source{HLC: hlc.Timestamp{WallNs: 2}, Weight: 2}
			newer := graphstore.Source{HLC: hlc.Timestamp{WallNs: 20}, Weight: 7}
			explicitRows := 130
			if tc.spill {
				explicitRows = 144
			}
			oldID := graphstore.SourceID{ContribID: ContribID{1}}
			newerID := graphstore.SourceID{ContribID: ContribID{byte(explicitRows)}}
			var ordered []graphstore.Source
			if tc.ordered {
				weights := []float32{1 << 24, 1, -(1 << 24), 7, 0}
				if tc.spill {
					weights = append(weights, make([]float32, 128)...)
				}
				for index, weight := range append(weights, 50) {
					ordered = append(ordered, graphstore.Source{HLC: hlc.Timestamp{WallNs: int64(20 + index)}, Weight: weight})
				}
				ordered[len(ordered)-1].Expiration = now.Add(time.Second)
			}
			if err := db.UpdateRows(ctx, func(g uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				for _, key := range keys {
					for _, end := range []string{key.Tail, key.Head} {
						if err := rows.PutVertex(w, g, end, graphstore.Vertex[string]{Value: end}); err != nil {
							return err
						}
					}
					edge := graphstore.Edge{HLC: base.HLC}
					if err := rows.StageEdgeSources(ctx, w, key, nil, &edge, func(edit *graphstore.EdgeSourceEdits) error {
						if err := edit.Replace(graphstore.SourceID{}, nil, &base); err != nil {
							return err
						}
						for i := 1; i <= explicitRows; i++ {
							id := graphstore.SourceID{ContribID: ContribID{byte(i)}}
							source := &older
							if tc.newer && id == newerID {
								source = &newer
							}
							if index := i - (explicitRows - len(ordered) + 1); index >= 0 {
								source = &ordered[index]
							}
							if err := edit.Replace(id, nil, source); err != nil {
								return err
							}
						}
						return nil
					}); err != nil {
						return err
					}
				}
				return rows.MarkSourceOrder(w, g)
			}); err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(db.EnsureTombstoneDeadlines(ctx), rows.EnsureIncomingEdgeIndex(ctx, db), db.EnsureTopologyStats(ctx)); err != nil {
				t.Fatal(err)
			}
			graph := recoverTestReceiptTopology(t, db, rows, func() time.Time { return now })
			const scratchBytes = 1 << 20
			volume := scratch.NewVolumeBudget(scratchBytes)
			if err := db.SetVolumeBudget(volume); err != nil {
				t.Fatal(err)
			}
			old, err := db.Read()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = old.Close() })
			if tc.ordered {
				now = now.Add(2 * time.Second)
			}
			checkSource := func(view *graphstore.ReadView, key graphstore.EdgeKey[string], id graphstore.SourceID, want graphstore.Source, present bool) {
				t.Helper()
				got, found, err := rows.GetSelectedSource(ctx, view, key, id)
				if err != nil || found != present || found && !got.Equal(want) {
					t.Fatalf("Source %v = %+v/%t/%v, want %+v/%t", id, got, found, err, want, present)
				}
			}
			replacement := graphstore.Source{HLC: hlc.Timestamp{WallNs: 10}, Weight: 4}
			if tc.ordered {
				replacement.Weight = 1
			}
			items := make([]EdgeItem[string], 0, len(keys))
			wantOutcomes := make([]PutOutcome, 0, len(keys))
			for _, key := range keys {
				items = append(items, EdgeItem[string]{Tail: key.Tail, Head: key.Head, Weight: replacement.Weight, NoEndpointCreation: true})
				wantOutcomes = append(wantOutcomes, PutOutcomeAppliedAndLive)
			}
			publish := func(refuse error) (bool, error) {
				t.Helper()
				tx, err := graph.BeginStoredLocalEdgePuts(ctx, items, replacement.HLC, &WriteAdmission{RequireLiveEndpoints: true})
				if err != nil {
					t.Fatal(err)
				}
				if tx == nil || !slices.Equal(tx.Result(), wantOutcomes) {
					t.Fatalf("staged Reset = %+v", tx)
				}
				defer tx.Abort()
				if spilled := tx.retirementBudget.HasSpilled(); spilled != tc.spill ||
					(volume.Observe().AccountedBytes != 0) != tc.spill {
					t.Fatalf("Source retirement spool = %t, volume = %+v", spilled, volume.Observe())
				}
				proved := len(tx.owners) == len(keys)
				for _, owner := range tx.owners {
					proved = proved && owner.retirement != nil
				}
				expected := graph.AppliedTombstoneWitnesses()
				selected, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
					if err := tx.StoreRows(ctx, rows, snap, w, gen, StorageKeys[string]{}); err != nil {
						return err
					}
					return refuse
				}, nil, expected)
				if err != nil {
					if tc.spill && len(tx.RetainForRepair()) != 0 {
						t.Fatal("a refused spool escaped into the accepted Original owner")
					}
					return proved, err
				}
				if err := tx.StorageEdgeResetsPublished(expected.Edge, selected.Edge); err != nil {
					return proved, err
				}
				tx.Commit()
				return proved, nil
			}
			refused := errors.New("refuse the prepared replacement")
			revision := db.CommittedRevision()
			if tc.spill {
				directory, err := os.Open(dir)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = directory.Close() })
				connection, err := directory.SyscallConn()
				if err != nil {
					t.Fatal(err)
				}
				held, err := volume.ReserveConnection(ctx, connection, scratchBytes, 0)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(held.Release)
				tx, err := graph.BeginStoredLocalEdgePuts(ctx, items, replacement.HLC, &WriteAdmission{RequireLiveEndpoints: true})
				var op *tarp.OpError
				if tx != nil || !errors.Is(err, graphstore.ErrRowRunScratchBudget) ||
					!errors.As(err, &op) || op.Outcome != tarp.NotApplied || graph.StorageError() != nil ||
					db.CommittedRevision() != revision || volume.Observe().AccountedBytes != scratchBytes {
					t.Fatalf("volume refusal = %v/%v, storage=%v, volume=%+v", tx, err, graph.StorageError(), volume.Observe())
				}
				held.Release()
			}
			if proved, err := publish(refused); !proved || !errors.Is(err, refused) ||
				db.CommittedRevision() != revision || db.StorageObservation().GraphSourceRetirementPendingPairs != 0 ||
				volume.Observe().AccountedBytes != 0 {
				t.Fatalf("refused Reset = proof %t, %v", proved, err)
			}
			if proved, err := publish(nil); !proved || err != nil || volume.Observe().AccountedBytes != 0 {
				t.Fatalf("published Reset = proof %t, %v", proved, err)
			}

			wantWeight, wantPairs := replacement.Weight, uint64((explicitRows+1)*len(keys))
			if tc.newer {
				wantWeight += newer.Weight
			}
			if tc.ordered {
				wantWeight = 7
			}
			checkCurrent := func(db *graphstore.DB, graph *GraphCache[string, string], pairs uint64) {
				t.Helper()
				obs := db.StorageObservation()
				if obs.GraphSourceRetirementPendingPairs != pairs || (obs.GraphSourceRetirementPendingEncodedBytes > 0) != (pairs > 0) {
					t.Fatalf("retirement = %d pairs / %d bytes, want %d pairs", obs.GraphSourceRetirementPendingPairs, obs.GraphSourceRetirementPendingEncodedBytes, pairs)
				}
				for _, key := range keys {
					if weight, found := graph.GetWeight(key.Tail, key.Head); !found || weight != wantWeight || graph.edges.count() != 0 {
						t.Fatalf("selected weight for %+v = %v/%t (resident headers %d), want %v", key, weight, found, graph.edges.count(), wantWeight)
					}
				}
				if err := db.WithReadView(func(view *graphstore.ReadView) error {
					for _, key := range keys {
						checkSource(view, key, graphstore.SourceID{}, replacement, true)
						checkSource(view, key, oldID, graphstore.Source{}, false)
						checkSource(view, key, newerID, newer, tc.newer)
						for index, want := range ordered {
							id := graphstore.SourceID{ContribID: ContribID{byte(explicitRows - len(ordered) + 1 + index)}}
							checkSource(view, key, id, want, index != len(ordered)-1)
						}
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			checkCurrent(db, graph, wantPairs)
			for _, key := range keys {
				checkSource(old, key, graphstore.SourceID{}, base, true)
				checkSource(old, key, oldID, older, true)
				if tc.ordered {
					checkSource(old, key, newerID, ordered[len(ordered)-1], true)
				}
			}
			if err := old.Close(); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := graphstore.OpenExisting(ctx, dir, node)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = reopened.Close() })
			graph = recoverTestReceiptTopology(t, reopened, rows, func() time.Time { return now })
			checkCurrent(reopened, graph, wantPairs)
			if err := reopened.Reclaim(ctx); err != nil {
				t.Fatal(err)
			}
			checkCurrent(reopened, graph, 0)
		})
	}
}

func TestEdgeResetTransactionPublishesPrewrittenSourceCandidate(t *testing.T) {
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
	key := graphstore.EdgeKey[string]{Tail: "tail", Head: "head"}
	now := time.Unix(5620, 0).UTC()
	old := graphstore.Source{HLC: hlc.Timestamp{WallNs: 1}, Weight: 8}
	later := graphstore.Source{HLC: hlc.Timestamp{WallNs: 3}, Weight: 2}
	const suffix = 130
	if err := db.UpdateRows(ctx, func(g uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		for _, endpoint := range []string{key.Tail, key.Head} {
			if err := rows.PutVertex(w, g, endpoint, graphstore.Vertex[string]{Value: endpoint}); err != nil {
				return err
			}
		}
		header := graphstore.Edge{HLC: old.HLC}
		if err := rows.StageEdgeSources(ctx, w, key, nil, &header, func(edit *graphstore.EdgeSourceEdits) error {
			if err := edit.Replace(graphstore.SourceID{}, nil, &old); err != nil {
				return err
			}
			for i := 1; i <= suffix; i++ {
				if err := edit.Replace(graphstore.SourceID{ContribID: ContribID{byte(i)}}, nil, &later); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
		return rows.MarkSourceOrder(w, g)
	}); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(db.EnsureTombstoneDeadlines(ctx), rows.EnsureIncomingEdgeIndex(ctx, db), db.EnsureTopologyStats(ctx)); err != nil {
		t.Fatal(err)
	}
	graph := recoverTestReceiptTopology(t, db, rows, func() time.Time { return now })
	view, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = view.Close() })

	// Use the production planner after its switch to candidate ownership.
	// This fixture crosses a candidate chunk boundary without building
	// enough rows to exceed Tarp's production-wide staged entry limit.
	graph.mu.Lock()
	graph.publicationGate.Lock()
	transferred := false
	defer func() {
		if !transferred {
			graph.releaseStagedEdges()
		}
	}()
	budget, err := db.BeginEdgeSourceCandidate(ctx)
	if err != nil {
		t.Fatal(err)
	}
	stamp := hlc.Timestamp{WallNs: 2}
	items := []EdgeItem[string]{{Tail: key.Tail, Head: key.Head, Weight: 5, NoEndpointCreation: true}}
	plans, outcomes, err := graph.planStoredSettledEdgePutsLocked(ctx, view, items, stamp, now, true, nil, storedEdgePutSelected, budget)
	if err != nil || len(plans) != 1 || !slices.Equal(outcomes, []PutOutcome{PutOutcomeAppliedAndLive}) {
		_ = budget.Close()
		t.Fatalf("candidate plan = %v/%v, want one applied Reset", outcomes, err)
	}
	owner := plans[0].reader.reset
	owner.cache = graph
	tx := &EdgeResetTransaction[string, string]{
		cache: graph, plans: plans, outcomes: outcomes, owners: StoredEdgeResetBatch[string, string]{owner}, retirementBudget: budget,
	}
	transferred = true
	defer tx.Abort()
	if len(tx.RetainForRepair()) != 0 {
		t.Fatal("unselected prewritten Sources became an accepted Original")
	}
	checkReset := func(cut *graphstore.ReadView, weight float32) {
		t.Helper()
		source, found, err := rows.GetSelectedSource(ctx, cut, key, graphstore.SourceID{})
		if err != nil || !found || source.Weight != weight {
			t.Fatalf("selected Reset weight = %v/%t/%v, want %v", source.Weight, found, err, weight)
		}
	}
	if err := db.WithReadView(func(cut *graphstore.ReadView) error {
		checkReset(cut, old.Weight)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := db.StorageObservation().GraphSourceRetirementPendingPairs; got != suffix {
		t.Fatalf("prewritten inactive pairs = %d, want %d", got, suffix)
	}

	expected := graph.AppliedTombstoneWitnesses()
	selected, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
		return tx.StoreRows(ctx, rows, snap, w, gen, StorageKeys[string]{})
	}, nil, expected)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.StorageEdgeResetsPublished(expected.Edge, selected.Edge); err != nil {
		t.Fatal(err)
	}
	tx.Commit()
	if got, found := graph.GetWeight(key.Tail, key.Head); !found || got != 5+suffix*later.Weight {
		t.Fatalf("candidate projection = %v/%t", got, found)
	}
	if err := db.WithReadView(func(cut *graphstore.ReadView) error {
		checkReset(cut, 5)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	checkReset(view, old.Weight)
	if got := db.StorageObservation().GraphSourceRetirementPendingPairs; got != suffix+1 {
		t.Fatalf("superseded pairs = %d, want %d", got, suffix+1)
	}
}
