package authorcustody

import (
	"bytes"
	"crypto"
	"errors"
	"io"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/server/internal/historycoverage"
)

func TestFrozenFenceAndSuccessorAcrossReopen(t *testing.T) {
	f := newCustodyFixture(t)
	owner, state := f.createActive(t)
	intent, after := f.nextOriginal(state.Acknowledged)
	if err := owner.Begin(state.Epoch, state.Acknowledged, intent); err != nil {
		t.Fatal(err)
	}
	if err := owner.Commit(intent.Digest, after); err != nil {
		t.Fatal(err)
	}
	final := after
	final.Revision++
	final.Rows = [32]byte{12}
	final.Graph[0]++
	final.Receipt.HighWaterMillis++
	transition := successorTransition(state.Epoch, f.id, f.now)
	frozen, err := owner.Freeze(state.Epoch, final, transition, f.signer)
	if err != nil {
		t.Fatal(err)
	}
	if err := owner.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(f.path, f.id)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if err := reopened.CheckActive(state.Epoch, final); !errors.Is(err, ErrFrozen) {
		t.Fatalf("frozen epoch resumed: %v", err)
	}
	if _, err := reopened.CheckFrozen(state.Epoch, after); !errors.Is(err, ErrConflict) {
		t.Fatalf("same Original without exact final local cut restored: %v", err)
	}
	retry, err := reopened.Freeze(state.Epoch, final, transition, nil)
	if err != nil || retry != frozen {
		t.Fatalf("exact retained fence was lost: %v", err)
	}
	different := transition
	different.Ends--
	if _, err := reopened.Freeze(state.Epoch, final, different, f.signer); !errors.Is(err, ErrConflict) {
		t.Fatalf("frozen member signed a different proposed transition: %v", err)
	}

	certificate := historycoverage.Certificate{
		Domain: transition.Domain, PreviousEpoch: transition.PreviousEpoch, Epoch: transition.Epoch,
		PreviousCertificate: transition.PreviousCertificate, PredecessorRoster: transition.PredecessorRoster, ActiveRoster: transition.ActiveRoster,
		Starts: transition.Starts, Ends: transition.Ends, Donor: transition.Donor,
		Cut: f.genesis.Cut(), Authors: []historycoverage.Author{{Binding: state.Epoch.Binding, FirstSeq: final.Origin.LastSeq + 1}},
		Fences: []historycoverage.Fence{frozen.Fence},
	}
	certificate.Cut.OriginCount = 1
	certificate.Cut.HLC = final.Clock
	trust := f.trust
	trust.Genesis = false
	trust.Prior = f.genesis.Anchor()
	trust.PredecessorRoster = trust.ActiveRoster
	verified := f.verify(t, certificate, trust)
	candidate := final
	candidate.Generation++
	candidate.Revision++
	candidate.Graph = [32]byte{11}
	candidate.Rows = [32]byte{13}
	candidate.Receipt.Generation[0]++
	if err := reopened.BeginSelection(verified, verified.Cut(), knownOrigin(state.Acknowledged.Origin), final, candidate); err == nil {
		t.Fatal("donor cut did not contain the exact fenced author point")
	}
	disk := reopened.disk
	reopened.disk.syncDir = func(string) error { return syscall.ENOSPC }
	if err := reopened.BeginSelection(verified, verified.Cut(), knownOrigin(final.Origin), final, candidate); !errors.Is(err, syscall.ENOSPC) ||
		errors.Is(err, ErrUncertain) {
		t.Fatalf("insufficient capacity during preparation was not definitely refused: %v", err)
	}
	if stillFrozen, err := reopened.CheckFrozen(state.Epoch, final); err != nil || stillFrozen != frozen {
		t.Fatalf("preparation changed the sealed predecessor: %v", err)
	}
	reopened.disk = disk
	if err := reopened.BeginSelection(verified, verified.Cut(), knownOrigin(final.Origin), final, candidate); err != nil {
		t.Fatal(err)
	}
	if err := reopened.Close(); err != nil {
		t.Fatal(err)
	}
	selecting, err := Open(f.path, f.id)
	if err != nil {
		t.Fatal(err)
	}
	defer selecting.Close()
	pending, err := selecting.State()
	if err != nil || pending.Phase != Selecting || pending.Selection == nil {
		t.Fatalf("prepared selector did not survive reopen: %v", err)
	}
	companion := recoveryCheckpoint(selecting.lease.Path(), recoveryAfterImage)
	saved := companion + ".saved"
	if err := os.Rename(companion, saved); err != nil {
		t.Fatal(err)
	}
	if err := selecting.CheckPreparedSelection(*pending.Selection); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing activation checkpoint permitted a cold native retry: %v", err)
	}
	if err := selecting.BeginSelection(verified, verified.Cut(), knownOrigin(final.Origin), final, candidate); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a retry recreated the activation checkpoint: %v", err)
	}
	if err := os.Rename(saved, companion); err != nil {
		t.Fatal(err)
	}
	if err := selecting.CheckPreparedSelection(*pending.Selection); err != nil {
		t.Fatalf("the exact retained activation checkpoint did not permit a cold native retry: %v", err)
	}
	if err := selecting.CheckActive(state.Epoch, final); !errors.Is(err, ErrPending) {
		t.Fatalf("old image opened inside successor selection: %v", err)
	}
	if err := selecting.FinishSelection(verified, final, f.now, f.now); !errors.Is(err, ErrConflict) {
		t.Fatalf("prior image finished successor selection: %v", err)
	}
	incorrect := candidate
	incorrect.Rows[0]++
	if err := selecting.FinishSelection(verified, incorrect, f.now, f.now); !errors.Is(err, ErrConflict) {
		t.Fatalf("incorrect full Graph witness finished successor selection: %v", err)
	}
	if err := selecting.FinishSelection(verified, candidate, f.now, verified.Deadline()); !errors.Is(err, ErrConflict) {
		t.Fatalf("expired coverage activated: %v", err)
	}
	if err := selecting.FinishSelection(verified, candidate, f.now, f.now); err != nil {
		t.Fatal(err)
	}
	got, err := selecting.State()
	if err != nil || got.Phase != Active || got.Epoch.Number != verified.Epoch() || got.Acknowledged != candidate {
		t.Fatalf("successor was not activated: %v", err)
	}
	if err := selecting.CheckActive(got.Epoch, final); !errors.Is(err, ErrConflict) {
		t.Fatalf("old cut activated with new certificate: %v", err)
	}
	if err := selecting.CheckActive(got.Epoch, candidate.publication()); err != nil {
		t.Fatal(err)
	}
}

func TestFreezeDoesNotExportBeforeDirectorySync(t *testing.T) {
	f := newCustodyFixture(t)
	owner, state := f.createActive(t)
	dirFailure := errors.New("injected directory sync failure")
	owner.disk.syncDir = func(string) error { return dirFailure }
	transition := successorTransition(state.Epoch, f.id, f.now)
	signer := &observableSigner{Signer: f.signer}
	proof, err := owner.Freeze(state.Epoch, state.Acknowledged, transition, signer)
	if !errors.Is(err, ErrUncertain) || !errors.Is(err, dirFailure) || proof != (historycoverage.SignedFence{}) || signer.called {
		t.Fatalf("uncertain freeze returned author proof or wrong error: %v", err)
	}
	if err := owner.CheckActive(state.Epoch, state.Acknowledged); !errors.Is(err, ErrUncertain) {
		t.Fatalf("uncertain checkpoint allowed old author to write: %v", err)
	}
	if err := owner.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(f.path, f.id)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	first, err := reopened.State()
	if err != nil || first.Phase != Frozen || first.Transition != transition || len(first.Fence) != 0 {
		t.Fatalf("uncertain checkpoint should retain the write prohibition and exact transition: %v", err)
	}
	if proof, err := reopened.Freeze(state.Epoch, state.Acknowledged, transition, signer); err != nil || proof.Transition != transition || !signer.called {
		t.Fatalf("exact freeze cannot recover after uncertain directory sync: %v", err)
	}
	first, err = reopened.State()
	if err != nil {
		t.Fatal(err)
	}
	correct := bytes.Clone(first.Fence)
	first.Fence[0] ^= 1
	second, err := reopened.State()
	if err != nil || !bytes.Equal(second.Fence, correct) {
		t.Fatal("observation mutated sealed fence")
	}
}

type observableSigner struct {
	crypto.Signer
	called bool
}

func (s *observableSigner) Sign(random io.Reader, digest []byte, opts crypto.SignerOpts) ([]byte, error) {
	s.called = true
	return s.Signer.Sign(random, digest, opts)
}

func successorTransition(previous Epoch, id Identity, now time.Time) historycoverage.Transition {
	return historycoverage.Transition{
		Domain: id.Domain, PreviousEpoch: previous.Number, Epoch: previous.Number + 1, PreviousCertificate: previous.Certificate,
		PredecessorRoster: previous.Roster, ActiveRoster: previous.Roster,
		Starts: now.Add(-time.Second).UnixNano(), Ends: now.Add(time.Minute).UnixNano(), Donor: id.Member,
	}
}
