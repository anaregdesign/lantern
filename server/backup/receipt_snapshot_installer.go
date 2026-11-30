package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log/slog"

	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/replication"
)

// ReceiptSnapshotInstallTarget is the narrow runtime seam that atomically
// publishes one fully staged RECEIPT candidate. The installer transfers
// ownership of the capture to the target.
type ReceiptSnapshotInstallTarget interface {
	InstallOwnedReceiptBaseline(context.Context, dataruntime.ReceiptWholeStateCapture) error
}

// ReceiptSnapshotInstaller collects and validates a complete RECEIPT cut
// before publishing it through the certified durable runtime primitive.
type ReceiptSnapshotInstaller struct {
	collector *ReceiptSnapshotCollector
	target    ReceiptSnapshotInstallTarget
	logger    *slog.Logger
	gate      chan struct{}
}

func NewReceiptSnapshotInstaller(
	collector *ReceiptSnapshotCollector,
	target ReceiptSnapshotInstallTarget,
	logger *slog.Logger,
) (*ReceiptSnapshotInstaller, error) {
	if collector == nil || target == nil {
		return nil, errors.New("backup: receipt Snapshot installer requires a collector and target")
	}
	if logger == nil {
		logger = slog.Default()
	}
	gate := make(chan struct{}, 1)
	gate <- struct{}{}
	return &ReceiptSnapshotInstaller{
		collector: collector,
		target:    target,
		logger:    logger,
		gate:      gate,
	}, nil
}

func (*ReceiptSnapshotInstaller) RequiredFormat() pb.SnapshotFormat {
	return pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT
}

func (*ReceiptSnapshotInstaller) CompatibleFormat(format pb.SnapshotFormat) bool {
	return format == pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT
}

func (i *ReceiptSnapshotInstaller) SnapshotTransportLimits() replication.SnapshotTransportLimits {
	if i == nil || i.collector == nil {
		return replication.SnapshotTransportLimits{}
	}
	limits := i.collector.config.Limits
	return replication.SnapshotTransportLimits{
		MaxFrameBytes:  int(limits.MaxFrameBytes),
		MaxStreamBytes: limits.MaxTransportBytes,
	}
}

func (i *ReceiptSnapshotInstaller) Install(
	ctx context.Context,
	stream replication.SnapshotStream,
) (result replication.SnapshotInstallResult, installErr error) {
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if i == nil || i.collector == nil || i.target == nil || stream == nil {
		return result, errors.New("backup: receipt Snapshot installer is incomplete")
	}
	select {
	case <-ctx.Done():
		return result, ctx.Err()
	case <-i.gate:
	}
	defer func() {
		i.gate <- struct{}{}
	}()

	candidate, err := i.collector.Collect(ctx, stream)
	if err != nil {
		return result, fmt.Errorf("backup: collect RECEIPT Snapshot: %w", err)
	}
	committed := false
	var closeErr error
	defer func() {
		if candidate != nil {
			closeErr = candidate.Close()
		}
		if closeErr == nil {
			return
		}
		if committed {
			i.logger.Error(
				"receipt Snapshot committed but detached candidate cleanup failed",
				"error", closeErr,
			)
			return
		}
		installErr = errors.Join(installErr, fmt.Errorf("backup: discard receipt Snapshot candidate: %w", closeErr))
	}()

	capture, err := candidate.takeCapture(ctx)
	if err != nil {
		return result, fmt.Errorf("backup: decode validated RECEIPT candidate: %w", err)
	}
	// All retry inputs now belong to the verified capture. Release the spool
	// before the target starts allocating its hidden generation.
	header := candidate.Metadata().Header
	closeErr = candidate.Close()
	candidate = nil
	// The target owns the capture from handoff. Keep only the verified counts
	// while its detached graph is staged and published.
	footer := capture.Graph[len(capture.Graph)-1].GetFooter()
	counts := replication.SnapshotGraphCounts{
		Vertices:                   footer.GetVertexCount(),
		Edges:                      footer.GetEdgeCount(),
		VertexCausalBarriers:       footer.GetVertexCausalBarrierCount(),
		EdgeCausalBarriers:         footer.GetEdgeCausalBarrierCount(),
		VertexTombstones:           footer.GetVertexTombstoneCount(),
		EdgeTombstones:             footer.GetEdgeTombstoneCount(),
		EdgeContributionTombstones: footer.GetEdgeContributionTombstoneCount(),
	}
	if err := i.target.InstallOwnedReceiptBaseline(ctx, capture); err != nil {
		return result, fmt.Errorf("backup: install RECEIPT baseline: %w", err)
	}
	committed = true
	return replication.SnapshotInstallResult{Header: header, Graph: counts}, nil
}

func (c *ReceiptSnapshotCandidate) takeCapture(ctx context.Context) (dataruntime.ReceiptWholeStateCapture, error) {
	if c == nil {
		return dataruntime.ReceiptWholeStateCapture{}, errors.New("backup: receipt Snapshot candidate is nil")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.spool == nil {
		return dataruntime.ReceiptWholeStateCapture{}, errors.New("backup: receipt Snapshot candidate is closed")
	}
	if err := ctx.Err(); err != nil {
		return dataruntime.ReceiptWholeStateCapture{}, err
	}
	if len(c.capture.Graph) != 2 {
		return dataruntime.ReceiptWholeStateCapture{}, errors.New("backup: receipt Snapshot capture already taken")
	}
	if _, err := c.spool.Seek(0, io.SeekStart); err != nil {
		return dataruntime.ReceiptWholeStateCapture{}, fmt.Errorf("backup: rewind receipt Snapshot candidate: %w", err)
	}
	h := sha256.New()
	graph := make([]*pb.SnapshotResponse, 0, int(c.frameCount-c.bodyStart+1))
	graph = append(graph, c.capture.Graph[0])
	err := visitReceiptSnapshotSpool(ctx, io.TeeReader(c.spool, h), c.frameCount, c.metadata.SpoolBytes, c.limits, func(index uint64, raw []byte) error {
		if index < c.bodyStart || index == c.frameCount-1 {
			return nil
		}
		frame, err := decodeReceiptSnapshotSpoolFrame(raw)
		if err == nil {
			graph = append(graph, frame)
		}
		return err
	})
	if err != nil {
		return dataruntime.ReceiptWholeStateCapture{}, err
	}
	if !bytes.Equal(h.Sum(nil), c.metadata.SpoolSHA256[:]) {
		return dataruntime.ReceiptWholeStateCapture{}, errors.New("backup: receipt Snapshot candidate spool changed after validation")
	}
	if err := ctx.Err(); err != nil {
		return dataruntime.ReceiptWholeStateCapture{}, err
	}
	result := c.capture
	result.Graph = append(graph, c.capture.Graph[1])
	c.capture = dataruntime.ReceiptWholeStateCapture{}
	return result, nil
}
