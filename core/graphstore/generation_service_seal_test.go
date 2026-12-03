package graphstore

import (
	"errors"
	"testing"

	"github.com/anaregdesign/tarp"
)

func TestGenerationServiceSealFreezesOnlyCertifiedFamilies(t *testing.T) {
	ctx := t.Context()
	db, _ := openGraphSealTestStore(t)
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	primary, forks, manifest := byte(3), byte(232), byte(1)
	key := func(family byte) []byte { return append(ServicePrefix(target.ID()), family) }
	if err := target.Apply(func(_ uint64, b Writer) error {
		b.Put(key(primary), []byte("admitted"))
		b.Put(key(forks), []byte("proof"))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	queued := target.NewBatch(ctx, 10, 1<<20)
	queued.Delete(key(primary))
	seal, err := target.SealServiceRows(ctx, func(active *ReadView, staged GenerationRows) error {
		if active.Generation == staged.ID() || staged.ID() != target.ID() {
			t.Fatal("verification borrowed the wrong generations")
		}
		if err := target.Publish(ctx, nil); !errors.Is(err, ErrGenerationServiceUnverified) {
			t.Fatalf("published while service verification was outstanding: %v", err)
		}
		if err := target.Apply(func(_ uint64, b Writer) error {
			b.Put(key(forks), []byte("forged"))
			return nil
		}); !errors.Is(err, ErrGenerationServiceSealed) {
			t.Fatalf("changed a frozen proof family: %v", err)
		}
		return nil
	}, primary, forks)
	if err != nil {
		t.Fatal(err)
	}
	if err := queued.Flush(); !errors.Is(err, ErrGenerationServiceSealed) {
		t.Fatalf("flushed a delete prepared before sealing: %v", err)
	}
	unrelated := target.NewBatch(ctx, 10, 1<<20)
	unrelated.Put(key(manifest), []byte("selected"))
	if err := unrelated.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := target.Publish(ctx, func(_ uint64, staged uint64, snap *tarp.Snapshot) error {
		if !seal.Matches(target, staged, primary, forks) || seal.Matches(target, staged, primary) || seal.Matches(target, staged+1, primary, forks) {
			t.Fatal("service certification did not bind the exact target and families")
		}
		for family, want := range map[byte]string{primary: "admitted", forks: "proof", manifest: "selected"} {
			if got, err := snap.Get(key(family)); err != nil || string(got) != want {
				t.Fatalf("selector family %d = %q, %v, want %q", family, got, err, want)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestGenerationServiceSealRefusesFailedVerification(t *testing.T) {
	db, _ := openGraphSealTestStore(t)
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	corrupt := errors.New("invalid staged service rows")
	seal, err := target.SealServiceRows(t.Context(), func(*ReadView, GenerationRows) error {
		return corrupt
	}, 3)
	if !errors.Is(err, corrupt) || seal.Matches(target, target.ID(), 3) {
		t.Fatalf("certified a rejected Service cut: %v", err)
	}
	if err := target.Publish(t.Context(), nil); !errors.Is(err, ErrGenerationServiceUnverified) {
		t.Fatalf("selected a rejected Service cut: %v", err)
	}
}
