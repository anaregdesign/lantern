package graphstore

import (
	"context"
	"errors"

	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	"github.com/anaregdesign/tarp"
)

// GenerationSelectionPoint binds an application revision and its native rows.
// Digest is the StateDigest of this point when selected.
type GenerationSelectionPoint struct {
	Generation uint64
	Revision   uint64
	Digest     [32]byte
}

// GenerationSelectionWitness binds the unchanged predecessor and the exact
// proposed successor to a single physical cut under the writer gate.
type GenerationSelectionWitness struct {
	Before GenerationSelectionPoint
	After  GenerationSelectionPoint
}

func (db *DB) generationSelectionWitnessLocked(ctx context.Context, snap *tarp.Snapshot, next manifest) (GenerationSelectionWitness, error) {
	before, err := readManifest(ctx, snap)
	if err != nil {
		return GenerationSelectionWitness{}, err
	}
	if before != db.head {
		return GenerationSelectionWitness{}, ErrInvalidManifest
	}
	beforeDigest, err := stateDigest(ctx, snap, before, nil)
	if err != nil {
		return GenerationSelectionWitness{}, err
	}
	afterDigest, err := stateDigest(ctx, snap, next, nil)
	if err != nil {
		return GenerationSelectionWitness{}, err
	}
	return GenerationSelectionWitness{
		Before: GenerationSelectionPoint{Generation: before.active, Revision: before.revision, Digest: beforeDigest},
		After:  GenerationSelectionPoint{Generation: next.active, Revision: next.revision, Digest: afterDigest},
	}, nil
}

// ResumeGenerationSelection selects the exact hidden Snapshot previously
// witnessed by a selector callback. The caller supplies independently
// retained application evidence and excludes writers and reclamation until
// the selection is settled. The callback borrows the same pinned state as
// the digests and must not acquire the GraphStore writer.
func (db *DB) ResumeGenerationSelection(ctx context.Context, expected GenerationSelectionWitness,
	validate func(active, staged uint64, snap *tarp.Snapshot) error,
) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := db.available(); err != nil {
		return err
	}
	if db.staging != nil {
		return ErrGenerationBusy
	}
	if db.sourceCandidate != nil {
		return ErrSourceRetirementPending
	}
	before := db.head
	staged := expected.After.Generation
	if expected.Before.Generation != before.active || expected.Before.Revision != before.revision ||
		staged <= before.active || staged != before.allocated || staged != db.snapshotGeneration.Load() {
		return ErrGenerationChanged
	}
	next, err := nextGenerationManifest(before, staged)
	if err != nil {
		return err
	}
	if expected.After.Revision != next.revision {
		return ErrGenerationChanged
	}
	snap, err := db.raw.Snapshot()
	if err != nil {
		return err
	}
	defer func() { _ = snap.Close() }()
	marker, err := tarpstorage.GraphRecords.Read(ctx, snap, generationMarker(staged), func(width int64) error {
		if width != int64(len(snapshotGenerationMarker)) {
			return ErrInvalidManifest
		}
		return nil
	})
	if errors.Is(err, tarp.ErrNotFound) {
		return ErrGenerationChanged
	}
	if err != nil {
		return err
	}
	if string(marker) != snapshotGenerationMarker {
		return ErrInvalidManifest
	}
	if err := verifyTombstoneDeadlines(ctx, snap, staged, true); err != nil {
		return err
	}
	if err := verifySelectedEdgeDeadlines(ctx, snap, before.active, staged); err != nil {
		return err
	}
	witness, err := db.generationSelectionWitnessLocked(ctx, snap, next)
	if err != nil {
		return err
	}
	if witness != expected {
		return ErrGenerationChanged
	}
	if validate != nil {
		if err := validate(before.active, staged, snap); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return db.selectGenerationLocked(next)
}
