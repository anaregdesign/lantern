package dataruntime

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/metrics"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	"github.com/anaregdesign/lantern/core/storage/tarp"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/historycoverage"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/peerauth"
	"google.golang.org/protobuf/proto"
)

const (
	lifecycleScaleChild = "lantern-lifecycle-scale-child"
	lifecycleRelayCap   = 16
	lifecycleWidth      = 16
	lifecycleGroups     = 128
	lifecycleOrigins    = 1024
	lifecycleHotCalls   = 1024
)

var lifecycleScaleNode = hlc.NodeID{0xe1}
var lifecycleScaleBudgets = tarpstorage.Budgets{BTreeMemoryBytes: 4 << 20, ValueCacheBytes: 40 << 20}

type lifecycleScaleOracle struct {
	SeedPID      int
	Cut          TarpBackupWitness
	OriginRows   uint64
	OriginDigest [32]byte
	GraphRows    int
	HistoryRows  int
	FirstRequest []byte
	FirstResult  []byte
	ReadResult   []byte
	ProbeResult  []byte
}

// TestEmbeddedFixedBudgetLifecycleScale measures only embedded native startup and
// bounded steady reads. Seeding and measurement never share a process heap.
func TestEmbeddedFixedBudgetLifecycleScale(t *testing.T) {
	if n := len(os.Args); n >= 5 && os.Args[n-5] == lifecycleScaleChild {
		phase, axis, dir := os.Args[n-4], os.Args[n-3], os.Args[n-2]
		count, err := strconv.Atoi(os.Args[n-1])
		receiptCell := axis == "receipt" && (count == lifecycleWidth || count == lifecycleGroups*lifecycleWidth)
		originCell := axis == "origin" && (count == 128 || count == lifecycleOrigins)
		if err != nil || !filepath.IsAbs(dir) || (!receiptCell && !originCell) {
			t.Fatal("invalid lifecycle scale child arguments")
		}
		switch phase {
		case "seed":
			seedLifecycleScale(t, axis, dir, count)
		case "measure":
			measureLifecycleScale(t, axis, dir, count)
		default:
			t.Fatal("invalid lifecycle scale phase")
		}
		return
	}
	if os.Getenv("LANTERN_TEST_LIFECYCLE_SCALE") != "1" {
		t.Skip("set LANTERN_TEST_LIFECYCLE_SCALE=1 for separate-process measurements")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, cell := range []struct {
		axis  string
		count int
	}{{"receipt", lifecycleWidth}, {"receipt", lifecycleGroups * lifecycleWidth}, {"origin", 128}, {"origin", lifecycleOrigins}} {
		t.Run(fmt.Sprintf("%s-%d", cell.axis, cell.count), func(t *testing.T) {
			dir := t.TempDir()
			for _, phase := range []string{"seed", "measure"} {
				cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestEmbeddedFixedBudgetLifecycleScale$", "-test.v", "-test.timeout=3m",
					"--", lifecycleScaleChild, phase, cell.axis, dir, strconv.Itoa(cell.count))
				cmd.Env = append(os.Environ(), "GOMAXPROCS=2", "GOMEMLIMIT=96MiB", "GOGC=100")
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("%s: %v\n%s", phase, err, out)
				}
				t.Logf("%s PID %d:\n%s", phase, cmd.ProcessState.Pid(), out)
			}
		})
	}
}

func openLifecycleScale(t *testing.T, axis, dir string, fresh bool) (*ServingRuntime, *Executor) {
	t.Helper()
	ctx := t.Context()
	open := graphstore.OpenExistingWithBudgets
	if fresh {
		open = graphstore.OpenWithBudgets
	}
	path := filepath.Join(dir, "db")
	db, err := open(ctx, path, lifecycleScaleNode, lifecycleScaleBudgets)
	if err != nil {
		t.Fatal(err)
	}
	graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](0)
	graph.RetainDanglingEdgeHistory()
	graphcache.EnableStorageKeyPrefixIndex(graph)
	var rt *ServingRuntime
	log := mutationlog.Options{Capacity: lifecycleRelayCap, SubscriberBuffer: 2}
	switch axis {
	case "origin":
		stage, stageErr := RestoreNamespacedGraphOnlyStorage(ctx, graph, db)
		if stageErr != nil {
			t.Fatal(errors.Join(stageErr, db.Close()))
		}
		rt, err = NewTarpGraphServingRuntime(ctx, graph, db, log, stage, keyspace.Version)
	case "receipt":
		stage, stageErr := RestoreNamespacedReceiptStorage(ctx, graph, db)
		if stageErr != nil {
			t.Fatal(errors.Join(stageErr, db.Close()))
		}
		cfg := ReceiptDatabaseConfig{
			Path: path, NodeID: lifecycleScaleNode, NamespaceFormat: keyspace.Version, Log: log,
			Receipt:        mutationreceipt.Config{Epoch: mutationreceipt.Epoch{0x81}, Retention: time.Hour, MaxEntries: 4096, MaxBytes: 8 << 20},
			ConfigureGraph: func(*graphcache.GraphCache[string, *pb.Vertex]) error { return nil },
			BaselineCodec:  &receiptBaselineTestCodec{},
		}
		rt, err = NewTarpReceiptServingRuntime(ctx, graph, db, stage, cfg, fresh)
	default:
		t.Fatalf("invalid axis %s", axis)
	}
	if err != nil {
		t.Fatal(errors.Join(err, db.Close()))
	}
	t.Cleanup(func() {
		if err := rt.Close(); err != nil {
			t.Error(err)
		}
	})
	primary, replication := rt.Executor().WithTombstoneTTL(2*time.Hour), rt.Replication()
	if err := rt.CertifyStartupInstallation(primary, replication, 16<<20); err != nil {
		t.Fatal(err)
	}
	if axis == "receipt" {
		if err := rt.CertifyReceiptBackup(primary, replication); err != nil {
			t.Fatal(err)
		}
		if err := rt.ActivatePublicReceipts(primary, replication); err != nil {
			t.Fatal(err)
		}
	}
	return rt, primary
}

func lifecycleScaleProto(t *testing.T, message proto.Message) []byte {
	t.Helper()
	raw, err := proto.MarshalOptions{Deterministic: true}.Marshal(message)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func seedLifecycleScale(t *testing.T, axis, dir string, count int) {
	rt, executor := openLifecycleScale(t, axis, dir, true)
	o := lifecycleScaleOracle{SeedPID: os.Getpid(), HistoryRows: count}
	if axis == "receipt" {
		seedLifecycleReceipts(t, rt, executor, count, &o)
	} else {
		seedLifecycleOrigins(t, rt, executor, count)
	}
	observeLifecycleCut(t, rt, executor, &o)
	o.ReadResult, o.ProbeResult = lifecycleScaleProbe(t, axis, rt, executor, &o)
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(o)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "oracle.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
}

func seedLifecycleReceipts(t *testing.T, rt *ServingRuntime, executor *Executor, count int, o *lifecycleScaleOracle) {
	t.Helper()
	ctx, public := t.Context(), executor.Public()
	issued := time.Now().Add(-time.Second).UTC().Truncate(time.Millisecond)
	for i := range lifecycleGroups {
		req := &pb.PutVerticesRequest{Vertices: make([]*pb.Vertex, lifecycleWidth), IfAbsent: i == 0}
		for j := range lifecycleWidth {
			req.Vertices[j] = &pb.Vertex{Key: fmt.Sprintf("fixed-%02d", j), Value: &pb.Vertex_Int64{Int64: int64(j)}}
		}
		if i*lifecycleWidth < count {
			req.ReceiptContext = publicReceiptContext(t, rt, byte(i+1), lifecycleWidth)
			for j := range lifecycleWidth {
				var nonce [24]byte
				binary.BigEndian.PutUint64(nonce[:], uint64(i*lifecycleWidth+j+1))
				id, err := mutationreceipt.NewID(rt.receipt.epoch, issued, nonce)
				if err != nil {
					t.Fatal(err)
				}
				req.ReceiptContext.OperationIds[j] = id.Bytes()
			}
		}
		result, err := public.PutVertices(ctx, req)
		if err != nil || len(result.GetOutcomes()) != lifecycleWidth {
			t.Fatalf("seed receipt group %d: %v", i, err)
		}
		for _, outcome := range result.GetOutcomes() {
			if outcome != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
				t.Fatalf("seed receipt group %d: %v", i, outcome)
			}
		}
		if i == 0 {
			o.FirstRequest, o.FirstResult = lifecycleScaleProto(t, req), lifecycleScaleProto(t, result)
		}
	}
	// Both cells have the same final hot value and non-Receipt relay window.
	for range lifecycleRelayCap {
		if _, err := public.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "fixed-00", Value: &pb.Vertex_Int64{Int64: 7}}}); err != nil {
			t.Fatal(err)
		}
	}
}

func seedLifecycleOrigins(t *testing.T, rt *ServingRuntime, executor *Executor, count int) {
	t.Helper()
	wall := rt.clock.Now().WallNs
	for step := 1; step <= lifecycleOrigins+lifecycleRelayCap; step++ {
		id, seq := step, 1
		switch {
		case step > lifecycleOrigins:
			id, seq = 1, step-lifecycleOrigins+1
		case step > count:
			id, seq = 2, step-count+1
		}
		mutation := testStartupPeerOrigin(id, wall+int64(step*2048), "fixed-00")
		mutation.Seq = uint64(seq)
		mutation.Op.GetPutVertex().Vertex.Value = &pb.Vertex_Int64{Int64: 7}
		if err := executor.ApplyMutation(t.Context(), mutation); err != nil {
			t.Fatalf("seed Origin step %d: %v", step, err)
		}
	}
}

func observeLifecycleCut(t *testing.T, rt *ServingRuntime, executor *Executor, o *lifecycleScaleOracle) {
	t.Helper()
	if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		var err error
		o.Cut, err = rt.TarpBackupWitness(view.Snapshot, view.Generation)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	o.GraphRows = rt.GraphCache().VertexCount()
	if rt.log.Len() != lifecycleRelayCap || executor.origins.m != nil ||
		len(rt.graph.SnapshotVertices()) != 0 || rt.graph.EdgeCount() != 0 {
		t.Fatal("fixed relay/graph scope or absent resident mirrors not preserved")
	}
	if rt.receipt != nil {
		stats := rt.receipt.store.Stats()
		if stats.Entries != 0 || stats.Bytes != 0 || rt.receipt.retired != nil {
			t.Fatal("unexpected resident Receipt mirror")
		}
	}
	work, err := executor.CaptureSubscribeResumeFrontier(t.Context(), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	o.OriginRows, o.OriginDigest = work.Witness()
	if err := work.Close(); err != nil {
		t.Fatal(err)
	}
}

func lifecycleScaleProbe(t *testing.T, axis string, rt *ServingRuntime, executor *Executor, o *lifecycleScaleOracle) ([]byte, []byte) {
	t.Helper()
	ctx := t.Context()
	response, err := executor.Public().GetVertex(ctx, &pb.GetVertexRequest{Key: "fixed-00"})
	if err != nil || response.GetVertex().GetInt64() != 7 {
		t.Fatalf("fixed hot read: %v", err)
	}
	if axis == "receipt" {
		var first pb.PutVerticesRequest
		if err := proto.Unmarshal(o.FirstRequest, &first); err != nil {
			t.Fatal(err)
		}
		status, err := executor.Public().GetReceiptStatuses(ctx, &pb.GetReceiptStatusesRequest{OperationIds: first.GetReceiptContext().GetOperationIds()[:8]})
		if err != nil || len(status.GetStatuses()) != 8 {
			t.Fatalf("fixed Receipt status: %v", err)
		}
		for _, result := range status.GetStatuses() {
			if result.GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED ||
				result.GetReceipt().GetOriginalResult().GetPutVertexOutcome() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
				t.Fatal("fixed Receipt original changed")
			}
		}
		return lifecycleScaleProto(t, response), lifecycleScaleProto(t, status)
	}
	origin := testStartupPeerOrigin(1, 1, "fixed-00").GetOrigin()
	status, err := rt.Replication().PeerStatus(ctx, &pb.PeerStatusRequest{NamespaceFormat: keyspace.Version, OriginScope: &pb.PeerStatusRequest_Origin{Origin: origin}})
	if err != nil || len(status.GetOrigins()) != 1 || status.GetOrigins()[0].GetLastSeq() != lifecycleRelayCap+1 {
		t.Fatalf("fixed Origin query: %v", err)
	}
	return lifecycleScaleProto(t, response), lifecycleScaleProto(t, status.GetOrigins()[0])
}

func measureLifecycleScale(t *testing.T, axis, dir string, count int) {
	raw, err := os.ReadFile(filepath.Join(dir, "oracle.json"))
	if err != nil {
		t.Fatal(err)
	}
	var want lifecycleScaleOracle
	if err := json.Unmarshal(raw, &want); err != nil || want.SeedPID == os.Getpid() || want.HistoryRows != count {
		t.Fatalf("invalid independent seed oracle: %v", err)
	}
	var rt *ServingRuntime
	var executor *Executor
	startup := lifecycleScalePhase("startup", func() { rt, executor = openLifecycleScale(t, axis, dir, false) })
	var opened lifecycleScaleOracle
	observeLifecycleCut(t, rt, executor, &opened)
	checkLifecycleOracle(t, axis, count, opened, want)

	steady := lifecycleScalePhase("steady", func() {
		for range lifecycleHotCalls {
			read, probe := lifecycleScaleProbe(t, axis, rt, executor, &want)
			if !bytes.Equal(read, want.ReadResult) || !bytes.Equal(probe, want.ProbeResult) {
				t.Fatal("steady hot probe differed from seeded Oracle")
			}
		}
	})
	if axis == "receipt" {
		var first pb.PutVerticesRequest
		if err := proto.Unmarshal(want.FirstRequest, &first); err != nil {
			t.Fatal(err)
		}
		result, err := executor.Public().PutVertices(t.Context(), &first)
		if err != nil || !bytes.Equal(lifecycleScaleProto(t, result), want.FirstResult) {
			t.Fatalf("status-first duplicate changed outcome: %v", err)
		}
	}
	var after lifecycleScaleOracle
	observeLifecycleCut(t, rt, executor, &after)
	checkLifecycleOracle(t, axis, count, after, want)
	observed, _ := rt.TarpStorageObservations()
	if observed.GraphReadViews != 0 || observed.GraphRowRunOpenFiles != 0 ||
		observed.BTreeMemoryBudgetBytes != uint64(lifecycleScaleBudgets.BTreeMemoryBytes) ||
		observed.Engine.ValueCache.LimitBytes != uint64(lifecycleScaleBudgets.ValueCacheBytes) {
		t.Fatalf("runtime backing did not drain or budgets drifted: %+v", observed)
	}
	report, err := json.Marshal(struct {
		Axis                                                                                                   string
		Count, SeedPID, PID, FixedProbePairs, RelayCapacity, GraphRows                                         int
		LocalSeq, OriginRows, ReceiptRows, OriginScratchBytes, TarpIndexBudget, TarpValueBudget, TarpValueUsed uint64
		Startup, Steady                                                                                        lifecycleScaleMeasurement
	}{
		axis, count, want.SeedPID, os.Getpid(), lifecycleHotCalls, lifecycleRelayCap, after.GraphRows,
		after.Cut.LocalSeq, after.OriginRows, after.Cut.ReceiptCount, rt.OriginRecoveryScratchBytes(),
		observed.BTreeMemoryBudgetBytes, observed.Engine.ValueCache.LimitBytes, observed.Engine.ValueCache.UsedBytes,
		startup, steady,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("LIFECYCLE_SCALE %s", report)
}

func checkLifecycleOracle(t *testing.T, axis string, count int, got, want lifecycleScaleOracle) {
	t.Helper()
	graphRows, historicalOps, origins, receipts := 1, lifecycleOrigins, uint64(count), uint64(0)
	if axis == "receipt" {
		graphRows, historicalOps, origins, receipts = lifecycleWidth, lifecycleGroups, 1, uint64(count)
	}
	if got.Cut.ReceiptHighWaterMillis < want.Cut.ReceiptHighWaterMillis || got.Cut.LocalSeq != uint64(historicalOps+lifecycleRelayCap) ||
		got.OriginRows != origins || got.OriginRows != want.OriginRows || got.OriginDigest != want.OriginDigest ||
		got.GraphRows != graphRows || got.GraphRows != want.GraphRows || got.Cut.ReceiptCount != receipts || got.Cut.ReceiptRetiredCount != 0 {
		t.Fatalf("independent selected cut changed: got %+v, want %+v", got, want)
	}
	got.Cut.ReceiptHighWaterMillis = want.Cut.ReceiptHighWaterMillis
	if got.Cut != want.Cut {
		t.Fatalf("full selected application witness changed: got %+v, want %+v", got.Cut, want.Cut)
	}
}

type lifecycleScaleReading struct {
	HeapObjects, RSS, CgroupAnon, CgroupFile uint64
}

type lifecycleScaleMeasurement struct {
	Phase          string
	Duration       time.Duration
	Samples        int
	Start, Peak    lifecycleScaleReading
	PostGCRetained lifecycleScaleReading
}

// MeasureEnrolledLifecyclePhase shares the same phase-local counters with the
// external native-wire lifecycle tests.
func MeasureEnrolledLifecyclePhase(name string, work func()) any {
	return lifecycleScalePhase(name, work)
}

// SignEnrolledLifecycleOriginal encodes the same statement as native Relay
// admission. The fixture will transport it before the Executor applies it.
func SignEnrolledLifecycleOriginal(m *pb.Mutation, key ed25519.PrivateKey, coverage *historycoverage.Verified, cohort peerauth.Cohort, low, high time.Time) error {
	statement, err := incomingOriginalStatement(m, false)
	if err != nil {
		return err
	}
	m.D4OriginalProof, err = coverage.SignOriginal(key, statement, cohort, low, high)
	return err
}

// EnrolledLifecycleOrigin reads the exact primary point and checks it against
// the selected Origin root on the supplied pin. Resume exposes sequences only.
func EnrolledLifecycleOrigin(ctx context.Context, rt *ServingRuntime, view *graphstore.ReadView, id hlc.NodeID) (OriginState, error) {
	cut, err := rt.tarp.readCut(view.Snapshot, view.Generation)
	if err != nil {
		return OriginState{}, err
	}
	return readTarpOriginProof(ctx, view.Snapshot, view.Generation, cut.originProof, id, nil)
}

func lifecycleScalePhase(name string, work func()) (result lifecycleScaleMeasurement) {
	runtime.GC()
	start := readLifecycleScaleMemory()
	stop := make(chan struct{})
	done := make(chan lifecycleScaleMeasurement, 1)
	started := time.Now()
	go func() {
		result := lifecycleScaleMeasurement{Phase: name, Start: start, Peak: start, Samples: 1}
		ticker := time.NewTicker(2 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				accumulateLifecycleScaleMemory(&result)
			case <-stop:
				accumulateLifecycleScaleMemory(&result)
				done <- result
				return
			}
		}
	}()
	defer func() {
		elapsed := time.Since(started)
		close(stop)
		result = <-done
		result.Duration = elapsed
		runtime.GC()
		result.PostGCRetained = readLifecycleScaleMemory()
	}()
	work()
	return result
}

func accumulateLifecycleScaleMemory(result *lifecycleScaleMeasurement) {
	sample := readLifecycleScaleMemory()
	result.Peak.HeapObjects = max(result.Peak.HeapObjects, sample.HeapObjects)
	result.Peak.RSS = max(result.Peak.RSS, sample.RSS)
	result.Peak.CgroupAnon = max(result.Peak.CgroupAnon, sample.CgroupAnon)
	result.Peak.CgroupFile = max(result.Peak.CgroupFile, sample.CgroupFile)
	result.Samples++
}

func readLifecycleScaleMemory() lifecycleScaleReading {
	m := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
	metrics.Read(m)
	r := lifecycleScaleReading{HeapObjects: m[0].Value.Uint64()}
	status, _ := os.ReadFile("/proc/self/status")
	for line := range strings.SplitSeq(string(status), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 3 && fields[0] == "VmRSS:" {
			value, _ := strconv.ParseUint(fields[1], 10, 64)
			r.RSS = value * 1024
		}
	}
	// Namespace-root v2 cgroup in the Linux container. The file charge can
	// include filesystem pages left by the separate seed process.
	cgroup, _ := os.ReadFile("/proc/self/cgroup")
	if string(cgroup) != "0::/\n" {
		return r
	}
	stat, _ := os.ReadFile("/sys/fs/cgroup/memory.stat")
	for line := range strings.SplitSeq(string(stat), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		switch fields[0] {
		case "anon":
			r.CgroupAnon, _ = strconv.ParseUint(fields[1], 10, 64)
		case "file":
			r.CgroupFile, _ = strconv.ParseUint(fields[1], 10, 64)
		}
	}
	return r
}
