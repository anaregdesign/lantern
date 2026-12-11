package graphstore

import (
	"bytes"
	"errors"
	"math"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/cache"
	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/storage/scratch"
	"github.com/anaregdesign/tarp"
)

func TestMaskedSourceRetirementCopiesCanonicalSuffix(t *testing.T) {
	for _, reset := range []bool{false, true} {
		name := "partial Delete"
		if reset {
			name = "Reset with staged reprepare"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			node := hlc.NodeID{1}
			options := tarp.Options{TargetSegmentBytes: 1 << 20, MaxRecordBytes: 256 << 10}
			raw, err := tarp.Open(dir, options)
			if err != nil {
				t.Fatal(err)
			}
			db, err := openDB(ctx, raw, dir, node, options, true)
			if err != nil {
				_ = raw.Close()
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
			if err != nil {
				t.Fatal(err)
			}
			key := EdgeKey[string]{Tail: "tail\x00", Head: "head"}
			now := time.Unix(100, 0)
			through := hlc.Timestamp{WallNs: 100, Logical: 5, NodeID: node}
			suffixStamp := through
			suffixStamp.NodeID = hlc.NodeID{2}
			header := Edge{HLC: hlc.Timestamp{WallNs: 1}, LastOrdinal: expiryChunkRows + 1}
			makeAdd := func(id byte, stamp hlc.Timestamp, weight float32, expiry time.Time) SourceEntry {
				return SourceEntry{ID: SourceID{ContribID: [24]byte{id}}, Source: Source{HLC: stamp, Weight: weight, Expiration: expiry}}
			}
			masked := []SourceEntry{
				{ID: SourceID{}, Source: Source{HLC: header.HLC, Weight: 42}},
				makeAdd(5, through, 3, time.Time{}),
				makeAdd(6, suffixStamp, 8, now),
				{ID: SourceID{Ordinal: header.LastOrdinal}, Source: Source{HLC: suffixStamp, Weight: 9}},
			}
			live := []SourceEntry{
				makeAdd(1, suffixStamp, math.Float32frombits(1<<31), time.Time{}),
				makeAdd(2, suffixStamp, -1<<24, now.Add(time.Hour)),
				makeAdd(3, suffixStamp, 1, now.Add(time.Hour)),
			}
			if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
				if err := rows.PutEdge(w, gen, key, header); err != nil {
					return err
				}
				for ordinal := uint64(1); ordinal < header.LastOrdinal; ordinal++ {
					ordinary := Source{HLC: hlc.Timestamp{WallNs: 2}, Weight: 1}
					if err := rows.ReplaceSource(w, gen, key, SourceID{Ordinal: ordinal}, nil, &ordinary); err != nil {
						return err
					}
				}
				for _, group := range [][]SourceEntry{masked, live} {
					for _, row := range group {
						if err := rows.ReplaceSource(w, gen, key, row.ID, nil, &row.Source); err != nil {
							return err
						}
					}
				}
				return rows.MarkSourceOrder(w, gen)
			}); err != nil {
				t.Fatal(err)
			}
			old, err := db.Read()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = old.Close() })
			entry := EdgeEntry[string]{Key: key, Edge: header}
			oldSelection, err := rows.SelectedEdgeSources(ctx, old, key)
			if err != nil || !oldSelection.found {
				t.Fatalf("old Source selection = %+v/%v", oldSelection, err)
			}
			prefix, err := oldSelection.prefix(rowcodec.SourceFamily)
			if err != nil {
				t.Fatal(err)
			}
			pairBytes := uint64(2*len(prefix) + 2*rowcodec.SourceIdentitySize + rowcodec.HLCSize + sourceSize)
			const examined = 5
			for _, spent := range []*EdgeSourceRetirementBudget{{pairs: 2, bytes: pairBytes - 1}, {}} {
				beforePairs, beforeBytes := spent.pairs, spent.bytes
				if empty, err := rows.PrepareMaskedEdgeSourceRetirement(ctx, old, entry, now, suffixStamp, spent); err != nil || empty == nil || empty.HasSurvivors() || spent.HasSpilled() || spent.pairs != beforePairs || spent.bytes != beforeBytes {
					t.Fatalf("empty suffix exhausted allowance = plan %v, remaining %+v, error %v", empty, spent, err)
				}
				if nonempty, err := rows.PrepareMaskedEdgeSourceRetirement(ctx, old, entry, now, through, spent); err != nil || nonempty == nil || !nonempty.HasSurvivors() || !spent.HasSpilled() {
					t.Fatalf("nonempty suffix exhausted allowance = plan %v, remaining %+v, error %v", nonempty, spent, err)
				}
				if err := spent.Close(); err != nil {
					t.Fatal(err)
				}
			}
			budget := NewEdgeSourceRetirementBudget()
			t.Cleanup(func() { _ = budget.Close() })
			wantPairs, wantBytes := uint64(sourceRetirementPagePairs-examined), sourceRetirementPageBytes-examined*pairBytes
			if reset {
				budget.pairs, budget.bytes = 0, 0
				wantPairs, wantBytes = 0, 0
			}
			plan, err := rows.PrepareMaskedEdgeSourceRetirement(ctx, old, entry, now, through, budget)
			if err != nil || plan == nil || budget.pairs != wantPairs || budget.bytes != wantBytes || budget.HasSpilled() != reset {
				t.Fatalf("Source suffix plan = %v, remaining %+v, error %v", plan, budget, err)
			}
			var replacement *Source
			after := Edge{LastOrdinal: header.LastOrdinal}
			want := live
			wantPrepares := 1
			if reset {
				replacement = &Source{HLC: through, Weight: 1 << 24}
				after.HLC = through
				after.LastOrdinal = 0
				want = append([]SourceEntry{{ID: SourceID{}, Source: *replacement}}, live...)
				wantPrepares = 2
			} else {
				streamBudget := &EdgeSourceRetirementBudget{pairs: 1, bytes: pairBytes, stagedEntries: tarp.MaxStagedApplyEntries - 4}
				keep := func(id SourceID, src Source) bool {
					return id.ContribID != ([24]byte{}) && through.Less(src.HLC) && cache.IsLiveAt(src.Expiration, now)
				}
				if _, err := rows.PlanSourceRemovalWithRetirement(ctx, old, key, header, after, now, through, false, streamBudget, keep); !errors.Is(err, ErrSourceRetirementStagedLimit) || streamBudget.HasSpilled() {
					t.Fatalf("hard staged limit = %v", err)
				}
				fallback, err := rows.PlanSourceRemovalWithRetirement(ctx, old, key, header, after, now, through, false, nil, keep)
				wantSummary, summaryErr := plan.Summary(ctx, nil)
				if err != nil || summaryErr != nil || fallback.RetiresScope() || fallback.Remaining() != wantSummary {
					t.Fatalf("larger suffix did not preserve streaming fallback: %+v/%v", fallback, err)
				}
			}
			summary, err := plan.Summary(ctx, replacement)
			if err != nil {
				t.Fatal(err)
			}
			if summary.Count != len(want) || !summary.Explicit || !summary.Permanent || reset && summary.Weight != 1 {
				t.Fatalf("incorrect canonical survivor fold: %+v", summary)
			}
			var prepares int
			if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w Writer) error {
				prepares++
				if reset {
					padding := bytes.Repeat([]byte{1}, 160<<10)
					for i := range 9 {
						w.Put(append(ServicePrefix(gen), byte(110+i)), padding)
					}
					return rows.StageMaskedEdgeSourceRetirement(ctx, w, entry, plan, &after, replacement)
				}
				return rows.StageSourceRemoval(ctx, snap, w, gen, SourceRemoval[string]{
					key: key, generation: gen, before: header, after: after, retirement: plan, remaining: summary,
					keep: func(id SourceID, source Source) bool {
						return id.ContribID != ([24]byte{}) && through.Less(source.HLC) && cache.IsLiveAt(source.Expiration, now)
					},
				})
			}); err != nil || prepares != wantPrepares {
				t.Fatalf("selection = %v; preparations %d, want %d", err, prepares, wantPrepares)
			}
			assertSourceRetirementObservation(t, db, oldSelection.header.sourcePairs, oldSelection.header.sourcePairs*pairBytes)
			if err := db.WithReadView(func(current *ReadView) error {
				selected, err := rows.SelectedEdgeSources(ctx, current, key)
				if err != nil || !selected.found || current.Generation != old.Generation || selected.header.incarnation == oldSelection.header.incarnation ||
					selected.header.edge != after || selected.header.sourcePairs != uint64(len(want)) {
					t.Fatalf("new Source selection = %+v/%v", selected, err)
				}
				var copied []SourceEntry
				if err := rows.VisitOrderedEdgeSources(ctx, current, key, after, func(id SourceID, source Source) error {
					copied = append(copied, SourceEntry{ID: id, Source: source})
					return nil
				}); err != nil {
					return err
				}
				if !slices.EqualFunc(copied, want, func(a, b SourceEntry) bool {
					return a.ID == b.ID && bytes.Equal(encodeSource(a.Source), encodeSource(b.Source))
				}) {
					t.Fatalf("copied Sources %+v; want %+v", copied, want)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := db.Reclaim(ctx); err != nil {
				t.Fatal(err)
			}
			assertSourceRetirementObservation(t, db, 0, 0)
			for _, removed := range masked {
				got, found, err := rows.GetSelectedSource(ctx, old, key, removed.ID)
				if err != nil || !found || !got.Equal(removed.Source) {
					t.Fatalf("old pin lost %v: %+v/%t/%v", removed.ID, got, found, err)
				}
			}
			if err := db.WithReadView(func(current *ReadView) error {
				for _, row := range live {
					got, found, err := rows.GetSelectedSource(ctx, current, key, row.ID)
					if err != nil || !found || !got.Equal(row.Source) {
						return errors.New("retirement removed a selected survivor")
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestMaskedSourceRetirementSpoolsSharedVolumeAndRetries(t *testing.T) {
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
	stamp := hlc.Timestamp{WallNs: 2, NodeID: db.NodeID()}
	header := Edge{HLC: hlc.Timestamp{WallNs: 1}}
	entries := [...]EdgeEntry[string]{
		{Key: EdgeKey[string]{Tail: "tail", Head: "first"}, Edge: header},
		{Key: EdgeKey[string]{Tail: "tail", Head: "second"}, Edge: header},
	}
	const survivors = sourceRetirementPagePairs + 2
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		for _, entry := range entries {
			if err := rows.PutEdge(w, gen, entry.Key, header); err != nil {
				return err
			}
			before := Source{HLC: header.HLC, Weight: 5}
			if err := rows.ReplaceSource(w, gen, entry.Key, SourceID{}, nil, &before); err != nil {
				return err
			}
			for i := byte(1); i <= survivors; i++ {
				id := SourceID{ContribID: [24]byte{i}}
				source := Source{HLC: hlc.Timestamp{WallNs: 3, NodeID: db.NodeID()}, Weight: 1}
				if err := rows.ReplaceSource(w, gen, entry.Key, id, nil, &source); err != nil {
					return err
				}
			}
		}
		return rows.MarkSourceOrder(w, gen)
	}); err != nil {
		t.Fatal(err)
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	const volumeBytes = 1 << 20
	volume := scratch.NewVolumeBudget(volumeBytes)
	if err := db.SetVolumeBudget(volume); err != nil {
		t.Fatal(err)
	}
	dir, err := os.Open(db.Directory())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dir.Close() })
	connection, err := dir.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(100, 0)
	prepare := func(budget *EdgeSourceRetirementBudget, i int) (*MaskedEdgeSourceRetirement[string], error) {
		return rows.PrepareMaskedEdgeSourceRetirement(ctx, old, entries[i], now, stamp, budget)
	}
	assertPressure := func(plan *MaskedEdgeSourceRetirement[string], err error) {
		t.Helper()
		var op *tarp.OpError
		if plan != nil || !errors.Is(err, ErrRowRunScratchBudget) || !errors.Is(err, scratch.ErrVolumeBudget) ||
			!errors.As(err, &op) || op.Outcome != tarp.NotApplied || db.CommittedRevision() != old.Revision {
			t.Fatalf("scratch pressure changed selection or outcome: %v/%v (revision %d)", plan, err, db.CommittedRevision())
		}
	}
	occupy := func(bytes uint64) *scratch.VolumeLease {
		t.Helper()
		lease, err := volume.ReserveConnection(ctx, connection, bytes, 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(lease.Release)
		return lease
	}
	full := occupy(volumeBytes)
	firstAttempt := NewEdgeSourceRetirementBudget()
	t.Cleanup(func() { _ = firstAttempt.Close() })
	assertPressure(prepare(firstAttempt, 0))
	if err := firstAttempt.Close(); err != nil || volume.Observe().AccountedBytes != volumeBytes {
		t.Fatalf("unadmitted spool cleanup = %v, volume %+v", err, volume.Observe())
	}
	full.Release()
	secondAttempt := NewEdgeSourceRetirementBudget()
	t.Cleanup(func() { _ = secondAttempt.Close() })
	if plan, err := prepare(secondAttempt, 0); err != nil || plan == nil || !secondAttempt.HasSpilled() {
		t.Fatalf("first section = %v/%v", plan, err)
	}
	firstSectionCharge := volume.Observe().AccountedBytes
	if firstSectionCharge == 0 || firstSectionCharge >= volumeBytes {
		t.Fatalf("first section had unexpected volume charge %d", firstSectionCharge)
	}
	remainder := occupy(volumeBytes - firstSectionCharge)
	assertPressure(prepare(secondAttempt, 1))
	if err := secondAttempt.Close(); err != nil || volume.Observe().AccountedBytes != volumeBytes-firstSectionCharge {
		t.Fatalf("abort released the wrong custody: %v, volume %+v", err, volume.Observe())
	}
	remainder.Release()
	budget := NewEdgeSourceRetirementBudget()
	t.Cleanup(func() { _ = budget.Close() })
	var plans [len(entries)]*MaskedEdgeSourceRetirement[string]
	for i := range plans {
		plan, err := prepare(budget, i)
		if err != nil || plan == nil || plan.section == nil || plan.section.spool.file != budget.spool.file ||
			plan.section.offset != int64(i*survivors*sourceSurvivorRecordBytes) {
			t.Fatalf("section %d did not share the ordered operation file: %v/%v", i, plan, err)
		}
		plans[i] = plan
		for range 2 {
			summary, err := plan.Summary(ctx, nil)
			if err != nil || summary.Count != survivors || summary.Weight != survivors || !summary.Permanent {
				t.Fatalf("section %d did not rewind identically: %+v/%v", i, summary, err)
			}
		}
	}
	if err := db.UpdateRows(ctx, func(_ uint64, _ *tarp.Snapshot, w Writer) error {
		for i, entry := range entries {
			if err := rows.StageMaskedEdgeSourceRetirement(ctx, w, entry, plans[i], &Edge{}, nil); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	assertSourceRetirementObservation(t, db, uint64(len(entries)*(survivors+1)), plans[0].proof.encodedBytes+plans[1].proof.encodedBytes)
	if err := budget.Close(); err != nil || volume.Observe().AccountedBytes != 0 {
		t.Fatalf("settlement retained scratch: %v, volume %+v", err, volume.Observe())
	}
}
