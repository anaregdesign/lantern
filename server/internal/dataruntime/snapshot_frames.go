package dataruntime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"iter"
	"math"
	"sort"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/dataruntime/internal/receiptsnapshot"
	"github.com/anaregdesign/lantern/server/internal/prototime"
	"github.com/anaregdesign/lantern/server/internal/snapshotorigin"
)

// PrepareReceiptSnapshotFrames converts one detached publication cut into a
// complete RECEIPT stream. It validates and owns the full frame sequence
// before the caller sends the header, so malformed source data cannot expose a
// success-shaped partial image.
func PrepareReceiptSnapshotFrames(capture ReceiptWholeStateCapture, requested mutationreceipt.Config) ([]*pb.SnapshotResponse, error) {
	if capture.ActiveSource != nil || capture.RetiredSource != nil || capture.RetiredSpool != nil || capture.OriginSource != nil {
		return nil, fmt.Errorf("receipt Snapshot frames require detached receipt evidence")
	}
	if err := validateReceiptSnapshotCapture(capture, requested); err != nil {
		return nil, err
	}
	retiredConfig, _, err := retiredCatalogConfig(
		capture.Policy,
		capture.Receipts.ClockHighWaterMillis,
	)
	if err != nil {
		return nil, fmt.Errorf("receipt Snapshot has invalid retired catalog policy: %w", err)
	}

	rows := orderedReceiptSnapshotRows(capture)
	frameCapacity, err := receiptSnapshotFrameCapacity(len(capture.Graph), len(rows))
	if err != nil {
		return nil, err
	}
	frames := make([]*pb.SnapshotResponse, 0, frameCapacity)
	frames = append(frames, receiptSnapshotHeaderFrame(capture))
	for _, receipt := range rows {
		row, err := receiptSnapshotRow(receipt)
		if err != nil {
			return nil, err
		}
		frames = append(frames, &pb.SnapshotResponse{
			Entry: &pb.SnapshotResponse_Receipt{Receipt: row},
		})
	}
	graphBody := make([]*pb.SnapshotResponse, 0, len(capture.Graph)-2)
	for _, frame := range capture.Graph[1 : len(capture.Graph)-1] {
		owned := proto.Clone(frame).(*pb.SnapshotResponse)
		if edge := owned.GetEdge(); edge != nil {
			sort.Slice(edge.Contributions, func(i, j int) bool {
				return bytes.Compare(
					edge.Contributions[i].GetContribId(),
					edge.Contributions[j].GetContribId(),
				) < 0
			})
		}
		graphBody = append(graphBody, owned)
	}
	sort.Slice(graphBody, func(i, j int) bool {
		return receiptsnapshot.CompareGraphFrames(graphBody[i], graphBody[j]) < 0
	})
	frames = append(frames, graphBody...)
	frames = append(frames, receiptSnapshotFooterFrame(capture, len(rows)))

	if err := validateReceiptSnapshotFrames(frames, requested, retiredConfig); err != nil {
		return nil, err
	}
	return frames, nil
}

func receiptSnapshotHeaderFrame(capture ReceiptWholeStateCapture) *pb.SnapshotResponse {
	frame := proto.Clone(capture.Graph[0]).(*pb.SnapshotResponse)
	metadata := receiptSnapshotPolicies(capture)
	metadata.OriginCutoffs = make([]*pb.OriginState, len(capture.Origins))
	for i, origin := range capture.Origins {
		metadata.OriginCutoffs[i] = &pb.OriginState{
			Origin:  append([]byte(nil), origin.Origin[:]...),
			LastSeq: origin.LastSeq,
			LastHlc: prototime.EncodeHLC(origin.LastHLC),
		}
	}
	frame.GetHeader().ReceiptMetadata = metadata
	return frame
}

func receiptSnapshotPolicies(capture ReceiptWholeStateCapture) *pb.SnapshotReceiptMetadata {
	metadata := &pb.SnapshotReceiptMetadata{
		ActivePolicy:         receiptSnapshotPolicy(capture.Policy, capture.Receipts.PolicyFingerprint),
		ClockHighWaterUnixMs: uint64(capture.Receipts.ClockHighWaterMillis),
		RetiredPolicies:      make([]*pb.ReceiptPolicy, len(capture.Retired.Epochs)),
	}
	for i, member := range capture.Retired.Epochs {
		config := mutationreceipt.Config{
			Epoch:      member.Policy.Epoch,
			Retention:  member.Policy.Retention,
			MaxEntries: member.Policy.MaxEntries,
			MaxBytes:   member.Policy.MaxBytes,
		}
		metadata.RetiredPolicies[i] =
			receiptSnapshotPolicy(config, member.State.PolicyFingerprint)
	}
	return metadata
}

func orderedReceiptSnapshotRows(capture ReceiptWholeStateCapture) []mutationreceipt.Receipt {
	rows := append([]mutationreceipt.Receipt(nil), capture.Receipts.Receipts...)
	for _, member := range capture.Retired.Epochs {
		rows = append(rows, member.State.Receipts...)
	}
	sort.Slice(rows, func(i, j int) bool {
		return bytes.Compare(rows[i].ID[:], rows[j].ID[:]) < 0
	})

	return rows
}

func receiptSnapshotFooterFrame(capture ReceiptWholeStateCapture, totalReceipts int) *pb.SnapshotResponse {
	active := len(capture.Receipts.Receipts)
	return receiptSnapshotFooterWithCounts(capture, uint64(active), uint64(totalReceipts-active))
}

func receiptSnapshotFooterWithCounts(capture ReceiptWholeStateCapture, active, retired uint64) *pb.SnapshotResponse {
	frame := proto.Clone(capture.Graph[len(capture.Graph)-1]).(*pb.SnapshotResponse)
	footer := frame.GetFooter()
	footer.ActiveReceiptCount = active
	footer.RetiredEpochCount = uint64(len(capture.Retired.Epochs))
	footer.RetiredReceiptCount = retired
	footer.OriginCount = capture.OriginCount()
	return frame
}

func receiptSnapshotFrameCapacity(graphFrames, receiptRows int) (int, error) {
	if graphFrames < 0 || receiptRows < 0 ||
		graphFrames > int(^uint(0)>>1)-receiptRows {
		return 0, fmt.Errorf("receipt Snapshot frame count exceeds platform capacity")
	}
	return graphFrames + receiptRows, nil
}

func receiptSnapshotPolicy(config mutationreceipt.Config, fingerprint [32]byte) *pb.ReceiptPolicy {
	return &pb.ReceiptPolicy{
		DeploymentEpoch: append([]byte(nil), config.Epoch[:]...),
		Fingerprint:     append([]byte(nil), fingerprint[:]...),
		RetentionMs:     uint64(config.Retention / time.Millisecond),
		MaxEntries:      uint64(config.MaxEntries),
		MaxBytes:        config.MaxBytes,
	}
}

func validateReceiptSnapshotCapture(capture ReceiptWholeStateCapture, requested mutationreceipt.Config) error {
	if err := validateReceiptSnapshotLedger(capture, requested); err != nil {
		return err
	}
	if err := ValidateReceiptSnapshotGraphCapture(capture.Graph, capture.Origins); err != nil {
		return err
	}
	cutoff, _ := receiptsnapshot.ParseHLC(capture.Graph[0].GetHeader().GetCutoffHlc())
	if capture.Receipts.ClockHighWaterMillis > cutoff.WallNs/int64(time.Millisecond) {
		return fmt.Errorf("receipt Snapshot clock high-water exceeds graph cutoff: %w", mutationreceipt.ErrInvalidSnapshot)
	}
	return nil
}

func validateReceiptSnapshotLedger(capture ReceiptWholeStateCapture, requested mutationreceipt.Config) error {
	if _, err := mutationreceipt.New(requested); err != nil {
		return fmt.Errorf("receipt Snapshot has invalid requested policy: %w", err)
	}
	if capture.Policy.Epoch != requested.Epoch ||
		capture.Policy.Retention != requested.Retention ||
		capture.Policy.MaxEntries != requested.MaxEntries ||
		capture.Policy.MaxBytes != requested.MaxBytes ||
		(!requested.ClockHighWater.IsZero() &&
			requested.ClockHighWater.UnixMilli() > capture.Receipts.ClockHighWaterMillis) {
		return fmt.Errorf("receipt Snapshot capture policy differs from requested policy: %w", mutationreceipt.ErrInvalidSnapshot)
	}
	if capture.Policy.ClockHighWater.IsZero() ||
		capture.Policy.ClockHighWater.UnixMilli() != capture.Receipts.ClockHighWaterMillis {
		return fmt.Errorf("receipt Snapshot clock high-water mismatch: %w", mutationreceipt.ErrInvalidSnapshot)
	}
	if err := mutationreceipt.ValidateCanonicalSnapshot(capture.Policy, capture.Receipts); err != nil {
		return fmt.Errorf("receipt Snapshot has invalid or noncanonical Store state: %w", err)
	}
	retiredConfig, _, err := retiredCatalogConfig(
		capture.Policy,
		capture.Receipts.ClockHighWaterMillis,
	)
	if err != nil {
		return fmt.Errorf("receipt Snapshot has invalid retired catalog policy: %w", err)
	}
	if capture.Retired.ClockHighWaterMillis != capture.Receipts.ClockHighWaterMillis {
		return fmt.Errorf("receipt Snapshot retired catalog metadata mismatch: %w", mutationreceipt.ErrInvalidRetiredCatalogSnapshot)
	}
	if err := mutationreceipt.ValidateCanonicalRetiredCatalogSnapshot(retiredConfig, capture.Retired); err != nil {
		return fmt.Errorf("receipt Snapshot has invalid or noncanonical retired catalog: %w", err)
	}
	return nil
}

// ValidateReceiptSnapshotGraphCapture validates the detached graph component
// shared by the receipt Snapshot and private archive producers. It rejects any
// frame sequence that a strict receiver could not install.
func ValidateReceiptSnapshotGraphCapture(frames []*pb.SnapshotResponse, origins []OriginState) error {
	if len(frames) < 2 {
		return fmt.Errorf("receipt Snapshot graph capture lacks header or footer")
	}
	canonical, err := receiptsnapshot.ValidateDetachedFrames(frames)
	if err != nil {
		return err
	}
	if frames[0].GetHeader() == nil || frames[len(frames)-1].GetFooter() == nil {
		return fmt.Errorf("receipt Snapshot graph capture lacks header or footer")
	}
	header := frames[0].GetHeader()
	if err := ValidateDataSnapshotNamespace(frames, header.GetNamespaceFormat()); err != nil {
		return err
	}
	footer := frames[len(frames)-1].GetFooter()
	if header.GetFormat() != pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT ||
		header.GetReceiptMetadata() != nil || header.GetGraphOriginSection() != nil ||
		footer.GetActiveReceiptCount() != 0 || footer.GetRetiredEpochCount() != 0 ||
		footer.GetRetiredReceiptCount() != 0 || footer.GetOriginCount() != 0 {
		return fmt.Errorf("receipt Snapshot graph capture has invalid receipt framing")
	}
	cutoff, ok := receiptsnapshot.ParseHLC(header.GetCutoffHlc())
	if !ok {
		return fmt.Errorf("receipt Snapshot graph capture has invalid cutoff HLC")
	}
	originLast, err := validateReceiptSnapshotOrigins(header, origins, cutoff)
	if err != nil {
		return err
	}
	return receiptsnapshot.ValidateGraph(
		context.Background(),
		frames[1:len(frames)-1],
		nil,
		footer,
		receiptsnapshot.NewCausalBounds(cutoff, originLast),
		header.GetNamespaceFormat(), canonical,
	)
}

func receiptSnapshotRow(receipt mutationreceipt.Receipt) (*pb.SnapshotReceipt, error) {
	row, err := borrowedReceiptSnapshotRow(receipt)
	if err != nil {
		return nil, err
	}
	row.OriginalResult = append([]byte(nil), row.OriginalResult...)
	return row, nil
}

// borrowedReceiptSnapshotRow allows sizing and encoding without copying the
// result. Only use it while receipt.Result is immutable and in scope.
func borrowedReceiptSnapshotRow(receipt mutationreceipt.Receipt) (*pb.SnapshotReceipt, error) {
	kind, err := receiptSnapshotKind(receipt.Kind)
	if err != nil {
		return nil, err
	}
	row := &pb.SnapshotReceipt{
		OperationId:      receipt.ID.Bytes(),
		LogicalCallId:    append([]byte(nil), receipt.Group[:]...),
		ItemIndex:        receipt.Index,
		ItemCount:        receipt.Count,
		Kind:             kind,
		IntentSha256:     append([]byte(nil), receipt.Digest[:]...),
		DeadlineUnixMs:   uint64(receipt.DeadlineMillis),
		OriginalResult:   receipt.Result,
		LifecycleReduced: receipt.LifecycleReduction,
	}
	if receipt.HasContrib {
		row.Contribution = &pb.SnapshotReceiptContribution{
			ContributionId: append([]byte(nil), receipt.ContribID[:]...),
		}
	}
	if receipt.Resource != (mutationreceipt.ResourceIdentity{}) {
		row.Resource = &pb.SnapshotReceiptResource{LogicalKey: receipt.Resource.Key, LogicalHead: receipt.Resource.Head}
	}
	return row, nil
}

func receiptSnapshotKind(kind mutationreceipt.Kind) (pb.SnapshotReceiptKind, error) {
	switch kind {
	case mutationreceipt.PutVertex:
		return pb.SnapshotReceiptKind_SNAPSHOT_RECEIPT_KIND_PUT_VERTEX, nil
	case mutationreceipt.PutEdge:
		return pb.SnapshotReceiptKind_SNAPSHOT_RECEIPT_KIND_PUT_EDGE, nil
	case mutationreceipt.AddEdge:
		return pb.SnapshotReceiptKind_SNAPSHOT_RECEIPT_KIND_ADD_EDGE, nil
	case mutationreceipt.DeleteVertex:
		return pb.SnapshotReceiptKind_SNAPSHOT_RECEIPT_KIND_DELETE_VERTEX, nil
	case mutationreceipt.DeleteEdge:
		return pb.SnapshotReceiptKind_SNAPSHOT_RECEIPT_KIND_DELETE_EDGE, nil
	case mutationreceipt.DeleteEdgeContribution:
		return pb.SnapshotReceiptKind_SNAPSHOT_RECEIPT_KIND_DELETE_EDGE_CONTRIBUTION, nil
	case mutationreceipt.CreateEdge:
		return pb.SnapshotReceiptKind_SNAPSHOT_RECEIPT_KIND_CREATE_EDGE, nil
	default:
		return pb.SnapshotReceiptKind_SNAPSHOT_RECEIPT_KIND_UNSPECIFIED,
			fmt.Errorf("receipt Snapshot has unknown receipt kind %d", kind)
	}
}

func receiptKindFromSnapshot(kind pb.SnapshotReceiptKind) (mutationreceipt.Kind, error) {
	switch kind {
	case pb.SnapshotReceiptKind_SNAPSHOT_RECEIPT_KIND_PUT_VERTEX:
		return mutationreceipt.PutVertex, nil
	case pb.SnapshotReceiptKind_SNAPSHOT_RECEIPT_KIND_PUT_EDGE:
		return mutationreceipt.PutEdge, nil
	case pb.SnapshotReceiptKind_SNAPSHOT_RECEIPT_KIND_ADD_EDGE:
		return mutationreceipt.AddEdge, nil
	case pb.SnapshotReceiptKind_SNAPSHOT_RECEIPT_KIND_DELETE_VERTEX:
		return mutationreceipt.DeleteVertex, nil
	case pb.SnapshotReceiptKind_SNAPSHOT_RECEIPT_KIND_DELETE_EDGE:
		return mutationreceipt.DeleteEdge, nil
	case pb.SnapshotReceiptKind_SNAPSHOT_RECEIPT_KIND_DELETE_EDGE_CONTRIBUTION:
		return mutationreceipt.DeleteEdgeContribution, nil
	case pb.SnapshotReceiptKind_SNAPSHOT_RECEIPT_KIND_CREATE_EDGE:
		return mutationreceipt.CreateEdge, nil
	default:
		return 0, fmt.Errorf("receipt Snapshot has unknown receipt kind %d", kind)
	}
}

// ValidateReceiptSnapshotFrame checks one decoded frame before a receiver
// serializes or stages it. It preserves typed-nil detection that protobuf
// marshaling would otherwise collapse into an empty message.
func ValidateReceiptSnapshotFrame(frame *pb.SnapshotResponse) error {
	return receiptsnapshot.ValidateFrame(frame)
}

type receiptSnapshotDecodeMode uint8

const (
	receiptSnapshotValidate receiptSnapshotDecodeMode = iota
	receiptSnapshotCloneFrames
	receiptSnapshotTakeFrames
)

// validateReceiptSnapshotFrames is the producer's final preflight.
func validateReceiptSnapshotFrames(
	frames []*pb.SnapshotResponse,
	expected mutationreceipt.Config,
	retiredConfig mutationreceipt.RetiredCatalogConfig,
) error {
	_, err := decodeReceiptSnapshotFrames(context.Background(), frames, expected, retiredConfig, receiptSnapshotValidate, nil)
	return err
}

// DecodeReceiptSnapshotFrames validates one complete RECEIPT stream and
// converts it into the detached capture shape consumed by the private
// whole-state archive/staging layer. The returned graph stream owns cloned
// frames and has receipt metadata/counts split back out of its header/footer.
// It installs nothing and returns no partial capture.
func DecodeReceiptSnapshotFrames(
	frames []*pb.SnapshotResponse,
	expected mutationreceipt.Config,
	retiredConfig mutationreceipt.RetiredCatalogConfig,
) (ReceiptWholeStateCapture, error) {
	return decodeReceiptSnapshotFrames(context.Background(), frames, expected, retiredConfig, receiptSnapshotCloneFrames, nil)
}

// DecodeOwnedReceiptSnapshotFrames validates canonical replay frames from a
// private receiver spool. On success it consumes the caller's frame slice and
// its graph body objects. The detached capture reuses the slice storage after
// it has verified the graph and the original receipt envelope. On error the
// original frame slice is unchanged.
func DecodeOwnedReceiptSnapshotFrames(
	ctx context.Context,
	frames []*pb.SnapshotResponse,
	expected mutationreceipt.Config,
	retiredConfig mutationreceipt.RetiredCatalogConfig,
) (ReceiptWholeStateCapture, error) {
	return decodeReceiptSnapshotFrames(ctx, frames, expected, retiredConfig, receiptSnapshotTakeFrames, nil)
}

type sealedReceiptSnapshotInput struct {
	graph         ReceiptBaselineGraphSource
	rows          func(context.Context) iter.Seq2[*pb.SnapshotResponse, error]
	origins       *snapshotorigin.Spool
	scratchDir    string
	receiptFrames uint64
}

// DecodeSealedReceiptSnapshot validates the native Snapshot with one receipt
// frame at a time. The envelope holds the original header and footer, and
// the receipt, Graph and floor readers check their privately sealed spool.
// The native caller owns the envelope and may not mutate a handed-off header.
// Relationship postings may spill in scratchDir and must be fully verified
// before any cursor is handed off. receiptFrames counts the received rows.
func DecodeSealedReceiptSnapshot(
	ctx context.Context,
	envelope [2]*pb.SnapshotResponse,
	rows func(context.Context) iter.Seq2[*pb.SnapshotResponse, error],
	source ReceiptBaselineGraphSource,
	expected mutationreceipt.Config,
	retiredConfig mutationreceipt.RetiredCatalogConfig,
	scratchDir string,
	receiptFrames uint64,
) (ReceiptWholeStateCapture, error) {
	return DecodeSealedReceiptSnapshotWithOrigins(ctx, envelope, rows, source, expected, retiredConfig, scratchDir, receiptFrames, nil)
}

// DecodeSealedReceiptSnapshotWithOrigins accepts the counted native Frontier
// from the collector's sealed spool. The spool stays open through installation.
// Passing nil requires the original inline header format.
func DecodeSealedReceiptSnapshotWithOrigins(
	ctx context.Context,
	envelope [2]*pb.SnapshotResponse,
	rows func(context.Context) iter.Seq2[*pb.SnapshotResponse, error],
	source ReceiptBaselineGraphSource,
	expected mutationreceipt.Config,
	retiredConfig mutationreceipt.RetiredCatalogConfig,
	scratchDir string,
	receiptFrames uint64,
	origins *snapshotorigin.Spool,
) (ReceiptWholeStateCapture, error) {
	if source == nil || rows == nil || scratchDir == "" {
		return ReceiptWholeStateCapture{}, fmt.Errorf("sealed receipt Snapshot requires receipt and graph sources and a scratch directory")
	}
	return decodeReceiptSnapshotFrames(ctx, envelope[:], expected, retiredConfig, receiptSnapshotTakeFrames,
		&sealedReceiptSnapshotInput{graph: source, rows: rows, origins: origins, scratchDir: scratchDir, receiptFrames: receiptFrames})
}

func validateCanonicalReceiptEnvelope(ctx context.Context, capture ReceiptWholeStateCapture, frames []*pb.SnapshotResponse, bodyStart int) error {
	rows := orderedReceiptSnapshotRows(capture)
	if len(rows) != bodyStart-1 {
		return fmt.Errorf("canonical frame count changed after decode")
	}
	if !proto.Equal(receiptSnapshotHeaderFrame(capture), frames[0]) {
		return fmt.Errorf("frame 0 is not canonical")
	}
	for i, receipt := range rows {
		if err := ctx.Err(); err != nil {
			return err
		}
		row, err := receiptSnapshotRow(receipt)
		if err != nil {
			return err
		}
		if !proto.Equal(row, frames[i+1].GetReceipt()) {
			return fmt.Errorf("frame %d is not canonical", i+1)
		}
	}
	if !proto.Equal(receiptSnapshotFooterFrame(capture, len(rows)), frames[len(frames)-1]) {
		return fmt.Errorf("frame %d is not canonical", len(frames)-1)
	}
	return ctx.Err()
}

func decodeReceiptSnapshotFrames(
	ctx context.Context,
	frames []*pb.SnapshotResponse,
	expected mutationreceipt.Config,
	retiredConfig mutationreceipt.RetiredCatalogConfig,
	mode receiptSnapshotDecodeMode,
	sealed *sealedReceiptSnapshotInput,
) (ReceiptWholeStateCapture, error) {
	if err := ctx.Err(); err != nil {
		return ReceiptWholeStateCapture{}, err
	}
	if len(frames) < 2 {
		return ReceiptWholeStateCapture{}, fmt.Errorf("receipt Snapshot stream lacks header or footer")
	}
	for _, frame := range frames {
		if err := ctx.Err(); err != nil {
			return ReceiptWholeStateCapture{}, err
		}
		if err := ValidateReceiptSnapshotFrame(frame); err != nil {
			return ReceiptWholeStateCapture{}, err
		}
	}
	if frames[0].GetHeader() == nil || frames[len(frames)-1].GetFooter() == nil {
		return ReceiptWholeStateCapture{}, fmt.Errorf("receipt Snapshot stream lacks header or footer")
	}
	header := frames[0].GetHeader()
	if err := ValidateDataSnapshotNamespace(frames, header.GetNamespaceFormat()); err != nil {
		return ReceiptWholeStateCapture{}, err
	}
	footer := frames[len(frames)-1].GetFooter()
	if header.GetFormat() != pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT ||
		header.GetReceiptMetadata() == nil || header.GetReceiptMetadata().GetActivePolicy() == nil ||
		header.GetGraphOriginSection() != nil {
		return ReceiptWholeStateCapture{}, fmt.Errorf("receipt Snapshot header metadata is missing")
	}
	cutoff, ok := receiptsnapshot.ParseHLC(header.GetCutoffHlc())
	if !ok {
		return ReceiptWholeStateCapture{}, fmt.Errorf("receipt Snapshot cutoff HLC is invalid")
	}

	metadata := header.GetReceiptMetadata()
	originSection := metadata.GetOriginSection()
	withOriginSpool := sealed != nil && sealed.origins != nil
	if (originSection != nil) != withOriginSpool ||
		(withOriginSpool && (header.GetNamespaceFormat() == "" ||
			len(header.GetCutoffSeqPerOrigin()) != 0 || len(metadata.GetOriginCutoffs()) != 0)) {
		return ReceiptWholeStateCapture{}, fmt.Errorf("receipt Snapshot Origin section and header mode differ: %w", snapshotorigin.ErrInvalid)
	}
	config, state, err := receiptSnapshotStoreState(
		metadata.GetActivePolicy(),
		metadata.GetClockHighWaterUnixMs(),
	)
	if err != nil {
		return ReceiptWholeStateCapture{}, err
	}
	if config.Epoch != expected.Epoch ||
		config.Retention != expected.Retention ||
		config.MaxEntries != expected.MaxEntries ||
		config.MaxBytes != expected.MaxBytes ||
		(!expected.ClockHighWater.IsZero() &&
			expected.ClockHighWater.UnixMilli() > state.ClockHighWaterMillis) {
		return ReceiptWholeStateCapture{}, fmt.Errorf(
			"receipt Snapshot active policy differs from expected policy: %w",
			mutationreceipt.ErrInvalidSnapshot,
		)
	}
	if state.ClockHighWaterMillis > cutoff.WallNs/int64(time.Millisecond) {
		return ReceiptWholeStateCapture{}, fmt.Errorf("receipt Snapshot clock high-water exceeds cutoff HLC")
	}
	if retiredConfig.ActiveEpoch != config.Epoch ||
		retiredConfig.MaxEntries <= 0 || retiredConfig.MaxBytes == 0 ||
		(!retiredConfig.ClockHighWater.IsZero() &&
			retiredConfig.ClockHighWater.UnixMilli() != state.ClockHighWaterMillis) {
		return ReceiptWholeStateCapture{}, fmt.Errorf(
			"receipt Snapshot retired catalog policy differs from expected policy: %w",
			mutationreceipt.ErrInvalidRetiredCatalogConfig,
		)
	}
	retiredConfig.ClockHighWater = state.ClockHighWater()
	retiredState, retiredEpochs, err := receiptSnapshotRetiredState(
		metadata,
		config.Epoch,
		retiredConfig,
	)
	if err != nil {
		return ReceiptWholeStateCapture{}, err
	}
	var retiredCounts []uint64
	var activeValidator *mutationreceipt.ActiveSnapshotValidator
	var retiredValidator *mutationreceipt.RetiredSnapshotValidator
	if sealed != nil {
		retiredCounts = make([]uint64, len(retiredState.Epochs))
		// The wire collector and the active service policy independently
		// limit retired evidence. The tighter aggregate limits apply.
		retiredConfig.MaxEntries = min(retiredConfig.MaxEntries, config.MaxEntries)
		retiredConfig.MaxBytes = min(retiredConfig.MaxBytes, config.MaxBytes)
	}
	var (
		originSource *SealedReceiptOriginSource
		bounds       receiptsnapshot.CausalBounds
		origins      []OriginState
		lookup       receiptSnapshotOriginLookup
	)
	if withOriginSpool {
		originSource, err = sealReceiptSpoolOrigins(ctx, sealed.graph, sealed.origins, originSection, cutoff)
		lookup.spool = sealed.origins
		bounds = lookup.bounds(ctx, cutoff)
	} else {
		if sealed != nil && header.GetNamespaceFormat() != "" {
			wire := metadata.GetOriginCutoffs()
			originSource = &SealedReceiptOriginSource{
				graph: sealed.graph, count: uint64(len(wire)), rows: receiptSnapshotHeaderOrigins(header, cutoff),
			}
		}
		bounds, origins, err = checkReceiptSnapshotWireOrigins(ctx, header, cutoff, originSource == nil && mode != receiptSnapshotValidate, originSource)
	}
	if err != nil {
		return ReceiptWholeStateCapture{}, err
	}

	var activeReceiptCount, retiredReceiptCount uint64
	bodyStart := len(frames) - 1
	var previousID mutationreceipt.ID
	havePreviousID := false
	appendReceipt := func(row *pb.SnapshotReceipt) error {
		receipt, err := receiptFromSnapshotRow(row)
		if err != nil {
			return err
		}
		if havePreviousID && bytes.Compare(previousID[:], receipt.ID[:]) >= 0 {
			return fmt.Errorf("receipt Snapshot rows are not in strict epoch and ID order")
		}
		previousID = receipt.ID
		havePreviousID = true
		if sealed != nil {
			canonical, err := receiptSnapshotRow(receipt)
			if err != nil {
				return err
			}
			if !proto.Equal(canonical, row) {
				return fmt.Errorf("sealed receipt Snapshot row is not canonical")
			}
		}
		epoch := receiptSnapshotReceiptEpoch(receipt.ID)
		if epoch == state.Epoch {
			if activeValidator != nil {
				if err := activeValidator.Add(receipt); err != nil {
					return fmt.Errorf("receipt Snapshot active rows are invalid: %w", err)
				}
			} else {
				state.Receipts = append(state.Receipts, receipt)
			}
			activeReceiptCount++
		} else if index, exists := retiredEpochs[epoch]; exists {
			member := &retiredState.Epochs[index]
			if retiredValidator != nil {
				if err := retiredValidator.Add(member.Policy, receipt); err != nil {
					return fmt.Errorf("receipt Snapshot retired rows are invalid: %w", err)
				}
				retiredCounts[index]++
			} else {
				member.State.Receipts = append(member.State.Receipts, receipt)
			}
			retiredReceiptCount++
		} else {
			return fmt.Errorf("receipt Snapshot row belongs to an undeclared epoch")
		}
		return nil
	}
	var source ReceiptBaselineGraphSource
	if sealed != nil {
		source = sealed.graph
		err := verifyReceiptSnapshotRelationships(ctx, sealed.scratchDir, sealed.receiptFrames, config.Epoch, func(record func(mutationreceipt.SnapshotRelationship) error) error {
			var err error
			activeValidator, err = mutationreceipt.NewActiveSnapshotValidatorRecordingRelationships(config, state, record)
			if err != nil {
				return err
			}
			retiredValidator, err = mutationreceipt.NewRetiredSnapshotValidatorRecordingRelationships(retiredConfig, record)
			if err != nil {
				return err
			}
			for frame, err := range sealed.rows(ctx) {
				if err != nil {
					return err
				}
				if err := ctx.Err(); err != nil {
					return err
				}
				if err := ValidateReceiptSnapshotFrame(frame); err != nil {
					return err
				}
				if header.GetNamespaceFormat() != "" {
					if err := validatePhysicalDataIdentities(frame.ProtoReflect()); err != nil {
						return fmt.Errorf("snapshot crosses physical data boundary: %w", err)
					}
				}
				if err := appendReceipt(frame.GetReceipt()); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return ReceiptWholeStateCapture{}, err
		}
	} else {
		for i, frame := range frames[1 : len(frames)-1] {
			if err := ctx.Err(); err != nil {
				return ReceiptWholeStateCapture{}, err
			}
			if row := frame.GetReceipt(); row != nil {
				if bodyStart < len(frames)-1 {
					return ReceiptWholeStateCapture{}, fmt.Errorf("receipt Snapshot receipt row follows graph data")
				}
				if err := appendReceipt(row); err != nil {
					return ReceiptWholeStateCapture{}, err
				}
			} else if bodyStart == len(frames)-1 {
				bodyStart = i + 1
			}
		}
	}
	body := frames[bodyStart : len(frames)-1]
	if retiredValidator != nil {
		for _, count := range retiredCounts {
			if count == 0 {
				return ReceiptWholeStateCapture{}, fmt.Errorf("receipt Snapshot retired policy has no rows: %w", mutationreceipt.ErrInvalidRetiredCatalogSnapshot)
			}
		}
	} else if err := mutationreceipt.ValidateCanonicalRetiredCatalogSnapshot(retiredConfig, retiredState); err != nil {
		return ReceiptWholeStateCapture{}, fmt.Errorf("receipt Snapshot retired rows are invalid: %w", err)
	}
	originCount := uint64(len(metadata.GetOriginCutoffs()))
	if originSource != nil {
		originCount = originSource.Count()
	}
	if activeReceiptCount != footer.GetActiveReceiptCount() ||
		retiredReceiptCount != footer.GetRetiredReceiptCount() ||
		uint64(len(retiredState.Epochs)) != footer.GetRetiredEpochCount() ||
		originCount != footer.GetOriginCount() {
		return ReceiptWholeStateCapture{}, fmt.Errorf("receipt Snapshot footer count mismatch")
	}
	err = receiptsnapshot.ValidateGraph(
		ctx,
		body,
		source,
		footer,
		bounds,
		header.GetNamespaceFormat(), true,
	)
	if lookup.err != nil {
		return ReceiptWholeStateCapture{}, lookup.err
	}
	if err != nil {
		return ReceiptWholeStateCapture{}, err
	}
	capture := ReceiptWholeStateCapture{
		Receipts: state, Policy: config,
		Retired: retiredState, Origins: origins, OriginSource: originSource,
	}
	if sealed != nil {
		capture.Retired.Epochs = []mutationreceipt.RetiredEpochSnapshot{}
	}
	// The wire pass already checked the graph body, origin cutoffs, namespace
	// and high-water bound before normalizing the envelope. Only the reconstructed
	// ledger still needs its independent lossless canonical check.
	if err := validateReceiptSnapshotLedger(capture, expected); err != nil {
		return ReceiptWholeStateCapture{}, err
	}
	if mode == receiptSnapshotValidate {
		return ReceiptWholeStateCapture{}, nil
	}
	var headerFrame *pb.SnapshotResponse
	if originSource != nil {
		// The sealed installer already owns the original header. Keep
		// one copy of the checked cutoffs and omit receipt metadata from
		// the Graph archive framing.
		headerFrame = &pb.SnapshotResponse{Entry: &pb.SnapshotResponse_Header{Header: &pb.SnapshotHeader{
			Format: header.GetFormat(), NamespaceFormat: header.GetNamespaceFormat(),
			CutoffSeqPerOrigin: header.GetCutoffSeqPerOrigin(),
			CutoffHlc:          header.GetCutoffHlc(), CutoffLocalSeq: header.GetCutoffLocalSeq(),
		}}}
	} else {
		headerFrame = proto.CloneOf(frames[0])
		headerFrame.GetHeader().ReceiptMetadata = nil
	}
	footerFrame := proto.Clone(frames[len(frames)-1]).(*pb.SnapshotResponse)
	footerFrame.GetFooter().ActiveReceiptCount = 0
	footerFrame.GetFooter().RetiredEpochCount = 0
	footerFrame.GetFooter().RetiredReceiptCount = 0
	footerFrame.GetFooter().OriginCount = 0
	if sealed != nil {
		capture.Graph = []*pb.SnapshotResponse{headerFrame, footerFrame}
		envelope := capture
		envelope.Retired = retiredState
		var canonicalHeader bool
		if originSource != nil {
			// Origin wire fields were proven in order against the Graph
			// cutoffs before sealing the exact Origin record digest.
			policies := receiptSnapshotPolicies(envelope)
			policies.OriginCutoffs = metadata.GetOriginCutoffs()
			policies.OriginSection = originSection
			canonicalHeader = proto.Equal(policies, metadata)
		} else {
			canonicalHeader = proto.Equal(receiptSnapshotHeaderFrame(envelope), frames[0])
		}
		if !canonicalHeader ||
			!proto.Equal(receiptSnapshotFooterWithCounts(envelope, activeReceiptCount, retiredReceiptCount), frames[len(frames)-1]) {
			return ReceiptWholeStateCapture{}, fmt.Errorf("sealed receipt Snapshot envelope is not canonical")
		}
		if err := ctx.Err(); err != nil {
			return ReceiptWholeStateCapture{}, err
		}
		if activeReceiptCount != 0 {
			capture.ActiveSource = &SealedActiveReceiptSource{
				graph: source, state: state, rawCount: activeReceiptCount, count: activeReceiptCount, rows: sealed.rows,
			}
		}
		if retiredReceiptCount != 0 {
			capture.RetiredSource = &SealedRetiredReceiptSource{
				active: config.Epoch, graph: source, metadata: retiredState, counts: retiredCounts,
				total: retiredReceiptCount, rows: sealed.rows,
			}
		}
		return capture, nil
	}
	if mode == receiptSnapshotTakeFrames {
		capture.Graph = []*pb.SnapshotResponse{headerFrame, footerFrame}
		if err := validateCanonicalReceiptEnvelope(ctx, capture, frames, bodyStart); err != nil {
			return ReceiptWholeStateCapture{}, err
		}
		// The canonical body is already contiguous. Reuse its adjacent
		// envelope slots and release all original receipt frame references.
		clear(frames[:bodyStart-1])
		capture.Graph = frames[bodyStart-1 : len(frames) : len(frames)]
		capture.Graph[0], capture.Graph[len(capture.Graph)-1] = headerFrame, footerFrame
		return capture, nil
	}
	// The existing suffix has a slot for each graph frame and both envelope slots.
	capture.Graph = make([]*pb.SnapshotResponse, len(frames[bodyStart-1:]))
	capture.Graph[0] = headerFrame
	for i, frame := range body {
		if err := ctx.Err(); err != nil {
			return ReceiptWholeStateCapture{}, err
		}
		capture.Graph[i+1] = proto.CloneOf(frame)
	}
	capture.Graph[len(capture.Graph)-1] = footerFrame
	return capture, nil
}

func receiptSnapshotStoreState(
	policy *pb.ReceiptPolicy,
	clockHighWater uint64,
) (mutationreceipt.Config, mutationreceipt.Snapshot, error) {
	maxInt := uint64(^uint(0) >> 1)
	if policy == nil ||
		len(policy.GetDeploymentEpoch()) != len(mutationreceipt.Epoch{}) ||
		len(policy.GetFingerprint()) != 32 ||
		policy.GetRetentionMs() > uint64(math.MaxInt64/int64(time.Millisecond)) ||
		policy.GetMaxEntries() == 0 || policy.GetMaxEntries() > maxInt ||
		policy.GetMaxBytes() == 0 ||
		clockHighWater > math.MaxInt64 {
		return mutationreceipt.Config{}, mutationreceipt.Snapshot{}, fmt.Errorf("receipt Snapshot policy metadata is invalid")
	}
	var epoch mutationreceipt.Epoch
	var fingerprint [32]byte
	copy(epoch[:], policy.GetDeploymentEpoch())
	copy(fingerprint[:], policy.GetFingerprint())
	highWater := int64(clockHighWater)
	config := mutationreceipt.Config{
		Epoch:          epoch,
		Retention:      time.Duration(policy.GetRetentionMs()) * time.Millisecond,
		MaxEntries:     int(policy.GetMaxEntries()),
		MaxBytes:       policy.GetMaxBytes(),
		ClockHighWater: time.UnixMilli(highWater),
	}
	store, err := mutationreceipt.New(config)
	if err != nil {
		return mutationreceipt.Config{}, mutationreceipt.Snapshot{},
			fmt.Errorf("receipt Snapshot policy metadata is invalid: %w", err)
	}
	state, err := store.Snapshot()
	if err != nil {
		return mutationreceipt.Config{}, mutationreceipt.Snapshot{}, err
	}
	if state.PolicyFingerprint != fingerprint {
		return mutationreceipt.Config{}, mutationreceipt.Snapshot{},
			fmt.Errorf("receipt Snapshot policy fingerprint is invalid")
	}
	return config, state, nil
}

func receiptSnapshotRetiredState(
	metadata *pb.SnapshotReceiptMetadata,
	active mutationreceipt.Epoch,
	retiredConfig mutationreceipt.RetiredCatalogConfig,
) (mutationreceipt.RetiredCatalogSnapshot, map[mutationreceipt.Epoch]int, error) {
	empty, err := mutationreceipt.NewRetiredCatalog(retiredConfig)
	if err != nil {
		return mutationreceipt.RetiredCatalogSnapshot{}, nil, err
	}
	state, err := empty.Snapshot(retiredConfig.ClockHighWater)
	if err != nil {
		return mutationreceipt.RetiredCatalogSnapshot{}, nil, err
	}
	state.Epochs = make([]mutationreceipt.RetiredEpochSnapshot, 0, len(metadata.GetRetiredPolicies()))
	byEpoch := make(map[mutationreceipt.Epoch]int, len(metadata.GetRetiredPolicies()))
	var previous mutationreceipt.Epoch
	for i, wirePolicy := range metadata.GetRetiredPolicies() {
		config, memberState, err := receiptSnapshotStoreState(
			wirePolicy,
			metadata.GetClockHighWaterUnixMs(),
		)
		if err != nil {
			return mutationreceipt.RetiredCatalogSnapshot{}, nil, err
		}
		if config.Epoch == active ||
			(i != 0 && bytes.Compare(previous[:], config.Epoch[:]) >= 0) {
			return mutationreceipt.RetiredCatalogSnapshot{}, nil,
				fmt.Errorf("receipt Snapshot retired policies are invalid or unordered")
		}
		previous = config.Epoch
		byEpoch[config.Epoch] = len(state.Epochs)
		state.Epochs = append(state.Epochs, mutationreceipt.RetiredEpochSnapshot{
			Policy: mutationreceipt.RetiredEpochPolicy{
				Epoch:      config.Epoch,
				Retention:  config.Retention,
				MaxEntries: config.MaxEntries,
				MaxBytes:   config.MaxBytes,
			},
			State: memberState,
		})
	}
	return state, byEpoch, nil
}

func receiptSnapshotReceiptEpoch(id mutationreceipt.ID) mutationreceipt.Epoch {
	var epoch mutationreceipt.Epoch
	copy(epoch[:], id[1:17])
	return epoch
}

func receiptFromSnapshotRow(row *pb.SnapshotReceipt) (mutationreceipt.Receipt, error) {
	if row == nil || len(row.GetOperationId()) != len(mutationreceipt.ID{}) ||
		len(row.GetLogicalCallId()) != len(mutationreceipt.GroupID{}) ||
		len(row.GetIntentSha256()) != 32 || row.GetDeadlineUnixMs() > math.MaxInt64 {
		return mutationreceipt.Receipt{}, fmt.Errorf("receipt Snapshot row metadata is invalid")
	}
	kind, err := receiptKindFromSnapshot(row.GetKind())
	if err != nil {
		return mutationreceipt.Receipt{}, err
	}
	id, err := mutationreceipt.DecodeID(row.GetOperationId())
	if err != nil {
		return mutationreceipt.Receipt{}, fmt.Errorf("receipt Snapshot operation ID is invalid: %w", err)
	}
	receipt := mutationreceipt.Receipt{
		Intent: mutationreceipt.Intent{
			ID:    id,
			Index: row.GetItemIndex(),
			Count: row.GetItemCount(),
			Kind:  kind,
		},
		Result:             append([]byte(nil), row.GetOriginalResult()...),
		DeadlineMillis:     int64(row.GetDeadlineUnixMs()),
		LifecycleReduction: row.GetLifecycleReduced(),
	}
	copy(receipt.Group[:], row.GetLogicalCallId())
	copy(receipt.Digest[:], row.GetIntentSha256())
	if row.GetResource() != nil {
		if row.GetResource().GetLogicalKey() == "" {
			return mutationreceipt.Receipt{}, fmt.Errorf("receipt Snapshot has empty resource provenance")
		}
		receipt.Resource = mutationreceipt.ResourceIdentity{Key: row.GetResource().GetLogicalKey(), Head: row.GetResource().GetLogicalHead()}
	}
	if row.GetContribution() != nil {
		if len(row.GetContribution().GetContributionId()) != len(mutationreceipt.ContribID{}) {
			return mutationreceipt.Receipt{}, fmt.Errorf("receipt Snapshot contribution metadata is invalid")
		}
		receipt.HasContrib = true
		copy(receipt.ContribID[:], row.GetContribution().GetContributionId())
	}
	return receipt, nil
}

func validateReceiptSnapshotOrigins(
	header *pb.SnapshotHeader,
	origins []OriginState,
	cutoff hlc.Timestamp,
) (map[hlc.NodeID]hlc.Timestamp, error) {
	if len(header.GetCutoffSeqPerOrigin()) != len(origins) {
		return nil, fmt.Errorf("receipt Snapshot origin cutoffs do not match graph header")
	}
	var previous hlc.NodeID
	lastByOrigin := make(map[hlc.NodeID]hlc.Timestamp, len(origins))
	for i, origin := range origins {
		if origin.Origin == (hlc.NodeID{}) || origin.LastSeq == 0 ||
			origin.LastHLC.NodeID != origin.Origin || origin.LastHLC.WallNs <= 0 ||
			(i != 0 && bytes.Compare(previous[:], origin.Origin[:]) >= 0) ||
			cutoff.Less(origin.LastHLC) ||
			header.GetCutoffSeqPerOrigin()[hex.EncodeToString(origin.Origin[:])] != origin.LastSeq {
			return nil, fmt.Errorf("receipt Snapshot origin cutoff is invalid")
		}
		lastByOrigin[origin.Origin] = origin.LastHLC
		previous = origin.Origin
	}
	return lastByOrigin, nil
}

// validateReceiptSnapshotWireOrigins checks the ordered wire sections and
// borrows them for causal lookup. The capture can also take detached Origin rows.
func validateReceiptSnapshotWireOrigins(
	header *pb.SnapshotHeader,
	cutoff hlc.Timestamp,
	retainRows bool,
) (receiptsnapshot.CausalBounds, []OriginState, error) {
	return checkReceiptSnapshotWireOrigins(context.Background(), header, cutoff, retainRows, nil)
}

func checkReceiptSnapshotWireOrigins(
	ctx context.Context,
	header *pb.SnapshotHeader,
	cutoff hlc.Timestamp,
	retainRows bool,
	source *SealedReceiptOriginSource,
) (receiptsnapshot.CausalBounds, []OriginState, error) {
	rows := header.GetReceiptMetadata().GetOriginCutoffs()
	if len(header.GetCutoffSeqPerOrigin()) != len(rows) {
		return receiptsnapshot.CausalBounds{}, nil, fmt.Errorf("receipt Snapshot origin metadata count mismatch")
	}
	var previous hlc.NodeID
	var origins []OriginState
	h := sha256.New()
	var scratch [snapshotorigin.RowBytes]byte
	var hexKey [2 * len(hlc.NodeID{})]byte
	if retainRows {
		origins = make([]OriginState, 0, len(rows))
	}
	for i, wire := range rows {
		if err := ctx.Err(); err != nil {
			return receiptsnapshot.CausalBounds{}, nil, err
		}
		row, ok := originFromReceiptSnapshotRow(wire)
		hex.Encode(hexKey[:], row.Origin[:])
		if !ok || (i != 0 && bytes.Compare(previous[:], row.Origin[:]) >= 0) ||
			cutoff.Less(row.LastHLC) ||
			header.GetCutoffSeqPerOrigin()[string(hexKey[:])] != row.LastSeq {
			return receiptsnapshot.CausalBounds{}, nil, fmt.Errorf("receipt Snapshot origin metadata is invalid")
		}
		if source != nil {
			hashReceiptOrigin(h, &scratch, row)
		} else if retainRows {
			origins = append(origins, row)
		}
		previous = row.Origin
	}
	if source != nil {
		h.Sum(source.digest[:0])
	}
	return receiptsnapshot.NewOrderedCausalBounds(cutoff, rows), origins, nil
}
