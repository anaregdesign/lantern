package graphstore

import (
	"context"
	"errors"
	"strings"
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
	at := time.Unix(100, 0)
	if err := rows.SealStagedGraph(ctx, target, at); err != nil {
		t.Fatal(err)
	}
	if err := rows.SealNormalizedStagedGraph(ctx, target, at); !errors.Is(err, ErrGenerationGraphSealed) {
		t.Fatalf("ordinary sealed Graph was allowed to reseal: %v", err)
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
	if target.SelectedGraphNormalizedAt(view, at) {
		t.Fatal("ordinary seal gave the selected pin a normalization proof")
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
	unvalidated := *rows
	rows.validate = func(key, value string, _ time.Time) error {
		if value == "permanent" && key != edge.Head {
			return errors.New("payload belongs to a different Vertex")
		}
		return nil
	}
	stamp := hlc.Timestamp{WallNs: 5, Logical: 1, NodeID: hlc.NodeID{1}}
	barrier := FloorKey[string]{Kind: VertexBarrier, Key: edge.Tail}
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
		{name: "paired Vertex attachment with invalid payload identity", tamper: func(gen uint64, w Writer) error {
			return unvalidated.PutVertex(w, gen, edge.Tail, Vertex[string]{Value: "permanent", Expiration: at, HLC: stamp})
		}},
		{name: "noncanonical Vertex D3 tuple", tamper: func(gen uint64, w Writer) error {
			key, err := rows.floorKey(gen, barrier)
			if err == nil {
				w.Put(append(key, 1), rowcodec.AppendMetadata(nil, time.Time{}, stamp))
			}
			return err
		}},
		{name: "timed Vertex D3", tamper: func(gen uint64, w Writer) error {
			key, err := rows.floorKey(gen, barrier)
			if err == nil {
				w.Put(key, rowcodec.AppendMetadata(nil, at, stamp))
			}
			return err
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
					rows.PutFloor(w, gen, barrier, Floor{HLC: stamp}),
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
	t.Run("wide disjoint Vertex and D3 need no comparison encodings", checkSealWideVertexAndBarrier)
}

type sealObservedKeyCodec struct {
	tarp.StringCodec
	encoding, decoding func(int)
}

func (c sealObservedKeyCodec) Encode(key string) ([]byte, error) {
	c.encoding(len(key))
	return c.StringCodec.Encode(key)
}

func (c sealObservedKeyCodec) Decode(data []byte) (string, error) {
	c.decoding(len(data))
	return c.StringCodec.Decode(data)
}

func checkSealWideVertexAndBarrier(t *testing.T) {
	ctx := t.Context()
	db, _ := openGraphSealTestStore(t)
	at := time.Unix(100, 0).UTC()
	key := "data:a" + strings.Repeat("v\x00", 24<<10)
	barrier := FloorKey[string]{Kind: VertexBarrier, Key: "data:z" + strings.Repeat("\x00", 32<<10)}
	floor := Floor{HLC: hlc.Timestamp{WallNs: 5, NodeID: db.NodeID()}}
	vertex := Vertex[string]{Value: strings.Repeat("p", 96<<10), HLC: floor.HLC, Expiration: at.Add(time.Second)}
	var sealing bool
	var encoded []int
	var barrierDecodes, payloadChecks int
	keys := sealObservedKeyCodec{
		encoding: func(width int) {
			if sealing {
				encoded = append(encoded, width)
			}
		},
		decoding: func(width int) {
			if sealing && width == len(barrier.Key) {
				barrierDecodes++
			}
		},
	}
	rows, err := NewValidatedRows(keys, tarp.StringCodec{}, func(k, v string, expires time.Time) error {
		if sealing {
			payloadChecks++
		}
		if k != key || v != vertex.Value || !expires.Equal(vertex.Expiration) {
			return errors.New("wrong Vertex semantics")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	target, err := db.BeginSnapshotGenerationContext(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	if err := target.Apply(func(gen uint64, w Writer) error {
		return errors.Join(rows.PutVertex(w, gen, key, vertex), rows.PutFloor(w, gen, barrier, floor),
			rows.MarkIncomingEdgeIndex(w, gen), rows.MarkSourceOrder(w, gen))
	}); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(target.BuildTopologyStats(ctx), target.BuildTombstoneDeadlines(ctx)); err != nil {
		t.Fatal(err)
	}
	sealing = true
	if err := rows.SealNormalizedStagedGraph(ctx, target, at); err != nil {
		t.Fatal(err)
	}
	sealing = false
	if len(encoded) != 0 || barrierDecodes != 1 || payloadChecks != 1 {
		t.Fatalf("seal comparison encodes (bytes) = %v, D3 decodes = %d, Vertex semantic checks = %d", encoded, barrierDecodes, payloadChecks)
	}
}

func TestSealNormalizedStagedGraph(t *testing.T) {
	at := time.Unix(100, 0).UTC()
	for _, tc := range []struct {
		name string
		want string
	}{
		{name: "empty Edge"},
		{name: "live ordered Source"},
		{name: "elapsed Source", want: "normalized staged Graph contains an elapsed Source"},
		{name: "elapsed Vertex", want: "normalized staged Graph contains an elapsed Vertex"},
		{name: "elapsed floor", want: "normalized staged Graph contains an elapsed floor"},
		{name: "missing incoming marker", want: "staged graph projections"},
		{name: "orphan Edge census", want: "Edge floor census without a deadline marker"},
	} {
		t.Run(tc.name, func(t *testing.T) {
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
				switch tc.name {
				case "live ordered Source", "elapsed Source":
					expiration := at
					if tc.name == "live ordered Source" {
						expiration = at.Add(time.Nanosecond)
					}
					source := Source{HLC: stamp, Expiration: expiration}
					return rows.ReplaceSource(w, gen, key, SourceID{ContribID: [24]byte{1}}, nil, &source)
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
			if tc.name == "missing incoming marker" || tc.name == "orphan Edge census" {
				if err := target.Apply(func(gen uint64, w Writer) error {
					if tc.name == "missing incoming marker" {
						key, err := rowcodec.FamilyPrefix(gen, rowcodec.IncomingEdgeFamily)
						if err != nil {
							return err
						}
						w.Delete(key)
					} else {
						index := tombstoneDeadlineIndexes[edgeDeadlineIndex]
						w.Delete(deadlineRowPrefix(gen, index.family))
						w.Delete(index.revisionKey(gen))
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			err = rows.SealNormalizedStagedGraph(ctx, target, at)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("valid hidden graph failed normalized sealing: %v", err)
				}
				return
			}
			if !errors.Is(err, ErrInvalidRow) || !strings.Contains(err.Error(), tc.want) ||
				!errors.Is(target.Publish(ctx, nil), ErrGenerationGraphUnverified) || db.CommittedRevision() != prior {
				t.Fatalf("normalized seal for %s: revision=%d err=%v", tc.name, db.CommittedRevision(), err)
			}
		})
	}
}

func TestSealNormalizedStagedGraphChecksExactTombstoneOwners(t *testing.T) {
	ctx := t.Context()
	db, rows := openGraphSealTestStore(t)
	at := time.Unix(100, 0).UTC()
	if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	witnesses := func(view *ReadView) TombstoneWitnesses {
		t.Helper()
		vertex, e1 := view.VertexTombstoneWitness(ctx)
		contribution, e2 := view.ContributionTombstoneWitness(ctx)
		edge, e3 := view.EdgeTombstoneWitness(ctx)
		if err := errors.Join(e1, e2, e3); err != nil || !vertex.Certified() || !contribution.Certified() || !edge.Certified() {
			t.Fatalf("floor witnesses unavailable: %v", err)
		}
		return TombstoneWitnesses{Vertex: vertex, Contribution: contribution, Edge: edge}
	}
	previous, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer previous.Close()
	stale := witnesses(previous)
	floor := Floor{HLC: hlc.Timestamp{WallNs: 1, NodeID: db.NodeID()}, Expiration: at.Add(time.Second)}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		return errors.Join(
			rows.PutVertex(w, gen, "key", Vertex[string]{Value: "active"}),
			rows.PutFloor(w, gen, FloorKey[string]{Kind: VertexTombstone, Key: "deleted"}, floor),
			rows.PutFloor(w, gen, FloorKey[string]{Kind: ContributionTombstone, Tail: "tail", Head: "head", ContribID: [24]byte{1}}, floor),
			rows.PutFloor(w, gen, FloorKey[string]{Kind: EdgeTombstone, Tail: "tail", Head: "head"}, floor),
		)
	}); err != nil {
		t.Fatal(err)
	}
	active, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer active.Close()
	current := witnesses(active)
	if stale.Vertex == current.Vertex || stale.Contribution == current.Contribution || stale.Edge == current.Edge {
		t.Fatal("fixture did not advance all three acknowledged owners")
	}
	newTarget := func(withVertexDeadline bool) *Generation {
		t.Helper()
		target, err := db.BeginSnapshotGenerationContext(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(target.Abort)
		if err := target.Apply(func(gen uint64, w Writer) error {
			return errors.Join(rows.PutVertex(w, gen, "key", Vertex[string]{Value: "selected", Expiration: at.Add(time.Second)}),
				rows.MarkIncomingEdgeIndex(w, gen), rows.MarkSourceOrder(w, gen))
		}); err != nil {
			t.Fatal(err)
		}
		indexes := tombstoneDeadlineIndexes[:]
		if !withVertexDeadline {
			indexes = indexes[1:]
		}
		if err := errors.Join(target.BuildTopologyStats(ctx), target.buildTombstoneDeadlines(ctx, indexes)); err != nil {
			t.Fatal(err)
		}
		// Invalid input and an already canceled call must leave it possible
		// to build and verify the original hidden graph.
		if err := rows.SealNormalizedStagedGraph(ctx, target, time.Time{}); !errors.Is(err, ErrInvalidRow) {
			t.Fatalf("unsampled normalization: %v", err)
		}
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		if err := rows.SealNormalizedStagedGraph(canceled, target, at); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled normalization: %v", err)
		}
		if err := rows.SealNormalizedStagedGraph(ctx, target, at); err != nil {
			t.Fatal(err)
		}
		if err := rows.SealNormalizedStagedGraph(ctx, target, at); !errors.Is(err, ErrGenerationGraphSealed) {
			t.Fatalf("verified graph was allowed to reseal: %v", err)
		}
		return target
	}
	refused := func(target *Generation, expected TombstoneWitnesses, want string) {
		t.Helper()
		visit := func(uint64, uint64, *tarp.Snapshot) error {
			t.Fatal("unproved owner reached selection callback")
			return nil
		}
		pin, evidence, selected, err := target.PublishAndPinSealedGraphWithTombstoneWitnesses(ctx, visit, expected)
		if pin != nil || evidence != (TombstoneWitnesses{}) || selected || !errors.Is(err, ErrInvalidRow) || !strings.Contains(err.Error(), want) ||
			db.CommittedRevision() != active.Revision {
			t.Fatalf("refused selector = %v/%+v/%t/%v at revision %d", pin, evidence, selected, err, db.CommittedRevision())
		}
		if pin, err := target.PinSelectedSealedGraph(ctx); pin != nil || !errors.Is(err, ErrGenerationChanged) {
			t.Fatalf("refused Graph has a selected pin: %v/%v", pin, err)
		}
	}
	incomplete := newTarget(false)
	refused(incomplete, current, "selected Graph has no Vertex tombstone revision")
	incomplete.Abort()
	if err := db.Reclaim(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.raw.Get(generationMarker(incomplete.ID())); !errors.Is(err, tarp.ErrNotFound) {
		t.Fatalf("aborted staging still visible to reclamation: %v", err)
	}

	target := newTarget(true)
	refused(target, TombstoneWitnesses{Vertex: stale.Vertex, Contribution: current.Contribution, Edge: current.Edge}, "Vertex tombstone selector cut differs")
	refused(target, TombstoneWitnesses{Vertex: current.Vertex, Contribution: stale.Contribution, Edge: current.Edge}, "Contribution tombstone selector cut differs")
	refused(target, TombstoneWitnesses{Vertex: current.Vertex, Contribution: current.Contribution, Edge: stale.Edge}, "Edge floor selector cut differs")
	pin, evidence, selected, err := target.PublishAndPinSealedGraphWithTombstoneWitnesses(ctx, nil, current)
	if err != nil || pin == nil || !selected {
		t.Fatalf("retry with exact witness cut = %v/%t/%v", pin, selected, err)
	}
	defer pin.Close()
	if want := witnesses(pin); evidence != want || evidence == current || !target.MatchesSelectedRead(pin) {
		t.Fatalf("selected proof %v, want %v", evidence, want)
	}
	if !target.SelectedGraphNormalizedAt(pin, at) || target.SelectedGraphNormalizedAt(pin, at.Add(time.Second)) ||
		target.SelectedGraphNormalizedAt(active, at) || incomplete.SelectedGraphNormalizedAt(pin, at) {
		t.Fatal("normalization proof did not stay with the selected pin, generation and sample")
	}
	readback, err := target.PinSelectedSealedGraph(ctx)
	if err != nil {
		t.Fatal(err)
	}
	proved := target.SelectedGraphNormalizedAt(readback, at)
	if err := readback.Close(); err != nil || !proved {
		t.Fatalf("exact selector readback proof = %t/%v", proved, err)
	}
	if err := db.WithReadView(func(view *ReadView) error {
		if view.Generation != pin.Generation || view.Revision != pin.Revision || target.SelectedGraphNormalizedAt(view, at) {
			t.Fatal("an ordinary read of the same cut borrowed a selector proof")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		w.Put(append(ServicePrefix(gen), 42), []byte("later"))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.WithReadView(func(later *ReadView) error {
		if later.Generation != pin.Generation || later.Revision != pin.Revision+1 || !target.SelectedGraphNormalizedAt(pin, at) {
			t.Fatal("Service commit changed the normalization proof on the immutable pin")
		}
		later.Revision = pin.Revision
		if target.SelectedGraphNormalizedAt(later, at) {
			t.Fatal("later pin borrowed normalization by copying the revision label")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, sample := range []struct {
		pin   *ReadView
		value string
	}{{active, "active"}, {pin, "selected"}} {
		vertex, found, err := rows.GetVertex(sample.pin.Snapshot, sample.pin.Generation, "key")
		if err != nil || !found || vertex.Value != sample.value {
			t.Fatalf("pinned Vertex = %v/%t/%v, want %q", vertex, found, err, sample.value)
		}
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
	if err := target.sealGraph(ctx, time.Time{}, func(cut GenerationRows) error {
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
			at := time.Unix(100, 0)
			err = target.sealGraph(ctx, at, func(cut GenerationRows) error {
				if err := rows.Recovery(cut).verifyGraph(ctx, at, true); err != nil {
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
			if target.graphNormalizedAt != nil {
				t.Fatal("interrupted verification recorded a normalization proof")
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
