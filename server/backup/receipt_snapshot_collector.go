package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"reflect"
	"slices"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	"github.com/anaregdesign/lantern/core/privatefile"
	"github.com/anaregdesign/lantern/core/storage/scratch"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/internal/snapshotorigin"
	"github.com/anaregdesign/lantern/server/internal/snapshotretirement"
)

var errReceiptSnapshotCollect = errors.New("backup: invalid receipt Snapshot stream")

// ReceiptSnapshotStream is the transport-neutral client-stream surface used
// by the detached collector. Connect's ServerStreamForClient satisfies it.
type ReceiptSnapshotStream interface {
	Receive() bool
	Msg() *pb.SnapshotResponse
	Err() error
}

// ReceiptSnapshotWireStream optionally exposes the exact protobuf bytes for
// the current message. Raw-observing transports use it to reject ambiguous or
// noncanonical encodings. Connect's decoded client stream does not expose its
// original protobuf bytes, so that path validates the parsed message and then
// deterministically re-encodes it; the incoming encoding is not authoritative.
type ReceiptSnapshotWireStream interface {
	ReceiptSnapshotStream
	ReceiptSnapshotWireBytes() []byte
}

// ReceiptSnapshotCollectorLimits bounds every network-controlled dimension.
// MaxTransportBytes is the cumulative decompressed protobuf payload budget
// enforced by production Snapshot clients before unmarshal. MaxCanonicalSpoolBytes
// bounds the deterministic length-prefixed frames and the native authenticated
// Origin scratch file together. MaxFrames bounds header, receipt, graph and
// footer frames. Each nonempty Origin chunk additionally consumes at least one
// row from MaxOrigins. The logical-key membership index separately holds at
// most MaxCanonicalSpoolBytes of keys and 16 bytes per admitted Graph frame.
// Callers must choose all limits explicitly; zero never means unlimited.
type ReceiptSnapshotCollectorLimits struct {
	MaxFrameBytes          uint64
	MaxFrames              uint64
	MaxTransportBytes      uint64
	MaxCanonicalSpoolBytes uint64
	MaxActiveReceipts      uint64
	MaxRetiredEpochs       uint64
	MaxRetiredReceipts     uint64
	MaxOrigins             uint64
	MaxGraphFrames         uint64
}

// ReceiptSnapshotCollectorConfig describes one unwired collector/stager.
// TempDir anchors receive scratch. Native canonical files are unnamed on that
// filesystem; a named creation fallback requires a protected sibling location.
// ExpectedPolicy and ExpectedRetiredConfig are the local immutable active and
// aggregate retired policies the candidate must satisfy.
type ReceiptSnapshotCollectorConfig struct {
	TempDir                 string
	Limits                  ReceiptSnapshotCollectorLimits
	ExpectedNamespaceFormat string
	ExpectedPolicy          mutationreceipt.Config
	ExpectedRetiredConfig   mutationreceipt.RetiredCatalogConfig
	DefaultTTL              time.Duration
	ConfigureGraph          func(*graphcache.GraphCache[string, *pb.Vertex]) error
	// CanonicalSpoolVolumeBudget optionally shares native canonical spool
	// capacity with other scratch producers. It covers the combined
	// canonical and counted Origin payload with an allowance for each file.
	CanonicalSpoolVolumeBudget *scratch.VolumeBudget
	// VerifyRelationshipKeys optionally enrolls sealed native proof spills in
	// the same filesystem budget as the canonical spool.
	VerifyRelationshipKeys dataruntime.ReceiptSnapshotKeyVerifier
}

// ReceiptSnapshotCollector consumes RECEIPT streams into detached state.
// It has no reference to a serving graph, Store, origin tracker, HLC, WAL,
// generation, or subscriber and therefore cannot publish a candidate.
type ReceiptSnapshotCollector struct {
	config          ReceiptSnapshotCollectorConfig
	openNativeSpool func(string, receiptSnapshotSpoolRole) (*os.File, error)
}

// ReceiptSnapshotCandidateMetadata is safe to inspect before a later atomic
// installer. Header is cloned on return and includes the complete wire receipt
// metadata and its inline Origin vector or counted Origin descriptor.
type ReceiptSnapshotCandidateMetadata struct {
	Header      *pb.SnapshotHeader
	Policy      mutationreceipt.Config
	SpoolSHA256 [sha256.Size]byte
	SpoolBytes  uint64
}

// ReceiptSnapshotCandidate owns a verified spool and its detached receipt cut.
// Only the graph header and footer stay resident between collection and install.
// Close releases the cut and removes both temporary spools.
type ReceiptSnapshotCandidate struct {
	mu       sync.Mutex
	spool    *os.File
	path     string
	metadata ReceiptSnapshotCandidateMetadata
	capture  dataruntime.ReceiptWholeStateCapture // Graph contains only its checked header and footer.
	sealed   *sealedReceiptGraph
	origins  *snapshotorigin.Spool
	volume   *scratch.VolumeLease
	closed   bool
}

type receiptSpoolSection struct {
	offset, size, frames uint64
	digest               [sha256.Size]byte
}

type receiptSpoolSectionWriter struct {
	section receiptSpoolSection
	hash    hash.Hash
}

func (w *receiptSpoolSectionWriter) add(offset uint64, prefix, raw []byte) {
	if w.hash == nil {
		w.section.offset = offset
		w.hash = sha256.New()
	}
	w.section.frames++
	w.section.size += uint64(len(prefix) + len(raw))
	w.hash.Write(prefix)
	w.hash.Write(raw)
}

func (w *receiptSpoolSectionWriter) seal() receiptSpoolSection {
	if w.hash == nil {
		w.section.digest = sha256.Sum256(nil)
	} else {
		w.hash.Sum(w.section.digest[:0])
	}
	return w.section
}

// NewReceiptSnapshotCollector validates the bounded collector configuration.
func NewReceiptSnapshotCollector(config ReceiptSnapshotCollectorConfig) (*ReceiptSnapshotCollector, error) {
	if config.TempDir == "" {
		return nil, errors.New("backup: receipt Snapshot collector requires a temporary directory")
	}
	info, err := os.Stat(config.TempDir)
	if err != nil {
		return nil, fmt.Errorf("backup: stat receipt Snapshot temporary directory: %w", err)
	}
	if !info.IsDir() {
		return nil, errors.New("backup: receipt Snapshot temporary path is not a directory")
	}
	limits := config.Limits
	maxInt := uint64(^uint(0) >> 1)
	if limits.MaxFrameBytes == 0 || limits.MaxFrameBytes > wholeStateArchiveMaxFrame ||
		limits.MaxTransportBytes < limits.MaxFrameBytes ||
		limits.MaxTransportBytes > wholeStateArchiveMaxBytes ||
		limits.MaxCanonicalSpoolBytes < limits.MaxFrameBytes+4 ||
		limits.MaxCanonicalSpoolBytes > wholeStateArchiveMaxBytes ||
		limits.MaxActiveReceipts == 0 || limits.MaxRetiredEpochs == 0 ||
		limits.MaxRetiredReceipts == 0 || limits.MaxOrigins == 0 ||
		limits.MaxGraphFrames == 0 {
		return nil, errors.New("backup: receipt Snapshot collector limits are invalid")
	}
	maxFrames, ok := receiptSnapshotFrameLimit(
		limits.MaxActiveReceipts,
		limits.MaxRetiredReceipts,
		limits.MaxGraphFrames,
	)
	if !ok || maxFrames > maxInt || limits.MaxFrames != maxFrames {
		return nil, errors.New("backup: receipt Snapshot frame limit does not match independent section limits")
	}
	if _, err := mutationreceipt.New(config.ExpectedPolicy); err != nil {
		return nil, fmt.Errorf("backup: receipt Snapshot expected policy: %w", err)
	}
	retiredConfig := config.ExpectedRetiredConfig
	if retiredConfig.ActiveEpoch != config.ExpectedPolicy.Epoch {
		return nil, errors.New("backup: receipt Snapshot retired catalog active epoch differs from expected policy")
	}
	retiredConfig.ClockHighWater = time.Time{}
	if _, err := mutationreceipt.NewRetiredCatalog(retiredConfig); err != nil {
		return nil, fmt.Errorf("backup: receipt Snapshot expected retired catalog policy: %w", err)
	}
	if config.DefaultTTL <= 0 {
		return nil, errors.New("backup: receipt Snapshot collector requires a positive default TTL")
	}
	return &ReceiptSnapshotCollector{config: config, openNativeSpool: openNativeReceiptSnapshotSpool}, nil
}

func receiptSnapshotCollectError(format string, args ...any) error {
	return fmt.Errorf("%w: %s", errReceiptSnapshotCollect, fmt.Sprintf(format, args...))
}

// Collect fully receives, validates, canonicalizes, and stages one stream. No
// candidate escapes on cancellation, receive failure, protocol error, limit
// breach, spool failure, or detached graph/Store/catalog staging failure.
func (c *ReceiptSnapshotCollector) Collect(
	ctx context.Context,
	stream ReceiptSnapshotStream,
) (*ReceiptSnapshotCandidate, error) {
	return c.collect(ctx, stream, false)
}

// VerifyBounded validates an offline artifact through the native disk-backed
// collector and discards its candidate without acquiring installation authority.
func (c *ReceiptSnapshotCollector) VerifyBounded(ctx context.Context, stream ReceiptSnapshotStream) error {
	candidate, err := c.collect(ctx, stream, true)
	if err != nil {
		return err
	}
	return candidate.Close()
}

func (c *ReceiptSnapshotCollector) collect(
	ctx context.Context,
	stream ReceiptSnapshotStream,
	nativeInstall bool,
) (_ *ReceiptSnapshotCandidate, collectErr error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c == nil || stream == nil {
		return nil, receiptSnapshotCollectError("collector or stream is nil")
	}

	var spool *os.File
	var err error
	if nativeInstall {
		spool, err = c.openNativeSpool(c.config.TempDir, receiptSnapshotCanonical)
	} else {
		spool, err = os.CreateTemp(c.config.TempDir, ".lantern-receipt-snapshot-*.stream")
	}
	if err != nil {
		return nil, fmt.Errorf("backup: create receipt Snapshot spool: %w", err)
	}
	var spoolPath string
	if !nativeInstall {
		spoolPath = spool.Name()
	}
	keepSpool := false
	var volume *scratch.VolumeLease
	var vertexIndex *receiptVertexIndex
	var state receiptSnapshotCollectState
	defer func() {
		if !keepSpool {
			var cleanupErr error
			if state.originSpool != nil {
				cleanupErr = state.originSpool.Close()
			}
			cleanupErr = errors.Join(cleanupErr, vertexIndex.close(), spool.Close())
			if spoolPath != "" {
				if err := os.Remove(spoolPath); err != nil && !errors.Is(err, os.ErrNotExist) {
					cleanupErr = errors.Join(cleanupErr, err)
				}
			}
			volume.Release()
			if cleanupErr != nil {
				collectErr = errors.Join(collectErr, fmt.Errorf("backup: discard receipt Snapshot spools: %w", cleanupErr))
			}
		}
	}()
	if budget := c.config.CanonicalSpoolVolumeBudget; nativeInstall && budget != nil {
		volume, err = budget.Reserve(ctx, spool, c.config.Limits.MaxCanonicalSpoolBytes, 1)
		if err != nil {
			return nil, fmt.Errorf("backup: reserve receipt Snapshot spool: %w", err)
		}
	}

	received := sha256.New()
	var receiptWriter, retirementWriter receiptSpoolSectionWriter
	floorWriters := make(map[graphstore.FloorKind]*receiptSpoolSectionWriter)
	var retainsDangling, hasSourceParts bool
	var (
		frameCount         uint64
		canonicalSpoolSize uint64
		transportSize      uint64
		envelope           [2]*pb.SnapshotResponse
	)
	for stream.Receive() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		frame := stream.Msg()
		if header := frame.GetHeader(); frameCount == 0 && header != nil &&
			c.config.ExpectedNamespaceFormat != "" && header.GetNamespaceFormat() != c.config.ExpectedNamespaceFormat {
			return nil, receiptSnapshotCollectError("Snapshot namespace format differs from the receiver")
		}
		if err := dataruntime.ValidateReceiptSnapshotFrame(frame); err != nil {
			return nil, receiptSnapshotCollectError("%v", err)
		}
		if size := proto.Size(frame); size <= 0 || uint64(size) > c.config.Limits.MaxFrameBytes {
			return nil, receiptSnapshotCollectError("frame exceeds byte limit")
		}
		raw, err := receiptSnapshotFrameBytes(
			stream,
			frame,
			c.config.Limits.MaxFrameBytes,
		)
		if err != nil {
			return nil, err
		}
		if len(raw) == 0 || uint64(len(raw)) > c.config.Limits.MaxFrameBytes {
			return nil, receiptSnapshotCollectError("frame exceeds byte limit")
		}
		if frame.GetOriginChunk() == nil && frame.GetRetiredD4Chunk() == nil &&
			frameCount-state.originFrames-state.retirementFrames == c.config.Limits.MaxFrames {
			return nil, receiptSnapshotCollectError("frame count exceeds limit")
		}
		if uint64(len(raw)) > c.config.Limits.MaxTransportBytes-transportSize {
			return nil, receiptSnapshotCollectError("stream exceeds transport byte limit")
		}
		recordBytes := uint64(4 + len(raw))
		available := c.config.Limits.MaxCanonicalSpoolBytes - canonicalSpoolSize - state.originScratch
		if recordBytes > available {
			return nil, receiptSnapshotCollectError("stream exceeds canonical spool byte limit")
		}
		if nativeInstall && frameCount == 0 && frame.GetHeader() != nil {
			envelope[0], err = decodeReceiptSnapshotSpoolFrame(raw)
			if err != nil {
				return nil, err
			}
			// The policy cursor borrows this owned header, not stream.Msg().
			frame = envelope[0]
		}
		if err := c.acceptReceiptSnapshotFrame(ctx, frame, frameCount, nativeInstall, available-recordBytes, spool, &state); err != nil {
			return nil, err
		}
		if nativeInstall && frame.GetFooter() != nil {
			envelope[1], err = decodeReceiptSnapshotSpoolFrame(raw)
			if err != nil {
				return nil, err
			}
		}
		var size [4]byte
		binary.BigEndian.PutUint32(size[:], uint32(len(raw)))
		if err := writeReceiptSnapshotSpool(spool, size[:], raw); err != nil {
			return nil, err
		}
		received.Write(size[:])
		received.Write(raw)
		if nativeInstall && frame.GetReceipt() != nil {
			receiptWriter.add(canonicalSpoolSize, size[:], raw)
		}
		if frame.GetRetiredD4Chunk() != nil {
			retirementWriter.add(canonicalSpoolSize, size[:], raw)
		}
		if kind := receiptSpoolFloorKind(frame); kind != 0 {
			w := floorWriters[kind]
			if w == nil {
				w = &receiptSpoolSectionWriter{}
				floorWriters[kind] = w
			}
			w.add(canonicalSpoolSize, size[:], raw)
		}
		if edge := frame.GetEdge(); edge != nil {
			retainsDangling = retainsDangling || edge.GetNoEndpointCreation()
			hasSourceParts = hasSourceParts || edge.GetSourcePart() != 0
		}
		if header := frame.GetHeader(); header != nil && header.GetNamespaceFormat() == "" {
			vertexIndex, err = newReceiptVertexIndex(c.config.TempDir, c.config.Limits)
			if err != nil {
				return nil, fmt.Errorf("backup: create receipt Snapshot Vertex index: %w", err)
			}
		}
		if vertex := frame.GetVertex(); vertex != nil && vertexIndex != nil {
			if err := vertexIndex.add(vertex.GetVertex().GetKey()); err != nil {
				return nil, err
			}
		}
		frameCount++
		canonicalSpoolSize += recordBytes
		transportSize += uint64(len(raw))
	}
	if err := stream.Err(); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("backup: receive receipt Snapshot: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !state.sawHeader || !state.sawFooter {
		return nil, receiptSnapshotCollectError("stream ended before complete header/footer framing")
	}
	if err := spool.Sync(); err != nil {
		return nil, fmt.Errorf("backup: sync receipt Snapshot spool: %w", err)
	}
	if err := vertexIndex.seal(); err != nil {
		return nil, fmt.Errorf("backup: seal receipt Snapshot Vertex index: %w", err)
	}
	var digest [sha256.Size]byte
	received.Sum(digest[:0])
	bodyStart := 1 + state.originFrames + state.retirementFrames + state.activeReceipts + state.retiredReceipts
	// Replays verify this exact admitted frame count, including the separately
	// metered Origin frames. Raw offsets still refer to the whole wire spool.
	spoolLimits := c.config.Limits
	spoolLimits.MaxFrames = frameCount
	sealed := &sealedReceiptGraph{
		spool: spool, bodyStart: bodyStart, limits: spoolLimits,
		full:            receiptSpoolSection{size: canonicalSpoolSize, frames: frameCount, digest: digest},
		receipts:        receiptWriter.seal(),
		floors:          make(map[graphstore.FloorKind]receiptSpoolSection, len(floorWriters)),
		retainsDangling: retainsDangling,
		hasSourceParts:  hasSourceParts,
		vertices:        vertexIndex,
	}
	if state.retirementVerifier != nil {
		header := envelope[0].GetHeader()
		sealed.retirement = &sealedReceiptRetirement{
			section: header.GetRetiredD4Section(), cutoff: state.retirementCutoff, spool: retirementWriter.seal(),
		}
	}
	for kind, writer := range floorWriters {
		sealed.floors[kind] = writer.seal()
	}
	var wireHeader *pb.SnapshotHeader
	retiredConfig := c.config.ExpectedRetiredConfig
	retiredConfig.ClockHighWater = time.Time{}
	var capture dataruntime.ReceiptWholeStateCapture
	if nativeInstall {
		wireHeader = envelope[0].GetHeader()
		capture, err = dataruntime.DecodeSealedReceiptSnapshotWithOrigins(
			ctx, envelope, sealed.receiptRows, sealed, c.config.ExpectedPolicy, retiredConfig,
			c.config.TempDir, sealed.receipts.frames, state.originSpool, c.config.VerifyRelationshipKeys,
		)
	} else {
		frames := make([]*pb.SnapshotResponse, 0, int(frameCount))
		err = visitVerifiedReceiptSnapshotSpool(ctx, spool, sealed.full, c.config.Limits, 0, frameCount, func(_ uint64, raw []byte) error {
			frame, err := decodeReceiptSnapshotSpoolFrame(raw)
			if err == nil {
				frames = append(frames, frame)
			}
			return err
		})
		if err != nil {
			return nil, err
		}
		wireHeader = proto.CloneOf(frames[0].GetHeader())
		capture, err = dataruntime.DecodeOwnedReceiptSnapshotFrames(ctx, frames, c.config.ExpectedPolicy, retiredConfig)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errReceiptSnapshotCollect, err)
	}
	var retiredEpochs, retiredReceipts uint64
	if capture.RetiredSource != nil {
		_, retiredEpochs, retiredReceipts = capture.RetiredSource.Metadata()
	} else {
		retiredEpochs = uint64(len(capture.Retired.Epochs))
		for _, member := range capture.Retired.Epochs {
			count := uint64(len(member.State.Receipts))
			if count > c.config.Limits.MaxRetiredReceipts-retiredReceipts {
				return nil, receiptSnapshotCollectError("decoded retired receipt count exceeds limit")
			}
			retiredReceipts += count
		}
	}
	activeReceipts := uint64(len(capture.Receipts.Receipts))
	if capture.ActiveSource != nil {
		activeReceipts = capture.ActiveSource.Count()
	}
	if activeReceipts > c.config.Limits.MaxActiveReceipts ||
		retiredEpochs > c.config.Limits.MaxRetiredEpochs ||
		retiredReceipts > c.config.Limits.MaxRetiredReceipts ||
		capture.OriginCount() > c.config.Limits.MaxOrigins ||
		uint64(sealed.BodyCount()) > c.config.Limits.MaxGraphFrames {
		return nil, receiptSnapshotCollectError("decoded section count exceeds limit")
	}
	if !nativeInstall {
		if err := c.validateCapturedStage(ctx, capture); err != nil {
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := spool.Chmod(0o400); err != nil {
		return nil, fmt.Errorf("backup: protect receipt Snapshot spool: %w", err)
	}
	if _, err := spool.Seek(0, io.SeekStart); err != nil {
		return nil, fmt.Errorf("backup: rewind staged receipt Snapshot spool: %w", err)
	}

	// Graph payloads are replayed from the sealed spool. Drop every reference
	// to the body, including its backing array and the validation GraphCache.
	capture.Graph = []*pb.SnapshotResponse{capture.Graph[0], capture.Graph[len(capture.Graph)-1]}
	candidate := &ReceiptSnapshotCandidate{
		spool: spool,
		path:  spoolPath,
		metadata: ReceiptSnapshotCandidateMetadata{
			Header:      wireHeader,
			Policy:      capture.Policy,
			SpoolSHA256: digest,
			SpoolBytes:  canonicalSpoolSize,
		},
		capture: capture,
		sealed:  sealed,
		origins: state.originSpool,
		volume:  volume,
	}
	keepSpool = true
	return candidate, nil
}

func receiptSpoolFloorKind(frame *pb.SnapshotResponse) graphstore.FloorKind {
	switch frame.GetEntry().(type) {
	case *pb.SnapshotResponse_VertexCausalBarrier:
		return graphstore.VertexBarrier
	case *pb.SnapshotResponse_EdgeCausalBarrier:
		return graphstore.EdgeBarrier
	case *pb.SnapshotResponse_VertexTombstone:
		return graphstore.VertexTombstone
	case *pb.SnapshotResponse_EdgeTombstone:
		return graphstore.EdgeTombstone
	case *pb.SnapshotResponse_EdgeContributionTombstone:
		return graphstore.ContributionTombstone
	default:
		return 0
	}
}

func receiptSnapshotFrameBytes(
	stream ReceiptSnapshotStream,
	frame *pb.SnapshotResponse,
	maxFrameBytes uint64,
) ([]byte, error) {
	canonical, err := (proto.MarshalOptions{Deterministic: true}).Marshal(frame)
	if err != nil {
		return nil, receiptSnapshotCollectError("marshal frame: %v", err)
	}
	if exact, ok := stream.(ReceiptSnapshotWireStream); ok {
		wire := exact.ReceiptSnapshotWireBytes()
		if len(wire) == 0 {
			return nil, receiptSnapshotCollectError("wire stream omitted current frame bytes")
		}
		if uint64(len(wire)) > maxFrameBytes {
			return nil, receiptSnapshotCollectError("wire frame exceeds byte limit")
		}
		raw := bytes.Clone(wire)
		decoded := &pb.SnapshotResponse{}
		if err := validateReceiptSnapshotFrameWire(raw); err != nil {
			return nil, receiptSnapshotCollectError("invalid frame wire: %v", err)
		}
		if err := proto.Unmarshal(raw, decoded); err != nil || !proto.Equal(decoded, frame) {
			return nil, receiptSnapshotCollectError("wire frame differs from decoded message")
		}
		if !bytes.Equal(raw, canonical) {
			return nil, receiptSnapshotCollectError("wire frame is not canonically encoded")
		}
	}
	if err := validateReceiptSnapshotFrameWire(canonical); err != nil {
		return nil, receiptSnapshotCollectError("invalid frame wire: %v", err)
	}
	return canonical, nil
}

type receiptSnapshotCollectState struct {
	sawHeader          bool
	sawFooter          bool
	graphStarted       bool
	activeEpoch        mutationreceipt.Epoch
	activeReceipts     uint64
	retiredReceipts    uint64
	originSpool        *snapshotorigin.Spool
	originScratch      uint64
	originFrames       uint64
	originRowsLeft     uint64
	retirementVerifier *snapshotretirement.Verifier
	retirementCutoff   hlc.Timestamp
	retirementFrames   uint64
	retirementComplete bool
	graphFrames        uint64
	previousReceipt    mutationreceipt.ID
	havePreviousRow    bool

	remainingRetiredPolicies  []*pb.ReceiptPolicy
	materializedRetiredEpochs map[mutationreceipt.Epoch]struct{}
}

func (s *receiptSnapshotCollectState) declaresRetiredEpoch(epoch mutationreceipt.Epoch) bool {
	if s.materializedRetiredEpochs != nil {
		_, declared := s.materializedRetiredEpochs[epoch]
		return declared
	}
	for len(s.remainingRetiredPolicies) != 0 &&
		bytes.Compare(s.remainingRetiredPolicies[0].GetDeploymentEpoch(), epoch[:]) < 0 {
		s.remainingRetiredPolicies = s.remainingRetiredPolicies[1:]
	}
	return len(s.remainingRetiredPolicies) != 0 &&
		bytes.Equal(s.remainingRetiredPolicies[0].GetDeploymentEpoch(), epoch[:])
}

func (c *ReceiptSnapshotCollector) acceptReceiptSnapshotFrame(
	ctx context.Context,
	frame *pb.SnapshotResponse,
	frameIndex uint64,
	nativeInstall bool,
	spoolRemaining uint64,
	canonical *os.File,
	state *receiptSnapshotCollectState,
) error {
	if state.sawFooter {
		return receiptSnapshotCollectError("trailing frame after footer")
	}
	if header := frame.GetHeader(); header != nil {
		if frameIndex != 0 || state.sawHeader {
			return receiptSnapshotCollectError("duplicate or out-of-order header")
		}
		if header.GetFormat() != pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT {
			return receiptSnapshotCollectError("Snapshot format downgrade")
		}
		if header.GetGraphOriginSection() != nil {
			return receiptSnapshotCollectError("GraphOnly Origin section in Receipt Snapshot")
		}
		metadata := header.GetReceiptMetadata()
		if metadata == nil || metadata.GetActivePolicy() == nil {
			return receiptSnapshotCollectError("receipt metadata is missing")
		}
		if (metadata.GetOriginSection() != nil) != (header.GetRetiredD4Section() != nil) {
			return receiptSnapshotCollectError("retired D4 section must accompany counted Origins")
		}
		if section := metadata.GetOriginSection(); section != nil {
			if err := c.openReceiptSnapshotOrigins(ctx, header, section, nativeInstall, spoolRemaining, canonical, state); err != nil {
				return err
			}
			cutoff, _ := archiveHLC(header.GetCutoffHlc())
			verifier, err := snapshotretirement.NewVerifier(header.GetRetiredD4Section(), cutoff)
			if err != nil {
				return receiptSnapshotCollectError("%v", err)
			}
			state.retirementVerifier, state.retirementCutoff = verifier, cutoff
		} else if uint64(len(metadata.GetOriginCutoffs())) > c.config.Limits.MaxOrigins {
			return receiptSnapshotCollectError("origin count exceeds limit")
		}
		policies := metadata.GetRetiredPolicies()
		if uint64(len(policies)) > c.config.Limits.MaxRetiredEpochs {
			return receiptSnapshotCollectError("retired epoch count exceeds limit")
		}
		if !snapshotCollectorEpoch(metadata.GetActivePolicy().GetDeploymentEpoch(), &state.activeEpoch) {
			return receiptSnapshotCollectError("active receipt epoch is invalid")
		}
		if nativeInstall {
			state.remainingRetiredPolicies = policies
		} else {
			state.materializedRetiredEpochs = make(map[mutationreceipt.Epoch]struct{}, len(policies))
		}
		var previous mutationreceipt.Epoch
		for i, policy := range policies {
			var epoch mutationreceipt.Epoch
			if !snapshotCollectorEpoch(policy.GetDeploymentEpoch(), &epoch) ||
				epoch == state.activeEpoch {
				return receiptSnapshotCollectError("retired receipt epoch is invalid")
			}
			if nativeInstall {
				if i != 0 {
					switch bytes.Compare(previous[:], epoch[:]) {
					case 0:
						return receiptSnapshotCollectError("duplicate retired receipt epoch")
					case 1:
						return receiptSnapshotCollectError("retired receipt epochs are not in strict order")
					}
				}
				previous = epoch
			} else {
				if _, duplicate := state.materializedRetiredEpochs[epoch]; duplicate {
					return receiptSnapshotCollectError("duplicate retired receipt epoch")
				}
				state.materializedRetiredEpochs[epoch] = struct{}{}
			}
		}
		state.sawHeader = true
		return nil
	}
	if !state.sawHeader {
		return receiptSnapshotCollectError("body or footer before header")
	}
	if chunk := frame.GetOriginChunk(); chunk != nil {
		if state.originSpool == nil || state.originRowsLeft == 0 {
			return receiptSnapshotCollectError("Origin chunk outside counted header section")
		}
		if err := state.originSpool.Append(ctx, chunk.GetStart(), chunk.GetRows()); err != nil {
			return fmt.Errorf("%w: append Origin chunk: %w", errReceiptSnapshotCollect, err)
		}
		state.originFrames++
		state.originRowsLeft -= uint64(len(chunk.GetRows()) / snapshotorigin.RowBytes)
		if state.originRowsLeft == 0 {
			return sealReceiptSnapshotOrigins(ctx, state.originSpool)
		}
		return nil
	}
	if state.originRowsLeft != 0 {
		return receiptSnapshotCollectError("body or footer before complete Origin section")
	}
	if chunk := frame.GetRetiredD4Chunk(); chunk != nil {
		if state.retirementVerifier == nil || state.retirementComplete {
			return receiptSnapshotCollectError("retired D4 chunk outside its counted section")
		}
		if err := state.retirementVerifier.Append(chunk, nil); err != nil {
			return receiptSnapshotCollectError("%v", err)
		}
		state.retirementFrames++
		return nil
	}
	if state.retirementVerifier != nil && !state.retirementComplete {
		if err := state.retirementVerifier.Finish(); err != nil {
			return receiptSnapshotCollectError("%v", err)
		}
		state.retirementComplete = true
	}
	if frame.GetFooter() != nil {
		state.sawFooter = true
		return nil
	}
	if row := frame.GetReceipt(); row != nil {
		if state.graphStarted {
			return receiptSnapshotCollectError("receipt row follows graph data")
		}
		id, err := mutationreceipt.DecodeID(row.GetOperationId())
		if err != nil {
			return receiptSnapshotCollectError("receipt operation ID is invalid")
		}
		if state.havePreviousRow && bytes.Compare(state.previousReceipt[:], id[:]) >= 0 {
			return receiptSnapshotCollectError("receipt rows are not in strict epoch and ID order")
		}
		state.previousReceipt = id
		state.havePreviousRow = true
		epoch := snapshotCollectorReceiptEpoch(id)
		if epoch == state.activeEpoch {
			if state.activeReceipts == c.config.Limits.MaxActiveReceipts {
				return receiptSnapshotCollectError("active receipt count exceeds limit")
			}
			state.activeReceipts++
			return nil
		}
		if !state.declaresRetiredEpoch(epoch) {
			return receiptSnapshotCollectError("receipt row belongs to an undeclared epoch")
		}
		if state.retiredReceipts == c.config.Limits.MaxRetiredReceipts {
			return receiptSnapshotCollectError("retired receipt count exceeds limit")
		}
		state.retiredReceipts++
		return nil
	}
	state.graphStarted = true
	if state.graphFrames == c.config.Limits.MaxGraphFrames {
		return receiptSnapshotCollectError("graph frame count exceeds limit")
	}
	state.graphFrames++
	return nil
}

func (c *ReceiptSnapshotCollector) openReceiptSnapshotOrigins(
	ctx context.Context,
	header *pb.SnapshotHeader,
	section *pb.SnapshotOriginSection,
	nativeInstall bool,
	spoolRemaining uint64,
	canonical *os.File,
	state *receiptSnapshotCollectState,
) error {
	if !nativeInstall || header.GetNamespaceFormat() == "" {
		return receiptSnapshotCollectError("counted Origin section requires a native namespaced install")
	}
	if len(header.GetCutoffSeqPerOrigin()) != 0 || len(header.GetReceiptMetadata().GetOriginCutoffs()) != 0 {
		return receiptSnapshotCollectError("counted Origin section contains inline cutoffs")
	}
	count := section.GetCount()
	if count > c.config.Limits.MaxOrigins {
		return receiptSnapshotCollectError("origin count exceeds limit")
	}
	scratch, ok := snapshotorigin.StorageBytes(count)
	if !ok || scratch > spoolRemaining {
		return receiptSnapshotCollectError("Origin scratch exceeds canonical spool byte limit")
	}
	cutoff, ok := archiveHLC(header.GetCutoffHlc())
	if !ok {
		return receiptSnapshotCollectError("invalid counted Origin cutoff HLC")
	}
	budget := c.config.CanonicalSpoolVolumeBudget
	open := func() (*os.File, error) {
		file, err := c.openNativeSpool(c.config.TempDir, receiptSnapshotCountedOrigins)
		if err != nil {
			return nil, err
		}
		if budget == nil {
			if err := privatefile.CheckSameVolume(canonical, file); err != nil {
				return nil, errors.Join(err, file.Close())
			}
		}
		return file, nil
	}
	spool, err := snapshotorigin.NewEphemeralReceiptSpool(ctx, open, count, section.GetSha256(), cutoff, budget, canonical)
	if err != nil {
		return fmt.Errorf("%w: open Origin spool: %w", errReceiptSnapshotCollect, err)
	}
	state.originSpool = spool
	state.originScratch = scratch
	state.originRowsLeft = count
	if count == 0 {
		return sealReceiptSnapshotOrigins(ctx, spool)
	}
	return nil
}

func sealReceiptSnapshotOrigins(ctx context.Context, spool *snapshotorigin.Spool) error {
	if err := spool.Seal(ctx); err != nil {
		return fmt.Errorf("%w: seal Origin section: %w", errReceiptSnapshotCollect, err)
	}
	return nil
}

func snapshotCollectorEpoch(raw []byte, epoch *mutationreceipt.Epoch) bool {
	if len(raw) != len(*epoch) {
		return false
	}
	copy(epoch[:], raw)
	return *epoch != (mutationreceipt.Epoch{})
}

func snapshotCollectorReceiptEpoch(id mutationreceipt.ID) mutationreceipt.Epoch {
	var epoch mutationreceipt.Epoch
	raw := id.Bytes()
	copy(epoch[:], raw[1:17])
	return epoch
}

func receiptSnapshotFrameLimit(active, retired, graph uint64) (uint64, bool) {
	total := uint64(2)
	for _, count := range [...]uint64{active, retired, graph} {
		if count > ^uint64(0)-total {
			return 0, false
		}
		total += count
	}
	return total, true
}

func writeReceiptSnapshotSpool(file *os.File, chunks ...[]byte) error {
	for _, chunk := range chunks {
		for len(chunk) != 0 {
			n, err := file.Write(chunk)
			if err != nil {
				return fmt.Errorf("backup: write receipt Snapshot spool: %w", err)
			}
			if n == 0 {
				return fmt.Errorf("backup: write receipt Snapshot spool: %w", io.ErrShortWrite)
			}
			chunk = chunk[n:]
		}
	}
	return nil
}

const skippedReceiptSpoolChunkBytes = 4 << 10

// visitVerifiedReceiptSnapshotSpool checks the complete sealed section, but the
// visitor only borrows frames in [start, end). Callers keep visited state private
// until this returns successfully.
func visitVerifiedReceiptSnapshotSpool(
	ctx context.Context,
	spool io.ReadSeeker,
	section receiptSpoolSection,
	limits ReceiptSnapshotCollectorLimits,
	start, end uint64,
	visit func(uint64, []byte) error,
) error {
	if _, err := spool.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("backup: rewind receipt Snapshot spool: %w", err)
	}
	hash := sha256.New()
	reader := io.TeeReader(spool, hash)
	if start > end || end > section.frames ||
		section.frames > limits.MaxFrames || section.size > limits.MaxCanonicalSpoolBytes {
		return receiptSnapshotCollectError("invalid spool dimensions")
	}
	var raw, skipped []byte
	var prefix [4]byte
	var total uint64
	for index := range section.frames {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, err := io.ReadFull(reader, prefix[:]); err != nil {
			return receiptSnapshotCollectError("truncated frame prefix: %v", err)
		}
		size := uint64(binary.BigEndian.Uint32(prefix[:]))
		if size == 0 || size > limits.MaxFrameBytes ||
			size+4 > section.size-total {
			return receiptSnapshotCollectError("invalid spooled frame length")
		}
		if index < start || index >= end {
			if skipped == nil {
				skipped = make([]byte, skippedReceiptSpoolChunkBytes)
			}
			for remaining := size; remaining != 0; {
				if err := ctx.Err(); err != nil {
					return err
				}
				chunk := min(remaining, uint64(len(skipped)))
				if _, err := io.ReadFull(reader, skipped[:chunk]); err != nil {
					return receiptSnapshotCollectError("truncated frame: %v", err)
				}
				remaining -= chunk
			}
		} else {
			if uint64(cap(raw)) < size {
				capacity := min(limits.MaxFrameBytes, max(size, 2*uint64(cap(raw))))
				raw = make([]byte, size, capacity)
			}
			raw = raw[:size]
			if _, err := io.ReadFull(reader, raw); err != nil {
				return receiptSnapshotCollectError("truncated frame: %v", err)
			}
			if err := visit(index, raw); err != nil {
				return err
			}
		}
		total += size + 4
	}
	if total != section.size {
		return receiptSnapshotCollectError("canonical spool size changed")
	}
	var trailing [1]byte
	if n, err := reader.Read(trailing[:]); err != io.EOF || n != 0 {
		if err != nil {
			return receiptSnapshotCollectError("read trailing spool bytes: %v", err)
		}
		return receiptSnapshotCollectError("trailing spool bytes")
	}
	if !bytes.Equal(hash.Sum(nil), section.digest[:]) {
		return receiptSnapshotCollectError("canonical spool changed after validation")
	}
	return ctx.Err()
}

func equalReceiptSnapshotState(left, right mutationreceipt.Snapshot) bool {
	if len(left.Receipts) == 0 {
		left.Receipts = nil
	}
	if len(right.Receipts) == 0 {
		right.Receipts = nil
	}
	return reflect.DeepEqual(left, right)
}

func decodeReceiptSnapshotSpoolFrame(raw []byte) (*pb.SnapshotResponse, error) {
	if err := validateReceiptSnapshotFrameWire(raw); err != nil {
		return nil, receiptSnapshotCollectError("invalid spooled frame wire: %v", err)
	}
	frame := &pb.SnapshotResponse{}
	if err := proto.Unmarshal(raw, frame); err != nil {
		return nil, receiptSnapshotCollectError("decode spooled frame: %v", err)
	}
	if err := dataruntime.ValidateReceiptSnapshotFrame(frame); err != nil {
		return nil, receiptSnapshotCollectError("%v", err)
	}
	return frame, nil
}

func validateReceiptSnapshotFrameWire(raw []byte) error {
	return validateArchiveMessageWire(
		raw,
		(&pb.SnapshotResponse{}).ProtoReflect().Descriptor(),
		0,
	)
}

func (c *ReceiptSnapshotCollector) validateCapturedStage(
	ctx context.Context,
	capture dataruntime.ReceiptWholeStateCapture,
) error {
	archive := wholeStateArchive{
		Graph: capture.Graph, Receipts: capture.Receipts,
		Policy: capture.Policy, Origins: capture.Origins,
	}
	if err := validateWholeStateArchiveEncoding(ctx, archive); err != nil {
		return err
	}
	wholeState, err := stageCapturedReceiptWholeState(
		ctx,
		archive,
		c.config.ExpectedPolicy,
		c.config.DefaultTTL,
		c.config.ConfigureGraph,
	)
	if err != nil {
		return err
	}
	active, err := wholeState.receipts.Snapshot()
	if err != nil {
		return err
	}
	if !equalReceiptSnapshotState(active, capture.Receipts) {
		return receiptSnapshotCollectError("staged active receipts differ from validated stream")
	}
	if !slices.Equal(wholeState.origins, capture.Origins) || wholeState.policy != capture.Policy ||
		wholeState.cutoffLocalSeq != capture.Graph[0].GetHeader().GetCutoffLocalSeq() {
		return receiptSnapshotCollectError("staged cut differs from validated stream")
	}
	retiredConfig := c.config.ExpectedRetiredConfig
	retiredConfig.ClockHighWater = capture.Receipts.ClockHighWater()
	retired, err := mutationreceipt.NewRetiredCatalogFromSnapshot(retiredConfig, capture.Retired)
	if err != nil {
		return fmt.Errorf("backup: stage retired receipt catalog: %w", err)
	}
	canonical, err := retired.Snapshot(capture.Receipts.ClockHighWater())
	if err != nil {
		return fmt.Errorf("backup: snapshot staged retired receipt catalog: %w", err)
	}
	if !reflect.DeepEqual(canonical, capture.Retired) {
		return receiptSnapshotCollectError("staged retired receipt catalog is not lossless")
	}
	return nil
}

// Metadata returns an owned snapshot of the candidate's immutable cut.
func (c *ReceiptSnapshotCandidate) Metadata() ReceiptSnapshotCandidateMetadata {
	if c == nil {
		return ReceiptSnapshotCandidateMetadata{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	metadata := c.metadata
	if metadata.Header != nil {
		metadata.Header = proto.Clone(metadata.Header).(*pb.SnapshotHeader)
	}
	return metadata
}

// WriteSpool copies the canonical deterministic receipt frame spool without
// exposing its temporary path. The candidate remains reusable until Close.
func (c *ReceiptSnapshotCandidate) WriteSpool(w io.Writer) error {
	if c == nil || w == nil {
		return errors.New("backup: receipt Snapshot candidate or writer is nil")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.spool == nil {
		return errors.New("backup: receipt Snapshot candidate is closed")
	}
	if _, err := c.spool.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("backup: rewind receipt Snapshot candidate: %w", err)
	}
	n, err := io.CopyN(w, c.spool, int64(c.metadata.SpoolBytes))
	if err != nil {
		return fmt.Errorf("backup: copy receipt Snapshot candidate: %w", err)
	}
	if uint64(n) != c.metadata.SpoolBytes {
		return fmt.Errorf("backup: copy receipt Snapshot candidate: %w", io.ErrShortWrite)
	}
	_, seekErr := c.spool.Seek(0, io.SeekStart)
	if seekErr != nil {
		return fmt.Errorf("backup: rewind copied receipt Snapshot candidate: %w", seekErr)
	}
	return nil
}

// Close discards the detached candidate and removes its temporary spools.
func (c *ReceiptSnapshotCandidate) Close() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil
	}
	c.closed = true
	var err error
	if c.sealed != nil {
		err = c.sealed.vertices.close()
		c.sealed = nil
	}
	if c.origins != nil {
		err = errors.Join(err, c.origins.Close())
		c.origins = nil
	}
	if c.spool != nil {
		err = errors.Join(err, c.spool.Close())
		c.spool = nil
	}
	if c.path != "" {
		if removeErr := os.Remove(c.path); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			err = errors.Join(err, removeErr)
		}
		c.path = ""
	}
	c.volume.Release()
	c.volume = nil
	c.capture = dataruntime.ReceiptWholeStateCapture{}
	return err
}
