package dataruntime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	"github.com/anaregdesign/lantern/core/search"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/dataruntime/internal/snapshotgraph"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/tarp"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// PauseReceiptBaselineBeforeFinalCut lets the external native-wire test apply
// physical pressure after the fully certified hidden generation is written.
func PauseReceiptBaselineBeforeFinalCut(runtime *ServingRuntime, pause func() error) func() {
	previous := runtime.receipt.installFault
	runtime.receipt.installFault = func(point receiptBaselineInstallFaultPoint) error {
		if point == receiptBaselineAfterStageBeforeFinalCut {
			return pause()
		}
		return nil
	}
	return func() { runtime.receipt.installFault = previous }
}

// ReceiptRowAtTestCut reads the exact active receipt bytes without advancing the
// ledger clock. Public status and capability calls advance that clock.
func ReceiptRowAtTestCut(ctx context.Context, view *graphstore.ReadView, id []byte) ([]byte, error) {
	return readTarpReceiptValue(ctx, view.Snapshot, append(tarpServiceKey(view.Generation, tarpReceiptRow), id...), tarpstorage.GraphMaxRecordBytes)
}

type receiptBaselineTestCodec struct {
	raw       []byte
	build     func() (*ReceiptBaselineCandidate, error)
	onCapture func(ReceiptWholeStateCapture)
}

func (c *receiptBaselineTestCodec) observeCapture(ctx context.Context, capture ReceiptWholeStateCapture) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.onCapture != nil {
		c.onCapture(capture)
	}
	return nil
}

func (c *receiptBaselineTestCodec) DigestCombinedReceiptBaseline(ctx context.Context, capture ReceiptWholeStateCapture) ([32]byte, uint64, error) {
	if err := c.observeCapture(ctx, capture); err != nil {
		return [32]byte{}, 0, err
	}
	return sha256.Sum256(c.raw), uint64(len(c.raw)), nil
}

func (c *receiptBaselineTestCodec) StageReceiptBaselineCapture(
	ctx context.Context,
	capture ReceiptWholeStateCapture,
	_ ReceiptBaselineGraphOwnership,
	_ mutationreceipt.Config,
	_ time.Duration,
	_ func(*graphcache.GraphCache[string, *pb.Vertex]) error,
) (*ReceiptBaselineCandidate, []*pb.SnapshotResponse, error) {
	if err := c.observeCapture(ctx, capture); err != nil {
		return nil, nil, err
	}
	candidate, err := c.build()
	frames := make([]*pb.SnapshotResponse, len(capture.Graph))
	for i, frame := range capture.Graph {
		frames[i] = proto.CloneOf(frame)
	}
	return candidate, frames, err
}

type receiptBaselineTestImage struct {
	capture ReceiptWholeStateCapture
	codec   *receiptBaselineTestCodec
	id      mutationreceipt.ID
	origin  hlc.NodeID
	cutoff  hlc.Timestamp
}

func setReceiptBaselineTestRetired(
	image *receiptBaselineTestImage,
	state mutationreceipt.RetiredCatalogSnapshot,
) {
	image.capture.Retired = state
	build := image.codec.build
	image.codec.build = func() (*ReceiptBaselineCandidate, error) {
		candidate, err := build()
		if candidate != nil {
			candidate.Retired = state
		}
		return candidate, err
	}
}

func newReceiptBaselineTestImage(t *testing.T, config ReceiptDatabaseConfig) receiptBaselineTestImage {
	t.Helper()
	issued := config.Receipt.ClockHighWater.Truncate(time.Millisecond)
	if issued.IsZero() {
		issued = time.Now().Add(-time.Minute).Truncate(time.Millisecond)
	}
	policy := clearReceiptClockHighWater(config.Receipt)
	store, err := mutationreceipt.New(policy)
	if err != nil {
		t.Fatal(err)
	}
	id, err := mutationreceipt.NewID(policy.Epoch, issued, [24]byte{0x91})
	if err != nil {
		t.Fatal(err)
	}
	resource, err := receiptResourceIdentity(config.NamespaceFormat, keyspace.DataPrefix+"baseline-searchable", "")
	if err != nil {
		t.Fatal(err)
	}
	intent := mutationreceipt.Intent{
		ID: id, Group: mutationreceipt.GroupID{0x92}, Count: 1,
		Kind: mutationreceipt.PutVertex, Digest: mutationreceipt.IntentDigest([]byte("baseline")), Resource: resource,
	}
	tx, err := store.Begin(issued)
	if err != nil {
		t.Fatal(err)
	}
	if classification, _, err := tx.Classify([]mutationreceipt.Intent{intent}); err != nil ||
		classification != mutationreceipt.Fresh {
		t.Fatalf("classify baseline receipt = %v, %v", classification, err)
	}
	if err := tx.Reserve([][]byte{[]byte("baseline-result")}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Stage(); err != nil {
		t.Fatal(err)
	}
	tx.Commit()
	snapshot, err := store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	policy.ClockHighWater = snapshot.ClockHighWater()
	retired, err := newEmptyRetiredCatalogSnapshot(policy, snapshot.ClockHighWaterMillis)
	if err != nil {
		t.Fatal(err)
	}
	var origin hlc.NodeID
	for i := range origin {
		origin[i] = 0x88
	}
	cutoff := hlc.Timestamp{WallNs: issued.Add(10 * time.Minute).UnixNano(), Logical: 3, NodeID: origin}
	origins := []OriginState{{Origin: origin, LastSeq: 1, LastHLC: cutoff}}
	build := func() (*ReceiptBaselineCandidate, error) {
		receipts, err := mutationreceipt.NewFromSnapshot(policy, snapshot)
		if err != nil {
			return nil, err
		}
		graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](config.DefaultTTL)
		if err := config.ConfigureGraph(graph); err != nil {
			return nil, err
		}
		expiration := time.Now().Add(time.Hour)
		if !graph.PutVertexWithExpirationHLC(
			"baseline-searchable",
			&pb.Vertex{Key: "baseline-searchable", Value: &pb.Vertex_Nil{Nil: true}, Expiration: timestamppb.New(expiration)},
			expiration,
			cutoff,
		) {
			return nil, errors.New("baseline vertex was rejected")
		}
		if err := graph.CompleteSearchIndexRecovery(); err != nil {
			return nil, err
		}
		return &ReceiptBaselineCandidate{
			Graph: graph, Receipts: receipts, Retired: retired, Policy: policy,
			Origins:        append([]OriginState(nil), origins...),
			CutoffLocalSeq: 41, CutoffHLC: cutoff,
		}, nil
	}
	return receiptBaselineTestImage{
		capture: ReceiptWholeStateCapture{
			Receipts: snapshot, Retired: retired, Policy: policy, Origins: origins,
		},
		codec:  &receiptBaselineTestCodec{raw: []byte("canonical-test-combined-baseline"), build: build},
		id:     id,
		origin: origin,
		cutoff: cutoff,
	}
}

func setReceiptBaselineTestGraphFrames(t *testing.T, image *receiptBaselineTestImage) {
	t.Helper()
	candidate, err := image.codec.build()
	if err != nil {
		t.Fatal(err)
	}
	snapshot := candidate.Graph.SnapshotReplication()
	frames := &receiptSnapshotFrameCollector{}
	err = snapshotgraph.SendDetached(t.Context(), snapshotgraph.DetachedCut{
		CutoffPerOrigin: map[string]uint64{fmt.Sprintf("%x", image.origin[:]): 1},
		CutoffHLC:       image.cutoff,
		CutoffLocalSeq:  41,
		Barriers:        snapshot.Barriers,
		Tombstones:      snapshot.Tombstones,
		Graph:           snapshot.Graph,
	}, pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT, frames.Send)
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidateReceiptSnapshotGraphCapture(frames.frames, image.capture.Origins); err != nil {
		t.Fatal(err)
	}
	image.capture.Graph = frames.frames
}

func baselineRuntimeTestConfig(path string) ReceiptDatabaseConfig {
	now := time.Now().Add(-time.Minute).Truncate(time.Millisecond)
	return ReceiptDatabaseConfig{
		Path: path, BaselineCodec: &receiptBaselineTestCodec{},
		Receipt: mutationreceipt.Config{
			Epoch: mutationreceipt.Epoch{0x81}, Retention: time.Hour,
			MaxEntries: 32, MaxBytes: 1 << 20, ClockHighWater: now,
		},
		Log:        mutationlog.Options{Capacity: 8, SubscriberBuffer: 2},
		DefaultTTL: time.Hour,
		ConfigureGraph: func(graph *graphcache.GraphCache[string, *pb.Vertex]) error {
			graphcache.EnablePrefixIndex(graph)
			graph.EnableSearchIndex(
				func(key string, _ *pb.Vertex) search.Document { return search.Text(key) },
				strings.Compare,
			)
			return nil
		},
		NodeID: hlc.NodeID{0x82},
		Now:    now,
	}
}

func assertReceiptBaselinePublicationFault(t *testing.T, service *Executor) {
	t.Helper()
	generation, faulted := service.publicationStatus()
	if !faulted {
		t.Fatal("receipt baseline failure did not fault the publication generation")
	}
	select {
	case <-generation:
	default:
		t.Fatal("faulted publication generation remained open")
	}
	if _, err := service.Public().GetVertex(
		context.Background(),
		&pb.GetVertexRequest{Key: "baseline-searchable"},
	); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("external graph read after receipt baseline failure = %v", err)
	}
}

func TestInstallReceiptBaselineRebindsManagedGraphPolicyAtFinalCut(t *testing.T) {
	config := baselineRuntimeTestConfig(filepath.Join(t.TempDir(), "managed-policy.db"))
	image := newReceiptBaselineTestImage(t, config)
	config.BaselineCodec = image.codec
	runtime, err := OpenReceiptDatabase(t.Context(), config, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.Close() })
	primary := runtime.Executor().WithTombstoneTTL(time.Hour)
	owner, err := NewGraphPolicyOwner(runtime, primary, GraphPolicyConfig{GCInterval: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	initial := GraphPolicyConfig{GCInterval: time.Hour, GCEdgeBudget: 3, MaxVertices: 1, MaxVertexCausalEntries: 10, MaxEdgeCausalEntries: 10}
	if err := owner.Apply(GraphPolicySnapshot{Generation: 1, Config: initial}); err != nil {
		t.Fatal(err)
	}
	final := initial
	final.GCEdgeBudget, final.MaxVertexCausalEntries, final.MaxEdgeCausalEntries = 0, 1, 1
	changed := false
	runtime.receipt.installFault = func(point receiptBaselineInstallFaultPoint) error {
		if point == receiptBaselineAfterStageBeforeFinalCut && !changed {
			changed = true
			return owner.Apply(GraphPolicySnapshot{Generation: 2, Config: final})
		}
		return nil
	}
	if err := primary.InstallReceiptBaseline(t.Context(), image.capture); err != nil {
		t.Fatalf("policy change stranded detached baseline: %v", err)
	}
	if !changed || owner.Snapshot().Generation != 2 {
		t.Fatal("mid-install policy generation was not applied")
	}
	stats := runtime.graph.CausalMetadataStats()
	if stats.MaxVertexEntries != 1 || stats.MaxEdgeEntries != 1 {
		t.Fatalf("installed candidate reverted managed policy: %+v", stats)
	}
	if _, ok := runtime.graph.GetVertex("baseline-searchable"); !ok {
		t.Fatal("managed capacity evicted restored graph")
	}
	if hits := runtime.graph.SearchVertices("baseline", 10, ""); len(hits) == 0 {
		t.Fatal("operational overlay changed the search index")
	}
	candidate := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](config.DefaultTTL)
	if err := runtime.configureGraphCandidate(candidate); err != nil {
		t.Fatal(err)
	}
	if candidate.CausalMetadataStats().MaxVertexEntries != 1 {
		t.Fatal("future configurator retained old bootstrap causal limits")
	}
	if err := runtime.Close(); err != nil {
		t.Fatal(err)
	}
	restarted, err := OpenReceiptDatabase(t.Context(), config, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = restarted.Close() })
	// Durable graph/index restoration remains before native policy adoption;
	// installing the verified managed generation afterwards must retain data.
	if _, ok := restarted.graph.GetVertex("baseline-searchable"); !ok {
		t.Fatal("ordinary restart lost baseline data")
	}
	restartedOwner, err := NewGraphPolicyOwner(restarted, restarted.Executor(), GraphPolicyConfig{GCInterval: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if err := restartedOwner.Apply(GraphPolicySnapshot{Generation: 2, Config: final}); err != nil {
		t.Fatal(err)
	}
	if restarted.graph.CausalMetadataStats().MaxVertexEntries != 1 || restartedOwner.Snapshot().Generation != 2 {
		t.Fatal("post-restore managed policy was not effective")
	}
}

func TestPrepareReceiptBaselineReusesDetachedActiveSnapshotAtSameClock(t *testing.T) {
	config := baselineRuntimeTestConfig("")
	image := newReceiptBaselineTestImage(t, config)
	config.BaselineCodec = image.codec
	runtime, executor := openTarpReceiptTestRuntime(t, t.TempDir(), config, true)
	incoming, err := image.codec.build()
	if err != nil {
		t.Fatal(err)
	}
	detached, err := incoming.Receipts.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	observed, prepared, err := executor.prepareReceiptBaselineAttempt(
		t.Context(), runtime.receipt, incoming, detached, image.capture.Graph, nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	got := prepared.capture.Receipts
	if observed.pristineClockRebase || len(got.Receipts) != 1 || len(detached.Receipts) != 1 ||
		&got.Receipts[0] != &detached.Receipts[0] || !reflect.DeepEqual(got, detached) {
		t.Fatalf("prepare replaced the canonical active receipt snapshot: %+v", got)
	}
}

func TestInstallReceiptBaselinePristineReceiverClockRebase(t *testing.T) {
	t.Run("prunes expired active and retired evidence at receiver clock", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "graph.db")
		source := baselineRuntimeTestConfig(path)
		source.Receipt.ClockHighWater = time.Now().Add(-3 * time.Hour).Truncate(time.Millisecond)
		source.Now = source.Receipt.ClockHighWater
		image := newReceiptBaselineTestImage(t, source)
		retired, retiredID := mustRetiredCatalogSnapshot(
			t, source.Receipt, image.capture.Receipts.ClockHighWaterMillis, 0x74,
		)
		setReceiptBaselineTestRetired(&image, retired)
		setReceiptBaselineTestGraphFrames(t, &image)
		config := source
		config.Receipt.ClockHighWater = time.Now().Truncate(time.Millisecond)
		config.Now = config.Receipt.ClockHighWater
		config.BaselineCodec = image.codec
		var prepared *ReceiptWholeStateCapture
		image.codec.onCapture = func(capture ReceiptWholeStateCapture) {
			if capture.Receipts.ClockHighWaterMillis == config.Now.UnixMilli() {
				prepared = &capture
			}
		}
		runtime, primary, _ := newActivatedReceiptServiceWithConfig(t, config)
		if err := primary.InstallReceiptBaseline(t.Context(), image.capture); err != nil {
			t.Fatal(err)
		}
		if prepared == nil || len(prepared.Receipts.Receipts) != 0 || len(prepared.Retired.Epochs) != 0 ||
			prepared.Receipts.ClockHighWaterMillis != config.Now.UnixMilli() ||
			prepared.Retired.ClockHighWaterMillis != config.Now.UnixMilli() {
			t.Fatalf("expired rows survived rebased sidecar: %+v", prepared)
		}
		if got := runtime.ReceiptStats(); got.HighWaterMillis != config.Now.UnixMilli() || got.Entries != 0 {
			t.Fatalf("expired active Store = %+v", got)
		}
		if status, _, err := lookupTestActiveReceipt(runtime, image.id, config.Now); err != nil ||
			status != mutationreceipt.NoLongerProvable {
			t.Fatalf("expired active proof = %v, %v", status, err)
		}
		status, err := primary.GetReceiptStatus(t.Context(), &pb.GetReceiptStatusRequest{OperationId: retiredID.Bytes()})
		if err != nil || status.GetStatus().GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_NO_LONGER_PROVABLE {
			t.Fatalf("expired retired proof = %+v, %v", status, err)
		}
		if _, ok := runtime.graph.GetVertex("baseline-searchable"); !ok {
			t.Fatal("receipt expiry removed source graph state")
		}
	})

	checkPhysicalEvidence := func(t *testing.T, wantEmpty bool, stageEvidence func(context.Context, ReceiptDatabaseConfig, uint64, *tarp.Snapshot, graphstore.Writer) error) {
		t.Helper()
		ctx := t.Context()
		config := baselineRuntimeTestConfig(filepath.Join(t.TempDir(), "graph.db"))
		config.NamespaceFormat = keyspace.Version
		config.ConfigureGraph = func(graph *graphcache.GraphCache[string, *pb.Vertex]) error {
			graphcache.EnableStorageKeyPrefixIndex(graph)
			return nil
		}
		db, err := graphstore.Open(ctx, config.Path, config.NodeID)
		if err != nil {
			t.Fatal(err)
		}
		graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](config.DefaultTTL)
		if err := durableRuntimeGraphPolicy(config)(graph); err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
		stage, err := RestoreNamespacedReceiptStorage(ctx, graph, db)
		if err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
		runtime, err := NewTarpReceiptServingRuntime(ctx, graph, db, stage, config, true)
		if err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = runtime.Close() })
		check := func(wantEmpty, wantPristine bool) {
			t.Helper()
			if err := db.WithReadView(func(view *graphstore.ReadView) error {
				if empty, err := view.Rows().EmptyGraph(ctx); err != nil || empty != wantEmpty {
					t.Fatalf("physical Graph empty = %t/%v, want %t", empty, err, wantEmpty)
				}
				pristine, err := runtime.Executor().pristineReceiptBaselineReceiver(ctx, runtime.receipt, receiptBaselineInstallObservation{}, view)
				if err != nil || pristine != wantPristine {
					t.Fatalf("physical baseline pristine = %t/%v, want %t", pristine, err, wantPristine)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		check(true, true)
		if err := db.UpdateRows(ctx, func(gen uint64, snap *tarp.Snapshot, writer graphstore.Writer) error {
			return stageEvidence(ctx, config, gen, snap, writer)
		}); err != nil {
			t.Fatal(err)
		}
		check(wantEmpty, false)
	}
	t.Run("refuses an expiry watermark on the namespaced cut", func(t *testing.T) {
		checkPhysicalEvidence(t, false, func(ctx context.Context, config ReceiptDatabaseConfig, gen uint64, snap *tarp.Snapshot, writer graphstore.Writer) error {
			return graphstore.StageVertexExpiryWatermark(ctx, snap, writer, gen, config.Now)
		})
	})
	t.Run("refuses retired D4 on the namespaced cut", func(t *testing.T) {
		rows, err := diskRows()
		if err != nil {
			t.Fatal(err)
		}
		checkPhysicalEvidence(t, true, func(ctx context.Context, config ReceiptDatabaseConfig, gen uint64, snap *tarp.Snapshot, writer graphstore.Writer) error {
			return rows.StageRetiredD4(ctx, snap, writer, gen, []graphstore.FloorExpiry[string]{{
				Key: graphstore.FloorKey[string]{Kind: graphstore.VertexTombstone, Key: "data:retired"},
				Floor: graphstore.Floor{
					HLC:        hlc.Timestamp{WallNs: config.Now.UnixNano(), NodeID: config.NodeID},
					Expiration: config.Now,
				},
			}})
		})
	})

	t.Run("rechecks causal evidence at final publication cut", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "graph.db")
		source := baselineRuntimeTestConfig(path)
		source.Receipt.ClockHighWater = time.Now().Add(-20 * time.Minute).Truncate(time.Millisecond)
		source.Now = source.Receipt.ClockHighWater
		image := newReceiptBaselineTestImage(t, source)
		config := source
		config.Receipt.ClockHighWater = source.Now.Add(20 * time.Minute)
		config.Now = config.Receipt.ClockHighWater
		config.BaselineCodec = image.codec
		runtime, err := OpenReceiptDatabase(t.Context(), config, true)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = runtime.Close() })
		hookCalls := 0
		runtime.receipt.installFault = func(point receiptBaselineInstallFaultPoint) error {
			if point == receiptBaselineAfterStageBeforeFinalCut && hookCalls == 0 {
				hookCalls++
				if !runtime.graph.ApplyVertexCausalBarrierHLC("expired-put", hlc.Timestamp{
					WallNs: config.Now.UnixNano(), NodeID: hlc.NodeID{0x93},
				}) {
					t.Fatal("failed to install causal evidence")
				}
			}
			return nil
		}
		if err := runtime.Executor().InstallReceiptBaseline(t.Context(), image.capture); !errors.Is(
			err, mutationreceipt.ErrRetiredCatalogClockRollback,
		) {
			t.Fatalf("new causal evidence accepted a receiver clock rollback: %v", err)
		}
		if hookCalls != 1 || runtime.graph.VertexCount() != 0 ||
			len(runtime.graph.SnapshotReplication().Barriers.Vertices) != 1 {
			t.Fatalf("final-cut causal barrier = %d hooks, %+v", hookCalls, runtime.graph.SnapshotReplication().Barriers)
		}
		if _, ok := runtime.log.LastSeq(); ok {
			t.Fatal("rejected baseline committed a marker")
		}
	})

}

func TestInstallReceiptBaselineRetiredStateInvariants(t *testing.T) {
	t.Run("unions selected retired evidence and preserves an old pin", func(t *testing.T) {
		config := baselineRuntimeTestConfig(filepath.Join(t.TempDir(), "graph.db"))
		image := newReceiptBaselineTestImage(t, config)
		highWater := image.capture.Receipts.ClockHighWaterMillis
		incoming, _ := mustRetiredCatalogSnapshot(t, config.Receipt, highWater, 0x41)
		local, _ := mustRetiredCatalogSnapshot(t, config.Receipt, highWater, 0x42)
		setReceiptBaselineTestRetired(&image, local)
		config.BaselineCodec = image.codec
		runtime, primary, _ := newActivatedReceiptServiceWithConfig(t, config)
		if err := primary.InstallReceiptBaseline(t.Context(), image.capture); err != nil {
			t.Fatal(err)
		}
		oldDigest, oldEndpoint := runtime.receipt.committedBaseline, runtime.receipt.generation
		old, err := runtime.GraphStore().Read()
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := old.Close(); err != nil {
				t.Error(err)
			}
		}()

		setReceiptBaselineTestRetired(&image, incoming)
		image.codec.raw = []byte("unioned-test-combined-baseline")
		if err := primary.InstallReceiptBaseline(t.Context(), image.capture); err != nil {
			t.Fatal(err)
		}
		if runtime.receipt.retired != nil || runtime.receipt.committedBaseline == oldDigest || runtime.receipt.generation == oldEndpoint {
			t.Fatal("install did not publish a new durable receipt identity")
		}
		oldTable, err := openTarpReceiptTable(t.Context(), old.Generation, old.Snapshot, config.Receipt, false)
		if err != nil {
			t.Fatal(err)
		}
		_, oldRetired, err := oldTable.capture(t.Context())
		if err != nil || !reflect.DeepEqual(oldRetired, local) ||
			oldTable.cut.baselineDigest != oldDigest || oldTable.cut.endpoint != oldEndpoint {
			t.Fatalf("old pin changed to %+v, %v", oldRetired, err)
		}
		got := mustReadDurableRetiredState(t, runtime)
		configured, _, err := retiredCatalogConfig(runtime.receipt.policy, highWater)
		if err != nil {
			t.Fatal(err)
		}
		wantCatalog, err := mutationreceipt.NewRetiredCatalogFromUnion(configured, incoming, local)
		if err != nil {
			t.Fatal(err)
		}
		want, err := wantCatalog.Snapshot(time.UnixMilli(highWater))
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) || len(got.Epochs) != 2 {
			t.Fatalf("retired union = %+v, want %+v", got, want)
		}
		db := runtime.GraphStore()
		var selectedGeneration, selectedRevision uint64
		if err := db.WithReadView(func(view *graphstore.ReadView) error {
			selectedGeneration, selectedRevision = view.Generation, view.Revision
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		selectedDigest, selectedEndpoint := runtime.receipt.committedBaseline, runtime.receipt.generation
		if err := primary.InstallReceiptBaseline(t.Context(), image.capture); !errors.Is(err, graphstore.ErrSnapshotReclaimPending) {
			t.Fatalf("retired union with its predecessor pinned = %v, want reclamation refusal", err)
		}
		if err := db.WithReadView(func(view *graphstore.ReadView) error {
			if view.Generation != selectedGeneration || view.Revision != selectedRevision {
				t.Fatalf("refused replacement selected Graph %d/%d, want %d/%d", view.Generation, view.Revision, selectedGeneration, selectedRevision)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if runtime.receipt.committedBaseline != selectedDigest || runtime.receipt.generation != selectedEndpoint ||
			!reflect.DeepEqual(mustReadDurableRetiredState(t, runtime), want) {
			t.Fatal("refused replacement changed the selected Receipt evidence")
		}
		if err := old.Close(); err != nil {
			t.Fatal(err)
		}
		if err := db.Reclaim(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := primary.InstallReceiptBaseline(t.Context(), image.capture); err != nil {
			t.Fatalf("idempotent retired union: %v", err)
		}
		if again := mustReadDurableRetiredState(t, runtime); !reflect.DeepEqual(again, want) {
			t.Fatalf("idempotent retired union = %+v, want %+v", again, want)
		}
	})

	t.Run("retries when the durable receipt clock advances during staging", func(t *testing.T) {
		config := baselineRuntimeTestConfig(filepath.Join(t.TempDir(), "graph.db"))
		image := newReceiptBaselineTestImage(t, config)
		highWater := image.capture.Receipts.ClockHighWaterMillis
		incoming, _ := mustRetiredCatalogSnapshot(t, config.Receipt, highWater, 0x43)
		setReceiptBaselineTestRetired(&image, incoming)
		config.BaselineCodec = image.codec
		runtime, primary, _ := newActivatedReceiptServiceWithConfig(t, config)
		attempts := 0
		advanced := time.UnixMilli(highWater).Add(time.Millisecond)
		runtime.receipt.installFault = func(point receiptBaselineInstallFaultPoint) error {
			if point != receiptBaselineAfterStageBeforeFinalCut {
				return nil
			}
			attempts++
			if attempts == 1 {
				_, _, err := runtime.receipt.store.ObserveMany(nil, advanced)
				return err
			}
			return nil
		}
		if err := primary.InstallReceiptBaseline(t.Context(), image.capture); err != nil {
			t.Fatal(err)
		}
		got := mustReadDurableRetiredState(t, runtime)
		if attempts != 2 || got.ClockHighWaterMillis != advanced.UnixMilli() || len(got.Epochs) != 1 ||
			!reflect.DeepEqual(got.Epochs[0].State.Receipts, incoming.Epochs[0].State.Receipts) {
			t.Fatalf("retried retired union after %d attempts = %+v", attempts, got)
		}
		if last, ok := runtime.log.LastSeq(); !ok || last != 1 {
			t.Fatalf("retry marker count = %d, %t, want 1, true", last, ok)
		}
	})

	t.Run("rejects invalid retired union before marker", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			maxEntries int
			incoming   func(
				t *testing.T,
				policy mutationreceipt.Config,
				highWater int64,
				local mutationreceipt.RetiredCatalogSnapshot,
			) mutationreceipt.RetiredCatalogSnapshot
			want error
		}{
			{
				name: "conflict",
				incoming: func(
					_ *testing.T,
					_ mutationreceipt.Config,
					_ int64,
					local mutationreceipt.RetiredCatalogSnapshot,
				) mutationreceipt.RetiredCatalogSnapshot {
					conflict := local
					conflict.Epochs = append([]mutationreceipt.RetiredEpochSnapshot(nil), local.Epochs...)
					conflict.Epochs[0].State.Receipts = append(
						[]mutationreceipt.Receipt(nil),
						local.Epochs[0].State.Receipts...,
					)
					conflict.Epochs[0].State.Receipts[0].Result = []byte("conflict")
					return conflict
				},
				want: mutationreceipt.ErrInvalidRetiredCatalogSnapshot,
			},
			{
				name:       "aggregate capacity",
				maxEntries: 1,
				incoming: func(
					t *testing.T,
					policy mutationreceipt.Config,
					highWater int64,
					_ mutationreceipt.RetiredCatalogSnapshot,
				) mutationreceipt.RetiredCatalogSnapshot {
					state, _ := mustRetiredCatalogSnapshot(t, policy, highWater, 0x52)
					return state
				},
				want: mutationreceipt.ErrRetiredCatalogCapacity,
			},
			{
				name: "active epoch",
				incoming: func(
					_ *testing.T,
					policy mutationreceipt.Config,
					_ int64,
					local mutationreceipt.RetiredCatalogSnapshot,
				) mutationreceipt.RetiredCatalogSnapshot {
					state := local
					state.Epochs = append([]mutationreceipt.RetiredEpochSnapshot(nil), local.Epochs...)
					state.Epochs[0].Policy.Epoch = policy.Epoch
					state.Epochs[0].State.Epoch = policy.Epoch
					return state
				},
				want: mutationreceipt.ErrActiveEpochReceipt,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "graph.db")
				config := baselineRuntimeTestConfig(path)
				if tc.maxEntries != 0 {
					config.Receipt.MaxEntries = tc.maxEntries
				}
				image := newReceiptBaselineTestImage(t, config)
				highWater := image.capture.Receipts.ClockHighWaterMillis
				local, _ := mustRetiredCatalogSnapshot(t, config.Receipt, highWater, 0x51)
				setReceiptBaselineTestRetired(&image, local)
				config.BaselineCodec = image.codec
				runtime, primary, _ := newActivatedReceiptServiceWithConfig(t, config)
				if err := primary.InstallReceiptBaseline(t.Context(), image.capture); err != nil {
					t.Fatal(err)
				}
				before := mustReadDurableRetiredState(t, runtime)
				beforeSeq, _ := runtime.log.LastSeq()
				beforeEndpoint := runtime.receipt.generation
				setReceiptBaselineTestRetired(&image, tc.incoming(t, config.Receipt, highWater, local))
				if err := primary.InstallReceiptBaseline(t.Context(), image.capture); !errors.Is(err, tc.want) {
					t.Fatalf("invalid retired union = %v, want %v", err, tc.want)
				}
				after := mustReadDurableRetiredState(t, runtime)
				if !reflect.DeepEqual(after, before) {
					t.Fatalf("rejected retired union changed local state: before=%+v after=%+v", before, after)
				}
				if afterSeq, _ := runtime.log.LastSeq(); afterSeq != beforeSeq || runtime.receipt.generation != beforeEndpoint {
					t.Fatal("rejected retired union changed the published baseline identity")
				}
			})
		}
	})

	t.Run("rejects active high-water rollback", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "graph.db")
		config := baselineRuntimeTestConfig(path)
		image := newReceiptBaselineTestImage(t, config)
		if len(image.capture.Receipts.Receipts) != 1 {
			t.Fatalf("receipt fixture rows = %d, want 1", len(image.capture.Receipts.Receipts))
		}
		deadline := image.capture.Receipts.Receipts[0].DeadlineMillis
		initialHighWater := deadline - int64(2*time.Minute/time.Millisecond)
		sourceHighWater := deadline - int64(time.Minute/time.Millisecond)
		effectiveHighWater := deadline + int64(time.Minute/time.Millisecond)
		config.Receipt.ClockHighWater = time.UnixMilli(initialHighWater)
		config.Now = time.UnixMilli(initialHighWater)

		baseBuild := image.codec.build
		buildAtHighWater := func(highWater int64, includeReceipt bool) func() (*ReceiptBaselineCandidate, error) {
			return func() (*ReceiptBaselineCandidate, error) {
				candidate, err := baseBuild()
				if err != nil {
					return nil, err
				}
				state, err := candidate.Receipts.Snapshot()
				if err != nil {
					return nil, err
				}
				state.ClockHighWaterMillis = highWater
				if !includeReceipt {
					state.Receipts = nil
				}
				policy := candidate.Policy
				policy.ClockHighWater = time.UnixMilli(highWater)
				candidate.Receipts, err = mutationreceipt.NewFromSnapshot(policy, state)
				if err != nil {
					return nil, err
				}
				retired, err := newEmptyRetiredCatalogSnapshot(policy, highWater)
				if err != nil {
					return nil, err
				}
				candidate.Retired = retired
				candidate.Policy = policy
				return candidate, err
			}
		}

		firstCapture := image.capture
		firstCapture.Receipts.ClockHighWaterMillis = effectiveHighWater
		firstCapture.Receipts.Receipts = nil
		firstCapture.Policy.ClockHighWater = time.UnixMilli(effectiveHighWater)
		firstRetired, err := newEmptyRetiredCatalogSnapshot(firstCapture.Policy, effectiveHighWater)
		if err != nil {
			t.Fatal(err)
		}
		firstCapture.Retired = firstRetired
		firstCodec := &receiptBaselineTestCodec{
			raw:   []byte("canonical-high-water-baseline-a"),
			build: buildAtHighWater(effectiveHighWater, false),
		}
		secondCapture := image.capture
		secondCapture.Receipts.ClockHighWaterMillis = sourceHighWater
		secondCapture.Policy.ClockHighWater = time.UnixMilli(sourceHighWater)
		secondRetired, err := newEmptyRetiredCatalogSnapshot(secondCapture.Policy, sourceHighWater)
		if err != nil {
			t.Fatal(err)
		}
		secondCapture.Retired = secondRetired
		secondCodec := &receiptBaselineTestCodec{
			raw:   []byte("canonical-high-water-baseline-b"),
			build: buildAtHighWater(sourceHighWater, true),
		}

		config.BaselineCodec = firstCodec
		runtime, err := OpenReceiptDatabase(t.Context(), config, true)
		if err != nil {
			t.Fatal(err)
		}
		primary := runtime.Executor()
		if err := primary.InstallReceiptBaseline(context.Background(), firstCapture); err != nil {
			t.Fatal(err)
		}
		if got := runtime.ReceiptStats(); got.HighWaterMillis != effectiveHighWater || got.Entries != 0 {
			t.Fatalf("first baseline Store = %+v", got)
		}

		runtime.receipt.baselineCodec = secondCodec
		if err := primary.InstallReceiptBaseline(context.Background(), secondCapture); !errors.Is(
			err,
			mutationreceipt.ErrRetiredCatalogClockRollback,
		) {
			t.Fatalf("high-water rollback = %v", err)
		}
		if got := runtime.ReceiptStats(); got.HighWaterMillis != effectiveHighWater || got.Entries != 0 {
			t.Fatalf("second baseline regressed live Store = %+v", got)
		}
		if err := runtime.Close(); err != nil {
			t.Fatal(err)
		}

		config.BaselineCodec = firstCodec
		config.Now = time.UnixMilli(initialHighWater)
		config.Receipt.ClockHighWater = time.UnixMilli(initialHighWater)
		restarted, err := OpenReceiptDatabase(t.Context(), config, false)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = restarted.Close() })
		if got := restarted.ReceiptStats(); got.HighWaterMillis != effectiveHighWater || got.Entries != 0 {
			t.Fatalf("restarted Store = %+v, want high-water %d and no resurrected rows", got, effectiveHighWater)
		}
		if status, _, err := lookupTestActiveReceipt(restarted,
			image.id,
			time.UnixMilli(initialHighWater),
		); err != nil || status != mutationreceipt.NoLongerProvable {
			t.Fatalf("expired receipt after restart = %v, %v", status, err)
		}
	})
}

func TestInstallReceiptBaselineCrashPointsRecoverOrRemainUncommitted(t *testing.T) {
	for _, point := range []receiptBaselineInstallFaultPoint{
		receiptBaselineAfterMarkerBeforePublish,
		receiptBaselineAfterPublish,
	} {
		t.Run(string(point), func(t *testing.T) {
			path := t.TempDir() + "/graph.db"
			config := baselineRuntimeTestConfig(path)
			image := newReceiptBaselineTestImage(t, config)
			highWater := image.capture.Receipts.ClockHighWaterMillis
			retiredState, _ := mustRetiredCatalogSnapshot(t, config.Receipt, highWater, 0x71)
			setReceiptBaselineTestRetired(&image, retiredState)
			config.BaselineCodec = image.codec
			runtime, err := OpenReceiptDatabase(t.Context(), config, true)
			if err != nil {
				t.Fatal(err)
			}
			primary := runtime.Executor()
			oldEndpoint := runtime.receipt.generation
			priorWitness := runtime.tarp.acknowledgedOrigins.Load()
			recovery := &runtime.tarp.recoveryOrigins
			runtime.receipt.installFault = func(got receiptBaselineInstallFaultPoint) error {
				if got == point {
					return fmt.Errorf("injected %s crash", point)
				}
				return nil
			}
			func() {
				defer func() {
					if recover() == nil {
						t.Errorf("%s did not panic", point)
					}
				}()
				_ = primary.InstallReceiptBaseline(context.Background(), image.capture)
			}()
			if point == receiptBaselineAfterMarkerBeforePublish {
				if owned, seq, err := recovery.point(t.Context(), priorWitness, image.origin); !owned || seq != 0 || err != nil {
					t.Fatalf("interrupted marker changed the prior recovery image: %t/%d/%v", owned, seq, err)
				}
				if !primary.receiptCommitFaulted {
					t.Fatal("interrupted marker publication did not fail-stop service")
				}
				if _, ok := runtime.graph.GetVertex("baseline-searchable"); ok {
					t.Fatal("pre-publication crash exposed baseline graph")
				}
				if runtime.receipt.generation != oldEndpoint || runtime.receipt.committedBaseline != ([32]byte{}) {
					t.Fatal("pre-publication crash exposed the new serving identity")
				}
				if runtime.tarp.uncertainOrigins.prior.view == nil || !primary.origins.Record(image.origin, 1, image.cutoff) {
					t.Fatal("interrupted Receipt selector retained no prior origin cut")
				}
				if cursor, err := primary.SubscribeResumeCursorContext(t.Context()); err != nil || len(cursor) != 0 {
					t.Fatalf("interrupted Receipt baseline resume cursor = %v, %v", cursor, err)
				}
				if seq, err := primary.CommittedOriginSequence(t.Context(), image.origin); err != nil || seq != 0 {
					t.Fatalf("interrupted Receipt baseline Origin sequence = %d, %v", seq, err)
				}
			} else {
				selected := runtime.tarp.acknowledgedOrigins.Load()
				if owned, seq, err := recovery.point(t.Context(), selected, image.origin); !owned || seq != 1 || err != nil {
					t.Fatalf("published marker recovery image = %t/%d/%v", owned, seq, err)
				}
				if owned, _, _ := recovery.point(t.Context(), priorWitness, image.origin); owned {
					t.Fatal("selected Receipt recovery owner still advertises the prior witness")
				}
				if _, ok := runtime.graph.GetVertex("baseline-searchable"); !ok {
					t.Fatal("post-publication crash lost installed graph")
				}
				if runtime.receipt.generation == oldEndpoint || runtime.receipt.committedBaseline == ([32]byte{}) {
					t.Fatal("post-publication fault lost the selected receipt identity")
				}
				if runtime.tarp.uncertainOrigins.prior.view != nil {
					t.Fatal("a published Receipt baseline retained its prior Origin pin")
				}
				primary.origins.mu.Lock()
				delete(primary.origins.m, image.origin)
				primary.origins.mu.Unlock()
				want := map[string]uint64{fmt.Sprintf("%x", image.origin[:]): 2}
				if cursor, err := primary.SubscribeResumeCursorContext(t.Context()); err != nil || !maps.Equal(cursor, want) {
					t.Fatalf("published Receipt baseline resume cursor = %v, %v, want %v", cursor, err, want)
				}
				if seq, err := primary.CommittedOriginSequence(t.Context(), image.origin); err != nil || seq != 1 {
					t.Fatalf("published Receipt baseline Origin sequence = %d, %v", seq, err)
				}
			}
			assertReceiptBaselinePublicationFault(t, primary)
			if err := runtime.Close(); err != nil {
				t.Fatal(err)
			}
			restarted, err := OpenReceiptDatabase(t.Context(), config, false)
			if err != nil {
				t.Fatal(err)
			}
			if _, ok := restarted.graph.GetVertex("baseline-searchable"); !ok {
				t.Fatal("restart did not recover committed baseline")
			}
			if got := mustReadDurableRetiredState(t, restarted); !reflect.DeepEqual(got, retiredState) {
				t.Fatalf("restart retired catalog = %+v, want %+v", got, retiredState)
			}
			if err := restarted.Close(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestInstallReceiptBaselineRetiredStateSurvivesProcessExit(t *testing.T) {
	const childPath = "LANTERN_TEST_RETIRED_RECEIPT_CRASH_PATH"
	const childPoint = "LANTERN_TEST_RETIRED_RECEIPT_CRASH_POINT"
	const childClock = "LANTERN_TEST_RETIRED_RECEIPT_CRASH_CLOCK"
	const exitAtCut = 83

	fixture := func(t *testing.T, path string, clock time.Time, seed byte) (ReceiptDatabaseConfig, receiptBaselineTestImage) {
		t.Helper()
		config := baselineRuntimeTestConfig(path)
		config.Now, config.Receipt.ClockHighWater = clock, clock
		image := newReceiptBaselineTestImage(t, config)
		retired, _ := mustRetiredCatalogSnapshot(t, config.Receipt, clock.UnixMilli(), seed)
		setReceiptBaselineTestRetired(&image, retired)
		image.codec.raw = []byte{seed}
		config.BaselineCodec = image.codec
		return config, image
	}
	if path := os.Getenv(childPath); path != "" {
		ms, err := strconv.ParseInt(os.Getenv(childClock), 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		config, image := fixture(t, path, time.UnixMilli(ms), 0x32)
		runtime, err := OpenReceiptDatabase(t.Context(), config, false)
		if err != nil {
			t.Fatal(err)
		}
		runtime.receipt.installFault = func(point receiptBaselineInstallFaultPoint) error {
			if string(point) == os.Getenv(childPoint) {
				os.Exit(exitAtCut) // Lose process state without running Close or cleanup.
			}
			return nil
		}
		t.Fatalf("install bypassed the requested process exit: %v", runtime.Executor().InstallReceiptBaseline(t.Context(), image.capture))
	}
	for _, point := range []receiptBaselineInstallFaultPoint{
		receiptBaselineAfterStageBeforeFinalCut,
		receiptBaselineAfterMarkerBeforePublish,
	} {
		t.Run(string(point), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "graph.db")
			clock := time.Now().Add(-time.Minute).Truncate(time.Millisecond)
			config, image := fixture(t, path, clock, 0x31)
			runtime, primary, _ := newActivatedReceiptServiceWithConfig(t, config)
			if err := primary.InstallReceiptBaseline(t.Context(), image.capture); err != nil {
				t.Fatal(err)
			}
			oldEndpoint := runtime.receipt.generation
			if err := runtime.Close(); err != nil {
				t.Fatal(err)
			}
			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestInstallReceiptBaselineRetiredStateSurvivesProcessExit$")
			cmd.Env = append(os.Environ(), childPath+"="+path, childPoint+"="+string(point), childClock+"="+strconv.FormatInt(clock.UnixMilli(), 10))
			out, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != exitAtCut {
				t.Fatalf("unexpected child result: %v, %s", err, out)
			}

			spool := path + retiredBaselineSpoolSuffix
			if _, err := os.Lstat(spool); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("interrupted baseline left a named spool: %v", err)
			}
			// Accepted state must also reopen with a marked workspace left
			// by an older attempt or an exit before the new file was unlinked.
			if err := prepareRetiredBaselineSpoolDirectory(spool); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(spool, "abandoned-attempt"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			reopened, err := OpenReceiptDatabase(t.Context(), config, false)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = reopened.Close() })
			if _, err := os.Stat(spool); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("restart did not reclaim the interrupted spool: %v", err)
			}
			want := image.capture.Retired
			wantDigest, wantSeq := sha256.Sum256([]byte{0x31}), uint64(1)
			committed := point == receiptBaselineAfterMarkerBeforePublish
			if committed {
				_, incoming := fixture(t, path, clock, 0x32)
				want.Epochs = append(want.Epochs, incoming.capture.Retired.Epochs...)
				wantDigest, wantSeq = sha256.Sum256([]byte{0x32}), 2
			}
			if got := mustReadDurableRetiredState(t, reopened); !reflect.DeepEqual(got, want) {
				t.Fatalf("recovered retired evidence = %+v, want %+v", got, want)
			}
			if got, ok := reopened.log.LastSeq(); !ok || got != wantSeq || reopened.receipt.committedBaseline != wantDigest ||
				(reopened.receipt.generation != oldEndpoint) != committed {
				t.Fatalf("recovered a different durable install identity: seq %d, endpoint %x, digest %x",
					got, reopened.receipt.generation, reopened.receipt.committedBaseline)
			}
		})
	}
}

func TestInstallReceiptBaselinePublishesCertifiedLocalOrigin(t *testing.T) {
	config := baselineRuntimeTestConfig(filepath.Join(t.TempDir(), "graph.db"))
	image := newReceiptBaselineTestImage(t, config)
	local := OriginState{
		Origin:  config.NodeID,
		LastSeq: 5,
		LastHLC: hlc.Timestamp{WallNs: image.cutoff.WallNs - 1, NodeID: config.NodeID},
	}
	image.capture.Origins = append([]OriginState{local}, image.capture.Origins...)
	build := image.codec.build
	image.codec.build = func() (*ReceiptBaselineCandidate, error) {
		candidate, err := build()
		if candidate != nil {
			candidate.Origins = image.capture.Origins
		}
		return candidate, err
	}
	config.BaselineCodec = image.codec
	rt, primary, _ := newActivatedReceiptServiceWithConfig(t, config)
	db := rt.GraphStore()
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	oldKey := tarpServiceKey(old.Generation, tarpRelayManifest)
	original, err := old.Snapshot.Get(oldKey)
	if err != nil {
		t.Fatal(err)
	}
	rt.receipt.installFault = func(point receiptBaselineInstallFaultPoint) error {
		switch point {
		case receiptBaselineAfterMarkerBeforePublish:
			// The marker's prior Origin pin must still protect interruption.
			if views := db.StorageObservation().GraphRetiredReadViews; views != 2 {
				t.Errorf("retired views after marker = %d, want prior Origin and caller views", views)
			}
		case receiptBaselineAfterPublish:
			if views := db.StorageObservation().GraphRetiredReadViews; views != 1 {
				t.Errorf("retired views after publication = %d, want caller view only", views)
			}
		}
		return nil
	}
	phantom := hlc.NodeID{0x86}
	primary.origins.mu.Lock()
	primary.origins.m[config.NodeID] = originRow{seq: ^uint64(0), hlc: local.LastHLC}
	primary.origins.m[phantom] = originRow{seq: 1, hlc: hlc.Timestamp{WallNs: 1, NodeID: phantom}}
	primary.origins.mu.Unlock()
	if err := primary.InstallReceiptBaseline(t.Context(), image.capture); err != nil {
		t.Fatal(err)
	}
	if got, err := old.Snapshot.Get(oldKey); err != nil || !bytes.Equal(got, original) {
		t.Fatalf("baseline selection changed the caller's pinned relay = %x, %v", got, err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	if err := db.Reclaim(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		_, err := view.Snapshot.Get(oldKey)
		return err
	}); !errors.Is(err, tarp.ErrNotFound) {
		t.Fatalf("retired relay still present in the selected store: %v", err)
	}
	if got := primary.LocalSeq(config.NodeID); got != 5 {
		t.Fatalf("selected Receipt local sequence = %d, want 5", got)
	}
	if got := primary.origins.LocalSeq(phantom); got != 0 {
		t.Fatalf("selected Receipt projection kept an uncertified row at %d", got)
	}
	primary.origins.mu.Lock()
	primary.origins.m[config.NodeID] = originRow{seq: ^uint64(0), hlc: local.LastHLC}
	primary.origins.mu.Unlock()
	if _, err := primary.PutVertices(t.Context(), &pb.PutVerticesRequest{
		Vertices:       []*pb.Vertex{{Key: "after-baseline", Value: &pb.Vertex_Nil{Nil: true}}},
		IfAbsent:       true,
		ReceiptContext: publicReceiptContext(t, rt, 0x45, 1),
	}); err != nil {
		t.Fatal(err)
	}
	if got, err := primary.CommittedOriginSequence(t.Context(), config.NodeID); err != nil || got != 6 {
		t.Fatalf("Receipt publication local sequence = %d, %v, want 6", got, err)
	}
}

func TestInstallReceiptBaselineRejectsPolicyAndOriginRegressionBeforeMarker(t *testing.T) {
	path := filepath.Join(t.TempDir(), "graph.db")
	config := baselineRuntimeTestConfig(path)
	image := newReceiptBaselineTestImage(t, config)
	config.BaselineCodec = image.codec
	runtime, err := OpenReceiptDatabase(t.Context(), config, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.Close() })
	primary := runtime.Executor()
	generation := runtime.receipt.generation

	wrongPolicy := image.capture
	wrongPolicy.Receipts.PolicyFingerprint[0] ^= 1
	if err := primary.InstallReceiptBaseline(context.Background(), wrongPolicy); err == nil {
		t.Fatal("policy-mismatched baseline installed")
	}
	if _, ok := runtime.log.LastSeq(); ok {
		t.Fatal("policy rejection committed a marker")
	}

	for _, seq := range []uint64{1, 2} {
		m := observationMutation(image.origin, seq)
		m.Hlc.WallNs = config.Now.UnixNano() + int64(seq)
		if err := primary.ApplyMutation(t.Context(), m); err != nil {
			t.Fatalf("seed durable Origin at %d: %v", seq, err)
		}
	}
	before, _ := runtime.log.LastSeq()
	if err := primary.InstallReceiptBaseline(context.Background(), image.capture); !errors.Is(err, errOriginStateRegresses) {
		t.Fatalf("origin-regressing baseline = %v", err)
	}
	if after, _ := runtime.log.LastSeq(); after != before {
		t.Fatal("origin rejection committed a marker")
	}
	if runtime.receipt.generation != generation {
		t.Fatal("rejected baseline rotated generation")
	}
	if _, ok := runtime.graph.GetVertex("baseline-searchable"); ok {
		t.Fatal("rejected baseline published graph")
	}
}

func TestInstallReceiptBaselineRejectsRetainedReceiptRegressionBeforeMarker(t *testing.T) {
	path := filepath.Join(t.TempDir(), "graph.db")
	config := baselineRuntimeTestConfig(path)
	image := newReceiptBaselineTestImage(t, config)
	config.BaselineCodec = image.codec
	runtime, primary, _ := newActivatedReceiptServiceWithConfig(t, config)
	generation := runtime.receipt.generation
	receiptContext := publicReceiptContext(t, runtime, 0x44, 1)
	if _, err := primary.PutVertices(t.Context(), &pb.PutVerticesRequest{
		Vertices: []*pb.Vertex{{Key: "receiver-only", Value: &pb.Vertex_Nil{Nil: true}}},
		IfAbsent: true, ReceiptContext: receiptContext,
	}); err != nil {
		t.Fatal(err)
	}
	beforeSeq, _ := runtime.log.LastSeq()
	// The candidate retains the receiver's causal frontier. Only its omission
	// of the corresponding live receipt should prevent selection.
	image.capture.Origins = append(runtime.origins.States(), image.capture.Origins...)
	highWater := runtime.ReceiptStats().HighWaterMillis
	image.capture.Receipts.ClockHighWaterMillis = highWater
	image.capture.Policy.ClockHighWater = time.UnixMilli(highWater)
	retired, err := newEmptyRetiredCatalogSnapshot(image.capture.Policy, highWater)
	if err != nil {
		t.Fatal(err)
	}
	image.capture.Retired = retired
	build := image.codec.build
	image.codec.build = func() (*ReceiptBaselineCandidate, error) {
		candidate, err := build()
		if err != nil {
			return nil, err
		}
		state, err := candidate.Receipts.Snapshot()
		if err != nil {
			return nil, err
		}
		state.ClockHighWaterMillis = highWater
		policy := candidate.Policy
		policy.ClockHighWater = time.UnixMilli(highWater)
		candidate.Receipts, err = mutationreceipt.NewFromSnapshot(policy, state)
		if err != nil {
			return nil, err
		}
		candidate.Retired, err = newEmptyRetiredCatalogSnapshot(policy, highWater)
		candidate.Origins = image.capture.Origins
		candidate.Policy = policy
		return candidate, err
	}

	if err := primary.InstallReceiptBaseline(context.Background(), image.capture); !errors.Is(err, mutationreceipt.ErrSnapshotDoesNotDominate) {
		t.Fatalf("receipt-regressing baseline error = %v", err)
	}
	if afterSeq, ok := runtime.log.LastSeq(); !ok || afterSeq != beforeSeq {
		t.Fatal("receipt-regressing baseline committed a marker")
	}
	if runtime.receipt.generation != generation {
		t.Fatal("receipt-regressing baseline rotated generation")
	}
	if _, ok := runtime.graph.GetVertex("baseline-searchable"); ok {
		t.Fatal("receipt-regressing baseline published graph")
	}
	status, err := primary.GetReceiptStatus(t.Context(), &pb.GetReceiptStatusRequest{OperationId: receiptContext.GetOperationIds()[0]})
	if err != nil || status.GetStatus().GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED ||
		status.GetStatus().GetReceipt().GetOriginalResult().GetPutVertexOutcome() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
		t.Fatalf("rejected baseline lost receiver receipt: %v, %v", status, err)
	}
}

func TestReceiptBaselineDominanceReleasesRowsDuringDrain(t *testing.T) {
	epoch := mutationreceipt.Epoch{1}
	issued := time.UnixMilli(1)
	receipt := func(n byte) mutationreceipt.Receipt {
		return mutationreceipt.Receipt{
			Intent: mutationreceipt.Intent{
				ID:       receiptOperationID(t, epoch, issued, n),
				Resource: mutationreceipt.ResourceIdentity{Key: strings.Repeat("key", int(n))},
			},
			Result:         []byte{n},
			DeadlineMillis: 100,
		}
	}
	first, last := receipt(2), receipt(4)
	terminal := errors.New("receipt replay checksum mismatch")
	var dominance *receiptBaselineDominance
	dominance, stop := newReceiptBaselineDominance(10, func(yield func(mutationreceipt.Receipt, error) bool) {
		for _, row := range []mutationreceipt.Receipt{receipt(1), first, receipt(3), last, receipt(5), receipt(6)} {
			if !yield(row, nil) {
				return
			}
			if dominance.row.Resource.Key != "" || dominance.row.Result != nil {
				t.Error("consumed receipt still owns payload backing at producer advance")
			}
		}
		yield(mutationreceipt.Receipt{}, terminal)
	})
	defer stop()
	for _, row := range []mutationreceipt.Receipt{first, last} {
		if err := dominance.retain(row); err != nil || dominance.missing {
			t.Fatalf("retain selected receipt: missing=%t, err=%v", dominance.missing, err)
		}
	}
	if err := dominance.finish(); !errors.Is(err, terminal) {
		t.Fatalf("drain must report terminal replay error, got %v", err)
	}
}

func TestInstallReceiptBaselineRejectsChangedActiveWitnessBeforeSelection(t *testing.T) {
	config := baselineRuntimeTestConfig(filepath.Join(t.TempDir(), "graph.db"))
	image := newReceiptBaselineTestImage(t, config)
	config.BaselineCodec = image.codec
	runtime, primary, _ := newActivatedReceiptServiceWithConfig(t, config)
	endpoint := runtime.receipt.generation
	encodes := 0
	image.codec.onCapture = func(capture ReceiptWholeStateCapture) {
		encodes++
		if encodes == 2 {
			// Keep the row identity and charged bytes. The staged outcome
			// must still match the one checked before preparing the digest.
			capture.Receipts.Receipts[0].Result[0] ^= 1
		}
	}
	if err := primary.InstallReceiptBaseline(t.Context(), image.capture); !errors.Is(err, errReceiptBaselineMarker) {
		t.Fatalf("changed staged active proof = %v", err)
	}
	if encodes != 2 || runtime.receipt.generation != endpoint || runtime.receipt.committedBaseline != ([32]byte{}) {
		t.Fatal("changed active evidence selected a different endpoint or marker")
	}
	if _, committed := runtime.log.LastSeq(); committed || runtime.ReceiptStats().Entries != 0 || runtime.graph.VertexCount() != 0 {
		t.Fatal("changed active evidence published a partial baseline")
	}
}

func TestInstallReceiptBaselineCancellationBeforeMarkerRollsBackStages(t *testing.T) {
	path := filepath.Join(t.TempDir(), "graph.db")
	config := baselineRuntimeTestConfig(path)
	image := newReceiptBaselineTestImage(t, config)
	config.BaselineCodec = image.codec
	runtime, err := OpenReceiptDatabase(t.Context(), config, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.Close() })
	primary := runtime.Executor()
	generation := runtime.receipt.generation

	primary.receiptOriginCutMu.Lock()
	ctx, cancel := context.WithCancel(context.Background())
	installDone := make(chan error, 1)
	go func() {
		installDone <- primary.InstallReceiptBaseline(ctx, image.capture)
	}()

	deadline := time.Now().Add(time.Second)
	for {
		if !primary.replicationCutMu.TryRLock() {
			break
		}
		primary.replicationCutMu.RUnlock()
		if !time.Now().Before(deadline) {
			primary.receiptOriginCutMu.Unlock()
			cancel()
			t.Fatal("baseline install did not reach the exclusive publication cut")
		}
		time.Sleep(time.Millisecond)
	}
	select {
	case err := <-installDone:
		primary.receiptOriginCutMu.Unlock()
		cancel()
		t.Fatalf("baseline install returned before the blocked origin cut was released: %v", err)
	case <-time.After(25 * time.Millisecond):
	}

	cancel()
	primary.receiptOriginCutMu.Unlock()
	select {
	case err := <-installDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled baseline install = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("canceled baseline install remained blocked")
	}
	if _, ok := runtime.log.LastSeq(); ok {
		t.Fatal("canceled baseline install committed a marker")
	}
	if runtime.receipt.generation != generation {
		t.Fatal("canceled baseline install rotated generation")
	}
	if got := runtime.GraphStore().StorageObservation().GraphReadViews; got != 0 {
		t.Fatalf("canceled baseline install retained %d read views", got)
	}
	if _, ok := runtime.graph.GetVertex("baseline-searchable"); ok {
		t.Fatal("canceled baseline install published graph")
	}
	if got := runtime.ReceiptStats(); got.Entries != 0 {
		t.Fatalf("canceled baseline install changed Store = %+v", got)
	}
	if states := runtime.origins.States(); len(states) != 0 {
		t.Fatalf("canceled baseline install changed origins = %+v", states)
	}
	faultGeneration, faulted := primary.publicationStatus()
	if faulted {
		t.Fatal("definitely canceled baseline install faulted publication")
	}
	select {
	case <-faultGeneration:
		t.Fatal("definitely canceled baseline install closed publication generation")
	default:
	}
}

func TestInstallReceiptBaselineCancellationAfterRetiredStagingKeepsSelectedCut(t *testing.T) {
	config := baselineRuntimeTestConfig(filepath.Join(t.TempDir(), "graph.db"))
	image := newReceiptBaselineTestImage(t, config)
	highWater := image.capture.Receipts.ClockHighWaterMillis
	local, _ := mustRetiredCatalogSnapshot(t, config.Receipt, highWater, 0x2a)
	incoming, _ := mustRetiredCatalogSnapshot(t, config.Receipt, highWater, 0x2b)
	setReceiptBaselineTestRetired(&image, local)
	config.BaselineCodec = image.codec
	runtime, primary, _ := newActivatedReceiptServiceWithConfig(t, config)
	if err := primary.InstallReceiptBaseline(t.Context(), image.capture); err != nil {
		t.Fatal(err)
	}
	oldDigest, oldEndpoint := runtime.receipt.committedBaseline, runtime.receipt.generation
	setReceiptBaselineTestRetired(&image, incoming)
	image.codec.raw = []byte("canceled-test-combined-baseline")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	reachedStage := false
	runtime.receipt.installFault = func(point receiptBaselineInstallFaultPoint) error {
		if point == receiptBaselineAfterStageBeforeFinalCut {
			reachedStage = true
			cancel()
		}
		return nil
	}
	if err := primary.InstallReceiptBaseline(ctx, image.capture); !reachedStage || !errors.Is(err, context.Canceled) {
		t.Fatalf("install after staging = %t, %v, want canceled", reachedStage, err)
	}
	if runtime.receipt.generation != oldEndpoint || runtime.receipt.committedBaseline != oldDigest {
		t.Fatal("canceled staging changed the published receipt identity")
	}
	if got := mustReadDurableRetiredState(t, runtime); !reflect.DeepEqual(got, local) {
		t.Fatalf("canceled staging selected %+v, want %+v", got, local)
	}
	if err := runtime.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenReceiptDatabase(t.Context(), config, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	if reopened.receipt.generation != oldEndpoint || reopened.receipt.committedBaseline != oldDigest {
		t.Fatal("restart selected the canceled identity")
	}
	if got := mustReadDurableRetiredState(t, reopened); !reflect.DeepEqual(got, local) {
		t.Fatalf("restart selected %+v, want %+v", got, local)
	}
}

func TestInstallReceiptBaselineConcurrentGenerationChain(t *testing.T) {
	path := filepath.Join(t.TempDir(), "graph.db")
	config := baselineRuntimeTestConfig(path)
	image := newReceiptBaselineTestImage(t, config)
	config.BaselineCodec = image.codec
	runtime, err := OpenReceiptDatabase(t.Context(), config, true)
	if err != nil {
		t.Fatal(err)
	}
	primary := runtime.Executor()
	genesis := runtime.receipt.generation

	start := make(chan struct{})
	errs := make(chan error, 2)
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			errs <- primary.InstallReceiptBaseline(context.Background(), image.capture)
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent baseline install: %v", err)
		}
	}
	active := runtime.receipt.generation
	if err := runtime.Close(); err != nil {
		t.Fatal(err)
	}

	restarted, err := OpenReceiptDatabase(t.Context(), config, false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = restarted.Close() }()
	tip, ok := restarted.log.LastSeq()
	if active == genesis || restarted.receipt.generation != active || !ok || tip != 2 {
		t.Fatalf("concurrent installs: generation %x, tip %d", restarted.receipt.generation, tip)
	}
}

type blockingReceiptBaselineCodec struct {
	delegate ReceiptBaselineArchiveCodec
	entered  chan struct{}
	release  chan struct{}
	once     sync.Once
}

func (c *blockingReceiptBaselineCodec) StageReceiptBaselineCapture(
	ctx context.Context,
	capture ReceiptWholeStateCapture,
	ownership ReceiptBaselineGraphOwnership,
	config mutationreceipt.Config,
	defaultTTL time.Duration,
	configureGraph func(*graphcache.GraphCache[string, *pb.Vertex]) error,
) (*ReceiptBaselineCandidate, []*pb.SnapshotResponse, error) {
	c.once.Do(func() { close(c.entered) })
	select {
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	case <-c.release:
	}
	return c.delegate.StageReceiptBaselineCapture(ctx, capture, ownership, config, defaultTTL, configureGraph)
}

func (c *blockingReceiptBaselineCodec) DigestCombinedReceiptBaseline(ctx context.Context, capture ReceiptWholeStateCapture) ([32]byte, uint64, error) {
	return c.delegate.DigestCombinedReceiptBaseline(ctx, capture)
}

func TestInstallReceiptBaselineExcludesPublicReceiptOperations(t *testing.T) {
	path := t.TempDir() + "/graph.db"
	config := baselineRuntimeTestConfig(path)
	config.Receipt.ClockHighWater = time.Now().Add(time.Hour).Truncate(time.Millisecond)
	config.Now = config.Receipt.ClockHighWater
	image := newReceiptBaselineTestImage(t, config)
	blocking := &blockingReceiptBaselineCodec{
		delegate: image.codec,
		entered:  make(chan struct{}),
		release:  make(chan struct{}),
	}
	config.BaselineCodec = blocking
	runtime, err := OpenReceiptDatabase(t.Context(), config, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.Close() })
	primary := runtime.Executor().WithTombstoneTTL(time.Hour)
	replication := runtime.Replication()
	if err := runtime.CertifyInstallation(primary, replication); err != nil {
		t.Fatal(err)
	}
	if err := runtime.CertifyReceiptBackup(primary, replication); err != nil {
		t.Fatal(err)
	}
	if err := runtime.ActivatePublicReceipts(primary, replication); err != nil {
		t.Fatal(err)
	}
	before, err := primary.GetReceiptCapability(context.Background(), &pb.GetReceiptCapabilityRequest{})
	if err != nil || !before.GetEnabled() {
		t.Fatalf("capability before install = %+v, %v", before, err)
	}

	installDone := make(chan error, 1)
	go func() {
		installDone <- primary.InstallReceiptBaseline(context.Background(), image.capture)
	}()
	waitReceiptTest(t, "exclusive baseline install", blocking.entered)

	during, err := primary.GetReceiptCapability(context.Background(), &pb.GetReceiptCapabilityRequest{})
	if err != nil || during.GetEnabled() || during.GetPolicy() != nil || during.GetEndpoint() != nil {
		t.Fatalf("capability during install = %+v, %v", during, err)
	}
	if _, err := primary.GetReceiptStatus(context.Background(), &pb.GetReceiptStatusRequest{
		OperationId: image.id.Bytes(),
	}); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("status during install = %v, want FailedPrecondition", err)
	}
	if _, err := primary.DeleteEdge(context.Background(), &pb.DeleteEdgeRequest{
		Tail: "blocked", Head: "during-install",
		ReceiptContext: &pb.MutationReceiptContext{
			OperationIds:  [][]byte{image.id.Bytes()},
			LogicalCallId: []byte{0x93, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15},
			Endpoint:      before.GetEndpoint(),
		},
	}); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("receipt mutation during install = %v, want FailedPrecondition", err)
	}

	close(blocking.release)
	if err := waitReceiptTest(t, "baseline install completion", installDone); err != nil {
		t.Fatal(err)
	}
	after, err := primary.GetReceiptCapability(context.Background(), &pb.GetReceiptCapabilityRequest{})
	if err != nil || !after.GetEnabled() ||
		bytes.Equal(after.GetEndpoint().GetGeneration(), before.GetEndpoint().GetGeneration()) {
		t.Fatalf("capability after install = %+v, %v", after, err)
	}
}
