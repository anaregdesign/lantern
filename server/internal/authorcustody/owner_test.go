package authorcustody

import (
	"errors"
	"os"
	"testing"

	"github.com/anaregdesign/lantern/core/filewal"
)

func TestOwnerReconcilesExactUncertainPublication(t *testing.T) {
	f := newCustodyFixture(t)
	if _, err := Open(f.path, f.id); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing custody did not refuse: %v", err)
	}
	owner, state := f.createActive(t)
	if _, err := Open(f.path, f.id); !errors.Is(err, filewal.ErrFileWALLeaseBusy) {
		t.Fatalf("second process acquired custody: %v", err)
	}

	housekeeping := state.Acknowledged.publication()
	housekeeping.Revision++
	housekeeping.Receipt.HighWaterMillis++
	housekeeping.Graph = [32]byte{6}
	if err := owner.CheckActive(state.Epoch, housekeeping); err != nil {
		t.Fatalf("same local Original across housekeeping: %v", err)
	}
	nonOriginal := Intent{Digest: [32]byte{13}, Origin: housekeeping.Origin}
	if err := owner.Begin(state.Epoch, housekeeping, nonOriginal); !errors.Is(err, ErrInvalid) {
		t.Fatalf("housekeeping allocated an Original intent: %v", err)
	}
	changedEndpoint := housekeeping
	changedEndpoint.Receipt.Generation[0]++
	if err := owner.CheckActive(state.Epoch, changedEndpoint); !errors.Is(err, ErrConflict) {
		t.Fatalf("ordinary publication accepted a changed Receipt endpoint: %v", err)
	}
	intent, after := f.nextOriginal(housekeeping)
	if err := owner.Begin(state.Epoch, housekeeping, intent); err != nil {
		t.Fatal(err)
	}
	if err := owner.CheckActive(state.Epoch, housekeeping); !errors.Is(err, ErrPending) {
		t.Fatalf("serving reopened while intent is unsettled: %v", err)
	}
	if err := owner.Close(); err != nil {
		t.Fatal(err)
	}
	wrong := f.id
	wrong.Origin[0] ^= 1
	if _, err := Open(f.path, wrong); !errors.Is(err, ErrConflict) {
		t.Fatalf("changed Origin opened original custody: %v", err)
	}
	reopened, err := Open(f.path, f.id)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if state, err := reopened.State(); err != nil || state.Pending == nil || *state.Pending != intent || state.Acknowledged != housekeeping {
		t.Fatalf("exact preimage and intent were not durable: %v", err)
	}
	if err := reopened.Abort(intent.Digest, housekeeping); !errors.Is(err, ErrConflict) {
		t.Fatalf("old Tarp image became proof of definite abort: %v", err)
	}
	if err := reopened.Commit(intent.Digest, housekeeping); !errors.Is(err, ErrConflict) {
		t.Fatalf("same preimage settled a committed Original: %v", err)
	}
	forged := after
	forged.Original[0] ^= 1
	if err := reopened.Commit(intent.Digest, forged); !errors.Is(err, ErrConflict) {
		t.Fatalf("different original resolved pending custody: %v", err)
	}
	laterRevision, laterClock, differentGraph := after, after, after
	laterRevision.Revision++
	laterClock.Receipt.HighWaterMillis++
	differentGraph.Graph[0] ^= 1
	for _, changed := range []Cut{laterRevision, laterClock, differentGraph} {
		if err := reopened.Commit(intent.Digest, changed); !errors.Is(err, ErrConflict) {
			t.Fatalf("same Original at a different cut resolved pending custody: %v", err)
		}
	}
	if err := reopened.Commit(intent.Digest, after); err != nil {
		t.Fatal(err)
	}
	if err := reopened.CheckActive(state.Epoch, after); err != nil {
		t.Fatal(err)
	}
	if err := reopened.CheckActive(state.Epoch, housekeeping); !errors.Is(err, ErrConflict) {
		t.Fatalf("older Tarp image under the same active epoch was accepted: %v", err)
	}
	before := after
	newIntent, _ := f.nextOriginal(before)
	if err := reopened.Begin(state.Epoch, before, newIntent); err != nil {
		t.Fatal(err)
	}
	if err := reopened.Abort(newIntent.Digest, before); err != nil {
		t.Fatalf("definitely not applied live write could not settle: %v", err)
	}
	if err := reopened.CheckActive(state.Epoch, before); err != nil {
		t.Fatal(err)
	}
}

func TestOwnerRefusesRewriteAndMalformedRecords(t *testing.T) {
	f := newCustodyFixture(t)
	owner, state := f.createActive(t)
	forged := state.Acknowledged
	forged.Graph[0] ^= 1
	if err := owner.CheckActive(state.Epoch, forged); !errors.Is(err, ErrConflict) {
		t.Fatalf("same-position rewrite accepted: %v", err)
	}
	if err := owner.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := CreateUnenrolled(f.path, f.id); !errors.Is(err, os.ErrExist) {
		t.Fatalf("explicit provisioning overwrote existing custody: %v", err)
	}
	raw, err := os.ReadFile(f.path)
	if err != nil {
		t.Fatal(err)
	}
	raw[len(raw)-1] ^= 1
	if err := os.WriteFile(f.path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(f.path, f.id); !errors.Is(err, ErrInvalid) {
		t.Fatalf("damaged checkpoint accepted: %v", err)
	}
}
