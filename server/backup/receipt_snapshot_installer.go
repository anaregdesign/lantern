package backup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"log/slog"
	"math"

	"github.com/anaregdesign/lantern/core/graphstore"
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
		MaxFrameBytes:        int(limits.MaxFrameBytes),
		MaxStreamBytes:       limits.MaxTransportBytes,
		ReceiptOriginSection: true,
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

	// Native receipt installs validate application-time effects and the
	// Search projection on the hidden generation, without an earlier RAM
	// GraphCache replay. The collector still proves the complete wire cut.
	candidate, err := i.collector.collect(ctx, stream, true)
	if err != nil {
		return result, fmt.Errorf("backup: collect RECEIPT Snapshot: %w", err)
	}
	committed := false
	defer func() {
		closeErr := candidate.Close()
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

	capture, err := candidate.takeGraphSource(ctx)
	if err != nil {
		return result, fmt.Errorf("backup: take validated RECEIPT candidate: %w", err)
	}
	// The target borrows the verified receipt sections until the install
	// returns. The candidate keeps the spool open.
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
	return replication.SnapshotInstallResult{Header: candidate.Metadata().Header, Graph: counts}, nil
}

func (c *ReceiptSnapshotCandidate) takeGraphSource(ctx context.Context) (dataruntime.ReceiptWholeStateCapture, error) {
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
	result := c.capture
	result.GraphSource = c.sealed
	c.capture = dataruntime.ReceiptWholeStateCapture{}
	return result, nil
}

// Every pass reads an independent window over the same privately held file,
// so the body and ordered floor cursors can advance together.
type sealedReceiptGraph struct {
	spool           io.ReaderAt
	bodyStart       uint64
	limits          ReceiptSnapshotCollectorLimits
	full            receiptSpoolSection
	receipts        receiptSpoolSection
	floors          map[graphstore.FloorKind]receiptSpoolSection
	retainsDangling bool
	hasSourceParts  bool
	vertices        *receiptVertexIndex
}

func (g *sealedReceiptGraph) BodyCount() int { return int(g.full.frames - g.bodyStart - 1) }

func (g *sealedReceiptGraph) RetainsDanglingEdgeHistory() bool { return g.retainsDangling }

func (g *sealedReceiptGraph) ContainsVertex(ctx context.Context, key string) (bool, error) {
	if err := replication.CheckSnapshotAdmission(ctx); err != nil {
		return false, err
	}
	return g.vertices.contains(ctx, key)
}

func (g *sealedReceiptGraph) Body(ctx context.Context) iter.Seq2[*pb.SnapshotResponse, error] {
	return decodeSealedReceiptRecords(g.BodyRecords(ctx))
}

func (g *sealedReceiptGraph) BodyRecords(ctx context.Context) iter.Seq2[[]byte, error] {
	return g.records(ctx, g.full, math.MaxInt64, g.bodyStart, g.full.frames-1)
}

func (g *sealedReceiptGraph) Floors(ctx context.Context, kind graphstore.FloorKind) iter.Seq2[*pb.SnapshotResponse, error] {
	section, exists := g.floors[kind]
	if !exists {
		return func(func(*pb.SnapshotResponse, error) bool) {}
	}
	return decodeSealedReceiptRecords(g.records(ctx, section, int64(section.size), 0, section.frames))
}

func (g *sealedReceiptGraph) receiptRows(ctx context.Context) iter.Seq2[*pb.SnapshotResponse, error] {
	// The independent window is hashed from the same canonical bytes as
	// the complete spool, which the Graph validation also verifies.
	return decodeSealedReceiptRecords(g.records(ctx, g.receipts, int64(g.receipts.size), 0, g.receipts.frames))
}

var errStopReceiptGraphIteration = errors.New("stop receipt Graph iteration")

func (g *sealedReceiptGraph) records(ctx context.Context, section receiptSpoolSection, readerSize int64, start, end uint64) iter.Seq2[[]byte, error] {
	return func(yield func([]byte, error) bool) {
		if err := replication.CheckSnapshotAdmission(ctx); err != nil {
			yield(nil, err)
			return
		}
		reader := io.NewSectionReader(g.spool, int64(section.offset), readerSize)
		err := visitVerifiedReceiptSnapshotSpool(ctx, reader, section.frames, section.size, section.digest, g.limits, func(i uint64, raw []byte) error {
			if i < start || i >= end {
				return nil
			}
			if !yield(raw, nil) {
				return errStopReceiptGraphIteration
			}
			return nil
		})
		if errors.Is(err, errStopReceiptGraphIteration) {
			return
		}
		if err == nil {
			err = replication.CheckSnapshotAdmission(ctx)
		}
		if err != nil {
			yield(nil, err)
		}
	}
}

func decodeSealedReceiptRecords(records iter.Seq2[[]byte, error]) iter.Seq2[*pb.SnapshotResponse, error] {
	return func(yield func(*pb.SnapshotResponse, error) bool) {
		for raw, err := range records {
			var frame *pb.SnapshotResponse
			if err == nil {
				frame, err = decodeReceiptSnapshotSpoolFrame(raw)
			}
			if !yield(frame, err) || err != nil {
				return
			}
		}
	}
}
