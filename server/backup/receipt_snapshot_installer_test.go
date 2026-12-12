package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/server/internal/graphstorage"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/tarp"
	"google.golang.org/protobuf/types/known/timestamppb"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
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
	return newReceiptSnapshotInstallerWithCodec(t, frames, limits, ReceiptBaselineCodec{})
}

func newReceiptSnapshotInstallerWithCodec(
	t *testing.T,
	frames []*pb.SnapshotResponse,
	limits ReceiptSnapshotCollectorLimits,
	codec dataruntime.ReceiptBaselineArchiveCodec,
) (*ReceiptSnapshotInstaller, *dataruntime.ServingRuntime) {
	t.Helper()
	policy := receiptSnapshotPolicyFromHeader(t, frames[0].GetHeader())
	dir := t.TempDir()
	config := receiptSnapshotInstallerTestConfig(dir, frames[0].GetHeader().GetNamespaceFormat(), policy, codec)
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
		ConfigureGraph:        config.ConfigureGraph,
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

func receiptSnapshotInstallerTestConfig(
	dir, namespace string, policy mutationreceipt.Config, codec dataruntime.ReceiptBaselineArchiveCodec,
) dataruntime.ReceiptDatabaseConfig {
	return dataruntime.ReceiptDatabaseConfig{
		Path: filepath.Join(dir, "graph"), Receipt: policy, NamespaceFormat: namespace,
		Log: mutationlog.Options{Capacity: 8, SubscriberBuffer: 2}, DefaultTTL: time.Hour,
		ConfigureGraph: func(graph *graphcache.GraphCache[string, *pb.Vertex]) error {
			graphcache.EnablePrefixIndex(graph)
			return nil
		},
		NodeID: hlc.NodeID{0x71}, Now: policy.ClockHighWater, BaselineCodec: codec,
	}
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

type receiptSnapshotSelectionCodec struct {
	ReceiptBaselineCodec
	afterGraph func(context.Context, *graphstore.Generation, *graphcache.GraphCache[string, *pb.Vertex]) error
}

func (c receiptSnapshotSelectionCodec) StageReceiptBaselineCapture(
	ctx context.Context,
	capture dataruntime.ReceiptWholeStateCapture,
	ownership dataruntime.ReceiptBaselineGraphOwnership,
	config mutationreceipt.Config,
	ttl time.Duration,
	configureGraph func(*graphcache.GraphCache[string, *pb.Vertex]) error,
) (*dataruntime.ReceiptBaselineCandidate, []*pb.SnapshotResponse, error) {
	candidate, frames, err := c.ReceiptBaselineCodec.StageReceiptBaselineCapture(ctx, capture, ownership, config, ttl, configureGraph)
	if err != nil {
		return nil, nil, err
	}
	prepare := candidate.PrepareGraph
	if capture.GraphSource == nil || prepare == nil || candidate.Graph != nil {
		return nil, nil, errors.New("test expected sealed direct native graph staging")
	}
	candidate.PrepareGraph = func(ctx context.Context, target *graphstore.Generation) (*graphcache.GraphCache[string, *pb.Vertex], time.Time, error) {
		graph, at, err := prepare(ctx, target)
		if err != nil {
			return nil, time.Time{}, err
		}
		if err := c.afterGraph(ctx, target, graph); err != nil {
			return nil, time.Time{}, err
		}
		return graph, at, nil
	}
	return candidate, frames, nil
}

func TestReceiptSnapshotStreamedRowsRejectSelectionDriftAndReopen(t *testing.T) {
	ctx := t.Context()
	frames, _ := receiptSnapshotCollectorFixtureWithRetired(t)
	policy := receiptSnapshotPolicyFromHeader(t, frames[0].GetHeader())
	expected, err := dataruntime.DecodeReceiptSnapshotFrames(frames, policy, receiptSnapshotRetiredConfig(policy))
	if err != nil {
		t.Fatal(err)
	}
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	drift := true
	var stages int
	var candidateProjection *graphcache.GraphCache[string, *pb.Vertex]
	var staleProjections []*graphcache.GraphCache[string, *pb.Vertex]
	codec := receiptSnapshotSelectionCodec{afterGraph: func(ctx context.Context, target *graphstore.Generation, graph *graphcache.GraphCache[string, *pb.Vertex]) error {
		stages++
		candidateProjection = graph
		if !drift {
			return nil
		}
		staleProjections = append(staleProjections, graph)
		// Advance the active revision after the hidden graph was staged,
		// without changing its graph, receipt ledger, or relay state.
		return target.Database().UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, writer graphstore.Writer) error {
			return rows.DeleteVertex(writer, gen, "absent-in-both-cuts")
		})
	}}
	installer, runtime := newReceiptSnapshotInstallerWithCodec(t, frames, receiptSnapshotCollectorLimits(), codec)
	config := dataruntime.ReceiptDatabaseConfig{
		Path: filepath.Join(installer.collector.config.TempDir, "graph"), Receipt: policy,
		NamespaceFormat: frames[0].GetHeader().GetNamespaceFormat(),
		Log:             mutationlog.Options{Capacity: 8, SubscriberBuffer: 2}, DefaultTTL: time.Hour,
		ConfigureGraph: func(graph *graphcache.GraphCache[string, *pb.Vertex]) error {
			graphcache.EnablePrefixIndex(graph)
			return nil
		},
		NodeID: hlc.NodeID{0x71}, Now: policy.ClockHighWater, BaselineCodec: codec,
	}
	reopen := func() *dataruntime.ServingRuntime {
		t.Helper()
		r, err := dataruntime.OpenReceiptDatabase(ctx, config, false)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := r.Close(); err != nil {
				t.Error(err)
			}
		})
		if err := r.CertifyInstallation(r.Executor().WithTombstoneTTL(time.Hour), r.Replication()); err != nil {
			t.Fatal(err)
		}
		return r
	}
	check := func(runtime *dataruntime.ServingRuntime, published bool) {
		t.Helper()
		if _, _, found := runtime.GraphCache().GetEdgeDetail("tail", "head"); found != published {
			t.Fatalf("Graph published=%t, want %t", found, published)
		}
		source, err := runtime.Executor().ReceiptWholeStateSource()
		if err != nil {
			t.Fatal(err)
		}
		capture, err := source.Capture(ctx, policy)
		if err != nil {
			t.Fatal(err)
		}
		if published {
			if !equalReceiptSnapshotState(capture.Receipts, expected.Receipts) ||
				!reflect.DeepEqual(capture.Retired, expected.Retired) || !slices.Equal(capture.Origins, expected.Origins) {
				t.Fatalf("selected receipt, retired or origin rows differ: %+v", capture)
			}
		} else if len(capture.Receipts.Receipts) != 0 || len(capture.Retired.Epochs) != 0 || len(capture.Origins) != 0 {
			t.Fatalf("failed selection changed receipt cut: %+v", capture)
		}
	}
	install := func(runtime *dataruntime.ServingRuntime) (replication.SnapshotInstallResult, error) {
		installer.target = runtime.Executor()
		return installer.Install(ctx, &receiptSnapshotTestStream{frames: frames, current: -1})
	}
	if result, err := install(runtime); err == nil || !strings.Contains(err.Error(), "state drifted after 3 attempts") ||
		result.Header != nil || stages != 3 {
		t.Fatalf("native stale selection = %+v/%v, stages=%d", result, err, stages)
	}
	if len(staleProjections) != 3 {
		t.Fatalf("stale native Graph attempts = %d, want 3", len(staleProjections))
	}
	for _, graph := range staleProjections {
		if graph.StorageBoundTo(runtime.GraphStore()) || graph.VertexCount() != 0 || graph.EdgeCount() != 0 {
			t.Fatal("stale preparation built a detached Graph before the retry")
		}
	}
	check(runtime, false)
	if err := runtime.Close(); err != nil {
		t.Fatal(err)
	}
	runtime = reopen()
	check(runtime, false)
	drift = false
	if result, err := install(runtime); err != nil || result.Header == nil || stages != 4 {
		t.Fatalf("native selection retry = %+v/%v, stages=%d", result, err, stages)
	}
	if candidateProjection == nil || !candidateProjection.StorageBoundTo(runtime.GraphStore()) || candidateProjection.VertexCount() != 2 {
		t.Fatal("changed Graph did not build a detached cold projection")
	}
	check(runtime, true)
	if err := runtime.Close(); err != nil {
		t.Fatal(err)
	}
	runtime = reopen()
	check(runtime, true)
	old, err := runtime.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	oldOpen := true
	defer func() {
		if oldOpen {
			if err := old.Close(); err != nil {
				t.Error(err)
			}
		}
	}()

	next := expected
	next.Graph = cloneReceiptSnapshotCollectorFrames(expected.Graph)
	header := next.Graph[0].GetHeader()
	header.CutoffLocalSeq++
	header.GetCutoffHlc().Logical++
	for key := range header.GetCutoffSeqPerOrigin() {
		header.CutoffSeqPerOrigin[key]++
	}
	next.Origins = slices.Clone(expected.Origins)
	next.Origins[0].LastSeq++
	next.Origins[0].LastHLC.Logical++
	nextStore, err := mutationreceipt.NewFromSnapshot(next.Policy, next.Receipts)
	if err != nil {
		t.Fatal(err)
	}
	appendReceiptSnapshotTestRow(t, nextStore, policy.Epoch, next.Receipts.ClockHighWater(), 0x36)
	next.Receipts, err = nextStore.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	frames, err = dataruntime.PrepareReceiptSnapshotFrames(next, policy)
	if err != nil {
		t.Fatal(err)
	}
	if result, err := install(runtime); err != nil || result.Header == nil || stages != 5 {
		t.Fatalf("native replacement over exact existing receipt cut = %+v/%v, stages=%d", result, err, stages)
	}
	if candidateProjection == nil || candidateProjection.StorageBoundTo(runtime.GraphStore()) ||
		candidateProjection.VertexCount() != 0 || candidateProjection.EdgeCount() != 0 {
		t.Fatal("equal native receipt Graph allocated detached serving descriptors")
	}
	if err := runtime.GraphStore().WithReadView(func(selected *graphstore.ReadView) error {
		equal, err := old.Rows().EqualGraph(ctx, selected.Rows())
		if err != nil || !equal || selected.Generation == old.Generation {
			t.Fatalf("selected physical Graph = %t/%v, old=%d new=%d", equal, err, old.Generation, selected.Generation)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	expected = next
	check(runtime, true)
	if length, _, evicted := runtime.MutationLogStats(); length != 0 || evicted != 2 {
		t.Fatalf("receipt relay did not select exactly one new boundary: %d/%d", length, evicted)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	oldOpen = false
	if err := runtime.Close(); err != nil {
		t.Fatal(err)
	}
	check(reopen(), true)
}

func TestReceiptSnapshotStreamedRowsVerifySealAfterLastReceipt(t *testing.T) {
	frames, _ := receiptSnapshotCollectorFixtureWithRetired(t)
	installer, _ := newReceiptSnapshotInstallerFixture(t, frames, receiptSnapshotCollectorLimits())
	var spool *os.File
	open := installer.collector.openNativeSpool
	installer.collector.openNativeSpool = func(dir string, role receiptSnapshotSpoolRole) (*os.File, error) {
		file, err := open(dir, role)
		if role == receiptSnapshotCanonical {
			spool = file
		}
		return file, err
	}
	installer.target = receiptInstallTargetFunc(func(context.Context, dataruntime.ReceiptWholeStateCapture) error {
		t.Fatal("receipt rows escaped before the spool was verified")
		return nil
	})
	stream := &receiptSnapshotTestStream{frames: frames, current: -1, before: func(index int) {
		if index != len(frames) {
			return
		}
		info, err := spool.Stat()
		if err != nil {
			t.Fatal(err)
		}
		var last [1]byte
		if _, err := spool.ReadAt(last[:], info.Size()-1); err != nil {
			t.Fatal(err)
		}
		last[0] ^= 1
		if _, err := spool.WriteAt(last[:], info.Size()-1); err != nil {
			t.Fatal(err)
		}
	}}
	if result, err := installer.Install(t.Context(), stream); err == nil || !strings.Contains(err.Error(), "canonical spool changed after validation") ||
		result.Header != nil {
		t.Fatalf("modified suffix after receipt rows = %+v/%v", result, err)
	}
	if _, err := spool.Stat(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("rejected stream retained the spool descriptor: %v", err)
	}
}

func TestReceiptSnapshotInstallerKeepsOneRewindableSpoolThroughTargetStaging(t *testing.T) {
	frames, _ := receiptSnapshotCollectorFixtureWithRetired(t)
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
	var spool *os.File
	collector.config.ConfigureGraph = func(*graphcache.GraphCache[string, *pb.Vertex]) error {
		return errors.New("logical native install unexpectedly constructed a validation GraphCache")
	}
	target := installer.target
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var interrupt sync.Once
	installer.target = receiptInstallTargetFunc(func(ctx context.Context, capture dataruntime.ReceiptWholeStateCapture) error {
		sealed, ok := capture.GraphSource.(*sealedReceiptGraph)
		if !ok {
			t.Fatal("native handoff did not keep the sealed Graph cursor")
		}
		spool, ok = sealed.spool.(*os.File)
		if !ok {
			t.Fatal("sealed input did not borrow the owned descriptor")
		}
		if paths, err := filepath.Glob(filepath.Join(collector.config.TempDir, ".lantern-receipt-snapshot-*.stream")); err != nil || len(paths) != 0 {
			t.Fatalf("sealed input has a canonical spool pathname: %v/%v", paths, err)
		}
		info, err := spool.Stat()
		if err != nil {
			t.Fatal(err)
		}
		if info.Size() != wantBytes || len(capture.Graph) != 2 || capture.GraphSource == nil {
			t.Fatalf("target has %d spool bytes and %d resident graph frames", info.Size(), len(capture.Graph))
		}
		if capture.RetiredSource == nil || len(capture.Retired.Epochs) != 0 {
			t.Fatal("native handoff detached retired evidence instead of borrowing the spool")
		}
		if capture.ActiveSource == nil || capture.ActiveSource.Count() != 1 || len(capture.Receipts.Receipts) != 0 {
			t.Fatal("native handoff did not borrow the active original from the spool")
		}
		if _, epochs, receipts := capture.RetiredSource.Metadata(); epochs != 2 || receipts != 2 {
			t.Fatalf("borrowed retired evidence = %d epochs, %d rows", epochs, receipts)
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
	if _, err := spool.Stat(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("aborted target retained the spool descriptor: %v", err)
	}
	// A new call collects a fresh spool and the consumed input can be installed.
	result, err := install(t.Context())
	if err != nil || result.Graph.Vertices != 2 || result.Header.GetCutoffLocalSeq() != 11 {
		t.Fatalf("retried install = %+v, %v", result, err)
	}
	if _, err := spool.Stat(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("committed target retained the spool descriptor: %v", err)
	}
	for _, key := range []string{"head", "tail"} {
		vertex, present := runtime.GraphCache().GetVertex(key)
		if !present || !bytes.Equal(vertex.GetBytes(), payload) {
			t.Fatalf("restored payload for %q is incomplete", key)
		}
	}
}

func TestReceiptSnapshotInstallerRetiredCursorChecksTerminalSeal(t *testing.T) {
	frames, policy := receiptSnapshotCollectorFixtureWithRetired(t)
	installer, runtime := newReceiptSnapshotInstallerFixture(t, frames, receiptSnapshotCollectorLimits())
	want, err := dataruntime.DecodeReceiptSnapshotFrames(frames, policy, receiptSnapshotRetiredConfig(policy))
	if err != nil {
		t.Fatal(err)
	}
	target := installer.target
	installer.target = receiptInstallTargetFunc(func(ctx context.Context, capture dataruntime.ReceiptWholeStateCapture) error {
		if capture.RetiredSource == nil {
			t.Fatal("native handoff lost the retired cursor")
		}
		var restored []mutationreceipt.RetiredEpochSnapshot
		for member, err := range capture.RetiredSource.Epochs(ctx) {
			if err != nil {
				t.Fatal(err)
			}
			snapshot := mutationreceipt.Snapshot{
				Version: 1, Epoch: member.Policy.Epoch, PolicyFingerprint: member.Fingerprint,
				ClockHighWaterMillis: capture.Receipts.ClockHighWaterMillis,
			}
			for row, err := range member.Rows {
				if err != nil {
					t.Fatal(err)
				}
				snapshot.Receipts = append(snapshot.Receipts, row)
			}
			restored = append(restored, mutationreceipt.RetiredEpochSnapshot{Policy: member.Policy, State: snapshot})
		}
		if !reflect.DeepEqual(restored, want.Retired.Epochs) {
			t.Fatalf("retired cursor did not reproduce the detached catalog: %+v", restored)
		}
		codec := ReceiptBaselineCodec{}
		nativeDigest, nativeSize, err := codec.DigestCombinedReceiptBaseline(ctx, capture)
		if err != nil {
			t.Fatal(err)
		}
		detachedDigest, detachedSize, err := codec.DigestCombinedReceiptBaseline(ctx, want)
		if err != nil || nativeDigest != detachedDigest || nativeSize != detachedSize {
			t.Fatalf("native and detached retired archive identities differ: %v", err)
		}
		sealed := capture.GraphSource.(*sealedReceiptGraph)
		// The active epoch sorts after both retired epochs. Change the final
		// receipt while preserving canonical frame length. The archive pass
		// must still finish verifying the section after yielding retired rows.
		last := proto.CloneOf(frames[sealed.bodyStart-1])
		last.GetReceipt().OriginalResult[0] ^= 1
		raw, err := proto.MarshalOptions{Deterministic: true}.Marshal(last)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := sealed.spool.(*os.File).WriteAt(raw, int64(sealed.receipts.offset+sealed.receipts.size)-int64(len(raw))); err != nil {
			t.Fatal(err)
		}
		return target.InstallOwnedReceiptBaseline(ctx, capture)
	})
	result, err := installer.Install(t.Context(), &receiptSnapshotTestStream{frames: frames, current: -1})
	if result.Header != nil || err == nil || !strings.Contains(err.Error(), "canonical spool changed after validation") {
		t.Fatalf("changed last receipt = %+v/%v", result, err)
	}
	if _, found := runtime.GraphCache().GetVertex("head"); found {
		t.Fatal("damaged receipt spool published Graph state")
	}
	if paths, err := filepath.Glob(filepath.Join(installer.collector.config.TempDir, ".lantern-receipt-snapshot-*.stream")); err != nil || len(paths) != 0 {
		t.Fatalf("failed install left spools: %v/%v", paths, err)
	}
}

func TestReceiptSnapshotInstallerRetiredCursorChecksCatalogBudget(t *testing.T) {
	frames, _ := receiptSnapshotCollectorFixtureWithRetired(t)
	installer, _ := newReceiptSnapshotInstallerFixture(t, frames, receiptSnapshotCollectorLimits())
	installer.collector.config.ExpectedRetiredConfig.MaxEntries = 1
	installer.target = receiptInstallTargetFunc(func(context.Context, dataruntime.ReceiptWholeStateCapture) error {
		t.Fatal("over-capacity retired catalog reached the installer")
		return nil
	})
	result, err := installer.Install(t.Context(), &receiptSnapshotTestStream{frames: frames, current: -1})
	if result.Header != nil || !errors.Is(err, mutationreceipt.ErrRetiredCatalogCapacity) {
		t.Fatalf("over-capacity retired catalog = %+v/%v", result, err)
	}
}

func TestReceiptSnapshotInstallerRejectsRelationshipConflictsBeforeHandoff(t *testing.T) {
	for _, name := range []string{"active", "retired"} {
		t.Run(name, func(t *testing.T) {
			frames, _ := receiptSnapshotCollectorFixtureWithRetired(t)
			metadata := frames[0].GetHeader().GetReceiptMetadata()
			footer := frames[len(frames)-1].GetFooter()
			index := 1
			retention := metadata.GetRetiredPolicies()[0].GetRetentionMs()
			want := mutationreceipt.ErrInvalidRetiredCatalogSnapshot
			if name == "active" {
				index += int(footer.GetRetiredReceiptCount())
				retention = metadata.GetActivePolicy().GetRetentionMs()
				footer.ActiveReceiptCount++
				want = mutationreceipt.ErrInvalidSnapshot
			} else {
				footer.RetiredReceiptCount++
			}
			duplicate := proto.CloneOf(frames[index])
			row := duplicate.GetReceipt()
			id, err := mutationreceipt.DecodeID(row.GetOperationId())
			if err != nil {
				t.Fatal(err)
			}
			laterID, err := mutationreceipt.NewID(snapshotCollectorReceiptEpoch(id),
				time.UnixMilli(int64(row.GetDeadlineUnixMs()-retention)), [24]byte{0xff})
			if err != nil {
				t.Fatal(err)
			}
			row.OperationId = laterID.Bytes()
			frames = slices.Insert(frames, index+1, duplicate)
			installer, _ := newReceiptSnapshotInstallerFixture(t, frames, receiptSnapshotCollectorLimits())
			installer.target = receiptInstallTargetFunc(func(context.Context, dataruntime.ReceiptWholeStateCapture) error {
				t.Fatal("conflicting receipt relationships reached the install target")
				return nil
			})
			result, err := installer.Install(t.Context(), &receiptSnapshotTestStream{frames: frames, current: -1})
			if result.Header != nil || !errors.Is(err, want) {
				t.Fatalf("conflicting receipt relationships = %+v/%v", result, err)
			}
			if paths, err := filepath.Glob(filepath.Join(installer.collector.config.TempDir, ".lantern-*.stream")); err != nil || len(paths) != 0 {
				t.Fatalf("rejected Snapshot left receipt spools: %v/%v", paths, err)
			}
		})
	}
}

func TestReceiptSnapshotInstallerActiveCursorRebasesPristineClock(t *testing.T) {
	frames, _ := receiptSnapshotCollectorFixtureWithRetired(t)
	policy := receiptSnapshotPolicyFromHeader(t, frames[0].GetHeader())
	installer, _ := newReceiptSnapshotInstallerFixture(t, frames, receiptSnapshotCollectorLimits())
	now := policy.ClockHighWater.Add(90 * time.Minute)
	config := dataruntime.ReceiptDatabaseConfig{
		Path: filepath.Join(t.TempDir(), "rebased"), Receipt: policy, Now: now,
		NamespaceFormat: frames[0].GetHeader().GetNamespaceFormat(), NodeID: hlc.NodeID{0x72},
		Log: mutationlog.Options{Capacity: 8}, DefaultTTL: time.Hour,
		ConfigureGraph: installer.collector.config.ConfigureGraph, BaselineCodec: ReceiptBaselineCodec{},
	}
	runtime, err := dataruntime.OpenReceiptDatabase(t.Context(), config, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.Close() })
	if stats := runtime.ReceiptStats(); stats.HighWaterMillis != now.UnixMilli() || stats.Entries != 0 {
		t.Fatalf("pristine receiver clock or retained evidence = %+v", stats)
	}
	primary := runtime.Executor().WithTombstoneTTL(time.Hour)
	if err := runtime.CertifyInstallation(primary, runtime.Replication()); err != nil {
		t.Fatal(err)
	}
	installer.target = primary
	result, err := installer.Install(t.Context(), &receiptSnapshotTestStream{frames: frames, current: -1})
	if err != nil || result.Header == nil {
		t.Fatalf("rebased native installation = %+v/%v", result, err)
	}
	if stats := runtime.ReceiptStats(); stats.Entries != 0 || stats.HighWaterMillis != now.UnixMilli() {
		t.Fatalf("rebased native receipt clock or retained active evidence = %+v", stats)
	}
	source, err := primary.ReceiptWholeStateSource()
	if err != nil {
		t.Fatal(err)
	}
	capture, err := source.Capture(t.Context(), policy)
	if err != nil || len(capture.Retired.Epochs) != 2 {
		t.Fatalf("rebased native state lost live retired evidence: %+v/%v", capture, err)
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

func TestReceiptSnapshotInstallerPreservesWideRetiredEvidence(t *testing.T) {
	ctx := t.Context()
	frames, _ := receiptSnapshotCollectorFixture(t)
	policy := receiptSnapshotPolicyFromHeader(t, frames[0].GetHeader())
	capture, err := dataruntime.DecodeReceiptSnapshotFrames(frames, policy, receiptSnapshotRetiredConfig(policy))
	if err != nil {
		t.Fatal(err)
	}
	policy.MaxBytes = 8 << 20
	retired := wideRetiredDeleteEpoch(t, policy)
	policy.ClockHighWater = retired.State.ClockHighWater()
	store, err := mutationreceipt.New(policy)
	if err != nil {
		t.Fatal(err)
	}
	capture.Policy = policy
	capture.Receipts.PolicyFingerprint = store.PolicyFingerprint()
	capture.Receipts.ClockHighWaterMillis = retired.State.ClockHighWaterMillis
	capture.Retired.ClockHighWaterMillis = retired.State.ClockHighWaterMillis
	capture.Graph[0].GetHeader().NamespaceFormat = keyspace.Version
	for _, frame := range capture.Graph {
		if vertex := frame.GetVertex().GetVertex(); vertex != nil {
			vertex.Key = "data:" + vertex.Key
		}
		if edge := frame.GetEdge(); edge != nil {
			edge.Tail, edge.Head, edge.NoEndpointCreation = "data:"+edge.Tail, "data:"+edge.Head, true
		}
	}
	makeFrames := func(rows []mutationreceipt.Receipt) []*pb.SnapshotResponse {
		t.Helper()
		member := retired
		member.State.Receipts = rows
		capture.Retired.Epochs = []mutationreceipt.RetiredEpochSnapshot{member}
		prepared, err := dataruntime.PrepareReceiptSnapshotFrames(capture, policy)
		if err != nil {
			t.Fatal(err)
		}
		return prepared
	}
	rows := retired.State.Receipts
	selected := makeFrames([]mutationreceipt.Receipt{rows[0], rows[2]})
	incoming := makeFrames(rows[:2])
	if width := proto.Size(incoming[2].GetReceipt()); width <= 4<<20 {
		t.Fatalf("native retired Delete row is only %d bytes", width)
	}
	capture.Retired.Epochs[0] = retired
	wantDigest, _, err := (ReceiptBaselineCodec{}).DigestCombinedReceiptBaseline(ctx, capture)
	if err != nil {
		t.Fatal(err)
	}
	failStage := errors.New("private stage stopped")
	var reject bool
	codec := receiptSnapshotSelectionCodec{afterGraph: func(context.Context, *graphstore.Generation, *graphcache.GraphCache[string, *pb.Vertex]) error {
		if reject {
			return failStage
		}
		return nil
	}}
	limits := receiptSnapshotCollectorLimits()
	limits.MaxFrameBytes, limits.MaxTransportBytes, limits.MaxCanonicalSpoolBytes = 8<<20, 16<<20, 16<<20
	installer, runtime := newReceiptSnapshotInstallerWithCodec(t, selected, limits, codec)
	config := receiptSnapshotInstallerTestConfig(installer.collector.config.TempDir, keyspace.Version, policy, codec)
	install := func(frames []*pb.SnapshotResponse) error {
		result, err := installer.Install(ctx, &receiptSnapshotTestStream{frames: frames, current: -1})
		if (err == nil) != (result.Header != nil) {
			t.Fatal("native receipt install returned a partial result")
		}
		return err
	}
	if err := install(selected); err != nil {
		t.Fatal(err)
	}
	pin, err := runtime.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pin.Close() })
	pinnedRows := func() []tarp.Entry {
		t.Helper()
		var rows []tarp.Entry
		for row, err := range pin.Rows().Records(ctx) {
			if err != nil {
				t.Fatal(err)
			}
			rows = append(rows, row)
		}
		return rows
	}
	oldRows := pinnedRows()
	old := receiptSnapshotInstallerWitness(t, runtime, pin)
	reject = true
	if err := install(incoming); !errors.Is(err, failStage) {
		t.Fatalf("wide native union did not reach private target staging: %v", err)
	}
	if failed := receiptSnapshotInstallerWitness(t, runtime, nil); failed != old {
		t.Fatal("failed staging changed the selected Receipt cut")
	}
	reject = false
	if err := install(incoming); err != nil {
		t.Fatalf("retry of the same candidate: %v", err)
	}
	if got := receiptSnapshotInstallerWitness(t, runtime, pin); got != old || !reflect.DeepEqual(pinnedRows(), oldRows) {
		t.Fatal("independent old pin no longer observes its retired evidence")
	}
	published := receiptSnapshotInstallerWitness(t, runtime, nil)
	if published.Generation == old.Generation || published.ReceiptGeneration == old.ReceiptGeneration ||
		published.ReceiptBaselineDigest != wantDigest || published.ReceiptRetiredCount != 4 {
		t.Fatalf("selected Receipt witness = %+v, want a new generation and union digest %x", published, wantDigest)
	}
	if err := pin.Close(); err != nil {
		t.Fatal(err)
	}
	checkRows := func(r *dataruntime.ServingRuntime) {
		t.Helper()
		source, err := r.Executor().ReceiptWholeStateSource()
		if err != nil {
			t.Fatal(err)
		}
		got, err := source.Capture(ctx, policy)
		if err != nil || !reflect.DeepEqual(got.Retired, capture.Retired) {
			t.Fatalf("retired clock, policy, provenance or exact original results changed: %v", err)
		}
	}
	checkRows(runtime)
	if err := runtime.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := dataruntime.OpenReceiptDatabase(ctx, config, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	if err := reopened.CertifyInstallation(reopened.Executor().WithTombstoneTTL(time.Hour), reopened.Replication()); err != nil {
		t.Fatal(err)
	}
	checkRows(reopened)
	if got := receiptSnapshotInstallerWitness(t, reopened, nil); got != published {
		t.Fatal("full reopen changed the selected Receipt witness")
	}
}

func wideRetiredDeleteEpoch(t *testing.T, policy mutationreceipt.Config) mutationreceipt.RetiredEpochSnapshot {
	t.Helper()
	ctx := t.Context()
	policy.Epoch = mutationreceipt.Epoch{0x11}
	config := receiptSnapshotInstallerTestConfig(t.TempDir(), keyspace.Version, policy, ReceiptBaselineCodec{})
	runtime, err := dataruntime.OpenReceiptDatabase(ctx, config, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.Close() })
	primary, replication := runtime.Executor().WithTombstoneTTL(time.Hour), runtime.Replication()
	if err := runtime.CertifyInstallationWithReplicationSendLimit(primary, replication, 16<<20); err != nil {
		t.Fatal(err)
	}
	if err := runtime.CertifyReceiptBackup(primary, replication); err != nil {
		t.Fatal(err)
	}
	if err := runtime.ActivatePublicReceipts(primary, replication); err != nil {
		t.Fatal(err)
	}
	identity := receiptSnapshotInstallerWitness(t, runtime, nil)
	group := mutationreceipt.GroupID{0x22}
	call := &pb.MutationReceiptContext{
		LogicalCallId: group[:],
		Endpoint:      &pb.ReceiptEndpoint{NodeId: identity.NodeID[:], Generation: identity.ReceiptGeneration[:]},
	}
	keys := []string{"shared", strings.Repeat("w", 4<<20), "target-only"}
	for i := range keys {
		id, err := mutationreceipt.NewID(policy.Epoch, policy.ClockHighWater, [24]byte{byte(i + 1)})
		if err != nil {
			t.Fatal(err)
		}
		call.OperationIds = append(call.OperationIds, id.Bytes())
	}
	result, err := primary.Public().DeleteVertices(ctx, &pb.DeleteVerticesRequest{Keys: keys, ReceiptContext: call})
	if err != nil || !slices.Equal(result.GetExisted(), []bool{false, false, false}) {
		t.Fatalf("certified namespaced plural Delete = %v/%v", result, err)
	}
	source, err := primary.ReceiptWholeStateSource()
	if err != nil {
		t.Fatal(err)
	}
	capture, err := source.Capture(ctx, policy)
	if err != nil || len(capture.Receipts.Receipts) != len(keys) || capture.Receipts.Receipts[1].Resource.Key != keys[1] {
		t.Fatalf("legal Delete original not retained: %v", err)
	}
	return mutationreceipt.RetiredEpochSnapshot{
		Policy: mutationreceipt.RetiredEpochPolicy{Epoch: policy.Epoch, Retention: policy.Retention, MaxEntries: policy.MaxEntries, MaxBytes: policy.MaxBytes},
		State:  capture.Receipts,
	}
}

func receiptSnapshotInstallerWitness(t *testing.T, r *dataruntime.ServingRuntime, view *graphstore.ReadView) dataruntime.TarpBackupWitness {
	t.Helper()
	if view == nil {
		var err error
		view, err = r.GraphStore().Read()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = view.Close() }()
	}
	witness, err := r.TarpBackupWitness(view.Snapshot, view.Generation)
	if err != nil {
		t.Fatal(err)
	}
	return witness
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

func TestReceiptSnapshotInstallerRetiredPolicyCursor(t *testing.T) {
	makeFrames := func(t *testing.T, epochs []byte) ([]*pb.SnapshotResponse, mutationreceipt.Config) {
		t.Helper()
		frames, policy := receiptSnapshotCollectorFixtureWithRetiredRows(t, epochs, 2)
		frames[0].GetHeader().NamespaceFormat = keyspace.Version
		for _, frame := range frames {
			if vertex := frame.GetVertex().GetVertex(); vertex != nil {
				vertex.Key = keyspace.DataPrefix + vertex.Key
			}
			if edge := frame.GetEdge(); edge != nil {
				edge.Tail, edge.Head = keyspace.DataPrefix+edge.Tail, keyspace.DataPrefix+edge.Head
				edge.NoEndpointCreation = true
			}
		}
		return frames, policy
	}
	limits := receiptSnapshotCollectorLimits()
	limits.MaxRetiredReceipts = 12
	deriveReceiptSnapshotTestFrameLimit(&limits)
	for _, epochs := range [][]byte{{0x11, 0x51}, {0x11, 0x19, 0x21, 0x41, 0x51, 0x61}} {
		t.Run(fmt.Sprintf("%d retired epochs", len(epochs)), func(t *testing.T) {
			ctx := t.Context()
			frames, policy := makeFrames(t, epochs)
			retiredRows := frames[len(frames)-1].GetFooter().GetRetiredReceiptCount()
			want, err := dataruntime.DecodeReceiptSnapshotFrames(frames, policy, receiptSnapshotRetiredConfig(policy))
			if err != nil {
				t.Fatal(err)
			}
			codec := ReceiptBaselineCodec{}
			wantDigest, wantSize, err := codec.DigestCombinedReceiptBaseline(ctx, want)
			if err != nil {
				t.Fatal(err)
			}
			installer, runtime := newReceiptSnapshotInstallerFixture(t, frames, limits)
			before := receiptSnapshotInstallerWitness(t, runtime, nil)
			target := installer.target
			installer.target = receiptInstallTargetFunc(func(ctx context.Context, capture dataruntime.ReceiptWholeStateCapture) error {
				retired := capture.RetiredSource
				if retired == nil || !retired.MatchesGraph(capture.GraphSource) {
					t.Fatal("retired Receipt source lost its sealed Graph cut")
				}
				highWater, policies, rows := retired.Metadata()
				if highWater != want.Receipts.ClockHighWaterMillis || policies != uint64(len(epochs)) || rows != retiredRows {
					t.Fatalf("sealed retired Receipt metadata = %d/%d/%d", highWater, policies, rows)
				}
				digest, size, err := codec.DigestCombinedReceiptBaseline(ctx, capture)
				if err != nil || digest != wantDigest || size != wantSize {
					t.Fatalf("sealed archive digest/size = %x/%d/%v, want %x/%d", digest, size, err, wantDigest, wantSize)
				}
				return target.InstallOwnedReceiptBaseline(ctx, capture)
			})

			borrowed := cloneReceiptSnapshotCollectorFrames(frames)
			stream := &receiptSnapshotTestStream{frames: borrowed, current: -1, before: func(index int) {
				if index == 1 {
					// A transport can reuse its message as soon as it advances.
					for _, policy := range borrowed[0].GetHeader().GetReceiptMetadata().GetRetiredPolicies() {
						clear(policy.DeploymentEpoch)
					}
				}
			}}
			result, err := installer.Install(ctx, &receiptSnapshotDecodedTestStream{stream: stream})
			if err != nil || !proto.Equal(result.Header, frames[0].GetHeader()) ||
				result.Graph.Vertices != 2 || result.Graph.Edges != 1 {
				t.Fatalf("native Receipt install = %+v/%v", result, err)
			}
			witness := receiptSnapshotInstallerWitness(t, runtime, nil)
			// The selected Tarp witness counts policy records as well as Originals.
			wantRetiredRecords := uint64(len(epochs)) + retiredRows
			if witness.Generation != before.Generation+1 || witness.LocalSeq != before.LocalSeq+1 ||
				witness.ReceiptEpoch != policy.Epoch || witness.ReceiptCount != 1 ||
				witness.ReceiptRetiredCount != wantRetiredRecords || witness.ReceiptBaselineDigest != wantDigest {
				t.Fatalf("selected witness = %+v, want one new generation with archive %x", witness, wantDigest)
			}
			edge, err := runtime.Executor().Public().GetEdge(ctx, &pb.GetEdgeRequest{Tail: "tail", Head: "head"})
			if err != nil || edge.GetEdge().GetWeight() != 1.5 {
				t.Fatalf("selected graph edge = %v/%v", edge, err)
			}
			t.Logf("selected and archived %d retired policies/%d Originals around active epoch %x; generation=%d retired records=%d archive=%x",
				len(epochs), retiredRows, policy.Epoch, witness.Generation, witness.ReceiptRetiredCount, wantDigest)
		})
	}

	t.Run("invalid retired evidence leaves the cut selected", func(t *testing.T) {
		ctx := t.Context()
		valid, _ := makeFrames(t, []byte{0x11, 0x51})
		installer, runtime := newReceiptSnapshotInstallerFixture(t, valid, limits)
		if _, err := installer.Install(ctx, &receiptSnapshotTestStream{frames: valid, current: -1}); err != nil {
			t.Fatal(err)
		}
		selected := receiptSnapshotInstallerWitness(t, runtime, nil)
		// Header, two lower-epoch rows, active row, two upper-epoch rows.
		const upper = 4
		for _, tc := range []struct {
			name  string
			want  string
			reads int // zero means the sealed pass rejects after all frames
			edit  func([]*pb.SnapshotResponse) []*pb.SnapshotResponse
		}{
			{"unordered policies", "retired receipt epochs are not in strict order", 1, func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
				slices.Reverse(frames[0].GetHeader().GetReceiptMetadata().GetRetiredPolicies())
				return frames
			}},
			{"duplicate policy", "duplicate retired receipt epoch", 1, func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
				policies := frames[0].GetHeader().GetReceiptMetadata().GetRetiredPolicies()
				policies[1] = proto.CloneOf(policies[0])
				return frames
			}},
			{"undeclared epoch", "row belongs to an undeclared epoch", upper + 1, func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
				metadata := frames[0].GetHeader().GetReceiptMetadata()
				metadata.RetiredPolicies = metadata.GetRetiredPolicies()[:1]
				return frames
			}},
			{"unordered rows", "receipt rows are not in strict epoch and ID order", upper + 2, func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
				frames[upper], frames[upper+1] = frames[upper+1], frames[upper]
				return frames
			}},
			{"declared policy without rows", "retired policy has no rows", 0, func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
				frames[len(frames)-1].GetFooter().RetiredReceiptCount -= 2
				return slices.Delete(frames, upper, upper+2)
			}},
			{"policy fingerprint drift", "policy fingerprint is invalid", 0, func(frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
				frames[0].GetHeader().GetReceiptMetadata().GetRetiredPolicies()[1].Fingerprint[0] ^= 1
				return frames
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				frames := tc.edit(cloneReceiptSnapshotCollectorFrames(valid))
				stream := &receiptSnapshotTestStream{frames: frames, current: -1}
				result, err := installer.Install(t.Context(), stream)
				wantReads := tc.reads
				if wantReads == 0 {
					wantReads = len(frames)
				}
				if result.Header != nil || !errors.Is(err, errReceiptSnapshotCollect) ||
					!strings.Contains(err.Error(), tc.want) || stream.next != wantReads {
					t.Fatalf("invalid retired Receipt install = %+v/%v after %d frames, want %q after %d",
						result, err, stream.next, tc.want, wantReads)
				}
				if witness := receiptSnapshotInstallerWitness(t, runtime, nil); witness != selected {
					t.Fatalf("refusal changed the selected witness: %+v -> %+v", selected, witness)
				}
				if spools, err := filepath.Glob(filepath.Join(installer.collector.config.TempDir, ".lantern-receipt-snapshot-*.stream")); err != nil || len(spools) != 0 {
					t.Fatalf("refusal retained a Snapshot spool: %v/%v", spools, err)
				}
				t.Logf("refused after %d frames: %s", wantReads, tc.want)
			})
		}
	})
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

type receiptSpoolTestReaderAt func([]byte, int64) (int, error)

func (r receiptSpoolTestReaderAt) ReadAt(p []byte, offset int64) (int, error) {
	return r(p, offset)
}

func TestSealedReceiptGraphBodyKeepsOnlySelectedFrameBacking(t *testing.T) {
	const maxSkippedRead = 4 << 10
	header, footer := []byte("header"), []byte("footer")
	skipped := bytes.Repeat([]byte{1}, 64<<10+17)
	body := [][]byte{bytes.Repeat([]byte{2}, 48), bytes.Repeat([]byte{3}, 32)}
	var spool []byte
	for _, frame := range [][]byte{header, skipped, body[0], body[1], footer} {
		spool = binary.BigEndian.AppendUint32(spool, uint32(len(frame)))
		spool = append(spool, frame...)
	}
	skipStart := int64(len(header) + 8)
	skipEnd := skipStart + int64(len(skipped))
	section := receiptSpoolSection{size: uint64(len(spool)), frames: 5, digest: sha256.Sum256(spool)}

	readBody := func(t *testing.T, ctx context.Context, reader io.ReaderAt) (int, int, error) {
		t.Helper()
		g := sealedReceiptGraph{spool: reader, bodyStart: 2, full: section, limits: ReceiptSnapshotCollectorLimits{
			MaxFrames: section.frames, MaxCanonicalSpoolBytes: section.size, MaxFrameBytes: uint64(len(skipped)),
		}}
		var seen, peakCap int
		for raw, err := range g.BodyRecords(ctx) {
			if err != nil {
				return seen, peakCap, err
			}
			if seen >= len(body) || !bytes.Equal(raw, body[seen]) {
				t.Fatalf("unexpected Graph record at index %d: %d bytes", seen, len(raw))
			}
			seen++
			peakCap = max(peakCap, cap(raw))
		}
		return seen, peakCap, nil
	}

	t.Run("bounded backing", func(t *testing.T) {
		reader := bytes.NewReader(spool)
		var peakRead, totalRead int
		seen, peakCap, err := readBody(t, t.Context(), receiptSpoolTestReaderAt(func(p []byte, offset int64) (int, error) {
			n, err := reader.ReadAt(p, offset)
			peakRead = max(peakRead, len(p))
			totalRead += n
			return n, err
		}))
		if err != nil || seen != len(body) || totalRead != len(spool) {
			t.Fatalf("read %d Graph records and %d/%d spool bytes: %v", seen, totalRead, len(spool), err)
		}
		if peakRead > maxSkippedRead || peakCap != len(body[0]) {
			t.Fatalf("peak read request = %d bytes, borrowed Graph capacity = %d bytes; want at most %d and exactly %d",
				peakRead, peakCap, maxSkippedRead, len(body[0]))
		}
	})

	t.Run("hashes the end of the skipped payload", func(t *testing.T) {
		changed := bytes.Clone(spool)
		changed[skipEnd-1] ^= 1
		seen, _, err := readBody(t, t.Context(), bytes.NewReader(changed))
		if seen != len(body) || !errors.Is(err, errReceiptSnapshotCollect) ||
			!strings.Contains(err.Error(), "canonical spool changed after validation") {
			t.Fatalf("read %d Graph records, want terminal digest refusal: %v", seen, err)
		}
	})

	t.Run("rejects truncation within the skipped payload", func(t *testing.T) {
		seen, _, err := readBody(t, t.Context(), bytes.NewReader(spool[:skipEnd-1]))
		if seen != 0 || !errors.Is(err, errReceiptSnapshotCollect) || !strings.Contains(err.Error(), "truncated frame:") {
			t.Fatalf("read %d Graph records, want skipped payload framing refusal: %v", seen, err)
		}
	})

	t.Run("observes cancellation during a skipped payload", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		reader := bytes.NewReader(spool)
		var skippedRead int
		seen, _, err := readBody(t, ctx, receiptSpoolTestReaderAt(func(p []byte, offset int64) (int, error) {
			n, err := reader.ReadAt(p, offset)
			if offset >= skipStart && offset < skipEnd {
				skippedRead += n
				cancel()
			}
			return n, err
		}))
		if seen != 0 || !errors.Is(err, context.Canceled) || skippedRead == 0 || skippedRead > maxSkippedRead {
			t.Fatalf("canceled after %d skipped bytes and %d Graph records: %v", skippedRead, seen, err)
		}
	})
}

// This fixture exercises the physical row mapping for a namespaced native cut.
// The collector's ordinary graph replay remains the reference for admission.
func TestSealedReceiptGraphPhysicalRows(t *testing.T) {
	ctx := t.Context()
	now := time.Now()
	future, past := timestamppb.New(now.Add(time.Hour)), timestamppb.New(now.Add(-time.Hour))
	frames, policy := receiptSnapshotCollectorFixture(t)
	frames[0].GetHeader().NamespaceFormat = keyspace.Version
	stamp := frames[0].GetHeader().GetCutoffHlc()
	head, tail, edge := frames[2].GetVertex().Vertex, frames[3].GetVertex().Vertex, frames[4].GetEdge()
	head.Key, tail.Key = "data:head", "data:tail"
	head.Expiration, tail.Expiration = future, past
	edge.Tail, edge.Head, edge.NoEndpointCreation = tail.Key, head.Key, true
	expiring := proto.CloneOf(edge.Contributions[0])
	expiring.Expiration, expiring.Weight = future, -2
	expiring.ContribId[0]++
	resetStamp := proto.CloneOf(stamp)
	resetStamp.Logical--
	edge.Hlc = resetStamp
	edge.Contributions = append([]*pb.SnapshotEdgeContribution{{Weight: 3, Hlc: resetStamp}}, edge.Contributions...)
	edge.Contributions = append(edge.Contributions, expiring)
	deletedID := graphcache.ContribID{0x45}
	floors := []*pb.SnapshotResponse{
		{Entry: &pb.SnapshotResponse_VertexCausalBarrier{VertexCausalBarrier: &pb.SnapshotVertexCausalBarrier{Key: head.Key, Hlc: stamp}}},
		{Entry: &pb.SnapshotResponse_VertexCausalBarrier{VertexCausalBarrier: &pb.SnapshotVertexCausalBarrier{Key: "data:unmatched-d3", Hlc: stamp}}},
		{Entry: &pb.SnapshotResponse_EdgeCausalBarrier{EdgeCausalBarrier: &pb.SnapshotEdgeCausalBarrier{Tail: "data:barrier", Head: head.Key, Hlc: stamp}}},
		{Entry: &pb.SnapshotResponse_EdgeCausalBarrier{EdgeCausalBarrier: &pb.SnapshotEdgeCausalBarrier{Tail: tail.Key, Head: head.Key, Hlc: resetStamp}}},
		{Entry: &pb.SnapshotResponse_VertexTombstone{VertexTombstone: &pb.SnapshotVertexTombstone{Key: "data:dead", Hlc: stamp, Expiration: future}}},
		{Entry: &pb.SnapshotResponse_VertexTombstone{VertexTombstone: &pb.SnapshotVertexTombstone{Key: "data:elapsed", Hlc: stamp, Expiration: past}}},
		{Entry: &pb.SnapshotResponse_VertexTombstone{VertexTombstone: &pb.SnapshotVertexTombstone{Key: "data:unmatched-d4", Hlc: stamp, Expiration: future}}},
		{Entry: &pb.SnapshotResponse_EdgeTombstone{EdgeTombstone: &pb.SnapshotEdgeTombstone{Tail: "data:deleted", Head: head.Key, Hlc: stamp, Expiration: future}}},
		{Entry: &pb.SnapshotResponse_EdgeContributionTombstone{EdgeContributionTombstone: &pb.SnapshotEdgeContributionTombstone{Tail: tail.Key, Head: head.Key, ContribId: deletedID[:], Hlc: stamp, Expiration: future}}},
	}
	frames = slices.Insert(frames, 2, floors...)
	implicit := &pb.SnapshotResponse{Entry: &pb.SnapshotResponse_Vertex{Vertex: &pb.SnapshotVertex{
		Vertex: &pb.Vertex{Key: "data:elapsed", Value: &pb.Vertex_Nil{Nil: true}},
	}}}
	vertices := []*pb.SnapshotResponse{implicit}
	for i := range 550 {
		vertices = append(vertices, &pb.SnapshotResponse{Entry: &pb.SnapshotResponse_Vertex{Vertex: &pb.SnapshotVertex{
			Vertex: &pb.Vertex{Key: fmt.Sprintf("data:extra-%03d", i), Value: &pb.Vertex_Nil{Nil: true}},
		}}})
	}
	frames = slices.Insert(frames, 2+len(floors), vertices...)
	footer := frames[len(frames)-1].GetFooter()
	footer.VertexCount += uint64(len(vertices))
	footer.VertexCausalBarrierCount, footer.EdgeCausalBarrierCount = 2, 2
	footer.VertexTombstoneCount, footer.EdgeTombstoneCount, footer.EdgeContributionTombstoneCount = 3, 1, 1

	limits := receiptSnapshotCollectorLimits()
	limits.MaxGraphFrames = 1024
	limits.MaxFrames, _ = receiptSnapshotFrameLimit(limits.MaxActiveReceipts, limits.MaxRetiredReceipts, limits.MaxGraphFrames)
	collector := newReceiptSnapshotTestCollector(t, t.TempDir(), policy, limits)
	var replayed *graphcache.GraphCache[string, *pb.Vertex]
	collector.config.ConfigureGraph = func(graph *graphcache.GraphCache[string, *pb.Vertex]) error {
		replayed = graph
		return nil
	}
	candidate, err := collector.Collect(ctx, &receiptSnapshotTestStream{frames: frames, current: -1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := candidate.Close(); err != nil {
			t.Error(err)
		}
	})
	if _, _, found := replayed.GetEdgeDetail(tail.Key, head.Key); found {
		t.Fatal("expired tail exposed the retained Edge")
	}
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	_, reference := newReceiptSnapshotTestGeneration(t)
	if err := replayed.WriteStorageGeneration(ctx, rows, reference); err != nil {
		t.Fatal(err)
	}
	// The detached fixture's Graph replay checks visible row mapping. The
	// native storage contract also retains the exact expired D4 it omits.
	elapsedStamp, ok := archiveHLC(stamp)
	if !ok {
		t.Fatal("invalid elapsed D4 stamp")
	}
	elapsedCell, err := rows.D4RetirementCell(
		graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: "data:elapsed"},
		elapsedStamp,
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := reference.MergeRetiredD4(ctx, func(yield func(graphstore.RetiredD4Cell, error) bool) {
		yield(elapsedCell, nil)
	}); err != nil {
		t.Fatal(err)
	}
	want := receiptSnapshotTestPhysicalRows(t, reference)
	capture, err := candidate.takeGraphSource(ctx)
	if err != nil {
		t.Fatal(err)
	}
	streamed, _, err := (ReceiptBaselineCodec{}).StageReceiptBaselineCapture(ctx, capture, dataruntime.OwnedGraphFrames, policy, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	if streamed.Graph != nil || streamed.PrepareGraph == nil {
		t.Fatal("sealed namespaced receipt baselines must prepare their Graph directly")
	}
	_, direct := newReceiptSnapshotTestGeneration(t)
	projection, at, err := streamed.PrepareGraph(ctx, direct)
	if err != nil {
		t.Fatal(err)
	}
	projection, err = replayed.PrepareReceiptStorageSnapshotCandidate(ctx, projection, rows, direct, at)
	if err != nil {
		t.Fatal(err)
	}
	if !projection.StorageBoundTo(direct.Database()) || projection.VertexCount() != 552 || projection.EdgeCount() != 1 {
		t.Fatal("direct receipt staging did not recover its private cold projections")
	}
	got := receiptSnapshotTestPhysicalRows(t, direct)
	if len(want) == 0 || !slices.EqualFunc(want, got, func(a, b tarp.Entry) bool {
		return bytes.Equal(a.Key, b.Key) && bytes.Equal(a.Value, b.Value)
	}) {
		t.Fatalf("physical rows differ:\nreplayed %x\nstreamed %x", want, got)
	}
	t.Logf("matched %d physical rows", len(got))

	t.Run("verifies unmatched floor tails", func(t *testing.T) {
		source := *capture.GraphSource.(*sealedReceiptGraph)
		source.floors = maps.Clone(source.floors)
		// The body still has a valid seal. Each unmatched floor section
		// must report its own verification failure during the final drain.
		for _, kind := range []graphstore.FloorKind{graphstore.VertexBarrier, graphstore.VertexTombstone} {
			section := source.floors[kind]
			section.digest[0] ^= 1
			source.floors[kind] = section
		}
		_, target := newReceiptSnapshotTestGeneration(t)
		err := stageNativeReceiptRows(t.Context(), &source, rows, target, now, false)
		if err == nil || strings.Count(err.Error(), "canonical spool changed after validation") != 2 {
			t.Fatalf("expected both floor seal errors, got %v", err)
		}
	})

	// A truncated footer follows complete graph frames and already-flushed
	// hidden batches. None of these rows may be published or retained.
	db, failed := newReceiptSnapshotTestGeneration(t)
	if err := candidate.spool.Truncate(int64(candidate.metadata.SpoolBytes) - 1); err != nil {
		t.Fatal(err)
	}
	if err := stageNativeReceiptRows(ctx, capture.GraphSource.(*sealedReceiptGraph), rows, failed, now, false); err == nil {
		t.Fatal("accepted truncated sealed spool")
	}
	if err := failed.Inspect(ctx, func(active, staged graphstore.GenerationRows) error {
		if _, found, err := rows.VertexAt(staged, "data:extra-000", now); err != nil || !found {
			t.Fatalf("fixture did not flush hidden Vertex before error: %t %v", found, err)
		}
		if _, found, err := rows.VertexAt(active, "data:extra-000", now); err != nil || found {
			t.Fatalf("failed install changed active Vertex: %t %v", found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	failed.Abort()
	if err := db.Reclaim(ctx); err != nil {
		t.Fatal(err)
	}
	if err := failed.Publish(ctx, nil); !errors.Is(err, graphstore.ErrGenerationClosed) {
		t.Fatalf("publish after abort = %v", err)
	}

	installer, runtime := newReceiptSnapshotInstallerFixture(t, frames, limits)
	installer.collector.config.ConfigureGraph = func(*graphcache.GraphCache[string, *pb.Vertex]) error {
		return errors.New("protected native install unexpectedly constructed a validation GraphCache")
	}
	target := installer.target
	var checkedFrontier bool
	installer.target = receiptInstallTargetFunc(func(ctx context.Context, capture dataruntime.ReceiptWholeStateCapture) error {
		if capture.OriginSource == nil || capture.OriginCount() != 1 || len(capture.Origins) != 0 {
			t.Fatal("namespaced native handoff did not keep only the sealed Frontier")
		}
		detached := capture
		detached.OriginSource = nil
		for origin, err := range capture.OriginSource.Rows(ctx) {
			if err != nil {
				t.Fatal(err)
			}
			detached.Origins = append(detached.Origins, origin)
		}
		codec := ReceiptBaselineCodec{}
		want, wantSize, err := codec.DigestCombinedReceiptBaseline(ctx, detached)
		if err != nil {
			t.Fatal(err)
		}
		got, gotSize, err := codec.DigestCombinedReceiptBaseline(ctx, capture)
		if err != nil || got != want || gotSize != wantSize {
			t.Fatalf("rewound Frontier changed the baseline digest or size: %x/%d/%v vs %x/%d", got, gotSize, err, want, wantSize)
		}
		checkedFrontier = true
		return target.InstallOwnedReceiptBaseline(ctx, capture)
	})
	mismatched := cloneReceiptSnapshotCollectorFrames(frames)
	mismatched[2].GetVertexCausalBarrier().Hlc.Logical--
	if result, err := installer.Install(ctx, &receiptSnapshotTestStream{frames: mismatched, current: -1}); result.Header != nil || err == nil ||
		!strings.Contains(err.Error(), "implicit vertex HLC differs from its barrier") {
		t.Fatalf("sealed cursor accepted mismatched inherited floor: %+v, %v", result, err)
	}
	overlapping := cloneReceiptSnapshotCollectorFrames(frames)
	for _, frame := range overlapping {
		if edge := frame.GetEdge(); edge != nil {
			edge.Contributions[len(edge.Contributions)-1].ContribId = deletedID[:]
		}
	}
	if result, err := installer.Install(ctx, &receiptSnapshotTestStream{frames: overlapping, current: -1}); result.Header != nil || err == nil ||
		!strings.Contains(err.Error(), "live edge Add and contribution tombstone overlap") {
		t.Fatalf("sealed cursor accepted overlapping Source removal: %+v, %v", result, err)
	}
	t.Run("normalizes an elapsed Edge reset", func(t *testing.T) {
		expired := cloneReceiptSnapshotCollectorFrames(frames)
		for _, frame := range expired {
			if edge := frame.GetEdge(); edge != nil {
				edge.Contributions[0].Expiration = past
			}
		}
		installer, runtime := newReceiptSnapshotInstallerFixture(t, expired, limits)
		installer.collector.config.ConfigureGraph = func(*graphcache.GraphCache[string, *pb.Vertex]) error {
			return errors.New("protected native install unexpectedly constructed a validation GraphCache")
		}
		result, err := installer.Install(ctx, &receiptSnapshotTestStream{frames: expired, current: -1})
		if err != nil || result.Graph.Vertices != footer.GetVertexCount() || result.Graph.Edges != footer.GetEdgeCount() {
			t.Fatalf("native install with an elapsed reset = %+v, %v", result, err)
		}
		view, err := runtime.GraphStore().Read()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = view.Close() }()
		recovery := rows.Recovery(view.Rows())
		key := graphstore.EdgeKey[string]{Tail: tail.Key, Head: head.Key}
		floorKey := graphstore.FloorKey[string]{Kind: graphstore.EdgeBarrier, Tail: key.Tail, Head: key.Head}
		floor, found, err := recovery.GetFloor(floorKey)
		wantFloor, _ := archiveHLC(resetStamp)
		if err != nil || !found || floor.HLC != wantFloor || !floor.Expiration.IsZero() {
			t.Fatalf("selected Edge D3 = %+v/%t/%v, want permanent %v", floor, found, err, wantFloor)
		}
		if source, found, err := recovery.GetSource(key, graphstore.SourceID{}); err != nil || found {
			t.Fatalf("selected elapsed reset Source = %+v/%t/%v", source, found, err)
		}
		for _, add := range edge.GetContributions()[1:] {
			id := graphstore.SourceID{ContribID: [24]byte(add.GetContribId())}
			wantHLC, _ := archiveHLC(add.GetHlc())
			wantExpiration := time.Time{}
			if add.GetExpiration() != nil {
				wantExpiration = add.GetExpiration().AsTime()
			}
			source, found, err := recovery.GetSource(key, id)
			if err != nil || !found || source.HLC != wantHLC || source.Weight != add.GetWeight() || !source.Expiration.Equal(wantExpiration) {
				t.Fatalf("selected newer Add %x = %+v/%t/%v", id.ContribID, source, found, err)
			}
		}
		if _, _, found := runtime.GraphCache().GetEdgeDetail(tail.Key, head.Key); found {
			t.Fatal("retained Edge exposed its expired endpoint")
		}
	})
	result, err := installer.Install(ctx, &receiptSnapshotTestStream{frames: frames, current: -1})
	if err != nil || result.Graph.Vertices != footer.GetVertexCount() || !checkedFrontier {
		t.Fatalf("certified native direct install = %+v, %v", result, err)
	}
	checkPublished := func(r *dataruntime.ServingRuntime) {
		t.Helper()
		if installed, found, err := r.GraphCache().ReadVertex(head.Key); err != nil || !found || !proto.Equal(installed, head) {
			t.Fatalf("published cold Vertex differs = %v, %v, %v", installed, found, err)
		}
		if _, _, found := r.GraphCache().GetEdgeDetail(tail.Key, head.Key); found {
			t.Fatal("published protected Edge should remain undisclosed through its expired endpoint")
		}
		if got := r.GraphCache().SnapshotReplication().Tombstones.EdgeContributions; len(got) != 1 || got[0].ContribID != deletedID {
			t.Fatalf("published removed Source floor = %+v", got)
		}
	}
	checkPublished(runtime)
	if err := runtime.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := dataruntime.OpenReceiptDatabase(ctx, dataruntime.ReceiptDatabaseConfig{
		Path: filepath.Join(installer.collector.config.TempDir, "graph"), Receipt: policy, NamespaceFormat: keyspace.Version,
		Log: mutationlog.Options{Capacity: 8, SubscriberBuffer: 2}, DefaultTTL: time.Hour,
		ConfigureGraph: func(graph *graphcache.GraphCache[string, *pb.Vertex]) error {
			graphcache.EnablePrefixIndex(graph)
			return nil
		},
		NodeID: hlc.NodeID{0x71}, Now: policy.ClockHighWater, BaselineCodec: ReceiptBaselineCodec{},
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	checkPublished(reopened)
}

func newReceiptSnapshotTestGeneration(t *testing.T) (*graphstore.DB, *graphstore.Generation) {
	ctx := t.Context()
	t.Helper()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(target.Abort)
	return db, target
}
func receiptSnapshotTestPhysicalRows(t *testing.T, target *graphstore.Generation) []tarp.Entry {
	ctx := t.Context()
	t.Helper()
	var entries []tarp.Entry
	if err := target.Inspect(ctx, func(_, staged graphstore.GenerationRows) error {
		if err := staged.VerifyGraphMetadata(ctx); err != nil {
			return err
		}
		for row, err := range staged.Records(ctx) {
			if err != nil {
				return err
			}
			entries = append(entries, tarp.Entry{Key: bytes.Clone(row.Key), Value: bytes.Clone(row.Value)})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return entries
}

func TestSealedLogicalReceiptGraphStagesImplicitEndpoints(t *testing.T) {
	ctx := t.Context()
	frames, policy := receiptSnapshotCollectorFixture(t)
	now := time.Now()
	past, first := timestamppb.New(now.Add(-time.Hour)), timestamppb.New(now.Add(10*time.Minute))
	long := timestamppb.New(now.Add(time.Hour))
	const inherited, deleted, explicit, zeroEndpoint = "a-inherited", "b-deleted", "z-explicit", "zz-zero"
	stamp := func(logical uint32) *pb.HLCTimestamp {
		result := proto.CloneOf(frames[0].GetHeader().GetCutoffHlc())
		result.Logical = logical
		return result
	}
	body := []*pb.SnapshotResponse{
		{Entry: &pb.SnapshotResponse_VertexCausalBarrier{VertexCausalBarrier: &pb.SnapshotVertexCausalBarrier{Key: inherited, Hlc: stamp(1)}}},
		{Entry: &pb.SnapshotResponse_EdgeCausalBarrier{EdgeCausalBarrier: &pb.SnapshotEdgeCausalBarrier{Tail: inherited, Head: explicit, Hlc: stamp(1)}}},
		{Entry: &pb.SnapshotResponse_EdgeCausalBarrier{EdgeCausalBarrier: &pb.SnapshotEdgeCausalBarrier{Tail: zeroEndpoint, Head: explicit, Hlc: stamp(1)}}},
		{Entry: &pb.SnapshotResponse_VertexTombstone{VertexTombstone: &pb.SnapshotVertexTombstone{Key: deleted, Hlc: stamp(1), Expiration: long}}},
		{Entry: &pb.SnapshotResponse_EdgeTombstone{EdgeTombstone: &pb.SnapshotEdgeTombstone{Tail: deleted, Head: explicit, Hlc: stamp(1), Expiration: long}}},
	}
	vertex := func(key string, expiration *timestamppb.Timestamp, hlc *pb.HLCTimestamp) *pb.SnapshotResponse {
		return &pb.SnapshotResponse{Entry: &pb.SnapshotResponse_Vertex{Vertex: &pb.SnapshotVertex{
			Vertex: &pb.Vertex{Key: key, Expiration: expiration, Value: &pb.Vertex_Nil{Nil: true}}, Hlc: hlc,
		}}}
	}
	add := func(id byte, weight float32, logical uint32, expiration *timestamppb.Timestamp) *pb.SnapshotEdgeContribution {
		var contribution graphcache.ContribID
		contribution[0] = id
		return &pb.SnapshotEdgeContribution{Weight: weight, ContribId: contribution[:], Hlc: stamp(logical), Expiration: expiration}
	}
	edge := func(tail, head string, reset *pb.HLCTimestamp, contributions ...*pb.SnapshotEdgeContribution) *pb.SnapshotResponse {
		return &pb.SnapshotResponse{Entry: &pb.SnapshotResponse_Edge{Edge: &pb.SnapshotEdge{
			Tail: tail, Head: head, Hlc: reset, Contributions: contributions,
		}}}
	}
	body = append(body, vertex(inherited, past, stamp(1)), vertex(deleted, past, nil))
	const intermediate = 128
	for i := range intermediate {
		body = append(body, vertex(fmt.Sprintf("filler-%03d", i), nil, stamp(2)))
	}
	resident := vertex(explicit, long, stamp(2))
	resident.GetVertex().GetVertex().Value = &pb.Vertex_String_{String_: "explicit value"}
	body = append(body, resident, vertex(zeroEndpoint, past, stamp(2)))
	// ID order determines endpoint creation. HLC order determines float32
	// addition, and the expired first ID wins neither.
	body = append(body, edge(inherited, deleted, nil,
		add(1, 99, 0, past), add(2, 1, 2, first), add(3, 1<<30, 0, long), add(4, -(1<<30), 1, nil)))
	for i := range intermediate {
		body = append(body, edge(inherited, fmt.Sprintf("filler-%03d", i), nil, add(1, 1, 2, nil)))
	}
	// This frame occurs on a later hidden cut and still cannot renew the
	// implicit tail. The explicit live head keeps its value and lifetime.
	body = append(body, edge(inherited, explicit, stamp(1),
		&pb.SnapshotEdgeContribution{Weight: 7, Hlc: stamp(1)}, add(1, 3, 2, nil)))
	body = append(body, edge(deleted, explicit, nil, add(1, 4, 2, past)))
	// A live zero reset creates its missing endpoint even though archive
	// staging reclaims the zero-only bucket and retains its Put barrier.
	body = append(body, edge(zeroEndpoint, explicit, stamp(1),
		&pb.SnapshotEdgeContribution{Weight: 0, Hlc: stamp(1), Expiration: long}))
	footer := frames[len(frames)-1].GetFooter()
	footer.VertexCount = intermediate + 4
	footer.EdgeCount = intermediate + 4
	footer.VertexCausalBarrierCount, footer.VertexTombstoneCount = 1, 1
	footer.EdgeCausalBarrierCount, footer.EdgeTombstoneCount = 2, 1
	frames = append(append(frames[:2:2], body...), frames[len(frames)-1])

	limits := receiptSnapshotCollectorLimits()
	limits.MaxGraphFrames = 512
	limits.MaxFrames, _ = receiptSnapshotFrameLimit(limits.MaxActiveReceipts, limits.MaxRetiredReceipts, limits.MaxGraphFrames)
	collector := newReceiptSnapshotTestCollector(t, t.TempDir(), policy, limits)
	var replayed *graphcache.GraphCache[string, *pb.Vertex]
	collector.config.ConfigureGraph = func(graph *graphcache.GraphCache[string, *pb.Vertex]) error {
		replayed = graph
		return nil
	}
	referenceInput, err := collector.Collect(ctx, &receiptSnapshotTestStream{frames: frames, current: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer referenceInput.Close()

	collector.config.ConfigureGraph = func(*graphcache.GraphCache[string, *pb.Vertex]) error {
		return errors.New("logical installer constructed a replay cache")
	}
	nativeInput, err := collector.collect(ctx, &receiptSnapshotTestStream{frames: frames, current: -1}, true)
	if err != nil {
		t.Fatal(err)
	}
	defer nativeInput.Close()
	logical, err := nativeInput.takeGraphSource(ctx)
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := referenceInput.takeCapture(ctx)
	if err != nil {
		t.Fatal(err)
	}
	codec := ReceiptBaselineCodec{}
	digest, size, err := codec.DigestCombinedReceiptBaseline(ctx, logical)
	if err != nil {
		t.Fatal(err)
	}
	legacyDigest, legacySize, err := codec.DigestCombinedReceiptBaseline(ctx, legacy)
	if err != nil || digest != legacyDigest || size != legacySize {
		t.Fatalf("logical receipt digest or size differs from materialized replay: %v", err)
	}
	candidate, graphFrames, err := codec.StageReceiptBaselineCapture(ctx, logical, dataruntime.OwnedGraphFrames, policy, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	if candidate.Graph != nil || candidate.PrepareGraph == nil || len(graphFrames) != 2 || logical.GraphSource == nil {
		t.Fatal("logical native install retained a materialized intermediate")
	}
	_, staged := newReceiptSnapshotTestGeneration(t)
	if _, _, err := candidate.PrepareGraph(ctx, staged); err != nil {
		t.Fatal(err)
	}
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	_, reference := newReceiptSnapshotTestGeneration(t)
	if err := replayed.WriteStorageGeneration(ctx, rows, reference); err != nil {
		t.Fatal(err)
	}
	want, got := receiptSnapshotTestPhysicalRows(t, reference), receiptSnapshotTestPhysicalRows(t, staged)
	if !slices.EqualFunc(want, got, func(a, b tarp.Entry) bool {
		return bytes.Equal(a.Key, b.Key) && bytes.Equal(a.Value, b.Value)
	}) {
		for i := range min(len(want), len(got)) {
			if !bytes.Equal(want[i].Key, got[i].Key) || !bytes.Equal(want[i].Value, got[i].Value) {
				t.Fatalf("row %d differs: replayed %x=%x, direct %x=%x", i, want[i].Key, want[i].Value, got[i].Key, got[i].Value)
			}
		}
		t.Fatalf("physical row count differs: replayed %d, direct %d", len(want), len(got))
	}
	if err := staged.Inspect(ctx, func(active, hidden graphstore.GenerationRows) error {
		for _, key := range []string{inherited, deleted} {
			value, present, err := rows.VertexAt(hidden, key, first.AsTime().Add(-time.Nanosecond))
			if err != nil || !present || value != nil {
				t.Fatalf("exact implicit endpoint %q = %v %t %v", key, value, present, err)
			}
			if live, err := rows.HasVertexAt(hidden, key, first.AsTime()); err != nil || live {
				t.Fatalf("implicit endpoint %q outlived its first live Add: %t %v", key, live, err)
			}
			if live, err := rows.HasVertexAt(active, key, now); err != nil || live {
				t.Fatalf("hidden replay changed the active endpoint %q: %t %v", key, live, err)
			}
		}
		live, found, err := rows.VertexAt(hidden, explicit, first.AsTime())
		if err != nil || !found || !proto.Equal(live, resident.GetVertex().GetVertex()) {
			t.Fatalf("Edge replay changed explicit endpoint: %v %t %v", live, found, err)
		}
		zero, found, err := rows.VertexAt(hidden, zeroEndpoint, long.AsTime().Add(-time.Nanosecond))
		if err != nil || !found || zero != nil {
			t.Fatalf("zero reset's implicit endpoint = %v %t %v", zero, found, err)
		}
		if live, err := rows.HasVertexAt(hidden, zeroEndpoint, long.AsTime()); err != nil || live {
			t.Fatalf("zero reset's implicit endpoint outlived its deadline: %t %v", live, err)
		}
		detail, err := rows.EdgeAt(ctx, hidden, graphstore.EdgeKey[string]{Tail: inherited, Head: deleted}, now)
		if err != nil || !detail.Found || detail.Weight != 1 {
			t.Fatalf("HLC-ordered Source weight = %+v %v", detail, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	t.Logf("matched %d physical rows across bounded logical chunks", len(got))
}

func TestReceiptSnapshotInstallsIntoSparseReceiptStartup(t *testing.T) {
	frames, policy := receiptSnapshotCollectorFixtureWithRetired(t)
	ctx := t.Context()
	stamp := frames[0].GetHeader().GetCutoffHlc()
	large := strings.Repeat("l", 16<<10)
	deadline := timestamppb.New(time.Now().UTC().Add(time.Hour))
	vertex := func(key, payload string, expiry *timestamppb.Timestamp) *pb.SnapshotResponse {
		return &pb.SnapshotResponse{Entry: &pb.SnapshotResponse_Vertex{Vertex: &pb.SnapshotVertex{
			Vertex: &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: payload}, Expiration: expiry}, Hlc: stamp,
		}}}
	}
	first := slices.IndexFunc(frames, func(frame *pb.SnapshotResponse) bool { return frame.GetVertex() != nil })
	frames = slices.Insert(frames, first+1, vertex("large", large, nil))
	frames = slices.Insert(frames, first+3, vertex("tiny", "finite", deadline))
	frames[len(frames)-1].GetFooter().VertexCount += 2
	capture, err := dataruntime.DecodeReceiptSnapshotFrames(frames, policy, receiptSnapshotRetiredConfig(policy))
	if err != nil {
		t.Fatal(err)
	}
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	for _, native := range []bool{true, false} {
		name := "borrowed archive"
		if native {
			name = "native checked stream"
		}
		t.Run(name, func(t *testing.T) {
			cfg := dataruntime.ReceiptDatabaseConfig{
				Path: filepath.Join(t.TempDir(), "graph"), Receipt: policy, DefaultTTL: time.Hour,
				Log: mutationlog.Options{Capacity: 8, SubscriberBuffer: 2}, NodeID: hlc.NodeID{0x71},
				Now: policy.ClockHighWater, BaselineCodec: ReceiptBaselineCodec{},
				ConfigureGraph: func(graph *graphcache.GraphCache[string, *pb.Vertex]) error {
					graphcache.EnableStorageKeyPrefixIndex(graph)
					return nil
				},
			}
			openRuntime := func(fresh bool) *dataruntime.ServingRuntime {
				t.Helper()
				db, err := graphstore.Open(ctx, cfg.Path, cfg.NodeID)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = db.Close() })
				graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](cfg.DefaultTTL)
				if err := cfg.ConfigureGraph(graph); err != nil {
					t.Fatal(err)
				}
				if err := rows.BuildSourceOrder(ctx, db); err != nil {
					t.Fatal(err)
				}
				if err := db.WithReadView(func(view *graphstore.ReadView) error {
					return graph.RestoreReceiptStorageForServing(ctx, rows, view)
				}); err != nil {
					t.Fatal(err)
				}
				stage := func(ctx context.Context, gen uint64, snap *tarp.Snapshot, batch graphstore.Writer, keys graphcache.StorageKeys[string], writer graphcache.StorageRowWriter[string, *pb.Vertex]) error {
					if writer == nil {
						writer = graph
					}
					return writer.StoreRows(ctx, rows, snap, batch, gen, keys)
				}
				runtime, err := dataruntime.NewTarpReceiptServingRuntime(ctx, graph, db, stage, cfg, fresh)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = runtime.Close() })
				executor := runtime.Executor().WithTombstoneTTL(time.Hour)
				if err := runtime.CertifyInstallation(executor, runtime.Replication()); err != nil {
					t.Fatal(err)
				}
				return runtime
			}
			runtime := openRuntime(true)
			old, err := runtime.GraphStore().Read()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = old.Close() })
			if native {
				collector, err := NewReceiptSnapshotCollector(ReceiptSnapshotCollectorConfig{
					TempDir: t.TempDir(), Limits: receiptSnapshotCollectorLimits(), ExpectedPolicy: policy,
					ExpectedRetiredConfig: receiptSnapshotRetiredConfig(policy), DefaultTTL: cfg.DefaultTTL, ConfigureGraph: cfg.ConfigureGraph,
				})
				if err != nil {
					t.Fatal(err)
				}
				installer, err := NewReceiptSnapshotInstaller(collector, runtime.Executor(), nil)
				if err != nil {
					t.Fatal(err)
				}
				if result, err := installer.Install(ctx, &receiptSnapshotTestStream{frames: frames, current: -1}); err != nil || result.Header == nil {
					t.Fatalf("native Receipt install: %v, %v", result, err)
				}
			} else if err := runtime.Executor().InstallReceiptBaseline(ctx, capture); err != nil {
				t.Fatalf("private archive install: %v", err)
			}
			check := func(runtime *dataruntime.ServingRuntime) {
				t.Helper()
				if !runtime.GraphCache().OmitsPermanentIsolatedVertices() || runtime.GraphCache().VertexCount() != 4 || runtime.ReceiptStats().Entries != len(capture.Receipts.Receipts) {
					t.Fatal("Snapshot changed Receipt projection policy or row census")
				}
				for _, want := range []*pb.Vertex{vertex("large", large, nil).GetVertex().GetVertex(), vertex("tiny", "finite", deadline).GetVertex().GetVertex()} {
					got, err := runtime.Executor().GetVertex(ctx, &pb.GetVertexRequest{Key: want.GetKey()})
					if err != nil || !proto.Equal(got.GetVertex(), want) {
						t.Fatalf("selected Vertex %q: exact=%t err=%v", want.GetKey(), proto.Equal(got.GetVertex(), want), err)
					}
				}
				if weight, found := runtime.GraphCache().GetWeight("tail", "head"); !found || weight != 1.5 {
					t.Fatalf("selected Edge: %g/%t", weight, found)
				}
			}
			check(runtime)
			if empty, err := old.Rows().EmptyGraph(ctx); err != nil || !empty {
				t.Fatalf("old pinned Graph changed: %t/%v", empty, err)
			}
			if err := old.Close(); err != nil {
				t.Fatal(err)
			}
			if err := runtime.Close(); err != nil {
				t.Fatal(err)
			}
			check(openRuntime(false))
		})
	}
}
