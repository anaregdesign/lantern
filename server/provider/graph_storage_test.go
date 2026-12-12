package provider

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/storage/scratch"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
	"github.com/anaregdesign/lantern/server/backup"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/internal/graphstorage"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/query"
	"github.com/anaregdesign/lantern/server/service"
	"github.com/anaregdesign/tarp"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestNewConfigSharesStorageVolumeBudgetAcrossGraphOnlyReopen(t *testing.T) {
	ctx := t.Context()
	const key = "LANTERN_STORAGE_VOLUME_BUDGET_BYTES"
	for _, test := range []struct {
		name, value string
		enabled     bool
	}{
		{name: "default"},
		{name: "explicit zero", value: "0"},
		{name: "bounded", value: "1048576", enabled: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			input := []string{"LANTERN_STRICT_CONFIG=true", "LANTERN_DATA_DIR=" + t.TempDir()}
			if test.value != "" {
				input = append(input, key+"="+test.value)
			}
			config, err := NewConfig(input)
			if err != nil {
				t.Fatal(err)
			}
			runtime, closeRuntime, err := NewServingRuntime(config.Receipts, NewCacheConfig(config), config.Search,
				config.MutationLog, config.Replication, config.Backup, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(closeRuntime)
			db := runtime.GraphStore()
			owner := db.VolumeBudget()
			if (owner != nil) != test.enabled {
				t.Fatalf("storage volume admission enabled = %t, want %t", owner != nil, test.enabled)
			}
			if owner == nil {
				return
			}
			destination := t.TempDir()
			file, err := os.Open(destination)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = file.Close() }()
			raw, err := file.SyscallConn()
			if err != nil {
				t.Fatal(err)
			}
			lease, err := owner.ReserveConnection(ctx, raw, 1<<20, 0)
			if err != nil {
				t.Fatalf("configured budget did not admit its own cap: %v", err)
			}
			defer lease.Release()
			admit := func(size uint64) error {
				attempt, err := owner.Reserve(ctx, file, size, 1)
				if attempt != nil {
					attempt.Release()
					t.Fatal("configured owner admitted an image while its cap was occupied")
				}
				return err
			}
			inspect := func(uint64, uint64, *tarp.Snapshot) error {
				t.Fatal("native Backup copied while its shared cap was occupied")
				return nil
			}
			image := filepath.Join(destination, "image")
			if _, err := db.Backup(ctx, image, admit, inspect); !errors.Is(err, scratch.ErrVolumeBudget) {
				t.Fatalf("GraphOnly backup bypassed the configured storage volume owner: %v", err)
			}
			if _, err := os.Stat(image); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("refused native Backup created an image: %v", err)
			}
			if sample := db.StorageObservation(); sample.GraphScratchVolumeAccountedBytes != 1<<20 ||
				sample.GraphScratchVolumeRefusals != 1 {
				t.Fatalf("shared quota did not record the refusal without releasing competing work: %+v", sample)
			}
			closeRuntime()
			reopened, closeReopened, err := NewServingRuntime(config.Receipts, NewCacheConfig(config), config.Search,
				config.MutationLog, config.Replication, config.Backup, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(closeReopened)
			if reopened.GraphStore().VolumeBudget() != owner || owner.Observe().AccountedBytes != 1<<20 {
				t.Fatal("reopen replaced the configured owner or released an unrelated reservation")
			}
		})
	}
	if _, err := NewConfig([]string{"LANTERN_STRICT_CONFIG=true", key + "=-1"}); err == nil {
		t.Fatal("strict configuration accepted a negative storage volume budget")
	}
}

func TestGraphStoreRequiredRestoreNeedsInitializedLanternManifest(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "uninitialized")
	raw, err := tarp.Open(dir, tarp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LANTERN_DATA_DIR", dir)
	config, err := NewConfig(os.Environ())
	if err != nil {
		t.Fatal(err)
	}
	points := backup.Config{RestoreOnStart: true, RestoreRequired: true, Dir: t.TempDir()}
	_, closeRuntime, err := NewServingRuntime(config.Receipts, config.Cache, config.Search, config.MutationLog, config.Replication, points, nil)
	if closeRuntime != nil {
		closeRuntime()
	}
	if !errors.Is(err, graphstore.ErrInvalidManifest) {
		t.Fatalf("required restore from an uninitialized Tarp database returned %v", err)
	}
}

func TestReplicatedGraphOnlyRequiresExplicitRecovery(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "graph")
	points := filepath.Join(root, "points")
	spool := filepath.Join(root, "spool")
	if err := os.Mkdir(spool, 0700); err != nil {
		t.Fatal(err)
	}
	environment := []string{
		"LANTERN_AUTH_MODE=off",
		"LANTERN_STRICT_CONFIG=true",
		"LANTERN_DATA_DIR=" + dir,
		"LANTERN_CDC_ENABLED=false",
		"LANTERN_BACKUP_ENABLED=true",
		"LANTERN_BACKUP_DIR=" + points,
		"LANTERN_BACKUP_RESTORE_ON_START=true",
		"LANTERN_BACKUP_RESTORE_REQUIRED=true",
	}
	peerEnvironment := append(append([]string(nil), environment...),
		"LANTERN_PEER_LISTEN_ADDR=127.0.0.1:6381",
		"LANTERN_PEER_DEPLOYMENT="+strings.Repeat("01", 16),
		"LANTERN_PEER_MEMBERSHIP_MODE=resume",
		"LANTERN_PEER_MEMBERSHIP_FILE="+filepath.Join(root, "peers.json"),
		"LANTERN_PEER_MEMBERSHIP_STATE_FILE="+filepath.Join(root, "peers.state"),
		"LANTERN_PEER_OPERATOR_PUBLIC_KEY_FILE="+filepath.Join(root, "operator.pub"),
		"LANTERN_PEER_WORKLOAD_ID=spiffe://localhost/test",
		"LANTERN_PEER_CERT_FILE="+filepath.Join(root, "tls.crt"),
		"LANTERN_PEER_KEY_FILE="+filepath.Join(root, "tls.key"),
		"LANTERN_PEER_TRUST_CA_FILE="+filepath.Join(root, "ca.crt"),
		"LANTERN_GRAPH_SNAPSHOT_SPOOL_DIR="+spool,
		"LANTERN_GRAPH_SNAPSHOT_SPOOL_MAX_DISK_BYTES=134217728",
		"LANTERN_GRAPH_SNAPSHOT_SPOOL_MAX_FRAME_BYTES=33554432",
	)
	if _, err := NewConfig(peerEnvironment); !errors.Is(err, errDataAuthorUnbound) {
		t.Fatalf("a native peer configuration without custody was accepted: %v", err)
	}
	peerConfig, err := NewConfig(append(peerEnvironment, "LANTERN_DATA_AUTHOR_CUSTODY_FILE="+filepath.Join(root, "custody")))
	if err != nil {
		t.Fatal(err)
	}
	config, err := NewConfig(environment)
	if err != nil {
		t.Fatal(err)
	}
	open := func(config *Config) (*dataruntime.ServingRuntime, func(), error) {
		return NewServingRuntime(config.Receipts, NewCacheConfig(config), config.Search, config.MutationLog, config.Replication, config.Backup, nil)
	}
	node, err := backup.InitializeGraphStore(t.Context(), dir, config.Cache.TarpBudgets)
	if err != nil {
		t.Fatal(err)
	}
	configWithNode, err := NewConfig(append(environment, "LANTERN_NODE_ID="+hex.EncodeToString(node[:])))
	if err != nil {
		t.Fatal(err)
	}
	runtime, closeRuntime, err := open(configWithNode)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeRuntime)
	backupper := backup.NewGraphStore(runtime, config.Backup, nil, nil)
	point := func(value string) (string, [32]byte) {
		t.Helper()
		_, err := runtime.Executor().PutVertex(t.Context(), &pb.PutVertexRequest{
			Vertex: &pb.Vertex{Key: "data:key", Value: &pb.Vertex_String_{String_: value}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := backupper.BackupNow(t.Context()); err != nil {
			t.Fatal(err)
		}
		entries, err := os.ReadDir(points)
		if err != nil || len(entries) == 0 {
			t.Fatal(entries, err)
		}
		for i := len(entries) - 1; i >= 0; i-- {
			if entries[i].IsDir() {
				path := filepath.Join(points, entries[i].Name())
				raw, err := os.ReadFile(filepath.Join(path, "cut.json"))
				if err != nil {
					t.Fatal(err)
				}
				return path, sha256.Sum256(raw)
			}
		}
		t.Fatal("no private recovery point")
		return "", [32]byte{}
	}
	scheduled, _ := point("scheduled")
	final, digest := point("final")
	closeRuntime()
	if err := os.Rename(dir, filepath.Join(root, "fenced")); err != nil {
		t.Fatal(err)
	}
	t.Run("standalone startup shares destination volume budget", func(t *testing.T) {
		bounded, err := NewConfig(append(environment, "LANTERN_NODE_ID="+hex.EncodeToString(node[:]),
			"LANTERN_STORAGE_VOLUME_BUDGET_BYTES=1"))
		if err != nil {
			t.Fatal(err)
		}
		_, closeUnexpected, err := open(bounded)
		if closeUnexpected != nil {
			closeUnexpected()
		}
		if !errors.Is(err, scratch.ErrVolumeBudget) {
			t.Fatalf("required restore bypassed the configured volume budget: %v", err)
		}
		if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("refused standalone startup published data: %v", err)
		}
	})
	_, closeUnexpected, err := open(peerConfig)
	if closeUnexpected != nil {
		closeUnexpected()
	}
	if err == nil || !strings.Contains(err.Error(), "independently witnessed final cut") {
		t.Fatalf("peer startup failed to refuse a scheduled point: %v", err)
	}
	if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("peer startup published data: %v", err)
	}
	if err := backup.RestoreGraphStore(t.Context(), scheduled, dir, config.Backup.InstanceID, node, digest); err == nil {
		t.Fatal("scheduled point matched the independent final witness")
	}
	if err := backup.RestoreGraphStore(t.Context(), final, dir, config.Backup.InstanceID, node, digest); err != nil {
		t.Fatal(err)
	}
	if _, cleanup, err := open(peerConfig); !errors.Is(err, errDataAuthorUnbound) || cleanup != nil {
		t.Fatalf("peer startup accepted a witnessed Graph without D4 enrollment: %v", err)
	}
	reopened, closeReopened, err := open(configWithNode)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeReopened)
	if reopened.NodeID() != node || reopened.Executor().LocalSeq(node) != 2 {
		t.Fatalf("witnessed recovery changed the final local frontier for %x", node)
	}
	response, err := reopened.Executor().GetVertex(t.Context(), &pb.GetVertexRequest{Key: "data:key"})
	if err != nil || response.GetVertex().GetString_() != "final" {
		t.Fatalf("witnessed recovery returned %v, %v", response, err)
	}
	closeReopened()
	if err := os.Rename(dir, filepath.Join(root, "restored")); err != nil {
		t.Fatal(err)
	}
	replacement, err := backup.InitializeGraphStore(t.Context(), dir, config.Cache.TarpBudgets)
	if err != nil || replacement == node || replacement == (hlc.NodeID{}) {
		t.Fatalf("explicit replacement gave Origin %x: %v", replacement, err)
	}
	_, closeUnexpected, err = open(configWithNode)
	if closeUnexpected != nil {
		closeUnexpected()
	}
	if !errors.Is(err, graphstore.ErrNodeMismatch) {
		t.Fatalf("replacement started under previous configured Origin: %v", err)
	}
	fresh, closeFresh, err := open(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeFresh)
	if fresh.NodeID() != replacement || fresh.Executor().LocalSeq(replacement) != 0 {
		t.Fatalf("new Origin did not open at an empty frontier: %x", fresh.NodeID())
	}
}

func TestGraphStoreReopensNodeAndNamespacedValues(t *testing.T) {
	ctx := t.Context()
	t.Setenv("LANTERN_DATA_DIR", filepath.Join(t.TempDir(), "graph"))
	t.Setenv("LANTERN_NODE_ID", "")
	config, err := NewConfig(os.Environ())
	if err != nil {
		t.Fatal(err)
	}
	config.MutationLog.Capacity = 2
	config.Cache.namespaceFormat = keyspace.Version
	open := func(node ReplicationConfig) (*dataruntime.ServingRuntime, func(), error) {
		return NewServingRuntime(config.Receipts, config.Cache, config.Search, config.MutationLog, node, backup.Config{}, nil)
	}
	rt, closeRT, err := open(config.Replication)
	if err != nil {
		t.Fatal(err)
	}
	defer closeRT()
	if !rt.GraphCache().UsesSettledUnprojectedEdgeHeaders() {
		t.Fatalf("fresh provider did not elect durable topology at revision %d", rt.GraphStore().CommittedRevision())
	}
	if _, err := rt.GraphCache().SnapshotCausalBarriersContext(t.Context()); !errors.Is(err, graphcache.ErrSnapshotRequiresStoredRows) {
		t.Fatalf("fresh Edge D3 cut must borrow certified rows: %v", err)
	}
	id := rt.NodeID()
	if id == (hlc.NodeID{}) {
		t.Fatal("missing persisted origin")
	}
	primary := rt.Executor().WithTombstoneTTL(time.Hour)
	if _, err := primary.PutVertex(t.Context(), &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "data:sys:literal", Value: &pb.Vertex_String_{String_: "retained"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := primary.PutVertex(t.Context(), &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "data:second", Value: &pb.Vertex_String_{String_: "second"}}}); err != nil {
		t.Fatal(err)
	}
	pair := graphstore.EdgeKey[string]{Tail: "data:sys:literal", Head: "data:second"}
	expired := &pb.Edge{Tail: pair.Tail, Head: pair.Head, Weight: 1, Expiration: timestamppb.New(time.Now().Add(-time.Minute))}
	if got, err := primary.PutEdge(ctx, &pb.PutEdgeRequest{Edge: expired}); err != nil || got.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_EXPIRED {
		t.Fatalf("born-expired Edge Put = %v/%v", got, err)
	}
	if _, barriers := rt.GraphCache().CausalBarrierCounts(); barriers != 1 {
		t.Fatalf("fresh graph retained %d Edge barriers, want 1", barriers)
	}
	closeRT()
	if _, cleanup, err := open(ReplicationConfig{NodeID: hlc.NodeID{9}, nodeIDExplicit: true}); !errors.Is(err, graphstore.ErrNodeMismatch) {
		if cleanup != nil {
			cleanup()
		}
		t.Fatalf("foreign node opened database: %v", err)
	}
	config.MutationLog.Capacity = 1
	reopened, cleanup, err := open(config.Replication)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if reopened.NodeID() != id {
		t.Fatal("restart changed node identity")
	}
	if !reopened.GraphCache().UsesSettledUnprojectedEdgeHeaders() {
		t.Fatal("relay trimming changed the reopened provider's topology authority")
	}
	if _, err := reopened.GraphCache().SnapshotCausalBarriersContext(t.Context()); !errors.Is(err, graphcache.ErrSnapshotRequiresStoredRows) {
		t.Fatalf("reopened Edge D3 cut must borrow certified rows: %v", err)
	}
	primary = reopened.Executor()
	got, err := primary.GetVertex(t.Context(), &pb.GetVertexRequest{Key: "data:sys:literal"})
	if err != nil || got.GetVertex().GetString_() != "retained" || primary.LocalSeq(id) != 3 ||
		!reopened.GraphCache().AppliedTombstoneWitnesses().Edge.Certified() {
		t.Fatalf("reopen got %v, seq %d, err %v", got, primary.LocalSeq(id), err)
	}

	old, err := reopened.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Close() }()
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	before, err := rows.ReadEdgeCausalFloors(ctx, old.Rows(), pair)
	if err != nil || before.Barrier.NodeID != id {
		t.Fatalf("reopened Edge D3 = %+v/%v", before, err)
	}
	live := &pb.Edge{Tail: pair.Tail, Head: pair.Head, Weight: 3}
	if got, err := primary.PutEdge(ctx, &pb.PutEdgeRequest{Edge: live}); err != nil || got.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
		t.Fatalf("Edge Put over reopened D3 = %v/%v", got, err)
	}
	if _, barriers := reopened.GraphCache().CausalBarrierCounts(); barriers != 0 {
		t.Fatalf("cleared Edge D3 still occupies %d live barriers", barriers)
	}
	edge, err := primary.GetEdge(ctx, &pb.GetEdgeRequest{Tail: pair.Tail, Head: pair.Head})
	if err != nil || edge.GetEdge().GetWeight() != 3 || reopened.GraphCache().EdgeCount() != 1 {
		t.Fatalf("published durable Edge = %v/%v, count %d", edge, err, reopened.GraphCache().EdgeCount())
	}
	if pinned, err := rows.ReadEdgeCausalFloors(ctx, old.Rows(), pair); err != nil || pinned != before {
		t.Fatalf("later Edge Put changed the old pinned D3 = %+v/%v", pinned, err)
	}
}

func TestGraphStoreGraphOnlyBackfillsWideIncomingEdgeOnReopen(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "graph")
	config, err := NewConfig([]string{
		"LANTERN_STRICT_CONFIG=true", "LANTERN_DATA_DIR=" + dir,
		"LANTERN_MAX_KEY_LEN=1048576", "LANTERN_SEARCH_ENABLED=false",
	})
	if err != nil {
		t.Fatal(err)
	}
	open := func() (*dataruntime.ServingRuntime, func()) {
		t.Helper()
		rt, closeRuntime, err := NewServingRuntime(config.Receipts, config.Cache, config.Search,
			config.MutationLog, config.Replication, config.Backup, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(closeRuntime)
		return rt, closeRuntime
	}
	wire := func(rt *dataruntime.ServingRuntime) (graphv1connect.LanternServiceClient, func()) {
		t.Helper()
		primary := rt.Executor()
		if _, err := NewRuntimeCertified(rt, primary, rt.Replication(), config.Net); err != nil {
			t.Fatal(err)
		}
		logger := slog.New(slog.NewTextHandler(io.Discard, nil))
		options := authenticatedHandlerOptions(config.Net, NewValidationInterceptor(config.Validation), nil, nil, nil, nil, nil, logger)
		handler := newPublicDataAdmission(config.Net.MaxRecvMsgBytes).handler(service.NewLanternServiceConnectHandler(primary), options...)
		server := httptest.NewServer(handler)
		t.Cleanup(server.Close)
		return graphv1connect.NewLanternServiceClient(server.Client(), server.URL), server.Close
	}
	rt, closeRuntime := open()
	client, closeWire := wire(rt)
	const head = "head"
	wide := strings.Repeat("b", 1<<20)
	if _, err := client.PutEdge(ctx, connect.NewRequest(&pb.PutEdgeRequest{Edge: &pb.Edge{Tail: wide + "b", Head: head, Weight: 7}})); connect.CodeOf(err) != connect.CodeInvalidArgument ||
		!strings.Contains(err.Error(), "length 1048577 exceeds max 1048576") {
		t.Fatalf("configured endpoint limit not enforced: %v", err)
	}
	tails := []string{"z", wide, "a"}
	vertices := []*pb.Vertex{{Key: head}}
	var edges []*pb.Edge
	for _, tail := range tails {
		vertices = append(vertices, &pb.Vertex{Key: tail})
		edges = append(edges, &pb.Edge{Tail: tail, Head: head, Weight: 7})
	}
	if _, err := client.PutVertices(ctx, connect.NewRequest(&pb.PutVerticesRequest{Vertices: vertices})); err != nil {
		t.Fatal(err)
	}
	put, err := client.PutEdges(ctx, connect.NewRequest(&pb.PutEdgesRequest{Edges: edges}))
	if err != nil || len(put.Msg.GetOutcomes()) != len(edges) {
		t.Fatalf("public Edge writes were not admitted: %v/%v", put, err)
	}
	for i, result := range put.Msg.GetOutcomes() {
		if result != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
			t.Fatalf("Edge %d outcome = %v", i, result)
		}
	}
	var gen, revision uint64
	if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		gen, revision = view.Generation, view.Revision
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	closeWire()
	closeRuntime()
	if revision == 0 {
		t.Fatal("fixture is not an existing application cut")
	}

	// Model a pre-IN cut by dropping only the derived family from the closed
	// fixture; preserve the manifest and all rows produced by the public Put.
	const incomingFamily = 10
	prefix := append(binary.BigEndian.AppendUint64([]byte{'G'}, gen), incomingFamily)
	options, err := config.Cache.TarpBudgets.GraphOptions()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := tarp.OpenExisting(ctx, dir, options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	var remove tarp.WriteBatch
	var want [][]byte
	for key, err := range raw.KeysPrefix(ctx, prefix) {
		if err != nil {
			t.Fatal(err)
		}
		want = append(want, key)
		remove.Delete(key)
	}
	if len(want) != 4 || !bytes.Equal(want[0], prefix) || len(want[2]) <= 1<<20 {
		t.Fatal("public writes did not persist the marker and a wide projected key between the narrow keys")
	}
	t.Logf("admitted %d-byte logical endpoint, retained %d-byte encoded IN key", len(wide), len(want[2]))
	if err := raw.Apply(&remove); err != nil {
		t.Fatal(err)
	}
	for _, err := range raw.KeysPrefix(ctx, prefix) {
		t.Fatalf("fixture IN family was not removed: %v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, _ := open()
	if !reopened.GraphCache().UsesSettledUnprojectedEdgeHeaders() {
		t.Fatal("reopen did not certify durable topology")
	}
	if err := reopened.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		stats, err := view.Rows().VerifyTopology(ctx)
		if err != nil || stats.Edges != uint64(len(edges)) || view.Generation != gen || view.Revision != revision {
			t.Fatalf("reopen topology or cut = %+v/%v, %d/%d; want %d Edges, %d/%d",
				stats, err, view.Generation, view.Revision, len(edges), gen, revision)
		}
		i := 0
		for key, err := range view.Snapshot.KeysPrefix(ctx, prefix) {
			if err != nil || i >= len(want) || !bytes.Equal(key, want[i]) {
				t.Fatalf("rebuilt IN key at %d has wrong bytes/order: %v", i, err)
			}
			i++
		}
		if i != len(want) {
			t.Fatalf("reopen rebuilt %d IN keys, want %d", i, len(want))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	client, _ = wire(reopened)
	got, err := client.GetEdge(ctx, connect.NewRequest(&pb.GetEdgeRequest{Tail: wide, Head: head}))
	if err != nil || got.Msg.GetEdge().GetTail() != wide || got.Msg.GetEdge().GetHead() != head || got.Msg.GetEdge().GetWeight() != 7 {
		t.Fatalf("public wide Edge was not retained across reopen: %v", err)
	}
}

func TestGraphStoreGraphOnlyNormalizesExpiredTopologyOnReopen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		cache := CacheConfig{
			CacheSettings:   CacheSettings{DataDir: filepath.Join(t.TempDir(), "graph"), TTL: time.Hour},
			namespaceFormat: keyspace.Version,
		}
		replication := ReplicationConfig{NodeID: hlc.NodeID{43}, nodeIDExplicit: true}
		log := MutationLogConfig{Capacity: 4, SubscriberBuffer: 2}
		open := func() (*dataruntime.ServingRuntime, func()) {
			t.Helper()
			runtime, cleanup, err := NewServingRuntime(ReceiptConfig{Mode: ReceiptModeGraphOnly}, cache, SearchConfig{}, log, replication, backup.Config{}, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(cleanup)
			return runtime, cleanup
		}
		runtime, closeRuntime := open()
		service := runtime.Executor().WithTombstoneTTL(time.Hour).Public()
		expiration := timestamppb.New(time.Now().Add(time.Minute))
		if _, err := service.PutVertices(ctx, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{
			{Key: "tail"},
			{Key: "live"},
			{Key: "elapsed", Expiration: expiration},
		}}); err != nil {
			t.Fatal(err)
		}
		for _, edge := range []*pb.Edge{
			{Tail: "tail", Head: "live", Weight: 3},
			{Tail: "tail", Head: "elapsed", Weight: 2, Expiration: expiration},
		} {
			if result, err := service.PutEdge(ctx, &pb.PutEdgeRequest{Edge: edge}); err != nil ||
				result.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
				t.Fatalf("seed Edge %v = %v/%v", edge, result, err)
			}
		}
		before := runtime.GraphStore().CommittedRevision()
		origin := runtime.Executor().LocalSeq(runtime.NodeID())
		closeRuntime()
		time.Sleep(2 * time.Minute)
		runtime, _ = open()
		if !runtime.GraphCache().UsesSettledUnprojectedEdgeHeaders() || runtime.GraphStore().CommittedRevision() <= before ||
			runtime.Executor().LocalSeq(runtime.NodeID()) != origin || runtime.GraphCache().EdgeCount() != 1 ||
			runtime.GraphCache().VertexCount() != 2 {
			t.Fatalf("normalized reopen = durable %t, revision %d/%d, Origin %d/%d, vertices %d, edges %d",
				runtime.GraphCache().UsesSettledUnprojectedEdgeHeaders(), runtime.GraphStore().CommittedRevision(), before,
				runtime.Executor().LocalSeq(runtime.NodeID()), origin, runtime.GraphCache().VertexCount(), runtime.GraphCache().EdgeCount())
		}
		service = runtime.Executor().Public()
		if edge, err := service.GetEdge(ctx, &pb.GetEdgeRequest{Tail: "tail", Head: "live"}); err != nil || edge.GetEdge().GetWeight() != 3 {
			t.Fatalf("retained Edge = %v/%v", edge, err)
		}
		if _, err := service.GetVertex(ctx, &pb.GetVertexRequest{Key: "elapsed"}); connect.CodeOf(err) != connect.CodeNotFound {
			t.Fatalf("expired endpoint became public at reopen: %v", err)
		}
	})
}

func TestGraphStoreReceiptReopensSparseNamespacedVertexProjection(t *testing.T) {
	cache := CacheConfig{
		CacheSettings:   CacheSettings{DataDir: filepath.Join(t.TempDir(), "receipt"), TTL: time.Hour},
		namespaceFormat: keyspace.Version,
	}
	replication := ReplicationConfig{NodeID: hlc.NodeID{0x52}, nodeIDExplicit: true}
	log := MutationLogConfig{Capacity: 8, SubscriberBuffer: 2}
	vertex := &pb.Vertex{
		Key: "data:sys:literal", Value: &pb.Vertex_String_{String_: "retained"},
		Expiration: timestamppb.New(time.Now().UTC().Add(time.Hour)),
	}
	edge := &pb.Edge{Tail: "tail", Head: "head", Weight: 7}
	connected := &pb.Vertex{
		Key: edge.GetTail(), Value: &pb.Vertex_String_{String_: "connected finite"},
		Expiration: timestamppb.New(time.Now().UTC().Add(30 * time.Minute)),
	}
	physical := graphcache.EdgeKey[string]{Tail: keyspace.DataPrefix + edge.GetTail(), Head: keyspace.DataPrefix + edge.GetHead()}
	for _, mode := range []ReceiptMode{ReceiptModeFresh, ReceiptModeRestart} {
		receipt := validReceiptProviderConfig(mode)
		if mode == ReceiptModeRestart {
			log.Capacity = 1
		}
		runtime, closeRuntime, err := NewServingRuntime(receipt, cache, SearchConfig{}, log, replication, backup.Config{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(closeRuntime)
		graph := runtime.GraphCache()
		if !graph.UsesSettledUnprojectedEdgeHeaders() || !graph.AppliedTombstoneWitnesses().Certified() {
			t.Fatalf("Receipt mode %v did not elect the certified graph topology", mode)
		}
		public := runtime.Executor().Public()
		if mode == ReceiptModeFresh {
			if _, err := public.PutVertices(t.Context(), &pb.PutVerticesRequest{Vertices: []*pb.Vertex{
				vertex, connected, {Key: edge.GetHead()},
			}}); err != nil {
				t.Fatal(err)
			}
			contribution := graphcache.ContribID{1}
			if got, err := public.AddEdge(t.Context(), &pb.AddEdgeRequest{Edge: edge, ContribId: contribution[:]}); err != nil || got.GetEffectiveWeight() != edge.GetWeight() {
				t.Fatalf("Receipt provider Edge Add = %v/%v", got, err)
			}
		}
		if !graph.OmitsPermanentIsolatedVertices() || graph.VertexCount() != 3 || len(graph.SnapshotVertices()) != 0 ||
			graph.EdgeCount() != 1 || !graph.UsesUnprojectedEdgePrefixCandidates([]graphcache.EdgeKey[string]{physical}) {
			t.Fatalf("Receipt mode %v retained the settled Vertex or Edge descriptors", mode)
		}
		got, err := public.GetVertex(t.Context(), &pb.GetVertexRequest{Key: vertex.GetKey()})
		if err != nil || !proto.Equal(got.GetVertex(), vertex) || runtime.Executor().LocalSeq(replication.NodeID) != 2 {
			t.Fatalf("Receipt mode %v changed the exact namespaced cut: %v, %v", mode, got, err)
		}
		got, err = public.GetVertex(t.Context(), &pb.GetVertexRequest{Key: connected.GetKey()})
		if err != nil || !proto.Equal(got.GetVertex(), connected) {
			t.Fatalf("Receipt mode %v changed the finite connected Vertex: %v, %v", mode, got, err)
		}
		visible, err := public.GetEdge(t.Context(), &pb.GetEdgeRequest{Tail: edge.GetTail(), Head: edge.GetHead()})
		if err != nil || visible.GetEdge().GetWeight() != edge.GetWeight() {
			t.Fatalf("Receipt mode %v Edge = %v/%v", mode, visible, err)
		}
		closeRuntime()
	}
	cache.namespaceFormat = ""
	_, closeRuntime, err := NewServingRuntime(validReceiptProviderConfig(ReceiptModeRestart), cache, SearchConfig{}, log, replication, backup.Config{}, nil)
	if closeRuntime != nil {
		closeRuntime()
	}
	if err == nil || !strings.Contains(err.Error(), "namespace binding") {
		t.Fatalf("Receipt restart opened the same cut under a different namespace: %v", err)
	}
}

func TestGraphStoreProductionSearchReopensWithoutRAMPostings(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "graph")
	t.Setenv("LANTERN_DATA_DIR", dir)
	config, err := NewConfig(os.Environ())
	if err != nil {
		t.Fatal(err)
	}
	open := func(enabled bool) (*dataruntime.ServingRuntime, *dataruntime.Executor, func()) {
		t.Helper()
		search := config.Search
		search.Enabled = enabled
		search.AnalysisLimits.MaxDocumentBytes = 64
		rt, closeRT, err := NewServingRuntime(config.Receipts, config.Cache, search, config.MutationLog, config.Replication, backup.Config{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(closeRT)
		limits := query.DefaultLimits()
		limits.Enabled = enabled
		return rt, rt.Executor().WithSearchLimits(limits), closeRT
	}
	put := func(executor *dataruntime.Executor, key, value string) error {
		t.Helper()
		_, err := executor.PutVertex(t.Context(), &pb.PutVertexRequest{Vertex: &pb.Vertex{
			Key: key, Value: &pb.Vertex_String_{String_: value},
		}})
		return err
	}
	rt, executor, closeRT := open(true)
	for _, key := range []string{"data:docs:a", "data:docs:b"} {
		if err := put(executor, key, "sharedtoken"); err != nil {
			t.Fatal(err)
		}
	}
	if stats := rt.GraphCache().SearchIndexMemoryStats(); stats.Documents != 0 || stats.Postings != 0 {
		t.Fatalf("production Graph retained search postings in RAM: %+v", stats)
	}
	status, err := executor.GetServerStatus(t.Context(), &pb.GetServerStatusRequest{})
	if stats := status.GetSearch().GetIndexStats(); err != nil || stats.GetHealth() != pb.SearchIndexHealth_SEARCH_INDEX_HEALTH_HEALTHY || stats.GetDocuments() != 2 {
		t.Fatalf("production Search status did not inspect the committed cut: %v, %v", stats, err)
	}
	if err := put(executor, "data:docs:rejected", strings.Repeat("x", 128)); connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatalf("over-limit document returned %v", err)
	}
	if _, err := executor.GetVertex(t.Context(), &pb.GetVertexRequest{Key: "data:docs:rejected"}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("rejected searchable document escaped staging: %v", err)
	}
	request := &pb.SearchVerticesRequest{
		Query: "sharedtoken", Limit: 1, Projection: pb.SearchProjection_SEARCH_PROJECTION_FULL_VERTEX,
	}
	first, err := executor.SearchVertices(t.Context(), request)
	if err != nil || len(first.GetHits()) != 1 || len(first.GetNextCursor()) == 0 ||
		first.GetHits()[0].GetKey() != "data:docs:a" || first.GetHits()[0].GetVertex().GetString_() != "sharedtoken" {
		t.Fatalf("disk search first page: %v, %v", first, err)
	}
	request.Cursor = first.GetNextCursor()
	next, err := executor.SearchVertices(t.Context(), request)
	if err != nil || len(next.GetHits()) != 1 || next.GetHits()[0].GetKey() != "data:docs:b" {
		t.Fatalf("disk search continuation: %v, %v", next, err)
	}
	closeRT()

	_, executor, closeRT = open(false)
	if err := put(executor, "data:docs:a", "zebra"); err != nil {
		t.Fatal(err)
	}
	if _, err := executor.DeleteVertex(t.Context(), &pb.DeleteVertexRequest{Key: "data:docs:b"}); err != nil {
		t.Fatal(err)
	}
	closeRT()

	_, executor, closeRT = open(true)
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		fresh, err := executor.SearchVertices(t.Context(), &pb.SearchVerticesRequest{Query: "zebra"})
		if err == nil {
			if len(fresh.GetHits()) != 1 || fresh.GetHits()[0].GetKey() != "data:docs:a" {
				t.Fatalf("re-enabled disk search missed disabled-period changes: %v", fresh)
			}
			break
		}
		if connect.CodeOf(err) != connect.CodeFailedPrecondition {
			t.Fatal(err)
		}
		select {
		case <-deadline.C:
			t.Fatal("disk search did not finish rebuilding")
		case <-tick.C:
		}
	}
	stale, err := executor.SearchVertices(t.Context(), &pb.SearchVerticesRequest{Query: "sharedtoken"})
	if err != nil || len(stale.GetHits()) != 0 {
		t.Fatalf("re-enabled disk search retained stale postings: %v, %v", stale, err)
	}
	closeRT()

	indexDir := dir + ".search"
	if err := os.Rename(indexDir, indexDir+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(indexDir, []byte("unavailable"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, executor, _ = open(true)
	if _, err := executor.SearchVertices(t.Context(), &pb.SearchVerticesRequest{Query: "zebra"}); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("unavailable derived storage returned %v", err)
	}
	vertex, err := executor.GetVertex(t.Context(), &pb.GetVertexRequest{Key: "data:docs:a"})
	if err != nil || vertex.GetVertex().GetString_() != "zebra" {
		t.Fatalf("derived Search failure affected Graph reads: %v, %v", vertex, err)
	}
}

func TestGraphStoreGraphOnlyKeepsFiniteDescriptorOmittedThroughTerminalWrites(t *testing.T) {
	t.Setenv("LANTERN_DATA_DIR", filepath.Join(t.TempDir(), "graph"))
	t.Setenv("LANTERN_AUTH_MODE", "off")
	t.Setenv("LANTERN_RECEIPT_MODE", "graph-only")
	t.Setenv("LANTERN_NODE_ID", "")
	config, err := NewConfig(os.Environ())
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		open := func() (*dataruntime.ServingRuntime, func()) {
			t.Helper()
			runtime, closeRuntime, err := NewServingRuntime(config.Receipts, config.Cache, SearchConfig{}, config.MutationLog, config.Replication, backup.Config{}, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(closeRuntime)
			if !runtime.GraphCache().UsesSettledUnprojectedEdgeHeaders() || !runtime.GraphCache().AppliedTombstoneWitnesses().Certified() {
				t.Fatal("provider did not select the certified GraphOnly cut")
			}
			return runtime, closeRuntime
		}
		runtime, closeRuntime := open()
		executor := runtime.Executor().WithTombstoneTTL(time.Hour)
		public := executor.Public()
		vertex := &pb.Vertex{Key: "finite", Value: &pb.Vertex_String_{String_: "exact retained value"}, Expiration: timestamppb.New(time.Now().Add(time.Hour))}
		if _, err := public.PutVertices(ctx, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{
			vertex, {Key: "anchor"}, {Key: "delete"}, {Key: "reset"}, {Key: "source"},
		}}); err != nil {
			t.Fatal(err)
		}
		for _, head := range []string{"anchor", "delete", "reset"} {
			out, err := public.PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: vertex.Key, Head: head, Weight: 5}})
			if err != nil || out.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
				t.Fatalf("seed Edge %q = %v/%v", head, out, err)
			}
		}
		id := graphcache.ContribID{1}
		if out, err := public.AddEdge(ctx, &pb.AddEdgeRequest{Edge: &pb.Edge{Tail: vertex.Key, Head: "source", Weight: 7}, ContribId: id[:]}); err != nil || out.GetEffectiveWeight() != 7 {
			t.Fatalf("seed Source = %v/%v", out, err)
		}
		physical := func(key string) string { return keyspace.DataPrefix + key }
		check := func(runtime *dataruntime.ServingRuntime, wantDegree uint64) {
			t.Helper()
			graph := runtime.GraphCache()
			for _, slot := range graph.SnapshotVertices() {
				if slot.Key == physical(vertex.Key) {
					t.Fatalf("provider retained finite connected descriptor: %+v", slot)
				}
			}
			if got, err := runtime.Executor().Public().GetVertex(ctx, &pb.GetVertexRequest{Key: vertex.Key}); err != nil || !proto.Equal(got.GetVertex(), vertex) {
				t.Fatalf("provider finite Vertex = %v/%v", got, err)
			}
			if err := runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
				rows, err := graphstorage.Rows()
				if err != nil {
					return err
				}
				degree, err := rows.GetTopologyDegree(view.Snapshot, view.Generation, physical(vertex.Key))
				if err != nil || degree != (graphstore.TopologyDegree{Out: wantDegree}) {
					t.Fatalf("provider finite endpoint degree = %+v/%v, want %d", degree, err, wantDegree)
				}
				return view.Rows().VerifyGraphMetadata(ctx)
			}); err != nil {
				t.Fatal(err)
			}
		}
		check(runtime, 4)
		old, err := runtime.GraphStore().Read()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = old.Close() })
		if got, err := public.DeleteEdge(ctx, &pb.DeleteEdgeRequest{Tail: vertex.Key, Head: "delete"}); err != nil || !got.GetExisted() {
			t.Fatalf("ordinary terminal Delete = %v/%v", got, err)
		}
		peer := hlc.NodeID{0xfa}
		if err := executor.ApplyMutation(ctx, &pb.Mutation{
			NamespaceFormat: keyspace.Version, Origin: peer[:], Seq: 1,
			Hlc: &pb.HLCTimestamp{WallNs: time.Now().Add(time.Nanosecond).UnixNano(), NodeId: peer[:]},
			Op: &pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_ReplicatedPutEdges{ReplicatedPutEdges: &pb.ReplicatedPutEdges{
				Entries: []*pb.ReplicatedPutEdge{{Outcome: &pb.ReplicatedPutEdge_CausalBarrier{
					CausalBarrier: &pb.EdgeCausalBarrier{Tail: physical(vertex.Key), Head: physical("reset")},
				}}},
			}}},
		}); err != nil {
			t.Fatalf("protected terminal Reset = %v", err)
		}
		if got, err := public.DeleteEdgeContribution(ctx, &pb.DeleteEdgeContributionRequest{Tail: vertex.Key, Head: "source", ContribId: id[:]}); err != nil || !got.GetExisted() {
			t.Fatalf("terminal Contribution Delete = %v/%v", got, err)
		}
		check(runtime, 1)
		before := runtime.GraphStore().CommittedRevision()
		origin := runtime.NodeID()
		rows, err := graphstorage.Rows()
		if err != nil {
			t.Fatal(err)
		}
		for _, head := range []string{"anchor", "delete", "reset", "source"} {
			key := graphstore.EdgeKey[string]{Tail: physical(vertex.Key), Head: physical(head)}
			if _, found, err := rows.GetEdge(old.Snapshot, old.Generation, key); err != nil || !found {
				t.Fatalf("terminal write changed old pinned Edge %v: %t/%v", key, found, err)
			}
		}
		if err := old.Close(); err != nil {
			t.Fatal(err)
		}
		closeRuntime()
		runtime, _ = open()
		if runtime.NodeID() != origin || runtime.GraphStore().CommittedRevision() != before {
			t.Fatal("unchanged Full reopen did not restore the acknowledged GraphOnly cut")
		}
		check(runtime, 1)
	})
}
