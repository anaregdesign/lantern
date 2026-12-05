package graphstore

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/lantern/core/graphstore/internal/topology"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestGenerationRowsCompareLogicalSourcesAndVisitPhysicalDebt(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	key := EdgeKey[string]{Tail: "tail\x00", Head: "head"}
	source := Source{Weight: 13, HLC: hlc.Timestamp{WallNs: 2}}
	write := func(gen uint64, w Writer) error {
		putEdgeFloorCensus(w, gen, 1, EdgeFloorCensus{})
		w.Put(append(ServicePrefix(gen), edgeTombstoneRevisionFamily), binary.BigEndian.AppendUint64(nil, 1))
		return errors.Join(rows.PutEdge(w, gen, key, Edge{LastOrdinal: 1}),
			rows.ReplaceSource(w, gen, key, SourceID{Ordinal: 1}, nil, &source), rows.MarkSourceOrder(w, gen))
	}
	var retired, descriptor []byte
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		// Allocate the active incarnation on a later application revision.
		w.Put(append(ServicePrefix(gen), 1), []byte("active"))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error { return write(gen, w) }); err != nil {
		t.Fatal(err)
	}
	func() {
		db.mu.Lock()
		defer db.mu.Unlock()
		var batch tarp.WriteBatch
		edge, err := rows.edgeTuple(db.head.active, rowcodec.EdgeFamily, key)
		if err != nil {
			t.Fatal(err)
		}
		debt := sourceRetirementDebt{edge: edge, incarnation: 1, lastOrdinal: 1, pairs: 1}
		retired, _, _ = stageRetiredSourceFixture(t, &batch, &debt, db.NodeID())
		other := debt
		other.edge.Head = "head\x00other"
		other.encodedBytes = 0
		stageRetiredSourceFixture(t, &batch, &other, db.NodeID())
		descriptor = putSourceRetirementFixture(t, &batch, db.head.active, debt, other)
		next := db.head
		next.sourceRetirement = next.active
		if err := db.commit(next, &batch); err != nil {
			t.Fatal(err)
		}
	}()
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	if err := target.Apply(write); err != nil {
		t.Fatal(err)
	}
	assertComparison := func(match bool) {
		t.Helper()
		if err := target.Inspect(ctx, func(active, staged GenerationRows) error {
			equal, err := active.EqualGraph(ctx, staged)
			if err != nil || equal != match {
				t.Fatalf("logical comparison = %t/%v, want %t", equal, err, match)
			}
			for _, cut := range []struct{ raw, other GenerationRows }{{active, staged}, {staged, active}} {
				var want, got []tarp.Entry
				for _, domain := range [...]byte{rowcodec.GraphDomain, 'S'} {
					prefix := binary.BigEndian.AppendUint64([]byte{domain}, cut.raw.ID())
					for row, err := range cut.raw.snapshot.ScanPrefix(ctx, prefix) {
						if err != nil {
							return err
						}
						want = append(want, row)
					}
				}
				if cut.raw.ID() == active.ID() && (!slices.ContainsFunc(want, func(row tarp.Entry) bool { return bytes.Equal(row.Key, retired) }) ||
					!slices.ContainsFunc(want, func(row tarp.Entry) bool { return bytes.Equal(row.Key, descriptor) })) {
					t.Fatal("physical comparison input lacks its retired Source or descriptor")
				}
				equal, err := cut.raw.VisitRecordsComparingGraph(ctx, cut.other, func(row tarp.Entry) { got = append(got, row) })
				if err != nil || equal != match || !slices.EqualFunc(got, want, func(a, b tarp.Entry) bool {
					return bytes.Equal(a.Key, b.Key) && bytes.Equal(a.Value, b.Value)
				}) {
					t.Fatalf("comparison = %t/%v, visited %d physical rows (want %t/%d)", equal, err, len(got), match, len(want))
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	assertComparison(true)
	if err := target.Apply(func(gen uint64, w Writer) error {
		changed := source
		changed.Weight++
		return rows.PutSource(w, gen, key, SourceID{Ordinal: 1}, changed)
	}); err != nil {
		t.Fatal(err)
	}
	assertComparison(false)
	if err := target.Apply(func(gen uint64, w Writer) error {
		if err := write(gen, w); err != nil {
			return err
		}
		pair, err := rows.edgeTuple(gen, rowcodec.EdgeFamily, key)
		if err != nil {
			return err
		}
		tuple, err := scopedSourceTuple(pair, 99, SourceID{Ordinal: 1})
		if err != nil {
			return err
		}
		primary, err := tuple.PrimaryKey()
		if err != nil {
			return err
		}
		w.Put(primary, encodeSource(source))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := target.Inspect(ctx, func(active, staged GenerationRows) error {
		if equal, err := staged.EqualGraph(ctx, active); equal || !errors.Is(err, ErrInvalidRow) {
			t.Fatalf("unowned Source was ignored: %t/%v", equal, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestGenerationRowsEqualGraph(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, t.TempDir(), hlc.NodeID{1})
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
	stage := func(gen uint64, w Writer, service string) error {
		w.Put(append(ServicePrefix(gen), 1), []byte(service))
		if err := rows.MarkIncomingEdgeIndex(w, gen); err != nil {
			return err
		}
		if err := rows.MarkSourceOrder(w, gen); err != nil {
			return err
		}
		return rows.PutVertex(w, gen, "key", Vertex[string]{Value: "value"})
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		return stage(gen, w, "active service cut")
	}); err != nil {
		t.Fatal(err)
	}
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	if err := target.Apply(func(gen uint64, w Writer) error {
		return stage(gen, w, "staged service cut")
	}); err != nil {
		t.Fatal(err)
	}
	assertEqual := func(expect bool) {
		t.Helper()
		if err := target.Inspect(ctx, func(active, staged GenerationRows) error {
			if active.ID() == staged.ID() {
				t.Fatal("same generation used for both row iterators")
			}
			equal, err := active.EqualGraph(ctx, staged)
			if err != nil || equal != expect {
				t.Fatalf("Graph equality = %t/%v, want %t", equal, err, expect)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	assertEqual(true)
	if err := target.Apply(func(gen uint64, w Writer) error {
		return rows.PutVertex(w, gen, "key", Vertex[string]{Value: "changed"})
	}); err != nil {
		t.Fatal(err)
	}
	assertEqual(false)
	if err := target.Apply(func(gen uint64, w Writer) error {
		if err := stage(gen, w, "staged service cut"); err != nil {
			return err
		}
		watermark, err := rowcodec.FamilyPrefix(gen, rowcodec.VertexExpiryFamily)
		if err != nil {
			return err
		}
		w.Put(watermark, make([]byte, 12))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	assertEqual(false)
}

func TestGenerationRowsAdmitGraphRecordsBeforeDATA(t *testing.T) {
	visit := func(ctx context.Context, active, staged GenerationRows) error {
		_, err := staged.VisitRecordsComparingGraph(ctx, active, func(tarp.Entry) {})
		return err
	}
	for _, tc := range []struct {
		name   string
		family byte
		read   func(context.Context, GenerationRows, GenerationRows) error
	}{
		{"physical attachment", rowcodec.VertexFamily, func(ctx context.Context, _, staged GenerationRows) error {
			for _, err := range staged.Records(ctx) {
				if err != nil {
					return err
				}
			}
			return nil
		}},
		{"logical predecessor", byte(VertexBarrier), func(ctx context.Context, active, staged GenerationRows) error {
			_, err := staged.EqualGraph(ctx, active)
			return err
		}},
		{"logical hidden Source", rowcodec.SourceFamily, func(ctx context.Context, active, staged GenerationRows) error {
			_, err := staged.EqualGraph(ctx, active)
			return err
		}},
		{"physical order row after difference", rowcodec.SourceOrderFamily, visit},
		{"physical Edge revision after difference", edgeTombstoneRevisionFamily, visit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db, rows := openGraphSealTestStore(t)
			pair := EdgeKey[string]{Tail: "wide\x00", Head: "target"}
			ts := hlc.Timestamp{WallNs: 3, NodeID: db.NodeID()}
			seed := func(gen uint64, w Writer, vertex string) error {
				w.Put(append(ServicePrefix(gen), 'v'), []byte("opaque service record"))
				if tc.family == edgeTombstoneRevisionFamily {
					w.Put(append(ServicePrefix(gen), tc.family), binary.BigEndian.AppendUint64(nil, 1))
				}
				floor := FloorKey[string]{Kind: VertexBarrier, Key: "retained"}
				return errors.Join(rows.PutVertex(w, gen, pair.Tail, Vertex[string]{Value: vertex}),
					rows.PutFloor(w, gen, floor, Floor{HLC: ts}),
					putResetForTest(rows, w, gen, pair, Edge{}, Source{HLC: ts, Weight: -2}), rows.MarkSourceOrder(w, gen))
			}
			vertex := strings.Repeat("wide", 256<<10)
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
				return seed(gen, w, vertex)
			}); err != nil {
				t.Fatal(err)
			}
			old, err := db.Read()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = old.Close() })
			want, err := StateDigest(ctx, old.Generation, old.Snapshot)
			if err != nil {
				t.Fatal(err)
			}
			target, err := db.BeginGeneration()
			if err != nil {
				t.Fatal(err)
			}
			defer target.Abort()
			if err := target.Apply(func(gen uint64, w Writer) error {
				if tc.family == rowcodec.SourceOrderFamily || tc.family == edgeTombstoneRevisionFamily {
					vertex += "changed"
				}
				return seed(gen, w, vertex)
			}); err != nil {
				t.Fatal(err)
			}
			predecessor := tc.family == byte(VertexBarrier)
			var key, original []byte
			if err := target.Inspect(ctx, func(active, staged GenerationRows) error {
				cut := staged
				if predecessor {
					cut = active
				}
				if tc.family == edgeTombstoneRevisionFamily {
					key = append(ServicePrefix(cut.ID()), tc.family)
					original, err = cut.snapshot.Get(key)
					return err
				}
				prefix, err := rowcodec.FamilyPrefix(cut.ID(), tc.family)
				if err != nil {
					return err
				}
				for k, err := range cut.snapshot.KeysPrefix(ctx, prefix) {
					if err != nil {
						return err
					}
					if len(k) > len(prefix) {
						key = k
						original, err = cut.snapshot.Get(k)
						return err
					}
				}
				return errors.New("fixture is missing its selected row")
			}); err != nil {
				t.Fatal(err)
			}
			write := func(value []byte) error {
				if predecessor {
					return db.Update(func(_ uint64, _ *tarp.Snapshot, w *tarp.WriteBatch) error {
						w.Put(key, value)
						return nil
					})
				}
				return target.Apply(func(_ uint64, w Writer) error {
					w.Put(key, value)
					return nil
				})
			}
			malformed := []byte("noncanonical Graph Snapshot row")
			if err := write(malformed); err != nil {
				t.Fatal(err)
			}
			revision := db.CommittedRevision()
			restore := corruptDATAValue(t, db.Directory(), malformed)
			err = target.Inspect(ctx, func(active, staged GenerationRows) error { return tc.read(ctx, active, staged) })
			restore()
			if !errors.Is(err, ErrInvalidRow) {
				t.Fatalf("noncanonical width reached DATA instead of refusing: %v", err)
			}
			if db.CommittedRevision() != revision {
				t.Fatal("refused read changed the selected revision")
			}
			if digest, err := StateDigest(ctx, old.Generation, old.Snapshot); err != nil || digest != want {
				t.Fatalf("old view lost its exact cut: %x/%v, want %x", digest, err, want)
			}
			if err := write(original); err != nil {
				t.Fatal(err)
			}
			if err := target.Inspect(ctx, func(active, staged GenerationRows) error { return tc.read(ctx, active, staged) }); err != nil {
				t.Fatalf("corrected Graph row refused on retry: %v", err)
			}
			if tc.family == edgeTombstoneRevisionFamily {
				value := []byte("malformed revision key must not fetch DATA")
				if err := target.Apply(func(_ uint64, w Writer) error {
					w.Put(append(bytes.Clone(key), 1), value)
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				restore := corruptDATAValue(t, db.Directory(), value)
				err := target.Inspect(ctx, func(active, staged GenerationRows) error { return tc.read(ctx, active, staged) })
				restore()
				if !errors.Is(err, ErrInvalidRow) {
					t.Fatalf("noncanonical revision key reached DATA instead of refusing: %v", err)
				}
			}
		})
	}
}

func TestGenerationEmptyGraphAllowsOnlyEmptyIndexesAndService(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	check := func(want bool) {
		t.Helper()
		if err := db.WithReadView(func(view *ReadView) error {
			empty, err := view.Rows().EmptyGraph(ctx)
			if err != nil || empty != want {
				t.Fatalf("empty graph = %t/%v, want %t", empty, err, want)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		w.Put(append(ServicePrefix(gen), 1), []byte("private"))
		return errors.Join(rows.MarkIncomingEdgeIndex(w, gen), rows.MarkSourceOrder(w, gen))
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTopologyStats(ctx); err != nil {
		t.Fatal(err)
	}
	check(true)
	if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w Writer) error {
		return StageVertexExpiryWatermark(ctx, snap, w, gen, time.Unix(100, 0))
	}); err != nil {
		t.Fatal(err)
	}
	check(false)
	if err := db.WithReadView(func(view *ReadView) error {
		vertexOnly, err := view.Rows().VertexOnlyGraph(ctx)
		if err != nil || !vertexOnly {
			t.Fatalf("watermark-only graph excluded from Vertex staging: %t/%v", vertexOnly, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestGenerationPinBaseAndVertexOnlyGraph(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	}()
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	stamp := hlc.Timestamp{WallNs: 10, NodeID: hlc.NodeID{1}}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		w.Put(append(ServicePrefix(gen), 1), []byte("private"))
		return errors.Join(
			rows.PutVertex(w, gen, "local", Vertex[string]{Value: "retained", HLC: stamp}),
			rows.PutFloor(w, gen, FloorKey[string]{Kind: VertexBarrier, Key: "floor"}, Floor{HLC: stamp}),
			rows.MarkIncomingEdgeIndex(w, gen), rows.MarkSourceOrder(w, gen),
		)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureTopologyStats(ctx); err != nil {
		t.Fatal(err)
	}
	generation, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer generation.Abort()
	pin, err := generation.PinBase(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := pin.Close(); err != nil {
			t.Error(err)
		}
	}()
	if result, err := pin.Rows().VertexOnlyGraph(ctx); err != nil || !result {
		t.Fatalf("Vertex-only pinned cut = %t/%v", result, err)
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		return rows.PutFloor(w, gen, FloorKey[string]{Kind: EdgeBarrier, Tail: "a", Head: "b"}, Floor{HLC: stamp})
	}); err != nil {
		t.Fatal(err)
	}
	if stale, err := generation.PinBase(ctx); !errors.Is(err, ErrGenerationChanged) || stale != nil {
		t.Fatalf("pin after active revision changed = %v/%v", stale, err)
	}
	if result, err := pin.Rows().VertexOnlyGraph(ctx); err != nil || !result {
		t.Fatalf("previous pin changed after foreground mutation = %t/%v", result, err)
	}
	if err := db.WithReadView(func(view *ReadView) error {
		if result, err := view.Rows().VertexOnlyGraph(ctx); err != nil || result {
			t.Fatalf("active Edge barrier admitted as Vertex-only = %t/%v", result, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestGenerationInspectBindsBothImagesToOneSnapshot(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	write := func(w Writer, id uint64, value string) error {
		w.Put(append(ServicePrefix(id), 1), []byte(value))
		return rows.PutVertex(w, id, "same", Vertex[string]{Value: value})
	}
	if err := db.Update(func(id uint64, _ *tarp.Snapshot, w *tarp.WriteBatch) error { return write(w, id, "old") }); err != nil {
		t.Fatal(err)
	}
	g, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer g.Abort()
	if err := g.Apply(func(id uint64, w Writer) error { return write(w, id, "candidate") }); err != nil {
		t.Fatal(err)
	}
	stopped := errors.New("visitor stopped")
	var borrowed GenerationRows
	err = g.Inspect(ctx, func(active, staged GenerationRows) error {
		borrowed = staged
		if active.snapshot != staged.snapshot || active.ID() == staged.ID() || len(db.pins) != 1 || db.pins[active.ID()].count != 1 {
			t.Fatalf("inspection did not share a single Snapshot: active=%d staged=%d pins=%v", active.ID(), staged.ID(), db.pins)
		}
		// The inspector does not own the writer gate. Both the active update
		// and reclamation of the now-abandoned candidate can finish mid-scan.
		if err := db.Update(func(id uint64, _ *tarp.Snapshot, w *tarp.WriteBatch) error { return write(w, id, "later") }); err != nil {
			return err
		}
		if err := g.Publish(ctx, nil); !errors.Is(err, ErrGenerationChanged) {
			t.Fatalf("stale publication = %v", err)
		}
		g.Abort()
		if err := db.Reclaim(ctx); err != nil {
			return err
		}
		for view, want := range map[GenerationRows]string{active: "old", staged: "candidate"} {
			v, live, err := rows.VertexAt(view, "same", time.Time{})
			if err != nil || !live || v != want {
				t.Fatalf("Vertex at generation %d = %q, live=%v, err=%v", view.ID(), v, live, err)
			}
			raw, err := view.ServiceRecord(1)
			if err != nil || string(raw) != want {
				t.Fatalf("service record = %q, %v", raw, err)
			}
			var previous []byte
			count := 0
			for row, err := range view.Records(ctx) {
				if err != nil || bytes.Compare(previous, row.Key) >= 0 || !bytes.Equal(row.Key[1:9], ServicePrefix(view.ID())[1:]) {
					t.Fatalf("unscoped or unordered row %x, %v", row.Key, err)
				}
				previous = bytes.Clone(row.Key)
				count++
			}
			if count != 3 {
				t.Fatalf("generation %d returned %d records", view.ID(), count)
			}
		}
		return stopped
	})
	if !errors.Is(err, stopped) || len(db.pins) != 0 {
		t.Fatalf("inspection = %v, remaining pins %v", err, db.pins)
	}
	if _, err := borrowed.ServiceRecord(1); !errors.Is(err, tarp.ErrClosed) {
		t.Fatalf("read after inspection = %v", err)
	}
	if err := g.Inspect(ctx, nil); !errors.Is(err, ErrGenerationClosed) {
		t.Fatalf("inspection after abort = %v", err)
	}
}

func TestGenerationRowsVerifyStagedGraphMetadata(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	for _, tc := range []struct {
		name   string
		family byte
		value  []byte
		suffix bool
		remove bool
	}{
		{name: "ready"},
		{name: "missing incoming", family: rowcodec.IncomingEdgeFamily, remove: true},
		{name: "missing order", family: rowcodec.SourceOrderFamily, remove: true},
		{name: "missing topology", family: rowcodec.TopologyFamily, remove: true},
		{name: "corrupt incoming", family: rowcodec.IncomingEdgeFamily, value: []byte{1}},
		{name: "corrupt order", family: rowcodec.SourceOrderFamily, value: []byte{1}},
		{name: "corrupt topology", family: rowcodec.TopologyFamily, value: []byte{1}},
		{name: "corrupt watermark", family: rowcodec.VertexExpiryFamily, value: []byte{1}},
		{name: "extra watermark", family: rowcodec.VertexExpiryFamily, suffix: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, err := db.BeginGeneration()
			if err != nil {
				t.Fatal(err)
			}
			defer g.Abort()
			if err := g.Apply(func(id uint64, w Writer) error {
				for _, f := range []byte{rowcodec.IncomingEdgeFamily, rowcodec.SourceOrderFamily, rowcodec.TopologyFamily} {
					key, err := rowcodec.FamilyPrefix(id, f)
					if err != nil {
						return err
					}
					var value []byte
					if f == rowcodec.TopologyFamily {
						value = topology.EncodeCounts(0, 0)
					}
					w.Put(key, value)
				}
				if tc.family != 0 {
					key, err := rowcodec.FamilyPrefix(id, tc.family)
					if err != nil {
						return err
					}
					if tc.suffix {
						key = append(key, 1)
					}
					if tc.remove {
						w.Delete(key)
					} else {
						w.Put(key, tc.value)
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			writes := db.raw.Stats().WriteCommits
			err = g.Inspect(ctx, func(active, staged GenerationRows) error {
				if err := active.VerifyGraphMetadata(ctx); !errors.Is(err, ErrInvalidRow) {
					t.Fatalf("active empty graph readiness = %v", err)
				}
				return staged.VerifyGraphMetadata(ctx)
			})
			if (tc.family == 0 && err != nil) || (tc.family != 0 && !errors.Is(err, ErrInvalidRow)) || writes != db.raw.Stats().WriteCommits {
				t.Fatalf("staged validation = %v, writes before/after=%d/%d", err, writes, db.raw.Stats().WriteCommits)
			}
			cancelled, cancel := context.WithCancel(ctx)
			cancel()
			if err := g.Inspect(cancelled, nil); !errors.Is(err, context.Canceled) {
				t.Fatalf("cancelled inspection = %v", err)
			}
		})
	}
}

func TestGenerationComparisonRequiresBothExactSourceInsertionRows(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	key := EdgeKey[string]{Tail: "tail", Head: "head"}
	baseID := SourceID{ContribID: [24]byte{0x80}}
	first, last := SourceID{ContribID: [24]byte{0x25}}, SourceID{ContribID: [24]byte{0x90}}
	base := Source{HLC: hlc.Timestamp{WallNs: 30}, Weight: 8}
	a, b := Source{HLC: hlc.Timestamp{WallNs: 10}, Weight: -8}, Source{HLC: hlc.Timestamp{WallNs: 40}, Weight: 3}
	lookup := func(id [24]byte) (Source, bool) {
		switch id {
		case first.ContribID:
			return a, true
		case last.ContribID:
			return b, true
		default:
			return Source{}, false
		}
	}
	writeBase := func(gen uint64, w Writer) error {
		return errors.Join(rows.PutEdge(w, gen, key, Edge{}), rows.MarkSourceOrder(w, gen),
			rows.ReplaceSource(w, gen, key, baseID, nil, &base))
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error { return writeBase(gen, w) }); err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{"exact", "missing-primary", "missing-order", "wrong-value", "wrong-order", "wrong-edge", "header-change", "missing-base"} {
		t.Run(name, func(t *testing.T) {
			target, err := db.BeginGeneration()
			if err != nil {
				t.Fatal(err)
			}
			defer target.Abort()
			if err := target.Apply(func(gen uint64, w Writer) error {
				w.Put(append(ServicePrefix(gen), 1), []byte("still visited after mismatch"))
				if err := writeBase(gen, w); err != nil {
					return err
				}
				if err := rows.ReplaceSource(w, gen, key, first, nil, &a); err != nil {
					return err
				}
				if err := rows.ReplaceSource(w, gen, key, last, nil, &b); err != nil {
					return err
				}
				tuple, err := rows.sourceTupleForWriter(w, gen, key, first)
				if err != nil {
					return err
				}
				primary, err := tuple.PrimaryKey()
				if err != nil {
					return err
				}
				order, err := tuple.OrderKey(a.HLC)
				if err != nil {
					return err
				}
				switch name {
				case "missing-primary":
					w.Delete(primary)
				case "missing-order":
					w.Delete(order)
				case "wrong-value":
					value := a
					value.Weight++
					return rows.PutSource(w, gen, key, first, value)
				case "wrong-order":
					w.Delete(order)
					wrong := a.HLC
					wrong.Logical++
					order, err = tuple.OrderKey(wrong)
					if err != nil {
						return err
					}
					w.Put(order, nil)
				case "wrong-edge":
					other := EdgeKey[string]{Tail: key.Head, Head: key.Tail}
					return rows.ReplaceSource(w, gen, other, first, nil, &a)
				case "header-change":
					return rows.UpdateEdge(w, gen, key, Edge{LastOrdinal: 1})
				case "missing-base":
					return rows.ReplaceSource(w, gen, key, baseID, &base, nil)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			inserts, err := rows.SourceInsertions(target.ID(), key, 2, lookup)
			if err != nil {
				t.Fatal(err)
			}
			if err := target.Inspect(ctx, func(active, staged GenerationRows) error {
				var direct, compared bytes.Buffer
				write := func(to *bytes.Buffer, row tarp.Entry) {
					to.Write(row.Key)
					to.WriteByte(0)
					to.Write(row.Value)
				}
				for row, err := range staged.Records(ctx) {
					if err != nil {
						return err
					}
					write(&direct, row)
				}
				equal, err := staged.VisitRecordsComparingGraphWithSourceInsertions(ctx, active, inserts, func(row tarp.Entry) {
					write(&compared, row)
				})
				if err != nil || equal != (name == "exact") || !bytes.Equal(compared.Bytes(), direct.Bytes()) {
					t.Fatalf("comparison = %t/%v, exact visitor = %t", equal, err, bytes.Equal(compared.Bytes(), direct.Bytes()))
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestGenerationInspectBaseRejectsDriftAndSharesTheReservedSnapshot(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	writeActive := func(value string) error {
		return db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
			w.Put(append(ServicePrefix(gen), 1), []byte(value))
			return nil
		})
	}
	if err := writeActive("before"); err != nil {
		t.Fatal(err)
	}
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	if err := target.Apply(func(gen uint64, w Writer) error {
		w.Put(append(ServicePrefix(gen), 1), []byte("staged"))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	check := func(view GenerationRows, want string) {
		t.Helper()
		raw, err := view.ServiceRecord(1)
		if err != nil || string(raw) != want {
			t.Fatalf("service record at %d = %q/%v, want %q", view.ID(), raw, err, want)
		}
	}
	if err := target.InspectBase(ctx, func(active *ReadView, staged GenerationRows) error {
		if active.Revision != target.baseRevision || active.Snapshot != staged.snapshot ||
			active.Generation == staged.ID() || len(db.pins) != 1 || db.pins[active.Generation].count != 1 {
			t.Fatal("inspection did not borrow the exact reserved cut and staged rows from one pin")
		}
		check(active.Rows(), "before")
		check(staged, "staged")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var borrowed GenerationRows
	if err := target.InspectBase(ctx, func(active *ReadView, staged GenerationRows) error {
		borrowed = staged
		if err := writeActive("intervening write"); err != nil {
			return err
		}
		check(active.Rows(), "before")
		check(staged, "staged")
		return nil
	}); !errors.Is(err, ErrGenerationChanged) {
		t.Fatalf("inspection with concurrent write = %v", err)
	}
	if _, err := borrowed.ServiceRecord(1); !errors.Is(err, tarp.ErrClosed) || len(db.pins) != 0 {
		t.Fatalf("inspection leaked borrowed Snapshot or pin: %v, %v", err, db.pins)
	}
	if err := target.InspectBase(ctx, func(*ReadView, GenerationRows) error {
		t.Fatal("stale base was handed to inspector")
		return nil
	}); !errors.Is(err, ErrGenerationChanged) {
		t.Fatalf("inspection after active revision change = %v", err)
	}
	if err := target.Publish(ctx, nil); !errors.Is(err, ErrGenerationChanged) {
		t.Fatalf("selector accepted stale generation after inspection: %v", err)
	}
}
