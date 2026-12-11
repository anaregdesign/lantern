//go:build lantern_test_time

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/metrics"
	"strconv"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
	"github.com/anaregdesign/lantern/server/cmd/commandenv"
	"github.com/anaregdesign/lantern/server/internal/authorcustody"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/internal/envconfig"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/listenerlaunch"
	"github.com/anaregdesign/lantern/server/internal/security"
	"google.golang.org/protobuf/proto"
)

const (
	enrolledReceiptChild  = "enrolled-receipt-lifecycle-child"
	enrolledReceiptWidth  = 16
	enrolledReceiptGroups = 16
	enrolledReceiptRelay  = 8
	enrolledReceiptPrefix = "receipt-scale/"
)

type enrolledReceiptFixture struct {
	CAFile    string `json:"ca_file"`
	TokenFile string `json:"token_file"`
	Nodes     []struct {
		Public      string            `json:"public_origin"`
		StartupFile string            `json:"startup_file"`
		Environment map[string]string `json:"environment"`
	} `json:"nodes"`
}

type enrolledReceiptOracle struct {
	Issued                      time.Time
	Cut                         dataruntime.TarpBackupWitness
	StatusDigest                [sha256.Size]byte
	Custody                     authorcustody.Epoch
	RelayAdvance, OriginAdvance uint64
}

// Both phases use the installed enrolled OIDC App and its guarded wire. The
// fresh measurement process has no Go heap from Receipt admission or fixture
// setup. This singleton cell measures cold startup and serving overlap.
func TestOIDCEnrolledReceiptLifecycleScale(t *testing.T) {
	if args := os.Args; len(args) >= 5 && args[len(args)-4] == enrolledReceiptChild {
		phase, dir := args[len(args)-3], args[len(args)-2]
		count, err := strconv.Atoi(args[len(args)-1])
		if err != nil || !filepath.IsAbs(dir) || count != enrolledReceiptWidth && count != enrolledReceiptWidth*enrolledReceiptGroups {
			t.Fatal("invalid enrolled Receipt measurement child inputs")
		}
		runEnrolledReceiptLifecyclePhase(t, phase, dir, count)
		return
	}
	if os.Getenv("LANTERN_TEST_LIFECYCLE_SCALE") != "1" {
		t.Skip("set LANTERN_TEST_LIFECYCLE_SCALE=1 to run the lifecycle cells")
	}
	if !security.NativeWorkloadTimeTarget() {
		t.Fatal("the controlled lifecycle App requires an eligible native target")
	}
	for _, count := range []int{enrolledReceiptWidth, enrolledReceiptWidth * enrolledReceiptGroups} {
		t.Run(fmt.Sprintf("receipt-%d", count), func(t *testing.T) {
			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			prepareEnrolledReceiptLifecycle(t, exe, dir)
			for _, phase := range []string{"seed", "cold"} {
				ctx, cancel := context.WithTimeout(t.Context(), 80*time.Second)
				cmd := exec.CommandContext(ctx, exe, "-test.run=^TestOIDCEnrolledReceiptLifecycleScale$", "-test.v", "-test.count=1",
					"-test.timeout=75s", "--", enrolledReceiptChild, phase, dir, strconv.Itoa(count))
				cmd.Env = commandenv.ForChild(nil)
				cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
				err := cmd.Run()
				cancel()
				if err != nil {
					t.Fatalf("%s enrolled Receipt phase: %v", phase, err)
				}
			}
		})
	}
}

func prepareEnrolledReceiptLifecycle(t *testing.T, exe, dir string) {
	t.Helper()
	launch, err := listenerlaunch.Reserve(t.Context(), true)
	if err != nil {
		t.Fatal(err)
	}
	defer launch.Close()
	public, peer := launch.Addresses()
	_, publicPort, _ := net.SplitHostPort(public)
	_, peerPort, _ := net.SplitHostPort(peer)
	binary := os.Getenv("LANTERN_TEST_LIFECYCLE_AUTHFIXTURE")
	provisioner := os.Getenv("LANTERN_TEST_LIFECYCLE_AUTHORITY_PROVISIONER")
	if binary == "" {
		binary = filepath.Join(dir, "authfixture")
		build := exec.CommandContext(t.Context(), "go", "build", "-o", binary, "./server/cmd/authfixture")
		build.Dir = "../.."
		if raw, err := build.CombinedOutput(); err != nil {
			t.Fatalf("build authfixture: %v: %s", err, raw)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 115*time.Second)
	defer cancel()
	material := filepath.Join(dir, "material")
	args := []string{"-directory", material, "-mode", "oidc", "-receipt", "-public-ports", publicPort,
		"-peer-ports", peerPort, "-bootstrap-data-authors", exe}
	if provisioner != "" {
		args = append(args, "-authority-provisioner", provisioner)
	}
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Env = commandenv.ForChild(nil)
	raw, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			t.Fatalf("prepare enrolled Receipt App: %v: %s", err, exit.Stderr)
		}
		t.Fatal(err)
	}
	var f enrolledReceiptFixture
	if err := json.Unmarshal(raw, &f); err != nil || len(f.Nodes) != 1 ||
		f.Nodes[0].Environment[envconfig.ReceiptMode.Key()] != "restart" ||
		f.Nodes[0].Environment[envconfig.DataAuthorGenesisCertificateFile.Key()] == "" {
		t.Fatal("invalid prepared OIDC Receipt fixture", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "fixture.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
}

func runEnrolledReceiptLifecyclePhase(t *testing.T, phase, dir string, count int) {
	t.Helper()
	var f enrolledReceiptFixture
	readEnrolledReceiptJSON(t, filepath.Join(dir, "fixture.json"), &f)
	if len(f.Nodes) != 1 || phase != "seed" && phase != "cold" {
		t.Fatal("expected one enrolled Receipt App and a known phase")
	}
	node := f.Nodes[0]
	startup, err := os.ReadFile(node.StartupFile)
	if err != nil {
		t.Fatal(err)
	}
	env := node.Environment
	env["LANTERN_SECURITY_CONFIG_JSON"] = string(startup)
	env["LANTERN_DRAIN_DELAY_SECONDS"] = "0"
	env["LANTERN_BACKUP_ENABLED"] = "false"
	env["LANTERN_BACKUP_RESTORE_ON_START"] = "false"
	env["LANTERN_BACKUP_SNAPSHOT_MAX_LIFETIME"] = "25s"
	env["LANTERN_GRAPH_TARP_BTREE_MEMORY_BUDGET_BYTES"] = "4194304"
	env["LANTERN_GRAPH_TARP_VALUE_CACHE_BUDGET_BYTES"] = "41943040"
	env["LANTERN_SEARCH_TARP_BTREE_MEMORY_BUDGET_BYTES"] = "4194304"
	env["LANTERN_SEARCH_TARP_VALUE_CACHE_BUDGET_BYTES"] = "8388608"
	env["LANTERN_STORAGE_VOLUME_BUDGET_BYTES"] = "134217728"
	env["LANTERN_MAX_BATCH_SIZE"] = strconv.Itoa(enrolledReceiptWidth)
	env["LANTERN_MAX_CONCURRENT_STREAMS"] = "16"
	env["LANTERN_MUTATION_LOG_CAPACITY"] = strconv.Itoa(enrolledReceiptRelay)
	if phase == "cold" {
		delete(env, envconfig.DataAuthorGenesisCertificateFile.Key())
		delete(env, envconfig.DataAuthorGenesisRosterFile.Key())
	}
	if err := commandenv.ReplaceLantern(commandenv.ForChild(env)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	finishStartup := measureEnrolledReceiptStartup()
	defer finishStartup()
	app, cleanup, err := initializeAppWithListeners(ctx, nil)
	startupPeak := finishStartup()
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if coverage := app.runtime.LiveSnapshotCoverage(); coverage == nil || coverage.Epoch() != 1 || !app.runtime.ReceiptsEnabled() ||
		app.cfg.Receipts.MaxEntries != 512 || app.cfg.Receipts.MaxBytes != 4<<20 || app.cfg.MutationLog.Capacity != enrolledReceiptRelay {
		t.Fatal("ordinary App did not certify the authored D4 Receipt profile with the fixed budgets")
	}
	var oracle enrolledReceiptOracle
	oracleFile := filepath.Join(dir, "oracle.json")
	before, _ := lifecycleGraphWitness(t, app)
	if phase == "cold" {
		readEnrolledReceiptJSON(t, oracleFile, &oracle)
		reopened := before
		reopened.ReceiptHighWaterMillis = oracle.Cut.ReceiptHighWaterMillis
		if reopened != oracle.Cut || before.ReceiptHighWaterMillis < oracle.Cut.ReceiptHighWaterMillis || before.ReceiptCount != uint64(count) {
			t.Fatalf("cold App selected a different signed cut before workers: durable=%+v opened=%+v", oracle.Cut, before)
		}
	}
	var tokens []string
	readEnrolledReceiptJSON(t, f.TokenFile, &tokens)
	if len(tokens) != 1 || tokens[0] == "" {
		t.Fatal("invalid enrolled Receipt machine identity")
	}
	token := tokens[0]
	ca, err := os.ReadFile(f.CAFile)
	roots := x509.NewCertPool()
	if err != nil || !roots.AppendCertsFromPEM(ca) {
		t.Fatal("invalid cohort public CA", err)
	}
	client := lifecycleHTTPClient(t, roots, 0)
	rpc := graphv1connect.NewLanternServiceClient(client, node.Public)
	run, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- app.Run(run) }()
	closeApp := sync.OnceFunc(func() {
		stop()
		select {
		case err := <-done:
			if err != nil {
				t.Error("Receipt App drain:", err)
			}
		case <-time.After(7 * time.Second):
			t.Error("Receipt App did not finish its ordinary drain")
		}
	})
	defer closeApp()
	waitLifecycleHealth(t, ctx, client, node.Public)

	capability, err := rpc.GetReceiptCapability(ctx, enrolledReceiptRequest(token, &pb.GetReceiptCapabilityRequest{}))
	if err != nil || !capability.Msg.GetEnabled() || !bytes.Equal(capability.Msg.GetPolicy().GetDeploymentEpoch(), before.ReceiptEpoch[:]) ||
		!bytes.Equal(capability.Msg.GetEndpoint().GetGeneration(), before.ReceiptGeneration[:]) ||
		!bytes.Equal(capability.Msg.GetEndpoint().GetNodeId(), before.NodeID[:]) {
		t.Fatal("guarded Receipt capability does not match the installed native cut", err)
	}
	if phase == "seed" {
		oracle.Issued = time.UnixMilli(int64(capability.Msg.GetServerNowUnixMs())).Add(-time.Second)
		seedEnrolledReceiptLifecycle(t, ctx, rpc, token, capability.Msg.GetEndpoint(), before.ReceiptEpoch, oracle.Issued, count)
		oracle.StatusDigest = digestEnrolledReceiptStatuses(t, ctx, rpc, token, before.ReceiptEpoch, oracle.Issued, count, count/enrolledReceiptWidth)
		closeApp()
		custody := readFunctionalAuthorCustody(t, env)
		oracle.Custody = custody.Epoch
		db, err := graphstore.OpenExisting(ctx, env[envconfig.DataDir.Key()], before.NodeID)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if err := db.WithReadView(func(view *graphstore.ReadView) error {
			var err error
			oracle.Cut, err = dataruntime.ReadTarpBackupWitness(ctx, before.NodeID, view.Generation, view.Snapshot, keyspace.Version)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		oracle.RelayAdvance = oracle.Cut.LocalSeq - before.LocalSeq
		oracle.OriginAdvance = oracle.Cut.Author.LastSeq - before.Author.LastSeq
		if oracle.Cut.ReceiptCount != uint64(count) || oracle.Cut.ReceiptRetiredCount != 0 ||
			oracle.OriginAdvance != enrolledReceiptGroups+enrolledReceiptRelay+1 ||
			oracle.RelayAdvance != enrolledReceiptGroups+enrolledReceiptRelay+1 || oracle.Cut.OriginCount != 1 ||
			custody.Phase != authorcustody.Active || custody.Pending != nil || custody.Recovery != nil ||
			custody.Acknowledged.Original != oracle.Cut.LocalOriginalDigest || custody.Epoch.Number != 1 {
			t.Fatalf("unexpected seeded Receipt/custody cut: receipt=%d retired=%d Relay advance=%d Origin advance=%d count=%d",
				oracle.Cut.ReceiptCount, oracle.Cut.ReceiptRetiredCount, oracle.RelayAdvance, oracle.OriginAdvance, oracle.Cut.OriginCount)
		}
		raw, err := json.Marshal(oracle)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(oracleFile, raw, 0600); err != nil {
			t.Fatal(err)
		}
		return
	}
	finishServing := measureLifecycleOverlap(app)
	defer finishServing()
	blocked := graphv1connect.NewLanternServiceClient(lifecycleHTTPClient(t, roots, 1024), node.Public)
	verifyEnrolledReceiptOverlap(t, ctx, app, rpc, blocked, token, oracle, count)
	servingPeak := finishServing()
	graph, search := app.runtime.TarpStorageObservations()
	if graph.BTreeMemoryBudgetBytes != 4<<20 || graph.Engine.ValueCache.LimitBytes != 40<<20 ||
		search.BTreeMemoryBudgetBytes != 4<<20 || search.Engine.ValueCache.LimitBytes != 8<<20 ||
		servingPeak.GraphValueCache > 40<<20 || servingPeak.SearchValueCache > 8<<20 || servingPeak.AccountedScratch > 128<<20 ||
		startupPeak.ReadSamples == 0 || servingPeak.ReadSamples < 2 {
		t.Fatalf("effective cold Receipt budgets drifted: graph=%+v search=%+v peak=%+v", graph, search, servingPeak)
	}
	closeApp()
	custody := readFunctionalAuthorCustody(t, env)
	if custody.Epoch != oracle.Custody || custody.Acknowledged.Original != before.LocalOriginalDigest ||
		custody.Phase != authorcustody.Active || custody.Pending != nil || custody.Recovery != nil {
		t.Fatal("cold Receipt App changed durable author authority or its acknowledged Original")
	}
	startupRaw, _ := json.Marshal(startupPeak)
	servingRaw, _ := json.Marshal(servingPeak)
	t.Logf("LIFECYCLE_OVERLAP_PASS receipt-%d receipts=%d relay=%d relayAdvance=%d originAdvance=%d startup=%s peak=%s",
		count, before.ReceiptCount, enrolledReceiptRelay, oracle.RelayAdvance, oracle.OriginAdvance, startupRaw, servingRaw)
}

func readEnrolledReceiptJSON(t *testing.T, path string, value any) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, value); err != nil {
		t.Fatal(err)
	}
}

func enrolledReceiptRequest[M any](token string, body *M) *connect.Request[M] {
	req := connect.NewRequest(body)
	req.Header().Set("Authorization", "Bearer "+token)
	return req
}

func enrolledReceiptIDs(t *testing.T, epoch mutationreceipt.Epoch, issued time.Time, first int) [][]byte {
	t.Helper()
	ids := make([][]byte, enrolledReceiptWidth)
	for i := range ids {
		var nonce [24]byte
		binary.BigEndian.PutUint64(nonce[:], uint64(first+i+1))
		id, err := mutationreceipt.NewID(epoch, issued, nonce)
		if err != nil {
			t.Fatal(err)
		}
		ids[i] = id.Bytes()
	}
	return ids
}

func seedEnrolledReceiptLifecycle(t *testing.T, ctx context.Context, rpc graphv1connect.LanternServiceClient, token string,
	endpoint *pb.ReceiptEndpoint, epoch mutationreceipt.Epoch, issued time.Time, count int) {
	t.Helper()
	put := func(request *pb.PutVerticesRequest) {
		got, err := rpc.PutVertices(ctx, enrolledReceiptRequest(token, request))
		if err != nil || len(got.Msg.GetOutcomes()) != len(request.Vertices) {
			t.Fatal("protected Receipt fixture PutVertices failed:", err)
		}
		for _, result := range got.Msg.GetOutcomes() {
			if result != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
				t.Fatal("unexpected exact Put result", result)
			}
		}
	}
	for group := range enrolledReceiptGroups {
		request := &pb.PutVerticesRequest{Vertices: make([]*pb.Vertex, enrolledReceiptWidth)}
		for i := range request.Vertices {
			request.Vertices[i] = lifecycleVertex(enrolledReceiptPrefix+fmt.Sprintf("row-%02d", i), fmt.Sprintf("%02d/%02d", group, i))
		}
		if group*enrolledReceiptWidth < count {
			call := [16]byte{byte(group + 1)}
			request.ReceiptContext = &pb.MutationReceiptContext{
				OperationIds: enrolledReceiptIDs(t, epoch, issued, group*enrolledReceiptWidth), LogicalCallId: call[:], Endpoint: endpoint,
			}
		}
		put(request)
	}
	// Both cells leave the same receipt-less live suffix, independent of
	// the accepted result history. The wide valid row stalls real HTTP/2.
	wide := make([]byte, 4<<10)
	random := rand.New(rand.NewPCG(1, 2))
	for i := range wide {
		wide[i] = byte(random.Uint32())
	}
	put(&pb.PutVerticesRequest{Vertices: []*pb.Vertex{
		lifecycleVertex(enrolledReceiptPrefix+"hold/0", "first export frame"),
		{Key: enrolledReceiptPrefix + "hold/1", Value: &pb.Vertex_Bytes{Bytes: wide}},
	}})
	for i := range enrolledReceiptRelay {
		put(&pb.PutVerticesRequest{Vertices: []*pb.Vertex{lifecycleVertex(enrolledReceiptPrefix+"hold/2", strconv.Itoa(i))}})
	}
}

func digestEnrolledReceiptStatuses(t *testing.T, ctx context.Context, rpc graphv1connect.LanternServiceClient,
	token string, epoch mutationreceipt.Epoch, issued time.Time, count, probes int) [sha256.Size]byte {
	t.Helper()
	digest := sha256.New()
	groups := count / enrolledReceiptWidth
	var firstBatch [sha256.Size]byte
	for probe := range probes {
		first := probe % groups * enrolledReceiptWidth
		ids := enrolledReceiptIDs(t, epoch, issued, first)
		got, err := rpc.GetReceiptStatuses(ctx, enrolledReceiptRequest(token, &pb.GetReceiptStatusesRequest{OperationIds: ids}))
		if err != nil || len(got.Msg.GetStatuses()) != len(ids) {
			t.Fatal("protected Receipt status batch failed:", err)
		}
		call := [16]byte{byte(first/enrolledReceiptWidth + 1)}
		for i, status := range got.Msg.GetStatuses() {
			receipt := status.GetReceipt()
			if status.GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED ||
				!bytes.Equal(status.GetOperationId(), ids[i]) || !bytes.Equal(receipt.GetOperationId(), ids[i]) ||
				!bytes.Equal(receipt.GetLogicalCallId(), call[:]) || receipt.GetItemIndex() != uint32(i) ||
				receipt.GetItemCount() != enrolledReceiptWidth || len(receipt.GetIntentSha256()) != sha256.Size ||
				receipt.GetDeadlineUnixMs() != uint64(issued.Add(time.Hour).UnixMilli()) ||
				receipt.GetOriginalResult().GetPutVertexOutcome() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
				t.Fatalf("original Receipt %d does not match its accepted operation", first+i)
			}
		}
		raw, err := proto.MarshalOptions{Deterministic: true}.Marshal(got.Msg)
		if err != nil {
			t.Fatal(err)
		}
		if probe == 0 {
			firstBatch = sha256.Sum256(raw)
		}
		if probe >= groups {
			if sha256.Sum256(raw) != firstBatch {
				t.Fatal("repeated low-width Receipt batch changed")
			}
			continue
		}
		var size [4]byte
		binary.BigEndian.PutUint32(size[:], uint32(len(raw)))
		digest.Write(size[:])
		digest.Write(raw)
	}
	var out [sha256.Size]byte
	copy(out[:], digest.Sum(nil))
	return out
}

func verifyEnrolledReceiptOverlap(t *testing.T, ctx context.Context, app *App, public, blocked graphv1connect.LanternServiceClient,
	token string, oracle enrolledReceiptOracle, count int) {
	t.Helper()
	hold := &pb.BackupSnapshotRequest{VertexPrefix: enrolledReceiptPrefix + "hold/"}
	var streams [2]*connect.ServerStreamForClient[pb.BackupSnapshotResponse]
	var cancels [2]context.CancelFunc
	for i := range streams {
		export, cancel := context.WithCancel(ctx)
		defer cancel()
		cancels[i] = cancel
		stream, err := blocked.BackupSnapshot(export, enrolledReceiptRequest(token, hold))
		if err != nil {
			t.Fatal(err)
		}
		defer stream.Close()
		if !stream.Receive() || stream.Msg().GetVertex().GetKey() != enrolledReceiptPrefix+"hold/0" {
			t.Fatal("protected flow-controlled Backup did not open the selected cut", stream.Err())
		}
		streams[i] = stream
	}
	waitLifecycle(t, ctx, "two protected Backup owners", func() (bool, error) {
		logical, _, reserved, _ := app.runtime.ExportWorkSample()
		graph, _ := app.runtime.TarpStorageObservations()
		return logical == 2 && reserved > 0 && graph.GraphReadViews >= 2, nil
	})
	refused, err := public.BackupSnapshot(ctx, enrolledReceiptRequest(token, hold))
	if err == nil {
		defer refused.Close()
		if refused.Receive() {
			t.Fatal("third protected Backup bypassed the fixed export slots")
		}
		err = refused.Err()
	}
	if connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatal("unexpected refusal for third protected Backup", err)
	}
	if digest := digestEnrolledReceiptStatuses(t, ctx, public, token, oracle.Cut.ReceiptEpoch, oracle.Issued, count, enrolledReceiptGroups); digest != oracle.StatusDigest {
		t.Fatal("cold public Receipt status changed the original protobuf results")
	}
	for i := range enrolledReceiptWidth {
		key := enrolledReceiptPrefix + fmt.Sprintf("row-%02d", i)
		get, err := public.GetVertex(ctx, enrolledReceiptRequest(token, &pb.GetVertexRequest{Key: key}))
		if err != nil || get.Msg.GetVertex().GetString_() != fmt.Sprintf("%02d/%02d", enrolledReceiptGroups-1, i) {
			t.Fatalf("cold Graph value %s changed: %v", key, err)
		}
	}
	for i, stream := range streams {
		cancels[i]()
		_ = stream.Close()
	}
	waitLifecycle(t, ctx, "release blocked protected backups", func() (bool, error) {
		logical, _, reserved, _ := app.runtime.ExportWorkSample()
		return logical == 0 && reserved == 0 && app.runtime.GraphStore().StorageObservation().GraphReadViews == 0, nil
	})
}

func measureEnrolledReceiptStartup() func() lifecycleOverlapPeak {
	done, stop := make(chan lifecycleOverlapPeak, 1), make(chan struct{})
	go func() {
		var peak lifecycleOverlapPeak
		heap := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			metrics.Read(heap)
			peak.HeapObjects = max(peak.HeapObjects, heap[0].Value.Uint64())
			peak.RSS = max(peak.RSS, lifecycleCounter("/proc/self/status", "VmRSS:")*1024)
			peak.CgroupAnon = max(peak.CgroupAnon, lifecycleCounter("/sys/fs/cgroup/memory.stat", "anon"))
			peak.CgroupFile = max(peak.CgroupFile, lifecycleCounter("/sys/fs/cgroup/memory.stat", "file"))
			peak.ReadSamples++
			select {
			case <-ticker.C:
			case <-stop:
				done <- peak
				return
			}
		}
	}()
	return sync.OnceValue(func() lifecycleOverlapPeak {
		close(stop)
		return <-done
	})
}
