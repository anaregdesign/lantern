package backup

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/storage/scratch"
	"github.com/anaregdesign/lantern/core/storage/tarp"
	"github.com/anaregdesign/lantern/server/internal/authorcustody"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/internal/graphstorage"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
)

// RestoreGraphStoreOnStartup is the standalone GraphOnly policy. A surviving DB
// is authoritative and its manifest is validated when the runtime opens it.
// A missing or damaged newest recovery point never triggers a silent rollback.
func RestoreGraphStoreOnStartup(ctx context.Context, target string, expected hlc.NodeID, cfg Config) error {
	return RestoreGraphStoreOnStartupWithBudgets(ctx, target, expected, cfg, tarpstorage.Budgets{}, nil)
}

// RestoreGraphStoreOnStartupWithBudgets uses the target store's Tarp settings
// and admits the detached copy to its shared volume budget.
func RestoreGraphStoreOnStartupWithBudgets(ctx context.Context, target string, expected hlc.NodeID, cfg Config, budgets tarpstorage.Budgets,
	volume *scratch.VolumeBudget,
) error {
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
		if err := checkAbandonedGraphRestore(target); err != nil {
			return err
		}
		if cfg.RestoreRequired {
			return errors.New("backup: no private graph storage recovery point")
		}
		return nil
	}
	return restoreGraphPoint(ctx, filepath.Join(cfg.Dir, latest.name), target, cfg.InstanceID, latest.id, cfg.NamespaceFormat, expected, [32]byte{}, budgets, b.fs, "", volume)
}

// RestoreGraphStore restores an explicitly chosen private point into a new
// directory. The operator independently retains the NodeID and final cut SHA-256
// while the old issuer is fenced.
func RestoreGraphStore(ctx context.Context, source, target, instance string, expected hlc.NodeID, expectedCut [32]byte) error {
	return RestoreGraphStoreWithBudgets(ctx, source, target, instance, expected, expectedCut, tarpstorage.Budgets{})
}

// RestoreGraphStoreWithBudgets uses the destination settings for restore and verification.
func RestoreGraphStoreWithBudgets(ctx context.Context, source, target, instance string, expected hlc.NodeID, expectedCut [32]byte, budgets tarpstorage.Budgets) error {
	return RestoreGraphStoreWithAuthorCustody(ctx, source, target, instance, expected, expectedCut, budgets, "", nil)
}

// RestoreGraphStoreWithAuthorCustody restores an enrolled Origin only against
// its exact closed author journal. The empty path permits non-enrolled images.
func RestoreGraphStoreWithAuthorCustody(ctx context.Context, source, target, instance string, expected hlc.NodeID, expectedCut [32]byte, budgets tarpstorage.Budgets,
	custodyFile string, volume *scratch.VolumeBudget,
) error {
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
	return restoreGraphPoint(ctx, source, target, instance, id, keyspace.Version, expected, expectedCut, budgets, newReceiptBackupFS(), custodyFile, volume)
}

func restoreGraphPoint(ctx context.Context, source, target, instance string, id uint64, namespace string, expected hlc.NodeID, expectedCut [32]byte,
	budgets tarpstorage.Budgets, files receiptBackupFS, custodyFile string, volume *scratch.VolumeBudget,
) (err error) {
	stagePath, err := graphRestoreStagePath(target)
	if err != nil {
		return err
	}
	parent := filepath.Dir(stagePath)
	workspace, err := claimGraphRestoreWorkspace(stagePath)
	if err != nil {
		return err
	}
	defer workspace.done(stagePath)
	if err := workspace.reclaim(files); err != nil {
		return err
	}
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
	if err := os.Mkdir(stagePath, 0o700); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return abandonedGraphRestore(stagePath)
		}
		return err
	}
	stage := &graphBackupStage{path: stagePath}
	workspace.stage = stage
	var restoredIdentity fs.FileInfo
	var renamed bool
	defer func() {
		if renamed {
			selected, statErr := os.Lstat(target)
			if statErr != nil || !os.SameFile(restoredIdentity, selected) {
				err = errors.Join(err, fmt.Errorf("%w for restored target %q: %w", ErrPublicationUncertain, target,
					errors.Join(statErr, errors.New("published directory differs from the verified restore image"))))
				return
			}
			// The exact image moved to the target. Release the image charge
			// only if the original pinned shell is empty. Removing that
			// empty shell must preserve the native publication result.
			if emptyErr := stage.requireEmpty(stage.identity); emptyErr != nil {
				err = errors.Join(err, fmt.Errorf("%w %q: %w", ErrStagingCleanup, stage.path, emptyErr))
				return
			}
			if stage.checkName() == nil {
				_ = files.removeStage(stage.path)
			}
			_ = stage.close()
			workspace.stage = nil
			return
		}
		if cleanupErr := workspace.reclaim(files); cleanupErr != nil {
			err = errors.Join(err, cleanupErr)
		}
	}()
	if err := stage.pin(); err != nil {
		return err
	}
	image := filepath.Join(source, nativeImage)
	if volume != nil {
		// Published recovery points are immutable until select or refusal.
		// Cooperating retention may remove a point, which makes this
		// operation refuse. Tarp independently verifies the immutable
		// manifest and member lengths before and after its native copy.
		if err := reserveGraphRestoreImage(ctx, stage, image, volume); err != nil {
			return err
		}
	}
	// Make the single destination-scoped stage durable before copying.
	// The next process refuses to allocate a second stage for this target.
	if err := files.syncDir(parent); err != nil {
		return err
	}
	if err := stage.checkName(); err != nil {
		return err
	}
	restored := filepath.Join(stage.path, nativeImage)
	if err := graphstore.RestoreWithBudgets(ctx, image, restored, budgets); err != nil {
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
	if err := stage.checkName(); err != nil {
		return err
	}
	restoredIdentity, err = stage.root.Lstat(nativeImage)
	if err != nil {
		return err
	}
	if !restoredIdentity.IsDir() {
		return errGraphPointMembers
	}
	if renamed, err = renameReceiptBackupExclusive(restored, target); err != nil {
		return err
	}
	if err := files.syncPointDir(parent); err != nil {
		return fmt.Errorf("%w for restored target %q: sync parent directory: %w", ErrPublicationUncertain, target, err)
	}
	return nil
}

// A single predictable stage per destination also bounds abandoned state
// after a process dies. Only an in-process owner can retry cleanup directly.
func graphRestoreStagePath(target string) (string, error) {
	parent, err := filepath.Abs(filepath.Dir(filepath.Clean(target)))
	if err != nil {
		return "", err
	}
	parent, err = filepath.EvalSymlinks(parent)
	if err != nil {
		return "", err
	}
	name := sha256.Sum256([]byte(strings.ToLower(filepath.Base(filepath.Clean(target)))))
	return filepath.Join(parent, fmt.Sprintf(".graph-restore-%x", name)), nil
}

func checkAbandonedGraphRestore(target string) error {
	path, err := graphRestoreStagePath(target)
	if err == nil {
		_, err = os.Lstat(path)
		if err == nil {
			return abandonedGraphRestore(path)
		}
	}
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

func abandonedGraphRestore(path string) error {
	return fmt.Errorf("%w %q requires stopped operator cleanup before restore can retry", ErrStagingCleanup, path)
}

type graphRestoreWorkspace struct {
	busy  bool
	stage *graphBackupStage
}

var graphRestoreWorkspaces = struct {
	sync.Mutex
	byPath map[string]*graphRestoreWorkspace
}{byPath: make(map[string]*graphRestoreWorkspace)}

func claimGraphRestoreWorkspace(path string) (*graphRestoreWorkspace, error) {
	graphRestoreWorkspaces.Lock()
	defer graphRestoreWorkspaces.Unlock()
	workspace := graphRestoreWorkspaces.byPath[path]
	if workspace != nil && workspace.busy {
		return nil, fmt.Errorf("backup: restore stage is already owned: %w", fs.ErrExist)
	}
	if workspace == nil {
		workspace = &graphRestoreWorkspace{}
		graphRestoreWorkspaces.byPath[path] = workspace
	}
	workspace.busy = true
	return workspace, nil
}

func (w *graphRestoreWorkspace) done(path string) {
	graphRestoreWorkspaces.Lock()
	defer graphRestoreWorkspaces.Unlock()
	if w.stage == nil {
		delete(graphRestoreWorkspaces.byPath, path)
	}
	w.busy = false
}

func (w *graphRestoreWorkspace) reclaim(files receiptBackupFS) error {
	if w.stage == nil {
		return nil
	}
	if err := w.stage.reclaim(files.removeStage); err != nil {
		return err
	}
	if err := files.syncDir(filepath.Dir(w.stage.path)); err != nil {
		return fmt.Errorf("%w %q: %w", ErrStagingCleanup, w.stage.path, err)
	}
	err := w.stage.close()
	w.stage = nil
	return err
}

func reserveGraphRestoreImage(ctx context.Context, stage *graphBackupStage, source string, volume *scratch.VolumeBudget) (err error) {
	payload, files, err := graphRestoreImageBytes(ctx, source)
	if err != nil {
		return err
	}
	dir, err := stage.root.Open(".")
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := dir.Close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
	}()
	// The verified BACKUP envelope covers the restored empty LOCK. Charge
	// both directory entries in addition to the physical image's file set.
	// Native replay work still needs filesystem headroom.
	stage.lease, err = volume.Reserve(ctx, dir, payload, files+2)
	if err != nil {
		return fmt.Errorf("backup: reserve detached Graph restore image: %w", err)
	}
	return nil
}

func graphRestoreImageBytes(ctx context.Context, source string) (payload, files uint64, err error) {
	info, err := os.Lstat(source)
	if err != nil {
		return 0, 0, err
	}
	if !info.IsDir() {
		return 0, 0, errGraphPointMembers
	}
	dir, err := os.Open(source)
	if err != nil {
		return 0, 0, err
	}
	opened, err := dir.Stat()
	if err != nil || !os.SameFile(opened, info) {
		return 0, 0, errors.Join(err, errGraphPointMembers, dir.Close())
	}
	err = scanBackupDirectory(dir, receiptBackupDirectoryReadBatch, func(entry os.DirEntry) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		size, err := graphPointMemberBytes(entry)
		if err != nil {
			return err
		}
		if uint64(size) > math.MaxUint64-payload || files == math.MaxUint64-2 {
			return errors.New("backup: native restore image extent is too large")
		}
		payload += uint64(size)
		files++
		return nil
	})
	return payload, files, err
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
	rows, err := graphstorage.Rows()
	if err != nil {
		return err
	}
	for _, err := range rows.Recovery(view.Rows()).Vertices(ctx) {
		if err != nil {
			return fmt.Errorf("backup: validate restored Vertex rows: %w", err)
		}
	}
	return nil
}
