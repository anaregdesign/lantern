package provider

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	"github.com/anaregdesign/lantern/core/storage/scratch"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/backup"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/internal/graphstorage"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/query"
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

func TestSnapshotInstallerSelectionPublishesLiveGraphOnlyFloors(t *testing.T) {
	ctx := t.Context()
	limits := NetConfig{MaxRecvMsgBytes: 1 << 20, MaxSendMsgBytes: 1 << 20}
	donorID, targetID := hlc.NodeID{1}, hlc.NodeID{2}
	donor := openCountedPumpTestNode(t, t.TempDir(), donorID, false, true, limits)
	targetPath := t.TempDir()
	target := openCountedPumpTestNode(t, targetPath, targetID, false, true, limits)
	putEdge := func(node countedPumpTestNode, edge *pb.Edge, want pb.PutOutcome) {
		t.Helper()
		resp, err := node.primary.Public().PutEdge(ctx, &pb.PutEdgeRequest{Edge: edge})
		if err != nil || resp.GetOutcome() != want {
			t.Fatalf("PutEdge %v = %v/%v, want %v", edge, resp, err, want)
		}
	}
	putEdge(target, &pb.Edge{Tail: "keep", Head: "edge", Weight: 3.5}, pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE)
	putEdge(donor, &pb.Edge{Tail: "floor", Head: "only", Weight: 5, Expiration: timestamppb.New(time.Now().Add(-time.Minute))},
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
	if err := donor.data.Replication().Snapshot(ctx, &pb.SnapshotRequest{
		NamespaceFormat: keyspace.Version, RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1,
	}, source); err != nil {
		t.Fatal(err)
	}
	if len(source.frames) != 3 || source.frames[1].GetEdgeCausalBarrier() == nil {
		t.Fatalf("donor did not produce a floor-only image: %v", source.frames)
	}
	source.frames[0].GetHeader().Format = pb.SnapshotFormat_SNAPSHOT_FORMAT_UNSPECIFIED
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
		strings.Count(history.String(), "result=verified_clear") != 1 || strings.Contains(history.String(), "graph_descriptors_reused=") {
		t.Fatalf("live floor replay did not select once: result=%+v/%v, old=%d drift=%d current=%d; %s",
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
	t.Logf("preflight rejected before custody; live floor selected at %d after seed drift %d -> %d; donor/local Origin=1/2, Relay tip=%d, old pin and Full reopen exact",
		advanced+1, old.Revision, advanced, selected.LocalSeq)
}

func TestSnapshotInstallerSelectionUsesReceiptRuntimeScratchVolume(t *testing.T) {
	ctx := t.Context()
	const capacity = receiptSnapshotInstallerMaxCanonicalSpoolBytes + 32<<20
	config, err := NewConfig([]string{
		"LANTERN_STRICT_CONFIG=true",
		"LANTERN_DATA_DIR=" + t.TempDir(),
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
	runtime, closeRuntime, err := NewServingRuntime(
		config.Receipts, cache, config.Search, config.MutationLog, config.Replication, config.Backup, nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeRuntime)
	owner := runtime.GraphStore().VolumeBudget()
	if owner == nil {
		t.Fatal("runtime did not bind a storage volume owner")
	}
	primary := runtime.Executor().WithTombstoneTTL(time.Hour)
	certified, err := NewRuntimeCertified(runtime, primary, runtime.Replication(), NetConfig{})
	if err != nil {
		t.Fatal(err)
	}
	selection, err := NewSnapshotInstallerSelection(config.Receipts, config.GraphSnapshotSpool, config.PeerPlane,
		cache, config.Search, runtime, primary, nil, certified)
	if err != nil {
		t.Fatal(err)
	}
	other, err := os.Open(t.TempDir())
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
	frames []*pb.SnapshotResponse
	index  int
}

func (s *providerReceiptSnapshotStream) Send(frame *pb.SnapshotResponse) error {
	s.frames = append(s.frames, proto.CloneOf(frame))
	return nil
}

func (s *providerReceiptSnapshotStream) Receive() bool {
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
