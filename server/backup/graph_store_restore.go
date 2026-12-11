package backup

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/storage/tarp"
	"github.com/anaregdesign/lantern/server/internal/authorcustody"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
)

// RestoreGraphStoreOnStartup is the standalone GraphOnly policy. A surviving DB
// is authoritative and its manifest is validated when the runtime opens it.
// A missing or damaged newest recovery point never triggers a silent rollback.
func RestoreGraphStoreOnStartup(ctx context.Context, target string, expected hlc.NodeID, cfg Config) error {
	return RestoreGraphStoreOnStartupWithBudgets(ctx, target, expected, cfg, tarpstorage.Budgets{})
}

// RestoreGraphStoreOnStartupWithBudgets uses the budgets of the target serving Graph store.
func RestoreGraphStoreOnStartupWithBudgets(ctx context.Context, target string, expected hlc.NodeID, cfg Config, budgets tarpstorage.Budgets) error {
	if !cfg.RestoreOnStart {
		return nil
	}
	stat, err := os.Lstat(target)
	if err == nil {
		if !stat.IsDir() {
			return errors.New("backup: graph storage target is not a directory")
		}
		return nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	b := &Backupper{cfg: cfg, fs: newReceiptBackupFS()}
	latest, err := b.latestGraphPoint(ctx)
	if err != nil {
		return err
	}
	if latest.id == 0 {
		if cfg.RestoreRequired {
			return errors.New("backup: no private graph storage recovery point")
		}
		return nil
	}
	return restoreGraphPoint(ctx, filepath.Join(cfg.Dir, latest.name), target, cfg.InstanceID, latest.id, cfg.NamespaceFormat, expected, [32]byte{}, budgets, b.fs, "")
}

// RestoreGraphStore restores an explicitly chosen private point into a new
// directory. The operator independently retains the NodeID and final cut SHA-256
// while the old issuer is fenced.
func RestoreGraphStore(ctx context.Context, source, target, instance string, expected hlc.NodeID, expectedCut [32]byte) error {
	return RestoreGraphStoreWithBudgets(ctx, source, target, instance, expected, expectedCut, tarpstorage.Budgets{})
}

// RestoreGraphStoreWithBudgets uses the destination settings for restore and verification.
func RestoreGraphStoreWithBudgets(ctx context.Context, source, target, instance string, expected hlc.NodeID, expectedCut [32]byte, budgets tarpstorage.Budgets) error {
	return RestoreGraphStoreWithAuthorCustody(ctx, source, target, instance, expected, expectedCut, budgets, "")
}

// RestoreGraphStoreWithAuthorCustody restores an enrolled Origin only against
// its exact closed author journal. The empty path permits non-enrolled images.
func RestoreGraphStoreWithAuthorCustody(ctx context.Context, source, target, instance string, expected hlc.NodeID, expectedCut [32]byte, budgets tarpstorage.Budgets, custodyFile string) error {
	if custodyFile != "" {
		if err := authorcustody.CheckLocation(custodyFile, target, target+".search", filepath.Dir(filepath.Clean(source))); err != nil {
			return err
		}
	}
	idText, ok := strings.CutPrefix(filepath.Base(filepath.Clean(source)), graphPointPrefix(instance))
	id, valid := parseGraphPointID(idText)
	if !ok || !valid || instance == "" || expected == (hlc.NodeID{}) || expectedCut == ([32]byte{}) {
		return errors.New("backup: expected a canonical point, instance, witnessed node ID and independent final cut digest")
	}
	return restoreGraphPoint(ctx, source, target, instance, id, keyspace.Version, expected, expectedCut, budgets, newReceiptBackupFS(), custodyFile)
}

func restoreGraphPoint(ctx context.Context, source, target, instance string, id uint64, namespace string, expected hlc.NodeID, expectedCut [32]byte, budgets tarpstorage.Budgets, files receiptBackupFS, custodyFile string) (err error) {
	if _, err := os.Lstat(target); err == nil {
		return fmt.Errorf("backup: %s: %w", target, fs.ErrExist)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	cut, raw, _, err := loadGraphPoint(ctx, source, instance, id, namespace)
	if err != nil {
		return err
	}
	if expectedCut != ([32]byte{}) && sha256.Sum256(raw) != expectedCut {
		return errors.New("backup: recovery point differs from independently retained cut digest")
	}
	if expectedCut == ([32]byte{}) && cut.Application.ReceiptEpoch != ([16]byte{}) {
		return errors.New("backup: receipt recovery requires an explicit witnessed final cut")
	}
	if expected != (hlc.NodeID{}) && cut.Application.NodeID != expected {
		return graphstore.ErrNodeMismatch
	}
	parent := filepath.Dir(filepath.Clean(target))
	stage, err := os.MkdirTemp(parent, ".graph-restore-")
	if err != nil {
		return err
	}
	var renamed bool
	defer func() {
		if renamed {
			// The image moved out of the staging shell. Its removal must not
			// change the result of an already selected or uncertain target.
			_ = files.removeStage(stage)
			return
		}
		err = files.cleanupGraphStage(stage, err)
	}()
	restored := filepath.Join(stage, nativeImage)
	if err := graphstore.RestoreWithBudgets(ctx, filepath.Join(source, nativeImage), restored, budgets); err != nil {
		return err
	}
	db, err := graphstore.OpenExistingWithBudgets(ctx, restored, cut.Application.NodeID, budgets)
	if err != nil {
		return err
	}
	var custody *authorcustody.Owner
	verifyErr := checkRestoredGraph(ctx, db, cut)
	if verifyErr == nil {
		custody, verifyErr = openRestoredAuthorCustody(ctx, db, cut, custodyFile)
	}
	if custody != nil {
		defer func() { err = errors.Join(err, custody.Close()) }()
	}
	if err = errors.Join(verifyErr, db.Close()); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if renamed, err = renameReceiptBackupExclusive(restored, target); err != nil {
		return err
	}
	if err := files.syncPointDir(parent); err != nil {
		return fmt.Errorf("%w for restored target %q: sync parent directory: %w", ErrPublicationUncertain, target, err)
	}
	return nil
}

// The caller holds the detached Graph owner and has verified the entire
// sealed Graph point. The independent lease remains held through rename.
func openRestoredAuthorCustody(ctx context.Context, db *graphstore.DB, cut graphStoreCut, path string) (*authorcustody.Owner, error) {
	marker, err := dataruntime.ReadAuthorCustodyEnrollment(ctx, db)
	if err != nil {
		return nil, err
	}
	if marker == ([32]byte{}) && path == "" {
		return nil, nil
	}
	if marker == ([32]byte{}) || path == "" {
		return nil, errors.New("backup: enrolled data author restore requires the exact independent custody checkpoint")
	}
	owner, err := authorcustody.OpenBound(path, marker)
	if err != nil {
		return nil, err
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		state, err := owner.State()
		if err != nil {
			return err
		}
		if state.Identity.Origin != db.NodeID() || state.Phase != authorcustody.Frozen {
			return authorcustody.ErrConflict
		}
		observed, err := dataruntime.ReadAuthorCustodyCut(ctx, view, cut.Namespace, false)
		if err != nil {
			return err
		}
		observed.Rows = cut.Rows
		_, err = owner.CheckFrozen(state.Epoch, observed)
		return err
	}); err != nil {
		return nil, errors.Join(err, owner.Close())
	}
	return owner, nil
}

func checkRestoredGraph(ctx context.Context, db *graphstore.DB, cut graphStoreCut) error {
	view, err := db.Read()
	if err != nil {
		return err
	}
	defer view.Close()
	if view.Revision != cut.Revision || view.Generation != cut.Application.Generation || view.Snapshot.Sequence() != cut.StorageSequence {
		return errors.New("backup: restored graph manifest differs from source cut")
	}
	app, err := dataruntime.ReadTarpBackupWitness(ctx, db.NodeID(), view.Generation, view.Snapshot, cut.Namespace)
	if err != nil {
		return err
	}
	if app != cut.Application {
		return errors.New("backup: restored application history differs from source cut")
	}
	hash, err := graphstore.StateDigest(ctx, view.Generation, view.Snapshot)
	if err != nil {
		return err
	}
	if hash != cut.Rows {
		return errors.New("backup: restored graph or service rows differ from source cut")
	}
	return nil
}
