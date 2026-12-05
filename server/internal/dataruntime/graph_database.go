package dataruntime

import (
	"context"
	"errors"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/tarp"
)

// RestoreGraphStorage validates startup's private graph and returns its row
// writer. Runtime certification completes expiry before serving either.
func RestoreGraphStorage(ctx context.Context, graph *graphcache.GraphCache[string, *pb.Vertex], db *graphstore.DB) (TarpGraphStager, error) {
	return restoreGraphStorage(ctx, graph, db, graph.RestoreStorageForServing)
}

// RestoreGraphOnlyStorage keeps isolated Vertex primaries in
// Tarp for the production GraphOnly runtime with storage-backed queries.
func RestoreGraphOnlyStorage(ctx context.Context, graph *graphcache.GraphCache[string, *pb.Vertex], db *graphstore.DB) (TarpGraphStager, error) {
	return restoreGraphStorage(ctx, graph, db, graph.RestoreGraphOnlyStorageForServing)
}

// RestoreNamespacedGraphOnlyStorage uses the certified sparse projection for
// a node-owned GraphOnly store with namespaced durable Graph reads and writes.
func RestoreNamespacedGraphOnlyStorage(ctx context.Context, graph *graphcache.GraphCache[string, *pb.Vertex], db *graphstore.DB) (TarpGraphStager, error) {
	return restoreGraphStorageCut(ctx, graph, db, graph.RestoreGraphOnlyStorageWithConnectedOmission, true)
}

// RestoreReceiptStorage serves isolated Vertices from checked durable headers
// and retains cold descriptors for Edge endpoints.
func RestoreReceiptStorage(ctx context.Context, graph *graphcache.GraphCache[string, *pb.Vertex], db *graphstore.DB) (TarpGraphStager, error) {
	return restoreGraphStorage(ctx, graph, db, graph.RestoreReceiptStorageForServing)
}

// RestoreNamespacedReceiptStorage verifies the durable topology and canonical
// Vertex headers before the native Receipt runtime can publish its cut.
func RestoreNamespacedReceiptStorage(ctx context.Context, graph *graphcache.GraphCache[string, *pb.Vertex], db *graphstore.DB) (TarpGraphStager, error) {
	return restoreGraphStorageCut(ctx, graph, db, graph.RestoreReceiptStorageWithConnectedOmission, true)
}

func restoreGraphStorage(
	ctx context.Context, graph *graphcache.GraphCache[string, *pb.Vertex], db *graphstore.DB,
	restore func(context.Context, *graphstore.Rows[string, *pb.Vertex], *graphstore.ReadView) error,
) (TarpGraphStager, error) {
	return restoreGraphStorageCut(ctx, graph, db, restore, false)
}

func restoreGraphStorageCut(
	ctx context.Context, graph *graphcache.GraphCache[string, *pb.Vertex], db *graphstore.DB,
	restore func(context.Context, *graphstore.Rows[string, *pb.Vertex], *graphstore.ReadView) error, prepareTopology bool,
) (TarpGraphStager, error) {
	rows, err := diskRows()
	if err != nil {
		return nil, err
	}
	if err := rows.BuildSourceOrder(ctx, db); err != nil {
		return nil, err
	}
	// Revision zero must remain empty until native application initialization.
	// An existing cut can certify its derived rows before private recovery.
	if db.CommittedRevision() != 0 {
		if err := db.EnsureTombstoneDeadlines(ctx); err != nil {
			return nil, err
		}
		if prepareTopology {
			// Namespaced recovery verifies these derived rows on its
			// first pin to omit the settled Edge and Vertex descriptors.
			if err := rows.EnsureIncomingEdgeIndex(ctx, db); err != nil {
				return nil, err
			}
			if err := db.EnsureTopologyStats(ctx); err != nil {
				return nil, err
			}
		}
	}
	view, err := db.Read()
	if err != nil {
		return nil, err
	}
	if err := graph.EnableDurableContributionTombstoneRecovery(); err != nil {
		return nil, errors.Join(err, view.Close())
	}
	err = restore(ctx, rows, view)
	if err = errors.Join(err, view.Close()); err != nil {
		return nil, err
	}
	stage := func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer, keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex]) error {
		if writer == nil {
			writer = graph
		}
		return writer.StoreRows(ctx, rows, snap, batch, gen, keys)
	}
	return stage, nil
}

// OpenReceiptDatabase opens a receipt-enabled runtime for an embedded Server.
// Fresh mode initializes the application records, while restart requires the
// existing node, namespace and immutable receipt policy to match.
func OpenReceiptDatabase(ctx context.Context, cfg ReceiptDatabaseConfig, fresh bool) (*ServingRuntime, error) {
	if err := validateReceiptDatabaseConfig(cfg); err != nil {
		return nil, err
	}
	open := graphstore.OpenExisting
	if fresh {
		open = graphstore.Open
	}
	db, err := open(ctx, cfg.Path, cfg.NodeID)
	if err != nil {
		return nil, err
	}
	graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](cfg.DefaultTTL)
	if err := durableRuntimeGraphPolicy(cfg)(graph); err != nil {
		return nil, errors.Join(err, db.Close())
	}
	stage, err := RestoreGraphStorage(ctx, graph, db)
	if err != nil {
		return nil, errors.Join(err, db.Close())
	}
	rt, err := NewTarpReceiptServingRuntime(ctx, graph, db, stage, cfg, fresh)
	if err != nil {
		return nil, errors.Join(err, db.Close())
	}
	rt.StartStorageMaintenance()
	return rt, nil
}

// OpenGraphDatabase binds an embedded graph-only Server to its durable graph
// and origin history. The caller supplies an empty graph with its query policy.
func OpenGraphDatabase(ctx context.Context, dir string, node hlc.NodeID, graph *graphcache.GraphCache[string, *pb.Vertex], log mutationlog.Options, namespace string) (*ServingRuntime, error) {
	if err := ensureRuntimeEdgeHistory(graph, namespace); err != nil {
		return nil, err
	}
	db, err := graphstore.Open(ctx, dir, node)
	if err != nil {
		return nil, err
	}
	stage, err := RestoreGraphStorage(ctx, graph, db)
	if err != nil {
		return nil, errors.Join(err, db.Close())
	}
	rt, err := NewTarpGraphServingRuntime(ctx, graph, db, log, stage, namespace)
	if err != nil {
		return nil, errors.Join(err, db.Close())
	}
	rt.StartStorageMaintenance()
	return rt, nil
}
