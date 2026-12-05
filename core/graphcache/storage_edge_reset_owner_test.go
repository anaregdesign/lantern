package graphcache

import (
	"encoding/binary"
	"errors"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestStoredEdgeResetSourcePruneAdvancesUnchangedHeaderOnce(t *testing.T) {
	ctx := t.Context()
	key := graphstore.EdgeKey[string]{Tail: "a", Head: "b"}
	header := graphstore.Edge{HLC: hlc.Timestamp{WallNs: 1}}
	reset := storedResetSource{row: graphstore.Source{HLC: header.HLC, Weight: 1 << 24}, present: true}
	id := graphstore.SourceID{ContribID: ContribID{1}}
	at := time.Now().UTC().Add(time.Hour)
	graph, db, rows := newStoredEdgeReadTestGraph(t, time.Time{}, func(rows *graphstore.Rows[string, string], gen uint64, w graphstore.Writer, _ graphstore.EdgeKey[string]) error {
		return rows.ReplaceSource(w, gen, key, id, nil, &graphstore.Source{HLC: hlc.Timestamp{WallNs: 2}, Expiration: at, Weight: 1})
	})
	readSelection := func() graphstore.EdgeSourceSelection {
		t.Helper()
		var selection graphstore.EdgeSourceSelection
		if err := db.WithReadView(func(view *graphstore.ReadView) error {
			var err error
			selection, err = rows.SelectedEdgeSources(ctx, view, key)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if got, found := selection.Header(); !found || got != header {
			t.Fatalf("unchanged logical header = %+v/%t, want %+v", got, found, header)
		}
		return selection
	}
	publish := func() {
		t.Helper()
		if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
			return graph.storage.withBorrowedRows(snap, gen, func(view *graphstore.ReadView) error {
				effect := storedEdgeResetEffect{header: header, replacement: reset, dropThrough: header.HLC, pruneThrough: at}
				return stageStoredEdgeResetRows(ctx, rows, view, w, key, header, reset, effect, nil)
			})
		}); err != nil {
			t.Fatal(err)
		}
	}
	before := readSelection()
	publish()
	after := readSelection()
	if before == after {
		t.Fatal("expiry retirement under the same Reset did not advance the Source revision")
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		if _, found, err := rows.GetSelectedSource(ctx, view, key, id); err != nil || found {
			t.Fatalf("the expired Source remains selected: %t/%v", found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	publish()
	if got := readSelection(); got != after {
		t.Fatal("reapplying an unchanged Reset advanced the Source revision without a Source edit")
	}
}

func TestStoredPutRepairsAnUnprojectedEdge(t *testing.T) {
	for _, tc := range []struct {
		name              string
		barrier, terminal bool
		dangling, local   bool
	}{
		{name: "live"},
		{name: "strict local", local: true},
		{name: "strict local born expired", local: true, barrier: true},
		{name: "live with expired endpoint", dangling: true},
		{name: "barrier with newer Source", barrier: true},
		{name: "terminal barrier", barrier: true, terminal: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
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
			stamp := func(n int64) hlc.Timestamp { return hlc.Timestamp{WallNs: n} }
			now := time.Unix(200, 0).UTC()
			vertex := graphstore.Vertex[string]{Value: "newer Vertex", HLC: stamp(12), Expiration: now.Add(time.Hour)}
			key := graphstore.EdgeKey[string]{Tail: "tail", Head: "head"}
			header := graphstore.Edge{HLC: stamp(2), LastOrdinal: 17}
			reset := graphstore.Source{HLC: header.HLC, Weight: 3}
			olderID, newerID := graphstore.SourceID{ContribID: ContribID{1}}, graphstore.SourceID{ContribID: ContribID{2}}
			older := graphstore.Source{HLC: stamp(3), Weight: 5}
			newer := graphstore.Source{HLC: stamp(9), Weight: 7}
			floorKey := graphstore.FloorKey[string]{Kind: graphstore.EdgeTombstone, Tail: key.Tail, Head: key.Head}
			previousFloor := graphstore.Floor{HLC: stamp(1), Expiration: now.Add(3 * time.Hour)}
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				if err := errors.Join(
					rows.PutVertex(w, gen, key.Tail, vertex), rows.PutVertex(w, gen, key.Head, vertex),
					putTestResetEdge(rows, w, gen, key, header, reset),
					rows.ReplaceSource(w, gen, key, olderID, nil, &older),
					rows.PutFloor(w, gen, floorKey, previousFloor), rows.MarkSourceOrder(w, gen),
				); err != nil || tc.terminal {
					return err
				}
				return rows.ReplaceSource(w, gen, key, newerID, nil, &newer)
			}); err != nil {
				t.Fatal(err)
			}
			if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
				t.Fatal(err)
			}
			graph := NewGraphCacheWithStaging[string, string](time.Hour)
			graph.RetainDanglingEdgeHistory()
			graph.applicationClock = func() time.Time { return now }
			pinned, err := db.Read()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = pinned.Close() })
			if err := graph.RestoreGraphOnlyStorageForServing(ctx, rows, pinned); err != nil {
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
			if err := db.WithReadView(func(view *graphstore.ReadView) error {
				prepareTestUnprojectedEdges(t, graph, view, EdgeKey[string](key))
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if tc.dangling {
				now = vertex.Expiration
			}

			item := EdgeItem[string]{Tail: key.Tail, Head: key.Head, Weight: 11, CausalBarrier: tc.barrier && !tc.local, NoEndpointCreation: tc.dangling || tc.local}
			if tc.local && tc.barrier {
				item.Expiration = now
			}
			admission := &WriteAdmission{RequireLiveEndpoints: true}
			apply := func(item EdgeItem[string], stamp hlc.Timestamp) (*StoredEdgeResetOwner[string, string], PutOutcome, error) {
				if tc.local {
					tx, err := graph.BeginStoredLocalEdgePuts(ctx, []EdgeItem[string]{item}, stamp, admission)
					if err != nil || tx == nil {
						return nil, 0, err
					}
					defer tx.Abort()
					owners, outcomes := tx.RetainForRepair(), tx.Result()
					tx.Commit()
					var owner *StoredEdgeResetOwner[string, string]
					var outcome PutOutcome
					if len(owners) != 0 {
						owner = owners[0]
					}
					if len(outcomes) != 0 {
						outcome = outcomes[0]
					}
					return owner, outcome, err
				}
				return graph.TryApplyStoredPeerEdgePut(ctx, item, stamp)
			}
			if tc.local {
				graph.SetCausalMetadataLimits(CausalMetadataLimits{MaxEdgeEntries: 1})
				shorter := item
				shorter.Expiration = now.Add(time.Minute)
				admission.DenyReduction(0, 1)
				if owner, outcome, err := apply(shorter, stamp(5)); owner != nil || outcome != 0 || !errors.Is(err, ErrLifecycleEffectDenied) {
					t.Fatalf("lifecycle reduction = %v/%v/%v", owner, outcome, err)
				}
				shorter.Expiration = vertex.Expiration
				originalNow := now
				now = vertex.Expiration
				for _, ts := range []hlc.Timestamp{stamp(1), stamp(5)} {
					if owner, outcome, err := apply(shorter, ts); owner != nil || outcome != 0 || !errors.Is(err, ErrEdgeEndpointNotLive) {
						t.Fatalf("Put with expired endpoints at %v = %v/%v/%v", ts, owner, outcome, err)
					}
				}
				now = originalNow
				if tc.barrier {
					admission.DenyLifecycleReduction = nil
				}
			}
			if owner, outcome, err := apply(item, stamp(1)); err != nil || owner != nil || outcome != PutOutcomeSuperseded {
				t.Fatalf("older Put = %v/%v/%v", owner, outcome, err)
			}
			wantOutcome := PutOutcomeAppliedAndLive
			if tc.barrier {
				wantOutcome = PutOutcomeExpired
			}
			owner, outcome, err := apply(item, stamp(5))
			if err != nil || owner == nil || outcome != wantOutcome || !owner.unprojected {
				t.Fatalf("unprojected Put = %v/%v/%v, want %v", owner, outcome, err, wantOutcome)
			}
			if (graph.edges.bucket(key.Tail, key.Head) == nil) != tc.terminal {
				t.Fatal("the pending reset did not have the expected applied bucket custody")
			}
			wantCount := 1
			if tc.terminal {
				wantCount = 0
			}
			if graph.EdgeCount() != wantCount || graph.storage.unprojectedEdgeCount != 0 {
				t.Fatal("the pending reset did not transfer or retire its original occupancy")
			}
			batch := StoredEdgeResetBatch[string, string]{owner}
			write := func(refuse error) error {
				expected := graph.AppliedTombstoneWitnesses()
				published, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
					if err := batch.StoreRows(ctx, rows, snap, w, gen, StorageKeys[string]{}); err != nil {
						return err
					}
					return refuse
				}, nil, expected)
				if err != nil {
					return err
				}
				return graph.StorageRetainedEdgeResetsPublished(expected.Edge, published.Edge, batch)
			}
			checkCut := func(view *graphstore.ReadView, published bool) {
				t.Helper()
				wantHeader := header
				present := !published || !tc.terminal
				if published && present {
					wantHeader.HLC = stamp(5)
				}
				got, found, err := rows.GetEdge(view.Snapshot, view.Generation, key)
				if err != nil || found != present || found && got != wantHeader {
					t.Fatalf("Edge header = %+v/%t/%v, want %+v/%t", got, found, err, wantHeader, present)
				}
				if err := checkStoredEdgeTopology(ctx, rows, view, key, present); err != nil {
					t.Fatal(err)
				}
				for _, want := range []struct {
					id      graphstore.SourceID
					row     graphstore.Source
					present bool
				}{
					{id: graphstore.SourceID{}, row: reset, present: !published},
					{id: olderID, row: older, present: !published},
					{id: newerID, row: newer, present: !tc.terminal},
				} {
					if published && want.id == (graphstore.SourceID{}) && !tc.barrier {
						want.row, want.present = graphstore.Source{HLC: stamp(5), Weight: item.Weight}, true
					}
					got, found, err := rows.GetSource(view.Snapshot, view.Generation, key, want.id)
					if err != nil || found != want.present || found && !got.Equal(want.row) {
						t.Fatalf("Source %v = %+v/%t/%v, want %+v/%t", want.id, got, found, err, want.row, want.present)
					}
				}
				floors, err := rows.ReadEdgeCausalFloors(ctx, view.Rows(), key)
				if err != nil || !published && (!floors.Tombstone.Expiration.Equal(previousFloor.Expiration) || floors.Barrier != (hlc.Timestamp{})) ||
					published && (floors.Tombstone != (graphstore.Floor{}) || (floors.Barrier == stamp(5)) != tc.barrier) {
					t.Fatalf("Edge floors = %+v/%v, published=%t", floors, err, published)
				}
				for _, endpoint := range [...]string{key.Tail, key.Head} {
					got, found, err := rows.GetVertex(view.Snapshot, view.Generation, endpoint)
					if err != nil || !found || got.HLC != vertex.HLC || got.Value != vertex.Value || !got.Expiration.Equal(vertex.Expiration) {
						t.Fatalf("reset changed endpoint %q: %+v/%t/%v", endpoint, got, found, err)
					}
				}
			}
			checkCurrent := func(published bool) {
				t.Helper()
				if err := db.WithReadView(func(view *graphstore.ReadView) error {
					checkCut(view, published)
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			refused := errors.New("definite reset WAL refusal")
			if err := write(refused); !errors.Is(err, refused) {
				t.Fatalf("first reset write = %v", err)
			}
			checkCurrent(false)
			if !tc.barrier && !tc.dangling {
				changeEndpoint := func(value graphstore.Vertex[string]) {
					t.Helper()
					if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
						return rows.PutVertex(w, gen, key.Head, value)
					}); err != nil {
						t.Fatal(err)
					}
				}
				newerEndpoint := vertex
				newerEndpoint.HLC = stamp(15)
				changeEndpoint(newerEndpoint)
				revision := db.CommittedRevision()
				if err := write(nil); !errors.Is(err, graphstore.ErrGenerationChanged) || db.CommittedRevision() != revision {
					t.Fatalf("changed endpoint authorized the original reset: %v", err)
				}
				changeEndpoint(vertex)
			}
			if err := write(nil); err != nil {
				t.Fatalf("original reset repair: %v", err)
			}
			if graph.edges.bucket(key.Tail, key.Head) != nil || graph.storage.detachedReset(key) != nil ||
				graph.storage.hasPendingEdgeFloor(key) || graph.EdgeCount() != wantCount || graph.storage.unprojectedEdgeCount != wantCount {
				t.Fatal("exact acknowledgment retained the settled reset")
			}
			checkCurrent(true)
			checkCut(pinned, false)
			if tc.local && !tc.barrier {
				equal, outcome, err := apply(item, stamp(5))
				if err != nil || equal == nil || outcome != PutOutcomeAppliedAndLive || !equal.before.equal(equal.after) {
					t.Fatalf("identical equal-HLC local Put = %v/%v/%v", equal, outcome, err)
				}
				batch = StoredEdgeResetBatch[string, string]{equal}
				if err := write(nil); err != nil {
					t.Fatalf("publish identical equal-HLC local Put: %v", err)
				}
				if graph.edges.bucket(key.Tail, key.Head) != nil {
					t.Fatal("exact acknowledgment retained the equal reset")
				}
				checkCurrent(true)
				checkCut(pinned, false)
			}
		})
	}
}

func TestCertifiedTerminalResetOwnsItsFloorAndCensusThroughRepair(t *testing.T) {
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
	now := time.Unix(120, 0).UTC()
	first, second := now.Add(time.Hour), now.Add(2*time.Hour)
	stamp := func(n int64) hlc.Timestamp { return hlc.Timestamp{WallNs: n} }
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return errors.Join(
			putTestResetEdge(rows, w, gen, key, graphstore.Edge{HLC: stamp(2)}, graphstore.Source{HLC: stamp(2), Weight: 3}),
			rows.PutFloor(w, gen, graphstore.FloorKey[string]{Kind: graphstore.EdgeTombstone, Tail: key.Tail, Head: key.Head},
				graphstore.Floor{HLC: stamp(1), Expiration: first}),
			rows.PutFloor(w, gen, graphstore.FloorKey[string]{Kind: graphstore.EdgeTombstone, Tail: key.Tail, Head: "other"},
				graphstore.Floor{HLC: stamp(1), Expiration: second}),
			rows.MarkSourceOrder(w, gen),
		)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	pinned, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pinned.Close() })
	graph := NewGraphCacheWithStaging[string, string](time.Hour)
	graph.applicationClock = func() time.Time { return now }
	if err := graph.RestoreStorage(ctx, rows, pinned); err != nil {
		t.Fatal(err)
	}
	if err := graph.CertifyStorageEdgeTombstones(ctx); err != nil {
		t.Fatal(err)
	}
	owner, err := graph.TryApplyStoredTerminalEdgePut(ctx, EdgeItem[string]{Tail: key.Tail, Head: key.Head, CausalBarrier: true}, stamp(3))
	if err != nil || owner == nil {
		t.Fatalf("terminal reset = %v/%v", owner, err)
	}
	want := graphstore.EdgeFloorCensus{Barriers: 1, Tombstones: 1, OldestDeadline: second}
	graph.edgeTombstoneDeadlines = indexedCausalDeadlineHeap[EdgeKey[string], hlc.Timestamp]{}
	if !graph.storage.hasPendingEdgeFloor(key) || owner.floorOwner == nil ||
		!graph.CausalMetadataStats().OldestEdgeRetentionDeadline.Equal(second) {
		t.Fatalf("pending reset lost its applied floor or minimum: %+v", graph.CausalMetadataStats())
	}
	if _, count := graph.CausalBarrierCounts(); count != int(want.Barriers) {
		t.Fatalf("pending reset census omitted the new barrier: %d", count)
	}
	batch := StoredEdgeResetBatch[string, string]{owner}
	write := func(refuse error) error {
		t.Helper()
		expected := graph.AppliedTombstoneWitnesses()
		published, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
			if err := batch.StoreRows(ctx, rows, snap, w, gen, StorageKeys[string]{}); err != nil {
				return err
			}
			return refuse
		}, nil, expected)
		if err != nil {
			return err
		}
		if !graph.storage.hasPendingEdgeFloor(key) || graph.storage.detachedReset(key) == nil ||
			graph.storage.edgeFloors.Load().census.Tombstones != 2 {
			t.Fatal("selection changed the applied owners before acknowledgment")
		}
		return graph.StorageRetainedEdgeResetsPublished(expected.Edge, published.Edge, batch)
	}
	refused := errors.New("definite reset WAL refusal")
	if err := write(refused); !errors.Is(err, refused) || !graph.storage.hasPendingEdgeFloor(key) ||
		graph.storage.edgeFloors.Load().census.Tombstones != 2 {
		t.Fatalf("refusal changed reset custody: %v", err)
	}
	if err := write(nil); err != nil {
		t.Fatal(err)
	}
	if graph.storage.hasPendingEdgeFloor(key) || graph.storage.pendingEdgeDeadlines != nil ||
		graph.storage.detachedReset(key) != nil || graph.storage.edgeFloors.Load().census != want {
		t.Fatal("atomic acknowledgment did not release the selected floor and Source owners")
	}
	if got, err := pinned.EdgeFloorCensus(ctx); err != nil || got != (graphstore.EdgeFloorCensus{Tombstones: 2, OldestDeadline: first}) {
		t.Fatalf("old pin census changed: %+v/%v", got, err)
	}
}

func TestStoredEdgeResetOwnerIsolatesSourceAndRetainsOriginalCut(t *testing.T) {
	for _, tc := range []struct {
		name string
		op   causalWrite
	}{
		{"Put", resetWrite},
		{"barrier", barrierWrite},
		{"Delete", deleteWrite},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, order := range []string{"reset first", "Add first", "reopen before Add repair"} {
				t.Run(order, func(t *testing.T) {
					ctx := t.Context()
					dir := t.TempDir()
					node := hlc.NodeID{1}
					db, err := graphstore.Open(ctx, dir, node)
					if err != nil {
						t.Fatal(err)
					}
					defer func() { _ = db.Close() }()
					rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
					if err != nil {
						t.Fatal(err)
					}
					now := time.Unix(100, 0)
					key := graphstore.EdgeKey[string]{Tail: "tail", Head: "head"}
					stamp := func(wall int64) hlc.Timestamp { return hlc.Timestamp{WallNs: wall, NodeID: node} }
					header := graphstore.Edge{HLC: stamp(1), LastOrdinal: 1}
					baseline := graphstore.Source{HLC: header.HLC, Weight: 8}
					id := func(group byte, index int) graphstore.SourceID {
						var id graphstore.SourceID
						id.ContribID[0] = group
						binary.BigEndian.PutUint64(id.ContribID[16:], uint64(index))
						return id
					}
					keep := graphstore.SourceEntry{ID: id(2, 0), Source: graphstore.Source{
						HLC: stamp(9), Weight: -3, Expiration: now.Add(time.Second),
					}}
					pending := graphstore.SourceEntry{ID: id(3, 0), Source: graphstore.Source{
						HLC: stamp(10), Weight: 13, Expiration: now.Add(time.Minute),
					}}
					foreignFloor := graphstore.FloorKey[string]{Kind: graphstore.ContributionTombstone,
						Tail: key.Tail, Head: key.Head, ContribID: id(4, 0).ContribID,
					}
					floor := graphstore.Floor{HLC: stamp(3), Expiration: now.Add(time.Hour)}
					if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
						for index := range 130 {
							if err := rows.ReplaceSource(w, gen, key, id(1, index), nil, &graphstore.Source{HLC: stamp(6), Weight: 7}); err != nil {
								return err
							}
						}
						return errors.Join(
							putTestResetEdge(rows, w, gen, key, header, baseline),
							rows.ReplaceSource(w, gen, key, graphstore.SourceID{Ordinal: 1}, nil, &graphstore.Source{Weight: 5}),
							rows.ReplaceSource(w, gen, key, keep.ID, nil, &keep.Source),
							rows.ReplaceSource(w, gen, key, id(2, 1), nil, &graphstore.Source{HLC: stamp(8), Weight: 11, Expiration: now}),
							rows.PutVertex(w, gen, key.Tail, graphstore.Vertex[string]{Value: "unchanged endpoint"}),
							rows.PutVertex(w, gen, key.Head, graphstore.Vertex[string]{}),
							rows.PutFloor(w, gen, foreignFloor, floor),
							rows.MarkSourceOrder(w, gen),
						)
					}); err != nil {
						t.Fatal(err)
					}
					storage := &storageResidency[string, string]{db: db, rows: rows}
					base := &storedEdgeReader[string, string]{store: storage, key: key}
					cutoff := stamp(6)
					reset := storedReset{dropThrough: cutoff, watermark: cutoff}
					var deadline time.Time
					switch tc.op {
					case resetWrite:
						reset.hasReplacement = true
						reset.replacement = weightValue{hlc: cutoff, value: 21, expiration: now.Add(2 * time.Second)}
					case deleteWrite:
						reset.watermark = hlc.Timestamp{}
						deadline = now.Add(3 * time.Second)
					}
					var owner *StoredEdgeResetOwner[string, string]
					if err := db.WithReadView(func(view *graphstore.ReadView) error {
						owner, err = prepareStoredEdgeResetOwner(ctx, base, view, reset, tc.op, now, deadline)
						if err == nil && owner != nil && order == "Add first" {
							foreign := header
							foreign.LastOrdinal++
							if committed, err := owner.verifyAddCut(ctx, view, foreign); committed || !errors.Is(err, graphstore.ErrInvalidRow) {
								t.Fatalf("mismatched Add ordinal accepted: selected=%t, err=%v", committed, err)
							}
						}
						return err
					}); err != nil || owner == nil {
						t.Fatalf("prepare reset owner = %v, %v", owner, err)
					}
					publishReset := func(reject error) error {
						return db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
							if err := owner.StoreRows(ctx, rows, snap, w, gen, StorageKeys[string]{}); err != nil {
								return err
							}
							return reject
						})
					}
					publishAdd := func() {
						t.Helper()
						if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
							return storage.withBorrowedRows(snap, gen, func(view *graphstore.ReadView) error {
								if _, err := owner.verifyAddCut(ctx, view, header); err != nil {
									return err
								}
								return rows.ReplaceSource(w, gen, key, pending.ID, nil, &pending.Source)
							})
						}); err != nil {
							t.Fatal(err)
						}
					}
					checkRows := func(resetCommitted, addCommitted bool) {
						t.Helper()
						if err := db.WithReadView(func(view *graphstore.ReadView) error {
							gen, snap := view.Generation, view.Snapshot
							expected := ownedEdgeResetCut{
								edgeCausalPreimage: edgeCausalPreimage{present: true, header: header},
								reset:              storedResetSource{row: baseline, present: true},
							}
							if resetCommitted {
								expected.reset = storedResetSource{}
								switch tc.op {
								case resetWrite:
									expected.header.HLC = cutoff
									expected.reset = storedResetSource{row: graphstore.Source{
										HLC: cutoff, Weight: 21, Expiration: now.Add(2 * time.Second),
									}, present: true}
								case barrierWrite:
									expected.header.HLC, expected.barrier = cutoff, cutoff
								case deleteWrite:
									expected.header.HLC = hlc.Timestamp{}
									expected.tombstone = tombstoneEntry{ts: cutoff, expiration: deadline}
								}
							}
							header, present, err := rows.GetEdge(snap, gen, key)
							if err != nil || !present || header != expected.header {
								t.Fatalf("Edge header = %+v/%t/%v, want %+v", header, present, err, expected.header)
							}
							source, present, err := rows.GetSource(snap, gen, key, graphstore.SourceID{})
							if err != nil || !(storedResetSource{row: source, present: present}).equal(expected.reset) {
								t.Fatalf("reset Source = %+v/%t/%v, want %+v", source, present, err, expected.reset)
							}
							for _, source := range []graphstore.SourceEntry{keep, pending} {
								wantPresent := source.ID != pending.ID || addCommitted
								row, present, err := rows.GetSource(snap, gen, key, source.ID)
								if err != nil || present != wantPresent || present && !row.Equal(source.Source) {
									t.Fatalf("Source %x = %+v/%t/%v, want %+v/%t", source.ID.ContribID, row, present, err, source.Source, wantPresent)
								}
							}
							for _, id := range []graphstore.SourceID{id(1, 0), id(1, 129), id(2, 1), {Ordinal: 1}} {
								if row, present, err := rows.GetSource(snap, gen, key, id); err != nil || present == resetCommitted {
									t.Fatalf("retired Source %+v = %+v/%t/%v with reset committed %t", id, row, present, err, resetCommitted)
								}
							}
							got, err := readStoredEdgeCausalPreimage(ctx, rows, view, key)
							if err != nil || !got.equal(expected.edgeCausalPreimage) {
								t.Fatalf("causal state = %+v/%v, want %+v", got, err, expected)
							}
							vertex, present, err := rows.GetVertex(snap, gen, key.Tail)
							if err != nil || !present || vertex.Value != "unchanged endpoint" {
								t.Fatalf("endpoint = %+v/%t/%v", vertex, present, err)
							}
							other, present, err := rows.GetFloor(snap, gen, foreignFloor)
							if err != nil || !present || other.HLC != floor.HLC || !other.Expiration.Equal(floor.Expiration) {
								t.Fatalf("unrelated contribution floor = %+v/%t/%v", other, present, err)
							}
							return nil
						}); err != nil {
							t.Fatal(err)
						}
					}
					rejected := errors.New("injected definite reset rejection")
					if err := publishReset(rejected); !errors.Is(err, rejected) {
						t.Fatalf("rejected reset = %v", err)
					}
					checkRows(false, false)
					if order == "Add first" {
						publishAdd()
						checkRows(false, true)
					}
					if err := publishReset(nil); err != nil {
						t.Fatal(err)
					}
					checkRows(true, order == "Add first")
					if order == "reopen before Add repair" {
						if err := db.Close(); err != nil {
							t.Fatal(err)
						}
						reopened, err := graphstore.Open(ctx, dir, node)
						if err != nil {
							t.Fatal(err)
						}
						db = reopened
						checkRows(true, false)
						return
					}
					if order == "reset first" {
						publishAdd()
					}
					checkRows(true, true)
					if err := publishReset(nil); err != nil {
						t.Fatalf("repeat reset against exact postimage = %v", err)
					}
					checkRows(true, true)
					if order == "reset first" && tc.op == resetWrite {
						if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
							row, found, err := rows.GetSource(snap, gen, key, graphstore.SourceID{})
							if err != nil || !found {
								t.Fatalf("known reset Source = %+v/%t/%v", row, found, err)
							}
							foreign := row
							foreign.Weight = 99
							return rows.ReplaceSource(w, gen, key, graphstore.SourceID{}, &row, &foreign)
						}); err != nil {
							t.Fatal(err)
						}
						if err := publishReset(nil); !errors.Is(err, graphstore.ErrInvalidRow) {
							t.Fatalf("changed reset bytes at the same header admitted: %v", err)
						}
						if err := db.WithReadView(func(view *graphstore.ReadView) error {
							_, err := owner.verifyAddCut(ctx, view, header)
							return err
						}); !errors.Is(err, graphstore.ErrInvalidRow) {
							t.Fatalf("Add adopted unrelated same-HLC header: %v", err)
						}
					}
				})
			}
		})
	}
}

func TestStoredEdgeResetBatchReportsExactRepairScope(t *testing.T) {
	protected := EdgeKey[string]{Tail: "protected", Head: "shared"}
	implicit := EdgeKey[string]{Tail: "shared", Head: "created"}
	owners := StoredEdgeResetBatch[string, string]{
		{key: graphstore.EdgeKey[string](protected), protectedEndpoints: &[2]storedEdgeEndpointBefore{}},
		{key: graphstore.EdgeKey[string](implicit), putEndpoints: &storedEdgePutEndpoints[string, string]{
			endpoints: []storedEdgePutEndpoint[string]{{key: "shared"}, {key: "created", write: true}},
		}},
	}
	for _, edge := range []EdgeKey[string]{protected, implicit, {Tail: "created", Head: "shared"}} {
		want := edge == protected || edge == implicit
		if got := owners.TouchesEdges(func(candidate EdgeKey[string]) bool { return candidate == edge }); got != want {
			t.Fatalf("repair owns Edge %v = %t, want %t", edge, got, want)
		}
	}
	for _, tc := range []struct {
		vertex        string
		preimage, put bool
	}{
		{vertex: "protected", preimage: true},
		{vertex: "shared", preimage: true},
		{vertex: "created", preimage: true, put: true},
		{vertex: "unrelated"},
	} {
		match := func(key string) bool { return key == tc.vertex }
		if depends, writes := owners.TouchesProtectedEndpoints(match), owners.TouchesWrittenEndpoints(match); depends != tc.preimage || writes != tc.put {
			t.Fatalf("repair scope for %q = dependence %t/write %t, want %t/%t", tc.vertex, depends, writes, tc.preimage, tc.put)
		}
	}
}

func TestStoredEdgeTerminalDeleteRequiresExactAbsenceAndD4(t *testing.T) {
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	key := graphstore.EdgeKey[string]{Tail: "tail", Head: "head"}
	floor := graphstore.FloorKey[string]{Kind: graphstore.EdgeTombstone, Tail: key.Tail, Head: key.Head}
	header := graphstore.Edge{HLC: hlc.Timestamp{WallNs: 1}}
	initial := graphstore.Source{HLC: header.HLC, Weight: 2}
	newID := graphstore.SourceID{ContribID: ContribID{1}}
	newer := graphstore.Source{HLC: hlc.Timestamp{WallNs: 3}, Weight: 5}
	cutoff := hlc.Timestamp{WallNs: 2}
	now := time.Unix(100, 0)
	deadline := now.Add(time.Second)
	apply := func(stage func(uint64, *tarp.Snapshot, graphstore.Writer) error) {
		t.Helper()
		if err := db.UpdateRows(ctx, stage); err != nil {
			t.Fatal(err)
		}
	}
	apply(func(gen uint64, _ *tarp.Snapshot, writer graphstore.Writer) error {
		return errors.Join(putTestResetEdge(rows, writer, gen, key, header, initial), rows.MarkSourceOrder(writer, gen))
	})
	base := &storedEdgeReader[string, string]{store: &storageResidency[string, string]{rows: rows, db: db}, key: key}
	prepare := func() *StoredEdgeResetOwner[string, string] {
		t.Helper()
		var owner *StoredEdgeResetOwner[string, string]
		if err := db.WithReadView(func(view *graphstore.ReadView) error {
			var err error
			owner, err = prepareStoredEdgeResetOwner(ctx, base, view, storedReset{dropThrough: cutoff}, deleteWrite, now, deadline)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return owner
	}
	apply(func(gen uint64, _ *tarp.Snapshot, writer graphstore.Writer) error {
		return rows.PutFloor(writer, gen, floor, graphstore.Floor{HLC: newer.HLC, Expiration: now})
	})
	if owner := prepare(); owner != nil {
		t.Fatal("terminal Delete can reproduce absence with an unrelated expired D4")
	}
	apply(func(gen uint64, _ *tarp.Snapshot, writer graphstore.Writer) error {
		return rows.DeleteFloor(writer, gen, floor)
	})
	owner := prepare()
	if owner == nil || !owner.effect.removeHeader {
		t.Fatal("missing terminal owner")
	}
	putForeign := func(gen uint64, _ *tarp.Snapshot, writer graphstore.Writer) error {
		return rows.ReplaceSource(writer, gen, key, newID, nil, &newer)
	}
	removeForeign := func(gen uint64, _ *tarp.Snapshot, writer graphstore.Writer) error {
		return rows.ReplaceSource(writer, gen, key, newID, &newer, nil)
	}
	write := func(gen uint64, snap *tarp.Snapshot, writer graphstore.Writer) error {
		return owner.StoreRows(ctx, rows, snap, writer, gen, StorageKeys[string]{})
	}
	apply(putForeign)
	var foreign tarp.Entry
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		foreign = testPhysicalSourceRow(t, view, rows, key, newID, newer)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateRows(ctx, write); !errors.Is(err, graphstore.ErrInvalidRow) {
		t.Fatalf("terminal Delete consumed an unexpected survivor: %v", err)
	}
	if err := db.WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
		for _, want := range []graphstore.SourceEntry{{Source: initial}, {ID: newID, Source: newer}} {
			got, found, err := rows.GetSource(snap, gen, key, want.ID)
			if err != nil || !found || !got.Equal(want.Source) {
				t.Fatalf("refused Delete changed Source %v: %+v/%t/%v", want.ID, got, found, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	apply(removeForeign)
	apply(write)
	checkWitness := func(want bool) {
		t.Helper()
		if err := db.WithReadView(func(view *graphstore.ReadView) error {
			committed, err := owner.verifyAddCut(ctx, view, header)
			if want && (err != nil || !committed) || !want && !errors.Is(err, graphstore.ErrInvalidRow) {
				t.Fatalf("scope proof = %t/%v, want exact absent after-cut=%t", committed, err, want)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	checkWitness(true)
	putD4 := func(expiration time.Time) {
		apply(func(gen uint64, _ *tarp.Snapshot, writer graphstore.Writer) error {
			return rows.PutFloor(writer, gen, floor, graphstore.Floor{HLC: cutoff, Expiration: expiration})
		})
	}
	putD4(deadline.Add(time.Second))
	checkWitness(false)
	putD4(deadline)
	checkWitness(true)
	// Bypass the typed writer to leave an orphan in a new incarnation.
	// The matching D4 cannot prove the bucket is absent.
	if err := db.Update(func(_ uint64, _ *tarp.Snapshot, batch *tarp.WriteBatch) error {
		const scopeBytes, identityBytes = 8, 1 + len(newID.ContribID)
		offset := len(foreign.Key) - scopeBytes - identityBytes
		binary.BigEndian.PutUint64(foreign.Key[offset:], db.CommittedRevision()+1)
		batch.Put(foreign.Key, foreign.Value)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	checkWitness(false)
}

func TestStoredEdgeResetOverPendingAddKeepsBothOwners(t *testing.T) {
	for _, mode := range []struct {
		name            string
		op              causalWrite
		explicitBarrier bool
		masksAdd        bool
	}{
		{name: "live Put", op: resetWrite},
		{name: "born-expired Put", op: barrierWrite},
		{name: "explicit barrier", op: barrierWrite, explicitBarrier: true},
		{name: "Delete", op: deleteWrite},
		{name: "expired D4 still proves a masked Add", op: deleteWrite, masksAdd: true},
		{name: "live Put masks an equal Add", op: resetWrite, masksAdd: true},
		{name: "permanent barrier masks an older Add", op: barrierWrite, explicitBarrier: true, masksAdd: true},
	} {
		t.Run(mode.name, func(t *testing.T) {
			for _, resetFirst := range []bool{true, false} {
				name := "Add repairs first"
				if resetFirst {
					name = "reset repairs first"
				}
				t.Run(name, func(t *testing.T) {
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
					now := time.Unix(100, 0)
					stamp := func(wall int64) hlc.Timestamp { return hlc.Timestamp{WallNs: wall} }
					key := graphstore.EdgeKey[string]{Tail: "tail", Head: "head"}
					header := graphstore.Edge{HLC: stamp(1)}
					base := graphstore.Source{HLC: stamp(1), Weight: 8}
					oldID := graphstore.SourceID{ContribID: ContribID{1}}
					oldRow := graphstore.Source{HLC: stamp(2), Weight: 3}
					keepID := graphstore.SourceID{ContribID: ContribID{2}}
					keep := graphstore.Source{HLC: stamp(4), Weight: 4, Expiration: now.Add(5 * time.Second)}
					addID := graphstore.SourceID{ContribID: ContribID{3}}
					add := graphstore.Source{HLC: stamp(5), Weight: 10, Expiration: now.Add(time.Minute)}
					replacement := graphstore.Source{HLC: stamp(3), Weight: 20, Expiration: now.Add(time.Second)}
					if mode.masksAdd {
						add.HLC = replacement.HLC
						if mode.op != resetWrite {
							add.HLC = stamp(2)
						}
					}
					keys := StorageKeys[string]{Edges: []EdgeKey[string]{key}}
					if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
						return errors.Join(
							putTestResetEdge(rows, w, gen, key, header, base),
							rows.ReplaceSource(w, gen, key, oldID, nil, &oldRow),
							rows.ReplaceSource(w, gen, key, keepID, nil, &keep),
							rows.PutVertex(w, gen, key.Tail, graphstore.Vertex[string]{Value: "tail"}),
							rows.PutVertex(w, gen, key.Head, graphstore.Vertex[string]{Value: "head"}),
							rows.MarkSourceOrder(w, gen),
						)
					}); err != nil {
						t.Fatal(err)
					}
					oldCut, err := db.Read()
					if err != nil {
						t.Fatal(err)
					}
					defer func() {
						if err := oldCut.Close(); err != nil {
							t.Error(err)
						}
					}()
					c := NewGraphCacheWithStaging[string, string](time.Hour)
					applicationTime := now
					c.applicationClock = func() time.Time { return applicationTime }
					if err := c.RestoreStorage(ctx, rows, oldCut); err != nil {
						t.Fatal(err)
					}
					addItems := []EdgeItem[string]{{
						Tail: key.Tail, Head: key.Head, Weight: add.Weight, Expiration: add.Expiration, ContribID: addID.ContribID,
					}}
					putItems := []EdgeItem[string]{{
						Tail: key.Tail, Head: key.Head, Weight: replacement.Weight, Expiration: replacement.Expiration,
					}}
					resetDeadline := now.Add(10 * time.Second)
					if mode.op == deleteWrite && mode.masksAdd {
						resetDeadline = now.Add(time.Second)
					}
					if mode.op == barrierWrite {
						putItems[0].CausalBarrier = mode.explicitBarrier
						if !mode.explicitBarrier {
							putItems[0].Expiration = now
						}
					}
					prepare := func(ts hlc.Timestamp) (*EdgeResetTransaction[string, string], error) {
						t.Helper()
						if mode.op == deleteWrite {
							return c.BeginStoredPeerEdgeDeletesOverPending(ctx, keys.Edges, ts, resetDeadline)
						}
						tx, err := c.BeginStoredPeerEdgePutsOverPending(ctx, putItems, ts, false)
						if err != nil || tx == nil {
							return tx, err
						}
						want := PutOutcomeAppliedAndLive
						if mode.op == barrierWrite {
							want = PutOutcomeExpired
						}
						if outcomes := tx.Result(); len(outcomes) != 1 || outcomes[0] != want {
							tx.Abort()
							t.Fatalf("accepted Put outcomes = %v, want one %v", outcomes, want)
						}
						return tx, nil
					}
					rejection := errors.New("definite WAL rejection")
					write := func(owner StorageRowWriter[string, string], reject error) error {
						return db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
							if err := owner.StoreRows(ctx, rows, snap, w, gen, keys); err != nil {
								return err
							}
							return reject
						})
					}
					addStage, err := c.TryStoredEdgeAppend(ctx, addItems, add.HLC, nil)
					if err != nil || addStage == nil {
						t.Fatalf("original Add stage = %v/%v", addStage, err)
					}
					if err := write(addStage, rejection); !errors.Is(err, rejection) {
						addStage.Abort()
						t.Fatalf("original Add rejection = %v", err)
					}
					if err := addStage.RetainStoredEdgeAppend(true); err != nil {
						addStage.Abort()
						t.Fatal(err)
					}
					addOwner := addStage.StoredEdgeAddOwner()
					addStage.Commit()
					if addOwner == nil || addOwner.RequiresIsolatedStorage() {
						t.Fatal("original Add did not supply an unarmed owner")
					}
					if mode.op == barrierWrite || mode.op == deleteWrite && !mode.masksAdd {
						if tx, err := prepare(keep.HLC); err != nil || tx != nil {
							tx.Abort()
							t.Fatalf("reset without a committed survivor returned %v/%v", tx, err)
						}
					}
					bucket := c.edges.bucket(key.Tail, key.Head)
					if got, _, _ := bucket.snapshotAt(now, c.edges.edgeReader(key.Tail, key.Head).load); got != 25 {
						t.Fatalf("declined Put changed the applied fold to %g", got)
					}
					originalReader, revision := bucket.reader, db.CommittedRevision()
					checkPrepared := func() {
						t.Helper()
						if bucket.reader != originalReader || bucket.lastHLC != header.HLC || addOwner.RequiresIsolatedStorage() ||
							c.storage.detachedReset(key) != nil || db.CommittedRevision() != revision {
							t.Fatal("a prepared or aborted reset changed the original Add owner")
						}
					}
					prepareReset := func() *EdgeResetTransaction[string, string] {
						t.Helper()
						tx, err := prepare(replacement.HLC)
						if err != nil || tx == nil {
							t.Fatalf("prepare exact reset = %v/%v", tx, err)
						}
						t.Cleanup(tx.Abort)
						if len(tx.owners) != 1 {
							t.Fatalf("prepared reset has %d owners, want one", len(tx.owners))
						}
						checkPrepared()
						if err := write(tx, rejection); !errors.Is(err, rejection) {
							t.Fatalf("prepared reset rejection = %v", err)
						}
						checkPrepared()
						return tx
					}
					prepareReset().Abort()
					checkPrepared()
					resetTx := prepareReset()
					resetOwners := resetTx.RetainForRepair()
					resetTx.Commit()
					if !addOwner.RequiresIsolatedStorage() {
						t.Fatal("retaining the reset did not isolate the referenced Add owner")
					}
					usage := c.CausalMetadataStats()
					deadline := time.Time{}
					if mode.op == deleteWrite {
						deadline = resetDeadline
					}
					if usage.EdgeEntries != 1 || usage.EdgeEntriesHighWater != 1 || !usage.OldestEdgeRetentionDeadline.Equal(deadline) {
						t.Fatalf("reset must account for the watermark, D3 and D4 as one Edge slot: %+v", usage)
					}
					if err := write(resetOwners, rejection); !errors.Is(err, rejection) {
						t.Fatalf("reset rejection = %v", err)
					}
					checkVisible := func() {
						t.Helper()
						want := keep.Weight
						if !mode.masksAdd {
							want += add.Weight
						}
						if mode.op == resetWrite {
							want += replacement.Weight
						}
						if got, _, live := bucket.snapshotAt(now, c.edges.edgeReader(key.Tail, key.Head).load); !live || got != want {
							t.Fatalf("applied weight = %g/%t, want %g", got, live, want)
						}
						// Force a new cold fold after the committed survivor expires.
						wantAfterExpiry := add.Weight
						if mode.masksAdd {
							wantAfterExpiry = 0
						}
						if got, _, live := bucket.snapshotAt(now.Add(6*time.Second), c.edges.edgeReader(key.Tail, key.Head).load); live == mode.masksAdd || got != wantAfterExpiry {
							t.Fatalf("streaming applied weight after expiry = %g/%t", got, live)
						}
						if !bucket.cold || cap(bucket.values) != 0 {
							t.Fatal("applied reset loaded the durable Source bucket")
						}
					}
					checkCut := func(view *graphstore.ReadView, wantResetCommit, wantAdd bool) {
						t.Helper()
						wantHeader, wantReset := header, base
						hasReset := !wantResetCommit || mode.op == resetWrite
						if wantResetCommit {
							wantHeader.HLC, wantReset = replacement.HLC, replacement
							if mode.op == deleteWrite {
								wantHeader.HLC = hlc.Timestamp{}
							}
						}
						gotHeader, present, err := rows.GetEdge(view.Snapshot, view.Generation, key)
						if err != nil || !present || gotHeader != wantHeader {
							t.Fatalf("committed header = %+v/%t/%v, want %+v", gotHeader, present, err, wantHeader)
						}
						for _, check := range []struct {
							id   graphstore.SourceID
							row  graphstore.Source
							want bool
						}{{graphstore.SourceID{}, wantReset, hasReset}, {oldID, oldRow, !wantResetCommit}, {keepID, keep, true}, {addID, add, wantAdd}} {
							got, present, err := rows.GetSource(view.Snapshot, view.Generation, key, check.id)
							if err != nil || present != check.want || present && !got.Equal(check.row) {
								t.Fatalf("committed Source %+v = %+v/%t/%v, want %+v/%t", check.id, got, present, err, check.row, check.want)
							}
						}
						for _, check := range []struct {
							kind       graphstore.FloorKind
							stamp      hlc.Timestamp
							expiration time.Time
							want       bool
						}{
							{kind: graphstore.EdgeBarrier, stamp: replacement.HLC, want: wantResetCommit && mode.op == barrierWrite},
							{kind: graphstore.EdgeTombstone, stamp: replacement.HLC, expiration: resetDeadline, want: wantResetCommit && mode.op == deleteWrite},
						} {
							floor, present, err := rows.GetFloor(view.Snapshot, view.Generation, graphstore.FloorKey[string]{Kind: check.kind, Tail: key.Tail, Head: key.Head})
							if err != nil || present != check.want || present && (floor.HLC != check.stamp || !floor.Expiration.Equal(check.expiration)) {
								t.Fatalf("committed floor %v = %+v/%t/%v", check.kind, floor, present, err)
							}
						}
					}
					checkActive := func(wantResetCommit, wantAdd bool) {
						t.Helper()
						if err := db.WithReadView(func(view *graphstore.ReadView) error {
							checkCut(view, wantResetCommit, wantAdd)
							return nil
						}); err != nil {
							t.Fatal(err)
						}
					}
					if mode.op == deleteWrite && mode.masksAdd {
						applicationTime = resetDeadline.Add(time.Nanosecond)
						if got, _, live := bucket.snapshotAt(applicationTime, c.edges.edgeReader(key.Tail, key.Head).load); !live || got != keep.Weight {
							t.Fatalf("applied Delete after its D4 deadline = %g/%t, want survivor %g", got, live, keep.Weight)
						}
					}
					checkActive(false, false)
					checkVisible()
					if err := write(c, nil); !errors.Is(err, errStoredEdgeAddNeedsOwner) {
						t.Fatalf("generic writer crossed an owned reset: %v", err)
					}
					publishReset := func() {
						t.Helper()
						expected := c.AppliedTombstoneWitnesses()
						published, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
							return resetOwners.StoreRows(ctx, rows, snap, w, gen, keys)
						}, nil, expected)
						if err != nil {
							t.Fatal(err)
						}
						if err := c.StorageRetainedEdgeResetsPublished(expected.Edge, published.Edge, resetOwners); err != nil {
							t.Fatal(err)
						}
					}
					publishAdd := func() {
						t.Helper()
						if err := write(addOwner, nil); err != nil {
							t.Fatal(err)
						}
						addOwner.StoragePublished()
					}
					if resetFirst {
						publishReset()
						checkActive(true, false)
						checkVisible()
						if mode.op == deleteWrite && mode.masksAdd {
							// Even expired D4 must still identify the committed
							// Delete. An altered preimage cannot mask the Add.
							floor := graphstore.FloorKey[string]{Kind: graphstore.EdgeTombstone, Tail: key.Tail, Head: key.Head}
							changeFloor := func(present bool) {
								t.Helper()
								if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
									if present {
										return rows.PutFloor(w, gen, floor, graphstore.Floor{HLC: replacement.HLC, Expiration: resetDeadline})
									}
									return rows.DeleteFloor(w, gen, floor)
								}); err != nil {
									t.Fatal(err)
								}
							}
							changeFloor(false)
							if err := write(addOwner, nil); !errors.Is(err, graphstore.ErrInvalidRow) {
								t.Fatalf("Add repair without its expired D4 witness = %v", err)
							}
							changeFloor(true)
						}
						if mode.masksAdd {
							// The exact reset cut proves the masked row is gone.
							// Do not acknowledge its Add if that row reappears.
							changeMaskedSource := func(before, after *graphstore.Source) {
								t.Helper()
								if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
									return rows.ReplaceSource(w, gen, key, addID, before, after)
								}); err != nil {
									t.Fatal(err)
								}
							}
							changeMaskedSource(nil, &add)
							if err := write(addOwner, nil); !errors.Is(err, errStoredEdgeAddNeedsOwner) {
								t.Fatalf("masked Add repair with conflicting committed Source = %v", err)
							}
							changeMaskedSource(&add, nil)
						}
						publishAdd()
					} else {
						publishAdd()
						checkActive(false, true)
						checkVisible()
						if err := write(c, nil); !errors.Is(err, errStoredEdgeAddNeedsOwner) {
							t.Fatalf("generic writer crossed a reset after Add repair: %v", err)
						}
						publishReset()
					}
					checkActive(true, !mode.masksAdd)
					checkVisible()
					checkCut(oldCut, false, false)
					if _, pending := bucket.reader.(*pendingStoredEdgeReader[string, string]); pending || len(bucket.changes) != 0 {
						t.Fatal("the final acknowledgment did not release the cold journal")
					}
				})
			}
		})
	}
}

func TestStoredEdgeResetUsesCommittedEndpointCut(t *testing.T) {
	for _, mode := range []string{"elided-slot", "expiry-equal", "malformed-metadata", "malformed-primary"} {
		t.Run(mode, func(t *testing.T) {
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
			now := time.Unix(100, 0).UTC()
			deadline := now.Add(time.Second)
			stamp := func(n int64) hlc.Timestamp { return hlc.Timestamp{WallNs: n} }
			key := graphstore.EdgeKey[string]{Tail: "tail", Head: "head"}
			endpoint := graphstore.Vertex[string]{Value: "unchanged", Expiration: deadline, HLC: stamp(1)}
			header := graphstore.Edge{HLC: stamp(1)}
			base := graphstore.Source{HLC: stamp(1), Weight: 1}
			survivor := graphstore.Source{HLC: stamp(4), Weight: 4}
			survivorID := graphstore.SourceID{ContribID: ContribID{1}}
			if err := db.UpdateRows(ctx, func(g uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				return errors.Join(
					rows.PutVertex(w, g, key.Tail, endpoint),
					rows.PutVertex(w, g, key.Head, graphstore.Vertex[string]{}),
					putTestResetEdge(rows, w, g, key, header, base),
					rows.ReplaceSource(w, g, key, survivorID, nil, &survivor),
					rows.MarkSourceOrder(w, g),
				)
			}); err != nil {
				t.Fatal(err)
			}
			pin, err := db.Read()
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := pin.Close(); err != nil {
					t.Error(err)
				}
			}()
			c := NewGraphCacheWithStaging[string, string](0)
			c.applicationClock = func() time.Time { return now }
			if err := c.RestoreStorageForServing(ctx, rows, pin); err != nil {
				t.Fatal(err)
			}
			if err := c.CompleteStorageRecovery(ctx); err != nil {
				t.Fatal(err)
			}
			id := ContribID{2}
			add, err := c.TryStoredEdgeAppend(ctx, []EdgeItem[string]{
				{Tail: key.Tail, Head: key.Head, Weight: 5, ContribID: id, NoEndpointCreation: true},
			}, stamp(5), nil)
			if err != nil || add == nil {
				t.Fatalf("protected Add stage = %v/%v", add, err)
			}
			defer add.Abort()
			if err := add.RetainStoredEdgeAppend(true); err != nil {
				t.Fatal(err)
			}
			owner := add.StoredEdgeAddOwner()
			if !owner.PreservesEndpoints() {
				t.Fatal("test requires a pending Add that owns no Vertex rows")
			}
			add.Commit()
			put := []EdgeItem[string]{{Tail: key.Tail, Head: key.Head, Weight: 7, NoEndpointCreation: true}}
			switch mode {
			case "elided-slot":
				// Simulate having omitted this settled descriptor at recovery.
				// Both the owner and the durable endpoint still exist.
				if !c.vertices.Detach(key.Tail) {
					t.Fatal("missing test descriptor")
				}
				if tx, err := c.BeginStoredPeerEdgePutsOverPending(ctx, put, stamp(3), false); err != nil || tx != nil {
					tx.Abort()
					t.Fatalf("ordinary applied path ignored absence: %v/%v", tx, err)
				}
			case "expiry-equal":
				now = deadline
			case "malformed-metadata", "malformed-primary":
				row := 2
				if mode == "malformed-primary" {
					row = 1
				}
				if err := db.UpdateRows(ctx, func(g uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
					return rows.PutVertex(&corruptVertexRowWriter{Writer: w, corruptAt: row}, g, key.Tail, endpoint)
				}); err != nil {
					t.Fatal(err)
				}
			}
			reset, err := c.BeginStoredPeerEdgePutsOverPending(ctx, put, stamp(3), true)
			defer reset.Abort()
			if mode != "elided-slot" {
				var wantErr error
				if mode == "malformed-metadata" || mode == "malformed-primary" {
					wantErr = graphstore.ErrInvalidRow
				}
				if !errors.Is(err, wantErr) || !errors.Is(c.StorageError(), wantErr) || reset != nil || owner.RequiresIsolatedStorage() {
					t.Fatalf("endpoint refusal changed ownership: %v/%v, fence %v", reset, err, c.StorageError())
				}
				return
			}
			if err != nil || reset == nil {
				t.Fatalf("committed reset ignored selected liveness: %v/%v", reset, err)
			}
			if outcomes := reset.Result(); len(reset.owners) != 1 || len(outcomes) != 1 || outcomes[0] != PutOutcomeAppliedAndLive {
				t.Fatalf("committed reset accepted the wrong scope: %v/%v", reset.owners, outcomes)
			}
			keys := StorageKeys[string]{Edges: []EdgeKey[string]{key}, SkipImplicitVertices: true}
			expected := c.AppliedTombstoneWitnesses()
			writeReset := func(refuse error) (graphstore.TombstoneWitnesses, error) {
				return db.UpdateRowsWithTombstoneWitnesses(ctx, func(g uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
					if err := reset.StoreRows(ctx, rows, snap, w, g, keys); err != nil {
						return err
					}
					return refuse
				}, nil, expected)
			}
			if !reset.owners.TouchesProtectedEndpoints(func(k string) bool { return k == key.Tail }) {
				t.Fatal("live protected reset did not retain its admitted endpoint scope")
			}
			refused := errors.New("selector refused protected reset")
			if _, err := writeReset(refused); !errors.Is(err, refused) || owner.RequiresIsolatedStorage() {
				t.Fatalf("selector refusal changed the original Add owner: %v", err)
			}
			writeEndpoint := func(row graphstore.Vertex[string]) {
				t.Helper()
				if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
					return rows.PutVertex(w, gen, key.Tail, row)
				}); err != nil {
					t.Fatal(err)
				}
			}
			changed := endpoint
			changed.Expiration = deadline.Add(time.Hour)
			writeEndpoint(changed)
			revision := db.CommittedRevision()
			if _, err := writeReset(nil); !errors.Is(err, ErrStoredEdgeResetPreimage) || !errors.Is(err, graphstore.ErrGenerationChanged) ||
				db.CommittedRevision() != revision || c.StorageError() != nil {
				t.Fatalf("stale endpoint did not refuse the exact writer: %v", err)
			}
			writeEndpoint(endpoint)
			now = deadline
			published, err := writeReset(nil)
			if err != nil {
				t.Fatal(err)
			}
			if owner.RequiresIsolatedStorage() {
				t.Fatal("selecting the reset rows changed the Add before acknowledgment")
			}
			if err := reset.StorageEdgeResetsPublished(expected.Edge, published.Edge); err != nil {
				t.Fatal(err)
			}
			reset.Commit()
			if !owner.RequiresIsolatedStorage() {
				t.Fatal("selected reset did not isolate the referenced Add owner")
			}
			if err := db.WithReadView(func(v *graphstore.ReadView) error {
				got, found, err := rows.GetVertex(v.Snapshot, v.Generation, key.Tail)
				if err != nil || !found || got != endpoint {
					t.Fatalf("selected reset touched Vertex: %+v/%t/%v", got, found, err)
				}
				if _, found, err := rows.GetSource(v.Snapshot, v.Generation, key, graphstore.SourceID{ContribID: id}); err != nil || found {
					t.Fatalf("selected reset flushed another origin's Add: %t/%v", found, err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if got, found, err := rows.GetSource(pin.Snapshot, pin.Generation, key, graphstore.SourceID{}); err != nil || !found || !got.Equal(base) {
				t.Fatalf("pinned reset postimage changed: %+v/%t/%v", got, found, err)
			}
			if _, _, present, _ := c.vertices.PeekResident(key.Tail); present {
				t.Fatal("reset materialized its omitted endpoint")
			}
		})
	}
}
