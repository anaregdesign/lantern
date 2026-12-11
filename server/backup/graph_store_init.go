package backup

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
)

// InitializeGraphStore publishes an empty Graph store with a new random
// Origin. It accepts no existing NodeID and never opens the target for writing.
func InitializeGraphStore(ctx context.Context, target string, budgets tarpstorage.Budgets) (_ hlc.NodeID, err error) {
	if _, err := os.Lstat(target); err == nil {
		return hlc.NodeID{}, fmt.Errorf("backup: %s: %w", target, fs.ErrExist)
	} else if !os.IsNotExist(err) {
		return hlc.NodeID{}, err
	}
	parent := filepath.Dir(filepath.Clean(target))
	stage, err := os.MkdirTemp(parent, ".graph-init-")
	if err != nil {
		return hlc.NodeID{}, err
	}
	files := newReceiptBackupFS()
	var renamed bool
	defer func() {
		if renamed {
			// The selected store now has a separate owner. This shell is empty.
			_ = files.removeStage(stage)
		} else {
			err = files.cleanupGraphStage(stage, err)
		}
	}()
	fresh := filepath.Join(stage, nativeImage)
	db, err := graphstore.OpenWithBudgets(ctx, fresh, hlc.NodeID{}, budgets)
	if err != nil {
		return hlc.NodeID{}, err
	}
	node := db.NodeID()
	if err := db.Close(); err != nil {
		return hlc.NodeID{}, err
	}
	if err := ctx.Err(); err != nil {
		return hlc.NodeID{}, err
	}
	if renamed, err = renameReceiptBackupExclusive(fresh, target); err != nil {
		return hlc.NodeID{}, err
	}
	if err := files.syncPointDir(parent); err != nil {
		return hlc.NodeID{}, fmt.Errorf("%w for initialized target %q: sync parent directory: %w", ErrPublicationUncertain, target, err)
	}
	return node, nil
}
