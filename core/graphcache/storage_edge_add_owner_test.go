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

func TestStoredEdgeAddOwnersPublishOnlyTheirSource(t *testing.T) {
	for _, tc := range []struct {
		name       string
		rejectPeer bool
		peerFirst  bool
		warm       bool
		batch      bool
	}{
		{name: "peer commits while original remains pending"},
		{name: "both reject then peer repairs first", rejectPeer: true, peerFirst: true},
		{name: "both reject then original repairs first after hydration", rejectPeer: true, warm: true},
		{name: "both row groups reject then peer repairs first", rejectPeer: true, peerFirst: true, batch: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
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
			defer old.Close()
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
			wantFold := peerOutcomes[len(peerOutcomes)-1].Effective
			ownerStage, err := c.TryStoredEdgeAppend(ctx, original, stamp(2), nil)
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
			if err := ownerStage.RetainStoredEdgeAppend(); err != nil {
				t.Fatal(err)
			}
			owner := ownerStage.StoredEdgeAddOwner()
			if owner == nil || owner.RequiresIsolatedStorage() || len(owner.rows) != len(original) {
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
			if duplicate, err := c.TryStoredEdgeBatchAppendOverPending(ctx, []EdgeItem[string]{x}, stamp(3)); err != nil || duplicate != nil {
				t.Fatalf("duplicate stage = %v/%v", duplicate, err)
			}
			expired := y
			expired.Expiration = now
			if stage, err := c.TryStoredEdgeBatchAppendOverPending(ctx, []EdgeItem[string]{expired}, stamp(3)); err != nil || stage != nil {
				t.Fatalf("expired stage = %v/%v", stage, err)
			}
			peerStage, err := c.TryStoredEdgeBatchAppendOverPending(ctx, incoming, stamp(3))
			if err != nil || peerStage == nil {
				t.Fatalf("overlap stage = %v/%v", peerStage, err)
			}
			defer peerStage.Abort()
			peer := peerStage.StoredEdgeAddOwner()
			if !peerStage.OverlapsStoredEdgeAddOwner() || peer == nil ||
				len(peer.rows) != len(incoming) || !slices.Equal(peerStage.Result(), peerOutcomes) {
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
				if err := peerStage.RetainStoredEdgeAppend(); err != nil {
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
					ok := bucket.editLocked(now)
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
				if got, _, live := bucket.snapshotAt(now); !live || got != wantFold {
					t.Fatalf("first repair changed the applied fold: %g/%t", got, live)
				}
				if err := write(second, nil); err != nil {
					t.Fatal(err)
				}
				second.StoragePublished()
			}
			checkActive(true, true)
			checkRows(old, false, false)
			bucket := c.edges.bucket(key.Tail, key.Head)
			if got, _, live := bucket.snapshotAt(now); !live || got != wantFold || !bucket.cold || len(bucket.changes) != 0 {
				t.Fatalf("repaired projected bucket = %g/%t, cold=%t, edits=%d", got, live, bucket.cold, len(bucket.changes))
			}
		})
	}
}
