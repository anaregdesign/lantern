package provider

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	"github.com/anaregdesign/lantern/core/storage/scratch"
	"github.com/anaregdesign/lantern/server/backup"
	"github.com/anaregdesign/lantern/server/internal/authorcustody"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
)

func newTarpServingRuntime(ctx context.Context, receipt ReceiptConfig, cacheConfig CacheConfig, search SearchConfig, replication ReplicationConfig, logOptions mutationlog.Options, backups backup.Config) (*dataruntime.ServingRuntime, error) {
	if err := validateDataAuthorProfile(replication, receipt.Mode, cacheConfig.authorCustodyFile); err != nil {
		return nil, err
	}
	if cacheConfig.DataDir == "" {
		return nil, errors.New("LANTERN_DATA_DIR must identify a node-owned directory")
	}
	if cacheConfig.MixedRowRunScratchBytes < 0 {
		return nil, errors.New("graph mixed-mutation scratch byte budget must be zero or positive")
	}
	dir, err := filepath.Abs(cacheConfig.DataDir)
	if err != nil {
		return nil, err
	}
	var expected hlc.NodeID
	if replication.nodeIDExplicit {
		expected = replication.NodeID
	}
	volumeBudget := cacheConfig.StorageVolumeBudget
	if volumeBudget == nil && cacheConfig.StorageVolumeBudgetBytes != 0 {
		volumeBudget = scratch.NewVolumeBudget(cacheConfig.StorageVolumeBudgetBytes)
	}
	open := graphstore.OpenWithBudgets
	if replication.nativePeerPlane {
		if err := authorcustody.CheckLocation(cacheConfig.authorCustodyFile, dir, dir+".search", backups.Dir); err != nil {
			return nil, err
		}
		open = graphstore.OpenExistingWithBudgets
	}
	switch receipt.Mode {
	case ReceiptModeFresh:
		if backups.RestoreRequired {
			return nil, errors.New("receipt fresh mode cannot satisfy required restore")
		}
	case ReceiptModeRestart:
		// A self-consistent old backup cannot prove that the same receipt
		// epoch acknowledged no later writes. Operators restore a witnessed
		// final cut explicitly before restarting a missing node.
		open = graphstore.OpenExistingWithBudgets
	case ReceiptModeGraphOnly:
		if !replication.nativePeerPlane {
			if err := backup.RestoreGraphStoreOnStartupWithBudgets(ctx, dir, expected, backups, cacheConfig.TarpBudgets, volumeBudget); err != nil {
				return nil, err
			}
			if backups.RestoreRequired {
				open = graphstore.OpenExistingWithBudgets
			}
		}
	}
	db, err := open(ctx, dir, expected, cacheConfig.TarpBudgets)
	if err != nil {
		if replication.nativePeerPlane && errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("native peer startup requires a D4-enrolled graph at %q (use data-author init for new custody or restore-graph-store with its independently witnessed final cut): %w", dir, err)
		}
		if replication.nativePeerPlane {
			return nil, fmt.Errorf("open D4-enrolled Graph at %q: %w", dir, err)
		}
		return nil, err
	}
	if volumeBudget != nil {
		if err := db.SetVolumeBudget(volumeBudget); err != nil {
			return nil, errors.Join(err, db.Close())
		}
	}
	author, err := openDataAuthor(ctx, db, cacheConfig, receipt)
	if err != nil {
		return nil, errors.Join(err, db.Close())
	}
	closeUnowned := func(cause error) error {
		cause = errors.Join(cause, db.Close())
		if author != nil {
			cause = errors.Join(cause, author.Owner.Close())
		}
		return cause
	}
	cacheSearch := search
	cacheSearch.Enabled = false
	rt, err := restoreTarpRuntime(ctx, db, receipt, cacheConfig, cacheSearch, logOptions, author)
	if err != nil {
		return nil, closeUnowned(err)
	}
	rt.ConfigureVertexDecodeCache(cacheConfig.VertexDecodeCacheBytes)
	if cacheConfig.namespaceFormat != "" {
		rt.RequireManagedGraphProjection()
	}
	if search.Enabled {
		project := vertexSearchDocument
		if cacheConfig.namespaceFormat != "" {
			project = namespacedVertexSearchDocument
		}
		if err := rt.StartDiskSearchWithBudgets(ctx, dir+".search", search.Positions, search.AnalysisLimits, project, search.TarpBudgets); err != nil {
			return nil, errors.Join(fmt.Errorf("open Tarp Search: %w", err), rt.Close())
		}
	} else if err := rt.ClearDiskSearchSelection(ctx); err != nil {
		return nil, errors.Join(fmt.Errorf("clear Tarp Search selection: %w", err), rt.Close())
	}
	rt.StartStorageMaintenance()
	return rt, nil
}

func restoreTarpRuntime(ctx context.Context, db *graphstore.DB, receipt ReceiptConfig, cacheConfig CacheConfig, search SearchConfig, logOptions mutationlog.Options, author *dataruntime.AuthorCustodyRuntime) (*dataruntime.ServingRuntime, error) {
	graph := NewGraphCache(cacheConfig, search)
	if receipt.Mode == ReceiptModeGraphOnly {
		restore := dataruntime.RestoreGraphOnlyStorage
		if cacheConfig.namespaceFormat != "" {
			restore = dataruntime.RestoreNamespacedGraphOnlyStorage
		}
		stage, err := restore(ctx, graph, db)
		if err != nil {
			return nil, err
		}
		return dataruntime.NewTarpGraphServingRuntimeWithAuthor(ctx, graph, db, logOptions, stage, cacheConfig.namespaceFormat, author)
	}
	restore := dataruntime.RestoreReceiptStorage
	if cacheConfig.namespaceFormat != "" {
		restore = dataruntime.RestoreNamespacedReceiptStorage
	}
	stage, err := restore(ctx, graph, db)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	config := dataruntime.ReceiptDatabaseConfig{
		NamespaceFormat: cacheConfig.namespaceFormat,
		Receipt:         receipt.receiptConfig(now),
		Log:             logOptions,
		DefaultTTL:      cacheConfig.TTL,
		ConfigureGraph:  receiptGraphConfigurator(cacheConfig, search),
		NodeID:          db.NodeID(),
		Now:             now,
		BaselineCodec:   backup.ReceiptBaselineCodec{},
		AuthorCustody:   author,

		MixedRowRunScratchBytes: uint64(cacheConfig.MixedRowRunScratchBytes),
	}
	return dataruntime.NewTarpReceiptServingRuntime(ctx, graph, db, stage, config, receipt.Mode == ReceiptModeFresh)
}
