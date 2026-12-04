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

func TestScopedStoredEdgeAddUsesCertifiedFloorsAndPendingContribution(t *testing.T) {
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
	now := time.Unix(100, 0)
	stamp := func(wall int64) hlc.Timestamp { return hlc.Timestamp{WallNs: wall} }
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		barrier := graphstore.FloorKey[string]{Kind: graphstore.EdgeBarrier, Tail: key.Tail, Head: key.Head}
		return errors.Join(
			rows.PutEdge(w, gen, key, graphstore.Edge{}),
			rows.ReplaceSource(w, gen, key, graphstore.SourceID{ContribID: ContribID{1}}, nil,
				&graphstore.Source{HLC: stamp(5), Weight: 3}),
			rows.PutFloor(w, gen, barrier, graphstore.Floor{HLC: stamp(4)}),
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
		return graph.RestoreStorage(ctx, rows, view)
	}); err != nil {
		t.Fatal(err)
	}
	if err := graph.CertifyStorageEdgeTombstones(ctx); err != nil {
		t.Fatal(err)
	}
	id := ContribID{2}
	items := []EdgeItem[string]{{Tail: key.Tail, Head: key.Head, ContribID: id, Weight: 2, NoEndpointCreation: true}}
	plan := func(at int64) *EdgeAddTransaction[string, string] {
		t.Helper()
		tx, err := graph.TryStoredEdgeBatchAppendOverPending(ctx, items, stamp(at))
		if err != nil {
			t.Fatal(err)
		}
		return tx
	}
	delete(graph.edgeCausalBarriers, key)
	if tx := plan(3); tx != nil {
		tx.Abort()
		t.Fatal("scoped Add ignored the retained durable barrier")
	}
	graph.edgeCausalBarriers[key] = stamp(20)
	tx := plan(8)
	if tx == nil {
		t.Fatal("scoped Add took its barrier from the settled mirror")
	}
	if got := tx.Result()[0]; got != (EdgeAddOutcome{Accepted: true, Effective: 5}) {
		t.Errorf("scoped Add = %+v, want accepted weight 5", got)
	}
	tx.Abort()
	contribution := EdgeContributionKey[string]{Tail: key.Tail, Head: key.Head, ContribID: id}
	graph.edgeContributionTombstones.upsert(contribution, now.Add(time.Hour), stamp(6))
	if tx := plan(8); tx != nil {
		tx.Abort()
		t.Fatal("scoped Add bypassed a retained pending Contribution deletion")
	}
}

func TestScopedImplicitAppendUsesCertifiedOmittedEndpoint(t *testing.T) {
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
	stamp := func(at int64) hlc.Timestamp { return hlc.Timestamp{WallNs: at} }
	vertex := graphstore.Vertex[string]{Value: "permanent", HLC: stamp(1)}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return errors.Join(
			rows.PutVertex(w, gen, key.Tail, vertex), rows.PutVertex(w, gen, key.Head, vertex),
			putTestResetEdge(rows, w, gen, key, graphstore.Edge{HLC: stamp(1)}, graphstore.Source{Weight: 1, HLC: stamp(1)}),
			rows.MarkSourceOrder(w, gen),
		)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	c := NewGraphCacheWithStaging[string, string](time.Hour)
	c.RetainDanglingEdgeHistory()
	now := time.Unix(100, 0)
	c.applicationClock = func() time.Time { return now }
	if err := db.WithReadView(func(view *graphstore.ReadView) error { return c.RestoreGraphOnlyStorageForServing(ctx, rows, view) }); err != nil {
		t.Fatal(err)
	}
	if err := c.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.CertifyStorageVertexTombstones(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.CertifyStorageEdgeTombstones(ctx); err != nil {
		t.Fatal(err)
	}
	first := EdgeItem[string]{Tail: key.Tail, Head: key.Head, ContribID: ContribID{1}, Weight: 2, NoEndpointCreation: true}
	tx, err := c.TryStoredEdgeAppend(ctx, []EdgeItem[string]{first}, stamp(2), nil)
	if err != nil || tx == nil {
		t.Fatalf("stage original protected Add: %v/%v", tx, err)
	}
	retain := func(tx *EdgeAddTransaction[string, string]) *StoredEdgeAddOwner[string, string] {
		t.Helper()
		if err := tx.RetainStoredEdgeAppend(true); err != nil {
			t.Fatal(err)
		}
		owner := tx.StoredEdgeAddOwner()
		if !owner.RequiresIsolatedStorage() {
			t.Fatal("expected exact source owner")
		}
		tx.Commit()
		return owner
	}
	firstOwner := retain(tx)
	if !c.vertices.Detach(key.Tail) {
		t.Fatal("expected cold Vertex slot before test omission")
	}
	peer := EdgeItem[string]{Tail: key.Tail, Head: key.Head, ContribID: ContribID{2}, Weight: 4}
	items := []EdgeItem[string]{peer, peer}
	if tx, err := c.TryStoredEdgeBatchAppendOverPending(ctx, items, stamp(3)); err != nil || tx != nil {
		t.Fatalf("unproved dirty cut used omitted endpoint: %v/%v", tx, err)
	}
	plan := func() *EdgeAddTransaction[string, string] {
		t.Helper()
		tx, err := c.TryStoredEdgeBatchAppendOverPendingFromCommittedEndpoints(ctx, items, stamp(3))
		want := []EdgeAddOutcome{{Accepted: true, Effective: 7}, {Effective: 7}}
		if err != nil || tx == nil || !slices.Equal(tx.Result(), want) || len(tx.stage.vertex.keys) != 0 {
			t.Fatalf("qualified scoped Add did not preserve the ordered Source-only effect: %v/%v", tx, err)
		}
		return tx
	}
	write := func(writer StorageRowWriter[string, string], refusal error) error {
		return db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
			if err := writer.StoreRows(ctx, rows, snap, w, gen, StorageKeys[string]{}); err != nil {
				return err
			}
			return refusal
		})
	}
	writeVertex := func(row graphstore.Vertex[string]) {
		t.Helper()
		if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
			return rows.PutVertex(w, gen, key.Tail, row)
		}); err != nil {
			t.Fatal(err)
		}
	}
	tx = plan()
	changed := vertex
	changed.Expiration = now.Add(time.Hour)
	writeVertex(changed)
	if err := write(tx, nil); !errors.Is(err, ErrProtectedEdgeAddEndpointChanged) || c.StorageError() != nil {
		t.Fatalf("stale admission proof did not refuse the first selection: %v", err)
	}
	tx.Abort()
	writeVertex(vertex)
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	tx = plan()
	refused := errors.New("selector refused scoped implicit Add")
	if err := write(tx, refused); !errors.Is(err, refused) {
		t.Fatalf("first selection bypassed the expected refusal: %v", err)
	}
	peerOwner := retain(tx)
	if err := write(peerOwner, nil); err != nil {
		t.Fatal(err)
	}
	peerOwner.StoragePublished()
	check := func(view *graphstore.ReadView, firstPresent, peerPresent bool) {
		t.Helper()
		for id, want := range map[ContribID]bool{first.ContribID: firstPresent, peer.ContribID: peerPresent} {
			_, present, err := rows.GetSource(view.Snapshot, view.Generation, key, graphstore.SourceID{ContribID: id})
			if err != nil || present != want {
				t.Fatalf("Source %x = %t/%v, want %t", id, present, err, want)
			}
		}
	}
	check(old, false, false)
	if err := db.WithReadView(func(view *graphstore.ReadView) error { check(view, false, true); return nil }); err != nil {
		t.Fatal(err)
	}
	if err := write(firstOwner, nil); err != nil {
		t.Fatal(err)
	}
	firstOwner.StoragePublished()
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		check(view, true, true)
		actual, present, err := rows.GetVertex(view.Snapshot, view.Generation, key.Tail)
		if err != nil || !present || actual != vertex {
			t.Fatalf("the admitted endpoint changed after Source repairs: %+v/%t/%v", actual, present, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, resident, _ := c.vertices.PeekResident(key.Tail); resident {
		t.Fatal("scoped implicit Add materialized a permanent omitted endpoint")
	}
}

func TestStoredEdgeAddOwnerWalkSnapshotSources(t *testing.T) {
	token := new(storedEdgeAddOwnership)
	owner := &StoredEdgeAddOwner[string, string]{token: token}
	for i, tail := range []string{"first", "second"} {
		owner.buckets = append(owner.buckets, ownedStoredEdgeAppend[string]{
			key:    graphstore.EdgeKey[string]{Tail: tail, Head: "head"},
			header: graphstore.Edge{LastOrdinal: uint64(i + 1)},
			rows: []storedEdgeAppendSource{{
				SourceEntry:  graphstore.SourceEntry{ID: graphstore.SourceID{ContribID: ContribID{byte(i + 1)}}},
				owner:        token,
				requestIndex: i,
			}},
		})
	}
	var visited []int
	if !owner.WalkSnapshotSources(func(proof StoredEdgeAddSnapshotSource[string, string]) bool {
		key, row, index := proof.Source()
		bucket := owner.buckets[index]
		if key != bucket.key || row.ID != bucket.rows[0].ID || !proof.MatchesHeader(bucket.header) ||
			proof.MatchesHeader(owner.buckets[1-index].header) {
			t.Fatalf("Source proof refers to the wrong bucket at %d", index)
		}
		visited = append(visited, index)
		return true
	}) || !slices.Equal(visited, []int{0, 1}) {
		t.Fatalf("walked Source slots %v", visited)
	}
	for _, tc := range []struct {
		name string
		edit func(*ownedStoredEdgeAppend[string])
	}{
		{"creates header", func(bucket *ownedStoredEdgeAppend[string]) { bucket.sharedHeader = true }},
		{"prunes expiry", func(bucket *ownedStoredEdgeAppend[string]) { bucket.pruneDigest = new(graphstore.ExpiredSourceDigest) }},
		{"replaces Source", func(bucket *ownedStoredEdgeAppend[string]) { bucket.rows[0].before = new(graphstore.Source) }},
		{"foreign Source", func(bucket *ownedStoredEdgeAppend[string]) { bucket.rows[0].owner = new(storedEdgeAddOwnership) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := *owner
			changed.buckets = slices.Clone(owner.buckets)
			changed.buckets[1].rows = slices.Clone(owner.buckets[1].rows)
			tc.edit(&changed.buckets[1])
			visits := 0
			if changed.WalkSnapshotSources(func(StoredEdgeAddSnapshotSource[string, string]) bool {
				visits++
				return true
			}) || visits != 1 {
				t.Fatalf("walk accepted unsupported second bucket, visited %d Source rows", visits)
			}
		})
	}
}

func TestStoredEdgeAddOwnersPublishOnlyTheirSource(t *testing.T) {
	for _, tc := range []struct {
		name       string
		rejectPeer bool
		peerFirst  bool
		warm       bool
		batch      bool
		mixed      bool
	}{
		{name: "peer commits while original remains pending"},
		{name: "both reject then peer repairs first", rejectPeer: true, peerFirst: true},
		{name: "both reject then original repairs first after hydration", rejectPeer: true, warm: true},
		{name: "both row groups reject then peer repairs first", rejectPeer: true, peerFirst: true, batch: true},
		{name: "mixed outcomes keep a third owner independent", rejectPeer: true, mixed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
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
			key := graphstore.EdgeKey[string]{Tail: "tail", Head: "head"}
			keys := StorageKeys[string]{Edges: []EdgeKey[string]{key}}
			stamp := func(wall int64) hlc.Timestamp { return hlc.Timestamp{WallNs: wall} }
			now := time.Unix(100, 0)
			const large = 1 << 30
			seed := func(gen uint64, writer graphstore.Writer) error {
				z := graphstore.Source{Weight: 11, HLC: stamp(5)}
				return errors.Join(
					putTestResetEdge(rows, writer, gen, key, graphstore.Edge{HLC: stamp(1)}, graphstore.Source{Weight: large, HLC: stamp(1)}),
					rows.ReplaceSource(writer, gen, key, graphstore.SourceID{ContribID: ContribID{0x80}}, nil, &z),
					rows.PutVertex(writer, gen, key.Tail, graphstore.Vertex[string]{}),
					rows.PutVertex(writer, gen, key.Head, graphstore.Vertex[string]{}),
					rows.MarkSourceOrder(writer, gen),
				)
			}
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error { return seed(gen, w) }); err != nil {
				t.Fatal(err)
			}
			old, err := db.Read()
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := old.Close(); err != nil {
					t.Error(err)
				}
			}()
			c := NewGraphCacheWithStaging[string, string](time.Hour)
			c.applicationClock = func() time.Time { return now }
			if err := c.RestoreStorage(ctx, rows, old); err != nil {
				t.Fatal(err)
			}
			x := EdgeItem[string]{Tail: key.Tail, Head: key.Head, Weight: -large, ContribID: ContribID{0xf0}}
			// Y's ID sorts first, but HLC must order it after X. Folding by
			// ID alone would round its 7 away against the large reset.
			y := EdgeItem[string]{Tail: key.Tail, Head: key.Head, Weight: 7, ContribID: ContribID{0x10}, NoEndpointCreation: true}
			rejected := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject original WAL")}
			write := func(writer StorageRowWriter[string, string], failure error) error {
				return db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
					if err := writer.StoreRows(ctx, rows, snap, w, gen, keys); err != nil {
						return err
					}
					return failure
				})
			}
			original, incoming := []EdgeItem[string]{x}, []EdgeItem[string]{y}
			originalOutcomes := EdgeAddOutcomes{{Effective: 11, Accepted: true}}
			peerOutcomes := EdgeAddOutcomes{{Effective: 18, Accepted: true}}
			if tc.batch {
				x2, y2 := x, y
				x2.ContribID, x2.Weight = ContribID{0xf1}, 3
				y2.ContribID, y2.Weight = ContribID{0x01}, 2
				original = append(original, x2)
				incoming = append(incoming, y2)
				originalOutcomes = EdgeAddOutcomes{{Effective: 11, Accepted: true}, {Effective: 14, Accepted: true}}
				peerOutcomes = EdgeAddOutcomes{{Effective: 21, Accepted: true}, {Effective: 23, Accepted: true}}
			}
			originalInput, peerInput := original, incoming
			expired := y
			expired.Expiration = now
			expiredOther := expired
			expiredOther.ContribID = ContribID{0x60}
			durableDuplicate := y
			durableDuplicate.ContribID = ContribID{0x80}
			if tc.mixed {
				originalInput = []EdgeItem[string]{x, x, expiredOther}
				originalOutcomes = EdgeAddOutcomes{{Effective: 11, Accepted: true}, {Effective: 11}, {Effective: 11, Accepted: true}}
				peerInput = []EdgeItem[string]{x, durableDuplicate, expired, y, expired, expiredOther}
				peerOutcomes = EdgeAddOutcomes{
					{Effective: 11}, {Effective: 11}, {Effective: 11, Accepted: true},
					{Effective: 18, Accepted: true}, {Effective: 18}, {Effective: 18, Accepted: true},
				}
			}
			wantFold := peerOutcomes[len(peerOutcomes)-1].Effective
			ownerStage, err := c.TryStoredEdgeAppend(ctx, originalInput, stamp(2), nil)
			if err != nil || ownerStage == nil {
				t.Fatalf("original stage = %v/%v", ownerStage, err)
			}
			defer ownerStage.Abort()
			if got := ownerStage.Result(); !slices.Equal(got, originalOutcomes) {
				t.Fatalf("original outcome = %+v", got)
			}
			if err := write(ownerStage, rejected); !errors.Is(err, rejected) {
				t.Fatalf("first rejection = %v", err)
			}
			if err := ownerStage.RetainStoredEdgeAppend(true); err != nil {
				t.Fatal(err)
			}
			owner := ownerStage.StoredEdgeAddOwner()
			if owner == nil || owner.RequiresIsolatedStorage() || len(owner.buckets) != 1 || len(owner.buckets[0].rows) != len(original) {
				t.Fatal("first rejection did not capture the unarmed row owner")
			}
			ownerStage.Commit()
			checkRows := func(view *graphstore.ReadView, wantX, wantY bool) {
				t.Helper()
				check := func(items []EdgeItem[string], stamp hlc.Timestamp, wantPresent bool) {
					for _, item := range items {
						id := graphstore.SourceID{ContribID: item.ContribID}
						source, found, err := rows.GetSource(view.Snapshot, view.Generation, key, id)
						want := graphstore.Source{Weight: item.Weight, HLC: stamp}
						if err != nil || found != wantPresent || found && !source.Equal(want) {
							t.Fatalf("Source %x = %+v/%t/%v, want %+v/%t", id.ContribID, source, found, err, want, wantPresent)
						}
					}
				}
				check(original, stamp(2), wantX)
				check(incoming, stamp(3), wantY)
			}
			checkActive := func(wantX, wantY bool) {
				t.Helper()
				if err := db.WithReadView(func(view *graphstore.ReadView) error { checkRows(view, wantX, wantY); return nil }); err != nil {
					t.Fatal(err)
				}
			}
			checkActive(false, false)
			if tc.mixed {
				unchanged := []EdgeItem[string]{x, durableDuplicate, expiredOther, expiredOther}
				stage, err := c.TryStoredEdgeBatchAppendOverPending(ctx, unchanged, stamp(3))
				if err != nil || stage == nil {
					t.Fatalf("WAL-only stage = %v/%v", stage, err)
				}
				defer stage.Abort()
				want := EdgeAddOutcomes{{Effective: 11}, {Effective: 11}, {Effective: 11, Accepted: true}, {Effective: 11, Accepted: true}}
				if !slices.Equal(stage.Result(), want) {
					t.Fatalf("WAL-only outcomes = %+v", stage.Result())
				}
				if err := write(stage, rejected); !errors.Is(err, rejected) {
					t.Fatalf("WAL-only rejection = %v", err)
				}
				if err := stage.RetainStoredEdgeAppend(true); err != nil {
					t.Fatal(err)
				}
				walOnly := stage.StoredEdgeAddOwner()
				stage.Commit()
				if walOnly == nil || !walOnly.RequiresIsolatedStorage() || !walOnly.WALOnly() || owner.RequiresIsolatedStorage() {
					t.Fatal("WAL-only repair altered the original row owner's scope")
				}
				if err := write(walOnly, nil); err != nil {
					t.Fatal(err)
				}
				walOnly.StoragePublished()
				checkActive(false, false)
			}
			peerStage, err := c.TryStoredEdgeBatchAppendOverPending(ctx, peerInput, stamp(3))
			if err != nil || peerStage == nil {
				t.Fatalf("overlap stage = %v/%v", peerStage, err)
			}
			defer peerStage.Abort()
			peer := peerStage.StoredEdgeAddOwner()
			if !peerStage.OverlapsStoredEdgeAddOwner() || peer == nil ||
				len(peer.buckets) != 1 || len(peer.buckets[0].rows) != len(incoming) || !slices.Equal(peerStage.Result(), peerOutcomes) {
				t.Fatalf("overlap stage did not fold both owners exactly: %+v", peerStage.Result())
			}
			if !tc.rejectPeer {
				if err := write(peerStage, nil); err != nil {
					t.Fatal(err)
				}
				peer.StoragePublished()
				peerStage.Commit()
				checkActive(false, true)
				bucket := c.edges.bucket(key.Tail, key.Head)
				if !bucket.cold || cap(bucket.values) != 0 || len(bucket.changes) != len(original) || owner.RequiresIsolatedStorage() {
					t.Fatal("peer publication did not preserve the original cold owner")
				}
				if err := write(c, nil); err != nil {
					t.Fatal(err)
				}
				c.StoragePublished(keys)
			} else {
				if err := write(peerStage, rejected); !errors.Is(err, rejected) {
					t.Fatalf("second rejection = %v", err)
				}
				if err := peerStage.RetainStoredEdgeAppend(true); err != nil {
					t.Fatal(err)
				}
				peerStage.Commit()
				if !owner.RequiresIsolatedStorage() || !peer.RequiresIsolatedStorage() {
					t.Fatal("overlapping failure did not arm both repair owners")
				}
				bucket := c.edges.bucket(key.Tail, key.Head)
				if !bucket.cold || cap(bucket.values) != 0 || len(bucket.changes) != len(original)+len(incoming) {
					t.Fatal("overlapping rejection materialized committed Sources")
				}
				if tc.warm {
					bucket.mu.Lock()
					ok := bucket.editLocked(now, c.edges.edgeReader(key.Tail, key.Head).load)
					bucket.mu.Unlock()
					if !ok {
						t.Fatal("could not exercise the warm generic writer guard")
					}
				}
				if err := write(c, nil); !errors.Is(err, errStoredEdgeAddNeedsOwner) {
					t.Fatalf("generic writer crossed pending owner boundary: %v", err)
				}
				checkActive(false, false)
				first, second := owner, peer
				if tc.peerFirst {
					first, second = peer, owner
				}
				if err := write(first, nil); err != nil {
					t.Fatal(err)
				}
				first.StoragePublished()
				checkActive(!tc.peerFirst, tc.peerFirst)
				if got, _, live := bucket.snapshotAt(now, c.edges.edgeReader(key.Tail, key.Head).load); !live || got != wantFold {
					t.Fatalf("first repair changed the applied fold: %g/%t", got, live)
				}
				var thirdOwner *StoredEdgeAddOwner[string, string]
				thirdID := graphstore.SourceID{ContribID: ContribID{0x70}}
				checkThird := func(want bool) {
					t.Helper()
					if err := db.WithReadView(func(view *graphstore.ReadView) error {
						_, found, err := rows.GetSource(view.Snapshot, view.Generation, key, thirdID)
						if err != nil || found != want {
							t.Fatalf("third pending Source found=%t err=%v, want %t", found, err, want)
						}
						_, found, err = rows.GetSource(view.Snapshot, view.Generation, key, graphstore.SourceID{ContribID: expiredOther.ContribID})
						if err != nil || found {
							t.Fatalf("born-expired Source row found=%t err=%v", found, err)
						}
						return nil
					}); err != nil {
						t.Fatal(err)
					}
				}
				if tc.mixed {
					third := EdgeItem[string]{Tail: key.Tail, Head: key.Head, Weight: 5, ContribID: thirdID.ContribID}
					stage, err := c.TryStoredEdgeBatchAppendOverPending(ctx, []EdgeItem[string]{third}, stamp(4))
					if err != nil || stage == nil {
						t.Fatalf("third pending stage = %v/%v", stage, err)
					}
					defer stage.Abort()
					wantFold += third.Weight
					if got := stage.Result()[0]; got != (EdgeAddOutcome{Effective: wantFold, Accepted: true}) {
						t.Fatalf("third pending outcome = %+v", got)
					}
					if err := write(stage, rejected); !errors.Is(err, rejected) {
						t.Fatalf("third publication rejection = %v", err)
					}
					if err := stage.RetainStoredEdgeAppend(true); err != nil {
						t.Fatal(err)
					}
					thirdOwner = stage.StoredEdgeAddOwner()
					stage.Commit()
				}
				if err := write(second, nil); err != nil {
					t.Fatal(err)
				}
				second.StoragePublished()
				if tc.mixed {
					checkThird(false)
					checkActive(true, true)
					if err := write(thirdOwner, nil); err != nil {
						t.Fatal(err)
					}
					thirdOwner.StoragePublished()
					checkThird(true)
				}
			}
			checkActive(true, true)
			checkRows(old, false, false)
			bucket := c.edges.bucket(key.Tail, key.Head)
			if got, _, live := bucket.snapshotAt(now, c.edges.edgeReader(key.Tail, key.Head).load); !live || got != wantFold || !bucket.cold || len(bucket.changes) != 0 {
				t.Fatalf("repaired projected bucket = %g/%t, cold=%t, edits=%d", got, live, bucket.cold, len(bucket.changes))
			}
		})
	}
}

func TestStoredEdgeAddOwnerRepairsMultipleBucketsAtomically(t *testing.T) {
	for _, peerFirst := range []bool{false, true} {
		name := "original first"
		if peerFirst {
			name = "peer first"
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
			keys := StorageKeys[string]{Edges: []EdgeKey[string]{{Tail: "tail", Head: "a"}, {Tail: "tail", Head: "b"}, {Tail: "tail", Head: "c"}}}
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, writer graphstore.Writer) error {
				if err := rows.PutVertex(writer, gen, "tail", graphstore.Vertex[string]{}); err != nil {
					return err
				}
				for index, key := range keys.Edges {
					if err := rows.PutVertex(writer, gen, key.Head, graphstore.Vertex[string]{}); err != nil {
						return err
					}
					header := graphstore.Edge{HLC: stamp(1)}
					source := graphstore.Source{HLC: header.HLC, Weight: float32(10 * (index + 1))}
					if err := putTestResetEdge(rows, writer, gen, key, header, source); err != nil {
						return err
					}
				}
				return rows.MarkSourceOrder(writer, gen)
			}); err != nil {
				t.Fatal(err)
			}
			old, err := db.Read()
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := old.Close(); err != nil {
					t.Error(err)
				}
			}()
			c := NewGraphCacheWithStaging[string, string](time.Hour)
			c.applicationClock = func() time.Time { return now }
			if err := c.RestoreStorage(ctx, rows, old); err != nil {
				t.Fatal(err)
			}
			rejected := errors.New("definite WAL rejection")
			write := func(writer StorageRowWriter[string, string], failure error) error {
				return db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
					if err := writer.StoreRows(ctx, rows, snap, w, gen, keys); err != nil {
						return err
					}
					return failure
				})
			}
			retain := func(stage *EdgeAddTransaction[string, string], want EdgeAddOutcomes) *StoredEdgeAddOwner[string, string] {
				t.Helper()
				defer stage.Abort()
				if got := stage.Result(); !slices.Equal(got, want) {
					t.Fatalf("outcomes = %+v, want %+v", got, want)
				}
				if err := write(stage, rejected); !errors.Is(err, rejected) {
					t.Fatalf("definite rejection = %v", err)
				}
				if err := stage.RetainStoredEdgeAppend(true); err != nil {
					t.Fatal(err)
				}
				owner := stage.StoredEdgeAddOwner()
				stage.Commit()
				if owner == nil || !owner.RequiresIsolatedStorage() || len(owner.buckets) != 2 {
					t.Fatalf("multi-bucket owner = %+v", owner)
				}
				for _, group := range owner.buckets {
					for _, row := range group.rows {
						if row.owner != owner.token {
							t.Fatal("the original operation owns more than one token")
						}
					}
				}
				return owner
			}
			item := func(head string, id byte, weight float32) EdgeItem[string] {
				return EdgeItem[string]{Tail: "tail", Head: head, ContribID: ContribID{id}, Weight: weight}
			}
			x := []EdgeItem[string]{item("a", 1, 2), item("b", 1, 3)}
			xStage, err := c.TryStoredEdgeAppend(ctx, x, stamp(2), nil)
			if err != nil || xStage == nil {
				t.Fatalf("clean original stage = %v/%v", xStage, err)
			}
			xOwner := retain(xStage, EdgeAddOutcomes{{Effective: 12, Accepted: true}, {Effective: 23, Accepted: true}})

			y := []EdgeItem[string]{item("a", 2, 4), item("c", 2, 20), item("a", 3, 8)}
			refused := append(slices.Clone(y), item("missing", 4, 1))
			if stage, err := c.TryStoredEdgeBatchAppendOverPending(ctx, refused, stamp(3)); err != nil || stage != nil {
				t.Fatalf("mixed unsupported bucket = %v/%v", stage, err)
			}
			if got, _, _ := c.edges.bucket("tail", "a").snapshotAt(now, c.edges.edgeReader("tail", "a").load); got != 12 {
				t.Fatalf("partial application after refusal = %g", got)
			}
			bornExpired := item("c", 4, 20)
			bornExpired.Expiration = now
			yInput := []EdgeItem[string]{y[0], y[1], y[0], bornExpired, y[2], x[0]}
			yStage, err := c.TryStoredEdgeBatchAppendOverPending(ctx, yInput, stamp(3))
			if err != nil || yStage == nil {
				t.Fatalf("mixed clean and dirty stage = %v/%v", yStage, err)
			}
			yOwner := retain(yStage, EdgeAddOutcomes{
				{Effective: 16, Accepted: true}, {Effective: 50, Accepted: true}, {Effective: 16},
				{Effective: 50, Accepted: true}, {Effective: 24, Accepted: true}, {Effective: 24},
			})

			checkRows := func(view *graphstore.ReadView, items []EdgeItem[string], stamp hlc.Timestamp, present bool) {
				t.Helper()
				for _, item := range items {
					key := graphstore.EdgeKey[string]{Tail: item.Tail, Head: item.Head}
					id := graphstore.SourceID{ContribID: item.ContribID}
					source, found, err := rows.GetSource(view.Snapshot, view.Generation, key, id)
					want := graphstore.Source{Weight: item.Weight, HLC: stamp}
					if err != nil || found != present || found && !source.Equal(want) {
						t.Fatalf("Source %s/%x = %+v/%t/%v, want %+v/%t", item.Head, item.ContribID, source, found, err, want, present)
					}
				}
			}
			checkActive := func(wantX, wantY bool) {
				t.Helper()
				if err := db.WithReadView(func(view *graphstore.ReadView) error {
					checkRows(view, x, stamp(2), wantX)
					checkRows(view, y, stamp(3), wantY)
					checkRows(view, []EdgeItem[string]{bornExpired}, stamp(3), false)
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			checkActive(false, false)

			// A direct conflicting physical postimage in Y's last group must
			// abort the first group's edits through the same atomic WAL writer.
			conflict := graphstore.Source{HLC: stamp(3), Weight: 99}
			conflictID := graphstore.SourceID{ContribID: y[1].ContribID}
			editConflict := func(before, after *graphstore.Source) {
				t.Helper()
				if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, writer graphstore.Writer) error {
					return rows.ReplaceSource(writer, gen, keys.Edges[2], conflictID, before, after)
				}); err != nil {
					t.Fatal(err)
				}
			}
			editConflict(nil, &conflict)
			if err := write(yOwner, nil); !errors.Is(err, errStoredEdgeAddNeedsOwner) {
				t.Fatalf("conflicting repair = %v", err)
			}
			if err := db.WithReadView(func(view *graphstore.ReadView) error {
				checkRows(view, []EdgeItem[string]{y[0], y[2]}, stamp(3), false)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			editConflict(&conflict, nil)

			first, second := xOwner, yOwner
			if peerFirst {
				first, second = second, first
			}
			if err := write(first, nil); err != nil {
				t.Fatal(err)
			}
			first.StoragePublished()
			checkActive(!peerFirst, peerFirst)
			if err := write(second, nil); err != nil {
				t.Fatal(err)
			}
			second.StoragePublished()
			checkActive(true, true)
			checkRows(old, x, stamp(2), false)
			checkRows(old, y, stamp(3), false)

			for i, want := range []float32{24, 23, 50} {
				key := keys.Edges[i]
				bucket := c.edges.bucket(key.Tail, key.Head)
				if got, _, live := bucket.snapshotAt(now, c.edges.edgeReader(key.Tail, key.Head).load); got != want || !live || !bucket.cold || len(bucket.values) != 0 || len(bucket.changes) != 0 {
					t.Fatalf("repaired bucket %s = %g/%t cold=%t, %d resident, %d pending", key.Head, got, live, bucket.cold, len(bucket.values), len(bucket.changes))
				}
			}
		})
	}
}

func TestStoredEdgeAddOwnerAcknowledgesSharedHeaderOnly(t *testing.T) {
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
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return errors.Join(
			rows.PutVertex(w, gen, key.Tail, graphstore.Vertex[string]{}),
			rows.PutVertex(w, gen, key.Head, graphstore.Vertex[string]{}),
			rows.MarkSourceOrder(w, gen),
		)
	}); err != nil {
		t.Fatal(err)
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := old.Close(); err != nil {
			t.Error(err)
		}
	}()
	c := NewGraphCacheWithStaging[string, string](time.Hour)
	now := time.Now()
	c.applicationClock = func() time.Time { return now }
	if err := c.RestoreStorage(ctx, rows, old); err != nil {
		t.Fatal(err)
	}
	x := EdgeItem[string]{Tail: key.Tail, Head: key.Head, ContribID: ContribID{1}, Weight: 2}
	y := EdgeItem[string]{Tail: key.Tail, Head: key.Head, ContribID: ContribID{2}, Weight: 3}
	stamp := func(wall int64) hlc.Timestamp { return hlc.Timestamp{WallNs: wall} }
	write := func(owner StorageRowWriter[string, string], reject error) error {
		return db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
			if err := owner.StoreRows(ctx, rows, snap, w, gen, StorageKeys[string]{Edges: []EdgeKey[string]{key}}); err != nil {
				return err
			}
			return reject
		})
	}
	stage, err := c.TryStoredEdgeAppend(ctx, []EdgeItem[string]{x}, stamp(1), nil)
	if err != nil || stage == nil {
		t.Fatalf("creator stage = %v/%v", stage, err)
	}
	defer stage.Abort()
	rejected := errors.New("definite rejection")
	if err := write(stage, rejected); !errors.Is(err, rejected) {
		t.Fatal(err)
	}
	if err := stage.RetainStoredEdgeAppend(true); err != nil {
		t.Fatal(err)
	}
	xOwner := stage.StoredEdgeAddOwner()
	stage.Commit()
	if xOwner == nil || !xOwner.RequiresIsolatedStorage() {
		t.Fatal("new header owner cannot repair independently")
	}
	before := c.edges.bucket(key.Tail, key.Head).reader.(*pendingStoredEdgeReader[string, string])
	if !before.created || !before.sharedHeader {
		t.Fatal("new Edge did not retain its absent header")
	}

	stage, err = c.TryStoredEdgeBatchAppendOverPending(ctx, []EdgeItem[string]{y}, stamp(2))
	if err != nil || stage == nil {
		t.Fatalf("peer stage = %v/%v", stage, err)
	}
	defer stage.Abort()
	if err := write(stage, nil); err != nil {
		t.Fatal(err)
	}
	stage.StoredEdgeAddOwner().StoragePublished()
	stage.Commit()

	remaining := c.edges.bucket(key.Tail, key.Head).reader.(*pendingStoredEdgeReader[string, string])
	if remaining.created || !remaining.sharedHeader || len(remaining.sources) != 1 || remaining.sources[0].ID.ContribID != x.ContribID {
		t.Fatalf("peer ACK consumed the original Source or retained its absent state: %+v", remaining)
	}
	check := func(view *graphstore.ReadView) error {
		header, found, err := rows.GetEdge(view.Snapshot, view.Generation, key)
		if err != nil || !found || header != (graphstore.Edge{}) {
			t.Fatalf("committed shared header = %+v/%t/%v", header, found, err)
		}
		if _, present, err := rows.GetSource(view.Snapshot, view.Generation, key, graphstore.SourceID{ContribID: x.ContribID}); err != nil || present {
			t.Fatalf("peer ACK published original Source: %t/%v", present, err)
		}
		return nil
	}
	if err := db.WithReadView(check); err != nil {
		t.Fatal(err)
	}
	if err := rows.VerifyNoEdgeRows(ctx, old.Snapshot, old.Generation, key); err != nil {
		t.Fatalf("old pin unexpectedly contains the shared header: %v", err)
	}
	if err := write(xOwner, nil); err != nil {
		t.Fatal(err)
	}
	xOwner.StoragePublished()
	bucket := c.edges.bucket(key.Tail, key.Head)
	if !bucket.cold || bucket.reader != nil || len(bucket.changes) != 0 {
		t.Fatal("final ACK retained a per-Edge reader")
	}
	if got, _, live := bucket.snapshotAt(now, c.edges.edgeReader(key.Tail, key.Head).load); !live || got != 5 {
		t.Fatalf("final live weight = %g/%t, want 5", got, live)
	}
}

func TestStoredEdgeAddOwnerRepairsExpiredSourcesIndependently(t *testing.T) {
	for _, peerFirst := range []bool{false, true} {
		name := "original first"
		if peerFirst {
			name = "pruning owner first"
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
			pruneAt, originalExpires := now.Add(time.Second), now.Add(2*time.Second)
			key := graphstore.EdgeKey[string]{Tail: "tail", Head: "head"}
			stamp := func(wall int64) hlc.Timestamp { return hlc.Timestamp{WallNs: wall} }
			header := graphstore.Edge{HLC: stamp(1)}
			base := graphstore.Source{Weight: 2, HLC: stamp(1)}
			oldID := graphstore.SourceID{ContribID: ContribID{3}}
			renewedID := graphstore.SourceID{ContribID: ContribID{4}}
			survivorID := graphstore.SourceID{ContribID: ContribID{5}}
			originalID := graphstore.SourceID{ContribID: ContribID{2}}
			old := graphstore.Source{Weight: 3, HLC: stamp(3), Expiration: pruneAt}
			renewed := graphstore.Source{Weight: 5, HLC: stamp(4), Expiration: pruneAt}
			survivor := graphstore.Source{Weight: 11, HLC: stamp(5)}
			original := graphstore.Source{Weight: 7, HLC: stamp(2), Expiration: originalExpires}
			next := graphstore.Source{Weight: 13, HLC: renewed.HLC}
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				return errors.Join(
					putTestResetEdge(rows, w, gen, key, header, base),
					rows.ReplaceSource(w, gen, key, oldID, nil, &old),
					rows.ReplaceSource(w, gen, key, renewedID, nil, &renewed),
					rows.ReplaceSource(w, gen, key, survivorID, nil, &survivor),
					rows.PutVertex(w, gen, key.Tail, graphstore.Vertex[string]{}),
					rows.PutVertex(w, gen, key.Head, graphstore.Vertex[string]{}),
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
			c.applicationClock = func() time.Time { return now }
			if err := c.RestoreStorage(ctx, rows, oldCut); err != nil {
				t.Fatal(err)
			}
			rejection := errors.New("definite WAL rejection")
			write := func(owner StorageRowWriter[string, string], reject error) error {
				return db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
					keys := StorageKeys[string]{Edges: []EdgeKey[string]{key}}
					if err := owner.StoreRows(ctx, rows, snap, w, gen, keys); err != nil {
						return err
					}
					return reject
				})
			}
			retain := func(stage *EdgeAddTransaction[string, string], want EdgeAddOutcomes) *StoredEdgeAddOwner[string, string] {
				t.Helper()
				defer stage.Abort()
				if got := stage.Result(); !slices.Equal(got, want) {
					t.Fatalf("Add outcomes %+v, want %+v", got, want)
				}
				if err := write(stage, rejection); !errors.Is(err, rejection) {
					t.Fatal(err)
				}
				if err := stage.RetainStoredEdgeAppend(true); err != nil {
					t.Fatal(err)
				}
				owner := stage.StoredEdgeAddOwner()
				stage.Commit()
				if owner == nil {
					t.Fatal("no retained Add owner")
				}
				return owner
			}
			item := func(id graphstore.SourceID, row graphstore.Source) EdgeItem[string] {
				return EdgeItem[string]{Tail: key.Tail, Head: key.Head, ContribID: id.ContribID, Weight: row.Weight, Expiration: row.Expiration}
			}
			x := item(originalID, original)
			stage, err := c.TryStoredEdgeAppend(ctx, []EdgeItem[string]{x}, stamp(2), nil)
			if err != nil || stage == nil {
				t.Fatalf("original Add stage = %v/%v", stage, err)
			}
			xOwner := retain(stage, EdgeAddOutcomes{{Accepted: true, Effective: 28}})

			now = pruneAt
			if rejected, err := c.TryStoredEdgeBatchAppendOverPending(ctx, []EdgeItem[string]{x}, next.HLC); err != nil || rejected != nil {
				t.Fatalf("prune-only duplicate should decline: %v/%v", rejected, err)
			}
			y := item(renewedID, next)
			stage, err = c.TryStoredEdgeBatchAppendOverPending(ctx, []EdgeItem[string]{x, y}, next.HLC)
			if err != nil || stage == nil {
				t.Fatalf("renewal and expiry stage = %v/%v", stage, err)
			}
			yOwner := retain(stage, EdgeAddOutcomes{{Effective: 20}, {Accepted: true, Effective: 33}})
			if !xOwner.RequiresIsolatedStorage() || !yOwner.RequiresIsolatedStorage() {
				t.Fatal("overlapping prune did not arm both WAL owners")
			}
			if another, err := c.TryStoredEdgeBatchAppendOverPending(ctx, []EdgeItem[string]{item(oldID, next)}, stamp(7)); err != nil || another != nil {
				t.Fatalf("second outstanding prune did not decline: %v/%v", another, err)
			}
			now = originalExpires
			checkVisible := func() {
				t.Helper()
				bucket := c.edges.bucket(key.Tail, key.Head)
				if got, _, live := bucket.snapshotAt(now, c.edges.edgeReader(key.Tail, key.Head).load); !live || got != 26 || !bucket.cold || len(bucket.values) != 0 {
					t.Fatalf("post-expiry projection = %g/%t, cold=%t, resident=%d", got, live, bucket.cold, len(bucket.values))
				}
			}
			checkVisible()
			checkCut := func(view *graphstore.ReadView, wantX, wantY bool) {
				t.Helper()
				want := map[graphstore.SourceID]graphstore.Source{{}: base, survivorID: survivor}
				if wantX {
					want[originalID] = original
				}
				if wantY {
					want[renewedID] = next
				} else {
					want[oldID], want[renewedID] = old, renewed
				}
				if err := rows.VisitOrderedEdgeSources(ctx, view, key, header, func(id graphstore.SourceID, got graphstore.Source) error {
					row, found := want[id]
					if !found || !row.Equal(got) {
						t.Fatalf("ordered Source %+v = %+v, want %+v/%t", id, got, row, found)
					}
					delete(want, id)
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				if len(want) != 0 {
					t.Fatalf("missing ordered Sources %+v", want)
				}
				if headerAfter, present, err := rows.GetEdge(view.Snapshot, view.Generation, key); err != nil || !present || headerAfter != header {
					t.Fatalf("pruning changed Edge header: %+v/%t/%v", headerAfter, present, err)
				}
			}
			checkCommitted := func(wantX, wantY bool) {
				t.Helper()
				if err := db.WithReadView(func(view *graphstore.ReadView) error { checkCut(view, wantX, wantY); return nil }); err != nil {
					t.Fatal(err)
				}
			}
			checkCommitted(false, false)

			conflict := old
			conflict.Weight++
			editConflict := func(before, after graphstore.Source) {
				t.Helper()
				if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, writer graphstore.Writer) error {
					return rows.ReplaceSource(writer, gen, key, oldID, &before, &after)
				}); err != nil {
					t.Fatal(err)
				}
			}
			editConflict(old, conflict)
			if err := write(yOwner, nil); !errors.Is(err, graphstore.ErrInvalidRow) {
				t.Fatalf("changed but still expired Source admitted: %v", err)
			}
			editConflict(conflict, old)
			checkCommitted(false, false)

			first, second := xOwner, yOwner
			if peerFirst {
				first, second = second, first
			}
			if err := write(first, nil); err != nil {
				t.Fatal(err)
			}
			first.StoragePublished()
			checkCommitted(!peerFirst, peerFirst)
			checkVisible()
			if err := write(second, nil); err != nil {
				t.Fatal(err)
			}
			second.StoragePublished()
			checkCommitted(true, true)
			checkCut(oldCut, false, false)
			checkVisible()
		})
	}
}

func TestStoredEdgeAddOwnerChecksCertifiedImplicitEndpointD4(t *testing.T) {
	ctx := t.Context()
	node := hlc.NodeID{1}
	db, err := graphstore.Open(ctx, t.TempDir(), node)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	key := graphstore.EdgeKey[string]{Tail: "implicit", Head: "existing"}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return errors.Join(rows.PutVertex(w, gen, key.Head, graphstore.Vertex[string]{}), rows.MarkSourceOrder(w, gen))
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureVertexTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(100, 0).UTC()
	c := NewGraphCacheWithStaging[string, string](time.Hour)
	c.applicationClock = func() time.Time { return now }
	if err := db.WithReadView(func(view *graphstore.ReadView) error { return c.RestoreStorageForServing(ctx, rows, view) }); err != nil {
		t.Fatal(err)
	}
	if err := c.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	stamp := hlc.Timestamp{WallNs: 1, NodeID: node}
	item := EdgeItem[string]{Tail: key.Tail, Head: key.Head, ContribID: ContribID{1}, Weight: 2, Expiration: now.Add(time.Hour)}
	stage, err := c.TryStoredEdgeAppend(ctx, []EdgeItem[string]{item}, stamp, nil)
	if err != nil || stage == nil {
		t.Fatalf("Add stage = %v/%v", stage, err)
	}
	defer stage.Abort()
	keys := StorageKeys[string]{Edges: []EdgeKey[string]{key}}
	rejected := errors.New("definite first WAL rejection")
	if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
		if err := stage.StoreRows(ctx, rows, snap, w, gen, keys); err != nil {
			return err
		}
		return rejected
	}); !errors.Is(err, rejected) {
		t.Fatal(err)
	}
	if err := stage.RetainStoredEdgeAppend(true); err != nil {
		t.Fatal(err)
	}
	owner := stage.StoredEdgeAddOwner()
	if owner == nil || len(owner.endpoints) != 1 || owner.endpoints[key.Tail].IsZero() {
		t.Fatalf("rejected Add did not retain original implicit endpoint: %+v", owner)
	}
	stage.Commit()
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Close() }()
	publish := func() error {
		return db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
			return owner.StoreRows(ctx, rows, snap, w, gen, keys)
		})
	}
	// Applied-owned pending effects still override the settled physical cut.
	c.vertexTombstoneEdits = map[string]tombstoneEntry{key.Tail: {ts: stamp, expiration: now.Add(time.Hour)}}
	if err := publish(); !errors.Is(err, errStoredEdgeAddNeedsOwner) {
		t.Fatalf("pending D4 publication = %v", err)
	}
	c.vertexTombstoneEdits = nil
	floorKey := graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: key.Tail}
	floor := graphstore.Floor{HLC: stamp, Expiration: now.Add(-time.Second)}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return rows.PutFloor(w, gen, floorKey, floor)
	}); err != nil {
		t.Fatal(err)
	}
	if c.vertexTombstoneDeadlines.Len() != 0 {
		t.Fatal("fixture unexpectedly populated the applied mirror")
	}
	if err := publish(); !errors.Is(err, errStoredEdgeAddNeedsOwner) {
		t.Fatalf("publication with elapsed but physically retained D4 = %v", err)
	}
	checkAbsent := func(view *graphstore.ReadView) error {
		if _, found, err := rows.GetVertex(view.Snapshot, view.Generation, key.Tail); err != nil || found {
			t.Fatalf("unpublished implicit endpoint = %t/%v", found, err)
		}
		if _, found, err := rows.GetEdge(view.Snapshot, view.Generation, key); err != nil || found {
			t.Fatalf("unpublished Edge = %t/%v", found, err)
		}
		return nil
	}
	if err := db.WithReadView(checkAbsent); err != nil {
		t.Fatal(err)
	}
	if present, err := c.hasAppliedVertexTombstoneOnCutLocked(ctx, old, key.Tail); err != nil || present {
		t.Fatalf("old cut acquired the new D4: %t/%v", present, err)
	}
	if err := rows.ReclaimExpired(ctx, db, now); err != nil {
		t.Fatal(err)
	}
	if err := publish(); err != nil {
		t.Fatalf("original Add could not repair after D4 reclamation: %v", err)
	}
	owner.StoragePublished()
	if err := checkAbsent(old); err != nil {
		t.Fatal(err)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		if got, found, err := rows.GetVertex(view.Snapshot, view.Generation, key.Tail); err != nil || !found || !got.Expiration.Equal(owner.endpoints[key.Tail]) {
			t.Fatalf("published implicit endpoint = %+v/%t/%v", got, found, err)
		}
		if source, found, err := rows.GetSource(view.Snapshot, view.Generation, key, graphstore.SourceID{ContribID: item.ContribID}); err != nil || !found || source.Weight != item.Weight || source.HLC != stamp {
			t.Fatalf("published Source = %+v/%t/%v", source, found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestCleanGraphOnlyAddRetainsExpiredSourceRetirement(t *testing.T) {
	for _, protected := range []bool{false, true} {
		name := "stable implicit endpoints"
		if protected {
			name = "protected endpoints"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			pruneAt := time.Now().Add(time.Hour)
			now := pruneAt
			stamp := func(n int64) hlc.Timestamp { return hlc.Timestamp{WallNs: n} }
			id := func(n byte) graphstore.SourceID { return graphstore.SourceID{ContribID: ContribID{n}} }
			old, renewed, survivor := id(1), id(2), id(3)
			removed := graphstore.Source{HLC: stamp(2), Weight: 9, Expiration: pruneAt}
			replaced := graphstore.Source{HLC: stamp(3), Weight: 5, Expiration: pruneAt}
			kept := graphstore.Source{HLC: stamp(4), Weight: -(1 << 24), Expiration: pruneAt.Add(time.Minute)}
			c, db, rows := newStoredEdgeReadTestGraph(t, time.Time{}, func(rows *graphstore.Rows[string, string],
				gen uint64, w graphstore.Writer, key graphstore.EdgeKey[string],
			) error {
				return errors.Join(rows.ReplaceSource(w, gen, key, old, nil, &removed),
					rows.ReplaceSource(w, gen, key, renewed, nil, &replaced),
					rows.ReplaceSource(w, gen, key, survivor, nil, &kept))
			})
			c.applicationClock = func() time.Time { return now }
			if err := errors.Join(c.CertifyStorageVertexTombstones(ctx), c.CertifyStorageEdgeTombstones(ctx)); err != nil {
				t.Fatal(err)
			}
			key := EdgeKey[string]{Tail: "a", Head: "b"}
			before, err := db.Read()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = before.Close() }()
			prepareTestUnprojectedEdges(t, c, before, key)
			item := func(identity graphstore.SourceID, weight float32) EdgeItem[string] {
				return EdgeItem[string]{Tail: key.Tail, Head: key.Head, ContribID: identity.ContribID, Weight: weight,
					Expiration: pruneAt.Add(time.Minute), NoEndpointCreation: protected}
			}
			input := []EdgeItem[string]{item(id(4), 2), item(id(4), 19), item(renewed, 3)}
			want := []EdgeAddOutcome{{Accepted: true, Effective: 2}, {Effective: 2}, {Accepted: true, Effective: 5}}
			write := func(writer StorageRowWriter[string, string], refuse error) error {
				return db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
					if err := writer.StoreRows(ctx, rows, snap, w, gen, StorageKeys[string]{Edges: []EdgeKey[string]{key}}); err != nil {
						return err
					}
					return refuse
				})
			}
			refused := errors.New("definite first Add refusal")
			keyOnDisk := graphstore.EdgeKey[string](key)
			header := graphstore.Edge{HLC: stamp(1)}
			drifted, err := c.TryStoredEdgeAppend(ctx, input, stamp(5), nil)
			if err != nil || drifted == nil {
				t.Fatalf("clean stage for cut drift = %v/%v", drifted, err)
			}
			func() {
				defer drifted.Abort()
				if err := write(drifted, refused); !errors.Is(err, refused) {
					t.Fatal(err)
				}
				if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
					return rows.PutEdge(w, gen, keyOnDisk, header)
				}); err != nil {
					t.Fatal(err)
				}
				if retained, err := drifted.RetainGraphOnlyStoredEdgeAppend(); retained || err != nil {
					t.Fatalf("different revision did not leave the stage abortable: %t/%v", retained, err)
				}
			}()
			stage, err := c.TryStoredEdgeAppend(ctx, input, stamp(5), nil)
			if err != nil || stage == nil {
				t.Fatalf("clean selected stage = %v/%v", stage, err)
			}
			defer stage.Abort()
			if got := stage.Result(); !slices.Equal(got, want) || len(stage.stage.vertex.keys) != 0 {
				t.Fatalf("clean ordered outcomes or Vertex scope = %v/%v", got, stage.stage.vertex.keys)
			}
			if err := write(stage, refused); !errors.Is(err, refused) {
				t.Fatal(err)
			}
			if retained, err := stage.RetainGraphOnlyStoredEdgeAppend(); err != nil || !retained {
				t.Fatalf("definitely rejected renewal did not retain its exact expiry owner: %t/%v", retained, err)
			}
			owner := stage.StoredEdgeAddOwner()
			stage.Commit()
			bucket := c.edges.bucket(key.Tail, key.Head)
			pending := bucket.reader.(*pendingStoredEdgeReader[string, string])
			if !owner.RequiresIsolatedStorage() || pending.expiryOwner != owner.token || len(bucket.changes) != 2 || len(bucket.values) != 0 {
				t.Fatal("expiry repair did not retain a bounded exact overlay")
			}
			changed := removed
			changed.Weight++
			edit := func(prior, next graphstore.Source) {
				t.Helper()
				if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
					return rows.ReplaceSource(w, gen, keyOnDisk, old, &prior, &next)
				}); err != nil {
					t.Fatal(err)
				}
			}
			now = input[0].Expiration
			edit(removed, changed)
			if err := write(owner, nil); !errors.Is(err, graphstore.ErrInvalidRow) {
				t.Fatalf("changed expired bytes did not invalidate the repair: %v", err)
			}
			edit(changed, removed)
			if err := write(owner, nil); err != nil {
				t.Fatal(err)
			}
			if err := owner.StorageRepairPublished(); err != nil {
				t.Fatal(err)
			}
			if c.edges.bucket(key.Tail, key.Head) != nil || c.storage.unprojectedEdgeCount != 1 {
				t.Fatal("repair did not transfer the selected header back to durable custody")
			}
			if got, present, err := rows.GetSource(before.Snapshot, before.Generation, keyOnDisk, renewed); err != nil || !present || !got.Equal(replaced) {
				t.Fatalf("old pin lost the prior renewal bytes: %v/%t/%v", got, present, err)
			}
			if err := db.WithReadView(func(view *graphstore.ReadView) error {
				if _, present, err := rows.GetSource(view.Snapshot, view.Generation, keyOnDisk, old); err != nil || present {
					t.Fatalf("owned expired row was not retired: %t/%v", present, err)
				}
				for identity, value := range map[graphstore.SourceID]graphstore.Source{
					survivor: kept,
					renewed:  {HLC: stamp(5), Weight: 3, Expiration: input[0].Expiration},
					id(4):    {HLC: stamp(5), Weight: 2, Expiration: input[0].Expiration},
				} {
					if got, present, err := rows.GetSource(view.Snapshot, view.Generation, keyOnDisk, identity); err != nil || !present || !got.Equal(value) {
						t.Fatalf("selected Source %v = %v/%t/%v, want %v", identity, got, present, err, value)
					}
				}
				var ordered []graphstore.SourceID
				if err := rows.VisitOrderedEdgeSources(ctx, view, keyOnDisk, header, func(identity graphstore.SourceID, _ graphstore.Source) error {
					ordered = append(ordered, identity)
					return nil
				}); err != nil {
					return err
				}
				if !slices.Equal(ordered, []graphstore.SourceID{{}, survivor, renewed, id(4)}) {
					t.Fatalf("renewal changed canonical Source order: %v", ordered)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}
