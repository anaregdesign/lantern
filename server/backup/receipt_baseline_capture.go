package backup

import (
	"context"
	"io"
	"time"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"google.golang.org/protobuf/proto"
)

// StageReceiptBaselineCapture validates a captured cut against the canonical
// identity bounds. It owns private frames handed off by the sealed native
// Snapshot collector and detaches borrowed frames.
func (ReceiptBaselineCodec) StageReceiptBaselineCapture(
	ctx context.Context,
	capture dataruntime.ReceiptWholeStateCapture,
	ownership dataruntime.ReceiptBaselineGraphOwnership,
	expected mutationreceipt.Config,
	defaultTTL time.Duration,
	configureGraph func(*graphcache.GraphCache[string, *pb.Vertex]) error,
) (*dataruntime.ReceiptBaselineCandidate, []*pb.SnapshotResponse, error) {
	if capture.GraphSource != nil && ownership != dataruntime.OwnedGraphFrames {
		return nil, nil, wholeStateArchiveError("sealed graph requires owned native installation")
	}
	if capture.RetiredSpool != nil {
		return nil, nil, errReceiptCombinedBaseline
	}
	archive, retired, err := validateReceiptBaselineCapture(ctx, capture)
	if err != nil {
		return nil, nil, err
	}
	if _, err := writeRetiredCatalogArchiveSource(ctx, io.Discard, capture.Policy, retired, retiredArchiveRows(capture)); err != nil {
		return nil, nil, err
	}
	// A native candidate borrows the collector's sealed receipt sections.
	// A detached Graph keeps independent evidence for the candidate.
	if archive.graphSource == nil {
		retired = retired.Clone()
	}
	frames := archive.Graph
	if archive.graphSource == nil {
		frames, err = prepareReceiptBaselineGraph(ctx, archive, ownership)
		if err != nil {
			return nil, nil, err
		}
	}
	archive.Graph = frames
	archive.Policy.ClockHighWater = archive.Receipts.ClockHighWater()
	stage, err := stageCapturedReceiptWholeState(ctx, archive, expected, defaultTTL, configureGraph)
	if err != nil {
		return nil, nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	candidate := receiptBaselineCandidate(archive, stage, retired)
	candidate.ActiveSource = capture.ActiveSource
	candidate.RetiredSource = capture.RetiredSource
	return candidate, frames, nil
}

func prepareReceiptBaselineGraph(ctx context.Context, archive wholeStateArchive, ownership dataruntime.ReceiptBaselineGraphOwnership) ([]*pb.SnapshotResponse, error) {
	frames := archive.Graph
	var detach func([]byte) error
	if ownership == dataruntime.BorrowedGraphFrames {
		frames = make([]*pb.SnapshotResponse, 0, len(archive.Graph))
		detach = func(payload []byte) error {
			frame := new(pb.SnapshotResponse)
			if err := proto.Unmarshal(payload, frame); err != nil || frame.GetEntry() == nil {
				return wholeStateArchiveError("invalid graph frame")
			}
			frames = append(frames, frame)
			return nil
		}
	}
	size, err := measureWholeStateArchiveRecords(ctx, archive, detach)
	if err != nil {
		return nil, err
	}
	if _, err := checkedArchiveRecordSize(size, wholeStateArchiveFooterSize); err != nil {
		return nil, err
	}
	return frames, nil
}
