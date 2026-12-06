package graphcache

import (
	"encoding/binary"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestDurableContributionTombstonesOwnSettledCapacityAndMinimum(t *testing.T) {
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
	clock := time.Unix(20, 0).UTC()
	stamp := func(n int64) hlc.Timestamp { return hlc.Timestamp{WallNs: n, NodeID: node} }
	// The ordered D4 primary and deadline keys for this identity both exceed 1 MiB.
	wide := "data:tail-" + strings.Repeat("\x00", 1<<19)
	key := func(i int) EdgeContributionKey[string] {
		key := EdgeContributionKey[string]{Tail: "data:tail", Head: "data:head"}
		if i == 0 {
			key.Tail = wide
		}
		binary.BigEndian.PutUint64(key.ContribID[:8], uint64(i+1))
		return key
	}
	first, second, renewed := clock.Add(time.Minute), clock.Add(2*time.Minute), clock.Add(3*time.Minute)
	const count = 160
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, writer graphstore.Writer) error {
		for i := range count {
			deadline := renewed.Add(time.Hour)
			switch i {
			case 0:
				deadline = first
			case 1:
				deadline = second
			}
			if err := rows.PutFloor(writer, gen, contributionDeleteFloor(key(i)), graphstore.Floor{HLC: stamp(1), Expiration: deadline}); err != nil {
				return err
			}
		}
		return rows.PutFloor(writer, gen, contributionDeleteFloor(key(count)), graphstore.Floor{HLC: stamp(1), Expiration: clock})
	}); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(rows.EnsureSourceOrder(ctx, db), rows.EnsureIncomingEdgeIndex(ctx, db),
		db.EnsureTopologyStats(ctx), db.EnsureTombstoneDeadlines(ctx)); err != nil {
		t.Fatal(err)
	}
	c := recoverTestReceiptTopology(t, db, rows, func() time.Time { return clock })
	if !c.durableContributionTombstones.active || c.edgeContributionTombstones.Len() != 0 {
		t.Fatal("certified startup rebuilt a resident Contribution floor catalog")
	}
	c.SetCausalMetadataLimits(CausalMetadataLimits{MaxEdgeEntries: count})
	before := c.CausalMetadataStats()
	if before.EdgeEntries != count || !before.OldestEdgeRetentionDeadline.Equal(first) || before.EdgeEstimatedBytes == 0 {
		t.Fatalf("startup Contribution census=%+v", before)
	}
	if _, err := c.PrepareStoredEdgeContributionDelete(ctx, []EdgeContributionKey[string]{key(count)}, stamp(2), renewed); err == nil {
		t.Fatal("startup expired a floor but admitted a new identity above capacity")
	} else {
		var capacity *CausalMetadataCapacityError
		if !errors.As(err, &capacity) || capacity.Current != count || capacity.Requested != 1 {
			t.Fatalf("capacity rejection=%v", err)
		}
	}
	before = c.CausalMetadataStats()
	renew := func(commit bool) {
		t.Helper()
		tx, err := c.PrepareStoredEdgeContributionDelete(ctx, []EdgeContributionKey[string]{key(0)}, stamp(2), renewed)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Abort()
		tx.Apply()
		if c.edgeContributionTombstones.Len() != 1 || !c.durableContributionTombstones.oldest.Equal(second) {
			t.Fatalf("prepared overlay=%d, oldest=%v", c.edgeContributionTombstones.Len(), c.durableContributionTombstones.oldest)
		}
		if !commit {
			if err := db.WithReadView(func(view *graphstore.ReadView) error {
				physical, certified, err := rows.OldestContributionTombstoneDeadlineExcluding(ctx, view.Rows(), nil)
				if err != nil || !certified || !physical.Equal(first) {
					t.Fatalf("unpublished renewal changed the physical minimum: %v/%t/%v", physical, certified, err)
				}
				masked, err := c.minimumContributionFloorOnCutLocked(ctx, view, nil)
				if err != nil || !masked.Equal(second) {
					t.Fatalf("renewal overlay did not mask the wide predecessor on the same cut: %v/%v", masked, err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			return
		}
		expected := c.AppliedContributionTombstoneWitness()
		keys := StorageKeys[string]{Contributions: []EdgeContributionKey[string]{key(0)}}
		published, err := db.UpdateRowsWithTombstoneWitnesses(ctx, func(gen uint64, snap *tarp.Snapshot, writer graphstore.Writer) error {
			return tx.StoreRows(ctx, rows, snap, writer, gen, keys)
		}, nil, graphstore.TombstoneWitnesses{Contribution: expected})
		if err != nil {
			t.Fatal(err)
		}
		if err := tx.StorageContributionTombstonesPublished(expected, published.Contribution, keys.Contributions); err != nil {
			t.Fatal(err)
		}
		tx.Commit()
	}
	renew(false)
	if got := c.CausalMetadataStats(); got != before || c.edgeContributionTombstones.Len() != 0 {
		t.Fatalf("rejected overlay left state: %+v / %d", got, c.edgeContributionTombstones.Len())
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Close() }()
	renew(true)
	if c.edgeContributionTombstones.Len() != 0 || !c.CausalMetadataStats().OldestEdgeRetentionDeadline.Equal(second) {
		t.Fatal("a committed floor retained an applied heap entry")
	}
	if floor, found, err := rows.GetFloor(old.Snapshot, old.Generation, contributionDeleteFloor(key(0))); err != nil || !found || floor.HLC != stamp(1) || !floor.Expiration.Equal(first) {
		t.Fatalf("old pin changed floor: %+v/%t/%v", floor, found, err)
	}

	oldWitness, err := old.ContributionTombstoneWitness(ctx)
	if err != nil || !oldWitness.Certified() {
		t.Fatalf("old pin lost certification: %v/%v", oldWitness, err)
	}
	clock = second
	beforeExpiry := c.CausalMetadataStats()
	expected, revision := c.AppliedContributionTombstoneWitness(), db.CommittedRevision()
	refused := &tarp.OpError{Operation: "expiry", Phase: "maintenance admission", Outcome: tarp.NotApplied, Err: tarp.ErrNoSpace}
	maintenance := storageMaintenance{ownsSettledGraph: true, run: func(func() error) error { return refused }}
	_, _, _, err = c.reclaimOnlineStorageWithOwner(ctx, maintenance, clock)
	sweep := c.storage.onlineExpiry
	if !errors.Is(err, refused) || c.StorageError() != nil || c.CausalMetadataStats() != beforeExpiry ||
		c.AppliedContributionTombstoneWitness() != expected || db.CommittedRevision() != revision ||
		sweep == nil || !sweep.at.Equal(second) {
		t.Fatalf("definite refusal advanced or fenced Contribution expiry: %v", err)
	}
	clock = renewed
	maintenance.run = func(commit func() error) error { return commit() }
	if _, _, _, err := c.reclaimOnlineStorageWithOwner(ctx, maintenance, clock); err != nil || db.CommittedRevision() != revision+1 {
		t.Fatalf("retry at frozen Contribution cutoff: revision=%d, err=%v", db.CommittedRevision(), err)
	}
	if got := c.CausalMetadataStats(); got.EdgeEntries != count-1 || !got.OldestEdgeRetentionDeadline.Equal(renewed) ||
		c.edgeContributionTombstones.Len() != 0 {
		t.Fatalf("committed expiry state=%+v, heap=%d", got, c.edgeContributionTombstones.Len())
	}
	c.mu.Lock()
	floor, found, err := c.appliedContributionTombstoneLocked(key(1))
	c.mu.Unlock()
	if err != nil || found || floor.ts != (hlc.Timestamp{}) {
		t.Fatalf("expired identity remains authoritative: %+v/%t/%v", floor, found, err)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		gotWitness, err := view.ContributionTombstoneWitness(ctx)
		if err != nil || !gotWitness.Certified() || gotWitness == expected || gotWitness != c.AppliedContributionTombstoneWitness() {
			t.Fatalf("retry did not acknowledge the exact Contribution witness: %v/%v", gotWitness, err)
		}
		floor, err := rows.CertifiedContributionTombstone(ctx, view.Rows(), contributionDeleteFloor(key(0)))
		if err != nil || floor.HLC != stamp(2) || !floor.Expiration.Equal(renewed) {
			t.Fatalf("wide successor lost its renewed floor: %+v/%v", floor, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	minimum, certified, err := rows.OldestContributionTombstoneDeadlineExcluding(ctx, old.Rows(), nil)
	if err != nil || !certified || !minimum.Equal(first) {
		t.Fatalf("old pin lost the original wide minimum: %v/%t/%v", minimum, certified, err)
	}
	if got, err := old.ContributionTombstoneWitness(ctx); err != nil || got != oldWitness {
		t.Fatalf("old pin witness changed: %v/%v", got, err)
	}
}
