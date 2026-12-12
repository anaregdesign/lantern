package provider

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	"github.com/anaregdesign/lantern/core/storage/scratch"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/backup"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/internal/graphstorage"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/prototime"
	"github.com/anaregdesign/lantern/server/internal/query"
	"github.com/anaregdesign/lantern/server/internal/snapshotorigin"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func certifiedSnapshotInstallerRuntime(
	t *testing.T,
	config ReceiptConfig,
) (*dataruntime.ServingRuntime, *dataruntime.Executor, runtimeCertified) {
	t.Helper()
	replicationConfig := ReplicationConfig{
		NodeID: hlc.NodeID{0x61}, nodeIDExplicit: config.Mode != ReceiptModeGraphOnly,
	}
	runtime, cleanup, err := NewServingRuntime(
		config,
		CacheConfig{CacheSettings: CacheSettings{DataDir: t.TempDir(), TTL: time.Hour}},
		SearchConfig{},
		MutationLogConfig{Capacity: 8, SubscriberBuffer: 2},
		replicationConfig,
		backup.Config{},
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	primary := runtime.Executor().WithTombstoneTTL(time.Hour)
	replicationService := runtime.Replication()
	certified, err := NewRuntimeCertified(runtime, primary, replicationService, NetConfig{})
	if err != nil {
		t.Fatal(err)
	}
	return runtime, primary, certified
}

func TestSnapshotInstallerSelectionMatchesRuntime(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, tc := range []struct {
		name   string
		config func() ReceiptConfig
		format pb.SnapshotFormat
	}{
		{
			name: "graph only",
			config: func() ReceiptConfig {
				return ReceiptConfig{Mode: ReceiptModeGraphOnly}
			},
			format: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1,
		},
		{
			name: "durable",
			config: func() ReceiptConfig {
				return validReceiptProviderConfig(ReceiptModeFresh)
			},
			format: pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := tc.config()
			runtime, primary, certified := certifiedSnapshotInstallerRuntime(t, config)
			selection, err := NewSnapshotInstallerSelection(
				config,
				GraphSnapshotSpoolConfig{},
				PeerPlaneConfig{},
				CacheConfig{CacheSettings: CacheSettings{DataDir: t.TempDir(), TTL: time.Hour}},
				SearchConfig{},
				runtime,
				primary,
				logger,
				certified,
			)
			if err != nil {
				t.Fatal(err)
			}
			selected := selection.selected()
			if selected == nil {
				t.Fatal("format selection did not provide an owned installer")
			}
			if got := selected.RequiredFormat(); got != tc.format {
				t.Fatalf("required format = %v, want %v", got, tc.format)
			}
			if !selected.CompatibleFormat(tc.format) {
				t.Fatalf("selected installer rejects its required format %v", tc.format)
			}
			otherFormat := pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT
			if tc.format == otherFormat {
				otherFormat = pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1
			}
			if selected.CompatibleFormat(otherFormat) {
				t.Fatalf("selected installer accepts the other runtime format %v", otherFormat)
			}

		})
	}
}

type snapshotSeedCheckContext struct {
	context.Context
	check func()
}

func (c snapshotSeedCheckContext) Err() error {
	c.check()
	return c.Context.Err()
}

func TestSnapshotInstallerSelectionPublishesCheckedGraphOnlyFloors(t *testing.T) {
	ctx := t.Context()
	limits := NetConfig{MaxRecvMsgBytes: 1 << 20, MaxSendMsgBytes: 1 << 20}
	donorID, targetID := hlc.NodeID{1}, hlc.NodeID{2}
	// An embedded donor supplies the isolated floor image for the recapture
	// interleaving. Managed peer capture has its own signed counted test.
	donorGraph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](0)
	donorGraph.RetainDanglingEdgeHistory()
	donor, err := dataruntime.OpenGraphDatabase(ctx, t.TempDir(), donorID, donorGraph, mutationlog.Options{Capacity: 3}, keyspace.Version)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = donor.Close() })
	targetPath := t.TempDir()
	target := openCountedPumpTestNode(t, targetPath, targetID, false, true, limits)
	putEdge := func(node *dataruntime.Executor, edge *pb.Edge, want pb.PutOutcome) {
		t.Helper()
		resp, err := node.Public().PutEdge(ctx, &pb.PutEdgeRequest{Edge: edge})
		if err != nil || resp.GetOutcome() != want {
			t.Fatalf("PutEdge %v = %v/%v, want %v", edge, resp, err, want)
		}
	}
	putEdge(target.primary, &pb.Edge{Tail: "keep", Head: "edge", Weight: 3.5}, pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE)
	putEdge(donor.Executor(), &pb.Edge{Tail: "floor", Head: "only", Weight: 5, Expiration: timestamppb.New(time.Now().Add(-time.Minute))},
		pb.PutOutcome_PUT_OUTCOME_EXPIRED)
	target.close()
	target = openCountedPumpTestNode(t, targetPath, targetID, false, false, limits)
	if !target.data.GraphCache().UsesSettledUnprojectedEdgeHeaders() {
		t.Fatal("receiver did not reopen with certified settled Edge headers")
	}
	db := target.data.GraphStore()
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Close() }()
	pins := db.StorageObservation().GraphReadViews
	prior, err := target.data.TarpBackupWitness(old.Snapshot, old.Generation)
	if err != nil || prior.LocalSeq != 1 {
		t.Fatalf("old Relay tip = %d/%v", prior.LocalSeq, err)
	}

	source := new(providerReceiptSnapshotStream)
	if err := donor.Replication().Snapshot(ctx, &pb.SnapshotRequest{
		NamespaceFormat: keyspace.Version, RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1,
	}, source); err != nil {
		t.Fatal(err)
	}
	if len(source.frames) != 3 || source.frames[1].GetEdgeCausalBarrier() == nil {
		t.Fatalf("donor did not produce a floor-only image: %v", source.frames)
	}
	floor := source.frames[1].GetEdgeCausalBarrier()
	key := graphstore.EdgeKey[string]{Tail: floor.GetTail(), Head: floor.GetHead()}
	stamp := hlc.Timestamp{WallNs: floor.GetHlc().GetWallNs(), Logical: floor.GetHlc().GetLogical(), NodeID: donorID}
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	var history bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&history, nil))
	target.primary.WithLogger(logger)
	selection, err := NewSnapshotInstallerSelection(target.config.Receipts,
		GraphSnapshotSpoolConfig{Directory: dir, MaxDiskBytes: 8 << 20, MaxFrameBytes: 1 << 20}, PeerPlaneConfig{},
		target.config.Cache, target.config.Search, target.data, target.primary, logger, target.certified)
	if err != nil {
		t.Fatal(err)
	}
	checkScratch := func() {
		t.Helper()
		if files, err := os.ReadDir(dir); err != nil || len(files) != 1 || files[0].Name() != ".lantern-snapshot-owner" {
			t.Fatalf("unexpected Snapshot scratch after return: %v/%v", files, err)
		}
	}
	badFooter := proto.CloneOf(source.frames[2])
	badFooter.GetFooter().EdgeCausalBarrierCount++
	if _, err := selection.selected().Install(ctx, &providerReceiptSnapshotStream{
		frames: []*pb.SnapshotResponse{source.frames[0], source.frames[1], badFooter},
	}); err == nil || !strings.Contains(err.Error(), "footer count mismatch") || history.Len() != 0 ||
		db.CommittedRevision() != old.Revision || target.primary.SnapshotRepairRequired() {
		t.Fatalf("invalid sealed input reached live admission: %v; %s", err, history.String())
	}
	checkScratch()

	var advanced uint64
	installCtx := snapshotSeedCheckContext{Context: ctx, check: func() {
		if advanced == 0 && db.StorageObservation().GraphReadViews > pins {
			// Invalidate the preliminary seed with a real public publication.
			resp, err := target.primary.Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "advance"}})
			if err != nil || resp.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
				t.Fatalf("independent publication: %v/%v", resp, err)
			}
			advanced = db.CommittedRevision()
		}
	}}
	result, err := selection.selected().Install(installCtx, source)
	if err != nil || result.Graph.EdgeCausalBarriers != 1 || advanced != old.Revision+1 ||
		db.CommittedRevision() != advanced+1 || target.primary.SnapshotRepairRequired() ||
		strings.Count(history.String(), "result=verified_clear") != 1 {
		t.Fatalf("checked floor replay did not select once: result=%+v/%v, old=%d drift=%d current=%d; %s",
			result, err, old.Revision, advanced, db.CommittedRevision(), history.String())
	}
	checkScratch()
	if got, err := rows.ReadEdgeCausalFloors(ctx, old.Rows(), key); err != nil || got != (graphstore.EdgeCausalFloors{}) {
		t.Fatalf("prior pin observed the new floor: %+v/%v", got, err)
	}
	if got, err := target.data.TarpBackupWitness(old.Snapshot, old.Generation); err != nil || got != prior ||
		db.StorageObservation().GraphReadViews != pins {
		t.Fatalf("old Relay or pin ownership changed: %+v/%v", got, err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	check := func(node countedPumpTestNode) dataruntime.TarpBackupWitness {
		t.Helper()
		for origin, want := range map[hlc.NodeID]uint64{donorID: 1, targetID: 2} {
			if seq, err := node.primary.CommittedOriginSequence(ctx, origin); err != nil || seq != want {
				t.Fatalf("selected Origin %x = %d/%v, want %d", origin, seq, err, want)
			}
		}
		if got, err := node.primary.Public().GetEdge(ctx, &pb.GetEdgeRequest{Tail: "keep", Head: "edge"}); err != nil || got.GetEdge().GetWeight() != 3.5 {
			t.Fatalf("retained Edge: %v/%v", got, err)
		}
		if _, err := node.primary.Public().GetVertex(ctx, &pb.GetVertexRequest{Key: "advance"}); err != nil {
			t.Fatalf("independent publication lost: %v", err)
		}
		var witness dataruntime.TarpBackupWitness
		if err := node.data.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
			got, err := rows.ReadEdgeCausalFloors(ctx, view.Rows(), key)
			if err != nil || got != (graphstore.EdgeCausalFloors{Barrier: stamp}) || view.Generation == old.Generation {
				return fmt.Errorf("wrong generation or selected floor: %d %+v/%v", view.Generation, got, err)
			}
			witness, err = node.data.TarpBackupWitness(view.Snapshot, view.Generation)
			return err
		}); err != nil || witness.LocalSeq != 3 {
			t.Fatalf("selected Relay tip = %d/%v, want 3", witness.LocalSeq, err)
		}
		return witness
	}
	selected := check(target)
	target.close()
	if got := check(openCountedPumpTestNode(t, targetPath, targetID, false, false, limits)); got != selected {
		t.Fatal("Full reopen changed the selected Relay witness")
	}
	t.Logf("preflight rejected before custody; hidden floor selected at %d after seed drift %d -> %d; donor/local Origin=1/2, Relay tip=%d, old pin and Full reopen exact",
		advanced+1, old.Revision, advanced, selected.LocalSeq)
}

func openReceiptSnapshotInstallerTestNode(t *testing.T, config *Config, storage CacheConfig, id hlc.NodeID, mode ReceiptMode) countedPumpTestNode {
	t.Helper()
	receipts, replication := config.Receipts, config.Replication
	receipts.Mode, replication.NodeID = mode, id
	runtime, cleanup, err := NewServingRuntime(
		receipts, storage, config.Search, config.MutationLog, replication, config.Backup, nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	closeRuntime := sync.OnceFunc(cleanup)
	t.Cleanup(closeRuntime)
	primary, replica := runtime.Executor().WithTombstoneTTL(time.Hour), runtime.Replication()
	certified, err := NewRuntimeCertified(runtime, primary, replica, NetConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if err := runtime.CertifyReceiptBackup(primary, replica); err != nil {
		t.Fatal(err)
	}
	if err := runtime.ActivatePublicReceipts(primary, replica); err != nil {
		t.Fatal(err)
	}
	return countedPumpTestNode{data: runtime, primary: primary, certified: certified, close: closeRuntime}
}

func TestSnapshotInstallerSelectionReceiptReceiveExitKeepsFullReopen(t *testing.T) {
	const childPath = "LANTERN_TEST_RECEIPT_RECEIVE_EXIT_PATH"
	const headerName, staged = "incoming-header", "accepted Receipt header before process exit"
	ctx := t.Context()
	targetID, donorID := hlc.NodeID{0x61}, hlc.NodeID{0x62}
	open := func(path string, id hlc.NodeID, mode ReceiptMode) (countedPumpTestNode, *Config) {
		t.Helper()
		config, err := NewConfig([]string{
			"LANTERN_DATA_DIR=" + path,
			fmt.Sprintf("LANTERN_NODE_ID=%x", id[:]),
			"LANTERN_RECEIPT_MODE=" + string(mode),
			"LANTERN_RECEIPT_EPOCH=42000000000000000000000000000000",
			"LANTERN_RECEIPT_RETENTION=1h",
			"LANTERN_RECEIPT_MAX_ENTRIES=16",
			"LANTERN_RECEIPT_MAX_BYTES=1048576",
		})
		if err != nil {
			t.Fatal(err)
		}
		config.Search.Enabled = false
		node := openReceiptSnapshotInstallerTestNode(t, config, NewCacheConfig(config), id, mode)
		if config.Cache.StorageVolumeBudgetBytes != 0 || node.data.GraphStore().VolumeBudget() != nil ||
			node.data.DataNamespaceFormat() != keyspace.Version {
			t.Fatal("fixture is not the normal namespaced runtime with shared volume admission disabled")
		}
		return node, config
	}
	install := func(node countedPumpTestNode, config *Config) *SnapshotInstallerSelection {
		t.Helper()
		selection, err := NewSnapshotInstallerSelection(config.Receipts, config.GraphSnapshotSpool, config.PeerPlane,
			NewCacheConfig(config), config.Search, node.data, node.primary, nil, node.certified)
		if err != nil {
			t.Fatal(err)
		}
		return selection
	}
	if path := os.Getenv(childPath); path != "" {
		raw, err := os.ReadFile(filepath.Join(filepath.Dir(path), headerName))
		if err != nil {
			t.Fatal(err)
		}
		header := new(pb.SnapshotResponse)
		if err := proto.Unmarshal(raw, header); err != nil || header.GetHeader() == nil {
			t.Fatalf("invalid fixture header: %v", err)
		}
		node, config := open(path, targetID, ReceiptModeRestart)
		input := &providerReceiptSnapshotStream{frames: []*pb.SnapshotResponse{header}, beforeReceive: func(index int) {
			if index == 1 {
				fmt.Println(staged)
				os.Exit(0) // Drop the descriptor without invoking the installer or runtime cleanup.
			}
		}}
		_, err = install(node, config).selected().Install(ctx, input)
		t.Fatalf("receiver did not reach the post-header checkpoint: %v", err)
	}

	root := t.TempDir()
	path := filepath.Join(root, "graph")
	witness := func(node countedPumpTestNode) dataruntime.TarpBackupWitness {
		t.Helper()
		var got dataruntime.TarpBackupWitness
		if err := node.data.GraphStore().WithReadView(func(v *graphstore.ReadView) (err error) {
			got, err = node.data.TarpBackupWitness(v.Snapshot, v.Generation)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return got
	}
	// A pristine receiver may rebase its startup clock without invalidating
	// a retry of the exact donor cut captured before the subprocess ran.
	target, _ := open(path, targetID, ReceiptModeFresh)
	prior := witness(target)
	target.close()
	donor, _ := open(filepath.Join(root, "donor"), donorID, ReceiptModeFresh)
	vertex := &pb.Vertex{
		Key: "visible", Value: &pb.Vertex_String_{String_: "selected"}, Expiration: timestamppb.New(time.Now().Add(time.Hour)),
	}
	out, err := donor.primary.Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: vertex})
	if err != nil || out.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
		t.Fatalf("donor Put = %v/%v", out, err)
	}
	stream := new(providerReceiptSnapshotStream)
	if err := donor.data.Replication().Snapshot(ctx, &pb.SnapshotRequest{
		NamespaceFormat: keyspace.Version, RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT,
		ReceiptOriginSection: true,
	}, stream); err != nil {
		t.Fatal(err)
	}
	if len(stream.frames) == 0 || stream.frames[0].GetHeader() == nil ||
		stream.frames[0].GetHeader().GetReceiptMetadata().GetOriginSection().GetCount() != 1 {
		t.Fatal("donor did not produce the counted Receipt header")
	}
	raw, err := proto.Marshal(stream.frames[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, headerName), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestSnapshotInstallerSelectionReceiptReceiveExitKeepsFullReopen$")
	cmd.Env = append(os.Environ(), childPath+"="+path)
	if out, err := cmd.CombinedOutput(); err != nil || !bytes.Contains(out, []byte(staged)) {
		t.Fatalf("helper did not exit after staging the header: %v, %s", err, out)
	}

	reopened, config := open(path, targetID, ReceiptModeRestart)
	cut := witness(reopened)
	if cut.ReceiptHighWaterMillis < prior.ReceiptHighWaterMillis {
		t.Fatal("restart regressed the receipt clock")
	}
	prior.ReceiptHighWaterMillis = cut.ReceiptHighWaterMillis // Startup independently samples the clock.
	if cut != prior {
		t.Fatalf("interrupted receive changed the recovered cut: %+v -> %+v", prior, cut)
	}
	request := &pb.GetVertexRequest{Key: vertex.GetKey()}
	if got, err := reopened.primary.Public().GetVertex(ctx, request); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("interrupted receive exposed donor Vertex: %v/%v", got, err)
	}
	selection := install(reopened, config)
	if result, err := selection.selected().Install(ctx, stream); err != nil || result.Graph.Vertices != 1 ||
		!proto.Equal(result.Header, stream.frames[0].GetHeader()) {
		t.Fatalf("retry of the same Snapshot = %+v/%v", result, err)
	}
	if selected := witness(reopened); selected.Generation != cut.Generation+1 || selected.LocalSeq != cut.LocalSeq+1 {
		t.Fatalf("retry did not select exactly once: %+v -> %+v", cut, selected)
	}
	if got, err := reopened.primary.Public().GetVertex(ctx, request); err != nil || !proto.Equal(got.GetVertex(), vertex) {
		t.Fatalf("retried Vertex = %v/%v, want %v", got, err, vertex)
	}
	t.Logf("Full preserved prior generation %d and Relay tip %d; exact retry selected one Vertex with its absolute TTL", cut.Generation, cut.LocalSeq)
}

func TestSnapshotInstallerSelectionUsesReceiptRuntimeScratchVolume(t *testing.T) {
	ctx := t.Context()
	const capacity = receiptSnapshotInstallerMaxCanonicalSpoolBytes + 32<<20
	directory := t.TempDir()
	config, err := NewConfig([]string{
		"LANTERN_STRICT_CONFIG=true",
		"LANTERN_DATA_DIR=" + directory,
		"LANTERN_NODE_ID=61000000000000000000000000000000",
		"LANTERN_RECEIPT_MODE=fresh",
		"LANTERN_RECEIPT_EPOCH=42000000000000000000000000000000",
		"LANTERN_RECEIPT_RETENTION=1h",
		"LANTERN_RECEIPT_MAX_ENTRIES=32",
		"LANTERN_RECEIPT_MAX_BYTES=1048576",
		"LANTERN_GRAPH_MIXED_ROW_RUN_SCRATCH_BYTES=16777216",
		fmt.Sprintf("LANTERN_STORAGE_VOLUME_BUDGET_BYTES=%d", capacity),
	})
	if err != nil {
		t.Fatal(err)
	}
	cache := NewCacheConfig(config)
	if cache.StorageVolumeBudgetBytes != capacity {
		t.Fatalf("loaded cap = %d, want %d", cache.StorageVolumeBudgetBytes, capacity)
	}
	open := func(dir string, id hlc.NodeID, mode ReceiptMode) countedPumpTestNode {
		t.Helper()
		storage := cache
		storage.DataDir = dir
		return openReceiptSnapshotInstallerTestNode(t, config, storage, id, mode)
	}
	target := open(directory, config.Replication.NodeID, ReceiptModeFresh)
	db := target.data.GraphStore()
	owner := db.VolumeBudget()
	if owner == nil || owner.Observe().AccountedBytes != 0 {
		t.Fatal("runtime did not bind a storage volume owner")
	}
	selection, err := NewSnapshotInstallerSelection(config.Receipts, config.GraphSnapshotSpool, config.PeerPlane,
		cache, config.Search, target.data, target.primary, nil, target.certified)
	if err != nil {
		t.Fatal(err)
	}
	other, err := os.Open(directory)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Close() }()
	lease, err := owner.Reserve(ctx, other, 64<<20, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release()
	stream := &providerReceiptSnapshotStream{}
	if _, err := selection.selected().Install(ctx, stream); !errors.Is(err, scratch.ErrVolumeBudget) || stream.index != 0 {
		t.Fatalf("runtime selected Snapshot did not defer before receive: %v, read %d frames", err, stream.index)
	}
	lease.Release()
	if _, err := selection.selected().Install(ctx, stream); err == nil || errors.Is(err, scratch.ErrVolumeBudget) {
		t.Fatalf("selected Snapshot could not acquire the released reservation: %v", err)
	}

	charge := func(files uint64) uint64 {
		t.Helper()
		probe := scratch.NewVolumeBudget(capacity)
		lease, err := probe.Reserve(ctx, other, receiptSnapshotInstallerMaxCanonicalSpoolBytes, files)
		if err != nil {
			t.Fatal(err)
		}
		defer lease.Release()
		return probe.Observe().AccountedBytes
	}
	one, two := charge(1), charge(2)
	block := func() *scratch.VolumeLease {
		t.Helper()
		lease, err := owner.Reserve(ctx, other, capacity-two, 1)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(lease.Release)
		if left := capacity - owner.Observe().AccountedBytes; left < one || left >= two {
			t.Fatalf("invalid headroom %d: one file costs %d, two cost %d", left, one, two)
		}
		return lease
	}
	names := func() []string {
		t.Helper()
		entries, err := os.ReadDir(directory)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, entry := range entries {
			if name := entry.Name(); strings.HasPrefix(name, ".lantern-receipt-snapshot-") ||
				strings.HasPrefix(name, "lantern-snapshot-origins-") {
				got = append(got, name)
			}
		}
		return got
	}
	assertReleased := func() {
		t.Helper()
		if sample, remaining := owner.Observe(), names(); sample.AccountedBytes != 0 || len(remaining) != 0 {
			t.Fatalf("receiver retained scratch after return: %+v, names=%v", sample, remaining)
		}
	}

	donorID := hlc.NodeID{0x62}
	donor := open(t.TempDir(), donorID, ReceiptModeFresh)
	put := func(value string, receipt *pb.MutationReceiptContext) {
		t.Helper()
		resp, err := donor.primary.Public().PutVertex(ctx, &pb.PutVertexRequest{
			Vertex: &pb.Vertex{Key: "vertex", Value: &pb.Vertex_String_{String_: value}}, ReceiptContext: receipt,
		})
		if err != nil || resp.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
			t.Fatalf("donor Put: %v/%v", resp, err)
		}
	}
	snapshot := func() *providerReceiptSnapshotStream {
		t.Helper()
		s := new(providerReceiptSnapshotStream)
		if err := donor.data.Replication().Snapshot(ctx, &pb.SnapshotRequest{
			NamespaceFormat: keyspace.Version, RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT,
			ReceiptOriginSection: true,
		}, s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	put("prior", nil)
	priorStream := snapshot()
	priorStream.beforeReceive = func(received int) {
		if received == 2 {
			if live, visible := owner.Observe().AccountedBytes, names(); live != two || len(visible) != 0 {
				t.Fatalf("prior Origin section charges %d, want %d; names=%v", live, two, visible)
			}
		}
	}
	result, err := selection.selected().Install(ctx, priorStream)
	if err != nil || result.Graph.Vertices != 1 || result.Header.GetCutoffLocalSeq() != 1 {
		t.Fatalf("prior counted selection = %+v/%v", result, err)
	}
	assertReleased()
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Close() }()
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	priorVertex, found, err := rows.GetVertex(old.Snapshot, old.Generation, keyspace.DataPrefix+"vertex")
	if err != nil || !found || priorVertex.Value.GetString_() != "prior" {
		t.Fatalf("prior pin = %+v/%t/%v, want prior Vertex", priorVertex, found, err)
	}
	witness := func(view *graphstore.ReadView) dataruntime.TarpBackupWitness {
		t.Helper()
		got, err := target.data.TarpBackupWitness(view.Snapshot, view.Generation)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	prior := witness(old)
	assertPriorCut := func(phase string, view *graphstore.ReadView) {
		t.Helper()
		if got := witness(view); got != prior || view.Lineage() != old.Lineage() {
			t.Fatalf("%s changed the selected cut: lineage %d → %d, witness %+v → %+v",
				phase, old.Lineage(), view.Lineage(), prior, got)
		}
		v, found, err := rows.GetVertex(view.Snapshot, view.Generation, keyspace.DataPrefix+"vertex")
		if err != nil || !found || v.HLC != priorVertex.HLC || !v.Expiration.Equal(priorVertex.Expiration) ||
			!graphstorage.EqualVertexBytes(v.Value, priorVertex.Value) {
			t.Fatalf("%s changed the prior Vertex: %+v/%t/%v, want %+v", phase, v, found, err, priorVertex)
		}
	}
	peerStatusReq := &pb.PeerStatusRequest{NamespaceFormat: keyspace.Version}
	assertNotSelected := func(phase string) {
		t.Helper()
		// Search can publish its own base on the same generation and advance
		// the application revision without selecting a Receipt Snapshot.
		if err := db.WithReadView(func(view *graphstore.ReadView) error {
			assertPriorCut(phase, view)
			t.Logf("%s left generation/lineage %d/%d at revision %d (prior revision %d)",
				phase, view.Generation, view.Lineage(), view.Revision, old.Revision)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		status, err := target.data.Replication().PeerStatus(ctx, peerStatusReq)
		got := status.GetOrigins()
		if err != nil || len(got) != 1 || !bytes.Equal(got[0].GetOrigin(), donorID[:]) || got[0].GetLastSeq() != 1 {
			t.Fatalf("%s changed the selected Origin: %v/%v", phase, got, err)
		}
	}
	capability, err := donor.primary.Public().GetReceiptCapability(ctx, &pb.GetReceiptCapabilityRequest{})
	if err != nil || !capability.GetEnabled() {
		t.Fatalf("donor Receipt capability = %v/%v", capability, err)
	}
	id, err := mutationreceipt.NewID(config.Receipts.Epoch, time.UnixMilli(int64(capability.GetServerNowUnixMs())), [24]byte{1})
	if err != nil {
		t.Fatal(err)
	}
	group := [16]byte{1}
	put("selected", &pb.MutationReceiptContext{
		Endpoint: capability.GetEndpoint(), OperationIds: [][]byte{id.Bytes()}, LogicalCallId: group[:],
	})
	counted := snapshot().frames
	if len(counted) < 3 || counted[0].GetHeader().GetReceiptMetadata().GetOriginSection().GetCount() != 1 ||
		counted[1].GetOriginChunk() == nil {
		t.Fatal("donor did not produce a counted native Origin section")
	}
	cancelCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	canceled := &providerReceiptSnapshotStream{frames: counted, beforeReceive: func(received int) {
		if received == 2 {
			live, visible := owner.Observe().AccountedBytes, names()
			t.Logf("after Origin DATA: accounted=%d (one=%d, two=%d), names=%v", live, one, two, visible)
			if live != two || len(visible) != 0 {
				t.Errorf("counted Origin DATA had credit=%d, want %d; names=%v", live, two, visible)
			}
			cancel()
		}
	}}
	if _, err := selection.selected().Install(cancelCtx, canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("counted collection did not return cancellation: %v", err)
	}
	assertReleased()
	assertNotSelected("canceled collection")

	countedBlocker := block()
	before := owner.Observe()
	t.Logf("cap=%d, competing charge=%d, headroom=%d, one=%d, two=%d", capacity, before.AccountedBytes, capacity-before.AccountedBytes, one, two)
	tight := &providerReceiptSnapshotStream{frames: counted, beforeReceive: func(received int) {
		if received == 1 {
			// A missed header refusal should reach actual selection, not a
			// subsequent volume refusal from the independent Origin image.
			t.Logf("unexpected advance to Origin DATA: credit=%d, names=%v", owner.Observe().AccountedBytes-before.AccountedBytes, names())
			countedBlocker.Release()
		}
	}}
	result, err = selection.selected().Install(ctx, tight)
	after := owner.Observe()
	if !errors.Is(err, scratch.ErrVolumeBudget) || tight.index != 1 ||
		after.AccountedBytes != before.AccountedBytes || after.Refusals != before.Refusals+1 {
		t.Fatalf("counted refusal = %+v/%v after %d receives; volume %+v → %+v",
			result, err, tight.index, before, after)
	}
	t.Logf("refused after header; only competing charge remains: %+v", after)
	countedBlocker.Release()
	assertReleased()
	assertNotSelected("header quota refusal")
	result, err = selection.selected().Install(ctx, &providerReceiptSnapshotStream{frames: counted})
	if err != nil || result.Graph.Vertices != 1 || !proto.Equal(result.Header, counted[0].GetHeader()) {
		t.Fatalf("exact counted retry = %+v/%v", result, err)
	}
	assertReleased()
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		got := witness(view)
		if got.Generation <= prior.Generation || view.Lineage() == old.Lineage() || got.LocalSeq != prior.LocalSeq+1 ||
			got.Digest == prior.Digest || got.ReceiptGeneration == prior.ReceiptGeneration ||
			got.ReceiptEpoch != prior.ReceiptEpoch || got.ReceiptCount != 1 ||
			got.ReceiptHighWaterMillis != int64(result.Header.GetReceiptMetadata().GetClockHighWaterUnixMs()) {
			return fmt.Errorf("counted retry did not select once: lineage %d → %d, witness %+v → %+v",
				old.Lineage(), view.Lineage(), prior, got)
		}
		t.Logf("counted retry selected generation/lineage %d/%d at revision %d, Relay tip %d → %d",
			view.Generation, view.Lineage(), view.Revision, prior.LocalSeq, got.LocalSeq)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	assertPriorCut("old pin after retry", old)
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	statusReq := &pb.GetReceiptStatusRequest{OperationId: id.Bytes()}
	wantReceipt, err := donor.primary.Public().GetReceiptStatus(ctx, statusReq)
	if err != nil || wantReceipt.GetStatus().GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED {
		t.Fatalf("source Receipt = %v/%v", wantReceipt, err)
	}
	donorStatus, err := donor.data.Replication().PeerStatus(ctx, peerStatusReq)
	if err != nil || len(donorStatus.GetOrigins()) != 1 {
		t.Fatalf("source Origin frontier = %v/%v", donorStatus, err)
	}
	vertexReq := &pb.GetVertexRequest{Key: "vertex"}
	wantVertex, err := donor.primary.Public().GetVertex(ctx, vertexReq)
	if err != nil {
		t.Fatal(err)
	}
	check := func(node countedPumpTestNode) {
		t.Helper()
		v, err := node.primary.Public().GetVertex(ctx, vertexReq)
		if err != nil || !proto.Equal(v.GetVertex(), wantVertex.GetVertex()) {
			t.Fatalf("selected Vertex = %v/%v, want %v", v, err, wantVertex)
		}
		receipt, err := node.primary.Public().GetReceiptStatus(ctx, statusReq)
		if err != nil || !proto.Equal(receipt.GetStatus(), wantReceipt.GetStatus()) {
			t.Fatalf("selected Receipt = %v/%v, want %v", receipt, err, wantReceipt)
		}
		peerStatus, err := node.data.Replication().PeerStatus(ctx, peerStatusReq)
		if err != nil || len(peerStatus.GetOrigins()) != 1 || !proto.Equal(peerStatus.GetOrigins()[0], donorStatus.GetOrigins()[0]) {
			t.Fatalf("selected Origin = %v/%v, want %v", peerStatus, err, donorStatus.GetOrigins())
		}
	}
	check(target)
	target.close()
	check(open(directory, config.Replication.NodeID, ReceiptModeRestart))
	t.Log("same counted cut verified by the old pin, reopened Vertex/Receipt/Origin and released scratch")
}

// A synthetic retired-Receipt catalog is injected into an actual native
// donor cut. These fixtures materialize its checked Origin section only
// while the test rewrites the detached ledger; installers see counted frames.
func detachCountedReceiptFixture(t *testing.T, frames []*pb.SnapshotResponse) []*pb.SnapshotResponse {
	t.Helper()
	headerFrame := proto.Clone(frames[0]).(*pb.SnapshotResponse)
	header := headerFrame.GetHeader()
	section := header.GetReceiptMetadata().GetOriginSection()
	retirement := header.GetRetiredD4Section()
	if section == nil || retirement == nil || retirement.GetCount() != 0 {
		t.Fatal("retired Receipt fixture requires a counted Origin and an empty D4 section")
	}
	stamp := header.GetCutoffHlc()
	cutoff := hlc.Timestamp{WallNs: stamp.GetWallNs(), Logical: stamp.GetLogical(), NodeID: hlc.NodeID(stamp.GetNodeId())}
	spool, err := snapshotorigin.NewEphemeralReceiptSpool(t.Context(), func() (*os.File, error) {
		return os.CreateTemp(t.TempDir(), "receipt-fixture-origins-")
	}, section.GetCount(), section.GetSha256(), cutoff, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer spool.Close()
	localFrames := []*pb.SnapshotResponse{headerFrame}
	for _, frame := range frames[1:] {
		if chunk := frame.GetOriginChunk(); chunk != nil {
			if err := spool.Append(t.Context(), chunk.GetStart(), chunk.GetRows()); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if frame.GetRetiredD4Chunk() != nil {
			t.Fatal("unexpected D4 rows in synthetic retired Receipt fixture")
		}
		localFrames = append(localFrames, frame)
	}
	if err := spool.Seal(t.Context()); err != nil {
		t.Fatal(err)
	}
	header.CutoffSeqPerOrigin = make(map[string]uint64)
	metadata := header.GetReceiptMetadata()
	for row, err := range spool.Rows(t.Context()) {
		if err != nil {
			t.Fatal(err)
		}
		header.CutoffSeqPerOrigin[fmt.Sprintf("%x", row.Origin[:])] = row.LastSeq
		metadata.OriginCutoffs = append(metadata.OriginCutoffs, &pb.OriginState{Origin: row.Origin[:], LastSeq: row.LastSeq,
			LastHlc: prototime.EncodeHLC(row.LastHLC)})
	}
	header.RetiredD4Section, metadata.OriginSection = nil, nil
	return localFrames
}

func countDetachedReceiptFixture(frames []*pb.SnapshotResponse, origins []dataruntime.OriginState) []*pb.SnapshotResponse {
	header := frames[0].GetHeader()
	metadata := header.GetReceiptMetadata()
	var rows []byte
	for _, row := range origins {
		rows = snapshotorigin.AppendRow(rows, snapshotorigin.Row(row))
	}
	digest, empty := sha256.Sum256(rows), sha256.Sum256(nil)
	metadata.OriginCutoffs, header.CutoffSeqPerOrigin = nil, nil
	metadata.OriginSection = &pb.SnapshotOriginSection{Count: uint64(len(origins)), Sha256: digest[:]}
	header.RetiredD4Section = &pb.SnapshotRetiredD4Section{Sha256: empty[:]}
	if len(rows) == 0 {
		return frames
	}
	chunk := &pb.SnapshotResponse{Entry: &pb.SnapshotResponse_OriginChunk{OriginChunk: &pb.SnapshotOriginChunk{Rows: rows}}}
	return append([]*pb.SnapshotResponse{frames[0], chunk}, frames[1:]...)
}

func TestSnapshotInstallerSelectionChargesRetiredUnion(t *testing.T) {
	ctx := t.Context()
	const canonical = receiptSnapshotInstallerMaxCanonicalSpoolBytes
	const margin = 16 << 20
	const capacity = canonical + margin
	dir := t.TempDir()
	config, err := NewConfig([]string{
		"LANTERN_DATA_DIR=" + dir,
		"LANTERN_NODE_ID=61000000000000000000000000000000",
		"LANTERN_RECEIPT_MODE=fresh",
		"LANTERN_RECEIPT_EPOCH=42000000000000000000000000000000",
		"LANTERN_RECEIPT_RETENTION=1h",
		"LANTERN_RECEIPT_MAX_ENTRIES=16",
		"LANTERN_RECEIPT_MAX_BYTES=8388608",
		fmt.Sprintf("LANTERN_STORAGE_VOLUME_BUDGET_BYTES=%d", capacity),
	})
	if err != nil {
		t.Fatal(err)
	}
	config.Search.Enabled = false
	cache := NewCacheConfig(config)
	target := openReceiptSnapshotInstallerTestNode(t, config, cache, config.Replication.NodeID, ReceiptModeFresh)
	donorCache := cache
	donorCache.DataDir = t.TempDir()
	donor := openReceiptSnapshotInstallerTestNode(t, config, donorCache, hlc.NodeID{0x62}, ReceiptModeFresh)
	retiredConfig := *config
	retiredConfig.Receipts.Epoch = mutationreceipt.Epoch{0x11}
	donorCache.DataDir = t.TempDir()
	original := openReceiptSnapshotInstallerTestNode(t, &retiredConfig, donorCache, hlc.NodeID{0x63}, ReceiptModeFresh)
	policy := config.Receipts.receiptConfig(time.Time{})
	retiredPolicy := retiredConfig.Receipts.receiptConfig(time.Time{})

	receiptContext := func(node countedPumpTestNode, epoch mutationreceipt.Epoch, group byte, count int) *pb.MutationReceiptContext {
		t.Helper()
		capability, err := node.primary.Public().GetReceiptCapability(ctx, &pb.GetReceiptCapabilityRequest{})
		if err != nil || !capability.GetEnabled() {
			t.Fatalf("Receipt capability = %v/%v", capability, err)
		}
		groupID := mutationreceipt.GroupID{group}
		request := &pb.MutationReceiptContext{Endpoint: capability.GetEndpoint(), LogicalCallId: groupID[:]}
		for i := range count {
			id, err := mutationreceipt.NewID(epoch, time.UnixMilli(int64(capability.GetServerNowUnixMs())), [24]byte{group, byte(i + 1)})
			if err != nil {
				t.Fatal(err)
			}
			request.OperationIds = append(request.OperationIds, id.Bytes())
		}
		return request
	}
	capture := func(node countedPumpTestNode, p mutationreceipt.Config) dataruntime.ReceiptWholeStateCapture {
		t.Helper()
		stream := new(providerReceiptSnapshotStream)
		if err := node.data.Replication().Snapshot(ctx, &pb.SnapshotRequest{
			NamespaceFormat: keyspace.Version, RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT,
			ReceiptOriginSection: true,
		}, stream); err != nil {
			t.Fatal(err)
		}
		frames := detachCountedReceiptFixture(t, stream.frames)
		cut, err := dataruntime.DecodeReceiptSnapshotFrames(frames, p, mutationreceipt.RetiredCatalogConfig{
			ActiveEpoch: p.Epoch, MaxEntries: p.MaxEntries, MaxBytes: p.MaxBytes,
		})
		if err != nil {
			t.Fatal(err)
		}
		return cut
	}
	keys := []string{"shared", strings.Repeat("w", 4<<20), "target-only"}
	deleted, err := original.primary.Public().DeleteVertices(ctx, &pb.DeleteVerticesRequest{
		Keys: keys, ReceiptContext: receiptContext(original, retiredPolicy.Epoch, 0x22, len(keys)),
	})
	if err != nil || !reflect.DeepEqual(deleted.GetExisted(), []bool{false, false, false}) {
		t.Fatalf("original plural Delete = %v/%v", deleted, err)
	}
	retired := capture(original, retiredPolicy).Receipts
	if len(retired.Receipts) != 3 || retired.Receipts[1].Resource.Key != keys[1] {
		t.Fatal("wide retired Original missing from the donor cut")
	}
	withRetired := func(cut dataruntime.ReceiptWholeStateCapture, rows []mutationreceipt.Receipt) dataruntime.ReceiptWholeStateCapture {
		member := mutationreceipt.RetiredEpochSnapshot{
			Policy: mutationreceipt.RetiredEpochPolicy{
				Epoch: retiredPolicy.Epoch, Retention: retiredPolicy.Retention,
				MaxEntries: retiredPolicy.MaxEntries, MaxBytes: retiredPolicy.MaxBytes,
			},
			State: retired,
		}
		member.State.ClockHighWaterMillis = cut.Receipts.ClockHighWaterMillis
		member.State.Receipts = rows
		cut.Retired = mutationreceipt.RetiredCatalogSnapshot{
			Version: 1, ClockHighWaterMillis: cut.Receipts.ClockHighWaterMillis, Epochs: []mutationreceipt.RetiredEpochSnapshot{member},
		}
		return cut
	}
	snapshot := func(cut dataruntime.ReceiptWholeStateCapture) []*pb.SnapshotResponse {
		t.Helper()
		frames, err := dataruntime.PrepareReceiptSnapshotFrames(cut, policy)
		if err != nil {
			t.Fatal(err)
		}
		return countDetachedReceiptFixture(frames, cut.Origins)
	}
	put := func(value string, group byte) {
		t.Helper()
		response, err := donor.primary.Public().PutVertex(ctx, &pb.PutVertexRequest{
			Vertex:         &pb.Vertex{Key: "visible", Value: &pb.Vertex_String_{String_: value}},
			ReceiptContext: receiptContext(donor, policy.Epoch, group, 1),
		})
		if err != nil || response.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
			t.Fatalf("donor Put = %v/%v", response, err)
		}
	}
	put("prior", 1)
	seed := snapshot(withRetired(capture(donor, policy), []mutationreceipt.Receipt{retired.Receipts[0], retired.Receipts[2]}))
	put("selected", 2)
	wideEdge := &pb.EdgeKey{Tail: strings.Repeat("t", 2<<20), Head: strings.Repeat("h", 1<<20)}
	wideCall := receiptContext(donor, policy.Epoch, 3, 1)
	edgeDelete, err := donor.primary.Public().DeleteEdges(ctx, &pb.DeleteEdgesRequest{
		Edges: []*pb.EdgeKey{wideEdge}, ReceiptContext: wideCall,
	})
	if err != nil || !reflect.DeepEqual(edgeDelete.GetExisted(), []bool{false}) {
		t.Fatalf("source wide Edge Delete = %v/%v", edgeDelete, err)
	}
	donorCut := capture(donor, policy)
	var activeWide mutationreceipt.Receipt
	for _, row := range donorCut.Receipts.Receipts {
		if bytes.Equal(row.ID[:], wideCall.OperationIds[0]) {
			activeWide = row
		}
	}
	if activeWide.Resource.Key != wideEdge.GetTail() || activeWide.Resource.Head != wideEdge.GetHead() ||
		activeWide.Kind != mutationreceipt.DeleteEdge || !bytes.Equal(activeWide.Result, []byte{0}) {
		t.Fatal("active cut lost the wide Edge Delete Original")
	}
	t.Logf("committed Original key/head/result widths: active %d/%d/%d B, retired %d/%d/%d B",
		len(activeWide.Resource.Key), len(activeWide.Resource.Head), len(activeWide.Result),
		len(retired.Receipts[1].Resource.Key), len(retired.Receipts[1].Resource.Head), len(retired.Receipts[1].Result))
	incoming := snapshot(withRetired(donorCut, retired.Receipts[:2]))
	want := withRetired(donorCut, retired.Receipts)
	archiveDigest, _, err := (backup.ReceiptBaselineCodec{}).DigestCombinedReceiptBaseline(ctx, want)
	if err != nil {
		t.Fatal(err)
	}
	// The native protocol binds even its empty D4 section after hashing
	// the normalized combined archive.
	digestInput := append([]byte("lantern/receipt-baseline/d4/v1\x00"), archiveDigest[:]...)
	digestInput = binary.BigEndian.AppendUint64(digestInput, 0)
	emptyD4 := sha256.Sum256(nil)
	wantDigest := sha256.Sum256(append(digestInput, emptyD4[:]...))
	selection, err := NewSnapshotInstallerSelection(config.Receipts, config.GraphSnapshotSpool, config.PeerPlane,
		cache, config.Search, target.data, target.primary, nil, target.certified)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := selection.selected().Install(ctx, &providerReceiptSnapshotStream{frames: seed}); err != nil {
		t.Fatalf("select prior cut: %v", err)
	}
	db := target.data.GraphStore()
	budget := db.VolumeBudget()
	pin, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pin.Close() }()
	readWitness := func(node countedPumpTestNode, view *graphstore.ReadView) dataruntime.TarpBackupWitness {
		t.Helper()
		w, err := node.data.TarpBackupWitness(view.Snapshot, view.Generation)
		if err != nil {
			t.Fatal(err)
		}
		return w
	}
	current := func(node countedPumpTestNode) dataruntime.TarpBackupWitness {
		t.Helper()
		view, err := node.data.GraphStore().Read()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = view.Close() }()
		return readWitness(node, view)
	}
	old := readWitness(target, pin)
	anchor, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = anchor.Close() }()
	lease, err := budget.Reserve(ctx, anchor, canonical, 2)
	if err != nil {
		t.Fatal(err)
	}
	receive := budget.Observe().AccountedBytes
	lease.Release()
	blocker, err := budget.Reserve(ctx, anchor, margin-(1<<20), 1)
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Release()
	before := budget.Observe()
	if available := capacity - before.AccountedBytes; available < receive || available-receive >= 4<<20 {
		t.Fatalf("budget fixture does not fit receive alone: receive=%d available=%d", receive, available)
	}
	tight := &providerReceiptSnapshotStream{frames: incoming, beforeReceive: func(n int) {
		if n == len(incoming) && budget.Observe().AccountedBytes != before.AccountedBytes+receive {
			t.Fatalf("canonical receive lease not held at EOF: %+v", budget.Observe())
		}
	}}
	result, err := selection.selected().Install(ctx, tight)
	after := budget.Observe()
	if !errors.Is(err, scratch.ErrVolumeBudget) || result.Header != nil || tight.index != len(incoming)+1 ||
		current(target) != old || after.AccountedBytes != before.AccountedBytes || after.Refusals != before.Refusals+1 {
		t.Fatalf("retired union refusal after %d receives: %+v/%v, volume %+v -> %+v", tight.index, result, err, before, after)
	}
	blocker.Release()
	if result, err := selection.selected().Install(ctx, &providerReceiptSnapshotStream{frames: incoming}); err != nil ||
		result.Graph.Vertices != 1 || budget.Observe().AccountedBytes != 0 {
		t.Fatalf("retired union retry = %+v/%v; volume %+v", result, err, budget.Observe())
	}
	next := current(target)
	if next.Generation != old.Generation+1 || next.LocalSeq != old.LocalSeq+1 ||
		next.ReceiptBaselineDigest != wantDigest || readWitness(target, pin) != old {
		t.Fatalf("retry selected a different combined cut: prior=%+v next=%+v want digest=%x", old, next, wantDigest)
	}
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	if row, ok, err := rows.GetVertex(pin.Snapshot, pin.Generation, keyspace.DataPrefix+"visible"); err != nil ||
		!ok || row.Value.GetString_() != "prior" {
		t.Fatalf("independent old Graph pin = %v/%t/%v", row, ok, err)
	}
	if err := pin.Close(); err != nil {
		t.Fatal(err)
	}
	target.close()
	reopened := openReceiptSnapshotInstallerTestNode(t, config, cache, config.Replication.NodeID, ReceiptModeRestart)
	recovered := current(reopened)
	if recovered.ReceiptHighWaterMillis < next.ReceiptHighWaterMillis {
		t.Fatalf("startup clock regressed: %d -> %d", next.ReceiptHighWaterMillis, recovered.ReceiptHighWaterMillis)
	}
	// Startup persists its new clock sample; the selected witness is otherwise exact.
	next.ReceiptHighWaterMillis = recovered.ReceiptHighWaterMillis
	if recovered != next {
		t.Fatalf("Full reopen changed the committed witness: selected=%+v reopened=%+v", next, recovered)
	}
	got := capture(reopened, policy)
	v, err := reopened.primary.Public().GetVertex(ctx, &pb.GetVertexRequest{Key: "visible"})
	// Export can advance the live clock without changing any Original.
	want.Retired.Epochs[0].State.ClockHighWaterMillis = got.Receipts.ClockHighWaterMillis
	if err != nil || v.GetVertex().GetString_() != "selected" ||
		!reflect.DeepEqual(got.Receipts.Receipts, want.Receipts.Receipts) ||
		!reflect.DeepEqual(got.Retired.Epochs, want.Retired.Epochs) || !reflect.DeepEqual(got.Origins, want.Origins) {
		t.Fatalf("Full reopen differs from the selected Graph/Receipt/Origin: Vertex=%v/%v", v, err)
	}
}

func TestSnapshotInstallerSelectionChargesSpilledReceiptRelationships(t *testing.T) {
	ctx := t.Context()
	const bulk = 4096 // Alongside the first Receipt this requires more than one relationship run.
	const margin = 16 << 20
	const proofHeadroom = 128 << 10
	const capacity = receiptSnapshotInstallerMaxCanonicalSpoolBytes + margin
	dir := t.TempDir()
	config, err := NewConfig([]string{
		"LANTERN_DATA_DIR=" + dir,
		"LANTERN_NODE_ID=61000000000000000000000000000000",
		"LANTERN_RECEIPT_MODE=fresh",
		"LANTERN_RECEIPT_EPOCH=42000000000000000000000000000000",
		"LANTERN_RECEIPT_RETENTION=1h",
		fmt.Sprintf("LANTERN_RECEIPT_MAX_ENTRIES=%d", bulk+1),
		"LANTERN_RECEIPT_MAX_BYTES=8388608",
		fmt.Sprintf("LANTERN_STORAGE_VOLUME_BUDGET_BYTES=%d", capacity),
	})
	if err != nil {
		t.Fatal(err)
	}
	cache := NewCacheConfig(config)
	target := openReceiptSnapshotInstallerTestNode(t, config, cache, config.Replication.NodeID, ReceiptModeFresh)
	donorCache := cache
	donorCache.DataDir = t.TempDir()
	donor := openReceiptSnapshotInstallerTestNode(t, config, donorCache, hlc.NodeID{0x62}, ReceiptModeFresh)
	db := target.data.GraphStore()
	owner := db.VolumeBudget()
	if owner == nil {
		t.Fatal("runtime did not bind the shared volume budget")
	}
	selection, err := NewSnapshotInstallerSelection(config.Receipts, config.GraphSnapshotSpool, config.PeerPlane,
		cache, config.Search, target.data, target.primary, nil, target.certified)
	if err != nil {
		t.Fatal(err)
	}
	public := donor.primary.Public()
	capability, err := public.GetReceiptCapability(ctx, &pb.GetReceiptCapabilityRequest{})
	if err != nil || !capability.GetEnabled() {
		t.Fatalf("donor Receipt capability = %v/%v", capability, err)
	}
	receiptContext := func(start, count int) *pb.MutationReceiptContext {
		t.Helper()
		group := [16]byte{byte(start)}
		req := &pb.MutationReceiptContext{
			Endpoint: capability.GetEndpoint(), LogicalCallId: group[:], OperationIds: make([][]byte, count),
		}
		for i := range count {
			var nonce [24]byte
			binary.BigEndian.PutUint64(nonce[:], uint64(start+i))
			id, err := mutationreceipt.NewID(config.Receipts.Epoch, time.UnixMilli(int64(capability.GetServerNowUnixMs())), nonce)
			if err != nil {
				t.Fatal(err)
			}
			req.OperationIds[i] = id.Bytes()
		}
		return req
	}
	snapshot := func(count int) []*pb.SnapshotResponse {
		t.Helper()
		stream := new(providerReceiptSnapshotStream)
		if err := donor.data.Replication().Snapshot(ctx, &pb.SnapshotRequest{
			NamespaceFormat: keyspace.Version, RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT,
			ReceiptOriginSection: true,
		}, stream); err != nil {
			t.Fatal(err)
		}
		if got := stream.frames[len(stream.frames)-1].GetFooter().GetActiveReceiptCount(); got != uint64(count) ||
			stream.frames[0].GetHeader().GetNamespaceFormat() != keyspace.Version {
			t.Fatalf("donor Snapshot has %d Receipts, want %d on a namespaced cut", got, count)
		}
		return stream.frames
	}
	prior := &pb.Vertex{Key: "prior", Value: &pb.Vertex_String_{String_: "resident"}}
	if got, err := public.PutVertex(ctx, &pb.PutVertexRequest{Vertex: prior, ReceiptContext: receiptContext(1, 1)}); err != nil ||
		got.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
		t.Fatalf("resident donor Put = %v/%v", got, err)
	}
	resident := snapshot(1)
	selected := &pb.Vertex{Key: "selected", Value: &pb.Vertex_String_{String_: "spilled"}}
	request := &pb.PutVerticesRequest{IfAbsent: true, ReceiptContext: receiptContext(2, bulk), Vertices: make([]*pb.Vertex, bulk)}
	for i := range request.Vertices {
		request.Vertices[i] = selected
	}
	got, err := public.PutVertices(ctx, request)
	if err != nil || len(got.GetOutcomes()) != bulk ||
		got.GetOutcomes()[0] != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE ||
		got.GetOutcomes()[bulk-1] != pb.PutOutcome_PUT_OUTCOME_CONDITION_NOT_MET {
		t.Fatalf("donor bulk Put produced %d outcomes, want %d with an applied first and refused condition last: %v", len(got.GetOutcomes()), bulk, err)
	}
	spilled := snapshot(bulk + 1)

	volume, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = volume.Close() }()
	spool, err := owner.Reserve(ctx, volume, receiptSnapshotInstallerMaxCanonicalSpoolBytes, 2)
	if err != nil {
		t.Fatal(err)
	}
	spoolCharge := owner.Observe().AccountedBytes
	spool.Release()
	blocker, err := owner.Reserve(ctx, volume, margin-proofHeadroom, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Release()
	held := owner.Observe()
	if available := capacity - held.AccountedBytes; available < spoolCharge || available-spoolCharge >= proofHeadroom {
		t.Fatalf("invalid quota fixture: available=%d spool=%d", available, spoolCharge)
	}
	assertSpoolAtEOF := func(frames []*pb.SnapshotResponse) *providerReceiptSnapshotStream {
		t.Helper()
		return &providerReceiptSnapshotStream{frames: frames, beforeReceive: func(n int) {
			if n == len(frames) && owner.Observe().AccountedBytes != held.AccountedBytes+spoolCharge {
				t.Fatalf("received %d frames without the accounted spool: %+v", n, owner.Observe())
			}
		}}
	}
	if result, err := selection.selected().Install(ctx, assertSpoolAtEOF(resident)); err != nil || result.Graph.Vertices != 1 ||
		owner.Observe() != held {
		t.Fatalf("resident proof at the same quota = %+v/%v, volume %+v → %+v", result, err, held, owner.Observe())
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Close() }()
	witness := func(node countedPumpTestNode, view *graphstore.ReadView) dataruntime.TarpBackupWitness {
		t.Helper()
		w, err := node.data.TarpBackupWitness(view.Snapshot, view.Generation)
		if err != nil {
			t.Fatal(err)
		}
		return w
	}
	currentWitness := func(node countedPumpTestNode) dataruntime.TarpBackupWitness {
		t.Helper()
		view, err := node.data.GraphStore().Read()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = view.Close() }()
		return witness(node, view)
	}
	before := witness(target, old)
	stream := assertSpoolAtEOF(spilled)
	result, err := selection.selected().Install(ctx, stream)
	after := owner.Observe()
	if !errors.Is(err, scratch.ErrVolumeBudget) || stream.index != len(spilled)+1 || currentWitness(target) != before ||
		after.AccountedBytes != held.AccountedBytes || after.Refusals != held.Refusals+1 {
		t.Fatalf("spill refusal after %d/%d receives = %+v/%v; revision %d → %d, volume %+v → %+v",
			stream.index, len(spilled)+1, result, err, old.Revision, db.CommittedRevision(), held, after)
	}
	t.Logf("quota %d: competing charge %d + receive %d, leaving %d for the proof; refused on generation %d: %+v",
		capacity, held.AccountedBytes, spoolCharge, capacity-held.AccountedBytes-spoolCharge, before.Generation, after)
	blocker.Release()
	if result, err := selection.selected().Install(ctx, &providerReceiptSnapshotStream{frames: spilled}); err != nil ||
		result.Graph.Vertices != 2 || !proto.Equal(result.Header, spilled[0].GetHeader()) ||
		db.CommittedRevision() <= old.Revision || owner.Observe().AccountedBytes != 0 {
		t.Fatalf("same Snapshot retry = %+v/%v, revision %d → %d, volume %+v",
			result, err, old.Revision, db.CommittedRevision(), owner.Observe())
	}
	selectedRevision := db.CommittedRevision()
	if w := witness(target, old); w != before {
		t.Fatalf("old pinned witness changed: %+v → %+v", before, w)
	}
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	if row, found, err := rows.GetVertex(old.Snapshot, old.Generation, keyspace.DataPrefix+prior.GetKey()); err != nil ||
		!found || row.Value.GetString_() != prior.GetString_() {
		t.Fatalf("old pin lost the prior Vertex: %+v/%t/%v", row, found, err)
	}
	if _, found, err := rows.GetVertex(old.Snapshot, old.Generation, keyspace.DataPrefix+selected.GetKey()); err != nil || found {
		t.Fatalf("old pin observed the new Vertex: found=%t, err=%v", found, err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	status := &pb.GetReceiptStatusRequest{OperationId: request.ReceiptContext.OperationIds[bulk-1]}
	wantReceipt, err := public.GetReceiptStatus(ctx, status)
	if err != nil || wantReceipt.GetStatus().GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED {
		t.Fatalf("donor original Receipt = %v/%v", wantReceipt, err)
	}
	peer := &pb.PeerStatusRequest{NamespaceFormat: keyspace.Version}
	wantPeer, err := donor.data.Replication().PeerStatus(ctx, peer)
	if err != nil || len(wantPeer.GetOrigins()) != 1 {
		t.Fatalf("donor Origin = %v/%v", wantPeer, err)
	}
	check := func(node countedPumpTestNode) dataruntime.TarpBackupWitness {
		t.Helper()
		for _, want := range []*pb.Vertex{prior, selected} {
			got, err := node.primary.Public().GetVertex(ctx, &pb.GetVertexRequest{Key: want.GetKey()})
			if err != nil || !proto.Equal(got.GetVertex(), want) {
				t.Fatalf("selected Vertex = %v/%v, want %v", got, err, want)
			}
		}
		receipt, err := node.primary.Public().GetReceiptStatus(ctx, status)
		if err != nil || !proto.Equal(receipt.GetStatus(), wantReceipt.GetStatus()) {
			t.Fatalf("selected Receipt = %v/%v, want %v", receipt, err, wantReceipt)
		}
		gotPeer, err := node.data.Replication().PeerStatus(ctx, peer)
		if err != nil || len(gotPeer.GetOrigins()) != 1 || !proto.Equal(gotPeer.GetOrigins()[0], wantPeer.GetOrigins()[0]) {
			t.Fatalf("selected Origin = %v/%v, want %v", gotPeer, err, wantPeer.GetOrigins())
		}
		return currentWitness(node)
	}
	chosen := check(target)
	source := currentWitness(donor)
	if chosen.Generation != before.Generation+1 || chosen.LocalSeq != before.LocalSeq+1 ||
		chosen.ReceiptCount != bulk+1 || chosen.ReceiptDigest != source.ReceiptDigest {
		t.Fatalf("selected cut = %+v, prior cut %+v, donor active Receipt digest %x", chosen, before, source.ReceiptDigest)
	}
	target.close()
	reopen := check(openReceiptSnapshotInstallerTestNode(t, config, cache, config.Replication.NodeID, ReceiptModeRestart))
	if reopen.LocalSeq != chosen.LocalSeq || reopen.Digest != chosen.Digest ||
		reopen.ReceiptCount != chosen.ReceiptCount || reopen.ReceiptDigest != chosen.ReceiptDigest {
		t.Fatalf("Full reopen changed Relay/Receipt witness: %+v → %+v", chosen, reopen)
	}
	t.Logf("selected once at %d, Relay %d → %d; %d Receipts and old pin/Full reopen exact",
		selectedRevision, before.LocalSeq, chosen.LocalSeq, chosen.ReceiptCount)
}

func TestSnapshotInstallerSelectionRejectsRuntimeModeMismatch(t *testing.T) {
	tests := []struct {
		name            string
		runtimeConfig   ReceiptConfig
		selectionConfig ReceiptConfig
	}{
		{
			name:            "unsupported selection mode",
			runtimeConfig:   ReceiptConfig{Mode: ReceiptModeGraphOnly},
			selectionConfig: ReceiptConfig{Mode: "unsupported"},
		},
		{
			name:            "durable selection with graph runtime",
			runtimeConfig:   ReceiptConfig{Mode: ReceiptModeGraphOnly},
			selectionConfig: validReceiptProviderConfig(ReceiptModeFresh),
		},
		{
			name:            "graph selection with durable runtime",
			runtimeConfig:   validReceiptProviderConfig(ReceiptModeFresh),
			selectionConfig: ReceiptConfig{Mode: ReceiptModeGraphOnly},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			runtime, primary, certified := certifiedSnapshotInstallerRuntime(t, tc.runtimeConfig)
			if selection, err := NewSnapshotInstallerSelection(
				tc.selectionConfig,
				GraphSnapshotSpoolConfig{},
				PeerPlaneConfig{},
				CacheConfig{CacheSettings: CacheSettings{DataDir: t.TempDir(), TTL: time.Hour}},
				SearchConfig{},
				runtime,
				primary,
				nil,
				certified,
			); selection != nil || err == nil {
				t.Fatalf("mismatched selection = %v, %v", selection, err)
			}
		})
	}
}

func TestSnapshotInstallerSelectionRejectsForeignCertifiedIdentity(t *testing.T) {
	config := ReceiptConfig{Mode: ReceiptModeGraphOnly}
	runtime, primary, certified := certifiedSnapshotInstallerRuntime(t, config)
	foreignRuntime, foreignPrimary, _ := certifiedSnapshotInstallerRuntime(t, config)
	if selection, err := NewSnapshotInstallerSelection(
		config,
		GraphSnapshotSpoolConfig{},
		PeerPlaneConfig{},
		CacheConfig{CacheSettings: CacheSettings{DataDir: t.TempDir(), TTL: time.Hour}},
		SearchConfig{},
		runtime,
		foreignPrimary,
		nil,
		certified,
	); selection != nil || err == nil {
		t.Fatalf("foreign primary selection = %v, %v", selection, err)
	}

	if selection, err := NewSnapshotInstallerSelection(
		config,
		GraphSnapshotSpoolConfig{},
		PeerPlaneConfig{},
		CacheConfig{CacheSettings: CacheSettings{DataDir: t.TempDir(), TTL: time.Hour}},
		SearchConfig{},
		foreignRuntime,
		primary,
		nil,
		certified,
	); selection != nil || err == nil {
		t.Fatalf("foreign runtime selection = %v, %v", selection, err)
	}
}

func TestSnapshotInstallerSelectionRequiresConfiguredGraphHASpool(t *testing.T) {
	config := ReceiptConfig{Mode: ReceiptModeGraphOnly}
	runtime, primary, certified := certifiedSnapshotInstallerRuntime(t, config)
	peers := PeerPlaneConfig{ListenAddress: "127.0.0.1:6391"}
	if selected, err := NewSnapshotInstallerSelection(config, GraphSnapshotSpoolConfig{}, peers,
		CacheConfig{CacheSettings: CacheSettings{DataDir: t.TempDir(), TTL: time.Hour}}, SearchConfig{}, runtime, primary, nil, certified); err == nil || selected != nil {
		t.Fatal("graph-only HA constructed an installer without explicit spool capacity")
	}
	directory, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(directory, 0700); err != nil {
		t.Fatal(err)
	}
	spool := GraphSnapshotSpoolConfig{Directory: directory, MaxDiskBytes: 128 << 20, MaxFrameBytes: 32 << 20}
	selected, err := NewSnapshotInstallerSelection(config, spool, peers,
		CacheConfig{CacheSettings: CacheSettings{DataDir: t.TempDir(), TTL: time.Hour}}, SearchConfig{}, runtime, primary, nil, certified)
	if err != nil || selected == nil || selected.selected() == nil {
		t.Fatalf("explicit private graph Snapshot spool was not admitted: %v", err)
	}
}

type providerReceiptSnapshotStream struct {
	frames        []*pb.SnapshotResponse
	index         int
	beforeReceive func(int)
}

func (s *providerReceiptSnapshotStream) Send(frame *pb.SnapshotResponse) error {
	s.frames = append(s.frames, proto.CloneOf(frame))
	return nil
}

func (s *providerReceiptSnapshotStream) Receive() bool {
	if s.beforeReceive != nil {
		s.beforeReceive(s.index)
	}
	s.index++
	return s.index <= len(s.frames)
}

func (s *providerReceiptSnapshotStream) Msg() *pb.SnapshotResponse { return s.frames[s.index-1] }

func (*providerReceiptSnapshotStream) Err() error { return nil }

func TestSnapshotInstallerSelectionReceiptWithProductionDiskSearch(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	const namespace, key = "namespaced-v1", "data:key"
	const prior, updated = "amaranth", "bulb"
	settings, err := NewConfig(os.Environ())
	if err != nil {
		t.Fatal(err)
	}
	searchConfig := settings.Search
	searchConfig.Enabled = true
	receipts := validReceiptProviderConfig(ReceiptModeFresh)
	open := func(node hlc.NodeID) (*dataruntime.ServingRuntime, *dataruntime.Executor, CacheConfig, runtimeCertified) {
		t.Helper()
		cache := CacheConfig{
			CacheSettings:   CacheSettings{DataDir: t.TempDir(), TTL: time.Hour},
			namespaceFormat: namespace,
		}
		rt, cleanup, err := NewServingRuntime(receipts, cache, searchConfig, MutationLogConfig{Capacity: 8, SubscriberBuffer: 2},
			ReplicationConfig{NodeID: node, nodeIDExplicit: true}, backup.Config{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(cleanup)
		limits := query.DefaultLimits()
		limits.Enabled = true
		primary := rt.Executor().WithTombstoneTTL(time.Hour).WithSearchLimits(limits)
		replication := rt.Replication()
		certified, err := NewRuntimeCertified(rt, primary, replication, NetConfig{})
		if err != nil {
			t.Fatal(err)
		}
		if err := rt.CertifyReceiptBackup(primary, replication); err != nil {
			t.Fatal(err)
		}
		if err := rt.ActivatePublicReceipts(primary, replication); err != nil {
			t.Fatal(err)
		}
		return rt, primary, cache, certified
	}
	sourceID, targetID := hlc.NodeID{0x61}, hlc.NodeID{0x62}
	source, sender, _, _ := open(sourceID)
	target, receiver, cache, certified := open(targetID)
	if !target.GraphCache().UsesSettledUnprojectedEdgeHeaders() || target.GraphCache().VertexCount() != 0 {
		t.Fatal("fresh provider did not certify its empty Receipt topology")
	}
	selection, err := NewSnapshotInstallerSelection(receipts, GraphSnapshotSpoolConfig{}, PeerPlaneConfig{}, cache,
		searchConfig, target, receiver, slog.New(slog.NewTextHandler(io.Discard, nil)), certified)
	if err != nil {
		t.Fatal(err)
	}
	capability := func(primary *dataruntime.Executor) *pb.GetReceiptCapabilityResponse {
		t.Helper()
		result, err := primary.GetReceiptCapability(ctx, &pb.GetReceiptCapabilityRequest{})
		if err != nil || !result.GetEnabled() {
			t.Fatalf("durable receipt capability = %v/%v", result, err)
		}
		return result
	}
	search := func(primary *dataruntime.Executor, term string, found bool) {
		t.Helper()
		probe, stop := context.WithTimeout(ctx, 5*time.Second)
		defer stop()
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		for {
			result, err := primary.SearchVertices(probe, &pb.SearchVerticesRequest{
				Query: term, Projection: pb.SearchProjection_SEARCH_PROJECTION_FULL_VERTEX,
				Options: &pb.SearchOptions{MatchMode: pb.MatchMode_MATCH_MODE_ALL},
			})
			if err == nil {
				hits := result.GetHits()
				if len(hits) == 0 && !found {
					return
				}
				if len(hits) != 1 || !found || hits[0].GetKey() != key || hits[0].GetVertex().GetString_() != term {
					t.Fatalf("selected Search cut for %q = %v, expected found %t", term, hits, found)
				}
				return
			}
			if connect.CodeOf(err) != connect.CodeFailedPrecondition {
				t.Fatalf("search %q: %v", term, err)
			}
			select {
			case <-probe.Done():
				t.Fatalf("disk Search did not bind the selected generation for %q: %v", term, err)
			case <-tick.C:
			}
		}
	}
	deadline := timestamppb.New(time.Now().Add(time.Hour))
	put := func(text string, receipt *pb.MutationReceiptContext) {
		t.Helper()
		result, err := sender.PutVertex(ctx, &pb.PutVertexRequest{
			Vertex:         &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: text}, Expiration: deadline},
			ReceiptContext: receipt,
		})
		if err != nil || result.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
			t.Fatalf("Put %q = %v/%v", text, result, err)
		}
	}
	install := func(seq uint64) {
		t.Helper()
		stream := new(providerReceiptSnapshotStream)
		if err := source.Replication().Snapshot(ctx, &pb.SnapshotRequest{
			NamespaceFormat: namespace, RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT,
			ReceiptOriginSection: true,
		}, stream); err != nil {
			t.Fatal(err)
		}
		result, err := selection.selected().Install(ctx, stream)
		committed, originErr := receiver.CommittedOriginSequence(ctx, sourceID)
		if err != nil || result.Graph.Vertices != 1 || result.Header.GetCutoffLocalSeq() != seq ||
			originErr != nil || committed != seq {
			t.Fatalf("native provider receipt selection = %+v/%v, receiver seq %d/%v", result, err, committed, originErr)
		}
		graph := target.GraphCache()
		if !graph.UsesSettledUnprojectedEdgeHeaders() || len(graph.SnapshotVertices()) != 0 || graph.ResidentEdgeCount() != 0 {
			t.Fatal("selected Receipt graph did not preserve sparse topology")
		}
	}
	search(sender, prior, false)
	put(prior, nil)
	install(1)
	search(receiver, prior, true)
	searchGeneration := func() uint64 {
		t.Helper()
		status, err := receiver.GetServerStatus(ctx, &pb.GetServerStatusRequest{})
		index := status.GetSearch().GetIndexStats()
		if err != nil || index.GetHealth() != pb.SearchIndexHealth_SEARCH_INDEX_HEALTH_HEALTHY ||
			index.GetGeneration() == 0 || index.GetDocuments() != 1 {
			t.Fatalf("selected disk Search status = %v/%v", index, err)
		}
		return index.GetGeneration()
	}
	oldSearchGeneration := searchGeneration()
	oldEndpoint := capability(receiver).GetEndpoint()
	pinned, err := target.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := pinned.Close(); err != nil {
			t.Error(err)
		}
	})
	updating := capability(sender)
	id, err := mutationreceipt.NewID(receipts.Epoch, time.UnixMilli(int64(updating.GetServerNowUnixMs())), [24]byte{1})
	if err != nil {
		t.Fatal(err)
	}
	group := [16]byte{1}
	put(updated, &pb.MutationReceiptContext{
		Endpoint: updating.GetEndpoint(), OperationIds: [][]byte{id.Bytes()}, LogicalCallId: group[:],
	})
	status := func(primary *dataruntime.Executor) *pb.ReceiptStatus {
		t.Helper()
		result, err := primary.GetReceiptStatus(ctx, &pb.GetReceiptStatusRequest{OperationId: id.Bytes()})
		if err != nil || result.GetStatus().GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED {
			t.Fatalf("receipt after durable put = %v/%v", result, err)
		}
		return result.GetStatus()
	}
	want := status(sender)
	search(sender, updated, true)
	search(sender, prior, false)
	install(2)
	if got := status(receiver); !proto.Equal(want, got) {
		t.Fatalf("selected receipt = %v, want %v", got, want)
	}
	if endpoint := capability(receiver).GetEndpoint(); proto.Equal(endpoint, oldEndpoint) {
		t.Fatal("native receipt selection did not rotate the endpoint")
	}
	if err := target.GraphStore().WithReadView(func(current *graphstore.ReadView) error {
		if current.Generation == pinned.Generation {
			t.Fatal("native receipt selection did not advance the graph generation")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	search(receiver, updated, true)
	search(receiver, prior, false)
	if got := searchGeneration(); got <= oldSearchGeneration {
		t.Fatalf("disk Search did not select a new base: %d → %d", oldSearchGeneration, got)
	}
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	if old, found, err := rows.GetVertex(pinned.Snapshot, pinned.Generation, key); err != nil || !found || old.Value.GetString_() != prior {
		t.Fatalf("old graph pin changed after selection: %+v/%t/%v", old, found, err)
	}
	if got := target.GraphCache().SearchIndexMemoryStats(); got.Documents != 0 || got.Postings != 0 {
		t.Fatalf("native receipt selection allocated RAM Search postings: %+v", got)
	}
}
