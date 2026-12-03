package graphcache

import (
	"errors"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestPrivateStartupEdgeFloorCensusAndExpiryBeforeHydration(t *testing.T) {
	for _, drift := range []bool{false, true} {
		name := "exact recovery"
		if drift {
			name = "same-count durable drift"
		}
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
			at := time.Unix(100, 0).UTC()
			later := at.Add(time.Hour)
			stamp := func(n int64) hlc.Timestamp { return hlc.Timestamp{WallNs: n} }
			key := func(head string) graphstore.EdgeKey[string] {
				return graphstore.EdgeKey[string]{Tail: "tail", Head: head}
			}
			floor := func(kind graphstore.FloorKind, head string) graphstore.FloorKey[string] {
				return graphstore.FloorKey[string]{Kind: kind, Tail: "tail", Head: head}
			}
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				return errors.Join(
					putTestResetEdge(rows, w, gen, key("retire"), graphstore.Edge{HLC: stamp(5)}, graphstore.Source{HLC: stamp(5), Weight: 1, Expiration: at}),
					putTestResetEdge(rows, w, gen, key("live"), graphstore.Edge{HLC: stamp(4)}, graphstore.Source{HLC: stamp(4), Weight: 1}),
					putTestResetEdge(rows, w, gen, key("zero"), graphstore.Edge{}, graphstore.Source{Weight: 1}),
					putTestResetEdge(rows, w, gen, key("zero retired"), graphstore.Edge{}, graphstore.Source{Weight: 1, Expiration: at}),
					rows.PutFloor(w, gen, floor(graphstore.EdgeBarrier, "retire"), graphstore.Floor{HLC: stamp(2)}),
					rows.PutFloor(w, gen, floor(graphstore.EdgeBarrier, "barrier only"), graphstore.Floor{HLC: stamp(2)}),
					rows.PutFloor(w, gen, floor(graphstore.EdgeTombstone, "retire"), graphstore.Floor{HLC: stamp(1), Expiration: later}),
					rows.PutFloor(w, gen, floor(graphstore.EdgeTombstone, "elapsed only"), graphstore.Floor{HLC: stamp(3), Expiration: at}),
					rows.MarkSourceOrder(w, gen),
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
			graph.applicationClock = func() time.Time { return at }
			if err := graph.RestoreStorageForServing(ctx, rows, old); err != nil {
				t.Fatal(err)
			}
			if graph.storage.startupEdgeFloors == nil || graph.edgeCausalBarriers != nil || graph.edgeTombstoneDeadlines.Len() != 0 ||
				!graph.storage.recoveryExpired {
				t.Fatal("private validation hydrated settled Edge floors or lost startup expiry")
			}
			wantedBytes := edgeTombstoneEstimatedBytes(key("retire"))
			for _, head := range []string{"live", "retire", "barrier only"} {
				wantedBytes += causalEdgeEstimatedBytes(key(head))
			}
			stats := graph.CausalMetadataStats()
			if stats.EdgeEntries != 3 || stats.EdgeEstimatedBytes != wantedBytes || !stats.OldestEdgeRetentionDeadline.Equal(later) {
				t.Fatalf("normalized startup census = %+v", stats)
			}
			if err := graph.CertifyStorageEdgeTombstones(ctx); !errors.Is(err, graphstore.ErrGenerationChanged) {
				t.Fatalf("uncompleted startup certification = %v", err)
			}
			if drift {
				if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
					return rows.PutFloor(w, gen, floor(graphstore.EdgeBarrier, "barrier only"), graphstore.Floor{HLC: stamp(6)})
				}); err != nil {
					t.Fatal(err)
				}
				if err := graph.CompleteStorageRecovery(ctx); !errors.Is(err, graphstore.ErrInvalidRow) || graph.StorageError() == nil ||
					graph.edgeCausalBarriers != nil || graph.edgeTombstoneDeadlines.Len() != 0 {
					t.Fatalf("drifted private recovery reached handoff: %v", err)
				}
				return
			}
			if err := graph.CompleteStorageRecovery(ctx); err != nil {
				t.Fatal(err)
			}
			if graph.storage.startupEdgeFloors != nil || graph.edgeCausalBarriers[key("retire")] != stamp(5) || graph.edgeTombstoneDeadlines.Len() != 1 {
				t.Fatal("completed startup did not install the normalized compatibility rows")
			}
			if err := graph.CertifyStorageEdgeTombstones(ctx); err != nil {
				t.Fatal(err)
			}
			if got := graph.CausalMetadataStats(); got != stats {
				t.Fatalf("handoff changed private Edge accounting: %+v, want %+v", got, stats)
			}
			if got, err := old.EdgeFloorCensus(ctx); err != nil || got != (graphstore.EdgeFloorCensus{Barriers: 2, Tombstones: 2, OldestDeadline: at}) {
				t.Fatalf("old pin changed across startup expiry: %+v/%v", got, err)
			}
			if got, err := rows.ReadEdgeCausalFloors(ctx, old.Rows(), key("retire")); err != nil || got.Barrier != stamp(2) {
				t.Fatalf("old pin lost the original D3: %+v/%v", got, err)
			}
		})
	}
}
