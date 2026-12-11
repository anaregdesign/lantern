package dataruntime

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/server/internal/authorcustody"
	"github.com/anaregdesign/lantern/server/internal/historycoverage"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/tarp"
)

func TestReconcileAuthorRecoveryRequiresExactNativePostimage(t *testing.T) {
	for _, tc := range []struct {
		name    string
		changed bool
	}{
		{name: "selected"},
		{name: "changed native rows", changed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			now := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)
			root := t.TempDir()
			path, journal := filepath.Join(root, "graph"), filepath.Join(root, "journal")
			db, err := graphstore.Open(ctx, path, hlc.NodeID{})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			identity, owner, coverage, _ := selectTestAuthorEpoch(t, ctx, db, journal, now)
			state, err := owner.State()
			if err != nil {
				t.Fatal(err)
			}
			before, err := VerifyStoppedAuthorCut(ctx, db, keyspace.Version, coverage, nil, false)
			if err != nil {
				t.Fatal(err)
			}
			selection, err := ReadAuthorCoverageSelection(ctx, db)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := selection.marshal()
			if err != nil {
				t.Fatal(err)
			}
			staged, err := db.BeginGenerationContext(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer staged.Abort()
			if err := staged.ApplyContext(ctx, func(generation uint64, writer graphstore.Writer) error {
				relay := tarpRelayCut{first: 2, last: 1, floor: before.Clock, digest: [32]byte{8}}
				writer.Put(tarpServiceKey(generation, tarpRelayManifest), relay.encode(keyspace.Version))
				writer.Put(tarpServiceKey(generation, tarpAuthorCoverage), raw)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			var after authorcustody.Cut
			var candidate TarpBackupWitness
			validate := func(_, generation uint64, snap *tarp.Snapshot) error {
				var err error
				candidate, err = ReadTarpBackupWitness(ctx, identity.Origin, generation, snap, keyspace.Version)
				return err
			}
			interrupted := errors.New("interrupted before native selector")
			prepare := func(w graphstore.GenerationSelectionWitness) error {
				var err error
				after, err = authorCustodyCut(candidate, w.After.Revision)
				if err != nil {
					return err
				}
				after.Rows = w.After.Digest
				if err := owner.BeginRecovery(state.Epoch, [32]byte{4}, before, after); err != nil {
					return err
				}
				return interrupted
			}
			if _, err := staged.PublishWithSelectionWitness(ctx, validate, graphstore.TombstoneWitnesses{}, prepare); !errors.Is(err, interrupted) {
				t.Fatalf("could not leave the exact prepared native cut: %v", err)
			}
			var resolves, samples int
			var expired bool
			resolve := func(context.Context, authorcustody.Identity, authorcustody.Epoch) (*historycoverage.Verified, error) {
				resolves++
				return coverage, nil
			}
			observe := func(context.Context, authorcustody.Identity, authorcustody.Epoch) (time.Time, time.Time, error) {
				samples++
				if expired {
					return now, coverage.Deadline(), nil
				}
				return now, now, nil
			}
			reconcile := func() (*historycoverage.Verified, error) {
				return ReconcileAuthorRecovery(ctx, db, owner, keyspace.Version, nil, resolve, observe)
			}
			if _, err := reconcile(); !errors.Is(err, authorcustody.ErrPending) || resolves != 0 || samples != 0 {
				t.Fatalf("preimage prompted new authority or began selection: %v", err)
			}
			if tc.changed {
				if err := staged.ApplyContext(ctx, func(generation uint64, writer graphstore.Writer) error {
					writer.Put(tarpServiceKey(generation, 80), []byte("changed staged service row"))
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			if err := staged.Publish(ctx, nil); err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(db.Close(), owner.Close()); err != nil {
				t.Fatal(err)
			}
			db, err = graphstore.OpenExisting(ctx, path, identity.Origin)
			if err != nil {
				t.Fatal(err)
			}
			owner, err = authorcustody.Open(journal, identity)
			if err != nil {
				t.Fatal(err)
			}
			defer owner.Close()
			if tc.changed {
				if _, err := reconcile(); !errors.Is(err, authorcustody.ErrConflict) || samples != 0 {
					t.Fatalf("mismatched native rows reached time admission: %v", err)
				}
				return
			}
			expired = true
			if _, err := reconcile(); !errors.Is(err, authorcustody.ErrPending) {
				t.Fatalf("expired authority opened the exact native postimage: %v", err)
			}
			pending, err := owner.State()
			if err != nil || pending.Phase != authorcustody.Recovering {
				t.Fatalf("expired observation cleared the independent fence: %v", err)
			}
			expired = false
			got, err := reconcile()
			if err != nil || got.Digest() != coverage.Digest() {
				t.Fatalf("current exact native cut failed recovery: %v", err)
			}
			active, err := owner.State()
			if err != nil || active.Phase != authorcustody.Active || active.Epoch != state.Epoch || active.Acknowledged != after {
				t.Fatalf("settlement changed the established epoch or acknowledged cut: %v", err)
			}
		})
	}
}
