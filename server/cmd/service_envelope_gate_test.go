package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"debug/buildinfo"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
)

const (
	envelopeSeedBatch = 64
	envelopeValueSize = 4096
	envelopeHotSet    = 256
	envelopeWorkers   = 8
	envelopeDeadline  = 250 * time.Millisecond
	envelopeP99Limit  = 150 * time.Millisecond
)

// The opt-in service envelope drives the shipping standalone OFF GraphOnly
// Server. A directed ring has the same out-degree at both cardinalities. All
// timed requests use the same fixed hot set and independently checked results.
func TestStandaloneGraphOnlyServiceEnvelope(t *testing.T) {
	if os.Getenv("LANTERN_TEST_NATIVE_SERVICE_ENVELOPE") != "1" {
		t.Skip("set LANTERN_TEST_NATIVE_SERVICE_ENVELOPE=1 for the standalone service envelope")
	}
	binary := envelopeCLI(t)
	for _, count := range []int{4096, 32768} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			settings, metrics := envelopeStandaloneSettings(t)
			t.Logf("Envelope contract: vertices=%d edges=%d outDegree=1 topology=directed-ring transport=h2c+Connect+protobuf hotSet=%d valueBytes=%d "+
				"maxWorkersPerProducer=%d deadline=%v warmup=2s steady=2x6s recovery=2s getRate=100/s scanRate=50/s minimumSteadySuccessRatio=0.99 maximumP99=%v "+
				"noClientRetries scheduledLatency=true concurrentMaintenance=normal-server configuration=%v",
				count, count, envelopeHotSet, envelopeValueSize, envelopeWorkers, envelopeDeadline, envelopeP99Limit, settings)
			opened := time.Now()
			origin, pid, stop := launchStandaloneOFFCLI(t, binary, settings, 3*time.Minute)
			defer stop()
			httpClient := envelopeHTTPClient(t, 0)
			waitStandaloneOFFHealth(t, httpClient, origin)
			t.Logf("cold initial readiness pid=%d elapsed=%v", pid, time.Since(opened))
			sample := func() map[string]uint64 { return sampleEnvelopeResources(t.Context(), metrics, pid) }
			t.Logf("STANDALONE_SERVICE_RESOURCES initial %v", sample())
			rpc := graphv1connect.NewLanternServiceClient(httpClient, origin)
			seedEnvelopeRing(t, rpc, count)
			producers := envelopeProducers(rpc)
			runEnvelopeWindow(t, "warmup", 2*time.Second, false, producers, sample)
			runEnvelopeWindow(t, "steady-1", 6*time.Second, true, producers, sample)
			runEnvelopeWindow(t, "steady-2", 6*time.Second, true, producers, sample)
			verifyEnvelopeOverload(t, origin, rpc, sample)
			runEnvelopeWindow(t, "recovery", 2*time.Second, true, producers, sample)
			stop()

			opened = time.Now()
			reopened, restartedPID, stopRestarted := launchStandaloneOFFCLI(t, binary, settings, 30*time.Second)
			defer stopRestarted()
			waitStandaloneOFFHealth(t, httpClient, reopened)
			for _, producer := range envelopeProducers(graphv1connect.NewLanternServiceClient(httpClient, reopened)) {
				if err := producer.call(t.Context(), 0); err != nil {
					t.Fatalf("post-restart %s: %v", producer.name, err)
				}
			}
			t.Logf("STANDALONE_SERVICE_RESOURCES intact-restart pid=%d firstVerifiedReads=%v %v",
				restartedPID, time.Since(opened), sampleEnvelopeResources(t.Context(), metrics, restartedPID))
		})
	}
}

func envelopeCLI(t *testing.T) string {
	t.Helper()
	binary := os.Getenv("LANTERN_TEST_NATIVE_SERVICE_ENVELOPE_BINARY")
	prebuilt := binary != ""
	if !prebuilt {
		binary = filepath.Join(t.TempDir(), "lantern")
		build := exec.CommandContext(t.Context(), "go", "build", "-tags=", "-buildvcs=true", "-o", binary, ".")
		if output, err := build.CombinedOutput(); err != nil {
			t.Fatalf("build normal Server CLI: %v\n%s", err, output)
		}
	}
	logEnvelopeBinary(t, binary, prebuilt)
	return binary
}

func envelopeStandaloneSettings(t *testing.T) (map[string]string, string) {
	t.Helper()
	probe, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := probe.Addr().String()
	if err := probe.Close(); err != nil {
		t.Fatal(err)
	}
	return map[string]string{
		"LANTERN_AUTH_MODE":                             "off",
		"LANTERN_RECEIPT_MODE":                          "graph-only",
		"LANTERN_DATA_DIR":                              filepath.Join(t.TempDir(), "graph"),
		"LANTERN_BACKUP_ENABLED":                        "false",
		"LANTERN_BACKUP_RESTORE_ON_START":               "false",
		"LANTERN_METRICS_ADDR":                          address,
		"LANTERN_NODE_ID":                               "20000000000000000000000000000001",
		"LANTERN_DRAIN_DELAY_SECONDS":                   "0",
		"LANTERN_MAX_BATCH_SIZE":                        "64",
		"LANTERN_MAX_CONCURRENT_STREAMS":                "16",
		"LANTERN_GRAPH_TARP_BTREE_MEMORY_BUDGET_BYTES":  "4194304",
		"LANTERN_GRAPH_TARP_VALUE_CACHE_BUDGET_BYTES":   "41943040",
		"LANTERN_SEARCH_ENABLED":                        "false",
		"LANTERN_SEARCH_TARP_BTREE_MEMORY_BUDGET_BYTES": "4194304",
		"LANTERN_SEARCH_TARP_VALUE_CACHE_BUDGET_BYTES":  "8388608",
		"LANTERN_STORAGE_VOLUME_BUDGET_BYTES":           "134217728",
	}, "http://" + address + "/metrics"
}

func envelopeHTTPClient(t *testing.T, window int) *http.Client {
	t.Helper()
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	transport := &http.Transport{Protocols: protocols, HTTP2: &http.HTTP2Config{MaxReceiveBufferPerStream: window}}
	t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{Transport: transport}
}

func logEnvelopeBinary(t *testing.T, binary string, prebuilt bool) {
	t.Helper()
	info, err := buildinfo.ReadFile(binary)
	if err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(binary)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	digest := sha256.New()
	if _, err := io.Copy(digest, file); err != nil {
		t.Fatal(err)
	}
	vcs := make(map[string]string)
	for _, setting := range info.Settings {
		if strings.HasPrefix(setting.Key, "vcs.") {
			vcs[setting.Key] = setting.Value
		}
	}
	if prebuilt {
		head, err := exec.CommandContext(t.Context(), "git", "rev-parse", "HEAD").Output()
		if err != nil || vcs["vcs.revision"] != strings.TrimSpace(string(head)) || vcs["vcs.modified"] != "false" {
			t.Fatalf("prebuilt Server binary differs from the exact source: revision=%v metadata=%v err=%v", head, vcs, err)
		}
	}
	t.Logf("STANDALONE_SERVICE_BINARY %s sha256=%x %v", info.GoVersion, digest.Sum(nil), vcs)
}

func sampleEnvelopeResources(ctx context.Context, metrics string, pid int) map[string]uint64 {
	values := make(map[string]uint64)
	want := []string{
		"go_gc_heap_live_bytes",
		"go_memstats_heap_alloc_bytes",
		"process_resident_memory_bytes",
		"lantern_export_work_reserved_logical_bytes",
		`lantern_export_work_active_owners{kind="logical_backup"}`,
		"lantern_export_work_capacity_refusals_total",
		`lantern_tarp_btree_memory_budget_bytes{store="graph"}`,
		`lantern_tarp_value_cache_limit_bytes{store="graph"}`,
		`lantern_tarp_value_cache_used_bytes{store="graph"}`,
		`lantern_tarp_value_cache_hits_total{store="graph"}`,
		`lantern_tarp_value_cache_misses_total{store="graph"}`,
	}
	probe, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	request, err := http.NewRequestWithContext(probe, http.MethodGet, metrics, nil)
	if err == nil {
		response, err := http.DefaultClient.Do(request)
		if err == nil {
			defer response.Body.Close()
			if response.StatusCode == http.StatusOK {
				scanner := bufio.NewScanner(io.LimitReader(response.Body, 1<<20))
				for scanner.Scan() {
					fields := strings.Fields(scanner.Text())
					if len(fields) != 2 || (!slices.Contains(want, fields[0]) && !strings.HasPrefix(fields[0], "lantern_vertex_decode_cache_")) {
						continue
					}
					if sample, err := strconv.ParseFloat(fields[1], 64); err == nil && sample >= 0 {
						values[fields[0]] = uint64(sample)
					}
				}
			}
		}
	}
	for path, label := range map[string]string{
		fmt.Sprintf("/proc/%d/io", pid): "process_io",
		"/sys/fs/cgroup/memory.stat":    "cgroup",
	} {
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		for line := range strings.SplitSeq(string(raw), "\n") {
			fields := strings.Fields(line)
			if len(fields) != 2 || !slices.Contains([]string{"read_bytes:", "write_bytes:", "anon", "file"}, fields[0]) {
				continue
			}
			if sample, err := strconv.ParseUint(fields[1], 10, 64); err == nil {
				values[label+"_"+strings.TrimSuffix(fields[0], ":")] = sample
			}
		}
	}
	return values
}

func envelopeVertexKey(index int) string { return fmt.Sprintf("envelope:%05d", index) }

func envelopeVertexValue(index int) []byte {
	value := make([]byte, envelopeValueSize)
	binary.BigEndian.PutUint64(value, uint64(index))
	return value
}

func seedEnvelopeRing(t *testing.T, rpc graphv1connect.LanternServiceClient, count int) {
	t.Helper()
	for start := 0; start < count; start += envelopeSeedBatch {
		batch := &pb.PutVerticesRequest{Vertices: make([]*pb.Vertex, envelopeSeedBatch)}
		for i := range batch.Vertices {
			index := start + i
			batch.Vertices[i] = &pb.Vertex{Key: envelopeVertexKey(index), Value: &pb.Vertex_Bytes{Bytes: envelopeVertexValue(index)}}
		}
		result, err := rpc.PutVertices(t.Context(), connect.NewRequest(batch))
		if err != nil || len(result.Msg.GetOutcomes()) != envelopeSeedBatch {
			t.Fatalf("seed Vertex batch %d: %v", start, err)
		}
		for _, outcome := range result.Msg.GetOutcomes() {
			if outcome != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
				t.Fatalf("seed Vertex batch %d outcome %s", start, outcome)
			}
		}
	}
	for start := 0; start < count; start += envelopeSeedBatch {
		batch := &pb.PutEdgesRequest{Edges: make([]*pb.Edge, envelopeSeedBatch)}
		for i := range batch.Edges {
			index := start + i
			batch.Edges[i] = &pb.Edge{Tail: envelopeVertexKey(index), Head: envelopeVertexKey((index + 1) % count), Weight: 1}
		}
		result, err := rpc.PutEdges(t.Context(), connect.NewRequest(batch))
		if err != nil || len(result.Msg.GetOutcomes()) != envelopeSeedBatch {
			t.Fatalf("seed Edge batch %d: %v", start, err)
		}
		for _, outcome := range result.Msg.GetOutcomes() {
			if outcome != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
				t.Fatalf("seed Edge batch %d outcome %s", start, outcome)
			}
		}
	}
	result, err := rpc.CountVerticesByPrefix(t.Context(), connect.NewRequest(&pb.CountVerticesByPrefixRequest{Prefix: "envelope:"}))
	if err != nil || result.Msg.GetCount() != uint64(count) {
		t.Fatalf("wrong connected Vertex cohort size %d: %v, %v", count, result, err)
	}
	wrap, err := rpc.GetEdge(t.Context(), connect.NewRequest(&pb.GetEdgeRequest{Tail: envelopeVertexKey(count - 1), Head: envelopeVertexKey(0)}))
	if err != nil || wrap.Msg.GetEdge().GetWeight() != 1 {
		t.Fatalf("missing exact edge that closes the ring: %v, %v", wrap, err)
	}
}

type envelopeProducer struct {
	name string
	rate int
	call func(context.Context, int) error
}

func envelopeProducers(rpc graphv1connect.LanternServiceClient) []envelopeProducer {
	want := make([]string, 32)
	for i := range want {
		want[i] = envelopeVertexKey(i)
	}
	return []envelopeProducer{
		{name: "get-vertex", rate: 100, call: func(ctx context.Context, slot int) error {
			index := slot % envelopeHotSet
			key := envelopeVertexKey(index)
			result, err := rpc.GetVertex(ctx, connect.NewRequest(&pb.GetVertexRequest{Key: key}))
			if err != nil {
				return err
			}
			vertex := result.Msg.GetVertex()
			if vertex.GetKey() != key || !bytes.Equal(vertex.GetBytes(), envelopeVertexValue(index)) || vertex.GetExpiration() != nil {
				return errors.New("incorrect exact Vertex")
			}
			return nil
		}},
		{name: "scan-vertex-keys", rate: 50, call: func(ctx context.Context, _ int) error {
			result, err := rpc.ScanVertexKeys(ctx, connect.NewRequest(&pb.ScanVertexKeysRequest{Prefix: "envelope:", Limit: uint32(len(want))}))
			if err != nil {
				return err
			}
			if !slices.Equal(result.Msg.GetKeys(), want) || len(result.Msg.GetNextCursor()) == 0 {
				return errors.New("incorrect ordered key page")
			}
			return nil
		}},
	}
}

type envelopeAttempt struct {
	dispatched bool
	completed  time.Time
	latency    time.Duration
	status     string
}

type envelopeResult struct {
	Producer                                                   string
	Start, End                                                 time.Time
	Offered, Dispatched, ConfirmedAdmitted, SuccessfulInWindow int
	InFlightAtCutoff                                           int
	Goodput                                                    float64
	P50, P99                                                   time.Duration
	Outcomes                                                   map[string]int
}

func runEnvelopeWindow(t *testing.T, name string, duration time.Duration, requireSLO bool, producers []envelopeProducer, sample func() map[string]uint64) {
	t.Helper()
	begin := time.Now().Add(25 * time.Millisecond)
	end := begin.Add(duration)
	results := make([]envelopeResult, len(producers))
	var running sync.WaitGroup
	for i, producer := range producers {
		running.Go(func() { results[i] = runEnvelopeProducer(t.Context(), producer, begin, end) })
	}
	peak := make(map[string]uint64)
	var sampled int
	running.Go(func() {
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for now := range ticker.C {
			if !now.Before(end) {
				return
			}
			for key, value := range sample() {
				peak[key] = max(peak[key], value)
			}
			sampled++
		}
	})
	running.Wait()
	t.Logf("STANDALONE_SERVICE_RESOURCES %s samples=%d peak=%v", name, sampled, peak)
	if requireSLO && (sampled < 10 || peak["go_memstats_heap_alloc_bytes"] == 0 || peak["process_resident_memory_bytes"] == 0) {
		t.Errorf("%s has insufficient Server resource evidence", name)
	}
	for _, result := range results {
		raw, err := json.Marshal(result)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("STANDALONE_SERVICE_ENVELOPE %s %s", name, raw)
		if requireSLO && (result.SuccessfulInWindow*100 < result.Offered*99 ||
			result.Outcomes["ok"] != result.Offered || result.P99 > envelopeP99Limit) {
			t.Errorf("%s %s missed the declared workload envelope", name, result.Producer)
		}
	}
}

func runEnvelopeProducer(ctx context.Context, p envelopeProducer, start, end time.Time) envelopeResult {
	offered := int(end.Sub(start) * time.Duration(p.rate) / time.Second)
	attempts := make([]envelopeAttempt, offered)
	slots := make(chan struct{}, envelopeWorkers)
	var running sync.WaitGroup
	for i := range attempts {
		due := start.Add(time.Duration(i) * time.Second / time.Duration(p.rate))
		timer := time.NewTimer(time.Until(due))
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			attempts[i].status = "cancelled_before_dispatch"
			continue
		}
		select {
		case slots <- struct{}{}:
			running.Go(func() {
				defer func() { <-slots }()
				deadline := due.Add(envelopeDeadline)
				if !time.Now().Before(deadline) {
					attempts[i].status = "deadline_before_dispatch"
					return
				}
				call, cancel := context.WithDeadline(ctx, deadline)
				err := p.call(call, i)
				cancel()
				complete := time.Now()
				status := "ok"
				if err != nil {
					var wire *connect.Error
					if errors.As(err, &wire) {
						status = wire.Code().String()
					} else {
						status = "incorrect_response"
					}
				}
				attempts[i] = envelopeAttempt{true, complete, complete.Sub(due), status}
			})
		default:
			attempts[i].status = "client_capacity_refusal"
		}
	}
	running.Wait()
	report := envelopeResult{Producer: p.name, Start: start, End: end, Offered: offered, Outcomes: make(map[string]int)}
	success := make([]time.Duration, 0, offered)
	for _, attempt := range attempts {
		report.Outcomes[attempt.status]++
		if attempt.dispatched {
			report.Dispatched++
			if !attempt.completed.Before(end) {
				report.InFlightAtCutoff++
			}
		}
		if attempt.status == "ok" {
			report.ConfirmedAdmitted++
			if attempt.completed.Before(end) {
				success = append(success, attempt.latency)
			}
		}
	}
	report.SuccessfulInWindow = len(success)
	report.Goodput = float64(len(success)) / end.Sub(start).Seconds()
	if len(success) > 0 {
		slices.Sort(success)
		report.P50 = success[(50*len(success)+99)/100-1]
		report.P99 = success[(99*len(success)+99)/100-1]
	}
	return report
}

func verifyEnvelopeOverload(t *testing.T, origin string, rpc graphv1connect.LanternServiceClient, sample func() map[string]uint64) {
	t.Helper()
	blocked := graphv1connect.NewLanternServiceClient(envelopeHTTPClient(t, 1024), origin)
	open := func(ctx context.Context, client graphv1connect.LanternServiceClient) (*connect.ServerStreamForClient[pb.BackupSnapshotResponse], error) {
		return client.BackupSnapshot(ctx, connect.NewRequest(&pb.BackupSnapshotRequest{VertexPrefix: "envelope:"}))
	}
	hold, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for i := range 2 {
		export, err := open(hold, blocked)
		if err != nil {
			t.Fatalf("open retained export %d: %v", i, err)
		}
		defer export.Close()
		if !export.Receive() || export.Msg().GetVertex().GetKey() != envelopeVertexKey(0) {
			t.Fatalf("retained export %d did not enter the exact Graph cut: %v", i, export.Err())
		}
	}
	refused, err := open(hold, rpc)
	if err == nil {
		defer refused.Close()
		if refused.Receive() {
			t.Fatal("third export bypassed its two logical owners")
		}
		err = refused.Err()
	}
	if connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatalf("unexpected terminal overload outcome: %v", err)
	}
	t.Logf("STANDALONE_SERVICE_RESOURCES overload %v", sample())
	cancel()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	drain, done := context.WithTimeout(t.Context(), 3*time.Second)
	defer done()
	for {
		after := sample()
		if reserved, ok := after["lantern_export_work_reserved_logical_bytes"]; ok && reserved == 0 {
			t.Logf("STANDALONE_SERVICE_ENVELOPE overload offered=3 dispatched=3 admitted=2 completed=0 capacity_refusal=1 cancelled=2 released=%v", after)
			return
		}
		select {
		case <-ticker.C:
		case <-drain.Done():
			t.Fatal("cancelled exports did not release their measured reservations")
		}
	}
}
