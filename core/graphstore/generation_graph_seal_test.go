package graphstore

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/lantern/core/graphstore/internal/topology"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestPublishAndPinSealedGraphKeepsSelectedCutAcrossServiceWrites(t *testing.T) {
	ctx := t.Context()
	db, rows := openGraphSealTestStore(t)
	if err := db.Update(func(gen uint64, _ *tarp.Snapshot, batch *tarp.WriteBatch) error {
		return rows.PutVertex(batch, gen, "key", Vertex[string]{Value: "previous"})
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureVertexTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	previous, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := previous.Close(); err != nil {
			t.Error(err)
		}
	}()
	priorWitness, err := previous.VertexTombstoneWitness(ctx)
	if err != nil || !priorWitness.Certified() {
		t.Fatalf("previous cut witness = %+v/%v", priorWitness, err)
	}
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	service := append(ServicePrefix(target.ID()), 'k')
	if err := target.Apply(func(gen uint64, writer Writer) error {
		writer.Put(service, []byte("staged"))
		return errors.Join(rows.PutVertex(writer, gen, "key", Vertex[string]{Value: "selected"}),
			rows.MarkIncomingEdgeIndex(writer, gen), rows.MarkSourceOrder(writer, gen))
	}); err != nil {
		t.Fatal(err)
	}
	if err := target.BuildTopologyStats(ctx); err != nil {
		t.Fatal(err)
	}
	if err := target.BuildVertexTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	if view, selected, err := target.PublishAndPinSealedGraph(ctx, nil); view != nil || selected || !errors.Is(err, ErrGenerationGraphUnverified) {
		t.Fatalf("unsealed publish = %v/%t/%v", view, selected, err)
	}
	if err := rows.SealStagedGraph(ctx, target, time.Unix(100, 0)); err != nil {
		t.Fatal(err)
	}
	denied := errors.New("selection denied")
	validate := func(active, staged uint64, snapshot *tarp.Snapshot) error {
		if active != previous.Generation || staged != target.ID() {
			t.Fatalf("unexpected cuts %d → %d", active, staged)
		}
		return denied
	}
	if view, selected, err := target.PublishAndPinSealedGraph(ctx, validate); view != nil || selected || !errors.Is(err, denied) {
		t.Fatalf("refused publish = %v/%t/%v", view, selected, err)
	}
	if err := target.Apply(func(gen uint64, writer Writer) error {
		writer.Delete(vertexTombstoneRevisionKey(gen))
		return nil
	}); !errors.Is(err, ErrGenerationGraphSealed) {
		t.Fatalf("modified D4 revision after seal: %v", err)
	}
	view, selectedWitness, selected, err := target.PublishAndPinSealedGraphWithVertexTombstoneWitness(ctx, nil, priorWitness)
	if err != nil || !selected || view == nil || !selectedWitness.Certified() || selectedWitness == priorWitness {
		t.Fatalf("guarded publish and pin = %v/%+v/%t/%v", view, selectedWitness, selected, err)
	}
	defer func() {
		if err := view.Close(); err != nil {
			t.Error(err)
		}
	}()
	if view.Generation != target.ID() || view.Lineage() != target.ID() || view.Revision != target.baseRevision+1 {
		t.Fatalf("selected cut = %d/%d/%d", view.Generation, view.Lineage(), view.Revision)
	}
	if err := db.Update(func(gen uint64, _ *tarp.Snapshot, batch *tarp.WriteBatch) error {
		if gen != target.ID() {
			t.Fatalf("service update selected generation %d", gen)
		}
		batch.Put(service, []byte("advanced"))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !target.MatchesSelectedRead(view) || target.MatchesSelectedRead(previous) {
		t.Fatal("selected read check accepted the predecessor or rejected the immutable marker pin")
	}
	if found, err := view.VertexTombstoneWitness(ctx); err != nil || found != selectedWitness {
		t.Fatalf("exact pin witness = %+v/%v, want %+v", found, err, selectedWitness)
	}
	if late, err := target.PinSelectedSealedGraph(ctx); late != nil || !errors.Is(err, ErrGenerationChanged) {
		t.Fatalf("late pin = %v/%v", late, err)
	}
	for _, cut := range []struct {
		view *ReadView
		want string
	}{{previous, "previous"}, {view, "selected"}} {
		vertex, present, err := rows.GetVertex(cut.view.Snapshot, cut.view.Generation, "key")
		if err != nil || !present || vertex.Value != cut.want {
			t.Fatalf("pinned Vertex = %+v/%t/%v, want %q", vertex, present, err, cut.want)
		}
	}
	if got, err := view.Snapshot.Get(service); err != nil || string(got) != "staged" {
		t.Fatalf("pinned Service row = %q/%v", got, err)
	}
	if err := db.WithReadView(func(current *ReadView) error {
		if target.MatchesSelectedRead(current) {
			t.Fatal("selected read check accepted a later Service revision")
		}
		if found, err := current.VertexTombstoneWitness(ctx); err != nil || found != selectedWitness {
			t.Fatalf("service write changed D4 witness: %+v/%v", found, err)
		}
		got, err := current.Snapshot.Get(service)
		if err != nil || string(got) != "advanced" || current.Revision != view.Revision+1 {
			t.Fatalf("active Service row = %q/%v at revision %d", got, err, current.Revision)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestMatchesSelectedReadRequiresGraphSeal(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	if err := target.Publish(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if err := db.WithReadView(func(view *ReadView) error {
		if view.Generation != target.ID() || target.MatchesSelectedRead(view) {
			t.Fatal("unsealed selection could authorize the verified rebuild")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestSealStagedGraphVerifiesExactRecoveryRows(t *testing.T) {
	ctx := t.Context()
	db, rows := openGraphSealTestStore(t)
	at := time.Unix(100, 10).UTC()
	edge := EdgeKey[string]{Tail: "a\x00", Head: "b"}
	other := EdgeKey[string]{Tail: "c", Head: "d"}
	stamp := hlc.Timestamp{WallNs: 5, Logical: 1, NodeID: hlc.NodeID{1}}
	floor := FloorKey[string]{Kind: VertexTombstone, Key: "deleted"}
	id := SourceID{ContribID: [24]byte{1}}
	value := Source{HLC: stamp, Weight: 7, Expiration: at}

	for _, tc := range []struct {
		name   string
		tamper func(uint64, Writer) error
	}{
		{name: "missing exact incoming pairs despite equal degrees", tamper: func(gen uint64, w Writer) error {
			// Swap the two incoming tails' heads. Every degree and total
			// remains correct, but the physical pairing has been corrupted.
			_, oldFirst, err := rows.edgeKeys(gen, edge)
			if err != nil {
				return err
			}
			_, oldSecond, err := rows.edgeKeys(gen, other)
			if err != nil {
				return err
			}
			_, aliasFirst, err := rows.edgeKeys(gen, EdgeKey[string]{Tail: edge.Tail, Head: other.Head})
			if err != nil {
				return err
			}
			_, aliasSecond, err := rows.edgeKeys(gen, EdgeKey[string]{Tail: other.Tail, Head: edge.Head})
			if err != nil {
				return err
			}
			w.Delete(oldFirst)
			w.Delete(oldSecond)
			w.Put(aliasFirst, nil)
			w.Put(aliasSecond, nil)
			return nil
		}},
		{name: "nonempty incoming projection", tamper: func(gen uint64, w Writer) error {
			_, key, err := rows.edgeKeys(gen, edge)
			if err == nil {
				w.Put(key, []byte{1})
			}
			return err
		}},
		{name: "wrong degree value", tamper: func(gen uint64, w Writer) error {
			key, err := topology.Key(gen, edge.Tail)
			if err == nil {
				w.Put(key, topology.EncodeCounts(1, 1))
			}
			return err
		}},
		{name: "otherwise valid extra degree", tamper: func(gen uint64, w Writer) error {
			key, err := topology.Key(gen, "z")
			if err == nil {
				w.Put(key, topology.EncodeCounts(1, 0))
			}
			return err
		}},
		{name: "incorrect totals", tamper: func(gen uint64, w Writer) error {
			key, err := rowcodec.FamilyPrefix(gen, rowcodec.TopologyFamily)
			if err == nil {
				w.Put(key, topology.EncodeCounts(1, 2))
			}
			return err
		}},
		{name: "wrong Source order HLC", tamper: func(gen uint64, w Writer) error {
			tuple, err := rows.sourceTuple(gen, rowcodec.SourceFamily, edge, id)
			if err != nil {
				return err
			}
			current, err := tuple.OrderKey(stamp)
			if err != nil {
				return err
			}
			alias, err := tuple.OrderKey(hlc.Timestamp{WallNs: stamp.WallNs + 1})
			if err != nil {
				return err
			}
			w.Delete(current)
			w.Put(alias, nil)
			return nil
		}},
		{name: "wrong Vertex projection HLC or TTL", tamper: func(gen uint64, w Writer) error {
			key, err := rows.vertexKey(gen, rowcodec.VertexMetadataFamily, edge.Tail)
			if err != nil {
				return err
			}
			data, err := rows.encodeVertex(edge.Tail, Vertex[string]{Value: "finite", Expiration: at.Add(time.Nanosecond)})
			if err != nil {
				return err
			}
			header, err := encodeVertexHeader(data)
			if err != nil {
				return err
			}
			w.Put(key, header)
			return nil
		}},
		{name: "changed Vertex attachment retaining its clock size and expiry", tamper: func(gen uint64, w Writer) error {
			key, err := rows.vertexKey(gen, rowcodec.VertexFamily, edge.Tail)
			if err != nil {
				return err
			}
			data, err := rows.encodeVertex(edge.Tail, Vertex[string]{Value: "forged", Expiration: at, HLC: stamp})
			if err != nil {
				return err
			}
			w.Put(key, data)
			return nil
		}},
		{name: "untimed D4", tamper: func(gen uint64, w Writer) error {
			key, err := rows.floorKey(gen, floor)
			if err == nil {
				w.Put(key, rowcodec.AppendMetadata(nil, time.Time{}, stamp))
			}
			return err
		}},
		{name: "exact bounded cut with mixed TTLs, D3 and D4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target, err := db.BeginGeneration()
			if err != nil {
				t.Fatal(err)
			}
			defer target.Abort()
			if err := target.Apply(func(gen uint64, w Writer) error {
				return errors.Join(
					rows.PutVertex(w, gen, edge.Tail, Vertex[string]{Value: "finite", Expiration: at, HLC: stamp}),
					rows.PutVertex(w, gen, edge.Head, Vertex[string]{Value: "permanent", HLC: stamp}),
					rows.PutEdge(w, gen, edge, Edge{}), rows.PutEdge(w, gen, other, Edge{}),
					rows.ReplaceSource(w, gen, edge, id, nil, &value),
					rows.PutFloor(w, gen, floor, Floor{HLC: stamp, Expiration: at.Add(time.Second)}),
					rows.PutFloor(w, gen, FloorKey[string]{Kind: VertexBarrier, Key: edge.Tail}, Floor{HLC: stamp}),
					rows.MarkIncomingEdgeIndex(w, gen), rows.MarkSourceOrder(w, gen),
				)
			}); err != nil {
				t.Fatal(err)
			}
			if err := target.BuildTopologyStats(ctx); err != nil {
				t.Fatal(err)
			}
			if tc.tamper != nil {
				if err := target.Apply(tc.tamper); err != nil {
					t.Fatal(err)
				}
				if err := rows.SealStagedGraph(ctx, target, at); !errors.Is(err, ErrInvalidRow) {
					t.Fatalf("malformed Graph seal = %v", err)
				}
				if err := target.Publish(ctx, nil); !errors.Is(err, ErrGenerationGraphUnverified) {
					t.Fatalf("failed verification allowed Publish: %v", err)
				}
				return
			}
			if err := rows.SealStagedGraph(ctx, target, at); err != nil {
				t.Fatal(err)
			}
			if err := target.Publish(ctx, nil); err != nil {
				t.Fatal(err)
			}
			if err := db.WithReadView(func(view *ReadView) error {
				v, found, err := rows.GetVertex(view.Snapshot, view.Generation, edge.Tail)
				if err != nil || !found || v.HLC != stamp || !v.Expiration.Equal(at) {
					t.Fatalf("preflight altered an elapsed Vertex: %+v/%t/%v", v, found, err)
				}
				fold, err := rows.Recovery(view.Rows()).SummarizeEdgeSources(ctx, edge, Edge{}, at)
				if err != nil || fold.Count != 0 || fold.Retained.Count != 1 || fold.Retained.Weight != value.Weight {
					t.Fatalf("preflight changed expired Source: %+v/%v", fold, err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestSealNormalizedStagedGraph(t *testing.T) {
	at := time.Unix(100, 0).UTC()
	for _, family := range []string{"empty Edge", "elapsed Source", "elapsed Vertex", "elapsed floor"} {
		t.Run(family, func(t *testing.T) {
			ctx := t.Context()
			db, rows := openGraphSealTestStore(t)
			prior := db.CommittedRevision()
			target, err := db.BeginGeneration()
			if err != nil {
				t.Fatal(err)
			}
			defer target.Abort()
			key := EdgeKey[string]{Tail: "tail", Head: "head"}
			stamp := hlc.Timestamp{WallNs: 1, NodeID: db.NodeID()}
			if err := target.Apply(func(gen uint64, w Writer) error {
				if err := errors.Join(rows.PutEdge(w, gen, key, Edge{}), rows.MarkIncomingEdgeIndex(w, gen), rows.MarkSourceOrder(w, gen)); err != nil {
					return err
				}
				switch family {
				case "elapsed Source":
					return rows.PutSource(w, gen, key, SourceID{ContribID: [24]byte{1}}, Source{HLC: stamp, Expiration: at})
				case "elapsed Vertex":
					return rows.PutVertex(w, gen, key.Tail, Vertex[string]{HLC: stamp, Expiration: at})
				case "elapsed floor":
					return rows.PutFloor(w, gen, FloorKey[string]{Kind: VertexTombstone, Key: key.Head}, Floor{HLC: stamp, Expiration: at})
				default:
					return nil
				}
			}); err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(target.BuildTopologyStats(ctx), target.BuildTombstoneDeadlines(ctx)); err != nil {
				t.Fatal(err)
			}
			err = rows.SealNormalizedStagedGraph(ctx, target, at)
			if family == "empty Edge" {
				if err != nil {
					t.Fatalf("an empty physical Edge failed normalized sealing: %v", err)
				}
				return
			}
			if !errors.Is(err, ErrInvalidRow) || !errors.Is(target.Publish(ctx, nil), ErrGenerationGraphUnverified) ||
				db.CommittedRevision() != prior {
				t.Fatalf("normalized sealing admitted elapsed rows: revision=%d err=%v", db.CommittedRevision(), err)
			}
		})
	}
}

func TestSealStagedGraphFencesWritersAndSelection(t *testing.T) {
	ctx := t.Context()
	db, rows := openGraphSealTestStore(t)
	at := time.Unix(100, 0)
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	if err := target.Apply(func(gen uint64, w Writer) error {
		return errors.Join(rows.MarkIncomingEdgeIndex(w, gen), rows.MarkSourceOrder(w, gen))
	}); err != nil {
		t.Fatal(err)
	}
	if err := target.BuildTopologyStats(ctx); err != nil {
		t.Fatal(err)
	}
	service := target.NewBatch(ctx, 8, 4096)
	if err := rows.PutVertex(service, target.ID(), "before", Vertex[string]{Value: "before"}); err != nil {
		t.Fatal(err)
	}
	if err := service.Flush(); err != nil {
		t.Fatal(err)
	}
	queued := target.NewBatch(ctx, 8, 4096)
	if err := rows.PutVertex(queued, target.ID(), "late", Vertex[string]{Value: "late"}); err != nil {
		t.Fatal(err)
	}
	witness := func(gen uint64, family byte) []byte { return append(ServicePrefix(gen), family) }
	if err := target.sealGraph(ctx, func(cut GenerationRows) error {
		if err := target.Publish(ctx, nil); !errors.Is(err, ErrGenerationGraphUnverified) {
			t.Fatalf("Publish during verification = %v", err)
		}
		if err := target.Apply(func(gen uint64, w Writer) error {
			w.Put(witness(gen, 1), []byte("mixed"))
			return rows.PutVertex(w, gen, "late", Vertex[string]{Value: "late"})
		}); !errors.Is(err, ErrGenerationGraphSealed) {
			t.Fatalf("mixed Apply during seal = %v", err)
		}
		if err := queued.Flush(); !errors.Is(err, ErrGenerationGraphSealed) {
			t.Fatalf("previously queued Graph batch during seal = %v", err)
		}
		if err := target.Apply(func(gen uint64, w Writer) error {
			w.Put(witness(gen, 2), []byte("service during seal"))
			return nil
		}); err != nil {
			return err
		}
		return rows.Recovery(cut).verifyGraph(ctx, at, false)
	}); err != nil {
		t.Fatal(err)
	}
	service.Put(witness(target.ID(), 3), []byte("service after seal"))
	if err := service.Flush(); err != nil {
		t.Fatal(err)
	}
	if view, err := target.PinSelectedSealedGraph(ctx); !errors.Is(err, ErrGenerationChanged) {
		if view != nil {
			_ = view.Close()
		}
		t.Fatalf("pin before selection: %v", err)
	}
	if err := target.Publish(ctx, func(_, staged uint64, snap *tarp.Snapshot) error {
		if _, err := snap.Get(witness(staged, 1)); !errors.Is(err, tarp.ErrNotFound) {
			t.Fatalf("rejected mixed Apply partially landed: %v", err)
		}
		for family, want := range map[byte]string{2: "service during seal", 3: "service after seal"} {
			if actual, err := snap.Get(witness(staged, family)); err != nil || string(actual) != want {
				t.Fatalf("Service row %d = %q/%v", family, actual, err)
			}
		}
		if _, found, err := rows.GetVertex(snap, staged, "late"); err != nil || found {
			t.Fatalf("sealed Graph gained queued Vertex: %t/%v", found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	view, err := target.PinSelectedSealedGraph(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = view.Close() }()
	if view.Generation != target.ID() || view.Revision != target.baseRevision+1 {
		t.Fatalf("selected pin generation/revision = %d/%d", view.Generation, view.Revision)
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		w.Put(witness(gen, 4), []byte("newer active revision"))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if current, err := target.PinSelectedSealedGraph(ctx); !errors.Is(err, ErrGenerationChanged) {
		if current != nil {
			_ = current.Close()
		}
		t.Fatalf("pin after same-generation drift: %v", err)
	}
	if _, err := view.Snapshot.Get(witness(view.Generation, 4)); !errors.Is(err, tarp.ErrNotFound) {
		t.Fatalf("selected pin gained newer rows: %v", err)
	}
}

func TestSealStagedGraphRejectsInterruptedVerification(t *testing.T) {
	for _, name := range []string{"canceled", "stale active revision"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			db, rows := openGraphSealTestStore(t)
			target, err := db.BeginGeneration()
			if err != nil {
				t.Fatal(err)
			}
			defer target.Abort()
			if err := target.Apply(func(gen uint64, w Writer) error {
				return errors.Join(rows.MarkIncomingEdgeIndex(w, gen), rows.MarkSourceOrder(w, gen))
			}); err != nil {
				t.Fatal(err)
			}
			if err := target.BuildTopologyStats(ctx); err != nil {
				t.Fatal(err)
			}
			wantErr, wantPublish := context.Canceled, ErrGenerationGraphUnverified
			err = target.sealGraph(ctx, func(cut GenerationRows) error {
				if err := rows.Recovery(cut).verifyGraph(ctx, time.Unix(100, 0), false); err != nil {
					return err
				}
				if name == "canceled" {
					cancel()
					return nil
				}
				wantErr, wantPublish = ErrGenerationChanged, ErrGenerationChanged
				return db.UpdateRows(ctx, func(active uint64, _ *tarp.Snapshot, w Writer) error {
					return rows.PutVertex(w, active, "newer", Vertex[string]{Value: "active"})
				})
			})
			if !errors.Is(err, wantErr) {
				t.Fatalf("interrupted seal = %v, want %v", err, wantErr)
			}
			if err := target.Publish(t.Context(), nil); !errors.Is(err, wantPublish) {
				t.Fatalf("interrupted verification allowed publication: %v, want %v", err, wantPublish)
			}
		})
	}
}

func openGraphSealTestStore(t *testing.T) (*DB, *Rows[string, string]) {
	t.Helper()
	db, err := Open(t.Context(), t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	return db, rows
}
