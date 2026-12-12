//go:build lantern_test_time

package main

import (
	"bytes"
	"context"
	cryptorand "crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime/metrics"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/mutationlog"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
	"github.com/anaregdesign/lantern/server/backup"
	"github.com/anaregdesign/lantern/server/cmd/commandenv"
	"github.com/anaregdesign/lantern/server/internal/authorcustody"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/internal/envconfig"
	"github.com/anaregdesign/lantern/server/internal/historycoverage"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/listenerlaunch"
	"github.com/anaregdesign/lantern/server/internal/security"
	"github.com/anaregdesign/lantern/server/provider"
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
	CAFile    string                `json:"ca_file"`
	TokenFile string                `json:"token_file"`
	Nodes     []enrolledReceiptNode `json:"nodes"`
}

type enrolledReceiptNode struct {
	Public      string            `json:"public_origin"`
	StartupFile string            `json:"startup_file"`
	Environment map[string]string `json:"environment"`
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
	prepareEnrolledReceiptCohort(t, exe, dir, 1, "")
}

func prepareEnrolledReceiptCohort(t *testing.T, exe, dir string, members int, offlineKey string) {
	t.Helper()
	publicPorts, peerPorts := make([]string, members), make([]string, members)
	for i := range members {
		launch, err := listenerlaunch.Reserve(t.Context(), true)
		if err != nil {
			t.Fatal(err)
		}
		defer launch.Close()
		public, peer := launch.Addresses()
		_, publicPorts[i], _ = net.SplitHostPort(public)
		_, peerPorts[i], _ = net.SplitHostPort(peer)
	}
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
	args := []string{"-directory", material, "-mode", "oidc", "-receipt", "-public-ports", strings.Join(publicPorts, ","),
		"-peer-ports", strings.Join(peerPorts, ","), "-bootstrap-data-authors", exe}
	if offlineKey != "" {
		args = append(args, "-retain-data-author-operator-key", offlineKey)
	}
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
	if err := json.Unmarshal(raw, &f); err != nil || len(f.Nodes) != members ||
		f.Nodes[0].Environment[envconfig.ReceiptMode.Key()] != "restart" ||
		f.Nodes[0].Environment[envconfig.DataAuthorGenesisCertificateFile.Key()] == "" {
		t.Fatal("invalid prepared OIDC Receipt fixture", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "fixture.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
}

func enrolledReceiptAppEnvironment(t *testing.T, node enrolledReceiptNode, genesis bool) map[string]string {
	t.Helper()
	startup, err := os.ReadFile(node.StartupFile)
	if err != nil {
		t.Fatal(err)
	}
	env := maps.Clone(node.Environment)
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
	if !genesis {
		delete(env, envconfig.DataAuthorGenesisCertificateFile.Key())
		delete(env, envconfig.DataAuthorGenesisRosterFile.Key())
	}
	return env
}

func runEnrolledReceiptLifecyclePhase(t *testing.T, phase, dir string, count int) {
	t.Helper()
	var f enrolledReceiptFixture
	readEnrolledReceiptJSON(t, filepath.Join(dir, "fixture.json"), &f)
	if len(f.Nodes) != 1 || phase != "seed" && phase != "cold" {
		t.Fatal("expected one enrolled Receipt App and a known phase")
	}
	node := f.Nodes[0]
	env := enrolledReceiptAppEnvironment(t, node, phase == "seed")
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

const (
	enrolledRetiredReceiptChild = "enrolled-retired-receipt-child"
	enrolledRetiredReceiptNodes = 3
	enrolledRetiredReceiptRows  = 16
	enrolledRetiredScratchBytes = 640 << 20
	enrolledRetiredReceiptKey   = "retired-receipt/vertex-00"
)

type enrolledRetiredReceiptProof struct {
	IDs      [][]byte
	Original [][]byte
	Deadline int64
}

type enrolledRetiredReceiptOracle struct {
	Before           enrolledRetiredReceiptProof
	Live             enrolledRetiredReceiptProof
	Successor        string
	Certificate      [32]byte
	Roster           [32]byte
	AfterMaintenance dataruntime.TarpBackupWitness
}

// Distinct tagged native App processes own the first-start, selected successor,
// ordinary maintenance and final reopen. Only the standalone stopped clock
// fixture supplies a synthetic future Receipt high-water. Its input never
// participates in the signed successor or the App's authorization clock.
func TestOIDCEnrolledRetiredReceiptLifecycle(t *testing.T) {
	if args := os.Args; len(args) >= 5 && args[len(args)-4] == enrolledRetiredReceiptChild {
		phase, dir := args[len(args)-3], args[len(args)-2]
		index, err := strconv.Atoi(args[len(args)-1])
		if err != nil || !filepath.IsAbs(dir) || index < 0 || index >= enrolledRetiredReceiptNodes {
			t.Fatal("invalid retired Receipt lifecycle child")
		}
		runEnrolledRetiredReceiptApp(t, phase, dir, index)
		return
	}
	if os.Getenv("LANTERN_TEST_LIFECYCLE_SCALE") != "1" {
		t.Skip("set LANTERN_TEST_LIFECYCLE_SCALE=1 to run retired Receipt lifecycle")
	}
	if !security.NativeWorkloadTimeTarget() {
		t.Fatal("the controlled lifecycle App requires an eligible native target")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	offline := filepath.Join(dir, "offline")
	if err := os.Mkdir(offline, 0700); err != nil {
		t.Fatal(err)
	}
	offlineKey := filepath.Join(offline, "data-author.key")
	prepareEnrolledReceiptCohort(t, exe, dir, enrolledRetiredReceiptNodes, offlineKey)
	runRetiredReceiptCohort(t, exe, dir, "seed")

	var fixture enrolledReceiptFixture
	readEnrolledReceiptJSON(t, filepath.Join(dir, "fixture.json"), &fixture)
	var oracle enrolledRetiredReceiptOracle
	oraclePath := filepath.Join(dir, "retired-receipt-oracle.json")
	readEnrolledReceiptJSON(t, oraclePath, &oracle)
	rotateEnrolledRetiredReceipts(t, fixture, dir, offlineKey, &oracle)
	writeEnrolledRetiredReceiptJSON(t, oraclePath, oracle)
	runRetiredReceiptCohort(t, exe, dir, "retired-live")
	node := fixture.Nodes[0]
	environment := enrolledRetiredAppEnvironment(t, node, false)
	environment[envconfig.ReceiptEpoch.Key()] = oracle.Successor
	advanceStoppedReceiptLifecycleClock(t, environment, time.UnixMilli(oracle.Before.Deadline))
	runRetiredReceiptCohort(t, exe, dir, "retired-reclaim")
	runRetiredReceiptCohort(t, exe, dir, "retired-reopen")
}

func enrolledRetiredAppEnvironment(t *testing.T, node enrolledReceiptNode, genesis bool) map[string]string {
	t.Helper()
	env := enrolledReceiptAppEnvironment(t, node, genesis)
	// The normal stopped installer admits the configured 512 MiB Snapshot
	// envelope before reading it. Leave fixed room for the cooperating runs.
	env[envconfig.StorageVolumeBudgetBytes.Key()] = strconv.Itoa(enrolledRetiredScratchBytes)
	return env
}

func runRetiredReceiptCohort(t *testing.T, exe, dir, phase string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 76*time.Second)
	defer cancel()
	type result struct {
		node int
		err  error
	}
	results := make(chan result, enrolledRetiredReceiptNodes)
	var children [enrolledRetiredReceiptNodes]*exec.Cmd
	for i := range children {
		child := exec.CommandContext(ctx, exe, "-test.run=^TestOIDCEnrolledRetiredReceiptLifecycle$", "-test.v", "-test.count=1",
			"-test.timeout=70s", "--", enrolledRetiredReceiptChild, phase, dir, strconv.Itoa(i))
		child.Env = commandenv.ForChild(nil)
		child.Stdout, child.Stderr = os.Stdout, os.Stderr
		if err := child.Start(); err != nil {
			cancel()
			for range i {
				<-results
			}
			t.Fatal(err)
		}
		children[i] = child
		go func() { results <- result{i, child.Wait()} }()
	}
	first := <-results
	for i, child := range children {
		if i != first.node {
			if err := child.Process.Signal(os.Interrupt); err != nil && !errors.Is(err, os.ErrProcessDone) {
				t.Errorf("stop %s node %d: %v", phase, i, err)
			}
		}
	}
	for range len(children) - 1 {
		other := <-results
		if other.err != nil {
			t.Errorf("%s node %d failed: %v", phase, other.node, other.err)
		}
	}
	if first.node != 0 || first.err != nil {
		t.Fatalf("%s did not complete with the primary App first: node %d, %v", phase, first.node, first.err)
	}
}

func writeEnrolledRetiredReceiptJSON(t *testing.T, path string, value any) {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
}

func rotateEnrolledRetiredReceipts(t *testing.T, fixture enrolledReceiptFixture, dir, operatorKey string, oracle *enrolledRetiredReceiptOracle) {
	t.Helper()
	donor := fixture.Nodes[0]
	priorCertificate := donor.Environment[envconfig.DataAuthorGenesisCertificateFile.Key()]
	rosterPath := donor.Environment[envconfig.DataAuthorGenesisRosterFile.Key()]
	certificate := enrolledRetiredReceiptFile(t, priorCertificate)
	roster := enrolledRetiredReceiptFile(t, rosterPath)
	oracle.Roster = historycoverage.RosterDigest(roster)
	plan := make(map[string]any)
	readEnrolledReceiptJSON(t, filepath.Join(dir, "material", "data-author-genesis-plan.json"), &plan)
	previous, ok := plan["receipt"].(map[string]any)
	if !ok {
		t.Fatal("genesis did not bind a Receipt policy")
	}
	next := maps.Clone(previous)
	var epoch mutationreceipt.Epoch
	if _, err := cryptorand.Read(epoch[:]); err != nil {
		t.Fatal(err)
	}
	oracle.Successor = hex.EncodeToString(epoch[:])
	next["epoch"] = oracle.Successor
	plan["receipt"], plan["previous_receipt"] = next, previous
	plan["previous_epoch"], plan["epoch"] = 1, 2
	plan["previous_certificate_sha256"] = fmt.Sprintf("%x", sha256.Sum256(certificate))
	plan["previous_roster_sha256"], plan["active_roster_sha256"] = fmt.Sprintf("%x", oracle.Roster), fmt.Sprintf("%x", oracle.Roster)
	// The still-valid signed roster and its normal UTC interval stay unchanged.
	planPath := filepath.Join(dir, "offline", "successor-plan.json")
	writeEnrolledRetiredReceiptJSON(t, planPath, plan)
	issuance := filepath.Join(dir, "material", "receipt-epoch-issuance")
	scratch := filepath.Join(dir, "offline", "verify")
	if err := os.Mkdir(scratch, 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	run := func(environment map[string]string, args ...string) []byte {
		t.Helper()
		var out bytes.Buffer
		if err := dataAuthor(ctx, args, &out, commandenv.ForChild(environment)); err != nil {
			t.Fatalf("stopped data-author %s failed: %v", args[0], err)
		}
		return out.Bytes()
	}
	common := []string{"--plan", planPath, "--roster", rosterPath, "--max-artifact-bytes", "16777216",
		"--max-frame-bytes", "1048576", "--max-artifact-frames", "32768"}
	run(nil, "reserve-receipt-epoch", "--plan", planPath, "--operator-key-file", operatorKey, "--issuance-directory", issuance)
	for i, node := range fixture.Nodes {
		env := enrolledRetiredAppEnvironment(t, node, false)
		cfg, err := provider.NewConfig(commandenv.ForChild(env))
		if err != nil {
			t.Fatal(err)
		}
		identity := provider.NewPeerPlaneConfig(cfg).Identity
		fence := run(env, "fence", "--target", env[envconfig.DataDir.Key()], "--plan", planPath,
			"--workload-key-file", identity.KeyFile)
		path := filepath.Join(dir, "offline", fmt.Sprintf("fence-%d", i))
		if err := os.WriteFile(path, fence, 0600); err != nil {
			t.Fatal(err)
		}
		common = append(common, "--fence", path)
	}
	artifact := filepath.Join(dir, "offline", "successor-artifact")
	env := enrolledRetiredAppEnvironment(t, donor, false)
	proposal := run(env, append([]string{"propose-successor", "--artifact", artifact, "--target", env[envconfig.DataDir.Key()]}, common...)...)
	proposalPath := filepath.Join(dir, "offline", "successor-proposal")
	if err := os.WriteFile(proposalPath, proposal, 0600); err != nil {
		t.Fatal(err)
	}
	selected := run(nil, append([]string{"sign-successor", "--artifact", artifact, "--proposal", proposalPath,
		"--prior-certificate", priorCertificate, "--prior-roster", rosterPath, "--operator-key-file", operatorKey,
		"--issuance-directory", issuance, "--verification-scratch-dir", scratch, "--verification-scratch-bytes", "134217728"}, common...)...)
	selectedPath := filepath.Join(dir, "offline", "successor-certificate")
	if err := os.WriteFile(selectedPath, selected, 0600); err != nil {
		t.Fatal(err)
	}
	oracle.Certificate = sha256.Sum256(selected)
	for _, node := range fixture.Nodes {
		env := enrolledRetiredAppEnvironment(t, node, false)
		env[envconfig.ReceiptEpoch.Key()] = oracle.Successor
		run(env, "install-successor", "--target", env[envconfig.DataDir.Key()], "--plan", planPath,
			"--certificate", selectedPath, "--roster", rosterPath, "--artifact", artifact)
	}
}

func enrolledRetiredReceiptFile(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func runEnrolledRetiredReceiptApp(t *testing.T, phase, dir string, index int) {
	t.Helper()
	var fixture enrolledReceiptFixture
	readEnrolledReceiptJSON(t, filepath.Join(dir, "fixture.json"), &fixture)
	if len(fixture.Nodes) != enrolledRetiredReceiptNodes {
		t.Fatal("retired Receipt lifecycle requires all three enrolled workload owners")
	}
	env := enrolledRetiredAppEnvironment(t, fixture.Nodes[index], phase == "seed")
	oraclePath := filepath.Join(dir, "retired-receipt-oracle.json")
	var oracle enrolledRetiredReceiptOracle
	switch phase {
	case "seed":
	case "retired-live", "retired-reclaim", "retired-reopen":
		readEnrolledReceiptJSON(t, oraclePath, &oracle)
		env[envconfig.ReceiptEpoch.Key()] = oracle.Successor
	default:
		t.Fatalf("unknown retired Receipt lifecycle phase %q", phase)
	}
	if err := commandenv.ReplaceLantern(commandenv.ForChild(env)); err != nil {
		t.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(t.Context(), os.Interrupt)
	defer stop()
	app, cleanup, err := initializeAppWithListeners(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	done := make(chan error, 1)
	go func() { done <- app.Run(ctx) }()
	defer func() {
		stop()
		select {
		case err := <-done:
			if err != nil {
				t.Error("normal OIDC App drain:", err)
			}
		case <-time.After(7 * time.Second):
			t.Error("normal OIDC App drain timed out")
		}
	}()
	if index != 0 {
		select {
		case <-ctx.Done():
		case err := <-done:
			done <- err
			t.Fatal("follower App stopped before cohort shutdown")
		}
		return
	}
	var tokens []string
	readEnrolledReceiptJSON(t, fixture.TokenFile, &tokens)
	if len(tokens) != 1 || tokens[0] == "" {
		t.Fatal("missing OIDC fixture machine identity")
	}
	token := tokens[0]
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(enrolledRetiredReceiptFile(t, fixture.CAFile)) {
		t.Fatal("invalid workload public CA")
	}
	client := lifecycleHTTPClient(t, roots, 0)
	for _, node := range fixture.Nodes {
		waitLifecycleHealth(t, ctx, client, node.Public)
	}
	peer := app.peerIdentity.(*provider.PeerIdentityRuntime)
	privateProbe := func() {
		t.Helper()
		if _, err := offSourcePrivateProbe(ctx, peer, pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT); err != nil {
			t.Fatal(err)
		}
	}
	privateProbe()
	public := graphv1connect.NewLanternServiceClient(client, fixture.Nodes[0].Public)
	capability, err := public.GetReceiptCapability(ctx, enrolledReceiptRequest(token, &pb.GetReceiptCapabilityRequest{}))
	if err != nil || !capability.Msg.GetEnabled() || len(capability.Msg.GetPolicy().GetDeploymentEpoch()) != len(mutationreceipt.Epoch{}) {
		t.Fatal("ordinary OIDC App did not advertise Receipt", err)
	}
	epoch := mutationreceipt.Epoch(capability.Msg.GetPolicy().GetDeploymentEpoch())
	if phase == "seed" {
		if capability.Msg.GetPolicy().GetRetentionMs() != uint64(time.Hour.Milliseconds()) {
			t.Fatal("unexpected enrolled Receipt retention")
		}
		issued := time.UnixMilli(int64(capability.Msg.GetServerNowUnixMs()))
		// Four minutes is inside the five-minute first-admission window. The
		// live group is newer and must survive the controlled expiry step.
		oracle.Before = seedEnrolledRetiredReceiptGroup(t, ctx, public, token, capability.Msg.GetEndpoint(), epoch, issued.Add(-4*time.Minute), 0)
		oracle.Live = seedEnrolledRetiredReceiptGroup(t, ctx, public, token, capability.Msg.GetEndpoint(), epoch, issued, enrolledRetiredReceiptRows)
		for _, node := range fixture.Nodes[1:] {
			follower := graphv1connect.NewLanternServiceClient(client, node.Public)
			waitLifecycle(t, ctx, "signed Receipt Relay on "+node.Public, func() (bool, error) {
				got, err := follower.GetReceiptStatuses(ctx, enrolledReceiptRequest(token, &pb.GetReceiptStatusesRequest{OperationIds: oracle.Live.IDs}))
				return err == nil && len(got.Msg.GetStatuses()) == enrolledRetiredReceiptRows &&
					got.Msg.GetStatuses()[enrolledRetiredReceiptRows-1].GetState() == pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED, nil
			})
			checkEnrolledRetiredStatuses(t, ctx, follower, token, oracle.Before, false)
			checkEnrolledRetiredStatuses(t, ctx, follower, token, oracle.Live, false)
		}
		writeEnrolledRetiredReceiptJSON(t, oraclePath, oracle)
		return
	}
	if coverage := app.runtime.LiveSnapshotCoverage(); coverage == nil || coverage.Epoch() != 2 || coverage.Digest() != oracle.Certificate ||
		coverage.Transition().ActiveRoster != oracle.Roster || hex.EncodeToString(epoch[:]) != oracle.Successor {
		t.Fatal("ordinary OIDC App did not open the exact stopped successor")
	}
	before, beforeLineage := lifecycleGraphWitness(t, app)
	wantRetired := uint64(enrolledRetiredReceiptRows) + 1 // live rows and shared predecessor policy
	checkEnrolledRetiredStatuses(t, ctx, public, token, oracle.Live, false)
	if phase == "retired-live" {
		if before.ReceiptRetiredCount != wantRetired+enrolledRetiredReceiptRows || before.ReceiptCount != 0 {
			t.Fatalf("selected R2 does not contain the exact live Retired union: %+v", before)
		}
		checkEnrolledRetiredStatuses(t, ctx, public, token, oracle.Before, false)
		return
	}
	checkEnrolledRetiredStatuses(t, ctx, public, token, oracle.Before, true)
	// Verify normal Receipt routing and refusal even when the old ID presents
	// our current epoch's endpoint. A refused request must not write Graph.
	replay := &pb.PutVerticesRequest{Vertices: []*pb.Vertex{lifecycleVertex(enrolledRetiredReceiptKey, "retired replay")},
		ReceiptContext: &pb.MutationReceiptContext{OperationIds: oracle.Before.IDs[:1], LogicalCallId: bytes.Repeat([]byte{0x71}, 16), Endpoint: capability.Msg.GetEndpoint()}}
	if _, err := public.PutVertices(ctx, enrolledReceiptRequest(token, replay)); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("expired retired ID did not fail closed: %v", err)
	}
	reopened := func(got dataruntime.TarpBackupWitness) {
		t.Helper()
		if got.ReceiptRetiredCount != wantRetired || got.ReceiptHighWaterMillis != oracle.Before.Deadline {
			t.Fatalf("normal App lost the settled retired rows or simulated high-water: %+v", got)
		}
	}
	if phase == "retired-reopen" {
		reopened(before)
		if before != oracle.AfterMaintenance {
			t.Fatalf("new process did not reopen the exact post-maintenance cut: got %+v, want %+v", before, oracle.AfterMaintenance)
		}
		t.Logf("OIDC_RETIRED_RECEIPT_REOPEN_PASS pid=%d retained_rows=%d retired_sha256=%x", os.Getpid(), wantRetired-1, before.ReceiptRetiredDigest)
		return
	}

	if before.ReceiptRetiredCount != wantRetired+enrolledRetiredReceiptRows || before.ReceiptHighWaterMillis != oracle.Before.Deadline {
		t.Fatalf("ordinary App startup must preserve expired rows until the maintenance turn: %+v", before)
	}
	pin, err := app.runtime.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pin.Close() }()
	pinned, err := app.runtime.TarpBackupWitness(pin.Snapshot, pin.Generation)
	if err != nil || pinned != before {
		t.Fatalf("old query pin did not retain the initial successor cut: %+v, %v", pinned, err)
	}
	graphDigest := enrolledRetiredGraphDigest(t, ctx, pin)
	peakSample := measureLifecycleOverlap(app)
	defer peakSample()
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	startedPruneObservation := time.Now()
	deadline := time.NewTimer(40 * time.Second)
	defer deadline.Stop()
	for probe := 0; ; probe++ {
		got, lineage := lifecycleGraphWitness(t, app)
		if lineage != beforeLineage {
			t.Fatal("Receipt maintenance replaced the selected Graph lineage")
		}
		if got.ReceiptRetiredCount == wantRetired {
			reopened(got)
			unchanged := got
			unchanged.ReceiptRetiredCount, unchanged.ReceiptRetiredDigest = before.ReceiptRetiredCount, before.ReceiptRetiredDigest
			if unchanged != before || got.ReceiptRetiredDigest == before.ReceiptRetiredDigest {
				t.Fatalf("ordinary reclaim changed Graph, Origin, Relay or exact Receipt authority: %+v", got)
			}
			oracle.AfterMaintenance = got
			break
		}
		checkEnrolledRetiredStatuses(t, ctx, public, token, oracle.Live, false)
		if probe%10 == 0 {
			privateProbe()
		}
		select {
		case <-ticker.C:
		case <-deadline.C:
			t.Fatal("normal maintenance did not reclaim the expired Retired Receipt page")
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	afterPin, err := app.runtime.TarpBackupWitness(pin.Snapshot, pin.Generation)
	if err != nil || afterPin != pinned {
		t.Fatalf("maintenance changed the held pre-prune snapshot: %+v, %v", afterPin, err)
	}
	anyViewErr := app.runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		if enrolledRetiredGraphDigest(t, ctx, view) != graphDigest {
			return errors.New("ordinary Receipt maintenance changed selected Graph rows")
		}
		return nil
	})
	if anyViewErr != nil {
		t.Fatal(anyViewErr)
	}
	if err := pin.Close(); err != nil {
		t.Fatal(err)
	}
	privateProbe()
	checkEnrolledRetiredStatuses(t, ctx, public, token, oracle.Before, true)
	checkEnrolledRetiredStatuses(t, ctx, public, token, oracle.Live, false)
	graph, search := app.runtime.TarpStorageObservations()
	peak := peakSample()
	if graph.BTreeMemoryBudgetBytes != 4<<20 || graph.Engine.ValueCache.LimitBytes != 40<<20 ||
		search.BTreeMemoryBudgetBytes != 4<<20 || search.Engine.ValueCache.LimitBytes != 8<<20 ||
		peak.AccountedScratch > enrolledRetiredScratchBytes || peak.ReadSamples < 2 {
		t.Fatalf("ordinary reclaim ran outside the fixed App limits: graph=%+v search=%+v overlap=%+v", graph, search, peak)
	}
	writeEnrolledRetiredReceiptJSON(t, oraclePath, oracle)
	t.Logf("OIDC_RETIRED_RECEIPT_RECLAIM_PASS pid=%d expired_rows=%d retained_rows=%d retained_deadline_ms=%d high_water_ms=%d retired_sha256=%x observation_millis=%d scratch_capacity_bytes=%d peak=%+v",
		os.Getpid(), enrolledRetiredReceiptRows, wantRetired-1, oracle.Live.Deadline, before.ReceiptHighWaterMillis, oracle.AfterMaintenance.ReceiptRetiredDigest,
		time.Since(startedPruneObservation).Milliseconds(), enrolledRetiredScratchBytes, peak)
}

func seedEnrolledRetiredReceiptGroup(t *testing.T, ctx context.Context, client graphv1connect.LanternServiceClient,
	token string, endpoint *pb.ReceiptEndpoint, epoch mutationreceipt.Epoch, issued time.Time, first int,
) enrolledRetiredReceiptProof {
	t.Helper()
	ids := enrolledReceiptIDs(t, epoch, issued, first)
	vertices := make([]*pb.Vertex, len(ids))
	for i := range vertices {
		vertices[i] = lifecycleVertex(fmt.Sprintf("retired-receipt/vertex-%02d", i), "exact authored value")
	}
	group := [16]byte{0x51, byte(first)}
	put, err := client.PutVertices(ctx, enrolledReceiptRequest(token, &pb.PutVerticesRequest{
		Vertices: vertices, ReceiptContext: &pb.MutationReceiptContext{OperationIds: ids, LogicalCallId: group[:], Endpoint: endpoint},
	}))
	if err != nil || len(put.Msg.GetOutcomes()) != enrolledRetiredReceiptRows {
		t.Fatalf("seed eligible Receipt Originals: %v, %v", put, err)
	}
	for _, outcome := range put.Msg.GetOutcomes() {
		if outcome != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
			t.Fatalf("unexpected retired fixture Put outcome %s", outcome)
		}
	}
	proof := enrolledRetiredReceiptProof{IDs: ids, Deadline: issued.Add(time.Hour).UnixMilli()}
	proof.Original = checkEnrolledRetiredStatuses(t, ctx, client, token, proof, false)
	return proof
}

func checkEnrolledRetiredStatuses(t *testing.T, ctx context.Context, client graphv1connect.LanternServiceClient,
	token string, proof enrolledRetiredReceiptProof, expired bool,
) [][]byte {
	t.Helper()
	read, err := client.GetReceiptStatuses(ctx, enrolledReceiptRequest(token, &pb.GetReceiptStatusesRequest{OperationIds: proof.IDs}))
	if err != nil || len(read.Msg.GetStatuses()) != len(proof.IDs) {
		t.Fatalf("guarded retired Receipt status failed: %v, %v", read, err)
	}
	var originals [][]byte
	for i, status := range read.Msg.GetStatuses() {
		if !bytes.Equal(status.GetOperationId(), proof.IDs[i]) {
			t.Fatal("guarded status changed Receipt identity order")
		}
		receipt := status.GetReceipt()
		if expired {
			if status.GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_NO_LONGER_PROVABLE || receipt != nil {
				t.Fatalf("expired Retired Original remained provable: %v", status)
			}
			continue
		}
		if status.GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED ||
			receipt.GetDeadlineUnixMs() != uint64(proof.Deadline) ||
			receipt.GetOriginalResult().GetPutVertexOutcome() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
			t.Fatalf("live Retired Original changed result or deadline: %v", status)
		}
		raw, err := (proto.MarshalOptions{Deterministic: true}).Marshal(receipt)
		if err != nil || proof.Original != nil && !bytes.Equal(raw, proof.Original[i]) {
			t.Fatalf("guarded status changed the exact Original: %v", err)
		}
		originals = append(originals, raw)
	}
	return originals
}

// This helper is compiled only in the tagged test. It borrows the production
// stopped initialization clock under the exact selected custody proof. It
// never constructs authorization, enables mutations or starts maintenance.
func advanceStoppedReceiptLifecycleClock(t *testing.T, environment map[string]string, at time.Time) {
	t.Helper()
	ctx := t.Context()
	cfg, err := provider.NewConfig(commandenv.ForChild(environment))
	if err != nil {
		t.Fatal(err)
	}
	custodyFile := environment[envconfig.DataAuthorCustodyFile.Key()]
	journal := sha256.Sum256(enrolledRetiredReceiptFile(t, custodyFile))
	state := readFunctionalAuthorCustody(t, environment)
	if state.Phase != authorcustody.Active || state.Epoch.Number != 2 || state.Pending != nil {
		t.Fatal("stopped clock fixture requires the settled signed R2 cut")
	}
	cache := provider.NewCacheConfig(cfg)
	db, err := graphstore.OpenExistingWithBudgets(ctx, cache.DataDir, state.Identity.Origin, cache.TarpBudgets)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if err := db.SetVolumeBudget(cache.StorageVolumeBudget); err != nil {
		t.Fatal(err)
	}
	owner, err := authorcustody.OpenBound(custodyFile, state.Identity.Digest())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = owner.Close() }()
	coverage, err := provider.RestoreDataAuthorCoverage(ctx, db, state, provider.NewPeerPlaneConfig(cfg).Identity)
	if err != nil {
		t.Fatal(err)
	}
	read := func() (witness dataruntime.TarpBackupWitness, graph [32]byte) {
		t.Helper()
		if err := db.WithReadView(func(view *graphstore.ReadView) error {
			observed, err := dataruntime.ReadTarpBackupWitness(ctx, db.NodeID(), view.Generation, view.Snapshot, keyspace.Version)
			if err == nil {
				witness, graph = observed, enrolledRetiredGraphDigest(t, ctx, view)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return witness, graph
	}
	before, beforeGraph := read()
	if before.ReceiptHighWaterMillis >= at.UnixMilli() || before.ReceiptRetiredCount != 2*enrolledRetiredReceiptRows+1 {
		t.Fatalf("stopped clock fixture did not start with live Retired Originals: %+v", before)
	}
	search := provider.NewSearchConfig(cfg)
	search.Enabled = false // Match the native Graph provider before it attaches its derived Search owner.
	graph := provider.NewGraphCache(cache, search)
	stage, err := dataruntime.RestoreNamespacedReceiptStorage(ctx, graph, db)
	if err != nil {
		t.Fatal(err)
	}
	receipt := provider.NewReceiptConfig(cfg)
	log := provider.NewMutationLogConfig(cfg)
	noAuthority := errors.New("stopped Receipt clock fixture has no write or signature authority")
	runtime, err := dataruntime.NewTarpReceiptServingRuntime(ctx, graph, db, stage, dataruntime.ReceiptDatabaseConfig{
		NamespaceFormat: keyspace.Version, Now: at, NodeID: db.NodeID(), DefaultTTL: cache.TTL,
		Receipt: mutationreceipt.Config{Epoch: receipt.Epoch, Retention: receipt.Retention, MaxEntries: receipt.MaxEntries, MaxBytes: uint64(receipt.MaxBytes)},
		Log:     mutationlog.Options{Capacity: log.Capacity, SubscriberBuffer: log.SubscriberBuffer, RetainedStorageByteLimit: uint64(log.RetainedBytes)},
		ConfigureGraph: func(graph *graphcache.GraphCache[string, *pb.Vertex]) error {
			provider.ConfigureGraphCache(graph, cache, search)
			return nil
		},
		BaselineCodec: backup.ReceiptBaselineCodec{},
		AuthorCustody: &dataruntime.AuthorCustodyRuntime{Owner: owner, Coverage: coverage,
			Authorize: func(context.Context, authorcustody.Epoch) error { return noAuthority },
			SignOriginal: func(context.Context, authorcustody.Epoch, historycoverage.Original) ([]byte, error) {
				return nil, noAuthority
			}},
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = runtime.Close() }()
	after, afterGraph := read()
	want := before
	want.ReceiptHighWaterMillis = at.UnixMilli()
	if want != after || beforeGraph != afterGraph || coverage.Digest() != state.Epoch.Certificate {
		t.Fatalf("stopped clock fixture changed more than Receipt high-water: before=%+v after=%+v", before, after)
	}
	if err := runtime.Close(); err != nil {
		t.Fatal(err)
	}
	if sha256.Sum256(enrolledRetiredReceiptFile(t, custodyFile)) != journal {
		t.Fatal("stopped Receipt clock fixture changed independent author custody")
	}
	t.Logf("OIDC_RETIRED_RECEIPT_CLOCK_FIXTURE high_water_before_ms=%d high_water_after_ms=%d graph_sha256=%x certificate_sha256=%x",
		before.ReceiptHighWaterMillis, after.ReceiptHighWaterMillis, afterGraph, coverage.Digest())
}

func enrolledRetiredGraphDigest(t *testing.T, ctx context.Context, view *graphstore.ReadView) [32]byte {
	t.Helper()
	digest := sha256.New()
	prefix := binary.BigEndian.AppendUint64([]byte{'G'}, view.Generation)
	for key, err := range view.Snapshot.KeysPrefix(ctx, prefix) {
		if err != nil {
			t.Fatal(err)
		}
		value, err := view.Snapshot.Get(key)
		if err != nil {
			t.Fatal(err)
		}
		var size [8]byte
		binary.BigEndian.PutUint32(size[:4], uint32(len(key)))
		binary.BigEndian.PutUint32(size[4:], uint32(len(value)))
		_, _ = digest.Write(size[:])
		_, _ = digest.Write(key)
		_, _ = digest.Write(value)
	}
	return [32]byte(digest.Sum(nil))
}
