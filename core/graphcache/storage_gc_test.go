package graphcache

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/storage/scratch"
	"github.com/anaregdesign/tarp"
)

// Existing storage GC tests exercise the effects and observations of one
// complete sweep. Drive the production turns directly with no clock waits.
func (c *GraphCache[S, T]) reclaimOnlineStorage(ctx context.Context, maintenance func(func() error) error, now time.Time) (int, int, int, error) {
	return c.reclaimOnlineStorageWithOwner(ctx, storageMaintenance{run: maintenance}, now)
}

func (c *GraphCache[S, T]) reclaimOnlineStorageWithOwner(ctx context.Context, maintenance storageMaintenance, now time.Time) (int, int, int, error) {
	for {
		result, err := c.reclaimOnlineStorageTurn(ctx, maintenance, now, onlineExpiryTurnPages)
		if err != nil || !result.more {
			return result.vertices, result.edges, result.dangling, err
		}
	}
}

func TestStorageExpirySurvivesClockRollback(t *testing.T) {
	for _, online := range []bool{false, true} {
		name := "Standalone"
		if online {
			name = "Online"
		}
		t.Run(name, func(t *testing.T) { testStorageExpirySurvivesClockRollback(t, online) })
	}
}

func TestOnlineExpiryReachesSourcesAndFloorsBeforeVertexScanCompletes(t *testing.T) {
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
	now := time.Unix(7000, 0).UTC()
	due := now.Add(time.Minute)
	stamp, older := hlc.Timestamp{WallNs: 5}, hlc.Timestamp{WallNs: 3}
	edge := graphstore.EdgeKey[string]{Tail: "tail", Head: "head"}
	liveEdge := graphstore.EdgeKey[string]{Tail: "z-live", Head: edge.Head}
	lastEdge := graphstore.EdgeKey[string]{Tail: "zz-last-edge", Head: edge.Head}
	floors := []graphstore.FloorKey[string]{
		{Kind: graphstore.VertexTombstone, Key: "zz-last"},
		{Kind: graphstore.EdgeTombstone, Tail: edge.Tail, Head: edge.Head},
		{Kind: graphstore.ContributionTombstone, Tail: edge.Tail, Head: edge.Head, ContribID: ContribID{1}},
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		for i := range 800 {
			if err := rows.PutVertex(w, gen, fmt.Sprintf("vertex-%03d", i), graphstore.Vertex[string]{}); err != nil {
				return err
			}
		}
		for _, key := range []string{"a-first", "zz-last"} {
			if err := rows.PutVertex(w, gen, key, graphstore.Vertex[string]{Expiration: due, HLC: stamp}); err != nil {
				return err
			}
		}
		for _, key := range floors {
			if err := rows.PutFloor(w, gen, key, graphstore.Floor{Expiration: due, HLC: older}); err != nil {
				return err
			}
		}
		if err := rows.PutEdge(w, gen, liveEdge, graphstore.Edge{}); err != nil {
			return err
		}
		for i := 1; i <= 130; i++ {
			id := graphstore.SourceID{ContribID: ContribID{byte(i)}}
			if err := rows.ReplaceSource(w, gen, liveEdge, id, nil, &graphstore.Source{HLC: stamp, Weight: 1}); err != nil {
				return err
			}
		}
		source := graphstore.Source{Expiration: due, HLC: stamp, Weight: 1}
		return errors.Join(
			rows.PutVertex(w, gen, edge.Tail, graphstore.Vertex[string]{}),
			rows.PutVertex(w, gen, edge.Head, graphstore.Vertex[string]{}),
			rows.PutVertex(w, gen, liveEdge.Tail, graphstore.Vertex[string]{}),
			rows.PutVertex(w, gen, lastEdge.Tail, graphstore.Vertex[string]{}),
			putTestResetEdge(rows, w, gen, edge, graphstore.Edge{HLC: stamp}, source),
			putTestResetEdge(rows, w, gen, lastEdge, graphstore.Edge{HLC: stamp}, source),
			rows.MarkSourceOrder(w, gen),
		)
	}); err != nil {
		t.Fatal(err)
	}
	graph := NewGraphCacheWithStaging[string, string](time.Hour)
	graph.applicationClock = func() time.Time { return now }
	if err := graph.EnableDurableContributionTombstoneRecovery(); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		return graph.restoreConnectedStorage(ctx, rows, view, 0)
	}); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(graph.CompleteStorageRecovery(ctx), graph.CertifyStorageVertexTombstones(ctx),
		graph.CertifyStorageEdgeTombstones(ctx), graph.CertifyStorageContributionTombstones(ctx)); err != nil {
		t.Fatal(err)
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	check := func(view *graphstore.ReadView, first, last, header, source bool, floorCount int) {
		t.Helper()
		snap, gen := view.Snapshot, view.Generation
		_, haveFirst, firstErr := rows.GetVertexMetadata(snap, gen, "a-first")
		_, haveLast, lastErr := rows.GetVertexMetadata(snap, gen, "zz-last")
		_, haveHeader, headerErr := rows.GetEdge(snap, gen, edge)
		_, haveSource, sourceErr := rows.GetSource(snap, gen, edge, graphstore.SourceID{})
		if err := errors.Join(firstErr, lastErr, headerErr, sourceErr); err != nil ||
			haveFirst != first || haveLast != last || haveHeader != header || haveSource != source {
			t.Fatalf("selected vertices/header/source = %t/%t/%t/%t, want %t/%t/%t/%t: %v",
				haveFirst, haveLast, haveHeader, haveSource, first, last, header, source, err)
		}
		count := 0
		for _, key := range floors {
			if floor, found, err := rows.GetFloor(snap, gen, key); err != nil {
				t.Fatal(err)
			} else if found {
				if !floor.Expiration.Equal(due) || floor.HLC != older {
					t.Fatalf("floor changed in place: %v", floor)
				}
				count++
			}
		}
		if count != floorCount {
			t.Fatalf("visible floors = %d, want %d", count, floorCount)
		}
	}
	selected := func(first, last, header, source bool, floors int) {
		t.Helper()
		if err := db.WithReadView(func(view *graphstore.ReadView) error {
			check(view, first, last, header, source, floors)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	now = due
	run := storageMaintenance{ownsSettledGraph: true, run: func(commit func() error) error { return commit() }}
	turn := func() {
		t.Helper()
		if result, err := graph.reclaimOnlineStorageTurn(ctx, run, now, 1); err != nil || !result.more {
			t.Fatalf("ongoing expiry turn = %+v/%v", result, err)
		}
	}
	turn()
	selected(false, true, true, true, 3)
	turn()
	selected(false, true, true, false, 3)
	revision := db.CommittedRevision()
	refused := errors.New("refuse the due floor's writer turn")
	reject := storageMaintenance{ownsSettledGraph: true, run: func(func() error) error { return refused }}
	if _, err := graph.reclaimOnlineStorageTurn(ctx, reject, now, 1); !errors.Is(err, refused) || db.CommittedRevision() != revision {
		t.Fatalf("refused floor turn published or lost its candidate: %v", err)
	}
	selected(false, true, true, false, 3)
	for remaining := 2; remaining >= 0; remaining-- {
		turn()
		selected(false, true, true, false, remaining)
	}
	vertices, edges, dangling, err := graph.reclaimOnlineStorageWithOwner(ctx, run, now)
	if err != nil || vertices != 2 || edges != 2 || dangling != 0 || graph.gcLastSweep.ExpiredContributions != 2 {
		t.Fatalf("completed expiry = %d/%d/%d/%v, stats %+v", vertices, edges, dangling, err, graph.gcLastSweep)
	}
	selected(false, false, false, false, 0)
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		if err := rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, lastEdge); err != nil {
			return err
		}
		count, err := rows.CountEdgeSourcesUpTo(ctx, view.Rows(), liveEdge, 131)
		if err != nil || count != 130 {
			t.Fatalf("live Sources after resuming = %d/%v", count, err)
		}
		key := graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: "zz-last"}
		if floor, found, err := rows.GetFloor(view.Snapshot, view.Generation, key); err != nil || !found || floor.HLC != stamp {
			t.Fatalf("expiry lost the Vertex clock after earlier D4 reclamation: %v/%t/%v", floor, found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	check(old, true, true, true, true, 3)
}

func TestOnlineStorageExpiryWatchResumesWithSafeCutoff(t *testing.T) {
	for _, scenario := range []struct {
		name                  string
		rollback, replaceBase bool
	}{
		{name: "Frozen cutoff"},
		{name: "Wall clock rollback", rollback: true},
		{name: "Generation change before structural work", replaceBase: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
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
			base := time.Unix(7000, 0).UTC()
			early, late := base.Add(time.Minute), base.Add(2*time.Minute)
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				for i := range 130 {
					row := graphstore.Vertex[string]{Value: "value"}
					switch i {
					case 0:
						row.Expiration = early
					case 129:
						row.Expiration = late
					}
					if err := rows.PutVertex(w, gen, fmt.Sprintf("%03d", i), row); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			now := base
			graph := NewGraphCacheWithStaging[string, string](0)
			graph.applicationClock = func() time.Time { return now }
			if err := db.WithReadView(func(view *graphstore.ReadView) error {
				return graph.RestoreStorage(ctx, rows, view)
			}); err != nil {
				t.Fatal(err)
			}
			if err := graph.CompleteStorageRecovery(ctx); err != nil {
				t.Fatal(err)
			}
			readPresent := func(key string) bool {
				t.Helper()
				var present bool
				if err := db.WithReadView(func(view *graphstore.ReadView) error {
					_, found, err := rows.GetVertex(view.Snapshot, view.Generation, key)
					present = found
					return err
				}); err != nil {
					t.Fatal(err)
				}
				return present
			}
			first, resumed := early, late
			if scenario.rollback {
				first, resumed = late, early
			}
			maintenance := func(commit func() error) error { return commit() }
			if turn, err := graph.reclaimOnlineStorageTurn(ctx, storageMaintenance{run: maintenance}, first, 1); err != nil || !turn.more {
				t.Fatalf("first turn = %+v, %v", turn, err)
			}
			if readPresent("000") || !readPresent("129") || graph.VertexCount() != 129 {
				t.Fatal("one page did not yield between the two deadlines")
			}
			if scenario.replaceBase {
				for !graph.storage.onlineExpiry.cursor.Done() {
					if turn, err := graph.reclaimOnlineStorageTurn(ctx, storageMaintenance{run: maintenance}, first, 1); err != nil || !turn.more {
						t.Fatalf("primary turn completed the structural phase: %+v, %v", turn, err)
					}
				}
				old := graph.storage.onlineExpiry.cursor.Generation()
				target, err := db.BeginGeneration()
				if err != nil {
					t.Fatal(err)
				}
				defer target.Abort()
				if err := graph.WriteStorageGeneration(ctx, rows, target); err != nil {
					t.Fatal(err)
				}
				if err := target.InheritVertexExpiryWatermark(ctx); err != nil {
					t.Fatal(err)
				}
				if err := target.Publish(ctx, nil); err != nil {
					t.Fatal(err)
				}
				graph.EquivalentStorageGenerationPublished()
				if turn, err := graph.reclaimOnlineStorageTurn(ctx, storageMaintenance{run: maintenance}, resumed, 1); err != nil || !turn.more {
					t.Fatalf("replaced base used a stale completed cursor: %+v, %v", turn, err)
				}
				if cursor := graph.storage.onlineExpiry.cursor; cursor.Generation() == old || cursor.Generation() != target.ID() || cursor.Done() {
					t.Fatalf("primary scan did not restart on generation %d: %+v", target.ID(), cursor)
				}
			}
			pause, stop := context.WithCancel(ctx)
			stop()
			if _, err := graph.reclaimOnlineStorageTurn(pause, storageMaintenance{run: maintenance}, resumed, 1); !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled turn = %v", err)
			}

			// A policy worker restart must continue promptly despite the long
			// regular interval. Only the completed sweep reports its effects.
			now = resumed
			watchCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			graph.SetStorageMaintenance(maintenance)
			var expired, ticks int
			graph.SetGCHooks(func(kind string, n int) {
				if kind == "vertex" {
					expired += n
				}
			}, func(time.Duration) {
				ticks++
				cancel()
			})
			graph.Watch(watchCtx, time.Hour)
			if expired != 1 || ticks != 1 || !readPresent("129") || graph.hasPendingOnlineExpiry() {
				t.Fatalf("resumed sweep: expired=%d ticks=%d", expired, ticks)
			}
			if vertices, _, _, err := graph.reclaimOnlineStorage(ctx, maintenance, late); err != nil || vertices != 1 || readPresent("129") {
				t.Fatalf("next sweep did not reclaim the late deadline: vertices=%d err=%v", vertices, err)
			}
		})
	}
}

func TestOnlineStorageExpiryCountsOmittedFiniteVertices(t *testing.T) {
	ctx, dir, node := t.Context(), t.TempDir(), hlc.NodeID{1}
	db, err := graphstore.Open(ctx, dir, node)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Unix(8420, 0).UTC()
	deadline, staleDeadline := start.Add(time.Minute), start.Add(2*time.Minute)
	old, newer := hlc.Timestamp{WallNs: 10}, hlc.Timestamp{WallNs: 20}
	barrier := func(key string) graphstore.FloorKey[string] {
		return graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: key}
	}
	seeds := map[string]graphstore.Vertex[string]{
		"startup":    {Value: "expired at recovery", Expiration: start, HLC: old},
		"clocked":    {Value: "keep newer existing floor", Expiration: deadline, HLC: old},
		"translated": {Value: "preserve this clock as a new floor", Expiration: deadline, HLC: old},
		"zero":       {Value: "no causal floor", Expiration: deadline},
		"renewed":    {Value: "original", Expiration: staleDeadline, HLC: old},
		"kept":       {Value: "untouched permanent"},
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		for key, row := range seeds {
			if err := rows.PutVertex(w, gen, key, row); err != nil {
				return err
			}
		}
		return rows.PutFloor(w, gen, barrier("clocked"), graphstore.Floor{HLC: newer})
	}); err != nil {
		t.Fatal(err)
	}
	now := start
	restore := func(db *graphstore.DB) *GraphCache[string, string] {
		t.Helper()
		graph := NewGraphCacheWithStaging[string, string](0)
		graph.applicationClock = func() time.Time { return now }
		if err := db.WithReadView(func(view *graphstore.ReadView) error {
			return graph.RestoreGraphOnlyStorageForServing(ctx, rows, view)
		}); err != nil {
			t.Fatal(err)
		}
		if err := graph.CompleteStorageRecovery(ctx); err != nil {
			t.Fatal(err)
		}
		return graph
	}
	graph := restore(db)
	if graph.VertexCount() != 5 || graph.vertices.Count() != 0 {
		t.Fatalf("startup expiry and finite omission: applied=%d resident=%d", graph.VertexCount(), graph.vertices.Count())
	}
	initial := graph.CausalMetadataStats()
	oldView, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = oldView.Close() })
	now = staleDeadline
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	apply := func(commit func() error) error { return commit() }
	if _, _, _, err := graph.reclaimOnlineStorage(canceled, apply, now); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled expiry = %v", err)
	}
	refused := errors.New("refuse before expiry selection")
	if _, _, _, err := graph.reclaimOnlineStorage(ctx, func(func() error) error { return refused }, now); !errors.Is(err, refused) {
		t.Fatalf("refused expiry = %v", err)
	}
	if graph.VertexCount() != 5 || graph.CausalMetadataStats() != initial || graph.StorageError() != nil {
		t.Fatal("expiry refusal changed the applied graph")
	}
	var renewed bool
	newDeadline := now.Add(time.Hour)
	renewOnce := func(commit func() error) error {
		if !renewed {
			renewed = true
			stage, err := graph.BeginVertexPutContext(ctx, []VertexItem[string, string]{
				{Key: "renewed", Value: "new payload", Expiration: newDeadline},
			}, newer, false, nil)
			if err != nil {
				return err
			}
			defer stage.Abort()
			scope := StorageKeys[string]{Vertices: []string{"renewed"}}
			if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
				return stage.StoreRows(ctx, rows, snap, w, gen, scope)
			}); err != nil {
				return err
			}
			stage.StorageVerticesPublished(scope)
			stage.Commit()
		}
		return commit()
	}
	if vertices, edges, dangling, err := graph.reclaimOnlineStorage(ctx, renewOnce, now); err != nil || vertices != 3 || edges != 0 || dangling != 0 {
		t.Fatalf("expiry after renewal = %d/%d/%d/%v", vertices, edges, dangling, err)
	}
	if graph.VertexCount() != 2 || graph.vertices.Count() != 0 || graph.CausalMetadataStats() != initial {
		t.Fatalf("expiry count/physical slots/causal usage = %d/%d/%+v", graph.VertexCount(), graph.vertices.Count(), graph.CausalMetadataStats())
	}
	if vertices, _, _, err := graph.reclaimOnlineStorage(ctx, apply, now); err != nil || vertices != 0 || graph.VertexCount() != 2 {
		t.Fatalf("repeat expiry = %d/%v, physical count %d", vertices, err, graph.VertexCount())
	}
	for _, key := range []string{"clocked", "translated", "zero", "renewed"} {
		if row, present, err := rows.GetVertex(oldView.Snapshot, oldView.Generation, key); err != nil || !present || row != seeds[key] {
			t.Fatalf("old pinned row %q = %+v/%t/%v", key, row, present, err)
		}
	}
	if err := errors.Join(oldView.Close(), db.Close()); err != nil {
		t.Fatal(err)
	}
	reopened, err := graphstore.OpenExisting(ctx, dir, node)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	now = start.Add(-time.Nanosecond)
	if graph := restore(reopened); graph.VertexCount() != 2 || graph.vertices.Count() != 0 || graph.CausalMetadataStats() != initial {
		t.Fatalf("reopened count/causal usage = %d/%+v", graph.VertexCount(), graph.CausalMetadataStats())
	}
	if err := reopened.WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
		watermark, err := graphstore.VertexExpiryWatermark(ctx, snap, gen)
		if err != nil || !watermark.Equal(deadline) {
			t.Fatalf("watermark = %v/%v, want last actually reclaimed deadline %v", watermark, err, deadline)
		}
		for key, want := range map[string]hlc.Timestamp{"startup": old, "clocked": newer, "translated": old, "zero": {}} {
			if _, present, err := rows.GetVertexMetadata(snap, gen, key); err != nil || present {
				t.Fatalf("reclaimed metadata %q = %t/%v", key, present, err)
			}
			if _, present, err := rows.GetVertex(snap, gen, key); err != nil || present {
				t.Fatalf("reclaimed primary %q = %t/%v", key, present, err)
			}
			floor, present, err := rows.GetFloor(snap, gen, barrier(key))
			if err != nil || present != (want != (hlc.Timestamp{})) || floor.HLC != want {
				t.Fatalf("D3 for %q = %+v/%t/%v", key, floor, present, err)
			}
		}
		row, present, err := rows.GetVertex(snap, gen, "renewed")
		if err != nil || !present || row.HLC != newer || row.Value != "new payload" || !row.Expiration.Equal(newDeadline) {
			t.Fatalf("renewed row = %+v/%t/%v", row, present, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestOnlineStorageExpiryReclaimsFiniteVertexConnectedByPendingAdd(t *testing.T) {
	for _, trial := range []struct {
		name, profile                     string
		retireContribution, corruptDegree bool
		writePoints                       bool
	}{
		{name: "settled incidence"},
		{name: "acknowledged Contribution retirement", retireContribution: true},
		{name: "certified GraphOnly", profile: "GraphOnly"},
		{name: "certified Receipt", profile: "Receipt"},
		{name: "point writes then GraphOnly expiry", profile: "GraphOnly", writePoints: true},
		{name: "point writes then Receipt expiry", profile: "Receipt", writePoints: true},
		{name: "refuse wrong GraphOnly degree", profile: "GraphOnly", corruptDegree: true},
		{name: "refuse wrong Receipt degree", profile: "Receipt", corruptDegree: true},
	} {
		t.Run(trial.name, func(t *testing.T) {
			testExpiryOfOmittedConnectedFiniteVertex(t, trial.profile, trial.retireContribution, trial.corruptDegree, trial.writePoints)
		})
	}
}

func TestOnlineStorageExpiryAdmitsWideSettledIncidence(t *testing.T) {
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
	now := time.Unix(7000, 0).UTC()
	cutoff := now.Add(time.Minute)
	later := cutoff.Add(time.Second)
	const due, future = "data:due", "data:future"
	// Escaping makes both first adjacency keys wider than the Vertex discovery page.
	neighbor := "data:wide-" + strings.Repeat("\x00", 1<<19)
	expired := graphstore.Vertex[string]{Value: "original", Expiration: cutoff, HLC: hlc.Timestamp{WallNs: 2}}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return errors.Join(
			rows.PutVertex(w, gen, due, expired),
			rows.PutVertex(w, gen, future, graphstore.Vertex[string]{Expiration: later}),
			rows.PutVertex(w, gen, neighbor, graphstore.Vertex[string]{}),
			putTestResetEdge(rows, w, gen, graphstore.EdgeKey[string]{Tail: due, Head: neighbor}, graphstore.Edge{}, graphstore.Source{Weight: 1}),
			putTestResetEdge(rows, w, gen, graphstore.EdgeKey[string]{Tail: neighbor, Head: due}, graphstore.Edge{}, graphstore.Source{Weight: 1}),
		)
	}); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(rows.EnsureSourceOrder(ctx, db), rows.EnsureIncomingEdgeIndex(ctx, db),
		db.EnsureTopologyStats(ctx), db.EnsureTombstoneDeadlines(ctx)); err != nil {
		t.Fatal(err)
	}
	graph := recoverTestReceiptTopology(t, db, rows, func() time.Time { return now })
	if _, _, resident, _ := graph.vertices.PeekResident(due); resident || graph.VertexCount() != 3 {
		t.Fatal("connected finite Vertex was not omitted on the certified cut")
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	now = cutoff
	refused := &tarp.OpError{Operation: "expiry", Phase: "prepare", Outcome: tarp.NotApplied, Err: tarp.ErrNoSpace}
	maintenance := storageMaintenance{ownsSettledGraph: true, run: func(func() error) error { return refused }}
	_, err = graph.reclaimOnlineStorageTurn(ctx, maintenance, now, 1)
	sweep := graph.storage.onlineExpiry
	if !errors.Is(err, refused) || db.CommittedRevision() != old.Revision || graph.VertexCount() != 3 ||
		graph.StorageError() != nil || sweep == nil || !sweep.at.Equal(cutoff) || sweep.cursor.Generation() != 0 {
		t.Fatalf("definite refusal advanced or fenced the Vertex page: %v", err)
	}

	now = later
	maintenance.run = func(commit func() error) error { return commit() }
	if turn, err := graph.reclaimOnlineStorageTurn(ctx, maintenance, now, 1); err != nil || !turn.more ||
		graph.storage.onlineExpiry != sweep || !sweep.at.Equal(cutoff) ||
		db.CommittedRevision() != old.Revision+1 || graph.VertexCount() != 2 || graph.EdgeCount() != 2 {
		t.Fatalf("retry with wide settled incidence = %+v/%v", turn, err)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		snap, gen := view.Snapshot, view.Generation
		if _, found, err := rows.GetVertexHeader(ctx, snap, gen, due); err != nil || found {
			t.Fatalf("selected expired Vertex = %t/%v", found, err)
		}
		if _, found, err := rows.GetVertexHeader(ctx, snap, gen, future); err != nil || !found {
			t.Fatalf("retry moved the frozen cutoff: %t/%v", found, err)
		}
		if floor, found, err := rows.GetFloor(snap, gen, graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: due}); err != nil || !found || floor.HLC != expired.HLC {
			t.Fatalf("selected expiry barrier = %+v/%t/%v", floor, found, err)
		}
		if degree, err := rows.GetTopologyDegree(snap, gen, due); err != nil || degree != (graphstore.TopologyDegree{In: 1, Out: 1}) {
			t.Fatalf("expiry changed the incident Edge ownership: %+v/%v", degree, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if row, found, err := rows.GetVertex(old.Snapshot, old.Generation, due); err != nil || !found || row != expired {
		t.Fatalf("old pinned Vertex = %+v/%t/%v", row, found, err)
	}
}

func testExpiryOfOmittedConnectedFiniteVertex(t *testing.T, profile string, retireContribution, corruptDegree, writePoints bool) {
	ctx, dir, node := t.Context(), t.TempDir(), hlc.NodeID{1}
	db, err := graphstore.Open(ctx, dir, node)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	deadline := now.Add(time.Hour)
	sourceDeadline := now.Add(time.Minute)
	vertex := graphstore.Vertex[string]{Value: "finite endpoint", HLC: hlc.Timestamp{WallNs: 10}, Expiration: deadline}
	anchor := EdgeKey[string]{Tail: "head", Head: "head"}
	newEdge := EdgeKey[string]{Tail: "finite", Head: "head"}
	expectedDegree := graphstore.TopologyDegree{Out: 1}
	if profile == "Receipt" {
		newEdge = EdgeKey[string]{Tail: "head", Head: "finite"}
		expectedDegree = graphstore.TopologyDegree{In: 1}
	}
	masked := EdgeKey[string]{Tail: "head", Head: "finite"}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return errors.Join(
			rows.PutVertex(w, gen, "finite", vertex),
			rows.PutVertex(w, gen, "head", graphstore.Vertex[string]{}),
			putTestResetEdge(rows, w, gen, graphstore.EdgeKey[string](anchor), graphstore.Edge{}, graphstore.Source{Weight: 1}),
		)
	}); err != nil {
		t.Fatal(err)
	}
	if err := rows.BuildSourceOrder(ctx, db); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	if profile != "" {
		if err := errors.Join(rows.EnsureSourceOrder(ctx, db), rows.EnsureIncomingEdgeIndex(ctx, db), db.EnsureTopologyStats(ctx)); err != nil {
			t.Fatal(err)
		}
	}
	restore := func(db *graphstore.DB) *GraphCache[string, string] {
		t.Helper()
		graph := NewGraphCacheWithStaging[string, string](0)
		graph.RetainDanglingEdgeHistory()
		graph.applicationClock = func() time.Time { return now }
		restore := graph.RestoreGraphOnlyStorageForServing
		if profile != "" {
			EnableStorageKeyPrefixIndex(graph)
			if err := graph.EnableDurableContributionTombstoneRecovery(); err != nil {
				t.Fatal(err)
			}
			restore = graph.RestoreGraphOnlyStorageWithConnectedOmission
			if profile == "Receipt" {
				restore = graph.RestoreReceiptStorageWithConnectedOmission
			}
		}
		if err := db.WithReadView(func(view *graphstore.ReadView) error {
			return restore(ctx, rows, view)
		}); err != nil {
			t.Fatal(err)
		}
		if err := graph.CompleteStorageRecovery(ctx); err != nil {
			t.Fatal(err)
		}
		if err := graph.CertifyStorageVertexTombstones(ctx); err != nil {
			t.Fatal(err)
		}
		if profile != "" {
			if err := graph.CertifyStorageContributionTombstones(ctx); err != nil {
				t.Fatal(err)
			}
		}
		if err := graph.CertifyStorageEdgeTombstones(ctx); err != nil {
			t.Fatal(err)
		}
		if graph.UsesSettledUnprojectedEdgeHeaders() != (profile != "") {
			t.Fatal("unexpected serving topology election")
		}
		return graph
	}
	graph := restore(db)
	write := func(writer StorageRowWriter[string, string], key EdgeKey[string], injected error) error {
		return db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
			if err := writer.StoreRows(ctx, rows, snap, w, gen, StorageKeys[string]{Edges: []EdgeKey[string]{key}, SkipImplicitVertices: true}); err != nil {
				return err
			}
			return injected
		})
	}
	retain := func(key EdgeKey[string], id byte, expiration time.Time, overPending bool) *StoredEdgeAddOwner[string, string] {
		t.Helper()
		items := []EdgeItem[string]{{Tail: key.Tail, Head: key.Head, ContribID: ContribID{id}, Weight: 3, Expiration: expiration, NoEndpointCreation: true}}
		stamp := hlc.Timestamp{WallNs: 20 + int64(id)}
		var stage *EdgeAddTransaction[string, string]
		var err error
		if overPending {
			stage, err = graph.TryStoredEdgeBatchAppendOverPending(ctx, items, stamp)
		} else {
			stage, err = graph.TryStoredEdgeAppend(ctx, items, stamp, nil)
		}
		if err != nil || stage == nil {
			t.Fatalf("stage %v = %v/%v", key, stage, err)
		}
		defer stage.Abort()
		refused := &tarp.OpError{Operation: "apply", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("reject protected Add")}
		if err := write(stage, key, refused); !errors.Is(err, refused) {
			t.Fatalf("write %v = %v", key, err)
		}
		if err := stage.RetainStoredEdgeAppend(true); err != nil {
			t.Fatal(err)
		}
		owner := stage.StoredEdgeAddOwner()
		if owner == nil || !owner.PreservesEndpoints() || !owner.RequiresIsolatedStorage() {
			t.Fatalf("stage %v has no protected Add owner", key)
		}
		stage.Commit()
		return owner
	}
	type edgeRepair struct {
		owner *StoredEdgeAddOwner[string, string]
		key   EdgeKey[string]
	}
	repairs := []edgeRepair{
		{retain(anchor, 1, time.Time{}, false), anchor},
		{retain(newEdge, 2, time.Time{}, true), newEdge},
	}
	if retireContribution {
		repairs = append(repairs, edgeRepair{retain(masked, 3, time.Time{}, true), masked}, edgeRepair{retain(masked, 4, sourceDeadline, true), masked})
	}
	if writePoints {
		revision := db.CommittedRevision()
		if _, found, err := graph.ReadVertex("finite"); found || !errors.Is(err, ErrStoredVertexPutPreimage) {
			t.Fatalf("point read before protected repair = %t/%v", found, err)
		}
		items := []VertexItem[string, string]{{Key: "finite", Value: "blocked", Expiration: deadline}}
		var err error
		if profile == "Receipt" {
			var tx *VertexPutTransaction[string, string]
			tx, err = graph.BeginStoredReplicatedVertexPutContext(ctx, items, vertex.HLC)
			if tx != nil {
				tx.Abort()
			}
		} else {
			_, _, _, err = graph.TryApplyGraphOnlyPeerVertexPuts(ctx, items, vertex.HLC, func(a, b string) bool { return a == b })
		}
		if !errors.Is(err, ErrStoredVertexPutPreimage) || graph.StorageError() != nil || revision != db.CommittedRevision() {
			t.Fatalf("point writer before protected repair = %v/%v", err, graph.StorageError())
		}
	}
	for _, repair := range repairs {
		if err := write(repair.owner, repair.key, nil); err != nil {
			t.Fatal(err)
		}
		repair.owner.StoragePublished()
	}
	if _, _, resident, _ := graph.vertices.PeekResident("finite"); resident || graph.VertexCount() != 2 {
		t.Fatal("repaired protected Add did not leave the exact finite omission")
	}
	maintenance := func(commit func() error) error { return commit() }
	if vertices, _, _, err := graph.reclaimOnlineStorage(ctx, maintenance, sourceDeadline.Add(-time.Nanosecond)); err != nil || vertices != 0 {
		t.Fatalf("early expiry = %d/%v", vertices, err)
	}
	var wantRetiredEdges int
	if retireContribution {
		now = sourceDeadline
		target := EdgeContributionKey[string]{Tail: masked.Tail, Head: masked.Head, ContribID: ContribID{3}}
		outcomes, owner, err := graph.ApplyContributionDeletesCapturingRows([]EdgeContributionKey[string]{target},
			hlc.Timestamp{WallNs: 30}, deadline.Add(time.Hour), false)
		if err != nil || len(outcomes) != 1 || !outcomes[0].Accepted || !outcomes[0].Existed {
			t.Fatalf("mask Contribution = %+v/%v", outcomes, err)
		}
		expected := graph.AppliedTombstoneWitnesses()
		published, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
			return owner.StoreRows(ctx, rows, snap, w, gen, StorageKeys[string]{})
		}, nil, expected)
		if err != nil {
			t.Fatal(err)
		}
		if err := graph.StorageContributionEdgeFloorsPublished(expected.Edge, published.Edge, owner); err != nil {
			t.Fatal(err)
		}
		if graph.storage.pendingContributionDeletes[masked] != 0 || !graph.storage.contributionEdgeRetirements[masked].before.present ||
			graph.edges.bucket(masked.Tail, masked.Head) != nil {
			t.Fatal("fixture did not leave an acknowledged masked physical Edge")
		}
		wantRetiredEdges = 1
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	if corruptDegree {
		// Remove the finite endpoint's degree row while the protected
		// Edge and its incoming counterpart remain on disk.
		degreeValue := binary.BigEndian.AppendUint64(binary.BigEndian.AppendUint64(nil, expectedDegree.In), expectedDegree.Out)
		var degreeRow []byte
		for row, err := range old.Rows().Records(ctx) {
			if err != nil {
				t.Fatal(err)
			}
			if bytes.Equal(row.Value, degreeValue) {
				if degreeRow != nil {
					t.Fatal("fixture lacks a unique degree row")
				}
				degreeRow = bytes.Clone(row.Key)
			}
		}
		if degreeRow == nil {
			t.Fatal("fixture lacks the finite endpoint degree row")
		}
		if err := db.UpdateRows(ctx, func(_ uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
			w.Delete(degreeRow)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		revision := db.CommittedRevision()
		if vertices, _, _, err := graph.reclaimOnlineStorage(ctx, maintenance, deadline); !errors.Is(err, errStoredEndpointIncidenceMismatch) || vertices != 0 {
			t.Fatalf("expiry accepted an omitted Vertex with unproved incidence: %d/%v", vertices, err)
		}
		if db.CommittedRevision() != revision || graph.VertexCount() != 2 {
			t.Fatal("refused expiry changed the active revision or Vertex census")
		}
		if err := db.WithReadView(func(view *graphstore.ReadView) error {
			if _, found, err := rows.GetVertexHeader(ctx, view.Snapshot, view.Generation, "finite"); err != nil || !found {
				t.Fatalf("refused expiry changed the finite Vertex pair: %t/%v", found, err)
			}
			if floor, _, err := rows.GetFloor(view.Snapshot, view.Generation, graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: "finite"}); err != nil || floor.HLC != (hlc.Timestamp{}) {
				t.Fatalf("refused expiry installed a Vertex barrier: %+v/%v", floor, err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return
	}
	expiredStamp := vertex.HLC
	if writePoints {
		expiredStamp = testPointWritesAfterFiniteVertexRepair(t, graph, db, rows, old, profile, vertex, graphstore.EdgeKey[string](newEdge))
	}
	beforeCausal := graph.CausalMetadataStats()
	if vertices, edges, dangling, err := graph.reclaimOnlineStorage(ctx, maintenance, deadline); err != nil || vertices != 1 || edges != wantRetiredEdges || dangling != 0 {
		t.Fatalf("due connected expiry = %d/%d/%d/%v", vertices, edges, dangling, err)
	}
	if graph.VertexCount() != 1 || graph.EdgeCount() != 2 || graph.CausalMetadataStats() != beforeCausal || graph.StorageError() != nil {
		t.Fatalf("applied expiry census = %d/%d/%+v/%v", graph.VertexCount(), graph.EdgeCount(), graph.CausalMetadataStats(), graph.StorageError())
	}
	if len(graph.storage.contributionEdgeRetirements) != 0 {
		t.Fatal("expiring the Vertex obstructed physical Contribution retirement")
	}
	if got, found, err := rows.GetVertex(old.Snapshot, old.Generation, "finite"); err != nil || !found || !got.Expiration.Equal(deadline) || got.HLC != vertex.HLC || got.Value != vertex.Value {
		t.Fatalf("old pinned Vertex = %+v/%t/%v", got, found, err)
	}
	if err := errors.Join(old.Close(), db.Close()); err != nil {
		t.Fatal(err)
	}
	reopened, err := graphstore.OpenExisting(ctx, dir, node)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	if err := reopened.WithCommittedSnapshot(func(gen uint64, s *tarp.Snapshot) error {
		if _, found, err := rows.GetVertex(s, gen, "finite"); found || err != nil {
			t.Fatalf("reopened expired Vertex = %t/%v", found, err)
		}
		protectedEdge := graphstore.EdgeKey[string](newEdge)
		if source, found, err := rows.GetSource(s, gen, protectedEdge, graphstore.SourceID{ContribID: ContribID{2}}); err != nil || !found || source.Weight != 3 {
			t.Fatalf("reopened protected dangling Source = %+v/%t/%v", source, found, err)
		}
		if profile != "" {
			if degree, err := rows.GetTopologyDegree(s, gen, "finite"); err != nil || degree != expectedDegree {
				t.Fatalf("reopened protected dangling degree = %+v/%v", degree, err)
			}
		}
		floor, found, err := rows.GetFloor(s, gen, graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: "finite"})
		if err != nil || !found || floor.HLC != expiredStamp {
			t.Fatalf("reopened D3 = %+v/%t/%v", floor, found, err)
		}
		mark, err := graphstore.VertexExpiryWatermark(ctx, s, gen)
		if err != nil || !mark.Equal(deadline) {
			t.Fatalf("reopened expiry watermark = %v/%v", mark, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if restarted := restore(reopened); restarted.VertexCount() != 1 || restarted.EdgeCount() != 2 || restarted.CausalMetadataStats() != beforeCausal {
		t.Fatalf("restarted expiry census = %d/%d/%+v", restarted.VertexCount(), restarted.EdgeCount(), restarted.CausalMetadataStats())
	}
}

// The repaired protected Source connects the omitted finite row without a
// Vertex mutation. Exercise normal point reads and peer writes before the
// subsequent online expiry, with the previous durable cut still pinned.
func testPointWritesAfterFiniteVertexRepair(t *testing.T, graph *GraphCache[string, string], db *graphstore.DB,
	rows *graphstore.Rows[string, string], old *graphstore.ReadView, profile string, initial graphstore.Vertex[string],
	edge graphstore.EdgeKey[string],
) hlc.Timestamp {
	t.Helper()
	ctx := t.Context()
	const key = "finite"
	checkRead := func(want string) {
		t.Helper()
		if value, found, err := graph.ReadVertex(key); err != nil || !found || value != want {
			t.Fatalf("point read = %q/%t/%v, want %q", value, found, err, want)
		}
		var values []string
		if err := graph.VisitVertices(ctx, []string{key, "missing", key}, func(_ string, value string, found bool) {
			if found {
				values = append(values, value)
			}
		}); err != nil || !slices.Equal(values, []string{want, want}) {
			t.Fatalf("ordered point reads = %q/%v", values, err)
		}
	}
	put := func(value string, stamp hlc.Timestamp, want PutOutcome, staged bool) {
		t.Helper()
		items := []VertexItem[string, string]{{Key: key, Value: value, Expiration: initial.Expiration}}
		if staged {
			var tx *VertexPutTransaction[string, string]
			var err error
			if profile == "Receipt" {
				tx, err = graph.BeginStoredReplicatedVertexPutContext(ctx, items, stamp)
			} else {
				tx, err = graph.BeginGraphOnlyVertexPut(ctx, items, stamp, false, nil)
			}
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Abort()
			if got := tx.Result().Outcomes; !slices.Equal(got, []PutOutcome{want}) {
				t.Fatalf("staged point outcomes = %v, want %v", got, want)
			}
			if want != PutOutcomeAppliedAndLive {
				return
			}
			keys := StorageKeys[string]{Vertices: []string{key}}
			if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
				return tx.StoreRows(ctx, rows, snap, w, gen, keys)
			}); err != nil {
				t.Fatal(err)
			}
			tx.StorageVerticesPublished(keys)
			tx.Commit()
			return
		}
		got, final, owner, err := graph.TryApplyGraphOnlyPeerVertexPuts(ctx, items, stamp, func(a, b string) bool { return a == b })
		if err != nil || !slices.Equal(got, []PutOutcome{want}) {
			t.Fatalf("GraphOnly point outcomes = %v/%v, want %v", got, err, want)
		}
		if want != PutOutcomeAppliedAndLive {
			if owner != nil || len(final) != 0 {
				t.Fatal("superseded point acquired durable ownership")
			}
			return
		}
		if owner == nil || !owner.HoldsLivePreimage(key) || !slices.Equal(final, []int{0}) {
			t.Fatal("GraphOnly point lost the exact accepted effect")
		}
		if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
			return graph.storage.withBorrowedRows(snap, gen, func(view *graphstore.ReadView) error {
				handled, err := owner.StoreLiveReplacement(ctx, view, rows, w, key)
				if !handled {
					t.Fatal("GraphOnly point did not own the writer row")
				}
				return err
			})
		}); err != nil {
			t.Fatal(err)
		}
		if !owner.StorageLiveReplacementPublished(key) || graph.StorageError() != nil {
			t.Fatalf("GraphOnly point acknowledgement = %v", graph.StorageError())
		}
	}
	checkRead(initial.Value)
	late := initial.HLC
	late.WallNs--
	revision := db.CommittedRevision()
	put("late", late, PutOutcomeSuperseded, profile == "Receipt")
	checkRead(initial.Value)
	if _, _, resident, _ := graph.vertices.PeekResident(key); resident || db.CommittedRevision() != revision {
		t.Fatal("point reads or superseded write changed the omitted selected row")
	}
	put("equal", initial.HLC, PutOutcomeAppliedAndLive, profile == "Receipt")
	checkRead("equal")
	newer := initial.HLC
	newer.WallNs++
	put("newer", newer, PutOutcomeAppliedAndLive, true)
	checkRead("newer")
	if graph.VertexCount() != 2 || graph.EdgeCount() != 2 {
		t.Fatal("ordinary point writes changed the applied census")
	}
	if row, found, err := rows.GetVertex(old.Snapshot, old.Generation, key); err != nil || !found || row != initial {
		t.Fatalf("old pinned row after point writes = %+v/%t/%v", row, found, err)
	}
	id := graphstore.SourceID{ContribID: ContribID{2}}
	expected, found, err := rows.GetSource(old.Snapshot, old.Generation, edge, id)
	if err != nil || !found || expected.HLC != (hlc.Timestamp{WallNs: 22}) {
		t.Fatalf("old pinned protected Source = %+v/%t/%v", expected, found, err)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		if row, found, err := rows.GetVertex(view.Snapshot, view.Generation, key); err != nil || !found || row.HLC != newer || row.Value != "newer" || !row.Expiration.Equal(initial.Expiration) {
			t.Fatalf("selected point replacement = %+v/%t/%v", row, found, err)
		}
		if source, found, err := rows.GetSource(view.Snapshot, view.Generation, edge, id); err != nil || !found || !source.Equal(expected) {
			t.Fatalf("selected protected Source = %+v/%t/%v", source, found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return newer
}

func TestOnlineStorageGCRetiresIsolatedDescriptors(t *testing.T) {
	for _, name := range []string{"permanent only", "including finite"} {
		t.Run(name, func(t *testing.T) { testOnlineStorageGCIsolatedDescriptors(t, name == "including finite") })
	}
}

func testOnlineStorageGCIsolatedDescriptors(t *testing.T, omitFinite bool) {
	t.Helper()
	ctx := t.Context()
	const isolated, shared, neighbor = "isolated", "shared", "neighbor"
	const structural, warm, finite = "structural", "warm", "finite"
	start := time.Now().UTC()
	at := start.Add(time.Minute)
	node := hlc.NodeID{1}
	stamp := hlc.Timestamp{WallNs: 13, NodeID: node}
	seeds := map[string]graphstore.Vertex[string]{
		isolated:   {Value: "original isolated", HLC: stamp},
		shared:     {Value: "shared tail", HLC: stamp},
		neighbor:   {Value: "other incidence", HLC: stamp},
		structural: {Value: "original structural", HLC: stamp},
		warm:       {Value: "committed value", HLC: stamp},
		finite:     {Value: "finite value", HLC: stamp, Expiration: at.Add(time.Hour)},
	}
	mode := restoreStorageSparseStartup
	if omitFinite {
		mode |= restoreStorageOmitFinite
		structuralVertex := seeds[structural]
		structuralVertex.Expiration = at.Add(2 * time.Hour)
		seeds[structural] = structuralVertex
	}
	ttl := graphstore.EdgeKey[string]{Tail: isolated, Head: shared}
	standby := graphstore.EdgeKey[string]{Tail: shared, Head: neighbor}
	zero := graphstore.EdgeKey[string]{Tail: structural, Head: warm}
	secondTTL := graphstore.EdgeKey[string]{Tail: finite, Head: warm}
	dir := t.TempDir()
	db, err := graphstore.Open(ctx, dir, node)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if db != nil {
			if err := db.Close(); err != nil {
				t.Error(err)
			}
		}
	})
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		for key, seed := range seeds {
			if err := rows.PutVertex(w, gen, key, seed); err != nil {
				return err
			}
		}
		header := graphstore.Edge{HLC: stamp}
		return errors.Join(
			putTestResetEdge(rows, w, gen, ttl, header, graphstore.Source{Weight: 2, HLC: stamp, Expiration: at}),
			putTestResetEdge(rows, w, gen, standby, header, graphstore.Source{Weight: 3, HLC: stamp}),
			putTestResetEdge(rows, w, gen, zero, header, graphstore.Source{HLC: stamp}),
			putTestResetEdge(rows, w, gen, secondTTL, header, graphstore.Source{Weight: 1, HLC: stamp, Expiration: at}),
		)
	}); err != nil {
		t.Fatal(err)
	}
	if err := rows.BuildSourceOrder(ctx, db); err != nil {
		t.Fatal(err)
	}
	now := start
	restore := func() *GraphCache[string, string] {
		t.Helper()
		graph := NewGraphCacheWithStaging[string, string](0)
		graph.applicationClock = func() time.Time { return now }
		EnableStorageKeyPrefixIndex(graph)
		if err := db.WithReadView(func(view *graphstore.ReadView) error {
			return graph.restoreActiveStorage(ctx, rows, view, mode)
		}); err != nil {
			t.Fatal(err)
		}
		if err := graph.CompleteStorageRecovery(ctx); err != nil {
			t.Fatal(err)
		}
		return graph
	}
	graph := restore()
	if graph.VertexCount() != len(seeds) || graph.vertices.Count() != len(seeds) || graph.EdgeCount() != 4 {
		t.Fatal("fixture did not start with all six endpoints resident")
	}
	stats := graph.CausalMetadataStats()
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if old != nil {
			if err := old.Close(); err != nil {
				t.Error(err)
			}
		}
	})
	now = at
	refused := errors.New("storage owner refused expiry")
	rejectMaintenance := func(func() error) error { return refused }
	if _, _, _, err := graph.reclaimOnlineStorage(ctx, rejectMaintenance, at); !errors.Is(err, refused) {
		t.Fatalf("definite pre-commit refusal = %v", err)
	}
	if graph.VertexCount() != len(seeds) || graph.vertices.Count() != len(seeds) || graph.EdgeCount() != 4 {
		t.Fatal("refused expiry mutated resident topology")
	}
	// Exercise the residency guard separately from the normal serving gate:
	// this applied value is not written by the Edge GC cut.
	if err := graph.PutVertexWithExpiration(warm, "pending value", time.Time{}); err != nil {
		t.Fatal(err)
	}
	maintenance := func(apply func() error) error { return apply() }
	if vertices, edges, dangling, err := graph.reclaimOnlineStorage(ctx, maintenance, at); err != nil || vertices != 0 || edges != 3 || dangling != 0 {
		t.Fatalf("online GC retired %d Vertices, %d Edges, %d dangling: %v", vertices, edges, dangling, err)
	}
	retired := []string{isolated, structural}
	retained := []string{shared, neighbor}
	if omitFinite {
		retired = append(retired, finite)
	} else {
		retained = append(retained, finite)
	}
	for _, key := range retired {
		if _, _, present, _ := graph.vertices.PeekResident(key); present {
			t.Errorf("endpoint %q still has a resident descriptor after last Edge", key)
		}
		if got, found := graph.GetVertex(key); !found || got != seeds[key].Value {
			t.Errorf("omitted Vertex %q = %q/%t", key, got, found)
		}
	}
	for _, key := range retained {
		if _, expires, present, cold := graph.vertices.PeekResident(key); !present || !cold || !expires.Equal(seeds[key].Expiration) {
			t.Errorf("live incident or finite Vertex %q lost its cold descriptor", key)
		}
	}
	if value, _, present, cold := graph.vertices.PeekResident(warm); !present || cold || value != "pending value" {
		t.Fatalf("GC dropped uncommitted Vertex update: %q/%t/%t", value, present, cold)
	}
	if usage := graph.CausalMetadataStats(); graph.VertexCount() != len(seeds) || usage.VertexEntries != stats.VertexEntries ||
		usage.VertexEstimatedBytes != stats.VertexEstimatedBytes {
		t.Fatalf("GC changed Vertex count or causal membership: %d/%+v vs %+v", graph.VertexCount(), usage, stats)
	}
	for _, key := range []graphstore.EdgeKey[string]{ttl, secondTTL, zero} {
		if _, found, err := rows.GetEdge(old.Snapshot, old.Generation, key); err != nil || !found {
			t.Fatalf("old pin lost Edge %v: %t/%v", key, found, err)
		}
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	old = nil
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = nil
	db, err = graphstore.OpenExisting(ctx, dir, node)
	if err != nil {
		t.Fatal(err)
	}
	graph = restore()
	if graph.VertexCount() != len(seeds) || graph.vertices.Count() != len(retained) || graph.EdgeCount() != 1 {
		t.Fatalf("reopened count drift: Vertices %d/%d Edges %d", graph.VertexCount(), graph.vertices.Count(), graph.EdgeCount())
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		if watermark, err := graphstore.VertexExpiryWatermark(ctx, view.Snapshot, view.Generation); err != nil || !watermark.IsZero() {
			t.Fatalf("last Edge removal advanced Vertex expiry watermark: %v/%v", watermark, err)
		}
		for key, seed := range seeds {
			got, found, err := rows.GetVertex(view.Snapshot, view.Generation, key)
			if err != nil || !found || got.Value != seed.Value || got.HLC != seed.HLC || !got.Expiration.Equal(seed.Expiration) {
				t.Errorf("committed Vertex %q changed: %+v/%t/%v", key, got, found, err)
			}
		}
		for _, key := range []graphstore.EdgeKey[string]{ttl, secondTTL, zero} {
			if _, found, err := rows.GetEdge(view.Snapshot, view.Generation, key); err != nil || found {
				t.Errorf("reopened Edge %v retained: %t/%v", key, found, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if omitFinite {
		now = seeds[finite].Expiration
		if vertices, edges, dangling, err := graph.reclaimOnlineStorage(ctx, maintenance, now); err != nil || vertices != 1 || edges != 0 || dangling != 0 {
			t.Fatalf("reclaim of the retired finite endpoint = %d/%d/%d/%v", vertices, edges, dangling, err)
		}
		if graph.VertexCount() != len(seeds)-1 || graph.CausalMetadataStats().VertexEntries != stats.VertexEntries {
			t.Fatal("expiry of the retired descriptor did not remove exactly one physical Vertex and retain its causal floor")
		}
		if err := db.WithReadView(func(view *graphstore.ReadView) error {
			watermark, err := graphstore.VertexExpiryWatermark(ctx, view.Snapshot, view.Generation)
			if err != nil || !watermark.Equal(now) {
				t.Fatalf("retired endpoint expiry watermark = %v/%v; want %v", watermark, err, now)
			}
			floor, found, err := rows.GetFloor(view.Snapshot, view.Generation, graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: finite})
			if err != nil || !found || floor.HLC != stamp {
				t.Fatalf("retired endpoint expiry floor = %+v/%t/%v", floor, found, err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func testStorageExpirySurvivesClockRollback(t *testing.T, online bool) {
	t.Helper()
	db, err := graphstore.Open(t.Context(), t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Unix(1000, 0)
	deadline := start.Add(time.Minute)
	pair := graphstore.EdgeKey[string]{Tail: "x", Head: "y"}
	startupEdge := graphstore.EdgeKey[string]{Tail: "startup", Head: "y"}
	tickEdge := graphstore.EdgeKey[string]{Tail: "tick", Head: "y"}
	old := hlc.Timestamp{WallNs: 12, NodeID: hlc.NodeID{2}}
	floor := graphstore.FloorKey[string]{Kind: graphstore.ContributionTombstone, Tail: "x", Head: "y", ContribID: [24]byte{2}}
	if err := db.UpdateRows(t.Context(), func(g uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return errors.Join(
			rows.PutVertex(w, g, "x", graphstore.Vertex[string]{Value: "tail"}),
			rows.PutVertex(w, g, "y", graphstore.Vertex[string]{Value: "head"}),
			rows.PutVertex(w, g, "startup", graphstore.Vertex[string]{Value: "old", HLC: old, Expiration: start}),
			rows.PutVertex(w, g, "tick", graphstore.Vertex[string]{Value: "old", HLC: old, Expiration: deadline}),
			putTestResetEdge(rows, w, g, pair, graphstore.Edge{LastOrdinal: 8}, graphstore.Source{Weight: 1}),
			putTestResetEdge(rows, w, g, startupEdge, graphstore.Edge{HLC: old}, graphstore.Source{Weight: 1, Expiration: start}),
			putTestResetEdge(rows, w, g, tickEdge, graphstore.Edge{HLC: old}, graphstore.Source{Weight: 1, Expiration: deadline}),
			rows.PutSource(w, g, pair, graphstore.SourceID{Ordinal: 1}, graphstore.Source{Weight: 100, Expiration: start}),
			rows.PutSource(w, g, pair, graphstore.SourceID{Ordinal: 7}, graphstore.Source{Weight: 10, Expiration: deadline}),
			rows.PutSource(w, g, pair, graphstore.SourceID{Ordinal: 8}, graphstore.Source{Weight: 4}),
			rows.PutFloor(w, g, floor, graphstore.Floor{HLC: old, Expiration: deadline}),
		)
	}); err != nil {
		t.Fatal(err)
	}
	if err := rows.BuildSourceOrder(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	now := start
	c := NewGraphCacheWithStaging[string, string](time.Hour)
	c.applicationClock = func() time.Time { return now }
	view, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(c.RestoreStorage(t.Context(), rows, view), view.Close()); err != nil {
		t.Fatal(err)
	}
	now = start.Add(-time.Hour)
	if err := c.CompleteStorageRecovery(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := c.VertexCount(); got != 3 {
		t.Fatalf("physical Vertex count after startup = %d, want 3", got)
	}
	checkIncoming := func(gen uint64, s *tarp.Snapshot, want ...graphstore.EdgeKey[string]) {
		t.Helper()
		if ready, err := rows.HasIncomingEdgeIndex(s, gen); !ready || err != nil {
			t.Fatalf("incoming readiness = %v, %v", ready, err)
		}
		var got []graphstore.EdgeKey[string]
		for key, err := range rows.IncomingEdges(t.Context(), s, gen, "y") {
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, key)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("incoming y = %v, want %v", got, want)
		}
		size := uint64(len(want))
		if stats, ready, err := rows.GetTopologyStats(s, gen); err != nil || !ready || stats.Edges != size || stats.NonemptyTails != size {
			t.Fatalf("topology after GC = %+v, ready=%t, err=%v", stats, ready, err)
		}
		if degree, err := rows.GetTopologyDegree(s, gen, "y"); err != nil || degree.In != size || degree.Out != 0 {
			t.Fatalf("degree after GC = %+v, err=%v", degree, err)
		}
	}
	if err := db.WithCommittedSnapshot(func(gen uint64, s *tarp.Snapshot) error {
		checkIncoming(gen, s, tickEdge, pair)
		watermark, err := graphstore.VertexExpiryWatermark(t.Context(), s, gen)
		if err != nil || !watermark.Equal(start) {
			t.Fatalf("startup expiry watermark = %v, %v", watermark, err)
		}
		if _, ok, err := rows.GetVertex(s, gen, "startup"); err != nil || ok {
			t.Fatalf("expired startup row found=%v err=%v", ok, err)
		}
		if _, ok, err := rows.GetSource(s, gen, pair, graphstore.SourceID{Ordinal: 1}); err != nil || ok {
			t.Fatalf("expired startup source found=%v err=%v", ok, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	now = deadline.Add(time.Second)
	if got := c.VertexCount(); got != 3 {
		t.Fatalf("physical Vertex count after elapsed deadline = %d, want 3 before reclaim", got)
	}
	vertexUsage := c.CausalMetadataStats()
	pinned, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer pinned.Close()
	w := c.edges.bucket(pair.Tail, pair.Head)
	// Only the stored preimage retains the cold Vertex's exact clock.
	if c.VertexHLCCount() != 0 {
		t.Fatal("restore left a resident mirror of the cold clock")
	}
	if online {
		// The bounded path and clock-rollback reads must not hydrate an
		// entire cold bucket to prune one row or fold the surviving rows.
		reader := w.reader
		w.reader = summaryOnlyReader{c.edges.edgeReader(pair.Tail, pair.Head).load(), t}
		gate := func(commit func() error) error { return commit() }
		if vertices, edges, dangling, err := c.reclaimOnlineStorage(t.Context(), gate, now); err != nil || vertices != 1 || edges != 1 || dangling != 0 {
			t.Fatalf("online expired vertices=%d edges=%d dangling=%d err=%v", vertices, edges, dangling, err)
		}
		now = start.Add(-time.Hour)
		if value, _, found := w.snapshotAt(now, c.edges.edgeReader(pair.Tail, pair.Head).load); !found || value != 5 || w.values != nil {
			t.Fatalf("cold bucket rollback scan returned %v %v", value, found)
		}
		w.reader = reader
	} else {
		if n := c.flushVerticesAt(now); n != 1 {
			t.Fatalf("expired %d vertices", n)
		}
		c.flushAt(now)
		if err := c.flushStorage(t.Context(), now); err != nil {
			t.Fatal(err)
		}
	}
	now = start.Add(-time.Hour)
	if got := c.VertexCount(); got != 2 {
		t.Fatalf("physical Vertex count after storage reclaim = %d, want 2", got)
	}
	usage := c.CausalMetadataStats()
	if usage.VertexEntries != vertexUsage.VertexEntries || usage.VertexEstimatedBytes != vertexUsage.VertexEstimatedBytes ||
		usage.VertexEntriesHighWater != vertexUsage.VertexEntriesHighWater || usage.VertexEstimatedBytesHighWater != vertexUsage.VertexEstimatedBytesHighWater {
		t.Fatalf("expiry changed Vertex causal accounting: before %+v, after %+v", vertexUsage, usage)
	}
	if vertex, found, err := rows.GetVertex(pinned.Snapshot, pinned.Generation, "tick"); err != nil || !found || vertex.HLC != old || !vertex.Expiration.Equal(deadline) {
		t.Fatalf("expiry changed old pinned Vertex: %+v/%t/%v", vertex, found, err)
	}
	older := old
	older.WallNs--
	if c.PutVertexWithExpirationHLC("tick", "resurrected", time.Time{}, older) {
		t.Fatal("wall-clock rollback allowed an older Put across the expiry floor")
	}
	if w == nil || !w.cold || w.values != nil {
		t.Fatal("swept bucket kept its payload")
	}
	if value, _, found := w.snapshotAt(now, c.edges.edgeReader(pair.Tail, pair.Head).load); !found || value != 5 || w.values != nil {
		t.Fatalf("cold bucket rollback scan returned %v %v", value, found)
	}
	if _, _, found, cold := c.vertices.PeekResident("x"); !found || !cold {
		t.Fatal("startup retained the live vertex payload")
	}
	if err := db.WithCommittedSnapshot(func(g uint64, s *tarp.Snapshot) error {
		checkIncoming(g, s, pair)
		watermark, err := graphstore.VertexExpiryWatermark(t.Context(), s, g)
		if err != nil || !watermark.Equal(deadline) {
			t.Fatalf("live sweep expiry watermark = %v, %v", watermark, err)
		}
		if _, found, err := rows.GetVertex(s, g, "tick"); found || err != nil {
			t.Fatalf("swept vertex found=%v err=%v", found, err)
		}
		for _, key := range []string{"startup", "tick"} {
			f, found, err := rows.GetFloor(s, g, graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: key})
			if err != nil || !found || f.HLC != old {
				t.Fatalf("floor for %q = %+v, %v, %v", key, f, found, err)
			}
		}
		if _, found, err := rows.GetFloor(s, g, floor); found || err != nil {
			t.Fatalf("expired contribution tombstone found=%v err=%v", found, err)
		}
		e, found, err := rows.GetEdge(s, g, pair)
		if err != nil || !found || e != (graphstore.Edge{LastOrdinal: 8}) {
			t.Fatalf("edge = %+v, %v, %v", e, found, err)
		}
		var ordinals []uint64
		for entry, err := range rows.Sources(t.Context(), s, g, pair) {
			if err != nil {
				return err
			}
			if entry.ID.IsReset() && entry.Source.Weight != 1 {
				t.Fatalf("reset weight = %v", entry.Source.Weight)
			}
			ordinals = append(ordinals, entry.ID.Ordinal)
		}
		if len(ordinals) != 2 || ordinals[0] != 0 || ordinals[1] != 8 {
			t.Fatalf("surviving ordinals %v", ordinals)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if applied, value := w.addWithExpirationContribHLCAt(2, time.Time{}, ContribID{}, hlc.Timestamp{}, now, c.edges.edgeReader(pair.Tail, pair.Head).load); !applied || value != 7 {
		t.Fatalf("add on reopened bucket = %v, %v", applied, value)
	}
	e, sources := storageEdge(w)
	if e.LastOrdinal != 9 || sources[graphstore.SourceID{Ordinal: 9}].Weight != 2 {
		t.Fatalf("lost source high-water mark: %+v %+v", e, sources)
	}
}

func TestOnlineStorageStructuralExpiryRechecksEndpoint(t *testing.T) {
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
	pair := graphstore.EdgeKey[string]{Tail: "tail", Head: "head"}
	const missing = "missing"
	dangling := graphstore.EdgeKey[string]{Tail: missing, Head: "head"}
	if err := db.UpdateRows(ctx, func(g uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return errors.Join(
			rows.PutVertex(w, g, "head", graphstore.Vertex[string]{}),
			rows.PutEdge(w, g, pair, graphstore.Edge{LastOrdinal: 3}),
			rows.PutSource(w, g, pair, graphstore.SourceID{Ordinal: 1}, graphstore.Source{Weight: 2}),
			rows.PutSource(w, g, pair, graphstore.SourceID{Ordinal: 3}, graphstore.Source{Weight: 3}),
			putTestResetEdge(rows, w, g, dangling, graphstore.Edge{}, graphstore.Source{Weight: 1}),
		)
	}); err != nil {
		t.Fatal(err)
	}
	if err := rows.BuildSourceOrder(ctx, db); err != nil {
		t.Fatal(err)
	}
	c := NewGraphCacheWithStaging[string, string](time.Hour)
	view, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(c.RestoreStorage(ctx, rows, view), view.Close(), c.CompleteStorageRecovery(ctx)); err != nil {
		t.Fatal(err)
	}
	c.SetGCEdgeBudget(1)
	calls := 0
	gate := func(commit func() error) error {
		calls++
		if calls == 2 {
			// This simulates a foreground endpoint restoration after candidate
			// discovery. Its whole Edge and both sibling Sources must survive.
			if err := db.UpdateRows(ctx, func(g uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				return rows.PutVertex(w, g, "tail", graphstore.Vertex[string]{Value: "renewed"})
			}); err != nil {
				return err
			}
		}
		return commit()
	}
	now := time.Unix(1000, 0)
	if _, _, n, err := c.reclaimOnlineStorage(ctx, gate, now); err != nil || n != 1 || calls != 1 || c.GCSweepBacklog() != 1 {
		t.Fatalf("first tail n=%d gates=%d backlog=%d err=%v", n, calls, c.GCSweepBacklog(), err)
	}
	if _, _, n, err := c.reclaimOnlineStorage(ctx, gate, now); err != nil || n != 0 || calls != 2 || c.GCSweepBacklog() != 0 {
		t.Fatalf("renewed tail n=%d gates=%d backlog=%d err=%v", n, calls, c.GCSweepBacklog(), err)
	}
	if err := db.WithCommittedSnapshot(func(g uint64, snap *tarp.Snapshot) error {
		if _, found, err := rows.GetEdge(snap, g, dangling); found || err != nil {
			t.Fatalf("dangling edge present=%t err=%v", found, err)
		}
		for _, ordinal := range []uint64{1, 3} {
			if _, found, err := rows.GetSource(snap, g, pair, graphstore.SourceID{Ordinal: ordinal}); !found || err != nil {
				t.Fatalf("renewed Source %d present=%t err=%v", ordinal, found, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, n, err := c.reclaimOnlineStorage(ctx, gate, now); err != nil || n != 0 || calls != 2 {
		t.Fatalf("no-work tick n=%d gates=%d err=%v", n, calls, err)
	}
}

func TestOnlineStorageExpiryErrorOutcomes(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, test := range []struct {
		name  string
		err   error
		fence bool
	}{
		{name: "busy staged admission", err: &tarp.OpError{Outcome: tarp.NotApplied, Err: tarp.ErrBusy}},
		{name: "space staged admission", err: &tarp.OpError{Outcome: tarp.NotApplied, Err: tarp.ErrNoSpace}},
		{name: "space without outcome", err: tarp.ErrNoSpace, fence: true},
		{name: "configured space admission", err: &tarp.OpError{Outcome: tarp.NotApplied, Err: scratch.ErrVolumeBudget}},
		{name: "configured space without outcome", err: scratch.ErrVolumeBudget, fence: true},
		{name: "unhealthy space failure", err: errors.Join(tarp.ErrUnhealthy, &tarp.OpError{Outcome: tarp.NotApplied, Err: tarp.ErrNoSpace}), fence: true},
		{name: "committed space failure", err: &tarp.OpError{Outcome: tarp.Committed, Err: tarp.ErrNoSpace}, fence: true},
		{name: "uncertain space failure", err: &tarp.OpError{Outcome: tarp.Unknown, Err: tarp.ErrNoSpace}, fence: true},
		{name: "healthy cancellation", err: ctx.Err()},
		{name: "unhealthy cancellation", err: errors.Join(tarp.ErrUnhealthy, ctx.Err()), fence: true},
		{name: "uncertain outcome", err: &tarp.OpError{Outcome: tarp.Unknown, Err: tarp.ErrBusy}, fence: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := &GraphCache[string, string]{storage: &storageResidency[string, string]{}}
			if err := c.onlineStorageError(ctx, test.err); err != test.err {
				t.Fatalf("online storage error = %v, want %v", err, test.err)
			}
			if err := c.StorageError(); (err != nil) != test.fence {
				t.Fatalf("fenced = %v, want %t", err, test.fence)
			}
		})
	}
}

type expiryRetryKeyCodec struct {
	tarp.StringCodec
	encodeErr error
}

func (c *expiryRetryKeyCodec) Encode(key string) ([]byte, error) {
	if c.encodeErr != nil {
		return nil, c.encodeErr
	}
	return c.StringCodec.Encode(key)
}

func TestOnlineStorageExpiryResumesAfterDefiniteNoSpace(t *testing.T) {
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	codec := new(expiryRetryKeyCodec)
	rows, err := graphstore.NewRows[string, string](codec, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(7000, 0).UTC()
	deadline := now.Add(time.Minute)
	vertex := graphstore.Vertex[string]{Value: "value", Expiration: deadline}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		if err := rows.PutVertex(w, gen, "finite", vertex); err != nil {
			return err
		}
		return rows.PutVertex(w, gen, "permanent", graphstore.Vertex[string]{Value: "unaffected"})
	}); err != nil {
		t.Fatal(err)
	}
	graph := NewGraphCacheWithStaging[string, string](0)
	graph.applicationClock = func() time.Time { return now }
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		return graph.RestoreStorage(ctx, rows, view)
	}); err != nil {
		t.Fatal(err)
	}
	if err := graph.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	checkVertex := func(view *graphstore.ReadView, present bool) {
		t.Helper()
		got, found, err := rows.GetVertex(view.Snapshot, view.Generation, "finite")
		if err != nil || found != present || present && got != vertex {
			t.Fatalf("finite Vertex = %+v/%t/%v, expected present=%t", got, found, err, present)
		}
	}
	now = deadline
	result, err := graph.reclaimOnlineStorageTurn(ctx, storageMaintenance{run: func(commit func() error) error {
		// Inject the pre-publication storage result during expiry preparation.
		codec.encodeErr = &tarp.OpError{Outcome: tarp.NotApplied, Err: tarp.ErrNoSpace}
		defer func() { codec.encodeErr = nil }()
		return commit()
	}}, now, onlineExpiryTurnPages)
	if !errors.Is(err, tarp.ErrNoSpace) || result.vertices != 0 || graph.StorageError() != nil || db.CommittedRevision() != old.Revision {
		t.Fatalf("rejected expiry = %+v/%v, fence=%v, revision=%d/%d", result, err, graph.StorageError(), db.CommittedRevision(), old.Revision)
	}
	checkVertex(old, true)
	if got, found, err := graph.ReadVertex("permanent"); err != nil || !found || got != "unaffected" {
		t.Fatalf("serving read after rejected expiry = %q/%t/%v", got, found, err)
	}
	maintenance := func(commit func() error) error { return commit() }
	if expired, _, _, err := graph.reclaimOnlineStorage(ctx, maintenance, now); err != nil || expired != 1 {
		t.Fatalf("retry expiry = %d/%v", expired, err)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		checkVertex(view, false)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	checkVertex(old, true)
}

func TestOnlineStorageStructuralExpiryResumesAfterDefiniteNoSpace(t *testing.T) {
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
	codec := new(expiryRetryKeyCodec)
	rows, err := graphstore.NewRows[string, string](codec, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(7000, 0).UTC()
	deadline, nextDeadline := now.Add(time.Minute), now.Add(2*time.Minute)
	keys := []graphstore.EdgeKey[string]{
		{Tail: "a", Head: "h"}, {Tail: "a", Head: "z"},
		{Tail: "b", Head: "h"}, {Tail: "c", Head: "h"},
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		for _, key := range []string{"a", "h", "z"} {
			if err := rows.PutVertex(w, gen, key, graphstore.Vertex[string]{Value: key}); err != nil {
				return err
			}
		}
		for i, key := range keys {
			source := graphstore.Source{Weight: 1}
			if i == 1 {
				source.Weight = 0
			}
			if err := putTestResetEdge(rows, w, gen, key, graphstore.Edge{}, source); err != nil {
				return err
			}
		}
		return errors.Join(
			rows.PutVertex(w, gen, "finite", graphstore.Vertex[string]{Expiration: deadline}),
			rows.PutVertex(w, gen, "later", graphstore.Vertex[string]{Expiration: nextDeadline}),
		)
	}); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(db.EnsureTombstoneDeadlines(ctx), rows.EnsureSourceOrder(ctx, db),
		rows.EnsureIncomingEdgeIndex(ctx, db), db.EnsureTopologyStats(ctx)); err != nil {
		t.Fatal(err)
	}
	graph := NewGraphCacheWithStaging[string, string](0)
	graph.applicationClock = func() time.Time { return now }
	EnableStorageKeyPrefixIndex(graph)
	if err := graph.EnableDurableContributionTombstoneRecovery(); err != nil {
		t.Fatal(err)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		return graph.RestoreGraphOnlyStorageWithConnectedOmission(ctx, rows, view)
	}); err != nil {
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
		t.Fatal("startup did not elect durable Edge topology")
	}
	graph.SetGCEdgeBudget(3)
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := old.Close(); err != nil {
			t.Error(err)
		}
	}()
	assertCut := func(view *graphstore.ReadView, present []bool, finite, later bool) {
		t.Helper()
		for i, key := range keys {
			if !present[i] {
				if err := rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, key); err != nil {
					t.Fatalf("Edge %v is still selected: %v", key, err)
				}
				continue
			}
			want := float32(1)
			if i == 1 {
				want = 0
			}
			source, found, err := rows.GetSelectedSource(ctx, view, key, graphstore.SourceID{})
			if err != nil || !found || source.Weight != want {
				t.Fatalf("Edge %v lost its Source: %+v/%t/%v", key, source, found, err)
			}
		}
		for key, want := range map[string]bool{"finite": finite, "later": later} {
			if _, found, err := rows.GetVertex(view.Snapshot, view.Generation, key); err != nil || found != want {
				t.Fatalf("Vertex %q = %t/%v, want %t", key, found, err, want)
			}
		}
	}
	checkSelected := func(present []bool, finite, later bool) {
		t.Helper()
		if err := db.WithReadView(func(view *graphstore.ReadView) error {
			assertCut(view, present, finite, later)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	now = deadline
	rejected := old.Revision + 2 // The primary Vertex and first structural Edge have committed.
	maintenance := storageMaintenance{ownsSettledGraph: true, run: func(commit func() error) error {
		if db.CommittedRevision() == rejected {
			codec.encodeErr = &tarp.OpError{Outcome: tarp.NotApplied, Err: tarp.ErrNoSpace}
			defer func() { codec.encodeErr = nil }()
		}
		return commit()
	}}
	for attempt := range 2 {
		if attempt == 1 {
			now = nextDeadline
		}
		if _, _, _, err := graph.reclaimOnlineStorageWithOwner(ctx, maintenance, now); !errors.Is(err, tarp.ErrNoSpace) ||
			graph.StorageError() != nil || db.CommittedRevision() != rejected {
			t.Fatalf("structural refusal = %v, fault=%v, revision=%d/%d", err, graph.StorageError(), db.CommittedRevision(), rejected)
		}
		checkSelected([]bool{true, false, true, true}, false, true)
		if !graph.hasPendingOnlineExpiry() || graph.LastGCSweepStats() != (GCSweepStats{}) || graph.GCSweepBacklog() != 2 {
			t.Fatalf("refusal settled an unfinished sweep: %+v, backlog=%d", graph.LastGCSweepStats(), graph.GCSweepBacklog())
		}
	}
	maintenance.run = func(commit func() error) error { return commit() }
	if vertices, zero, dangling, err := graph.reclaimOnlineStorageWithOwner(ctx, maintenance, now); err != nil ||
		vertices != 1 || zero != 1 || dangling != 2 {
		t.Fatalf("resumed sweep = %d Vertex/%d zero/%d dangling: %v", vertices, zero, dangling, err)
	}
	if stats := graph.LastGCSweepStats(); stats.ScannedTails != 3 || stats.ScannedEdges != 4 || stats.BacklogTails != 0 {
		t.Fatalf("resumed sweep rescanned settled work or skipped a candidate: %+v", stats)
	}
	checkSelected([]bool{true, false, false, false}, false, true)
	if vertices, zero, dangling, err := graph.reclaimOnlineStorageWithOwner(ctx, maintenance, now); err != nil ||
		vertices != 1 || zero != 0 || dangling != 0 {
		t.Fatalf("next sweep = %d Vertex/%d zero/%d dangling: %v", vertices, zero, dangling, err)
	}
	checkSelected([]bool{true, false, false, false}, false, false)
	assertCut(old, []bool{true, true, true, true}, true, true)
}

func TestStoredVertexTombstoneExpiryPreservesColdClockMembership(t *testing.T) {
	for _, mode := range []string{"serving-online", "serving-standalone", "standalone"} {
		t.Run(mode, func(t *testing.T) {
			ctx, dir := t.Context(), t.TempDir()
			node := hlc.NodeID{1}
			db, err := graphstore.Open(ctx, dir, node)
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
			now := time.Unix(5000, 0).UTC()
			d4Deadline, ttl := now.Add(time.Minute), now.Add(time.Hour)
			tombstone := graphstore.Floor{HLC: hlc.Timestamp{WallNs: 1}, Expiration: d4Deadline}
			clock := hlc.Timestamp{WallNs: 2}
			key := graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: "clocked"}
			zero := graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: "clockless"}
			barrier := graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: "barrier"}
			err = db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				return errors.Join(
					rows.PutVertex(w, gen, key.Key, graphstore.Vertex[string]{Value: "kept", Expiration: ttl, HLC: clock}),
					rows.PutVertex(w, gen, zero.Key, graphstore.Vertex[string]{Value: "unclocked", Expiration: ttl}),
					rows.PutFloor(w, gen, key, tombstone),
					rows.PutFloor(w, gen, zero, tombstone),
					rows.PutFloor(w, gen, barrier, graphstore.Floor{HLC: clock}),
					rows.PutFloor(w, gen, graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: barrier.Key}, tombstone),
				)
			})
			if err != nil {
				t.Fatal(err)
			}
			restore := func(db *graphstore.DB) *GraphCache[string, string] {
				t.Helper()
				c := NewGraphCacheWithStaging[string, string](0)
				c.applicationClock = func() time.Time { return now }
				if mode != "standalone" {
					if err := db.EnsureVertexTombstoneDeadlines(ctx); err != nil {
						t.Fatal(err)
					}
				}
				view, err := db.Read()
				if err != nil {
					t.Fatal(err)
				}
				restoreRows := c.RestoreStorageForServing
				if mode == "standalone" {
					restoreRows = c.RestoreStorage
				}
				if err := errors.Join(restoreRows(ctx, rows, view), view.Close()); err != nil {
					t.Fatal(err)
				}
				if err := c.CompleteStorageRecovery(ctx); err != nil {
					t.Fatal(err)
				}
				if mode != "standalone" && c.vertexCausalBarriers != nil {
					t.Fatal("serving recovery materialized the settled barrier")
				}
				if mode != "standalone" {
					if err := c.CertifyStorageVertexTombstones(ctx); err != nil {
						t.Fatal(err)
					}
				}
				return c
			}
			c := restore(db)
			pin, err := db.Read()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := pin.Close(); err != nil {
					t.Error(err)
				}
			})
			if _, _, present, cold := c.vertices.PeekResident(key.Key); !present || !cold || c.VertexHLCCount() != 0 {
				t.Fatal("fixture did not recover the acknowledged Vertex without a resident clock")
			}
			before := c.CausalMetadataStats()
			applied := c.AppliedVertexTombstoneWitness()
			if applied.Certified() != (mode != "standalone") {
				t.Fatalf("unexpected D4 ownership for %s", mode)
			}
			if applied.Certified() && (!c.durableVertexTombstones.active || c.durableVertexTombstones.count != 3 ||
				c.vertexTombstoneDeadlines.entries != nil || c.vertexTombstoneDeadlines.positions != nil) {
				t.Fatal("certified D4 restored per-row deadline state")
			}
			if before.VertexEntries != 3 || !before.OldestVertexRetentionDeadline.Equal(d4Deadline) {
				t.Fatalf("initial causal stats = %+v", before)
			}
			checkBefore := func() {
				t.Helper()
				if got := c.CausalMetadataStats(); got != before {
					t.Fatalf("rejected expiry changed causal stats: %+v → %+v", before, got)
				}
				if got := c.AppliedVertexTombstoneWitness(); got != applied {
					t.Fatal("uncommitted expiry changed the applied D4 witness")
				}
				if err := db.WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
					got, found, err := rows.GetFloor(snap, gen, key)
					if err != nil || !found || got != tombstone {
						t.Fatalf("rejected expiry changed the same durable D4: %+v/%t/%v", got, found, err)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			gate := func(commit func() error) error { return commit() }
			now = d4Deadline.Add(-time.Nanosecond)
			if mode == "serving-online" {
				if _, _, _, err := c.reclaimOnlineStorage(ctx, gate, now); err != nil {
					t.Fatal(err)
				}
				checkBefore()
				now = d4Deadline
				cancelled, cancel := context.WithCancel(ctx)
				abort := func(commit func() error) error {
					cancel()
					return commit()
				}
				if _, _, _, err := c.reclaimOnlineStorage(cancelled, abort, now); !errors.Is(err, context.Canceled) {
					t.Fatalf("expiry writer cancellation = %v", err)
				}
				checkBefore()
				if _, _, _, err := c.reclaimOnlineStorage(ctx, gate, now); err != nil {
					t.Fatal(err)
				}
			} else {
				if _, _, _, err := c.flushWatchTick(ctx, now); err != nil {
					t.Fatal(err)
				}
				checkBefore()
				now = d4Deadline
				c.flushAt(now)
				checkBefore()
				if err := c.flushStorage(ctx, now); err != nil {
					t.Fatal(err)
				}
			}

			now = d4Deadline.Add(-time.Second)
			after := c.CausalMetadataStats()
			if applied.Certified() {
				if err := db.WithReadView(func(view *graphstore.ReadView) error {
					want, err := view.VertexTombstoneWitness(ctx)
					if err != nil || want == applied || c.AppliedVertexTombstoneWitness() != want {
						t.Fatalf("committed expiry D4 publication = %+v, want %+v/%v", c.AppliedVertexTombstoneWitness(), want, err)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			if mode != "standalone" && c.vertexCausalBarriers != nil {
				t.Fatal("D4 expiry materialized the surviving settled D3")
			}
			if after.VertexEntries != 2 || !after.OldestVertexRetentionDeadline.IsZero() ||
				after.VertexEntriesHighWater != before.VertexEntriesHighWater || c.VertexHLCCount() != 0 {
				t.Fatalf("expiry removed the surviving cold causal membership: %+v", after)
			}
			if applied.Certified() && (c.durableVertexTombstones.count != 0 ||
				c.vertexTombstoneDeadlines.entries != nil || c.vertexTombstoneDeadlines.positions != nil) {
				t.Fatal("certified D4 expiry retained heap membership")
			}
			if old, found, err := rows.GetFloor(pin.Snapshot, pin.Generation, key); err != nil || !found || old != tombstone {
				t.Fatalf("prior pin lost original D4: %+v/%t/%v", old, found, err)
			}
			if err := pin.Close(); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			reopenedDB, err := graphstore.OpenExisting(ctx, dir, node)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := reopenedDB.Close(); err != nil {
					t.Error(err)
				}
			})
			reopened := restore(reopenedDB)
			got := reopened.CausalMetadataStats()
			if got.VertexEntries != after.VertexEntries || got.VertexEstimatedBytes != after.VertexEstimatedBytes ||
				!got.OldestVertexRetentionDeadline.IsZero() || len(reopened.vertexTombstones) != 0 ||
				reopened.VertexHLCCount() != 0 {
				t.Fatalf("clock rollback and reopen changed membership: serving %+v, reopened %+v", after, got)
			}
			if err := reopenedDB.WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
				meta, found, err := rows.GetVertexMetadata(snap, gen, key.Key)
				if err != nil || !found || meta.HLC != clock || !meta.Expiration.Equal(ttl) {
					t.Fatalf("reopened cold clock = %+v/%t/%v", meta, found, err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if value, found, err := reopened.vertices.GetAtChecked(key.Key, now); err != nil || !found || value != "kept" {
				t.Fatalf("surviving Vertex after restart = %q/%t/%v", value, found, err)
			}
		})
	}
}

func TestOnlineStorageStructuralExpiryUsesPinnedTailCensus(t *testing.T) {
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
	edges := []graphstore.EdgeKey[string]{{Tail: "a", Head: "x"}, {Tail: "a", Head: "y"}, {Tail: "b", Head: "y"}, {Tail: "c", Head: "y"}}
	if err := db.UpdateRows(ctx, func(g uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		for _, edge := range edges {
			if err := putTestResetEdge(rows, w, g, edge, graphstore.Edge{}, graphstore.Source{Weight: 1}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := rows.BuildSourceOrder(ctx, db); err != nil {
		t.Fatal(err)
	}
	graph := NewGraphCacheWithStaging[string, string](time.Hour)
	graph.RetainDanglingEdgeHistory()
	view, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(graph.RestoreStorage(ctx, rows, view), view.Close()); err != nil {
		t.Fatal(err)
	}
	graph.SetGCEdgeBudget(1)
	check := func(t *testing.T) {
		unexpectedWrite := func(func() error) error {
			t.Fatal("nonzero retained Edge unexpectedly needed structural pruning")
			return nil
		}
		for i, want := range []struct{ backlog, edges int }{{2, 2}, {1, 1}, {0, 1}} {
			var stats GCSweepStats
			for {
				zero, dangling, more, err := graph.reclaimStoredStructuralEdges(ctx, storageMaintenance{run: unexpectedWrite}, time.Unix(100, 0), &stats)
				if err != nil || zero != 0 || dangling != 0 {
					t.Fatalf("step %d: pruned %d/%d, err %v", i, zero, dangling, err)
				}
				if !more {
					break
				}
			}
			if stats.BacklogTails != want.backlog || stats.ScannedTails != 1 || stats.ScannedEdges != want.edges {
				t.Fatalf("step %d: stats %+v", i, stats)
			}
		}
	}
	t.Run("UncertifiedCompleteProjection", check)
	if err := graph.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	for _, edge := range edges {
		if before, _, _ := graph.edges.delete(edge.Tail, edge.Head); before == nil {
			t.Fatalf("missing setup bucket %+v", edge)
		}
	}
	t.Run("CertifiedWithoutDescriptors", check)
}

func TestOnlineStorageStructuralExpiryYieldsWithinOneTail(t *testing.T) {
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
	const largeTail = structuralExpiryTurnEdges + 7
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		for i := range largeTail {
			key := graphstore.EdgeKey[string]{Tail: "a", Head: fmt.Sprintf("%04d", i)}
			if err := putTestResetEdge(rows, w, gen, key, graphstore.Edge{}, graphstore.Source{Weight: 1}); err != nil {
				return err
			}
		}
		last := graphstore.EdgeKey[string]{Tail: "z", Head: "last"}
		return putTestResetEdge(rows, w, gen, last, graphstore.Edge{}, graphstore.Source{Weight: 1})
	}); err != nil {
		t.Fatal(err)
	}
	if err := rows.BuildSourceOrder(ctx, db); err != nil {
		t.Fatal(err)
	}
	graph := NewGraphCacheWithStaging[string, string](time.Hour)
	graph.RetainDanglingEdgeHistory()
	view, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(graph.RestoreStorage(ctx, rows, view), view.Close()); err != nil {
		t.Fatal(err)
	}
	if err := graph.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	maintenance := func(apply func() error) error { return apply() }
	now := time.Unix(100, 0)
	for _, budget := range []int{0, 1} {
		t.Run(fmt.Sprint(budget), func(t *testing.T) {
			graph.SetGCEdgeBudget(budget)
			wantEdges := largeTail + 1
			if budget > 0 {
				wantEdges = largeTail
			}
			var scanned int
			var yielded bool
			for turns := 0; ; turns++ {
				if turns > largeTail+20 {
					t.Fatal("structural sweep did not finish")
				}
				result, err := graph.reclaimOnlineStorageTurn(ctx, storageMaintenance{run: maintenance}, now, onlineExpiryTurnPages)
				if err != nil {
					t.Fatal(err)
				}
				var stats GCSweepStats
				if result.more {
					stats = graph.storage.onlineExpiry.stats
					yielded = yielded || stats.ScannedEdges > 0
				} else {
					stats = graph.gcLastSweep
				}
				if step := stats.ScannedEdges - scanned; step < 0 || step > structuralExpiryTurnEdges {
					t.Fatalf("turn %d scanned %d Edge rows", turns, step)
				}
				scanned = stats.ScannedEdges
				if !result.more {
					if !yielded || scanned != wantEdges || stats.ZeroRemoved != 0 || stats.DanglingRemoved != 0 {
						t.Fatalf("completed structural sweep = %+v, yielded=%v", stats, yielded)
					}
					if budget > 0 && (stats.ScannedTails != 1 || stats.BacklogTails != 1) {
						t.Fatalf("continuation counted the same tail twice: %+v", stats)
					}
					break
				}
			}
			if budget > 0 {
				if _, _, _, err := graph.reclaimOnlineStorage(ctx, maintenance, now); err != nil {
					t.Fatal(err)
				}
				stats := graph.gcLastSweep
				if stats.ScannedTails != 1 || stats.ScannedEdges != 1 || stats.BacklogTails != 0 {
					t.Fatalf("next tail = %+v", stats)
				}
			}
		})
	}
}

type structuralHeaderProbeCodec struct {
	tarp.StringCodec
	laterDecodes int
}

func (c *structuralHeaderProbeCodec) Decode(data []byte) (string, error) {
	key, err := c.StringCodec.Decode(data)
	if key == "later" {
		c.laterDecodes++
	}
	return key, err
}

func TestOnlineStructuralExpiryAdmitsHeadersBeforeDecoding(t *testing.T) {
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	codec := new(structuralHeaderProbeCodec)
	rows, err := graphstore.NewRows[string, string](codec, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	// The physical key escapes each NUL. This one valid key exceeds the
	// 1 MiB header-turn allowance by itself, regardless of the time target.
	wide := graphstore.EdgeKey[string]{Tail: "a", Head: "a" + strings.Repeat("\x00", 1<<19)}
	later := graphstore.EdgeKey[string]{Tail: wide.Tail, Head: "later"}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return errors.Join(
			putTestResetEdge(rows, w, gen, wide, graphstore.Edge{}, graphstore.Source{}),
			putTestResetEdge(rows, w, gen, later, graphstore.Edge{}, graphstore.Source{Weight: 1}),
			rows.MarkSourceOrder(w, gen),
		)
	}); err != nil {
		t.Fatal(err)
	}
	graph := NewGraphCacheWithStaging[string, string](time.Hour)
	graph.RetainDanglingEdgeHistory()
	base, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(graph.RestoreStorage(ctx, rows, base), base.Close()); err != nil {
		t.Fatal(err)
	}
	if err := graph.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	pin, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pin.Close() })
	codec.laterDecodes = 0
	gate := storageMaintenance{run: func(apply func() error) error { return apply() }, ownsSettledGraph: true}
	var stats GCSweepStats
	at := time.Unix(100, 0).UTC()
	zero, dangling, more, err := graph.reclaimStoredStructuralEdges(ctx, gate, at, &stats)
	if err != nil || !more || zero != 1 || dangling != 0 || stats.ScannedEdges != 1 || codec.laterDecodes != 0 {
		t.Fatalf("wide header turn = %d/%d/%t/%v stats=%+v, next key decoded %d times",
			zero, dangling, more, err, stats, codec.laterDecodes)
	}
	if _, found, err := rows.GetEdge(pin.Snapshot, pin.Generation, wide); err != nil || !found {
		t.Fatalf("old pin lost wide Edge: %t/%v", found, err)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		return rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, wide)
	}); err != nil {
		t.Fatalf("wide Edge did not retire on the selected cut: %v", err)
	}
	zero, dangling, more, err = graph.reclaimStoredStructuralEdges(ctx, gate, at, &stats)
	if err != nil || more || zero != 0 || dangling != 0 || stats.ScannedEdges != 2 || stats.ScannedTails != 1 || codec.laterDecodes == 0 {
		t.Fatalf("resumed header turn = %d/%d/%t/%v stats=%+v, next key decoded %d times",
			zero, dangling, more, err, stats, codec.laterDecodes)
	}
}

func TestOnlineStructuralExpirySharesSourceWorkAcrossEdges(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		codec := new(expiryRetryKeyCodec)
		rows, err := graphstore.NewRows[string, string](codec, tarp.StringCodec{})
		if err != nil {
			t.Fatal(err)
		}
		// Both headers and the two seek setups fit with the first Source
		// pair. Reading the second ordered key and primary crosses 1 MiB.
		suffix := strings.Repeat("\x00", 45<<10)
		first := graphstore.EdgeKey[string]{Tail: "tail", Head: "a" + suffix}
		later := graphstore.EdgeKey[string]{Tail: "tail", Head: "b" + suffix}
		stamp := hlc.Timestamp{WallNs: 4}
		if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
			for _, key := range []string{first.Tail, first.Head, later.Head} {
				if err := rows.PutVertex(w, gen, key, graphstore.Vertex[string]{}); err != nil {
					return err
				}
			}
			return errors.Join(
				putTestResetEdge(rows, w, gen, first, graphstore.Edge{}, graphstore.Source{Weight: 1}),
				putTestResetEdge(rows, w, gen, later, graphstore.Edge{HLC: stamp}, graphstore.Source{HLC: stamp}),
				rows.MarkSourceOrder(w, gen),
			)
		}); err != nil {
			t.Fatal(err)
		}
		graph := NewGraphCacheWithStaging[string, string](time.Hour)
		if err := db.WithReadView(func(view *graphstore.ReadView) error {
			return graph.RestoreStorage(ctx, rows, view)
		}); err != nil {
			t.Fatal(err)
		}
		if err := graph.CompleteStorageRecovery(ctx); err != nil {
			t.Fatal(err)
		}
		old, err := db.Read()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = old.Close() })
		writes := 0
		refuse := true
		gate := storageMaintenance{ownsSettledGraph: true, run: func(apply func() error) error {
			writes++
			if refuse {
				codec.encodeErr = &tarp.OpError{Outcome: tarp.NotApplied, Err: tarp.ErrNoSpace}
				defer func() { codec.encodeErr = nil }()
			}
			return apply()
		}}
		at, before := time.Now(), db.CommittedRevision()
		floor := graphstore.FloorKey[string]{Kind: graphstore.EdgeBarrier, Tail: later.Tail, Head: later.Head}
		checkRetained := func(view *graphstore.ReadView) error {
			if source, found, err := rows.GetSource(view.Snapshot, view.Generation, later, graphstore.SourceID{}); err != nil || !found || source.HLC != stamp {
				t.Fatalf("pending Edge lost its Source: %v/%t/%v", source, found, err)
			}
			if _, found, err := rows.GetFloor(view.Snapshot, view.Generation, floor); err != nil || found {
				t.Fatalf("D3 published before its retirement: %t/%v", found, err)
			}
			return nil
		}
		checkUnsettled := func() {
			t.Helper()
			if cursor := graph.storage.structuralCursor; !cursor.hasAfter || cursor.after != first || cursor.probe.active {
				t.Fatal("turn did not keep the later Edge as the next candidate")
			}
			if err := db.WithReadView(checkRetained); err != nil {
				t.Fatal(err)
			}
		}
		var stats GCSweepStats
		zero, dangling, more, err := graph.reclaimStoredStructuralEdges(ctx, gate, at, &stats)
		if err != nil || !more || zero != 0 || dangling != 0 || writes != 0 || stats.ScannedEdges != 1 || db.CommittedRevision() != before {
			t.Fatalf("first nested turn = %d/%d/%t/%v; stats=%+v; revision=%d -> %d",
				zero, dangling, more, err, stats, before, db.CommittedRevision())
		}
		checkUnsettled()
		zero, dangling, more, err = graph.reclaimStoredStructuralEdges(ctx, gate, at, &stats)
		if !errors.Is(err, tarp.ErrNoSpace) || graph.StorageError() != nil || !more ||
			zero != 0 || dangling != 0 || writes != 1 || stats.ScannedEdges != 1 || db.CommittedRevision() != before {
			t.Fatalf("refused nested turn = %d/%d/%t/%v; stats=%+v; revision=%d", zero, dangling, more, err, stats, db.CommittedRevision())
		}
		checkUnsettled()
		refuse = false
		zero, dangling, more, err = graph.reclaimStoredStructuralEdges(ctx, gate, at, &stats)
		if err != nil || more || zero != 1 || dangling != 0 || writes != 2 || stats.ScannedEdges != 2 ||
			stats.ScannedTails != 1 || db.CommittedRevision() != before+1 {
			t.Fatalf("resumed nested turn = %d/%d/%t/%v; stats=%+v; revision=%d -> %d",
				zero, dangling, more, err, stats, before, db.CommittedRevision())
		}
		if err := db.WithReadView(func(view *graphstore.ReadView) error {
			if err := rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, later); err != nil {
				return err
			}
			if found, ok, err := rows.GetFloor(view.Snapshot, view.Generation, floor); err != nil || !ok || found.HLC != stamp {
				t.Fatalf("resumed retirement lost the Edge D3: %v/%t/%v", found, ok, err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := checkRetained(old); err != nil {
			t.Fatal(err)
		}
	})
}

func TestStorageEdgeExpiryUsesExactRetirementEffect(t *testing.T) {
	for _, route := range []string{"primary", "structural", "startup", "owned primary with durable D3 and D4"} {
		t.Run(route, func(t *testing.T) {
			durableFloors := route == "owned primary with durable D3 and D4"
			for _, test := range []struct {
				name             string
				header, barrier  int64
				tombstone, drift bool
				wantBarrier      int64
			}{
				{name: "transfer watermark", header: 5, barrier: 2, tombstone: true, wantBarrier: 5},
				{name: "keep newer barrier", header: 5, barrier: 7, tombstone: true, wantBarrier: 7},
				{name: "keep barrier at zero watermark", barrier: 7, tombstone: true, wantBarrier: 7},
				{name: "zero watermark and floors"},
				{name: "refuse D3 drift", header: 5, barrier: 2, tombstone: true, drift: true},
			} {
				t.Run(test.name, func(t *testing.T) {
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
					start := time.Unix(1200, 0).UTC()
					expires := start.Add(time.Minute)
					key := graphstore.EdgeKey[string]{Tail: "tail", Head: "head"}
					barrierKey := graphstore.FloorKey[string]{Kind: graphstore.EdgeBarrier, Tail: key.Tail, Head: key.Head}
					tombstoneKey := graphstore.FloorKey[string]{Kind: graphstore.EdgeTombstone, Tail: key.Tail, Head: key.Head}
					stamp := func(n int64) hlc.Timestamp { return hlc.Timestamp{WallNs: n} }
					header := graphstore.Edge{HLC: stamp(test.header), LastOrdinal: 11}
					source := graphstore.Source{HLC: header.HLC, Weight: 1, Expiration: expires}
					if route == "structural" {
						source.Weight, source.Expiration = 0, time.Time{}
					}
					var tombstone graphstore.Floor
					if test.tombstone {
						tombstone = graphstore.Floor{HLC: stamp(3), Expiration: expires.Add(time.Hour)}
						if durableFloors {
							tombstone.Expiration = expires
						}
					}
					update := func(f func(uint64, graphstore.Writer) error) {
						t.Helper()
						if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, writer graphstore.Writer) error {
							return f(gen, writer)
						}); err != nil {
							t.Fatal(err)
						}
					}
					update(func(gen uint64, w graphstore.Writer) error {
						if test.barrier != 0 {
							if err := rows.PutFloor(w, gen, barrierKey, graphstore.Floor{HLC: stamp(test.barrier)}); err != nil {
								return err
							}
						}
						if test.tombstone {
							if err := rows.PutFloor(w, gen, tombstoneKey, tombstone); err != nil {
								return err
							}
						}
						return errors.Join(
							rows.PutVertex(w, gen, key.Tail, graphstore.Vertex[string]{}),
							rows.PutVertex(w, gen, key.Head, graphstore.Vertex[string]{}),
							putTestResetEdge(rows, w, gen, key, header, source),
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
					graph.applicationClock = func() time.Time { return start }
					if route == "startup" {
						graph.applicationClock = func() time.Time { return expires }
					}
					restore := graph.RestoreGraphOnlyStorageForServing
					if durableFloors {
						restore = func(ctx context.Context, rows *graphstore.Rows[string, string], view *graphstore.ReadView) error {
							return graph.restoreConnectedStorage(ctx, rows, view, 0)
						}
					}
					if err := restore(ctx, rows, old); err != nil {
						t.Fatal(err)
					}
					if route != "startup" {
						if err := graph.CompleteStorageRecovery(ctx); err != nil {
							t.Fatal(err)
						}
						if err := graph.CertifyStorageEdgeTombstones(ctx); err != nil {
							t.Fatal(err)
						}
						if durableFloors {
							if !graph.storage.omitsSettledEdgeBarriers || !graph.storage.omitsSettledEdgeTombstoneDeadlines ||
								graph.edgeCausalBarriers != nil || graph.edgeTombstoneDeadlines.entries != nil {
								t.Fatal("owned maintenance did not start on the durable Edge floor cut")
							}
						} else {
							graph.edgeCausalBarriers = nil
							graph.edgeTombstoneDeadlines = indexedCausalDeadlineHeap[EdgeKey[string], hlc.Timestamp]{}
						}
					}
					if test.drift {
						update(func(gen uint64, w graphstore.Writer) error {
							return rows.PutFloor(w, gen, barrierKey, graphstore.Floor{HLC: stamp(9)})
						})
					}
					if route == "startup" {
						err = graph.CompleteStorageRecovery(ctx)
					} else if durableFloors {
						for {
							var turn onlineStorageGCResult
							turn, err = graph.reclaimOnlineStorageTurn(ctx, storageMaintenance{
								run: func(commit func() error) error { return commit() }, ownsSettledGraph: true,
							}, expires, onlineExpiryTurnPages)
							if err != nil || !turn.more {
								break
							}
						}
					} else {
						_, _, _, err = graph.reclaimOnlineStorage(ctx, func(commit func() error) error { return commit() }, expires)
					}
					retained := tombstone
					if durableFloors && !test.drift {
						retained = graphstore.Floor{}
						if graph.edgeCausalBarriers != nil || graph.edgeTombstoneDeadlines.entries != nil {
							t.Fatal("owned expiry materialized settled Edge floors")
						}
					}
					if test.drift {
						if !errors.Is(err, graphstore.ErrInvalidRow) || !errors.Is(graph.StorageError(), graphstore.ErrInvalidRow) {
							t.Fatalf("unowned reclamation = %v, storage fault %v", err, graph.StorageError())
						}
					} else {
						if err != nil {
							t.Fatal(err)
						}
						if graph.edges.bucket(key.Tail, key.Head) != nil {
							t.Fatal("the retired Edge remains in the applied graph")
						}
						wantEntries := 1
						if test.wantBarrier == 0 && retained.HLC == (hlc.Timestamp{}) {
							wantEntries = 0
						}
						if stats := graph.CausalMetadataStats(); stats.EdgeEntries != wantEntries ||
							!stats.OldestEdgeRetentionDeadline.Equal(retained.Expiration) {
							t.Fatalf("causal union after retirement = %+v", stats)
						}
					}
					check := func(view *graphstore.ReadView, present bool, barrier int64, deadline graphstore.Floor) error {
						t.Helper()
						got, err := readStoredEdgeCausalPreimage(ctx, rows, view, key)
						want := edgeCausalPreimage{
							present: present, barrier: stamp(barrier),
							tombstone: tombstoneEntry{ts: deadline.HLC, expiration: deadline.Expiration},
						}
						if present {
							want.header = header
						}
						if err != nil || !got.equal(want) {
							t.Fatalf("Edge cut = %+v, %v, want %+v", got, err, want)
						}
						return nil
					}
					if err := check(old, true, test.barrier, tombstone); err != nil {
						t.Fatal(err)
					}
					before, present, err := rows.GetSource(old.Snapshot, old.Generation, key, graphstore.SourceID{})
					if err != nil || !present || !before.Equal(source) {
						t.Fatalf("old read pin lost the original Source: %+v/%t/%v", before, present, err)
					}
					if err := db.WithReadView(func(view *graphstore.ReadView) error {
						if test.drift {
							if route == "structural" {
								got, present, err := rows.GetSource(view.Snapshot, view.Generation, key, graphstore.SourceID{})
								if err != nil || !present || !got.Equal(source) {
									t.Fatalf("rejected structural writer removed its Source: %+v/%t/%v", got, present, err)
								}
							}
							return check(view, true, 9, tombstone)
						}
						return check(view, false, test.wantBarrier, retained)
					}); err != nil {
						t.Fatal(err)
					}
				})
			}
		})
	}
}

func TestOnlineEdgeRetirementUsesItsOriginalProjectionAfterSelection(t *testing.T) {
	ctx := t.Context()
	graph, db, rows := newStoredEdgeReadTestGraph(t, time.Time{}, nil)
	if err := graph.CertifyStorageEdgeTombstones(ctx); err != nil {
		t.Fatal(err)
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	key := graphstore.EdgeKey[string]{Tail: "a", Head: "b"}
	before, found, err := rows.GetEdge(old.Snapshot, old.Generation, key)
	if err != nil || !found {
		t.Fatalf("original Edge header = %+v/%t/%v", before, found, err)
	}

	graph.mu.Lock()
	defer graph.mu.Unlock()
	var projection onlineExpiryProjection[string]
	var effects graphstore.ExpiryEffects[string]
	expected := graph.AppliedTombstoneWitnesses()
	published, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
		if err := rows.DeleteSources(ctx, snap, w, gen, key); err != nil {
			return err
		}
		retired, err := rows.StageEdgeRetirement(ctx, snap, w, gen, key, before)
		if err != nil {
			return err
		}
		effects = graphstore.ExpiryEffects[string]{Edges: []graphstore.EdgeExpiry[string]{retired}}
		projection, err = graph.checkOnlineExpiryEffectsLocked(ctx, snap, gen, effects, true)
		return err
	}, nil, expected)
	if err != nil || len(projection.edgeRetirements) != 1 {
		t.Fatalf("selected Edge retirement proof count = %d/%v", len(projection.edgeRetirements), err)
	}
	original := graph.edges.bucket(key.Tail, key.Head)
	if got := projection.edgeRetirements[0]; got.projection != original || got.causal.before.header != before || got.causal.after.barrier != before.HLC {
		t.Fatalf("wrong retirement owner: %+v", got)
	}

	tail, head, found := graph.edges.lookupIDs(key.Tail, key.Head)
	if !found {
		t.Fatal("original Edge projection lost its endpoint IDs")
	}
	replace := func(bucket *weight) {
		graph.edges.mu.Lock()
		defer graph.edges.mu.Unlock()
		graph.edges.replaceBucketLocked(tail, head, bucket)
	}
	other := projectStoredBucket(before, original.fold)
	replace(other)
	if _, err := graph.installExpiryEffectsLocked(effects, projection); !errors.Is(err, graphstore.ErrInvalidRow) ||
		graph.edges.bucket(key.Tail, key.Head) != other {
		t.Fatalf("retirement consumed a different projection with the same header: %v", err)
	}

	replace(original)
	if removed, err := graph.installExpiryEffectsLocked(effects, projection); err != nil || removed != 1 ||
		graph.edges.bucket(key.Tail, key.Head) != nil {
		t.Fatalf("retirement could not consume its original projection: %d/%v", removed, err)
	}
	if err := graph.StorageEdgeTombstonesPublished(expected.Edge, published.Edge); err != nil {
		t.Fatal(err)
	}
	if got, found, err := rows.GetEdge(old.Snapshot, old.Generation, key); err != nil || !found || got != before {
		t.Fatalf("old pin header after retirement = %+v/%t/%v", got, found, err)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		if err := rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, key); err != nil {
			return err
		}
		floors, err := rows.ReadEdgeCausalFloors(ctx, view.Rows(), key)
		if err != nil || floors.Barrier != before.HLC {
			t.Fatalf("selected writer did not retain the original watermark: %+v/%v", floors, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestCertifiedEdgeDeadlineExpiryRejectsZeroClockHeaderDrift(t *testing.T) {
	for _, drift := range []bool{false, true} {
		t.Run(fmt.Sprintf("header drift %t", drift), func(t *testing.T) {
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
			now := time.Unix(1200, 0).UTC()
			at := now.Add(time.Minute)
			key := graphstore.EdgeKey[string]{Tail: "tail", Head: "head"}
			header := graphstore.Edge{LastOrdinal: 9}
			tombstone := graphstore.Floor{HLC: hlc.Timestamp{WallNs: 1}, Expiration: at}
			barrier := graphstore.Floor{HLC: hlc.Timestamp{WallNs: 3}}
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				return errors.Join(
					rows.PutVertex(w, gen, key.Tail, graphstore.Vertex[string]{}),
					rows.PutVertex(w, gen, key.Head, graphstore.Vertex[string]{}),
					rows.PutEdge(w, gen, key, header),
					rows.ReplaceSource(w, gen, key, graphstore.SourceID{ContribID: ContribID{1}}, nil,
						&graphstore.Source{HLC: hlc.Timestamp{WallNs: 4}, Weight: 1}),
					rows.PutFloor(w, gen, graphstore.FloorKey[string]{Kind: graphstore.EdgeBarrier, Tail: key.Tail, Head: key.Head}, barrier),
					rows.PutFloor(w, gen, graphstore.FloorKey[string]{Kind: graphstore.EdgeTombstone, Tail: key.Tail, Head: key.Head}, tombstone),
					rows.MarkSourceOrder(w, gen),
				)
			}); err != nil {
				t.Fatal(err)
			}
			if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
				t.Fatal(err)
			}
			pin, err := db.Read()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = pin.Close() })
			graph := NewGraphCacheWithStaging[string, string](time.Hour)
			graph.applicationClock = func() time.Time { return now }
			if err := graph.RestoreStorage(ctx, rows, pin); err != nil {
				t.Fatal(err)
			}
			if err := graph.CertifyStorageEdgeTombstones(ctx); err != nil {
				t.Fatal(err)
			}
			graph.edgeCausalBarriers = nil
			graph.edgeTombstoneDeadlines = indexedCausalDeadlineHeap[EdgeKey[string], hlc.Timestamp]{}
			if drift {
				graph.edges.bucket(key.Tail, key.Head).lastOrdinal++
			}
			now = at
			_, _, _, err = graph.reclaimOnlineStorage(ctx, func(work func() error) error { return work() }, at)
			if drift && !errors.Is(err, graphstore.ErrInvalidRow) || !drift && err != nil {
				t.Fatalf("certified D4 expiry = %v, header drift %t", err, drift)
			}
			want := graphstore.EdgeCausalFloors{Barrier: barrier.HLC}
			if drift {
				want.Tombstone = tombstone
			}
			if err := db.WithReadView(func(view *graphstore.ReadView) error {
				if got, err := rows.ReadEdgeCausalFloors(ctx, view.Rows(), key); err != nil || got != want {
					t.Fatalf("selected floors = %+v/%v, want %+v", got, err, want)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if !drift {
				stats := graph.CausalMetadataStats()
				if stats.EdgeEntries != 1 || !stats.OldestEdgeRetentionDeadline.IsZero() || graph.EdgeCount() != 1 {
					t.Fatalf("D4 expiry changed the surviving Edge identity: %+v", stats)
				}
			}
			if got, err := rows.ReadEdgeCausalFloors(ctx, pin.Rows(), key); err != nil || got.Tombstone != tombstone {
				t.Fatalf("old pin lost its D4: %+v/%v", got, err)
			}
		})
	}
}

func TestHeapFreeOnlineEdgeDeadlineExpiryKeepsExactPendingOwners(t *testing.T) {
	for _, tc := range []struct {
		name          string
		overlap       bool
		unprojected   bool
		wideSuccessor bool
	}{
		{name: "pending renewal masks the new committed minimum"},
		{name: "due floor has its own pending renewal", overlap: true},
		{name: "unprojected header with a disjoint renewal and wide successor", unprojected: true, wideSuccessor: true},
		{name: "unprojected header with an overlapping pending renewal", unprojected: true, overlap: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			codec := new(expiryRetryKeyCodec)
			rows, err := graphstore.NewRows[string, string](codec, tarp.StringCodec{})
			if err != nil {
				t.Fatal(err)
			}
			now := time.Unix(2400, 0).UTC()
			due, soon, later, renewed := now.Add(time.Minute), now.Add(time.Hour), now.Add(2*time.Hour), now.Add(3*time.Hour)
			key := func(head string) EdgeKey[string] { return EdgeKey[string]{Tail: "tail", Head: head} }
			floorOnly, retained, masked, future := key("floor-only"), key("earlier-retained"), key("masked"), key("future")
			if tc.wideSuccessor {
				future.Head += strings.Repeat("\x00", 1<<19)
			}
			floorKey := func(kind graphstore.FloorKind, edge EdgeKey[string]) graphstore.FloorKey[string] {
				return graphstore.FloorKey[string]{Kind: kind, Tail: edge.Tail, Head: edge.Head}
			}
			stamp := hlc.Timestamp{WallNs: 5}
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				for edge, deadline := range map[EdgeKey[string]]time.Time{floorOnly: due, retained: due, masked: soon, future: later} {
					if err := rows.PutFloor(w, gen, floorKey(graphstore.EdgeTombstone, edge), graphstore.Floor{HLC: stamp, Expiration: deadline}); err != nil {
						return err
					}
				}
				return errors.Join(
					rows.PutVertex(w, gen, retained.Tail, graphstore.Vertex[string]{}),
					rows.PutVertex(w, gen, retained.Head, graphstore.Vertex[string]{}),
					putTestResetEdge(rows, w, gen, graphstore.EdgeKey[string](retained), graphstore.Edge{HLC: stamp}, graphstore.Source{HLC: stamp, Weight: 2}),
					rows.PutFloor(w, gen, floorKey(graphstore.EdgeBarrier, retained), graphstore.Floor{HLC: stamp}),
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
			graph.applicationClock = func() time.Time { return now }
			mode := restoreStorageSparseStartup | restoreStorageOmitEdgeDeadlinesStartup
			if tc.unprojected {
				mode |= restoreStorageOmitFinite
			}
			if err := graph.restoreActiveStorage(ctx, rows, old, mode); err != nil {
				t.Fatal(err)
			}
			if err := graph.CompleteStorageRecovery(ctx); err != nil {
				t.Fatal(err)
			}
			if err := graph.CertifyStorageEdgeTombstones(ctx); err != nil {
				t.Fatal(err)
			}
			if tc.unprojected {
				if err := db.WithReadView(func(view *graphstore.ReadView) error {
					prepareTestUnprojectedEdges(t, graph, view, retained)
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			ownerKey := masked
			if tc.overlap {
				ownerKey = floorOnly
			}
			_, removals, err := graph.DeleteEdgesCapturingRemovals(ctx, []EdgeKey[string]{ownerKey}, hlc.Timestamp{WallNs: 6}, renewed, true)
			if err != nil || removals.floorOwner == nil {
				t.Fatalf("retain renewal owner = %v/%v", removals.floorOwner, err)
			}
			pending := graph.storage.pendingEdgeFloors[ownerKey]
			before := graph.CausalMetadataStats()
			beforeWitness := graph.appliedEdgeTombstoneWitness()
			if tc.wideSuccessor {
				refused := &tarp.OpError{Outcome: tarp.NotApplied, Err: tarp.ErrNoSpace}
				var beforeCursor graphstore.ExpiryCursor
				_, _, _, err := graph.reclaimOnlineStorage(ctx, func(work func() error) error {
					beforeCursor = graph.storage.onlineExpiry.cursor
					codec.encodeErr = refused
					defer func() { codec.encodeErr = nil }()
					return work()
				}, due)
				sweep := graph.storage.onlineExpiry
				if !errors.Is(err, refused) || graph.StorageError() != nil || db.CommittedRevision() != old.Revision ||
					graph.appliedEdgeTombstoneWitness() != beforeWitness || graph.CausalMetadataStats() != before ||
					sweep == nil || !sweep.at.Equal(due) || !reflect.DeepEqual(sweep.cursor, beforeCursor) {
					t.Fatalf("refused D4 page changed its selected cut or cursor: %v", err)
				}
			}
			_, _, _, err = graph.reclaimOnlineStorage(ctx, func(work func() error) error { return work() }, due)
			heap := graph.edgeTombstoneDeadlines
			if !graph.storage.omitsSettledEdgeTombstoneDeadlines || heap.entries != nil || heap.positions != nil || heap.peak != 0 {
				t.Fatal("online expiry hydrated the omitted deadline heap")
			}
			if got := graph.storage.pendingEdgeFloors[ownerKey]; !got.matches(pending.owner, pending.edgeCausalOverlay) {
				t.Fatal("online expiry changed an independent pending floor owner")
			}
			if tc.overlap {
				if !errors.Is(err, errStoredEdgeAddNeedsOwner) || graph.appliedEdgeTombstoneWitness() != beforeWitness || graph.CausalMetadataStats() != before {
					t.Fatalf("expiry crossed an owned due floor: %v", err)
				}
				if err := db.WithReadView(func(view *graphstore.ReadView) error {
					got, err := view.EdgeFloorCensus(ctx)
					if err != nil || got != (graphstore.EdgeFloorCensus{Barriers: 1, Tombstones: 4, OldestDeadline: due}) {
						t.Fatalf("refused expiry changed the selected census: %+v/%v", got, err)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				return
			}
			if err != nil || graph.StorageError() != nil {
				t.Fatalf("settled expiry = %v/%v", err, graph.StorageError())
			}
			if got := graph.storage.edgeFloors.Load(); got.witness == beforeWitness ||
				got.census != (graphstore.EdgeFloorCensus{Barriers: 1, Tombstones: 2, OldestDeadline: soon}) || !got.oldest.Equal(later) {
				t.Fatalf("selected and applied census diverged from the exact mask: %+v", got)
			}
			removedBytes := causalEdgeEstimatedBytes(floorOnly) + edgeTombstoneEstimatedBytes(floorOnly) + edgeTombstoneEstimatedBytes(retained)
			wantResident := 1
			if tc.unprojected {
				wantResident = 0
			}
			if got := graph.CausalMetadataStats(); got.EdgeEntries != before.EdgeEntries-1 || got.EdgeEstimatedBytes != before.EdgeEstimatedBytes-removedBytes ||
				!got.OldestEdgeRetentionDeadline.Equal(later) || graph.edges.count() != wantResident || graph.EdgeCount() != 1 {
				t.Fatalf("expiry changed the surviving causal union or effective minimum: %+v", got)
			}
			if got, err := old.EdgeFloorCensus(ctx); err != nil || got != (graphstore.EdgeFloorCensus{Barriers: 1, Tombstones: 4, OldestDeadline: due}) {
				t.Fatalf("old pin lost its own deadline order: %+v/%v", got, err)
			}
			if err := db.WithReadView(func(view *graphstore.ReadView) error {
				physical := graphstore.EdgeKey[string](retained)
				if floors, err := rows.ReadEdgeCausalFloors(ctx, view.Rows(), physical); err != nil ||
					floors.Barrier != stamp || floors.Tombstone != (graphstore.Floor{}) {
					t.Fatalf("selected D4 expiry changed retained D3 or left D4: %+v/%v", floors, err)
				}
				if source, found, err := rows.GetSource(view.Snapshot, view.Generation, physical, graphstore.SourceID{}); err != nil || !found || source.Weight != 2 {
					t.Fatalf("selected D4 expiry removed the retained Source: %+v/%t/%v", source, found, err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			// The original renewal can still repair against the new selected
			// witness and releases only its own deadline mask.
			scope := StorageKeys[string]{Edges: []EdgeKey[string]{ownerKey}, EdgeRemovals: removals, SkipImplicitVertices: true}
			expected := graph.AppliedTombstoneWitnesses()
			published, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
				return graph.StoreRows(ctx, rows, snap, w, gen, scope)
			}, nil, expected)
			if err != nil {
				t.Fatal(err)
			}
			if err := graph.StorageEdgeWritePublished(expected.Edge, published.Edge, scope); err != nil {
				t.Fatal(err)
			}
			if got := graph.storage.edgeFloors.Load(); graph.storage.hasPendingEdgeFloor(ownerKey) || len(graph.storage.pendingEdgeDeadlines) != 0 ||
				got.census != (graphstore.EdgeFloorCensus{Barriers: 1, Tombstones: 2, OldestDeadline: later}) || !got.oldest.Equal(later) {
				t.Fatalf("original renewal did not release its exact deadline mask: %+v", got)
			}
		})
	}
}

// Intercept the primary deletion so the fixture changes only the exact
// incoming row produced by Rows.DeleteEdge and its derived topology.
type incomingOnlyEdgeDelete struct {
	graphstore.Writer
	skippedPrimary bool
}

func (w *incomingOnlyEdgeDelete) Delete(key []byte) {
	if !w.skippedPrimary {
		w.skippedPrimary = true
		return
	}
	w.Writer.Delete(key)
}

func TestOnlineStructuralRetirementDefersLargeIdentifiedBuckets(t *testing.T) {
	for _, tc := range []struct {
		name                string
		growWriter          bool
		revisionDrift       bool
		headerDrift         bool
		writerRevisionDrift bool
		writerEarlier       bool
		rotateLarge         bool
		missingOrderedRow   bool
		wideSources         bool
	}{
		{name: "source expiry retires deferred bucket"},
		{name: "writer rechecks grown bucket", growWriter: true},
		{name: "same bucket revision drift defers anonymous retirement", revisionDrift: true},
		{name: "changed Edge header invalidates the old proof", headerDrift: true},
		{name: "writer rechecks changed Sources after discovery completes", writerRevisionDrift: true},
		{name: "writer samples its own clock before retiring anonymous Sources", writerEarlier: true},
		{name: "live oversized anonymous Edge cannot starve later oversized retirement", rotateLarge: true},
		{name: "missing Source order beyond the first page fences maintenance", missingOrderedRow: true},
		{name: "wide anonymous Sources yield to smaller buckets", wideSources: true},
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
			now := time.Unix(1000, 0)
			deadline := now.Add(time.Second)
			oversized := graphstore.EdgeKey[string]{Tail: "a-large", Head: "head"}
			later := graphstore.EdgeKey[string]{Tail: "b-small", Head: "head"}
			legacy := graphstore.EdgeKey[string]{Tail: "c-ordinal", Head: "head"}
			live := graphstore.EdgeKey[string]{Tail: "d-live", Head: "head"}
			smallLegacy := graphstore.EdgeKey[string]{Tail: "e-small-ordinal", Head: "head"}
			laterLarge := graphstore.EdgeKey[string]{Tail: "d-ordinal", Head: "head"}
			const largeCount = 256
			legacyCount := uint64(largeCount + 1)
			if tc.wideSources {
				legacy.Tail += strings.Repeat("\x00", 10<<10)
				legacyCount = 53
			}
			putIdentified := func(gen uint64, w graphstore.Writer, key graphstore.EdgeKey[string], expires time.Time) error {
				for i := 1; i <= largeCount; i++ {
					id := graphstore.SourceID{ContribID: [24]byte{byte(i >> 8), byte(i)}}
					source := graphstore.Source{HLC: hlc.Timestamp{WallNs: int64(i)}, Expiration: expires}
					if err := rows.ReplaceSource(w, gen, key, id, nil, &source); err != nil {
						return err
					}
				}
				return nil
			}
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				for _, key := range []string{"head", oversized.Tail, later.Tail, legacy.Tail, live.Tail, smallLegacy.Tail, laterLarge.Tail} {
					if err := rows.PutVertex(w, gen, key, graphstore.Vertex[string]{Value: key}); err != nil {
						return err
					}
				}
				for _, key := range []graphstore.EdgeKey[string]{oversized, later} {
					if err := putTestResetEdge(rows, w, gen, key, graphstore.Edge{LastOrdinal: 42}, graphstore.Source{}); err != nil {
						return err
					}
				}
				if !tc.growWriter {
					type anonymousBucket struct {
						key   graphstore.EdgeKey[string]
						count uint64
					}
					buckets := []anonymousBucket{{key: legacy, count: legacyCount}, {key: smallLegacy, count: 2}}
					if tc.rotateLarge {
						buckets = append(buckets, anonymousBucket{key: laterLarge, count: largeCount + 1})
					}
					for _, bucket := range buckets {
						if err := rows.PutEdge(w, gen, bucket.key, graphstore.Edge{LastOrdinal: bucket.count}); err != nil {
							return err
						}
						for i := uint64(1); i <= bucket.count; i++ {
							source := graphstore.Source{Weight: 2*float32(i%2) - 1}
							if i == bucket.count && bucket.key != smallLegacy {
								source = graphstore.Source{Weight: 3, Expiration: deadline}
							}
							if tc.rotateLarge && bucket.key == legacy && i == 1 {
								source.Weight = 3
							}
							if err := rows.ReplaceSource(w, gen, bucket.key, graphstore.SourceID{Ordinal: i}, nil, &source); err != nil {
								return err
							}
						}
					}
					if err := errors.Join(rows.PutEdge(w, gen, live, graphstore.Edge{}), putIdentified(gen, w, live, time.Time{}), putIdentified(gen, w, oversized, deadline)); err != nil {
						return err
					}
				}
				return rows.MarkSourceOrder(w, gen)
			}); err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(rows.EnsureIncomingEdgeIndex(ctx, db), db.EnsureTombstoneDeadlines(ctx), db.EnsureTopologyStats(ctx)); err != nil {
				t.Fatal(err)
			}
			graph := NewGraphCacheWithStaging[string, string](0)
			EnableStorageKeyPrefixIndex(graph)
			if err := graph.EnableDurableContributionTombstoneRecovery(); err != nil {
				t.Fatal(err)
			}
			writerNow := now
			graph.applicationClock = func() time.Time { return writerNow }
			graph.RetainDanglingEdgeHistory()
			if err := db.WithReadView(func(view *graphstore.ReadView) error {
				return graph.RestoreGraphOnlyStorageWithConnectedOmission(ctx, rows, view)
			}); err != nil {
				t.Fatal(err)
			}
			if err := graph.CompleteStorageRecovery(ctx); err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(graph.CertifyStorageVertexTombstones(ctx), graph.CertifyStorageContributionTombstones(ctx)); err != nil {
				t.Fatal(err)
			}
			if err := graph.CertifyStorageEdgeTombstones(ctx); err != nil {
				t.Fatal(err)
			}
			if !graph.UsesSettledUnprojectedEdgeHeaders() {
				t.Fatal("startup did not elect durable Edge topology")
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
			now, writerNow = deadline, deadline
			if tc.missingOrderedRow {
				if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
					return rows.PutSource(w, gen, legacy, graphstore.SourceID{ContribID: [24]byte{1}},
						graphstore.Source{Expiration: deadline.Add(-time.Nanosecond)})
				}); err != nil {
					t.Fatal(err)
				}
			}
			grew := false
			changeLegacySource := func() error {
				return db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
					header := graphstore.Edge{LastOrdinal: largeCount + 1}
					return rows.StageEdgeSources(ctx, w, legacy, nil, &header, func(edits *graphstore.EdgeSourceEdits) error {
						return edits.Replace(graphstore.SourceID{Ordinal: 1},
							&graphstore.Source{Weight: 1}, &graphstore.Source{Weight: 3})
					})
				})
			}
			maintenance := storageMaintenance{ownsSettledGraph: true, run: func(commit func() error) error {
				if tc.growWriter && !grew {
					grew = true
					if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
						return putIdentified(gen, w, oversized, deadline)
					}); err != nil {
						return err
					}
				}
				if tc.writerRevisionDrift && !grew && graph.storage.structuralCursor.probe.ready {
					grew = true
					if err := changeLegacySource(); err != nil {
						return err
					}
				}
				return commit()
			}}
			var stats GCSweepStats
			var retired, probeTurns int
			for {
				zero, dangling, more, err := graph.reclaimStoredStructuralEdges(ctx, maintenance, now, &stats)
				if tc.missingOrderedRow && err != nil {
					if !errors.Is(err, graphstore.ErrInvalidRow) || !errors.Is(graph.StorageError(), graphstore.ErrInvalidRow) ||
						more || zero != 0 || dangling != 0 || retired != 2 || probeTurns < 2 {
						t.Fatalf("late Source order failure = %d/%d/%t/%v after %d retirements and %d probe turns, fault %v",
							zero, dangling, more, err, retired, probeTurns, graph.StorageError())
					}
					if err := db.WithReadView(func(view *graphstore.ReadView) error {
						count, err := rows.CountEdgeSourcesUpTo(ctx, view.Rows(), legacy, largeCount+3)
						if err == nil && count != largeCount+2 {
							t.Fatalf("failed retirement changed Source rows: %d", count)
						}
						return err
					}); err != nil {
						t.Fatal(err)
					}
					return
				}
				if err != nil || dangling != 0 {
					t.Fatalf("structural turn = %d/%d/%t/%v", zero, dangling, more, err)
				}
				retired += zero
				if graph.storage.structuralCursor.probe.ready {
					if probeTurns == 0 {
						if err := db.WithReadView(func(view *graphstore.ReadView) error {
							if _, found, err := rows.GetEdge(view.Snapshot, view.Generation, legacy); err != nil || !found {
								t.Fatalf("large anonymous bucket must still await coverage: %t/%v", found, err)
							}
							return rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, smallLegacy)
						}); err != nil {
							t.Fatalf("later small Edge did not retire before the anonymous probe: %v", err)
						}
						if tc.writerEarlier {
							writerNow = deadline.Add(-time.Nanosecond)
						}
					}
					if probeTurns == 1 && tc.revisionDrift {
						if err := changeLegacySource(); err != nil {
							t.Fatal(err)
						}
					}
					if probeTurns == 1 && tc.headerDrift {
						if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
							return rows.UpdateEdge(w, gen, legacy, graphstore.Edge{LastOrdinal: largeCount + 2})
						}); err != nil {
							t.Fatal(err)
						}
					}
					probeTurns++
				}
				if !more {
					break
				}
			}
			if tc.missingOrderedRow {
				t.Fatal("structural discovery accepted an incomplete Source order")
			}
			wantRetired, wantDeferred := 3, 1
			if tc.growWriter {
				wantRetired = 1
			}
			keepsLegacy := tc.revisionDrift || tc.headerDrift || tc.writerRevisionDrift || tc.writerEarlier || tc.rotateLarge
			if keepsLegacy {
				wantRetired = 2
			}
			if tc.revisionDrift || tc.headerDrift || tc.writerRevisionDrift || tc.writerEarlier || tc.rotateLarge {
				wantDeferred++
			}
			if retired != wantRetired || stats.DeferredStructuralEdges != wantDeferred || !tc.growWriter && probeTurns < 2 || tc.writerRevisionDrift && !grew {
				t.Fatalf("retired %d, deferred %d, probe turns %d; want %d retired and %d deferred",
					retired, stats.DeferredStructuralEdges, probeTurns, wantRetired, wantDeferred)
			}
			if err := db.WithReadView(func(view *graphstore.ReadView) error {
				count, err := rows.CountEdgeSourcesUpTo(ctx, view.Rows(), oversized, largeCount+2)
				if err == nil && count != largeCount+1 {
					return fmt.Errorf("deferred bucket has %d Sources, want %d", count, largeCount+1)
				}
				if keepsLegacy {
					if _, found, err := rows.GetEdge(view.Snapshot, view.Generation, legacy); err != nil || !found {
						t.Fatalf("writer retired a stale anonymous candidate: %t/%v", found, err)
					}
				} else if err := rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, legacy); err != nil {
					return err
				}
				return errors.Join(err, rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, later),
					rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, smallLegacy))
			}); err != nil {
				t.Fatal(err)
			}
			if tc.rotateLarge {
				sweep := func() int {
					var rotating GCSweepStats
					retired := 0
					for {
						zero, dangling, more, err := graph.reclaimStoredStructuralEdges(ctx, maintenance, now, &rotating)
						if err != nil || dangling != 0 {
							t.Fatalf("rotated structural turn = %d/%d/%t/%v", zero, dangling, more, err)
						}
						retired += zero
						if !more {
							return retired
						}
					}
				}
				if retired := sweep(); retired != 1 {
					t.Fatalf("retired %d later large anonymous Edges, want 1", retired)
				}
				if err := db.WithReadView(func(view *graphstore.ReadView) error {
					return rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, laterLarge)
				}); err != nil {
					t.Fatal(err)
				}
				if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
					return rows.ReplaceSource(w, gen, legacy, graphstore.SourceID{Ordinal: 1},
						&graphstore.Source{Weight: 3}, &graphstore.Source{Weight: 1})
				}); err != nil {
					t.Fatal(err)
				}
				if skipped, blocked := sweep(), sweep(); skipped != 0 || blocked != 0 {
					t.Fatalf("occupied debt slot admitted another retirement: %d/%d retirements", skipped, blocked)
				}
				if err := db.Reclaim(ctx); err != nil {
					t.Fatal(err)
				}
				retired := sweep()
				if retired == 0 {
					retired += sweep()
				}
				if retired != 1 {
					t.Fatalf("rotation did not resume after the old debt was drained: %d retirements", retired)
				}
				if err := db.WithReadView(func(view *graphstore.ReadView) error {
					return rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, legacy)
				}); err != nil {
					t.Fatal(err)
				}
				if source, found, err := rows.GetSource(pin.Snapshot, pin.Generation, legacy, graphstore.SourceID{Ordinal: 1}); err != nil || !found || source.Weight != 3 {
					t.Fatalf("old pin lost its original anonymous Source: %+v/%t/%v", source, found, err)
				}
				return
			}
			if tc.growWriter || keepsLegacy {
				return
			}
			if _, zero, dangling, err := graph.reclaimOnlineStorageWithOwner(ctx, maintenance, deadline); err != nil || zero != 1 || dangling != 0 {
				t.Fatalf("expiry and structural retirement = %d/%d/%v", zero, dangling, err)
			}
			if stats := graph.LastGCSweepStats(); stats.ExpiredContributions != largeCount || stats.DeferredStructuralEdges != 0 {
				t.Fatalf("post-expiry stats = %+v", stats)
			}
			if err := db.WithReadView(func(view *graphstore.ReadView) error {
				count, err := rows.CountEdgeSourcesUpTo(ctx, view.Rows(), live, largeCount+1)
				if err == nil && count != largeCount {
					return fmt.Errorf("live explicit bucket has %d Sources, want %d", count, largeCount)
				}
				return errors.Join(err, rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, oversized))
			}); err != nil {
				t.Fatal(err)
			}
			count, err := rows.CountEdgeSourcesUpTo(ctx, pin.Rows(), oversized, largeCount+2)
			if err != nil || count != largeCount+1 {
				t.Fatalf("pinned pre-expiry bucket has %d Sources, want %d: %v", count, largeCount+1, err)
			}
		})
	}
}

func TestOnlineStructuralRetirementPagesLargeDanglingEdges(t *testing.T) {
	for _, tc := range []struct {
		name          string
		writerEarlier bool
		retain        bool
		zero          bool
		refuse        bool
	}{
		{name: "live explicit Sources retire while an endpoint is expired"},
		{name: "writer time makes the same endpoint live", writerEarlier: true},
		{name: "retained history keeps live explicit Sources", retain: true},
		{name: "canceling local Sources retain zero retirement classification", zero: true},
		{name: "definite refusal preserves the bounded Source proof", refuse: true},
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
			start := time.Unix(900, 0).UTC()
			deadline := start.Add(time.Hour)
			writerTime := start
			key := graphstore.EdgeKey[string]{Tail: "tail", Head: "head"}
			stamp := hlc.Timestamp{WallNs: 1}
			const sources = 256
			identity := func(i uint64) graphstore.SourceID {
				if tc.zero {
					return graphstore.SourceID{Ordinal: i}
				}
				return graphstore.SourceID{ContribID: ContribID{byte(i >> 8), byte(i)}}
			}
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, writer graphstore.Writer) error {
				header := graphstore.Edge{HLC: stamp}
				if tc.zero {
					header.LastOrdinal = sources
				}
				if err := errors.Join(
					rows.PutVertex(writer, gen, key.Tail, graphstore.Vertex[string]{Value: "finite endpoint", HLC: stamp, Expiration: deadline}),
					rows.PutVertex(writer, gen, key.Head, graphstore.Vertex[string]{Value: "permanent endpoint", HLC: stamp}),
					rows.PutEdge(writer, gen, key, header),
				); err != nil {
					return err
				}
				for i := uint64(1); i <= sources; i++ {
					weight := float32(1)
					if tc.zero && i%2 == 0 {
						weight = -1
					}
					if err := rows.ReplaceSource(writer, gen, key, identity(i), nil, &graphstore.Source{
						Weight: weight, HLC: hlc.Timestamp{WallNs: int64(i + 1)},
					}); err != nil {
						return err
					}
				}
				return rows.MarkSourceOrder(writer, gen)
			}); err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(rows.EnsureIncomingEdgeIndex(ctx, db), db.EnsureTombstoneDeadlines(ctx), db.EnsureTopologyStats(ctx)); err != nil {
				t.Fatal(err)
			}
			graph := NewGraphCacheWithStaging[string, string](0)
			EnableStorageKeyPrefixIndex(graph)
			graph.applicationClock = func() time.Time { return writerTime }
			if tc.retain {
				graph.RetainDanglingEdgeHistory()
			}
			if err := graph.EnableDurableContributionTombstoneRecovery(); err != nil {
				t.Fatal(err)
			}
			if err := db.WithReadView(func(view *graphstore.ReadView) error {
				return graph.RestoreGraphOnlyStorageWithConnectedOmission(ctx, rows, view)
			}); err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(graph.CompleteStorageRecovery(ctx), graph.CertifyStorageVertexTombstones(ctx),
				graph.CertifyStorageContributionTombstones(ctx), graph.CertifyStorageEdgeTombstones(ctx)); err != nil {
				t.Fatal(err)
			}
			if !graph.UsesSettledUnprojectedEdgeHeaders() || graph.EdgeCount() != 1 {
				t.Fatal("fixture requires a selected unprojected Edge")
			}
			old, err := db.Read()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = old.Close() })
			writerTime = deadline
			writes := 0
			refused := &tarp.OpError{Outcome: tarp.NotApplied, Err: tarp.ErrBusy}
			maintenance := storageMaintenance{ownsSettledGraph: true, run: func(commit func() error) error {
				writes++
				if tc.refuse && writes == 1 {
					return refused
				}
				if tc.writerEarlier {
					// Keep the revision and all Source lifetimes unchanged.
					// Only the writer's endpoint sample makes this Edge live.
					writerTime = deadline.Add(-time.Nanosecond)
				}
				return commit()
			}}
			var stats GCSweepStats
			var zero, dangling, paged int
			for turn := 0; ; turn++ {
				if turn == 12 {
					t.Fatal("bounded retirement did not finish")
				}
				prunedZero, prunedDangling, more, err := graph.reclaimStoredStructuralEdges(ctx, maintenance, deadline, &stats)
				if tc.refuse && errors.Is(err, refused) {
					if !more || prunedZero+prunedDangling != 0 || db.CommittedRevision() != old.Revision {
						t.Fatalf("refused retirement = %d/%d/%t/%v, revision=%d", prunedZero, prunedDangling, more, err, db.CommittedRevision())
					}
					continue
				}
				if err != nil {
					t.Fatal(err)
				}
				if tc.refuse && writes == 1 {
					t.Fatal("retry rescanned a previously proved Source scope")
				}
				zero, dangling = zero+prunedZero, dangling+prunedDangling
				if graph.storage.structuralCursor.probe.ready {
					if !graph.storage.structuralCursor.probe.dangling || db.CommittedRevision() != old.Revision {
						t.Fatal("a partial dangling proof changed the selected cut or used the weight-only predicate")
					}
					paged++
				}
				if !more {
					break
				}
			}
			wantZero, wantDangling := 0, 0
			switch {
			case tc.retain:
				if writes != 0 || paged != 0 {
					t.Fatalf("retained history entered structural Source retirement: writers=%d pages=%d", writes, paged)
				}
			case tc.writerEarlier:
				if writes != 1 || paged < 3 || stats.DeferredStructuralEdges != 1 || db.CommittedRevision() != old.Revision {
					t.Fatalf("endpoint revalidation changed the selected cut: writers=%d pages=%d stats=%+v", writes, paged, stats)
				}
			default:
				wantWrites := 1
				if tc.refuse {
					wantWrites++
				}
				if writes != wantWrites || paged < 3 || db.CommittedRevision() != old.Revision+1 {
					t.Fatalf("structural retirement = writers=%d pages=%d revision=%d", writes, paged, db.CommittedRevision())
				}
				if tc.zero {
					wantZero = 1
				} else {
					wantDangling = 1
				}
			}
			if zero != wantZero || dangling != wantDangling {
				t.Fatalf("retirements = %d zero/%d dangling, want %d/%d", zero, dangling, wantZero, wantDangling)
			}
			if err := db.WithReadView(func(view *graphstore.ReadView) error {
				if zero+dangling > 0 {
					return rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, key)
				}
				count, err := rows.CountEdgeSourcesUpTo(ctx, view.Rows(), key, sources+1)
				if err != nil || count != sources {
					t.Fatalf("protected Edge lost its Sources: %d/%v", count, err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := db.Reclaim(ctx); err != nil {
				t.Fatal(err)
			}
			if got, found, err := rows.GetSource(old.Snapshot, old.Generation, key, identity(1)); err != nil || !found || got.Weight != 1 {
				t.Fatalf("old read pin lost its first Source: %+v/%t/%v", got, found, err)
			}
		})
	}
}

func TestOnlineStructuralRetirementChecksWriterTopology(t *testing.T) {
	for _, tc := range []struct {
		name   string
		want   string
		retain bool
	}{
		{name: "adjacent incidence"},
		{name: "missing incoming", want: "retained Edge has no incoming row"},
		{name: "endpoint descriptor drift", want: "terminal endpoint descriptor differs from the writer cut"},
		{name: "live explicit zero-weight Source", retain: true},
		{name: "protected Add owner"},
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
			key := graphstore.EdgeKey[string]{Tail: "tail", Head: "head"}
			neighbor := graphstore.EdgeKey[string]{Tail: "head", Head: "other"}
			now := time.Unix(1000, 0)
			stamp := hlc.Timestamp{WallNs: 2}
			source := graphstore.Source{HLC: stamp}
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				return errors.Join(
					rows.PutVertex(w, gen, key.Tail, graphstore.Vertex[string]{Value: "tail"}),
					rows.PutVertex(w, gen, key.Head, graphstore.Vertex[string]{Value: "head"}),
					putTestResetEdge(rows, w, gen, key, graphstore.Edge{HLC: stamp}, source),
				)
			}); err != nil {
				t.Fatal(err)
			}
			if err := rows.BuildSourceOrder(ctx, db); err != nil {
				t.Fatal(err)
			}
			if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
				t.Fatal(err)
			}
			restore := func() *GraphCache[string, string] {
				t.Helper()
				graph := NewGraphCacheWithStaging[string, string](0)
				graph.applicationClock = func() time.Time { return now }
				graph.RetainDanglingEdgeHistory()
				if err := db.WithReadView(func(view *graphstore.ReadView) error {
					return graph.RestoreGraphOnlyStorageForServing(ctx, rows, view)
				}); err != nil {
					t.Fatal(err)
				}
				if err := graph.CompleteStorageRecovery(ctx); err != nil {
					t.Fatal(err)
				}
				if err := graph.CertifyStorageEdgeTombstones(ctx); err != nil {
					t.Fatal(err)
				}
				return graph
			}
			graph := restore()
			old, err := db.Read()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = old.Close() })
			before := graph.edges.bucket(key.Tail, key.Head)
			var pending *StoredEdgeAddOwner[string, string]
			pendingEdge := graphstore.EdgeKey[string]{Tail: key.Tail, Head: key.Tail}
			id := ContribID{8}
			explicit := graphstore.Source{HLC: hlc.Timestamp{WallNs: 4}, Expiration: now.Add(time.Minute)}
			if tc.name == "protected Add owner" {
				stage, err := graph.TryStoredEdgeAppend(ctx, []EdgeItem[string]{{
					Tail: pendingEdge.Tail, Head: pendingEdge.Head, ContribID: id, Weight: 3, NoEndpointCreation: true,
				}}, hlc.Timestamp{WallNs: 4}, &WriteAdmission{RequireLiveEndpoints: true})
				if err != nil || stage == nil {
					t.Fatalf("protected Add did not obtain a stage: %v", err)
				}
				t.Cleanup(stage.Abort)
				rejected := errors.New("reject protected Add")
				if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
					if err := stage.StoreRows(ctx, rows, snap, w, gen, StorageKeys[string]{}); err != nil {
						return err
					}
					return rejected
				}); !errors.Is(err, rejected) {
					t.Fatalf("protected Add refusal = %v", err)
				}
				if err := stage.RetainStoredEdgeAppend(true); err != nil {
					t.Fatal(err)
				}
				pending = stage.StoredEdgeAddOwner()
				stage.Commit()
				if pending == nil || len(graph.storage.pendingProtectedIncidence.byEndpoint) == 0 {
					t.Fatal("protected Add lost its exact pending header")
				}
			}
			gates := 0
			maintenance := func(commit func() error) error {
				gates++
				if pending != nil {
					// Exercise defensive Core admission even if the
					// serving gate failed to refuse this outstanding owner.
					return commit()
				}
				// Discovery has identified the zero Edge. Change the
				// writer cut without updating the in-memory projection.
				if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
					switch tc.name {
					case "missing incoming":
						return rows.DeleteEdge(&incomingOnlyEdgeDelete{Writer: w}, gen, key)
					case "endpoint descriptor drift":
						return rows.PutVertex(w, gen, key.Tail, graphstore.Vertex[string]{Value: "tail", Expiration: now.Add(time.Minute)})
					case "live explicit zero-weight Source":
						return rows.ReplaceSource(w, gen, key, graphstore.SourceID{ContribID: id}, nil, &explicit)
					default:
						return putTestResetEdge(rows, w, gen, neighbor, graphstore.Edge{}, graphstore.Source{Weight: 4})
					}
				}); err != nil {
					return err
				}
				return commit()
			}
			var stats GCSweepStats
			zero, dangling, more, err := graph.reclaimStoredStructuralEdges(ctx, storageMaintenance{run: maintenance, ownsSettledGraph: true}, now, &stats)
			if tc.want != "" {
				if !errors.Is(err, graphstore.ErrInvalidRow) || !strings.Contains(err.Error(), tc.want) ||
					!errors.Is(graph.StorageError(), graphstore.ErrInvalidRow) {
					t.Fatalf("invalid writer topology = %v, storage fault %v", err, graph.StorageError())
				}
				if graph.edges.bucket(key.Tail, key.Head) != before {
					t.Fatal("refused terminal GC changed the applied bucket")
				}
			} else if tc.retain {
				if err != nil || zero != 0 || dangling != 0 || more || graph.edges.bucket(key.Tail, key.Head) != before {
					t.Fatalf("new explicit Source changed the structural cut: %d/%d/%t/%v", zero, dangling, more, err)
				}
			} else {
				if err != nil || zero != 1 || dangling != 0 || more || graph.edges.bucket(key.Tail, key.Head) != nil {
					t.Fatalf("structural retirement = %d/%d/%t/%v", zero, dangling, more, err)
				}
				if pending != nil {
					for _, endpoint := range [...]string{key.Tail, key.Head} {
						if _, _, resident, _ := graph.vertices.PeekResident(endpoint); !resident {
							t.Fatalf("unknown topology released descriptor %q", endpoint)
						}
					}
					keys := StorageKeys[string]{Edges: []EdgeKey[string]{EdgeKey[string](pendingEdge)}, SkipImplicitVertices: true}
					if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
						return pending.StoreRows(ctx, rows, snap, w, gen, keys)
					}); err != nil {
						t.Fatal(err)
					}
					pending.StoragePublished()
					if len(graph.storage.pendingProtectedIncidence.byEndpoint) != 0 {
						t.Fatal("the original repair did not release its owner")
					}
				} else {
					for _, current := range []*GraphCache[string, string]{graph, restore()} {
						if _, _, resident, _ := current.vertices.PeekResident(key.Head); !resident {
							t.Fatal("writer-cut incidence lost its endpoint descriptor")
						}
						if _, _, resident, _ := current.vertices.PeekResident(key.Tail); resident {
							t.Fatal("isolated endpoint descriptor remained resident")
						}
					}
				}
			}
			if gates != 1 {
				t.Fatalf("maintenance gates = %d, want 1", gates)
			}
			if got, found, err := rows.GetSource(old.Snapshot, old.Generation, key, graphstore.SourceID{}); err != nil || !found || !got.Equal(source) {
				t.Fatalf("old pin Source = %+v/%t/%v", got, found, err)
			}
			if err := db.WithReadView(func(view *graphstore.ReadView) error {
				if _, found, err := rows.GetSource(view.Snapshot, view.Generation, key, graphstore.SourceID{}); err != nil || found != (tc.want != "" || tc.retain) {
					t.Fatalf("selected Source = %t/%v", found, err)
				}
				if tc.retain {
					if got, found, err := rows.GetSource(view.Snapshot, view.Generation, key, graphstore.SourceID{ContribID: id}); err != nil || !found || !got.Equal(explicit) {
						t.Fatalf("writer revalidation lost the live explicit Source: %+v/%t/%v", got, found, err)
					}
				}
				if pending != nil {
					if got, found, err := rows.GetSource(view.Snapshot, view.Generation, pendingEdge, graphstore.SourceID{ContribID: id}); err != nil || !found || got.Weight != 3 {
						t.Fatalf("protected Add did not repair its exact Source: %+v/%t/%v", got, found, err)
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestOnlineExpiryBatchChecksAggregateWriterTopology(t *testing.T) {
	for _, mode := range []string{"retained writer-cut incidence", "missing incoming refuses chunk"} {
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
			type edge = graphstore.EdgeKey[string]
			targets := []edge{{Tail: "shared", Head: "shared"}, {Tail: "shared", Head: "head"},
				{Tail: "tail", Head: "shared"}, {Tail: "protected", Head: "last"}}
			endpoints := []string{"shared", "head", "tail", "protected", "last", "additional"}
			protected := edge{Tail: "protected", Head: "additional"}
			now := time.Unix(1000, 0)
			at := now.Add(time.Minute)
			stamp := hlc.Timestamp{WallNs: 2}
			source := graphstore.Source{HLC: stamp, Weight: 1, Expiration: at}
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				for _, key := range endpoints {
					if err := rows.PutVertex(w, gen, key, graphstore.Vertex[string]{Value: key}); err != nil {
						return err
					}
				}
				for _, key := range targets {
					if err := putTestResetEdge(rows, w, gen, key, graphstore.Edge{HLC: stamp}, source); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := rows.BuildSourceOrder(ctx, db); err != nil {
				t.Fatal(err)
			}
			if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
				t.Fatal(err)
			}
			restore := func() *GraphCache[string, string] {
				t.Helper()
				graph := NewGraphCacheWithStaging[string, string](0)
				graph.applicationClock = func() time.Time { return now }
				graph.RetainDanglingEdgeHistory()
				if err := db.WithReadView(func(view *graphstore.ReadView) error {
					return graph.RestoreGraphOnlyStorageForServing(ctx, rows, view)
				}); err != nil {
					t.Fatal(err)
				}
				if err := graph.CompleteStorageRecovery(ctx); err != nil {
					t.Fatal(err)
				}
				if err := graph.CertifyStorageEdgeTombstones(ctx); err != nil {
					t.Fatal(err)
				}
				return graph
			}
			graph := restore()
			old, err := db.Read()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = old.Close() })
			gates := 0
			maintenance := func(commit func() error) error {
				gates++
				if gates == 2 {
					// The Source chunk has published. Change incidence
					// after discovering the empty Edge header chunk.
					if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
						if mode == "missing incoming refuses chunk" {
							return rows.DeleteEdge(&incomingOnlyEdgeDelete{Writer: w}, gen, targets[0])
						}
						return putTestResetEdge(rows, w, gen, protected, graphstore.Edge{}, graphstore.Source{Weight: 9})
					}); err != nil {
						return err
					}
				}
				return commit()
			}
			now = at
			_, removed, dangling, err := graph.reclaimOnlineStorageWithOwner(ctx, storageMaintenance{run: maintenance, ownsSettledGraph: true}, at)
			refused := mode == "missing incoming refuses chunk"
			if refused {
				if !errors.Is(err, graphstore.ErrInvalidRow) || !strings.Contains(err.Error(), "retained Edge has no incoming row") ||
					!errors.Is(graph.StorageError(), graphstore.ErrInvalidRow) || graph.EdgeCount() != len(targets) {
					t.Fatalf("invalid writer cut = removed %d, %v, storage fault %v", removed, err, graph.StorageError())
				}
			} else {
				if err != nil || removed != len(targets) || dangling != 0 || graph.VertexCount() != len(endpoints) {
					t.Fatalf("batch retired %d Edges, %d dangling, %v", removed, dangling, err)
				}
				for _, current := range []*GraphCache[string, string]{graph, restore()} {
					for _, key := range []string{"shared", "tail", "head", "last"} {
						if _, _, resident, _ := current.vertices.PeekResident(key); resident {
							t.Fatalf("aggregate retirement retained isolated endpoint %q", key)
						}
					}
					if _, _, resident, _ := current.vertices.PeekResident("protected"); !resident {
						t.Fatal("an incidence added on the writer cut lost its endpoint descriptor")
					}
				}
			}
			if gates != 2 {
				t.Fatalf("maintenance gates = %d, want one Source chunk and one Edge chunk", gates)
			}
			if err := db.WithReadView(func(view *graphstore.ReadView) error {
				for _, key := range targets {
					if _, found, err := rows.GetEdge(view.Snapshot, view.Generation, key); err != nil || found != refused {
						t.Fatalf("selected Edge %v = %t/%v after refused=%t", key, found, err, refused)
					}
					if got, found, err := rows.GetSource(old.Snapshot, old.Generation, key, graphstore.SourceID{}); err != nil || !found || !got.Equal(source) {
						t.Fatalf("old pin Source %v = %+v/%t/%v", key, got, found, err)
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestOnlineExpiryBatchCompletesMaskedContributionRetirement(t *testing.T) {
	for _, tc := range []struct {
		name                                     string
		omitDeadlines, headerDrift, split, guard bool
	}{
		{name: "compatibility heap"},
		{name: "durable Edge deadlines", omitDeadlines: true},
		{name: "retired Source header drift", omitDeadlines: true, headerDrift: true},
		{name: "split with compatibility heap", split: true},
		{name: "split with durable Edge deadlines", omitDeadlines: true, split: true},
		{name: "split with guarded endpoint", omitDeadlines: true, split: true, guard: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testOnlineExpiryBatchCompletesMaskedContributionRetirement(t, tc.omitDeadlines, tc.headerDrift, tc.split, tc.guard)
		})
	}
}

func testOnlineExpiryBatchCompletesMaskedContributionRetirement(t *testing.T, omitDeadlines, headerDrift, split, guard bool) {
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
	now := time.Unix(1000, 0)
	at := now.Add(time.Minute)
	deadline := at.Add(-time.Second)
	masked := graphstore.EdgeKey[string]{Tail: "shared", Head: "owned"}
	clean := graphstore.EdgeKey[string]{Tail: "clean", Head: "shared"}
	guarded := graphstore.EdgeKey[string]{Tail: "guard", Head: "shared"}
	stamp := hlc.Timestamp{WallNs: 2}
	id := ContribID{1}
	target := EdgeContributionKey[string]{Tail: masked.Tail, Head: masked.Head, ContribID: id}
	expiring := graphstore.Source{HLC: stamp, Weight: 1, Expiration: at}
	var separatingEdges int
	if split {
		// More primary rows than one expiry page, ordered strictly between
		// clean and masked. They stay live and force two distinct writes.
		separatingEdges = 129
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		for _, key := range []string{"shared", "owned", "clean"} {
			if err := rows.PutVertex(w, gen, key, graphstore.Vertex[string]{Value: key}); err != nil {
				return err
			}
		}
		if separatingEdges != 0 {
			const separatingTail = "filler"
			if err := rows.PutVertex(w, gen, separatingTail, graphstore.Vertex[string]{Value: separatingTail}); err != nil {
				return err
			}
			for i := range separatingEdges {
				head := fmt.Sprintf("filler-%03d", i)
				if err := rows.PutVertex(w, gen, head, graphstore.Vertex[string]{Value: head}); err != nil {
					return err
				}
				key := graphstore.EdgeKey[string]{Tail: separatingTail, Head: head}
				if err := putTestResetEdge(rows, w, gen, key, graphstore.Edge{HLC: stamp}, graphstore.Source{HLC: stamp, Weight: 1}); err != nil {
					return err
				}
			}
		}
		if guard {
			if err := rows.PutVertex(w, gen, guarded.Tail, graphstore.Vertex[string]{Value: guarded.Tail}); err != nil {
				return err
			}
			if err := putTestResetEdge(rows, w, gen, guarded, graphstore.Edge{HLC: stamp}, graphstore.Source{HLC: stamp, Weight: 1}); err != nil {
				return err
			}
		}
		return errors.Join(
			putTestResetEdge(rows, w, gen, clean, graphstore.Edge{HLC: stamp}, expiring),
			rows.PutEdge(w, gen, masked, graphstore.Edge{HLC: stamp}),
			rows.ReplaceSource(w, gen, masked, graphstore.SourceID{ContribID: id}, nil, &graphstore.Source{HLC: stamp, Weight: 2}),
			rows.ReplaceSource(w, gen, masked, graphstore.SourceID{ContribID: ContribID{2}}, nil, &expiring),
			rows.PutFloor(w, gen, graphstore.FloorKey[string]{Kind: graphstore.EdgeTombstone, Tail: masked.Tail, Head: masked.Head},
				graphstore.Floor{HLC: hlc.Timestamp{WallNs: 1}, Expiration: deadline}),
			rows.MarkSourceOrder(w, gen),
		)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	graph := NewGraphCacheWithStaging[string, string](0)
	graph.applicationClock = func() time.Time { return now }
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		if omitDeadlines {
			return graph.restoreActiveStorage(ctx, rows, view, restoreStorageSparseStartup|restoreStorageOmitFinite|restoreStorageOmitEdgeDeadlinesStartup)
		}
		return graph.RestoreGraphOnlyStorageForServing(ctx, rows, view)
	}); err != nil {
		t.Fatal(err)
	}
	if err := graph.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	if err := graph.CertifyStorageEdgeTombstones(ctx); err != nil {
		t.Fatal(err)
	}
	now = at
	outcomes, owner, err := graph.ApplyContributionDeletesCapturingRows(
		[]EdgeContributionKey[string]{target}, hlc.Timestamp{WallNs: 3}, at.Add(time.Hour), false,
	)
	if err != nil || len(outcomes) != 1 || !outcomes[0].Accepted || !outcomes[0].Existed {
		t.Fatalf("graph-first Contribution Delete = %v/%v", outcomes, err)
	}
	expected := graph.AppliedTombstoneWitnesses()
	published, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, snap *tarp.Snapshot, w graphstore.Writer) error {
		return owner.StoreRows(ctx, rows, snap, w, gen, StorageKeys[string]{})
	}, nil, expected)
	if err != nil {
		t.Fatal(err)
	}
	if err := graph.StorageContributionEdgeFloorsPublished(expected.Edge, published.Edge, owner); err != nil {
		t.Fatal(err)
	}
	if !graph.storage.contributionEdgeRetirements[masked].before.present || graph.storage.pendingContributionDeletes[masked] != 0 ||
		graph.edges.bucket(masked.Tail, masked.Head) != nil {
		t.Fatal("the durable expired Source did not retain its physical predecessor")
	}
	var observedSplit bool
	maintenance := func(commit func() error) error {
		if err := commit(); err != nil || !split {
			return err
		}
		return db.WithReadView(func(view *graphstore.ReadView) error {
			_, cleanFound, err := rows.GetEdge(view.Snapshot, view.Generation, clean)
			if err != nil {
				return err
			}
			_, maskedFound, err := rows.GetEdge(view.Snapshot, view.Generation, masked)
			if err == nil && !cleanFound && maskedFound && !observedSplit {
				observedSplit = true
				retirement := graph.storage.contributionEdgeRetirements[masked]
				if _, _, resident, _ := graph.vertices.PeekResident("shared"); !resident || retirement.endpointRelease != terminalTail {
					t.Fatal("the clean retirement did not hand off its shared descriptor to the pending physical owner")
				}
			}
			return err
		})
	}
	// A sweep at the earlier D4 deadline can retire the floor while the
	// acknowledged C2 still owns a physically present Source and Edge.
	if _, removed, _, err := graph.reclaimOnlineStorageWithOwner(ctx, storageMaintenance{run: maintenance, ownsSettledGraph: true}, deadline); err != nil || removed != 0 {
		t.Fatalf("D4-only expiry around an acknowledged C2 retirement = %d/%v", removed, err)
	}
	retired := graph.storage.contributionEdgeRetirements[masked]
	if !retired.before.present || retired.before.tombstone != (tombstoneEntry{}) || retired.after.tombstone != (tombstoneEntry{}) ||
		graph.storage.edgeFloors.Load().census.Tombstones != 0 {
		t.Fatalf("Edge D4 expiry discarded or failed to update C2 ownership: %+v", retired)
	}
	if omitDeadlines && (graph.edgeTombstoneDeadlines.entries != nil || graph.edgeTombstoneDeadlines.positions != nil || graph.edgeTombstoneDeadlines.peak != 0) {
		t.Fatal("C2-owned D4 expiry hydrated the compatibility heap")
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		if _, found, err := rows.GetEdge(view.Snapshot, view.Generation, masked); err != nil || !found {
			t.Fatalf("D4 expiry removed the C2-owned physical Edge: %t/%v", found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if headerDrift {
		if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
			return rows.UpdateEdge(w, gen, masked, graphstore.Edge{HLC: stamp, LastOrdinal: 1})
		}); err != nil {
			t.Fatal(err)
		}
		before := db.CommittedRevision()
		if _, _, _, err := graph.reclaimOnlineStorageWithOwner(ctx, storageMaintenance{run: maintenance, ownsSettledGraph: true}, now); !errors.Is(err, graphstore.ErrInvalidRow) ||
			!strings.Contains(err.Error(), "differs from its acknowledged Contribution retirement") || db.CommittedRevision() != before {
			t.Fatalf("Source expiry crossed its nonresident C2 predecessor: %v", err)
		}
		if err := db.WithReadView(func(view *graphstore.ReadView) error {
			got, found, err := rows.GetSource(view.Snapshot, view.Generation, masked, graphstore.SourceID{ContribID: ContribID{2}})
			if err != nil || !found || !got.Equal(expiring) {
				t.Fatalf("refused Source expiry removed its C2-owned row: %+v/%t/%v", got, found, err)
			}
			got, found, err = rows.GetSource(view.Snapshot, view.Generation, clean, graphstore.SourceID{})
			if err != nil || !found || !got.Equal(expiring) {
				t.Fatalf("refused Source expiry partially committed another bucket: %+v/%t/%v", got, found, err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return
	}
	if _, removed, _, err := graph.reclaimOnlineStorageWithOwner(ctx, storageMaintenance{run: maintenance, ownsSettledGraph: true}, now); err != nil || removed != 2 {
		t.Fatalf("combined clean and C2-masked Edge retirement = %d/%v", removed, err)
	}
	if split && !observedSplit {
		t.Fatal("expected a selected page that removes only the clean Edge header")
	}
	wantEdges := separatingEdges
	if guard {
		wantEdges++
	}
	if len(graph.storage.contributionEdgeRetirements) != 0 || graph.EdgeCount() != wantEdges {
		t.Fatal("expiry left a settled Edge or prior C2 retirement behind")
	}
	if _, _, resident, _ := graph.vertices.PeekResident("shared"); resident != guard {
		t.Fatalf("shared endpoint residency = %t with a surviving Edge = %t", resident, guard)
	}
	if _, _, resident, _ := graph.vertices.PeekResident("owned"); !resident {
		t.Fatal("expiry changed endpoint ownership for the already-applied C2 retirement")
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		floor, found, err := rows.GetFloor(view.Snapshot, view.Generation, contributionDeleteFloor(target))
		if err != nil || !found || floor.HLC.WallNs != 3 {
			t.Fatalf("C2 tombstone after expiry = %+v/%t/%v", floor, found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestOnlineVertexExpiryRefusesUnprovedOmissionBeforeCommit(t *testing.T) {
	for _, mode := range []string{"missing connected descriptor", "omitted large Receipt Vertex", "detached owner"} {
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
			now := time.Unix(1200, 0)
			at := now.Add(time.Minute)
			stamp := hlc.Timestamp{WallNs: 2}
			seeds := map[string]graphstore.Vertex[string]{
				"due":       {Value: "original", HLC: stamp, Expiration: at},
				"companion": {Value: "also due", HLC: stamp, Expiration: at},
				"head":      {Value: "head"},
				"other":     {Value: "other"},
			}
			if mode == "omitted large Receipt Vertex" {
				seeds["due"] = graphstore.Vertex[string]{
					Value: strings.Repeat("x", 16<<10), HLC: stamp, Expiration: at,
				}
			}
			incident := graphstore.EdgeKey[string]{Tail: "due", Head: "head"}
			owned := graphstore.EdgeKey[string]{Tail: "other", Head: "head"}
			writeEdge := func(gen uint64, w graphstore.Writer, key graphstore.EdgeKey[string]) error {
				return putTestResetEdge(rows, w, gen, key, graphstore.Edge{}, graphstore.Source{Weight: 1})
			}
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				for key, seed := range seeds {
					if err := rows.PutVertex(w, gen, key, seed); err != nil {
						return err
					}
				}
				switch mode {
				case "missing connected descriptor":
					return writeEdge(gen, w, incident)
				case "detached owner":
					return writeEdge(gen, w, owned)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := rows.BuildSourceOrder(ctx, db); err != nil {
				t.Fatal(err)
			}
			graph := NewGraphCacheWithStaging[string, string](0)
			graph.applicationClock = func() time.Time { return now }
			if err := db.WithReadView(func(view *graphstore.ReadView) error {
				if mode == "omitted large Receipt Vertex" {
					return graph.RestoreReceiptStorageForServing(ctx, rows, view)
				}
				return graph.RestoreGraphOnlyStorageForServing(ctx, rows, view)
			}); err != nil {
				t.Fatal(err)
			}
			if err := graph.CompleteStorageRecovery(ctx); err != nil {
				t.Fatal(err)
			}
			expected := graphstore.ErrInvalidRow
			switch mode {
			case "missing connected descriptor":
				if !graph.vertices.Detach("due") {
					t.Fatal("fixture did not start with its required descriptor")
				}
			case "omitted large Receipt Vertex":
				if _, _, found, _ := graph.vertices.PeekResident("due"); found {
					t.Fatal("large isolated Receipt Vertex retained a descriptor")
				}
			case "detached owner":
				bucket, _, _ := graph.edges.delete(owned.Tail, owned.Head)
				if bucket == nil {
					t.Fatal("fixture missing the detached owner's retained bucket")
				}
				graph.storage.retainDetachedReset(owned, bucket)
				expected = graphstore.ErrGenerationChanged
			}
			beforeCount, beforeCausal := graph.VertexCount(), graph.CausalMetadataStats()
			gates := 0
			maintenance := func(commit func() error) error {
				gates++
				return commit()
			}
			now = at
			if mode == "omitted large Receipt Vertex" {
				if _, _, _, err := graph.reclaimOnlineStorage(ctx, maintenance, now); err != nil || graph.VertexCount() != beforeCount-2 {
					t.Fatalf("large isolated Receipt expiry: count=%d, error=%v", graph.VertexCount(), err)
				}
				return
			}
			if count, _, _, err := graph.reclaimOnlineStorage(ctx, maintenance, now); !errors.Is(err, expected) ||
				count != 0 || !errors.Is(graph.StorageError(), expected) || gates != 1 {
				t.Fatalf("unproved expiry = %d/%v, fault=%v, gates=%d", count, err, graph.StorageError(), gates)
			}
			if graph.VertexCount() != beforeCount || graph.CausalMetadataStats() != beforeCausal {
				t.Fatal("refused expiry changed the applied Vertex census or causal state")
			}
			if err := db.WithReadView(func(view *graphstore.ReadView) error {
				for key, want := range seeds {
					if got, found, err := rows.GetVertex(view.Snapshot, view.Generation, key); err != nil || !found ||
						got.Value != want.Value || got.HLC != want.HLC || !got.Expiration.Equal(want.Expiration) {
						t.Fatalf("refused expiry changed selected Vertex %q: present=%t, error=%v", key, found, err)
					}
				}
				if mark, err := graphstore.VertexExpiryWatermark(ctx, view.Snapshot, view.Generation); err != nil || !mark.IsZero() {
					t.Fatalf("refused expiry published its watermark: %v/%v", mark, err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestOnlineStructuralRetirementDefersBucketGrowthAtWriter(t *testing.T) {
	for _, profile := range []string{"graph only", "receipt"} {
		t.Run(profile, func(t *testing.T) {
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
			addSources := func(edits *graphstore.EdgeSourceEdits, first, last uint64) error {
				for ordinal := first; ordinal <= last; ordinal++ {
					weight := float32(1)
					if ordinal%2 == 0 {
						weight = -1
					}
					if err := edits.Replace(graphstore.SourceID{Ordinal: ordinal}, nil, &graphstore.Source{Weight: weight}); err != nil {
						return err
					}
				}
				return nil
			}
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
				return errors.Join(
					rows.PutVertex(w, gen, key.Tail, graphstore.Vertex[string]{}),
					rows.PutVertex(w, gen, key.Head, graphstore.Vertex[string]{}),
					rows.StageEdgeSources(ctx, w, key, nil, &graphstore.Edge{LastOrdinal: 2}, func(edits *graphstore.EdgeSourceEdits) error {
						return addSources(edits, 1, 2)
					}),
					rows.MarkSourceOrder(w, gen),
				)
			}); err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(rows.EnsureIncomingEdgeIndex(ctx, db), db.EnsureTombstoneDeadlines(ctx), db.EnsureTopologyStats(ctx)); err != nil {
				t.Fatal(err)
			}
			g := NewGraphCacheWithStaging[string, string](0)
			EnableStorageKeyPrefixIndex(g)
			if err := g.EnableDurableContributionTombstoneRecovery(); err != nil {
				t.Fatal(err)
			}
			now := time.Unix(1000, 0)
			g.applicationClock = func() time.Time { return now }
			g.RetainDanglingEdgeHistory()
			restore := g.RestoreGraphOnlyStorageWithConnectedOmission
			if profile == "receipt" {
				restore = g.RestoreReceiptStorageWithConnectedOmission
			}
			if err := db.WithReadView(func(view *graphstore.ReadView) error {
				return restore(ctx, rows, view)
			}); err != nil {
				t.Fatal(err)
			}
			if err := g.CompleteStorageRecovery(ctx); err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(g.CertifyStorageVertexTombstones(ctx), g.CertifyStorageContributionTombstones(ctx), g.CertifyStorageEdgeTombstones(ctx)); err != nil {
				t.Fatal(err)
			}
			if !g.UsesSettledUnprojectedEdgeHeaders() {
				t.Fatal("fixture did not select durable Edge topology")
			}
			old, err := db.Read()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = old.Close() }()

			const grownSources = 256
			grew := false
			maintenance := storageMaintenance{ownsSettledGraph: true, run: func(commit func() error) error {
				if !grew {
					grew = true
					if err := db.UpdateRows(ctx, func(_ uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
						return rows.StageEdgeSources(ctx, w, key, nil, &graphstore.Edge{LastOrdinal: grownSources},
							func(edits *graphstore.EdgeSourceEdits) error { return addSources(edits, 3, grownSources) })
					}); err != nil {
						return err
					}
				}
				return commit()
			}}
			checkCount := func(view *graphstore.ReadView, want int) {
				t.Helper()
				got, err := rows.CountEdgeSourcesUpTo(ctx, view.Rows(), key, grownSources+1)
				if err != nil || got != want {
					t.Fatalf("selected Source count = %d/%v, want %d", got, err, want)
				}
			}
			var stats GCSweepStats
			removed, dangling, more, err := g.reclaimStoredStructuralEdges(ctx, maintenance, now, &stats)
			if err != nil || !grew || removed != 0 || dangling != 0 || more || stats.DeferredStructuralEdges != 1 {
				t.Fatalf("grown writer candidate was not deferred: grown=%t, removed=%d/%d, more=%t, stats=%+v, err=%v",
					grew, removed, dangling, more, stats, err)
			}
			if err := db.WithReadView(func(view *graphstore.ReadView) error {
				checkCount(view, grownSources)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if db.StorageObservation().GraphSourceRetirementPendingPairs != 0 {
				t.Fatal("writer recheck published retirement without a Source proof")
			}

			if _, removed, dangling, err := g.reclaimOnlineStorageWithOwner(ctx, maintenance, now); err != nil || removed != 1 || dangling != 0 {
				t.Fatalf("resumed bounded retirement = %d/%d/%v", removed, dangling, err)
			}
			if err := db.WithReadView(func(view *graphstore.ReadView) error {
				return rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, key)
			}); err != nil {
				t.Fatal(err)
			}
			checkCount(old, 2)
		})
	}
}
