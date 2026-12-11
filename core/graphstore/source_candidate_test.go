package graphstore

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

const candidateFixtureSurvivors = 2*sourceRetirementPagePairs + 3

func seedSourceCandidateFixture(t *testing.T, db *DB, count int) (*Rows[string, string], []EdgeEntry[string]) {
	t.Helper()
	rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	edges := make([]EdgeEntry[string], count)
	for i := range edges {
		edges[i] = EdgeEntry[string]{Key: EdgeKey[string]{Tail: "tail", Head: string(rune('a' + i))}, Edge: Edge{HLC: hlc.Timestamp{WallNs: 1}}}
	}
	if err := db.UpdateRows(t.Context(), func(gen uint64, _ *tarp.Snapshot, b Writer) error {
		for _, entry := range edges {
			if err := rows.PutEdge(b, gen, entry.Key, entry.Edge); err != nil {
				return err
			}
			reset := Source{HLC: entry.Edge.HLC, Weight: 7}
			if err := rows.ReplaceSource(b, gen, entry.Key, SourceID{}, nil, &reset); err != nil {
				return err
			}
			for ordinal := range candidateFixtureSurvivors {
				id := candidateFixtureSourceID(ordinal + 1)
				source := Source{HLC: hlc.Timestamp{WallNs: 3}, Weight: 1}
				if err := rows.ReplaceSource(b, gen, entry.Key, id, nil, &source); err != nil {
					return err
				}
			}
		}
		return rows.MarkSourceOrder(b, gen)
	}); err != nil {
		t.Fatal(err)
	}
	return rows, edges
}

func candidateFixtureSourceID(ordinal int) SourceID {
	var id SourceID
	binary.BigEndian.PutUint16(id.ContribID[:2], uint16(ordinal))
	return id
}

func TestPromoteSealedSourceSurvivorsKeepsDeleteAndResetOutcomes(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, entries := seedSourceCandidateFixture(t, db, 2)
	through, now := hlc.Timestamp{WallNs: 2}, time.Unix(100, 0)
	expiringID := candidateFixtureSourceID(1)
	permanent := Source{HLC: hlc.Timestamp{WallNs: 3}, Weight: 1}
	expiring := Source{HLC: hlc.Timestamp{WallNs: 4}, Weight: 3, Expiration: now.Add(time.Second)}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		for _, entry := range entries {
			if err := rows.ReplaceSource(w, gen, entry.Key, expiringID, &permanent, &expiring); err != nil {
				return err
			}
			if err := rows.TouchEdgeSourceRevision(ctx, w, gen, entry.Key, entry.Edge); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	budget := NewEdgeSourceRetirementBudget()
	t.Cleanup(func() { _ = budget.Close() })
	reset, err := rows.PrepareMaskedEdgeSourceRetirement(ctx, old, entries[0], now, through, budget)
	if err != nil || !reset.CopiesSurvivors() || reset.section == nil {
		t.Fatalf("sealed Reset suffix = %+v/%v", reset, err)
	}
	keep := func(id SourceID, source Source) bool {
		return id != (SourceID{}) && through.Less(source.HLC)
	}
	deleted, err := rows.PlanSourceRemovalWithRetirement(ctx, old, entries[1].Key, entries[1].Edge, entries[1].Edge, now, through, false, budget, keep)
	if err != nil || !deleted.CopiesSurvivors() || deleted.retirement.section == nil {
		t.Fatalf("sealed Delete suffix = %+v/%v", deleted, err)
	}
	wantDelete := deleted.Remaining()
	replacement := Source{HLC: through, Weight: 11}
	wantReset, err := reset.Summary(ctx, &replacement)
	if err != nil {
		t.Fatal(err)
	}
	if err := budget.BeginCandidatePromotion(ctx, db); err != nil {
		t.Fatal(err)
	}
	if err := rows.PromoteMaskedEdgeSourceRetirement(ctx, budget, reset); err != nil || reset.CopiesSurvivors() || !budget.HasSpilled() {
		t.Fatalf("reset promotion returned %v or released the still-used spool", err)
	}
	if err := rows.PromoteSourceRemoval(ctx, budget, &deleted); err != nil || deleted.CopiesSurvivors() || deleted.Remaining() != wantDelete {
		t.Fatalf("Delete promotion changed its sealed outcome: %+v/%v", deleted, err)
	}
	if err := budget.FinishCandidatePromotion(); err != nil || budget.HasSpilled() || !budget.HasCandidate() {
		t.Fatalf("finish promotion left the spool or dropped the candidate: %v", err)
	}
	if got, err := reset.Summary(ctx, &replacement); err != nil || got != wantReset {
		t.Fatalf("Reset summary changed: before %+v, after %+v/%v", wantReset, got, err)
	}
	assertSourceRetirementObservation(t, db, 2*candidateFixtureSurvivors, reset.candidate.debt.encodedBytes+deleted.retirement.candidate.debt.encodedBytes)
	read := func(view *ReadView, key EdgeKey[string], id SourceID) (Source, bool) {
		t.Helper()
		source, found, err := rows.GetSelectedSource(ctx, view, key, id)
		if err != nil {
			t.Fatal(err)
		}
		return source, found
	}
	if err := db.WithReadView(func(view *ReadView) error {
		for _, entry := range entries {
			if source, found := read(view, entry.Key, SourceID{}); !found || source.Weight != 7 {
				t.Fatalf("candidate became visible before selection: %+v/%t", source, found)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, w Writer) error {
		after := Edge{HLC: through}
		if err := rows.StageMaskedEdgeSourceRetirement(ctx, w, entries[0], reset, &after, &replacement); err != nil {
			return err
		}
		return rows.StageSourceRemoval(ctx, snap, w, gen, deleted)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.WithReadView(func(view *ReadView) error {
		source, found := read(view, entries[0].Key, SourceID{})
		if !found || source != replacement {
			t.Fatalf("selected Reset = %+v/%t", source, found)
		}
		if _, found := read(view, entries[1].Key, SourceID{}); found {
			t.Fatal("Delete kept the old anonymous Source")
		}
		for _, entry := range entries {
			source, found := read(view, entry.Key, expiringID)
			if !found || source.HLC != expiring.HLC || source.Weight != expiring.Weight || !source.Expiration.Equal(expiring.Expiration) {
				t.Fatalf("promoted Source lost its HLC, TTL or weight: %+v/%t", source, found)
			}
			if oldSource, found := read(old, entry.Key, SourceID{}); !found || oldSource.Weight != 7 {
				t.Fatalf("old pin lost its Source: %+v/%t", oldSource, found)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestPromoteSealedSourceSurvivorsRejectsStaleScopeAndKeepsEarlierCandidateInvisible(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, entries := seedSourceCandidateFixture(t, db, 2)
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	budget := NewEdgeSourceRetirementBudget()
	t.Cleanup(func() { _ = budget.Close() })
	plans := make([]*MaskedEdgeSourceRetirement[string], len(entries))
	for i, entry := range entries {
		plans[i], err = rows.PrepareMaskedEdgeSourceRetirement(ctx, old, entry, time.Unix(100, 0), hlc.Timestamp{WallNs: 2}, budget)
		if err != nil || !plans[i].CopiesSurvivors() {
			t.Fatalf("plan %d has no copied survivors: %+v/%v", i, plans[i], err)
		}
	}
	if err := budget.BeginCandidatePromotion(ctx, db); err != nil {
		t.Fatal(err)
	}
	if err := rows.PromoteMaskedEdgeSourceRetirement(ctx, budget, plans[0]); err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w Writer) error {
		key := entries[1].Key
		id := candidateFixtureSourceID(1)
		before := Source{HLC: hlc.Timestamp{WallNs: 3}, Weight: 1}
		after := Source{HLC: before.HLC, Weight: 5}
		if err := rows.ReplaceSource(w, gen, key, id, &before, &after); err != nil {
			return err
		}
		return rows.TouchEdgeSourceRevision(ctx, w, gen, key, entries[1].Edge)
	}); err != nil {
		t.Fatal(err)
	}
	if err := rows.PromoteMaskedEdgeSourceRetirement(ctx, budget, plans[1]); !errors.Is(err, ErrGenerationChanged) ||
		!plans[1].CopiesSurvivors() || !budget.HasSpilled() {
		t.Fatalf("stale promotion lost the attempted cut or its custody: %v", err)
	}
	if err := budget.Close(); err != nil || budget.HasSpilled() {
		t.Fatalf("abort left the ordered spool open: %v", err)
	}
	assertSourceRetirementObservation(t, db, candidateFixtureSurvivors, plans[0].candidate.debt.encodedBytes)
	if err := db.WithReadView(func(view *ReadView) error {
		for _, entry := range entries {
			source, found, err := rows.GetSelectedSource(ctx, view, entry.Key, SourceID{})
			if err != nil || !found || source.Weight != 7 {
				t.Fatalf("abandonment changed selected bucket %v: %+v/%t/%v", entry.Key, source, found, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestSourceCandidateAtomicSelectionRepreparesWithExactCensus(t *testing.T) {
	ctx, dir, node := t.Context(), t.TempDir(), hlc.NodeID{1}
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
	rows, entries := seedSourceCandidateFixture(t, db, 2)
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	budget, err := db.BeginEdgeSourceCandidate(ctx)
	if err != nil || !budget.HasCandidate() {
		t.Fatalf("candidate owner = %v/%v", budget, err)
	}
	t.Cleanup(func() { _ = budget.Close() })
	if generation, err := db.BeginGenerationContext(ctx); !errors.Is(err, ErrSourceRetirementPending) || generation != nil {
		t.Fatalf("generation competed with hidden Source authority: %v/%v", generation, err)
	}
	through, now := hlc.Timestamp{WallNs: 2}, time.Unix(100, 0)
	plans := make([]*MaskedEdgeSourceRetirement[string], len(entries))
	var candidateBytes uint64
	for i, entry := range entries {
		plan, err := rows.PrepareMaskedEdgeSourceRetirement(ctx, old, entry, now, through, budget)
		if err != nil || plan == nil || plan.candidate == nil || plan.candidate.debt.pairs != candidateFixtureSurvivors {
			t.Fatalf("plan %d = %+v/%v", i, plan, err)
		}
		summary, err := plan.Summary(ctx, nil)
		if err != nil || summary.Count != candidateFixtureSurvivors || !summary.Explicit || summary.Weight != candidateFixtureSurvivors {
			t.Fatalf("summary %d = %+v/%v", i, summary, err)
		}
		plans[i] = plan
		candidateBytes += plan.candidate.debt.encodedBytes
	}
	if err := budget.CheckSourceRetirementCapacity(ctx, old, len(entries)); err != nil {
		t.Fatal(err)
	}
	if db.CommittedRevision() != old.Revision+1 {
		t.Fatalf("candidate chunks advanced application revision: %d → %d", old.Revision, db.CommittedRevision())
	}
	assertSourceRetirementObservation(t, db, uint64(len(entries)*candidateFixtureSurvivors), candidateBytes)
	if err := db.Reclaim(ctx); err != nil {
		t.Fatal(err)
	}
	assertSourceRetirementObservation(t, db, uint64(len(entries)*candidateFixtureSurvivors), candidateBytes)
	if err := db.WithReadView(func(view *ReadView) error {
		var seen int
		for bucket, err := range rows.EdgeBuckets(ctx, view.Snapshot, view.Generation, "") {
			if err != nil {
				return err
			}
			if len(bucket.Sources) != candidateFixtureSurvivors+1 {
				t.Fatalf("logical scan included candidates or lost old Sources: %+v", bucket.EdgeEntry)
			}
			seen++
		}
		if seen != len(entries) || view.Snapshot.Sequence() < old.Snapshot.Sequence()+7 {
			t.Fatalf("logical cut has %d Edges; physical chunks advanced %d → %d", seen, old.Snapshot.Sequence(), view.Snapshot.Sequence())
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	assertNativeBackupRetainsDebt(t, ctx, db, plans[0].candidate.debt, plans[1].candidate.debt)
	if err := db.UpdateServiceRows(ctx, func(gen uint64, _ *tarp.Snapshot, b Writer) error {
		b.Put(append(ServicePrefix(gen), 80), []byte("intervening service commit"))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	padding := bytes.Repeat([]byte{1}, 160<<10)
	replacement := Source{HLC: through, Weight: 8}
	var prepares int
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, b Writer) error {
		prepares++
		for i := range 9 {
			b.Put(append(ServicePrefix(gen), byte(100+i)), padding)
		}
		for position := range entries {
			if prepares > 1 {
				position = len(entries) - 1 - position
			}
			after := Edge{}
			var reset *Source
			if position == 0 {
				after.HLC, reset = through, &replacement
			}
			if err := rows.StageMaskedEdgeSourceRetirement(ctx, b, entries[position], plans[position], &after, reset); err != nil {
				return err
			}
		}
		return nil
	}); err != nil || prepares != 2 {
		t.Fatalf("atomic selector = %v; preparations %d", err, prepares)
	}
	if err := budget.Close(); err != nil {
		t.Fatal(err)
	}
	var oldBytes uint64
	for _, plan := range plans {
		oldBytes += plan.proof.encodedBytes
	}
	assertSourceRetirementObservation(t, db, uint64(len(entries)*(candidateFixtureSurvivors+1)), oldBytes)
	if err := db.WithReadView(func(view *ReadView) error {
		for i, entry := range entries {
			selected, err := rows.SelectedEdgeSources(ctx, view, entry.Key)
			want := uint64(candidateFixtureSurvivors)
			if i == 0 {
				want++
			}
			if err != nil || !selected.found || selected.header.incarnation != budget.candidate.incarnation ||
				selected.header.revision != view.Revision || selected.header.sourcePairs != want {
				t.Fatalf("selected candidate %d = %+v/%v, want %d pairs", i, selected, err, want)
			}
			oldBase, found, err := rows.GetSelectedSource(ctx, old, entry.Key, SourceID{})
			if err != nil || !found || oldBase.Weight != 7 {
				t.Fatalf("old pin lost reset: %+v/%t/%v", oldBase, found, err)
			}
			fresh, found, err := rows.GetSelectedSource(ctx, view, entry.Key, candidateFixtureSourceID(candidateFixtureSurvivors))
			if err != nil || !found || fresh.Weight != 1 {
				t.Fatalf("selected scope lost a survivor: %+v/%t/%v", fresh, found, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Reclaim(ctx); err != nil {
		t.Fatal(err)
	}
	assertSourceRetirementObservation(t, db, 0, 0)
	if base, found, err := rows.GetSelectedSource(ctx, old, entries[0].Key, SourceID{}); err != nil || !found || base.Weight != 7 {
		t.Fatalf("bounded reclaim changed the old pin: %+v/%t/%v", base, found, err)
	}
}

func TestSourceCandidateAbandonedAfterStaleCutAndReopen(t *testing.T) {
	ctx, dir, node := t.Context(), t.TempDir(), hlc.NodeID{1}
	db, err := Open(ctx, dir, node)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, entries := seedSourceCandidateFixture(t, db, 1)
	entry := entries[0]
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	budget, err := db.BeginEdgeSourceCandidate(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = budget.Close() })
	plan, err := rows.PrepareMaskedEdgeSourceRetirement(ctx, old, entry, time.Unix(100, 0), hlc.Timestamp{WallNs: 2}, budget)
	if err != nil || plan == nil || plan.candidate == nil {
		t.Fatalf("prepared scope = %+v/%v", plan, err)
	}
	id := candidateFixtureSourceID(1)
	if err := db.UpdateRows(ctx, func(_ uint64, _ *tarp.Snapshot, b Writer) error {
		previous := Source{HLC: hlc.Timestamp{WallNs: 3}, Weight: 1}
		next := previous
		next.Weight = 2
		return rows.StageEdgeSources(ctx, b, entry.Key, nil, &entry.Edge, func(edit *EdgeSourceEdits) error {
			return edit.Replace(id, &previous, &next)
		})
	}); err != nil {
		t.Fatal(err)
	}
	before := db.CommittedRevision()
	if err := db.UpdateRows(ctx, func(_ uint64, _ *tarp.Snapshot, b Writer) error {
		return rows.StageMaskedEdgeSourceRetirement(ctx, b, entry, plan, &Edge{}, nil)
	}); !errors.Is(err, ErrGenerationChanged) || db.CommittedRevision() != before {
		t.Fatalf("stale candidate selection = %v; revision %d", err, db.CommittedRevision())
	}
	var digest [32]byte
	if err := db.WithReadView(func(view *ReadView) (err error) {
		digest, err = StateDigest(ctx, view.Generation, view.Snapshot)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(old.Close(), db.Close()); err != nil {
		t.Fatal(err)
	}
	// Simulate an interruption without returning the live candidate owner.
	reopened, err := OpenExisting(ctx, dir, node)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	assertSourceRetirementObservation(t, reopened, candidateFixtureSurvivors, plan.candidate.debt.encodedBytes)
	if err := reopened.WithReadView(func(view *ReadView) error {
		got, err := StateDigest(ctx, view.Generation, view.Snapshot)
		if err != nil || got != digest || view.Revision != before {
			t.Fatalf("reopened physical cut changed: digest %x/%x, err %v", got, digest, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := reopened.Reclaim(ctx); err != nil {
		t.Fatal(err)
	}
	assertSourceRetirementObservation(t, reopened, 0, 0)
	if err := reopened.WithReadView(func(view *ReadView) error {
		selected, found, err := rows.GetSelectedSource(ctx, view, entry.Key, id)
		if err == nil && (!found || !selected.Equal(Source{HLC: hlc.Timestamp{WallNs: 3}, Weight: 2})) {
			t.Fatalf("reclaim lost or replaced newer selected Source: %+v", selected)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func TestSourceCandidatePartialAbortReclaimsBeforeNextBuild(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows, entries := seedSourceCandidateFixture(t, db, 2)
	entry := entries[0]
	view, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = view.Close() })
	selected, err := rows.SelectedEdgeSources(ctx, view, entry.Key)
	if err != nil || !selected.found {
		t.Fatalf("old scope = %+v/%v", selected, err)
	}
	budget, err := db.BeginEdgeSourceCandidate(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = budget.Close() })
	interruption := errors.New("stop while the next candidate page is still buffered")
	_, err = budget.candidate.capture(ctx, selected, db.lastRawRevision.Load(), func(yield func(SourceID, Source) error) error {
		for i := 1; i <= sourceRetirementPagePairs+1; i++ {
			id := candidateFixtureSourceID(i)
			row, found, err := rows.GetSelectedSource(ctx, view, entry.Key, id)
			if err != nil || !found {
				t.Fatalf("fixture row %d = %v/%v/%v", i, row, found, err)
			}
			if err := yield(id, row); err != nil {
				return err
			}
		}
		return interruption
	})
	if !errors.Is(err, interruption) {
		t.Fatalf("interrupted page = %v", err)
	}
	if err := budget.Close(); err != nil {
		t.Fatal(err)
	}
	if err := db.WithReadView(func(cut *ReadView) error {
		ledger, err := readSourceRetirementLedger(ctx, cut.Snapshot, db.head)
		if err != nil {
			return err
		}
		if ledger.scopes != 1 || ledger.pairs != sourceRetirementPagePairs {
			t.Fatalf("abort published a buffered page: %+v", ledger)
		}
		_, err = StateDigest(ctx, cut.Generation, cut.Snapshot)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// An ordinary preparation can still append retirement to this occupied cut.
	through, now := hlc.Timestamp{WallNs: 3}, time.Unix(100, 0)
	ordinary := NewEdgeSourceRetirementBudget()
	t.Cleanup(func() { _ = ordinary.Close() })
	var other *MaskedEdgeSourceRetirement[string]
	if err := db.WithReadView(func(cut *ReadView) error {
		var err error
		other, err = rows.PrepareMaskedEdgeSourceRetirement(ctx, cut, entries[1], now, through, ordinary)
		if err != nil {
			return err
		}
		return ordinary.CheckSourceRetirementCapacity(ctx, cut, 1)
	}); err != nil || other == nil || other.HasSurvivors() || ordinary.HasCandidate() {
		t.Fatalf("occupied ledger excluded the ordinary plan: %v/%v", other, err)
	}
	if err := db.UpdateRows(ctx, func(_ uint64, _ *tarp.Snapshot, b Writer) error {
		return rows.StageMaskedEdgeSourceRetirement(ctx, b, entries[1], other, nil, nil)
	}); err != nil {
		t.Fatal(err)
	}
	before := db.CommittedRevision()
	if next, err := db.BeginEdgeSourceCandidate(ctx); !errors.Is(err, ErrSourceRetirementPending) || next != nil || db.CommittedRevision() != before {
		t.Fatalf("begin stacked a second physical copy: %v/%v", next, err)
	}
	if err := db.Reclaim(ctx); err != nil {
		t.Fatal(err)
	}
	assertSourceRetirementObservation(t, db, 0, 0)
	next, err := db.BeginEdgeSourceCandidate(ctx)
	if err != nil || next.candidate.incarnation <= budget.candidate.incarnation {
		t.Fatalf("retired cut did not admit a new namespace: %v/%v", next, err)
	}
	t.Cleanup(func() { _ = next.Close() })
	plan, err := rows.PrepareMaskedEdgeSourceRetirement(ctx, view, entry, now, hlc.Timestamp{WallNs: 2}, next)
	if err != nil || plan == nil || !plan.HasSurvivors() || plan.candidate == nil {
		t.Fatalf("same pinned request could not rebuild after cleanup: %v/%v", plan, err)
	}
	if err := next.CheckSourceRetirementCapacity(ctx, view, 1); err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateRows(ctx, func(_ uint64, _ *tarp.Snapshot, b Writer) error {
		return rows.StageMaskedEdgeSourceRetirement(ctx, b, entry, plan, &Edge{}, nil)
	}); err != nil {
		t.Fatal(err)
	}
	if got, found, err := rows.GetSelectedSource(ctx, view, entry.Key, candidateFixtureSourceID(1)); err != nil || !found || got.Weight != 1 {
		t.Fatalf("old selected Source changed during candidate cleanup: %+v/%t/%v", got, found, err)
	}
}
