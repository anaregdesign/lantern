package backup

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	"github.com/anaregdesign/lantern/server/internal/authorcustody"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
)

// InitializeGraphStore publishes an empty Graph store with a new random
// Origin. It accepts no existing NodeID and never opens the target for writing.
func InitializeGraphStore(ctx context.Context, target string, budgets tarpstorage.Budgets) (hlc.NodeID, error) {
	return initializeGraphStore(ctx, target, budgets, "", authorcustody.Identity{}, nil)
}

// InitializeAuthorGraphStore creates a new Origin, marks its Graph before
// exposing that identity, and pins an Unenrolled checkpoint independently.
func InitializeAuthorGraphStore(ctx context.Context, target string, budgets tarpstorage.Budgets, path string, identity authorcustody.Identity, receipt *mutationreceipt.Config) (hlc.NodeID, error) {
	if identity.Origin != (hlc.NodeID{}) {
		return hlc.NodeID{}, authorcustody.ErrInvalid
	}
	if err := authorcustody.CheckLocation(path, target, target+".search"); err != nil {
		return hlc.NodeID{}, err
	}
	return initializeGraphStore(ctx, target, budgets, path, identity, receipt)
}

func initializeGraphStore(ctx context.Context, target string, budgets tarpstorage.Budgets, path string, identity authorcustody.Identity, receipt *mutationreceipt.Config) (_ hlc.NodeID, err error) {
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
	if path != "" {
		identity.Origin = node
		if err := dataruntime.EnrollAuthorCustody(ctx, db, identity); err != nil {
			return hlc.NodeID{}, errors.Join(err, db.Close())
		}
		var startup time.Time
		if receipt != nil {
			startup = receipt.ClockHighWater
		}
		if err := dataruntime.InitializeAuthorCustodyCut(ctx, db, keyspace.Version, receipt, startup); err != nil {
			return hlc.NodeID{}, errors.Join(err, db.Close())
		}
		custody, custodyErr := authorcustody.CreateUnenrolled(path, identity)
		if custodyErr != nil {
			return hlc.NodeID{}, errors.Join(custodyErr, db.Close())
		}
		defer func() { err = errors.Join(err, custody.Close()) }()
	}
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
