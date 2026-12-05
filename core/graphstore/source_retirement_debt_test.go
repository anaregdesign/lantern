package graphstore

import (
	"bytes"
	"errors"
	"testing"

	"github.com/anaregdesign/lantern/core/graphstore/internal/rowcodec"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

func TestSourceRetirementManifestRejectsOldWidthBeforeGraphWrites(t *testing.T) {
	ctx, directory := t.Context(), t.TempDir()
	node := hlc.NodeID{1}
	raw, err := tarp.Open(directory, tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	head := manifest{node: node, active: 1, allocated: 1}
	legacy := append([]byte("LGS4"), head.encode()[4:44]...)
	var batch tarp.WriteBatch
	batch.Put([]byte(manifestKey), legacy)
	batch.Put(generationMarker(1), nil)
	if err := errors.Join(raw.Apply(&batch), raw.Close()); err != nil {
		t.Fatal(err)
	}
	opened, err := OpenExisting(ctx, directory, node)
	if opened != nil {
		_ = opened.Close()
	}
	if !errors.Is(err, ErrInvalidManifest) {
		t.Fatalf("old GraphStore application format opened: %v", err)
	}
	raw, err = tarp.OpenExisting(ctx, directory, tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	if got, err := raw.Get([]byte(manifestKey)); err != nil || !bytes.Equal(got, legacy) {
		t.Fatalf("refused open rewrote the GraphStore manifest: %v", err)
	}
}

func TestSourceRetirementLocatorOwnsInactiveGenerationAcrossReopen(t *testing.T) {
	node := hlc.NodeID{1}
	for _, trial := range []struct {
		name           string
		locator        uint64
		rowGeneration  uint64
		edgeGeneration uint64
		markRetired    bool
		valid          bool
	}{
		{name: "active", locator: 2, rowGeneration: 2, edgeGeneration: 2, valid: true},
		{name: "inactive", locator: 1, rowGeneration: 1, edgeGeneration: 1, markRetired: true, valid: true},
		{name: "without debt", valid: true},
		{name: "uncertified active descriptor", rowGeneration: 2, edgeGeneration: 2},
		{name: "missing descriptor", locator: 2},
		{name: "descriptor owns another generation", locator: 2, rowGeneration: 2, edgeGeneration: 1},
		{name: "inactive marker missing", locator: 1, rowGeneration: 1, edgeGeneration: 1},
		{name: "future locator", locator: 3},
	} {
		t.Run(trial.name, func(t *testing.T) {
			ctx := t.Context()
			directory := t.TempDir()
			raw, err := tarp.Open(directory, tarp.Options{})
			if err != nil {
				t.Fatal(err)
			}
			head := manifest{node: node, active: 2, allocated: 2, revision: 1, sourceRetirement: trial.locator}
			var batch tarp.WriteBatch
			batch.Put([]byte(manifestKey), head.encode())
			batch.Put(generationMarker(2), nil)
			if trial.markRetired {
				batch.Put(generationMarker(1), nil)
			}
			want := sourceRetirementDebt{
				edge: rowcodec.EdgeTuple{
					Header: rowcodec.Header{Domain: rowcodec.GraphDomain, Generation: trial.edgeGeneration, Family: rowcodec.EdgeFamily},
					Tail:   "old\x00tail", Head: "head",
				},
				incarnation: 1, lastOrdinal: 10, pairs: 2, encodedBytes: 256,
			}
			if trial.rowGeneration != 0 {
				physical, err := sourceRetirementKey(trial.rowGeneration)
				if err != nil {
					t.Fatal(err)
				}
				value, err := want.encode()
				if err != nil {
					t.Fatal(err)
				}
				batch.Put(physical, value)
			}
			if err := errors.Join(raw.Apply(&batch), raw.Close()); err != nil {
				t.Fatal(err)
			}
			db, err := OpenExisting(ctx, directory, node)
			if !trial.valid {
				if db != nil {
					_ = db.Close()
				}
				if !errors.Is(err, ErrInvalidManifest) {
					t.Fatalf("invalid retirement recovered: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			if err := db.Reclaim(ctx); err != nil {
				t.Fatal(err)
			}
			if trial.locator == 0 {
				want = sourceRetirementDebt{}
			}
			if err := db.WithReadView(func(view *ReadView) error {
				got, err := readSourceRetirementDebt(ctx, view.Snapshot, db.head)
				if err != nil || got != want {
					t.Fatalf("reopened retirement debt = %+v, %v", got, err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}
