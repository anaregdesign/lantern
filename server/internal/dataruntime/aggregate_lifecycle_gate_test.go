package dataruntime_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	"github.com/anaregdesign/lantern/core/storage/scratch"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
	"github.com/anaregdesign/lantern/server/backup"
	"github.com/anaregdesign/lantern/server/internal/authorcustody"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/internal/graphstorage"
	"github.com/anaregdesign/lantern/server/internal/historycoverage"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/peerauth"
	"github.com/anaregdesign/lantern/server/service"
	"google.golang.org/protobuf/proto"
)

const (
	enrolledAggregateChild        = "enrolled-aggregate-lifecycle"
	enrolledAggregateTail         = "aggregate/edge/tail"
	enrolledAggregateHead         = "aggregate/edge/head"
	enrolledAggregateTailWrite    = "aggregate/reserved-tail"
	enrolledAggregateBatch        = 8
	enrolledAggregatePayloadBytes = 60 << 10
	enrolledAggregateTransport    = 96 << 20
)

type enrolledAggregateShape struct {
	rows, origins int
}

var enrolledAggregateShapes = [...]enrolledAggregateShape{{16, 4}, {256, 32}}

type enrolledAggregateEvidence struct {
	SeedPID                      int
	Issued                       time.Time
	CA                           []byte
	Peers                        [2]enrolledOriginPeerEvidence
	Donor, Prior                 authorcustody.Cut
	DonorContents, PriorContents [32]byte
	OriginRoot, Frontier         [32]byte
}

type enrolledAggregatePlatform struct {
	ProcessRSSAvailable, CgroupAnonFileAvailable bool
	CgroupMemoryMax, CgroupSwapMax, CgroupCPUMax string
}

type enrolledAggregatePhase struct {
	Name              string
	Started, Duration time.Duration
}

type enrolledAggregateStoreSample struct {
	Phase, Owner               string
	Elapsed                    time.Duration
	GraphRevision              uint64
	OriginRecoveryScratchBytes uint64
	SnapshotTail               *enrolledAggregateTailSample   `json:",omitempty"`
	Exports                    *enrolledAggregateExportSample `json:",omitempty"`
	Graph                      tarpstorage.Observation
}

type enrolledAggregateTailSample struct {
	OccupiedSlots, ChargedEntries, ReservedEncodedBytes int
	CapacityRefusals                                    uint64
}

type enrolledAggregateExportSample struct {
	LogicalBackups, NativeSnapshots int
	ReservedBytes, CapacityRefusals uint64
}

type enrolledAggregateMeasurements struct {
	RowsPerSide, Origins, SeedPID, PID int
	PerServingGraphVolumeBudgetBytes   uint64
	Platform                           enrolledAggregatePlatform
	ProcessAndCgroup                   any
	ServingQuiescent                   any
	Phases                             []enrolledAggregatePhase
	Storage                            []enrolledAggregateStoreSample
	started                            time.Time
}

func observeEnrolledAggregatePlatform() enrolledAggregatePlatform {
	var platform enrolledAggregatePlatform
	status, _ := os.ReadFile("/proc/self/status")
	for line := range strings.SplitSeq(string(status), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 3 && fields[0] == "VmRSS:" && fields[2] == "kB" {
			_, err := strconv.ParseUint(fields[1], 10, 64)
			platform.ProcessRSSAvailable = err == nil
		}
	}
	cgroup, _ := os.ReadFile("/proc/self/cgroup")
	if string(cgroup) != "0::/\n" {
		return platform
	}
	stat, _ := os.ReadFile("/sys/fs/cgroup/memory.stat")
	var anon, file bool
	for line := range strings.SplitSeq(string(stat), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		switch fields[0] {
		case "anon":
			_, err := strconv.ParseUint(fields[1], 10, 64)
			anon = err == nil
		case "file":
			_, err := strconv.ParseUint(fields[1], 10, 64)
			file = err == nil
		}
	}
	platform.CgroupAnonFileAvailable = anon && file
	memoryMax, _ := os.ReadFile("/sys/fs/cgroup/memory.max")
	swapMax, _ := os.ReadFile("/sys/fs/cgroup/memory.swap.max")
	cpuMax, _ := os.ReadFile("/sys/fs/cgroup/cpu.max")
	platform.CgroupMemoryMax = strings.TrimSpace(string(memoryMax))
	platform.CgroupSwapMax = strings.TrimSpace(string(swapMax))
	platform.CgroupCPUMax = strings.TrimSpace(string(cpuMax))
	return platform
}

func (m *enrolledAggregateMeasurements) phase(name string, work func()) {
	start := time.Now()
	work()
	m.Phases = append(m.Phases, enrolledAggregatePhase{Name: name, Started: start.Sub(m.started), Duration: time.Since(start)})
}

func (m *enrolledAggregateMeasurements) store(t *testing.T, phase, owner string, db *graphstore.DB, rt *dataruntime.ServingRuntime) tarpstorage.Observation {
	t.Helper()
	observation := db.StorageObservation()
	if !observation.Open || observation.BTreeMemoryBudgetBytes != uint64(enrolledOriginStorage.BTreeMemoryBytes) ||
		observation.Engine.ValueCache.LimitBytes != uint64(enrolledOriginStorage.ValueCacheBytes) ||
		observation.Engine.ValueCache.UsedBytes > observation.Engine.ValueCache.LimitBytes {
		t.Fatalf("%s %s Graph cache budgets drifted: %+v", phase, owner, observation)
	}
	sample := enrolledAggregateStoreSample{Phase: phase, Owner: owner, Elapsed: time.Since(m.started),
		GraphRevision: db.CommittedRevision(), Graph: observation}
	if rt != nil {
		sample.OriginRecoveryScratchBytes = rt.OriginRecoveryScratchBytes()
		slots, entries, bytes, refusals := rt.Replication().SnapshotTailSample()
		sample.SnapshotTail = &enrolledAggregateTailSample{slots, entries, bytes, refusals}
		logical, native, reserved, capacityRefusals := rt.ExportWorkSample()
		sample.Exports = &enrolledAggregateExportSample{logical, native, reserved, capacityRefusals}
	}
	m.Storage = append(m.Storage, sample)
	return observation
}

// Each cell grows all five axes at once under fixed serving, Relay, and
// Snapshot workspace budgets. The measurement process inherits only durable
// state and a bounded oracle, not the fixture builder's input heap.
func TestEnrolledFixedBudgetAggregateLifecycle(t *testing.T) {
	if n := len(os.Args); n >= 5 && os.Args[n-4] == enrolledAggregateChild {
		phase, dir := os.Args[n-3], os.Args[n-2]
		rows, err := strconv.Atoi(os.Args[n-1])
		if err != nil || !filepath.IsAbs(dir) {
			t.Fatal("invalid enrolled aggregate lifecycle child")
		}
		for _, shape := range enrolledAggregateShapes {
			if rows != shape.rows {
				continue
			}
			switch phase {
			case "seed":
				seedEnrolledAggregate(t, dir, shape)
			case "measure":
				measureEnrolledAggregate(t, dir, shape)
			default:
				t.Fatalf("invalid enrolled aggregate lifecycle phase %q", phase)
			}
			return
		}
		t.Fatal("invalid enrolled aggregate lifecycle shape")
	}
	if os.Getenv("LANTERN_TEST_LIFECYCLE_SCALE") != "1" {
		t.Skip("set LANTERN_TEST_LIFECYCLE_SCALE=1 to run the aggregate measurements")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, shape := range enrolledAggregateShapes {
		t.Run(fmt.Sprintf("rows-%d", shape.rows), func(t *testing.T) {
			dir, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			for _, phase := range []string{"seed", "measure"} {
				cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestEnrolledFixedBudgetAggregateLifecycle$",
					"-test.v", "-test.count=1", "-test.timeout=110s", "--", enrolledAggregateChild, phase, dir, strconv.Itoa(shape.rows))
				cmd.Env = append(os.Environ(), "GOMAXPROCS=2", "GOMEMLIMIT=160MiB", "GOGC=100")
				output, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("%s: %v\n%s", phase, err, output)
				}
				t.Logf("%s PID %d:\n%s", phase, cmd.ProcessState.Pid(), output)
			}
		})
	}
}

func enrolledAggregatePolicy() mutationreceipt.Config {
	return mutationreceipt.Config{Epoch: mutationreceipt.Epoch{0x63}, Retention: time.Hour, MaxEntries: 1024, MaxBytes: 4 << 20}
}

func enrolledAggregateKey(kind string, side, index int) string {
	return fmt.Sprintf("aggregate/%s/%d/%04d", kind, side, index)
}

func enrolledAggregateReceiptID(t *testing.T, epoch mutationreceipt.Epoch, issued time.Time, side, index int) mutationreceipt.ID {
	t.Helper()
	var nonce [24]byte
	nonce[0] = byte(side + 1)
	binary.BigEndian.PutUint64(nonce[16:], uint64(index+1))
	id, err := mutationreceipt.NewID(epoch, issued, nonce)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func seedEnrolledAggregate(t *testing.T, dir string, shape enrolledAggregateShape) {
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	policy := enrolledAggregatePolicy()
	var signedExtras atomic.Pointer[[][]byte]
	seedRoute := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		payloads := signedExtras.Load()
		i, err := strconv.Atoi(strings.TrimPrefix(r.URL.Path, enrolledOriginSeedPath))
		if r.Method != http.MethodGet || err != nil || payloads == nil || i < 0 || i >= len(*payloads) {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write((*payloads)[i])
	})
	prior, donor, coverage := startEnrolledGraphCohortConfigured(t, ctx, &policy, enrolledGraphFixtureOptions{
		Directory: dir, AdditionalAuthors: historycoverage.MaxAuthors - 2, GraphBudgets: enrolledOriginStorage,
		VolumeBytes: enrolledOriginVolume, Seed: seedRoute,
	})

	// Replicate every publication from the predecessor at its own wire rate.
	// The donor subsequently advances alone, forcing a signed retained gap.
	delivered := make(chan error, 1)
	stopSeed := startEnrolledGraphPump(t, ctx, prior, donor, &enrolledGraphApply{
		Executor: donor.runtime.Executor(),
		apply: func(ctx context.Context, m *pb.Mutation) error {
			err := donor.runtime.Executor().ApplyMutation(ctx, m)
			select {
			case delivered <- err:
			case <-ctx.Done():
			}
			return err
		},
	}, pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT)
	waitDelivery := func() {
		t.Helper()
		select {
		case err := <-delivered:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal("donor missed the predecessor's Original")
		}
	}
	if _, err := prior.runtime.Executor().Public().PutVertices(ctx, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{
		{Key: enrolledAggregateTail}, {Key: enrolledAggregateHead},
	}}); err != nil {
		t.Fatal(err)
	}
	waitDelivery()
	issued := time.Now().UTC().Add(-time.Second).Truncate(time.Millisecond)
	fillEnrolledAggregate(t, ctx, prior, policy, issued, shape, 0, waitDelivery)
	stopSeed()
	fillEnrolledAggregate(t, ctx, donor, policy, issued, shape, 1, func() {})
	if _, err := donor.runtime.Executor().Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "aggregate/seed"}}); err != nil {
		t.Fatal(err)
	}
	base := readEnrolledGraphOriginal(t, ctx, prior, donor, enrolledOriginCut(t, ctx, donor).LocalSeq, true)
	if base.GetOp().GetReplicatedPutVertices() == nil && base.GetOp().GetPutVertex() == nil && base.GetOp().GetPutVertices() == nil {
		t.Fatal("donor fixture did not expose an enrolled Put Original")
	}
	_, cohort, low, high, err := prior.store.CheckLocalTimeBounds(ctx)
	if err != nil {
		t.Fatal(err)
	}
	payloads := make([][]byte, shape.origins-2)
	for i := range payloads {
		extra := prior.fixtureRosterKeys[i]
		wire := proto.CloneOf(base)
		wire.D4OriginalProof = nil
		wire.Origin, wire.Seq = extra.origin[:], 1
		wire.Hlc.NodeId = extra.origin[:]
		wire.Hlc.WallNs += int64(i + 1)
		if err := dataruntime.SignEnrolledLifecycleOriginal(wire, extra.key, coverage, cohort, low, high); err != nil {
			t.Fatal(err)
		}
		payloads[i], err = proto.Marshal(wire)
		if err != nil {
			t.Fatal(err)
		}
	}
	signedExtras.Store(&payloads)
	for i, expected := range payloads {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, prior.member.Origin+enrolledOriginSeedPath+strconv.Itoa(i), nil)
		if err != nil {
			t.Fatal(err)
		}
		res, err := donor.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		admission, admitted := peerauth.ResponseAdmission(res)
		raw, err := io.ReadAll(io.LimitReader(res.Body, enrolledOriginFrame+1))
		closeErr := res.Body.Close()
		wire := new(pb.Mutation)
		if !admitted || admission.Member() != prior.member || res.StatusCode != http.StatusOK ||
			errors.Join(err, closeErr) != nil || !bytes.Equal(raw, expected) || proto.Unmarshal(raw, wire) != nil {
			t.Fatalf("extra Origin %d did not arrive as one exact TLS frame", i)
		}
		if err := donor.runtime.Executor().ApplyMutation(peerauth.WithResponseAdmission(ctx, admission), wire); err != nil {
			t.Fatalf("apply signed extra Origin %d: %v", i, err)
		}
	}

	evidence := enrolledAggregateEvidence{SeedPID: os.Getpid(), Issued: issued, CA: prior.fixtureCA}
	evidence.Prior, evidence.Donor = enrolledOriginCut(t, ctx, prior), enrolledOriginCut(t, ctx, donor)
	if evidence.Prior.Original == ([32]byte{}) || evidence.Prior.Receipt.Count != uint64(shape.rows) ||
		evidence.Donor.Receipt.Count != uint64(2*shape.rows) || evidence.Donor.LocalSeq-evidence.Prior.LocalSeq <= enrolledOriginRelayCap {
		t.Fatalf("seed did not produce the aggregate cuts and a retained gap: %+v / %+v", evidence.Prior, evidence.Donor)
	}
	evidence.PriorContents = enrolledAggregateContents(t, ctx, prior, policy, issued, shape, 1)
	evidence.DonorContents = enrolledAggregateContents(t, ctx, donor, policy, issued, shape, 2)
	evidence.OriginRoot, evidence.Frontier = enrolledAggregateFrontier(t, ctx, donor, shape)
	for i, peer := range []*enrolledGraphPeer{prior, donor} {
		evidence.Peers[i] = enrolledOriginPeerEvidence{Identity: peer.identity, Member: peer.member, Domain: peer.storeOptions.Domain,
			Operator: peer.storeOptions.Key, Windows: peer.storeOptions.SelfCertificates, Certificate: peer.workload.Certificate, Key: peer.key}
		closeEnrolledOriginPeer(t, peer)
		peer.runtime, peer.store, peer.db, peer.custody = nil, nil, nil, nil
	}
	raw, err := json.Marshal(evidence)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "aggregate-oracle.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func fillEnrolledAggregate(t *testing.T, ctx context.Context, p *enrolledGraphPeer, policy mutationreceipt.Config, issued time.Time, shape enrolledAggregateShape, side int, committed func()) {
	t.Helper()
	public := p.runtime.Executor().Public()
	endpoint, err := public.GetReceiptCapability(ctx, &pb.GetReceiptCapabilityRequest{})
	if err != nil || !endpoint.GetEnabled() {
		t.Fatalf("Receipt endpoint unavailable: %v", err)
	}
	payload := strings.Repeat(string(rune('a'+side)), enrolledAggregatePayloadBytes)
	for start := 0; start < shape.rows; start += enrolledAggregateBatch {
		var group [16]byte
		group[0] = byte(side + 1)
		binary.BigEndian.PutUint64(group[8:], uint64(start+1))
		put := &pb.PutVerticesRequest{ReceiptContext: &pb.MutationReceiptContext{LogicalCallId: group[:], Endpoint: endpoint.GetEndpoint()}}
		for i := start; i < start+enrolledAggregateBatch; i++ {
			key := enrolledAggregateKey("vertex", side, i)
			put.Vertices = append(put.Vertices, &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: payload + key}})
			put.ReceiptContext.OperationIds = append(put.ReceiptContext.OperationIds, enrolledAggregateReceiptID(t, policy.Epoch, issued, side, i).Bytes())
		}
		out, err := public.PutVertices(ctx, put)
		if err != nil || len(out.GetOutcomes()) != enrolledAggregateBatch {
			t.Fatalf("aggregate Receipt Put %d/%d: %v", side, start, err)
		}
		for _, status := range out.GetOutcomes() {
			if status != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
				t.Fatalf("unexpected aggregate Receipt Put result %v", status)
			}
		}
		committed()
		floor := &pb.DeleteVerticesRequest{}
		for i := start; i < start+enrolledAggregateBatch; i++ {
			floor.Keys = append(floor.Keys, enrolledAggregateKey("floor", side, i))
		}
		deleted, err := public.DeleteVertices(ctx, floor)
		if err != nil || deleted.GetDeleted() != 0 || len(deleted.GetExisted()) != enrolledAggregateBatch {
			t.Fatalf("aggregate signed Vertex floors %d/%d: %v", side, start, err)
		}
		committed()
	}
	for start := 0; start < 2*shape.rows; start += enrolledAggregateBatch {
		adds := &pb.AddEdgesRequest{}
		for i := start; i < start+enrolledAggregateBatch; i++ {
			id := enrolledAggregateSourceID(side, i)
			adds.ContribIds = append(adds.ContribIds, id[:])
			adds.Edges = append(adds.Edges, &pb.Edge{Tail: enrolledAggregateTail, Head: enrolledAggregateHead, Weight: float32(i%4 + 1)})
		}
		out, err := public.AddEdges(ctx, adds)
		if err != nil || out.GetWritten() != enrolledAggregateBatch {
			t.Fatalf("aggregate signed Sources %d/%d: %v", side, start, err)
		}
		committed()
	}
}

func enrolledAggregateSourceID(side, index int) [24]byte {
	id := [24]byte{0x52, byte(side + 1)}
	binary.BigEndian.PutUint64(id[16:], uint64(index+1))
	return id
}

// The oracle verifies each expected key and streams exact causal and Receipt
// evidence into a digest. It holds no growing collection of decoded rows.
func enrolledAggregateContents(t *testing.T, ctx context.Context, p *enrolledGraphPeer, policy mutationreceipt.Config, issued time.Time, shape enrolledAggregateShape, sides int) [32]byte {
	t.Helper()
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.New()
	encode := json.NewEncoder(digest)
	err = p.db.WithReadView(func(view *graphstore.ReadView) error {
		for side := range sides {
			payload := strings.Repeat(string(rune('a'+side)), enrolledAggregatePayloadBytes)
			for i := range shape.rows {
				key := enrolledAggregateKey("vertex", side, i)
				v, found, err := rows.GetVertex(view.Snapshot, view.Generation, keyspace.DataPrefix+key)
				if err != nil || !found || v.Value.GetString_() != payload+key {
					return fmt.Errorf("wrong exact Vertex at %s: %v", key, err)
				}
				if err := encode.Encode(v.HLC); err != nil {
					return err
				}
				floorKey := enrolledAggregateKey("floor", side, i)
				floor, found, err := rows.GetFloor(view.Snapshot, view.Generation, graphstore.FloorKey[string]{
					Kind: graphstore.VertexTombstone, Key: keyspace.DataPrefix + floorKey,
				})
				if err != nil || !found || floor.HLC == (hlc.Timestamp{}) || !time.Now().Before(floor.Expiration) {
					return fmt.Errorf("wrong retained Vertex floor at %s: %v", floorKey, err)
				}
				if err := encode.Encode(floor); err != nil {
					return err
				}
				id := enrolledAggregateReceiptID(t, policy.Epoch, issued, side, i)
				receipt, err := dataruntime.ReceiptRowAtTestCut(ctx, view, id.Bytes())
				if err != nil || len(receipt) == 0 {
					return fmt.Errorf("missing exact Original for Vertex %s: %v", key, err)
				}
				var size [8]byte
				binary.BigEndian.PutUint64(size[:], uint64(len(receipt)))
				_, _ = digest.Write(size[:])
				_, _ = digest.Write(receipt)
			}
		}
		edge := graphstore.EdgeKey[string]{Tail: keyspace.DataPrefix + enrolledAggregateTail, Head: keyspace.DataPrefix + enrolledAggregateHead}
		sources := 0
		for entry, err := range rows.Sources(ctx, view.Snapshot, view.Generation, edge) {
			if err != nil {
				return err
			}
			side, index := int(entry.ID.ContribID[1])-1, binary.BigEndian.Uint64(entry.ID.ContribID[16:])
			if side < 0 || side >= sides || index < 1 || index > uint64(2*shape.rows) ||
				entry.ID.ContribID != enrolledAggregateSourceID(side, int(index-1)) ||
				entry.Source.Weight != float32((index-1)%4+1) || entry.Source.HLC == (hlc.Timestamp{}) ||
				entry.ID.Ordinal != 0 || entry.Source.DerivedAggregate {
				return fmt.Errorf("wrong retained Source %x: %+v", entry.ID, entry.Source)
			}
			if err := encode.Encode(entry); err != nil {
				return err
			}
			sources++
		}
		if sources != 2*shape.rows*sides {
			return fmt.Errorf("expected %d exact Sources, found %d", 2*shape.rows*sides, sources)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return [32]byte(digest.Sum(nil))
}

func enrolledAggregateFrontier(t *testing.T, ctx context.Context, p *enrolledGraphPeer, shape enrolledAggregateShape) (root, fingerprint [32]byte) {
	t.Helper()
	if err := p.db.WithReadView(func(view *graphstore.ReadView) error {
		witness, err := p.runtime.TarpBackupWitness(view.Snapshot, view.Generation)
		if err != nil || witness.OriginCount != uint64(shape.origins) || witness.OriginRoot == ([32]byte{}) {
			return fmt.Errorf("wrong durable Origin root or count %d: %v", witness.OriginCount, err)
		}
		root = witness.OriginRoot
		for i := range shape.origins - 2 {
			id := hlc.NodeID{0xfe, byte(i + 3)}
			point, err := dataruntime.EnrolledLifecycleOrigin(ctx, p.runtime, view, id)
			if err != nil || point.LastSeq != 1 || point.LastHLC.NodeID != id || point.LastHLC.WallNs == 0 {
				return fmt.Errorf("wrong exact selected Origin point %x: %+v, %v", id, point, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	frontier, err := p.runtime.Executor().CaptureSubscribeResumeFrontier(ctx, enrolledOriginSpool)
	if err != nil {
		t.Fatal(err)
	}
	defer frontier.Close()
	count, fingerprint := frontier.Witness()
	if count != uint64(shape.origins) || fingerprint == ([32]byte{}) {
		t.Fatalf("wrong counted Resume frontier %d/%x", count, fingerprint)
	}
	for i := range historycoverage.MaxAuthors - 2 {
		id := hlc.NodeID{0xfe, byte(i + 3)}
		point, found, err := frontier.Point(ctx, id)
		if err != nil || found != (i < shape.origins-2) || found && point.LastSeq != 1 {
			t.Fatalf("counted signed Origin %x = %+v, present=%t: %v", id, point, found, err)
		}
	}
	return root, fingerprint
}

func newEnrolledAggregateInstaller(t *testing.T, p *enrolledGraphPeer, policy mutationreceipt.Config, spool string) *backup.ReceiptSnapshotInstaller {
	t.Helper()
	const maxGraphFrames = 4096
	collector, err := backup.NewReceiptSnapshotCollector(backup.ReceiptSnapshotCollectorConfig{
		TempDir: spool, ExpectedNamespaceFormat: keyspace.Version, ExpectedPolicy: policy, DefaultTTL: time.Hour,
		Limits: backup.ReceiptSnapshotCollectorLimits{
			MaxFrameBytes: enrolledGraphSendLimit, MaxFrames: 2 + 2*uint64(policy.MaxEntries) + maxGraphFrames, MaxGraphFrames: maxGraphFrames,
			MaxTransportBytes: enrolledAggregateTransport, MaxCanonicalSpoolBytes: enrolledAggregateTransport,
			MaxActiveReceipts: uint64(policy.MaxEntries), MaxRetiredEpochs: uint64(policy.MaxEntries),
			MaxRetiredReceipts: uint64(policy.MaxEntries), MaxOrigins: historycoverage.MaxAuthors,
		},
		ExpectedRetiredConfig:  mutationreceipt.RetiredCatalogConfig{ActiveEpoch: policy.Epoch, MaxEntries: policy.MaxEntries, MaxBytes: policy.MaxBytes},
		VerifyRelationshipKeys: p.db.VerifyOrderedScratchKeys, CanonicalSpoolVolumeBudget: p.db.VolumeBudget(),
	})
	if err != nil {
		t.Fatal(err)
	}
	installer, err := backup.NewReceiptSnapshotInstaller(collector, p.runtime.Executor(), nil)
	if err != nil {
		t.Fatal(err)
	}
	return installer
}

func measureEnrolledAggregate(t *testing.T, dir string, shape enrolledAggregateShape) {
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	policy := enrolledAggregatePolicy()
	var oracle enrolledAggregateEvidence
	if raw := readPhysicalReceiptCustodyFile(t, filepath.Join(dir, "aggregate-oracle.json"), 32<<10); json.Unmarshal(raw, &oracle) != nil || oracle.SeedPID == os.Getpid() {
		t.Fatal("invalid independent aggregate oracle")
	}
	ca, err := x509.ParseCertificate(oracle.CA)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	measurements := enrolledAggregateMeasurements{
		RowsPerSide: shape.rows, Origins: shape.origins, SeedPID: oracle.SeedPID, PID: os.Getpid(),
		PerServingGraphVolumeBudgetBytes: enrolledOriginVolume, Platform: observeEnrolledAggregatePlatform(),
	}
	measurements.ProcessAndCgroup = dataruntime.MeasureEnrolledLifecyclePhase("aggregate lifecycle", func() {
		measurements.started = time.Now()
		exerciseEnrolledAggregate(t, ctx, dir, shape, policy, oracle, roots, &measurements)
	})
	t.Log("Aggregate memory provenance: 2ms sampling from before cold startup through native catalog Backup, terminal author freeze and witnessed Restore cleanup. " +
		"Go heap object bytes and Linux process VmRSS are independent measurements. ServingQuiescent samples both serving Graphs after forced GC. " +
		"The complete lifecycle's final retained sample follows Restore cleanup with only the donor serving. " +
		"Namespace-root cgroup v2 anon/file counts include all charged processes and files, including cached fixture seed pages. " +
		"The sampled peaks are independent and include the test assertions and sampler. Platform availability flags qualify zero values. " +
		"Tarp cache usage is logical, the B+tree gauge is a configured budget, and GraphStore observations are points in time except the per-open row-run peaks.")
	raw, err := json.Marshal(measurements)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("ENROLLED_AGGREGATE_LIFECYCLE_MEASURE %s", raw)
	t.Logf("ENROLLED_AGGREGATE_LIFECYCLE_PASS vertices=%d sourceRows=%d vertexFloors=%d activeReceipts=%d origins=%d pinnedPredecessor=true publicHTTP2=true blockedPublicExport=true verifiedTail=true cold=true nativeArchive=true typedCatalog=true frozenCustody=true",
		2*shape.rows, 4*shape.rows, 2*shape.rows, 2*shape.rows, shape.origins)
}

func exerciseEnrolledAggregate(t *testing.T, ctx context.Context, dir string, shape enrolledAggregateShape, policy mutationreceipt.Config,
	oracle enrolledAggregateEvidence, roots *x509.CertPool, measurements *enrolledAggregateMeasurements,
) {
	t.Helper()
	issued := oracle.Issued
	open := func(index int, clock int64) (*enrolledGraphPeer, func()) {
		peer := openEnrolledLifecyclePeer(t, ctx, dir, index, oracle.Peers[index], roots, &policy, time.UnixMilli(clock))
		closePeer := sync.OnceFunc(func() { closeEnrolledOriginPeer(t, peer) })
		t.Cleanup(closePeer)
		return peer, closePeer
	}
	var closeReceiver func()
	var donor, receiver *enrolledGraphPeer
	measurements.phase("donor-cold-startup", func() { donor, _ = open(1, oracle.Donor.Receipt.HighWaterMillis) })
	measurements.store(t, "donor-cold-startup", "donor", donor.db, donor.runtime)
	donorPublic, stopDonorPublic := startEnrolledAggregatePublic(donor)
	defer stopDonorPublic()
	measurements.phase("predecessor-cold-startup", func() { receiver, closeReceiver = open(0, oracle.Prior.Receipt.HighWaterMillis) })
	measurements.store(t, "predecessor-cold-startup", "receiver-predecessor", receiver.db, receiver.runtime)
	receiverPublic, stopReceiverPublic := startEnrolledAggregatePublic(receiver)
	defer stopReceiverPublic()
	if got := enrolledOriginCut(t, ctx, donor); got != oracle.Donor {
		t.Fatalf("donor cold startup changed exact selected cut: got %+v, want %+v", got, oracle.Donor)
	}
	if got := enrolledOriginCut(t, ctx, receiver); got != oracle.Prior {
		t.Fatalf("predecessor cold startup changed exact selected cut: got %+v, want %+v", got, oracle.Prior)
	}
	if root, frontier := enrolledAggregateFrontier(t, ctx, donor, shape); root != oracle.OriginRoot || frontier != oracle.Frontier {
		t.Fatal("cold donor altered the exact signed frontier")
	}
	if got := enrolledAggregateContents(t, ctx, receiver, policy, issued, shape, 1); got != oracle.PriorContents {
		t.Fatal("cold predecessor changed the exact selected Graph or Originals")
	}
	spool := filepath.Join(dir, "aggregate-spool")
	if err := os.Mkdir(spool, 0o700); err != nil {
		t.Fatal(err)
	}
	old, err := receiver.db.ReadForQuery()
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	if old.Generation != oracle.Prior.Generation || old.Revision != oracle.Prior.Revision {
		t.Fatal("old query pin is not the original selected cut")
	}

	var selectedRoot, selectedFrontier [32]byte
	measurements.phase("signed-snapshot-serving-and-pinned-predecessor", func() {
		exportCtx, stopExport := context.WithCancel(ctx)
		defer stopExport()
		export, err := receiverPublic.BackupSnapshot(exportCtx, connect.NewRequest(&pb.BackupSnapshotRequest{
			VertexPrefix: "aggregate/vertex/",
		}))
		if err != nil {
			t.Fatal(err)
		}
		defer export.Close()
		if !export.Receive() || export.Msg().GetVertex().GetKey() != enrolledAggregateKey("vertex", 0, 0) {
			t.Fatal("public Backup did not open the predecessor cut", export.Err())
		}
		awaitEnrolledAggregateExport(t, ctx, receiver, true)

		candidateReady, releaseCandidate := make(chan struct{}), make(chan struct{})
		proceed := sync.OnceFunc(func() { close(releaseCandidate) })
		defer proceed()
		var ready sync.Once
		receiver.beforeAuthorSnapshotSettlement = func(ctx context.Context, state authorcustody.State) error {
			ready.Do(func() { close(candidateReady) })
			select {
			case <-releaseCandidate:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		run, stop := startEnrolledReceiptSnapshotPump(t, ctx, donor, receiver, newEnrolledAggregateInstaller(t, receiver, policy, spool))
		defer stop()
		select {
		case <-candidateReady:
		case got := <-run.attempts:
			t.Fatalf("Snapshot ended before overlapping old pin and durable candidate: %v", got.err)
		case <-ctx.Done():
			t.Fatal("signed Snapshot did not reach its pending selection")
		}
		measurements.store(t, "signed-snapshot-paused", "receiver", receiver.db, receiver.runtime)
		measurements.store(t, "signed-snapshot-paused", "donor", donor.db, donor.runtime)
		awaitEnrolledAggregateExport(t, ctx, receiver, true)

		// Serve an application lookup and a new authenticated donor Original
		// while the receiver has both positions and the old pinned query owns
		// its payload. This Original travels through the signed reserved tail.
		enrolledAggregateReadProbes(t, ctx, donorPublic, shape)
		put, err := donorPublic.PutVertex(ctx, connect.NewRequest(&pb.PutVertexRequest{Vertex: &pb.Vertex{
			Key: enrolledAggregateTailWrite, Value: &pb.Vertex_Int64{Int64: int64(shape.rows)},
		}}))
		if err != nil || put.Msg.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
			t.Fatalf("write signed tail through public HTTP/2: %v, %v", put, err)
		}
		if err := verifyEnrolledAggregatePin(ctx, old, oracle.Prior.Rows); err != nil {
			t.Fatal(err)
		}
		proceed()
		got := run.await(t, ctx)
		if got.err != nil || got.coverage != receiver.runtime.LiveSnapshotCoverage() || got.cut.Proof == ([32]byte{}) ||
			got.cut.Generation != oracle.Donor.Generation || got.cut.Revision != oracle.Donor.Revision ||
			got.result.Header.GetCutoffLocalSeq() != oracle.Donor.LocalSeq ||
			got.result.Header.GetReceiptMetadata().GetOriginSection().GetCount() != uint64(shape.origins) {
			t.Fatalf("wire did not select the exact signed aggregate cut: %+v, %v", got.cut, got.err)
		}
		select {
		case <-run.ready:
		case <-ctx.Done():
			t.Fatal("aggregate Snapshot did not claim the responder's reserved tail")
		}
		awaitEnrolledAggregateTail(t, ctx, receiverPublic, shape)
		stop()
		if got := measurements.store(t, "selected-with-predecessor-pinned", "receiver", receiver.db, receiver.runtime); got.GraphRetiredPinnedGenerations != 1 || got.GraphSnapshotGenerationReservations != 1 {
			t.Fatalf("aggregate Snapshot did not retain its charged predecessor: %+v", got)
		}
		awaitEnrolledAggregateExport(t, ctx, receiver, true)
		stopExport()
		_ = export.Close()
		awaitEnrolledAggregateExport(t, ctx, receiver, false)
		measurements.store(t, "public-export-cancelled", "receiver", receiver.db, receiver.runtime)
		if err := verifyEnrolledAggregatePin(ctx, old, oracle.Prior.Rows); err != nil {
			t.Fatal(err)
		}
		selectedRoot, selectedFrontier = enrolledAggregateFrontier(t, ctx, donor, shape)
		if got, frontier := enrolledAggregateFrontier(t, ctx, receiver, shape); got != selectedRoot || frontier != selectedFrontier {
			t.Fatal("signed reserved tail did not preserve the donor's exact frontier")
		}
	})
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	measurements.phase("predecessor-retirement", func() {
		// Admission runs one bounded reclaim turn. Larger predecessors need
		// several turns even with the last borrower closed.
		const maxRetirementTurns = 64
		for turn := range maxRetirementTurns {
			err := receiver.db.PrepareSnapshotGeneration(ctx)
			if errors.Is(err, graphstore.ErrSnapshotReclaimPending) {
				continue
			}
			released := measurements.store(t, "predecessor-released", "receiver", receiver.db, receiver.runtime)
			if err != nil || released.GraphSnapshotGenerationReservations != 0 || released.GraphRetiredPinnedGenerations != 0 {
				t.Fatalf("old aggregate pin did not drain its generation reservation: %v", err)
			}
			t.Logf("aggregate predecessor released after %d bounded reclamation turns", turn+1)
			return
		}
		t.Fatal("aggregate predecessor retained its generation reservation across all reclaim turns")
	})
	selected := enrolledOriginCut(t, ctx, receiver)
	if selected.Origin != oracle.Prior.Origin || selected.Original != oracle.Prior.Original ||
		selected.Receipt.Epoch != policy.Epoch || selected.Receipt.Generation == oracle.Prior.Receipt.Generation ||
		selected.Receipt.Count != uint64(2*shape.rows) {
		t.Fatalf("aggregate transfer changed local custody or exact Receipt cardinality: %+v", selected)
	}
	stopReceiverPublic()
	closeReceiver()
	measurements.phase("receiver-cold-startup", func() { receiver, closeReceiver = open(0, selected.Receipt.HighWaterMillis) })
	measurements.store(t, "receiver-cold-startup", "receiver-reopened", receiver.db, receiver.runtime)
	reopenedPublic, stopReopenedPublic := startEnrolledAggregatePublic(receiver)
	defer stopReopenedPublic()
	if got := enrolledOriginCut(t, ctx, receiver); got != selected {
		t.Fatalf("cold startup changed the exact selected aggregate cut: %+v", got)
	}
	measurements.phase("cold-selected-graph-receipts-and-origins", func() {
		if got := enrolledAggregateContents(t, ctx, receiver, policy, issued, shape, 2); got != oracle.DonorContents {
			t.Fatal("receiver altered exact Graph, Sources, causal floors or Receipt Originals")
		}
		if got, fingerprint := enrolledAggregateFrontier(t, ctx, receiver, shape); got != selectedRoot || fingerprint != selectedFrontier {
			t.Fatal("cold startup changed the served exact Origin frontier")
		}
		enrolledAggregateReadProbes(t, ctx, reopenedPublic, shape)
		awaitEnrolledAggregateTail(t, ctx, reopenedPublic, shape)
	})
	awaitEnrolledSnapshotTailRelease(t, ctx, donor)
	archiveRoot := t.TempDir()
	defer func() {
		if err := os.RemoveAll(archiveRoot); err != nil {
			t.Error(err)
		}
	}()
	var archive enrolledAggregateArchive
	measurements.phase("native-catalog-backup", func() {
		archive = backupEnrolledAggregate(t, ctx, receiver, selected, filepath.Join(archiveRoot, "catalog"))
		measurements.store(t, "published-native-catalog-point", "receiver-reopened", receiver.db, receiver.runtime)
	})
	measurements.ServingQuiescent = dataruntime.MeasureEnrolledLifecyclePhase("two-serving-nodes-quiescent", func() {
		for _, owner := range []struct {
			name string
			peer *enrolledGraphPeer
		}{{"donor", donor}, {"receiver-reopened", receiver}} {
			observed := measurements.store(t, "quiescent-post-GC", owner.name, owner.peer.db, owner.peer.runtime)
			if observed.GraphReadViews != 0 || observed.GraphRowRunOpenFiles != 0 ||
				observed.GraphSnapshotGenerationReservations != 0 || observed.GraphScratchVolumeAccountedBytes != 0 {
				t.Fatalf("%s retained a Graph pin, plan, workspace or generation slot after drain: %+v", owner.name, observed)
			}
		}
	})
	measurements.phase("author-stop-and-freeze", func() {
		stopReopenedPublic()
		closeReceiver()
		freezeEnrolledAggregateArchive(t, ctx, receiver, donor.identity.Member, selected, &policy, archive.volume)
	})
	measurements.phase("witnessed-native-restore", func() {
		verifyEnrolledAggregateNativeArchive(t, ctx, receiver, archive, filepath.Join(archiveRoot, "restored"), selected,
			policy, issued, shape, oracle.DonorContents, measurements)
	})
}

const enrolledAggregateBackupInstance = "aggregate-receiver"

type enrolledAggregateArchive struct {
	point     string
	cutDigest [32]byte
	sequence  uint64
	volume    *scratch.VolumeBudget
	before    scratch.VolumeObservation
}

func backupEnrolledAggregate(t *testing.T, ctx context.Context, owner *enrolledGraphPeer, selected authorcustody.Cut, catalog string) enrolledAggregateArchive {
	t.Helper()
	archive := enrolledAggregateArchive{volume: owner.db.VolumeBudget()}
	if archive.volume == nil {
		t.Fatal("aggregate native Backup requires the serving Graph's shared volume admission")
	}
	archive.before = archive.volume.Observe()
	if err := owner.db.WithReadView(func(view *graphstore.ReadView) error {
		cut, err := dataruntime.ReadAuthorCustodyCut(ctx, view, keyspace.Version, true)
		archive.sequence = view.Snapshot.Sequence()
		if err != nil || cut != selected || archive.sequence == 0 {
			return fmt.Errorf("native Backup input differs from the exact selected cut: %+v, %v", cut, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	backupper := backup.NewGraphStore(owner.runtime, backup.Config{
		Dir: catalog, InstanceID: enrolledAggregateBackupInstance, NamespaceFormat: keyspace.Version,
	}, nil, nil)
	stats, err := backupper.BackupNow(ctx)
	if err != nil || stats.PointID == 0 || stats.Members != 2 || stats.Bytes == 0 || stats.RetentionError != nil {
		t.Fatalf("native Backup did not publish a complete catalog point: %+v, %v", stats, err)
	}
	instanceHash := sha256.Sum256([]byte(enrolledAggregateBackupInstance))
	archive.point = filepath.Join(catalog, fmt.Sprintf("lantern-tarp-%x-%020d", instanceHash, stats.PointID))
	cut := readPhysicalReceiptCustodyFile(t, filepath.Join(archive.point, "cut.json"), 8192)
	if len(cut) == 0 {
		t.Fatal("published native Backup lacks its application witness")
	}
	archive.cutDigest = sha256.Sum256(cut)
	if after := archive.volume.Observe(); after != archive.before {
		t.Fatalf("published native Backup retained workspace: before %+v, after %+v", archive.before, after)
	}
	return archive
}

func freezeEnrolledAggregateArchive(t *testing.T, ctx context.Context, peer *enrolledGraphPeer, donor [16]byte,
	selected authorcustody.Cut, policy *mutationreceipt.Config, volume *scratch.VolumeBudget,
) {
	t.Helper()
	db, err := graphstore.OpenExistingWithBudgets(ctx, peer.graphPath, peer.identity.Origin, enrolledOriginStorage)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	}()
	if err := db.SetVolumeBudget(volume); err != nil {
		t.Fatal(err)
	}
	journal, err := authorcustody.OpenBound(peer.custodyPath, peer.identity.Digest())
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := journal.Close(); err != nil {
			t.Error(err)
		}
	}()
	state, err := journal.State()
	if err != nil || state.Phase != authorcustody.Active || state.Pending != nil {
		t.Fatalf("expected the stopped receiver's settled active custody: %v, %v", state.Phase, err)
	}
	coverage, err := dataruntime.ReadAuthorCoverageSelection(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	verified, err := historycoverage.RestoreSelected(coverage.Certificate, peer.storeOptions.Domain, peer.storeOptions.Key, coverage.Roster,
		historycoverage.Selection{Epoch: state.Epoch.Number, Certificate: state.Epoch.Certificate, ActiveRoster: state.Epoch.Roster})
	if err != nil {
		t.Fatal(err)
	}
	// The receiving author can freeze from captured custody after replacement.
	// The donor of a future successor has its own retained-Original requirement.
	frozen, err := dataruntime.VerifyStoppedAuthorCut(ctx, db, keyspace.Version, verified, policy, false)
	if err != nil || frozen != selected {
		t.Fatalf("stopped receiver differs from its final published cut: %+v, %v", frozen, err)
	}
	starts := max(time.Now().UnixNano(), state.Epoch.Starts)
	transition := historycoverage.Transition{
		Domain: peer.identity.Domain, PreviousEpoch: state.Epoch.Number, Epoch: state.Epoch.Number + 1,
		PreviousCertificate: state.Epoch.Certificate, PredecessorRoster: state.Epoch.Roster, ActiveRoster: state.Epoch.Roster,
		Donor: donor, Starts: starts, Ends: starts + int64(time.Minute),
	}
	if _, err := journal.Freeze(state.Epoch, frozen, transition, peer.key); err != nil {
		t.Fatal(err)
	}
}

func verifyEnrolledAggregateNativeArchive(t *testing.T, ctx context.Context, peer *enrolledGraphPeer, archive enrolledAggregateArchive,
	destination string, selected authorcustody.Cut, policy mutationreceipt.Config, issued time.Time, shape enrolledAggregateShape,
	contents [32]byte, measurements *enrolledAggregateMeasurements,
) {
	t.Helper()
	const custodyLimit = 32 << 10
	frozenJournal := readPhysicalReceiptCustodyFile(t, peer.custodyPath, custodyLimit)
	if err := backup.RestoreGraphStoreWithAuthorCustody(ctx, archive.point, destination, enrolledAggregateBackupInstance,
		peer.identity.Origin, archive.cutDigest, enrolledOriginStorage, peer.custodyPath, archive.volume); err != nil {
		t.Fatal(err)
	}
	if current := readPhysicalReceiptCustodyFile(t, peer.custodyPath, custodyLimit); !bytes.Equal(current, frozenJournal) {
		t.Fatal("witnessed native Restore changed the independent frozen journal")
	}
	if after := archive.volume.Observe(); after != archive.before {
		t.Fatalf("witnessed native Restore retained workspace: before %+v, after %+v", archive.before, after)
	}
	db, err := graphstore.OpenExistingWithBudgets(ctx, destination, peer.identity.Origin, enrolledOriginStorage)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	}()
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		cut, err := dataruntime.ReadAuthorCustodyCut(ctx, view, keyspace.Version, true)
		if err != nil || cut != selected || view.Snapshot.Sequence() != archive.sequence {
			return fmt.Errorf("native Restore lost selected rows, Origin and Receipt evidence: %+v, %v", cut, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := enrolledAggregateContents(t, ctx, &enrolledGraphPeer{db: db}, policy, issued, shape, 2); got != contents {
		t.Fatal("restored native archive altered exact aggregate Graph, Sources, floors or Receipt Originals")
	}
	measurements.store(t, "verified-restored-graph", "temporary-restored-graph", db, nil)
}

func verifyEnrolledAggregatePin(ctx context.Context, old *graphstore.ReadView, want [32]byte) error {
	got, err := graphstore.StateDigest(ctx, old.Generation, old.Snapshot)
	if err != nil || got != want {
		return fmt.Errorf("aggregate predecessor pin changed: %x, %v", got, err)
	}
	return nil
}

func startEnrolledAggregatePublic(p *enrolledGraphPeer) (graphv1connect.LanternServiceClient, func()) {
	mux := http.NewServeMux()
	handler := service.NewLanternServiceConnectHandler(p.runtime.Executor())
	mux.Handle(graphv1connect.NewLanternServiceHandler(handler,
		connect.WithReadMaxBytes(enrolledGraphSendLimit), connect.WithSendMaxBytes(enrolledGraphSendLimit)))
	server := httptest.NewUnstartedServer(mux)
	server.EnableHTTP2 = true
	server.StartTLS()
	transport := server.Client().Transport.(*http.Transport).Clone()
	transport.HTTP2 = &http.HTTP2Config{MaxReceiveBufferPerStream: 1024}
	client := graphv1connect.NewLanternServiceClient(&http.Client{Transport: transport}, server.URL)
	return client, sync.OnceFunc(func() {
		transport.CloseIdleConnections()
		server.Close()
	})
}

func awaitEnrolledAggregateExport(t *testing.T, ctx context.Context, p *enrolledGraphPeer, holding bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	ticker := time.NewTicker(2 * time.Millisecond)
	defer ticker.Stop()
	for {
		logical, _, reserved, _ := p.runtime.ExportWorkSample()
		if (holding && logical == 1 && reserved > 0) || (!holding && logical == 0 && reserved == 0) {
			return
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatalf("public Backup owner holding=%t has %d logical streams and %d reserved bytes", holding, logical, reserved)
		}
	}
}

func enrolledAggregateReadProbes(t *testing.T, ctx context.Context, public graphv1connect.LanternServiceClient, shape enrolledAggregateShape) {
	t.Helper()
	count, err := public.CountVerticesByPrefix(ctx, connect.NewRequest(&pb.CountVerticesByPrefixRequest{Prefix: "aggregate/vertex/"}))
	if err != nil || count.Msg.GetCount() != uint64(2*shape.rows) {
		t.Fatalf("aggregate public Vertex count %v: %v", count, err)
	}
	floors, err := public.CountVerticesByPrefix(ctx, connect.NewRequest(&pb.CountVerticesByPrefixRequest{Prefix: "aggregate/floor/"}))
	if err != nil || floors.Msg.GetCount() != 0 {
		t.Fatalf("retained floors became visible Graph Vertices: %v", err)
	}
	edge, err := public.GetEdge(ctx, connect.NewRequest(&pb.GetEdgeRequest{Tail: enrolledAggregateTail, Head: enrolledAggregateHead}))
	if err != nil || edge.Msg.GetEdge().GetWeight() != float32(10*shape.rows) {
		t.Fatalf("aggregate public Edge lost its exact Source fold: %v, %v", edge, err)
	}
}

func awaitEnrolledAggregateTail(t *testing.T, ctx context.Context, public graphv1connect.LanternServiceClient, shape enrolledAggregateShape) {
	t.Helper()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		tail, err := public.GetVertex(ctx, connect.NewRequest(&pb.GetVertexRequest{Key: enrolledAggregateTailWrite}))
		if err == nil {
			if tail.Msg.GetVertex().GetInt64() != int64(shape.rows) {
				t.Fatalf("signed reserved tail changed: %v", tail)
			}
			return
		}
		if connect.CodeOf(err) != connect.CodeNotFound {
			t.Fatalf("read signed reserved tail: %v", err)
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatal("signed original was lost beyond the reserved tail")
		}
	}
}
