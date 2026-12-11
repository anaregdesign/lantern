package integration_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	"github.com/anaregdesign/lantern/core/search"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
	client "github.com/anaregdesign/lantern/sdks/go"
	"github.com/anaregdesign/lantern/server/backup"
	"github.com/anaregdesign/lantern/server/decisiontrace"
	"github.com/anaregdesign/lantern/server/provider"
	"github.com/anaregdesign/lantern/server/replication"
	"github.com/anaregdesign/lantern/server/service"
	"github.com/anaregdesign/tarp"
	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func canonicalizeReceiptWireGraph(snapshot *graphcache.ReplicationSnapshot[string, *pb.Vertex]) {
	sort.Slice(snapshot.Graph.Vertices, func(i, j int) bool {
		return snapshot.Graph.Vertices[i].Key < snapshot.Graph.Vertices[j].Key
	})
	sort.Slice(snapshot.Graph.Edges, func(i, j int) bool {
		left, right := snapshot.Graph.Edges[i], snapshot.Graph.Edges[j]
		if left.Tail != right.Tail {
			return left.Tail < right.Tail
		}
		return left.Head < right.Head
	})
	for i := range snapshot.Graph.Edges {
		sort.Slice(snapshot.Graph.Edges[i].Contributions, func(left, right int) bool {
			return bytes.Compare(
				snapshot.Graph.Edges[i].Contributions[left].ContribID[:],
				snapshot.Graph.Edges[i].Contributions[right].ContribID[:],
			) < 0
		})
	}
	sort.Slice(snapshot.Barriers.Vertices, func(i, j int) bool {
		return snapshot.Barriers.Vertices[i].Key < snapshot.Barriers.Vertices[j].Key
	})
	sort.Slice(snapshot.Barriers.Edges, func(i, j int) bool {
		left, right := snapshot.Barriers.Edges[i], snapshot.Barriers.Edges[j]
		if left.Tail != right.Tail {
			return left.Tail < right.Tail
		}
		return left.Head < right.Head
	})
	sort.Slice(snapshot.Tombstones.Vertices, func(i, j int) bool {
		return snapshot.Tombstones.Vertices[i].Key < snapshot.Tombstones.Vertices[j].Key
	})
	sort.Slice(snapshot.Tombstones.Edges, func(i, j int) bool {
		left, right := snapshot.Tombstones.Edges[i], snapshot.Tombstones.Edges[j]
		if left.Tail != right.Tail {
			return left.Tail < right.Tail
		}
		return left.Head < right.Head
	})
}

func oversizedReceiptStatusIDs(id []byte) [][]byte {
	ids := make([][]byte, service.MaxReceiptStatusBatchSize+1)
	for i := range ids {
		ids[i] = id
	}
	return ids
}

// TestReceiptReadSurface_RealConnectWire keeps dormant protocol capability/status
// responses honest. These direct service mounts make no public authentication
// claim; a server without an atomic receipt engine cannot fabricate an absence.
func TestReceiptReadSurface_RealConnectWire(t *testing.T) {
	srv := newConnectTestServer(t, service.NewLanternService(nil), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	raw := graphv1connect.NewLanternServiceClient(h2cClient(), srv.url)

	capability, err := raw.GetReceiptCapability(ctx, connect.NewRequest(&pb.GetReceiptCapabilityRequest{}))
	if err != nil || capability.Msg.GetEnabled() || capability.Msg.GetPolicy() != nil || capability.Msg.GetEndpoint() != nil || capability.Msg.GetServerNowUnixMs() != 0 {
		t.Fatalf("disabled protocol capability = (%v, %v)", capability, err)
	}
	operationID := make([]byte, 49)
	for i := range operationID {
		operationID[i] = byte(i + 1)
	}
	if _, err := raw.GetReceiptStatus(ctx, connect.NewRequest(&pb.GetReceiptStatusRequest{OperationId: operationID})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("disabled singular status = %v, want FailedPrecondition", err)
	}
	if _, err := raw.GetReceiptStatuses(ctx, connect.NewRequest(&pb.GetReceiptStatusesRequest{OperationIds: [][]byte{operationID}})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("disabled plural status = %v, want FailedPrecondition", err)
	}
	if _, err := raw.GetReceiptStatuses(ctx, connect.NewRequest(&pb.GetReceiptStatusesRequest{
		OperationIds: oversizedReceiptStatusIDs(operationID),
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("oversized disabled protocol status = %v, want InvalidArgument", err)
	}

	// A separate graph-only service also cannot expose a receipt continuity marker.
	open := newConnectTestServer(t, service.NewLanternService(nil), nil)
	openRaw := graphv1connect.NewLanternServiceClient(h2cClient(), open.url)
	openCapability, err := openRaw.GetReceiptCapability(ctx, connect.NewRequest(&pb.GetReceiptCapabilityRequest{}))
	if err != nil || openCapability.Msg.GetEnabled() || openCapability.Msg.GetPolicy() != nil || openCapability.Msg.GetEndpoint() != nil || openCapability.Msg.GetServerNowUnixMs() != 0 {
		t.Fatalf("graph-only protocol capability = (%v, %v)", openCapability, err)
	}
	if _, err := openRaw.GetReceiptStatus(ctx, connect.NewRequest(&pb.GetReceiptStatusRequest{OperationId: operationID})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("graph-only protocol status = %v, want FailedPrecondition", err)
	}
	if _, err := openRaw.GetReceiptStatuses(ctx, connect.NewRequest(&pb.GetReceiptStatusesRequest{
		OperationIds: oversizedReceiptStatusIDs(operationID),
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("oversized unactivated status = %v, want InvalidArgument", err)
	}
}

func durableReceiptWireConfig(path string, nodeID hlc.NodeID) service.ReceiptDatabaseConfig {
	now := time.Now()
	return service.ReceiptDatabaseConfig{
		Path: path,
		Receipt: mutationreceipt.Config{
			Epoch:          mutationreceipt.Epoch{0x42},
			Retention:      time.Hour,
			MaxEntries:     32,
			MaxBytes:       1 << 20,
			ClockHighWater: now,
		},
		Log:        mutationlog.Options{Capacity: 16, SubscriberBuffer: 4},
		DefaultTTL: time.Hour,
		ConfigureGraph: func(graph *graphcache.GraphCache[string, *pb.Vertex]) error {
			provider.ConfigureGraphCache(
				graph,
				provider.CacheConfig{CacheSettings: provider.CacheSettings{TTL: time.Hour}},
				provider.SearchConfig{},
			)
			return nil
		},
		NodeID:        nodeID,
		Now:           now,
		BaselineCodec: backup.ReceiptBaselineCodec{},
	}
}

func retiredReceiptEvidence(
	t *testing.T,
	active mutationreceipt.Config,
	highWater time.Time,
	epoch mutationreceipt.Epoch,
	id mutationreceipt.ID,
	retention time.Duration,
	result []byte,
) mutationreceipt.RetiredCatalogSnapshot {
	t.Helper()
	policy := mutationreceipt.Config{
		Epoch:          epoch,
		Retention:      retention,
		MaxEntries:     active.MaxEntries,
		MaxBytes:       active.MaxBytes,
		ClockHighWater: highWater,
	}
	store, err := mutationreceipt.New(policy)
	if err != nil {
		t.Fatal(err)
	}
	intent := mutationreceipt.Intent{
		ID: id, Group: mutationreceipt.GroupID{0x5a}, Count: 1,
		Kind:   mutationreceipt.PutVertex,
		Digest: mutationreceipt.IntentDigest([]byte("retired-wire-evidence")),
	}
	tx, err := store.Begin(highWater)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Abort()
	if class, _, err := tx.Classify([]mutationreceipt.Intent{intent}); err != nil ||
		class != mutationreceipt.Fresh {
		t.Fatalf("retired receipt classify = (%v, %v), want fresh", class, err)
	}
	if err := tx.Reserve([][]byte{append([]byte(nil), result...)}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Stage(); err != nil {
		t.Fatal(err)
	}
	tx.Commit()
	state, err := store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	return mutationreceipt.RetiredCatalogSnapshot{
		Version:              1,
		ClockHighWaterMillis: highWater.UnixMilli(),
		Epochs: []mutationreceipt.RetiredEpochSnapshot{{
			Policy: mutationreceipt.RetiredEpochPolicy{
				Epoch: epoch, Retention: policy.Retention,
				MaxEntries: policy.MaxEntries, MaxBytes: policy.MaxBytes,
			},
			State: state,
		}},
	}
}

func installRuntimeRetiredEvidence(
	t *testing.T,
	ctx context.Context,
	runtime *service.ServingRuntime,
	server *connectTestServer,
	evidence ...mutationreceipt.RetiredCatalogSnapshot,
) {
	t.Helper()
	source, policy, err := runtime.ReceiptWholeStateBackupSource(server.svc, server.rep)
	if err != nil {
		t.Fatal(err)
	}
	capture, err := source.Capture(ctx, policy)
	if err != nil {
		t.Fatal(err)
	}
	highWater := capture.Receipts.ClockHighWater()
	config := mutationreceipt.RetiredCatalogConfig{
		ActiveEpoch:    policy.Epoch,
		MaxEntries:     policy.MaxEntries,
		MaxBytes:       policy.MaxBytes,
		ClockHighWater: highWater,
	}
	catalog, err := mutationreceipt.NewRetiredCatalogFromUnion(config, evidence...)
	if err != nil {
		t.Fatal(err)
	}
	capture.Retired, err = catalog.Snapshot(highWater)
	if err != nil {
		t.Fatal(err)
	}
	if err := server.svc.InstallReceiptBaseline(ctx, capture); err != nil {
		t.Fatal(err)
	}
}

func requireRuntimeRetiredReceipt(
	t *testing.T,
	ctx context.Context,
	runtime *service.ServingRuntime,
	server *connectTestServer,
	id mutationreceipt.ID,
	want []byte,
) {
	t.Helper()
	source, policy, err := runtime.ReceiptWholeStateBackupSource(server.svc, server.rep)
	if err != nil {
		t.Fatal(err)
	}
	capture, err := source.Capture(ctx, policy)
	if err != nil {
		t.Fatal(err)
	}
	highWater := capture.Receipts.ClockHighWater()
	catalog, err := mutationreceipt.NewRetiredCatalogFromSnapshot(
		mutationreceipt.RetiredCatalogConfig{
			ActiveEpoch:    policy.Epoch,
			MaxEntries:     policy.MaxEntries,
			MaxBytes:       policy.MaxBytes,
			ClockHighWater: highWater,
		},
		capture.Retired,
	)
	if err != nil {
		t.Fatal(err)
	}
	status, receipt, err := catalog.Lookup(id, highWater)
	if err != nil || status != mutationreceipt.Confirmed || !bytes.Equal(receipt.Result, want) {
		t.Fatalf("retired receipt proof = (%v, %x, %v), want Confirmed %x", status, receipt.Result, err, want)
	}
}

func TestDurableReceiptWALRuntime_RealConnectWireSnapshotActivation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	config := durableReceiptWireConfig(filepath.Join(t.TempDir(), "receipts.wal"), hlc.NodeID{0x31})
	runtime, err := service.OpenReceiptDatabase(t.Context(), config, true)
	if err != nil {
		t.Fatal(err)
	}
	server, sdk := mountDurableReceiptWireRuntime(t, runtime)
	defer closeDurableReceiptWireRuntime(t, server, sdk, runtime)

	const tail, head = "receipt-snapshot-tail", "receipt-snapshot-head"
	if outcome, err := sdk.PutEdge(ctx, tail, head, 1, time.Hour); err != nil ||
		outcome != client.PutOutcomeAppliedAndLive {
		t.Fatalf("seed PutEdge = (%v, %v)", outcome, err)
	}
	origin := hlc.NodeID{0x72}
	mutation, operationID := durableFollowerReceiptMutation(
		t, config.Receipt, origin, 1, tail, head,
	)
	if err := server.svc.ApplyMutation(ctx, mutation); err != nil {
		t.Fatalf("follower receipt apply: %v", err)
	}

	repl := newReplicationRawClient(t, server.url)
	status, err := repl.PeerStatus(ctx, connect.NewRequest(&pb.PeerStatusRequest{}))
	if err != nil ||
		status.Msg.GetRequiredSnapshotFormat() != pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT {
		t.Fatalf("production receipt PeerStatus = (%v, %v)", status, err)
	}

	unopted, err := repl.Subscribe(ctx, connect.NewRequest(&pb.SubscribeRequest{}))
	if err == nil {
		defer func() { _ = unopted.Close() }()
		if unopted.Receive() {
			t.Fatal("receipt-less full Subscribe emitted an entry in durable receipt mode")
		}
		err = unopted.Err()
	}
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("receipt-less full Subscribe = %v, want InvalidArgument", err)
	}

	downgrade, err := repl.Snapshot(ctx, connect.NewRequest(&pb.SnapshotRequest{
		RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1,
	}))
	if err == nil {
		defer func() { _ = downgrade.Close() }()
		if downgrade.Receive() {
			t.Fatal("graph-only downgrade emitted a frame in durable receipt mode")
		}
		err = downgrade.Err()
	}
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("graph-only Snapshot downgrade = %v, want FailedPrecondition", err)
	}

	stream, err := repl.Snapshot(ctx, connect.NewRequest(&pb.SnapshotRequest{
		RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT,
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stream.Close() }()
	var (
		header         *pb.SnapshotHeader
		receipt        *pb.SnapshotReceipt
		footer         *pb.SnapshotFooter
		edgeTombstones int
	)
	for stream.Receive() {
		frame := stream.Msg()
		switch entry := frame.GetEntry().(type) {
		case *pb.SnapshotResponse_Header:
			header = entry.Header
		case *pb.SnapshotResponse_Receipt:
			receipt = entry.Receipt
		case *pb.SnapshotResponse_EdgeTombstone:
			if entry.EdgeTombstone.GetTail() == tail && entry.EdgeTombstone.GetHead() == head {
				edgeTombstones++
			}
		case *pb.SnapshotResponse_Footer:
			footer = entry.Footer
		}
	}
	if err := stream.Err(); err != nil {
		t.Fatal(err)
	}
	policyStore, err := mutationreceipt.New(config.Receipt)
	if err != nil {
		t.Fatal(err)
	}
	fingerprint := policyStore.PolicyFingerprint()
	if header == nil ||
		header.GetFormat() != pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT ||
		!bytes.Equal(header.GetReceiptMetadata().GetActivePolicy().GetDeploymentEpoch(), config.Receipt.Epoch[:]) ||
		!bytes.Equal(header.GetReceiptMetadata().GetActivePolicy().GetFingerprint(), fingerprint[:]) ||
		len(header.GetReceiptMetadata().GetRetiredPolicies()) != 0 {
		t.Fatalf("production receipt Snapshot header = %+v", header)
	}
	if receipt == nil ||
		receipt.GetKind() != pb.SnapshotReceiptKind_SNAPSHOT_RECEIPT_KIND_DELETE_EDGE ||
		!bytes.Equal(receipt.GetOperationId(), operationID) ||
		receipt.GetItemIndex() != 0 || receipt.GetItemCount() != 1 {
		t.Fatalf("production receipt Snapshot row = %+v", receipt)
	}
	if footer == nil || footer.GetActiveReceiptCount() != 1 ||
		footer.GetRetiredEpochCount() != 0 || footer.GetRetiredReceiptCount() != 0 ||
		footer.GetOriginCount() != 2 || footer.GetEdgeTombstoneCount() != 1 ||
		edgeTombstones != 1 {
		t.Fatalf("production receipt Snapshot footer/tombstones = %+v / %d", footer, edgeTombstones)
	}

	raw := graphv1connect.NewLanternServiceClient(h2cClient(), server.url)
	capability, err := raw.GetReceiptCapability(ctx, connect.NewRequest(&pb.GetReceiptCapabilityRequest{}))
	if err != nil || capability.Msg.GetEnabled() {
		t.Fatalf("production public receipt capability = (%v, %v)", capability, err)
	}
	if _, err := raw.GetReceiptStatus(ctx, connect.NewRequest(&pb.GetReceiptStatusRequest{
		OperationId: operationID,
	})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("production public receipt status = %v, want FailedPrecondition", err)
	}
}

func TestDurableReceiptSnapshot_RetiredUnionTailAndRestartRealConnectWire(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	sourceConfig := durableReceiptWireConfig(
		filepath.Join(t.TempDir(), "source.wal"),
		hlc.NodeID{0x31},
	)
	sourceConfig.Log.Capacity = 2
	targetConfig := sourceConfig
	targetConfig.Path = filepath.Join(t.TempDir(), "target.wal")
	targetConfig.NodeID = hlc.NodeID{0x32}

	highWater := sourceConfig.Receipt.ClockHighWater
	incomingEpoch := mutationreceipt.Epoch{0x11}
	incomingID, err := mutationreceipt.NewID(incomingEpoch, highWater, [24]byte{0x12})
	if err != nil {
		t.Fatal(err)
	}
	incoming := retiredReceiptEvidence(
		t,
		sourceConfig.Receipt,
		highWater,
		incomingEpoch,
		incomingID,
		2*time.Hour,
		[]byte("incoming"),
	)
	localEpoch := mutationreceipt.Epoch{0x21}
	localID, err := mutationreceipt.NewID(localEpoch, highWater, [24]byte{0x22})
	if err != nil {
		t.Fatal(err)
	}
	local := retiredReceiptEvidence(
		t,
		targetConfig.Receipt,
		highWater,
		localEpoch,
		localID,
		2*time.Hour,
		[]byte("local"),
	)

	sourceRuntime, err := service.OpenReceiptDatabase(t.Context(), sourceConfig, true)
	if err != nil {
		t.Fatal(err)
	}
	source, sourceSDK := mountDurableReceiptWireRuntime(t, sourceRuntime)
	defer closeDurableReceiptWireRuntime(t, source, sourceSDK, sourceRuntime)
	installRuntimeRetiredEvidence(t, ctx, sourceRuntime, source, incoming)

	targetRuntime, err := service.OpenReceiptDatabase(t.Context(), targetConfig, true)
	if err != nil {
		t.Fatal(err)
	}
	target, targetSDK := mountDurableReceiptWireRuntime(t, targetRuntime)
	targetClosed := false
	defer func() {
		if !targetClosed {
			closeDurableReceiptWireRuntime(t, target, targetSDK, targetRuntime)
		}
	}()
	installRuntimeRetiredEvidence(t, ctx, targetRuntime, target, incoming, local)

	for i := range 4 {
		key := fmt.Sprintf("retired-receipt/%d", i)
		if _, err := sourceSDK.PutVertex(ctx, key, key, time.Hour); err != nil {
			t.Fatalf("seed source vertex %q: %v", key, err)
		}
	}
	if _, _, evicted := sourceRuntime.MutationLogStats(); evicted == 0 {
		t.Fatal("source mutation log did not force Snapshot recovery")
	}

	stopPump := startDurableReceiptPump(
		t,
		ctx,
		"retired receipt Snapshot tail",
		targetConfig,
		targetRuntime,
		target,
		source.url,
	)
	if !waitForVertex(t, targetRuntime.GraphCache(), "retired-receipt/3", 5*time.Second) {
		t.Fatal("receipt Snapshot did not publish graph state")
	}
	if _, err := sourceSDK.PutVertex(ctx, "retired-receipt/tail", "tail", time.Hour); err != nil {
		t.Fatalf("source tail write: %v", err)
	}
	if !waitForVertex(t, targetRuntime.GraphCache(), "retired-receipt/tail", 5*time.Second) {
		t.Fatal("receipt recovery did not continue the same-responder Subscribe tail")
	}
	requireRuntimeRetiredReceipt(
		t, ctx, targetRuntime, target, incomingID, []byte("incoming"),
	)
	requireRuntimeRetiredReceipt(t, ctx, targetRuntime, target, localID, []byte("local"))
	stopPump()

	closeDurableReceiptWireRuntime(t, target, targetSDK, targetRuntime)
	targetClosed = true
	targetConfig.Now = time.Now()
	targetConfig.Receipt.ClockHighWater = targetConfig.Now
	restartedRuntime, err := service.OpenReceiptDatabase(t.Context(), targetConfig, false)
	if err != nil {
		t.Fatal(err)
	}
	restarted, restartedSDK := mountDurableReceiptWireRuntime(t, restartedRuntime)
	defer closeDurableReceiptWireRuntime(t, restarted, restartedSDK, restartedRuntime)
	if !waitForVertex(t, restartedRuntime.GraphCache(), "retired-receipt/tail", time.Second) {
		t.Fatal("combined-baseline restart lost the subscribed tail")
	}
	requireRuntimeRetiredReceipt(
		t, ctx, restartedRuntime, restarted, incomingID, []byte("incoming"),
	)
	requireRuntimeRetiredReceipt(
		t, ctx, restartedRuntime, restarted, localID, []byte("local"),
	)
}

func TestDurableReceiptSnapshot_RetiredUnionRejectsBeforeMutationRealConnectWire(t *testing.T) {
	for _, tc := range []struct {
		name            string
		maxEntries      int
		targetEpoch     mutationreceipt.Epoch
		targetRetention time.Duration
		targetResult    []byte
		want            error
	}{
		{
			name: "row conflict", maxEntries: 4, targetEpoch: mutationreceipt.Epoch{0x11},
			targetRetention: 2 * time.Hour, targetResult: []byte("conflict"),
			want: mutationreceipt.ErrInvalidRetiredCatalogSnapshot,
		},
		{
			name: "policy conflict", maxEntries: 4, targetEpoch: mutationreceipt.Epoch{0x11},
			targetRetention: 3 * time.Hour, targetResult: []byte("incoming"),
			want: mutationreceipt.ErrInvalidRetiredCatalogSnapshot,
		},
		{
			name: "aggregate capacity", maxEntries: 1, targetEpoch: mutationreceipt.Epoch{0x21},
			targetRetention: 2 * time.Hour, targetResult: []byte("local"),
			want: mutationreceipt.ErrRetiredCatalogCapacity,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			sourceConfig := durableReceiptWireConfig(
				filepath.Join(t.TempDir(), "source.wal"),
				hlc.NodeID{0x41},
			)
			sourceConfig.Receipt.MaxEntries = tc.maxEntries
			targetConfig := sourceConfig
			targetConfig.Path = filepath.Join(t.TempDir(), "target.wal")
			targetConfig.NodeID = hlc.NodeID{0x42}
			highWater := sourceConfig.Receipt.ClockHighWater

			sourceEpoch := mutationreceipt.Epoch{0x11}
			sourceID, err := mutationreceipt.NewID(sourceEpoch, highWater, [24]byte{0x12})
			if err != nil {
				t.Fatal(err)
			}
			incoming := retiredReceiptEvidence(
				t,
				sourceConfig.Receipt,
				highWater,
				sourceEpoch,
				sourceID,
				2*time.Hour,
				[]byte("incoming"),
			)
			targetID := sourceID
			if tc.targetEpoch != sourceEpoch {
				targetID, err = mutationreceipt.NewID(tc.targetEpoch, highWater, [24]byte{0x22})
				if err != nil {
					t.Fatal(err)
				}
			}
			local := retiredReceiptEvidence(
				t,
				targetConfig.Receipt,
				highWater,
				tc.targetEpoch,
				targetID,
				tc.targetRetention,
				tc.targetResult,
			)

			sourceRuntime, err := service.OpenReceiptDatabase(t.Context(), sourceConfig, true)
			if err != nil {
				t.Fatal(err)
			}
			source, sourceSDK := mountDurableReceiptWireRuntime(t, sourceRuntime)
			defer closeDurableReceiptWireRuntime(t, source, sourceSDK, sourceRuntime)
			installRuntimeRetiredEvidence(t, ctx, sourceRuntime, source, incoming)
			if _, err := sourceSDK.PutVertex(ctx, "must-not-publish", "source", time.Hour); err != nil {
				t.Fatal(err)
			}

			targetRuntime, err := service.OpenReceiptDatabase(t.Context(), targetConfig, true)
			if err != nil {
				t.Fatal(err)
			}
			target, targetSDK := mountDurableReceiptWireRuntime(t, targetRuntime)
			defer closeDurableReceiptWireRuntime(t, target, targetSDK, targetRuntime)
			installRuntimeRetiredEvidence(t, ctx, targetRuntime, target, local)
			beforeLength, _, beforeEvicted := targetRuntime.MutationLogStats()

			stream, err := newReplicationRawClient(t, source.url).Snapshot(
				ctx,
				connect.NewRequest(&pb.SnapshotRequest{
					RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT,
				}),
			)
			if err != nil {
				t.Fatal(err)
			}
			result, installErr := newDurableReceiptSnapshotInstaller(
				t,
				targetConfig,
				target,
			).Install(ctx, stream)
			_ = stream.Close()
			if !errors.Is(installErr, tc.want) || result.Header != nil {
				t.Fatalf("conflicting retired union = (%+v, %v), want %v", result, installErr, tc.want)
			}
			if _, ok := targetRuntime.GraphCache().GetVertex("must-not-publish"); ok {
				t.Fatal("rejected retired union published graph state")
			}
			afterLength, _, afterEvicted := targetRuntime.MutationLogStats()
			if afterLength != beforeLength || afterEvicted != beforeEvicted {
				t.Fatalf(
					"rejected retired union changed WAL boundary: before=(%d,%d) after=(%d,%d)",
					beforeLength,
					beforeEvicted,
					afterLength,
					afterEvicted,
				)
			}
			requireRuntimeRetiredReceipt(
				t,
				ctx,
				targetRuntime,
				target,
				targetID,
				tc.targetResult,
			)
		})
	}
}

func closeDurableReceiptWireRuntime(
	t *testing.T,
	server *connectTestServer,
	sdk *client.Lantern,
	runtime *service.ServingRuntime,
) {
	t.Helper()
	if err := sdk.Close(); err != nil {
		t.Fatal(err)
	}
	server.srv.Close()
	if err := runtime.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestDurableReceiptBackupSchedule_RealConnectWire(t *testing.T) {
	walPath := filepath.Join(t.TempDir(), "receipts.wal")
	backupDir := t.TempDir()
	t.Setenv("LANTERN_STRICT_CONFIG", "false")
	t.Setenv("LANTERN_RECEIPT_MODE", "fresh")
	t.Setenv("LANTERN_DATA_DIR", walPath)
	t.Setenv("LANTERN_RECEIPT_EPOCH", strings.Repeat("42", 16))
	t.Setenv("LANTERN_RECEIPT_RETENTION", "1h")
	t.Setenv("LANTERN_RECEIPT_MAX_ENTRIES", "32")
	t.Setenv("LANTERN_RECEIPT_MAX_BYTES", "1048576")
	t.Setenv("LANTERN_NODE_ID", strings.Repeat("31", 16))
	t.Setenv("LANTERN_BACKUP_ENABLED", "true")
	t.Setenv("LANTERN_BACKUP_DIR", backupDir)
	t.Setenv("LANTERN_BACKUP_INTERVAL", "20ms")
	t.Setenv("LANTERN_BACKUP_RETAIN", "1")
	t.Setenv("LANTERN_BACKUP_INSTANCE_ID", "receipt-wire-owner")
	t.Setenv("LANTERN_BACKUP_RESTORE_ON_START", "false")

	cfg, err := provider.NewConfig(os.Environ())
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Backup.Enabled || cfg.Backup.RestoreOnStart {
		t.Fatalf("durable backup config = %+v", cfg.Backup)
	}

	runtime, cleanup, err := provider.NewServingRuntime(
		cfg.Receipts,
		cfg.Cache,
		cfg.Search,
		cfg.MutationLog,
		cfg.Replication,
		cfg.Backup,
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup()
	})
	primary := runtime.Executor().WithTombstoneTTL(2 * time.Hour)
	replicationService := runtime.Replication()
	certified, err := provider.NewRuntimeCertified(
		runtime,
		primary,
		replicationService,
		provider.NetConfig{},
	)
	if err != nil {
		t.Fatal(err)
	}
	var audit bytes.Buffer
	backupper, err := provider.NewBackupper(
		cfg.Backup,
		cfg.Receipts,
		runtime,
		primary,
		certified,
		prometheus.NewRegistry(),
		slog.New(slog.NewJSONHandler(&audit, nil)),
	)
	if err != nil {
		t.Fatal(err)
	}
	server := newConnectTestServer(t, primary, replicationService)
	sdk := newConnectClientFor(t, server.url)

	runCtx, stop := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() {
		runDone <- backupper.Run(runCtx)
	}()
	var stopOnce sync.Once
	var stopErr error
	stopAndJoin := func() error {
		stopOnce.Do(func() {
			stop()
			select {
			case err := <-runDone:
				stopErr = err
			case <-time.After(5 * time.Second):
				stopErr = errors.New("durable backup scheduler did not stop")
			}
		})
		return stopErr
	}
	t.Cleanup(func() {
		if err := stopAndJoin(); err != nil {
			t.Errorf("stop durable backup scheduler: %v", err)
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if outcome, err := sdk.PutVertex(ctx, "durable/backup-wire", "persisted", time.Hour); err != nil ||
		outcome != client.PutOutcomeAppliedAndLive {
		t.Fatalf("wire PutVertex = (%v, %v)", outcome, err)
	}
	if err := stopAndJoin(); err != nil {
		t.Fatal(err)
	}
	cleanup()
	cfg.Cache.DataDir = filepath.Join(t.TempDir(), "restored")
	cfg.Receipts.Mode = provider.ReceiptModeRestart
	cfg.Backup.RestoreOnStart = true
	cfg.Backup.RestoreRequired = true
	if _, cleanup, err := provider.NewServingRuntime(cfg.Receipts, cfg.Cache, cfg.Search, cfg.MutationLog, cfg.Replication, cfg.Backup, nil); err == nil {
		cleanup()
		t.Fatal("receipt restart resumed an unwitnessed backup")
	}
	restoreFinalPoint(t, ctx, audit.Bytes(), cfg.Backup, cfg.Cache.DataDir, runtime.NodeID())
	restoredRuntime, closeRestore, err := provider.NewServingRuntime(cfg.Receipts, cfg.Cache, cfg.Search, cfg.MutationLog, cfg.Replication, cfg.Backup, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer closeRestore()
	if graph := restoredRuntime.GraphCache(); !graph.OmitsPermanentIsolatedVertices() ||
		graph.VertexCount() != 1 || len(graph.SnapshotVertices()) != 0 {
		t.Fatal("restart from the witnessed physical backup retained an isolated Vertex descriptor")
	}
	restoredService := restoredRuntime.Executor()
	restoredServer := newConnectTestServer(t, restoredService, nil)
	got, err := newConnectClientFor(t, restoredServer.url).GetVertex(ctx, "durable/backup-wire")
	if err != nil || got.GetString_() != "persisted" || restoredService.LocalSeq(runtime.NodeID()) != 1 || restoredRuntime.NodeID() != runtime.NodeID() {
		t.Fatalf("restored graph or replication cut differs: %v, %v", got, err)
	}
}

func TestReceiptProviderGraphMutationPreservesSearchRollbackAndRestart_RealConnectWire(t *testing.T) {
	t.Setenv("LANTERN_STRICT_CONFIG", "false")
	t.Setenv("LANTERN_RECEIPT_MODE", "fresh")
	t.Setenv("LANTERN_DATA_DIR", t.TempDir())
	t.Setenv("LANTERN_RECEIPT_EPOCH", strings.Repeat("52", 16))
	t.Setenv("LANTERN_RECEIPT_RETENTION", "1h")
	t.Setenv("LANTERN_RECEIPT_MAX_ENTRIES", "32")
	t.Setenv("LANTERN_RECEIPT_MAX_BYTES", "1048576")
	t.Setenv("LANTERN_NODE_ID", strings.Repeat("51", 16))
	cfg, err := provider.NewConfig(os.Environ())
	if err != nil {
		t.Fatal(err)
	}
	cfg.Search.Enabled = true
	// Single-character fields produce no bigrams. The namespaced projection
	// indexes two terms per document and deletion frees exactly two terms.
	cfg.Search.AnalysisLimits.MaxLiveTerms = 4
	open := func() (*service.ServingRuntime, *connectTestServer, graphv1connect.LanternServiceClient, func()) {
		t.Helper()
		runtime, cleanup, err := provider.NewServingRuntime(cfg.Receipts, cfg.Cache, cfg.Search, cfg.MutationLog, cfg.Replication, cfg.Backup, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(cleanup)
		primary := runtime.Executor().WithTombstoneTTL(2 * time.Hour).
			WithSearchLimits(productionSearchLimits(cfg.Search.Enabled, cfg.Search.Positions))
		peer := runtime.Replication()
		peer.WithSearchConfig(primary)
		certified, err := provider.NewRuntimeCertified(runtime, primary, peer, cfg.Net)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := provider.NewBackupper(cfg.Backup, cfg.Receipts, runtime, primary, certified, prometheus.NewRegistry(), nil); err != nil {
			t.Fatal(err)
		}
		if err := runtime.ActivatePublicReceipts(primary, peer); err != nil {
			t.Fatal(err)
		}
		server := newConnectTestServer(t, primary, peer)
		return runtime, server, graphv1connect.NewLanternServiceClient(h2cClient(), server.url), cleanup
	}
	ctx := t.Context()
	runtime, server, raw, cleanup := open()
	const tail, head, ballast = "a", "b", "c"
	expiry := timestamppb.New(time.Now().UTC().Add(time.Hour))
	vertex := func(key, value string) *pb.Vertex {
		return &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: value}, Expiration: expiry}
	}
	tailVertex, headVertex := vertex(tail, "x"), vertex(head, "y")
	if _, err := raw.PutVertices(ctx, connect.NewRequest(&pb.PutVerticesRequest{Vertices: []*pb.Vertex{tailVertex, vertex(ballast, "z")}})); err != nil {
		t.Fatal(err)
	}
	if graph := runtime.GraphCache(); !graph.OmitsPermanentIsolatedVertices() ||
		graph.VertexCount() != 2 || len(graph.SnapshotVertices()) != 0 {
		t.Fatal("production Receipt provider did not omit the live finite isolated descriptors")
	}
	checkSearch := func(query string, want *pb.Vertex) {
		t.Helper()
		response, err := raw.SearchVertices(ctx, connect.NewRequest(&pb.SearchVerticesRequest{
			Query: query, Limit: 4, Projection: pb.SearchProjection_SEARCH_PROJECTION_FULL_VERTEX,
		}))
		if err != nil {
			t.Fatal(err)
		}
		hits := response.Msg.GetHits()
		if want == nil && len(hits) == 0 {
			return
		}
		if want == nil || len(hits) != 1 || !proto.Equal(hits[0].GetVertex(), want) {
			t.Fatalf("Search %q = %v, want %v", query, hits, want)
		}
	}
	checkSearch("x", tailVertex)
	capability := receiptProtocolCapability(t, receiptProtocolWireServer{raw: raw})
	identity := receiptProtocolContext(t, capability, 0x53, 2, time.UnixMilli(int64(capability.GetServerNowUnixMs())))
	id := graphcache.ContribID{0x54}
	edge := &pb.Edge{Tail: tail, Head: head, Weight: 2, Expiration: expiry}
	request := &pb.MutateGraphRequest{
		ReceiptContext: identity,
		Items: []*pb.GraphMutationItem{
			{Operation: &pb.GraphMutationItem_PutVertex{PutVertex: headVertex}},
			{Operation: &pb.GraphMutationItem_AddEdge{AddEdge: &pb.GraphMutationEdgeAdd{Edge: edge, ContribId: id[:]}}},
		},
	}
	witness := func() service.TarpBackupWitness {
		t.Helper()
		var result service.TarpBackupWitness
		if err := runtime.GraphStore().WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
			var err error
			result, err = runtime.TarpBackupWitness(snap, gen)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return result
	}
	status := func(confirmed bool) []*pb.MutationReceipt {
		t.Helper()
		response, err := raw.GetReceiptStatuses(ctx, connect.NewRequest(&pb.GetReceiptStatusesRequest{OperationIds: identity.GetOperationIds()}))
		if err != nil || len(response.Msg.GetStatuses()) != 2 {
			t.Fatalf("status = %v, %v", response, err)
		}
		var out []*pb.MutationReceipt
		for _, item := range response.Msg.GetStatuses() {
			if (item.GetReceipt() != nil) != confirmed {
				t.Fatalf("status after publication = %v, confirmed=%t", item, confirmed)
			}
			out = append(out, item.GetReceipt())
		}
		return out
	}
	before := witness()
	rejected, err := raw.MutateGraph(ctx, connect.NewRequest(request))
	if rejected != nil || connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatalf("mixed Search admission = %v, %v", rejected, err)
	}
	var wireErr *connect.Error
	var limited bool
	if errors.As(err, &wireErr) {
		for _, detail := range wireErr.Details() {
			msg, _ := detail.Value()
			searchDetail, _ := msg.(*pb.SearchErrorDetail)
			limited = limited || searchDetail.GetReason() == pb.SearchErrorReason_SEARCH_INDEX_BUDGET_EXHAUSTED &&
				searchDetail.GetWorkKind() == "live_terms"
		}
	}
	if !limited {
		t.Fatalf("mixed failure lost its definite Search cause: %v", err)
	}
	after := witness()
	if after.ReceiptHighWaterMillis < before.ReceiptHighWaterMillis {
		t.Fatal("receipt time regressed on rollback")
	}
	after.ReceiptHighWaterMillis = before.ReceiptHighWaterMillis
	if after != before || before.LocalSeq != 1 || runtime.Executor().LocalSeq(runtime.NodeID()) != 1 {
		t.Fatal("rejected mixed mutation changed the durable origin, relay or receipt cut")
	}
	status(false)
	if _, err := raw.GetVertex(ctx, connect.NewRequest(&pb.GetVertexRequest{Key: head})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("rejected mixed mutation left a Vertex: %v", err)
	}
	getEdge := func() (*connect.Response[pb.GetEdgeResponse], error) {
		return raw.GetEdge(ctx, connect.NewRequest(&pb.GetEdgeRequest{Tail: tail, Head: head}))
	}
	if _, err := getEdge(); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("rejected mixed mutation left an Edge: %v", err)
	}
	checkSearch("y", nil)
	checkSearch("x", tailVertex)

	if _, err := raw.DeleteVertex(ctx, connect.NewRequest(&pb.DeleteVertexRequest{Key: ballast})); err != nil {
		t.Fatal(err)
	}
	accepted, err := raw.MutateGraph(ctx, connect.NewRequest(request))
	if err != nil || len(accepted.Msg.GetResults()) != 2 ||
		accepted.Msg.GetResults()[0].GetPutVertex() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE ||
		accepted.Msg.GetResults()[1].GetAddEdgeEffectiveWeight() != edge.GetWeight() {
		t.Fatalf("exact retry = %v, %v", accepted, err)
	}
	acceptedStatuses := status(true)
	committed := witness()
	if committed.LocalSeq != 3 || committed.ReceiptCount != 2 {
		t.Fatalf("accepted cut = %+v", committed)
	}
	checkSearch("y", headVertex)
	server.srv.Close()
	cleanup()

	cfg.Receipts.Mode = provider.ReceiptModeRestart
	runtime, _, raw, _ = open()
	replayed, err := raw.MutateGraph(ctx, connect.NewRequest(request))
	if err != nil || !proto.Equal(replayed.Msg, accepted.Msg) {
		t.Fatalf("reopened receipt replay = %v, %v", replayed, err)
	}
	for i, reopened := range status(true) {
		if !proto.Equal(reopened, acceptedStatuses[i]) {
			t.Fatalf("receipt %d changed on Full reopen: %v, want %v", i, reopened, acceptedStatuses[i])
		}
	}
	reopened := witness()
	if reopened.ReceiptHighWaterMillis < committed.ReceiptHighWaterMillis {
		t.Fatal("receipt time regressed on Full reopen")
	}
	reopened.ReceiptHighWaterMillis = committed.ReceiptHighWaterMillis
	if reopened != committed || runtime.Executor().LocalSeq(runtime.NodeID()) != 3 {
		t.Fatal("reopened original receipt replay changed the accepted cut")
	}
	gotEdge, err := getEdge()
	if err != nil || !proto.Equal(gotEdge.Msg.GetEdge(), edge) {
		t.Fatalf("reopened first Edge = %v, %v", gotEdge, err)
	}
	checkSearch("x", tailVertex)
	checkSearch("y", headVertex)
}

func TestReceiptProviderSignedSnapshotPreservesSparseGraphAndSearch_RealConnectWire(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	const namespace = "namespaced-v1"
	const island, left, right = "isolated", "left", "right"
	const original, changed = "plum", "mango"
	now := time.Now().UTC()
	observed, clockOwner := now.Add(2*time.Second), new(byte)
	expires := timestamppb.New(now.Add(time.Hour))

	t.Setenv("LANTERN_STRICT_CONFIG", "false")
	t.Setenv("LANTERN_RECEIPT_MODE", "fresh")
	t.Setenv("LANTERN_RECEIPT_RETENTION", "1h")
	t.Setenv("LANTERN_RECEIPT_MAX_ENTRIES", "32")
	t.Setenv("LANTERN_RECEIPT_MAX_BYTES", "1048576")
	var runtimeConfig [2]*provider.Config
	var receiptConfig [2]service.ReceiptDatabaseConfig
	fixture := newPeerSecurityFixture(t, peerSecurityOptions{
		Now:        func() time.Time { return observed },
		TimeBounds: func() (time.Time, time.Time, error) { return observed, observed, nil },
		Time: func() (provider.PeerTimeObservation, error) {
			return peerWireObservation{clockOwner, observed, observed, 0}, nil
		},
		LogOptions: func(int) mutationlog.Options { return mutationlog.Options{Capacity: 2, SubscriberBuffer: 4} },
		OpenData: func(i int, directory string, node hlc.NodeID, log mutationlog.Options) (*service.ServingRuntime, error) {
			rcfg := clusterRecoveryReceiptConfig(directory, node)
			t.Setenv("LANTERN_NODE_ID", hex.EncodeToString(node[:]))
			t.Setenv("LANTERN_RECEIPT_EPOCH", hex.EncodeToString(rcfg.Receipt.Epoch[:]))
			cfg, err := provider.NewConfig(os.Environ())
			if err != nil {
				return nil, err
			}
			cfg.Cache.DataDir = directory
			cfg.Search.Enabled = true
			cfg.MutationLog.Capacity, cfg.MutationLog.SubscriberBuffer = log.Capacity, log.SubscriberBuffer
			rcfg.ConfigureGraph = func(graph *graphcache.GraphCache[string, *pb.Vertex]) error {
				provider.ConfigureGraphCache(graph, cfg.Cache, provider.SearchConfig{})
				return nil
			}
			runtimeConfig[i], receiptConfig[i] = cfg, rcfg
			runtime, _, err := provider.NewServingRuntime(cfg.Receipts, cfg.Cache, cfg.Search, cfg.MutationLog, cfg.Replication, cfg.Backup, nil)
			if err != nil {
				return nil, err
			}
			runtime.Executor().WithTombstoneTTL(time.Hour)
			return runtime, nil
		},
	})
	mount := func(runtime *service.ServingRuntime, index int, mode provider.ReceiptMode) receiptProtocolWireServer {
		t.Helper()
		runtime.Executor().WithSearchLimits(productionSearchLimits(true, runtimeConfig[index].Search.Positions))
		return mountReceiptProtocolWireRuntime(t, runtime, receiptConfig[index], provider.NetConfig{}, time.Hour, mode)
	}
	source, target := mount(fixture.data[0], 0, provider.ReceiptModeFresh), mount(fixture.data[1], 1, provider.ReceiptModeFresh)
	transport, err := provider.NewWorkloadPeerTransport(fixture.runtimes[1], provider.NetConfig{})
	if err != nil {
		t.Fatal(err)
	}
	// Both Edge sizes use the same limits. An Edge can contribute a causal
	// barrier frame as well as its live Source frame.
	const graphFrameLimit, receiptLimit = 160, 32
	installer := newDurableReceiptSnapshotInstallerWithTargetLimits(t, target.config, target.server.svc, backup.ReceiptSnapshotCollectorLimits{
		MaxFrameBytes: 8 << 20, MaxFrames: 2 + graphFrameLimit + 2*receiptLimit,
		MaxTransportBytes: 16 << 20, MaxCanonicalSpoolBytes: 16 << 20,
		MaxActiveReceipts: receiptLimit, MaxRetiredEpochs: receiptLimit, MaxRetiredReceipts: receiptLimit,
		MaxOrigins: 16, MaxGraphFrames: graphFrameLimit,
	})
	vertex := func(key, value string) *pb.Vertex {
		return &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: value}, Expiration: expires}
	}
	endpoints := []string{left, right, "endpoint-2", "endpoint-3", "endpoint-4", "endpoint-5", "endpoint-6", "endpoint-7"}
	edgeKey := func(edge *pb.Edge) graphstore.EdgeKey[string] {
		return graphstore.EdgeKey[string]{Tail: "data:" + edge.GetTail(), Head: "data:" + edge.GetHead()}
	}
	initialEdges, expandedEdges := make(map[graphstore.EdgeKey[string]]*pb.Edge), make(map[graphstore.EdgeKey[string]]*pb.Edge)
	var ring, extraEdges []*pb.Edge
	for tail, from := range endpoints {
		for head, to := range endpoints {
			if head == tail {
				continue
			}
			edge := &pb.Edge{Tail: from, Head: to, Weight: float32(tail + head + 1), Expiration: expires}
			key := edgeKey(edge)
			expandedEdges[key] = edge
			if head == (tail+1)%len(endpoints) {
				ring = append(ring, edge)
				initialEdges[key] = edge
			} else {
				extraEdges = append(extraEdges, edge)
			}
		}
	}
	wantEdge := ring[0]
	put := func(key, value string, receipt *pb.MutationReceiptContext) {
		t.Helper()
		if _, err := source.raw.PutVertex(ctx, connect.NewRequest(&pb.PutVertexRequest{Vertex: vertex(key, value), ReceiptContext: receipt})); err != nil {
			t.Fatal(err)
		}
	}
	putEdges := func(edges []*pb.Edge) {
		t.Helper()
		got, err := source.raw.PutEdges(ctx, connect.NewRequest(&pb.PutEdgesRequest{Edges: edges}))
		if err != nil || len(got.Msg.GetOutcomes()) != len(edges) {
			t.Fatalf("seed %d Edge buckets = %v, %v", len(edges), got, err)
		}
		for i, outcome := range got.Msg.GetOutcomes() {
			if outcome != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
				t.Fatalf("Edge %d of %d: %v", i, len(edges), outcome)
			}
		}
	}
	applySnapshot := func() {
		t.Helper()
		cutoff := source.server.svc.LocalSeq(source.config.NodeID)
		var before uint64
		if err := target.runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
			before = view.Generation
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		pumpCtx, stop := context.WithCancel(ctx)
		pump := replication.NewPump(replication.Config{
			NodeID: target.config.NodeID, NamespaceFormat: namespace,
			Peers: []string{fixture.servers[0].URL}, PeerTransport: transport,
			BackoffMin: 5 * time.Millisecond, BackoffMax: 20 * time.Millisecond,
			SearchConfigFingerprint: target.server.svc.SearchConfigFingerprint(),
		}, target.server.svc, installer)
		done := make(chan error, 1)
		go func() { done <- pump.Run(pumpCtx) }()
		t.Cleanup(stop)
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		waitFrontier := func(want uint64) {
			t.Helper()
			for requireOriginSequence(t, target.server.svc, source.config.NodeID) != want {
				select {
				case <-ticker.C:
				case <-ctx.Done():
					t.Fatalf("signed Snapshot frontier=%d, want=%d: %+v", requireOriginSequence(t, target.server.svc, source.config.NodeID), want, pump.Snapshot())
				}
			}
		}
		waitFrontier(cutoff)
		// The next mutation proves the signed tail has been claimed before
		// this fixture disconnects and asks the same peer for a second cut.
		put(left, left, nil)
		waitFrontier(cutoff + 1)
		stop()
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal("signed receipt Pump did not stop", ctx.Err())
		}
		if err := target.runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
			if view.Generation == before {
				return errors.New("signed receipt Snapshot did not select a generation")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := graphstore.NewRows[string, []byte](tarp.StringCodec{}, tarp.BytesCodec{})
	if err != nil {
		t.Fatal(err)
	}
	check := func(wire receiptProtocolWireServer, value string, wantEdges map[graphstore.EdgeKey[string]]*pb.Edge, extra ...*pb.Vertex) {
		t.Helper()
		wantVertices := []*pb.Vertex{vertex(island, value)}
		for _, key := range endpoints {
			wantVertices = append(wantVertices, vertex(key, key))
		}
		wantVertices = append(wantVertices, extra...)
		graph := wire.runtime.GraphCache()
		if !graph.OmitsPermanentIsolatedVertices() || graph.VertexCount() != len(wantVertices) {
			t.Fatalf("signed sparse cut has %d physical Vertices, want %d", graph.VertexCount(), len(wantVertices))
		}
		if projection := graph.SnapshotVertices(); len(projection) != 0 {
			t.Fatalf("signed cut retained %d finite Vertex descriptors, want none", len(projection))
		}
		representative := graphcache.EdgeKey[string](edgeKey(wantEdge))
		if graph.EdgeCount() != len(wantEdges) || graph.ResidentEdgeCount() != 0 || !graph.UsesSettledUnprojectedEdgeHeaders() ||
			!graph.UsesUnprojectedEdgePrefixCandidates([]graphcache.EdgeKey[string]{representative}) {
			t.Fatalf("signed cut has %d logical Edges and %d resident Edge descriptors; want %d and 0",
				graph.EdgeCount(), graph.ResidentEdgeCount(), len(wantEdges))
		}
		if err := wire.runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
			stats, err := view.Rows().VerifyTopology(ctx)
			if err != nil || stats.Edges != uint64(len(wantEdges)) {
				return fmt.Errorf("certified topology has %d Edges, want %d: %v", stats.Edges, len(wantEdges), err)
			}
			witness, err := wire.runtime.TarpBackupWitness(view.Snapshot, view.Generation)
			if err != nil || witness.ReceiptCount != 1 || witness.ReceiptRetiredCount != 0 {
				return fmt.Errorf("selected Receipt counts = %d active and %d retired, want 1 and 0: %v",
					witness.ReceiptCount, witness.ReceiptRetiredCount, err)
			}
			seen := 0
			for edge, err := range rows.Recovery(view.Rows()).Edges(ctx, now) {
				if err != nil {
					return err
				}
				want := wantEdges[edge.Key]
				if want == nil || edge.Retained.Count != 1 || edge.Weight != want.GetWeight() ||
					!edge.Retained.Latest.Equal(want.GetExpiration().AsTime()) {
					return fmt.Errorf("unexpected selected Edge or Source: %+v, want %v", edge, want)
				}
				seen++
			}
			if seen != len(wantEdges) {
				return fmt.Errorf("selected Source order covers %d Edges, want %d", seen, len(wantEdges))
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		for _, want := range wantVertices {
			got, err := wire.raw.GetVertex(ctx, connect.NewRequest(&pb.GetVertexRequest{Key: want.GetKey()}))
			if err != nil || !proto.Equal(got.Msg.GetVertex(), want) {
				t.Fatalf("finite Vertex %q = %v, %v, want %v", want.GetKey(), got, err, want)
			}
		}
		wait, cancel := context.WithTimeout(ctx, 4*time.Second)
		defer cancel()
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		for stats := wire.runtime.SearchIndexStats(wait); stats.Health != search.IndexHealthy; stats = wire.runtime.SearchIndexStats(wait) {
			select {
			case <-tick.C:
			case <-wait.Done():
				t.Fatalf("Search could not qualify the selected signed cut: %+v", stats)
			}
		}
		hits, err := wire.raw.SearchVertices(ctx, connect.NewRequest(&pb.SearchVerticesRequest{
			Query: value, Limit: 5, Projection: pb.SearchProjection_SEARCH_PROJECTION_FULL_VERTEX,
		}))
		if err != nil || len(hits.Msg.GetHits()) != 1 || hits.Msg.GetHits()[0].GetKey() != island ||
			!proto.Equal(hits.Msg.GetHits()[0].GetVertex(), wantVertices[0]) {
			t.Fatalf("Search of the isolated Vertex = %v, %v", hits, err)
		}
		edge, err := wire.raw.GetEdge(ctx, connect.NewRequest(&pb.GetEdgeRequest{Tail: left, Head: right}))
		if err != nil || !proto.Equal(edge.Msg.GetEdge(), wantEdge) {
			t.Fatalf("retained Edge = %v, %v, want %v", edge, err, wantEdge)
		}
	}
	capability := receiptProtocolCapability(t, source)
	identity := receiptProtocolContext(t, capability, 0x55, 1, time.UnixMilli(int64(capability.GetServerNowUnixMs())))
	put(island, original, identity)
	for _, key := range endpoints {
		put(key, key, nil)
	}
	putEdges(ring)
	status := func(wire receiptProtocolWireServer) *pb.MutationReceipt {
		t.Helper()
		got, err := wire.raw.GetReceiptStatus(ctx, connect.NewRequest(&pb.GetReceiptStatusRequest{OperationId: identity.GetOperationIds()[0]}))
		if err != nil || got.Msg.GetStatus().GetReceipt() == nil {
			t.Fatalf("original receipt = %v, %v", got, err)
		}
		return got.Msg.GetStatus().GetReceipt()
	}
	sentReceipt := status(source)
	applySnapshot()
	check(target, original, initialEdges)
	if !proto.Equal(status(target), sentReceipt) {
		t.Fatal("fresh signed Snapshot changed the original receipt")
	}

	finishBackup := pinNativeSnapshotBackup(t, ctx, target.server.svc.Public().BackupSnapshot)
	put(island, changed, nil)
	detached := []*pb.Vertex{vertex("detached-first", "kiwi"), vertex("detached-second", "pear")}
	for _, row := range detached {
		put(row.GetKey(), row.GetString_(), nil)
	}
	// The installed receipt stream cannot regress the target's clock after
	// the status probe above observed the first receipt.
	_ = receiptProtocolCapability(t, source)
	applySnapshot()
	check(target, changed, initialEdges, detached...)
	if !proto.Equal(status(target), sentReceipt) {
		t.Fatal("changed signed Snapshot altered the original receipt")
	}
	old := finishBackup()
	var pinned *pb.Vertex
	for _, row := range old {
		if vertex := row.GetVertex(); vertex.GetKey() == island {
			pinned = vertex
		}
	}
	if pinned.GetString_() != original || !proto.Equal(pinned.GetExpiration(), expires) {
		t.Fatalf("old public Backup crossed the signed Graph selection: %v", old)
	}

	// Vary the retained Edge count with identical Vertex keys and one Source
	// per Edge. Three batches force the two-entry relay to require a Snapshot.
	finishEdgeBackup := pinNativeSnapshotBackup(t, ctx, target.server.svc.Public().BackupSnapshot)
	const batchSize = 16
	for start := 0; start < len(extraEdges); start += batchSize {
		putEdges(extraEdges[start:min(start+batchSize, len(extraEdges))])
	}
	_ = receiptProtocolCapability(t, source)
	applySnapshot()
	check(target, changed, expandedEdges, detached...)
	if !proto.Equal(status(target), sentReceipt) {
		t.Fatal("Edge-only signed Snapshot altered the original receipt")
	}
	pinnedEdges, pinnedVertices := make(map[graphstore.EdgeKey[string]]bool), 0
	for _, row := range finishEdgeBackup() {
		if edge := row.GetEdge(); edge != nil {
			key := edgeKey(edge)
			if want := initialEdges[key]; pinnedEdges[key] || !proto.Equal(edge, want) {
				t.Fatalf("unexpected or repeated Edge in the old public Backup: %v, want %v", edge, want)
			}
			pinnedEdges[key] = true
		} else if row.GetVertex() != nil {
			pinnedVertices++
		}
	}
	if wantVertices := 1 + len(endpoints) + len(detached); len(pinnedEdges) != len(initialEdges) || pinnedVertices != wantVertices {
		t.Fatalf("old public Backup has %d Edges and %d Vertices, want %d and %d",
			len(pinnedEdges), pinnedVertices, len(initialEdges), wantVertices)
	}
	target.server.srv.Close()
	if err := target.runtime.Close(); err != nil {
		t.Fatal(err)
	}
	cfg := runtimeConfig[1]
	cfg.Receipts.Mode = provider.ReceiptModeRestart
	reopened, cleanup, err := provider.NewServingRuntime(cfg.Receipts, cfg.Cache, cfg.Search, cfg.MutationLog, cfg.Replication, cfg.Backup, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	reopenedWire := mount(reopened, 1, provider.ReceiptModeRestart)
	check(reopenedWire, changed, expandedEdges, detached...)
	if !proto.Equal(status(reopenedWire), sentReceipt) {
		t.Fatal("Full provider restart altered the original receipt")
	}
}

const (
	managedReceiptChild        = "managed-receipt-snapshot-child"
	managedReceiptExit         = 71
	managedReceiptTombstoneTTL = time.Hour
)

type managedReceiptSelection struct {
	Witness            service.TarpBackupWitness
	Expires            time.Time
	Origin             *pb.OriginState
	IDs                [][]byte
	Original           [][]byte
	Scale              managedScaleShape
	D4                 managedScaleD4Witness
	PinnedGeneration   uint64
	SelectedRowsDigest [32]byte
}

func TestManagedReceiptSnapshotProcessRecovery_RealConnectWire(t *testing.T) {
	if n := len(os.Args); n >= 5 && os.Args[n-3] == managedReceiptChild {
		phase, dir := os.Args[n-2], os.Args[n-1]
		switch phase {
		case "install":
			installManagedReceiptSelection(t, dir, managedScaleShape{})
		case "restart":
			restartManagedReceiptSelection(t, dir, "target")
		default:
			t.Fatalf("unexpected managed Receipt phase %q", phase)
		}
		return
	}
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, phase := range []string{"install", "restart"} {
		cmd := exec.CommandContext(ctx, exe, "-test.run=^TestManagedReceiptSnapshotProcessRecovery_RealConnectWire$", "-test.v", "--", managedReceiptChild, phase, dir)
		output, err := cmd.CombinedOutput()
		if phase == "install" {
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != managedReceiptExit {
				t.Fatalf("installer did not exit at durable selection: %v\n%s", err, output)
			}
		} else if err != nil {
			t.Fatalf("ordinary restart failed: %v\n%s", err, output)
		}
		t.Logf("%s: %s", phase, output)
	}
}

func managedReceiptConfig(t *testing.T, path string, id hlc.NodeID, mode provider.ReceiptMode) (*provider.Config, service.ReceiptDatabaseConfig) {
	t.Helper()
	wire := clusterRecoveryReceiptConfig(path, id)
	cfg, err := provider.NewConfig([]string{
		"LANTERN_STRICT_CONFIG=false", "LANTERN_AUTH_MODE=off",
		"LANTERN_RECEIPT_MODE=" + string(mode), "LANTERN_RECEIPT_RETENTION=1h",
		"LANTERN_TOMBSTONE_TTL=" + managedReceiptTombstoneTTL.String(), "LANTERN_RECEIPT_MAX_ENTRIES=32", "LANTERN_RECEIPT_MAX_BYTES=1048576",
		"LANTERN_NODE_ID=" + hex.EncodeToString(id[:]), "LANTERN_RECEIPT_EPOCH=" + hex.EncodeToString(wire.Receipt.Epoch[:]),
	})
	if err != nil {
		t.Fatal(err)
	}
	wire.Receipt.Retention = time.Hour
	cfg.Cache.DataDir, cfg.Search.Enabled = path, true
	cfg.MutationLog.Capacity, cfg.MutationLog.SubscriberBuffer = 1, 4
	wire.ConfigureGraph = func(graph *graphcache.GraphCache[string, *pb.Vertex]) error {
		provider.ConfigureGraphCache(graph, cfg.Cache, provider.SearchConfig{})
		return nil
	}
	return cfg, wire
}

func installManagedReceiptSelection(t *testing.T, dir string, shape managedScaleShape) {
	timeout := 25 * time.Second
	if shape.GraphRows != 0 {
		timeout = 2 * time.Minute
	}
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	defer cancel()
	var configs [2]service.ReceiptDatabaseConfig
	observed, timeOwner := time.Now().Add(2*time.Second), new(byte)
	f := newPeerSecurityFixture(t, peerSecurityOptions{
		Now:        func() time.Time { return observed },
		TimeBounds: func() (time.Time, time.Time, error) { return observed, observed, nil },
		Time: func() (provider.PeerTimeObservation, error) {
			return peerWireObservation{timeOwner, observed, observed, 0}, nil
		},
		OpenData: func(i int, path string, id hlc.NodeID, _ mutationlog.Options) (*service.ServingRuntime, error) {
			if i == 1 {
				path = filepath.Join(dir, "target")
			}
			cfg, wire := managedReceiptConfig(t, path, id, provider.ReceiptModeFresh)
			if shape.GraphRows != 0 {
				configureManagedScaleBudgets(cfg, shape)
			}
			configs[i] = wire
			runtime, _, err := provider.NewServingRuntime(cfg.Receipts, cfg.Cache, cfg.Search, cfg.MutationLog, cfg.Replication, cfg.Backup, nil)
			if err != nil {
				return nil, err
			}
			runtime.Executor().WithTombstoneTTL(cfg.Replication.TombstoneTTL)
			return runtime, nil
		},
	})
	source := mountReceiptProtocolWireRuntime(t, f.data[0], configs[0], provider.NetConfig{}, time.Hour, provider.ReceiptModeFresh)
	target := f.data[1]
	transport, err := provider.NewWorkloadPeerTransport(f.runtimes[1], provider.NetConfig{})
	if err != nil {
		t.Fatal(err)
	}
	var installer *backup.ReceiptSnapshotInstaller
	if shape.GraphRows == 0 {
		installer = newDurableReceiptSnapshotInstallerWithTarget(t, configs[1], f.primary[1])
	} else {
		installer = newDurableReceiptSnapshotInstallerWithTargetLimits(t, configs[1], f.primary[1], managedScaleSnapshotLimits(shape))
		seedManagedScaleGraph(t, ctx, source, shape.GraphRows)
		seedManagedScaleSources(t, ctx, source, shape.SourceRows)
	}
	d4 := seedManagedScaleD4(t, ctx, source, shape.VertexD4Rows)
	peer := graphv1connect.NewLanternReplicationServiceClient(f.runtimes[1].HTTPClient(), f.servers[0].URL,
		connect.WithReadMaxBytes(1<<20))
	// The initial cut and refusal cases exercise signed reception independently
	// of donor tail claims. The final Pump below requests a real coupled tail.
	transfer := func(cancelAtFooter bool) error {
		t.Helper()
		attempt, cancel := context.WithCancel(ctx)
		defer cancel()
		wire, err := peer.Snapshot(attempt, connect.NewRequest(&pb.SnapshotRequest{
			RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT, NamespaceFormat: configs[1].NamespaceFormat,
			ReceiptOriginSection: true, MaxFrameBytes: shape.frameBytes(),
		}))
		if err != nil {
			return err
		}
		defer wire.Close()
		var stream replication.SnapshotStream = wire
		if cancelAtFooter {
			stream = managedReceiptCancelStream{SnapshotStream: wire, cancel: cancel}
		}
		_, err = installer.Install(attempt, stream)
		return err
	}
	installWithTail := func() error {
		t.Helper()
		attempt := &managedReceiptInstallAttempt{ReceiptSnapshotInstaller: installer, result: make(chan error, 1)}
		pump := replication.NewPump(replication.Config{
			NodeID: configs[1].NodeID, NamespaceFormat: configs[1].NamespaceFormat,
			Peers: []string{f.servers[0].URL}, PeerTransport: transport, BackoffMin: time.Second,
		}, f.primary[1], replication.NewPeerSnapshotReceiver(attempt))
		request, stop := context.WithCancel(ctx)
		defer stop()
		done := make(chan error, 1)
		go func() { done <- pump.Run(request) }()
		select {
		case err := <-attempt.result:
			stop()
			if pumpErr := <-done; pumpErr != nil {
				t.Fatal(pumpErr)
			}
			return err
		case <-ctx.Done():
			t.Fatalf("signed managed Snapshot did not reach the installer: %v (%+v)", ctx.Err(), pump.Snapshot())
			return ctx.Err()
		}
	}
	put := func(key, value string, expiry time.Time, seed byte) []byte {
		t.Helper()
		v := &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: value}}
		if !expiry.IsZero() {
			v.Expiration = timestamppb.New(expiry)
		}
		req := &pb.PutVertexRequest{Vertex: v}
		if seed != 0 {
			capability := receiptProtocolCapability(t, source)
			issued := time.UnixMilli(int64(capability.GetServerNowUnixMs())).Add(-time.Second)
			req.ReceiptContext = receiptProtocolContext(t, capability, seed, 1, issued)
		}
		res, err := source.raw.PutVertex(ctx, connect.NewRequest(req))
		if err != nil || res.Msg.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
			t.Fatalf("Put %q = %v, %v", key, res, err)
		}
		if req.ReceiptContext != nil {
			return req.ReceiptContext.GetOperationIds()[0]
		}
		return nil
	}
	genesis, err := target.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	priorID := put("managed/value", "plum", time.Time{}, 1)
	put("managed/keep", "permanent", time.Time{}, 0)
	if err := transfer(false); err != nil {
		t.Fatal(err)
	}
	prior, err := target.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	before, err := target.TarpBackupWitness(prior.Snapshot, prior.Generation)
	if err != nil || before.ReceiptCount != 1 || prior.Generation != genesis.Generation+1 {
		t.Fatalf("prior selected witness = %+v, %v", before, err)
	}
	put("managed/value", "mango", time.Time{}, 0)
	expiry := time.Now().UTC().Truncate(time.Millisecond).Add(12 * time.Second)
	lastID := put("managed/expiry", "tangerine", expiry, 2)
	if err := transfer(false); !errors.Is(err, graphstore.ErrSnapshotReclaimPending) {
		t.Fatalf("signed replacement while its predecessor is pinned = %v", err)
	}
	if err := genesis.Close(); err != nil {
		t.Fatal(err)
	}
	if err := transfer(true); !errors.Is(err, context.Canceled) {
		t.Fatalf("signed replacement canceled at the final wire frame = %v", err)
	}
	if err := target.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		after, err := target.TarpBackupWitness(view.Snapshot, view.Generation)
		// Search maintenance can independently advance the physical revision
		// while both attempts leave Graph selection and durable service evidence intact.
		if err != nil || after != before {
			return fmt.Errorf("refusal or cancellation changed the selected cut: %+v, %v; want %+v", after, err, before)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	selection := managedReceiptSelection{Expires: expiry, IDs: [][]byte{priorID, lastID}, Scale: shape, D4: d4, PinnedGeneration: prior.Generation}
	origins, err := source.runtime.Replication().PeerStatus(ctx, &pb.PeerStatusRequest{NamespaceFormat: source.config.NamespaceFormat})
	if err != nil || len(origins.GetOrigins()) != 1 {
		t.Fatalf("donor Origin = %v, %v", origins, err)
	}
	selection.Origin = origins.GetOrigins()[0]
	if shape.SourceRows != 0 && selection.Origin.GetLastSeq() != managedScaleHigh/managedScaleBatch+managedScaleLow+4 {
		t.Fatalf("Source cell changed the donor Origin frontier: %v", selection.Origin)
	}
	if shape.VertexD4Rows != 0 && selection.Origin.GetLastSeq() != managedScaleHigh/managedScaleBatch+managedScaleLow+5 {
		t.Fatalf("Vertex D4 cell changed the donor Origin frontier: %v", selection.Origin)
	}
	for _, status := range receiptProtocolStatuses(t, ctx, source, selection.IDs) {
		raw, err := (proto.MarshalOptions{Deterministic: true}).Marshal(status.GetReceipt())
		if err != nil || len(raw) == 0 || status.GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED {
			t.Fatalf("donor Original = %v, %v", status, err)
		}
		selection.Original = append(selection.Original, raw)
	}
	rows, err := graphstore.NewRows(tarp.StringCodec{}, tarp.BytesCodec{})
	if err != nil {
		t.Fatal(err)
	}
	var finishScaleSample func()
	f.primary[1].WithLogger(slog.New(receiptSelectedRebuildObserver{
		Handler: slog.NewTextHandler(os.Stderr, nil),
		selected: func() {
			if finishScaleSample != nil {
				finishScaleSample()
			}
			// This callback runs after the durable selector but before the
			// checked Graph rebuild and installer acknowledgement.
			if err := target.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
				w, err := target.TarpBackupWitness(view.Snapshot, view.Generation)
				if err != nil || w.Generation <= before.Generation || w.LocalSeq != before.LocalSeq+1 ||
					w.ReceiptGeneration == before.ReceiptGeneration || w.ReceiptCount != 2 ||
					w.ReceiptBaselineDigest == before.ReceiptBaselineDigest {
					return fmt.Errorf("post-selector Receipt/Graph witness = %+v, %v", w, err)
				}
				old, err := target.TarpBackupWitness(prior.Snapshot, prior.Generation)
				if err != nil || old != before || target.GraphStore().StorageObservation().GraphSnapshotGenerationReservations != 1 {
					return fmt.Errorf("selector lost the old pin or managed slot: %+v, %v", old, err)
				}
				v, found, err := rows.GetVertex(view.Snapshot, view.Generation, "data:managed/expiry")
				if err != nil || !found || !v.Expiration.Equal(expiry) {
					return fmt.Errorf("selected physical expiry = %v, found %t, %v", v.Expiration, found, err)
				}
				if shape.GraphRows != 0 {
					if err := verifyManagedScaleState(ctx, rows, prior, shape, d4); err != nil {
						return err
					}
					if err := verifyManagedScaleState(ctx, rows, view, shape, d4); err != nil {
						return err
					}
					selection.SelectedRowsDigest, err = graphstore.StateDigest(ctx, view.Generation, view.Snapshot)
					if err != nil {
						return err
					}
				}
				selection.Witness = w
				return nil
			}); err != nil {
				panic(err)
			}
			raw, err := json.Marshal(selection)
			if err != nil {
				panic(err)
			}
			if err := createPrivateTestFile(filepath.Join(dir, "selection.json"), raw); err != nil {
				panic(err)
			}
			fmt.Fprintf(os.Stderr, "selected before ack: graph=%d relay=%d receipts=%d clock=%d\n",
				selection.Witness.Generation, selection.Witness.LocalSeq, selection.Witness.ReceiptCount, selection.Witness.ReceiptHighWaterMillis)
			os.Exit(managedReceiptExit)
		},
	}))
	if shape.GraphRows != 0 {
		finishScaleSample = startManagedScalePhase("signed-snapshot-through-selection", shape)
	}
	err = installWithTail()
	if finishScaleSample != nil {
		finishScaleSample()
	}
	t.Fatalf("installer returned without the required post-selection exit: %v", err)
}

func restartManagedReceiptSelection(t *testing.T, dir, targetName string) {
	var before managedReceiptSelection
	raw, err := os.ReadFile(filepath.Join(dir, "selection.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &before); err != nil {
		t.Fatal(err)
	}
	// Cross the short fixture deadline before opening the selected state.
	// The subprocess uses real HTTP sockets and the ordinary provider clock.
	time.Sleep(time.Until(before.Expires.Add(time.Millisecond)))
	start := time.Now()
	cfg, wire := managedReceiptConfig(t, filepath.Join(dir, targetName), before.Witness.NodeID, provider.ReceiptModeRestart)
	finishScaleSample := func() {}
	if before.Scale.GraphRows != 0 {
		configureManagedScaleBudgets(cfg, before.Scale)
		finishScaleSample = startManagedScalePhase("provider-reopen-"+targetName, before.Scale)
	}
	runtime, cleanup, err := provider.NewServingRuntime(cfg.Receipts, cfg.Cache, cfg.Search, cfg.MutationLog, cfg.Replication, cfg.Backup, nil)
	finishScaleSample()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	rows, err := graphstore.NewRows(tarp.StringCodec{}, tarp.BytesCodec{})
	if err != nil {
		t.Fatal(err)
	}
	if err := runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		w, err := runtime.TarpBackupWitness(view.Snapshot, view.Generation)
		if err != nil || w.ReceiptHighWaterMillis < start.UnixMilli() ||
			w.ReceiptHighWaterMillis <= before.Witness.ReceiptHighWaterMillis {
			return fmt.Errorf("Receipt clock was not persisted at startup: %+v, %v", w, err)
		}
		t.Logf("before first observation: graph=%d relay=%d receipts=%d clock=%d→%d", w.Generation, w.LocalSeq, w.ReceiptCount,
			before.Witness.ReceiptHighWaterMillis, w.ReceiptHighWaterMillis)
		w.ReceiptHighWaterMillis = before.Witness.ReceiptHighWaterMillis
		if w != before.Witness {
			return fmt.Errorf("ordinary restart reopened a different cut: %+v, want %+v", w, before.Witness)
		}
		_, found, err := rows.GetVertex(view.Snapshot, view.Generation, "data:managed/expiry")
		if found || err != nil {
			return fmt.Errorf("startup did not physically expire the selected Vertex: found=%t, %v", found, err)
		}
		if before.Scale.GraphRows != 0 {
			return verifyManagedScaleState(t.Context(), rows, view, before.Scale, before.D4)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if retained, _, evicted := runtime.MutationLogStats(); retained != 0 || evicted != before.Witness.LocalSeq {
		t.Fatalf("normalized Relay reopened with retained=%d evicted=%d; want 0/%d", retained, evicted, before.Witness.LocalSeq)
	}
	ctx, stop := context.WithTimeout(t.Context(), 8*time.Second)
	defer stop()
	origin, err := runtime.Replication().PeerStatus(ctx, &pb.PeerStatusRequest{NamespaceFormat: wire.NamespaceFormat})
	if err != nil || len(origin.GetOrigins()) != 1 || !proto.Equal(origin.GetOrigins()[0], before.Origin) {
		t.Fatalf("ordinary restart Origin = %v, %v; want %v", origin, err, before.Origin)
	}
	runtime.Executor().WithSearchLimits(productionSearchLimits(true, cfg.Search.Positions))
	serving := mountReceiptProtocolWireRuntime(t, runtime, wire, provider.NetConfig{}, time.Hour, provider.ReceiptModeRestart)
	got, err := serving.raw.GetVertex(ctx, connect.NewRequest(&pb.GetVertexRequest{Key: "managed/value"}))
	if err != nil || got.Msg.GetVertex().GetString_() != "mango" {
		t.Fatalf("first public read of selected Graph = %v, %v", got, err)
	}
	if before.Scale.SourceRows != 0 {
		edge, err := serving.raw.GetEdge(ctx, connect.NewRequest(&pb.GetEdgeRequest{
			Tail: managedScaleVertexKey(0), Head: managedScaleVertexKey(1),
		}))
		if want := managedScaleSourceFold(before.Scale.SourceRows); err != nil || math.Float32bits(edge.Msg.GetEdge().GetWeight()) != math.Float32bits(want) {
			t.Fatalf("first public Edge fold = %v/%v, want %v", edge, err, want)
		}
	}
	if _, err := serving.raw.GetVertex(ctx, connect.NewRequest(&pb.GetVertexRequest{Key: "managed/expiry"})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("expired Vertex exposed after restart: %v", err)
	}
	for i, status := range receiptProtocolStatuses(t, ctx, serving, before.IDs) {
		payload, err := (proto.MarshalOptions{Deterministic: true}).Marshal(status.GetReceipt())
		if err != nil || status.GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED || !bytes.Equal(payload, before.Original[i]) {
			t.Fatalf("ordinary restart changed Original %d: %v, %v", i, status, err)
		}
	}
	searchCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for stats := runtime.SearchIndexStats(searchCtx); stats.Health != search.IndexHealthy; stats = runtime.SearchIndexStats(searchCtx) {
		select {
		case <-tick.C:
		case <-searchCtx.Done():
			t.Fatalf("Search did not certify the selected corpus: %+v", stats)
		}
	}
	for _, term := range []string{"plum", "tangerine", "mango"} {
		response, err := serving.raw.SearchVertices(searchCtx, connect.NewRequest(&pb.SearchVerticesRequest{
			Query: term, Options: &pb.SearchOptions{MatchMode: pb.MatchMode_MATCH_MODE_ALL},
			Projection: pb.SearchProjection_SEARCH_PROJECTION_FULL_VERTEX,
		}))
		if err != nil {
			t.Fatal(err)
		}
		hits := response.Msg.GetHits()
		if term == "mango" && (len(hits) != 1 || hits[0].GetKey() != "managed/value" || hits[0].GetVertex().GetString_() != term) ||
			term != "mango" && len(hits) != 0 {
			t.Fatalf("Search %q used the wrong corpus: %v", term, hits)
		}
	}
	if before.Scale.VertexD4Rows != 0 {
		verifyManagedScaleD4Serving(t, ctx, serving, before, targetName == "restored")
	}
}

type managedReceiptInstallAttempt struct {
	*backup.ReceiptSnapshotInstaller
	result chan error
}

func (i *managedReceiptInstallAttempt) Install(ctx context.Context, stream replication.SnapshotStream) (replication.SnapshotInstallResult, error) {
	result, err := i.ReceiptSnapshotInstaller.Install(ctx, stream)
	i.result <- err
	return result, err
}

type managedReceiptCancelStream struct {
	replication.SnapshotStream
	cancel context.CancelFunc
}

func (s managedReceiptCancelStream) Receive() bool {
	if !s.SnapshotStream.Receive() {
		return false
	}
	if s.Msg().GetFooter() != nil {
		s.cancel()
	}
	return true
}

func newDurableReceiptSnapshotInstaller(
	t *testing.T,
	config service.ReceiptDatabaseConfig,
	target *connectTestServer,
) *backup.ReceiptSnapshotInstaller {
	t.Helper()
	return newDurableReceiptSnapshotInstallerWithTarget(t, config, target.svc)
}

func newDurableReceiptSnapshotInstallerWithTarget(
	t *testing.T,
	config service.ReceiptDatabaseConfig,
	target backup.ReceiptSnapshotInstallTarget,
) *backup.ReceiptSnapshotInstaller {
	t.Helper()
	return newDurableReceiptSnapshotInstallerWithTargetLimits(t, config, target, backup.ReceiptSnapshotCollectorLimits{
		MaxFrameBytes: 8 << 20, MaxFrames: 162,
		MaxTransportBytes: 16 << 20, MaxCanonicalSpoolBytes: 16 << 20,
		MaxActiveReceipts: 32, MaxRetiredEpochs: 32, MaxRetiredReceipts: 32,
		MaxOrigins: 16, MaxGraphFrames: 96,
	})
}

func newDurableReceiptSnapshotInstallerWithTargetLimits(
	t *testing.T,
	config service.ReceiptDatabaseConfig,
	target backup.ReceiptSnapshotInstallTarget,
	limits backup.ReceiptSnapshotCollectorLimits,
) *backup.ReceiptSnapshotInstaller {
	t.Helper()
	expectedPolicy := config.Receipt
	expectedPolicy.ClockHighWater = time.Time{}
	collector, err := backup.NewReceiptSnapshotCollector(backup.ReceiptSnapshotCollectorConfig{
		TempDir:        filepath.Dir(config.Path),
		Limits:         limits,
		ExpectedPolicy: expectedPolicy,
		ExpectedRetiredConfig: mutationreceipt.RetiredCatalogConfig{
			ActiveEpoch: expectedPolicy.Epoch,
			MaxEntries:  expectedPolicy.MaxEntries,
			MaxBytes:    expectedPolicy.MaxBytes,
		},
		DefaultTTL:     config.DefaultTTL,
		ConfigureGraph: config.ConfigureGraph,
	})
	if err != nil {
		t.Fatal(err)
	}
	installer, err := backup.NewReceiptSnapshotInstaller(collector, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	return installer
}

func startDurableReceiptPump(
	t *testing.T,
	parent context.Context,
	name string,
	config service.ReceiptDatabaseConfig,
	targetRuntime *service.ServingRuntime,
	target *connectTestServer,
	sourceURL string,
) func() {
	t.Helper()
	return startDurableReceiptPumpWithApplier(
		t, parent, name, config, targetRuntime, target,
		replicationTestPeer{url: sourceURL}, target.svc, nil,
	)
}

func startDurableReceiptPumpWithApplier(
	t *testing.T,
	parent context.Context,
	name string,
	config service.ReceiptDatabaseConfig,
	targetRuntime *service.ServingRuntime,
	target *connectTestServer,
	source replicationTestPeer,
	applier replication.MutationApplier,
	metrics replication.Metrics,
) func() {
	t.Helper()
	runCtx, cancel := context.WithCancel(parent)
	done := make(chan error, 1)
	pump := replication.NewPump(replication.Config{
		NodeID: config.NodeID, Peers: []string{source.url},
		BackoffMin: 10 * time.Millisecond, BackoffMax: 50 * time.Millisecond,
		HTTPClient:              h2cClient(),
		SearchConfigFingerprint: target.svc.SearchConfigFingerprint(), Metrics: metrics,
		PeerTransport: source.transport,
	}, applier, newDurableReceiptSnapshotInstaller(t, config, target))
	go func() { done <- pump.Run(runCtx) }()

	var once sync.Once
	return func() {
		once.Do(func() {
			cancel()
			select {
			case err := <-done:
				if err != nil && !errors.Is(err, context.Canceled) {
					t.Errorf("%s stop: %v", name, err)
				}
			case <-time.After(2 * time.Second):
				t.Errorf("%s did not stop", name)
			}
		})
	}
}

func startReceiptProtocolPump(
	t *testing.T,
	parent context.Context,
	name string,
	target receiptProtocolWireServer,
	source receiptProtocolWireServer,
) func() {
	t.Helper()
	return startDurableReceiptPumpWithApplier(
		t, parent, name, target.config, target.runtime, target.server,
		newVerifiedReplicationPeer(t, source.server), target.server.svc, nil,
	)
}

func startReceiptProtocolAntiEntropy(
	t *testing.T,
	parent context.Context,
	name string,
	target receiptProtocolWireServer,
	source receiptProtocolWireServer,
) func() {
	t.Helper()
	runCtx, cancel := context.WithCancel(parent)
	done := make(chan error, 1)
	peer := newVerifiedReplicationPeer(t, source.server)
	antiEntropy := replication.NewAntiEntropy(replication.AntiEntropyConfig{
		NodeID: target.config.NodeID, Peers: []string{peer.url},
		Interval: 20 * time.Millisecond, SubscribeTimeout: 2 * time.Second,
		PeerTransport:           peer.transport,
		SearchConfigFingerprint: target.server.svc.SearchConfigFingerprint(),
	}, target.server.svc, target.server.svc, newDurableReceiptSnapshotInstaller(t, target.config, target.server))
	go func() { done <- antiEntropy.Run(runCtx) }()

	var once sync.Once
	return func() {
		once.Do(func() {
			cancel()
			select {
			case err := <-done:
				if err != nil && !errors.Is(err, context.Canceled) {
					t.Errorf("%s stop: %v", name, err)
				}
			case <-time.After(2 * time.Second):
				t.Errorf("%s did not stop", name)
			}
		})
	}
}

type scriptedReceiptPumpPeer struct {
	graphv1connect.UnimplementedLanternReplicationServiceHandler
	subscribe               func(context.Context, int32, *pb.SubscribeRequest, *connect.ServerStream[pb.SubscribeResponse]) error
	searchConfigFingerprint string
	subscribeCalls          atomic.Int32
}

func (p *scriptedReceiptPumpPeer) PeerStatus(
	context.Context,
	*connect.Request[pb.PeerStatusRequest],
) (*connect.Response[pb.PeerStatusResponse], error) {
	return connect.NewResponse(&pb.PeerStatusResponse{
		RequiredSnapshotFormat:  pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT,
		SearchConfigFingerprint: p.searchConfigFingerprint,
	}), nil
}

func (p *scriptedReceiptPumpPeer) Subscribe(
	ctx context.Context,
	request *connect.Request[pb.SubscribeRequest],
	stream *connect.ServerStream[pb.SubscribeResponse],
) error {
	if !request.Msg.GetAcceptReceiptEnvelopes() {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("receipt envelopes not accepted"))
	}
	call := p.subscribeCalls.Add(1)
	if p.subscribe == nil {
		<-ctx.Done()
		return ctx.Err()
	}
	return p.subscribe(ctx, call, request.Msg, stream)
}

func newScriptedReceiptPumpServer(t *testing.T, peer *scriptedReceiptPumpPeer) string {
	t.Helper()
	path, handler := graphv1connect.NewLanternReplicationServiceHandler(peer)
	mux := http.NewServeMux()
	mux.Handle(path, handler)
	server := httptest.NewUnstartedServer(mux)
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	server.Config.Protocols = protocols
	server.Start()
	t.Cleanup(server.Close)
	return server.URL
}

func sendScriptedReceiptMutation(
	request *pb.SubscribeRequest,
	stream *connect.ServerStream[pb.SubscribeResponse],
	mutation *pb.Mutation,
) error {
	origin := hex.EncodeToString(mutation.GetOrigin())
	if next, ok := request.GetFromSeqPerOrigin()[origin]; ok && mutation.GetSeq() < next {
		return nil
	}
	return stream.Send(&pb.SubscribeResponse{
		Event: &pb.SubscribeResponse_Mutation{
			Mutation: proto.Clone(mutation).(*pb.Mutation),
		},
	})
}

type receiptPumpMetrics struct {
	applied chan struct{}
}

func (*receiptPumpMetrics) OnPumpConnect(string)                                         {}
func (*receiptPumpMetrics) OnPumpDisconnect(string, string)                              {}
func (*receiptPumpMetrics) OnPumpDropSelfEcho(string)                                    {}
func (*receiptPumpMetrics) OnPumpSnapshotReplayed(string, uint64, uint64, time.Duration) {}
func (*receiptPumpMetrics) OnSearchConfig(string, bool)                                  {}
func (m *receiptPumpMetrics) OnPumpApply(string) {
	select {
	case m.applied <- struct{}{}:
	default:
	}
}

func waitForReceiptPumpApplies(
	t *testing.T,
	ctx context.Context,
	name string,
	applied <-chan struct{},
	want int,
	timeout time.Duration,
) {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for got := 0; got < want; got++ {
		select {
		case <-applied:
		case <-ctx.Done():
			t.Fatalf("%s canceled after %d/%d applied frames: %v", name, got, want, ctx.Err())
		case <-timer.C:
			t.Fatalf("%s timed out after %d/%d applied frames", name, got, want)
		}
	}
}

type receiptMutationObservation struct {
	incomingSeq uint64
	before      uint64
	after       uint64
	err         error
	stats       mutationreceipt.Stats
}

type receiptMutationObserver struct {
	target  *service.LanternService
	runtime *service.ServingRuntime
	origin  hlc.NodeID
	seq     uint64
	failed  chan receiptMutationObservation
	applied chan receiptMutationObservation
}

func (o *receiptMutationObserver) ApplyMutation(ctx context.Context, mutation *pb.Mutation) error {
	before := o.target.LocalSeq(o.origin)
	err := o.target.ApplyMutation(ctx, mutation)
	// This fixture has one Pump and no other receipt writers or time-advancing receipt reads.
	// Sample before returning to that Pump, which can then retry the envelope.
	observation := receiptMutationObservation{
		incomingSeq: mutation.GetSeq(), before: before, after: o.target.LocalSeq(o.origin),
		err: err, stats: o.runtime.ReceiptStats(),
	}
	if !bytes.Equal(mutation.GetOrigin(), o.origin[:]) {
		return err
	}
	results := o.applied
	if observation.before < o.seq && observation.after >= o.seq {
		// Record the first effective origin cut transition; later duplicates cannot substitute.
	} else if err != nil {
		results = o.failed
	} else {
		return err
	}
	// Keep the first refusal separately so repeated retries cannot hide the
	// successful application or replace its synchronous Store sample.
	select {
	case results <- observation:
	default:
	}
	return err
}

func receiptOriginCut(status *pb.PeerStatusResponse) map[string]uint64 {
	cut := make(map[string]uint64, len(status.GetOrigins()))
	for _, origin := range status.GetOrigins() {
		cut[hex.EncodeToString(origin.GetOrigin())] = origin.GetLastSeq()
	}
	return cut
}

func receiptCutReached(got, want map[string]uint64) bool {
	for origin, seq := range want {
		if got[origin] < seq {
			return false
		}
	}
	return true
}

func waitForDurableReceiptCut(
	t *testing.T,
	ctx context.Context,
	name string,
	server *connectTestServer,
	runtime *service.ServingRuntime,
	want map[string]uint64,
	timeout time.Duration,
) *pb.PeerStatusResponse {
	t.Helper()
	raw := newReplicationRawClient(t, server.url)
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	var (
		last    *pb.PeerStatusResponse
		lastErr error
	)
	for {
		probeCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		response, err := raw.PeerStatus(probeCtx, connect.NewRequest(&pb.PeerStatusRequest{}))
		cancel()
		lastErr = err
		if err == nil {
			last = response.Msg
			if receiptCutReached(receiptOriginCut(last), want) {
				return last
			}
		}
		select {
		case <-ctx.Done():
			length, capacity, evicted := runtime.MutationLogStats()
			t.Fatalf("%s origin cut canceled: want=%v got=%v rpc=%v log=%d/%d evicted=%d: %v",
				name, want, receiptOriginCut(last), lastErr, length, capacity, evicted, ctx.Err())
		case <-deadline.C:
			length, capacity, evicted := runtime.MutationLogStats()
			t.Fatalf("%s origin cut timeout: want=%v got=%v rpc=%v log=%d/%d evicted=%d",
				name, want, receiptOriginCut(last), lastErr, length, capacity, evicted)
		case <-ticker.C:
		}
	}
}

func waitForReceiptProtocolCut(
	t *testing.T,
	ctx context.Context,
	name string,
	wire receiptProtocolWireServer,
	want map[string]uint64,
	timeout time.Duration,
) *pb.PeerStatusResponse {
	t.Helper()
	return waitForDurableReceiptCut(t, ctx, name, wire.server, wire.runtime, want, timeout)
}

func requireExactReceiptCut(
	t *testing.T,
	name string,
	status *pb.PeerStatusResponse,
	want map[string]uint64,
) {
	t.Helper()
	got := receiptOriginCut(status)
	if status == nil || len(status.GetOrigins()) != len(want) || len(got) != len(want) {
		t.Fatalf("%s origin cut = %v, want exactly %v", name, got, want)
	}
	for origin, seq := range want {
		if got[origin] != seq {
			t.Fatalf("%s origin cut = %v, want exactly %v", name, got, want)
		}
	}
}

func requireDurableReceiptSnapshot(
	t *testing.T,
	ctx context.Context,
	name string,
	server *connectTestServer,
	wantCut map[string]uint64,
	operationID []byte,
) {
	t.Helper()
	stream, err := newReplicationRawClient(t, server.url).Snapshot(
		ctx,
		connect.NewRequest(&pb.SnapshotRequest{
			RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT,
		}),
	)
	if err != nil {
		t.Fatalf("%s Snapshot: %v", name, err)
	}
	defer func() { _ = stream.Close() }()
	var (
		header       *pb.SnapshotHeader
		footer       *pb.SnapshotFooter
		headers      int
		footers      int
		receipts     int
		matchingRows int
	)
	for stream.Receive() {
		frame := stream.Msg()
		if candidate := frame.GetHeader(); candidate != nil {
			headers++
			header = candidate
		}
		if receipt := frame.GetReceipt(); receipt != nil {
			receipts++
			if bytes.Equal(receipt.GetOperationId(), operationID) &&
				receipt.GetKind() == pb.SnapshotReceiptKind_SNAPSHOT_RECEIPT_KIND_DELETE_EDGE &&
				receipt.GetItemIndex() == 0 && receipt.GetItemCount() == 1 &&
				len(receipt.GetOriginalResult()) == 1 && receipt.GetOriginalResult()[0] == 0 {
				matchingRows++
			}
		}
		if candidate := frame.GetFooter(); candidate != nil {
			footers++
			footer = candidate
		}
	}
	if err := stream.Err(); err != nil {
		t.Fatalf("%s Snapshot stream: %v", name, err)
	}
	if headers != 1 || footers != 1 || header == nil || footer == nil ||
		header.GetFormat() != pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT {
		t.Fatalf("%s Snapshot framing = headers %d footers %d header %+v footer %+v",
			name, headers, footers, header, footer)
	}
	requireExactReceiptCut(t, name+" Snapshot", &pb.PeerStatusResponse{
		Origins: header.GetReceiptMetadata().GetOriginCutoffs(),
	}, wantCut)
	if got := header.GetCutoffSeqPerOrigin(); len(got) != len(wantCut) {
		t.Fatalf("%s Snapshot cutoff = %v, want exactly %v", name, got, wantCut)
	} else {
		for origin, seq := range wantCut {
			if got[origin] != seq {
				t.Fatalf("%s Snapshot cutoff = %v, want exactly %v", name, got, wantCut)
			}
		}
	}
	if receipts != 1 || matchingRows != 1 || footer.GetActiveReceiptCount() != 1 ||
		footer.GetRetiredEpochCount() != 0 || footer.GetRetiredReceiptCount() != 0 ||
		footer.GetOriginCount() != uint64(len(wantCut)) {
		t.Fatalf("%s Snapshot receipt rows = total %d matching %d footer %+v",
			name, receipts, matchingRows, footer)
	}
}

func requireReceiptAcceptanceGraph(
	t *testing.T,
	ctx context.Context,
	name string,
	sdk *client.Lantern,
) {
	t.Helper()
	edge, err := sdk.GetEdge(ctx, "receipt-acceptance/tail", "receipt-acceptance/head")
	if err != nil || edge.GetWeight() != 7 {
		t.Fatalf("%s mixed edge = (%+v, %v), want weight 7", name, edge, err)
	}
	vertex, err := sdk.GetVertex(ctx, "receipt-acceptance/after-partition")
	if err != nil {
		t.Fatalf("%s partition tail vertex: %v", name, err)
	}
	value, err := client.StringValue(vertex)
	if err != nil || value != "rejoined" {
		t.Fatalf("%s partition tail value = %q, %v", name, value, err)
	}
}

// Seed both edges through the receiver's normal graph and relay publication.
// Their Put must precede the scripted Deletes, including an old receipt about
// to leave its retention window.
func seedReceiptPumpEdges(t *testing.T, ctx context.Context, target *connectTestServer, firstDelete time.Time, tail string, heads ...string) string {
	t.Helper()
	origin := hlc.NodeID{0x73}
	edges := make([]*pb.Edge, 0, len(heads))
	expiration := timestamppb.New(time.Now().Add(time.Hour))
	for _, head := range heads {
		edges = append(edges, &pb.Edge{Tail: tail, Head: head, Weight: 1, Expiration: expiration})
	}
	err := target.svc.ApplyMutation(ctx, &pb.Mutation{
		Origin: origin[:], Seq: 1,
		Hlc: &pb.HLCTimestamp{WallNs: firstDelete.Add(-time.Second).UnixNano(), NodeId: origin[:]},
		Op:  &pb.MutationOp{Op: &pb.MutationOp_PutEdges{PutEdges: &pb.PutEdgesRequest{Edges: edges}}},
	})
	if err != nil {
		t.Fatalf("seed receipt Pump edges: %v", err)
	}
	return hex.EncodeToString(origin[:])
}

func TestDurableReceiptWALRuntime_RealConnectWireOutOfOrderDuplicatePump(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	config := durableReceiptWireConfig(filepath.Join(t.TempDir(), "target.wal"), hlc.NodeID{0x64})
	runtime, err := service.OpenReceiptDatabase(t.Context(), config, true)
	if err != nil {
		t.Fatal(err)
	}
	target, sdk := mountDurableReceiptWireRuntime(t, runtime)
	defer closeDurableReceiptWireRuntime(t, target, sdk, runtime)

	origin := hlc.NodeID{0x74}
	const tail = "receipt-order/tail"
	acceptedAt := time.Now().Add(-time.Second)
	seed := seedReceiptPumpEdges(t, ctx, target, acceptedAt, tail, "first", "second")
	first, _ := durableFollowerReceiptMutationAt(
		t, config.Receipt, origin, 1, tail, "first", acceptedAt,
	)
	second, _ := durableFollowerReceiptMutationAt(
		t, config.Receipt, origin, 2, tail, "second", acceptedAt.Add(time.Millisecond),
	)

	futureSent := make(chan struct{})
	releaseContiguous := make(chan struct{})
	peer := &scriptedReceiptPumpPeer{
		searchConfigFingerprint: target.svc.SearchConfigFingerprint(),
	}
	peer.subscribe = func(
		streamCtx context.Context,
		call int32,
		request *pb.SubscribeRequest,
		stream *connect.ServerStream[pb.SubscribeResponse],
	) error {
		if call != 1 {
			<-streamCtx.Done()
			return streamCtx.Err()
		}
		if err := sendScriptedReceiptMutation(request, stream, second); err != nil {
			return err
		}
		close(futureSent)
		select {
		case <-releaseContiguous:
		case <-streamCtx.Done():
			return streamCtx.Err()
		}
		for _, mutation := range []*pb.Mutation{first, second, first} {
			if err := sendScriptedReceiptMutation(request, stream, mutation); err != nil {
				return err
			}
		}
		<-streamCtx.Done()
		return streamCtx.Err()
	}

	metrics := &receiptPumpMetrics{applied: make(chan struct{}, 8)}
	stop := startDurableReceiptPumpWithApplier(
		t,
		ctx,
		"scripted out-of-order receipt Pump",
		config,
		runtime,
		target,
		replicationTestPeer{url: newScriptedReceiptPumpServer(t, peer)},
		target.svc,
		metrics,
	)
	defer stop()

	select {
	case <-futureSent:
	case <-ctx.Done():
		t.Fatalf("scripted seq2 was not sent: %v", ctx.Err())
	}
	waitForReceiptPumpApplies(t, ctx, "future receipt", metrics.applied, 1, 2*time.Second)
	pendingStatus, err := newReplicationRawClient(t, target.url).PeerStatus(
		ctx, connect.NewRequest(&pb.PeerStatusRequest{}),
	)
	if err != nil {
		t.Fatalf("out-of-order PeerStatus: %v", err)
	}
	requireExactReceiptCut(t, "out-of-order seq2", pendingStatus.Msg, map[string]uint64{seed: 1})
	if length, capacity, evicted := runtime.MutationLogStats(); length != 1 || capacity != 16 || evicted != 0 {
		t.Fatalf("out-of-order seq2 relay log = %d/%d/%d, want 1/16/0", length, capacity, evicted)
	}
	for _, head := range []string{"first", "second"} {
		if _, _, live := runtime.GraphCache().GetEdgeDetail(tail, head); !live {
			t.Fatalf("out-of-order seq2 changed %s→%s before seq1", tail, head)
		}
	}

	close(releaseContiguous)
	waitForReceiptPumpApplies(t, ctx, "contiguous receipts and duplicates", metrics.applied, 3, 2*time.Second)
	originKey := hex.EncodeToString(origin[:])
	status := waitForDurableReceiptCut(t, ctx, "out-of-order receipt drain", target, runtime, map[string]uint64{seed: 1, originKey: 2}, 2*time.Second)
	requireExactReceiptCut(t, "out-of-order receipt drain", status, map[string]uint64{seed: 1, originKey: 2})
	if length, capacity, evicted := runtime.MutationLogStats(); length != 3 || capacity != 16 || evicted != 0 {
		t.Fatalf("contiguous receipt relay log = %d/%d/%d, want exactly 3/16/0", length, capacity, evicted)
	}
	for _, head := range []string{"first", "second"} {
		if _, _, live := runtime.GraphCache().GetEdgeDetail(tail, head); live {
			t.Fatalf("contiguous receipt drain left %s→%s live", tail, head)
		}
	}
	if calls := peer.subscribeCalls.Load(); calls != 1 {
		t.Fatalf("out-of-order receipt Subscribe calls = %d, want 1", calls)
	}
}

func TestDurableReceiptWALRuntime_RealConnectWireCapacityStallRecoveryPump(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	config := durableReceiptWireConfig(filepath.Join(t.TempDir(), "target.wal"), hlc.NodeID{0x65})
	config.Receipt.MaxEntries = 1
	runtime, err := service.OpenReceiptDatabase(t.Context(), config, true)
	if err != nil {
		t.Fatal(err)
	}
	target, sdk := mountDurableReceiptWireRuntime(t, runtime)
	defer closeDurableReceiptWireRuntime(t, target, sdk, runtime)

	origin := hlc.NodeID{0x75}
	const tail = "receipt-capacity/tail"
	firstAcceptedAt := time.Now().Add(2 * time.Second).Add(-config.Receipt.Retention).Add(time.Second)
	seed := seedReceiptPumpEdges(t, ctx, target, firstAcceptedAt, tail, "seed", "pending")
	first, _ := durableFollowerReceiptMutationAt(
		t, config.Receipt, origin, 1, tail, "seed", firstAcceptedAt,
	)
	firstDeadlineMS := int64(first.GetOp().GetReplicatedReceiptEdgeDelete().GetItems()[0].GetReceipt().GetDeadlineUnixMs())
	second, secondOperationID := durableFollowerReceiptMutationAt(
		t, config.Receipt, origin, 2, tail, "pending", time.Now(),
	)

	firstSent := make(chan struct{})
	releaseSecond := make(chan struct{})
	peer := &scriptedReceiptPumpPeer{
		searchConfigFingerprint: target.svc.SearchConfigFingerprint(),
	}
	peer.subscribe = func(
		streamCtx context.Context,
		call int32,
		request *pb.SubscribeRequest,
		stream *connect.ServerStream[pb.SubscribeResponse],
	) error {
		if err := sendScriptedReceiptMutation(request, stream, first); err != nil {
			return err
		}
		if call == 1 {
			close(firstSent)
			select {
			case <-releaseSecond:
			case <-streamCtx.Done():
				return streamCtx.Err()
			}
		}
		if err := sendScriptedReceiptMutation(request, stream, second); err != nil {
			return err
		}
		<-streamCtx.Done()
		return streamCtx.Err()
	}

	observer := &receiptMutationObserver{
		target: target.svc, runtime: runtime, origin: origin, seq: 2,
		failed:  make(chan receiptMutationObservation, 1),
		applied: make(chan receiptMutationObservation, 1),
	}
	stop := startDurableReceiptPumpWithApplier(
		t,
		ctx,
		"scripted receipt-capacity Pump",
		config,
		runtime,
		target,
		replicationTestPeer{url: newScriptedReceiptPumpServer(t, peer)},
		observer,
		nil,
	)
	defer stop()

	select {
	case <-firstSent:
	case <-ctx.Done():
		t.Fatalf("capacity seed receipt was not sent: %v", ctx.Err())
	}
	originKey := hex.EncodeToString(origin[:])
	status := waitForDurableReceiptCut(t, ctx, "capacity seed receipt", target, runtime, map[string]uint64{seed: 1, originKey: 1}, 2*time.Second)
	requireExactReceiptCut(t, "capacity seed receipt", status, map[string]uint64{seed: 1, originKey: 1})
	if length, capacity, evicted := runtime.MutationLogStats(); length != 2 || capacity != 16 || evicted != 0 {
		t.Fatalf("capacity seed relay log = %d/%d/%d, want 2/16/0", length, capacity, evicted)
	}
	if _, _, live := runtime.GraphCache().GetEdgeDetail(tail, "seed"); live {
		t.Fatal("capacity seed receipt did not delete its edge")
	}
	if _, _, live := runtime.GraphCache().GetEdgeDetail(tail, "pending"); !live {
		t.Fatal("capacity pending edge changed before seq2 delivery")
	}

	close(releaseSecond)
	stallTimer := time.NewTimer(time.Second)
	defer stallTimer.Stop()
	var stalled receiptMutationObservation
	select {
	case stalled = <-observer.failed:
	case <-ctx.Done():
		t.Fatalf("capacity stall observation canceled: %v", ctx.Err())
	case <-stallTimer.C:
		t.Fatal("capacity seq2 did not report ResourceExhausted within 1s")
	}
	if connect.CodeOf(stalled.err) != connect.CodeResourceExhausted || stalled.incomingSeq != 2 || stalled.before != 1 || stalled.after != 1 {
		t.Fatalf("capacity refusal = %+v, want ResourceExhausted at unchanged origin cut 1", stalled)
	}
	if stalled.stats.HighWaterMillis >= firstDeadlineMS || stalled.stats.Entries != 1 || stalled.stats.OldestDeadlineMillis != firstDeadlineMS {
		t.Fatalf("capacity stall Store = %+v, want one seed receipt before deadline %d", stalled.stats, firstDeadlineMS)
	}
	stalledStatus, err := newReplicationRawClient(t, target.url).PeerStatus(
		ctx, connect.NewRequest(&pb.PeerStatusRequest{}),
	)
	if err != nil {
		t.Fatalf("capacity-stalled PeerStatus: %v", err)
	}
	requireExactReceiptCut(t, "capacity-stalled receipt", stalledStatus.Msg, map[string]uint64{seed: 1, originKey: 1})
	if length, capacity, evicted := runtime.MutationLogStats(); length != 2 || capacity != 16 || evicted != 0 {
		t.Fatalf("capacity stall relay log = %d/%d/%d, want unchanged 2/16/0", length, capacity, evicted)
	}
	if _, _, live := runtime.GraphCache().GetEdgeDetail(tail, "pending"); !live {
		t.Fatal("capacity stall published pending seq2 graph effect")
	}

	recoveryCtx, cancelRecovery := context.WithTimeout(ctx, 5*time.Second)
	defer cancelRecovery()
	status = waitForDurableReceiptCut(t, recoveryCtx, "capacity recovery", target, runtime, map[string]uint64{seed: 1, originKey: 2}, 5*time.Second)
	var recovered receiptMutationObservation
	select {
	case recovered = <-observer.applied:
	case <-recoveryCtx.Done():
		t.Fatalf("capacity recovery application observation canceled: %v", recoveryCtx.Err())
	}
	if recovered.err != nil || recovered.incomingSeq != 2 || recovered.before != 1 || recovered.after != 2 || recovered.stats.HighWaterMillis < firstDeadlineMS || recovered.stats.Entries != 1 {
		t.Fatalf("capacity recovery = %+v, want cut 1->2 with one recovered receipt at/after seed deadline %d", recovered, firstDeadlineMS)
	}
	requireExactReceiptCut(t, "capacity recovery", status, map[string]uint64{seed: 1, originKey: 2})
	if length, capacity, evicted := runtime.MutationLogStats(); length != 3 || capacity != 16 || evicted != 0 {
		t.Fatalf("capacity recovery relay log = %d/%d/%d, want exactly 3/16/0", length, capacity, evicted)
	}
	if _, _, live := runtime.GraphCache().GetEdgeDetail(tail, "pending"); live {
		t.Fatal("capacity recovery did not publish pending seq2 graph effect")
	}
	if calls := peer.subscribeCalls.Load(); calls < 2 {
		t.Fatalf("capacity recovery Subscribe calls = %d, want reconnect retry", calls)
	}
	requireDurableReceiptSnapshot(
		t, ctx, "capacity recovery", target,
		map[string]uint64{seed: 1, originKey: 2}, secondOperationID,
	)
}

// TestDurableReceiptWALRuntime_ThreeReplicaAcceptance supplies the remaining
// cross-layer evidence for #1393. Public receipt writes stay disabled, so one
// private follower envelope is injected at A; A→B tailing, A→C RECEIPT
// handoff, and B→C partition recovery all traverse real Connect/h2c.
func TestDurableReceiptWALRuntime_ThreeReplicaAcceptance(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping three-replica durable receipt acceptance")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	aConfig := durableReceiptWireConfig(filepath.Join(t.TempDir(), "a.wal"), hlc.NodeID{0x61})
	aConfig.Log.Capacity = 3
	aRuntime, err := service.OpenReceiptDatabase(t.Context(), aConfig, true)
	if err != nil {
		t.Fatal(err)
	}
	a, aSDK := mountDurableReceiptWireRuntime(t, aRuntime)
	defer closeDurableReceiptWireRuntime(t, a, aSDK, aRuntime)

	bConfig := durableReceiptWireConfig(filepath.Join(t.TempDir(), "b.wal"), hlc.NodeID{0x62})
	bRuntime, err := service.OpenReceiptDatabase(t.Context(), bConfig, true)
	if err != nil {
		t.Fatal(err)
	}
	b, bSDK := mountDurableReceiptWireRuntime(t, bRuntime)
	defer closeDurableReceiptWireRuntime(t, b, bSDK, bRuntime)
	stopAB := startDurableReceiptPump(t, ctx, "A→B receipt tail", bConfig, bRuntime, b, a.url)
	defer stopAB()

	aOrigin := hex.EncodeToString(aConfig.NodeID[:])
	receiptOriginID := hlc.NodeID{0x71}
	receiptOrigin := hex.EncodeToString(receiptOriginID[:])
	if weight, err := aSDK.AddEdge(
		ctx, "receipt-acceptance/tail", "receipt-acceptance/head", 2, time.Hour,
	); err != nil || weight != 2 {
		t.Fatalf("A AddEdge = (%v, %v)", weight, err)
	}
	waitForDurableReceiptCut(t, ctx, "B after Add", b, bRuntime, map[string]uint64{aOrigin: 1}, 5*time.Second)

	if existed, err := aSDK.DeleteEdge(ctx, "receipt-acceptance/tail", "receipt-acceptance/head"); err != nil || !existed {
		t.Fatalf("A DeleteEdge = (%v, %v), want true, nil", existed, err)
	}
	waitForDurableReceiptCut(t, ctx, "B after Delete", b, bRuntime, map[string]uint64{aOrigin: 2}, 5*time.Second)
	if _, err := bSDK.GetEdge(ctx, "receipt-acceptance/tail", "receipt-acceptance/head"); !errors.Is(err, client.ErrNotFound) {
		t.Fatalf("B edge after ordinary Delete = %v, want ErrNotFound", err)
	}

	receiptMutation, operationID := durableFollowerReceiptMutationAt(
		t,
		aConfig.Receipt,
		receiptOriginID,
		1,
		"receipt-acceptance/tail",
		"receipt-acceptance/head",
		time.Now().Add(-5*time.Minute),
	)
	if err := a.svc.ApplyMutation(ctx, receiptMutation); err != nil {
		t.Fatalf("inject private receipt mutation at A: %v", err)
	}
	waitForDurableReceiptCut(t, ctx, "B after receipt tail", b, bRuntime, map[string]uint64{
		aOrigin: 2, receiptOrigin: 1,
	}, 5*time.Second)
	if _, err := bSDK.GetEdge(ctx, "receipt-acceptance/tail", "receipt-acceptance/head"); !errors.Is(err, client.ErrNotFound) {
		t.Fatalf("B edge after causally older receipt Delete = %v, want ErrNotFound", err)
	}
	if length, capacity, evicted := bRuntime.MutationLogStats(); length != 3 || capacity != 16 || evicted != 0 {
		t.Fatalf("B initial receipt tail log = len %d cap %d evicted %d, want 3/16/0",
			length, capacity, evicted)
	}

	identityCtx, identityCancel := context.WithCancel(ctx)
	identity, err := newReplicationRawClient(t, b.url).Subscribe(
		identityCtx,
		connect.NewRequest(&pb.SubscribeRequest{
			FromSeqPerOrigin: map[string]uint64{
				aOrigin:       3,
				receiptOrigin: 1,
			},
			Projection: pb.SubscribeProjection_SUBSCRIBE_PROJECTION_IDENTITY_ONLY,
		}),
	)
	if err != nil {
		identityCancel()
		t.Fatal(err)
	}
	if !identity.Receive() {
		identityCancel()
		_ = identity.Close()
		t.Fatalf("B receipt-only identity frame: %v", identity.Err())
	}
	marker := identity.Msg().GetIdentityChunk()
	if marker == nil || marker.GetSeq() != 1 ||
		!bytes.Equal(marker.GetOrigin(), receiptOriginID[:]) ||
		marker.GetOperation() != pb.IdentityOperation_IDENTITY_OPERATION_RECEIPT_ONLY ||
		!marker.GetIsLast() || len(marker.GetVertexKeys())+len(marker.GetEdgeKeys()) != 0 {
		identityCancel()
		_ = identity.Close()
		t.Fatalf("B receipt-only relay marker = %+v", identity.Msg())
	}
	identityCancel()
	if err := identity.Close(); err != nil {
		t.Fatalf("close B identity stream: %v", err)
	}

	if outcome, err := aSDK.PutEdge(
		ctx, "receipt-acceptance/tail", "receipt-acceptance/head", 7, time.Hour,
	); err != nil || outcome != client.PutOutcomeAppliedAndLive {
		t.Fatalf("A PutEdge = (%v, %v)", outcome, err)
	}
	waitForDurableReceiptCut(t, ctx, "B after Put", b, bRuntime, map[string]uint64{
		aOrigin: 3, receiptOrigin: 1,
	}, 5*time.Second)
	edge, err := bSDK.GetEdge(ctx, "receipt-acceptance/tail", "receipt-acceptance/head")
	if err != nil || edge.GetWeight() != 7 {
		t.Fatalf("B mixed edge after Put = (%+v, %v), want weight 7", edge, err)
	}
	requireDurableReceiptSnapshot(t, ctx, "B tail replica", b, map[string]uint64{
		aOrigin: 3, receiptOrigin: 1,
	}, operationID)
	if length, capacity, evicted := aRuntime.MutationLogStats(); length != 3 || capacity != 3 || evicted != 1 {
		t.Fatalf("A pre-handoff log = len %d cap %d evicted %d, want 3/3/1",
			length, capacity, evicted)
	}

	cConfig := aConfig
	cConfig.Path = filepath.Join(t.TempDir(), "c.wal")
	cConfig.NodeID = hlc.NodeID{0x63}
	cConfig.Log.Capacity = 16
	cRuntime, err := service.OpenReceiptDatabase(t.Context(), cConfig, true)
	if err != nil {
		t.Fatal(err)
	}
	c, cSDK := mountDurableReceiptWireRuntime(t, cRuntime)
	cClosed := false
	defer func() {
		if !cClosed {
			closeDurableReceiptWireRuntime(t, c, cSDK, cRuntime)
		}
	}()
	stopCA := startDurableReceiptPump(t, ctx, "A→C receipt Snapshot", cConfig, cRuntime, c, a.url)
	defer stopCA()
	cStatus := waitForDurableReceiptCut(t, ctx, "C after Snapshot", c, cRuntime, map[string]uint64{
		aOrigin: 3, receiptOrigin: 1,
	}, 5*time.Second)
	requireExactReceiptCut(t, "C after Snapshot", cStatus, map[string]uint64{
		aOrigin: 3, receiptOrigin: 1,
	})
	snapshotLength, snapshotCapacity, snapshotEvicted := cRuntime.MutationLogStats()
	if snapshotLength != 0 || snapshotCapacity != 16 || snapshotEvicted != 1 {
		t.Fatalf("C installed Snapshot log = len %d cap %d evicted %d, want 0/16/1",
			snapshotLength, snapshotCapacity, snapshotEvicted)
	}
	if sourceLength, sourceCapacity, sourceEvicted := aRuntime.MutationLogStats(); sourceLength != 3 ||
		sourceCapacity != 3 || sourceEvicted != snapshotEvicted {
		t.Fatalf("A/C Snapshot boundary = source %d/%d/%d target %d/%d/%d",
			sourceLength, sourceCapacity, sourceEvicted,
			snapshotLength, snapshotCapacity, snapshotEvicted,
		)
	}
	requireDurableReceiptSnapshot(t, ctx, "C installed replica", c, map[string]uint64{
		aOrigin: 3, receiptOrigin: 1,
	}, operationID)
	edge, err = cSDK.GetEdge(ctx, "receipt-acceptance/tail", "receipt-acceptance/head")
	if err != nil || edge.GetWeight() != 7 {
		t.Fatalf("C mixed edge after Snapshot = (%+v, %v), want weight 7", edge, err)
	}
	stopCA()

	if outcome, err := aSDK.PutVertex(
		ctx, "receipt-acceptance/after-partition", "rejoined", time.Hour,
	); err != nil || outcome != client.PutOutcomeAppliedAndLive {
		t.Fatalf("A partition-tail PutVertex = (%v, %v)", outcome, err)
	}
	waitForDurableReceiptCut(t, ctx, "B while C partitioned", b, bRuntime, map[string]uint64{
		aOrigin: 4, receiptOrigin: 1,
	}, 5*time.Second)
	if _, err := cSDK.GetVertex(ctx, "receipt-acceptance/after-partition"); !errors.Is(err, client.ErrNotFound) {
		t.Fatalf("C observed partitioned write before rejoin: %v", err)
	}

	stopCB := startDurableReceiptPump(t, ctx, "B→C receipt rejoin", cConfig, cRuntime, c, b.url)
	defer stopCB()
	cStatus = waitForDurableReceiptCut(t, ctx, "C after rejoin", c, cRuntime, map[string]uint64{
		aOrigin: 4, receiptOrigin: 1,
	}, 5*time.Second)
	requireExactReceiptCut(t, "C after rejoin", cStatus, map[string]uint64{
		aOrigin: 4, receiptOrigin: 1,
	})
	requireReceiptAcceptanceGraph(t, ctx, "C after rejoin", cSDK)
	if length, capacity, evicted := cRuntime.MutationLogStats(); length != snapshotLength+1 ||
		capacity != snapshotCapacity || evicted != snapshotEvicted {
		t.Fatalf("C duplicate replay log = len %d cap %d evicted %d, want %d/%d/%d",
			length, capacity, evicted, snapshotLength+1, snapshotCapacity, snapshotEvicted)
	}
	stopCB()

	generation := storageWitness(t, cRuntime).ReceiptGeneration
	beforeRestartLength, beforeRestartCapacity, beforeRestartEvicted := cRuntime.MutationLogStats()
	closeDurableReceiptWireRuntime(t, c, cSDK, cRuntime)
	cClosed = true

	cConfig.Now = time.Now()
	cConfig.Receipt.ClockHighWater = cConfig.Now
	restartedRuntime, err := service.OpenReceiptDatabase(t.Context(), cConfig, false)
	if err != nil {
		t.Fatal(err)
	}
	restarted, restartedSDK := mountDurableReceiptWireRuntime(t, restartedRuntime)
	defer closeDurableReceiptWireRuntime(t, restarted, restartedSDK, restartedRuntime)
	restartedGeneration := storageWitness(t, restartedRuntime).ReceiptGeneration
	if restartedGeneration != generation {
		t.Fatal("C durable receipt restart changed generation bytes")
	}
	if length, capacity, evicted := restartedRuntime.MutationLogStats(); length != beforeRestartLength ||
		capacity != beforeRestartCapacity || evicted != beforeRestartEvicted {
		t.Fatalf("C restarted log = len %d cap %d evicted %d, want %d/%d/%d",
			length, capacity, evicted, beforeRestartLength, beforeRestartCapacity, beforeRestartEvicted)
	}

	wantFinalCut := map[string]uint64{aOrigin: 4, receiptOrigin: 1}
	replicas := []struct {
		name    string
		server  *connectTestServer
		sdk     *client.Lantern
		runtime *service.ServingRuntime
	}{
		{name: "A", server: a, sdk: aSDK, runtime: aRuntime},
		{name: "B", server: b, sdk: bSDK, runtime: bRuntime},
		{name: "C restarted", server: restarted, sdk: restartedSDK, runtime: restartedRuntime},
	}
	for _, replica := range replicas {
		status := waitForDurableReceiptCut(t, ctx, replica.name+" final", replica.server, replica.runtime, wantFinalCut, 5*time.Second)
		requireExactReceiptCut(t, replica.name+" final", status, wantFinalCut)
		requireReceiptAcceptanceGraph(t, ctx, replica.name, replica.sdk)
		requireDurableReceiptSnapshot(t, ctx, replica.name, replica.server, wantFinalCut, operationID)

		raw := graphv1connect.NewLanternServiceClient(h2cClient(), replica.server.url)
		capability, err := raw.GetReceiptCapability(
			ctx,
			connect.NewRequest(&pb.GetReceiptCapabilityRequest{}),
		)
		if err != nil || capability.Msg.GetEnabled() {
			t.Fatalf("%s public receipt capability = (%v, %v)", replica.name, capability, err)
		}
		if _, err := raw.GetReceiptStatus(
			ctx,
			connect.NewRequest(&pb.GetReceiptStatusRequest{OperationId: operationID}),
		); connect.CodeOf(err) != connect.CodeFailedPrecondition {
			t.Fatalf("%s public receipt status = %v, want FailedPrecondition", replica.name, err)
		}
	}
	if length, capacity, evicted := aRuntime.MutationLogStats(); length != 3 || capacity != 3 || evicted != 2 {
		t.Fatalf("A final log = len %d cap %d evicted %d, want 3/3/2", length, capacity, evicted)
	}
	if length, capacity, evicted := bRuntime.MutationLogStats(); length != 5 || capacity != 16 || evicted != 0 {
		t.Fatalf("B final relay log = len %d cap %d evicted %d, want 5/16/0", length, capacity, evicted)
	}
}

func TestDurableReceiptWALRuntime_RealConnectWireGapRecovery(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping durable receipt gap recovery in short mode")
	}
	for _, recovery := range []string{"pump", "anti-entropy"} {
		t.Run(recovery, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()

			sourceConfig := durableReceiptWireConfig(
				filepath.Join(t.TempDir(), "source.wal"),
				hlc.NodeID{0x51},
			)
			sourceConfig.Log.Capacity = 2
			sourceRuntime, err := service.OpenReceiptDatabase(t.Context(), sourceConfig, true)
			if err != nil {
				t.Fatal(err)
			}
			source, sourceSDK := mountDurableReceiptWireRuntime(t, sourceRuntime)
			defer closeDurableReceiptWireRuntime(t, source, sourceSDK, sourceRuntime)

			const tail, head = "durable-gap-tail", "durable-gap-head"
			if outcome, err := sourceSDK.PutEdge(ctx, tail, head, 1, time.Hour); err != nil ||
				outcome != client.PutOutcomeAppliedAndLive {
				t.Fatalf("seed source edge = (%v, %v)", outcome, err)
			}
			receiptOrigin := hlc.NodeID{0x73}
			mutation, operationID := durableFollowerReceiptMutation(
				t, sourceConfig.Receipt, receiptOrigin, 1, tail, head,
			)
			if err := source.svc.ApplyMutation(ctx, mutation); err != nil {
				t.Fatalf("seed source receipt mutation: %v", err)
			}
			for i := range 8 {
				key := fmt.Sprintf("durable-gap-%02d", i)
				if _, err := sourceSDK.PutVertex(ctx, key, key, time.Hour); err != nil {
					t.Fatalf("seed source vertex %q: %v", key, err)
				}
			}
			if _, _, evicted := sourceRuntime.MutationLogStats(); evicted == 0 {
				t.Fatal("source mutation log did not create a recovery gap")
			}

			targetConfig := sourceConfig
			targetConfig.Path = filepath.Join(t.TempDir(), "target.wal")
			targetConfig.NodeID = hlc.NodeID{0x52}
			targetRuntime, err := service.OpenReceiptDatabase(t.Context(), targetConfig, true)
			if err != nil {
				t.Fatal(err)
			}
			target, targetSDK := mountDurableReceiptWireRuntime(t, targetRuntime)
			defer closeDurableReceiptWireRuntime(t, target, targetSDK, targetRuntime)

			installer := newDurableReceiptSnapshotInstaller(t, targetConfig, target)

			runCtx, stop := context.WithCancel(ctx)
			done := make(chan error, 1)
			switch recovery {
			case "pump":
				pump := replication.NewPump(replication.Config{
					NodeID: targetConfig.NodeID, Peers: []string{source.url},
					BackoffMin: 10 * time.Millisecond, BackoffMax: 50 * time.Millisecond,
					HTTPClient:              h2cClient(),
					SearchConfigFingerprint: target.svc.SearchConfigFingerprint(),
				}, target.svc, installer)
				go func() { done <- pump.Run(runCtx) }()
			case "anti-entropy":
				antiEntropy := replication.NewAntiEntropy(replication.AntiEntropyConfig{
					NodeID: targetConfig.NodeID, Peers: []string{source.url},
					Interval: 20 * time.Millisecond, SubscribeTimeout: 2 * time.Second,
					HTTPClient:              h2cClient(),
					SearchConfigFingerprint: target.svc.SearchConfigFingerprint(),
				}, target.svc, target.svc, installer)
				go func() { done <- antiEntropy.Run(runCtx) }()
			default:
				t.Fatalf("unknown recovery path %q", recovery)
			}
			defer func() {
				stop()
				select {
				case err := <-done:
					if err != nil && !errors.Is(err, context.Canceled) {
						t.Errorf("%s stop: %v", recovery, err)
					}
				case <-time.After(2 * time.Second):
					t.Errorf("%s did not stop", recovery)
				}
			}()

			if !waitForVertex(t, targetRuntime.GraphCache(), "durable-gap-07", 5*time.Second) {
				t.Fatal("durable receipt Snapshot did not publish graph state")
			}
			if _, _, ok := targetRuntime.GraphCache().GetEdgeDetail(tail, head); ok {
				t.Fatal("durable receipt Snapshot did not publish the receipt tombstone")
			}
			if _, err := sourceSDK.PutVertex(ctx, "durable-gap-tail-resume", "tail", time.Hour); err != nil {
				t.Fatalf("source tail write: %v", err)
			}
			if !waitForVertex(t, targetRuntime.GraphCache(), "durable-gap-tail-resume", 5*time.Second) {
				t.Fatal("durable recovery did not resume the same responder tail")
			}

			stream, err := newReplicationRawClient(t, target.url).Snapshot(
				ctx,
				connect.NewRequest(&pb.SnapshotRequest{
					RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT,
				}),
			)
			if err != nil {
				t.Fatal(err)
			}
			var header *pb.SnapshotHeader
			var foundReceipt bool
			for stream.Receive() {
				frame := stream.Msg()
				if candidate := frame.GetHeader(); candidate != nil {
					header = candidate
				}
				if receipt := frame.GetReceipt(); receipt != nil &&
					bytes.Equal(receipt.GetOperationId(), operationID) {
					foundReceipt = true
				}
			}
			if err := stream.Err(); err != nil {
				t.Fatal(err)
			}
			if err := stream.Close(); err != nil {
				t.Fatal(err)
			}
			if header == nil || header.GetFormat() != pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT ||
				header.GetCutoffSeqPerOrigin()[hex.EncodeToString(receiptOrigin[:])] != 1 ||
				header.GetCutoffSeqPerOrigin()[hex.EncodeToString(sourceConfig.NodeID[:])] < 9 ||
				!foundReceipt {
				t.Fatalf(
					"installed whole-state cut = header %+v, receipt %t",
					header,
					foundReceipt,
				)
			}
			capability, err := graphv1connect.NewLanternServiceClient(
				h2cClient(),
				target.url,
			).GetReceiptCapability(
				ctx,
				connect.NewRequest(&pb.GetReceiptCapabilityRequest{}),
			)
			if err != nil || capability.Msg.GetEnabled() {
				t.Fatalf("public receipt capability after recovery = (%v, %v)", capability, err)
			}
		})
	}
}

type receiptProtocolWireServer struct {
	runtime *service.ServingRuntime
	server  *connectTestServer
	raw     graphv1connect.LanternServiceClient
	config  service.ReceiptDatabaseConfig
}

func newReceiptProtocolWireServer(t *testing.T, nodeID hlc.NodeID, maxEntries int) receiptProtocolWireServer {
	return newReceiptProtocolWireServerWithNet(t, nodeID, maxEntries, provider.NetConfig{})
}

func newReceiptProtocolWireServerWithNet(t *testing.T, nodeID hlc.NodeID, maxEntries int, netConfig provider.NetConfig) receiptProtocolWireServer {
	return newReceiptProtocolWireServerWithNetAndTombstoneTTL(t, nodeID, maxEntries, netConfig, 2*time.Hour)
}

func newReceiptProtocolWireServerWithNetAndTombstoneTTL(t *testing.T, nodeID hlc.NodeID, maxEntries int, netConfig provider.NetConfig, tombstoneTTL time.Duration) receiptProtocolWireServer {
	runtime, config := newReceiptProtocolRuntime(t, nodeID, maxEntries)
	return mountReceiptProtocolWireRuntime(t, runtime, config, netConfig, tombstoneTTL, provider.ReceiptModeFresh)
}

func newUnactivatedReceiptProtocolWireServer(t *testing.T, nodeID hlc.NodeID, maxEntries int) receiptProtocolWireServer {
	runtime, config := newReceiptProtocolRuntime(t, nodeID, maxEntries)
	primary, peer := prepareReceiptProtocolWireRuntime(t, runtime, config, provider.NetConfig{}, 2*time.Hour, provider.ReceiptModeFresh)
	// Deliberately do not activate receipts. Credential absence is not a policy.
	return serveReceiptProtocolWireRuntime(t, runtime, config, provider.NetConfig{}, primary, peer)
}

func newReceiptProtocolRuntime(t *testing.T, nodeID hlc.NodeID, maxEntries int) (*service.ServingRuntime, service.ReceiptDatabaseConfig) {
	t.Helper()
	config := durableReceiptWireConfig(filepath.Join(t.TempDir(), "receipts.wal"), nodeID)
	config.Receipt.MaxEntries = maxEntries
	runtime, err := service.OpenReceiptDatabase(t.Context(), config, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.Close() })
	return runtime, config
}

func mountReceiptProtocolWireRuntime(t *testing.T, runtime *service.ServingRuntime, config service.ReceiptDatabaseConfig, netConfig provider.NetConfig, tombstoneTTL time.Duration, mode provider.ReceiptMode) receiptProtocolWireServer {
	t.Helper()
	primary, peer := prepareReceiptProtocolWireRuntime(t, runtime, config, netConfig, tombstoneTTL, mode)
	if err := runtime.ActivatePublicReceipts(primary, peer); err != nil {
		t.Fatal(err)
	}
	return serveReceiptProtocolWireRuntime(t, runtime, config, netConfig, primary, peer)
}

func prepareReceiptProtocolWireRuntime(t *testing.T, runtime *service.ServingRuntime, config service.ReceiptDatabaseConfig, netConfig provider.NetConfig, tombstoneTTL time.Duration, mode provider.ReceiptMode) (*service.LanternService, *service.LanternReplicationService) {
	t.Helper()
	primary := runtime.Executor().WithTombstoneTTL(tombstoneTTL)
	peer := runtime.Replication()
	peer.WithSearchConfig(primary)
	certified, err := provider.NewRuntimeCertified(runtime, primary, peer, netConfig)
	if err != nil {
		t.Fatal(err)
	}
	receiptConfig := provider.ReceiptConfig{
		Mode:  mode,
		Epoch: config.Receipt.Epoch, Retention: config.Receipt.Retention,
		MaxEntries: config.Receipt.MaxEntries, MaxBytes: int(config.Receipt.MaxBytes),
	}
	if _, err := provider.NewBackupper(backup.Config{NamespaceFormat: runtime.DataNamespaceFormat()}, receiptConfig, runtime, primary, certified, prometheus.NewRegistry(), nil); err != nil {
		t.Fatal(err)
	}
	return primary, peer
}

func serveReceiptProtocolWireRuntime(t *testing.T, runtime *service.ServingRuntime, config service.ReceiptDatabaseConfig, netConfig provider.NetConfig, primary *service.LanternService, peer *service.LanternReplicationService) receiptProtocolWireServer {
	t.Helper()
	server := newConnectTestServerWithOptions(t, primary, peer,
		connect.WithReadMaxBytes(netConfig.MaxRecvMsgBytes),
		connect.WithSendMaxBytes(netConfig.MaxSendMsgBytes))
	return receiptProtocolWireServer{runtime: runtime, server: server,
		raw: graphv1connect.NewLanternServiceClient(h2cClient(), server.url), config: config}
}

func TestReceiptMutationFrameLimitRejectsBeforePublication_RealConnectWire(t *testing.T) {
	const (
		maxRecvBytes = 64 << 10
		itemCount    = 32
	)
	nodeID := hlc.NodeID{0x63}
	type preparedReceiptCall struct {
		wire    receiptProtocolWireServer
		request *pb.DeleteEdgesRequest
	}
	prepare := func(maxSendBytes int, seed byte) preparedReceiptCall {
		wire := newReceiptProtocolWireServerWithNetAndTombstoneTTL(t, nodeID, itemCount*2, provider.NetConfig{
			MaxRecvMsgBytes: maxRecvBytes,
			MaxSendMsgBytes: maxSendBytes,
		}, 2*time.Hour)
		capability := receiptProtocolCapability(t, wire)
		receiptContext := receiptProtocolContext(
			t,
			capability,
			seed,
			itemCount,
			time.UnixMilli(int64(capability.GetServerNowUnixMs())).Add(-time.Second),
		)
		edges := make([]*pb.EdgeKey, itemCount)
		for i := range edges {
			edges[i] = &pb.EdgeKey{
				Tail: fmt.Sprintf("replication-frame-tail-%02d-%s", i, strings.Repeat("t", 96)),
				Head: fmt.Sprintf("replication-frame-head-%02d-%s", i, strings.Repeat("h", 96)),
			}
		}
		putReceiptProtocolEdges(t, wire.raw, edges...)
		request := &pb.DeleteEdgesRequest{
			Edges:          edges,
			ReceiptContext: receiptContext,
		}
		if size := proto.Size(request); size >= maxRecvBytes {
			t.Fatalf("receipt regression request size = %d, want below receive cap %d", size, maxRecvBytes)
		}
		now := time.Now()
		wire.server.svc.WithTombstoneTTL(
			2*time.Hour + 600*time.Millisecond - time.Duration(now.Nanosecond()),
		)
		return preparedReceiptCall{wire: wire, request: request}
	}

	readFrame := func(call preparedReceiptCall) *pb.SubscribeResponse {
		stream, err := newReplicationRawClient(t, call.wire.server.url).Subscribe(
			context.Background(),
			connect.NewRequest(&pb.SubscribeRequest{
				FromLocalSeq:           storageWitness(t, call.wire.runtime).LocalSeq,
				AcceptReceiptEnvelopes: true,
			}),
		)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = stream.Close() }()
		if !stream.Receive() {
			t.Fatalf("receipt Subscribe receive: %v", stream.Err())
		}
		return proto.Clone(stream.Msg()).(*pb.SubscribeResponse)
	}

	reference := prepare(0, 0x64)
	if _, err := reference.wire.raw.DeleteEdges(
		context.Background(),
		connect.NewRequest(reference.request),
	); err != nil {
		t.Fatalf("reference receipt DeleteEdges: %v", err)
	}
	frameSize := proto.Size(readFrame(reference))

	exact := prepare(frameSize, 0x65)
	if _, err := exact.wire.raw.DeleteEdges(
		context.Background(),
		connect.NewRequest(exact.request),
	); err != nil {
		t.Fatalf("exact-fit receipt DeleteEdges at %d bytes: %v", frameSize, err)
	}
	if got := proto.Size(readFrame(exact)); got != frameSize {
		t.Fatalf("exact-fit receipt frame size = %d, want %d", got, frameSize)
	}

	rejected := prepare(frameSize-1, 0x66)
	beforeCut := mutationCut(t, rejected.wire.runtime)
	_, err := rejected.wire.raw.DeleteEdges(
		context.Background(),
		connect.NewRequest(rejected.request),
	)
	if err == nil {
		t.Fatalf(
			"one-byte-under receipt mutation was accepted: reference frame=%d accepted frame=%d",
			frameSize,
			proto.Size(readFrame(rejected)),
		)
	}
	if connect.CodeOf(err) != connect.CodeResourceExhausted ||
		!strings.Contains(err.Error(), fmt.Sprintf("LANTERN_MAX_SEND_MSG_BYTES=%d", frameSize-1)) {
		t.Fatalf("unstreamable receipt DeleteEdges = %v, want explicit ResourceExhausted", err)
	}
	for _, edge := range rejected.request.GetEdges() {
		requireReceiptProtocolEdge(t, rejected.wire.raw, edge)
	}
	if stats := rejected.wire.runtime.ReceiptStats(); stats.Entries != 0 || stats.Bytes != 0 {
		t.Fatalf("rejected receipt mutation changed Store: %+v", stats)
	}
	if length, _, _ := rejected.wire.runtime.MutationLogStats(); uint64(length) != beforeCut.LocalSeq {
		t.Fatalf("rejected receipt mutation retained %d log entries", length)
	}
	if seq := requireOriginSequence(t, rejected.wire.server.svc, nodeID); seq != beforeCut.LocalSeq {
		t.Fatalf("rejected receipt mutation advanced origin seq to %d", seq)
	}
	if after := mutationCut(t, rejected.wire.runtime); after != beforeCut {
		t.Fatalf("rejected operation changed the durable mutation cut: before=%+v after=%+v", beforeCut, after)
	}
	status, err := rejected.wire.raw.GetReceiptStatus(
		context.Background(),
		connect.NewRequest(&pb.GetReceiptStatusRequest{
			OperationId: rejected.request.GetReceiptContext().GetOperationIds()[0],
		}),
	)
	if err != nil ||
		status.Msg.GetStatus().GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_NOT_YET_OBSERVED {
		t.Fatalf("rejected receipt visibility = %+v, %v", status, err)
	}
}

// Seed one origin's durable and resident causal floors without creating a relay
// entry. Followers receive the original receipt group with their own graph cut.
func seedReceiptRelayEdgeBarriers(t *testing.T, wire receiptProtocolWireServer, origin hlc.NodeID, keys []graphcache.EdgeKey[string]) {
	t.Helper()
	rows, err := graphstore.NewRows[string, []byte](tarp.StringCodec{}, tarp.BytesCodec{})
	if err != nil {
		t.Fatal(err)
	}
	barrier := hlc.Timestamp{WallNs: time.Now().Add(time.Minute).UnixNano(), NodeID: origin}
	graph := wire.runtime.GraphCache()
	expected := graph.AppliedTombstoneWitnesses()
	published, err := wire.runtime.GraphStore().UpdateRowsWithTombstoneWitnesses(t.Context(), func(gen uint64, _ *tarp.Snapshot, writer graphstore.Writer) error {
		for _, key := range keys {
			floor := graphstore.FloorKey[string]{Kind: graphstore.EdgeBarrier, Tail: key.Tail, Head: key.Head}
			if err := rows.PutFloor(writer, gen, floor, graphstore.Floor{HLC: barrier}); err != nil {
				return err
			}
		}
		return nil
	}, nil, expected)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range keys {
		if !graph.ApplyEdgeCausalBarrierHLC(key.Tail, key.Head, barrier) {
			t.Fatalf("cannot seed Edge causal barrier for %v", key)
		}
	}
	if err := graph.StorageEdgeTombstonesPublished(expected.Edge, published.Edge); err != nil {
		t.Fatal(err)
	}
}

func TestPublicReceiptEdgeDeleteRelayMaximalFrame_RealConnectWire(t *testing.T) {
	const (
		itemCount = 16
		recvLimit = 64 << 10
	)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	origin := hlc.NodeID{0x76}
	type call struct {
		wire    receiptProtocolWireServer
		request *pb.DeleteEdgesRequest
	}
	prepare := func(sendLimit int, seed byte) call {
		wire := newReceiptProtocolWireServerWithNetAndTombstoneTTL(t, origin, itemCount*2, provider.NetConfig{MaxRecvMsgBytes: recvLimit, MaxSendMsgBytes: sendLimit}, 2*time.Hour+time.Second)
		capability := receiptProtocolCapability(t, wire)
		receipts := receiptProtocolContext(
			t, capability, seed, itemCount,
			time.UnixMilli(int64(capability.GetServerNowUnixMs())).Add(-time.Second),
		)
		edges := make([]*pb.EdgeKey, itemCount)
		var liveEdges []*pb.EdgeKey
		var protected []graphcache.EdgeKey[string]
		for i := range edges {
			key := fmt.Sprintf("receipt-relay-%02d-%s", i, strings.Repeat("k", 48))
			edges[i] = &pb.EdgeKey{Tail: key, Head: "head"}
			if i%2 == 0 {
				protected = append(protected, graphcache.EdgeKey[string]{Tail: key, Head: "head"})
				continue
			}
			liveEdges = append(liveEdges, edges[i])
		}
		seedReceiptRelayEdgeBarriers(t, wire, origin, protected)
		putReceiptProtocolEdges(t, wire.raw, liveEdges...)
		result := call{
			wire: wire,
			request: &pb.DeleteEdgesRequest{
				Edges: edges, ReceiptContext: receipts,
			},
		}
		size := proto.Size(result.request)
		if size >= recvLimit {
			t.Fatalf("request size %d exceeds receive cap %d", size, recvLimit)
		}
		now := time.Now()
		wire.server.svc.WithTombstoneTTL(
			2*time.Hour + 600*time.Millisecond - time.Duration(now.Nanosecond()),
		)
		return result
	}
	deleteCall := func(c call) error {
		_, err := c.wire.raw.DeleteEdges(ctx, connect.NewRequest(c.request))
		return err
	}
	readFrame := func(wire receiptProtocolWireServer) *pb.SubscribeResponse {
		stream, err := newReplicationRawClient(t, wire.server.url).Subscribe(
			ctx,
			connect.NewRequest(&pb.SubscribeRequest{
				FromLocalSeq: storageWitness(t, wire.runtime).LocalSeq, AcceptReceiptEnvelopes: true,
			}),
		)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = stream.Close() }()
		if !stream.Receive() {
			t.Fatalf("receipt Subscribe: %v", stream.Err())
		}
		return proto.Clone(stream.Msg()).(*pb.SubscribeResponse)
	}
	maximalFrame := func(frame *pb.SubscribeResponse) *pb.SubscribeResponse {
		maximal := proto.Clone(frame).(*pb.SubscribeResponse)
		sparse := 0
		for _, item := range maximal.GetMutation().GetOp().GetReplicatedReceiptEdgeDelete().GetItems() {
			if !item.GetCausallyAccepted() {
				sparse++
			}
			item.CausallyAccepted = true
		}
		if sparse != itemCount/2 {
			t.Fatalf("sparse origin has %d nonaccepted items, want %d", sparse, itemCount/2)
		}
		return maximal
	}

	reference := prepare(0, 0x41)
	if err := deleteCall(reference); err != nil {
		t.Fatalf("reference receipt Delete: %v", err)
	}
	sparse := readFrame(reference.wire)
	maximal := maximalFrame(sparse)
	sendLimit := proto.Size(maximal)
	if proto.Size(sparse) >= sendLimit {
		t.Fatalf("sparse frame %d did not grow to maximal frame %d", proto.Size(sparse), sendLimit)
	}

	rejected := prepare(sendLimit-1, 0x42)
	beforeGraph := rejected.wire.runtime.GraphCache().SnapshotReplication()
	canonicalizeReceiptWireGraph(&beforeGraph)
	beforeCut := mutationCut(t, rejected.wire.runtime)
	err := deleteCall(rejected)
	if connect.CodeOf(err) != connect.CodeResourceExhausted ||
		!strings.Contains(err.Error(), fmt.Sprintf("LANTERN_MAX_SEND_MSG_BYTES=%d", sendLimit-1)) {
		t.Fatalf("one-byte-under maximal relay frame = %v, want ResourceExhausted", err)
	}
	afterGraph := rejected.wire.runtime.GraphCache().SnapshotReplication()
	canonicalizeReceiptWireGraph(&afterGraph)
	if !reflect.DeepEqual(beforeGraph, afterGraph) {
		t.Fatal("rejected receipt Delete changed graph or causal state")
	}
	for i, edge := range rejected.request.GetEdges() {
		if i%2 == 1 {
			requireReceiptProtocolEdge(t, rejected.wire.raw, edge)
		}
	}
	if stats := rejected.wire.runtime.ReceiptStats(); stats.Entries != 0 || stats.Bytes != 0 {
		t.Fatalf("rejected receipt Delete changed Store: %+v", stats)
	}
	if length, _, _ := rejected.wire.runtime.MutationLogStats(); uint64(length) != beforeCut.LocalSeq {
		t.Fatalf("rejected receipt Delete retained %d log entries", length)
	}
	if seq := requireOriginSequence(t, rejected.wire.server.svc, origin); seq != beforeCut.LocalSeq {
		t.Fatalf("rejected receipt Delete advanced origin seq to %d", seq)
	}
	if after := mutationCut(t, rejected.wire.runtime); after != beforeCut {
		t.Fatalf("rejected operation changed the durable mutation cut: before=%+v after=%+v", beforeCut, after)
	}
	operationID := rejected.request.GetReceiptContext().GetOperationIds()[0]
	status, err := rejected.wire.raw.GetReceiptStatus(ctx, connect.NewRequest(&pb.GetReceiptStatusRequest{OperationId: operationID}))
	if err != nil ||
		status.Msg.GetStatus().GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_NOT_YET_OBSERVED {
		t.Fatalf("rejected receipt status = %+v, %v", status, err)
	}

	exact := prepare(sendLimit, 0x43)
	if err := deleteCall(exact); err != nil {
		t.Fatalf("exact-fit receipt Delete at maximal %d: %v", sendLimit, err)
	}
	exactSparse := readFrame(exact.wire)
	if proto.Size(exactSparse) != proto.Size(sparse) {
		t.Fatalf("origin frame size = %d, want sparse %d", proto.Size(exactSparse), proto.Size(sparse))
	}
	exactMaximal := maximalFrame(exactSparse)
	follower := newReceiptProtocolWireServerWithNetAndTombstoneTTL(t, hlc.NodeID{0x77}, itemCount*2, provider.NetConfig{MaxRecvMsgBytes: recvLimit, MaxSendMsgBytes: sendLimit}, 2*time.Hour+time.Second)
	stopAB := startDurableReceiptPumpWithApplier(
		t, ctx, "sparse-to-dense receipt relay", follower.config, follower.runtime,
		follower.server, newVerifiedReplicationPeer(t, exact.wire.server), follower.server.svc, nil,
	)
	defer stopAB()
	cut := map[string]uint64{hex.EncodeToString(origin[:]): requireOriginSequence(t, exact.wire.server.svc, origin)}
	waitForDurableReceiptCut(t, ctx, "dense follower", follower.server, follower.runtime, cut, 5*time.Second)
	dense := readFrame(follower)
	if !proto.Equal(dense, exactMaximal) || proto.Size(dense) != sendLimit {
		t.Fatalf("receiver-local relay frame size = %d, want maximal %d", proto.Size(dense), sendLimit)
	}
	downstream := newReceiptProtocolWireServerWithNetAndTombstoneTTL(t, hlc.NodeID{0x78}, itemCount*2, provider.NetConfig{MaxRecvMsgBytes: recvLimit, MaxSendMsgBytes: sendLimit}, 2*time.Hour+time.Second)
	stopBC := startDurableReceiptPumpWithApplier(
		t, ctx, "exact-boundary receipt Pump", downstream.config, downstream.runtime,
		downstream.server, newVerifiedReplicationPeer(t, follower.server), downstream.server.svc, nil,
	)
	defer stopBC()
	waitForDurableReceiptCut(t, ctx, "downstream at exact cap", downstream.server, downstream.runtime, cut, 5*time.Second)
	if _, err := exact.wire.raw.PutVertices(ctx, connect.NewRequest(&pb.PutVerticesRequest{
		Vertices: []*pb.Vertex{{Key: "receipt-relay/after", Value: &pb.Vertex_String_{String_: "after"}}},
	})); err != nil {
		t.Fatalf("post-boundary mutation: %v", err)
	}
	cut[hex.EncodeToString(origin[:])] = requireOriginSequence(t, exact.wire.server.svc, origin)
	waitForDurableReceiptCut(t, ctx, "downstream after exact cap", downstream.server, downstream.runtime, cut, 5*time.Second)
	if _, err := downstream.raw.GetVertex(ctx, connect.NewRequest(&pb.GetVertexRequest{Key: "receipt-relay/after"})); err != nil {
		t.Fatalf("Pump pinned at accepted receipt frame: %v", err)
	}
}

func receiptProtocolCapability(
	t *testing.T,
	wire receiptProtocolWireServer,
) *pb.GetReceiptCapabilityResponse {
	t.Helper()
	response, err := wire.raw.GetReceiptCapability(
		context.Background(),
		connect.NewRequest(&pb.GetReceiptCapabilityRequest{}),
	)
	if err != nil || !response.Msg.GetEnabled() {
		t.Fatalf("public receipt capability = %+v, %v", response, err)
	}
	return response.Msg
}

func TestReceiptStatusBatchLimit_RealConnectWire(t *testing.T) {
	wire := newReceiptProtocolWireServer(t, hlc.NodeID{0x43}, 32)
	capability := receiptProtocolCapability(t, wire)
	receiptContext := receiptProtocolContext(t, capability, 0x44, 1, time.Now())
	_, err := wire.raw.GetReceiptStatuses(
		context.Background(),
		connect.NewRequest(&pb.GetReceiptStatusesRequest{
			OperationIds: oversizedReceiptStatusIDs(receiptContext.GetOperationIds()[0]),
		}),
	)
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("oversized enabled status = %v, want InvalidArgument", err)
	}
	if stats := wire.runtime.ReceiptStats(); stats.Entries != 0 {
		t.Fatalf("oversized status touched receipt Store: %+v", stats)
	}
}

func receiptProtocolContext(
	t *testing.T,
	capability *pb.GetReceiptCapabilityResponse,
	seed byte,
	count int,
	issued time.Time,
) *pb.MutationReceiptContext {
	t.Helper()
	var epoch mutationreceipt.Epoch
	if len(capability.GetPolicy().GetDeploymentEpoch()) != len(epoch) {
		t.Fatalf("capability epoch length = %d", len(capability.GetPolicy().GetDeploymentEpoch()))
	}
	copy(epoch[:], capability.GetPolicy().GetDeploymentEpoch())
	operationIDs := make([][]byte, count)
	for i := range operationIDs {
		id, err := mutationreceipt.NewID(epoch, issued, [24]byte{seed, byte(i + 1)})
		if err != nil {
			t.Fatal(err)
		}
		operationIDs[i] = id.Bytes()
	}
	group := [16]byte{seed, 1}
	return &pb.MutationReceiptContext{
		OperationIds:  operationIDs,
		LogicalCallId: group[:],
		Endpoint:      proto.Clone(capability.GetEndpoint()).(*pb.ReceiptEndpoint),
	}
}

func putReceiptProtocolEdges(
	t *testing.T,
	raw graphv1connect.LanternServiceClient,
	keys ...*pb.EdgeKey,
) {
	t.Helper()
	edges := make([]*pb.Edge, len(keys))
	for i, key := range keys {
		edges[i] = &pb.Edge{
			Tail: key.GetTail(), Head: key.GetHead(), Weight: 1,
			Expiration: timestamppb.New(time.Now().Add(time.Hour)),
		}
	}
	if _, err := raw.PutEdges(
		context.Background(),
		connect.NewRequest(&pb.PutEdgesRequest{Edges: edges}),
	); err != nil {
		t.Fatal(err)
	}
}

func requireReceiptProtocolEdge(
	t *testing.T,
	raw graphv1connect.LanternServiceClient,
	key *pb.EdgeKey,
) {
	t.Helper()
	if _, err := raw.GetEdge(context.Background(), connect.NewRequest(&pb.GetEdgeRequest{Tail: key.GetTail(), Head: key.GetHead()})); err != nil {
		t.Fatalf("GetEdge(%q,%q): %v", key.GetTail(), key.GetHead(), err)
	}
}

func receiptProtocolStatuses(
	t *testing.T,
	ctx context.Context,
	wire receiptProtocolWireServer,
	operationIDs [][]byte,
) []*pb.ReceiptStatus {
	t.Helper()
	response, err := wire.raw.GetReceiptStatuses(
		ctx,
		connect.NewRequest(&pb.GetReceiptStatusesRequest{
			OperationIds: operationIDs,
		}),
	)
	if err != nil {
		t.Fatalf("GetReceiptStatuses: %v", err)
	}
	if len(response.Msg.GetStatuses()) != len(operationIDs) {
		t.Fatalf("GetReceiptStatuses returned %d statuses, want %d",
			len(response.Msg.GetStatuses()), len(operationIDs))
	}
	return response.Msg.GetStatuses()
}

func requireReceiptDeleteResults(
	t *testing.T,
	name string,
	statuses []*pb.ReceiptStatus,
	operationIDs [][]byte,
	want []bool,
) {
	t.Helper()
	if len(statuses) != len(want) || len(operationIDs) != len(want) {
		t.Fatalf("%s result lengths = statuses %d ids %d, want %d", name, len(statuses), len(operationIDs), len(want))
	}
	for i, status := range statuses {
		receipt := status.GetReceipt()
		result, ok := receipt.GetOriginalResult().GetResult().(*pb.ReceiptResult_DeleteEdgeExisted)
		if status.GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED ||
			receipt == nil ||
			!bytes.Equal(status.GetOperationId(), operationIDs[i]) ||
			!bytes.Equal(receipt.GetOperationId(), operationIDs[i]) ||
			receipt.GetItemIndex() != uint32(i) ||
			receipt.GetItemCount() != uint32(len(want)) ||
			!ok ||
			result.DeleteEdgeExisted != want[i] {
			t.Fatalf("%s status[%d] = %+v, want confirmed DeleteEdge result %t", name, i, status, want[i])
		}
	}
}

func requireReceiptAddResults(
	t *testing.T,
	name string,
	statuses []*pb.ReceiptStatus,
	operationIDs [][]byte,
	want []float32,
) {
	t.Helper()
	if len(statuses) != len(want) || len(operationIDs) != len(want) {
		t.Fatalf("%s result lengths = statuses %d ids %d, want %d", name, len(statuses), len(operationIDs), len(want))
	}
	for i, status := range statuses {
		receipt := status.GetReceipt()
		result, ok := receipt.GetOriginalResult().GetResult().(*pb.ReceiptResult_AddEdgeEffectiveWeight)
		if status.GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED ||
			receipt == nil ||
			!bytes.Equal(status.GetOperationId(), operationIDs[i]) ||
			!bytes.Equal(receipt.GetOperationId(), operationIDs[i]) ||
			receipt.GetItemIndex() != uint32(i) ||
			receipt.GetItemCount() != uint32(len(want)) ||
			!ok ||
			math.Float32bits(result.AddEdgeEffectiveWeight) != math.Float32bits(want[i]) {
			t.Fatalf("%s status[%d] = %+v, want confirmed AddEdge result %v", name, i, status, want[i])
		}
	}
}

type dropFirstReceiptResponseTransport struct {
	inner      http.RoundTripper
	pathSuffix string
	dropped    atomic.Bool
}

func (t *dropFirstReceiptResponseTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	response, err := t.inner.RoundTrip(request)
	if err != nil {
		return nil, err
	}
	if strings.HasSuffix(request.URL.Path, t.pathSuffix) &&
		t.dropped.CompareAndSwap(false, true) {
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
		return nil, errors.New("injected committed response loss")
	}
	return response, nil
}

func TestPublicEdgeAddReceipts_RealConnectWire(t *testing.T) {
	nodeID := hlc.NodeID{0x30}
	wire := newReceiptProtocolWireServer(t, nodeID, 8)
	capability := receiptProtocolCapability(t, wire)
	issued := time.UnixMilli(int64(capability.GetServerNowUnixMs())).Add(-time.Second)
	expiration := timestamppb.New(time.Now().Add(time.Hour))
	request := &pb.AddEdgesRequest{
		Edges: []*pb.Edge{
			{Tail: "receipt-add", Head: "edge", Weight: 2, Expiration: expiration},
			{Tail: "receipt-add", Head: "edge", Weight: 3, Expiration: expiration},
		},
		ContribIds: [][]byte{
			bytes.Repeat([]byte{0x31}, len(graphcache.ContribID{})),
			bytes.Repeat([]byte{0x32}, len(graphcache.ContribID{})),
		},
		ReceiptContext: receiptProtocolContext(t, capability, 0x61, 2, issued),
	}
	baseClient := h2cClient()
	dropTransport := &dropFirstReceiptResponseTransport{
		inner: baseClient.Transport, pathSuffix: "/AddEdges",
	}
	dropRaw := graphv1connect.NewLanternServiceClient(
		&http.Client{Transport: dropTransport},
		wire.server.url,
	)
	if _, err := dropRaw.AddEdges(
		t.Context(),
		connect.NewRequest(proto.Clone(request).(*pb.AddEdgesRequest)),
	); err == nil || !dropTransport.dropped.Load() {
		t.Fatalf("committed Add response loss = %v, dropped=%t", err, dropTransport.dropped.Load())
	}
	if edge, err := wire.raw.GetEdge(
		t.Context(),
		connect.NewRequest(&pb.GetEdgeRequest{
			Tail: "receipt-add", Head: "edge",
		}),
	); err != nil || edge.Msg.GetEdge().GetWeight() != 5 {
		t.Fatalf("committed Add graph = %+v, %v", edge, err)
	}
	firstReplay, err := wire.raw.AddEdges(
		t.Context(),
		connect.NewRequest(proto.Clone(request).(*pb.AddEdgesRequest)),
	)
	if err != nil || firstReplay.Msg.GetWritten() != 2 ||
		!reflect.DeepEqual(firstReplay.Msg.GetEffectiveWeights(), []float32{2, 5}) {
		t.Fatalf("same-endpoint Add replay = %+v, %v", firstReplay, err)
	}
	if _, err := wire.raw.DeleteEdges(
		t.Context(),
		connect.NewRequest(&pb.DeleteEdgesRequest{
			Edges: []*pb.EdgeKey{{Tail: "receipt-add", Head: "edge"}},
		}),
	); err != nil {
		t.Fatal(err)
	}

	originalEndpoint := proto.Clone(capability.GetEndpoint()).(*pb.ReceiptEndpoint)
	wire.server.srv.Close()
	if err := wire.runtime.Close(); err != nil {
		t.Fatal(err)
	}
	restartConfig := wire.config
	restartConfig.Now = time.Now()
	restartConfig.Receipt.ClockHighWater = restartConfig.Now
	restartedRuntime, err := service.OpenReceiptDatabase(t.Context(), restartConfig, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = restartedRuntime.Close() })
	restarted := mountReceiptProtocolWireRuntime(t, restartedRuntime, restartConfig, provider.NetConfig{}, 2*time.Hour, provider.ReceiptModeRestart)
	restartedCapability := receiptProtocolCapability(t, restarted)
	if !proto.Equal(restartedCapability.GetEndpoint(), originalEndpoint) {
		t.Fatalf("receipt endpoint changed across restart: before=%+v after=%+v",
			originalEndpoint, restartedCapability.GetEndpoint())
	}
	again, err := restarted.raw.AddEdges(
		t.Context(),
		connect.NewRequest(proto.Clone(request).(*pb.AddEdgesRequest)),
	)
	if err != nil || !proto.Equal(firstReplay.Msg, again.Msg) {
		t.Fatalf("Add replay after Delete and restart = %+v, %v, want %+v",
			again, err, firstReplay)
	}
	if _, err := restarted.raw.GetEdge(
		t.Context(),
		connect.NewRequest(&pb.GetEdgeRequest{
			Tail: "receipt-add", Head: "edge",
		}),
	); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("Add replay re-applied deleted contribution: %v", err)
	}
	statuses, err := restarted.raw.GetReceiptStatuses(
		t.Context(),
		connect.NewRequest(&pb.GetReceiptStatusesRequest{
			OperationIds: request.GetReceiptContext().GetOperationIds(),
		}),
	)
	if err != nil || len(statuses.Msg.GetStatuses()) != 2 ||
		statuses.Msg.GetStatuses()[0].GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED ||
		statuses.Msg.GetStatuses()[1].GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED ||
		statuses.Msg.GetStatuses()[0].GetReceipt().GetOriginalResult().GetAddEdgeEffectiveWeight() != 2 ||
		statuses.Msg.GetStatuses()[1].GetReceipt().GetOriginalResult().GetAddEdgeEffectiveWeight() != 5 {
		t.Fatalf("confirmed Add statuses = %+v, %v", statuses, err)
	}

	t.Run("born-expired singular result stays live and durable", func(t *testing.T) {
		receiptContext := receiptProtocolContext(
			t,
			restartedCapability,
			0x62,
			1,
			time.UnixMilli(int64(restartedCapability.GetServerNowUnixMs())).Add(-time.Second),
		)
		request := &pb.AddEdgeRequest{
			Edge: &pb.Edge{
				Tail: "receipt-add-expired", Head: "edge", Weight: 11,
				Expiration: timestamppb.New(time.Now().Add(-time.Second)),
			},
			ContribId:      bytes.Repeat([]byte{0x62}, len(graphcache.ContribID{})),
			ReceiptContext: receiptContext,
		}
		first, err := restarted.raw.AddEdge(
			t.Context(),
			connect.NewRequest(proto.Clone(request).(*pb.AddEdgeRequest)),
		)
		if err != nil || first.Msg.GetEffectiveWeight() != 0 {
			t.Fatalf("born-expired AddEdge = %+v, %v, want live weight 0", first, err)
		}
		duplicate, err := restarted.raw.AddEdge(
			t.Context(),
			connect.NewRequest(proto.Clone(request).(*pb.AddEdgeRequest)),
		)
		if err != nil || !proto.Equal(first.Msg, duplicate.Msg) {
			t.Fatalf("born-expired duplicate = %+v, %v, want %+v", duplicate, err, first)
		}
		if _, err := restarted.raw.GetEdge(
			t.Context(),
			connect.NewRequest(&pb.GetEdgeRequest{
				Tail: "receipt-add-expired", Head: "edge",
			}),
		); connect.CodeOf(err) != connect.CodeNotFound {
			t.Fatalf("born-expired AddEdge remained live: %v", err)
		}
		status, err := restarted.raw.GetReceiptStatus(
			t.Context(),
			connect.NewRequest(&pb.GetReceiptStatusRequest{
				OperationId: receiptContext.GetOperationIds()[0],
			}),
		)
		if err != nil ||
			status.Msg.GetStatus().GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED ||
			status.Msg.GetStatus().GetReceipt().GetOriginalResult().GetAddEdgeEffectiveWeight() != 0 {
			t.Fatalf("born-expired AddEdge status = %+v, %v", status, err)
		}
	})

	t.Run("singular rejects invalid edge before mutation", func(t *testing.T) {
		_, err := restarted.raw.AddEdge(
			t.Context(),
			connect.NewRequest(&pb.AddEdgeRequest{
				Edge: &pb.Edge{
					Tail: "receipt-add-invalid", Head: "edge", Weight: float32(math.NaN()),
					Expiration: timestamppb.New(time.Now().Add(time.Hour)),
				},
				ContribId: bytes.Repeat([]byte{0x63}, len(graphcache.ContribID{})),
				ReceiptContext: receiptProtocolContext(
					t,
					restartedCapability,
					0x63,
					1,
					time.UnixMilli(int64(restartedCapability.GetServerNowUnixMs())).Add(-time.Second),
				),
			}),
		)
		if connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Fatalf("invalid singular AddEdge = %v, want InvalidArgument", err)
		}
		if _, err := restarted.raw.GetEdge(
			t.Context(),
			connect.NewRequest(&pb.GetEdgeRequest{
				Tail: "receipt-add-invalid", Head: "edge",
			}),
		); connect.CodeOf(err) != connect.CodeNotFound {
			t.Fatalf("invalid singular AddEdge changed graph: %v", err)
		}

		beforeEntries := restarted.runtime.ReceiptStats().Entries
		beforeLog, _, _ := restarted.runtime.MutationLogStats()
		unknown := &pb.AddEdgeRequest{
			Edge: &pb.Edge{
				Tail: "receipt-add-unknown", Head: "edge", Weight: 1,
				Expiration: timestamppb.New(time.Now().Add(time.Hour)),
			},
			ContribId: bytes.Repeat([]byte{0x64}, len(graphcache.ContribID{})),
			ReceiptContext: receiptProtocolContext(
				t,
				restartedCapability,
				0x64,
				1,
				time.UnixMilli(int64(restartedCapability.GetServerNowUnixMs())).Add(-time.Second),
			),
		}
		unknown.ProtoReflect().SetUnknown([]byte{0xf8, 0x07, 0x01})
		if _, err := restarted.raw.AddEdge(
			t.Context(),
			connect.NewRequest(unknown),
		); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Fatalf("unknown singular AddEdge = %v, want InvalidArgument", err)
		}
		if _, err := restarted.raw.GetEdge(
			t.Context(),
			connect.NewRequest(&pb.GetEdgeRequest{
				Tail: "receipt-add-unknown", Head: "edge",
			}),
		); connect.CodeOf(err) != connect.CodeNotFound {
			t.Fatalf("unknown singular AddEdge changed graph: %v", err)
		}
		afterLog, _, _ := restarted.runtime.MutationLogStats()
		if entries := restarted.runtime.ReceiptStats().Entries; entries != beforeEntries ||
			afterLog != beforeLog {
			t.Fatalf("unknown singular AddEdge changed Store/WAL: entries %d->%d log %d->%d",
				beforeEntries, entries, beforeLog, afterLog)
		}
	})

	t.Run("rejects incomplete contribution identity before mutation", func(t *testing.T) {
		testCases := []struct {
			name       string
			contribIDs [][]byte
		}{
			{name: "missing"},
			{name: "mixed", contribIDs: [][]byte{
				bytes.Repeat([]byte{0x41}, len(graphcache.ContribID{})),
				nil,
			}},
			{name: "zero", contribIDs: [][]byte{
				make([]byte, len(graphcache.ContribID{})),
				bytes.Repeat([]byte{0x42}, len(graphcache.ContribID{})),
			}},
			{name: "wrong size", contribIDs: [][]byte{
				bytes.Repeat([]byte{0x43}, len(graphcache.ContribID{})-1),
				bytes.Repeat([]byte{0x44}, len(graphcache.ContribID{})),
			}},
		}
		for i, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				rejected := &pb.AddEdgesRequest{
					Edges: []*pb.Edge{
						{Tail: fmt.Sprintf("rejected-%d", i), Head: "one", Weight: 1, Expiration: expiration},
						{Tail: fmt.Sprintf("rejected-%d", i), Head: "two", Weight: 1, Expiration: expiration},
					},
					ContribIds: tc.contribIDs,
					ReceiptContext: receiptProtocolContext(
						t,
						restartedCapability,
						byte(0x70+i),
						2,
						time.UnixMilli(int64(restartedCapability.GetServerNowUnixMs())).Add(-time.Second),
					),
				}
				if _, err := restarted.raw.AddEdges(
					t.Context(),
					connect.NewRequest(rejected),
				); connect.CodeOf(err) != connect.CodeInvalidArgument {
					t.Fatalf("invalid receipt Add = %v, want InvalidArgument", err)
				}
				if _, err := restarted.raw.GetEdge(
					t.Context(),
					connect.NewRequest(&pb.GetEdgeRequest{
						Tail: fmt.Sprintf("rejected-%d", i), Head: "one",
					}),
				); connect.CodeOf(err) != connect.CodeNotFound {
					t.Fatalf("invalid receipt Add changed graph: %v", err)
				}
			})
		}
	})

	t.Run("full Store rejects Add before graph mutation", func(t *testing.T) {
		wire := newReceiptProtocolWireServer(t, hlc.NodeID{0x35}, 1)
		capability := receiptProtocolCapability(t, wire)
		issued := time.UnixMilli(int64(capability.GetServerNowUnixMs())).Add(-time.Second)
		seedContext := receiptProtocolContext(t, capability, 0x75, 1, issued)
		seed := &pb.Edge{
			Tail: "add-capacity", Head: "seed", Weight: 2,
			Expiration: timestamppb.New(time.Now().Add(time.Hour)),
		}
		first, err := wire.raw.AddEdge(t.Context(), connect.NewRequest(&pb.AddEdgeRequest{
			Edge: seed, ContribId: bytes.Repeat([]byte{0x75}, len(graphcache.ContribID{})),
			ReceiptContext: seedContext,
		}))
		if err != nil || first.Msg.GetEffectiveWeight() != 2 {
			t.Fatalf("seed AddEdge = %+v, %v, want weight 2", first, err)
		}
		requireReceiptAddResults(t, "full Store seed", receiptProtocolStatuses(t, t.Context(), wire, seedContext.GetOperationIds()), seedContext.GetOperationIds(), []float32{2})
		if entries := wire.runtime.ReceiptStats().Entries; entries != 1 {
			t.Fatalf("receipt Store seed entries = %d, want full capacity 1", entries)
		}
		origin := hex.EncodeToString(wire.config.NodeID[:])
		cut := map[string]uint64{origin: 1}
		requireExactReceiptCut(t, "full Store seed", waitForReceiptProtocolCut(t, t.Context(), "full Store seed", wire, cut, 5*time.Second), cut)

		rejectedContext := receiptProtocolContext(t, capability, 0x76, 1, issued)
		rejected := &pb.Edge{
			Tail: "add-capacity", Head: "rejected", Weight: 3,
			Expiration: timestamppb.New(time.Now().Add(time.Hour)),
		}
		if _, err := wire.raw.AddEdges(t.Context(), connect.NewRequest(&pb.AddEdgesRequest{
			Edges: []*pb.Edge{rejected},
			ContribIds: [][]byte{
				bytes.Repeat([]byte{0x76}, len(graphcache.ContribID{})),
			},
			ReceiptContext: rejectedContext,
		})); connect.CodeOf(err) != connect.CodeResourceExhausted {
			t.Fatalf("full Store AddEdges = %v, want ResourceExhausted", err)
		}
		if _, err := wire.raw.GetEdge(t.Context(), connect.NewRequest(&pb.GetEdgeRequest{
			Tail: rejected.GetTail(), Head: rejected.GetHead(),
		})); connect.CodeOf(err) != connect.CodeNotFound {
			t.Fatalf("capacity-rejected Add changed graph: %v", err)
		}
		unchanged, err := wire.raw.GetEdge(t.Context(), connect.NewRequest(&pb.GetEdgeRequest{
			Tail: seed.GetTail(), Head: seed.GetHead(),
		}))
		if err != nil || unchanged.Msg.GetEdge().GetWeight() != 2 {
			t.Fatalf("capacity rejection changed seed edge = %+v, %v, want weight 2", unchanged, err)
		}
		status := receiptProtocolStatuses(t, t.Context(), wire, rejectedContext.GetOperationIds())[0]
		if status.GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_NOT_YET_OBSERVED ||
			!bytes.Equal(status.GetOperationId(), rejectedContext.GetOperationIds()[0]) ||
			status.GetReceipt() != nil {
			t.Fatalf("capacity-rejected Add status = %+v, want NOT_YET_OBSERVED without receipt", status)
		}
		if entries := wire.runtime.ReceiptStats().Entries; entries != 1 {
			t.Fatalf("capacity rejection changed receipt Store entries to %d, want 1", entries)
		}
		requireExactReceiptCut(t, "capacity-rejected Add", waitForReceiptProtocolCut(t, t.Context(), "capacity-rejected Add", wire, cut, 5*time.Second), cut)
		if length, _, _ := wire.runtime.MutationLogStats(); length != 1 {
			t.Fatalf("capacity-rejected Add appended %d log entries, want 1 seed", length)
		}
	})

	t.Run("unconverged endpoint observes without execution", func(t *testing.T) {
		other := newReceiptProtocolWireServer(t, hlc.NodeID{0x31}, 8)
		status, err := other.raw.GetReceiptStatus(
			t.Context(),
			connect.NewRequest(&pb.GetReceiptStatusRequest{
				OperationId: request.GetReceiptContext().GetOperationIds()[0],
			}),
		)
		if err != nil ||
			status.Msg.GetStatus().GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_NOT_YET_OBSERVED ||
			status.Msg.GetStatus().GetReceipt() != nil {
			t.Fatalf("unconverged Add status = %+v, %v", status, err)
		}
		foreign := proto.Clone(request).(*pb.AddEdgesRequest)
		foreign.Edges = foreign.Edges[:1]
		foreign.Edges[0].Tail = "foreign"
		foreign.ContribIds = foreign.ContribIds[:1]
		foreign.ReceiptContext.OperationIds = foreign.ReceiptContext.OperationIds[:1]
		if _, err := other.raw.AddEdges(
			t.Context(),
			connect.NewRequest(foreign),
		); connect.CodeOf(err) != connect.CodeFailedPrecondition {
			t.Fatalf("cross-endpoint receipt Add = %v, want FailedPrecondition", err)
		}
		if _, err := other.raw.GetEdge(
			t.Context(),
			connect.NewRequest(&pb.GetEdgeRequest{
				Tail: "foreign", Head: "edge",
			}),
		); connect.CodeOf(err) != connect.CodeNotFound {
			t.Fatalf("cross-endpoint receipt Add changed graph: %v", err)
		}
	})
}

func TestPublicEdgeAddReceipts_ThreeReplicaRelayAfterOriginDisconnect(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping three-replica public receipt Add relay")
	}
	a := newReceiptProtocolWireServer(t, hlc.NodeID{0x51}, 16)
	b := newReceiptProtocolWireServer(t, hlc.NodeID{0x52}, 16)
	c := newReceiptProtocolWireServer(t, hlc.NodeID{0x53}, 16)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	capability := receiptProtocolCapability(t, a)
	for _, replica := range []struct {
		name string
		wire receiptProtocolWireServer
	}{{"B", b}, {"C", c}} {
		other := receiptProtocolCapability(t, replica.wire)
		if !proto.Equal(other.GetPolicy(), capability.GetPolicy()) ||
			proto.Equal(other.GetEndpoint(), capability.GetEndpoint()) {
			t.Fatalf("%s policy/endpoint differs from A: A=%+v %s=%+v",
				replica.name, capability, replica.name, other)
		}
	}

	seed := &pb.EdgeKey{Tail: "receipt-add-ha", Head: "seed"}
	putReceiptProtocolEdges(t, a.raw, seed)
	stopBA := startReceiptProtocolPump(t, ctx, "A->B Add receipt relay", b, a)
	defer stopBA()
	stopCA := startReceiptProtocolPump(t, ctx, "A->C Add seed", c, a)
	defer stopCA()
	aOrigin := hex.EncodeToString(a.config.NodeID[:])
	seedCut := map[string]uint64{aOrigin: 1}
	requireExactReceiptCut(t, "B seed", waitForReceiptProtocolCut(t, ctx, "B seed", b, seedCut, 5*time.Second), seedCut)
	requireExactReceiptCut(t, "C seed", waitForReceiptProtocolCut(t, ctx, "C seed", c, seedCut, 5*time.Second), seedCut)
	requireSeed := func(name string, wire receiptProtocolWireServer) {
		t.Helper()
		response, err := wire.raw.GetEdge(ctx, connect.NewRequest(&pb.GetEdgeRequest{
			Tail: seed.GetTail(), Head: seed.GetHead(),
		}))
		if err != nil || response.Msg.GetEdge().GetWeight() != 1 {
			t.Fatalf("%s seed = %+v, %v, want weight 1", name, response, err)
		}
	}
	requireSeed("C before partition", c)
	stopCA()

	live := &pb.Edge{
		Tail: "receipt-add-ha", Head: "live", Weight: 2,
		Expiration: timestamppb.New(time.Now().Add(time.Hour)),
	}
	bornExpired := &pb.Edge{
		Tail: "receipt-add-ha", Head: "born-expired", Weight: 9,
		Expiration: timestamppb.New(time.Now().Add(-time.Second)),
	}
	receiptContext := receiptProtocolContext(
		t, capability, 0x54, 2,
		time.UnixMilli(int64(capability.GetServerNowUnixMs())).Add(-time.Second),
	)
	request := &pb.AddEdgesRequest{
		Edges: []*pb.Edge{live, bornExpired},
		ContribIds: [][]byte{
			bytes.Repeat([]byte{0x54}, len(graphcache.ContribID{})),
			bytes.Repeat([]byte{0x55}, len(graphcache.ContribID{})),
		},
		ReceiptContext: receiptContext,
	}
	wantWeights := []float32{2, 0}
	added, err := a.raw.AddEdges(ctx, connect.NewRequest(proto.Clone(request).(*pb.AddEdgesRequest)))
	if err != nil || added.Msg.GetWritten() != 2 ||
		!reflect.DeepEqual(added.Msg.GetEffectiveWeights(), wantWeights) {
		t.Fatalf("A AddEdges = %+v, %v, want [2 0]", added, err)
	}
	addCut := map[string]uint64{aOrigin: 2}
	requireExactReceiptCut(t, "B Add", waitForReceiptProtocolCut(t, ctx, "B Add", b, addCut, 5*time.Second), addCut)
	requireReceiptAddResults(t, "B Add", receiptProtocolStatuses(t, ctx, b, receiptContext.GetOperationIds()), receiptContext.GetOperationIds(), wantWeights)
	if response, err := b.raw.GetEdge(ctx, connect.NewRequest(&pb.GetEdgeRequest{
		Tail: live.GetTail(), Head: live.GetHead(),
	})); err != nil || response.Msg.GetEdge().GetWeight() != 2 {
		t.Fatalf("B Add graph = %+v, %v, want weight 2", response, err)
	}
	requireExactReceiptCut(t, "C partitioned", waitForReceiptProtocolCut(t, ctx, "C partitioned", c, seedCut, 5*time.Second), seedCut)
	for i, status := range receiptProtocolStatuses(t, ctx, c, receiptContext.GetOperationIds()) {
		if status.GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_NOT_YET_OBSERVED ||
			status.GetReceipt() != nil {
			t.Fatalf("partitioned C status[%d] = %+v, want NOT_YET_OBSERVED", i, status)
		}
	}
	if _, err := c.raw.GetEdge(ctx, connect.NewRequest(&pb.GetEdgeRequest{
		Tail: live.GetTail(), Head: live.GetHead(),
	})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("partitioned C saw Add graph: %v", err)
	}
	requireSeed("C while partitioned", c)

	deleted, err := a.raw.DeleteEdge(ctx, connect.NewRequest(&pb.DeleteEdgeRequest{
		Tail: live.GetTail(), Head: live.GetHead(),
	}))
	if err != nil || !deleted.Msg.GetExisted() {
		t.Fatalf("A later DeleteEdge = %+v, %v, want existed", deleted, err)
	}
	finalCut := map[string]uint64{aOrigin: 3}
	requireExactReceiptCut(t, "B later Delete", waitForReceiptProtocolCut(t, ctx, "B later Delete", b, finalCut, 5*time.Second), finalCut)
	replayed, err := a.raw.AddEdges(ctx, connect.NewRequest(proto.Clone(request).(*pb.AddEdgesRequest)))
	if err != nil || !proto.Equal(replayed.Msg, added.Msg) {
		t.Fatalf("A replay after Delete = %+v, %v, want %+v", replayed, err, added)
	}
	requireExactReceiptCut(t, "A after replay", waitForReceiptProtocolCut(t, ctx, "A after replay", a, finalCut, 5*time.Second), finalCut)
	aStatuses := receiptProtocolStatuses(t, ctx, a, receiptContext.GetOperationIds())
	bStatuses := receiptProtocolStatuses(t, ctx, b, receiptContext.GetOperationIds())
	requireReceiptAddResults(t, "A after Delete", aStatuses, receiptContext.GetOperationIds(), wantWeights)
	requireReceiptAddResults(t, "B after Delete", bStatuses, receiptContext.GetOperationIds(), wantWeights)
	if !proto.Equal(&pb.GetReceiptStatusesResponse{Statuses: aStatuses}, &pb.GetReceiptStatusesResponse{Statuses: bStatuses}) {
		t.Fatalf("B Add statuses differ from A after Delete: A=%+v B=%+v", aStatuses, bStatuses)
	}

	stopBA()
	a.server.srv.Close()
	func() {
		relayCtx, stopRelay := context.WithTimeout(ctx, 5*time.Second)
		defer stopRelay()
		stream, err := newReplicationRawClient(t, b.server.url).Subscribe(
			relayCtx,
			connect.NewRequest(&pb.SubscribeRequest{
				FromSeqPerOrigin:       map[string]uint64{aOrigin: 2},
				AcceptReceiptEnvelopes: true,
			}),
		)
		if err != nil {
			t.Fatalf("B Subscribe after A disconnect: %v", err)
		}
		defer func() { _ = stream.Close() }()
		if !stream.Receive() {
			t.Fatalf("B retained Add frame: %v", stream.Err())
		}
		mutation := stream.Msg().GetMutation()
		if mutation == nil || mutation.GetSeq() != 2 ||
			!bytes.Equal(mutation.GetOrigin(), a.config.NodeID[:]) {
			t.Fatalf("B did not retain A-origin Add: %+v", stream.Msg())
		}
		call := mutation.GetOp().GetReplicatedReceiptEdgeAdd()
		if call == nil || len(call.GetItems()) != 2 {
			t.Fatalf("B Add relay lost receipt envelope: %+v", mutation)
		}
		for i, item := range call.GetItems() {
			result, ok := item.GetReceipt().GetOriginalResult().GetResult().(*pb.ReceiptResult_AddEdgeEffectiveWeight)
			if !proto.Equal(item.GetOriginal(), request.GetEdges()[i]) ||
				!bytes.Equal(item.GetContribId(), request.GetContribIds()[i]) ||
				!bytes.Equal(item.GetReceipt().GetOperationId(), receiptContext.GetOperationIds()[i]) ||
				!ok || math.Float32bits(result.AddEdgeEffectiveWeight) != math.Float32bits(wantWeights[i]) {
				t.Fatalf("B relay Add item[%d] = %+v, want original result %v", i, item, wantWeights[i])
			}
		}
	}()

	stopCB := startReceiptProtocolPump(t, ctx, "B->C Add receipt relay", c, b)
	defer stopCB()
	requireExactReceiptCut(t, "C repaired via B", waitForReceiptProtocolCut(t, ctx, "C repaired via B", c, finalCut, 5*time.Second), finalCut)
	cStatuses := receiptProtocolStatuses(t, ctx, c, receiptContext.GetOperationIds())
	requireReceiptAddResults(t, "C after relay", cStatuses, receiptContext.GetOperationIds(), wantWeights)
	if !proto.Equal(&pb.GetReceiptStatusesResponse{Statuses: aStatuses}, &pb.GetReceiptStatusesResponse{Statuses: cStatuses}) {
		t.Fatalf("C Add statuses differ from A after B relay: A=%+v C=%+v", aStatuses, cStatuses)
	}
	for _, replica := range []struct {
		name string
		wire receiptProtocolWireServer
	}{{"B", b}, {"C", c}} {
		requireSeed(replica.name, replica.wire)
		for _, edge := range request.GetEdges() {
			if _, err := replica.wire.raw.GetEdge(ctx, connect.NewRequest(&pb.GetEdgeRequest{
				Tail: edge.GetTail(), Head: edge.GetHead(),
			})); connect.CodeOf(err) != connect.CodeNotFound {
				t.Fatalf("%s GetEdge(%q, %q) after relay = %v, want NotFound",
					replica.name, edge.GetTail(), edge.GetHead(), err)
			}
		}
	}
}

func TestPublicEdgeAddReceipts_ConfirmedThenExpiredStatus(t *testing.T) {
	wire := newReceiptProtocolWireServer(t, hlc.NodeID{0x67}, 8)
	capability := receiptProtocolCapability(t, wire)
	receiptContext := receiptProtocolContext(
		t, capability, 0x68, 1,
		time.UnixMilli(int64(capability.GetServerNowUnixMs())).Add(-time.Second),
	)
	request := &pb.AddEdgeRequest{
		Edge: &pb.Edge{
			Tail: "receipt-add-retention", Head: "edge", Weight: 3,
			Expiration: timestamppb.New(time.Now().Add(90 * time.Minute)),
		},
		ContribId:      bytes.Repeat([]byte{0x68}, len(graphcache.ContribID{})),
		ReceiptContext: receiptContext,
	}
	added, err := wire.raw.AddEdge(t.Context(), connect.NewRequest(request))
	if err != nil || added.Msg.GetEffectiveWeight() != 3 {
		t.Fatalf("original AddEdge = %+v, %v, want weight 3", added, err)
	}
	original := receiptProtocolStatuses(t, t.Context(), wire, receiptContext.GetOperationIds())
	requireReceiptAddResults(t, "before retention", original, receiptContext.GetOperationIds(), []float32{3})
	deadline := original[0].GetReceipt().GetDeadlineUnixMs()
	if deadline <= capability.GetServerNowUnixMs() {
		t.Fatalf("confirmed deadline %d <= admission time %d", deadline, capability.GetServerNowUnixMs())
	}

	wire.server.srv.Close()
	if err := wire.runtime.Close(); err != nil {
		t.Fatalf("close original runtime: %v", err)
	}
	restartConfig := wire.config
	restartConfig.Now = time.UnixMilli(int64(deadline) + 1)
	restartConfig.Receipt.ClockHighWater = restartConfig.Now
	restartedRuntime, err := service.OpenReceiptDatabase(t.Context(), restartConfig, false)
	if err != nil {
		t.Fatalf("reopen same epoch past confirmed deadline: %v", err)
	}
	t.Cleanup(func() { _ = restartedRuntime.Close() })
	restarted := mountReceiptProtocolWireRuntime(t, restartedRuntime, restartConfig, provider.NetConfig{}, 2*time.Hour, provider.ReceiptModeRestart)
	restartedCapability := receiptProtocolCapability(t, restarted)
	if !proto.Equal(restartedCapability.GetEndpoint(), capability.GetEndpoint()) {
		t.Fatalf("restart changed receipt endpoint: before=%+v after=%+v",
			capability.GetEndpoint(), restartedCapability.GetEndpoint())
	}
	expired := receiptProtocolStatuses(t, t.Context(), restarted, receiptContext.GetOperationIds())[0]
	if expired.GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_NO_LONGER_PROVABLE ||
		expired.GetReceipt() != nil ||
		!bytes.Equal(expired.GetOperationId(), receiptContext.GetOperationIds()[0]) {
		t.Fatalf("formerly confirmed Add status after retention = %+v, want NO_LONGER_PROVABLE without receipt", expired)
	}
	if _, err := restarted.raw.AddEdge(t.Context(), connect.NewRequest(request)); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("expired Add retry = %v, want FailedPrecondition", err)
	}
	edge, err := restarted.raw.GetEdge(t.Context(), connect.NewRequest(&pb.GetEdgeRequest{
		Tail: request.GetEdge().GetTail(), Head: request.GetEdge().GetHead(),
	}))
	if err != nil || edge.Msg.GetEdge().GetWeight() != 3 {
		t.Fatalf("graph after expired Add retry = %+v, %v, want original weight 3", edge, err)
	}
}

func TestPublicReceiptEdgeAddRelayMaximalFrame_RealConnectWire(t *testing.T) {
	const (
		itemCount = 16
		recvLimit = 64 << 10
	)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	origin := hlc.NodeID{0x34}
	type call struct {
		wire    receiptProtocolWireServer
		request *pb.AddEdgesRequest
	}
	prepare := func(sendLimit int, seed byte) call {
		wire := newReceiptProtocolWireServerWithNet(t, origin, itemCount*2, provider.NetConfig{MaxRecvMsgBytes: recvLimit, MaxSendMsgBytes: sendLimit})
		capability := receiptProtocolCapability(t, wire)
		edges := make([]*pb.Edge, itemCount)
		contribIDs := make([][]byte, itemCount)
		var protected []graphcache.EdgeKey[string]
		for i := range edges {
			tail := fmt.Sprintf("receipt-add-relay-%02d-%s", i, strings.Repeat("k", 48))
			edges[i] = &pb.Edge{Tail: tail, Head: "head", Weight: 1}
			id := graphcache.ContribID{seed, byte(i + 1), 0xa5}
			contribIDs[i] = append([]byte(nil), id[:]...)
			if i%2 == 0 {
				protected = append(protected, graphcache.EdgeKey[string]{Tail: tail, Head: "head"})
			}
		}
		seedReceiptRelayEdgeBarriers(t, wire, origin, protected)
		result := call{
			wire: wire,
			request: &pb.AddEdgesRequest{
				Edges:      edges,
				ContribIds: contribIDs,
				ReceiptContext: receiptProtocolContext(
					t,
					capability,
					seed,
					itemCount,
					time.UnixMilli(int64(capability.GetServerNowUnixMs())).Add(-time.Second),
				),
			},
		}
		if size := proto.Size(result.request); size >= recvLimit {
			t.Fatalf("receipt Add request size %d exceeds receive cap %d", size, recvLimit)
		}
		return result
	}
	addCall := func(c call) error {
		_, err := c.wire.raw.AddEdges(
			ctx,
			connect.NewRequest(c.request),
		)
		return err
	}
	readFrame := func(wire receiptProtocolWireServer) *pb.SubscribeResponse {
		stream, err := newReplicationRawClient(t, wire.server.url).Subscribe(
			ctx,
			connect.NewRequest(&pb.SubscribeRequest{
				FromLocalSeq: 1, AcceptReceiptEnvelopes: true,
			}),
		)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = stream.Close() }()
		if !stream.Receive() {
			t.Fatalf("receipt Add Subscribe: %v", stream.Err())
		}
		return proto.Clone(stream.Msg()).(*pb.SubscribeResponse)
	}
	maximalFrame := func(frame *pb.SubscribeResponse) *pb.SubscribeResponse {
		maximal := proto.Clone(frame).(*pb.SubscribeResponse)
		sparse := 0
		items := maximal.GetMutation().GetOp().GetReplicatedReceiptEdgeAdd().GetItems()
		if len(items) != itemCount {
			t.Fatalf("receipt Add frame item count = %d, want %d", len(items), itemCount)
		}
		for _, item := range items {
			if !item.GetCausallyAccepted() {
				sparse++
			}
			item.CausallyAccepted = true
		}
		if sparse != itemCount/2 {
			t.Fatalf("sparse Add origin has %d nonaccepted items, want %d", sparse, itemCount/2)
		}
		return maximal
	}

	reference := prepare(0, 0x51)
	if err := addCall(reference); err != nil {
		t.Fatalf("reference receipt Add: %v", err)
	}
	sparse := readFrame(reference.wire)
	maximal := maximalFrame(sparse)
	sendLimit := proto.Size(maximal)
	if proto.Size(sparse) >= sendLimit {
		t.Fatalf("sparse Add frame %d did not grow to maximal frame %d",
			proto.Size(sparse), sendLimit)
	}

	rejected := prepare(sendLimit-1, 0x52)
	beforeGraph := rejected.wire.runtime.GraphCache().SnapshotReplication()
	canonicalizeReceiptWireGraph(&beforeGraph)
	beforeCut := mutationCut(t, rejected.wire.runtime)
	err := addCall(rejected)
	if connect.CodeOf(err) != connect.CodeResourceExhausted ||
		!strings.Contains(err.Error(), fmt.Sprintf("LANTERN_MAX_SEND_MSG_BYTES=%d", sendLimit-1)) {
		t.Fatalf("one-byte-under maximal Add relay frame = %v, want ResourceExhausted", err)
	}
	afterGraph := rejected.wire.runtime.GraphCache().SnapshotReplication()
	canonicalizeReceiptWireGraph(&afterGraph)
	if !reflect.DeepEqual(beforeGraph, afterGraph) {
		t.Fatal("rejected receipt Add changed graph or causal state")
	}
	if stats := rejected.wire.runtime.ReceiptStats(); stats.Entries != 0 || stats.Bytes != 0 {
		t.Fatalf("rejected receipt Add changed Store: %+v", stats)
	}
	if length, _, _ := rejected.wire.runtime.MutationLogStats(); length != 0 ||
		requireOriginSequence(t, rejected.wire.server.svc, origin) != 0 {
		t.Fatalf("rejected receipt Add changed log or origin: len=%d seq=%d",
			length, requireOriginSequence(t, rejected.wire.server.svc, origin))
	}
	if after := mutationCut(t, rejected.wire.runtime); after != beforeCut {
		t.Fatalf("rejected operation changed the durable mutation cut: before=%+v after=%+v", beforeCut, after)
	}
	status, err := rejected.wire.raw.GetReceiptStatus(
		ctx,
		connect.NewRequest(&pb.GetReceiptStatusRequest{
			OperationId: rejected.request.GetReceiptContext().GetOperationIds()[0],
		}),
	)
	if err != nil ||
		status.Msg.GetStatus().GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_NOT_YET_OBSERVED {
		t.Fatalf("rejected receipt Add status = %+v, %v", status, err)
	}

	exact := prepare(sendLimit, 0x53)
	if err := addCall(exact); err != nil {
		t.Fatalf("exact-fit receipt Add at maximal %d: %v", sendLimit, err)
	}
	exactSparse := readFrame(exact.wire)
	if proto.Size(exactSparse) != proto.Size(sparse) {
		t.Fatalf("exact-fit sparse Add frame = %d, want %d",
			proto.Size(exactSparse), proto.Size(sparse))
	}
	exactMaximal := maximalFrame(exactSparse)
	follower := newReceiptProtocolWireServerWithNet(t, hlc.NodeID{0x35}, itemCount*2, provider.NetConfig{MaxRecvMsgBytes: recvLimit, MaxSendMsgBytes: sendLimit})
	stopAB := startDurableReceiptPumpWithApplier(
		t,
		ctx,
		"sparse-to-dense receipt Add relay",
		follower.config,
		follower.runtime,
		follower.server,
		newVerifiedReplicationPeer(t, exact.wire.server),
		follower.server.svc,
		nil,
	)
	defer stopAB()
	cut := map[string]uint64{hex.EncodeToString(origin[:]): 1}
	waitForDurableReceiptCut(t, ctx, "dense Add follower", follower.server, follower.runtime, cut, 5*time.Second)
	dense := readFrame(follower)
	if !proto.Equal(dense, exactMaximal) || proto.Size(dense) != sendLimit {
		t.Fatalf("receiver-local Add relay frame size = %d, want maximal %d",
			proto.Size(dense), sendLimit)
	}
	downstream := newReceiptProtocolWireServerWithNet(t, hlc.NodeID{0x36}, itemCount*2, provider.NetConfig{MaxRecvMsgBytes: recvLimit, MaxSendMsgBytes: sendLimit})
	stopBC := startDurableReceiptPumpWithApplier(
		t,
		ctx,
		"exact-boundary receipt Add Pump",
		downstream.config,
		downstream.runtime,
		downstream.server,
		newVerifiedReplicationPeer(t, follower.server),
		downstream.server.svc,
		nil,
	)
	defer stopBC()
	waitForDurableReceiptCut(t, ctx, "downstream Add at exact cap", downstream.server, downstream.runtime, cut, 5*time.Second)
	for _, edge := range exact.request.GetEdges() {
		response, err := downstream.raw.GetEdge(
			ctx,
			connect.NewRequest(&pb.GetEdgeRequest{
				Tail: edge.GetTail(), Head: edge.GetHead(),
			}),
		)
		if err != nil || response.Msg.GetEdge().GetWeight() != 1 {
			t.Fatalf("downstream Add edge %q = %+v, %v", edge.GetTail(), response, err)
		}
	}
}

type isolateReceiptOriginTransport struct {
	inner      http.RoundTripper
	originHost string
	pathSuffix string
	dropped    atomic.Bool
	isolated   atomic.Bool
}

func (t *isolateReceiptOriginTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.URL.Host == t.originHost && t.isolated.Load() {
		return nil, errors.New("injected isolated receipt origin")
	}
	response, err := t.inner.RoundTrip(request)
	if err != nil {
		return nil, err
	}
	if request.URL.Host == t.originHost &&
		strings.HasSuffix(request.URL.Path, t.pathSuffix) &&
		t.dropped.CompareAndSwap(false, true) {
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
		t.isolated.Store(true)
		return nil, errors.New("injected committed response loss and origin isolation")
	}
	return response, nil
}

func TestPublicEdgeDeleteReceipts_RealConnectWire(t *testing.T) {
	t.Run("response loss replay alignment intent and status", func(t *testing.T) {
		wire := newReceiptProtocolWireServer(t, hlc.NodeID{0x31}, 8)
		newCapability := receiptProtocolCapability(t, wire)

		present := &pb.EdgeKey{Tail: "present", Head: "edge"}
		protected := &pb.EdgeKey{Tail: "protected", Head: "edge"}
		receiptless := &pb.EdgeKey{Tail: "receiptless", Head: "edge"}
		putReceiptProtocolEdges(t, wire.raw, present, protected, receiptless)
		receiptlessResponse, err := wire.raw.DeleteEdge(
			context.Background(),
			connect.NewRequest(&pb.DeleteEdgeRequest{
				Tail: receiptless.GetTail(), Head: receiptless.GetHead(),
			}),
		)
		if err != nil || !receiptlessResponse.Msg.GetExisted() {
			t.Fatalf("context-free online DeleteEdge = %+v, %v", receiptlessResponse, err)
		}

		issued := time.UnixMilli(int64(newCapability.GetServerNowUnixMs())).Add(-time.Second)
		receiptContext := receiptProtocolContext(t, newCapability, 0x61, 2, issued)
		request := &pb.DeleteEdgesRequest{
			Edges: []*pb.EdgeKey{
				present,
				{Tail: "absent", Head: "edge"},
			},
			ReceiptContext: receiptContext,
		}
		baseClient := h2cClient()
		dropTransport := &dropFirstReceiptResponseTransport{
			inner: baseClient.Transport, pathSuffix: "/DeleteEdges",
		}
		dropClient := &http.Client{Transport: dropTransport}
		dropRaw := graphv1connect.NewLanternServiceClient(dropClient, wire.server.url)
		if _, err := dropRaw.DeleteEdges(
			context.Background(),
			connect.NewRequest(proto.Clone(request).(*pb.DeleteEdgesRequest)),
		); err == nil || !dropTransport.dropped.Load() {
			t.Fatalf("committed response loss = %v, dropped=%t", err, dropTransport.dropped.Load())
		}

		replay, err := wire.raw.DeleteEdges(
			context.Background(),
			connect.NewRequest(proto.Clone(request).(*pb.DeleteEdgesRequest)),
		)
		if err != nil || replay.Msg.GetDeleted() != 1 ||
			!reflect.DeepEqual(replay.Msg.GetExisted(), []bool{true, false}) {
			t.Fatalf("same-endpoint replay = %+v, %v", replay, err)
		}
		again, err := wire.raw.DeleteEdges(
			context.Background(),
			connect.NewRequest(proto.Clone(request).(*pb.DeleteEdgesRequest)),
		)
		if err != nil || !proto.Equal(replay.Msg, again.Msg) {
			t.Fatalf("exact duplicate response = %+v, %v, want %+v", again, err, replay)
		}

		statuses, err := wire.raw.GetReceiptStatuses(
			context.Background(),
			connect.NewRequest(&pb.GetReceiptStatusesRequest{
				OperationIds: receiptContext.GetOperationIds(),
			}),
		)
		if err != nil || len(statuses.Msg.GetStatuses()) != 2 ||
			!statuses.Msg.GetStatuses()[0].GetReceipt().GetOriginalResult().GetDeleteEdgeExisted() ||
			statuses.Msg.GetStatuses()[1].GetReceipt().GetOriginalResult().GetDeleteEdgeExisted() {
			t.Fatalf("confirmed mixed statuses = %+v, %v", statuses, err)
		}

		mismatch := proto.Clone(request).(*pb.DeleteEdgesRequest)
		mismatch.Edges[1] = protected
		if _, err := wire.raw.DeleteEdges(
			context.Background(),
			connect.NewRequest(mismatch),
		); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Fatalf("semantic-intent mismatch = %v, want InvalidArgument", err)
		}
		requireReceiptProtocolEdge(t, wire.raw, protected)

		malformed := &pb.DeleteEdgesRequest{
			Edges: []*pb.EdgeKey{
				protected,
				{Tail: "malformed", Head: "edge"},
			},
			ReceiptContext: receiptProtocolContext(t, newCapability, 0x63, 1, issued),
		}
		if _, err := wire.raw.DeleteEdges(
			context.Background(),
			connect.NewRequest(malformed),
		); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Fatalf("misaligned receipt context = %v, want InvalidArgument", err)
		}
		requireReceiptProtocolEdge(t, wire.raw, protected)

		mixed := proto.Clone(request).(*pb.DeleteEdgesRequest)
		mixed.Edges[1] = protected
		mixed.ReceiptContext.OperationIds[1] = receiptProtocolContext(
			t,
			newCapability,
			0x64,
			1,
			issued,
		).GetOperationIds()[0]
		if _, err := wire.raw.DeleteEdges(
			context.Background(),
			connect.NewRequest(mixed),
		); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Fatalf("mixed retained/fresh receipt context = %v, want InvalidArgument", err)
		}
		requireReceiptProtocolEdge(t, wire.raw, protected)

		expired := receiptProtocolContext(
			t,
			newCapability,
			0x62,
			1,
			issued.Add(-2*time.Hour),
		)
		expiredStatus, err := wire.raw.GetReceiptStatus(
			context.Background(),
			connect.NewRequest(&pb.GetReceiptStatusRequest{
				OperationId: expired.GetOperationIds()[0],
			}),
		)
		if err != nil ||
			expiredStatus.Msg.GetStatus().GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_NO_LONGER_PROVABLE ||
			expiredStatus.Msg.GetStatus().GetReceipt() != nil {
			t.Fatalf("expired status = %+v, %v", expiredStatus, err)
		}
	})

	t.Run("capacity rejects before graph mutation", func(t *testing.T) {
		wire := newReceiptProtocolWireServer(t, hlc.NodeID{0x32}, 1)
		capability := receiptProtocolCapability(t, wire)
		first := &pb.EdgeKey{Tail: "capacity-first", Head: "edge"}
		second := &pb.EdgeKey{Tail: "capacity-second", Head: "edge"}
		putReceiptProtocolEdges(t, wire.raw, first, second)
		issued := time.UnixMilli(int64(capability.GetServerNowUnixMs())).Add(-time.Second)
		if _, err := wire.raw.DeleteEdge(
			context.Background(),
			connect.NewRequest(&pb.DeleteEdgeRequest{
				Tail: first.GetTail(), Head: first.GetHead(),
				ReceiptContext: receiptProtocolContext(t, capability, 0x71, 1, issued),
			}),
		); err != nil {
			t.Fatal(err)
		}
		if _, err := wire.raw.DeleteEdge(
			context.Background(),
			connect.NewRequest(&pb.DeleteEdgeRequest{
				Tail: second.GetTail(), Head: second.GetHead(),
				ReceiptContext: receiptProtocolContext(t, capability, 0x72, 1, issued),
			}),
		); connect.CodeOf(err) != connect.CodeResourceExhausted {
			t.Fatalf("capacity rejection = %v, want ResourceExhausted", err)
		}
		requireReceiptProtocolEdge(t, wire.raw, second)
	})

	t.Run("unconverged endpoint observes without execution", func(t *testing.T) {
		origin := newReceiptProtocolWireServer(t, hlc.NodeID{0x41}, 8)
		other := newReceiptProtocolWireServer(t, hlc.NodeID{0x42}, 8)
		originCapability := receiptProtocolCapability(t, origin)
		operation := receiptProtocolContext(
			t,
			originCapability,
			0x81,
			1,
			time.UnixMilli(int64(originCapability.GetServerNowUnixMs())).Add(-time.Second),
		)
		protected := &pb.EdgeKey{Tail: "other-protected", Head: "edge"}
		putReceiptProtocolEdges(t, other.raw, protected)
		status, err := other.raw.GetReceiptStatus(
			context.Background(),
			connect.NewRequest(&pb.GetReceiptStatusRequest{
				OperationId: operation.GetOperationIds()[0],
			}),
		)
		if err != nil ||
			status.Msg.GetStatus().GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_NOT_YET_OBSERVED ||
			status.Msg.GetStatus().GetReceipt() != nil {
			t.Fatalf("unconverged status = %+v, %v", status, err)
		}
		if _, err := other.raw.DeleteEdge(
			context.Background(),
			connect.NewRequest(&pb.DeleteEdgeRequest{
				Tail: protected.GetTail(), Head: protected.GetHead(), ReceiptContext: operation,
			}),
		); connect.CodeOf(err) != connect.CodeFailedPrecondition {
			t.Fatalf("cross-endpoint execution = %v, want FailedPrecondition", err)
		}
		requireReceiptProtocolEdge(t, other.raw, protected)
	})

	t.Run("uncertified runtime fails closed", func(t *testing.T) {
		config := durableReceiptWireConfig(
			filepath.Join(t.TempDir(), "receipts.wal"),
			hlc.NodeID{0x50},
		)
		runtime, err := service.OpenReceiptDatabase(t.Context(), config, true)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = runtime.Close() })
		primary := runtime.Executor().WithTombstoneTTL(2 * time.Hour)
		replicationService := runtime.Replication()
		server := newConnectTestServer(t, primary, replicationService)
		raw := graphv1connect.NewLanternServiceClient(h2cClient(), server.url)

		capability, err := raw.GetReceiptCapability(
			context.Background(),
			connect.NewRequest(&pb.GetReceiptCapabilityRequest{}),
		)
		if err != nil || capability.Msg.GetEnabled() || capability.Msg.GetPolicy() != nil ||
			capability.Msg.GetEndpoint() != nil {
			t.Fatalf("uncertified capability = %+v, %v", capability, err)
		}
		protected := &pb.EdgeKey{Tail: "uncertified-protected", Head: "edge"}
		putReceiptProtocolEdges(t, raw, protected)
		if _, err := raw.DeleteEdge(
			context.Background(),
			connect.NewRequest(&pb.DeleteEdgeRequest{
				Tail: protected.GetTail(), Head: protected.GetHead(),
				ReceiptContext: &pb.MutationReceiptContext{},
			}),
		); connect.CodeOf(err) != connect.CodeFailedPrecondition {
			t.Fatalf("uncertified receipt mutation = %v, want FailedPrecondition", err)
		}
		requireReceiptProtocolEdge(t, raw, protected)
	})

	t.Run("faulted runtime fails closed", func(t *testing.T) {
		wire := newReceiptProtocolWireServer(t, hlc.NodeID{0x53}, 8)
		capability := receiptProtocolCapability(t, wire)
		protected := &pb.EdgeKey{Tail: "faulted-protected", Head: "edge"}
		putReceiptProtocolEdges(t, wire.raw, protected)
		receiptContext := receiptProtocolContext(
			t,
			capability,
			0x93,
			1,
			time.UnixMilli(int64(capability.GetServerNowUnixMs())).Add(-time.Second),
		)
		finish, err := wire.server.svc.BeginSnapshotInstall()
		if err != nil {
			t.Fatal(err)
		}
		finish(false)

		after, err := wire.raw.GetReceiptCapability(
			context.Background(),
			connect.NewRequest(&pb.GetReceiptCapabilityRequest{}),
		)
		if err != nil || after.Msg.GetEnabled() || after.Msg.GetPolicy() != nil ||
			after.Msg.GetEndpoint() != nil {
			t.Fatalf("faulted capability = %+v, %v", after, err)
		}
		if _, err := wire.raw.GetReceiptStatus(
			context.Background(),
			connect.NewRequest(&pb.GetReceiptStatusRequest{
				OperationId: receiptContext.GetOperationIds()[0],
			}),
		); connect.CodeOf(err) != connect.CodeInternal {
			t.Fatalf("faulted receipt status = %v, want Internal", err)
		}
		if _, err := wire.raw.DeleteEdge(
			context.Background(),
			connect.NewRequest(&pb.DeleteEdgeRequest{
				Tail: protected.GetTail(), Head: protected.GetHead(),
				ReceiptContext: receiptContext,
			}),
		); connect.CodeOf(err) != connect.CodeFailedPrecondition {
			t.Fatalf("faulted receipt mutation = %v, want FailedPrecondition", err)
		}
		if _, _, live := wire.runtime.GraphCache().GetEdgeDetail(
			protected.GetTail(),
			protected.GetHead(),
		); !live {
			t.Fatal("faulted receipt mutation changed graph")
		}
	})

	t.Run("unactivated and closed runtime fail closed", func(t *testing.T) {
		disabled := newUnactivatedReceiptProtocolWireServer(t, hlc.NodeID{0x51}, 8)
		capability, err := disabled.raw.GetReceiptCapability(
			context.Background(),
			connect.NewRequest(&pb.GetReceiptCapabilityRequest{}),
		)
		if err != nil || capability.Msg.GetEnabled() || capability.Msg.GetPolicy() != nil ||
			capability.Msg.GetEndpoint() != nil {
			t.Fatalf("unactivated capability = %+v, %v", capability, err)
		}
		id, err := mutationreceipt.NewID(
			disabled.config.Receipt.Epoch,
			time.Now().Add(-time.Second),
			[24]byte{0x91},
		)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := disabled.raw.GetReceiptStatus(
			context.Background(),
			connect.NewRequest(&pb.GetReceiptStatusRequest{OperationId: id.Bytes()}),
		); connect.CodeOf(err) != connect.CodeFailedPrecondition {
			t.Fatalf("unactivated status = %v, want FailedPrecondition", err)
		}

		closed := newReceiptProtocolWireServer(t, hlc.NodeID{0x52}, 8)
		closedCapability := receiptProtocolCapability(t, closed)
		protected := &pb.EdgeKey{Tail: "closed-protected", Head: "edge"}
		putReceiptProtocolEdges(t, closed.raw, protected)
		closedContext := receiptProtocolContext(
			t,
			closedCapability,
			0x92,
			1,
			time.UnixMilli(int64(closedCapability.GetServerNowUnixMs())).Add(-time.Second),
		)
		if err := closed.runtime.Close(); err != nil {
			t.Fatal(err)
		}
		capability, err = closed.raw.GetReceiptCapability(
			context.Background(),
			connect.NewRequest(&pb.GetReceiptCapabilityRequest{}),
		)
		if err != nil || capability.Msg.GetEnabled() || capability.Msg.GetPolicy() != nil ||
			capability.Msg.GetEndpoint() != nil {
			t.Fatalf("closed capability = %+v, %v", capability, err)
		}
		if _, err := closed.raw.DeleteEdge(
			context.Background(),
			connect.NewRequest(&pb.DeleteEdgeRequest{
				Tail: protected.GetTail(), Head: protected.GetHead(), ReceiptContext: closedContext,
			}),
		); connect.CodeOf(err) != connect.CodeFailedPrecondition {
			t.Fatalf("closed receipt mutation = %v, want FailedPrecondition", err)
		}
		if _, err := closed.raw.GetEdge(t.Context(), connect.NewRequest(&pb.GetEdgeRequest{Tail: protected.Tail, Head: protected.Head})); connect.CodeOf(err) != connect.CodeUnavailable {
			t.Fatalf("closed database read: %v", err)
		}
		reopened := openClusterRecoveryReceiptProtocolServer(t, closed.config)
		requireReceiptProtocolEdge(t, reopened.raw, protected)
	})
}

func TestPublicEdgeDeleteReceipts_ThreeReplicaPartitionAntiEntropy(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping three-replica public receipt acceptance")
	}
	a := newReceiptProtocolWireServer(t, hlc.NodeID{0xa1}, 16)
	b := newReceiptProtocolWireServer(t, hlc.NodeID{0xb2}, 16)
	c := newReceiptProtocolWireServer(t, hlc.NodeID{0xc3}, 16)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	aCapability := receiptProtocolCapability(t, a)
	bCapability := receiptProtocolCapability(t, b)
	cCapability := receiptProtocolCapability(t, c)
	for _, replica := range []struct {
		name       string
		capability *pb.GetReceiptCapabilityResponse
	}{
		{"B", bCapability},
		{"C", cCapability},
	} {
		if !proto.Equal(replica.capability.GetPolicy(), aCapability.GetPolicy()) {
			t.Fatalf("%s receipt policy differs from A: A=%+v %s=%+v",
				replica.name, aCapability.GetPolicy(), replica.name, replica.capability.GetPolicy())
		}
	}
	if proto.Equal(aCapability.GetEndpoint(), bCapability.GetEndpoint()) ||
		proto.Equal(aCapability.GetEndpoint(), cCapability.GetEndpoint()) ||
		proto.Equal(bCapability.GetEndpoint(), cCapability.GetEndpoint()) {
		t.Fatalf("replicas share a receipt endpoint identity: A=%+v B=%+v C=%+v",
			aCapability.GetEndpoint(), bCapability.GetEndpoint(), cCapability.GetEndpoint())
	}

	present := &pb.EdgeKey{Tail: "receipt-ha", Head: "present"}
	absent := &pb.EdgeKey{Tail: "receipt-ha", Head: "absent"}
	putReceiptProtocolEdges(t, a.raw, present)

	stopBA := startReceiptProtocolPump(t, ctx, "A->B public receipt tail", b, a)
	defer stopBA()
	stopCA := startReceiptProtocolPump(t, ctx, "A->C public receipt tail", c, a)
	defer stopCA()
	aOrigin := hex.EncodeToString(a.config.NodeID[:])
	seedCut := map[string]uint64{aOrigin: 1}
	requireExactReceiptCut(t, "B seeded", waitForReceiptProtocolCut(t, ctx, "B seeded", b, seedCut, 5*time.Second), seedCut)
	requireExactReceiptCut(t, "C seeded", waitForReceiptProtocolCut(t, ctx, "C seeded", c, seedCut, 5*time.Second), seedCut)
	requireSeededEdge := func(name string, wire receiptProtocolWireServer) {
		t.Helper()
		response, err := wire.raw.GetEdge(ctx, connect.NewRequest(&pb.GetEdgeRequest{
			Tail: present.GetTail(), Head: present.GetHead(),
		}))
		if err != nil || response.Msg.GetEdge().GetWeight() != 1 {
			t.Fatalf("%s seed edge = %+v, %v, want weight 1", name, response, err)
		}
	}
	requireSeededEdge("B", b)
	requireSeededEdge("C", c)

	stopCA()
	receiptContext := receiptProtocolContext(
		t, aCapability, 0xd4, 2,
		time.UnixMilli(int64(aCapability.GetServerNowUnixMs())).Add(-time.Second),
	)
	before := receiptProtocolStatuses(t, ctx, c, receiptContext.GetOperationIds())
	for i, status := range before {
		if status.GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_NOT_YET_OBSERVED ||
			status.GetReceipt() != nil {
			t.Fatalf("partitioned C status[%d] before commit = %+v, want NOT_YET_OBSERVED", i, status)
		}
	}

	deleted, err := a.raw.DeleteEdges(
		ctx,
		connect.NewRequest(&pb.DeleteEdgesRequest{
			Edges:          []*pb.EdgeKey{present, absent},
			ReceiptContext: receiptContext,
		}),
	)
	if err != nil || deleted.Msg.GetDeleted() != 1 ||
		!reflect.DeepEqual(deleted.Msg.GetExisted(), []bool{true, false}) {
		t.Fatalf("A mixed receipt DeleteEdges = %+v, %v", deleted, err)
	}

	deleteCut := map[string]uint64{aOrigin: 2}
	requireExactReceiptCut(t, "A committed", waitForReceiptProtocolCut(t, ctx, "A committed", a, deleteCut, 5*time.Second), deleteCut)
	requireExactReceiptCut(t, "B converged", waitForReceiptProtocolCut(t, ctx, "B converged", b, deleteCut, 5*time.Second), deleteCut)
	aStatuses := receiptProtocolStatuses(t, ctx, a, receiptContext.GetOperationIds())
	bStatuses := receiptProtocolStatuses(t, ctx, b, receiptContext.GetOperationIds())
	for _, replica := range []struct {
		name     string
		statuses []*pb.ReceiptStatus
	}{
		{"A", aStatuses},
		{"B", bStatuses},
	} {
		requireReceiptDeleteResults(
			t, replica.name, replica.statuses, receiptContext.GetOperationIds(), []bool{true, false},
		)
	}
	if !proto.Equal(&pb.GetReceiptStatusesResponse{Statuses: aStatuses}, &pb.GetReceiptStatusesResponse{Statuses: bStatuses}) {
		t.Fatalf("B statuses differ from A:\nA=%+v\nB=%+v", aStatuses, bStatuses)
	}
	requireDeletedEdges := func(name string, wire receiptProtocolWireServer) {
		t.Helper()
		for _, key := range []*pb.EdgeKey{present, absent} {
			_, err := wire.raw.GetEdge(ctx, connect.NewRequest(&pb.GetEdgeRequest{
				Tail: key.GetTail(), Head: key.GetHead(),
			}))
			if connect.CodeOf(err) != connect.CodeNotFound {
				t.Fatalf("%s GetEdge(%q, %q) = %v, want NotFound", name, key.GetTail(), key.GetHead(), err)
			}
		}
	}
	requireDeletedEdges("A", a)
	requireDeletedEdges("B", b)

	identityCtx, stopIdentity := context.WithTimeout(ctx, 2*time.Second)
	defer stopIdentity()
	identity, err := newReplicationRawClient(t, b.server.url).Subscribe(
		identityCtx,
		connect.NewRequest(&pb.SubscribeRequest{
			Projection:       pb.SubscribeProjection_SUBSCRIBE_PROJECTION_IDENTITY_ONLY,
			FromSeqPerOrigin: map[string]uint64{aOrigin: 2},
		}),
	)
	if err != nil {
		t.Fatalf("B identity-only Subscribe: %v", err)
	}
	defer func() { _ = identity.Close() }()
	if !identity.Receive() {
		t.Fatalf("B public receipt identity chunk: %v", identity.Err())
	}
	chunk := identity.Msg().GetIdentityChunk()
	// The absent live edge also commits a new tombstone, so CDC names both identities.
	if chunk == nil ||
		chunk.GetOperation() != pb.IdentityOperation_IDENTITY_OPERATION_DELETE_EDGE ||
		chunk.GetSeq() != 2 ||
		!bytes.Equal(chunk.GetOrigin(), a.config.NodeID[:]) ||
		chunk.GetChunkIndex() != 0 || chunk.GetFirstItemIndex() != 0 || !chunk.GetIsLast() ||
		len(chunk.GetVertexKeys()) != 0 || len(chunk.GetEdgeKeys()) != 2 ||
		!proto.Equal(chunk.GetEdgeKeys()[0], present) ||
		!proto.Equal(chunk.GetEdgeKeys()[1], absent) {
		t.Fatalf("B public receipt identity chunk = %+v, want both committed edge identities", identity.Msg())
	}
	stopIdentity()
	if err := identity.Close(); err != nil {
		t.Fatalf("close B identity stream: %v", err)
	}

	requireExactReceiptCut(t, "C partitioned", waitForReceiptProtocolCut(t, ctx, "C partitioned", c, seedCut, 5*time.Second), seedCut)
	partitioned := receiptProtocolStatuses(t, ctx, c, receiptContext.GetOperationIds())
	for i, status := range partitioned {
		if status.GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_NOT_YET_OBSERVED ||
			!bytes.Equal(status.GetOperationId(), receiptContext.GetOperationIds()[i]) ||
			status.GetReceipt() != nil {
			t.Fatalf("partitioned C status[%d] = %+v, want NOT_YET_OBSERVED", i, status)
		}
	}
	requireSeededEdge("C partitioned", c)

	stopCARepair := startReceiptProtocolAntiEntropy(t, ctx, "A->C public receipt repair", c, a)
	defer stopCARepair()
	requireExactReceiptCut(t, "C repaired", waitForReceiptProtocolCut(t, ctx, "C repaired", c, deleteCut, 5*time.Second), deleteCut)
	cStatuses := receiptProtocolStatuses(t, ctx, c, receiptContext.GetOperationIds())
	requireReceiptDeleteResults(t, "C", cStatuses, receiptContext.GetOperationIds(), []bool{true, false})
	if !proto.Equal(&pb.GetReceiptStatusesResponse{Statuses: aStatuses}, &pb.GetReceiptStatusesResponse{Statuses: cStatuses}) {
		t.Fatalf("C statuses differ from A after repair:\nA=%+v\nC=%+v", aStatuses, cStatuses)
	}
	requireDeletedEdges("C", c)
}

func TestPublicEdgeDeleteReceipts_ThreeReplicaRelayAfterOriginDisconnect(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping three-replica public receipt relay")
	}
	a := newReceiptProtocolWireServer(t, hlc.NodeID{0xd1}, 16)
	b := newReceiptProtocolWireServer(t, hlc.NodeID{0xd2}, 16)
	c := newReceiptProtocolWireServer(t, hlc.NodeID{0xd3}, 16)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	capability := receiptProtocolCapability(t, a)
	present := &pb.EdgeKey{Tail: "receipt-relay", Head: "present"}
	absent := &pb.EdgeKey{Tail: "receipt-relay", Head: "absent"}
	putReceiptProtocolEdges(t, a.raw, present)
	stopBA := startReceiptProtocolPump(t, ctx, "A->B public receipt relay", b, a)
	defer stopBA()
	stopCA := startReceiptProtocolPump(t, ctx, "A->C public receipt seed", c, a)
	defer stopCA()
	aOrigin := hex.EncodeToString(a.config.NodeID[:])
	seedCut := map[string]uint64{aOrigin: 1}
	requireExactReceiptCut(t, "B relay seed", waitForReceiptProtocolCut(t, ctx, "B relay seed", b, seedCut, 5*time.Second), seedCut)
	requireExactReceiptCut(t, "C relay seed", waitForReceiptProtocolCut(t, ctx, "C relay seed", c, seedCut, 5*time.Second), seedCut)
	requireCSeed := func(name string) {
		t.Helper()
		response, err := c.raw.GetEdge(ctx, connect.NewRequest(&pb.GetEdgeRequest{
			Tail: present.GetTail(), Head: present.GetHead(),
		}))
		if err != nil || response.Msg.GetEdge().GetWeight() != 1 {
			t.Fatalf("%s C edge = %+v, %v, want weight 1", name, response, err)
		}
	}
	requireCSeed("before partition")

	stopCA()
	receiptContext := receiptProtocolContext(
		t, capability, 0xe1, 2,
		time.UnixMilli(int64(capability.GetServerNowUnixMs())).Add(-time.Second),
	)
	deleted, err := a.raw.DeleteEdges(ctx, connect.NewRequest(&pb.DeleteEdgesRequest{
		Edges: []*pb.EdgeKey{present, absent}, ReceiptContext: receiptContext,
	}))
	if err != nil || deleted.Msg.GetDeleted() != 1 ||
		!reflect.DeepEqual(deleted.Msg.GetExisted(), []bool{true, false}) {
		t.Fatalf("A relay DeleteEdges = %+v, %v, want [true false]", deleted, err)
	}

	deleteCut := map[string]uint64{aOrigin: 2}
	requireExactReceiptCut(t, "B relay confirmed", waitForReceiptProtocolCut(t, ctx, "B relay confirmed", b, deleteCut, 5*time.Second), deleteCut)
	aStatuses := receiptProtocolStatuses(t, ctx, a, receiptContext.GetOperationIds())
	bStatuses := receiptProtocolStatuses(t, ctx, b, receiptContext.GetOperationIds())
	requireReceiptDeleteResults(t, "A relay", aStatuses, receiptContext.GetOperationIds(), []bool{true, false})
	requireReceiptDeleteResults(t, "B relay", bStatuses, receiptContext.GetOperationIds(), []bool{true, false})
	if !proto.Equal(&pb.GetReceiptStatusesResponse{Statuses: aStatuses}, &pb.GetReceiptStatusesResponse{Statuses: bStatuses}) {
		t.Fatalf("B relay statuses differ from A:\nA=%+v\nB=%+v", aStatuses, bStatuses)
	}
	stopBA()
	requireExactReceiptCut(t, "C relay partitioned", waitForReceiptProtocolCut(t, ctx, "C relay partitioned", c, seedCut, 5*time.Second), seedCut)
	for i, status := range receiptProtocolStatuses(t, ctx, c, receiptContext.GetOperationIds()) {
		if status.GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_NOT_YET_OBSERVED ||
			!bytes.Equal(status.GetOperationId(), receiptContext.GetOperationIds()[i]) ||
			status.GetReceipt() != nil {
			t.Fatalf("partitioned C relay status[%d] = %+v, want NOT_YET_OBSERVED", i, status)
		}
	}
	requireCSeed("while partitioned")

	a.server.srv.Close()
	func() {
		relayCtx, stopRelay := context.WithTimeout(ctx, 5*time.Second)
		defer stopRelay()
		stream, err := newReplicationRawClient(t, b.server.url).Subscribe(
			relayCtx,
			connect.NewRequest(&pb.SubscribeRequest{
				FromSeqPerOrigin:       map[string]uint64{aOrigin: 2},
				AcceptReceiptEnvelopes: true,
			}),
		)
		if err != nil {
			t.Fatalf("B relay Subscribe after A disconnect: %v", err)
		}
		defer func() {
			if err := stream.Close(); err != nil {
				t.Errorf("close B relay stream: %v", err)
			}
		}()
		if !stream.Receive() {
			t.Fatalf("B relay Subscribe frame: %v", stream.Err())
		}
		mutation := stream.Msg().GetMutation()
		if mutation == nil || mutation.GetSeq() != 2 ||
			!bytes.Equal(mutation.GetOrigin(), a.config.NodeID[:]) ||
			mutation.GetOp().GetDeleteEdges() != nil {
			t.Fatalf("B did not relay A-origin receipt mutation: %+v", stream.Msg())
		}
		call := mutation.GetOp().GetReplicatedReceiptEdgeDelete()
		if call == nil || len(call.GetItems()) != 2 {
			t.Fatalf("B relay lost receipt envelope: %+v", mutation)
		}
		for i, key := range []*pb.EdgeKey{present, absent} {
			item := call.GetItems()[i]
			result, ok := item.GetReceipt().GetOriginalResult().GetResult().(*pb.ReceiptResult_DeleteEdgeExisted)
			if !proto.Equal(item.GetKey(), key) ||
				!bytes.Equal(item.GetReceipt().GetOperationId(), receiptContext.GetOperationIds()[i]) ||
				!ok || result.DeleteEdgeExisted != (i == 0) {
				t.Fatalf("B relay item[%d] = %+v, want original result %t", i, item, i == 0)
			}
		}
	}()

	stopCB := startReceiptProtocolPump(t, ctx, "B->C public receipt relay", c, b)
	defer stopCB()
	requireExactReceiptCut(t, "C relay recovered", waitForReceiptProtocolCut(t, ctx, "C relay recovered", c, deleteCut, 5*time.Second), deleteCut)
	cStatuses := receiptProtocolStatuses(t, ctx, c, receiptContext.GetOperationIds())
	requireReceiptDeleteResults(t, "C relay", cStatuses, receiptContext.GetOperationIds(), []bool{true, false})
	if !proto.Equal(&pb.GetReceiptStatusesResponse{Statuses: aStatuses}, &pb.GetReceiptStatusesResponse{Statuses: cStatuses}) {
		t.Fatalf("C relay statuses differ from A:\nA=%+v\nC=%+v", aStatuses, cStatuses)
	}
	for _, replica := range []struct {
		name string
		wire receiptProtocolWireServer
	}{
		{"B", b},
		{"C", c},
	} {
		for _, key := range []*pb.EdgeKey{present, absent} {
			_, err := replica.wire.raw.GetEdge(ctx, connect.NewRequest(&pb.GetEdgeRequest{
				Tail: key.GetTail(), Head: key.GetHead(),
			}))
			if connect.CodeOf(err) != connect.CodeNotFound {
				t.Fatalf("%s GetEdge(%q, %q) = %v, want NotFound",
					replica.name, key.GetTail(), key.GetHead(), err)
			}
		}
	}
}

func TestPublicVertexReceipts_RealConnectWire(t *testing.T) {
	t.Run("mixed Put replay status conflicts and singular forwarding", func(t *testing.T) {
		wire := newReceiptProtocolWireServer(t, hlc.NodeID{0x33}, 16)
		capability := receiptProtocolCapability(t, wire)
		if !reflect.DeepEqual(capability.GetSupportedMutations(), []pb.ReceiptMutationKind{
			pb.ReceiptMutationKind_RECEIPT_MUTATION_KIND_PUT_VERTEX,
			pb.ReceiptMutationKind_RECEIPT_MUTATION_KIND_DELETE_VERTEX,
			pb.ReceiptMutationKind_RECEIPT_MUTATION_KIND_DELETE_EDGE,
			pb.ReceiptMutationKind_RECEIPT_MUTATION_KIND_ADD_EDGE,
			pb.ReceiptMutationKind_RECEIPT_MUTATION_KIND_DELETE_EDGE_CONTRIBUTION,
			pb.ReceiptMutationKind_RECEIPT_MUTATION_KIND_CREATE_EDGE,
		}) {
			t.Fatalf("supported receipt mutations = %v", capability.GetSupportedMutations())
		}
		if _, err := wire.raw.PutVertex(
			context.Background(),
			connect.NewRequest(&pb.PutVertexRequest{
				Vertex: &pb.Vertex{
					Key:   "existing",
					Value: &pb.Vertex_String_{String_: "old"},
				},
			}),
		); err != nil {
			t.Fatal(err)
		}

		issued := time.UnixMilli(int64(capability.GetServerNowUnixMs())).Add(-time.Second)
		receiptContext := receiptProtocolContext(t, capability, 0xa1, 3, issued)
		request := &pb.PutVerticesRequest{
			Vertices: []*pb.Vertex{
				{Key: "permanent", Value: &pb.Vertex_String_{String_: "live"}},
				{Key: "existing", Value: &pb.Vertex_String_{String_: "blocked"}},
				{
					Key: "expired", Value: &pb.Vertex_String_{String_: "dead"},
					Expiration: timestamppb.New(time.Now().Add(-time.Minute)),
				},
			},
			IfAbsent: true, ReceiptContext: receiptContext,
		}
		dropTransport := &dropFirstReceiptResponseTransport{
			inner: h2cClient().Transport, pathSuffix: "/PutVertices",
		}
		dropRaw := graphv1connect.NewLanternServiceClient(
			&http.Client{Transport: dropTransport},
			wire.server.url,
		)
		if _, err := dropRaw.PutVertices(
			context.Background(),
			connect.NewRequest(proto.Clone(request).(*pb.PutVerticesRequest)),
		); err == nil || !dropTransport.dropped.Load() {
			t.Fatalf("committed Put response loss = %v, dropped=%t", err, dropTransport.dropped.Load())
		}

		want := []pb.PutOutcome{
			pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE,
			pb.PutOutcome_PUT_OUTCOME_CONDITION_NOT_MET,
			pb.PutOutcome_PUT_OUTCOME_EXPIRED,
		}
		replay, err := wire.raw.PutVertices(
			context.Background(),
			connect.NewRequest(proto.Clone(request).(*pb.PutVerticesRequest)),
		)
		if err != nil || !reflect.DeepEqual(replay.Msg.GetOutcomes(), want) {
			t.Fatalf("same-endpoint Put replay = (%+v, %v), want %v", replay, err, want)
		}
		permanent, err := wire.raw.GetVertex(
			context.Background(),
			connect.NewRequest(&pb.GetVertexRequest{Key: "permanent"}),
		)
		if err != nil || permanent.Msg.GetVertex().GetString_() != "live" ||
			permanent.Msg.GetVertex().GetExpiration() != nil {
			t.Fatalf("permanent Put projection = (%+v, %v)", permanent, err)
		}
		statuses, err := wire.raw.GetReceiptStatuses(
			context.Background(),
			connect.NewRequest(&pb.GetReceiptStatusesRequest{
				OperationIds: receiptContext.GetOperationIds(),
			}),
		)
		if err != nil || len(statuses.Msg.GetStatuses()) != len(want) {
			t.Fatalf("Put statuses = (%+v, %v)", statuses, err)
		}
		for i, status := range statuses.Msg.GetStatuses() {
			if status.GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED ||
				status.GetReceipt().GetOriginalResult().GetPutVertexOutcome() != want[i] {
				t.Fatalf("Put status[%d] = %+v, want %v", i, status, want[i])
			}
		}

		changedIntent := proto.Clone(request).(*pb.PutVerticesRequest)
		changedIntent.Vertices[0].Value = &pb.Vertex_String_{String_: "changed"}
		if _, err := wire.raw.PutVertices(
			context.Background(),
			connect.NewRequest(changedIntent),
		); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Fatalf("changed Put intent = %v, want InvalidArgument", err)
		}
		changedGroup := proto.Clone(request).(*pb.PutVerticesRequest)
		changedGroup.ReceiptContext.LogicalCallId[0]++
		if _, err := wire.raw.PutVertices(
			context.Background(),
			connect.NewRequest(changedGroup),
		); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Fatalf("changed Put group = %v, want InvalidArgument", err)
		}
		duplicate := receiptProtocolContext(t, capability, 0xa2, 2, issued)
		duplicate.OperationIds[1] = append([]byte(nil), duplicate.OperationIds[0]...)
		if _, err := wire.raw.PutVertices(
			context.Background(),
			connect.NewRequest(&pb.PutVerticesRequest{
				Vertices:       []*pb.Vertex{{Key: "duplicate-a"}, {Key: "duplicate-b"}},
				ReceiptContext: duplicate,
			}),
		); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Fatalf("duplicate Put IDs = %v, want InvalidArgument", err)
		}

		singularPutContext := receiptProtocolContext(t, capability, 0xa3, 1, issued)
		singularPut, err := wire.raw.PutVertex(
			context.Background(),
			connect.NewRequest(&pb.PutVertexRequest{
				Vertex: &pb.Vertex{
					Key:   "singular-permanent",
					Value: &pb.Vertex_String_{String_: "singular"},
				},
				ReceiptContext: singularPutContext,
			}),
		)
		if err != nil ||
			singularPut.Msg.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
			t.Fatalf("singular receipt Put = (%+v, %v)", singularPut, err)
		}

		singularDeleteContext := receiptProtocolContext(t, capability, 0xa4, 1, issued)
		singularDelete, err := wire.raw.DeleteVertex(
			context.Background(),
			connect.NewRequest(&pb.DeleteVertexRequest{
				Key: "absent", ReceiptContext: singularDeleteContext,
			}),
		)
		if err != nil || singularDelete.Msg.GetExisted() {
			t.Fatalf("singular absent receipt Delete = (%+v, %v)", singularDelete, err)
		}
		deleteStatus, err := wire.raw.GetReceiptStatus(
			context.Background(),
			connect.NewRequest(&pb.GetReceiptStatusRequest{
				OperationId: singularDeleteContext.GetOperationIds()[0],
			}),
		)
		if err != nil ||
			deleteStatus.Msg.GetStatus().GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED ||
			deleteStatus.Msg.GetStatus().GetReceipt().GetOriginalResult().GetDeleteVertexExisted() {
			t.Fatalf("singular absent Delete status = (%+v, %v)", deleteStatus, err)
		}
		if _, ok := deleteStatus.Msg.GetStatus().GetReceipt().GetOriginalResult().GetResult().(*pb.ReceiptResult_DeleteVertexExisted); !ok {
			t.Fatalf("singular absent Delete status missing result arm = %+v", deleteStatus)
		}

		for _, key := range []string{"delete-present-a", "delete-present-b"} {
			if _, err := wire.raw.PutVertex(
				context.Background(),
				connect.NewRequest(&pb.PutVertexRequest{
					Vertex: &pb.Vertex{
						Key: key, Value: &pb.Vertex_String_{String_: key},
					},
				}),
			); err != nil {
				t.Fatal(err)
			}
		}
		deleteContext := receiptProtocolContext(t, capability, 0xa5, 3, issued)
		deleteRequest := &pb.DeleteVerticesRequest{
			Keys:           []string{"delete-present-a", "delete-absent", "delete-present-b"},
			ReceiptContext: deleteContext,
		}
		deleteDropTransport := &dropFirstReceiptResponseTransport{
			inner: h2cClient().Transport, pathSuffix: "/DeleteVertices",
		}
		deleteDropRaw := graphv1connect.NewLanternServiceClient(
			&http.Client{Transport: deleteDropTransport},
			wire.server.url,
		)
		if _, err := deleteDropRaw.DeleteVertices(
			context.Background(),
			connect.NewRequest(proto.Clone(deleteRequest).(*pb.DeleteVerticesRequest)),
		); err == nil || !deleteDropTransport.dropped.Load() {
			t.Fatalf("committed Delete response loss = %v, dropped=%t",
				err, deleteDropTransport.dropped.Load())
		}
		deleteReplay, err := wire.raw.DeleteVertices(
			context.Background(),
			connect.NewRequest(proto.Clone(deleteRequest).(*pb.DeleteVerticesRequest)),
		)
		wantDelete := []bool{true, false, true}
		if err != nil || deleteReplay.Msg.GetDeleted() != 2 ||
			!reflect.DeepEqual(deleteReplay.Msg.GetExisted(), wantDelete) {
			t.Fatalf("same-endpoint Delete replay = (%+v, %v), want %v",
				deleteReplay, err, wantDelete)
		}
		deleteStatuses, err := wire.raw.GetReceiptStatuses(
			context.Background(),
			connect.NewRequest(&pb.GetReceiptStatusesRequest{
				OperationIds: deleteContext.GetOperationIds(),
			}),
		)
		if err != nil || len(deleteStatuses.Msg.GetStatuses()) != len(wantDelete) {
			t.Fatalf("Delete statuses = (%+v, %v)", deleteStatuses, err)
		}
		for i, status := range deleteStatuses.Msg.GetStatuses() {
			result := status.GetReceipt().GetOriginalResult()
			_, hasDeleteResult := result.GetResult().(*pb.ReceiptResult_DeleteVertexExisted)
			if status.GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED ||
				!hasDeleteResult || result.GetDeleteVertexExisted() != wantDelete[i] {
				t.Fatalf("Delete status[%d] = %+v, want %t", i, status, wantDelete[i])
			}
		}
		changedDelete := proto.Clone(deleteRequest).(*pb.DeleteVerticesRequest)
		changedDelete.Keys[1] = "changed-absent"
		if _, err := wire.raw.DeleteVertices(
			context.Background(),
			connect.NewRequest(changedDelete),
		); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Fatalf("changed Delete intent = %v, want InvalidArgument", err)
		}
	})

	t.Run("Store capacity rejects Put before graph mutation", func(t *testing.T) {
		wire := newReceiptProtocolWireServer(t, hlc.NodeID{0x34}, 1)
		capability := receiptProtocolCapability(t, wire)
		receiptContext := receiptProtocolContext(
			t,
			capability,
			0xb1,
			2,
			time.UnixMilli(int64(capability.GetServerNowUnixMs())).Add(-time.Second),
		)
		if _, err := wire.raw.PutVertices(
			context.Background(),
			connect.NewRequest(&pb.PutVerticesRequest{
				Vertices:       []*pb.Vertex{{Key: "capacity-a"}, {Key: "capacity-b"}},
				ReceiptContext: receiptContext,
			}),
		); connect.CodeOf(err) != connect.CodeResourceExhausted {
			t.Fatalf("Vertex Put capacity = %v, want ResourceExhausted", err)
		}
		if stats := wire.runtime.ReceiptStats(); stats.Entries != 0 {
			t.Fatalf("capacity rejection changed receipt Store: %+v", stats)
		}
		for _, key := range []string{"capacity-a", "capacity-b"} {
			if _, err := wire.raw.GetVertex(
				context.Background(),
				connect.NewRequest(&pb.GetVertexRequest{Key: key}),
			); connect.CodeOf(err) != connect.CodeNotFound {
				t.Fatalf("capacity rejection GetVertex(%q) = %v, want NotFound", key, err)
			}
		}
	})
}

func TestGoSDKPublicVertexReceipts_RealConnectWire(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	wire := newReceiptProtocolWireServer(t, hlc.NodeID{0xc1}, 32)
	sdk, err := client.NewLantern(
		wire.server.url,
		client.WithHTTPClient(h2cClient()),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sdk.Close() })

	if _, err := sdk.PutVertex(
		ctx,
		"sdk-put-existing",
		"old",
		0,
	); err != nil {
		t.Fatal(err)
	}
	capability, err := sdk.GetReceiptCapability(ctx)
	if err != nil {
		t.Fatal(err)
	}
	putContext, err := sdk.NewReceiptContext(
		capability,
		client.ReceiptMutationPutVertex,
		2,
	)
	if err != nil {
		t.Fatal(err)
	}
	putDropTransport := &dropFirstReceiptResponseTransport{
		inner:      h2cClient().Transport,
		pathSuffix: "/PutVertices",
	}
	putSDK, err := client.NewLantern(
		wire.server.url,
		client.WithHTTPClient(&http.Client{Transport: putDropTransport}),
		client.WithRetry(client.RetryPolicy{
			MaxAttempts: 2,
			BaseDelay:   time.Nanosecond,
			MaxDelay:    time.Nanosecond,
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = putSDK.Close() })
	putResults, err := putSDK.PutVerticesIfAbsentWithReceipt(
		ctx,
		[]client.VertexInput{
			{Key: "sdk-put-existing", Value: "blocked"},
			{Key: "sdk-put-new", Value: "new"},
		},
		putContext,
	)
	if err != nil || !putDropTransport.dropped.Load() ||
		len(putResults) != 2 ||
		putResults[0].Outcome != client.PutOutcomeConditionNotMet ||
		putResults[1].Outcome != client.PutOutcomeAppliedAndLive {
		t.Fatalf(
			"SDK Put replay = (%+v, %v), dropped=%t",
			putResults,
			err,
			putDropTransport.dropped.Load(),
		)
	}
	putStatuses, err := sdk.GetReceiptStatuses(
		ctx,
		putContext.OperationIDs,
	)
	if err != nil || len(putStatuses) != 2 {
		t.Fatalf("SDK Put statuses = (%+v, %v)", putStatuses, err)
	}
	for i, status := range putStatuses {
		if status.State != client.ReceiptConfirmed || status.Receipt == nil {
			t.Fatalf("SDK Put status[%d] = %+v", i, status)
		}
		result, ok := status.Receipt.OriginalResult.(client.ReceiptPutVertexResult)
		if !ok || result.Outcome != putResults[i].Outcome {
			t.Fatalf("SDK Put status[%d] = %+v", i, status)
		}
	}

	for _, key := range []string{"sdk-delete-a", "sdk-delete-b"} {
		if _, err := sdk.PutVertex(ctx, key, key, 0); err != nil {
			t.Fatal(err)
		}
	}
	deleteContext, err := sdk.NewReceiptContext(
		capability,
		client.ReceiptMutationDeleteVertex,
		3,
	)
	if err != nil {
		t.Fatal(err)
	}
	deleteDropTransport := &dropFirstReceiptResponseTransport{
		inner:      h2cClient().Transport,
		pathSuffix: "/DeleteVertices",
	}
	deleteSDK, err := client.NewLantern(
		wire.server.url,
		client.WithHTTPClient(&http.Client{Transport: deleteDropTransport}),
		client.WithRetry(client.RetryPolicy{
			MaxAttempts: 2,
			BaseDelay:   time.Nanosecond,
			MaxDelay:    time.Nanosecond,
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = deleteSDK.Close() })
	deleteResults, err := deleteSDK.DeleteVerticesWithReceipt(
		ctx,
		[]string{"sdk-delete-a", "sdk-delete-missing", "sdk-delete-b"},
		deleteContext,
	)
	wantExisted := []bool{true, false, true}
	if err != nil || !deleteDropTransport.dropped.Load() ||
		len(deleteResults) != len(wantExisted) {
		t.Fatalf(
			"SDK Delete replay = (%+v, %v), dropped=%t",
			deleteResults,
			err,
			deleteDropTransport.dropped.Load(),
		)
	}
	for i, result := range deleteResults {
		if result.Existed != wantExisted[i] ||
			result.OperationID != deleteContext.OperationIDs[i] {
			t.Fatalf("SDK Delete result[%d] = %+v", i, result)
		}
	}
	deleteStatuses, err := sdk.GetReceiptStatuses(
		ctx,
		deleteContext.OperationIDs,
	)
	if err != nil || len(deleteStatuses) != len(wantExisted) {
		t.Fatalf("SDK Delete statuses = (%+v, %v)", deleteStatuses, err)
	}
	for i, status := range deleteStatuses {
		if status.State != client.ReceiptConfirmed || status.Receipt == nil {
			t.Fatalf("SDK Delete status[%d] = %+v", i, status)
		}
		result, ok := status.Receipt.OriginalResult.(client.ReceiptDeleteVertexResult)
		if !ok || result.Existed != wantExisted[i] {
			t.Fatalf("SDK Delete status[%d] = %+v", i, status)
		}
	}

	edgeRefs := []client.EdgeRef{
		{Tail: "sdk-edge-delete-a", Head: "sdk-edge-delete-head"},
		{Tail: "sdk-edge-delete-missing", Head: "sdk-edge-delete-head"},
		{Tail: "sdk-edge-delete-b", Head: "sdk-edge-delete-head"},
	}
	for _, ref := range []client.EdgeRef{edgeRefs[0], edgeRefs[2]} {
		if _, err := sdk.PutEdge(
			ctx,
			ref.Tail,
			ref.Head,
			1,
			time.Hour,
		); err != nil {
			t.Fatal(err)
		}
	}
	edgeDeleteContext, err := sdk.NewReceiptContext(
		capability,
		client.ReceiptMutationDeleteEdge,
		len(edgeRefs),
	)
	if err != nil {
		t.Fatal(err)
	}
	edgeDeleteDropTransport := &dropFirstReceiptResponseTransport{
		inner:      h2cClient().Transport,
		pathSuffix: "/DeleteEdges",
	}
	edgeDeleteSDK, err := client.NewLantern(
		wire.server.url,
		client.WithHTTPClient(&http.Client{Transport: edgeDeleteDropTransport}),
		client.WithRetry(client.RetryPolicy{
			MaxAttempts: 2,
			BaseDelay:   time.Nanosecond,
			MaxDelay:    time.Nanosecond,
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = edgeDeleteSDK.Close() })
	edgeDeleteResults, err := edgeDeleteSDK.DeleteEdgesWithReceipt(
		ctx,
		edgeRefs,
		edgeDeleteContext,
	)
	wantEdgeExisted := []bool{true, false, true}
	if err != nil || !edgeDeleteDropTransport.dropped.Load() ||
		len(edgeDeleteResults) != len(wantEdgeExisted) {
		t.Fatalf(
			"SDK Edge Delete replay = (%+v, %v), dropped=%t",
			edgeDeleteResults,
			err,
			edgeDeleteDropTransport.dropped.Load(),
		)
	}
	for i, result := range edgeDeleteResults {
		if result.Edge != edgeRefs[i] ||
			result.OperationID != edgeDeleteContext.OperationIDs[i] ||
			result.Existed != wantEdgeExisted[i] {
			t.Fatalf("SDK Edge Delete result[%d] = %+v", i, result)
		}
	}
	edgeDeleteStatuses, err := sdk.GetReceiptStatuses(
		ctx,
		edgeDeleteContext.OperationIDs,
	)
	if err != nil || len(edgeDeleteStatuses) != len(wantEdgeExisted) {
		t.Fatalf("SDK Edge Delete statuses = (%+v, %v)", edgeDeleteStatuses, err)
	}
	for i, status := range edgeDeleteStatuses {
		if status.State != client.ReceiptConfirmed || status.Receipt == nil ||
			status.OperationID != edgeDeleteContext.OperationIDs[i] ||
			status.Receipt.ItemIndex != uint32(i) ||
			status.Receipt.ItemCount != uint32(len(wantEdgeExisted)) {
			t.Fatalf("SDK Edge Delete status[%d] = %+v", i, status)
		}
		result, ok := status.Receipt.OriginalResult.(client.ReceiptDeleteEdgeResult)
		if !ok || result.Existed != wantEdgeExisted[i] {
			t.Fatalf("SDK Edge Delete status[%d] = %+v", i, status)
		}
	}

	singularEdge := client.EdgeRef{
		Tail: "sdk-edge-delete-singular",
		Head: "sdk-edge-delete-head",
	}
	if _, err := sdk.PutEdge(
		ctx,
		singularEdge.Tail,
		singularEdge.Head,
		1,
		time.Hour,
	); err != nil {
		t.Fatal(err)
	}
	singularEdgeContext, err := sdk.NewReceiptContext(
		capability,
		client.ReceiptMutationDeleteEdge,
		1,
	)
	if err != nil {
		t.Fatal(err)
	}
	singularEdgeResult, err := sdk.DeleteEdgeWithReceipt(
		ctx,
		singularEdge.Tail,
		singularEdge.Head,
		singularEdgeContext,
	)
	if err != nil ||
		singularEdgeResult.Edge != singularEdge ||
		singularEdgeResult.OperationID != singularEdgeContext.OperationIDs[0] ||
		!singularEdgeResult.Existed {
		t.Fatalf("SDK singular Edge Delete = (%+v, %v)", singularEdgeResult, err)
	}
	singularEdgeStatus, err := sdk.GetReceiptStatus(
		ctx,
		singularEdgeContext.OperationIDs[0],
	)
	if err != nil ||
		singularEdgeStatus.State != client.ReceiptConfirmed ||
		singularEdgeStatus.Receipt == nil ||
		singularEdgeStatus.OperationID != singularEdgeContext.OperationIDs[0] ||
		singularEdgeStatus.Receipt.ItemIndex != 0 ||
		singularEdgeStatus.Receipt.ItemCount != 1 {
		t.Fatalf("SDK singular Edge Delete status = (%+v, %v)", singularEdgeStatus, err)
	}
	singularEdgeOriginal, ok := singularEdgeStatus.Receipt.OriginalResult.(client.ReceiptDeleteEdgeResult)
	if !ok || !singularEdgeOriginal.Existed {
		t.Fatalf("SDK singular Edge Delete status = %+v", singularEdgeStatus)
	}

	t.Run("Edge Add response-loss replay and exact results", func(t *testing.T) {
		addContext, err := sdk.NewReceiptContext(
			capability,
			client.ReceiptMutationAddEdge,
			2,
		)
		if err != nil {
			t.Fatal(err)
		}
		addContribA, err := sdk.NewContribID()
		if err != nil {
			t.Fatal(err)
		}
		addContribB, err := sdk.NewContribID()
		if err != nil {
			t.Fatal(err)
		}
		addInputs := []client.EdgeAddReceiptInput{
			{
				Edge: client.EdgeInput{
					Tail: "sdk-edge-add", Head: "sdk-edge-add-head", Weight: 2,
					Expiration: time.Now().Add(time.Hour),
				},
				ContribID: addContribA,
			},
			{
				Edge: client.EdgeInput{
					Tail: "sdk-edge-add", Head: "sdk-edge-add-head", Weight: 3,
					Expiration: time.Now().Add(time.Hour),
				},
				ContribID: addContribB,
			},
		}
		addDropTransport := &dropFirstReceiptResponseTransport{
			inner:      h2cClient().Transport,
			pathSuffix: "/AddEdges",
		}
		addSDK, err := client.NewLantern(
			wire.server.url,
			client.WithHTTPClient(&http.Client{Transport: addDropTransport}),
			client.WithRetry(client.RetryPolicy{
				MaxAttempts: 2,
				BaseDelay:   time.Nanosecond,
				MaxDelay:    time.Nanosecond,
			}),
		)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = addSDK.Close() })
		addResults, err := addSDK.AddEdgesWithReceipt(ctx, addInputs, addContext)
		wantAddWeights := []float32{2, 5}
		if err != nil || !addDropTransport.dropped.Load() ||
			len(addResults) != len(wantAddWeights) {
			t.Fatalf(
				"SDK Add replay = (%+v, %v), dropped=%t",
				addResults,
				err,
				addDropTransport.dropped.Load(),
			)
		}
		for i, result := range addResults {
			if result.Edge != (client.EdgeRef{
				Tail: addInputs[i].Edge.Tail,
				Head: addInputs[i].Edge.Head,
			}) ||
				result.ContribID != addInputs[i].ContribID ||
				result.OperationID != addContext.OperationIDs[i] ||
				result.EffectiveWeight != wantAddWeights[i] {
				t.Fatalf("SDK Add result[%d] = %+v", i, result)
			}
		}
		addStatuses, err := sdk.GetReceiptStatuses(ctx, addContext.OperationIDs)
		if err != nil || len(addStatuses) != len(wantAddWeights) {
			t.Fatalf("SDK Add statuses = (%+v, %v)", addStatuses, err)
		}
		for i, status := range addStatuses {
			if status.State != client.ReceiptConfirmed || status.Receipt == nil ||
				status.OperationID != addContext.OperationIDs[i] ||
				status.Receipt.ItemIndex != uint32(i) ||
				status.Receipt.ItemCount != uint32(len(wantAddWeights)) {
				t.Fatalf("SDK Add status[%d] = %+v", i, status)
			}
			result, ok := status.Receipt.OriginalResult.(client.ReceiptAddEdgeResult)
			if !ok || result.EffectiveWeight != wantAddWeights[i] {
				t.Fatalf("SDK Add status[%d] = %+v", i, status)
			}
		}
		changedIntent := append([]client.EdgeAddReceiptInput(nil), addInputs...)
		changedIntent[1].Edge.Weight = 30
		if _, err := sdk.AddEdgesWithReceipt(
			ctx,
			changedIntent,
			addContext,
		); !errors.Is(err, client.ErrInvalidArgument) {
			t.Fatalf("SDK changed Add intent = %v, want ErrInvalidArgument", err)
		}
		unchanged, err := sdk.GetEdge(ctx, "sdk-edge-add", "sdk-edge-add-head")
		if err != nil || unchanged.GetWeight() != 5 {
			t.Fatalf("SDK changed Add intent changed edge = (%+v, %v)", unchanged, err)
		}

		singularAddContext, err := sdk.NewReceiptContext(
			capability,
			client.ReceiptMutationAddEdge,
			1,
		)
		if err != nil {
			t.Fatal(err)
		}
		singularAddContrib, err := sdk.NewContribID()
		if err != nil {
			t.Fatal(err)
		}
		singularAdd, err := sdk.AddEdgeWithReceipt(
			ctx,
			"sdk-edge-add",
			"sdk-edge-add-head",
			4,
			time.Hour,
			singularAddContrib,
			singularAddContext,
		)
		if err != nil ||
			singularAdd.ContribID != singularAddContrib ||
			singularAdd.OperationID != singularAddContext.OperationIDs[0] ||
			singularAdd.EffectiveWeight != 9 {
			t.Fatalf("SDK singular Add = (%+v, %v)", singularAdd, err)
		}

		zeroContext, err := sdk.NewReceiptContext(
			capability,
			client.ReceiptMutationAddEdge,
			1,
		)
		if err != nil {
			t.Fatal(err)
		}
		zeroContrib, err := sdk.NewContribID()
		if err != nil {
			t.Fatal(err)
		}
		zeroResult, err := sdk.AddEdgeWithReceipt(
			ctx,
			"sdk-edge-add-zero",
			"sdk-edge-add-zero-head",
			0,
			time.Hour,
			zeroContrib,
			zeroContext,
		)
		if err != nil ||
			zeroResult.OperationID != zeroContext.OperationIDs[0] ||
			zeroResult.ContribID != zeroContrib ||
			math.Float32bits(zeroResult.EffectiveWeight) != 0 {
			t.Fatalf("SDK zero-weight Add = (%+v, %v)", zeroResult, err)
		}
		zeroStatus, err := sdk.GetReceiptStatus(ctx, zeroContext.OperationIDs[0])
		if err != nil || zeroStatus.State != client.ReceiptConfirmed ||
			zeroStatus.Receipt == nil {
			t.Fatalf("SDK zero-weight Add status = (%+v, %v)", zeroStatus, err)
		}
		zeroOriginal, ok := zeroStatus.Receipt.OriginalResult.(client.ReceiptAddEdgeResult)
		if !ok || math.Float32bits(zeroOriginal.EffectiveWeight) != 0 {
			t.Fatalf("SDK zero-weight Add status = %+v", zeroStatus)
		}

		invalidAddContext, err := sdk.NewReceiptContext(
			capability,
			client.ReceiptMutationAddEdge,
			1,
		)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := sdk.AddEdgeWithReceipt(
			ctx,
			"sdk-edge-add",
			"sdk-edge-add-head",
			100,
			time.Hour,
			client.ContribID{},
			invalidAddContext,
		); !errors.Is(err, client.ErrInvalidReceipt) {
			t.Fatalf("SDK malformed Add error = %v", err)
		}
		addedEdge, err := sdk.GetEdge(ctx, "sdk-edge-add", "sdk-edge-add-head")
		if err != nil || addedEdge.GetWeight() != 9 {
			t.Fatalf("SDK malformed Add changed edge = (%+v, %v)", addedEdge, err)
		}
	})

	other := newReceiptProtocolWireServer(t, hlc.NodeID{0xc2}, 32)
	otherSDK, err := client.NewLantern(
		other.server.url,
		client.WithHTTPClient(h2cClient()),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = otherSDK.Close() })
	if _, err := otherSDK.PutVertex(
		ctx,
		"sdk-wrong-endpoint-protected",
		"live",
		0,
	); err != nil {
		t.Fatal(err)
	}
	wrongEndpointContext, err := sdk.NewReceiptContext(
		capability,
		client.ReceiptMutationDeleteVertex,
		1,
	)
	if err != nil {
		t.Fatal(err)
	}
	_, err = otherSDK.DeleteVertexWithReceipt(
		ctx,
		"sdk-wrong-endpoint-protected",
		wrongEndpointContext,
	)
	var reconciliation *client.ReceiptReconciliationError
	if !errors.As(err, &reconciliation) ||
		!errors.Is(err, client.ErrReceiptReconciliationRequired) {
		t.Fatalf("wrong-endpoint SDK Delete = %v", err)
	}
	if _, err := otherSDK.GetVertex(
		ctx,
		"sdk-wrong-endpoint-protected",
	); err != nil {
		t.Fatalf("wrong-endpoint preflight executed mutation: %v", err)
	}
	t.Run("Edge Add wrong endpoint fails before mutation", func(t *testing.T) {
		wrongAddContext, err := sdk.NewReceiptContext(
			capability,
			client.ReceiptMutationAddEdge,
			1,
		)
		if err != nil {
			t.Fatal(err)
		}
		wrongAddContrib, err := sdk.NewContribID()
		if err != nil {
			t.Fatal(err)
		}
		wrongAddResult, err := otherSDK.AddEdgeWithReceipt(
			ctx,
			"sdk-wrong-endpoint-add",
			"sdk-wrong-endpoint-add-head",
			1,
			time.Hour,
			wrongAddContrib,
			wrongAddContext,
		)
		var addReconciliation *client.ReceiptReconciliationError
		if !errors.As(err, &addReconciliation) ||
			!errors.Is(err, client.ErrReceiptReconciliationRequired) ||
			wrongAddResult != (client.EdgeAddReceiptResult{}) {
			t.Fatalf("wrong-endpoint SDK Add = (%+v, %v)", wrongAddResult, err)
		}
		if _, err := otherSDK.GetEdge(
			ctx,
			"sdk-wrong-endpoint-add",
			"sdk-wrong-endpoint-add-head",
		); !errors.Is(err, client.ErrNotFound) {
			t.Fatalf("wrong-endpoint preflight executed Add: %v", err)
		}
	})

	t.Run("static failover preserves cross-endpoint ambiguity", func(t *testing.T) {
		origin := newReceiptProtocolWireServer(t, hlc.NodeID{0xc3}, 32)
		secondary := newReceiptProtocolWireServer(t, hlc.NodeID{0xc4}, 32)
		originSDK, err := client.NewLantern(
			origin.server.url,
			client.WithHTTPClient(h2cClient()),
		)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = originSDK.Close() })
		secondarySDK, err := client.NewLantern(
			secondary.server.url,
			client.WithHTTPClient(h2cClient()),
		)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = secondarySDK.Close() })

		ref := client.EdgeRef{
			Tail: "sdk-failover-ambiguous",
			Head: "sdk-edge-delete-head",
		}
		for _, target := range []struct {
			name     string
			endpoint *client.Lantern
		}{
			{name: "origin", endpoint: originSDK},
			{name: "secondary", endpoint: secondarySDK},
		} {
			outcome, err := target.endpoint.PutEdge(
				ctx,
				ref.Tail,
				ref.Head,
				1,
				time.Hour,
			)
			if err != nil || outcome != client.PutOutcomeAppliedAndLive {
				t.Fatalf("%s PutEdge = (%s, %v)", target.name, outcome, err)
			}
		}
		originCapability, err := originSDK.GetReceiptCapability(ctx)
		if err != nil {
			t.Fatal(err)
		}
		receiptContext, err := originSDK.NewReceiptContext(
			originCapability,
			client.ReceiptMutationDeleteEdge,
			1,
		)
		if err != nil {
			t.Fatal(err)
		}
		isolatingTransport := &isolateReceiptOriginTransport{
			inner:      h2cClient().Transport,
			originHost: strings.TrimPrefix(origin.server.url, "http://"),
			pathSuffix: "/DeleteEdges",
		}
		failover, err := client.NewLanternFailover(
			[]string{origin.server.url, secondary.server.url},
			client.WithHTTPClient(&http.Client{Transport: isolatingTransport}),
			client.WithRetry(client.RetryPolicy{
				MaxAttempts: 2,
				BaseDelay:   time.Nanosecond,
				MaxDelay:    time.Nanosecond,
			}),
		)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = failover.Close() })

		result, err := failover.DeleteEdgeWithReceipt(
			ctx,
			ref.Tail,
			ref.Head,
			receiptContext,
		)
		if !errors.Is(err, client.ErrUnavailable) ||
			result != (client.EdgeDeleteReceiptResult{}) ||
			!isolatingTransport.dropped.Load() ||
			!isolatingTransport.isolated.Load() {
			t.Fatalf(
				"ambiguous failover Delete = (%+v, %v), dropped=%t isolated=%t",
				result,
				err,
				isolatingTransport.dropped.Load(),
				isolatingTransport.isolated.Load(),
			)
		}

		originStatus, err := originSDK.GetReceiptStatus(
			ctx,
			receiptContext.OperationIDs[0],
		)
		if err != nil ||
			originStatus.State != client.ReceiptConfirmed ||
			originStatus.Receipt == nil {
			t.Fatalf("origin receipt status = (%+v, %v)", originStatus, err)
		}
		originResult, ok := originStatus.Receipt.OriginalResult.(client.ReceiptDeleteEdgeResult)
		if !ok || !originResult.Existed {
			t.Fatalf("origin receipt status = %+v", originStatus)
		}
		if _, err := originSDK.GetEdge(ctx, ref.Tail, ref.Head); !errors.Is(err, client.ErrNotFound) {
			t.Fatalf("origin Edge after committed Delete = %v, want ErrNotFound", err)
		}

		secondaryStatus, err := failover.GetReceiptStatus(
			ctx,
			receiptContext.OperationIDs[0],
		)
		if err != nil ||
			secondaryStatus.State != client.ReceiptNotYetObserved ||
			secondaryStatus.Receipt != nil ||
			secondaryStatus.OperationID != receiptContext.OperationIDs[0] {
			t.Fatalf("secondary receipt status = (%+v, %v)", secondaryStatus, err)
		}
		if edge, err := secondarySDK.GetEdge(ctx, ref.Tail, ref.Head); err != nil || edge == nil {
			t.Fatalf("secondary Edge after ambiguous Delete = (%+v, %v)", edge, err)
		}

		replayed, err := failover.DeleteEdgeWithReceipt(
			ctx,
			ref.Tail,
			ref.Head,
			receiptContext,
		)
		if !errors.Is(err, client.ErrUnavailable) ||
			replayed != (client.EdgeDeleteReceiptResult{}) {
			t.Fatalf("cross-endpoint replay = (%+v, %v)", replayed, err)
		}
		if edge, err := secondarySDK.GetEdge(ctx, ref.Tail, ref.Head); err != nil || edge == nil {
			t.Fatalf("cross-endpoint replay mutated secondary = (%+v, %v)", edge, err)
		}
	})

	t.Run("Edge Add static failover preserves cross-endpoint ambiguity", func(t *testing.T) {
		origin := newReceiptProtocolWireServer(t, hlc.NodeID{0xc5}, 32)
		secondary := newReceiptProtocolWireServer(t, hlc.NodeID{0xc6}, 32)
		originSDK, err := client.NewLantern(
			origin.server.url,
			client.WithHTTPClient(h2cClient()),
		)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = originSDK.Close() })
		secondarySDK, err := client.NewLantern(
			secondary.server.url,
			client.WithHTTPClient(h2cClient()),
		)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = secondarySDK.Close() })

		originCapability, err := originSDK.GetReceiptCapability(ctx)
		if err != nil {
			t.Fatal(err)
		}
		receiptContext, err := originSDK.NewReceiptContext(
			originCapability,
			client.ReceiptMutationAddEdge,
			1,
		)
		if err != nil {
			t.Fatal(err)
		}
		isolatingTransport := &isolateReceiptOriginTransport{
			inner:      h2cClient().Transport,
			originHost: strings.TrimPrefix(origin.server.url, "http://"),
			pathSuffix: "/AddEdges",
		}
		failover, err := client.NewLanternFailover(
			[]string{origin.server.url, secondary.server.url},
			client.WithHTTPClient(&http.Client{Transport: isolatingTransport}),
			client.WithRetry(client.RetryPolicy{
				MaxAttempts: 2,
				BaseDelay:   time.Nanosecond,
				MaxDelay:    time.Nanosecond,
			}),
		)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = failover.Close() })
		contribID, err := failover.NewContribID()
		if err != nil {
			t.Fatal(err)
		}

		result, err := failover.AddEdgeWithReceipt(
			ctx,
			"sdk-failover-add-ambiguous",
			"sdk-failover-add-head",
			2,
			time.Hour,
			contribID,
			receiptContext,
		)
		if !errors.Is(err, client.ErrUnavailable) ||
			result != (client.EdgeAddReceiptResult{}) ||
			!isolatingTransport.dropped.Load() ||
			!isolatingTransport.isolated.Load() {
			t.Fatalf(
				"ambiguous failover Add = (%+v, %v), dropped=%t isolated=%t",
				result,
				err,
				isolatingTransport.dropped.Load(),
				isolatingTransport.isolated.Load(),
			)
		}

		originStatus, err := originSDK.GetReceiptStatus(
			ctx,
			receiptContext.OperationIDs[0],
		)
		if err != nil ||
			originStatus.State != client.ReceiptConfirmed ||
			originStatus.Receipt == nil {
			t.Fatalf("origin Add receipt status = (%+v, %v)", originStatus, err)
		}
		originResult, ok := originStatus.Receipt.OriginalResult.(client.ReceiptAddEdgeResult)
		if !ok || originResult.EffectiveWeight != 2 {
			t.Fatalf("origin Add receipt status = %+v", originStatus)
		}
		originEdge, err := originSDK.GetEdge(
			ctx,
			"sdk-failover-add-ambiguous",
			"sdk-failover-add-head",
		)
		if err != nil || originEdge.GetWeight() != 2 {
			t.Fatalf("origin Edge after committed Add = (%+v, %v)", originEdge, err)
		}

		secondaryStatus, err := failover.GetReceiptStatus(
			ctx,
			receiptContext.OperationIDs[0],
		)
		if err != nil ||
			secondaryStatus.State != client.ReceiptNotYetObserved ||
			secondaryStatus.Receipt != nil ||
			secondaryStatus.OperationID != receiptContext.OperationIDs[0] {
			t.Fatalf("secondary Add receipt status = (%+v, %v)", secondaryStatus, err)
		}
		if _, err := secondarySDK.GetEdge(
			ctx,
			"sdk-failover-add-ambiguous",
			"sdk-failover-add-head",
		); !errors.Is(err, client.ErrNotFound) {
			t.Fatalf("secondary Edge after ambiguous Add = %v, want ErrNotFound", err)
		}

		replayed, err := failover.AddEdgeWithReceipt(
			ctx,
			"sdk-failover-add-ambiguous",
			"sdk-failover-add-head",
			2,
			time.Hour,
			contribID,
			receiptContext,
		)
		if !errors.Is(err, client.ErrUnavailable) ||
			replayed != (client.EdgeAddReceiptResult{}) {
			t.Fatalf("cross-endpoint Add replay = (%+v, %v)", replayed, err)
		}
		if _, err := secondarySDK.GetEdge(
			ctx,
			"sdk-failover-add-ambiguous",
			"sdk-failover-add-head",
		); !errors.Is(err, client.ErrNotFound) {
			t.Fatalf("cross-endpoint Add replay mutated secondary: %v", err)
		}
	})
}

func TestPublicVertexReceiptFrameAdmission_RealConnectWire(t *testing.T) {
	const (
		recvLimit = 64 << 10
	)
	rows, err := graphstore.NewRows[string, []byte](tarp.StringCodec{}, tarp.BytesCodec{})
	if err != nil {
		t.Fatal(err)
	}
	// Seed the durable fixture alongside its resident graph state without
	// consuming a receipt or relay position used by the wire assertions.
	seedRows := func(t *testing.T, wire receiptProtocolWireServer, seed func(uint64, graphstore.Writer) error) {
		t.Helper()
		err := wire.runtime.GraphStore().UpdateRows(t.Context(), func(gen uint64, _ *tarp.Snapshot, writer graphstore.Writer) error {
			return seed(gen, writer)
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	readFrame := func(t *testing.T, wire receiptProtocolWireServer) *pb.SubscribeResponse {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		httpClient := h2cClient()
		defer httpClient.CloseIdleConnections()
		stream, err := graphv1connect.NewLanternReplicationServiceClient(httpClient, wire.server.url).Subscribe(
			ctx,
			connect.NewRequest(&pb.SubscribeRequest{
				FromLocalSeq: 1, AcceptReceiptEnvelopes: true,
			}),
		)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = stream.Close() }()
		if !stream.Receive() {
			t.Fatalf("Vertex receipt Subscribe: %v", stream.Err())
		}
		return proto.Clone(stream.Msg()).(*pb.SubscribeResponse)
	}
	checkRejected := func(t *testing.T, wire receiptProtocolWireServer, receiptContext *pb.MutationReceiptContext, beforeCut service.TarpBackupWitness, origin hlc.NodeID) {
		t.Helper()
		if stats := wire.runtime.ReceiptStats(); stats.Entries != 0 || stats.Bytes != 0 {
			t.Fatalf("rejected Vertex receipt changed Store: %+v", stats)
		}
		if length, _, _ := wire.runtime.MutationLogStats(); length != 0 ||
			requireOriginSequence(t, wire.server.svc, origin) != 0 {
			t.Fatalf("rejected Vertex receipt changed log or origin: len=%d seq=%d",
				length, requireOriginSequence(t, wire.server.svc, origin))
		}
		if after := mutationCut(t, wire.runtime); after != beforeCut {
			t.Fatalf("rejected operation changed the durable mutation cut: before=%+v after=%+v", beforeCut, after)
		}
		status, err := wire.raw.GetReceiptStatus(
			context.Background(),
			connect.NewRequest(&pb.GetReceiptStatusRequest{
				OperationId: receiptContext.GetOperationIds()[0],
			}),
		)
		if err != nil ||
			status.Msg.GetStatus().GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_NOT_YET_OBSERVED {
			t.Fatalf("rejected Vertex receipt status = %+v, %v", status, err)
		}
	}

	t.Run("conditional Put includes full response envelope", func(t *testing.T) {
		node := hlc.NodeID{0x95}
		prepare := func(sendLimit int, seed byte) (receiptProtocolWireServer, *pb.PutVerticesRequest) {
			wire := newReceiptProtocolWireServerWithNet(t, node, 8, provider.NetConfig{MaxRecvMsgBytes: recvLimit, MaxSendMsgBytes: sendLimit})
			capability := receiptProtocolCapability(t, wire)
			expiration := time.Now().Add(time.Hour)
			existing := &pb.Vertex{
				Key: "frame/conditional", Value: &pb.Vertex_String_{String_: "old"},
				Expiration: timestamppb.New(expiration),
			}
			// The server's stored Vertex codec prefixes a present protobuf
			// message with 1 to distinguish it from an implicit nil Vertex.
			data, err := proto.MarshalOptions{Deterministic: true}.MarshalAppend([]byte{1}, existing)
			if err != nil {
				t.Fatal(err)
			}
			seedRows(t, wire, func(gen uint64, writer graphstore.Writer) error {
				return rows.PutVertex(writer, gen, existing.Key, graphstore.Vertex[[]byte]{Value: data, Expiration: expiration})
			})
			if err := wire.runtime.GraphCache().PutVertexWithExpiration(existing.Key, existing, expiration); err != nil {
				t.Fatal(err)
			}
			request := &pb.PutVerticesRequest{
				Vertices: []*pb.Vertex{
					{
						Key:        "frame/live",
						Value:      &pb.Vertex_Bytes{Bytes: bytes.Repeat([]byte{0x5a}, 512)},
						Expiration: timestamppb.New(time.Unix(time.Now().Add(time.Hour).Unix(), 600_000_000)),
					},
					{Key: existing.Key, Value: &pb.Vertex_String_{String_: "ignored"}},
					{
						Key:        "frame/expired",
						Value:      &pb.Vertex_String_{String_: "expired"},
						Expiration: timestamppb.New(time.Now().Add(-time.Minute).Truncate(time.Second)),
					},
				},
				IfAbsent: true,
				ReceiptContext: receiptProtocolContext(t, capability, seed, 3,
					time.UnixMilli(int64(capability.GetServerNowUnixMs())).Add(-time.Second)),
			}
			if size := proto.Size(request); size >= recvLimit {
				t.Fatalf("Vertex Put request size %d exceeds receive cap %d", size, recvLimit)
			}
			return wire, request
		}
		put := func(wire receiptProtocolWireServer, request *pb.PutVerticesRequest) (*pb.PutVerticesResponse, error) {
			response, err := wire.raw.PutVertices(
				context.Background(), connect.NewRequest(request),
			)
			if err != nil {
				return nil, err
			}
			return response.Msg, nil
		}
		want := []pb.PutOutcome{
			pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE,
			pb.PutOutcome_PUT_OUTCOME_CONDITION_NOT_MET,
			pb.PutOutcome_PUT_OUTCOME_EXPIRED,
		}
		reference, request := prepare(0, 0x31)
		if response, err := put(reference, request); err != nil ||
			!reflect.DeepEqual(response.GetOutcomes(), want) {
			t.Fatalf("reference Vertex Put = %+v, %v", response, err)
		}
		frame := readFrame(t, reference)
		items := frame.GetMutation().GetOp().GetReplicatedReceiptVertexPut().GetItems()
		if len(items) != 3 || items[0].GetAccepted().GetLive() == nil ||
			items[1].GetAccepted() != nil ||
			items[2].GetAccepted().GetCausalBarrier().GetKey() != "frame/expired" {
			t.Fatalf("mixed Vertex Put receipt frame = %+v", frame)
		}
		sendLimit := proto.Size(frame)
		if sendLimit <= proto.Size(request) {
			t.Fatalf("Vertex Put frame %d did not expand from request %d", sendLimit, proto.Size(request))
		}

		rejected, request := prepare(sendLimit-1, 0x32)
		beforeCut := mutationCut(t, rejected.runtime)
		if _, err := put(rejected, request); connect.CodeOf(err) != connect.CodeResourceExhausted ||
			!strings.Contains(err.Error(), fmt.Sprintf("LANTERN_MAX_SEND_MSG_BYTES=%d", sendLimit-1)) {
			t.Fatalf("one-byte-under Vertex Put frame = %v, want ResourceExhausted", err)
		}
		checkRejected(t, rejected, request.GetReceiptContext(), beforeCut, node)
		if _, err := rejected.raw.GetVertex(context.Background(),
			connect.NewRequest(&pb.GetVertexRequest{Key: "frame/live"}),
		); connect.CodeOf(err) != connect.CodeNotFound {
			t.Fatalf("rejected Vertex Put left value live: %v", err)
		}

		exact, request := prepare(sendLimit, 0x33)
		if response, err := put(exact, request); err != nil ||
			!reflect.DeepEqual(response.GetOutcomes(), want) {
			t.Fatalf("exact-fit Vertex Put = %+v, %v", response, err)
		}
		if size := proto.Size(readFrame(t, exact)); size != sendLimit {
			t.Fatalf("exact-fit Vertex Put frame = %d, want %d", size, sendLimit)
		}
		statuses := receiptProtocolStatuses(t, context.Background(), exact, request.GetReceiptContext().GetOperationIds())
		for i, status := range statuses {
			result, ok := status.GetReceipt().GetOriginalResult().GetResult().(*pb.ReceiptResult_PutVertexOutcome)
			if status.GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED ||
				!bytes.Equal(status.GetOperationId(), request.GetReceiptContext().GetOperationIds()[i]) ||
				!ok || result.PutVertexOutcome != want[i] {
				t.Fatalf("exact-fit Vertex Put status[%d] = %+v, want %v", i, status, want[i])
			}
		}
	})

	t.Run("absent Delete reserves maximal receiver-local relay", func(t *testing.T) {
		// All three fixtures share one clock so serialized Timestamp widths cannot
		// drift between the reference, rejected, and exact-fit frames.
		synctest.Test(t, func(t *testing.T) {
			node := hlc.NodeID{0x96}
			prepare := func(sendLimit int, seed byte) (receiptProtocolWireServer, *pb.DeleteVerticesRequest) {
				wire := newReceiptProtocolWireServerWithNet(t, node, 8, provider.NetConfig{MaxRecvMsgBytes: recvLimit, MaxSendMsgBytes: sendLimit})
				httpClient := h2cClient()
				t.Cleanup(httpClient.CloseIdleConnections)
				wire.raw = graphv1connect.NewLanternServiceClient(httpClient, wire.server.url)
				capability := receiptProtocolCapability(t, wire)
				barrier := hlc.Timestamp{
					WallNs: time.Now().Add(time.Minute).UnixNano(), NodeID: node,
				}
				const protected = "frame/protected"
				seedRows(t, wire, func(gen uint64, writer graphstore.Writer) error {
					return rows.PutFloor(writer, gen, graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: protected}, graphstore.Floor{HLC: barrier})
				})
				if !wire.runtime.GraphCache().ApplyVertexCausalBarrierHLC(protected, barrier) {
					t.Fatal("cannot seed Vertex causal barrier")
				}
				now := time.Now()
				wire.server.svc.WithTombstoneTTL(2*time.Hour + 600*time.Millisecond - time.Duration(now.Nanosecond()))
				return wire, &pb.DeleteVerticesRequest{
					Keys: []string{"frame/protected", "frame/absent"},
					ReceiptContext: receiptProtocolContext(t, capability, seed, 2,
						time.UnixMilli(int64(capability.GetServerNowUnixMs())).Add(-time.Second)),
				}
			}
			deleteVertices := func(wire receiptProtocolWireServer, request *pb.DeleteVerticesRequest) (*pb.DeleteVerticesResponse, error) {
				response, err := wire.raw.DeleteVertices(
					context.Background(), connect.NewRequest(request),
				)
				if err != nil {
					return nil, err
				}
				return response.Msg, nil
			}
			reference, request := prepare(0, 0x34)
			if response, err := deleteVertices(reference, request); err != nil ||
				!reflect.DeepEqual(response.GetExisted(), []bool{false, false}) {
				t.Fatalf("reference absent Vertex Delete = %+v, %v", response, err)
			}
			sparse := readFrame(t, reference)
			maximal := proto.Clone(sparse).(*pb.SubscribeResponse)
			items := maximal.GetMutation().GetOp().GetReplicatedReceiptVertexDelete().GetItems()
			if len(items) != 2 || items[0].GetCausallyAccepted() || !items[1].GetCausallyAccepted() {
				t.Fatalf("sparse Vertex Delete receipt frame = %+v", sparse)
			}
			items[0].CausallyAccepted = true
			sendLimit := proto.Size(maximal)
			if proto.Size(sparse) >= sendLimit {
				t.Fatalf("Vertex Delete sparse frame %d did not grow to maximal %d",
					proto.Size(sparse), sendLimit)
			}

			rejected, request := prepare(sendLimit-1, 0x35)
			beforeCut := mutationCut(t, rejected.runtime)
			if _, err := deleteVertices(rejected, request); connect.CodeOf(err) != connect.CodeResourceExhausted ||
				!strings.Contains(err.Error(), fmt.Sprintf("LANTERN_MAX_SEND_MSG_BYTES=%d", sendLimit-1)) {
				t.Fatalf("one-byte-under maximal Vertex Delete relay = %v, want ResourceExhausted", err)
			}
			checkRejected(t, rejected, request.GetReceiptContext(), beforeCut, node)
			graph := rejected.runtime.GraphCache().SnapshotReplication()
			if len(graph.Barriers.Vertices) != 1 || len(graph.Tombstones.Vertices) != 0 ||
				len(graph.Graph.Vertices) != 0 {
				t.Fatalf("rejected Vertex Delete changed causal identities: %+v", graph)
			}

			exact, request := prepare(sendLimit, 0x36)
			if response, err := deleteVertices(exact, request); err != nil ||
				!reflect.DeepEqual(response.GetExisted(), []bool{false, false}) {
				t.Fatalf("exact-fit absent Vertex Delete = %+v, %v", response, err)
			}
			if size := proto.Size(readFrame(t, exact)); size != proto.Size(sparse) {
				t.Fatalf("exact-fit sparse Vertex Delete frame = %d, want %d", size, proto.Size(sparse))
			}
		})
	})
}

func durableFollowerReceiptMutation(
	t *testing.T,
	config mutationreceipt.Config,
	origin hlc.NodeID,
	seq uint64,
	tail, head string,
) (*pb.Mutation, []byte) {
	t.Helper()
	return durableFollowerReceiptMutationAt(t, config, origin, seq, tail, head, time.Now())
}

func durableFollowerReceiptMutationAt(
	t *testing.T,
	config mutationreceipt.Config,
	origin hlc.NodeID,
	seq uint64,
	tail, head string,
	acceptedAt time.Time,
) (*pb.Mutation, []byte) {
	t.Helper()
	store, err := mutationreceipt.New(config)
	if err != nil {
		t.Fatal(err)
	}
	issued := acceptedAt.Add(-time.Second)
	id, err := mutationreceipt.NewID(config.Epoch, issued, [24]byte{0x39, byte(seq)})
	if err != nil {
		t.Fatal(err)
	}
	group := mutationreceipt.GroupID{0x4a, byte(seq)}
	canonical := []byte{byte(mutationreceipt.DeleteEdge)}
	var length [8]byte
	binary.BigEndian.PutUint64(length[:], uint64(len(tail)))
	canonical = append(canonical, length[:]...)
	canonical = append(canonical, tail...)
	binary.BigEndian.PutUint64(length[:], uint64(len(head)))
	canonical = append(canonical, length[:]...)
	canonical = append(canonical, head...)
	digest := mutationreceipt.IntentDigest(canonical)
	policy := store.PolicyFingerprint()
	stamp := hlc.Timestamp{
		WallNs: acceptedAt.UnixNano(),
		NodeID: origin,
	}
	return &pb.Mutation{
		Seq: seq, Origin: origin[:],
		Hlc: &pb.HLCTimestamp{WallNs: stamp.WallNs, NodeId: origin[:]},
		Op: &pb.MutationOp{Op: &pb.MutationOp_ReplicatedReceiptEdgeDelete{
			ReplicatedReceiptEdgeDelete: &pb.ReplicatedReceiptEdgeDelete{
				DeploymentEpoch:     config.Epoch[:],
				PolicyFingerprint:   policy[:],
				TombstoneExpiration: timestamppb.New(acceptedAt.Add(time.Hour)),
				Items: []*pb.ReplicatedReceiptEdgeDeleteItem{{
					Key: &pb.EdgeKey{Tail: tail, Head: head},
					Receipt: &pb.MutationReceipt{
						OperationId: id.Bytes(), LogicalCallId: group[:],
						ItemIndex: 0, ItemCount: 1, IntentSha256: digest[:],
						DeadlineUnixMs: uint64(issued.Add(config.Retention).UnixMilli()),
						OriginalResult: &pb.ReceiptResult{Result: &pb.ReceiptResult_DeleteEdgeExisted{
							DeleteEdgeExisted: false,
						}},
					},
					CausallyAccepted: false,
				}},
			},
		}},
	}, id.Bytes()
}

func mountDurableReceiptWireRuntime(
	t *testing.T,
	runtime *service.ServingRuntime,
) (*connectTestServer, *client.Lantern) {
	t.Helper()
	primary := runtime.Executor().WithTombstoneTTL(2 * time.Hour)
	replication := runtime.Replication()
	if err := runtime.CertifyInstallation(primary, replication); err != nil {
		t.Fatal(err)
	}
	server := newConnectTestServer(t, primary, replication)
	sdk, err := client.NewLantern(server.url, client.WithHTTPClient(h2cClient()))
	if err != nil {
		t.Fatal(err)
	}
	return server, sdk
}

func TestReceiptProbeFourFamilies_RealConnectWire(t *testing.T) {
	// The protocol fixture does not authenticate. This explicit transport input
	// satisfies the probe CLI's nonempty-input contract without claiming current
	// authentication or performance qualification. Protected cases use real
	// current credentials below; the production probe guard is unchanged.
	const protocolCLIInput = "protocol-only-cli-input-not-authentication-proof"
	wire := newReceiptProtocolWireServer(t, hlc.NodeID{0x76}, 128)
	peer := newVerifiedReplicationPeer(t, wire.server)
	runProbe := func(t *testing.T, peer replicationTestPeer, token, family string, reports bool, edgeFixture ...string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
		defer cancel()
		var admissionPath, lookupPath string
		caFile := filepath.Join(t.TempDir(), "ca.pem")
		if err := os.WriteFile(caFile, peer.ca, 0o600); err != nil {
			t.Fatal(err)
		}
		phase := "wire-test"
		if len(edgeFixture) != 0 {
			if len(edgeFixture) != 2 {
				t.Fatal("Edge Add probe requires a phase and prepared fixture path")
			}
			phase = edgeFixture[0]
		}
		args := []string{
			"run", "./testbed/bench/receiptprobe",
			"-family", family,
			"-endpoints", peer.url,
			"-ca-file", caFile,
			"-phase", phase,
			"-duration", "1s",
			"-pair-rps", "12",
			"-concurrency", "2",
			"-request-timeout", "2s",
		}
		if len(edgeFixture) != 0 {
			args = append(args, "-edge-add-fixture", edgeFixture[1])
		}
		if reports {
			dir := t.TempDir()
			admissionPath = filepath.Join(dir, "admission.json")
			lookupPath = filepath.Join(dir, "lookup.json")
			args = append(args,
				"-admission-report", admissionPath,
				"-lookup-report", lookupPath,
			)
		}
		cmd := exec.CommandContext(ctx, "go", args...)
		cmd.Dir = filepath.Join("..", "..")
		cmd.Env = append(os.Environ(), "LANTERN_BENCH_AUTH_TOKEN="+token)
		output, err := cmd.CombinedOutput()
		if reports && err != nil {
			t.Fatalf("receiptprobe %s over HTTPS: %v\n%s", family, err, output)
		}
		if !reports && err == nil {
			t.Fatalf("receiptprobe %s unexpectedly passed: %s", family, output)
		}
		if reports {
			var counts [2]int64
			for i, path := range []string{admissionPath, lookupPath} {
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				var report struct {
					Count                  int64            `json:"count"`
					StatusCodeDistribution map[string]int64 `json:"statusCodeDistribution"`
				}
				if err := json.Unmarshal(data, &report); err != nil {
					t.Fatalf("parse receiptprobe %s report: %v", family, err)
				}
				if report.Count == 0 || len(report.StatusCodeDistribution) != 1 ||
					report.StatusCodeDistribution["OK"] != report.Count {
					t.Fatalf("receiptprobe %s report %d = %+v, want positive all-OK RPC count",
						family, i, report)
				}
				counts[i] = report.Count
			}
			if counts[0] != counts[1] {
				t.Fatalf("receiptprobe %s admission/lookup counts = %d/%d", family, counts[0], counts[1])
			}
		}
		return string(output)
	}
	for _, family := range []string{
		"receipt_vertex_put", "receipt_vertex_delete",
		"receipt_edge_delete",
	} {
		t.Run(family, func(t *testing.T) {
			output := runProbe(t, peer, protocolCLIInput, family, true)
			if !strings.Contains(output, "admission=") || !strings.Contains(output, "lookup=") {
				t.Fatalf("receiptprobe %s did not report both RPCs: %s", family, output)
			}
		})
	}
	t.Run("receipt_edge_add", func(t *testing.T) {
		if !strings.HasPrefix(currentSourceMarker, "test-build controlled source:") {
			t.Skip("protected receipt fixture requires lantern_test_time; no external time-source probe")
		}
		var rules []*pb.SecurityRule
		for i, action := range []pb.SecurityAction{
			pb.SecurityAction_SECURITY_ACTION_VERTEX_READ,
			pb.SecurityAction_SECURITY_ACTION_VERTEX_WRITE,
			pb.SecurityAction_SECURITY_ACTION_RECEIPT_READ,
		} {
			rules = append(rules, &pb.SecurityRule{
				Id: fmt.Sprintf("bench-probe-%d", i), Permission: wirePermissionForAction(action), ResourceKind: pb.SecurityResource_SECURITY_RESOURCE_DATA,
				Resource: &pb.SecurityRule_Prefix{Prefix: "bench:"},
			})
		}
		protected := newScopedSDKFixtureTransport(t, true, rules...)
		token := protected.token(t, "sdk", nil)
		ca, err := os.ReadFile(protected.publicCA)
		if err != nil {
			t.Fatal(err)
		}
		protectedPeer := replicationTestPeer{url: protected.server.URL, ca: ca}
		fixturePath := filepath.Join(t.TempDir(), "edge-add-fixture.json")
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		prepare := exec.CommandContext(ctx, "go", "run", "./testbed/bench/receiptprobe", "prepare-edge-add",
			"-endpoints", protectedPeer.url, "-ca-cert", protected.publicCA, "-request-timeout", "2s",
			"-output", fixturePath, "-warmup-duration", "1s", "-warmup-pair-rps", "12",
			"-steady-duration", "1s", "-steady-pair-rps", "12")
		prepare.Dir = filepath.Join("..", "..")
		prepare.Env = append(os.Environ(), "LANTERN_BENCH_AUTH_TOKEN="+token)
		if output, err := prepare.CombinedOutput(); err != nil {
			t.Fatalf("prepare protected Edge Add fixture: %v\n%s", err, output)
		}
		if got := protected.dataRuntime.ReceiptStats().Entries; got != 0 {
			t.Fatal("endpoint preparation consumed measured receipt capacity")
		}
		for _, phase := range []string{"warmup", "steady"} {
			output := runProbe(t, protectedPeer, token, "receipt_edge_add", true, phase, fixturePath)
			if !strings.Contains(output, "admission=") || !strings.Contains(output, "lookup=") {
				t.Fatalf("protected Edge Add %s omitted its paired summaries: %s", phase, output)
			}
		}
	})
	t.Run("rejects graph-only endpoint", func(t *testing.T) {
		graphOnly := newConnectTestServer(t, service.NewLanternService(nil), nil)
		output := runProbe(t, newVerifiedReplicationPeer(t, graphOnly),
			protocolCLIInput, "receipt_vertex_put", false)
		if !strings.Contains(output, "capability is disabled") {
			t.Fatalf("graph-only endpoint did not fail closed: %s", output)
		}
	})
	t.Run("rejects plaintext endpoint before mutation", func(t *testing.T) {
		before := wire.runtime.ReceiptStats().Entries
		output := runProbe(t, replicationTestPeer{url: wire.server.url, ca: peer.ca},
			protocolCLIInput, "receipt_vertex_put", false)
		if !strings.Contains(output, "explicit https://") {
			t.Fatalf("plaintext endpoint did not fail closed: %s", output)
		}
		if got := wire.runtime.ReceiptStats().Entries; got != before {
			t.Fatalf("plaintext probe changed receipt entries: before=%d after=%d", before, got)
		}
	})
}

func TestReceiptProbeProtectedEdgeAddIntent_RealConnectWire(t *testing.T) {
	if !strings.HasPrefix(currentSourceMarker, "test-build controlled source:") {
		t.Skip("protected receipt fixture requires lantern_test_time; no external time-source probe")
	}
	f := newScopedSDKFixtureTransport(t, true, &pb.SecurityRule{
		Id: "probe-receipt", Permission: pb.SecurityPermission_SECURITY_PERMISSION_READ, ResourceKind: pb.SecurityResource_SECURITY_RESOURCE_DATA,
		Resource: &pb.SecurityRule_Prefix{Prefix: "orders:"},
	})
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	token := f.token(t, "sdk", nil)
	capability, err := f.data.GetReceiptCapability(ctx, securityWireRequest(token, &pb.GetReceiptCapabilityRequest{}))
	if err != nil || !capability.Msg.GetEnabled() {
		t.Fatalf("protected receipt capability = %v, %v", capability, err)
	}
	contribution := bytes.Repeat([]byte{0x6b}, 24)
	request := &pb.AddEdgeRequest{
		Edge:      &pb.Edge{Tail: "orders:probe-tail", Head: "orders:probe-head", Weight: 1.25},
		ContribId: contribution,
		ReceiptContext: receiptProtocolContext(t, capability.Msg, 0x6b, 1,
			time.UnixMilli(int64(capability.Msg.GetServerNowUnixMs())).Add(-time.Second)),
	}
	beforeGraph := f.graph.SnapshotReplication()
	canonicalizeReceiptWireGraph(&beforeGraph)
	beforeLog, _, _ := f.dataRuntime.MutationLogStats()
	beforeReceipts := f.dataRuntime.ReceiptStats()
	if _, err := f.data.AddEdge(ctx, securityWireRequest(token, request)); connect.CodeOf(err) != connect.CodeFailedPrecondition ||
		!strings.Contains(err.Error(), "edge endpoint not live") {
		t.Fatalf("protected Add with missing endpoints = %v, want endpoint precondition", err)
	}
	afterGraph := f.graph.SnapshotReplication()
	canonicalizeReceiptWireGraph(&afterGraph)
	afterLog, _, _ := f.dataRuntime.MutationLogStats()
	afterReceipts := f.dataRuntime.ReceiptStats()
	if !reflect.DeepEqual(beforeGraph, afterGraph) || afterLog != beforeLog ||
		afterReceipts.Entries != beforeReceipts.Entries || afterReceipts.Bytes != beforeReceipts.Bytes {
		t.Fatal("missing endpoint rejection changed graph, mutation log, or receipt rows")
	}
	vertexExpiration := timestamppb.New(time.Now().Add(20 * time.Minute))
	vertices := []*pb.Vertex{
		{Key: request.Edge.Tail, Value: &pb.Vertex_String_{String_: "tail"}, Expiration: vertexExpiration},
		{Key: request.Edge.Head, Value: &pb.Vertex_String_{String_: "head"}, Expiration: vertexExpiration},
	}
	if _, err := f.data.PutVertices(ctx, securityWireRequest(token, &pb.PutVerticesRequest{Vertices: vertices})); err != nil {
		t.Fatalf("prepare protected Add endpoints: %v", err)
	}
	if got := f.dataRuntime.ReceiptStats().Entries; got != beforeReceipts.Entries {
		t.Fatal("ordinary endpoint preparation consumed receipt rows")
	}
	added, err := f.data.AddEdge(ctx, securityWireRequest(token, request))
	if err != nil || added.Msg.GetEffectiveWeight() != request.Edge.Weight {
		t.Fatalf("protected Add after endpoint preparation = %v, %v", added, err)
	}
	status, err := f.data.GetReceiptStatus(ctx, securityWireRequest(token, &pb.GetReceiptStatusRequest{
		OperationId: request.ReceiptContext.OperationIds[0],
	}))
	if err != nil || status.Msg.GetStatus().GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED ||
		status.Msg.GetStatus().GetReceipt().GetOriginalResult().GetAddEdgeEffectiveWeight() != request.Edge.Weight {
		t.Fatalf("protected Add receipt = %v, %v", status, err)
	}
	// Independently encode the public logical keys and the exact source bits.
	canonical := []byte{byte(mutationreceipt.AddEdge)}
	for _, key := range []string{request.Edge.Tail, request.Edge.Head} {
		canonical = binary.BigEndian.AppendUint64(canonical, uint64(len(key)))
		canonical = append(canonical, key...)
	}
	canonical = binary.BigEndian.AppendUint32(canonical, math.Float32bits(request.Edge.Weight))
	canonical = append(canonical, 0) // no Edge expiration
	canonical = binary.BigEndian.AppendUint64(canonical, uint64(len(contribution)))
	canonical = append(canonical, contribution...)
	base := mutationreceipt.IntentDigest(canonical)
	protected := mutationreceipt.IntentDigest(append([]byte("edge-only-v1\x00"), base[:]...))
	actual := status.Msg.GetStatus().GetReceipt().GetIntentSha256()
	if !bytes.Equal(actual, protected[:]) || bytes.Equal(actual, base[:]) {
		t.Fatalf("protected intent = %x, want %x distinct from legacy %x", actual, protected, base)
	}
	read, err := f.data.GetVertices(ctx, securityWireRequest(token, &pb.GetVerticesRequest{Keys: []string{request.Edge.Tail, request.Edge.Head}}))
	if err != nil || len(read.Msg.GetMissing()) != 0 || len(read.Msg.GetVertices()) != len(vertices) {
		t.Fatalf("prepared endpoints after Add = %v, %v", read, err)
	}
	expectedEndpoints := make(map[string]*pb.Vertex, len(vertices))
	for _, vertex := range vertices {
		expectedEndpoints[vertex.GetKey()] = vertex
	}
	for _, vertex := range read.Msg.GetVertices() {
		expected, ok := expectedEndpoints[vertex.GetKey()]
		if !ok || !proto.Equal(vertex, expected) {
			t.Fatal("protected Add changed the prepared endpoint value or expiration")
		}
		delete(expectedEndpoints, vertex.GetKey())
	}

	t.Run("plural canonical Add evidence and immutable intent", func(t *testing.T) {
		endpoints := []*pb.Vertex{
			{Key: "orders:canonical-tail-0", Value: &pb.Vertex_String_{String_: "tail-0"}, Expiration: vertexExpiration},
			{Key: "orders:canonical-head-0", Value: &pb.Vertex_String_{String_: "head-0"}, Expiration: vertexExpiration},
			{Key: "orders:canonical-tail-1", Value: &pb.Vertex_String_{String_: "tail-1"}, Expiration: vertexExpiration},
			{Key: "orders:canonical-head-1", Value: &pb.Vertex_String_{String_: "head-1"}, Expiration: vertexExpiration},
		}
		beforePreparation := f.dataRuntime.ReceiptStats()
		if _, err := f.data.PutVertices(ctx, securityWireRequest(token, &pb.PutVerticesRequest{Vertices: endpoints})); err != nil {
			t.Fatalf("prepare plural Add endpoints: %v", err)
		}
		if got := f.dataRuntime.ReceiptStats(); got.Entries != beforePreparation.Entries || got.Bytes != beforePreparation.Bytes {
			t.Fatal("ordinary plural endpoint preparation consumed receipt rows")
		}
		edgeExpiration := timestamppb.New(time.Unix(int64(capability.Msg.GetServerNowUnixMs()/1000)+300, 123456789))
		batch := &pb.AddEdgesRequest{
			Edges: []*pb.Edge{
				{Tail: endpoints[0].Key, Head: endpoints[1].Key, Weight: 1.25},
				{Tail: endpoints[2].Key, Head: endpoints[3].Key, Weight: -0.5, Expiration: edgeExpiration},
			},
			ContribIds: [][]byte{
				bytes.Repeat([]byte{0x6c}, len(graphcache.ContribID{})),
				bytes.Repeat([]byte{0x6d}, len(graphcache.ContribID{})),
			},
			ReceiptContext: receiptProtocolContext(t, capability.Msg, 0x6c, 2,
				time.UnixMilli(int64(capability.Msg.GetServerNowUnixMs())).Add(-time.Second)),
		}
		wantWeights := []float32{1.25, -0.5}
		requireWeights := func(name string, response *pb.AddEdgesResponse) {
			t.Helper()
			if response == nil || response.GetWritten() != 2 || len(response.GetEffectiveWeights()) != len(wantWeights) {
				t.Fatalf("%s plural Add result = %v", name, response)
			}
			for i, weight := range response.GetEffectiveWeights() {
				if math.Float32bits(weight) != math.Float32bits(wantWeights[i]) {
					t.Fatalf("%s result[%d] bits = %08x, want %08x", name, i, math.Float32bits(weight), math.Float32bits(wantWeights[i]))
				}
			}
		}
		requireStatuses := func(name string) []*pb.ReceiptStatus {
			t.Helper()
			response, err := f.data.GetReceiptStatuses(ctx, securityWireRequest(token, &pb.GetReceiptStatusesRequest{
				OperationIds: batch.ReceiptContext.OperationIds,
			}))
			if err != nil {
				t.Fatalf("%s plural Add statuses: %v", name, err)
			}
			statuses := response.Msg.GetStatuses()
			requireReceiptAddResults(t, name, statuses, batch.ReceiptContext.OperationIds, wantWeights)
			for i, status := range statuses {
				if !bytes.Equal(status.GetReceipt().GetLogicalCallId(), batch.ReceiptContext.LogicalCallId) {
					t.Fatalf("%s receipt[%d] logical-call ID changed", name, i)
				}
			}
			return statuses
		}
		added, err := f.data.AddEdges(ctx, securityWireRequest(token, batch))
		if err != nil {
			t.Fatalf("plural protected Add: %v", err)
		}
		requireWeights("initial", added.Msg)
		originalStatuses := requireStatuses("initial")
		keys := []*pb.EdgeKey{
			{Tail: batch.Edges[0].Tail, Head: batch.Edges[0].Head},
			{Tail: batch.Edges[1].Tail, Head: batch.Edges[1].Head},
		}
		edges, err := f.data.GetEdges(ctx, securityWireRequest(token, &pb.GetEdgesRequest{Edges: keys}))
		if err != nil || len(edges.Msg.GetMissing()) != 0 || len(edges.Msg.GetEdges()) != len(batch.Edges) {
			t.Fatalf("plural Add edges = %v, %v", edges, err)
		}
		wantEdges := make(map[[2]string]*pb.Edge, len(batch.Edges))
		for _, edge := range batch.Edges {
			wantEdges[[2]string{edge.Tail, edge.Head}] = edge
		}
		for _, edge := range edges.Msg.GetEdges() {
			key := [2]string{edge.Tail, edge.Head}
			if expected, ok := wantEdges[key]; !ok || !proto.Equal(edge, expected) {
				t.Fatal("plural Add changed an Edge value or nil/future expiration")
			}
			delete(wantEdges, key)
		}
		stableGraph := f.graph.SnapshotReplication()
		canonicalizeReceiptWireGraph(&stableGraph)
		stableLog, _, _ := f.dataRuntime.MutationLogStats()
		stableReceipts := f.dataRuntime.ReceiptStats()
		requireUnchanged := func(name string) {
			t.Helper()
			graph := f.graph.SnapshotReplication()
			canonicalizeReceiptWireGraph(&graph)
			log, _, _ := f.dataRuntime.MutationLogStats()
			receipts := f.dataRuntime.ReceiptStats()
			if !reflect.DeepEqual(stableGraph, graph) || log != stableLog ||
				receipts.Entries != stableReceipts.Entries || receipts.Bytes != stableReceipts.Bytes {
				t.Fatalf("%s changed graph, mutation log, or receipt rows", name)
			}
		}
		replayed, err := f.data.AddEdges(ctx, securityWireRequest(token, proto.Clone(batch).(*pb.AddEdgesRequest)))
		if err != nil {
			t.Fatalf("plural Add replay: %v", err)
		}
		requireWeights("replay", replayed.Msg)
		requireUnchanged("same-intent replay")
		changed := proto.Clone(batch).(*pb.AddEdgesRequest)
		changed.Edges[1].Weight = 3
		if _, err := f.data.AddEdges(ctx, securityWireRequest(token, changed)); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Fatalf("changed plural Add intent = %v, want InvalidArgument", err)
		}
		requireUnchanged("changed-intent rejection")
		for i, status := range requireStatuses("after replay and rejection") {
			if !proto.Equal(status.GetReceipt(), originalStatuses[i].GetReceipt()) {
				t.Fatalf("replay or rejection changed original receipt[%d]", i)
			}
		}
		endpointKeys := make([]string, len(endpoints))
		wantEndpoints := make(map[string]*pb.Vertex, len(endpoints))
		for i, vertex := range endpoints {
			endpointKeys[i] = vertex.Key
			wantEndpoints[vertex.Key] = vertex
		}
		read, err := f.data.GetVertices(ctx, securityWireRequest(token, &pb.GetVerticesRequest{Keys: endpointKeys}))
		if err != nil || len(read.Msg.GetMissing()) != 0 || len(read.Msg.GetVertices()) != len(endpoints) {
			t.Fatalf("plural Add prepared endpoints = %v, %v", read, err)
		}
		for _, vertex := range read.Msg.GetVertices() {
			if expected, ok := wantEndpoints[vertex.Key]; !ok || !proto.Equal(vertex, expected) {
				t.Fatal("plural Add, replay, or rejection changed endpoint values or expirations")
			}
			delete(wantEndpoints, vertex.Key)
		}
	})
}

// Receipt-less standalone Create shares the staged publication classifier even
// when no receipt Store is installed. Exercise its visible fail-stop over h2c.
func TestStagedPublicationWALSentinels_RealConnectWire(t *testing.T) {
	for _, sentinel := range []error{mutationlog.ErrClosed, mutationlog.ErrSeqExhausted} {
		for _, definite := range []bool{false, true} {
			t.Run(fmt.Sprintf("%v/definite=%v", sentinel, definite), func(t *testing.T) {
				wal := &stagedPublicationFaultWAL{cause: sentinel}
				if definite {
					wal.cause = &mutationlog.DefiniteWALAbort{Cause: sentinel}
				}
				cache := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](time.Hour)
				for _, key := range []string{"tail", "head"} {
					if err := cache.PutVertex(key, &pb.Vertex{Key: key}); err != nil {
						t.Fatal(err)
					}
				}
				log := mutationlog.New(mutationlog.Options{Capacity: 16, WAL: wal})
				t.Cleanup(func() { _ = log.Close() })
				node := hlc.NodeID{0x67}
				svc := service.NewLanternService(cache).
					WithReplication(log, hlc.New(node, hlc.Options{}), nil).
					WithTombstoneTTL(time.Hour)
				srv := newConnectTestServer(t, svc, nil)
				raw := graphv1connect.NewLanternServiceClient(h2cClient(), srv.url)
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				request := &pb.CreateEdgesRequest{Edges: []*pb.Edge{{Tail: "tail", Head: "head", Weight: 7}}}
				_, err := raw.CreateEdges(ctx, connect.NewRequest(request))
				wantCode := connect.CodeUnavailable
				if definite && errors.Is(sentinel, mutationlog.ErrSeqExhausted) {
					wantCode = connect.CodeResourceExhausted
				}
				if connect.CodeOf(err) != wantCode || wal.writes.Load() != 1 {
					t.Fatalf("first Create = %v, writes=%d, want code %v and one write", err, wal.writes.Load(), wantCode)
				}
				if _, live := cache.GetWeight("tail", "head"); live || log.Len() != 0 || svc.LocalSeq(node) != 0 {
					t.Fatal("failed WAL published graph/log/origin state")
				}
				_, readErr := raw.GetVertex(ctx, connect.NewRequest(&pb.GetVertexRequest{Key: "tail"}))
				_, retryErr := raw.CreateEdges(ctx, connect.NewRequest(request))
				if !definite {
					if connect.CodeOf(readErr) != connect.CodeFailedPrecondition || connect.CodeOf(retryErr) != connect.CodeFailedPrecondition || wal.writes.Load() != 1 {
						t.Fatalf("uncertain service remained available: read=%v retry=%v writes=%d", readErr, retryErr, wal.writes.Load())
					}
					return
				}
				if readErr != nil || retryErr != nil || wal.writes.Load() != 2 || log.Len() != 1 || svc.LocalSeq(node) != 1 {
					t.Fatalf("definite abort did not permit one retry: read=%v retry=%v writes=%d", readErr, retryErr, wal.writes.Load())
				}
				edge, err := raw.GetEdge(ctx, connect.NewRequest(&pb.GetEdgeRequest{Tail: "tail", Head: "head"}))
				if err != nil || edge.Msg.GetEdge().GetWeight() != 7 {
					t.Fatalf("retried Create graph = %v, %v", edge, err)
				}
			})
		}
	}
}

type stagedPublicationFaultWAL struct {
	cause  error
	writes atomic.Int32
}

func (w *stagedPublicationFaultWAL) Write(mutationlog.Entry) error {
	if w.writes.Add(1) == 1 {
		return w.cause
	}
	return nil
}

type initialMixedWireTransport struct {
	inner    http.RoundTripper
	requests atomic.Int64
}

func (c *initialMixedWireTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if strings.HasSuffix(request.URL.Path, "/MutateGraph") {
		c.requests.Add(1)
	}
	return c.inner.RoundTrip(request)
}

func (c *initialMixedWireTransport) CloseIdleConnections() {
	if closer, ok := c.inner.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

type mixedReceiptCut struct {
	WholeState service.ReceiptWholeStateCapture
	NodeID     hlc.NodeID
	Generation [16]byte
	Seq        uint64
	Digest     [32]byte
}

type initialMixedWireState struct {
	cut                    mixedReceiptCut
	graph                  graphcache.ReplicationSnapshot[string, *pb.Vertex]
	stats                  mutationreceipt.Stats
	logLength, logCapacity int
	logEvicted             uint64
}

func captureInitialMixedWireState(ctx context.Context, wire receiptProtocolWireServer) (initialMixedWireState, error) {
	source, policy, err := wire.runtime.ReceiptWholeStateBackupSource(wire.server.svc, wire.server.rep)
	if err != nil {
		return initialMixedWireState{}, err
	}
	before, err := wire.runtime.GraphStore().Read()
	if err != nil {
		return initialMixedWireState{}, err
	}
	witness, err := wire.runtime.TarpBackupWitness(before.Snapshot, before.Generation)
	if err := errors.Join(err, before.Close()); err != nil {
		return initialMixedWireState{}, err
	}
	whole, err := source.Capture(ctx, policy)
	if err != nil {
		return initialMixedWireState{}, err
	}
	after, err := wire.runtime.GraphStore().Read()
	if err != nil {
		return initialMixedWireState{}, err
	}
	if err := after.Close(); err != nil {
		return initialMixedWireState{}, err
	}
	if before.Revision != after.Revision {
		return initialMixedWireState{}, errors.New("concurrent mutation during receipt capture")
	}
	cut := mixedReceiptCut{WholeState: whole, NodeID: witness.NodeID, Generation: witness.ReceiptGeneration, Seq: witness.LocalSeq, Digest: witness.Digest}
	length, capacity, evicted := wire.runtime.MutationLogStats()
	graph := wire.runtime.GraphCache().SnapshotReplication()
	canonicalizeReceiptWireGraph(&graph)
	return initialMixedWireState{cut: cut, graph: graph, stats: wire.runtime.ReceiptStats(),
		logLength: length, logCapacity: capacity, logEvicted: evicted}, nil
}

// This proof is deliberately restricted to this fixture's empty initial cut.
// Capture obtains a healthy exclusive committed cut, but does not
// expose private admission-reader counts or prove those private locks absent.
func (s initialMixedWireState) emptyHeader() (*pb.SnapshotHeader, error) {
	frames := s.cut.WholeState.Graph
	if len(frames) != 2 || frames[0].GetHeader() == nil || frames[1].GetFooter() == nil ||
		!proto.Equal(frames[1].GetFooter(), &pb.SnapshotFooter{}) ||
		s.cut.NodeID == (hlc.NodeID{}) || s.cut.Generation == ([16]byte{}) ||
		s.cut.Seq != 0 || s.cut.Digest != ([32]byte{}) ||
		s.logLength != 0 || s.logCapacity <= 0 || s.logEvicted != 0 ||
		len(s.cut.WholeState.Origins) != 0 || len(s.cut.WholeState.Receipts.Receipts) != 0 ||
		len(s.cut.WholeState.Retired.Epochs) != 0 || s.stats.Entries != 0 || s.stats.Bytes != 0 ||
		s.stats.OldestDeadlineMillis != 0 {
		return nil, errors.New("mixed fixture has no empty exact WAL/receipt publication cut")
	}
	header := frames[0].GetHeader()
	clock := header.GetCutoffHlc()
	highWater := s.cut.WholeState.Receipts.ClockHighWaterMillis
	if clock == nil || clock.GetWallNs() <= 0 || !bytes.Equal(clock.GetNodeId(), s.cut.NodeID[:]) ||
		header.GetCutoffLocalSeq() != 0 || len(header.GetCutoffSeqPerOrigin()) != 0 ||
		header.GetFormat() != pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT || header.GetReceiptMetadata() != nil ||
		highWater <= 0 || highWater > clock.GetWallNs()/int64(time.Millisecond) ||
		s.stats.HighWaterMillis != highWater || s.cut.WholeState.Retired.ClockHighWaterMillis != highWater ||
		s.cut.WholeState.Policy.ClockHighWater.UnixMilli() != highWater {
		return nil, errors.New("mixed fixture has inconsistent clock/cut metadata")
	}
	return header, nil
}

func unchangedInitialMixedWireState(before, after initialMixedWireState) error {
	a, err := before.emptyHeader()
	if err != nil {
		return err
	}
	b, err := after.emptyHeader()
	if err != nil {
		return err
	}
	if before.cut.Seq != after.cut.Seq || before.cut.Digest != after.cut.Digest || before.cut.NodeID != after.cut.NodeID ||
		before.cut.Generation != after.cut.Generation ||
		before.logLength != after.logLength || before.logCapacity != after.logCapacity || before.logEvicted != after.logEvicted ||
		!reflect.DeepEqual(before.graph, after.graph) || !reflect.DeepEqual(before.cut.WholeState.Origins, after.cut.WholeState.Origins) {
		return errors.New("mixed refusal changed WAL/graph/log/origin/runtime state")
	}
	// Store.Begin can advance high-water without committing rows. Capture itself
	// advances HLC. Only those two observations (and their exact copies in the
	// cut metadata) may differ; all payload/policy/accounting fields remain.
	if after.stats.HighWaterMillis < before.stats.HighWaterMillis ||
		b.GetCutoffHlc().GetWallNs() < a.GetCutoffHlc().GetWallNs() ||
		(b.GetCutoffHlc().GetWallNs() == a.GetCutoffHlc().GetWallNs() && b.GetCutoffHlc().GetLogical() < a.GetCutoffHlc().GetLogical()) {
		return errors.New("mixed refusal moved monotonic clock observations backwards")
	}
	statsA, statsB := before.stats, after.stats
	statsA.HighWaterMillis, statsB.HighWaterMillis = 0, 0
	receiptsA, receiptsB := before.cut.WholeState.Receipts, after.cut.WholeState.Receipts
	receiptsA.ClockHighWaterMillis, receiptsB.ClockHighWaterMillis = 0, 0
	retiredA, retiredB := before.cut.WholeState.Retired, after.cut.WholeState.Retired
	retiredA.ClockHighWaterMillis, retiredB.ClockHighWaterMillis = 0, 0
	policyA, policyB := before.cut.WholeState.Policy, after.cut.WholeState.Policy
	policyA.ClockHighWater, policyB.ClockHighWater = time.Time{}, time.Time{}
	headerA, headerB := proto.Clone(a).(*pb.SnapshotHeader), proto.Clone(b).(*pb.SnapshotHeader)
	headerA.CutoffHlc.WallNs, headerB.CutoffHlc.WallNs = 0, 0
	headerA.CutoffHlc.Logical, headerB.CutoffHlc.Logical = 0, 0
	if statsA != statsB || !reflect.DeepEqual(receiptsA, receiptsB) || !reflect.DeepEqual(retiredA, retiredB) ||
		policyA != policyB || !proto.Equal(headerA, headerB) {
		return errors.New("mixed refusal changed receipt rows, policy, accounting or cut metadata")
	}
	return nil
}

var initialMixedWireStages = []string{
	"admission", "operation_budget", "receipt_runtime", "receipt_context", "prepare_items",
	"replication_lock_wait", "origin_lock_wait", "receipt_begin", "receipt_reserve", "prepare_local_mutation",
	"clock_floor", "graph_begin", "graph_staged", "validate_envelope", "stage_origin", "stage_receipt",
	"check_before_wal", "publication_enter", "publication_complete",
}

func initialMixedWireStagesValid(events []decisiontrace.Event, dropped uint64, previous uint64, published bool) (uint64, error) {
	if dropped != 0 || len(events) < 12 || len(events) > len(initialMixedWireStages) ||
		(published && len(events) != len(initialMixedWireStages)) || (!published && len(events) > 17) {
		return 0, errors.New("mixed call has incomplete, lossy or published admission evidence")
	}
	object := events[0].Object
	var prior int64
	for i, event := range events {
		if object <= previous || event.Object != object || event.Kind != "graph_mutation" || event.Reason != "progress" ||
			event.Stage != initialMixedWireStages[i] || event.Elapsed < prior {
			return 0, errors.New("mixed call stages are reordered, duplicated or belong to another call")
		}
		prior = event.Elapsed
	}
	budget := events[1]
	if !budget.HasDeadline || budget.DeadlineLeft <= 0 || budget.DeadlineLeft > int64(time.Second) {
		return 0, errors.New("mixed call did not enter the original one-second operation budget")
	}
	return object, nil
}

// This is explicit fixture preparation, never an SDK or transport retry. Each
// call must send once, and only a fully proven empty prepublication refusal may
// acquire again. The caller's original context/identity/intent are not replaced.
func acquireInitialMixedWire(t testing.TB, ctx context.Context,
	call func(context.Context) (client.GraphMutationResult, error),
	state func(context.Context) (initialMixedWireState, error), requests func() int64,
) (client.GraphMutationResult, error) {
	t.Helper()
	if err := ctx.Err(); err != nil {
		return client.GraphMutationResult{}, err
	}
	before, err := state(ctx)
	if err != nil {
		return client.GraphMutationResult{}, err
	}
	if _, err := before.emptyHeader(); err != nil {
		return client.GraphMutationResult{}, err
	}
	var previous uint64
	var lastRefusal error
	for attempt := 1; attempt <= 4; attempt++ {
		if err := ctx.Err(); err != nil {
			return client.GraphMutationResult{}, errors.Join(err, lastRefusal)
		}
		capture := decisiontrace.Start(64)
		if capture == nil {
			return client.GraphMutationResult{}, errors.Join(errors.New("mixed call diagnostic window is already owned"), lastRefusal)
		}
		var start int64
		result, callErr := func() (client.GraphMutationResult, error) {
			defer capture.Stop()
			start = requests()
			return call(ctx)
		}()
		events, dropped := capture.Drain()
		if requests()-start != 1 {
			return client.GraphMutationResult{}, errors.Join(errors.New("mixed SDK invocation did not send exactly once"), callErr)
		}
		object, err := initialMixedWireStagesValid(events, dropped, previous, callErr == nil)
		if err != nil {
			return client.GraphMutationResult{}, errors.Join(err, callErr)
		}
		previous = object
		t.Logf("initial mixed wire acquisition attempt=%d code=%v stages=%d", attempt, connect.CodeOf(callErr), len(events))
		if callErr == nil {
			return result, nil
		}
		var wireErr *connect.Error
		if !errors.Is(callErr, client.ErrResourceExhausted) || !errors.As(callErr, &wireErr) ||
			wireErr.Code() != connect.CodeResourceExhausted || wireErr.Message() != graphcache.ErrGraphMutationBudget.Error() ||
			len(result.Vertices) != 0 || len(result.Edges) != 0 || ctx.Err() != nil {
			return client.GraphMutationResult{}, fmt.Errorf("mixed refusal is not definite original-context Core admission: %w", errors.Join(callErr, ctx.Err()))
		}
		lastRefusal = callErr
		after, err := state(ctx)
		if err != nil {
			return client.GraphMutationResult{}, errors.Join(err, callErr)
		}
		if err := unchangedInitialMixedWireState(before, after); err != nil {
			return client.GraphMutationResult{}, errors.Join(err, callErr)
		}
		before = after
	}
	return client.GraphMutationResult{}, errors.Join(errors.New("initial mixed wire acquisition exhausted four proven refusals"), lastRefusal)
}

func TestInitialMixedWireAdmissionProof(t *testing.T) {
	// These are deterministic orchestration doubles, not evidence that a real
	// Core budget refusal occurred. The real SDK/wire case below stays separate.
	emptyState := func(t testing.TB, highWater int64) initialMixedWireState {
		t.Helper()
		policy := mutationreceipt.Config{Epoch: mutationreceipt.Epoch{1}, Retention: time.Hour,
			MaxEntries: 32, MaxBytes: 1 << 20, ClockHighWater: time.UnixMilli(highWater)}
		store, err := mutationreceipt.New(policy)
		if err != nil {
			t.Fatal(err)
		}
		receipts, err := store.Snapshot()
		if err != nil {
			t.Fatal(err)
		}
		retired, err := mutationreceipt.RetiredCatalogSnapshotFromActive(policy, receipts)
		if err != nil {
			t.Fatal(err)
		}
		node := hlc.NodeID{0x65}

		// Capture returns intermediate graph frames; receipt metadata
		// is attached only by the later PrepareReceiptSnapshotFrames step.
		header := &pb.SnapshotHeader{CutoffHlc: &pb.HLCTimestamp{WallNs: highWater * int64(time.Millisecond), NodeId: node[:]},
			Format: pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT}
		return initialMixedWireState{cut: mixedReceiptCut{
			WholeState: service.ReceiptWholeStateCapture{Graph: []*pb.SnapshotResponse{
				{Entry: &pb.SnapshotResponse_Header{Header: header}}, {Entry: &pb.SnapshotResponse_Footer{Footer: &pb.SnapshotFooter{}}},
			}, Receipts: receipts, Retired: retired, Policy: policy},

			NodeID: node, Generation: [16]byte{1}}, stats: store.Stats(), logCapacity: 16}
	}
	for _, tc := range []struct {
		name      string
		refusals  int
		mode      string
		wantCalls int
		wantErr   bool
	}{
		{name: "initial success", wantCalls: 1},
		{name: "one proven refusal retains the original context", refusals: 1, wantCalls: 2},
		{name: "four refusals never make a fifth call", refusals: 5, wantCalls: 4, wantErr: true},
		{name: "different capacity error", refusals: 1, mode: "message", wantCalls: 1, wantErr: true},
		{name: "missing SDK sentinel", refusals: 1, mode: "sdk", wantCalls: 1, wantErr: true},
		{name: "ambiguous transport error", refusals: 1, mode: "unavailable", wantCalls: 1, wantErr: true},
		{name: "partial typed result", refusals: 1, mode: "result", wantCalls: 1, wantErr: true},
		{name: "original context expires", refusals: 1, mode: "cancel", wantCalls: 1, wantErr: true},
		{name: "two transport sends", refusals: 1, mode: "twice", wantCalls: 1, wantErr: true},
		{name: "no transport send", refusals: 1, mode: "no send", wantCalls: 1, wantErr: true},
		{name: "missing observation", refusals: 1, mode: "missing", wantCalls: 1, wantErr: true},
		{name: "lossy observation", refusals: 1, mode: "drops", wantCalls: 1, wantErr: true},
		{name: "another call object", refusals: 1, mode: "object", wantCalls: 1, wantErr: true},
		{name: "reordered observation", refusals: 1, mode: "order", wantCalls: 1, wantErr: true},
		{name: "publication already entered", refusals: 1, mode: "publication", wantCalls: 1, wantErr: true},
		{name: "operation budget changed", refusals: 1, mode: "budget", wantCalls: 1, wantErr: true},
		{name: "WAL bytes changed", refusals: 1, mode: "wal", wantCalls: 1, wantErr: true},
		{name: "runtime generation changed", refusals: 1, mode: "generation", wantCalls: 1, wantErr: true},
		{name: "receipt accounting changed", refusals: 1, mode: "accounting", wantCalls: 1, wantErr: true},
		{name: "receipt policy changed", refusals: 1, mode: "policy", wantCalls: 1, wantErr: true},
		{name: "graph cut metadata changed", refusals: 1, mode: "graph", wantCalls: 1, wantErr: true},
		{name: "intermediate graph shape changed", refusals: 1, mode: "metadata", wantCalls: 1, wantErr: true},
		{name: "clock moved backwards", refusals: 1, mode: "clock", wantCalls: 1, wantErr: true},
		{name: "capture failed after refusal", refusals: 1, mode: "capture", wantCalls: 1, wantErr: true},
		{name: "diagnostic window unavailable", mode: "window", wantCalls: 0, wantErr: true},
		{name: "context already canceled", mode: "canceled", wantCalls: 0, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.mode == "canceled" {
				cancel()
			}
			if tc.mode == "window" {
				capture := decisiontrace.Start(1)
				if capture == nil {
					t.Fatal("test diagnostic window unavailable")
				}
				defer capture.Stop()
			}
			calls, sent := 0, int64(0)
			_, err := acquireInitialMixedWire(t, ctx, func(callCtx context.Context) (client.GraphMutationResult, error) {
				if callCtx != ctx {
					t.Fatal("fixture replaced its original caller context")
				}
				calls++
				sent++
				switch tc.mode {
				case "twice":
					sent++
				case "no send":
					sent--
				}
				refused := calls <= tc.refusals
				limit := len(initialMixedWireStages)
				if refused {
					limit = 12
				}
				switch tc.mode {
				case "missing":
					limit = 0
				case "publication":
					limit = 18
				}
				object := decisiontrace.NextID()
				for i := 0; i < limit; i++ {
					event := decisiontrace.Event{Kind: "graph_mutation", Object: object, Stage: initialMixedWireStages[i], Reason: "progress",
						Elapsed: int64(i), HasDeadline: i > 0, DeadlineLeft: int64(time.Second) - int64(i)}
					if i == 5 && tc.mode == "object" {
						event.Object++
					} else if i == 5 && tc.mode == "order" {
						event.Stage = initialMixedWireStages[i+1]
					} else if i == 1 && tc.mode == "budget" {
						event.DeadlineLeft = int64(2 * time.Second)
					}
					decisiontrace.Emit(event)
				}
				if tc.mode == "drops" {
					for i := 0; i < 80; i++ {
						decisiontrace.Emit(decisiontrace.Event{Kind: "graph_mutation", Object: object, Stage: "admission"})
					}
				}
				if !refused {
					return client.GraphMutationResult{}, nil
				}
				if tc.mode == "cancel" {
					cancel()
				}
				wireErr := connect.NewError(connect.CodeResourceExhausted, errors.New(graphcache.ErrGraphMutationBudget.Error()))
				switch tc.mode {
				case "message":
					wireErr = connect.NewError(connect.CodeResourceExhausted, errors.New("different capacity refusal"))
				case "sdk":
					return client.GraphMutationResult{}, wireErr
				case "unavailable":
					return client.GraphMutationResult{}, errors.Join(client.ErrUnavailable, connect.NewError(connect.CodeUnavailable, errors.New("unknown outcome")))
				case "result":
					return client.GraphMutationResult{Vertices: []client.VertexPutReceiptResult{{Key: "partial"}}}, errors.Join(client.ErrResourceExhausted, wireErr)
				}
				return client.GraphMutationResult{}, errors.Join(client.ErrResourceExhausted, wireErr)
			}, func(callCtx context.Context) (initialMixedWireState, error) {
				if callCtx != ctx {
					t.Fatal("fixture replaced its capture context")
				}
				s := emptyState(t, 100+int64(calls))
				if calls > 0 {
					switch tc.mode {
					case "capture":
						return initialMixedWireState{}, errors.New("capture failed")
					case "wal":
						s.cut.Digest[0]++
					case "generation":
						s.cut.Generation[0]++
					case "accounting":
						s.stats.LocalAdmissionRejects++
					case "policy":
						s.cut.WholeState.Policy.MaxBytes++
					case "graph":
						s.cut.WholeState.Graph[0].GetHeader().NamespaceFormat = "changed"
					case "metadata":
						s.cut.WholeState.Graph[0].GetHeader().ReceiptMetadata = &pb.SnapshotReceiptMetadata{}
					case "clock":
						s = emptyState(t, 99)
					}
				}
				return s, nil
			}, func() int64 { return sent })
			if (err != nil) != tc.wantErr || calls != tc.wantCalls {
				t.Fatalf("initial acquisition calls=%d err=%v; want calls=%d error=%t", calls, err, tc.wantCalls, tc.wantErr)
			}
			if tc.wantErr && calls > 0 {
				var wireErr *connect.Error
				if !errors.As(err, &wireErr) {
					t.Fatal("fixture proof failure hid the original wire error", err)
				}
			}
			if tc.mode != "window" && decisiontrace.Enabled() {
				t.Fatal("fixture retained a diagnostic capture")
			}
		})
	}
}

// The minimal mixed facade stays one-shot over the real Connect handler and
// production search projection, including replay after durable restart.
// This isolates the data contract; the native current-security gate separately
// exercises the same facade through production ingress and authorization.
func TestGraphMutationGoSDKRealConnectAndRestart(t *testing.T) {
	wire := newUnactivatedReceiptProtocolWireServer(t, hlc.NodeID{0x65}, 32)
	if err := wire.runtime.ActivatePublicReceipts(wire.server.svc, wire.server.rep); err != nil {
		t.Fatal(err)
	}
	transport := &initialMixedWireTransport{inner: h2cClient().Transport}
	sdk, err := client.NewLantern(wire.server.url, client.WithHTTPClient(&http.Client{Transport: transport}))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sdk.Close() }()
	cap, err := sdk.GetReceiptCapability(t.Context())
	if err != nil || cap.GraphMutation == nil {
		t.Fatal(cap, err)
	}
	identity, err := sdk.NewGraphMutationReceiptContext(cap, 3)
	if err != nil {
		t.Fatal(err)
	}
	id, err := sdk.NewContribID()
	if err != nil {
		t.Fatal(err)
	}
	vertices := []client.VertexInput{{Key: "mixed:a", Value: "first"}, {Key: "mixed:b", Value: "second"}}
	edges := []client.EdgeAddReceiptInput{{Edge: client.EdgeInput{Tail: "mixed:a", Head: "mixed:b", Weight: 2}, ContribID: id}}
	ctx := t.Context()
	originalVertices := append([]client.VertexInput(nil), vertices...)
	originalEdges := append([]client.EdgeAddReceiptInput(nil), edges...)
	originalIdentity := identity
	originalIdentity.OperationIDs = append([]client.ReceiptOperationID(nil), identity.OperationIDs...)
	intentUnchanged := func() bool {
		return reflect.DeepEqual(vertices, originalVertices) && reflect.DeepEqual(edges, originalEdges) && reflect.DeepEqual(identity, originalIdentity)
	}
	first, err := acquireInitialMixedWire(t, ctx, func(callCtx context.Context) (client.GraphMutationResult, error) {
		return sdk.MutateGraph(callCtx, vertices, edges, identity)
	}, func(callCtx context.Context) (initialMixedWireState, error) {
		if !intentUnchanged() {
			return initialMixedWireState{}, errors.New("initial mixed SDK call changed its original intent or identity")
		}
		return captureInitialMixedWireState(callCtx, wire)
	}, transport.requests.Load)
	if !intentUnchanged() {
		t.Fatal("initial mixed SDK call changed its original intent or identity", err)
	}
	if err != nil || len(first.Vertices) != 2 || len(first.Edges) != 1 || first.Edges[0].EffectiveWeight != 2 {
		t.Fatal(first, err)
	}
	admitted, err := captureInitialMixedWireState(ctx, wire)
	if err != nil || admitted.cut.Seq != 1 || admitted.logLength != 1 || admitted.logEvicted != 0 ||
		len(admitted.cut.WholeState.Receipts.Receipts) != 3 || len(admitted.cut.WholeState.Origins) != 1 ||
		admitted.cut.WholeState.Origins[0].LastSeq != 1 {
		t.Fatal("initial SDK call did not publish exactly one complete group", err)
	}
	requests := transport.requests.Load()
	repeated, err := sdk.MutateGraph(t.Context(), vertices, edges, identity)
	if err != nil || !reflect.DeepEqual(first, repeated) || transport.requests.Load()-requests != 1 {
		t.Fatal(repeated, err)
	}
	changed := append([]client.EdgeAddReceiptInput(nil), edges...)
	changed[0].Edge.Weight++
	requests = transport.requests.Load()
	if _, err := sdk.MutateGraph(t.Context(), vertices, changed, identity); !errors.Is(err, client.ErrInvalidArgument) {
		t.Fatal("changed intent accepted", err)
	}
	if transport.requests.Load()-requests != 1 {
		t.Fatal("changed-intent SDK invocation was not one-shot")
	}
	drop := &dropFirstReceiptResponseTransport{inner: h2cClient().Transport, pathSuffix: "/MutateGraph"}
	lostTransport := &initialMixedWireTransport{inner: drop}
	lostSDK, err := client.NewLantern(wire.server.url, client.WithHTTPClient(&http.Client{Transport: lostTransport}))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lostSDK.Close() }()
	// Drop a confirmed duplicate's response: one-shot delivery returns unknown
	// without executing a second attempt; read-only status resolves each member.
	if _, err := lostSDK.MutateGraph(t.Context(), vertices, edges, identity); err == nil || lostTransport.requests.Load() != 1 {
		t.Fatal("lost response unexpectedly succeeded")
	}
	for _, id := range identity.OperationIDs {
		status, err := sdk.GetReceiptStatus(t.Context(), id)
		if err != nil || status.State != client.ReceiptConfirmed || status.Receipt.ItemCount != 3 {
			t.Fatal(status, err)
		}
	}
	captured, err := captureInitialMixedWireState(t.Context(), wire)
	if err != nil {
		t.Fatal(err)
	}
	capture := captured.cut
	if len(capture.WholeState.Receipts.Receipts) != 3 || capture.Seq != 1 || len(capture.WholeState.Origins) != 1 || capture.WholeState.Origins[0].LastSeq != 1 {
		t.Fatal("incomplete mixed cut")
	}
	// Borrowed Snapshot frames and heterogeneous Originals must survive
	// native baseline staging as one detached cut.
	whole := capture.WholeState
	codec := backup.ReceiptBaselineCodec{}
	const borrowedGraphFrames = false
	candidate, frames, err := codec.StageReceiptBaselineCapture(ctx, whole, borrowedGraphFrames, whole.Policy, wire.config.DefaultTTL, wire.config.ConfigureGraph)
	if err != nil {
		t.Fatal(err)
	}
	header := whole.Graph[0].GetHeader()
	cutoff := header.GetCutoffHlc()
	if candidate == nil || candidate.Graph == nil || candidate.Receipts == nil ||
		candidate.Policy != whole.Policy || candidate.NamespaceFormat != header.GetNamespaceFormat() ||
		candidate.CutoffLocalSeq != capture.Seq || candidate.CutoffHLC.WallNs != cutoff.GetWallNs() ||
		candidate.CutoffHLC.Logical != cutoff.GetLogical() || !bytes.Equal(candidate.CutoffHLC.NodeID[:], cutoff.GetNodeId()) ||
		!reflect.DeepEqual(candidate.Origins, whole.Origins) || len(frames) != len(whole.Graph) {
		t.Fatal("incomplete staged baseline")
	}
	for i, frame := range frames {
		if frame == whole.Graph[i] || !proto.Equal(frame, whole.Graph[i]) {
			t.Fatalf("staged Snapshot frame %d changed or aliased capture", i)
		}
	}
	active, err := candidate.Receipts.Snapshot()
	if err != nil || !reflect.DeepEqual(active, whole.Receipts) {
		t.Fatalf("staging changed mixed Originals: %v", err)
	}
	stagedGraph := candidate.Graph.SnapshotReplication()
	canonicalizeReceiptWireGraph(&stagedGraph)
	wantGraph := captured.graph
	if len(stagedGraph.Graph.Vertices) != len(wantGraph.Graph.Vertices) {
		t.Fatal("staging changed mixed Vertex count")
	}
	for i, got := range stagedGraph.Graph.Vertices {
		want := wantGraph.Graph.Vertices[i]
		if got.Key != want.Key || !proto.Equal(got.Value, want.Value) || got.HLC != want.HLC || !got.Expiration.Equal(want.Expiration) {
			t.Fatalf("staging changed mixed Vertex %q", want.Key)
		}
	}
	stagedGraph.Graph.Vertices, wantGraph.Graph.Vertices = nil, nil
	if !reflect.DeepEqual(stagedGraph, wantGraph) {
		t.Fatal("staging changed mixed Edge contributions or causal state")
	}
	wantDigest, wantSize, err := codec.DigestCombinedReceiptBaseline(ctx, whole)
	if err != nil {
		t.Fatal(err)
	}
	whole.Graph, whole.Receipts, whole.Origins, whole.Retired = frames, active, candidate.Origins, candidate.Retired
	digest, size, err := codec.DigestCombinedReceiptBaseline(ctx, whole)
	if err != nil || digest != wantDigest || size != wantSize {
		t.Fatalf("staging changed mixed baseline identity: got %x/%d, want %x/%d: %v", digest, size, wantDigest, wantSize, err)
	}
	wire.server.srv.Close()
	if err := wire.runtime.Close(); err != nil {
		t.Fatal(err)
	}
	recovered, err := service.OpenReceiptDatabase(t.Context(), wire.config, false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = recovered.Close() }()
	if v, live := recovered.GraphCache().GetVertex("mixed:a"); !live || v.GetString_() != "first" {
		t.Fatal(v, live)
	}
	if weight, live := recovered.GraphCache().GetWeight("mixed:a", "mixed:b"); !live || weight != 2 {
		t.Fatal(weight, live)
	}
}

func TestGraphMutationRetainedSourceBoundary_RealConnectWire(t *testing.T) {
	const (
		maxRows = 4096
		batch   = 256
		tail    = "mixed-boundary:tail"
		head    = "mixed-boundary:head"
		value   = "admitted"
	)
	ctx := t.Context()
	node := hlc.NodeID{0x65}
	wire := newReceiptProtocolWireServer(t, node, 32)
	newSDK := func(target receiptProtocolWireServer) *client.Lantern {
		t.Helper()
		sdk, err := client.NewLantern(target.server.url, client.WithHTTPClient(h2cClient()))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = sdk.Close() })
		return sdk
	}
	sdk := newSDK(wire)
	if _, err := sdk.PutVertices(ctx, []client.VertexInput{{Key: tail, Value: "seed"}, {Key: head, Value: "head"}}); err != nil {
		t.Fatal(err)
	}
	contribution := func(index int) client.ContribID {
		var id client.ContribID
		binary.BigEndian.PutUint64(id[len(id)-8:], uint64(index))
		return id
	}
	edge := client.EdgeInput{Tail: tail, Head: head, Weight: 1}
	seed := make([]client.EdgeAddInput, batch)
	for base := 0; base < maxRows; base += batch {
		for i := range seed {
			seed[i] = client.EdgeAddInput{Edge: edge, ContribID: contribution(base + i + 1)}
		}
		weights, err := sdk.AddEdgesWithIDs(ctx, seed)
		if err != nil || len(weights) != batch {
			t.Fatalf("seed Sources %d–%d: weights=%d, error=%v", base+1, base+batch, len(weights), err)
		}
		for i, weight := range weights {
			if want := float32(base + i + 1); weight != want {
				t.Fatalf("seed Source %d: weight %v, want %v", base+i+1, weight, want)
			}
		}
	}
	requireSources := func(target receiptProtocolWireServer, count int) {
		t.Helper()
		edges := target.runtime.GraphCache().SnapshotReplication().Graph.Edges
		if len(edges) != 1 || edges[0].Tail != tail || edges[0].Head != head || len(edges[0].Contributions) != count {
			t.Fatalf("expected one %s -> %s bucket with %d retained Sources", tail, head, count)
		}
		seen := make(map[graphcache.ContribID]bool, count)
		for _, source := range edges[0].Contributions {
			seen[source.ContribID] = true
		}
		for i := 1; i <= count; i++ {
			if !seen[graphcache.ContribID(contribution(i))] {
				t.Fatalf("retained Source %d is missing", i)
			}
		}
	}
	requireSources(wire, maxRows)
	readCut := func(target receiptProtocolWireServer) service.TarpBackupWitness {
		t.Helper()
		view, err := target.runtime.GraphStore().Read()
		if err != nil {
			t.Fatal(err)
		}
		cut, err := target.runtime.TarpBackupWitness(view.Snapshot, view.Generation)
		if err := errors.Join(err, view.Close()); err != nil {
			t.Fatal(err)
		}
		// An admission attempt or reopen may durably advance trusted time.
		cut.ReceiptHighWaterMillis = 0
		return cut
	}
	before := readCut(wire)
	capability, err := sdk.GetReceiptCapability(ctx)
	if err != nil {
		t.Fatal(err)
	}
	admitted, err := sdk.NewGraphMutationReceiptContext(capability, 2)
	if err != nil {
		t.Fatal(err)
	}
	refused, err := sdk.NewGraphMutationReceiptContext(capability, 2)
	if err != nil {
		t.Fatal(err)
	}
	vertices := []client.VertexInput{{Key: tail, Value: value}}
	edge.Weight = 2
	adds := []client.EdgeAddReceiptInput{{Edge: edge, ContribID: contribution(maxRows + 1)}}
	const aggregate = float32(maxRows + 2)
	result, err := sdk.MutateGraph(ctx, vertices, adds, admitted)
	if err != nil || len(result.Vertices) != 1 || len(result.Edges) != 1 ||
		result.Vertices[0].OperationID != admitted.OperationIDs[0] || result.Vertices[0].Outcome != client.PutOutcomeAppliedAndLive ||
		result.Edges[0].OperationID != admitted.OperationIDs[1] || result.Edges[0].ContribID != adds[0].ContribID ||
		math.Float32bits(result.Edges[0].EffectiveWeight) != math.Float32bits(aggregate) {
		t.Fatalf("mixed admission with %d retained Sources: result=%+v, error=%v", maxRows, result, err)
	}
	after := readCut(wire)
	if after.LocalSeq != before.LocalSeq+1 || after.ReceiptCount != before.ReceiptCount+2 ||
		after.Digest == before.Digest || after.ReceiptDigest == before.ReceiptDigest || requireOriginSequence(t, wire.server.svc, node) != after.LocalSeq {
		t.Fatalf("mixed call did not publish one complete cut: before=%+v after=%+v", before, after)
	}

	admittedIDs := [][]byte{admitted.OperationIDs[0].Bytes(), admitted.OperationIDs[1].Bytes()}
	refusedIDs := [][]byte{refused.OperationIDs[0].Bytes(), refused.OperationIDs[1].Bytes()}
	confirmed := receiptProtocolStatuses(t, ctx, wire, admittedIDs)
	for i, status := range confirmed {
		receipt := status.GetReceipt()
		if status.GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED ||
			!bytes.Equal(status.GetOperationId(), admittedIDs[i]) || !bytes.Equal(receipt.GetOperationId(), admittedIDs[i]) ||
			!bytes.Equal(receipt.GetLogicalCallId(), admitted.GroupID.Bytes()) ||
			receipt.GetItemIndex() != uint32(i) || receipt.GetItemCount() != 2 {
			t.Fatalf("confirmed receipt %d: %v", i, status)
		}
	}
	if confirmed[0].GetReceipt().GetOriginalResult().GetPutVertexOutcome() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE ||
		math.Float32bits(confirmed[1].GetReceipt().GetOriginalResult().GetAddEdgeEffectiveWeight()) != math.Float32bits(aggregate) {
		t.Fatalf("confirmed original results: %v", confirmed)
	}
	assertUnchanged := func(target receiptProtocolWireServer, sdk *client.Lantern) {
		t.Helper()
		oversize := []client.EdgeAddReceiptInput{{Edge: edge, ContribID: contribution(maxRows + 2)}}
		changed := []client.VertexInput{{Key: tail, Value: "refused"}}
		if rejected, err := sdk.MutateGraph(ctx, changed, oversize, refused); !errors.Is(err, client.ErrResourceExhausted) ||
			!strings.Contains(err.Error(), graphcache.ErrGraphMutationBudget.Error()) || len(rejected.Vertices)+len(rejected.Edges) != 0 {
			t.Fatalf("mixed call with %d retained Sources: result=%+v, error=%v", maxRows+1, rejected, err)
		}
		for i, status := range receiptProtocolStatuses(t, ctx, target, refusedIDs) {
			if status.GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_NOT_YET_OBSERVED || status.GetReceipt() != nil ||
				!bytes.Equal(status.GetOperationId(), refusedIDs[i]) {
				t.Fatalf("refused receipt %d: %v", i, status)
			}
		}
		for i, status := range receiptProtocolStatuses(t, ctx, target, admittedIDs) {
			if !proto.Equal(status, confirmed[i]) {
				t.Fatalf("confirmed receipt %d changed: got %v, want %v", i, status, confirmed[i])
			}
		}
		if replay, err := sdk.MutateGraph(ctx, vertices, adds, admitted); err != nil || !reflect.DeepEqual(replay, result) {
			t.Fatalf("replay at the larger preimage: got %+v, want %+v, error=%v", replay, result, err)
		}
		if v, err := sdk.GetVertex(ctx, tail); err != nil || v.GetString_() != value {
			t.Fatalf("committed vertex: %v, error=%v", v, err)
		}
		if e, err := sdk.GetEdge(ctx, tail, head); err != nil || math.Float32bits(e.GetWeight()) != math.Float32bits(aggregate) {
			t.Fatalf("committed edge: %v, error=%v", e, err)
		}
		requireSources(target, maxRows+1)
		if current := readCut(target); current != after || requireOriginSequence(t, target.server.svc, node) != after.LocalSeq {
			t.Fatalf("refusal or replay changed the committed cut: got %+v, want %+v", current, after)
		}
	}
	assertUnchanged(wire, sdk)

	wire.server.srv.Close()
	if err := wire.runtime.Close(); err != nil {
		t.Fatal(err)
	}
	recovered, err := service.OpenReceiptDatabase(ctx, wire.config, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = recovered.Close() })
	reopened := mountReceiptProtocolWireRuntime(t, recovered, wire.config, provider.NetConfig{}, 2*time.Hour, provider.ReceiptModeRestart)
	assertUnchanged(reopened, newSDK(reopened))
}

// This owner holds a fully collected/verified receipt candidate before the
// durable install. It does not fake an install or weaken collector validation.
type heldNativeReceiptInstallTarget struct {
	primary   *service.LanternService
	validated chan service.ReceiptWholeStateCapture
	release   chan struct{}
	finished  chan error
	installs  atomic.Int32
}

func (t *heldNativeReceiptInstallTarget) InstallOwnedReceiptBaseline(ctx context.Context, capture service.ReceiptWholeStateCapture) error {
	t.installs.Add(1)
	select {
	case t.validated <- capture:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-t.release:
	case <-ctx.Done():
		return ctx.Err()
	}
	err := t.primary.InstallOwnedReceiptBaseline(ctx, capture)
	t.finished <- err
	return err
}

type nativeReceiptTailPeer struct {
	*observedSnapshotPeer
	claims        atomic.Int32
	claimRequests chan *pb.SubscribeRequest
	rpcTimeout    time.Duration
}

func (p *nativeReceiptTailPeer) Snapshot(ctx context.Context, request *connect.Request[pb.SnapshotRequest], stream *connect.ServerStream[pb.SnapshotResponse]) error {
	if p.rpcTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, p.rpcTimeout)
		defer cancel()
	}
	return p.observedSnapshotPeer.Snapshot(ctx, request, stream)
}

func (p *nativeReceiptTailPeer) Subscribe(ctx context.Context, request *connect.Request[pb.SubscribeRequest], stream *connect.ServerStream[pb.SubscribeResponse]) error {
	if p.rpcTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, p.rpcTimeout)
		defer cancel()
	}
	if request.Header().Get(service.SnapshotTailHeader) != "" {
		p.claims.Add(1)
		select {
		case p.claimRequests <- proto.Clone(request.Msg).(*pb.SubscribeRequest):
		default:
		}
	}
	return p.observedSnapshotPeer.Subscribe(ctx, request, stream)
}

// TestDurableReceiptSnapshot_NativeTailHandoffAndRestart uses actual private
// workload TLS and signed membership. The native authority clock is a controlled
// test observation, never an external UTC/provider qualification.
// The receipt/WAL overflow case uses a configured eight-slot queue; the actual
// 512-slot maximum is covered by TestPeerPump_SnapshotTailCapacityBeforeFinish.
// This avoids making 513 synchronous WAL commits a native-deadline prerequisite;
// it does not retain the combined maximum-queue/durable-receipt stress coverage.
func TestDurableReceiptSnapshot_NativeTailHandoffAndRestart(t *testing.T) {
	for _, tc := range []struct {
		name, proof                                        string
		capacity, subscriberBuffer, seedWrites, tailWrites int
		queueFull                                          bool
	}{
		{name: "evicted ring uses owned tail", proof: "ring4 seed8 tail8", capacity: 4, subscriberBuffer: 16, seedWrites: 8, tailWrites: 8},
		{name: "unclaimed queue full replays retained ring", proof: "ring16 seed17 tail9 queue8", capacity: 16, subscriberBuffer: 8, seedWrites: 17, tailWrites: 9, queueFull: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testDurableReceiptNativeTailAndRestart(t, tc.capacity, tc.subscriberBuffer, tc.seedWrites, tc.tailWrites, tc.queueFull)
			t.Log(tc.proof)
		})
	}
}

func nativeReceiptTailMutationAt(t *testing.T, config mutationreceipt.Config, origin hlc.NodeID, seq uint64, acceptedAt time.Time) (*pb.Mutation, []byte) {
	t.Helper()
	logicalTail, logicalHead := fmt.Sprintf("native-tail-%d", seq-1), fmt.Sprintf("native-head-%d", seq-1)
	mutation, _ := durableFollowerReceiptMutationAt(t, config, origin, seq, logicalTail, logicalHead, acceptedAt)
	// Keep both identities distinct beyond one byte's range, even when all
	// receipts share an issuance millisecond. Exercise this separately from WAL IO.
	var entropy [24]byte
	entropy[0] = 0x39
	binary.BigEndian.PutUint64(entropy[16:], seq)
	id, err := mutationreceipt.NewID(config.Epoch, acceptedAt.Add(-time.Second), entropy)
	if err != nil {
		t.Fatal(err)
	}
	var group mutationreceipt.GroupID
	group[0] = 0x4a
	binary.BigEndian.PutUint64(group[len(group)-8:], seq)
	item := mutation.GetOp().GetReplicatedReceiptEdgeDelete().Items[0]
	item.Receipt.OperationId, item.Receipt.LogicalCallId = id.Bytes(), group[:]
	item.Key.Tail, item.Key.Head = "data:"+logicalTail, "data:"+logicalHead
	mutation.NamespaceFormat = "namespaced-v1"
	return mutation, id.Bytes()
}

func TestDurableReceiptSnapshot_NativeTailMutationIdentities(t *testing.T) {
	acceptedAt := time.Unix(1_800_000_000, 0)
	config := mutationreceipt.Config{Epoch: mutationreceipt.Epoch{0x42}, Retention: time.Hour, MaxEntries: 513, MaxBytes: 1 << 20, ClockHighWater: acceptedAt}
	ids, groups := make(map[mutationreceipt.ID]bool), make(map[mutationreceipt.GroupID]bool)
	for seq := uint64(1); seq <= 513; seq++ {
		mutation, rawID := nativeReceiptTailMutationAt(t, config, hlc.NodeID{0x73}, seq, acceptedAt)
		item := mutation.GetOp().GetReplicatedReceiptEdgeDelete().Items[0]
		id, err := mutationreceipt.DecodeID(rawID)
		if err != nil || !bytes.Equal(rawID, item.GetReceipt().GetOperationId()) || ids[id] {
			t.Fatalf("receipt %d has invalid or repeated operation ID: %v", seq, err)
		}
		group, err := mutationreceipt.DecodeGroupID(item.GetReceipt().GetLogicalCallId())
		if err != nil || groups[group] {
			t.Fatalf("receipt %d has invalid or repeated logical-call ID: %v", seq, err)
		}
		ids[id], groups[group] = true, true
	}
	if len(ids) != 513 || len(groups) != 513 {
		t.Fatalf("distinct fixture identities: operations=%d groups=%d, want 513 each", len(ids), len(groups))
	}
}

func testDurableReceiptNativeTailAndRestart(t *testing.T, capacity, subscriberBuffer, seedWrites, tailWrites int, queueFull bool) {
	setupCtx, cancelSetup := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancelSetup()
	qualifiedUTC := time.Now().UTC().Truncate(time.Millisecond)
	clockOwner, began := new(byte), time.Now()
	bounds := func() (time.Time, time.Time, error) { return qualifiedUTC, qualifiedUTC, nil }
	observe := func() (provider.PeerTimeObservation, error) {
		return peerWireObservation{clockOwner, qualifiedUTC, qualifiedUTC, time.Since(began)}, nil
	}
	var configs [2]service.ReceiptDatabaseConfig
	var durable [2]*service.ServingRuntime
	var replicas [2]*service.LanternReplicationService
	var source *nativeReceiptTailPeer
	drops := make(chan string, 1)
	fixture := newPeerSecurityFixture(t, peerSecurityOptions{
		Now: func() time.Time { return qualifiedUTC }, TimeBounds: bounds, Time: observe, IssuedBefore: time.Minute,
		Mount: func(f *peerSecurityFixture, index int, _ *service.ServingRuntime, mux *http.ServeMux) {
			config := durableReceiptWireConfig(filepath.Join(t.TempDir(), "native-receipt.wal"), hlc.NodeID{byte(index + 3)})
			config.NamespaceFormat = "namespaced-v1"
			config.Log = mutationlog.Options{Capacity: capacity, SubscriberBuffer: subscriberBuffer}
			if queueFull {
				// This is a fixture Store limit, independent of the unchanged
				// production tail's unchanged 512-entry maximum and byte ceilings.
				config.Receipt.MaxEntries = tailWrites
				if index == 0 {
					config.Log.OnDrop = func(cause string) {
						select {
						case drops <- cause:
						default:
						}
					}
				}
			}
			config.Now, config.Receipt.ClockHighWater = qualifiedUTC, qualifiedUTC
			runtime, err := service.OpenReceiptDatabase(t.Context(), config, true)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = runtime.Close() })
			primary := runtime.Executor().WithTombstoneTTL(2 * time.Hour)
			replica := runtime.Replication()
			if err := runtime.CertifyInstallation(primary, replica); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(replica.CloseSnapshotTails)
			configs[index], durable[index], replicas[index], f.primary[index] = config, runtime, replica, primary
			handler := service.NewLanternReplicationServiceConnectHandler(replica)
			if index == 0 {
				source = &nativeReceiptTailPeer{claimRequests: make(chan *pb.SubscribeRequest, 1), observedSnapshotPeer: &observedSnapshotPeer{
					LanternReplicationServiceHandler: handler, source: replica,
					headers: make(chan observedSnapshotHeader, 1),
				}}
				if queueFull {
					// Fixture preparation and durable follower commits are
					// separate work. Each source stream still gets the original
					// 15-second bound, including the reserved Snapshot deadline.
					source.rpcTimeout = 15 * time.Second
				}
				handler = source
			}
			_, mounted := graphv1connect.NewLanternReplicationServiceHandler(handler)
			for _, method := range []string{"PeerStatus", "Snapshot", "Subscribe"} {
				mux.Handle("/graph.v1.LanternReplicationService/"+method, mounted)
			}
		},
	})
	for sequence := range seedWrites {
		// Re-Put edges in the ring16 case: 17 publications force
		// bootstrap, while all nine later Deletes have
		// distinct live effects in the verified cut.
		index := sequence % tailWrites
		if _, err := fixture.primary[0].PutEdge(setupCtx, &pb.PutEdgeRequest{Edge: &pb.Edge{
			Tail: fmt.Sprintf("data:native-tail-%d", index), Head: fmt.Sprintf("data:native-head-%d", index),
			Weight: float32(index + 1), Expiration: timestamppb.New(qualifiedUTC.Add(time.Hour)),
		}}); err != nil {
			t.Fatalf("seed native durable edge %d: %v", index, err)
		}
	}
	cancelSetup()
	flowTimeout, convergenceTimeout := 15*time.Second, 2*time.Second
	if queueFull {
		// The source and follower each perform synchronous WAL commits.
		// This case budgets those sequential stages without extending either native
		// Snapshot/Subscribe stream beyond the 15-second fixture deadline.
		flowTimeout, convergenceTimeout = 30*time.Second, 15*time.Second
	}
	ctx, cancel := context.WithTimeout(t.Context(), flowTimeout)
	defer cancel()
	sourceOrigin, receiptOrigin := configs[0].NodeID, hlc.NodeID{0x73}
	sourceHex, receiptHex := hex.EncodeToString(sourceOrigin[:]), hex.EncodeToString(receiptOrigin[:])
	seedStatus, err := replicas[0].PeerStatus(ctx, &pb.PeerStatusRequest{
		NamespaceFormat: configs[0].NamespaceFormat,
		OriginScope:     &pb.PeerStatusRequest_Origin{Origin: sourceOrigin[:]},
	})
	if err != nil || len(seedStatus.GetOrigins()) != 1 || !bytes.Equal(seedStatus.GetOrigins()[0].GetOrigin(), sourceOrigin[:]) {
		t.Fatalf("seed did not publish durable source origin: %v/%v", seedStatus, err)
	}
	lastSeedWall := seedStatus.GetOrigins()[0].GetLastHlc().GetWallNs()
	if lastSeedWall == 0 {
		t.Fatal("seed did not publish durable source HLC")
	}
	// Build immutable inputs before opening the Snapshot and its original
	// native deadline. Actual application remains after verified collection.
	mutations := make([]*pb.Mutation, tailWrites)
	operationIDs := make([][]byte, tailWrites)
	for index := range tailWrites {
		mutations[index], operationIDs[index] = nativeReceiptTailMutationAt(t, configs[0].Receipt, receiptOrigin, uint64(index+1),
			time.Unix(0, lastSeedWall).Add(time.Duration(index+1)*time.Millisecond))
	}
	install := &heldNativeReceiptInstallTarget{primary: fixture.primary[1], validated: make(chan service.ReceiptWholeStateCapture, 1),
		release: make(chan struct{}), finished: make(chan error, 1)}
	var installer *backup.ReceiptSnapshotInstaller
	if queueFull {
		// Size only the bounded fixture collector to this graph;
		// the service's queue and transport resource limits stay unchanged.
		installer = newDurableReceiptSnapshotInstallerWithTargetLimits(t, configs[1], install, backup.ReceiptSnapshotCollectorLimits{
			MaxFrameBytes: 8 << 20, MaxFrames: uint64(2 + tailWrites + 32 + tailWrites*8),
			MaxTransportBytes: 16 << 20, MaxCanonicalSpoolBytes: 16 << 20,
			MaxActiveReceipts: uint64(tailWrites), MaxRetiredEpochs: 32, MaxRetiredReceipts: 32,
			MaxOrigins: 16, MaxGraphFrames: uint64(tailWrites * 8),
		})
	} else {
		installer = newDurableReceiptSnapshotInstallerWithTarget(t, configs[1], install)
	}
	transport, err := provider.NewWorkloadPeerTransport(fixture.runtimes[1], provider.NetConfig{})
	if err != nil {
		t.Fatal(err)
	}
	runCtx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	pump := replication.NewPump(replication.Config{
		NodeID: configs[1].NodeID, NamespaceFormat: "namespaced-v1", Peers: []string{fixture.servers[0].URL},
		PeerTransport: transport,
		BackoffMin:    time.Millisecond, BackoffMax: time.Millisecond,
	}, fixture.primary[1], installer)
	go func() { done <- pump.Run(runCtx) }()
	joined := false
	defer func() {
		stop()
		if !joined {
			select {
			case err := <-done:
				if err != nil {
					t.Error(err)
				}
			case <-time.After(2 * time.Second):
				t.Error("native durable receipt Pump did not join")
			}
		}
	}()
	var snapshotHeader *pb.SnapshotHeader
	select {
	case header := <-source.headers:
		snapshotHeader = header.header
		header.release <- nil
	case <-ctx.Done():
		t.Fatal("native durable Snapshot never reached its header", ctx.Err())
	}
	select {
	case capture := <-install.validated:
		if len(capture.Receipts.Receipts) != 0 || len(capture.Origins) != 0 || capture.OriginSource == nil ||
			capture.OriginSource.Count() != 1 || snapshotHeader.GetCutoffLocalSeq() != uint64(seedWrites) ||
			len(snapshotHeader.GetCutoffSeqPerOrigin()) != 0 ||
			snapshotHeader.GetReceiptMetadata().GetOriginSection().GetCount() != 1 {
			t.Fatalf("receipt collector did not verify the exact seed-%d cut", seedWrites)
		}
		var rows int
		for origin, err := range capture.OriginSource.Rows(ctx) {
			if err != nil || origin.Origin != sourceOrigin || origin.LastSeq != uint64(seedWrites) {
				t.Fatalf("receipt collector frontier = %+v/%v", origin, err)
			}
			rows++
		}
		if rows != 1 {
			t.Fatalf("receipt collector frontier has %d rows, want one", rows)
		}
	case <-ctx.Done():
		t.Fatal("native receipt candidate was not completely verified", ctx.Err())
	}
	if requireOriginSequence(t, fixture.primary[1], sourceOrigin) != 0 || durable[1].ReceiptStats().Entries != 0 {
		t.Fatal("held verified candidate changed serving graph/Store before durable install")
	}
	for index, mutation := range mutations {
		if err := fixture.primary[0].ApplyMutation(ctx, mutation); err != nil {
			t.Fatalf("post-cut durable receipt %d: %v", index+1, err)
		}
	}
	if length, retained, evicted := durable[0].MutationLogStats(); length != capacity || retained != capacity || evicted != uint64(seedWrites+tailWrites-capacity) {
		t.Fatalf("post-cut receipt history boundary: length=%d capacity=%d evicted=%d; want %d/%d/%d", length, retained, evicted, capacity, capacity, seedWrites+tailWrites-capacity)
	}
	if queueFull {
		// No tail is claimed or read while the verified installer is held.
		// The sole live source subscription must overflow at the first write
		// beyond the configured eight-slot queue, before the original deadline.
		select {
		case cause := <-drops:
			if cause != mutationlog.DropCauseBufferFull {
				t.Fatalf("unclaimed native tail terminal cause=%q, want buffer_full", cause)
			}
		case <-ctx.Done():
			t.Fatalf("%d receipt writes did not fill the unclaimed %d-slot tail: %v", tailWrites, subscriberBuffer, ctx.Err())
		}
	}
	// Actual native wire control distinguishes evicted history from the
	// retained range that may replace an unclaimed queue-full tail.
	client := graphv1connect.NewLanternReplicationServiceClient(fixture.runtimes[1].HTTPClient(), fixture.servers[0].URL)
	ordinary, gap := client.Subscribe(ctx, connect.NewRequest(&pb.SubscribeRequest{
		NamespaceFormat: "namespaced-v1", FromLocalSeq: uint64(seedWrites + 1),
		FromSeqPerOrigin: map[string]uint64{sourceHex: uint64(seedWrites + 1), receiptHex: 1}, AcceptGraphMutations: true, AcceptReceiptEnvelopes: true,
	}))
	if queueFull {
		if gap != nil {
			t.Fatal("retained receipt replay control failed", gap)
		}
		for index := range tailWrites {
			if !ordinary.Receive() {
				t.Fatalf("retained receipt replay ended at %d/%d: %v", index, tailWrites, ordinary.Err())
			}
			mutation := ordinary.Msg().GetMutation()
			expected := proto.Clone(mutations[index].GetOp()).(*pb.MutationOp)
			// Causal acceptance is receiver-local. This source accepted each
			// fresh Delete while preserving the authoritative false result.
			expected.GetReplicatedReceiptEdgeDelete().Items[0].CausallyAccepted = true
			if mutation.GetSeq() != uint64(index+1) || !bytes.Equal(mutation.GetOrigin(), receiptOrigin[:]) ||
				!proto.Equal(mutation.GetOp(), expected) {
				t.Fatalf("retained native receipt replay changed effect/result at sequence %d", index+1)
			}
		}
		_ = ordinary.Close()
	} else {
		if gap == nil {
			if ordinary.Receive() {
				t.Fatal("unreserved native Subscribe unexpectedly recovered evicted receipt history")
			}
			gap = ordinary.Err()
			_ = ordinary.Close()
		}
		if connect.CodeOf(gap) != connect.CodeFailedPrecondition || !strings.Contains(gap.Error(), "gapped:") {
			t.Fatalf("unreserved native receipt control = %v, want retained-history gap", gap)
		}
	}
	close(install.release)
	select {
	case err := <-install.finished:
		if err != nil {
			t.Fatal("verified native receipt install failed", err)
		}
	case <-ctx.Done():
		t.Fatal("verified native receipt install did not finish", ctx.Err())
	}
	deadline := time.NewTimer(convergenceTimeout)
	defer deadline.Stop()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for requireOriginSequence(t, fixture.primary[1], receiptOrigin) != uint64(tailWrites) {
		select {
		case <-ticker.C:
		case <-deadline.C:
			t.Fatalf("native receipt tail did not converge: origin=%d snapshots=%d claims=%d", requireOriginSequence(t, fixture.primary[1], receiptOrigin), source.snapshots.Load(), source.claims.Load())
		}
	}
	stop()
	select {
	case err := <-done:
		joined = true
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("converged native receipt Pump did not join")
	}
	if source.snapshots.Load() != 1 || install.installs.Load() != 1 || source.claims.Load() != 1 {
		t.Fatalf("native receipt handoff needed more than one install/claim: snapshots=%d installs=%d claims=%d", source.snapshots.Load(), install.installs.Load(), source.claims.Load())
	}
	select {
	case claim := <-source.claimRequests:
		if claim.GetFromLocalSeq() != uint64(seedWrites+1) || len(claim.GetFromSeqPerOrigin()) != 0 || !claim.GetAcceptReceiptEnvelopes() {
			t.Fatalf("native receipt claim changed the original Snapshot cursor: %+v", claim)
		}
	default:
		t.Fatal("native receipt claim did not preserve its request")
	}
	checkNativeState := func(name, originURL string, runtime *service.ServingRuntime) {
		t.Helper()
		proofCtx, cancelProof := context.WithTimeout(ctx, 15*time.Second)
		defer cancelProof()
		wire := graphv1connect.NewLanternReplicationServiceClient(fixture.runtimes[0].HTTPClient(), originURL)
		status, err := wire.PeerStatus(proofCtx, connect.NewRequest(&pb.PeerStatusRequest{NamespaceFormat: "namespaced-v1"}))
		if err != nil {
			t.Fatalf("%s native status: %v", name, err)
		}
		requireExactReceiptCut(t, name, status.Msg, map[string]uint64{sourceHex: uint64(seedWrites), receiptHex: uint64(tailWrites)})
		stream, err := wire.Snapshot(proofCtx, connect.NewRequest(&pb.SnapshotRequest{NamespaceFormat: "namespaced-v1", RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT}))
		if err != nil {
			t.Fatalf("%s native Snapshot: %v", name, err)
		}
		defer func() { _ = stream.Close() }()
		found := make(map[string]bool, tailWrites)
		var footer *pb.SnapshotFooter
		for stream.Receive() {
			frame := stream.Msg()
			if receipt := frame.GetReceipt(); receipt != nil {
				if receipt.GetKind() != pb.SnapshotReceiptKind_SNAPSHOT_RECEIPT_KIND_DELETE_EDGE || !bytes.Equal(receipt.GetOriginalResult(), []byte{0}) {
					t.Fatalf("%s changed authoritative receipt result: %+v", name, receipt)
				}
				found[hex.EncodeToString(receipt.GetOperationId())] = true
			}
			if candidate := frame.GetFooter(); candidate != nil {
				footer = candidate
			}
		}
		if err := stream.Err(); err != nil {
			t.Fatalf("%s native Snapshot stream: %v", name, err)
		}
		if len(found) != tailWrites || footer == nil || footer.GetActiveReceiptCount() != uint64(tailWrites) || footer.GetEdgeCount() != 0 || footer.GetVertexCount() != uint64(tailWrites*2) || runtime.ReceiptStats().Entries != tailWrites {
			t.Fatalf("%s lost graph/receipt cut: receipts=%d footer=%+v Store=%+v", name, len(found), footer, runtime.ReceiptStats())
		}
		for index, id := range operationIDs {
			if !found[hex.EncodeToString(id)] {
				t.Fatalf("%s omitted receipt %d", name, index+1)
			}
			if _, live := runtime.GraphCache().GetWeight(fmt.Sprintf("data:native-tail-%d", index), fmt.Sprintf("data:native-head-%d", index)); live {
				t.Fatalf("%s lost receipt Delete effect %d", name, index+1)
			}
		}
	}
	checkNativeState("before restart", fixture.servers[1].URL, durable[1])
	oldURL := fixture.servers[1].URL
	fixture.servers[1].Close()
	replicas[1].CloseSnapshotTails()
	if err := durable[1].Close(); err != nil {
		t.Fatal("close follower FileWAL", err)
	}
	restartConfig := configs[1]
	restartConfig.Now = time.Now()
	restarted, err := service.OpenReceiptDatabase(t.Context(), restartConfig, false)
	if err != nil {
		t.Fatal("reopen follower FileWAL", err)
	}
	t.Cleanup(func() { _ = restarted.Close() })
	restartedPrimary := restarted.Executor().WithTombstoneTTL(2 * time.Hour)
	restartedReplica := restarted.Replication()
	if err := restarted.CertifyInstallation(restartedPrimary, restartedReplica); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restartedReplica.CloseSnapshotTails)
	_, handler := graphv1connect.NewLanternReplicationServiceHandler(service.NewLanternReplicationServiceConnectHandler(restartedReplica))
	server := httptest.NewUnstartedServer(fixture.runtimes[1].ProtectPeerHTTPHandler(handler))
	_ = server.Listener.Close()
	server.Listener, err = net.Listen("tcp", strings.TrimPrefix(oldURL, "https://"))
	if err != nil {
		t.Fatal("rebind exact signed follower origin", err)
	}
	server.TLS, server.EnableHTTP2 = fixture.runtimes[1].TLSConfig(), true
	server.StartTLS()
	t.Cleanup(server.Close)
	if server.URL != oldURL {
		t.Fatal("restart changed signed workload origin")
	}
	checkNativeState("after FileWAL restart", server.URL, restarted)
	for _, name := range []string{"epoch", "policy"} {
		invalid := proto.Clone(mutations[0]).(*pb.Mutation)
		call := invalid.GetOp().GetReplicatedReceiptEdgeDelete()
		if name == "epoch" {
			call.DeploymentEpoch[0] ^= 1
			for _, item := range call.Items {
				copy(item.Receipt.OperationId[1:17], call.DeploymentEpoch)
			}
		} else {
			call.PolicyFingerprint[0] ^= 1
		}
		if err := restartedPrimary.ApplyMutation(ctx, invalid); connect.CodeOf(err) != connect.CodeFailedPrecondition {
			t.Fatalf("%s mismatch bypassed restarted duplicate guard: %v", name, err)
		}
	}
	if requireOriginSequence(t, restartedPrimary, receiptOrigin) != uint64(tailWrites) || restarted.ReceiptStats().Entries != tailWrites {
		t.Fatal("rejected duplicate changed restarted frontier or Store")
	}
	t.Logf("native mTLS RECEIPT Snapshot cut%d + receipt tail%d..%d converged with one install/claim; queue_full=%t; FileWAL restart preserved graph/origins/results; no external time-source calls", seedWrites, seedWrites+1, seedWrites+tailWrites, queueFull)
}

func storageWitness(t testing.TB, rt *service.ServingRuntime) service.TarpBackupWitness {
	t.Helper()
	view, err := rt.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	w, err := rt.TarpBackupWitness(view.Snapshot, view.Generation)
	if err := errors.Join(err, view.Close()); err != nil {
		t.Fatal(err)
	}
	return w
}

// Receipt time advances independently during admission and status reads.
func mutationCut(t testing.TB, rt *service.ServingRuntime) service.TarpBackupWitness {
	t.Helper()
	w := storageWitness(t, rt)
	w.ReceiptHighWaterMillis = 0
	return w
}

func restoreFinalPoint(t testing.TB, ctx context.Context, log []byte, cfg backup.Config, target string, node hlc.NodeID) {
	t.Helper()
	var point, hash string
	for _, line := range bytes.Split(bytes.TrimSpace(log), []byte{'\n'}) {
		var event struct {
			Point string
			Cut   string `json:"cut_sha256"`
		}
		if err := json.Unmarshal(line, &event); err != nil {
			t.Fatal(err)
		}
		if event.Point != "" {
			point, hash = event.Point, event.Cut
		}
	}
	digest, err := hex.DecodeString(hash)
	if err != nil || len(digest) != 32 || point == "" || filepath.Base(point) != point {
		t.Fatal("no witnessed backup")
	}
	if err := backup.RestoreGraphStore(ctx, filepath.Join(cfg.Dir, point), target, cfg.InstanceID, node, [32]byte(digest)); err != nil {
		t.Fatal(err)
	}
}

func TestDurableReceiptSnapshotSignedWireWithPinnedBackupAndForegroundWrites(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	const namespace = "namespaced-v1"
	const resident, imported, foreground, tail = "joint-receipt-resident", "joint-receipt-imported", "joint-receipt-foreground", "joint-receipt-tail"
	pause := &snapshotProjectionPause{
		ctx: ctx, key: "data:" + imported,
		ready: make(chan struct{}), release: make(chan struct{}),
	}
	now := time.Now().UTC()
	observed, clockID := now.Add(2*time.Second), new(byte)
	var configs [2]service.ReceiptDatabaseConfig
	f := newPeerSecurityFixture(t, peerSecurityOptions{
		Now:        func() time.Time { return observed },
		TimeBounds: func() (time.Time, time.Time, error) { return observed, observed, nil },
		Time: func() (provider.PeerTimeObservation, error) {
			return peerWireObservation{clockID, observed, observed, 0}, nil
		},
		LogOptions: func(int) mutationlog.Options { return mutationlog.Options{Capacity: 3, SubscriberBuffer: 4} },
		OpenData: func(index int, path string, id hlc.NodeID, log mutationlog.Options) (*service.ServingRuntime, error) {
			config := durableReceiptWireConfig(path, id)
			config.NamespaceFormat, config.Log = namespace, log
			config.Now, config.Receipt.ClockHighWater = now, now
			configure := config.ConfigureGraph
			config.ConfigureGraph = func(graph *graphcache.GraphCache[string, *pb.Vertex]) error {
				if err := configure(graph); err != nil {
					return err
				}
				graph.RetainDanglingEdgeHistory()
				if index == 1 {
					graph.EnableSearchIndex(pause.project, strings.Compare)
				}
				return nil
			}
			configs[index] = config
			runtime, err := service.OpenReceiptDatabase(ctx, config, true)
			if err != nil {
				return nil, err
			}
			runtime.Executor().WithTombstoneTTL(time.Hour)
			return runtime, nil
		},
	})
	source := mountReceiptProtocolWireRuntime(t, f.data[0], configs[0], provider.NetConfig{}, time.Hour, provider.ReceiptModeFresh)
	target := mountReceiptProtocolWireRuntime(t, f.data[1], configs[1], provider.NetConfig{}, time.Hour, provider.ReceiptModeFresh)

	transport, err := provider.NewWorkloadPeerTransport(f.runtimes[1], provider.NetConfig{})
	if err != nil {
		t.Fatal(err)
	}
	installer := newDurableReceiptSnapshotInstaller(t, configs[1], target.server)
	start := func() func() {
		t.Helper()
		runCtx, stop := context.WithCancel(ctx)
		pump := replication.NewPump(replication.Config{
			NodeID: configs[1].NodeID, NamespaceFormat: namespace, Peers: []string{f.servers[0].URL},
			PeerTransport: transport, BackoffMin: 5 * time.Millisecond, BackoffMax: 20 * time.Millisecond,
			SearchConfigFingerprint: target.server.svc.SearchConfigFingerprint(),
		}, target.server.svc, installer)
		done := make(chan error, 1)
		go func() { done <- pump.Run(runCtx) }()
		return sync.OnceFunc(func() {
			stop()
			select {
			case err := <-done:
				if err != nil {
					t.Error(err)
				}
			case <-time.After(time.Second):
				t.Errorf("signed receipt Pump did not stop: %+v", pump.Snapshot())
			}
		})
	}

	expiration := timestamppb.New(now.Add(time.Hour))
	put := func(raw graphv1connect.LanternServiceClient, key string, receipt *pb.MutationReceiptContext) error {
		result, err := raw.PutVertex(ctx, connect.NewRequest(&pb.PutVertexRequest{
			Vertex:         &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: key}, Expiration: expiration},
			ReceiptContext: receipt,
		}))
		if err == nil && result.Msg.GetOutcome() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
			return fmt.Errorf("PutVertex %q outcome = %v", key, result.Msg.GetOutcome())
		}
		return err
	}
	status := func(raw graphv1connect.LanternServiceClient, receipt *pb.MutationReceiptContext) *pb.ReceiptStatus {
		t.Helper()
		res, err := raw.GetReceiptStatus(ctx, connect.NewRequest(&pb.GetReceiptStatusRequest{
			OperationId: receipt.GetOperationIds()[0],
		}))
		if err != nil || res.Msg.GetStatus() == nil {
			t.Fatalf("receipt status = %v/%v", res, err)
		}
		return res.Msg.GetStatus()
	}
	requireVertex := func(raw graphv1connect.LanternServiceClient, key string) {
		t.Helper()
		got, err := raw.GetVertex(ctx, connect.NewRequest(&pb.GetVertexRequest{Key: key}))
		if err != nil || got.Msg.GetVertex().GetString_() != key || !proto.Equal(got.Msg.GetVertex().GetExpiration(), expiration) {
			t.Fatalf("Vertex %q = %v/%v", key, got, err)
		}
	}

	sourceCapability := receiptProtocolCapability(t, source)
	firstReceipt := receiptProtocolContext(t, sourceCapability, 0x51, 1, now)
	if err := put(source.raw, resident, firstReceipt); err != nil {
		t.Fatal(err)
	}
	expectedFirst := status(source.raw, firstReceipt)
	if expectedFirst.GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED {
		t.Fatalf("source original receipt not confirmed: %v", expectedFirst)
	}
	stopSeed := start()
	defer stopSeed()
	if !waitForVertex(t, target.runtime.GraphCache(), "data:"+resident, 4*time.Second) {
		t.Fatal("initial signed Subscribe did not deliver the old cut")
	}
	stopSeed()
	requireVertex(target.raw, resident)
	if got := status(target.raw, firstReceipt); !proto.Equal(got, expectedFirst) {
		t.Fatalf("initial signed receipt bytes = %v, want %v", got, expectedFirst)
	}
	oldCapability := receiptProtocolCapability(t, target)
	foregroundReceipt := receiptProtocolContext(t, oldCapability, 0x52, 1, now)
	// Ensure the sender's captured receipt clock dominates reads of the old
	// receiver ledger, before forcing eviction of the retained Subscribe tail.
	_ = receiptProtocolCapability(t, source)

	finishBackup := pinNativeSnapshotBackup(t, ctx, target.server.svc.Public().BackupSnapshot)
	backupCtx, cancelBackup := context.WithCancel(ctx)
	defer cancelBackup()
	backupEntered, backupCanceled := make(chan struct{}), make(chan error, 1)
	go func() {
		backupCanceled <- target.server.svc.Public().BackupSnapshot(backupCtx, &pb.BackupSnapshotRequest{}, peerBackupSender(func(*pb.BackupSnapshotResponse) error {
			close(backupEntered)
			<-backupCtx.Done()
			return backupCtx.Err()
		}))
	}()
	select {
	case <-backupEntered:
	case err := <-backupCanceled:
		t.Fatalf("second Backup did not pin the old cut: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	checkRetiredPins := func(views, generations uint64) {
		t.Helper()
		observation := target.runtime.GraphStore().StorageObservation()
		if observation.GraphRetiredReadViews != views || observation.GraphRetiredPinnedGenerations != generations ||
			(generations == 0) != (observation.GraphOldestRetiredPinAge == 0) {
			t.Fatalf("retired Backup pin debt = %d views, %d generations, age %v, want %d views and %d generations",
				observation.GraphRetiredReadViews, observation.GraphRetiredPinnedGenerations, observation.GraphOldestRetiredPinAge, views, generations)
		}
	}
	checkRetiredPins(0, 0)
	old, err := target.runtime.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	oldGeneration, oldRevision := old.Generation, old.Revision
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{imported, imported + "-2", imported + "-3", imported + "-4"} {
		if err := put(source.raw, key, nil); err != nil {
			t.Fatal(err)
		}
	}
	_, _, evicted := source.runtime.MutationLogStats()
	if evicted < 2 {
		t.Fatalf("source cannot force signed Snapshot after seed: evicted=%d", evicted)
	}
	stopPump := start()
	defer func() {
		cancel()
		stopPump()
	}()
	select {
	case <-pause.ready:
	case <-ctx.Done():
		t.Fatal("signed receipt Snapshot never reached real hidden Search projection", ctx.Err())
	}
	checkRetiredPins(0, 0)
	if err := put(target.raw, foreground, foregroundReceipt); connect.CodeOf(err) != connect.CodeFailedPrecondition ||
		!strings.Contains(err.Error(), "Snapshot installation is in progress") {
		t.Fatalf("receipt write during exclusive native stage = %v, want typed receipt recovery refusal", err)
	}
	if seq := requireOriginSequence(t, f.primary[1], configs[1].NodeID); seq != 0 {
		t.Fatalf("refused receipt moved receiver origin to %d", seq)
	}
	if err := put(source.raw, tail, nil); err != nil {
		t.Fatalf("source foreground Subscribe tail could not commit while receiver stages: %v", err)
	}
	close(pause.release)
	if !waitForVertex(t, target.runtime.GraphCache(), "data:"+tail, 5*time.Second) {
		t.Fatal("signed receipt Snapshot failed to select and apply its foreground tail")
	}
	stopPump()
	checkRetiredPins(2, 1)
	cancelBackup()
	select {
	case err := <-backupCanceled:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled Backup on the retired cut = %v", err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	checkRetiredPins(1, 1)
	rows, err := graphstore.NewRows[string, []byte](tarp.StringCodec{}, tarp.BytesCodec{})
	if err != nil {
		t.Fatal(err)
	}
	if err := target.runtime.GraphStore().Reclaim(ctx); err != nil {
		t.Fatal(err)
	}
	if err := target.runtime.GraphStore().WithCommittedSnapshot(func(_ uint64, snap *tarp.Snapshot) error {
		row, found, err := rows.GetVertexMetadata(snap, oldGeneration, "data:"+resident)
		if err != nil || !found || !row.Expiration.Equal(expiration.AsTime()) {
			return fmt.Errorf("reclaim changed the receipt Backup's pinned old Vertex: %+v/%t/%v", row, found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	oldBackup := finishBackup()
	checkRetiredPins(0, 0)
	if len(oldBackup) != 1 || oldBackup[0].GetVertex().GetKey() != resident ||
		oldBackup[0].GetVertex().GetString_() != resident || !proto.Equal(oldBackup[0].GetVertex().GetExpiration(), expiration) {
		t.Fatalf("old receipt Graph Backup crossed selection: %v", oldBackup)
	}
	if err := target.runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		if view.Generation == oldGeneration || view.Revision <= oldRevision {
			return fmt.Errorf("receipt selection did not advance Graph cut: %d/%d to %d/%d", oldGeneration, oldRevision, view.Generation, view.Revision)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	requireVertex(target.raw, resident)
	requireVertex(target.raw, imported)
	requireVertex(target.raw, tail)
	if got := status(target.raw, firstReceipt); !proto.Equal(got, expectedFirst) {
		t.Fatalf("selected original receipt bytes = %v, want %v", got, expectedFirst)
	}
	if got := status(target.raw, foregroundReceipt); got.GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_NOT_YET_OBSERVED {
		t.Fatalf("refused receipt acquired authority or effects: %v", got)
	}
	if _, err := target.raw.GetVertex(ctx, connect.NewRequest(&pb.GetVertexRequest{Key: foreground})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("refused receipt wrote a Vertex: %v", err)
	}
	if err := put(target.raw, foreground, foregroundReceipt); connect.CodeOf(err) != connect.CodeFailedPrecondition ||
		!strings.Contains(err.Error(), "active certified generation") {
		t.Fatalf("pre-selection receipt endpoint after native publication = %v", err)
	}
	newCapability := receiptProtocolCapability(t, target)
	if bytes.Equal(oldCapability.GetEndpoint().GetGeneration(), newCapability.GetEndpoint().GetGeneration()) {
		t.Fatal("native receipt publication did not rotate endpoint certification")
	}
	foregroundReceipt.Endpoint = proto.CloneOf(newCapability.GetEndpoint())
	if err := put(target.raw, foreground, foregroundReceipt); err != nil {
		t.Fatalf("status-proven refused receipt did not commit against selected endpoint: %v", err)
	}
	expectedForeground := status(target.raw, foregroundReceipt)
	if expectedForeground.GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED {
		t.Fatalf("foreground receipt not confirmed after selection: %v", expectedForeground)
	}
	if err := put(target.raw, foreground, foregroundReceipt); err != nil {
		t.Fatalf("duplicate of accepted foreground receipt changed the exact result: %v", err)
	}
	if seq := requireOriginSequence(t, f.primary[1], configs[1].NodeID); seq != 1 {
		t.Fatalf("post-selection write did not advance local origin exactly once: %d", seq)
	}
	if err := target.runtime.Close(); err != nil {
		t.Fatal(err)
	}
	config := configs[1]
	config.Now = time.Now()
	config.Receipt.ClockHighWater = config.Now
	reopenedRuntime, err := service.OpenReceiptDatabase(ctx, config, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := reopenedRuntime.Close(); err != nil {
			t.Error(err)
		}
	})
	reopened := mountReceiptProtocolWireRuntime(t, reopenedRuntime, config, provider.NetConfig{}, time.Hour, provider.ReceiptModeRestart)
	for _, key := range []string{resident, imported, imported + "-2", imported + "-3", imported + "-4", tail, foreground} {
		requireVertex(reopened.raw, key)
	}
	if first, foregroundStatus := status(reopened.raw, firstReceipt), status(reopened.raw, foregroundReceipt); !proto.Equal(first, expectedFirst) || !proto.Equal(foregroundStatus, expectedForeground) {
		t.Fatalf("restart changed exact receipt results: original=%v foreground=%v", first, foregroundStatus)
	}
	if incoming, local := requireOriginSequence(t, reopened.server.svc, configs[0].NodeID), requireOriginSequence(t, reopened.server.svc, config.NodeID); incoming != requireOriginSequence(t, f.primary[0], configs[0].NodeID) || local != 1 {
		t.Fatalf("restart origin frontier = source %d, local %d", incoming, local)
	}
}

func TestDurableReceiptSnapshotSignedWireReusesEquivalentGraph(t *testing.T) {
	testDurableReceiptSnapshotSignedWireGraphProjection(t, receiptSnapshotGraphChange{})
}

func TestDurableReceiptSnapshotFrameLimitPreflightSignedWire(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	const namespace = "namespaced-v1"
	now := time.Now().UTC()
	var config service.ReceiptDatabaseConfig
	fixture := newPeerSecurityFixture(t, peerSecurityOptions{
		OpenData: func(index int, path string, id hlc.NodeID, log mutationlog.Options) (*service.ServingRuntime, error) {
			if index != 0 {
				graph := provider.NewGraphCache(provider.CacheConfig{CacheSettings: provider.CacheSettings{TTL: time.Hour}}, provider.SearchConfig{})
				return service.OpenGraphDatabase(ctx, path, id, graph, log, namespace)
			}
			config = durableReceiptWireConfig(path, id)
			config.NamespaceFormat, config.Log = namespace, log
			config.Now, config.Receipt.ClockHighWater = now, now
			configure := config.ConfigureGraph
			config.ConfigureGraph = func(graph *graphcache.GraphCache[string, *pb.Vertex]) error {
				graph.RetainDanglingEdgeHistory()
				return configure(graph)
			}
			runtime, err := service.OpenReceiptDatabase(ctx, config, true)
			if err == nil {
				runtime.Executor().WithTombstoneTTL(time.Hour)
			}
			return runtime, err
		},
	})
	source := mountReceiptProtocolWireRuntime(t, fixture.data[0], config, provider.NetConfig{}, time.Hour, provider.ReceiptModeFresh)
	replica := source.runtime.Replication()
	t.Cleanup(replica.CloseSnapshotTails)
	rawPeer := graphv1connect.NewLanternReplicationServiceClient(fixture.runtimes[1].HTTPClient(), fixture.servers[0].URL)
	vertex := &pb.Vertex{
		Key: "snapshot-receipt/" + strings.Repeat("k", 800), Value: &pb.Vertex_String_{String_: "value"},
		Expiration: timestamppb.New(now.Add(time.Hour)),
	}
	receipt := receiptProtocolContext(t, receiptProtocolCapability(t, source), 0x53, 1, now)
	wantOutcome := pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE
	if got, err := source.raw.PutVertex(ctx, connect.NewRequest(&pb.PutVertexRequest{Vertex: vertex, ReceiptContext: receipt})); err != nil || got.Msg.GetOutcome() != wantOutcome {
		t.Fatalf("commit the Original through PutVertex: %v/%v", got, err)
	}
	readStatus := func() *pb.ReceiptStatus {
		t.Helper()
		got, err := source.raw.GetReceiptStatus(ctx, connect.NewRequest(&pb.GetReceiptStatusRequest{OperationId: receipt.GetOperationIds()[0]}))
		if err != nil || got.Msg.GetStatus().GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED {
			t.Fatalf("committed Receipt status: %v/%v", got, err)
		}
		return got.Msg.GetStatus()
	}
	wantStatus := readStatus()
	witness := mutationCut(t, source.runtime)
	db := source.runtime.GraphStore()
	wantOrigins := requireOriginResumeCursor(t, fixture.primary[0])
	checkCut := func() {
		t.Helper()
		if got, err := source.raw.GetVertex(ctx, connect.NewRequest(&pb.GetVertexRequest{Key: vertex.GetKey()})); err != nil || !proto.Equal(got.Msg.GetVertex(), vertex) {
			t.Fatal("native Snapshot changed the selected Vertex", err)
		}
		if !proto.Equal(readStatus(), wantStatus) {
			t.Fatal("native Snapshot changed the confirmed Original")
		}
		if mutationCut(t, source.runtime) != witness || !reflect.DeepEqual(requireOriginResumeCursor(t, fixture.primary[0]), wantOrigins) {
			t.Fatal("native Snapshot changed the selected Receipt/Origin/Relay witness")
		}
	}
	checkOwners := func(wantSlots int) {
		t.Helper()
		backups, exports, reserved, refusals := source.runtime.ExportWorkSample()
		slots, entries, encoded, tailRefusals := replica.SnapshotTailSample()
		if pins := db.StorageObservation().GraphReadViews; pins != 0 || backups != 0 || exports != 0 || reserved != 0 || refusals != 0 ||
			slots != wantSlots || entries != 0 || encoded != 0 || tailRefusals != 0 {
			t.Fatalf("after Snapshot or claim: pins=%d export=(%d,%d,%d,%d) tail=(%d,%d,%d,%d), want only %d ready tail slots",
				pins, backups, exports, reserved, refusals, slots, entries, encoded, tailRefusals, wantSlots)
		}
	}
	read := func(limit uint32, reserve bool) ([]*pb.SnapshotResponse, string, error) {
		t.Helper()
		req := connect.NewRequest(&pb.SnapshotRequest{
			RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT, NamespaceFormat: namespace,
			MaxFrameBytes: limit, ReceiptOriginSection: true,
		})
		if reserve {
			req.Header().Set(service.SnapshotTailHeader, "reserve-finite")
		}
		stream, err := rawPeer.Snapshot(ctx, req)
		if err != nil {
			return nil, "", err
		}
		defer func() { _ = stream.Close() }()
		var frames []*pb.SnapshotResponse
		for stream.Receive() {
			frames = append(frames, proto.CloneOf(stream.Msg()))
		}
		return frames, stream.ResponseHeader().Get(service.SnapshotTailHeader), stream.Err()
	}
	claim := func(token string) *connect.ServerStreamForClient[pb.SubscribeResponse] {
		t.Helper()
		req := connect.NewRequest(&pb.SubscribeRequest{
			NamespaceFormat: namespace, FromLocalSeq: witness.LocalSeq + 1,
			AcceptReceiptEnvelopes: true, AcceptGraphMutations: true,
		})
		req.Header().Set(service.SnapshotTailHeader, "finite."+token)
		stream, err := rawPeer.Subscribe(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = stream.Close() })
		return stream
	}

	reference, _, err := read(0, false)
	if err != nil || len(reference) != 5 {
		t.Fatalf("reference Snapshot: %d frames, %v", len(reference), err)
	}
	header, row, footer := reference[0].GetHeader(), reference[2].GetReceipt(), reference[4].GetFooter()
	original := wantStatus.GetReceipt()
	if header.GetCutoffLocalSeq() != 1 || header.GetCutoffLocalSeq() != witness.LocalSeq ||
		header.GetReceiptMetadata().GetOriginSection().GetCount() != 1 || reference[1].GetOriginChunk() == nil ||
		row.GetKind() != pb.SnapshotReceiptKind_SNAPSHOT_RECEIPT_KIND_PUT_VERTEX || row.GetResource().GetLogicalKey() != vertex.GetKey() ||
		row.GetItemIndex() != original.GetItemIndex() || row.GetItemCount() != original.GetItemCount() || !bytes.Equal(row.GetOperationId(), original.GetOperationId()) ||
		!bytes.Equal(row.GetLogicalCallId(), original.GetLogicalCallId()) || !bytes.Equal(row.GetIntentSha256(), original.GetIntentSha256()) ||
		row.GetDeadlineUnixMs() != original.GetDeadlineUnixMs() || !bytes.Equal(row.GetOriginalResult(), []byte{byte(wantOutcome)}) ||
		reference[3].GetVertex().GetVertex().GetKey() != "data:"+vertex.GetKey() ||
		!proto.Equal(footer, &pb.SnapshotFooter{VertexCount: 1, ActiveReceiptCount: 1, OriginCount: 1}) {
		t.Fatal("reference Snapshot did not stream the exact committed Original and canonical one-Vertex cut")
	}
	fit := proto.Size(reference[2])
	other := max(proto.Size(reference[0]), proto.Size(reference[1]), proto.Size(reference[3]), proto.Size(reference[4]))
	if other >= fit {
		t.Fatalf("fixture must exceed the negotiated limit only for the Receipt: receipt=%d other=%d", fit, other)
	}
	t.Logf("negotiated exact fit=%d lower=%d largest non-Receipt frame=%d", fit, fit-1, other)
	partial, token, err := read(uint32(fit-1), true)
	if connect.CodeOf(err) != connect.CodeResourceExhausted || !strings.Contains(err.Error(), fmt.Sprintf("Snapshot frame exceeds %d bytes", fit-1)) {
		t.Fatalf("one byte under the Receipt frame: %v", err)
	}
	if len(partial) != 0 {
		t.Errorf("oversized Receipt Snapshot emitted %d frames before refusal (header=%t, counted Origin=%t)",
			len(partial), partial[0].GetHeader() != nil, len(partial) > 1 && partial[1].GetOriginChunk() != nil)
	}
	checkOwners(0)
	checkCut()
	if token != "" {
		stale := claim(token)
		if stale.Receive() || connect.CodeOf(stale.Err()) != connect.CodeFailedPrecondition {
			t.Fatalf("refused Snapshot returned a claimable tail: %v", stale.Err())
		}
	}
	t.Logf("one-byte-under refusal: frames=%d, no claimable tail, no work or pin debt, selected cut unchanged", len(partial))

	got, token, err := read(uint32(fit), true)
	if err != nil || token == "" || len(got) != len(reference) || got[0].GetHeader() == nil || got[0].GetHeader().GetReceiptMetadata() == nil {
		t.Fatalf("exact-fit retry: %d frames, tail present=%t, %v", len(got), token != "", err)
	}
	// These two observations can advance without a committed mutation.
	header.CutoffHlc = got[0].GetHeader().GetCutoffHlc()
	header.ReceiptMetadata.ClockHighWaterUnixMs = got[0].GetHeader().GetReceiptMetadata().GetClockHighWaterUnixMs()
	for i, frame := range got {
		if proto.Size(frame) > fit || !proto.Equal(frame, reference[i]) {
			t.Fatalf("exact-fit retry changed canonical frame %d (%T)", i, frame.GetEntry())
		}
	}
	checkOwners(1)
	checkCut()

	if _, err := source.raw.PutVertex(ctx, connect.NewRequest(&pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "snapshot-receipt-suffix"}})); err != nil {
		t.Fatal(err)
	}
	tail := claim(token)
	if !tail.Receive() || tail.Msg().GetMutation().GetSeq() != 2 || !bytes.Equal(tail.Msg().GetMutation().GetOrigin(), config.NodeID[:]) {
		t.Fatalf("exact-fit retry did not deliver the same responder's next mutation: %v", tail.Err())
	}
	if tail.Receive() || tail.Err() != nil || tail.ResponseTrailer().Get("Lantern-Snapshot-Tail-Complete") != "2" {
		t.Fatalf("retry tail did not complete the exact suffix: %v", tail.Err())
	}
	checkOwners(0)
	t.Log("exact-fit retry: canonical cut preserved, claimed one exact suffix, all owners drained")
}

func TestDurableReceiptSnapshotSignedWireInheritsVertexExpiryWatermark(t *testing.T) {
	testDurableReceiptSnapshotSignedWireGraphProjection(t, receiptSnapshotGraphChange{reclaimVertex: true})
}

func TestDurableReceiptSnapshotSignedWireAppendedSourceProjection(t *testing.T) {
	t.Run("permanent", func(t *testing.T) {
		testDurableReceiptSnapshotSignedWireGraphProjection(t, receiptSnapshotGraphChange{appendSources: true})
	})
	t.Run("finite", func(t *testing.T) {
		testDurableReceiptSnapshotSignedWireGraphProjection(t, receiptSnapshotGraphChange{appendSources: true, finiteSource: true})
	})
}

func TestDurableReceiptSnapshotSignedWireProtectedResetProjection(t *testing.T) {
	t.Run("permanent", func(t *testing.T) {
		testDurableReceiptSnapshotSignedWireGraphProjection(t, receiptSnapshotGraphChange{resetCount: 1})
	})
	t.Run("permanent to live finite", func(t *testing.T) {
		testDurableReceiptSnapshotSignedWireGraphProjection(t, receiptSnapshotGraphChange{resetCount: 1, finiteSource: true})
	})
	t.Run("prior finite falls back", func(t *testing.T) {
		testDurableReceiptSnapshotSignedWireGraphProjection(t, receiptSnapshotGraphChange{resetCount: 1, finitePriorReset: true})
	})
	t.Run("selected pin survives a later Service revision", func(t *testing.T) {
		testDurableReceiptSnapshotSignedWireGraphProjection(t, receiptSnapshotGraphChange{
			resetCount: 1, finitePriorReset: true, advanceServiceRevision: true,
		})
	})
	t.Run("selected disk Search races its worker", func(t *testing.T) {
		testDurableReceiptSnapshotSignedWireGraphProjection(t, receiptSnapshotGraphChange{
			resetCount: 1, finitePriorReset: true, replaceVertex: true, diskSearch: true,
		})
	})
	t.Run("two permanent Resets", func(t *testing.T) {
		testDurableReceiptSnapshotSignedWireGraphProjection(t, receiptSnapshotGraphChange{resetCount: 2})
	})
	t.Run("finite second Reset", func(t *testing.T) {
		testDurableReceiptSnapshotSignedWireGraphProjection(t, receiptSnapshotGraphChange{resetCount: 2, finiteSource: true})
	})
	t.Run("permanent Reset and finite append in distinct buckets", func(t *testing.T) {
		testDurableReceiptSnapshotSignedWireGraphProjection(t, receiptSnapshotGraphChange{resetCount: 1, appendSources: true, finiteSource: true})
	})
}

func TestDurableReceiptSnapshotSignedWireProtectedResetWithVertexProjection(t *testing.T) {
	t.Run("live finite Reset and isolated Vertex insertion", func(t *testing.T) {
		testDurableReceiptSnapshotSignedWireGraphProjection(t, receiptSnapshotGraphChange{resetCount: 1, addVertex: true, finiteSource: true})
	})
	t.Run("Reset and isolated Vertex renewal", func(t *testing.T) {
		testDurableReceiptSnapshotSignedWireGraphProjection(t, receiptSnapshotGraphChange{
			resetCount: 1, replaceVertex: true, changeExpiration: true, isolatedReplacement: true,
		})
	})
	t.Run("incident Vertex replacement detaches", func(t *testing.T) {
		testDurableReceiptSnapshotSignedWireGraphProjection(t, receiptSnapshotGraphChange{resetCount: 1, replaceVertex: true})
	})
}

func TestDurableReceiptSnapshotSignedWireReplacedVertexProjection(t *testing.T) {
	t.Run("same expiration", func(t *testing.T) {
		testDurableReceiptSnapshotSignedWireGraphProjection(t, receiptSnapshotGraphChange{replaceVertex: true})
	})
	t.Run("renewed expiration", func(t *testing.T) {
		testDurableReceiptSnapshotSignedWireGraphProjection(t, receiptSnapshotGraphChange{replaceVertex: true, changeExpiration: true})
	})
	t.Run("unset value preserved across signed recovery", func(t *testing.T) {
		testDurableReceiptSnapshotSignedWireGraphProjection(t, receiptSnapshotGraphChange{
			replaceVertex: true, unsetReplacementValue: true,
		})
	})
}

func TestDurableReceiptSnapshotSignedWireReusesMixedVertexAndSourceProjection(t *testing.T) {
	t.Run("same expiration", func(t *testing.T) {
		testDurableReceiptSnapshotSignedWireGraphProjection(t, receiptSnapshotGraphChange{replaceVertex: true, appendSources: true})
	})
	t.Run("renewed expiration", func(t *testing.T) {
		testDurableReceiptSnapshotSignedWireGraphProjection(t, receiptSnapshotGraphChange{replaceVertex: true, changeExpiration: true, appendSources: true})
	})
	t.Run("renewed Vertex and finite Source", func(t *testing.T) {
		testDurableReceiptSnapshotSignedWireGraphProjection(t, receiptSnapshotGraphChange{replaceVertex: true, changeExpiration: true, appendSources: true, finiteSource: true})
	})
}

func TestDurableReceiptSnapshotSignedWireReusesMixedVertexPutAndDelete(t *testing.T) {
	testDurableReceiptSnapshotSignedWireGraphProjection(t, receiptSnapshotGraphChange{
		replaceVertex: true, changeExpiration: true, deleteVertex: true,
	})
}

func TestDurableReceiptSnapshotSignedWireInsertsIsolatedVertex(t *testing.T) {
	t.Run("isolated Vertex", func(t *testing.T) {
		testDurableReceiptSnapshotSignedWireGraphProjection(t, receiptSnapshotGraphChange{addVertex: true})
	})
	t.Run("isolated Vertex and finite Source", func(t *testing.T) {
		testDurableReceiptSnapshotSignedWireGraphProjection(t, receiptSnapshotGraphChange{addVertex: true, appendSources: true, finiteSource: true})
	})
}

func TestDurableReceiptSnapshotSignedWireInsertsProtectedEdge(t *testing.T) {
	t.Run("single Source", func(t *testing.T) {
		testDurableReceiptSnapshotSignedWireGraphProjection(t, receiptSnapshotGraphChange{addEdge: true})
	})
	t.Run("canonical Source order", func(t *testing.T) {
		testDurableReceiptSnapshotSignedWireGraphProjection(t, receiptSnapshotGraphChange{addEdge: true, multiEdgeSources: true})
	})
	t.Run("new buckets and existing Source append", func(t *testing.T) {
		testDurableReceiptSnapshotSignedWireGraphProjection(t, receiptSnapshotGraphChange{addEdge: true, mixedTopology: true})
	})
}

func TestDurableReceiptSnapshotSignedWireRemovesProtectedEdge(t *testing.T) {
	t.Run("terminal protected Delete", func(t *testing.T) {
		testDurableReceiptSnapshotSignedWireGraphProjection(t, receiptSnapshotGraphChange{deleteEdge: true})
	})
	t.Run("incident Vertex replacement detaches", func(t *testing.T) {
		testDurableReceiptSnapshotSignedWireGraphProjection(t, receiptSnapshotGraphChange{deleteEdge: true, replaceVertex: true})
	})
}

func TestDurableReceiptSnapshotSignedWireReusesIsolatedVertexAndProtectedEdgeEdits(t *testing.T) {
	t.Run("disjoint insertion", func(t *testing.T) {
		testDurableReceiptSnapshotSignedWireGraphProjection(t, receiptSnapshotGraphChange{
			addEdge: true, addVertex: true, multiEdgeSources: true,
		})
	})
	t.Run("incident replacement detaches", func(t *testing.T) {
		testDurableReceiptSnapshotSignedWireGraphProjection(t, receiptSnapshotGraphChange{
			addEdge: true, replaceVertex: true,
		})
	})
}

type receiptSnapshotGraphChange struct {
	appendSources, finiteSource     bool
	replaceVertex, changeExpiration bool
	unsetReplacementValue           bool
	isolatedReplacement             bool
	addVertex, deleteVertex         bool
	reclaimVertex                   bool
	addEdge, deleteEdge             bool
	multiEdgeSources, mixedTopology bool
	resetCount                      int
	finitePriorReset                bool
	advanceServiceRevision          bool
	diskSearch                      bool
}

type receiptSelectedRebuildObserver struct {
	slog.Handler
	selected func()
}

func (o receiptSelectedRebuildObserver) Handle(ctx context.Context, record slog.Record) error {
	record.Attrs(func(attr slog.Attr) bool {
		if attr.Key == "event" && attr.Value.String() == "snapshot_selected_projection_rebuild_start" {
			o.selected()
			return false
		}
		return true
	})
	return o.Handler.Handle(ctx, record)
}

func testDurableReceiptSnapshotSignedWireGraphProjection(t *testing.T, change receiptSnapshotGraphChange) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	const namespace, resident = "namespaced-v1", "equivalent-receipt-resident"
	const addedKey, addedValue = "isolated-receipt-vertex", "new isolated receipt Vertex"
	const deletedKey = "retired-receipt-vertex"
	const reclaimedKey = "locally-expired-receipt-vertex"
	const edgeEndpoint, thirdEndpoint = "new-protected-edge-endpoint", "third-protected-edge-endpoint"
	now := time.Now().UTC()
	observed, clockID := now.Add(2*time.Second), new(byte)
	var configs [2]service.ReceiptDatabaseConfig
	var configuredTarget atomic.Pointer[graphcache.GraphCache[string, *pb.Vertex]]
	startSearch := func(runtime *service.ServingRuntime, path string) error {
		if !change.diskSearch {
			return nil
		}
		limits := service.SearchLimits{Enabled: true, DefaultLimit: 5, MaxLimit: 25}
		if err := runtime.StartDiskSearch(ctx, path+".search", false, limits.AnalysisLimits,
			func(_ string, value *pb.Vertex) search.Document { return search.Text(value.GetString_()) }); err != nil {
			return err
		}
		runtime.Executor().WithSearchLimits(limits)
		return nil
	}
	f := newPeerSecurityFixture(t, peerSecurityOptions{
		Now:        func() time.Time { return observed },
		TimeBounds: func() (time.Time, time.Time, error) { return observed, observed, nil },
		Time: func() (provider.PeerTimeObservation, error) {
			return peerWireObservation{clockID, observed, observed, 0}, nil
		},
		LogOptions: func(int) mutationlog.Options { return mutationlog.Options{Capacity: 2, SubscriberBuffer: 4} },
		OpenData: func(index int, path string, id hlc.NodeID, log mutationlog.Options) (*service.ServingRuntime, error) {
			config := durableReceiptWireConfig(path, id)
			config.NamespaceFormat, config.Log = namespace, log
			config.Now, config.Receipt.ClockHighWater = now, now
			configure := config.ConfigureGraph
			config.ConfigureGraph = func(graph *graphcache.GraphCache[string, *pb.Vertex]) error {
				if err := configure(graph); err != nil {
					return err
				}
				graph.RetainDanglingEdgeHistory()
				if index == 1 {
					configuredTarget.Store(graph)
				}
				return nil
			}
			configs[index] = config
			runtime, err := service.OpenReceiptDatabase(ctx, config, true)
			if err != nil {
				return nil, err
			}
			if err := startSearch(runtime, path); err != nil {
				return nil, errors.Join(err, runtime.Close())
			}
			runtime.Executor().WithTombstoneTTL(time.Hour)
			return runtime, nil
		},
	})
	source := mountReceiptProtocolWireRuntime(t, f.data[0], configs[0], provider.NetConfig{}, time.Hour, provider.ReceiptModeFresh)
	target := mountReceiptProtocolWireRuntime(t, f.data[1], configs[1], provider.NetConfig{}, time.Hour, provider.ReceiptModeFresh)
	transport, err := provider.NewWorkloadPeerTransport(f.runtimes[1], provider.NetConfig{})
	if err != nil {
		t.Fatal(err)
	}
	installer := newDurableReceiptSnapshotInstaller(t, configs[1], target.server)
	var cancelPeer context.CancelFunc
	start := func() func() {
		t.Helper()
		runCtx, stop := context.WithCancel(ctx)
		cancelPeer = stop
		pump := replication.NewPump(replication.Config{
			NodeID: configs[1].NodeID, NamespaceFormat: namespace, Peers: []string{f.servers[0].URL},
			PeerTransport: transport, BackoffMin: 5 * time.Millisecond, BackoffMax: 20 * time.Millisecond,
			SearchConfigFingerprint: target.server.svc.SearchConfigFingerprint(),
		}, target.server.svc, installer)
		done := make(chan error, 1)
		go func() { done <- pump.Run(runCtx) }()
		return sync.OnceFunc(func() {
			stop()
			select {
			case err := <-done:
				if err != nil {
					t.Error(err)
				}
			case <-time.After(time.Second):
				t.Errorf("signed receipt Pump did not stop: %+v", pump.Snapshot())
			}
		})
	}
	expiration := timestamppb.New(now.Add(30 * time.Minute))
	distinctEndpoints := change.addEdge || change.deleteEdge || change.resetCount != 0
	if distinctEndpoints {
		expiration = nil
	}
	sourceExpiration := timestamppb.New(now.Add(10 * time.Minute))
	replacementKey, replacementExpiration := resident, expiration
	if change.isolatedReplacement {
		replacementKey = "zz-isolated-receipt-renewal"
		replacementExpiration = timestamppb.New(now.Add(30 * time.Minute))
	}
	selectedExpiration := replacementExpiration
	if change.changeExpiration {
		selectedExpiration = timestamppb.New(replacementExpiration.AsTime().Add(time.Minute))
	}
	const replacedValue = "replaced receipt Vertex"
	vertices := []*pb.Vertex{{Key: resident, Value: &pb.Vertex_String_{String_: resident}, Expiration: expiration}}
	var reclaimedDeadline time.Time
	if change.reclaimVertex {
		reclaimedDeadline = time.Now().Add(4 * time.Second)
		vertices = append(vertices, &pb.Vertex{
			Key: reclaimedKey, Value: &pb.Vertex_String_{String_: reclaimedKey},
			Expiration: timestamppb.New(reclaimedDeadline),
		})
	}
	if change.deleteVertex {
		vertices = append(vertices, &pb.Vertex{Key: deletedKey, Value: &pb.Vertex_String_{String_: deletedKey}, Expiration: expiration})
	}
	if distinctEndpoints {
		vertices = append(vertices, &pb.Vertex{Key: edgeEndpoint, Value: &pb.Vertex_String_{String_: edgeEndpoint}})
	}
	if change.mixedTopology {
		vertices = append(vertices, &pb.Vertex{Key: thirdEndpoint, Value: &pb.Vertex_String_{String_: thirdEndpoint}})
	}
	if change.isolatedReplacement {
		vertices = append(vertices, &pb.Vertex{Key: replacementKey, Value: &pb.Vertex_String_{String_: replacementKey}, Expiration: replacementExpiration})
	}
	if _, err := source.raw.PutVertices(ctx, connect.NewRequest(&pb.PutVerticesRequest{
		Vertices: vertices,
	})); err != nil {
		t.Fatal(err)
	}
	edgeKey := graphstore.EdgeKey[string]{Tail: "data:" + resident, Head: "data:" + resident}
	if distinctEndpoints {
		edgeKey.Head = "data:" + edgeEndpoint
	}
	resetKeys := []graphstore.EdgeKey[string]{edgeKey, {Tail: edgeKey.Head, Head: edgeKey.Tail}}[:change.resetCount]
	mixedResetAppend := len(resetKeys) != 0 && change.appendSources
	finiteReset := change.finiteSource && !mixedResetAppend
	var priorResetExpiration *timestamppb.Timestamp
	var priorResetDeadline time.Time
	if change.finitePriorReset {
		priorResetDeadline = now.Add(5 * time.Minute)
		priorResetExpiration = timestamppb.New(priorResetDeadline)
	}
	appendKey := edgeKey
	existingEdge := graphstore.EdgeKey[string]{Tail: edgeKey.Head, Head: "data:" + thirdEndpoint}
	secondEdge := graphstore.EdgeKey[string]{Tail: edgeKey.Tail, Head: existingEdge.Head}
	edgeOrigin := hlc.NodeID{0x2a}
	resetOrigin := edgeOrigin
	if mixedResetAppend {
		appendKey = graphstore.EdgeKey[string]{Tail: edgeKey.Head, Head: edgeKey.Tail}
		resetOrigin = hlc.NodeID{0x2b}
	}
	edgeWall := now.Add(-time.Second).UnixNano()
	addAt := func(key graphstore.EdgeKey[string], seq uint64, weight float32, expiration *timestamppb.Timestamp) {
		t.Helper()
		id := graphcache.ContribID{byte(seq)}
		if change.multiEdgeSources {
			// Contribution order differs from HLC order. Folding the wire
			// order loses the last unit.
			id[0] = [...]byte{2, 3, 1}[seq-1]
		}
		if err := f.primary[0].ApplyMutation(ctx, &pb.Mutation{
			NamespaceFormat: namespace, Seq: seq, Origin: edgeOrigin[:],
			Hlc: &pb.HLCTimestamp{WallNs: edgeWall + int64(seq), NodeId: edgeOrigin[:]},
			Op: &pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_AddEdge{
				AddEdge: &pb.AddEdgeRequest{Edge: &pb.Edge{
					Tail: key.Tail, Head: key.Head, Weight: weight, Expiration: expiration,
				}, ContribId: id[:]},
			}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	add := func(seq uint64, weight float32, expiration *timestamppb.Timestamp) {
		t.Helper()
		addAt(appendKey, seq, weight, expiration)
	}
	reset := func(key graphstore.EdgeKey[string], seq uint64, weight float32, expiration *timestamppb.Timestamp) {
		t.Helper()
		if err := f.primary[0].ApplyMutation(ctx, &pb.Mutation{
			NamespaceFormat: namespace, Seq: seq, Origin: resetOrigin[:],
			Hlc: &pb.HLCTimestamp{WallNs: edgeWall + int64(seq), NodeId: resetOrigin[:]},
			Op: &pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_PutEdge{
				PutEdge: &pb.PutEdgeRequest{Edge: &pb.Edge{
					Tail: key.Tail, Head: key.Head, Weight: weight, Expiration: expiration,
				}},
			}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	if change.mixedTopology {
		addAt(existingEdge, 1, 3, nil)
	}
	if change.appendSources {
		add(1, 3, nil)
	}
	if change.deleteEdge {
		add(1, 3, nil)
	}
	if len(resetKeys) != 0 && !mixedResetAppend {
		reset(resetKeys[0], 1, 3, priorResetExpiration)
	}
	stopSeed := start()
	defer stopSeed()
	if !waitForVertex(t, target.runtime.GraphCache(), "data:"+resident, 4*time.Second) {
		t.Fatal("initial signed Subscribe did not deliver the Graph")
	}
	if change.deleteVertex && !waitForVertex(t, target.runtime.GraphCache(), "data:"+deletedKey, 4*time.Second) {
		t.Fatal("initial signed Subscribe did not deliver the isolated Vertex")
	}
	if change.appendSources {
		if got, ok := waitForEdge(t, target.runtime.GraphCache(), appendKey.Tail, appendKey.Head, 3, 4*time.Second); !ok {
			t.Fatalf("initial signed Subscribe Edge = %v", got)
		}
	}
	if change.deleteEdge {
		if got, ok := waitForEdge(t, target.runtime.GraphCache(), edgeKey.Tail, edgeKey.Head, 3, 4*time.Second); !ok {
			t.Fatalf("initial signed Subscribe before Delete = %v", got)
		}
		add(2, 7, sourceExpiration)
		if got, ok := waitForEdge(t, target.runtime.GraphCache(), edgeKey.Tail, edgeKey.Head, 10, 4*time.Second); !ok {
			t.Fatalf("initial signed Subscribe finite Source before Delete = %v", got)
		}
	}
	for i, key := range resetKeys {
		// Feed the next seed after the previous one was received so the
		// tiny relay still delivers the initial baseline by Subscribe.
		if i > 0 || mixedResetAppend {
			reset(key, uint64(i+1), float32(3+i), priorResetExpiration)
		}
		if got, ok := waitForEdge(t, target.runtime.GraphCache(), key.Tail, key.Head, float32(3+i), 4*time.Second); !ok {
			t.Fatalf("initial signed Subscribe Reset %+v = %v", key, got)
		}
	}
	if change.mixedTopology {
		if got, ok := waitForEdge(t, target.runtime.GraphCache(), existingEdge.Tail, existingEdge.Head, 3, 4*time.Second); !ok {
			t.Fatalf("initial established Edge = %v", got)
		}
	}
	if change.reclaimVertex && !waitForVertex(t, target.runtime.GraphCache(), "data:"+reclaimedKey, 4*time.Second) {
		t.Fatal("initial signed Subscribe did not deliver the expiring Vertex")
	}
	stopSeed()
	if change.reclaimVertex {
		reclaimReceiptSnapshotSeedVertex(t, ctx, reclaimedDeadline, source.runtime, target.runtime)
	}
	before, ok := f.lastSeq(1)
	if !ok || requireOriginSequence(t, target.server.svc, configs[0].NodeID) != 1 {
		t.Fatal("receiver did not commit the initial relay and origin")
	}
	var oldSearch search.IndexMemoryStats
	if change.diskSearch {
		if hits := waitForSearchConvergence(t, ctx, "equivalent", nil, source.raw, target.raw); len(hits) == 0 || hits[0].key != resident {
			t.Fatalf("original receipt Search was not ready: %+v", hits)
		}
		oldSearch = target.runtime.SearchIndexStats(ctx)
		if oldSearch.Health != search.IndexHealthy || oldSearch.Generation == 0 {
			t.Fatalf("unverified old receipt disk Search base: %+v", oldSearch)
		}
	}
	oldEndpoint := receiptProtocolCapability(t, target).GetEndpoint()
	finishBackup := pinNativeSnapshotBackup(t, ctx, target.server.svc.Public().BackupSnapshot)
	old, err := target.runtime.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	closeOld := sync.OnceFunc(func() {
		if err := old.Close(); err != nil {
			t.Error(err)
		}
	})
	defer closeOld()

	wantCutoff := uint64(5)
	if change.deleteVertex {
		deleted, err := source.raw.DeleteVertex(ctx, connect.NewRequest(&pb.DeleteVertexRequest{Key: deletedKey}))
		if err != nil || !deleted.Msg.GetExisted() {
			t.Fatalf("source isolated Vertex Delete = %v/%v", deleted, err)
		}
		wantCutoff++
	}
	var newEdgeSources uint64
	var newEdgeWeight float32
	if change.mixedTopology {
		add(2, 7, nil)
		addAt(secondEdge, 3, 8, nil)
		addAt(existingEdge, 4, 5, nil)
		newEdgeSources, newEdgeWeight = 4, 7
	} else if change.addEdge {
		weights := []float32{7}
		newEdgeWeight = 7
		if change.multiEdgeSources {
			weights = []float32{1 << 30, -(1 << 30), 1}
			newEdgeWeight = 1
		}
		newEdgeSources = uint64(len(weights))
		for i, weight := range weights {
			add(uint64(i+1), weight, nil)
		}
	}
	if change.appendSources {
		var deadline *timestamppb.Timestamp
		if change.finiteSource {
			deadline = sourceExpiration
		}
		add(2, 7, deadline)
		add(3, 11, nil)
	}
	for i, key := range resetKeys {
		var expiration *timestamppb.Timestamp
		if finiteReset && i == len(resetKeys)-1 {
			expiration = sourceExpiration
		}
		reset(key, uint64(len(resetKeys)+i+1), float32(-13-i), expiration)
	}
	rows, err := graphstore.NewRows[string, []byte](tarp.StringCodec{}, tarp.BytesCodec{})
	if err != nil {
		t.Fatal(err)
	}
	checkReclaimed := func(view *graphstore.ReadView) {
		t.Helper()
		watermark, err := graphstore.VertexExpiryWatermark(ctx, view.Snapshot, view.Generation)
		if err != nil || !watermark.Equal(reclaimedDeadline) {
			t.Fatalf("generation %d expiry watermark = %v/%v, want %v", view.Generation, watermark, err, reclaimedDeadline)
		}
		if _, found, err := rows.GetVertex(view.Snapshot, view.Generation, "data:"+reclaimedKey); err != nil || found {
			t.Fatalf("generation %d retained the reclaimed Vertex: %t/%v", view.Generation, found, err)
		}
	}
	checkSources := func(view *graphstore.ReadView, original bool) {
		t.Helper()
		for seq, weight := range []float32{3, 7, 11} {
			id := graphstore.SourceID{ContribID: [24]byte{byte(seq + 1)}}
			got, found, err := rows.GetSource(view.Snapshot, view.Generation, appendKey, id)
			if original && seq > 0 {
				if found || err != nil {
					t.Fatalf("retained view contains incoming Source %v: %+v/%t/%v", id, got, found, err)
				}
				continue
			}
			var deadline time.Time
			if seq == 1 && change.finiteSource {
				deadline = sourceExpiration.AsTime()
			}
			if err != nil || !found || got.Weight != weight || !got.Expiration.Equal(deadline) ||
				got.HLC != (hlc.Timestamp{WallNs: edgeWall + int64(seq+1), NodeID: edgeOrigin}) {
				t.Fatalf("Source %v = %+v/%t/%v, want weight %v and deadline %v", id, got, found, err, weight, deadline)
			}
		}
	}
	checkReset := func(view *graphstore.ReadView, key graphstore.EdgeKey[string], seq uint64, weight float32, expiration time.Time) {
		t.Helper()
		stamp := hlc.Timestamp{WallNs: edgeWall + int64(seq), NodeID: resetOrigin}
		header, found, err := rows.GetEdge(view.Snapshot, view.Generation, key)
		if err != nil || !found || header != (graphstore.Edge{HLC: stamp}) {
			t.Fatalf("Reset header = %+v/%t/%v", header, found, err)
		}
		want := graphstore.Source{HLC: stamp, Weight: weight, Expiration: expiration}
		got, found, err := rows.GetSource(view.Snapshot, view.Generation, key, graphstore.SourceID{})
		if err != nil || !found || !got.Equal(want) {
			t.Fatalf("Reset Source = %+v/%t/%v, want %+v", got, found, err, want)
		}
	}
	status := func(raw graphv1connect.LanternServiceClient, id []byte) *pb.ReceiptStatus {
		t.Helper()
		got, err := raw.GetReceiptStatus(ctx, connect.NewRequest(&pb.GetReceiptStatusRequest{OperationId: id}))
		if err != nil || got.Msg.GetStatus() == nil {
			t.Fatalf("receipt status = %v/%v", got, err)
		}
		return got.Msg.GetStatus()
	}
	sourceCapability := receiptProtocolCapability(t, source)
	var original []*pb.ReceiptStatus
	var ids [][]byte
	if change.deleteEdge {
		receipt := receiptProtocolContext(t, sourceCapability, 0x60, 1, now)
		deleted, err := source.raw.DeleteEdge(ctx, connect.NewRequest(&pb.DeleteEdgeRequest{
			Tail: resident, Head: edgeEndpoint, ReceiptContext: receipt,
		}))
		if err != nil || !deleted.Msg.GetExisted() {
			t.Fatalf("source protected Edge Delete = %v/%v", deleted, err)
		}
		id := receipt.GetOperationIds()[0]
		got := status(source.raw, id)
		if got.GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED {
			t.Fatalf("source Delete receipt not confirmed: %v", got)
		}
		original, ids = append(original, got), append(ids, id)
		wantCutoff++
	}
	for nonce := byte(0x61); nonce <= 0x64; nonce++ {
		receipt := receiptProtocolContext(t, sourceCapability, nonce, 1, now)
		put := &pb.PutVertexRequest{
			Vertex:         &pb.Vertex{Key: resident, Value: &pb.Vertex_String_{String_: "condition did not apply"}},
			IfAbsent:       true,
			ReceiptContext: receipt,
		}
		want := pb.PutOutcome_PUT_OUTCOME_CONDITION_NOT_MET
		if change.replaceVertex && nonce == 0x61 {
			put.Vertex.Key = replacementKey
			put.Vertex.Value = &pb.Vertex_String_{String_: replacedValue}
			if change.unsetReplacementValue {
				put.Vertex.Value = nil
			}
			put.Vertex.Expiration = selectedExpiration
			put.IfAbsent = false
			want = pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE
		}
		if change.addVertex && nonce == 0x61 {
			put.Vertex = &pb.Vertex{Key: addedKey, Value: &pb.Vertex_String_{String_: addedValue}, Expiration: expiration}
			want = pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE
		}
		response, err := source.raw.PutVertex(ctx, connect.NewRequest(put))
		if err != nil || response.Msg.GetOutcome() != want {
			t.Fatalf("source receipt Put = %v/%v, want %v", response, err, want)
		}
		id := receipt.GetOperationIds()[0]
		got := status(source.raw, id)
		if got.GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED {
			t.Fatalf("source receipt decision not confirmed: %v", got)
		}
		original, ids = append(original, got), append(ids, id)
	}
	sourceOrigin := configs[0].NodeID
	cutoff := source.server.svc.LocalSeq(sourceOrigin)
	if first, ok := f.firstSeq(0); !ok || first <= before+1 || cutoff != wantCutoff {
		t.Fatalf("receipt commits did not produce a relay gap: %d/%t cutoff=%d", first, ok, cutoff)
	}
	var oldVertex, selectedVertex graphstore.VertexMetadata
	var deletedFloor, deletedEdgeFloor graphstore.Floor
	deletedFloorKey := graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: "data:" + deletedKey}
	deletedEdgeFloorKey := graphstore.FloorKey[string]{Kind: graphstore.EdgeTombstone, Tail: edgeKey.Tail, Head: edgeKey.Head}
	vertexMeta := func(view *graphstore.ReadView, expiration *timestamppb.Timestamp) graphstore.VertexMetadata {
		t.Helper()
		got, found, err := rows.GetVertexMetadata(view.Snapshot, view.Generation, "data:"+replacementKey)
		var deadline time.Time
		if expiration != nil {
			deadline = expiration.AsTime()
		}
		if err != nil || !found || !got.Expiration.Equal(deadline) || got.HLC == (hlc.Timestamp{}) {
			t.Fatalf("Vertex metadata = %+v/%t/%v, want expiration %v with nonzero HLC", got, found, err, expiration)
		}
		return got
	}
	if err := source.runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		if change.reclaimVertex {
			checkReclaimed(old)
			checkReclaimed(view)
		}
		equal, err := old.Rows().EqualGraph(ctx, view.Rows())
		if err != nil || equal != (!change.appendSources && !change.replaceVertex && !change.addVertex && !change.deleteVertex && !change.addEdge && !change.deleteEdge && len(resetKeys) == 0) {
			t.Fatalf("sender Graph byte equality = %t/%v under %+v", equal, err, change)
		}
		if change.appendSources {
			checkSources(old, true)
			checkSources(view, false)
		}
		if change.replaceVertex {
			oldVertex, selectedVertex = vertexMeta(old, replacementExpiration), vertexMeta(view, selectedExpiration)
			if !oldVertex.HLC.Less(selectedVertex.HLC) {
				t.Fatalf("Vertex replacement clock did not advance: %+v → %+v", oldVertex, selectedVertex)
			}
		}
		if change.deleteVertex {
			floor, found, err := rows.GetFloor(view.Snapshot, view.Generation, deletedFloorKey)
			if err != nil || !found || floor.HLC == (hlc.Timestamp{}) || !floor.Expiration.After(now) {
				t.Fatalf("source deletion floor: %+v/%t/%v", floor, found, err)
			}
			deletedFloor = floor
		}
		if change.deleteEdge {
			floor, found, err := rows.GetFloor(view.Snapshot, view.Generation, deletedEdgeFloorKey)
			if err != nil || !found || floor.HLC == (hlc.Timestamp{}) || !floor.Expiration.After(now) {
				t.Fatalf("source Edge deletion floor: %+v/%t/%v", floor, found, err)
			}
			deletedEdgeFloor = floor
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	selected, release := make(chan struct{}), make(chan struct{})
	resumeRebuild := sync.OnceFunc(func() { close(release) })
	if change.finitePriorReset {
		target.server.svc.WithLogger(slog.New(receiptSelectedRebuildObserver{
			Handler: slog.Default().Handler(),
			selected: func() {
				close(selected)
				<-release
			},
		}))
	}
	stopInstall := start()
	defer func() {
		resumeRebuild()
		stopInstall()
	}()
	var oldBackup []*pb.BackupSnapshotResponse
	if change.finitePriorReset {
		select {
		case <-selected:
		case <-ctx.Done():
			t.Fatal("signed native Receipt did not reach its selected rebuild", ctx.Err())
		}
		policy := configuredTarget.Load()
		if policy == nil || policy.StorageBoundTo(target.runtime.GraphStore()) || policy.VertexCount() != 0 || policy.EdgeCount() != 0 {
			t.Fatal("signed Receipt built an overlapping Graph before the confirmed marker")
		}
		if change.diskSearch {
			wait, stopWaiting := context.WithTimeout(ctx, 4*time.Second)
			defer stopWaiting()
			tick := time.NewTicker(10 * time.Millisecond)
			defer tick.Stop()
			for {
				stats := target.runtime.SearchIndexStats(wait)
				revision := target.runtime.GraphStore().CommittedRevision()
				if stats.Health == search.IndexHealthy && stats.Generation != oldSearch.Generation && revision > old.Revision+1 {
					break
				}
				select {
				case <-tick.C:
				case <-wait.Done():
					t.Fatalf("disk Search did not select its new base while Receipt Graph rebuild was held: %+v, revision %d", stats, revision)
				}
			}
		} else if revision := target.runtime.GraphStore().CommittedRevision(); revision != old.Revision+1 {
			t.Fatalf("selected Receipt rebuild started at revision %d, want %d", revision, old.Revision+1)
		}
		capability, err := target.raw.GetReceiptCapability(ctx, connect.NewRequest(&pb.GetReceiptCapabilityRequest{}))
		if err != nil || capability.Msg.GetEnabled() || capability.Msg.GetEndpoint() != nil {
			t.Fatalf("receipt capability exposed an endpoint during selected rebuild: %v/%v", capability, err)
		}
		oldBackup = finishBackup()
		if change.advanceServiceRevision {
			// Advance only the active revision, with exact same service bytes.
			if err := target.runtime.GraphStore().Update(func(gen uint64, snap *tarp.Snapshot, batch *tarp.WriteBatch) error {
				lo, hi := tarp.PrefixRange(graphstore.ServicePrefix(gen))
				for row, err := range snap.ScanRange(ctx, lo, hi) {
					if err != nil {
						return err
					}
					batch.Put(row.Key, row.Value)
					return nil
				}
				return errors.New("selected receipt image lacks service rows")
			}); err != nil {
				t.Fatal(err)
			}
		} else {
			cancelPeer()
		}
		resumeRebuild()
	}
	wait, doneWaiting := context.WithTimeout(ctx, 5*time.Second)
	defer doneWaiting()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for requireOriginSequence(t, target.server.svc, sourceOrigin) != cutoff {
		select {
		case <-ticker.C:
		case <-wait.Done():
			t.Fatalf("signed receipt receiver frontier = %d, want %d: %v", requireOriginSequence(t, target.server.svc, sourceOrigin), cutoff, wait.Err())
		}
	}
	stopInstall()
	if change.advanceServiceRevision {
		if revision := target.runtime.GraphStore().CommittedRevision(); revision != old.Revision+2 {
			t.Fatalf("selected Receipt published at revision %d, want %d", revision, old.Revision+2)
		}
	}
	projected := configuredTarget.Load()
	if projected == nil || projected == target.runtime.GraphCache() {
		t.Fatal("signed Snapshot did not configure a separate candidate")
	}
	projectionBuilt := projected.StorageBoundTo(target.runtime.GraphStore()) || projected.VertexCount() != 0 || projected.EdgeCount() != 0
	if projectionBuilt != (change.finitePriorReset || distinctEndpoints &&
		change.replaceVertex && !change.isolatedReplacement) {
		t.Fatalf("signed Snapshot built a Graph projection = %t under %+v", projectionBuilt, change)
	}
	if after, ok := f.lastSeq(1); !ok || after != before+1 {
		t.Fatalf("receipt baseline advanced relay %d → %d (%t)", before, after, ok)
	}
	if err := target.runtime.GraphStore().WithReadView(func(active *graphstore.ReadView) error {
		if old.Generation == active.Generation {
			t.Fatal("signed receipt Snapshot did not select a fresh generation")
		}
		if change.appendSources && change.finiteSource {
			at := sourceExpiration.AsTime()
			before, err := rows.EdgeAt(ctx, active.Rows(), appendKey, at.Add(-time.Nanosecond))
			if err != nil || !before.Found || before.Weight != 21 {
				t.Fatalf("fold before Source expiry = %+v/%v", before, err)
			}
			after, err := rows.EdgeAt(ctx, active.Rows(), appendKey, at)
			if err != nil || !after.Found || after.Weight != 14 {
				t.Fatalf("fold at Source expiry = %+v/%v", after, err)
			}
		}
		return source.runtime.GraphStore().WithReadView(func(sourceView *graphstore.ReadView) error {
			equal, err := active.Rows().EqualGraph(ctx, sourceView.Rows())
			if err != nil || !equal {
				t.Fatalf("selected Graph differs from source raw rows: %t/%v", equal, err)
			}
			return nil
		})
	}); err != nil {
		t.Fatal(err)
	}
	backup := oldBackup
	if !change.finitePriorReset {
		backup = finishBackup()
	}
	if len(backup) == 0 || backup[0].GetVertex().GetKey() != resident ||
		backup[0].GetVertex().GetString_() != resident ||
		!proto.Equal(backup[0].GetVertex().GetExpiration(), expiration) {
		t.Fatalf("pinned Backup lost original vertex: %v", backup)
	}
	if change.appendSources && !mixedResetAppend {
		if len(backup) != 2 || backup[1].GetEdge().GetWeight() != 3 ||
			backup[1].GetEdge().GetTail() != resident || backup[1].GetEdge().GetHead() != resident {
			t.Fatalf("pinned Backup contains a changed Edge: %v", backup)
		}
		checkSources(old, true)
	} else if len(resetKeys) != 0 {
		edgeOffset := 2
		wantBackup := edgeOffset + len(resetKeys)
		if mixedResetAppend {
			wantBackup++
		}
		if change.isolatedReplacement {
			wantBackup++
			edgeOffset++
		}
		if len(backup) != wantBackup || backup[1].GetVertex().GetKey() != edgeEndpoint {
			t.Fatalf("pinned Backup changed the prior Reset: %v", backup)
		}
		if change.isolatedReplacement && (backup[2].GetVertex().GetKey() != replacementKey ||
			backup[2].GetVertex().GetString_() != replacementKey ||
			!proto.Equal(backup[2].GetVertex().GetExpiration(), replacementExpiration)) {
			t.Fatalf("pinned Backup lost the prior isolated Vertex: %v", backup)
		}
		for i, key := range resetKeys {
			edge := backup[edgeOffset+i].GetEdge()
			if edge.GetTail() != strings.TrimPrefix(key.Tail, "data:") || edge.GetHead() != strings.TrimPrefix(key.Head, "data:") ||
				edge.GetWeight() != float32(3+i) || !proto.Equal(edge.GetExpiration(), priorResetExpiration) {
				t.Fatalf("pinned Backup changed prior Reset %+v: %v", key, edge)
			}
			checkReset(old, key, uint64(i+1), float32(3+i), priorResetDeadline)
		}
		if mixedResetAppend {
			edge := backup[wantBackup-1].GetEdge()
			if edge.GetTail() != edgeEndpoint || edge.GetHead() != resident || edge.GetWeight() != 3 {
				t.Fatalf("pinned Backup changed the second bucket: %v", edge)
			}
			checkSources(old, true)
		}
	} else if change.addEdge {
		if change.mixedTopology {
			if len(backup) != 4 || backup[1].GetVertex().GetKey() != edgeEndpoint || backup[2].GetVertex().GetKey() != thirdEndpoint ||
				backup[3].GetEdge().GetTail() != edgeEndpoint || backup[3].GetEdge().GetHead() != thirdEndpoint || backup[3].GetEdge().GetWeight() != 3 {
				t.Fatalf("pinned Backup changed the prior mixed topology: %v", backup)
			}
			if err := rows.VerifyNoEdgeRows(ctx, old.Snapshot, old.Generation, secondEdge); err != nil {
				t.Fatal(err)
			}
			source, found, err := rows.GetSource(old.Snapshot, old.Generation, existingEdge, graphstore.SourceID{ContribID: [24]byte{1}})
			if err != nil || !found || source.Weight != 3 || source.HLC != (hlc.Timestamp{WallNs: edgeWall + 1, NodeID: edgeOrigin}) {
				t.Fatalf("old receipt pin lost established Source: %+v/%t/%v", source, found, err)
			}
			if _, found, err := rows.GetSource(old.Snapshot, old.Generation, existingEdge, graphstore.SourceID{ContribID: [24]byte{4}}); err != nil || found {
				t.Fatalf("old receipt pin contains appended Source: %t/%v", found, err)
			}
		} else if len(backup) != 2 || backup[1].GetVertex().GetKey() != edgeEndpoint {
			t.Fatalf("pinned Backup changed the old endpoints or contained an Edge: %v", backup)
		}
		if err := rows.VerifyNoEdgeRows(ctx, old.Snapshot, old.Generation, edgeKey); err != nil {
			t.Fatal(err)
		}
	} else if change.deleteEdge {
		if len(backup) != 3 || backup[1].GetVertex().GetKey() != edgeEndpoint ||
			backup[2].GetEdge().GetTail() != resident || backup[2].GetEdge().GetHead() != edgeEndpoint ||
			backup[2].GetEdge().GetWeight() != 10 {
			t.Fatalf("pinned Backup lost the removed Edge: %v", backup)
		}
		for seq, weight := range []float32{3, 7} {
			id := graphstore.SourceID{ContribID: [24]byte{byte(seq + 1)}}
			row, found, err := rows.GetSource(old.Snapshot, old.Generation, edgeKey, id)
			if err != nil || !found || row.Weight != weight || row.HLC != (hlc.Timestamp{WallNs: edgeWall + int64(seq+1), NodeID: edgeOrigin}) {
				t.Fatalf("pinned Source %v = %+v/%t/%v", id, row, found, err)
			}
			if seq == 1 && !row.Expiration.Equal(sourceExpiration.AsTime()) {
				t.Fatalf("pinned finite Source lost deadline: %+v", row)
			}
		}
		if _, found, err := rows.GetFloor(old.Snapshot, old.Generation, deletedEdgeFloorKey); err != nil || found {
			t.Fatalf("prior pin acquired selected Edge floor = %t/%v", found, err)
		}
	} else if change.deleteVertex {
		if len(backup) != 2 || backup[1].GetVertex().GetKey() != deletedKey || backup[1].GetVertex().GetString_() != deletedKey {
			t.Fatalf("pinned Backup lost the removed Vertex: %v", backup)
		}
		if _, found, err := rows.GetVertex(old.Snapshot, old.Generation, "data:"+deletedKey); err != nil || !found {
			t.Fatalf("old signed receiver pin lost isolated Vertex = %t/%v", found, err)
		}
		if _, found, err := rows.GetFloor(old.Snapshot, old.Generation, deletedFloorKey); err != nil || found {
			t.Fatalf("old signed receiver pin acquired the deletion floor = %t/%v", found, err)
		}
	} else if len(backup) != 1 {
		t.Fatalf("pinned Backup gained rows: %v", backup)
	}
	if change.reclaimVertex {
		checkReclaimed(old)
	}
	if newEndpoint := receiptProtocolCapability(t, target).GetEndpoint(); proto.Equal(newEndpoint, oldEndpoint) {
		t.Fatal("native Graph selector did not rotate the receipt endpoint")
	}
	if change.replaceVertex && vertexMeta(old, replacementExpiration) != oldVertex {
		t.Fatal("selected replacement changed the old pinned Vertex")
	}
	if change.addVertex {
		if _, found, err := rows.GetVertex(old.Snapshot, old.Generation, "data:"+addedKey); err != nil || found {
			t.Fatalf("old signed receiver pin contained isolated Vertex = %t/%v", found, err)
		}
	}
	check := func(wire receiptProtocolWireServer) {
		t.Helper()
		if change.diskSearch {
			result, err := wire.raw.SearchVertices(ctx, connect.NewRequest(&pb.SearchVerticesRequest{
				Query: "replaced", Limit: 5, Prefix: resident, Projection: pb.SearchProjection_SEARCH_PROJECTION_FULL_VERTEX,
			}))
			if err != nil {
				t.Fatal(err)
			}
			hits := result.Msg.GetHits()
			if len(hits) != 1 || hits[0].GetKey() != resident || hits[0].GetVertex().GetString_() != replacedValue {
				t.Fatalf("selected receipt Search returned the wrong full Vertex: %+v", hits)
			}
		}
		for i, id := range ids {
			if got := status(wire.raw, id); !proto.Equal(got, original[i]) {
				t.Fatalf("selected receipt %d = %v, want %v", i, got, original[i])
			}
		}
		if got := requireOriginSequence(t, wire.server.svc, sourceOrigin); got != cutoff {
			t.Fatalf("installed source frontier = %d, want %d", got, cutoff)
		}
		if change.reclaimVertex {
			if err := wire.runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
				checkReclaimed(view)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		if change.deleteVertex {
			if _, err := wire.raw.GetVertex(ctx, connect.NewRequest(&pb.GetVertexRequest{Key: deletedKey})); connect.CodeOf(err) != connect.CodeNotFound {
				t.Fatalf("removed Vertex read = %v", err)
			}
			graph := wire.runtime.GraphCache()
			stats := graph.CausalMetadataStats()
			if graph.VertexCount() != 1 || stats.VertexEntries != 2 || graph.VertexHLCCount() != 0 ||
				!stats.OldestVertexRetentionDeadline.Equal(deletedFloor.Expiration) {
				t.Fatalf("removed Vertex left membership or resident clock: count=%d causal=%+v clock=%d",
					graph.VertexCount(), stats, graph.VertexHLCCount())
			}
			if err := wire.runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
				got, found, err := rows.GetFloor(view.Snapshot, view.Generation, deletedFloorKey)
				if err != nil || !found || got != deletedFloor {
					t.Fatalf("selected exact Delete floor: %+v/%t/%v, want %+v", got, found, err, deletedFloor)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		if change.replaceVertex {
			value, err := wire.raw.GetVertex(ctx, connect.NewRequest(&pb.GetVertexRequest{Key: replacementKey}))
			expected := &pb.Vertex{Key: replacementKey, Expiration: selectedExpiration}
			if !change.unsetReplacementValue {
				expected.Value = &pb.Vertex_String_{String_: replacedValue}
			}
			if err != nil || !proto.Equal(value.Msg.GetVertex(), expected) {
				t.Fatalf("selected Vertex replacement = %v/%v", value, err)
			}
			wantCausal := 1
			if distinctEndpoints {
				wantCausal++
			}
			if change.deleteVertex || change.isolatedReplacement {
				wantCausal++
			}
			if got := wire.runtime.GraphCache().CausalMetadataStats().VertexEntries; got != wantCausal {
				t.Fatalf("Vertex replacement changed causal membership: %d, want %d", got, wantCausal)
			}
			if err := wire.runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
				if got := vertexMeta(view, selectedExpiration); got != selectedVertex {
					t.Fatalf("selected exact Vertex metadata = %+v, want %+v", got, selectedVertex)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		if change.addVertex {
			value, err := wire.raw.GetVertex(ctx, connect.NewRequest(&pb.GetVertexRequest{Key: addedKey}))
			if err != nil || value.Msg.GetVertex().GetString_() != addedValue ||
				!proto.Equal(value.Msg.GetVertex().GetExpiration(), expiration) {
				t.Fatalf("selected isolated Vertex = %v/%v", value, err)
			}
			graph := wire.runtime.GraphCache()
			wantCausal := 2
			if change.addEdge || len(resetKeys) != 0 {
				wantCausal++
			}
			if got := graph.CausalMetadataStats().VertexEntries; got != wantCausal || graph.VertexCount() != wantCausal || graph.VertexHLCCount() != 0 {
				t.Fatalf("isolated receipt Vertex causal count = %d, vertices = %d, resident clocks = %d", got, graph.VertexCount(), graph.VertexHLCCount())
			}
		}
		if change.addEdge {
			if got := requireOriginSequence(t, wire.server.svc, edgeOrigin); got != newEdgeSources {
				t.Fatalf("inserted Edge origin frontier = %d, want %d", got, newEdgeSources)
			}
			edge, err := wire.raw.GetEdge(ctx, connect.NewRequest(&pb.GetEdgeRequest{Tail: resident, Head: edgeEndpoint}))
			if err != nil || edge.Msg.GetEdge().GetWeight() != newEdgeWeight || edge.Msg.GetEdge().GetExpiration() != nil {
				t.Fatalf("selected protected Edge = %v/%v", edge, err)
			}
			graph := wire.runtime.GraphCache()
			wantEdges, wantVertices := 1, 2
			if change.mixedTopology {
				wantEdges, wantVertices = 3, 3
				for _, key := range []graphstore.EdgeKey[string]{existingEdge, secondEdge} {
					if weight, found := graph.GetWeight(key.Tail, key.Head); !found || weight != 8 {
						t.Fatalf("selected mixed Edge %+v = %v/%t", key, weight, found)
					}
				}
			}
			if change.addVertex {
				wantVertices++
			}
			if graph.EdgeCount() != wantEdges || graph.VertexCount() != wantVertices || graph.CausalMetadataStats().EdgeEntries != 0 {
				t.Fatalf("selected topology or Edge floor count = %d/%d/%+v", graph.EdgeCount(), graph.VertexCount(), graph.CausalMetadataStats())
			}
		}
		if change.deleteEdge {
			if _, err := wire.raw.GetEdge(ctx, connect.NewRequest(&pb.GetEdgeRequest{Tail: resident, Head: edgeEndpoint})); connect.CodeOf(err) != connect.CodeNotFound {
				t.Fatalf("removed Edge read = %v", err)
			}
			graph := wire.runtime.GraphCache()
			stats := graph.CausalMetadataStats()
			if graph.EdgeCount() != 0 || graph.VertexCount() != 2 || stats.EdgeEntries != 1 ||
				!stats.OldestEdgeRetentionDeadline.Equal(deletedEdgeFloor.Expiration) {
				t.Fatalf("removed Edge projection = %d/%d/%+v", graph.EdgeCount(), graph.VertexCount(), stats)
			}
			if got := requireOriginSequence(t, wire.server.svc, edgeOrigin); got != 2 {
				t.Fatalf("removed Edge prior Source frontier = %d, want 2", got)
			}
			if err := wire.runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
				if err := rows.VerifyNoEdgeRows(ctx, view.Snapshot, view.Generation, edgeKey); err != nil {
					return err
				}
				row, found, err := rows.GetFloor(view.Snapshot, view.Generation, deletedEdgeFloorKey)
				if err != nil || !found || row != deletedEdgeFloor {
					t.Fatalf("selected exact Edge Delete floor: %+v/%t/%v, want %+v", row, found, err, deletedEdgeFloor)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		if change.appendSources {
			if got := requireOriginSequence(t, wire.server.svc, edgeOrigin); got != 3 {
				t.Fatalf("installed edge frontier = %d, want 3", got)
			}
			if got, live := wire.runtime.GraphCache().GetWeight(appendKey.Tail, appendKey.Head); !live || got != 21 {
				t.Fatalf("installed Edge fold = %v/%t, want 21/true", got, live)
			}
			if err := wire.runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
				checkSources(view, false)
				if change.finiteSource && (change.addVertex || mixedResetAppend) {
					at := sourceExpiration.AsTime()
					fold, err := rows.EdgeAt(ctx, view.Rows(), appendKey, at)
					if err != nil || !fold.Found || fold.Weight != 14 {
						t.Fatalf("retained Edge at Source deadline = %+v/%v", fold, err)
					}
				}
				if change.addVertex && change.finiteSource {
					at := sourceExpiration.AsTime()
					if _, found, err := rows.VertexAt(view.Rows(), "data:"+addedKey, at); err != nil || !found {
						t.Fatalf("isolated Vertex at Source deadline = %t/%v", found, err)
					}
					if _, found, err := rows.VertexAt(view.Rows(), "data:"+addedKey, expiration.AsTime()); err != nil || found {
						t.Fatalf("isolated Vertex at its own deadline = %t/%v", found, err)
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		if len(resetKeys) != 0 {
			graph := wire.runtime.GraphCache()
			wantEdges := len(resetKeys)
			if mixedResetAppend {
				wantEdges++
			}
			if graph.EdgeCount() != wantEdges || graph.CausalMetadataStats().EdgeEntries != len(resetKeys) || requireOriginSequence(t, wire.server.svc, resetOrigin) != uint64(2*len(resetKeys)) {
				t.Fatal("installed Reset changed topology or causal membership, or lost its origin")
			}
			if err := wire.runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
				for i, key := range resetKeys {
					wantWeight := float32(-13 - i)
					var deadline time.Time
					if finiteReset && i == len(resetKeys)-1 {
						deadline = sourceExpiration.AsTime()
					}
					if got, expiration, live := graph.GetEdgeDetail(key.Tail, key.Head); !live || got != wantWeight || !expiration.Equal(deadline) {
						t.Fatalf("installed Reset fold for %+v = %g/%v/%t, want %g/%v", key, got, expiration, live, wantWeight, deadline)
					}
					checkReset(view, key, uint64(len(resetKeys)+i+1), wantWeight, deadline)
					if !deadline.IsZero() {
						before, err := rows.EdgeAt(ctx, view.Rows(), key, deadline.Add(-time.Nanosecond))
						if err != nil || !before.Found || before.Weight != wantWeight || !before.Expiration.Equal(deadline) {
							t.Fatalf("selected Reset immediately before deadline = %+v/%v", before, err)
						}
						at, err := rows.EdgeAt(ctx, view.Rows(), key, deadline)
						if err != nil || at.Found {
							t.Fatalf("selected Reset at deadline = %+v/%v", at, err)
						}
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
	check(target)
	closeOld()
	if err := target.runtime.Close(); err != nil {
		t.Fatal(err)
	}
	config := configs[1]
	config.Now = time.Now()
	config.Receipt.ClockHighWater = config.Now
	reopened, err := service.OpenReceiptDatabase(ctx, config, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := reopened.Close(); err != nil {
			t.Error(err)
		}
	})
	if err := startSearch(reopened, config.Path); err != nil {
		t.Fatal(err)
	}
	check(mountReceiptProtocolWireRuntime(t, reopened, config, provider.NetConfig{}, time.Hour, provider.ReceiptModeRestart))
}

// Let ordinary online GC reclaim the replicated seed on each peer without
// letting a GC tick race the later signed Snapshot selection.
func reclaimReceiptSnapshotSeedVertex(t *testing.T, ctx context.Context, deadline time.Time, runtimes ...*service.ServingRuntime) {
	t.Helper()
	gc, cancel := context.WithTimeout(ctx, 8*time.Second)
	var watchers sync.WaitGroup
	defer func() {
		cancel()
		watchers.Wait()
	}()
	for _, runtime := range runtimes {
		watchers.Go(func() { runtime.GraphCache().Watch(gc, 20*time.Millisecond) })
	}
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for _, runtime := range runtimes {
		for {
			var expired bool
			if err := runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
				watermark, err := graphstore.VertexExpiryWatermark(gc, view.Snapshot, view.Generation)
				expired = watermark.Equal(deadline)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if expired {
				break
			}
			select {
			case <-ticker.C:
			case <-gc.Done():
				t.Fatalf("ordinary GC did not reclaim the receipt Snapshot seed: %v", gc.Err())
			}
		}
	}
}
