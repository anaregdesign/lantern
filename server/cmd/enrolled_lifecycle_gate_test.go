//go:build lantern_test_time

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"runtime/metrics"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
	"github.com/anaregdesign/lantern/server/cmd/commandenv"
	"github.com/anaregdesign/lantern/server/internal/authorcustody"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/internal/envconfig"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/listenerlaunch"
	"github.com/anaregdesign/lantern/server/internal/replicationstatus"
	"github.com/anaregdesign/lantern/server/internal/security"
	"github.com/anaregdesign/lantern/server/provider"
	"github.com/anaregdesign/tarp"
)

type enrolledLifecycleShape struct {
	name                            string
	vertices, sources, vertexFloors int
}

// Controlled UTC, real App ownership and transport. Each pair varies one
// dimension of the selected image under the same application and wire budgets.
func TestOFFEnrolledLifecycleOverlap(t *testing.T) {
	if os.Getenv("LANTERN_TEST_LIFECYCLE_SCALE") != "1" {
		t.Skip("set LANTERN_TEST_LIFECYCLE_SCALE=1 to run the lifecycle cells")
	}
	if !security.NativeWorkloadTimeTarget() {
		t.Fatal("the controlled lifecycle cohort requires an eligible native target")
	}
	for _, shape := range []enrolledLifecycleShape{
		{name: "graph-16", vertices: 16},
		{name: "graph-1024", vertices: 1024},
		{name: "source-16", vertices: 16, sources: 16},
		{name: "source-1024", vertices: 16, sources: 1024},
		{name: "vertex-floor-16", vertices: 16, vertexFloors: 16},
		{name: "vertex-floor-1024", vertices: 16, vertexFloors: 1024},
	} {
		t.Run(shape.name, func(t *testing.T) {
			runOFFEnrolledLifecycleOverlap(t, shape)
		})
	}
}

func runOFFEnrolledLifecycleOverlap(t *testing.T, shape enrolledLifecycleShape) {
	t.Helper()
	authfixture := os.Getenv("LANTERN_TEST_LIFECYCLE_AUTHFIXTURE")
	restore, err := neutralizeInheritedProfileControls()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restore)
	logger := slog.Default()
	t.Cleanup(func() { slog.SetDefault(logger) })
	launches, fixture, _ := prepareFunctionalOFFCohort(t, authfixture)
	roots := x509.NewCertPool()
	ca, err := os.ReadFile(fixture.CAFile)
	if err != nil || !roots.AppendCertsFromPEM(ca) {
		t.Fatal("load cohort CA", err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 55*time.Second)
	defer cancel()
	public := lifecycleHTTPClient(t, roots, 0)
	blocked := lifecycleHTTPClient(t, roots, 1024)
	var clients [3]graphv1connect.LanternServiceClient
	for i, node := range fixture.Nodes {
		clients[i] = graphv1connect.NewLanternServiceClient(public, node.Public)
	}
	const donor, target, spare = 0, 1, 2
	const relay = 8
	const seedWidth = 16
	wideBytes, frameBytes, maxBatch := 64<<10, 1<<20, seedWidth
	if shape.sources > 0 || shape.vertexFloors > 0 {
		wideBytes, frameBytes, maxBatch = 4<<10, 8<<10, 80
	}
	metricsListener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	metricsAddr := metricsListener.Addr().String()
	if err := metricsListener.Close(); err != nil {
		t.Fatal(err)
	}
	open := func(i int, launch *listenerlaunch.Owner) (*App, func()) {
		env := maps.Clone(fixture.Nodes[i].Environment)
		env["LANTERN_AUTH_MODE"] = "off"
		env["LANTERN_BACKUP_ENABLED"] = "false"
		env["LANTERN_BACKUP_RESTORE_ON_START"] = "false"
		env["LANTERN_BACKUP_SNAPSHOT_MAX_LIFETIME"] = "30s"
		env["LANTERN_GRAPH_TARP_BTREE_MEMORY_BUDGET_BYTES"] = "4194304"
		env["LANTERN_GRAPH_TARP_VALUE_CACHE_BUDGET_BYTES"] = "41943040"
		env["LANTERN_SEARCH_TARP_BTREE_MEMORY_BUDGET_BYTES"] = "4194304"
		env["LANTERN_SEARCH_TARP_VALUE_CACHE_BUDGET_BYTES"] = "8388608"
		env["LANTERN_GRAPH_SNAPSHOT_SPOOL_MAX_FRAME_BYTES"] = strconv.Itoa(frameBytes)
		env["LANTERN_STORAGE_VOLUME_BUDGET_BYTES"] = "134217728"
		env["LANTERN_MAX_BATCH_SIZE"] = strconv.Itoa(maxBatch)
		env["LANTERN_MAX_CONCURRENT_STREAMS"] = "16"
		env["LANTERN_MUTATION_LOG_CAPACITY"] = strconv.Itoa(relay)
		env["LANTERN_MUTATION_LOG_SUBSCRIBER_BUFFER"] = "16"
		env["LANTERN_PUMP_BACKOFF_MIN_MS"] = "25"
		env["LANTERN_PUMP_BACKOFF_MAX_MS"] = "100"
		env["LANTERN_ANTI_ENTROPY_INTERVAL_MS"] = "60000"
		if i == target {
			env["LANTERN_METRICS_ADDR"] = metricsAddr
		}
		if launch == nil {
			env["LANTERN_PEER_MEMBERSHIP_MODE"] = "resume"
			delete(env, envconfig.DataAuthorGenesisCertificateFile.Key())
			delete(env, envconfig.DataAuthorGenesisRosterFile.Key())
		}
		if err := commandenv.ReplaceLantern(commandenv.ForChild(env)); err != nil {
			t.Fatal(err)
		}
		app, cleanup, err := initializeAppWithListeners(ctx, launch)
		if err != nil {
			t.Fatalf("initialize %s: %v", fixture.Nodes[i].Name, err)
		}
		if coverage := app.runtime.LiveSnapshotCoverage(); coverage == nil || coverage.Epoch() != 1 || app.runtime.ReceiptsEnabled() {
			cleanup()
			t.Fatal("App did not certify an enrolled GraphOnly runtime")
		}
		if app.cfg.GraphSnapshotSpool.MaxFrameBytes != frameBytes || app.cfg.GraphSnapshotSpool.MaxDiskBytes != 128<<20 ||
			app.cfg.MutationLog.Capacity != relay || app.cfg.Net.MaxConcurrentStreams != 16 {
			cleanup()
			t.Fatal("App did not install the fixed Snapshot, Relay and transport budgets")
		}
		return app, cleanup
	}
	serve := func(i int, app *App, cleanup func()) func() {
		run, stop := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- app.Run(run) }()
		closeApp := sync.OnceFunc(func() {
			stop()
			select {
			case err := <-done:
				cleanup()
				if err != nil {
					t.Error("drain", fixture.Nodes[i].Name, err)
				}
			case <-time.After(7 * time.Second):
				t.Error("App drain did not join", fixture.Nodes[i].Name)
			}
		})
		t.Cleanup(closeApp)
		return closeApp
	}
	start := func(i int, launch *listenerlaunch.Owner) (*App, func()) {
		app, cleanup := open(i, launch)
		return app, serve(i, app, cleanup)
	}
	sender, stopDonor := start(donor, launches[donor])
	_, stopTarget := start(target, launches[target])
	_, stopSpare := start(spare, launches[spare])
	for _, node := range fixture.Nodes {
		waitLifecycleHealth(t, ctx, public, node.Public)
	}

	const marker = lifecycleSourceHead
	wide := make([]byte, wideBytes)
	random := rand.New(rand.NewPCG(1, 2))
	for i := range wide {
		wide[i] = byte(random.Uint32())
	}
	putLifecycleVertices(t, ctx, clients[donor],
		lifecycleVertex(lifecycleSourceTail, "start"),
		&pb.Vertex{Key: "hold/1-wide", Value: &pb.Vertex_Bytes{Bytes: wide}},
		lifecycleVertex(marker, "predecessor"))
	for _, client := range clients {
		waitLifecycle(t, ctx, "common predecessor", func() (bool, error) {
			return lifecycleHasVertex(ctx, client, marker, "predecessor")
		})
	}
	if shape.sources > 0 {
		addLifecycleSources(t, ctx, clients[donor], 0, 1)
		for _, client := range clients {
			waitLifecycle(t, ctx, "common predecessor Edge", func() (bool, error) {
				return lifecycleHasEdge(ctx, client, lifecycleSourceWeight(0))
			})
		}
	}
	warm, _ := lifecycleGraphWitness(t, sender)
	if warm.Author.LastSeq == 0 {
		t.Fatal("predecessor donor lacks its acknowledged Origin")
	}
	stopTarget()
	stopSpare()
	before := readFunctionalAuthorCustody(t, fixture.Nodes[target].Environment)

	const prefix = "scale/"
	const sourceBatches = 15
	if shape.sources > 0 {
		// Every batch advances one signed Original in each Source cell. Only
		// the distinct contribution IDs within each AddEdges request grow.
		for batch := range sourceBatches {
			first := 1 + batch*(shape.sources-1)/sourceBatches
			end := 1 + (batch+1)*(shape.sources-1)/sourceBatches
			addLifecycleSources(t, ctx, clients[donor], first, end)
		}
	}
	batchesInImage := shape.vertices / seedWidth
	seedPublications := batchesInImage
	if shape.sources == 0 && shape.vertexFloors == 0 {
		// Both Graph cells send 64 full batches. The smaller image repeatedly
		// overwrites the same keys and the larger image writes distinct keys.
		seedPublications = 1024 / seedWidth
	}
	var batch [seedWidth]*pb.Vertex
	for publication := range seedPublications {
		offset := publication % batchesInImage * seedWidth
		for i := range batch {
			key := offset + i
			value := strconv.Itoa(key)
			if publication < seedPublications-batchesInImage {
				value = fmt.Sprintf("superseded-%02d", publication)
			}
			batch[i] = lifecycleVertex(fmt.Sprintf("%s%04d", prefix, key), value)
		}
		putLifecycleVertices(t, ctx, clients[donor], batch[:]...)
	}
	const floorPublications = 1024 / seedWidth
	var floors [32]byte
	if shape.vertexFloors > 0 {
		// Both cells admit the same signed Delete batches. Only the set of
		// distinct absent keys with a retained causal floor grows.
		var keys [seedWidth]string
		for publication := range floorPublications {
			offset := publication * seedWidth % shape.vertexFloors
			for i := range keys {
				keys[i] = lifecycleFloorKey(offset + i)
			}
			resp, err := clients[donor].DeleteVertices(ctx, connect.NewRequest(&pb.DeleteVerticesRequest{Keys: keys[:]}))
			if err != nil || resp.Msg.GetDeleted() != 0 || len(resp.Msg.GetExisted()) != len(keys) {
				t.Fatalf("signed Delete of absent keys: %v", err)
			}
			for _, existed := range resp.Msg.GetExisted() {
				if existed {
					t.Fatal("causal workload changed live Graph cardinality")
				}
			}
		}
		floors = lifecycleVertexFloorDigest(t, ctx, sender, shape.vertexFloors)
	}
	// Leave only this narrow overwrite workload in the donor's retained
	// Relay. The large Add envelopes and Graph seeding precede the suffix.
	for sequence := range relay {
		putLifecycleVertices(t, ctx, clients[donor], lifecycleVertex(marker, strconv.Itoa(sequence)))
	}
	putLifecycleVertices(t, ctx, clients[donor], lifecycleVertex(marker, "selected"))
	donorCut, _ := lifecycleGraphWitness(t, sender)
	wantAdvance := uint64(seedPublications + relay + 1)
	if shape.sources > 0 {
		wantAdvance += sourceBatches
		verifyLifecycleSources(t, ctx, sender, shape.sources)
	}
	if shape.vertexFloors > 0 {
		wantAdvance += floorPublications
	}
	if donorCut.Author.LastSeq != warm.Author.LastSeq+wantAdvance || donorCut.LocalSeq != warm.LocalSeq+wantAdvance ||
		donorCut.OriginCount != warm.OriginCount {
		t.Fatalf("donor seed did not advance the expected Relay/Origin positions: origin %d→%d (count %d→%d), Relay %d→%d, want advance %d",
			warm.Author.LastSeq, donorCut.Author.LastSeq, warm.OriginCount, donorCut.OriginCount, warm.LocalSeq, donorCut.LocalSeq, wantAdvance)
	}
	stopDonor()

	_, stopSpare = start(spare, nil)
	receiver, stopTarget := start(target, nil)
	waitLifecycleHealth(t, ctx, public, fixture.Nodes[target].Public)
	exportClient := graphv1connect.NewLanternServiceClient(blocked, fixture.Nodes[target].Public)
	streams := make([]*connect.ServerStreamForClient[pb.BackupSnapshotResponse], 0, 2)
	var cancels []context.CancelFunc
	for range 2 {
		exportCtx, closeExport := context.WithCancel(ctx)
		defer closeExport()
		cancels = append(cancels, closeExport)
		stream, err := exportClient.BackupSnapshot(exportCtx, connect.NewRequest(&pb.BackupSnapshotRequest{VertexPrefix: "hold/"}))
		if err != nil {
			t.Fatal(err)
		}
		defer stream.Close()
		if !stream.Receive() || stream.Msg().GetVertex().GetKey() != lifecycleSourceTail {
			t.Fatal("flow-controlled export did not start with the pinned prefix", stream.Err())
		}
		streams = append(streams, stream)
	}
	waitLifecycle(t, ctx, "two export pins", func() (bool, error) {
		logical, _, reserved, _ := receiver.runtime.ExportWorkSample()
		graph, _ := receiver.runtime.TarpStorageObservations()
		return logical == 2 && reserved > 0 && graph.GraphReadViews-graph.GraphQueryReadViews >= 2, nil
	})
	_, _, reserved, priorRefusals := receiver.runtime.ExportWorkSample()
	refused, err := clients[target].BackupSnapshot(ctx, connect.NewRequest(&pb.BackupSnapshotRequest{VertexPrefix: "hold/"}))
	if err == nil {
		defer refused.Close()
		if refused.Receive() {
			t.Fatal("a third logical export bypassed the two-owner pool")
		}
		err = refused.Err()
	}
	if connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatal("third export returned the wrong terminal status", err)
	}
	_, _, stillReserved, refusals := receiver.runtime.ExportWorkSample()
	if stillReserved != reserved || refusals != priorRefusals+1 {
		t.Fatalf("refusal changed held export accounting: reserved=%d, refusals=%d", stillReserved, refusals)
	}

	putLifecycleVertices(t, ctx, clients[target], lifecycleVertex("local/original", "acknowledged before install"))
	predecessor, lineage := lifecycleGraphWitness(t, receiver)
	if predecessor.Author.LastSeq == 0 || predecessor.LocalOriginalDigest == ([32]byte{}) {
		t.Fatal("accepted local write did not publish its Original")
	}

	finishMeasure := measureLifecycleOverlap(receiver)
	defer finishMeasure()
	sender, stopDonor = start(donor, nil)
	peerIdentity := receiver.peerIdentity.(*provider.PeerIdentityRuntime)
	peer := graphv1connect.NewLanternReplicationServiceClient(peerIdentity.HTTPClient(), fixture.Nodes[donor].Peer)
	donorOrigin := sender.runtime.GraphStore().NodeID()
	gap, err := peer.Subscribe(ctx, connect.NewRequest(&pb.SubscribeRequest{
		NamespaceFormat: keyspace.Version, AcceptGraphMutations: true,
		FromSeqPerOrigin: map[string]uint64{hex.EncodeToString(donorOrigin[:]): warm.Author.LastSeq + 1},
	}))
	if err != nil {
		t.Fatal(err)
	}
	if gap.Receive() {
		_ = gap.Close()
		t.Fatal("donor unexpectedly retained the predecessor checkpoint")
	}
	gapErr := gap.Err()
	missing, statusErr := replicationstatus.IsRetainedHistoryMissing(gapErr)
	if closeErr := gap.Close(); !missing || statusErr != nil || closeErr != nil {
		t.Fatalf("expected typed retained history loss: %v, %v, %v", gapErr, statusErr, closeErr)
	}
	latest := fmt.Sprintf("%s%04d", prefix, shape.vertices-1)
	var installed uint64
	waitLifecycle(t, ctx, "signed native install while exports retain predecessor", func() (bool, error) {
		// Exercise the actual public read path while the peer's install is active.
		if ok, err := lifecycleHasVertex(ctx, clients[target], latest, strconv.Itoa(shape.vertices-1)); !ok || err != nil {
			return false, err
		}
		view, err := receiver.runtime.GraphStore().Read()
		if err != nil {
			return false, err
		}
		installed = view.Lineage()
		if err := view.Close(); err != nil {
			return false, err
		}
		graph, _ := receiver.runtime.TarpStorageObservations()
		return installed > lineage && graph.GraphRetiredReadViews >= 2 && graph.GraphSnapshotGenerationReservations == 1 &&
			lifecycleSnapshotCount(ctx, metricsAddr, fixture.Nodes[donor].Peer) > 0, nil
	})

	waitLifecycle(t, ctx, "selected marker and preserved local write", func() (bool, error) {
		if ok, err := lifecycleHasVertex(ctx, clients[target], marker, "selected"); !ok || err != nil {
			return false, err
		}
		return lifecycleHasVertex(ctx, clients[target], "local/original", "acknowledged before install")
	})
	finishOld := streams[0]
	if !finishOld.Receive() || !bytes.Equal(finishOld.Msg().GetVertex().GetBytes(), wide) ||
		!finishOld.Receive() || finishOld.Msg().GetVertex().GetKey() != marker || finishOld.Msg().GetVertex().GetString_() != "predecessor" {
		t.Fatal("held public export changed its graph view across installation", finishOld.Err())
	}
	if shape.sources > 0 {
		if !finishOld.Receive() || !lifecycleEdgeMatches(finishOld.Msg().GetEdge(), lifecycleSourceWeight(0)) {
			t.Fatal("held public export changed its predecessor Edge fold", finishOld.Err())
		}
	}
	if finishOld.Receive() || finishOld.Err() != nil {
		t.Fatal("held public export changed its terminal predecessor records", finishOld.Err())
	}
	cancels[1]()
	_ = streams[1].Close()
	waitLifecycle(t, ctx, "release the old generations and all export reservations", func() (bool, error) {
		logical, _, bytes, _ := receiver.runtime.ExportWorkSample()
		graph, _ := receiver.runtime.TarpStorageObservations()
		return logical == 0 && bytes == 0 && graph.GraphRetiredReadViews == 0 && graph.GraphSnapshotGenerationReservations == 0, nil
	})
	putLifecycleVertices(t, ctx, clients[donor], lifecycleVertex("tail/later", "new signed donor Original"))
	waitLifecycle(t, ctx, "normal signed tail after install", func() (bool, error) {
		return lifecycleHasVertex(ctx, clients[target], "tail/later", "new signed donor Original")
	})
	selected, _ := lifecycleGraphWitness(t, receiver)
	if selected.Generation <= predecessor.Generation || selected.Author != predecessor.Author ||
		selected.LocalOriginalDigest != predecessor.LocalOriginalDigest {
		t.Fatal("selected Graph did not preserve the exact local Origin and Original")
	}
	sample := finishMeasure()
	verifyLifecycleSeed(t, ctx, clients[target], prefix, shape.vertices)
	if shape.sources > 0 {
		verifyLifecycleSourceFold(t, ctx, clients[target], shape.sources)
		verifyLifecycleSources(t, ctx, receiver, shape.sources)
	}
	if shape.vertexFloors > 0 {
		if got := lifecycleVertexFloorDigest(t, ctx, receiver, shape.vertexFloors); got != floors {
			t.Fatal("signed Snapshot changed the exact Vertex floors")
		}
		verifyLifecycleFloorVisibility(t, ctx, clients[target])
	}
	g, search := receiver.runtime.TarpStorageObservations()
	if g.BTreeMemoryBudgetBytes != 4<<20 || g.Engine.ValueCache.LimitBytes != 40<<20 ||
		search.BTreeMemoryBudgetBytes != 4<<20 || search.Engine.ValueCache.LimitBytes != 8<<20 ||
		sample.GraphValueCache > 40<<20 || sample.SearchValueCache > 8<<20 ||
		sample.AccountedScratch > 128<<20 || sample.ReadSamples < 2 {
		t.Fatalf("effective lifecycle budgets or samples differ: graph=%+v search=%+v peak=%+v", g, search, sample)
	}
	stopTarget()
	if shape.sources > 0 || shape.vertexFloors > 0 {
		cold, cleanup := open(target, nil)
		cleanup = sync.OnceFunc(cleanup)
		t.Cleanup(cleanup)
		// Verify the reopened disk before the App starts any reconciliation.
		if shape.sources > 0 {
			verifyLifecycleSources(t, ctx, cold, shape.sources)
		}
		if shape.vertexFloors > 0 {
			if got := lifecycleVertexFloorDigest(t, ctx, cold, shape.vertexFloors); got != floors {
				t.Fatal("ordinary restart changed the selected Vertex floors")
			}
		}
		coldCut, _ := lifecycleGraphWitness(t, cold)
		if coldCut != selected {
			t.Fatal("ordinary restart opened a different selected Graph/Original cut")
		}
		closeCold := serve(target, cold, cleanup)
		waitLifecycleHealth(t, ctx, public, fixture.Nodes[target].Public)
		if shape.sources > 0 {
			verifyLifecycleSourceFold(t, ctx, clients[target], shape.sources)
		}
		if shape.vertexFloors > 0 {
			verifyLifecycleFloorVisibility(t, ctx, clients[target])
		}
		closeCold()
	}
	stopSpare()
	stopDonor()
	after := readFunctionalAuthorCustody(t, fixture.Nodes[target].Environment)
	if after.Phase != authorcustody.Active || after.Pending != nil || after.Recovery != nil ||
		after.Epoch != before.Epoch || after.Identity != before.Identity || after.Identity.Origin != predecessor.NodeID ||
		after.Acknowledged.Origin.LastSeq != predecessor.Author.LastSeq || after.Acknowledged.Original != predecessor.LocalOriginalDigest {
		t.Fatal("selected target lost its settled D4 identity, epoch or independent custody")
	}
	report, err := json.Marshal(sample)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("LIFECYCLE_OVERLAP_PASS %s predecessor=%d installed=%d exportReserved=%d relay=%d donorRelayAdvance=%d donorOriginAdvance=%d spool=134217728 frame=%d vertices=%d sources=%d vertexFloors=%d peak=%s",
		shape.name, lineage, installed, reserved, relay, donorCut.LocalSeq-warm.LocalSeq, donorCut.Author.LastSeq-warm.Author.LastSeq,
		frameBytes, shape.vertices, shape.sources, shape.vertexFloors, report)
}

const lifecycleFloorPrefix = "causal/"

func lifecycleFloorKey(index int) string {
	return fmt.Sprintf("%s%04d", lifecycleFloorPrefix, index)
}

func verifyLifecycleFloorVisibility(t *testing.T, ctx context.Context, client graphv1connect.LanternServiceClient) {
	t.Helper()
	count, err := client.CountVerticesByPrefix(ctx, connect.NewRequest(&pb.CountVerticesByPrefixRequest{Prefix: lifecycleFloorPrefix}))
	if err != nil || count.Msg.GetCount() != 0 {
		t.Fatalf("retained causal floors became visible Vertices: %v, %v", count, err)
	}
}

func lifecycleVertexFloorDigest(t *testing.T, ctx context.Context, app *App, want int) [32]byte {
	t.Helper()
	rows, err := graphstore.NewRows(tarp.StringCodec{}, tarp.BytesCodec{})
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.New()
	count := 0
	now := time.Now()
	if err := app.runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		for entry, err := range rows.FloorsOfKind(ctx, view.Snapshot, view.Generation, graphstore.VertexTombstone) {
			if err != nil {
				return err
			}
			floor := entry.Floor
			if count >= want || entry.Key.Key != keyspace.DataPrefix+lifecycleFloorKey(count) ||
				floor.HLC == (hlc.Timestamp{}) || !now.Before(floor.Expiration) {
				return fmt.Errorf("unexpected retained Vertex floor %d: %+v", count, entry)
			}
			var raw [36]byte
			binary.BigEndian.PutUint64(raw[:8], uint64(floor.HLC.WallNs))
			binary.BigEndian.PutUint32(raw[8:12], floor.HLC.Logical)
			copy(raw[12:28], floor.HLC.NodeID[:])
			binary.BigEndian.PutUint64(raw[28:], uint64(floor.Expiration.UnixNano()))
			_, _ = digest.Write(raw[:])
			count++
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if count != want {
		t.Fatalf("retained Vertex floor count = %d, want %d", count, want)
	}
	return [32]byte(digest.Sum(nil))
}

const (
	lifecycleSourceTail = "hold/0-start"
	lifecycleSourceHead = "hold/2-marker"
)

func lifecycleSourceID(index int) graphstore.SourceID {
	var id graphstore.SourceID
	id.ContribID[0] = 0x52
	binary.BigEndian.PutUint64(id.ContribID[16:], uint64(index+1))
	return id
}

func lifecycleSourceWeight(index int) float32 {
	return [...]float32{1 << 24, 1, -(1 << 24), 2}[index%4]
}

func addLifecycleSources(t *testing.T, ctx context.Context, client graphv1connect.LanternServiceClient, first, end int) {
	t.Helper()
	request := &pb.AddEdgesRequest{
		Edges: make([]*pb.Edge, end-first), ContribIds: make([][]byte, end-first),
	}
	for i := range request.Edges {
		index := first + i
		id := lifecycleSourceID(index)
		request.ContribIds[i] = id.ContribID[:]
		request.Edges[i] = &pb.Edge{Tail: lifecycleSourceTail, Head: lifecycleSourceHead, Weight: lifecycleSourceWeight(index)}
	}
	response, err := client.AddEdges(ctx, connect.NewRequest(request))
	if err != nil || response.Msg.GetWritten() != int32(len(request.Edges)) {
		t.Fatal("AddEdges did not acknowledge every explicit Source", response, err)
	}
}

func lifecycleEdgeMatches(edge *pb.Edge, want float32) bool {
	return edge.GetTail() == lifecycleSourceTail && edge.GetHead() == lifecycleSourceHead &&
		math.Float32bits(edge.GetWeight()) == math.Float32bits(want) && edge.GetExpiration() == nil
}

func lifecycleHasEdge(ctx context.Context, client graphv1connect.LanternServiceClient, want float32) (bool, error) {
	response, err := client.GetEdge(ctx, connect.NewRequest(&pb.GetEdgeRequest{Tail: lifecycleSourceTail, Head: lifecycleSourceHead}))
	if connect.CodeOf(err) == connect.CodeNotFound {
		return false, nil
	}
	return err == nil && lifecycleEdgeMatches(response.Msg.GetEdge(), want), err
}

func verifyLifecycleSourceFold(t *testing.T, ctx context.Context, client graphv1connect.LanternServiceClient, count int) {
	t.Helper()
	var want float32
	for i := range count {
		want += lifecycleSourceWeight(i)
	}
	if ok, err := lifecycleHasEdge(ctx, client, want); !ok || err != nil {
		t.Fatalf("selected public Edge did not expose the exact float32 fold %08x: %v", math.Float32bits(want), err)
	}
}

func verifyLifecycleSources(t *testing.T, ctx context.Context, app *App, want int) {
	t.Helper()
	rows, err := graphstore.NewRows[string, []byte](tarp.StringCodec{}, tarp.BytesCodec{})
	if err != nil {
		t.Fatal(err)
	}
	tail, err := keyspace.LogicalKey(lifecycleSourceTail).Encode()
	if err != nil {
		t.Fatal(err)
	}
	head, err := keyspace.LogicalKey(lifecycleSourceHead).Encode()
	if err != nil {
		t.Fatal(err)
	}
	key := graphstore.EdgeKey[string]{Tail: string(tail), Head: string(head)}
	var count int
	err = app.runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		edge, found, err := rows.GetEdge(view.Snapshot, view.Generation, key)
		if !found || err != nil {
			return fmt.Errorf("selected Edge present=%t: %v", found, err)
		}
		return rows.VisitOrderedEdgeSources(ctx, view, key, edge, func(id graphstore.SourceID, source graphstore.Source) error {
			if count >= want || id != lifecycleSourceID(count) || math.Float32bits(source.Weight) != math.Float32bits(lifecycleSourceWeight(count)) ||
				source.HLC == (hlc.Timestamp{}) || !source.Expiration.IsZero() || source.DerivedAggregate {
				return fmt.Errorf("unexpected selected Source %d: %v %v", count, id, source)
			}
			count++
			return nil
		})
	})
	if err != nil || count != want {
		t.Fatalf("selected ordered Sources = %d/%d: %v", count, want, err)
	}
}

func verifyLifecycleSeed(t *testing.T, ctx context.Context, client graphv1connect.LanternServiceClient, prefix string, want int) {
	t.Helper()
	stream, err := client.BackupSnapshot(ctx, connect.NewRequest(&pb.BackupSnapshotRequest{VertexPrefix: prefix}))
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	count := 0
	for stream.Receive() {
		vertex := stream.Msg().GetVertex()
		if count >= want || vertex.GetKey() != fmt.Sprintf("%s%04d", prefix, count) || vertex.GetString_() != strconv.Itoa(count) {
			t.Fatalf("selected export does not match the seed at row %d: %v", count, vertex)
		}
		count++
	}
	if count != want || stream.Err() != nil {
		t.Fatalf("selected export returned %d/%d rows: %v", count, want, stream.Err())
	}
}

func lifecycleGraphWitness(t *testing.T, app *App) (dataruntime.TarpBackupWitness, uint64) {
	t.Helper()
	view, err := app.runtime.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	witness, err := app.runtime.TarpBackupWitness(view.Snapshot, view.Generation)
	if err = errors.Join(err, view.Close()); err != nil {
		t.Fatal(err)
	}
	return witness, view.Lineage()
}

func lifecycleHTTPClient(t *testing.T, roots *x509.CertPool, streamWindow int) *http.Client {
	t.Helper()
	protocols := new(http.Protocols)
	protocols.SetHTTP2(true)
	transport := &http.Transport{
		Protocols:       protocols,
		TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13},
		HTTP2:           &http.HTTP2Config{MaxReceiveBufferPerStream: streamWindow},
	}
	t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{Transport: transport}
}

func lifecycleVertex(key, value string) *pb.Vertex {
	return &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: value}}
}

func putLifecycleVertices(t *testing.T, ctx context.Context, client graphv1connect.LanternServiceClient, vertices ...*pb.Vertex) {
	t.Helper()
	response, err := client.PutVertices(ctx, connect.NewRequest(&pb.PutVerticesRequest{Vertices: vertices}))
	if err != nil || len(response.Msg.GetOutcomes()) != len(vertices) {
		t.Fatal("PutVertices", response, err)
	}
	for _, outcome := range response.Msg.GetOutcomes() {
		if outcome != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
			t.Fatal("PutVertices did not acknowledge its exact live result", outcome)
		}
	}
}

func lifecycleHasVertex(ctx context.Context, client graphv1connect.LanternServiceClient, key, value string) (bool, error) {
	rpc, stop := context.WithTimeout(ctx, 300*time.Millisecond)
	defer stop()
	response, err := client.GetVertex(rpc, connect.NewRequest(&pb.GetVertexRequest{Key: key}))
	if err != nil {
		switch connect.CodeOf(err) {
		case connect.CodeNotFound, connect.CodeUnavailable, connect.CodeDeadlineExceeded, connect.CodeResourceExhausted:
			return false, nil
		case connect.CodeFailedPrecondition:
			if gapped, detailErr := replicationstatus.IsPublicationFault(err); gapped && detailErr == nil {
				return false, nil
			}
		}
		return false, err
	}
	return response.Msg.GetVertex().GetString_() == value, nil
}

func waitLifecycleHealth(t *testing.T, ctx context.Context, client *http.Client, origin string) {
	t.Helper()
	waitLifecycle(t, ctx, "strict Health on "+origin, func() (bool, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, origin+"/grpc.health.v1.Health/Check", strings.NewReader("{}"))
		if err != nil {
			return false, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Connect-Protocol-Version", "1")
		response, err := client.Do(req)
		if err != nil {
			return false, nil
		}
		defer response.Body.Close()
		var reply struct {
			Status string `json:"status"`
		}
		return response.StatusCode == http.StatusOK && json.NewDecoder(io.LimitReader(response.Body, 8192)).Decode(&reply) == nil &&
			reply.Status == "SERVING_STATUS_SERVING", nil
	})
}

func waitLifecycle(t *testing.T, ctx context.Context, phase string, ready func() (bool, error)) {
	t.Helper()
	wait, stop := context.WithTimeout(ctx, 7*time.Second)
	defer stop()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		ok, err := ready()
		if err != nil {
			t.Fatalf("%s: %v", phase, err)
		}
		if ok {
			return
		}
		select {
		case <-wait.Done():
			t.Fatalf("%s: %v", phase, wait.Err())
		case <-ticker.C:
		}
	}
}

type lifecycleOverlapPeak struct {
	ReadSamples, HeapObjects, RSS, CgroupAnon, CgroupFile uint64
	GraphValueCache, SearchValueCache, AccountedScratch   uint64
}

func measureLifecycleOverlap(app *App) func() lifecycleOverlapPeak {
	stop := make(chan struct{})
	result := make(chan lifecycleOverlapPeak, 1)
	go func() {
		var peak lifecycleOverlapPeak
		heap := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
		sample := func() {
			metrics.Read(heap)
			peak.HeapObjects = max(peak.HeapObjects, heap[0].Value.Uint64())
			peak.RSS = max(peak.RSS, lifecycleCounter("/proc/self/status", "VmRSS:")*1024)
			peak.CgroupAnon = max(peak.CgroupAnon, lifecycleCounter("/sys/fs/cgroup/memory.stat", "anon"))
			peak.CgroupFile = max(peak.CgroupFile, lifecycleCounter("/sys/fs/cgroup/memory.stat", "file"))
			graph, search := app.runtime.TarpStorageObservations()
			peak.GraphValueCache = max(peak.GraphValueCache, graph.Engine.ValueCache.UsedBytes)
			peak.SearchValueCache = max(peak.SearchValueCache, search.Engine.ValueCache.UsedBytes)
			peak.AccountedScratch = max(peak.AccountedScratch, graph.GraphScratchVolumeAccountedBytes)
			peak.ReadSamples++
		}
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		sample()
		for {
			select {
			case <-ticker.C:
				sample()
			case <-stop:
				sample()
				result <- peak
				return
			}
		}
	}()
	return sync.OnceValue(func() lifecycleOverlapPeak {
		close(stop)
		return <-result
	})
}

func lifecycleCounter(path, key string) uint64 {
	raw, _ := os.ReadFile(path)
	for line := range strings.SplitSeq(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == key {
			value, _ := strconv.ParseUint(fields[1], 10, 64)
			return value
		}
	}
	return 0
}

func lifecycleSnapshotCount(ctx context.Context, metricsAddr, donor string) uint64 {
	read, stop := context.WithTimeout(ctx, 300*time.Millisecond)
	defer stop()
	req, err := http.NewRequestWithContext(read, http.MethodGet, "http://"+metricsAddr+"/metrics", nil)
	if err != nil {
		return 0
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0
	}
	defer res.Body.Close()
	const limit = 1 << 20
	payload, err := io.ReadAll(io.LimitReader(res.Body, limit))
	if err != nil || len(payload) == limit || res.StatusCode != http.StatusOK {
		return 0
	}
	prefix := fmt.Sprintf("lantern_snapshot_replayed_total{peer=%q} ", donor)
	for line := range strings.SplitSeq(string(payload), "\n") {
		if count, ok := strings.CutPrefix(line, prefix); ok {
			value, _ := strconv.ParseUint(count, 10, 64)
			return value
		}
	}
	return 0
}
