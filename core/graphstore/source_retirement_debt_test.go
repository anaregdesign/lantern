package graphstore

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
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
		missingOrder   bool
		extraOrder     bool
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
		{name: "missing order", locator: 2, rowGeneration: 2, edgeGeneration: 2, missingOrder: true},
		{name: "extra order", locator: 2, rowGeneration: 2, edgeGeneration: 2, extraOrder: true},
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
				incarnation: 1, lastOrdinal: 10, pairs: 2,
			}
			if trial.rowGeneration != 0 {
				physical, err := sourceRetirementKey(trial.rowGeneration)
				if err != nil {
					t.Fatal(err)
				}
				for ordinal := uint64(1); ordinal <= want.pairs; ordinal++ {
					tuple, err := scopedSourceTuple(want.edge, want.incarnation, SourceID{Ordinal: ordinal})
					if err != nil {
						t.Fatal(err)
					}
					primary, err := tuple.PrimaryKey()
					if err != nil {
						t.Fatal(err)
					}
					source := Source{Weight: float32(ordinal), HLC: hlc.Timestamp{WallNs: int64(ordinal), NodeID: node}}
					order, err := tuple.OrderKey(source.HLC)
					if err != nil {
						t.Fatal(err)
					}
					data := encodeSource(source)
					batch.Put(primary, data)
					want.encodedBytes += uint64(len(primary) + len(order) + len(data))
					if !(trial.missingOrder && ordinal == 1) {
						batch.Put(order, nil)
					}
					if trial.extraOrder && ordinal == 1 {
						source.HLC.Logical++
						orphan, err := tuple.OrderKey(source.HLC)
						if err != nil {
							t.Fatal(err)
						}
						batch.Put(orphan, nil)
					}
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
			if trial.locator == 1 {
				db.mu.Lock()
				skipped, err := db.reclaimChunk(ctx, 1)
				db.mu.Unlock()
				if err != nil || !skipped {
					t.Fatalf("generation cleaner did not leave retirement to its owner: %v/%v", skipped, err)
				}
			}
			if trial.locator == 0 {
				want = sourceRetirementDebt{}
			}
			if err := db.WithReadView(func(view *ReadView) error {
				rows, err := NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
				if err != nil {
					t.Fatal(err)
				}
				for row, err := range rows.VerifiedVertexBytes(ctx, view.Snapshot, view.Generation) {
					t.Fatalf("retired Source data appeared in the Vertex scan: %+v, %v", row, err)
				}
				got, err := readSourceRetirementDebt(ctx, view.Snapshot, db.head)
				if err != nil || got != want {
					t.Fatalf("reopened retirement debt = %+v, %v", got, err)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if trial.locator == 1 {
				assertNativeBackupRetainsDebt(t, ctx, db, want)
			}
		})
	}
}

func assertNativeBackupRetainsDebt(t *testing.T, ctx context.Context, db *DB, want sourceRetirementDebt) {
	t.Helper()
	image := filepath.Join(t.TempDir(), "image")
	var checksum [32]byte
	if _, err := db.Backup(ctx, image, func(gen, _ uint64, snap *tarp.Snapshot) (err error) {
		checksum, err = StateDigest(ctx, gen, snap)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "restore")
	if err := Restore(ctx, image, target); err != nil {
		t.Fatal(err)
	}
	restored, err := OpenExisting(ctx, target, db.NodeID())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = restored.Close() })
	if err := restored.WithReadView(func(view *ReadView) error {
		got, err := readSourceRetirementDebt(ctx, view.Snapshot, restored.head)
		if err != nil || got != want {
			t.Fatalf("restored inactive retirement debt = %+v, %v", got, err)
		}
		digest, err := StateDigest(ctx, view.Generation, view.Snapshot)
		if err != nil || digest != checksum {
			t.Fatalf("restored native cut digest = %x, %v; want %x", digest, err, checksum)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Change only an inactive value without changing its width, order key
	// or selected application state. The native digest still detects it.
	tuple, err := scopedSourceTuple(want.edge, want.incarnation, SourceID{Ordinal: 1})
	if err != nil {
		t.Fatal(err)
	}
	key, err := tuple.PrimaryKey()
	if err != nil {
		t.Fatal(err)
	}
	var change tarp.WriteBatch
	change.Put(key, encodeSource(Source{Weight: 5, HLC: hlc.Timestamp{WallNs: 1, NodeID: db.NodeID()}}))
	if err := restored.raw.Apply(&change); err != nil {
		t.Fatal(err)
	}
	if err := restored.WithReadView(func(view *ReadView) error {
		got, err := StateDigest(ctx, view.Generation, view.Snapshot)
		if err != nil || got == checksum {
			t.Fatalf("backup digest did not bind inactive Source data: %x, %v", got, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
