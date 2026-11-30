package backup

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/replication"
	"google.golang.org/protobuf/proto"
)

func newReceiptSnapshotInstallerFixture(
	t *testing.T,
	frames []*pb.SnapshotResponse,
	limits ReceiptSnapshotCollectorLimits,
) (*ReceiptSnapshotInstaller, *dataruntime.ServingRuntime) {
	t.Helper()
	policy := receiptSnapshotPolicyFromHeader(t, frames[0].GetHeader())
	dir := t.TempDir()
	configureGraph := func(graph *graphcache.GraphCache[string, *pb.Vertex]) error {
		graphcache.EnablePrefixIndex(graph)
		return nil
	}
	config := dataruntime.ReceiptDatabaseConfig{
		Path:           filepath.Join(dir, "graph"),
		Receipt:        policy,
		Log:            mutationlog.Options{Capacity: 8, SubscriberBuffer: 2},
		DefaultTTL:     time.Hour,
		ConfigureGraph: configureGraph,
		NodeID:         hlc.NodeID{0x71},
		Now:            policy.ClockHighWater,
		BaselineCodec:  ReceiptBaselineCodec{},
	}
	runtime, err := dataruntime.OpenReceiptDatabase(t.Context(), config, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.Close() })
	primary := runtime.Executor().WithTombstoneTTL(time.Hour)
	replicationService := runtime.Replication()
	if err := runtime.CertifyInstallation(primary, replicationService); err != nil {
		t.Fatal(err)
	}
	collector, err := NewReceiptSnapshotCollector(ReceiptSnapshotCollectorConfig{
		TempDir: dir, Limits: limits, ExpectedPolicy: policy,
		ExpectedRetiredConfig: receiptSnapshotRetiredConfig(policy),
		DefaultTTL:            time.Hour,
		ConfigureGraph:        configureGraph,
	})
	if err != nil {
		t.Fatal(err)
	}
	installer, err := NewReceiptSnapshotInstaller(collector, primary, nil)
	if err != nil {
		t.Fatal(err)
	}
	return installer, runtime
}

func receiptSnapshotPolicyFromHeader(t *testing.T, header *pb.SnapshotHeader) mutationreceipt.Config {
	t.Helper()
	metadata := header.GetReceiptMetadata()
	wire := metadata.GetActivePolicy()
	var epoch mutationreceipt.Epoch
	copy(epoch[:], wire.GetDeploymentEpoch())
	return mutationreceipt.Config{
		Epoch:          epoch,
		Retention:      time.Duration(wire.GetRetentionMs()) * time.Millisecond,
		MaxEntries:     int(wire.GetMaxEntries()),
		MaxBytes:       wire.GetMaxBytes(),
		ClockHighWater: time.UnixMilli(int64(metadata.GetClockHighWaterUnixMs())),
	}
}

func TestReceiptSnapshotInstallerPublishesOnlyCompleteReceipt(t *testing.T) {
	frames, _ := receiptSnapshotCollectorFixture(t)
	installer, runtime := newReceiptSnapshotInstallerFixture(
		t, frames, receiptSnapshotCollectorLimits(),
	)
	if got := installer.RequiredFormat(); got != pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT ||
		!installer.CompatibleFormat(got) ||
		installer.CompatibleFormat(pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1) {
		t.Fatalf("format policy = %v", got)
	}

	result, err := installer.Install(
		context.Background(),
		&receiptSnapshotTestStream{frames: frames, current: -1},
	)
	if err != nil {
		t.Fatal(err)
	}
	if result.Header.GetFormat() != pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT ||
		result.Graph.Vertices != 2 || result.Graph.Edges != 1 {
		t.Fatalf("install result = %+v", result)
	}
	if got, _, ok := runtime.GraphCache().GetEdgeDetail("tail", "head"); !ok || got != 1.5 {
		t.Fatalf("installed edge = %v, %t", got, ok)
	}
	if length, _, evicted := runtime.MutationLogStats(); length != 0 || evicted != 1 {
		t.Fatalf("post-install log = len %d evicted %d, want 0 and 1", length, evicted)
	}
}

func TestReceiptSnapshotInstallerPublishesContributionRemoval(t *testing.T) {
	frames, _ := receiptSnapshotCollectorFixtureWithContributionRemoval(t)
	installer, runtime := newReceiptSnapshotInstallerFixture(
		t, frames, receiptSnapshotCollectorLimits(),
	)
	result, err := installer.Install(
		t.Context(), &receiptSnapshotTestStream{frames: frames, current: -1},
	)
	if err != nil {
		t.Fatal(err)
	}
	if result.Graph.EdgeContributionTombstones != 1 {
		t.Fatalf("installed graph counts = %+v", result.Graph)
	}
	marker := runtime.GraphCache().SnapshotReplication().Tombstones.EdgeContributions
	if len(marker) != 1 || marker[0].ContribID != (graphcache.ContribID{0x45}) {
		t.Fatalf("published graph dropped per-ID floor: %+v", marker)
	}
	if got, _, ok := runtime.GraphCache().GetEdgeDetail("tail", "head"); !ok || got != 1.5 {
		t.Fatalf("surviving Add after publication = %v, %t", got, ok)
	}
	if runtime.GraphCache().AddEdgeWithExpirationContribHLC(
		"tail", "head", 9, time.Now().Add(time.Hour), marker[0].ContribID,
		hlc.Timestamp{WallNs: marker[0].HLC.WallNs + 1, NodeID: marker[0].HLC.NodeID},
	) {
		t.Fatal("published graph allowed a replay of the removed ID")
	}
}

type consumingReceiptInstallTarget struct{ ReceiptSnapshotInstallTarget }

func (t consumingReceiptInstallTarget) InstallOwnedReceiptBaseline(ctx context.Context, capture dataruntime.ReceiptWholeStateCapture) error {
	err := t.ReceiptSnapshotInstallTarget.InstallOwnedReceiptBaseline(ctx, capture)
	clear(capture.Graph)
	return err
}

func TestReceiptSnapshotInstallerReturnsVerifiedCountsAfterHandoff(t *testing.T) {
	frames, _ := receiptSnapshotCollectorFixtureWithContributionRemoval(t)
	installer, _ := newReceiptSnapshotInstallerFixture(t, frames, receiptSnapshotCollectorLimits())
	installer.target = consumingReceiptInstallTarget{installer.target}
	result, err := installer.Install(t.Context(), &receiptSnapshotTestStream{frames: frames, current: -1})
	if err != nil {
		t.Fatal(err)
	}
	if result.Graph.Vertices != 2 || result.Graph.Edges != 1 || result.Graph.EdgeContributionTombstones != 1 {
		t.Fatalf("installed counts = %+v", result.Graph)
	}
}

type receiptInstallTargetFunc func(context.Context, dataruntime.ReceiptWholeStateCapture) error

func (f receiptInstallTargetFunc) InstallOwnedReceiptBaseline(ctx context.Context, capture dataruntime.ReceiptWholeStateCapture) error {
	return f(ctx, capture)
}

func TestReceiptSnapshotInstallerReleasesSpoolBeforeTargetStaging(t *testing.T) {
	frames, _ := receiptSnapshotCollectorFixture(t)
	payload := bytes.Repeat([]byte{0x5a}, 512<<10)
	var wantBytes int64
	for _, frame := range frames {
		if vertex := frame.GetVertex().GetVertex(); vertex != nil {
			vertex.Value = &pb.Vertex_Bytes{Bytes: payload}
		}
		wantBytes += int64(4 + proto.Size(frame))
	}
	installer, runtime := newReceiptSnapshotInstallerFixture(t, frames, receiptSnapshotCollectorLimits())
	collector := installer.collector
	configure := collector.config.ConfigureGraph
	var spoolPath string
	collector.config.ConfigureGraph = func(graph *graphcache.GraphCache[string, *pb.Vertex]) error {
		paths, err := filepath.Glob(filepath.Join(collector.config.TempDir, ".lantern-receipt-snapshot-*.stream"))
		if err != nil || len(paths) != 1 {
			t.Fatalf("sealed input has %d spools, %v", len(paths), err)
		}
		spoolPath = paths[0]
		info, err := os.Stat(spoolPath)
		if err != nil {
			t.Fatal(err)
		}
		if info.Size() != wantBytes {
			t.Fatalf("spool size = %d, want %d", info.Size(), wantBytes)
		}
		return configure(graph)
	}
	target := installer.target
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var interrupt sync.Once
	installer.target = receiptInstallTargetFunc(func(ctx context.Context, capture dataruntime.ReceiptWholeStateCapture) error {
		if info, err := os.Stat(spoolPath); !errors.Is(err, os.ErrNotExist) {
			if err != nil {
				t.Fatal(err)
			}
			t.Fatalf("target staging overlaps %d bytes of sealed input", info.Size())
		}
		interrupt.Do(cancel)
		return target.InstallOwnedReceiptBaseline(ctx, capture)
	})
	install := func(ctx context.Context) (replication.SnapshotInstallResult, error) {
		return installer.Install(ctx, &receiptSnapshotDecodedTestStream{stream: &receiptSnapshotTestStream{frames: frames, current: -1}})
	}
	if result, err := install(ctx); !errors.Is(err, context.Canceled) || result.Header != nil {
		t.Fatalf("canceled handoff = %+v, %v", result, err)
	}
	if _, present := runtime.GraphCache().GetVertex("head"); present {
		t.Fatal("interrupted target published a Vertex")
	}
	// A new call collects a fresh spool and the consumed input can be installed.
	result, err := install(t.Context())
	if err != nil || result.Graph.Vertices != 2 || result.Header.GetCutoffLocalSeq() != 11 {
		t.Fatalf("retried install = %+v, %v", result, err)
	}
	for _, key := range []string{"head", "tail"} {
		vertex, present := runtime.GraphCache().GetVertex(key)
		if !present || !bytes.Equal(vertex.GetBytes(), payload) {
			t.Fatalf("restored payload for %q is incomplete", key)
		}
	}
}

func TestReceiptSnapshotInstallerRejectsMissingContributionRemovalCount(t *testing.T) {
	valid, _ := receiptSnapshotCollectorFixtureWithContributionRemoval(t)
	installer, runtime := newReceiptSnapshotInstallerFixture(
		t, valid, receiptSnapshotCollectorLimits(),
	)
	invalid := cloneReceiptSnapshotCollectorFrames(valid)
	invalid[len(invalid)-1].GetFooter().EdgeContributionTombstoneCount = 0
	result, err := installer.Install(
		t.Context(), &receiptSnapshotTestStream{frames: invalid, current: -1},
	)
	if err == nil || result.Header != nil {
		t.Fatalf("incorrect marker count published graph: %+v, %v", result, err)
	}
	if len(runtime.GraphCache().SnapshotReplication().Tombstones.EdgeContributions) != 0 {
		t.Fatal("rejected Snapshot published a per-ID floor")
	}
	if length, _, evicted := runtime.MutationLogStats(); length != 0 || evicted != 0 {
		t.Fatalf("rejected Snapshot changed log = len %d evicted %d", length, evicted)
	}
}

func TestReceiptSnapshotInstallerPublishesCanonicalEmptyOriginCut(t *testing.T) {
	valid, _ := receiptSnapshotCollectorFixture(t)
	header := cloneReceiptSnapshotCollectorFrames(valid[:1])[0]
	footer := cloneReceiptSnapshotCollectorFrames(valid[len(valid)-1:])[0]
	header.GetHeader().CutoffSeqPerOrigin = nil
	header.GetHeader().GetReceiptMetadata().OriginCutoffs = nil
	footer.GetFooter().VertexCount = 0
	footer.GetFooter().EdgeCount = 0
	footer.GetFooter().ActiveReceiptCount = 0
	footer.GetFooter().OriginCount = 0
	frames := []*pb.SnapshotResponse{header, footer}
	installer, runtime := newReceiptSnapshotInstallerFixture(
		t,
		frames,
		receiptSnapshotCollectorLimits(),
	)

	result, err := installer.Install(
		t.Context(),
		&receiptSnapshotTestStream{frames: frames, current: -1},
	)
	if err != nil {
		t.Fatal(err)
	}
	if result.Header == nil || result.Graph != (replication.SnapshotGraphCounts{}) {
		t.Fatalf("empty-origin install result = %+v", result)
	}
	if length, _, evicted := runtime.MutationLogStats(); length != 0 || evicted != 1 {
		t.Fatalf("empty-origin install log = len %d evicted %d, want 0 and 1", length, evicted)
	}
}

func TestReceiptSnapshotInstallerPreservesTargetRetiredEvidence(t *testing.T) {
	frames, policy := receiptSnapshotCollectorFixture(t)
	installer, runtime := newReceiptSnapshotInstallerFixture(
		t,
		frames,
		receiptSnapshotCollectorLimits(),
	)
	capture, err := dataruntime.DecodeReceiptSnapshotFrames(
		frames,
		policy,
		receiptSnapshotRetiredConfig(policy),
	)
	if err != nil {
		t.Fatal(err)
	}
	capture.Retired = producerRetiredSnapshot(
		t,
		capture.Policy,
		capture.Receipts.ClockHighWaterMillis,
		0x77,
	)
	if err := installer.target.InstallOwnedReceiptBaseline(t.Context(), capture); err != nil {
		t.Fatal(err)
	}
	beforeLength, _, beforeEvicted := runtime.MutationLogStats()

	result, err := installer.Install(
		t.Context(),
		&receiptSnapshotTestStream{frames: frames, current: -1},
	)
	if err != nil || result.Header == nil {
		t.Fatalf("receipt Snapshot install with local retired evidence = %+v, %v", result, err)
	}
	afterLength, _, afterEvicted := runtime.MutationLogStats()
	if afterLength != beforeLength || afterEvicted != beforeEvicted+1 {
		t.Fatalf(
			"receipt Snapshot install WAL boundary: before=(%d,%d) after=(%d,%d)",
			beforeLength,
			beforeEvicted,
			afterLength,
			afterEvicted,
		)
	}
}

func TestReceiptSnapshotInstallerRejectsBeforePublication(t *testing.T) {
	valid, _ := receiptSnapshotCollectorFixture(t)
	tests := []struct {
		name   string
		frames func() []*pb.SnapshotResponse
		limits func() ReceiptSnapshotCollectorLimits
		ctx    func() context.Context
	}{
		{
			name: "downgrade",
			frames: func() []*pb.SnapshotResponse {
				frames := cloneReceiptSnapshotCollectorFrames(valid)
				frames[0].GetHeader().Format = pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1
				frames[0].GetHeader().ReceiptMetadata = nil
				return frames
			},
		},
		{
			name: "corrupt footer",
			frames: func() []*pb.SnapshotResponse {
				frames := cloneReceiptSnapshotCollectorFrames(valid)
				frames[len(frames)-1].GetFooter().EdgeCount++
				return frames
			},
		},
		{
			name: "truncated",
			frames: func() []*pb.SnapshotResponse {
				return cloneReceiptSnapshotCollectorFrames(valid[:len(valid)-1])
			},
		},
		{
			name:   "capacity",
			frames: func() []*pb.SnapshotResponse { return cloneReceiptSnapshotCollectorFrames(valid) },
			limits: func() ReceiptSnapshotCollectorLimits {
				limits := receiptSnapshotCollectorLimits()
				limits.MaxGraphFrames = 1
				limits.MaxFrames = 2 +
					limits.MaxActiveReceipts +
					limits.MaxRetiredReceipts +
					limits.MaxGraphFrames
				return limits
			},
		},
		{
			name:   "canceled",
			frames: func() []*pb.SnapshotResponse { return cloneReceiptSnapshotCollectorFrames(valid) },
			ctx: func() context.Context {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			limits := receiptSnapshotCollectorLimits()
			if tc.limits != nil {
				limits = tc.limits()
			}
			installer, runtime := newReceiptSnapshotInstallerFixture(t, valid, limits)
			ctx := context.Background()
			if tc.ctx != nil {
				ctx = tc.ctx()
			}
			_, err := installer.Install(
				ctx,
				&receiptSnapshotTestStream{frames: tc.frames(), current: -1},
			)
			if err == nil {
				t.Fatal("invalid receipt Snapshot installed")
			}
			if tc.name == "canceled" && !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled install = %v", err)
			}
			if _, _, ok := runtime.GraphCache().GetEdgeDetail("tail", "head"); ok {
				t.Fatal("rejected receipt Snapshot mutated graph")
			}
			if length, _, evicted := runtime.MutationLogStats(); length != 0 || evicted != 0 {
				t.Fatalf("rejected receipt Snapshot changed log = len %d evicted %d", length, evicted)
			}
		})
	}
}

func TestReceiptSnapshotInstallerPublishesRetiredEvidence(t *testing.T) {
	frames, _ := receiptSnapshotCollectorFixtureWithRetired(t)
	installer, runtime := newReceiptSnapshotInstallerFixture(
		t, frames, receiptSnapshotCollectorLimits(),
	)
	result, err := installer.Install(
		context.Background(),
		&receiptSnapshotTestStream{frames: frames, current: -1},
	)
	if err != nil || result.Header == nil {
		t.Fatalf("receipt Snapshot retired evidence install = %+v, %v", result, err)
	}
	if _, _, ok := runtime.GraphCache().GetEdgeDetail("tail", "head"); !ok {
		t.Fatal("receipt Snapshot retired candidate did not publish graph")
	}
	if length, _, evicted := runtime.MutationLogStats(); length != 0 || evicted != 1 {
		t.Fatalf("receipt Snapshot retired candidate log = len %d evicted %d", length, evicted)
	}
}

func TestReceiptSnapshotInstallerWaitHonorsCancellation(t *testing.T) {
	frames, _ := receiptSnapshotCollectorFixture(t)
	installer, _ := newReceiptSnapshotInstallerFixture(
		t, frames, receiptSnapshotCollectorLimits(),
	)
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	first := &receiptSnapshotTestStream{
		frames: cloneReceiptSnapshotCollectorFrames(frames), current: -1,
		before: func(int) {
			once.Do(func() {
				close(entered)
				<-release
			})
		},
	}
	done := make(chan error, 1)
	go func() {
		_, err := installer.Install(context.Background(), first)
		done <- err
	}()
	<-entered

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := installer.Install(
		ctx,
		&receiptSnapshotTestStream{frames: cloneReceiptSnapshotCollectorFrames(frames), current: -1},
	); !errors.Is(err, context.Canceled) {
		t.Fatalf("waiting canceled install = %v", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
