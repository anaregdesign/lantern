package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	"github.com/anaregdesign/lantern/core/storage/scratch"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/snapshotorigin"
	"github.com/anaregdesign/lantern/server/internal/snapshotretirement"
)

type receiptSnapshotTestStream struct {
	frames  []*pb.SnapshotResponse
	raw     [][]byte
	next    int
	current int
	err     error
	before  func(int)
}

// The assertions in this file inspect the detached Graph values. The native
// installer consumes the rewindable source without building this slice.
func (c *ReceiptSnapshotCandidate) takeCapture(ctx context.Context) (dataruntime.ReceiptWholeStateCapture, error) {
	capture, err := c.takeGraphSource(ctx)
	if err != nil {
		return dataruntime.ReceiptWholeStateCapture{}, err
	}
	graph := []*pb.SnapshotResponse{capture.Graph[0]}
	for frame, err := range capture.GraphSource.Body(ctx) {
		if err != nil {
			return dataruntime.ReceiptWholeStateCapture{}, err
		}
		graph = append(graph, frame)
	}
	capture.Graph = append(graph, capture.Graph[1])
	capture.GraphSource = nil
	return capture, nil
}

type receiptSnapshotDecodedTestStream struct {
	stream *receiptSnapshotTestStream
}

func (s *receiptSnapshotDecodedTestStream) Receive() bool {
	return s.stream.Receive()
}

func (s *receiptSnapshotDecodedTestStream) Msg() *pb.SnapshotResponse {
	return s.stream.Msg()
}

func (s *receiptSnapshotDecodedTestStream) Err() error {
	return s.stream.Err()
}

func (s *receiptSnapshotTestStream) Receive() bool {
	if s.before != nil {
		s.before(s.next)
	}
	if s.next >= len(s.frames) {
		return false
	}
	s.current = s.next
	s.next++
	return true
}

func (s *receiptSnapshotTestStream) Msg() *pb.SnapshotResponse {
	if s.current < 0 || s.current >= len(s.frames) {
		return nil
	}
	return s.frames[s.current]
}

func (s *receiptSnapshotTestStream) Err() error {
	if s.next < len(s.frames) {
		return nil
	}
	return s.err
}

func (s *receiptSnapshotTestStream) ReceiptSnapshotWireBytes() []byte {
	if s.current < 0 || s.current >= len(s.frames) {
		return nil
	}
	if s.current >= len(s.raw) {
		raw, _ := (proto.MarshalOptions{Deterministic: true}).Marshal(s.frames[s.current])
		return raw
	}
	return s.raw[s.current]
}

func receiptSnapshotCollectorFixture(
	t *testing.T,
) ([]*pb.SnapshotResponse, mutationreceipt.Config) {
	t.Helper()
	issued := time.Now().Add(-time.Minute).UTC()
	policy := mutationreceipt.Config{
		Epoch: mutationreceipt.Epoch{0x31}, Retention: time.Hour,
		MaxEntries: 16, MaxBytes: 1 << 20,
	}
	store, err := mutationreceipt.New(policy)
	if err != nil {
		t.Fatal(err)
	}
	id, err := mutationreceipt.NewID(policy.Epoch, issued, [24]byte{0x32})
	if err != nil {
		t.Fatal(err)
	}
	intent := mutationreceipt.Intent{
		ID: id, Group: mutationreceipt.GroupID{0x33}, Count: 1,
		Kind: mutationreceipt.AddEdge, Digest: mutationreceipt.IntentDigest([]byte("collector")),
		HasContrib: true, ContribID: mutationreceipt.ContribID{0x34},
		Resource: mutationreceipt.ResourceIdentity{Key: "tail", Head: "head"},
	}
	tx, err := store.Begin(issued)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Abort()
	if class, _, err := tx.Classify([]mutationreceipt.Intent{intent}); err != nil ||
		class != mutationreceipt.Fresh {
		t.Fatalf("Classify = (%v, %v)", class, err)
	}
	if err := tx.Reserve([][]byte{{0xde, 0xad}}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Stage(); err != nil {
		t.Fatal(err)
	}
	tx.Commit()
	state, err := store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	origin := hlc.NodeID{0x35}
	stamp := hlc.Timestamp{
		WallNs:  time.Now().Add(time.Minute).UnixNano(),
		Logical: 2,
		NodeID:  origin,
	}
	wireHLC := func() *pb.HLCTimestamp {
		return &pb.HLCTimestamp{
			WallNs: stamp.WallNs, Logical: stamp.Logical,
			NodeId: append([]byte(nil), stamp.NodeID[:]...),
		}
	}
	fingerprint := store.PolicyFingerprint()
	return []*pb.SnapshotResponse{
		{Entry: &pb.SnapshotResponse_Header{Header: &pb.SnapshotHeader{
			CutoffSeqPerOrigin: map[string]uint64{"35000000000000000000000000000000": 7},
			CutoffHlc:          wireHLC(),
			CutoffLocalSeq:     11,
			Format:             pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT,
			ReceiptMetadata: &pb.SnapshotReceiptMetadata{
				ActivePolicy: &pb.ReceiptPolicy{
					DeploymentEpoch: append([]byte(nil), policy.Epoch[:]...),
					Fingerprint:     append([]byte(nil), fingerprint[:]...),
					RetentionMs:     uint64(policy.Retention / time.Millisecond),
					MaxEntries:      uint64(policy.MaxEntries),
					MaxBytes:        policy.MaxBytes,
				},
				ClockHighWaterUnixMs: uint64(state.ClockHighWaterMillis),
				OriginCutoffs: []*pb.OriginState{{
					Origin:  append([]byte(nil), origin[:]...),
					LastSeq: 7,
					LastHlc: wireHLC(),
				}},
			},
		}}},
		{Entry: &pb.SnapshotResponse_Receipt{Receipt: &pb.SnapshotReceipt{
			OperationId:    state.Receipts[0].ID.Bytes(),
			LogicalCallId:  append([]byte(nil), state.Receipts[0].Group[:]...),
			ItemIndex:      state.Receipts[0].Index,
			ItemCount:      state.Receipts[0].Count,
			Kind:           pb.SnapshotReceiptKind_SNAPSHOT_RECEIPT_KIND_ADD_EDGE,
			IntentSha256:   append([]byte(nil), state.Receipts[0].Digest[:]...),
			DeadlineUnixMs: uint64(state.Receipts[0].DeadlineMillis),
			OriginalResult: append([]byte(nil), state.Receipts[0].Result...),
			Resource: &pb.SnapshotReceiptResource{
				LogicalKey: state.Receipts[0].Resource.Key, LogicalHead: state.Receipts[0].Resource.Head,
			},
			Contribution: &pb.SnapshotReceiptContribution{
				ContributionId: append([]byte(nil), state.Receipts[0].ContribID[:]...),
			},
		}}},
		{Entry: &pb.SnapshotResponse_Vertex{Vertex: &pb.SnapshotVertex{
			Vertex: &pb.Vertex{
				Key:   "head",
				Value: &pb.Vertex_Nil{Nil: true},
			}, Hlc: wireHLC(),
		}}},
		{Entry: &pb.SnapshotResponse_Vertex{Vertex: &pb.SnapshotVertex{
			Vertex: &pb.Vertex{
				Key:   "tail",
				Value: &pb.Vertex_Nil{Nil: true},
			}, Hlc: wireHLC(),
		}}},
		{Entry: &pb.SnapshotResponse_Edge{Edge: &pb.SnapshotEdge{
			Tail: "tail", Head: "head",
			Contributions: []*pb.SnapshotEdgeContribution{{
				Weight: 1.5, ContribId: append([]byte(nil), intent.ContribID[:]...),
				Hlc: wireHLC(),
			}},
		}}},
		{Entry: &pb.SnapshotResponse_Footer{Footer: &pb.SnapshotFooter{
			VertexCount: 2, EdgeCount: 1, ActiveReceiptCount: 1, OriginCount: 1,
		}}},
	}, policy
}

func receiptSnapshotCollectorFixtureWithContributionRemoval(
	t *testing.T,
) ([]*pb.SnapshotResponse, mutationreceipt.Config) {
	t.Helper()
	frames, policy := receiptSnapshotCollectorFixture(t)
	return addCollectorContributionRemoval(t, frames), policy
}

func addCollectorContributionRemoval(
	t *testing.T, frames []*pb.SnapshotResponse,
) []*pb.SnapshotResponse {
	t.Helper()
	frames = cloneReceiptSnapshotCollectorFrames(frames)
	removed := graphcache.ContribID{0x45}
	marker := &pb.SnapshotResponse{
		Entry: &pb.SnapshotResponse_EdgeContributionTombstone{
			EdgeContributionTombstone: &pb.SnapshotEdgeContributionTombstone{
				Tail: "tail", Head: "head", ContribId: removed[:],
				Hlc:        proto.Clone(frames[0].GetHeader().GetCutoffHlc()).(*pb.HLCTimestamp),
				Expiration: timestamppb.New(time.Now().Add(2 * time.Hour).UTC().Truncate(time.Millisecond)),
			},
		},
	}
	firstGraph := 1
	for frames[firstGraph].GetReceipt() != nil {
		firstGraph++
	}
	frames = append(frames[:firstGraph], append([]*pb.SnapshotResponse{marker}, frames[firstGraph:]...)...)
	frames[len(frames)-1].GetFooter().EdgeContributionTombstoneCount++
	return frames
}

func appendReceiptSnapshotTestRow(
	t *testing.T,
	store *mutationreceipt.Store,
	epoch mutationreceipt.Epoch,
	highWater time.Time,
	nonce byte,
) {
	t.Helper()
	id, err := mutationreceipt.NewID(epoch, highWater, [24]byte{nonce})
	if err != nil {
		t.Fatal(err)
	}
	intent := mutationreceipt.Intent{
		ID: id, Group: mutationreceipt.GroupID{nonce}, Count: 1,
		Kind:     mutationreceipt.PutVertex,
		Digest:   mutationreceipt.IntentDigest([]byte{nonce}),
		Resource: mutationreceipt.ResourceIdentity{Key: fmt.Sprintf("vertex-%02x", nonce)},
	}
	tx, err := store.Begin(highWater)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Abort()
	if class, _, err := tx.Classify([]mutationreceipt.Intent{intent}); err != nil ||
		class != mutationreceipt.Fresh {
		t.Fatalf("Classify test receipt = (%v, %v)", class, err)
	}
	if err := tx.Reserve([][]byte{{nonce}}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Stage(); err != nil {
		t.Fatal(err)
	}
	tx.Commit()
}

func receiptSnapshotCollectorFixtureWithTwoActive(
	t *testing.T,
) ([]*pb.SnapshotResponse, mutationreceipt.Config) {
	t.Helper()
	frames, policy := receiptSnapshotCollectorFixture(t)
	retiredConfig := mutationreceipt.RetiredCatalogConfig{
		ActiveEpoch: policy.Epoch, MaxEntries: policy.MaxEntries, MaxBytes: policy.MaxBytes,
	}
	capture, err := dataruntime.DecodeReceiptSnapshotFrames(frames, policy, retiredConfig)
	if err != nil {
		t.Fatal(err)
	}
	store, err := mutationreceipt.NewFromSnapshot(capture.Policy, capture.Receipts)
	if err != nil {
		t.Fatal(err)
	}
	appendReceiptSnapshotTestRow(
		t,
		store,
		policy.Epoch,
		capture.Receipts.ClockHighWater(),
		0x36,
	)
	capture.Receipts, err = store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	capture.Policy.ClockHighWater = capture.Receipts.ClockHighWater()
	capture.Retired.ClockHighWaterMillis = capture.Receipts.ClockHighWaterMillis
	frames, err = dataruntime.PrepareReceiptSnapshotFrames(capture, policy)
	if err != nil {
		t.Fatal(err)
	}
	return frames, policy
}

func receiptSnapshotCollectorFixtureWithRetired(
	t *testing.T,
) ([]*pb.SnapshotResponse, mutationreceipt.Config) {
	t.Helper()
	return receiptSnapshotCollectorFixtureWithRetiredRows(t, []byte{0x11, 0x21}, 1)
}

func receiptSnapshotCollectorFixtureWithRetiredRows(
	t *testing.T,
	epochs []byte,
	rowsPerEpoch byte,
) ([]*pb.SnapshotResponse, mutationreceipt.Config) {
	t.Helper()
	frames, policy := receiptSnapshotCollectorFixture(t)
	retiredConfig := mutationreceipt.RetiredCatalogConfig{
		ActiveEpoch: policy.Epoch, MaxEntries: policy.MaxEntries, MaxBytes: policy.MaxBytes,
	}
	capture, err := dataruntime.DecodeReceiptSnapshotFrames(frames, policy, retiredConfig)
	if err != nil {
		t.Fatal(err)
	}
	highWater := capture.Receipts.ClockHighWater()
	for _, first := range epochs {
		epoch := mutationreceipt.Epoch{first}
		memberPolicy := mutationreceipt.Config{
			Epoch: epoch, Retention: 2 * time.Hour,
			MaxEntries: 8, MaxBytes: 1 << 20, ClockHighWater: highWater,
		}
		store, err := mutationreceipt.New(memberPolicy)
		if err != nil {
			t.Fatal(err)
		}
		for i := range rowsPerEpoch {
			appendReceiptSnapshotTestRow(t, store, epoch, highWater, first+i+1)
		}
		state, err := store.Snapshot()
		if err != nil {
			t.Fatal(err)
		}
		capture.Retired.Epochs = append(capture.Retired.Epochs, mutationreceipt.RetiredEpochSnapshot{
			Policy: mutationreceipt.RetiredEpochPolicy{
				Epoch: epoch, Retention: memberPolicy.Retention,
				MaxEntries: memberPolicy.MaxEntries, MaxBytes: memberPolicy.MaxBytes,
			},
			State: state,
		})
	}
	frames, err = dataruntime.PrepareReceiptSnapshotFrames(capture, policy)
	if err != nil {
		t.Fatal(err)
	}
	return frames, policy
}

func cloneReceiptSnapshotCollectorFrames(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
	cloned := make([]*pb.SnapshotResponse, len(frames))
	for i, frame := range frames {
		if frame != nil {
			cloned[i] = proto.Clone(frame).(*pb.SnapshotResponse)
		}
	}
	return cloned
}

func receiptSnapshotCollectorLimits() ReceiptSnapshotCollectorLimits {
	return ReceiptSnapshotCollectorLimits{
		MaxFrameBytes:          1 << 20,
		MaxFrames:              34,
		MaxTransportBytes:      4 << 20,
		MaxCanonicalSpoolBytes: 4 << 20,
		MaxActiveReceipts:      8,
		MaxRetiredEpochs:       8,
		MaxRetiredReceipts:     8,
		MaxOrigins:             8,
		MaxGraphFrames:         16,
	}
}

func deriveReceiptSnapshotTestFrameLimit(limits *ReceiptSnapshotCollectorLimits) {
	limits.MaxFrames = 2 +
		limits.MaxActiveReceipts +
		limits.MaxRetiredReceipts +
		limits.MaxGraphFrames
}

func receiptSnapshotRetiredConfig(policy mutationreceipt.Config) mutationreceipt.RetiredCatalogConfig {
	return mutationreceipt.RetiredCatalogConfig{
		ActiveEpoch: policy.Epoch,
		MaxEntries:  policy.MaxEntries,
		MaxBytes:    policy.MaxBytes,
	}
}

func newReceiptSnapshotTestCollector(
	t *testing.T,
	dir string,
	policy mutationreceipt.Config,
	limits ReceiptSnapshotCollectorLimits,
) *ReceiptSnapshotCollector {
	t.Helper()
	collector, err := NewReceiptSnapshotCollector(ReceiptSnapshotCollectorConfig{
		TempDir: dir, Limits: limits, ExpectedPolicy: policy,
		ExpectedRetiredConfig: receiptSnapshotRetiredConfig(policy),
		DefaultTTL:            time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	return collector
}

func assertReceiptSnapshotTempDirEmpty(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("receipt Snapshot temporary artifacts remain: %+v", entries)
	}
}

func TestReceiptSnapshotCollectorReturnsCanonicalDetachedCandidate(t *testing.T) {
	frames, policy := receiptSnapshotCollectorFixture(t)
	dir := t.TempDir()
	collector := newReceiptSnapshotTestCollector(
		t, dir, policy, receiptSnapshotCollectorLimits(),
	)
	var stagedGraph *graphcache.GraphCache[string, *pb.Vertex]
	collector.config.ConfigureGraph = func(graph *graphcache.GraphCache[string, *pb.Vertex]) error {
		stagedGraph = graph
		return nil
	}
	candidate, err := collector.Collect(
		context.Background(),
		&receiptSnapshotTestStream{frames: frames, current: -1},
	)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := candidate.Close(); err != nil {
			t.Fatal(err)
		}
	}()

	metadata := candidate.Metadata()
	if metadata.Header.GetFormat() != pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT ||
		metadata.Header.GetCutoffLocalSeq() != 11 ||
		len(metadata.Header.GetReceiptMetadata().GetOriginCutoffs()) != 1 ||
		metadata.Policy.Epoch != policy.Epoch ||
		metadata.SpoolBytes == 0 ||
		metadata.SpoolSHA256 == ([sha256.Size]byte{}) {
		t.Fatalf("candidate metadata = %+v", metadata)
	}
	metadata.Header.CutoffLocalSeq++
	if candidate.Metadata().Header.GetCutoffLocalSeq() != 11 {
		t.Fatal("candidate metadata header aliases caller")
	}
	var first, second bytes.Buffer
	if err := candidate.WriteSpool(&first); err != nil {
		t.Fatal(err)
	}
	if err := candidate.WriteSpool(&second); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(first.Bytes(), second.Bytes()) ||
		sha256.Sum256(first.Bytes()) != candidate.Metadata().SpoolSHA256 {
		t.Fatal("candidate spool is not deterministic or digest-bound")
	}
	// A configurator can hold the validation graph. Neither it nor the input
	// stream may supply graph payloads to the eventual installation.
	vertex, ok := stagedGraph.GetVertex("head")
	if !ok {
		t.Fatal("validation graph omitted head")
	}
	vertex.Value = &pb.Vertex_String_{String_: "changed by configurator"}
	frames[2].GetVertex().GetVertex().Key = "changed by sender"
	if len(candidate.capture.Graph) != 2 || cap(candidate.capture.Graph) != 2 {
		t.Fatal("sealed candidate retained graph body frames")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := candidate.takeCapture(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled capture handoff: %v", err)
	}
	capture, err := candidate.takeCapture(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(capture.Receipts.Receipts) != 1 || len(capture.Origins) != 1 ||
		len(capture.Graph) != 5 || len(capture.Retired.Epochs) != 0 ||
		capture.Graph[0].GetHeader().GetReceiptMetadata() != nil ||
		capture.Graph[1].GetVertex().GetVertex().GetKey() != "head" ||
		!capture.Graph[1].GetVertex().GetVertex().GetNil() ||
		capture.Graph[len(capture.Graph)-1].GetFooter().GetActiveReceiptCount() != 0 {
		t.Fatalf("canonical candidate lost split state: %+v", capture)
	}
	if len(candidate.capture.Graph) != 0 {
		t.Fatal("candidate retained the transferred graph cut")
	}
	if _, err := candidate.takeCapture(t.Context()); err == nil {
		t.Fatal("candidate transferred the same capture twice")
	}
	if weight, _, ok := stagedGraph.GetEdgeDetail("tail", "head"); !ok || weight != 1.5 {
		t.Fatalf("staged graph edge = %v, %t", weight, ok)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
		t.Fatalf("successful candidate temp files = %v, %v", entries, err)
	}
	if err := candidate.Close(); err != nil {
		t.Fatal(err)
	}
	assertReceiptSnapshotTempDirEmpty(t, dir)
	if err := candidate.WriteSpool(io.Discard); err == nil {
		t.Fatal("closed candidate remained readable")
	}
}

func TestReceiptSnapshotCollectorStagesContributionRemoval(t *testing.T) {
	frames, policy := receiptSnapshotCollectorFixtureWithContributionRemoval(t)
	dir := t.TempDir()
	collector := newReceiptSnapshotTestCollector(t, dir, policy, receiptSnapshotCollectorLimits())
	var stagedGraph *graphcache.GraphCache[string, *pb.Vertex]
	collector.config.ConfigureGraph = func(graph *graphcache.GraphCache[string, *pb.Vertex]) error {
		stagedGraph = graph
		return nil
	}
	candidate, err := collector.Collect(
		t.Context(), &receiptSnapshotTestStream{frames: frames, current: -1},
	)
	if err != nil {
		t.Fatal(err)
	}
	defer func(closeOwned func() error) {
		if err := closeOwned(); err != nil {
			t.Errorf("close owned candidate.Close: %v", err)
		}
	}(candidate.Close)
	capture, err := candidate.takeCapture(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	marker := frames[2].GetEdgeContributionTombstone()
	if len(capture.Graph) != 6 ||
		!proto.Equal(capture.Graph[1].GetEdgeContributionTombstone(), marker) ||
		capture.Graph[len(capture.Graph)-1].GetFooter().GetEdgeContributionTombstoneCount() != 1 {
		t.Fatalf("candidate lost removal marker and count: %+v", capture.Graph)
	}
	staged := stagedGraph.SnapshotReplication().Tombstones.EdgeContributions
	if len(staged) != 1 || staged[0].ContribID != (graphcache.ContribID{0x45}) ||
		!staged[0].Expiration.Equal(marker.GetExpiration().AsTime()) {
		t.Fatalf("detached candidate lost per-ID D4 floor: %+v", staged)
	}
	if weight, _, ok := stagedGraph.GetEdgeDetail("tail", "head"); !ok || weight != 1.5 {
		t.Fatalf("staged survivor was removed: %v, %t", weight, ok)
	}
	if stagedGraph.AddEdgeWithExpirationContribHLC(
		"tail", "head", 9, time.Now().Add(time.Hour), graphcache.ContribID{0x45},
		hlc.Timestamp{WallNs: staged[0].HLC.WallNs + 1, NodeID: staged[0].HLC.NodeID},
	) {
		t.Fatal("detached candidate allowed a replay of the removed ID")
	}
}

func TestReceiptSnapshotCollectorCanonicalizesDecodedTransportMessages(t *testing.T) {
	frames, policy := receiptSnapshotCollectorFixture(t)
	dir := t.TempDir()
	collector := newReceiptSnapshotTestCollector(
		t, dir, policy, receiptSnapshotCollectorLimits(),
	)
	candidate, err := collector.Collect(
		context.Background(),
		&receiptSnapshotDecodedTestStream{stream: &receiptSnapshotTestStream{
			frames: cloneReceiptSnapshotCollectorFrames(frames), current: -1,
		}},
	)
	if err != nil {
		t.Fatal(err)
	}
	defer func(closeOwned func() error) {
		if err := closeOwned(); err != nil {
			t.Errorf("close owned candidate.Close: %v", err)
		}
	}(candidate.Close)
	var spool bytes.Buffer
	if err := candidate.WriteSpool(&spool); err != nil {
		t.Fatal(err)
	}
	if sha256.Sum256(spool.Bytes()) != candidate.Metadata().SpoolSHA256 {
		t.Fatal("decoded transport did not produce a digest-bound canonical spool")
	}
}

func TestReceiptSnapshotCollectorRetainsRetiredEvidence(t *testing.T) {
	frames, policy := receiptSnapshotCollectorFixtureWithRetired(t)
	dir := t.TempDir()
	collector := newReceiptSnapshotTestCollector(
		t, dir, policy, receiptSnapshotCollectorLimits(),
	)
	candidate, err := collector.Collect(
		context.Background(),
		&receiptSnapshotTestStream{frames: frames, current: -1},
	)
	if err != nil {
		t.Fatal(err)
	}
	defer func(closeOwned func() error) {
		if err := closeOwned(); err != nil {
			t.Errorf("close owned candidate.Close: %v", err)
		}
	}(candidate.Close)
	capture, err := candidate.takeCapture(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(capture.Retired.Epochs) != 2 {
		t.Fatalf("retired candidate = %+v", capture.Retired)
	}
	config := receiptSnapshotRetiredConfig(policy)
	config.ClockHighWater = capture.Receipts.ClockHighWater()
	retired, err := mutationreceipt.NewRetiredCatalogFromSnapshot(config, capture.Retired)
	if err != nil {
		t.Fatal(err)
	}
	row := capture.Retired.Epochs[0].State.Receipts[0]
	status, got, err := retired.Lookup(row.ID, capture.Receipts.ClockHighWater())
	if err != nil || status != mutationreceipt.Confirmed || !reflect.DeepEqual(got, row) {
		t.Fatalf("staged retired lookup = (%v, %+v, %v)", status, got, err)
	}
}

func TestReceiptSnapshotCollectorBorrowsOwnedRetiredPolicyBacking(t *testing.T) {
	for _, epochs := range [][]byte{{0x11, 0x51}, {0x11, 0x19, 0x21, 0x41, 0x51, 0x61}} {
		t.Run(fmt.Sprintf("%d retired epochs", len(epochs)), func(t *testing.T) {
			frames, policy := receiptSnapshotCollectorFixtureWithRetiredRows(t, epochs, 1)
			collector := newReceiptSnapshotTestCollector(t, t.TempDir(), policy, receiptSnapshotCollectorLimits())
			raw, err := (proto.MarshalOptions{Deterministic: true}).Marshal(frames[0])
			if err != nil {
				t.Fatal(err)
			}
			header, err := decodeReceiptSnapshotSpoolFrame(raw)
			if err != nil {
				t.Fatal(err)
			}
			var state receiptSnapshotCollectState
			if err := collector.acceptReceiptSnapshotFrame(t.Context(), header, 0, true, 0, nil, &state); err != nil {
				t.Fatal(err)
			}
			policies := header.GetHeader().GetReceiptMetadata().GetRetiredPolicies()
			if got := state.remainingRetiredPolicies; len(got) != len(epochs) ||
				&got[0] != &policies[0] || state.materializedRetiredEpochs != nil {
				t.Fatal("native membership did not reuse the owned header's policy backing")
			}
			for i, frame := range frames[1:] {
				if frame.GetReceipt() == nil {
					break
				}
				if err := collector.acceptReceiptSnapshotFrame(t.Context(), frame, uint64(i+1), true, 0, nil, &state); err != nil {
					t.Fatal(err)
				}
			}
			if got := state.remainingRetiredPolicies; len(got) != 1 ||
				&got[0] != &policies[len(policies)-1] || state.materializedRetiredEpochs != nil {
				t.Fatal("advancing native membership did not keep borrowing the same backing")
			}
			t.Logf("%d admitted retired policies: original policy backing at start and end; no extra membership map", len(policies))
		})
	}
}

func TestReceiptSnapshotCollectorAcceptsIndependentSectionMaxima(t *testing.T) {
	frames, policy := receiptSnapshotCollectorFixtureWithRetired(t)
	frames = addCollectorContributionRemoval(t, frames)
	header := frames[0].GetHeader()
	footer := frames[len(frames)-1].GetFooter()
	graphFrames := footer.GetVertexCount() +
		footer.GetEdgeCount() +
		footer.GetVertexCausalBarrierCount() +
		footer.GetEdgeCausalBarrierCount() +
		footer.GetVertexTombstoneCount() +
		footer.GetEdgeTombstoneCount() +
		footer.GetEdgeContributionTombstoneCount()
	limits := receiptSnapshotCollectorLimits()
	limits.MaxActiveReceipts = footer.GetActiveReceiptCount()
	limits.MaxRetiredEpochs = footer.GetRetiredEpochCount()
	limits.MaxRetiredReceipts = footer.GetRetiredReceiptCount()
	limits.MaxOrigins = footer.GetOriginCount()
	limits.MaxGraphFrames = graphFrames
	limits.MaxFrames = 2 +
		limits.MaxActiveReceipts +
		limits.MaxRetiredReceipts +
		limits.MaxGraphFrames

	dir := t.TempDir()
	collector := newReceiptSnapshotTestCollector(t, dir, policy, limits)
	candidate, err := collector.Collect(
		context.Background(),
		&receiptSnapshotTestStream{
			frames: cloneReceiptSnapshotCollectorFrames(frames), current: -1,
		},
	)
	if err != nil {
		t.Fatalf("collect exact independent maxima: %v", err)
	}
	defer func(closeOwned func() error) {
		if err := closeOwned(); err != nil {
			t.Errorf("close owned candidate.Close: %v", err)
		}
	}(candidate.Close)
	if candidate.Metadata().Header.GetCutoffLocalSeq() != header.GetCutoffLocalSeq() {
		t.Fatal("exact independent maxima changed the accepted candidate")
	}
}

func TestReceiptSnapshotCollectorLimitsCountContributionRemoval(t *testing.T) {
	frames, policy := receiptSnapshotCollectorFixtureWithContributionRemoval(t)
	limits := receiptSnapshotCollectorLimits()
	limits.MaxGraphFrames = 3 // Two vertices and one edge leave no room for the D4 marker.
	deriveReceiptSnapshotTestFrameLimit(&limits)
	dir := t.TempDir()
	collector := newReceiptSnapshotTestCollector(t, dir, policy, limits)
	candidate, err := collector.Collect(
		t.Context(), &receiptSnapshotTestStream{frames: frames, current: -1},
	)
	if err == nil || candidate != nil {
		if candidate != nil {
			_ = candidate.Close()
		}
		t.Fatalf("marker escaped graph frame limit: candidate=%p, err=%v", candidate, err)
	}
	assertReceiptSnapshotTempDirEmpty(t, dir)
}

func TestReceiptSnapshotCollectorRefusesForeignNamespaceBeforeWritingFrames(t *testing.T) {
	frames, policy := receiptSnapshotCollectorFixture(t)
	for _, namespace := range []string{"", "foreign"} {
		t.Run("namespace="+namespace, func(t *testing.T) {
			dir := t.TempDir()
			collector := newReceiptSnapshotTestCollector(t, dir, policy, receiptSnapshotCollectorLimits())
			collector.config.ExpectedNamespaceFormat = keyspace.Version
			budget := scratch.NewVolumeBudget(collector.config.Limits.MaxCanonicalSpoolBytes + 1<<20)
			collector.config.CanonicalSpoolVolumeBudget = budget
			input := cloneReceiptSnapshotCollectorFrames(frames)
			input[0].GetHeader().NamespaceFormat = namespace
			stream := &receiptSnapshotTestStream{frames: input, current: -1, before: func(index int) {
				if index > 0 {
					t.Fatal("foreign namespace reached a body frame")
				}
			}}
			if candidate, err := collector.collect(t.Context(), stream, true); candidate != nil ||
				!errors.Is(err, errReceiptSnapshotCollect) || !strings.Contains(err.Error(), "namespace format") {
				t.Fatalf("foreign Snapshot = %v/%v", candidate, err)
			}
			assertReceiptSnapshotTempDirEmpty(t, dir)
			if got := budget.Observe(); got != (scratch.VolumeObservation{}) {
				t.Fatalf("refusal retained canonical scratch: %+v", got)
			}
		})
	}
}

func TestReceiptSnapshotCollectorRejectsMalformedStreamsWithoutArtifacts(t *testing.T) {
	valid, policy := receiptSnapshotCollectorFixture(t)
	streamFailure := errors.New("injected receive failure")
	tests := []struct {
		name   string
		mutate func([]*pb.SnapshotResponse) []*pb.SnapshotResponse
		err    error
		policy func(mutationreceipt.Config) mutationreceipt.Config
	}{
		{"empty", func([]*pb.SnapshotResponse) []*pb.SnapshotResponse { return nil }, nil, nil},
		{"body before header", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			return frames[1:]
		}, nil, nil},
		{"missing footer", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			return frames[:len(frames)-1]
		}, nil, nil},
		{"duplicate header", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			return append(frames[:1], append([]*pb.SnapshotResponse{
				proto.Clone(frames[0]).(*pb.SnapshotResponse),
			}, frames[1:]...)...)
		}, nil, nil},
		{"duplicate footer", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			return append(frames, proto.Clone(frames[len(frames)-1]).(*pb.SnapshotResponse))
		}, nil, nil},
		{"trailing body", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			return append(frames, proto.Clone(frames[2]).(*pb.SnapshotResponse))
		}, nil, nil},
		{"format downgrade", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			frames[0].GetHeader().Format = pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1
			return frames
		}, nil, nil},
		{"removed numeric format", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			frames[0].GetHeader().Format = pb.SnapshotFormat(2)
			return frames
		}, nil, nil},
		{"missing receipt metadata", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			frames[0].GetHeader().ReceiptMetadata = nil
			return frames
		}, nil, nil},
		{"receipt after graph", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			frames[1], frames[2] = frames[2], frames[1]
			return frames
		}, nil, nil},
		{"footer count drift", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			frames[len(frames)-1].GetFooter().EdgeCount++
			return frames
		}, nil, nil},
		{"policy fingerprint drift", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			frames[0].GetHeader().GetReceiptMetadata().GetActivePolicy().Fingerprint[0] ^= 1
			return frames
		}, nil, nil},
		{"expected epoch mismatch", nil, nil, func(config mutationreceipt.Config) mutationreceipt.Config {
			config.Epoch[0] ^= 1
			return config
		}},
		{"expected policy mismatch", nil, nil, func(config mutationreceipt.Config) mutationreceipt.Config {
			config.MaxBytes++
			return config
		}},
		{"origin cutoff drift", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			frames[0].GetHeader().GetReceiptMetadata().GetOriginCutoffs()[0].LastSeq++
			return frames
		}, nil, nil},
		{"unknown graph origin", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			frames[2].GetVertex().GetHlc().NodeId[0] ^= 1
			return frames
		}, nil, nil},
		{"receipt digest length", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			frames[1].GetReceipt().IntentSha256 = []byte{1}
			return frames
		}, nil, nil},
		{"unknown field", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			frames[2].ProtoReflect().SetUnknown([]byte{0xa0, 0x06, 0x01})
			return frames
		}, nil, nil},
		{"typed nil frame", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			frames[2].Entry = (*pb.SnapshotResponse_Vertex)(nil)
			return frames
		}, nil, nil},
		{"typed nil vertex value", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			frames[2].GetVertex().GetVertex().Value = (*pb.Vertex_String_)(nil)
			return frames
		}, nil, nil},
		{"stream error", func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
			return frames[:2]
		}, streamFailure, nil},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			frames := cloneReceiptSnapshotCollectorFrames(valid)
			if test.mutate != nil {
				frames = test.mutate(frames)
			}
			expected := policy
			if test.policy != nil {
				expected = test.policy(expected)
			}
			dir := t.TempDir()
			collector := newReceiptSnapshotTestCollector(
				t, dir, expected, receiptSnapshotCollectorLimits(),
			)
			candidate, err := collector.Collect(context.Background(), &receiptSnapshotTestStream{
				frames: frames, current: -1, err: test.err,
			})
			if err == nil || candidate != nil {
				if candidate != nil {
					_ = candidate.Close()
				}
				t.Fatalf("malformed stream returned candidate=%p, err=%v", candidate, err)
			}
			if test.err != nil && !errors.Is(err, test.err) {
				t.Fatalf("stream error = %v, want %v", err, test.err)
			}
			assertReceiptSnapshotTempDirEmpty(t, dir)
		})
	}
}

func TestReceiptSnapshotCollectorRejectsWireAmbiguity(t *testing.T) {
	valid, policy := receiptSnapshotCollectorFixture(t)
	marshal := proto.MarshalOptions{Deterministic: true}
	raw := make([][]byte, len(valid))
	for i, frame := range valid {
		var err error
		raw[i], err = marshal.Marshal(frame)
		if err != nil {
			t.Fatal(err)
		}
	}
	tests := []struct {
		name   string
		mutate func([][]byte)
	}{
		{"duplicate oneof field", func(frames [][]byte) {
			frames[0] = append(bytes.Clone(frames[0]), frames[0]...)
		}},
		{"nonminimal field tag", func(frames [][]byte) {
			frames[0] = append([]byte{0x8a, 0x00}, frames[0][1:]...)
		}},
		{"wire message mismatch", func(frames [][]byte) {
			frames[0] = bytes.Clone(frames[0])
			frames[0][len(frames[0])-1] ^= 1
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			exact := make([][]byte, len(raw))
			for i := range raw {
				exact[i] = bytes.Clone(raw[i])
			}
			test.mutate(exact)
			dir := t.TempDir()
			collector := newReceiptSnapshotTestCollector(
				t, dir, policy, receiptSnapshotCollectorLimits(),
			)
			candidate, err := collector.Collect(context.Background(), &receiptSnapshotTestStream{
				frames:  cloneReceiptSnapshotCollectorFrames(valid),
				raw:     exact,
				current: -1,
			})
			if err == nil || candidate != nil {
				if candidate != nil {
					_ = candidate.Close()
				}
				t.Fatalf("ambiguous wire returned candidate=%p, err=%v", candidate, err)
			}
			assertReceiptSnapshotTempDirEmpty(t, dir)
		})
	}
}

func TestReceiptSnapshotCollectorEnforcesEveryBound(t *testing.T) {
	valid, policy := receiptSnapshotCollectorFixture(t)
	twoActive, _ := receiptSnapshotCollectorFixtureWithTwoActive(t)
	withRetired, _ := receiptSnapshotCollectorFixtureWithRetired(t)
	var maxCanonicalFrameBytes uint64
	for _, frame := range valid {
		if size := uint64(proto.Size(frame)); size > maxCanonicalFrameBytes {
			maxCanonicalFrameBytes = size
		}
	}
	tests := []struct {
		name   string
		frames func() []*pb.SnapshotResponse
		limits func(ReceiptSnapshotCollectorLimits) ReceiptSnapshotCollectorLimits
	}{
		{"frame bytes", func() []*pb.SnapshotResponse { return cloneReceiptSnapshotCollectorFrames(valid) }, func(l ReceiptSnapshotCollectorLimits) ReceiptSnapshotCollectorLimits {
			l.MaxFrameBytes = 8
			return l
		}},
		{"canonical spool bytes", func() []*pb.SnapshotResponse { return cloneReceiptSnapshotCollectorFrames(valid) }, func(l ReceiptSnapshotCollectorLimits) ReceiptSnapshotCollectorLimits {
			l.MaxFrameBytes = maxCanonicalFrameBytes
			l.MaxCanonicalSpoolBytes = maxCanonicalFrameBytes + 4
			return l
		}},
		{"active receipt count", func() []*pb.SnapshotResponse {
			return cloneReceiptSnapshotCollectorFrames(twoActive)
		}, func(l ReceiptSnapshotCollectorLimits) ReceiptSnapshotCollectorLimits {
			l.MaxActiveReceipts = 1
			deriveReceiptSnapshotTestFrameLimit(&l)
			return l
		}},
		{"retired epoch count", func() []*pb.SnapshotResponse {
			return cloneReceiptSnapshotCollectorFrames(withRetired)
		}, func(l ReceiptSnapshotCollectorLimits) ReceiptSnapshotCollectorLimits {
			l.MaxRetiredEpochs = 1
			return l
		}},
		{"retired receipt count", func() []*pb.SnapshotResponse {
			return cloneReceiptSnapshotCollectorFrames(withRetired)
		}, func(l ReceiptSnapshotCollectorLimits) ReceiptSnapshotCollectorLimits {
			l.MaxRetiredReceipts = 1
			deriveReceiptSnapshotTestFrameLimit(&l)
			return l
		}},
		{"origin count", func() []*pb.SnapshotResponse {
			frames := cloneReceiptSnapshotCollectorFrames(valid)
			metadata := frames[0].GetHeader().GetReceiptMetadata()
			second := proto.Clone(metadata.GetOriginCutoffs()[0]).(*pb.OriginState)
			second.Origin[0]++
			second.LastHlc.NodeId[0]++
			metadata.OriginCutoffs = append(metadata.OriginCutoffs, second)
			return frames
		}, func(l ReceiptSnapshotCollectorLimits) ReceiptSnapshotCollectorLimits {
			l.MaxOrigins = 1
			return l
		}},
		{"graph count", func() []*pb.SnapshotResponse { return cloneReceiptSnapshotCollectorFrames(valid) }, func(l ReceiptSnapshotCollectorLimits) ReceiptSnapshotCollectorLimits {
			l.MaxGraphFrames = 2
			deriveReceiptSnapshotTestFrameLimit(&l)
			return l
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			collector := newReceiptSnapshotTestCollector(
				t, dir, policy, test.limits(receiptSnapshotCollectorLimits()),
			)
			candidate, err := collector.Collect(context.Background(), &receiptSnapshotTestStream{
				frames: test.frames(), current: -1,
			})
			if err == nil || candidate != nil {
				if candidate != nil {
					_ = candidate.Close()
				}
				t.Fatalf("limit breach returned candidate=%p, err=%v", candidate, err)
			}
			assertReceiptSnapshotTempDirEmpty(t, dir)
		})
	}
}

func TestReceiptSnapshotCollectorCancellationCleansEveryPhase(t *testing.T) {
	valid, policy := receiptSnapshotCollectorFixture(t)
	for cancelAt := 0; cancelAt <= len(valid); cancelAt++ {
		t.Run("receive-"+strings.Repeat("x", cancelAt), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			dir := t.TempDir()
			collector := newReceiptSnapshotTestCollector(
				t, dir, policy, receiptSnapshotCollectorLimits(),
			)
			stream := &receiptSnapshotTestStream{
				frames:  cloneReceiptSnapshotCollectorFrames(valid),
				current: -1,
				before: func(index int) {
					if index == cancelAt {
						cancel()
					}
				},
			}
			candidate, err := collector.Collect(ctx, stream)
			if candidate != nil || !errors.Is(err, context.Canceled) {
				if candidate != nil {
					_ = candidate.Close()
				}
				t.Fatalf("cancellation returned candidate=%p, err=%v", candidate, err)
			}
			assertReceiptSnapshotTempDirEmpty(t, dir)
		})
	}

	ctx, cancel := context.WithCancel(context.Background())
	dir := t.TempDir()
	collector, err := NewReceiptSnapshotCollector(ReceiptSnapshotCollectorConfig{
		TempDir: dir, Limits: receiptSnapshotCollectorLimits(),
		ExpectedPolicy:        policy,
		ExpectedRetiredConfig: receiptSnapshotRetiredConfig(policy),
		DefaultTTL:            time.Hour,
		ConfigureGraph: func(*graphcache.GraphCache[string, *pb.Vertex]) error {
			cancel()
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := collector.Collect(ctx, &receiptSnapshotTestStream{
		frames: cloneReceiptSnapshotCollectorFrames(valid), current: -1,
	})
	if candidate != nil || !errors.Is(err, context.Canceled) {
		if candidate != nil {
			_ = candidate.Close()
		}
		t.Fatalf("stage cancellation returned candidate=%p, err=%v", candidate, err)
	}
	assertReceiptSnapshotTempDirEmpty(t, dir)
}

func TestNewReceiptSnapshotCollectorRejectsUnboundedConfiguration(t *testing.T) {
	_, policy := receiptSnapshotCollectorFixture(t)
	valid := ReceiptSnapshotCollectorConfig{
		TempDir: t.TempDir(), Limits: receiptSnapshotCollectorLimits(),
		ExpectedPolicy:        policy,
		ExpectedRetiredConfig: receiptSnapshotRetiredConfig(policy),
		DefaultTTL:            time.Hour,
	}
	tests := []struct {
		name   string
		mutate func(*ReceiptSnapshotCollectorConfig)
	}{
		{"temporary directory", func(c *ReceiptSnapshotCollectorConfig) { c.TempDir = "" }},
		{"frame bytes", func(c *ReceiptSnapshotCollectorConfig) { c.Limits.MaxFrameBytes = 0 }},
		{"frame count below derived limit", func(c *ReceiptSnapshotCollectorConfig) { c.Limits.MaxFrames-- }},
		{"frame count above derived limit", func(c *ReceiptSnapshotCollectorConfig) { c.Limits.MaxFrames++ }},
		{"derived frame count overflow", func(c *ReceiptSnapshotCollectorConfig) {
			c.Limits.MaxActiveReceipts = ^uint64(0)
		}},
		{"transport bytes", func(c *ReceiptSnapshotCollectorConfig) { c.Limits.MaxTransportBytes = 0 }},
		{"canonical spool bytes", func(c *ReceiptSnapshotCollectorConfig) {
			c.Limits.MaxCanonicalSpoolBytes = 0
		}},
		{"active receipts", func(c *ReceiptSnapshotCollectorConfig) { c.Limits.MaxActiveReceipts = 0 }},
		{"retired epochs", func(c *ReceiptSnapshotCollectorConfig) { c.Limits.MaxRetiredEpochs = 0 }},
		{"retired receipts", func(c *ReceiptSnapshotCollectorConfig) { c.Limits.MaxRetiredReceipts = 0 }},
		{"origins", func(c *ReceiptSnapshotCollectorConfig) { c.Limits.MaxOrigins = 0 }},
		{"graph frames", func(c *ReceiptSnapshotCollectorConfig) { c.Limits.MaxGraphFrames = 0 }},
		{"policy", func(c *ReceiptSnapshotCollectorConfig) { c.ExpectedPolicy.MaxBytes = 0 }},
		{"retired policy", func(c *ReceiptSnapshotCollectorConfig) {
			c.ExpectedRetiredConfig.MaxBytes = 0
		}},
		{"retired active epoch", func(c *ReceiptSnapshotCollectorConfig) {
			c.ExpectedRetiredConfig.ActiveEpoch[0]++
		}},
		{"default TTL", func(c *ReceiptSnapshotCollectorConfig) { c.DefaultTTL = 0 }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			config := valid
			test.mutate(&config)
			if collector, err := NewReceiptSnapshotCollector(config); err == nil || collector != nil {
				t.Fatalf("invalid config returned collector=%p, err=%v", collector, err)
			}
		})
	}
}

func TestReceiptSnapshotCandidateMetadataAndSpoolAreOwned(t *testing.T) {
	frames, policy := receiptSnapshotCollectorFixture(t)
	for i, value := range []byte{10, 20} {
		frames[i+2].GetVertex().GetVertex().Value = &pb.Vertex_Bytes{Bytes: bytes.Repeat([]byte{value}, 64)}
	}
	dir := t.TempDir()
	collector := newReceiptSnapshotTestCollector(
		t, dir, policy, receiptSnapshotCollectorLimits(),
	)
	candidate, err := collector.Collect(context.Background(), &receiptSnapshotTestStream{
		frames: frames, current: -1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func(closeOwned func() error) {
		if err := closeOwned(); err != nil {
			t.Errorf("close owned candidate.Close: %v", err)
		}
	}(candidate.Close)
	before := candidate.Metadata()
	frames[0].GetHeader().CutoffLocalSeq++
	frames[1].GetReceipt().OriginalResult[0] ^= 1
	frames[2].GetVertex().GetVertex().GetBytes()[0]++
	after := candidate.Metadata()
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("candidate metadata aliased stream: before=%+v after=%+v", before, after)
	}
	capture, err := candidate.takeCapture(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for i, value := range []byte{10, 20} {
		if got := capture.Graph[i+1].GetVertex().GetVertex().GetBytes(); !bytes.Equal(got, bytes.Repeat([]byte{value}, 64)) {
			t.Fatalf("graph frame %d aliased its input or another spool frame", i+1)
		}
	}
	if got := capture.Receipts.Receipts[0].Result; !bytes.Equal(got, []byte{0xde, 0xad}) {
		t.Fatalf("handed off receipt result = %x", got)
	}

}

func TestReceiptSnapshotCandidateRejectsSpoolTampering(t *testing.T) {
	frames, policy := receiptSnapshotCollectorFixture(t)
	for _, name := range []string{"receipt bytes", "footer bytes", "truncated", "trailing"} {
		t.Run(name, func(t *testing.T) {
			collector := newReceiptSnapshotTestCollector(t, t.TempDir(), policy, receiptSnapshotCollectorLimits())
			candidate, err := collector.Collect(t.Context(), &receiptSnapshotTestStream{frames: frames, current: -1})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := candidate.Close(); err != nil {
					t.Fatal(err)
				}
			})
			size := int64(candidate.metadata.SpoolBytes)
			switch name {
			case "receipt bytes":
				// The handoff uses the checked receipt cut without decoding this row
				// again. Replacing it with another valid frame must still fail.
				changed := proto.CloneOf(frames[1])
				changed.GetReceipt().OriginalResult[0] ^= 1
				raw, marshalErr := proto.MarshalOptions{Deterministic: true}.Marshal(changed)
				if marshalErr != nil {
					t.Fatal(marshalErr)
				}
				_, err = candidate.spool.WriteAt(raw, int64(4+proto.Size(frames[0])+4))
			case "footer bytes":
				_, err = candidate.spool.WriteAt([]byte{0xff}, size-1)
			case "truncated":
				err = candidate.spool.Truncate(size - 1)
			case "trailing":
				_, err = candidate.spool.WriteAt([]byte{0}, size)
			}
			if err != nil {
				t.Fatal(err)
			}
			capture, err := candidate.takeCapture(t.Context())
			if err == nil || len(capture.Graph) != 0 || len(capture.Receipts.Receipts) != 0 {
				t.Fatalf("tampering returned a cut: graph frames=%d receipts=%d err=%v", len(capture.Graph), len(capture.Receipts.Receipts), err)
			}
		})
	}
}

func TestVerifiedReceiptSnapshotSpoolReusesBoundedFrameStorage(t *testing.T) {
	const firstSize, lastSize = 100, 149
	var spool []byte
	for size := firstSize; size <= lastSize; size++ {
		spool = binary.BigEndian.AppendUint32(spool, uint32(size))
		spool = append(spool, bytes.Repeat([]byte{byte(size)}, size)...)
	}
	limits := ReceiptSnapshotCollectorLimits{
		MaxFrames: lastSize - firstSize + 1, MaxFrameBytes: lastSize, MaxCanonicalSpoolBytes: uint64(len(spool)),
	}
	storage := make(map[*byte]struct{})
	reader := bytes.NewReader(spool)
	section := receiptSpoolSection{size: uint64(len(spool)), frames: limits.MaxFrames, digest: sha256.Sum256(spool)}
	err := visitVerifiedReceiptSnapshotSpool(t.Context(), reader, section, limits, 0, section.frames, func(index uint64, frame []byte) error {
		size := firstSize + int(index)
		if len(frame) != size || cap(frame) > lastSize || frame[len(frame)-1] != byte(size) {
			t.Fatalf("frame %d: len=%d cap=%d", index, len(frame), cap(frame))
		}
		storage[&frame[0]] = struct{}{}
		return nil
	})
	if err != nil || len(storage) != 2 {
		t.Fatalf("visit returned %v with %d backing buffers, want two", err, len(storage))
	}
}

func TestReceiptSnapshotCollectorCountedOrigins(t *testing.T) {
	legacy, policy := receiptSnapshotCollectorFixture(t)
	header := legacy[0].GetHeader()
	header.NamespaceFormat = keyspace.Version
	first := header.GetReceiptMetadata().GetOriginCutoffs()[0]
	stamp, ok := archiveHLC(first.GetLastHlc())
	if !ok {
		t.Fatal("invalid fixture Origin cutoff")
	}
	second := stamp
	second.NodeID[0]++
	second.WallNs--
	rows := []snapshotorigin.Row{
		{Origin: stamp.NodeID, LastSeq: first.GetLastSeq(), LastHLC: stamp},
		{Origin: second.NodeID, LastSeq: 2, LastHLC: second},
	}
	legacy[2].GetVertex().Vertex.Key = "data:head"
	legacy[3].GetVertex().Vertex.Key = "data:tail"
	edge := legacy[4].GetEdge()
	edge.Head, edge.Tail, edge.NoEndpointCreation = "data:head", "data:tail", true
	legacy[len(legacy)-1].GetFooter().OriginCount = uint64(len(rows))
	header.CutoffSeqPerOrigin = nil
	metadata := header.GetReceiptMetadata()
	metadata.OriginCutoffs = nil
	rawRows := snapshotorigin.AppendRow(nil, rows[0])
	rawRows = snapshotorigin.AppendRow(rawRows, rows[1])
	digest := sha256.Sum256(rawRows)
	metadata.OriginSection = &pb.SnapshotOriginSection{Count: uint64(len(rows)), Sha256: digest[:]}
	emptyRetirement := sha256.Sum256(nil)
	header.RetiredD4Section = &pb.SnapshotRetiredD4Section{Sha256: emptyRetirement[:]}
	chunk := func(start uint64, raw []byte) *pb.SnapshotResponse {
		return &pb.SnapshotResponse{Entry: &pb.SnapshotResponse_OriginChunk{
			OriginChunk: &pb.SnapshotOriginChunk{Start: start, Rows: raw},
		}}
	}
	valid := slices.Insert(legacy, 1, chunk(0, rawRows[:snapshotorigin.RowBytes]), chunk(1, rawRows[snapshotorigin.RowBytes:]))
	limits := receiptSnapshotCollectorLimits()
	limits.MaxOrigins = uint64(len(rows))
	limits.MaxGraphFrames = 3
	limits.MaxActiveReceipts = 1
	limits.MaxRetiredReceipts = 1
	deriveReceiptSnapshotTestFrameLimit(&limits)
	limits.MaxFrameBytes = 0
	limits.MaxTransportBytes = 0
	for _, frame := range valid {
		size := uint64(proto.Size(frame))
		limits.MaxFrameBytes = max(limits.MaxFrameBytes, size)
		limits.MaxTransportBytes += size
	}
	originBytes, ok := snapshotorigin.StorageBytes(uint64(len(rows)))
	if !ok {
		t.Fatal("invalid fixture Origin scratch size")
	}
	limits.MaxCanonicalSpoolBytes = limits.MaxTransportBytes + 4*uint64(len(valid)) + originBytes

	t.Run("checked sections and custody at exact limits", func(t *testing.T) {
		dir := t.TempDir()
		collector := newReceiptSnapshotTestCollector(t, dir, policy, limits)
		open := collector.openNativeSpool
		var originFile *os.File
		collector.openNativeSpool = func(dir string, role receiptSnapshotSpoolRole) (*os.File, error) {
			file, err := open(dir, role)
			if role == receiptSnapshotCountedOrigins {
				originFile = file
			}
			return file, err
		}
		budget := scratch.NewVolumeBudget(8 << 20)
		collector.config.CanonicalSpoolVolumeBudget = budget
		directory, err := os.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = directory.Close() }()
		probe, err := budget.Reserve(t.Context(), directory, limits.MaxCanonicalSpoolBytes, 2)
		if err != nil {
			t.Fatal(err)
		}
		wantCharge := budget.Observe().AccountedBytes
		probe.Release()
		candidate, err := collector.collect(t.Context(), &receiptSnapshotTestStream{frames: valid, current: -1}, true)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = candidate.Close() })
		if originFile == nil || originFile == candidate.spool {
			t.Fatal("counted Origin did not obtain its own native receive descriptor")
		}
		meta := candidate.Metadata()
		if meta.SpoolBytes+originBytes != limits.MaxCanonicalSpoolBytes ||
			!proto.Equal(meta.Header.GetReceiptMetadata().GetOriginSection(), metadata.GetOriginSection()) {
			t.Fatalf("wrong canonical spool size or wire Origin descriptor: %d", meta.SpoolBytes)
		}
		capture, err := candidate.takeGraphSource(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if capture.OriginSource == nil || capture.OriginCount() != uint64(len(rows)) ||
			len(capture.Origins) != 0 || capture.ActiveSource == nil || capture.ActiveSource.Count() != 1 {
			t.Fatal("native handoff lost a section or materialized the Origin frontier")
		}
		var actual []snapshotorigin.Row
		for origin, err := range capture.OriginSource.Rows(t.Context()) {
			if err != nil {
				t.Fatal(err)
			}
			actual = append(actual, snapshotorigin.Row(origin))
		}
		if !slices.Equal(actual, rows) {
			t.Fatalf("Origin rows = %v, want %v", actual, rows)
		}
		var graph []*pb.SnapshotResponse
		for frame, err := range capture.GraphSource.Body(t.Context()) {
			if err != nil {
				t.Fatal(err)
			}
			graph = append(graph, frame)
		}
		if capture.GraphSource.BodyCount() != 3 || !slices.EqualFunc(graph, valid[4:7], func(a, b *pb.SnapshotResponse) bool {
			return proto.Equal(a, b)
		}) {
			t.Fatalf("malformed graph body: %v", graph)
		}
		if got := budget.Observe().AccountedBytes; got != wantCharge {
			t.Fatalf("open candidate charge = %d, want %d", got, wantCharge)
		}
		if err := candidate.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := originFile.Stat(); !errors.Is(err, os.ErrClosed) {
			t.Fatalf("closed candidate retained the counted Origin descriptor: %v", err)
		}
		if got := budget.Observe().AccountedBytes; got != 0 {
			t.Fatalf("closed candidate retained %d bytes of charge", got)
		}
		assertReceiptSnapshotTempDirEmpty(t, dir)
		var readErr error
		for _, readErr = range capture.OriginSource.Rows(t.Context()) {
			break
		}
		if readErr == nil {
			t.Fatal("closed candidate left the Origin reader usable")
		}
	})

	t.Run("native installer publishes the selected frontier", func(t *testing.T) {
		ctx := t.Context()
		installer, runtime := newReceiptSnapshotInstallerFixture(t, valid, limits)
		result, err := installer.Install(ctx, &receiptSnapshotTestStream{frames: valid, current: -1})
		if err != nil {
			t.Fatal(err)
		}
		if result.Graph.Vertices != 2 || result.Graph.Edges != 1 ||
			!proto.Equal(result.Header.GetReceiptMetadata().GetOriginSection(), metadata.GetOriginSection()) {
			t.Fatalf("selected result = %+v", result)
		}
		status, err := runtime.Replication().PeerStatus(ctx, &pb.PeerStatusRequest{NamespaceFormat: keyspace.Version})
		if err != nil || len(status.GetOrigins()) != len(rows) {
			t.Fatalf("selected frontier = %v, %v", status, err)
		}
		for i, row := range status.GetOrigins() {
			history, ok := archiveHLC(row.GetLastHlc())
			if !ok || !bytes.Equal(row.GetOrigin(), rows[i].Origin[:]) ||
				row.GetLastSeq() != rows[i].LastSeq || history != rows[i].LastHLC {
				t.Fatalf("selected Origin row = %v, want %+v", row, rows[i])
			}
		}
		files, err := os.ReadDir(installer.collector.config.TempDir)
		if err != nil {
			t.Fatal(err)
		}
		for _, file := range files {
			if strings.HasPrefix(file.Name(), "lantern-snapshot-origins-") ||
				strings.HasPrefix(file.Name(), ".lantern-receipt-snapshot-") {
				t.Fatalf("native installation leaked scratch: %q", file.Name())
			}
		}
	})

	t.Run("selects verified retirement with the graph", func(t *testing.T) {
		ctx := t.Context()
		cell := graphstore.RetiredD4Cell{Family: graphstore.VertexTombstone, Bucket: 7, HLC: stamp}
		raw, err := (snapshotretirement.Cell{Family: snapshotretirement.VertexD4, Bucket: cell.Bucket, HLC: cell.HLC}).AppendBinary(nil)
		if err != nil {
			t.Fatal(err)
		}
		frames := cloneReceiptSnapshotCollectorFrames(valid)
		sum := sha256.Sum256(raw)
		frames[0].GetHeader().RetiredD4Section = &pb.SnapshotRetiredD4Section{Count: 1, Sha256: sum[:]}
		frames = slices.Insert(frames, 3, &pb.SnapshotResponse{Entry: &pb.SnapshotResponse_RetiredD4Chunk{
			RetiredD4Chunk: &pb.SnapshotRetiredD4Chunk{Rows: raw},
		}})
		installer, runtime := newReceiptSnapshotInstallerFixture(t, frames, receiptSnapshotCollectorLimits())
		db := runtime.GraphStore()
		before := db.CommittedRevision()
		corrupt := cloneReceiptSnapshotCollectorFrames(frames)
		corrupt[0].GetHeader().RetiredD4Section.Sha256[0] ^= 1
		if _, err := installer.Install(ctx, &receiptSnapshotTestStream{frames: corrupt, current: -1}); err == nil {
			t.Fatal("selected a Receipt Snapshot with an invalid retired D4 digest")
		}
		if db.CommittedRevision() != before {
			t.Fatal("rejected retirement advanced the selected cut")
		}
		if _, err := installer.Install(ctx, &receiptSnapshotTestStream{frames: frames, current: -1}); err != nil {
			t.Fatal(err)
		}
		if err := db.WithReadView(func(view *graphstore.ReadView) error {
			var got []graphstore.RetiredD4Cell
			for row, err := range view.Rows().RetiredD4Cells(ctx) {
				if err != nil {
					return err
				}
				got = append(got, row)
			}
			if view.Revision == before || !slices.Equal(got, []graphstore.RetiredD4Cell{cell}) {
				t.Fatalf("retirement did not select with the new Receipt Graph: %v", got)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("empty Origin section seals without chunks", func(t *testing.T) {
		dir := t.TempDir()
		empty := proto.CloneOf(valid[0])
		empty.GetHeader().CutoffLocalSeq = 0
		emptyDigest := sha256.Sum256(nil)
		empty.GetHeader().GetReceiptMetadata().OriginSection = &pb.SnapshotOriginSection{Sha256: emptyDigest[:]}
		frames := []*pb.SnapshotResponse{empty, {Entry: &pb.SnapshotResponse_Footer{Footer: &pb.SnapshotFooter{}}}}
		collector := newReceiptSnapshotTestCollector(t, dir, policy, receiptSnapshotCollectorLimits())
		candidate, err := collector.collect(t.Context(), &receiptSnapshotTestStream{frames: frames, current: -1}, true)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = candidate.Close() })
		capture, err := candidate.takeGraphSource(t.Context())
		if err != nil || capture.OriginSource == nil || capture.OriginCount() != 0 || capture.GraphSource.BodyCount() != 0 {
			t.Fatalf("empty counted capture = %+v, %v", capture, err)
		}
		if err := candidate.Close(); err != nil {
			t.Fatal(err)
		}
		assertReceiptSnapshotTempDirEmpty(t, dir)
	})

	for _, name := range []string{
		"absent descriptor", "inline frontier", "chunk moved after receipt", "chunk after footer",
		"ordinal gap", "row order", "duplicate Origin", "empty chunk", "partial row", "malformed digest", "wrong digest",
		"short Origin section", "excess rows", "declared Origin limit", "footer Origin count",
		"noncanonical wire", "scratch plus raw byte limit", "transport byte limit",
		"canceled after chunk", "dropped after chunk", "detached archive",
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			frames := cloneReceiptSnapshotCollectorFrames(valid)
			stream := &receiptSnapshotTestStream{current: -1}
			tight := limits
			tight.MaxTransportBytes = 4 << 20
			tight.MaxCanonicalSpoolBytes = 4 << 20
			meta := frames[0].GetHeader().GetReceiptMetadata()
			section := meta.GetOriginSection()
			native := true
			switch name {
			case "absent descriptor":
				meta.OriginSection = nil
			case "inline frontier":
				frames[0].GetHeader().CutoffSeqPerOrigin = map[string]uint64{"35000000000000000000000000000000": 7}
			case "chunk moved after receipt":
				frames[2], frames[3] = frames[3], frames[2]
			case "chunk after footer":
				frames = append(frames, proto.CloneOf(frames[2]))
			case "ordinal gap":
				frames[2].GetOriginChunk().Start++
			case "row order":
				frames[1].GetOriginChunk().Rows, frames[2].GetOriginChunk().Rows = frames[2].GetOriginChunk().Rows, frames[1].GetOriginChunk().Rows
			case "duplicate Origin":
				frames[2].GetOriginChunk().Rows = frames[1].GetOriginChunk().Rows
			case "empty chunk":
				frames[2].GetOriginChunk().Rows = nil
			case "partial row":
				part := frames[2].GetOriginChunk()
				part.Rows = part.Rows[:len(part.Rows)-1]
			case "malformed digest":
				section.Sha256 = section.Sha256[:sha256.Size-1]
			case "wrong digest":
				section.Sha256[0] ^= 1
			case "short Origin section":
				frames = slices.Delete(frames, 2, 3)
			case "excess rows":
				section.Count--
			case "declared Origin limit":
				tight.MaxOrigins--
			case "footer Origin count":
				frames[len(frames)-1].GetFooter().OriginCount--
			case "noncanonical wire":
				wire := proto.MarshalOptions{Deterministic: true}
				header, err := wire.Marshal(frames[0])
				if err != nil {
					t.Fatal(err)
				}
				chunk, err := wire.Marshal(frames[1].GetOriginChunk())
				if err != nil {
					t.Fatal(err)
				}
				start := protowire.AppendVarint(protowire.AppendTag(nil, 1, protowire.VarintType), 0)
				raw := protowire.AppendBytes(protowire.AppendTag(nil, 11, protowire.BytesType), append(start, chunk...))
				stream.raw = [][]byte{header, raw}
			case "scratch plus raw byte limit":
				tight.MaxCanonicalSpoolBytes = limits.MaxCanonicalSpoolBytes - 1
			case "transport byte limit":
				tight.MaxTransportBytes = limits.MaxTransportBytes - 1
			case "canceled after chunk":
				stream.before = func(i int) {
					if i == 2 {
						cancel()
					}
				}
			case "dropped after chunk":
				frames, stream.err = frames[:2], io.ErrUnexpectedEOF
			case "detached archive":
				native = false
			}
			// Malformed encodings get enough frame space to reach their
			// structural check. The two aggregate limit cases use the exact caps.
			if name != "transport byte limit" && name != "scratch plus raw byte limit" {
				tight.MaxFrameBytes = 1 << 20
			}
			stream.frames = frames
			collector := newReceiptSnapshotTestCollector(t, dir, policy, tight)
			candidate, err := collector.collect(ctx, stream, native)
			if err == nil || candidate != nil {
				_ = candidate.Close()
				t.Fatal("invalid Origin section produced a candidate")
			}
			switch name {
			case "wrong digest":
				if stream.next != 3 || !errors.Is(err, snapshotorigin.ErrInvalid) {
					t.Fatalf("failed digest must stop before receiving the Receipt body: frame %d, %v", stream.next, err)
				}
			case "scratch plus raw byte limit":
				if !strings.Contains(err.Error(), "canonical spool byte limit") {
					t.Fatalf("expected raw and scratch to exhaust shared spool budget: %v", err)
				}
			case "transport byte limit":
				if !strings.Contains(err.Error(), "transport byte limit") {
					t.Fatalf("expected transport limit to fail independently: %v", err)
				}
			case "canceled after chunk":
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("cancellation = %v", err)
				}
			}
			assertReceiptSnapshotTempDirEmpty(t, dir)
		})
	}
}

func TestReceiptSnapshotCollectorHoldsCanonicalSpoolVolumeUntilCandidateCloses(t *testing.T) {
	frames, policy := receiptSnapshotCollectorFixture(t)
	directory := t.TempDir()
	collector := newReceiptSnapshotTestCollector(t, directory, policy, receiptSnapshotCollectorLimits())
	owner := scratch.NewVolumeBudget(8 << 20)
	collector.config.CanonicalSpoolVolumeBudget = owner
	other, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Close() }()

	reserveOther := func() (*scratch.VolumeLease, error) {
		return owner.Reserve(t.Context(), other, 5<<20, 1)
	}
	active, err := reserveOther()
	if err != nil {
		t.Fatal(err)
	}
	defer active.Release()
	stream := &receiptSnapshotTestStream{frames: frames, current: -1, before: func(int) {
		t.Fatal("Snapshot consumed payload before volume admission")
	}}
	if candidate, err := collector.collect(t.Context(), stream, true); candidate != nil || !errors.Is(err, scratch.ErrVolumeBudget) {
		t.Fatalf("concurrent scratch admission = %v, %v", candidate, err)
	}
	assertReceiptSnapshotTempDirEmpty(t, directory)
	active.Release()

	stream = &receiptSnapshotTestStream{frames: frames, current: -1}
	candidate, err := collector.collect(t.Context(), stream, true)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = candidate.Close() }()
	if candidate.path != "" || candidate.Metadata().SpoolBytes == 0 {
		t.Fatal("the candidate did not retain an anonymous canonical spool")
	}
	if lease, err := reserveOther(); !errors.Is(err, scratch.ErrVolumeBudget) {
		lease.Release()
		t.Fatalf("sealed candidate released its scratch reservation early: %v", err)
	}
	if err := candidate.Close(); err != nil {
		t.Fatal(err)
	}
	released, err := reserveOther()
	if err != nil {
		t.Fatalf("closed candidate did not return scratch space: %v", err)
	}
	released.Release()
	assertReceiptSnapshotTempDirEmpty(t, directory)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stream = &receiptSnapshotTestStream{frames: frames, current: -1, before: func(index int) {
		if index == 1 {
			cancel()
		}
	}}
	if candidate, err := collector.collect(ctx, stream, true); candidate != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled collection = %v, %v", candidate, err)
	}
	released, err = reserveOther()
	if err != nil {
		t.Fatalf("canceled collection retained its scratch reservation: %v", err)
	}
	released.Release()
	assertReceiptSnapshotTempDirEmpty(t, directory)
}
