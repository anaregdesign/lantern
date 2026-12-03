package dataruntime_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/backup"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/internal/graphstorage"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/tarp"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestNativeReceiptSnapshotKeepsCertifiedSelectedTopology(t *testing.T) {
	testNativeReceiptSnapshotKeepsCertifiedSelectedTopology(t, false)
}

func testNativeReceiptSnapshotKeepsCertifiedSelectedTopology(t *testing.T, elapsedC2 bool) {
	ctx, dir := t.Context(), t.TempDir()
	now := time.Now().UTC()
	policy := mutationreceipt.Config{Epoch: mutationreceipt.Epoch{0x24}, Retention: time.Hour, MaxEntries: 16, MaxBytes: 1 << 20}
	var observeCandidates bool
	var candidates []*graphcache.GraphCache[string, *pb.Vertex]
	configure := func(graph *graphcache.GraphCache[string, *pb.Vertex]) error {
		if observeCandidates {
			candidates = append(candidates, graph)
		}
		graph.RetainDanglingEdgeHistory()
		graphcache.EnableStorageKeyPrefixIndex(graph)
		return nil
	}
	config := func(name string, node byte) dataruntime.ReceiptDatabaseConfig {
		cfg := dataruntime.ReceiptDatabaseConfig{
			Path: filepath.Join(dir, name), NamespaceFormat: keyspace.Version, NodeID: hlc.NodeID{node},
			Receipt: policy, Now: now, DefaultTTL: time.Hour, Log: mutationlog.Options{Capacity: 16, SubscriberBuffer: 2},
			ConfigureGraph: configure, BaselineCodec: backup.ReceiptBaselineCodec{},
		}
		cfg.Receipt.ClockHighWater = now
		return cfg
	}
	activate := func(rt *dataruntime.ServingRuntime, err error) *dataruntime.Executor {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = rt.Close() })
		svc, rep := rt.Executor().WithTombstoneTTL(time.Hour), rt.Replication()
		if err := rt.CertifyInstallation(svc, rep); err != nil {
			t.Fatal(err)
		}
		if err := rt.CertifyReceiptBackup(svc, rep); err != nil {
			t.Fatal(err)
		}
		if err := rt.ActivatePublicReceipts(svc, rep); err != nil {
			t.Fatal(err)
		}
		return svc
	}
	sourceCfg, targetCfg := config("source", 0x61), config("target", 0x62)
	openCertified := func(cfg dataruntime.ReceiptDatabaseConfig, fresh bool) (*dataruntime.ServingRuntime, error) {
		t.Helper()
		open := graphstore.OpenExisting
		if fresh {
			open = graphstore.Open
		}
		db, err := open(ctx, cfg.Path, cfg.NodeID)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](cfg.DefaultTTL)
		if err := configure(graph); err != nil {
			t.Fatal(err)
		}
		stage, err := dataruntime.RestoreNamespacedReceiptStorage(ctx, graph, db)
		if err != nil {
			t.Fatal(err)
		}
		return dataruntime.NewTarpReceiptServingRuntime(ctx, graph, db, stage, cfg, fresh)
	}
	var source *dataruntime.ServingRuntime
	var err error
	if elapsedC2 {
		source, err = openCertified(sourceCfg, true)
	} else {
		source, err = dataruntime.OpenReceiptDatabase(ctx, sourceCfg, true)
	}
	sender := activate(source, err)
	target, err := dataruntime.OpenReceiptDatabase(ctx, targetCfg, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := target.Close(); err != nil {
		t.Fatal(err)
	}

	capability, err := sender.Public().GetReceiptCapability(ctx, &pb.GetReceiptCapabilityRequest{})
	if err != nil || !capability.GetEnabled() {
		t.Fatalf("receipt capability = %v/%v", capability, err)
	}
	id, err := mutationreceipt.NewID(policy.Epoch, now.Add(-time.Second), [24]byte{1})
	if err != nil {
		t.Fatal(err)
	}
	expires := timestamppb.New(now.Add(time.Hour))
	payload := bytes.Repeat([]byte{'a'}, 64<<10)
	put := &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "tail", Value: &pb.Vertex_Bytes{Bytes: payload}},
		ReceiptContext: &pb.MutationReceiptContext{OperationIds: [][]byte{id.Bytes()}, LogicalCallId: bytes.Repeat([]byte{1}, 16), Endpoint: capability.GetEndpoint()}}
	if result, err := sender.Public().PutVertex(ctx, put); err != nil || result.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
		t.Fatalf("original Vertex receipt = %v/%v", result, err)
	}
	if _, err := sender.Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "head", Expiration: expires}}); err != nil {
		t.Fatal(err)
	}
	if elapsedC2 {
		if _, err := sender.Public().PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: "tail", Head: "head", Weight: 11, Expiration: timestamppb.New(now.Add(time.Second))}}); err != nil {
			t.Fatal(err)
		}
	}
	add := func(identity byte, weight float32) {
		t.Helper()
		id := graphcache.ContribID{identity}
		if _, err := sender.Public().AddEdge(ctx, &pb.AddEdgeRequest{
			Edge: &pb.Edge{Tail: "tail", Head: "head", Weight: weight, Expiration: expires}, ContribId: id[:],
		}); err != nil {
			t.Fatal(err)
		}
	}
	add(2, 3)
	getReceipt := func(s *dataruntime.Executor) *pb.MutationReceipt {
		t.Helper()
		result, err := s.Public().GetReceiptStatus(ctx, &pb.GetReceiptStatusRequest{OperationId: id.Bytes()})
		if err != nil || result.GetStatus().GetReceipt() == nil {
			t.Fatalf("original receipt status = %v/%v", result, err)
		}
		return result.GetStatus().GetReceipt()
	}
	original := getReceipt(sender)
	scratch := t.TempDir()
	install := func(receiver *dataruntime.Executor) error {
		t.Helper()
		collector, err := backup.NewReceiptSnapshotCollector(backup.ReceiptSnapshotCollectorConfig{
			TempDir: scratch, ExpectedPolicy: policy, DefaultTTL: time.Hour, ConfigureGraph: configure,
			ExpectedRetiredConfig: mutationreceipt.RetiredCatalogConfig{ActiveEpoch: policy.Epoch, MaxEntries: policy.MaxEntries, MaxBytes: policy.MaxBytes},
			Limits: backup.ReceiptSnapshotCollectorLimits{
				MaxFrameBytes: 1 << 20, MaxFrames: 82, MaxTransportBytes: 2 << 20, MaxCanonicalSpoolBytes: 2 << 20,
				MaxActiveReceipts: 16, MaxRetiredEpochs: 16, MaxRetiredReceipts: 16, MaxOrigins: 8, MaxGraphFrames: 48,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		installer, err := backup.NewReceiptSnapshotInstaller(collector, receiver, nil)
		if err != nil {
			t.Fatal(err)
		}
		// The receiver's status check can advance its Receipt clock. Capture
		// the sender after observing the original Receipt on its current cut.
		if !proto.Equal(getReceipt(sender), original) {
			t.Fatal("sender changed its original Receipt result")
		}
		var stream storedReceiptSnapshotFrames
		if err := source.Replication().Snapshot(ctx, &pb.SnapshotRequest{NamespaceFormat: keyspace.Version, RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT}, &stream); err != nil {
			t.Fatal(err)
		}
		_, err = installer.Install(ctx, &stream)
		return err
	}
	if elapsedC2 {
		target, err := openCertified(targetCfg, false)
		receiver := activate(target, err)
		if err := install(receiver); err != nil {
			t.Fatal(err)
		}
		unrelated := graphcache.ContribID{0x71}
		if _, err := sender.Public().AddEdge(ctx, &pb.AddEdgeRequest{
			Edge: &pb.Edge{Tail: "head", Head: "tail", Weight: 3, Expiration: expires}, ContribId: unrelated[:],
		}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Second)
		origin, contrib := hlc.NodeID{0x7a}, graphcache.ContribID{2}
		key := graphstore.EdgeKey[string]{Tail: keyspace.DataPrefix + "tail", Head: keyspace.DataPrefix + "head"}
		stamp := time.Now()
		m := &pb.Mutation{Origin: origin[:], Seq: 1, NamespaceFormat: keyspace.Version,
			Hlc: &pb.HLCTimestamp{NodeId: origin[:], WallNs: stamp.UnixNano()}, TombstoneExpiration: timestamppb.New(stamp.Add(time.Hour)),
			Op: &pb.MutationOp{Op: &pb.MutationOp_DeleteEdgeContribution{DeleteEdgeContribution: &pb.DeleteEdgeContributionRequest{
				Tail: key.Tail, Head: key.Head, ContribId: contrib[:],
			}}}}
		for _, exe := range []*dataruntime.Executor{sender, receiver} {
			if err := exe.ApplyMutation(ctx, m); err != nil {
				t.Fatal(err)
			}
			if seq, err := exe.CommittedOriginSequence(ctx, origin); err != nil || seq != 1 {
				t.Fatalf("ordinary C2 Origin = %d/%v", seq, err)
			}
		}
		graph := target.GraphCache()
		db := target.GraphStore()
		old, err := db.Read()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = old.Close() })
		rows, err := graphstorage.Rows()
		if err != nil {
			t.Fatal(err)
		}
		header, found, err := rows.GetEdge(old.Snapshot, old.Generation, key)
		if err != nil || !found || header.HLC == (hlc.Timestamp{}) {
			t.Fatalf("old C2 retained header = %+v/%t/%v", header, found, err)
		}
		if row, found, err := rows.GetSource(old.Snapshot, old.Generation, key, graphstore.SourceID{}); err != nil || !found || row.Weight != 11 || row.Expiration.After(stamp) {
			t.Fatalf("old C2 expired physical Source = %+v/%t/%v", row, found, err)
		}
		if _, found, err := rows.GetSource(old.Snapshot, old.Generation, key, graphstore.SourceID{ContribID: contrib}); err != nil || found {
			t.Fatalf("old C2 live Source retained = %t/%v", found, err)
		}
		floorKey := graphstore.FloorKey[string]{Kind: graphstore.ContributionTombstone, Tail: key.Tail, Head: key.Head, ContribID: contrib}
		checkC2Floor := func(view *graphstore.ReadView) {
			floor, found, err := rows.GetFloor(view.Snapshot, view.Generation, floorKey)
			if err != nil || !found || floor.HLC != (hlc.Timestamp{WallNs: stamp.UnixNano(), NodeID: origin}) ||
				!floor.Expiration.Equal(m.GetTombstoneExpiration().AsTime()) {
				t.Fatalf("Receipt Snapshot C2 floor = %+v/%t/%v", floor, found, err)
			}
		}
		checkC2Floor(old)
		// An unproven old cut must stop before binding the temporary cache.
		// Remove one derived degree without changing the acknowledged C2.
		var degreeKey, degreeValue []byte
		outgoing := make([]byte, 16)
		outgoing[15] = 1
		for row, err := range old.Rows().Records(ctx) {
			if err != nil {
				t.Fatal(err)
			}
			if row.Key[0] == 'G' && bytes.Equal(row.Value, outgoing) {
				if degreeKey != nil {
					t.Fatal("ambiguous outgoing degree fixture")
				}
				degreeKey, degreeValue = bytes.Clone(row.Key), bytes.Clone(row.Value)
			}
		}
		if degreeKey == nil {
			t.Fatal("missing outgoing degree fixture")
		}
		if err := db.Update(func(_ uint64, _ *tarp.Snapshot, writer *tarp.WriteBatch) error {
			writer.Delete(degreeKey)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		before := db.CommittedRevision()
		observeCandidates = true
		err = install(receiver)
		observeCandidates = false
		if err == nil || !strings.Contains(err.Error(), "receipt baseline install state drifted") || db.CommittedRevision() != before || len(candidates) == 0 {
			t.Fatalf("unproven old Receipt cut: err=%v, revision=%d/%d, candidates=%d", err, db.CommittedRevision(), before, len(candidates))
		}
		for _, candidate := range candidates {
			if candidate.StorageBoundTo(db) || candidate.ResidentEdgeCount() != 0 {
				t.Fatal("refused Receipt cut built a detached Graph projection")
			}
		}
		if files, err := os.ReadDir(scratch); err != nil || len(files) != 0 {
			t.Fatalf("refused Receipt cut leaked collector scratch: %v/%v", files, err)
		}
		probe, err := db.BeginGenerationContext(ctx)
		if err != nil {
			t.Fatalf("refused Receipt cut leaked its hidden generation: %v", err)
		}
		probe.Abort()
		if row, found, err := rows.GetSource(old.Snapshot, old.Generation, key, graphstore.SourceID{}); err != nil || !found || row.Weight != 11 {
			t.Fatalf("refused C2 replacement changed the old pinned Source: %+v/%t/%v", row, found, err)
		}
		if err := db.Update(func(_ uint64, _ *tarp.Snapshot, writer *tarp.WriteBatch) error {
			writer.Put(degreeKey, degreeValue)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := install(receiver); err != nil {
			t.Fatal(err)
		}
		if !graph.UsesSettledUnprojectedEdgeHeaders() || graph.EdgeCount() != 1 || graph.ResidentEdgeCount() != 0 || !proto.Equal(getReceipt(receiver), original) {
			t.Fatal("C2 replacement did not preserve durable graph and original Receipt")
		}
		if err := db.WithReadView(func(view *graphstore.ReadView) error {
			if view.Lineage() == old.Lineage() {
				t.Fatal("selected replacement kept the old lineage")
			}
			if err := rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, key); err != nil {
				return err
			}
			floors, err := rows.ReadEdgeCausalFloors(ctx, view.Rows(), key)
			if err != nil || floors.Barrier != header.HLC {
				t.Fatalf("selected C2 replacement D3 = %+v/%v", floors, err)
			}
			checkC2Floor(view)
			_, err = view.Rows().VerifyTopology(ctx)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if row, found, err := rows.GetSource(old.Snapshot, old.Generation, key, graphstore.SourceID{}); err != nil || !found || row.Weight != 11 {
			t.Fatalf("selected C2 replacement changed the old pinned Source: %+v/%t/%v", row, found, err)
		}
		return
	}
	// Exercise the Receipt selector over an existing certified durable
	// partition without electing that graph policy for the Receipt provider.
	db, err := graphstore.OpenExisting(ctx, targetCfg.Path, targetCfg.NodeID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](targetCfg.DefaultTTL)
	if err := configure(graph); err != nil {
		t.Fatal(err)
	}
	stage, err := dataruntime.RestoreNamespacedGraphOnlyStorage(ctx, graph, db)
	if err != nil {
		t.Fatal(err)
	}
	target, err = dataruntime.NewTarpReceiptServingRuntime(ctx, graph, db, stage, targetCfg, false)
	receiver := activate(target, err)
	if !graph.UsesSettledUnprojectedEdgeHeaders() || graph.EdgeCount() != 0 {
		t.Fatal("empty durable topology did not qualify on reopen")
	}
	if err := install(receiver); err != nil {
		t.Fatal(err)
	}
	if !graph.UsesSettledUnprojectedEdgeHeaders() || graph.EdgeCount() != 1 || !proto.Equal(getReceipt(receiver), original) {
		t.Fatal("first selected cut lost the durable topology or original Receipt result")
	}
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	newPayload := bytes.Repeat([]byte{'b'}, len(payload))
	if _, err := sender.Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "tail", Value: &pb.Vertex_Bytes{Bytes: newPayload}}}); err != nil {
		t.Fatal(err)
	}
	add(3, 4)
	if err := install(receiver); err != nil {
		t.Fatal(err)
	}
	if !graph.UsesSettledUnprojectedEdgeHeaders() || graph.EdgeCount() != 1 || !proto.Equal(getReceipt(receiver), original) {
		t.Fatal("selected cut lost the durable topology or original Receipt result")
	}
	if seq, err := receiver.CommittedOriginSequence(ctx, sourceCfg.NodeID); err != nil || seq != sender.LocalSeq(sourceCfg.NodeID) {
		t.Fatalf("selected Origin prefix = %d/%v", seq, err)
	}
	if result, err := receiver.Public().GetVertex(ctx, &pb.GetVertexRequest{Key: "tail"}); err != nil || !bytes.Equal(result.GetVertex().GetBytes(), newPayload) {
		t.Fatalf("selected attachment = %d bytes/%v", len(result.GetVertex().GetBytes()), err)
	}
	if result, err := receiver.Public().GetEdge(ctx, &pb.GetEdgeRequest{Tail: "tail", Head: "head"}); err != nil || result.GetEdge().GetWeight() != 7 {
		t.Fatalf("selected Source fold = %v/%v", result, err)
	}
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	key := graphstore.EdgeKey[string]{Tail: keyspace.DataPrefix + "tail", Head: keyspace.DataPrefix + "head"}
	if prior, found, err := rows.GetVertex(old.Snapshot, old.Generation, key.Tail); err != nil || !found || !bytes.Equal(prior.Value.GetBytes(), payload) {
		t.Fatalf("old pin attachment found %t, bytes %d, error %v", found, len(prior.Value.GetBytes()), err)
	}
	if prior, found, err := rows.GetSource(old.Snapshot, old.Generation, key, graphstore.SourceID{ContribID: graphcache.ContribID{2}}); err != nil || !found || prior.Weight != 3 {
		t.Fatalf("old pin lost its original Source: %+v/%t/%v", prior, found, err)
	}
	if _, found, err := rows.GetSource(old.Snapshot, old.Generation, key, graphstore.SourceID{ContribID: graphcache.ContribID{3}}); err != nil || found {
		t.Fatalf("old pin observed a later Source: %t/%v", found, err)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		if view.Lineage() == old.Lineage() {
			t.Fatalf("selected Receipt Graph inherited old lineage %d", view.Lineage())
		}
		for _, source := range []struct {
			id     graphcache.ContribID
			weight float32
		}{{graphcache.ContribID{2}, 3}, {graphcache.ContribID{3}, 4}} {
			got, found, err := rows.GetSource(view.Snapshot, view.Generation, key, graphstore.SourceID{ContribID: source.id})
			if err != nil || !found || got.Weight != source.weight || !got.Expiration.Equal(expires.AsTime()) {
				t.Fatalf("selected Source %x = %+v/%t/%v", source.id, got, found, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestNativeReceiptSnapshotKeepsCertifiedTopologyAcrossElapsedC2(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		testNativeReceiptSnapshotKeepsCertifiedSelectedTopology(t, true)
	})
}

type storedReceiptSnapshotFrames struct {
	frames []*pb.SnapshotResponse
	next   int
}

func (s *storedReceiptSnapshotFrames) Send(v *pb.SnapshotResponse) error {
	s.frames = append(s.frames, proto.CloneOf(v))
	return nil
}

func (s *storedReceiptSnapshotFrames) Receive() bool {
	if s.next == len(s.frames) {
		return false
	}
	s.next++
	return true
}

func (s *storedReceiptSnapshotFrames) Msg() *pb.SnapshotResponse { return s.frames[s.next-1] }
func (*storedReceiptSnapshotFrames) Err() error                  { return nil }
