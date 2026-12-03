package graphcache

import (
	"encoding/binary"
	"errors"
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
	key := func(i int) EdgeContributionKey[string] {
		key := EdgeContributionKey[string]{Tail: "tail", Head: "head"}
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
	if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
		t.Fatal(err)
	}
	c := NewGraphCacheWithStaging[string, string](0)
	c.applicationClock = func() time.Time { return clock }
	if err := c.EnableDurableContributionTombstoneRecovery(); err != nil {
		t.Fatal(err)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		return c.RestoreGraphOnlyStorageForServing(ctx, rows, view)
	}); err != nil {
		t.Fatal(err)
	}
	if !c.durableContributionTombstones.active || c.edgeContributionTombstones.Len() != 0 {
		t.Fatal("certified startup rebuilt a resident Contribution floor catalog")
	}
	if err := c.CompleteStorageRecovery(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.CertifyStorageContributionTombstones(ctx); err != nil {
		t.Fatal(err)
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
	clock = second
	for turn := 0; ; turn++ {
		result, err := c.reclaimOnlineStorageTurn(ctx, storageMaintenance{run: func(run func() error) error { return run() }}, clock, onlineExpiryTurnPages)
		if err != nil || turn > 12 {
			t.Fatalf("expiry turn=%d result=%+v: %v", turn, result, err)
		}
		if !result.more {
			break
		}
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
}
