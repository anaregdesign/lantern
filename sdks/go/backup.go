// Package client: backup.go owns the SDK's whole-graph backup/restore
// surface (#685). Backup streams the LanternService BackupSnapshot RPC and
// serialises each frame to an io.Writer; Restore reads frames back and
// replays them through the batch Put RPCs. Two wire formats are supported:
// length-delimited protobuf (default, lossless) and newline-delimited JSON
// (human-readable). Restore reuses the existing PutVertices/PutEdges
// surface, so there is no dedicated restore RPC.
package client

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"

	"connectrpc.com/connect"

	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/sdks/go/internal/graphcodec"
)

// Format selects the on-disk encoding of a backup stream.
type Format int

const (
	// FormatProto is the default: a stream of length-delimited protobuf
	// BackupSnapshotResponse frames. Lossless and compact; not human
	// readable.
	FormatProto Format = Format(graphcodec.FormatProto)
	// FormatNDJSON is one JSON object per line, discriminated by a "kind"
	// field ("vertex" | "edge"). Human-readable and greppable; values
	// round-trip via MarshalVertexJSON / MarshalEdgeJSON (int64/uint64
	// magnitudes survive through json.Number).
	FormatNDJSON Format = Format(graphcodec.FormatNDJSON)
)

// defaultRestoreChunkSize is the batch size Restore sends per PutVertices /
// PutEdges call when WithRestoreChunkSize is not supplied.
const defaultRestoreChunkSize = 1000

// BackupStats / RestoreStats report how many vertices and edges were
// dumped or loaded.
type BackupStats struct {
	Vertices int
	Edges    int
}

type RestoreStats struct {
	Vertices int
	Edges    int
}

type backupConfig struct {
	format Format
	prefix string
}

// BackupOption customises Backup.
type BackupOption func(*backupConfig)

// WithBackupFormat selects the output format (default FormatProto).
func WithBackupFormat(f Format) BackupOption { return func(c *backupConfig) { c.format = f } }

// WithBackupPrefix restricts the backup to the induced subgraph over
// vertices whose key has this prefix (empty = the whole graph).
func WithBackupPrefix(p string) BackupOption { return func(c *backupConfig) { c.prefix = p } }

type restoreConfig struct {
	format    Format
	chunkSize int
}

// RestoreOption customises Restore.
type RestoreOption func(*restoreConfig)

// WithRestoreFormat selects the input format (default FormatProto). It must
// match the format the dump was written with.
func WithRestoreFormat(f Format) RestoreOption { return func(c *restoreConfig) { c.format = f } }

// WithRestoreChunkSize sets the batch size for the PutVertices / PutEdges
// calls Restore issues (non-positive values are ignored).
func WithRestoreChunkSize(n int) RestoreOption {
	return func(c *restoreConfig) {
		if n > 0 {
			c.chunkSize = n
		}
	}
}

// Backup streams a whole-graph, point-in-time dump to w. The server
// materialises the graph once via SnapshotGraph, so vertices and edges
// share one instant. Backup has no replication gate — it works against a
// single node. The returned stats count the vertices and edges written.
func (l *Lantern) Backup(ctx context.Context, w io.Writer, opts ...BackupOption) (BackupStats, error) {
	cfg := backupConfig{format: FormatProto}
	for _, o := range opts {
		o(&cfg)
	}

	stream, err := l.client.BackupSnapshot(ctx, connect.NewRequest(&pb.BackupSnapshotRequest{VertexPrefix: cfg.prefix}))
	if err != nil {
		return BackupStats{}, wrapConnectErr(err)
	}
	defer func() { _ = stream.Close() }()

	bw := bufio.NewWriter(w)
	var stats BackupStats
	for stream.Receive() {
		rec := stream.Msg()
		if err := graphcodec.WriteSnapshotRecord(bw, graphcodec.Format(cfg.format), rec); err != nil {
			return stats, err
		}
		switch rec.GetRecord().(type) {
		case *pb.BackupSnapshotResponse_Vertex:
			stats.Vertices++
		case *pb.BackupSnapshotResponse_Edge:
			stats.Edges++
		}
	}
	if err := stream.Err(); err != nil && !errors.Is(err, io.EOF) {
		return stats, wrapConnectErr(err)
	}
	if err := bw.Flush(); err != nil {
		return stats, err
	}
	return stats, nil
}

// Restore reads a dump from r and replays it into the graph: vertices via
// PutVertices and edges via PutEdges (Put is idempotent, so re-running a
// restore is a no-op on unchanged data). Records are decoded verbatim into
// *Vertex / *Edge and put as-is, so value types and absolute expirations
// round-trip exactly. There is no rollback on a mid-restore failure
// (Lantern has no transactions). The returned stats count what was loaded.
func (l *Lantern) Restore(ctx context.Context, r io.Reader, opts ...RestoreOption) (result RestoreStats, failure error) {
	cfg := restoreConfig{format: FormatProto, chunkSize: defaultRestoreChunkSize}
	for _, o := range opts {
		o(&cfg)
	}

	dec := graphcodec.NewSnapshotDecoder(r, graphcodec.Format(cfg.format))
	var stats RestoreStats
	undisclosed := false
	defer func() {
		if undisclosed {
			result = RestoreStats{}
		}
	}()
	vbatch := make([]*pb.Vertex, 0, cfg.chunkSize)
	ebatch := make([]*pb.Edge, 0, cfg.chunkSize)

	flushVertices := func() error {
		if len(vbatch) == 0 {
			return nil
		}
		resp, err := l.client.PutVertices(ctx, connect.NewRequest(&pb.PutVerticesRequest{Vertices: vbatch}))
		if err != nil {
			return wrapConnectErr(err)
		}
		if err := mutationAcceptanceFromProto(resp.Msg); err != nil {
			if _, accepted := err.(*MutationAcceptance); !accepted {
				return err
			}
			undisclosed = true
			vbatch = vbatch[:0]
			return nil
		}
		applied, err := appliedPutOutcomeCount(resp.Msg.GetOutcomes(), len(vbatch))
		if err != nil {
			return err
		}
		stats.Vertices += applied
		vbatch = vbatch[:0]
		return nil
	}
	flushEdges := func() error {
		if len(ebatch) == 0 {
			return nil
		}
		resp, err := l.client.PutEdges(ctx, connect.NewRequest(&pb.PutEdgesRequest{Edges: ebatch}))
		if err != nil {
			return wrapConnectErr(err)
		}
		if err := mutationAcceptanceFromProto(resp.Msg); err != nil {
			if _, accepted := err.(*MutationAcceptance); !accepted {
				return err
			}
			undisclosed = true
			ebatch = ebatch[:0]
			return nil
		}
		applied, err := appliedPutOutcomeCount(resp.Msg.GetOutcomes(), len(ebatch))
		if err != nil {
			return err
		}
		stats.Edges += applied
		ebatch = ebatch[:0]
		return nil
	}

	for {
		rec, err := dec.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return stats, err
		}
		switch x := rec.GetRecord().(type) {
		case *pb.BackupSnapshotResponse_Vertex:
			vbatch = append(vbatch, x.Vertex)
			if len(vbatch) >= cfg.chunkSize {
				if err := flushVertices(); err != nil {
					return stats, err
				}
			}
		case *pb.BackupSnapshotResponse_Edge:
			ebatch = append(ebatch, x.Edge)
			if len(ebatch) >= cfg.chunkSize {
				if err := flushEdges(); err != nil {
					return stats, err
				}
			}
		}
	}
	// Vertices before edges: PutEdges auto-creates endpoints, but flushing
	// real vertex values first keeps endpoint values authoritative.
	if err := flushVertices(); err != nil {
		return stats, err
	}
	if err := flushEdges(); err != nil {
		return stats, err
	}
	if undisclosed {
		return RestoreStats{}, &MutationAcceptance{}
	}
	return stats, nil
}

func appliedPutOutcomeCount(outcomes []pb.PutOutcome, want int) (int, error) {
	if len(outcomes) != want {
		return 0, fmt.Errorf("lantern: server returned %d Put outcomes for %d restore records", len(outcomes), want)
	}
	applied := 0
	for _, wire := range outcomes {
		outcome, err := putOutcomeFromProto(wire)
		if err != nil {
			return 0, err
		}
		if outcome == PutOutcomeAppliedAndLive {
			applied++
		}
	}
	return applied, nil
}
