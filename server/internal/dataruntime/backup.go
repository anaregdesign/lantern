package dataruntime

import (
	"context"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/anaregdesign/lantern/core/graph"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/dataruntime/internal/snapshotgraph"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/rpcwire"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Allow two overlapping exports while bounding the number of long-lived
// read cuts and their per-stream endpoint workspaces on each serving node.
const (
	maxActiveLogicalBackups = 2
	backupEndpointBudget    = 4 << 20
)

// BackupSnapshot streams the live subgraph induced by the requested prefix.
// The database generation and expiration time are pinned before sending.
func (s *Executor) BackupSnapshot(ctx context.Context, request *pb.BackupSnapshotRequest, stream Sender[pb.BackupSnapshotResponse]) error {
	if err := ctx.Err(); err != nil {
		return rpcwire.ContextError(err)
	}
	if db := s.runtime.GraphStore(); db != nil {
		return s.backupStoredGraph(ctx, db, storedBackupPrefix{text: request.GetVertexPrefix()}, stream)
	}
	var snap graphcache.GraphSnapshot[string, *pb.Vertex]
	if err := s.withPublicGraphReadRetry(ctx, func() error {
		var err error
		snap, err = s.cache.SnapshotGraphContext(ctx)
		if err != nil {
			return rpcwire.ContextError(err)
		}
		detachSnapshotVertices(snap.Vertices)
		return nil
	}); err != nil {
		return err
	}

	var keep map[string]bool
	if prefix := request.GetVertexPrefix(); prefix != "" {
		keep = make(map[string]bool, len(snap.Vertices))
		for _, v := range snap.Vertices {
			if strings.HasPrefix(v.Key, prefix) {
				keep[v.Key] = true
			}
		}
	}

	for _, v := range snap.Vertices {
		if err := ctx.Err(); err != nil {
			return rpcwire.ContextError(err)
		}
		if keep != nil && !keep[v.Key] {
			continue
		}
		vertex := snapshotgraph.VertexValue(v.Key, v.Value, v.Expiration)
		if err := stream.Send(&pb.BackupSnapshotResponse{
			Record: &pb.BackupSnapshotResponse_Vertex{Vertex: vertex},
		}); err != nil {
			return err
		}
	}

	for _, e := range snap.Edges {
		if err := ctx.Err(); err != nil {
			return rpcwire.ContextError(err)
		}
		if keep != nil && (!keep[e.Tail] || !keep[e.Head]) {
			continue
		}
		if err := stream.Send(&pb.BackupSnapshotResponse{
			Record: &pb.BackupSnapshotResponse_Edge{Edge: foldBackupEdge(e)},
		}); err != nil {
			return err
		}
	}
	return nil
}

type storedBackupPrefix struct {
	text    string
	logical bool
}

func (s *Executor) backupStoredGraph(ctx context.Context, db *graphstore.DB, requested storedBackupPrefix, stream Sender[pb.BackupSnapshotResponse]) error {
	prefixLimit := tarpstorage.GraphMaxRecordBytes
	if requested.logical {
		// Validate the logical request with its existing error precedence.
		if err := keyspace.LogicalPrefix(requested.text).Validate(); err != nil {
			return connect.NewError(connect.CodeInvalidArgument, err)
		}
		prefixLimit -= len(keyspace.DataPrefix)
	}
	work, err := s.runtime.acquireExportWork(ctx, logicalBackupWork)
	if err != nil {
		return err
	}
	// The public handler retains admitted work through its terminal write.
	// For direct callers, release it only after the pinned cut closes.
	if !s.runtime.transferBackupWork(ctx, work) {
		defer work.release()
	}
	prefix := requested.text
	impossiblePrefix := len(prefix) > prefixLimit
	if requested.logical && !impossiblePrefix {
		prefix = keyspace.DataPrefix + prefix
	}
	rows, err := diskRows()
	if err != nil {
		return graphReadError(err)
	}
	var cut *graphstore.ReadView
	var now time.Time
	defer func() {
		if cut != nil {
			_ = cut.Close()
		}
	}()
	if err := s.withCommittedViewNamed("backup", func() error {
		if err := ctx.Err(); err != nil {
			return rpcwire.ContextError(err)
		}
		var err error
		cut, err = db.Read()
		now = time.Now()
		return graphReadError(err)
	}); err != nil {
		return err
	}

	// A Tarp record cannot contain a key this long. Observe the same
	// publication cut before returning an empty stream, and avoid allocating
	// a namespaced prefix or range bounds for this valid empty request.
	if impossiblePrefix {
		return rpcwire.ContextError(ctx.Err())
	}

	// Retain only a bounded set of live endpoint identities. Nodes outside
	// the set are checked against the same pinned cut when the set fills.
	remaining := backupEndpointBudget
	live := make(map[string]struct{})
	scope := graphcache.AdmittedQueryView(ctx)
	for interval := range scope.Ranges(prefix, false, false) {
		for row, err := range rows.LiveVertexRange(ctx, cut.Rows(), interval.Lower, interval.Upper, nil, false, false, now) {
			if err != nil {
				return graphReadError(err)
			}

			if scope == nil && remaining > 0 {
				remaining -= len(row.Key) + 48
				if remaining > 0 {
					live[row.Key] = struct{}{}
				}
			}
			v := snapshotgraph.VertexValue(row.Key, row.Vertex.Value, row.Vertex.Expiration)
			if err := stream.Send(&pb.BackupSnapshotResponse{Record: &pb.BackupSnapshotResponse_Vertex{Vertex: v}}); err != nil {
				return err
			}
		}
	}
	hasEndpoint := func(key string) (bool, error) {
		if _, ok := live[key]; ok {
			return true, nil
		}
		if remaining > 0 {
			return false, nil
		}
		return rows.HasVertexAt(cut.Rows(), key, now)
	}
	edges := rows.OrderedFoldedEdges(ctx, cut.Rows(), prefix, now)
	if scope != nil {
		reader := graphRead{cut: cut, rows: rows, now: now, scope: scope}
		edges = reader.scopedEdges(ctx, prefix, prefix, "", "")
	}
	for e, err := range edges {
		if err != nil {
			return graphReadError(err)
		}
		if scope == nil {
			if !strings.HasPrefix(e.Key.Head, prefix) {
				continue
			}
			tail, err := hasEndpoint(e.Key.Tail)
			if err != nil {
				return graphReadError(err)
			}
			if !tail {
				continue
			}
			head, err := hasEndpoint(e.Key.Head)
			if err != nil {
				return graphReadError(err)
			}
			if !head {
				continue
			}
		}
		edge := &pb.Edge{Tail: e.Key.Tail, Head: e.Key.Head, Weight: e.Detail.Weight}
		if !e.Detail.Expiration.IsZero() {
			edge.Expiration = timestamppb.New(e.Detail.Expiration)
		}
		if err := stream.Send(&pb.BackupSnapshotResponse{Record: &pb.BackupSnapshotResponse_Edge{Edge: edge}}); err != nil {
			return err
		}
	}
	return rpcwire.ContextError(ctx.Err())
}

// foldBackupEdge folds one graph-only backup record at the snapshot's cut.
// A permanent source makes the folded edge's lifetime unbounded.
func foldBackupEdge(e graphcache.SnapshotEdge[string]) *pb.Edge {
	var summary graph.EdgeSummary
	for _, c := range e.Contributions {
		summary.AddSource(c.Weight, c.Expiration, !c.ContribID.IsZero())
	}
	edge := &pb.Edge{Tail: e.Tail, Head: e.Head, Weight: summary.Weight}
	if expiration := summary.Expiration(); !expiration.IsZero() {
		edge.Expiration = timestamppb.New(expiration)
	}
	return edge
}
