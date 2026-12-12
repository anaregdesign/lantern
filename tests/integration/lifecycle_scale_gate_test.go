package integration_test

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/metrics"
	"strconv"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/storage/tarp"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/backup"
	"github.com/anaregdesign/lantern/server/provider"
	"github.com/anaregdesign/lantern/server/service"
	"github.com/anaregdesign/tarp"
	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/protobuf/proto"
)

const (
	managedScaleChild            = "managed-receipt-scale-child"
	managedScaleLow              = 16
	managedScaleHigh             = 1024
	managedScaleBatch            = 16
	managedScaleKey              = "managed-scale/"
	managedScaleSourceFrameBytes = 8 << 10
	managedScaleD4Key            = "managed-scale-tombstone/"
	managedScaleVertexCausalCap  = managedScaleHigh + managedScaleLow + 8
)

type managedScaleShape struct {
	GraphRows    int
	SourceRows   int
	VertexD4Rows int
}

var managedScaleCases = []struct {
	name  string
	shape managedScaleShape
}{
	{"graph-16", managedScaleShape{GraphRows: managedScaleLow}},
	{"graph-1024", managedScaleShape{GraphRows: managedScaleHigh}},
	{"source-16", managedScaleShape{GraphRows: managedScaleLow, SourceRows: managedScaleLow}},
	{"source-1024", managedScaleShape{GraphRows: managedScaleLow, SourceRows: managedScaleHigh}},
	{"vertex-d4-16", managedScaleShape{GraphRows: managedScaleLow, VertexD4Rows: managedScaleLow}},
	{"vertex-d4-1024", managedScaleShape{GraphRows: managedScaleLow, VertexD4Rows: managedScaleHigh}},
}

func (s managedScaleShape) frameBytes() uint32 {
	if s.SourceRows != 0 {
		return managedScaleSourceFrameBytes
	}
	return 1 << 20
}

var managedScaleGraphBudgets = tarpstorage.Budgets{BTreeMemoryBytes: 4 << 20, ValueCacheBytes: 40 << 20}

func configureManagedScaleBudgets(cfg *provider.Config, shape managedScaleShape) {
	if shape.VertexD4Rows != 0 {
		cfg.Cache.MaxVertexCausalEntries = managedScaleVertexCausalCap
	}
	cfg.Cache.TarpBudgets = managedScaleGraphBudgets
	cfg.Cache.StorageVolumeBudgetBytes = 128 << 20
	cfg.Search.TarpBudgets = tarpstorage.Budgets{BTreeMemoryBytes: 4 << 20, ValueCacheBytes: 8 << 20}
}

func managedScaleSnapshotLimits(shape managedScaleShape) backup.ReceiptSnapshotCollectorLimits {
	const graphFrames, activeReceipts, retiredReceipts = 2048, 32, 32
	return backup.ReceiptSnapshotCollectorLimits{
		MaxFrameBytes: uint64(shape.frameBytes()), MaxFrames: 2 + activeReceipts + retiredReceipts + graphFrames, MaxTransportBytes: 16 << 20,
		MaxCanonicalSpoolBytes: 16 << 20, MaxGraphFrames: graphFrames,
		MaxActiveReceipts: activeReceipts, MaxRetiredEpochs: 32, MaxRetiredReceipts: retiredReceipts, MaxOrigins: 16,
	}
}

// TestManagedReceiptLifecycleScale_RealConnectWire independently varies Graph
// rows, the Sources of one Edge, or Vertex tombstones on the donor and
// pinned predecessor. Each phase verifies the durable selection in its own process.
func TestManagedReceiptLifecycleScale_RealConnectWire(t *testing.T) {
	if n := len(os.Args); n >= 5 && os.Args[n-4] == managedScaleChild {
		phase, dir := os.Args[n-3], os.Args[n-2]
		var shape managedScaleShape
		for _, cell := range managedScaleCases {
			if cell.name == os.Args[n-1] {
				shape = cell.shape
				break
			}
		}
		if shape.GraphRows == 0 || !filepath.IsAbs(dir) {
			t.Fatal("invalid managed scale invocation")
		}
		switch phase {
		case "install":
			installManagedReceiptSelection(t, dir, shape)
		case "reclaim":
			reclaimManagedScalePredecessor(t, dir, shape)
		case "restart":
			restartManagedReceiptSelection(t, dir, "target")
		case "backup":
			backupManagedScaleSelection(t, dir, shape)
		case "restore":
			restoreManagedScaleSelection(t, dir, shape)
		case "verify-restore":
			restartManagedReceiptSelection(t, dir, "restored")
		default:
			t.Fatalf("invalid lifecycle phase %q", phase)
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
	for _, cell := range managedScaleCases {
		t.Run(cell.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, phase := range []string{"install", "reclaim", "restart", "backup", "restore", "verify-restore"} {
				cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestManagedReceiptLifecycleScale_RealConnectWire$",
					"-test.v", "-test.timeout=3m", "--", managedScaleChild, phase, dir, cell.name)
				cmd.Env = append(os.Environ(), "GOMAXPROCS=2", "GOMEMLIMIT=160MiB", "GOGC=100")
				output, err := cmd.CombinedOutput()
				if phase == "install" {
					var exit *exec.ExitError
					if !errors.As(err, &exit) || exit.ExitCode() != managedReceiptExit {
						t.Fatalf("installer did not stop at selection: %v\n%s", err, output)
					}
				} else if err != nil {
					t.Fatalf("%s: %v\n%s", phase, err, output)
				}
				t.Logf("%s PID %d:\n%s", phase, cmd.ProcessState.Pid(), output)
			}
		})
	}
}

func managedScaleVertexKey(index int) string { return fmt.Sprintf("%s%06d", managedScaleKey, index) }

func seedManagedScaleGraph(t *testing.T, ctx context.Context, source receiptProtocolWireServer, count int) {
	t.Helper()
	for start := 0; start < managedScaleHigh; start += managedScaleBatch {
		req := &pb.PutVerticesRequest{Vertices: make([]*pb.Vertex, managedScaleBatch)}
		for i := range req.Vertices {
			index := (start + i) % count
			req.Vertices[i] = &pb.Vertex{Key: managedScaleVertexKey(index), Value: &pb.Vertex_Int64{Int64: int64(index + 1)}}
		}
		response, err := source.raw.PutVertices(ctx, connect.NewRequest(req))
		if err != nil || len(response.Msg.GetOutcomes()) != managedScaleBatch {
			t.Fatalf("seed Graph batch %d: %v", start, err)
		}
		for _, outcome := range response.Msg.GetOutcomes() {
			if outcome != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
				t.Fatalf("seed Graph batch %d: %v", start, outcome)
			}
		}
	}
}

func verifyManagedScaleVertices(ctx context.Context, rows *graphstore.Rows[string, []byte], view *graphstore.ReadView, count int) error {
	lower, upper := tarp.PrefixRange([]byte("data:" + managedScaleKey))
	index := 0
	for key, err := range rows.VertexKeysRange(ctx, view.Rows(), string(lower), string(upper), nil, false) {
		if err != nil {
			return err
		}
		if index >= count || key != "data:"+managedScaleVertexKey(index) {
			return fmt.Errorf("generation %d unexpected scale key %q at %d", view.Generation, key, index)
		}
		row, found, err := rows.GetVertex(view.Snapshot, view.Generation, key)
		if err != nil || !found || len(row.Value) < 2 || row.Value[0] != 1 {
			return fmt.Errorf("generation %d invalid stored scale row %d: %w", view.Generation, index, err)
		}
		var vertex pb.Vertex
		if err := proto.Unmarshal(row.Value[1:], &vertex); err != nil || vertex.GetKey() != key || vertex.GetInt64() != int64(index+1) {
			return fmt.Errorf("generation %d changed scale row %d: %w", view.Generation, index, err)
		}
		index++
	}
	if index != count {
		return fmt.Errorf("generation %d has %d scale rows, want %d", view.Generation, index, count)
	}
	return nil
}

func readManagedScaleJSON(t *testing.T, path string, target any) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, target); err != nil {
		t.Fatal(err)
	}
}

func readManagedScaleSelection(t *testing.T, dir string, shape managedScaleShape) managedReceiptSelection {
	t.Helper()
	var selected managedReceiptSelection
	readManagedScaleJSON(t, filepath.Join(dir, "selection.json"), &selected)
	if selected.Scale != shape || selected.D4.Count != shape.VertexD4Rows || selected.PinnedGeneration == 0 ||
		selected.Witness.Generation <= selected.PinnedGeneration || selected.SelectedRowsDigest == ([32]byte{}) {
		t.Fatal("invalid selected Graph oracle")
	}
	return selected
}

func managedScaleRowsDigest(t *testing.T, db *graphstore.DB, selected managedReceiptSelection) [32]byte {
	t.Helper()
	ctx := t.Context()
	rows, err := graphstore.NewRows(tarp.StringCodec{}, tarp.BytesCodec{})
	if err != nil {
		t.Fatal(err)
	}
	var digest [32]byte
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		if err := verifyManagedScaleState(ctx, rows, view, selected.Scale, selected.D4); err != nil {
			return err
		}
		var err error
		digest, err = graphstore.StateDigest(ctx, view.Generation, view.Snapshot)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return digest
}

func reclaimManagedScalePredecessor(t *testing.T, dir string, shape managedScaleShape) {
	t.Helper()
	selected := readManagedScaleSelection(t, dir, shape)
	db, err := graphstore.OpenExistingWithBudgets(t.Context(), filepath.Join(dir, "target"), selected.Witness.NodeID, managedScaleGraphBudgets)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	before := db.StorageObservation()
	if before.GraphSnapshotGenerationReservations != 1 || before.GraphReadViews != 0 ||
		managedScaleRowsDigest(t, db, selected) != selected.SelectedRowsDigest {
		t.Fatal("post-crash open lost the selected cut or its predecessor reservation")
	}
	finish := startManagedScalePhase("reclaim-predecessor", shape)
	err = db.Reclaim(t.Context())
	finish()
	after := db.StorageObservation()
	if err != nil || after.GraphSnapshotGenerationReservations != 0 || after.GraphReadViews != 0 ||
		managedScaleRowsDigest(t, db, selected) != selected.SelectedRowsDigest {
		t.Fatalf("reclaim did not drain the predecessor while preserving the selected image: %v", err)
	}
}

type managedScaleBackupWitness struct {
	Point       string
	Digest      [32]byte
	Rows        [32]byte
	Application service.TarpBackupWitness
}

func backupManagedScaleSelection(t *testing.T, dir string, shape managedScaleShape) {
	t.Helper()
	selected := readManagedScaleSelection(t, dir, shape)
	cfg, _ := managedReceiptConfig(t, filepath.Join(dir, "target"), selected.Witness.NodeID, provider.ReceiptModeRestart)
	configureManagedScaleBudgets(cfg, shape)
	rt, cleanup, err := provider.NewServingRuntime(cfg.Receipts, cfg.Cache, cfg.Search, cfg.MutationLog, cfg.Replication, cfg.Backup, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	primary, replication := rt.Executor().WithTombstoneTTL(cfg.Replication.TombstoneTTL), rt.Replication()
	certified, err := provider.NewRuntimeCertified(rt, primary, replication, provider.NetConfig{})
	if err != nil {
		t.Fatal(err)
	}
	cfg.Backup.Dir = filepath.Join(dir, "archive")
	cfg.Backup.InstanceID = "managed-scale"
	cfg.Backup.NamespaceFormat = rt.DataNamespaceFormat()
	cfg.Backup.Retain = 1
	backupper, err := provider.NewBackupper(cfg.Backup, cfg.Receipts, rt, primary, certified, prometheus.NewRegistry(), slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	finish := startManagedScalePhase("physical-backup", shape)
	stats, err := backupper.BackupNow(t.Context())
	finish()
	if err != nil || stats.PointID == 0 || stats.RetentionError != nil {
		t.Fatalf("physical Backup did not publish one witnessed point: %+v, %v", stats, err)
	}
	entries, err := os.ReadDir(cfg.Backup.Dir)
	if err != nil || len(entries) != 1 || !entries[0].IsDir() {
		t.Fatalf("unexpected Backup catalog: %v, %v", entries, err)
	}
	point := entries[0].Name()
	raw, err := os.ReadFile(filepath.Join(cfg.Backup.Dir, point, "cut.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cut struct {
		ID          uint64
		Rows        [32]byte
		Application service.TarpBackupWitness
	}
	if err := json.Unmarshal(raw, &cut); err != nil || cut.ID != stats.PointID || cut.Rows != managedScaleRowsDigest(t, rt.GraphStore(), selected) {
		t.Fatalf("published Backup differs from source rows: %v", err)
	}
	application := cut.Application
	if application.ReceiptHighWaterMillis < selected.Witness.ReceiptHighWaterMillis {
		t.Fatal("Backup regressed the selected Receipt clock floor")
	}
	application.ReceiptHighWaterMillis = selected.Witness.ReceiptHighWaterMillis
	if application != selected.Witness {
		t.Fatal("Backup changed the selected application witness")
	}
	witness := managedScaleBackupWitness{Point: point, Digest: sha256.Sum256(raw), Rows: cut.Rows, Application: cut.Application}
	data, err := json.Marshal(witness)
	if err != nil {
		t.Fatal(err)
	}
	if err := createPrivateTestFile(filepath.Join(dir, "backup-oracle.json"), data); err != nil {
		t.Fatal(err)
	}
	t.Logf("physical backup bytes=%d point=%d generation=%d", stats.Bytes, stats.PointID, witness.Application.Generation)
}

func restoreManagedScaleSelection(t *testing.T, dir string, shape managedScaleShape) {
	t.Helper()
	selected := readManagedScaleSelection(t, dir, shape)
	var witness managedScaleBackupWitness
	readManagedScaleJSON(t, filepath.Join(dir, "backup-oracle.json"), &witness)
	if filepath.Base(witness.Point) != witness.Point || witness.Application.NodeID != selected.Witness.NodeID {
		t.Fatal("invalid witnessed Backup point")
	}
	target := filepath.Join(dir, "restored")
	finish := startManagedScalePhase("physical-restore", shape)
	err := backup.RestoreGraphStoreWithBudgets(t.Context(), filepath.Join(dir, "archive", witness.Point), target, "managed-scale",
		witness.Application.NodeID, witness.Digest, managedScaleGraphBudgets)
	finish()
	if err != nil {
		t.Fatal(err)
	}
	db, err := graphstore.OpenExistingWithBudgets(t.Context(), target, witness.Application.NodeID, managedScaleGraphBudgets)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if managedScaleRowsDigest(t, db, selected) != witness.Rows {
		t.Fatal("restore selected different durable rows")
	}
}

type managedScaleMemory struct {
	HeapObjects uint64
	RSS         uint64
	CgroupAnon  uint64
	CgroupFile  uint64
}

func managedScaleReadMemory() managedScaleMemory {
	measure := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
	metrics.Read(measure)
	result := managedScaleMemory{HeapObjects: measure[0].Value.Uint64()}
	raw, _ := os.ReadFile("/proc/self/status")
	for line := range strings.SplitSeq(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 3 && fields[0] == "VmRSS:" {
			value, _ := strconv.ParseUint(fields[1], 10, 64)
			result.RSS = value * 1024
			break
		}
	}
	cgroup, _ := os.ReadFile("/proc/self/cgroup")
	if string(cgroup) != "0::/\n" {
		return result
	}
	stat, _ := os.ReadFile("/sys/fs/cgroup/memory.stat")
	for line := range strings.SplitSeq(string(stat), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		switch fields[0] {
		case "anon":
			result.CgroupAnon, _ = strconv.ParseUint(fields[1], 10, 64)
		case "file":
			result.CgroupFile, _ = strconv.ParseUint(fields[1], 10, 64)
		}
	}
	return result
}

func startManagedScalePhase(phase string, shape managedScaleShape) func() {
	runtime.GC()
	type sample struct {
		Phase        string
		PID, Samples int
		managedScaleShape
		Duration              time.Duration
		Initial, Peak, PostGC managedScaleMemory
	}
	initial := managedScaleReadMemory()
	stop, done := make(chan struct{}), make(chan sample, 1)
	started := time.Now()
	go func() {
		report := sample{Phase: phase, PID: os.Getpid(), managedScaleShape: shape, Samples: 1, Initial: initial, Peak: initial}
		timer := time.NewTicker(2 * time.Millisecond)
		defer timer.Stop()
		for {
			stopped := false
			select {
			case <-timer.C:
			case <-stop:
				stopped = true
			}
			curr := managedScaleReadMemory()
			report.Peak.HeapObjects = max(report.Peak.HeapObjects, curr.HeapObjects)
			report.Peak.RSS = max(report.Peak.RSS, curr.RSS)
			report.Peak.CgroupAnon = max(report.Peak.CgroupAnon, curr.CgroupAnon)
			report.Peak.CgroupFile = max(report.Peak.CgroupFile, curr.CgroupFile)
			report.Samples++
			if stopped {
				done <- report
				return
			}
		}
	}()
	finished := false
	return func() {
		if finished {
			return
		}
		finished = true
		elapsed := time.Since(started)
		close(stop)
		report := <-done
		report.Duration = elapsed
		runtime.GC()
		report.PostGC = managedScaleReadMemory()
		data, err := json.Marshal(report)
		if err != nil {
			panic(err)
		}
		fmt.Fprintf(os.Stderr, "LIFECYCLE_SCALE %s\n", data)
	}
}

func managedScaleSourceID(index int) graphstore.SourceID {
	var id graphstore.SourceID
	id.ContribID[0] = 0x52
	binary.BigEndian.PutUint64(id.ContribID[16:], uint64(index+1))
	return id
}

func managedScaleSourceWeight(index int) float32 {
	return [...]float32{1 << 24, 1, -(1 << 24), 2}[index%4]
}

func managedScaleSourceFold(count int) float32 {
	var weight float32
	for index := range count {
		weight += managedScaleSourceWeight(index)
	}
	return weight
}

func seedManagedScaleSources(t *testing.T, ctx context.Context, source receiptProtocolWireServer, count int) {
	t.Helper()
	if count == 0 {
		return
	}
	// Both cells advance the same Origin sequence and retain the same Relay
	// count. Only the number of distinct Sources per request scales.
	perCall := count / managedScaleLow
	for start := 0; start < count; start += perCall {
		request := &pb.AddEdgesRequest{Edges: make([]*pb.Edge, perCall), ContribIds: make([][]byte, perCall)}
		for offset := range request.Edges {
			index := start + offset
			id := managedScaleSourceID(index)
			request.ContribIds[offset] = id.ContribID[:]
			request.Edges[offset] = &pb.Edge{
				Tail: managedScaleVertexKey(0), Head: managedScaleVertexKey(1), Weight: managedScaleSourceWeight(index),
			}
		}
		result, err := source.raw.AddEdges(ctx, connect.NewRequest(request))
		if err != nil || result.Msg.GetWritten() != int32(perCall) {
			t.Fatalf("seed %d distinct Sources at %d: %v/%v", perCall, start, result, err)
		}
	}
}

func verifyManagedScaleState(ctx context.Context, rows *graphstore.Rows[string, []byte], view *graphstore.ReadView, shape managedScaleShape, expectedD4 managedScaleD4Witness) error {
	if err := verifyManagedScaleVertices(ctx, rows, view, shape.GraphRows); err != nil {
		return err
	}
	if shape.VertexD4Rows != 0 {
		got, err := captureManagedScaleD4(ctx, rows, view, shape.VertexD4Rows)
		if err != nil || got != expectedD4 {
			return fmt.Errorf("selected Vertex D4 witness = %+v/%v, want %+v", got, err, expectedD4)
		}
	}
	if shape.SourceRows == 0 {
		return nil
	}
	key := graphstore.EdgeKey[string]{Tail: "data:" + managedScaleVertexKey(0), Head: "data:" + managedScaleVertexKey(1)}
	header, found, err := rows.GetEdge(view.Snapshot, view.Generation, key)
	if err != nil || !found {
		return fmt.Errorf("scaled Edge header present=%t: %v", found, err)
	}
	var count int
	err = rows.VisitOrderedEdgeSources(ctx, view, key, header, func(id graphstore.SourceID, row graphstore.Source) error {
		if count >= shape.SourceRows || id != managedScaleSourceID(count) ||
			math.Float32bits(row.Weight) != math.Float32bits(managedScaleSourceWeight(count)) ||
			row.HLC == (hlc.Timestamp{}) || !row.Expiration.IsZero() || row.DerivedAggregate {
			return fmt.Errorf("unexpected ordered Source %d: %+v/%+v", count, id, row)
		}
		count++
		return nil
	})
	if err != nil || count != shape.SourceRows {
		return fmt.Errorf("ordered Sources = %d/%v, want %d", count, err, shape.SourceRows)
	}
	edge, err := rows.OrderedEdgeAt(ctx, view.Rows(), key, time.Now())
	if want := managedScaleSourceFold(shape.SourceRows); err != nil || !edge.Found || math.Float32bits(edge.Weight) != math.Float32bits(want) {
		return fmt.Errorf("selected Edge fold = %+v/%v, want %v", edge, err, want)
	}
	return nil
}

type managedScaleD4Witness struct {
	Count    int
	OldestNS int64
	FirstHLC hlc.Timestamp
	Digest   [32]byte
}

func managedScaleD4Vertex(index int) string { return fmt.Sprintf("%s%06d", managedScaleD4Key, index) }

func seedManagedScaleD4(t *testing.T, ctx context.Context, source receiptProtocolWireServer, count int) managedScaleD4Witness {
	t.Helper()
	if count == 0 {
		return managedScaleD4Witness{}
	}
	deleteKeys := func(keys []string) {
		t.Helper()
		response, err := source.raw.DeleteVertices(ctx, connect.NewRequest(&pb.DeleteVerticesRequest{Keys: keys}))
		if err != nil || response.Msg.GetDeleted() != 0 || len(response.Msg.GetExisted()) != len(keys) {
			t.Fatalf("create tombstones for %d absent Vertices: %v/%v", len(keys), response, err)
		}
	}
	perCall := count / managedScaleLow
	for start := 0; start < count; start += perCall {
		keys := make([]string, perCall)
		for offset := range keys {
			keys[offset] = managedScaleD4Vertex(start + offset)
		}
		deleteKeys(keys)
	}
	rows, err := graphstore.NewRows(tarp.StringCodec{}, tarp.BytesCodec{})
	if err != nil {
		t.Fatal(err)
	}
	readAnchor := func() graphstore.Floor {
		t.Helper()
		var first graphstore.Floor
		err := source.runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
			floor, certified, err := rows.CertifiedVertexTombstone(ctx, view.Rows(), "data:"+managedScaleD4Vertex(0))
			if err != nil || !certified || floor == (graphstore.Floor{}) {
				return fmt.Errorf("donor anchor Vertex D4 = %+v/%t/%v", floor, certified, err)
			}
			first = floor
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return first
	}
	first := readAnchor()
	deleteKeys([]string{managedScaleD4Vertex(0)})
	latest := readAnchor()
	if !first.HLC.Less(latest.HLC) || !first.Expiration.Before(latest.Expiration) {
		t.Fatalf("repeated Delete did not advance the anchor HLC and deadline: %+v -> %+v", first, latest)
	}
	var witness managedScaleD4Witness
	if err := source.runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		var err error
		witness, err = captureManagedScaleD4(ctx, rows, view, count)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return witness
}

func captureManagedScaleD4(ctx context.Context, rows *graphstore.Rows[string, []byte], view *graphstore.ReadView, count int) (managedScaleD4Witness, error) {
	var witness managedScaleD4Witness
	digest := sha256.New()
	now := time.Now()
	for entry, err := range rows.FloorsOfKind(ctx, view.Snapshot, view.Generation, graphstore.VertexTombstone) {
		if err != nil {
			return managedScaleD4Witness{}, err
		}
		floor := entry.Floor
		if witness.Count >= count || entry.Key.Key != "data:"+managedScaleD4Vertex(witness.Count) ||
			floor.HLC == (hlc.Timestamp{}) || !now.Before(floor.Expiration) {
			return managedScaleD4Witness{}, fmt.Errorf("unexpected live Vertex D4 %d: %+v", witness.Count, entry)
		}
		var raw [36]byte
		binary.BigEndian.PutUint64(raw[:8], uint64(floor.HLC.WallNs))
		binary.BigEndian.PutUint32(raw[8:12], floor.HLC.Logical)
		copy(raw[12:28], floor.HLC.NodeID[:])
		expiration := floor.Expiration.UnixNano()
		binary.BigEndian.PutUint64(raw[28:], uint64(expiration))
		_, _ = digest.Write(raw[:])
		if witness.Count == 0 {
			witness.FirstHLC = floor.HLC
			witness.OldestNS = expiration
		}
		witness.Count++
		witness.OldestNS = min(witness.OldestNS, expiration)
	}
	if witness.Count != count {
		return managedScaleD4Witness{}, fmt.Errorf("selected Vertex D4 count = %d, want %d", witness.Count, count)
	}
	witness.Digest = [32]byte(digest.Sum(nil))
	return witness, nil
}

func verifyManagedScaleD4Serving(t *testing.T, ctx context.Context, serving receiptProtocolWireServer, selected managedReceiptSelection, restored bool) {
	t.Helper()
	runtime := serving.runtime
	want := selected.D4
	stats := runtime.GraphCache().CausalMetadataStats()
	if stats.MaxVertexEntries != managedScaleVertexCausalCap || stats.VertexOverLimit ||
		stats.OldestVertexRetentionDeadline.UnixNano() != want.OldestNS || !runtime.GraphCache().AppliedTombstoneWitnesses().Vertex.Certified() {
		t.Fatalf("restored Vertex D4 ownership = %+v, want causal cap %d and exact deadline %d", stats, managedScaleVertexCausalCap, want.OldestNS)
	}
	if !restored {
		return
	}
	// Use an admitted, contiguous Original from a new Origin. An old sequence
	// of the donor would be rejected by the Snapshot cutoff before Graph Apply.
	staleOrigin := hlc.NodeID{0x64}
	publicKey := managedScaleD4Vertex(0)
	if err := runtime.Executor().ApplyMutation(ctx, &pb.Mutation{
		NamespaceFormat: runtime.DataNamespaceFormat(), Origin: staleOrigin[:], Seq: 1,
		Hlc: &pb.HLCTimestamp{WallNs: want.FirstHLC.WallNs - 1, NodeId: staleOrigin[:]},
		Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{
			Vertex: &pb.Vertex{Key: "data:" + publicKey, Value: &pb.Vertex_String_{String_: "stale"}},
		}}},
	}); err != nil {
		t.Fatalf("apply covered stale Vertex Original: %v", err)
	}
	if seq, err := runtime.Executor().CommittedOriginSequence(ctx, staleOrigin); err != nil || seq != 1 {
		t.Fatalf("stale Original did not commit as a no-op: %d/%v", seq, err)
	}
	if _, err := serving.raw.GetVertex(ctx, connect.NewRequest(&pb.GetVertexRequest{Key: publicKey})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("older Original resurrected restored tombstone: %v", err)
	}
	_ = managedScaleRowsDigest(t, runtime.GraphStore(), selected)
}
