package graphstore

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestEdgeSourceRetirementResumesOnePinnedCut(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	key := EdgeKey[string]{Tail: "tail", Head: "head"}
	count := uint64(2*expiryChunkRows + 1)
	entry := EdgeEntry[string]{Key: key, Edge: Edge{LastOrdinal: count}}
	at := time.Unix(1_000, 0)
	write := func(gen uint64, w Writer) error {
		if err := rows.PutEdge(w, gen, key, entry.Edge); err != nil {
			return err
		}
		for i := uint64(1); i <= count; i++ {
			var weight float32
			switch i {
			case 1:
				weight = 1 << 24
			case expiryChunkRows + 1:
				weight = 1
			case expiryChunkRows + 2:
				weight = -(1 << 24)
			}
			if err := rows.ReplaceSource(w, gen, key, SourceID{Ordinal: i}, nil, &Source{Weight: weight}); err != nil {
				return err
			}
		}
		return rows.MarkSourceOrder(w, gen)
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error { return write(gen, w) }); err != nil {
		t.Fatal(err)
	}
	original, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = original.Close() }()
	var cursor EdgeSourceRetirementCursor[string]
	if reclaim, more, err := rows.ScanEdgeSourceRetirementPage(ctx, original, entry, at, &cursor); err != nil || reclaim || !more || cursor.ordered != expiryChunkRows {
		t.Fatalf("first ordered page = %t/%t/%v, scanned %d", reclaim, more, err, cursor.ordered)
	}
	before := cursor
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if reclaim, more, err := rows.ScanEdgeSourceRetirementPage(canceled, original, entry, at, &cursor); !errors.Is(err, context.Canceled) || reclaim || more || cursor != before {
		t.Fatalf("canceled continuation changed the proof: %t/%t/%v", reclaim, more, err)
	}
	if _, _, err := rows.ScanEdgeSourceRetirementPage(ctx, original, entry, at.Add(time.Nanosecond), &cursor); !errors.Is(err, ErrGenerationChanged) || cursor != before {
		t.Fatalf("continuation accepted a changed observation time: %v", err)
	}
	otherRows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := otherRows.ScanEdgeSourceRetirementPage(ctx, original, entry, at, &cursor); !errors.Is(err, ErrGenerationChanged) || cursor != before {
		t.Fatalf("continuation accepted a changed Rows owner: %v", err)
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		other := EdgeKey[string]{Tail: "unrelated", Head: "edge"}
		return errors.Join(rows.PutEdge(w, gen, other, Edge{}), rows.ReplaceSource(w, gen, other, SourceID{}, nil, &Source{Weight: 3}))
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.WithReadView(func(view *ReadView) error {
		if view.Revision == original.Revision {
			t.Fatal("unrelated write did not advance the GraphStore")
		}
		continued := cursor
		reclaim, more, err := rows.ScanEdgeSourceRetirementPage(ctx, view, entry, at, &continued)
		if err != nil || reclaim || !more || continued.ordered != 2*expiryChunkRows {
			t.Fatalf("unrelated scoped writer prevented the next Source page: %t/%t/%v", reclaim, more, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		if err := rows.ReplaceSource(w, gen, key, SourceID{Ordinal: count}, &Source{}, &Source{Weight: 2}); err != nil {
			return err
		}
		return rows.TouchEdgeSourceRevision(ctx, w, gen, key, entry.Edge)
	}); err != nil {
		t.Fatal(err)
	}
	requireStale := func() {
		t.Helper()
		if err := db.WithReadView(func(view *ReadView) error {
			_, _, err := rows.ScanEdgeSourceRetirementPage(ctx, view, entry, at, &cursor)
			if !errors.Is(err, ErrGenerationChanged) {
				t.Fatalf("retirement cursor accepted a different active cut: %v", err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	requireStale()
	g, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer g.Abort()
	if err := g.Apply(write); err != nil {
		t.Fatal(err)
	}
	if err := g.Publish(ctx, nil); err != nil {
		t.Fatal(err)
	}
	requireStale()
	for {
		before := cursor.ordered + cursor.primary
		reclaim, more, err := rows.ScanEdgeSourceRetirementPage(ctx, original, entry, at, &cursor)
		if err != nil || cursor.ordered+cursor.primary-before > expiryChunkRows {
			t.Fatalf("retirement continuation = %t/%t/%v, cursor %+v", reclaim, more, err, cursor)
		}
		if !more {
			// The boundary falls between the large positive term and 1.
			// Folding each page independently and summing them would yield 1.
			if !reclaim || cursor.live.Weight != 0 || cursor.ordered != int(count) || cursor.primary != int(count) {
				t.Fatalf("old pin's complete retirement proof = %t, cursor %+v", reclaim, cursor)
			}
			break
		}
	}
}

func TestEdgeSourceRetirementBoundsWideFoldAndCoverage(t *testing.T) {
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
	const count = 53
	key := EdgeKey[string]{Tail: strings.Repeat("\x00", 10<<10), Head: "head"}
	entry := EdgeEntry[string]{Key: key, Edge: Edge{LastOrdinal: count}}
	at := time.Unix(1_000, 0)
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		if err := rows.PutEdge(w, gen, key, entry.Edge); err != nil {
			return err
		}
		for ordinal := uint64(1); ordinal <= count; ordinal++ {
			source := Source{HLC: hlc.Timestamp{WallNs: int64(ordinal)}}
			switch ordinal {
			case 1:
				source.Weight = 1 << 24
			case 26:
				source.Weight = 1
			case count:
				source.Weight = -(1 << 24)
			}
			if err := rows.ReplaceSource(w, gen, key, SourceID{Ordinal: ordinal}, nil, &source); err != nil {
				return err
			}
		}
		return rows.MarkSourceOrder(w, gen)
	}); err != nil {
		t.Fatal(err)
	}
	assertDeferred := func(gen uint64, snap *tarp.Snapshot, w Writer) error {
		reclaim, more, err := rows.CheckBoundedEdgeSourceRetirement(ctx, snap, gen, entry, at, w, nil)
		if reclaim || !more || err != nil {
			t.Fatalf("wide scope fit the single retirement proof: %t/%t/%v", reclaim, more, err)
		}
		return nil
	}
	revision := db.CommittedRevision()
	if err := db.UpdateRows(ctx, assertDeferred); err != nil || db.CommittedRevision() != revision {
		t.Fatalf("deferred writer advanced the cut: %v", err)
	}
	if err := db.WithReadView(func(view *ReadView) error {
		if err := assertDeferred(view.Generation, view.Snapshot, nil); err != nil {
			return err
		}
		var cursor EdgeSourceRetirementCursor[string]
		for _, want := range []struct {
			ordered, primary int
			complete         bool
		}{
			{ordered: 25},
			{ordered: 50},
			{ordered: count},
			{ordered: count, primary: 51},
			{ordered: count, primary: count, complete: true},
		} {
			reclaim, more, err := rows.ScanEdgeSourceRetirementPage(ctx, view, entry, at, &cursor)
			if err != nil || reclaim != want.complete || more == want.complete ||
				cursor.ordered != want.ordered || cursor.primary != want.primary {
				t.Fatalf("bounded proof at %d/%d = %d/%d %t/%t/%v", want.ordered, want.primary,
					cursor.ordered, cursor.primary, reclaim, more, err)
			}
		}
		if cursor.live.Weight != 0 || !cursor.complete {
			t.Fatalf("resumed proof changed the canonical fold: %+v", cursor.live)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestEdgeSourceRetirementRejectsInconsistentProjection(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		coverage   bool
	}{
		{name: "missing marker", want: "Source order missing"},
		{name: "nonempty marker", want: "nonempty Source order marker"},
		{name: "missing canonical row", want: "Source order does not match primary"},
		{name: "wrong ordered clock", want: "Source order does not match primary"},
		{name: "extra canonical row", want: "Source missing from retirement order", coverage: true},
		{name: "malformed ordered key", want: "invalid retirement Source key size"},
		{name: "malformed canonical value", want: "invalid source"},
		{name: "unowned ordinal", want: "Add ordinal exceeds Edge high-water mark"},
	} {
		t.Run(tc.name, func(t *testing.T) {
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
			entry := EdgeEntry[string]{Key: key, Edge: Edge{LastOrdinal: 1}}
			id := SourceID{Ordinal: 1}
			source := Source{HLC: hlc.Timestamp{WallNs: 2}}
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
				if err := errors.Join(rows.PutEdge(w, gen, key, entry.Edge), rows.ReplaceSource(w, gen, key, id, nil, &source)); err != nil {
					return err
				}
				if tc.name == "missing marker" {
					return nil
				}
				return rows.MarkSourceOrder(w, gen)
			}); err != nil {
				t.Fatal(err)
			}
			if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w Writer) error {
				switch tc.name {
				case "missing marker":
					return nil
				case "nonempty marker":
					key, err := rowcodec.FamilyPrefix(gen, rowcodec.SourceOrderFamily)
					if err != nil {
						return err
					}
					w.Put(key, []byte{1})
				case "missing canonical row":
					return rows.DeleteSource(w, gen, key, id)
				case "wrong ordered clock":
					source.HLC.WallNs++
					return rows.PutSource(w, gen, key, id, source)
				case "extra canonical row":
					return rows.PutSource(w, gen, key, SourceID{}, Source{})
				case "malformed ordered key":
					selected, err := rows.edgeSourceScopeOnCut(ctx, snap, gen, key)
					if err != nil {
						return err
					}
					prefix, err := selected.prefix(rowcodec.SourceOrderFamily)
					if err != nil {
						return err
					}
					w.Put(append(prefix, 0), nil)
				case "malformed canonical value":
					selected, err := rows.edgeSourceScopeOnCut(ctx, snap, gen, key)
					if err != nil {
						return err
					}
					tuple, err := scopedSourceTuple(selected.pair, selected.header.incarnation, id)
					if err != nil {
						return err
					}
					key, err := tuple.PrimaryKey()
					if err != nil {
						return err
					}
					w.Put(key, []byte{1})
				case "unowned ordinal":
					return rows.ReplaceSource(w, gen, key, SourceID{Ordinal: 2}, nil, &source)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := db.WithReadView(func(view *ReadView) error {
				var cursor EdgeSourceRetirementCursor[string]
				at := time.Unix(1_000, 0)
				reclaim, more, err := rows.ScanEdgeSourceRetirementPage(ctx, view, entry, at, &cursor)
				if tc.coverage {
					if err != nil || reclaim || !more {
						t.Fatalf("corruption failed before canonical coverage: %t/%t/%v", reclaim, more, err)
					}
					reclaim, more, err = rows.ScanEdgeSourceRetirementPage(ctx, view, entry, at, &cursor)
				}
				if !errors.Is(err, ErrInvalidRow) || !strings.Contains(err.Error(), tc.want) || reclaim || more || cursor.complete {
					t.Fatalf("corrupt projection yielded retirement evidence: %t/%t/%v", reclaim, more, err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestStageProvenEdgeSourceRetirementRequiresExactWriterCutAndTime(t *testing.T) {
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
	previous, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = previous.Close() })
	key := EdgeKey[string]{Tail: "tail", Head: "head"}
	entry := EdgeEntry[string]{Key: key, Edge: Edge{LastOrdinal: 3}}
	at := time.Unix(1_000, 0)
	lower, upper := at.Add(-time.Second), at.Add(time.Second)
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		return errors.Join(
			rows.PutEdge(w, gen, key, entry.Edge),
			rows.ReplaceSource(w, gen, key, SourceID{Ordinal: 1}, nil, &Source{Weight: 1, Expiration: upper}),
			rows.ReplaceSource(w, gen, key, SourceID{Ordinal: 2}, nil, &Source{Weight: -1, Expiration: upper}),
			rows.ReplaceSource(w, gen, key, SourceID{ContribID: [24]byte{1}}, nil, &Source{Weight: 3, Expiration: lower}),
			rows.MarkSourceOrder(w, gen),
		)
	}); err != nil {
		t.Fatal(err)
	}
	var complete, partial EdgeSourceRetirementCursor[string]
	if err := db.WithReadView(func(view *ReadView) error {
		var liveExplicit EdgeSourceRetirementCursor[string]
		reclaim, more, err := rows.ScanEdgeSourceRetirementPage(ctx, view, entry, lower.Add(-time.Nanosecond), &liveExplicit)
		if err != nil || reclaim || more || liveExplicit.complete {
			t.Fatalf("explicit Source just before expiry yielded retirement evidence: %t/%t/%v", reclaim, more, err)
		}
		reclaim, more, err = rows.ScanEdgeSourceRetirementPage(ctx, view, entry, at, &partial)
		if err != nil || reclaim || !more {
			t.Fatalf("pre-coverage proof = %t/%t/%v", reclaim, more, err)
		}
		complete = partial
		reclaim, more, err = rows.ScanEdgeSourceRetirementPage(ctx, view, entry, at, &complete)
		if err != nil || !reclaim || more {
			t.Fatalf("complete discovery = %t/%t/%v", reclaim, more, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	rollback := errors.New("leave positive writer proof uncommitted")
	assertStage := func(proof *EdgeSourceRetirementCursor[string], sample time.Time, want bool) {
		t.Helper()
		err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w Writer) error {
			reused, err := rows.StageProvenEdgeSourceRetirement(ctx, db, snap, w, gen, entry, sample, proof)
			if err != nil || reused != want {
				t.Fatalf("proof at %s = %t/%v, want %t", sample, reused, err, want)
			}
			return rollback
		})
		if err != rollback || db.head.sourceRetirement != 0 {
			t.Fatalf("probe changed the selected retirement slot: %v", err)
		}
	}
	assertStage(&partial, at, false)
	assertStage(&complete, lower.Add(-time.Nanosecond), false)
	assertStage(&complete, lower, true)
	assertStage(&complete, upper.Add(-time.Nanosecond), true)
	assertStage(&complete, upper, false)
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, writer Writer) error {
		writer.Put(append(ServicePrefix(gen), 101), []byte("independent"))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	assertStage(&complete, at, true)
	if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w Writer) error {
		reused, err := rows.StageProvenEdgeSourceRetirement(ctx, db, previous.Snapshot, w, gen, entry, at, &complete)
		if err != nil || reused {
			t.Fatalf("current proof accepted a superseded writer snapshot: %t/%v", reused, err)
		}
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		reused, err = rows.StageProvenEdgeSourceRetirement(canceled, db, snap, w, gen, entry, at, &complete)
		if !errors.Is(err, context.Canceled) || reused {
			t.Fatalf("canceled writer used retirement proof: %t/%v", reused, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	firstID := SourceID{Ordinal: 1}
	original := &Source{Weight: 1, Expiration: upper}
	changed := &Source{Weight: 2, Expiration: upper}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		if err := rows.ReplaceSource(w, gen, key, firstID, original, changed); err != nil {
			return err
		}
		return rows.TouchEdgeSourceRevision(ctx, w, gen, key, entry.Edge)
	}); err != nil {
		t.Fatal(err)
	}
	assertStage(&complete, at, false)
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		if err := rows.ReplaceSource(w, gen, key, firstID, changed, original); err != nil {
			return err
		}
		return rows.TouchEdgeSourceRevision(ctx, w, gen, key, entry.Edge)
	}); err != nil {
		t.Fatal(err)
	}
	before, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = before.Close() })
	var proof EdgeSourceRetirementCursor[string]
	for {
		reclaimable, more, err := rows.ScanEdgeSourceRetirementPage(ctx, before, entry, at, &proof)
		if err != nil || !more && !reclaimable {
			t.Fatalf("fresh proof = %t/%t/%v", reclaimable, more, err)
		}
		if !more {
			break
		}
	}
	stage := func(gen uint64, snap *tarp.Snapshot, w Writer) error {
		selected, err := rows.StageProvenEdgeSourceRetirement(ctx, db, snap, w, gen, entry, at, &proof)
		if err != nil || !selected {
			t.Fatalf("fresh writer did not stage retirement debt: %t/%v", selected, err)
		}
		assertSourceRetirementObservation(t, db, 0, 0)
		_, err = rows.StageEdgeRetirement(ctx, snap, w, gen, key, entry.Edge)
		return err
	}
	refused := errors.New("refuse prepared Source retirement")
	if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w Writer) error {
		if err := stage(gen, snap, w); err != nil {
			return err
		}
		return refused
	}); !errors.Is(err, refused) {
		t.Fatalf("refused Source retirement: %v", err)
	}
	assertSourceRetirementObservation(t, db, 0, 0)
	select {
	case <-db.reclaimSignal:
		t.Fatal("refused Source retirement woke physical reclamation")
	default:
	}
	if err := db.UpdateRows(ctx, stage); err != nil {
		t.Fatal(err)
	}
	assertSourceRetirementObservation(t, db, 3, proof.encodedBytes)
	select {
	case <-db.reclaimSignal:
	default:
		t.Fatal("acknowledged first-generation Source debt did not wake reclamation")
	}
	if _, found, err := rows.GetSource(before.Snapshot, before.Generation, key, firstID); err != nil || !found {
		t.Fatalf("old read Cut lost the retired Source: %t/%v", found, err)
	}
	if err := db.WithReadView(func(current *ReadView) error {
		debt, err := readSourceRetirementLedger(ctx, current.Snapshot, db.head)
		if err != nil || debt.pairs != 3 || debt.encodedBytes != proof.encodedBytes {
			t.Fatalf("retirement and Edge selector did not commit together: %+v/%v", debt, err)
		}
		if err := debt.visitRows(ctx, current.Snapshot, nil); err != nil {
			return err
		}
		if _, found, err := rows.GetSource(current.Snapshot, current.Generation, key, firstID); err != nil || found {
			t.Fatalf("new read cut still selects retired Source: %t/%v", found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestScopedRetirementRefusesRawEditAndExpiryAcrossPages(t *testing.T) {
	for _, change := range []string{"raw same-bucket payload", "selected Source expiry"} {
		t.Run(change, func(t *testing.T) {
			ctx := t.Context()
			db, rows := openGraphSealTestStore(t)
			key := EdgeKey[string]{Tail: "tail", Head: "head"}
			const count = expiryChunkRows + 1
			entry := EdgeEntry[string]{Key: key, Edge: Edge{LastOrdinal: count}}
			at := time.Unix(100, 0)
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, writer Writer) error {
				if err := rows.PutEdge(writer, gen, key, entry.Edge); err != nil {
					return err
				}
				for i := uint64(1); i <= count; i++ {
					source := Source{}
					if i == count {
						source.Expiration = at
					}
					if err := rows.ReplaceSource(writer, gen, key, SourceID{Ordinal: i}, nil, &source); err != nil {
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
			t.Cleanup(func() { _ = old.Close() })
			var partial EdgeSourceRetirementCursor[string]
			if reclaimed, more, err := rows.ScanEdgeSourceRetirementPage(ctx, old, entry, at, &partial); err != nil || reclaimed || !more {
				t.Fatalf("first page = %t/%t/%v", reclaimed, more, err)
			}
			complete := partial
			for !complete.complete {
				reclaimed, more, err := rows.ScanEdgeSourceRetirementPage(ctx, old, entry, at, &complete)
				if err != nil || !more && !reclaimed {
					t.Fatalf("original proof = %t/%t/%v", reclaimed, more, err)
				}
			}
			if change == "raw same-bucket payload" {
				if err := db.UpdateWithLineage(func(gen uint64, _ uint64, snap *tarp.Snapshot, batch *tarp.WriteBatch) error {
					selected, err := rows.edgeSourceScopeOnCut(ctx, snap, gen, key)
					if err != nil {
						return err
					}
					tuple, err := selected.sourceTuple(SourceID{Ordinal: 1})
					if err != nil {
						return err
					}
					physical, err := tuple.PrimaryKey()
					if err != nil {
						return err
					}
					batch.Put(physical, encodeSource(Source{Weight: 9}))
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			} else if err := rows.ReclaimExpired(ctx, db, at); err != nil {
				t.Fatal(err)
			}
			if err := db.WithReadView(func(view *ReadView) error {
				selected, err := rows.SelectedEdgeSources(ctx, view, key)
				if err != nil || !selected.found || selected.header.incarnation != complete.selected.incarnation ||
					(selected.header.revision == complete.selected.revision) != (change == "raw same-bucket payload") {
					t.Fatalf("same selected Edge after change = %+v/%v", selected, err)
				}
				if _, _, err := rows.ScanEdgeSourceRetirementPage(ctx, view, entry, at, &partial); !errors.Is(err, ErrGenerationChanged) {
					t.Fatalf("stale partial proof continued: %v", err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			before := db.CommittedRevision()
			if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, writer Writer) error {
				staged, err := rows.StageProvenEdgeSourceRetirement(ctx, db, snap, writer, gen, entry, at, &complete)
				if err != nil || staged {
					t.Fatalf("writer used stale complete proof: %t/%v", staged, err)
				}
				return nil
			}); err != nil || db.CommittedRevision() != before || db.head.sourceRetirement != 0 {
				t.Fatalf("stale proof changed selected Graph: %+v/%v", db.head, err)
			}
		})
	}
}

func TestWholeScopeRetirementRequiresTheExactSelectedSourceRevision(t *testing.T) {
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
	edge := Edge{HLC: hlc.Timestamp{WallNs: 2}, LastOrdinal: 130}
	key := EdgeKey[string]{Tail: "tail", Head: "head"}
	entry := EdgeEntry[string]{Key: key, Edge: edge}
	oldSource := Source{HLC: edge.HLC, Weight: 2}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, writer Writer) error {
		if err := rows.StageEdgeSources(ctx, writer, key, nil, &edge, func(edits *EdgeSourceEdits) error {
			for ordinal := uint64(1); ordinal <= edge.LastOrdinal; ordinal++ {
				if err := edits.Replace(SourceID{Ordinal: ordinal}, nil, &oldSource); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
		return rows.MarkSourceOrder(writer, gen)
	}); err != nil {
		t.Fatal(err)
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	at := time.Unix(6100, 0)
	prepare := func(view *ReadView) *MaskedEdgeSourceRetirement[string] {
		t.Helper()
		proof, err := rows.prepareWholeEdgeSourceRetirement(ctx, view, entry, at)
		if err != nil || proof == nil {
			t.Fatalf("prepare full mask: %v, %v", proof, err)
		}
		return proof
	}
	proof := prepare(old)
	if err := db.UpdateServiceRows(ctx, func(gen uint64, _ *tarp.Snapshot, writer Writer) error {
		writer.Put(append(ServicePrefix(gen), 1), []byte("service-only"))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	stage := func(proof *MaskedEdgeSourceRetirement[string], refuse error) error {
		return db.UpdateRows(ctx, func(_ uint64, _ *tarp.Snapshot, writer Writer) error {
			if err := rows.StageMaskedEdgeSourceRetirement(ctx, writer, entry, proof, nil, nil); err != nil {
				return err
			}
			return refuse
		})
	}
	refusal := errors.New("injected refusal after preparing whole Scope")
	before := db.CommittedRevision()
	if err := stage(proof, refusal); !errors.Is(err, refusal) || db.CommittedRevision() != before {
		t.Fatalf("service-only advance invalidated the exact Source proof: %v", err)
	}
	// An independent Source update keeps the logical Edge header byte-for-byte
	// identical. Only its selected Source witness may distinguish the cuts.
	newID := SourceID{ContribID: [24]byte{1}}
	newSource := Source{HLC: hlc.Timestamp{WallNs: 4}, Weight: 5}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, writer Writer) error {
		if err := rows.ReplaceSource(writer, gen, key, newID, nil, &newSource); err != nil {
			return err
		}
		return rows.TouchEdgeSourceRevision(ctx, writer, gen, key, edge)
	}); err != nil {
		t.Fatal(err)
	}
	before = db.CommittedRevision()
	if err := stage(proof, nil); !errors.Is(err, ErrGenerationChanged) || db.CommittedRevision() != before {
		t.Fatalf("stale Source revision selected part of the operation: %v", err)
	}
	current, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = current.Close() })
	if got, ok, err := rows.GetSelectedSource(ctx, current, key, newID); err != nil || !ok || !got.Equal(newSource) {
		t.Fatalf("stale proof removed the admitted Source: %v/%t/%v", got, ok, err)
	}
	if err := stage(prepare(current), nil); err != nil {
		t.Fatal(err)
	}
	if got, ok, err := rows.GetSelectedSource(ctx, old, key, SourceID{Ordinal: 1}); err != nil || !ok || !got.Equal(oldSource) {
		t.Fatalf("old pin lost its Original Source: %v/%t/%v", got, ok, err)
	}
	if got := db.StorageObservation().GraphSourceRetirementPendingPairs; got != edge.LastOrdinal+1 {
		t.Fatalf("retirement accounting = %d pairs, want %d", got, edge.LastOrdinal+1)
	}
}
