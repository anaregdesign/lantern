package dataruntime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	"github.com/anaregdesign/lantern/core/search"
	"github.com/anaregdesign/lantern/core/storage/scratch"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/graphstorage"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/replication"
	"github.com/anaregdesign/tarp"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestNativeSnapshotSelectsTarpSearchSource(t *testing.T) {
	for _, tc := range []struct {
		name    string
		receipt bool
		search  bool
	}{
		{name: "GraphOnly with unavailable sidecar", search: true},
		{name: "Receipt with unavailable sidecar", receipt: true, search: true},
		{name: "GraphOnly without Search"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, path := t.Context(), t.TempDir()
			var open func() *ServingRuntime
			var install func(*ServingRuntime) error
			const key = "incoming"
			if tc.receipt {
				config := baselineRuntimeTestConfig(path)
				config.NamespaceFormat = keyspace.Version
				config.ConfigureGraph = func(g *graphcache.GraphCache[string, *pb.Vertex]) error {
					g.RetainDanglingEdgeHistory()
					graphcache.EnableStorageKeyPrefixIndex(g)
					return nil
				}
				image := newReceiptBaselineTestImage(t, config)
				build := image.codec.build
				image.codec.build = func() (*ReceiptBaselineCandidate, error) {
					candidate, err := build()
					if err != nil {
						return nil, err
					}
					graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](config.DefaultTTL)
					if err := config.ConfigureGraph(graph); err != nil {
						return nil, err
					}
					expiration := time.Now().Add(time.Hour)
					stored := keyspace.DataPrefix + key
					if !graph.PutVertexWithExpirationHLC(stored, &pb.Vertex{
						Key: stored, Value: &pb.Vertex_String_{String_: "selected"}, Expiration: timestamppb.New(expiration),
					}, expiration, image.cutoff) {
						t.Fatal("rejected test baseline Vertex")
					}
					candidate.Graph = graph
					return candidate, nil
				}
				config.BaselineCodec = image.codec
				fresh := true
				open = func() *ServingRuntime {
					runtime, _ := openTarpReceiptTestRuntime(t, path, config, fresh)
					fresh = false
					return runtime
				}
				install = func(runtime *ServingRuntime) error {
					return runtime.Executor().InstallReceiptBaseline(ctx, image.capture)
				}
			} else {
				donor := openDurableD3SnapshotTestRuntime(t, t.TempDir(), 1)
				if _, err := donor.Executor().Public().PutVertex(ctx, &pb.PutVertexRequest{
					Vertex: &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: "selected"}},
				}); err != nil {
					t.Fatal(err)
				}
				sink := new(snapshotFrameSink)
				if err := donor.Replication().Snapshot(ctx, &pb.SnapshotRequest{
					RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1, NamespaceFormat: keyspace.Version,
				}, sink); err != nil {
					t.Fatal(err)
				}
				scratch, err := filepath.EvalSymlinks(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(scratch, 0700); err != nil {
					t.Fatal(err)
				}
				open = func() *ServingRuntime { return openDurableD3SnapshotTestRuntime(t, path, 2) }
				install = func(runtime *ServingRuntime) error {
					executor := runtime.Executor()
					probe := &initialSnapshotTargetProbe{Executor: executor}
					installer := replication.NewStoredGraphOnlySnapshotInstaller(executor, runtime.graph, probe,
						replication.GraphSnapshotSpoolConfig{Directory: scratch, MaxDiskBytes: 8 << 20, MaxFrameBytes: 1 << 20})
					if _, err := installer.Install(ctx, &initialSnapshotTestStream{frames: sink.frames}); err != nil {
						return err
					}
					if !probe.installed {
						return errors.New("Snapshot did not use the native installer")
					}
					return nil
				}
			}

			sidecar := filepath.Join(t.TempDir(), "unavailable-sidecar")
			if err := os.WriteFile(sidecar, nil, 0600); err != nil {
				t.Fatal(err)
			}
			startSearch := func(runtime *ServingRuntime) {
				t.Helper()
				project := func(_ string, vertex *pb.Vertex) search.Document { return search.Text(vertex.GetString_()) }
				if err := runtime.StartDiskSearch(ctx, sidecar, false, search.SearchAnalysisLimits{}, project); err != nil {
					t.Fatal(err)
				}
				runtime.tarp.searchRefresh.stop()
				if graph, index := runtime.TarpStorageObservations(); !graph.Open || index.Open {
					t.Fatalf("Graph and derived Search opening = %t/%t", graph.Open, index.Open)
				}
			}
			checkCut := func(runtime *ServingRuntime, view *graphstore.ReadView) tarpSearchCut {
				t.Helper()
				got, err := readTarpSearchCut(ctx, view.Snapshot, view.Generation)
				if !tc.search {
					if !errors.Is(err, tarp.ErrNotFound) {
						t.Fatalf("disabled Search had a source: %+v/%v", got, err)
					}
					return got
				}
				if err != nil {
					t.Fatal(err)
				}
				relay, err := runtime.tarp.readCut(view.Snapshot, view.Generation)
				if err != nil {
					t.Fatal(err)
				}
				node := runtime.NodeID()
				var empty [32]byte
				digest := append([]byte("Lantern disk Search source 2"), node[:]...)
				digest = binary.BigEndian.AppendUint64(digest, view.Generation)
				digest = append(digest, relay.digest[:]...)
				digest = append(digest, empty[:]...)
				want := tarpSearchCut{epoch: view.Generation, first: 1, digest: sha256.Sum256(digest)}
				if got != want {
					t.Fatalf("Search source = %+v, want %+v", got, want)
				}
				if _, err := readTarpSearchBaseRef(ctx, view); !errors.Is(err, tarp.ErrNotFound) {
					t.Fatalf("an independent derived base was selected during Graph publication: %v", err)
				}
				return got
			}

			runtime := open()
			if tc.search {
				startSearch(runtime)
			}
			old, err := runtime.GraphStore().Read()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = old.Close() })
			prior := checkCut(runtime, old)
			if err := install(runtime); err != nil {
				t.Fatal(err)
			}
			var generation, revision uint64
			var expected tarpSearchCut
			if err := runtime.GraphStore().WithReadView(func(selected *graphstore.ReadView) error {
				generation, revision = selected.Generation, selected.Revision
				expected = checkCut(runtime, selected)
				if generation == old.Generation || tc.search && expected == prior {
					t.Fatal("Snapshot did not select a new Search epoch")
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if got := checkCut(runtime, old); got != prior {
				t.Fatal("Snapshot changed the caller's old Search cut")
			}
			if err := errors.Join(old.Close(), runtime.Close()); err != nil {
				t.Fatal(err)
			}
			reopened := open()
			if tc.search {
				startSearch(reopened)
			} else if err := reopened.ClearDiskSearchSelection(ctx); err != nil {
				t.Fatal(err)
			}
			if err := reopened.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
				if got := checkCut(reopened, view); view.Generation != generation || view.Revision != revision || got != expected {
					t.Fatalf("reopening wrote another Search cut: generation/revision %d/%d, source %+v", view.Generation, view.Revision, got)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			got, err := reopened.Executor().Public().GetVertex(ctx, &pb.GetVertexRequest{Key: key})
			if err != nil || got.GetVertex().GetString_() != "selected" {
				t.Fatalf("Graph read after reopen = %v/%v", got, err)
			}
		})
	}
}

func TestTarpGraphSnapshotSelectorRequiresCertifiedOrigins(t *testing.T) {
	ctx := t.Context()
	rt, s := openTarpTestRuntime(t, t.TempDir(), 16)
	if _, err := s.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "prior"}}); err != nil {
		t.Fatal(err)
	}
	peer, added := hlc.NodeID{0x22}, hlc.NodeID{0x23}
	priorStamp := hlc.Timestamp{WallNs: 100, NodeID: peer}
	if err := s.ApplyMutation(ctx, &pb.Mutation{
		Origin: peer[:], Seq: 1, Hlc: newHLC(priorStamp.WallNs, peer),
		Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "peer-prior"}}}},
	}); err != nil {
		t.Fatal(err)
	}
	before, err := rt.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = before.Close() }()
	pinned := s.publishedOriginsOn(before)
	beforeSeq, _ := rt.log.LastSeq()
	beforeBytes := assertPublishedRelayStorageBytes(t, rt)
	s.origins.mu.Lock()
	s.origins.m[peer] = originRow{seq: 7, hlc: priorStamp}
	s.origins.mu.Unlock()
	finish, err := s.BeginSnapshotInstallChecked(ctx, func() error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = finish(false) }()
	stamp := hlc.Timestamp{WallNs: 1000, NodeID: peer}
	if err := s.ApplySnapshotWatermarks(map[string]uint64{
		hex.EncodeToString(peer[:]): 3, hex.EncodeToString(added[:]): 2,
	}, stamp); err != nil {
		t.Fatal(err)
	}
	prepared, err := s.prepareTarpGraphSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	target := prepared.projection.target
	defer target.Abort()
	defer prepared.origins.seal.closeRecovery()
	owner := &rt.tarp.recoveryOrigins
	priorWitness := rt.tarp.acknowledgedOrigins.Load()
	if err := target.Apply(func(gen uint64, w graphstore.Writer) error {
		w.Put(tarpOriginKey(gen, peer), encodeTarpOrigin(4, stamp))
		return nil
	}); !errors.Is(err, graphstore.ErrGenerationServiceSealed) {
		t.Fatalf("changed the prepared Snapshot's Origin row: %v", err)
	}
	originalSeal := prepared.origins.seal.rows
	prepared.origins.seal.rows = graphstore.GenerationServiceSeal{}
	var denied *mutationlog.DefiniteWALAbort
	s.replicationCutMu.Lock()
	_, err = s.publishTarpGraphSnapshot(ctx, prepared, func() error { return nil })
	s.replicationCutMu.Unlock()
	if !errors.As(err, &denied) {
		t.Fatalf("selected a Snapshot without its positive Origin certification: %v", err)
	}
	if after, _ := rt.log.LastSeq(); after != beforeSeq || s.LocalSeq(peer) != 7 || s.LocalSeq(added) != 0 {
		t.Fatal("uncertified Snapshot changed the selected cut or recovery projection")
	}
	if got := assertPublishedRelayStorageBytes(t, rt); got != beforeBytes {
		t.Fatalf("refused selector reported %d bytes, want %d", got, beforeBytes)
	}
	for _, row := range s.OriginStates() {
		if row.Origin == added {
			t.Fatal("refused Snapshot retained a reserved Origin cell")
		}
	}
	if seq, err := s.CommittedOriginSequence(ctx, peer); err != nil || seq != 1 {
		t.Fatalf("refused Snapshot changed its authenticated prior Origin sequence: %d/%v", seq, err)
	}
	if row, err := pinned.origin(ctx, peer); err != nil || row != (originRow{seq: 1, hlc: priorStamp}) {
		t.Fatalf("refused Snapshot changed the old Origin pin: %+v/%v", row, err)
	}
	if err := rt.GraphStore().WithReadView(func(after *graphstore.ReadView) error {
		if after.Generation != before.Generation || after.Revision != before.Revision {
			t.Fatal("uncertified Snapshot moved the physical generation")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if owned, seq, err := owner.point(ctx, priorWitness, peer); !owned || seq != 1 || err != nil {
		t.Fatalf("refused selector changed its acknowledged recovery image: %t/%d/%v", owned, seq, err)
	}
	prepared.origins.seal.rows = originalSeal
	s.replicationCutMu.Lock()
	_, err = s.publishTarpGraphSnapshot(ctx, prepared, func() error { return nil })
	s.replicationCutMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if got := assertPublishedRelayStorageBytes(t, rt); got != 0 {
		t.Fatalf("selected boundary retained %d relay bytes", got)
	}
	if _, err := before.Snapshot.Get(tarpEntryKey(before.Generation, beforeSeq)); err != nil {
		t.Fatalf("original pinned relay row disappeared at selection: %v", err)
	}
	selected := rt.tarp.acknowledgedOrigins.Load()
	if owned, seq, err := owner.point(ctx, selected, peer); !owned || seq != 3 || err != nil {
		t.Fatalf("selected GraphOnly recovery image = %t/%d/%v", owned, seq, err)
	}
	if owned, _, _ := owner.point(ctx, priorWitness, peer); owned {
		t.Fatal("selected GraphOnly recovery owner can still advertise the old relay witness")
	}
	if row, err := pinned.origin(ctx, peer); err != nil || row != (originRow{seq: 1, hlc: priorStamp}) {
		t.Fatalf("selected recovery image changed the retained old pin: %+v/%v", row, err)
	}
}

func snapshotTestOriginCutoffs(peer hlc.NodeID, seq uint64, count int) map[string]uint64 {
	cutoffs := make(map[string]uint64, count)
	cutoffs[hex.EncodeToString(peer[:])] = seq
	for i := 1; i < count; i++ {
		id := hlc.NodeID{0x80}
		binary.BigEndian.PutUint16(id[1:], uint16(i))
		cutoffs[hex.EncodeToString(id[:])] = 1
	}
	return cutoffs
}

func TestNamespacedGraphSnapshotRequiresAnIndependentOriginImage(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	rt := openSparseTarpGraphOnlyTestRuntime(t, dir, 1, keyspace.Version)
	executor := rt.Executor()
	if _, err := executor.Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "prior"}}); err != nil {
		t.Fatal(err)
	}
	foldTestOriginRecovery(t, rt)
	peer := hlc.NodeID{0x42}
	before, err := rt.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = before.Close() }()
	old := executor.publishedOriginsOn(before)
	finish, err := executor.BeginSnapshotInstallChecked(ctx, func() error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = finish(false) }()
	if err := executor.ApplySnapshotWatermarks(snapshotTestOriginCutoffs(peer, 2, tarpOriginChunkRows), rt.clock.Now()); err != nil {
		t.Fatal(err)
	}
	const capacity = 32 << 20
	budget := scratch.NewVolumeBudget(capacity)
	db := rt.GraphStore()
	owner := &rt.tarp.recoveryOrigins
	prior, base := rt.tarp.acknowledgedOrigins.Load(), owner.base
	priorBytes := rt.OriginRecoveryScratchBytes()
	if err := db.SetVolumeBudget(budget); err != nil {
		t.Fatal(err)
	}
	volume, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = volume.Close() }()
	connection, err := volume.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	full, err := budget.ReserveConnection(ctx, connection, capacity, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer full.Release()
	if prepared, err := executor.prepareTarpGraphSnapshot(ctx); prepared != nil ||
		connect.CodeOf(err) != connect.CodeResourceExhausted || !errors.Is(err, scratch.ErrVolumeBudget) {
		t.Fatalf("fresh Origin image under occupied volume: %v/%v", prepared, err)
	}
	if db.CommittedRevision() != before.Revision || owner.base != base || rt.tarp.acknowledgedOrigins.Load() != prior ||
		owner.snapshotCleanup != nil || owner.snapshotActive || rt.OriginRecoveryScratchBytes() != priorBytes ||
		budget.Observe() != (scratch.VolumeObservation{AccountedBytes: capacity, Refusals: 1}) {
		t.Fatal("refused image changed the selected proof or leaked custody")
	}
	var repairBytes uint64
	func() {
		// Isolate the same file-backed staging under the accepted-repair
		// admission class. The covered-Add tests exercise its real caller.
		target, err := db.BeginGeneration()
		if err != nil {
			t.Fatal(err)
		}
		defer target.Abort()
		union, err := rt.tarp.stageGraphOriginUnion(ctx, target, executor.activeSnapshotInstall.Load().watermarks, nil, true)
		defer union.seal.closeRecovery()
		if err != nil {
			t.Fatal(err)
		}
		charged := budget.Observe()
		if image := union.seal.recovery; image == nil || image.file == nil || image.volume == nil ||
			rt.OriginRecoveryScratchBytes() != priorBytes+(tarpOriginChunkRows+1)*originRecoveryRecordBytes ||
			charged.AccountedBytes <= capacity || charged.Refusals != 1 {
			t.Fatalf("accepted repair did not account for its exact candidate above the fresh limit: %+v", charged)
		}
		repairBytes = charged.AccountedBytes - capacity
	}()
	if got := budget.Observe(); got != (scratch.VolumeObservation{AccountedBytes: capacity, Refusals: 1}) {
		t.Fatalf("discarded repair retained a charge: %+v", got)
	}
	full.Release()

	if err := db.Reclaim(ctx); err != nil {
		t.Fatal(err)
	}
	prepared, err := executor.prepareTarpGraphSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer prepared.projection.target.Abort()
	defer prepared.origins.seal.closeRecovery()
	publish := func() error {
		executor.replicationCutMu.Lock()
		defer executor.replicationCutMu.Unlock()
		_, err := executor.publishTarpGraphSnapshot(ctx, prepared, func() error { return nil })
		return err
	}
	image := prepared.origins.seal.recovery
	if image == nil || image.file == nil {
		t.Fatal("expected a file-backed replacement above the resident limit")
	}
	const candidateBytes = (tarpOriginChunkRows + 1) * originRecoveryRecordBytes
	info, err := image.file.Stat()
	if err != nil || info.Size() != int64(candidateBytes) || rt.OriginRecoveryScratchBytes() != priorBytes+candidateBytes {
		t.Fatalf("257-row image: stat=%v err=%v owned=%d B", info, err, rt.OriginRecoveryScratchBytes())
	}
	charge := budget.Observe()
	if charge.AccountedBytes != repairBytes || charge.Refusals != 1 || !owner.snapshotActive || owner.snapshotCleanup != image {
		t.Fatalf("staged candidate lost its overlap charge: %+v", charge)
	}
	prepared.origins.seal.recovery = nil
	refused := publish()
	prepared.origins.seal.recovery = image
	if connect.CodeOf(refused) != connect.CodeUnavailable || rt.GraphStore().CommittedRevision() != before.Revision ||
		requireCommittedOriginSequence(t, executor, peer) != 0 || budget.Observe() != charge {
		t.Fatalf("selector advanced without the prepared recovery image: %v", refused)
	}
	if err := publish(); err != nil {
		t.Fatal(err)
	}
	if owner.base != image || owner.snapshotCleanup != base || base.fileClosed || budget.Observe() != charge {
		t.Fatal("selection lost custody before the predecessor's descriptor closed")
	}
	prepared.origins.seal.closeRecovery()
	if owner.snapshotActive || owner.snapshotCleanup != nil || !base.fileClosed || base.scratch != nil ||
		budget.Observe() != charge {
		t.Fatal("retiring the old image released the selected file's charge")
	}
	if executor.origins.m != nil || requireCommittedOriginSequence(t, executor, peer) != 2 {
		t.Fatal("selected Origin was not served from the certified cut")
	}
	if prior, err := old.origin(ctx, peer); err != nil || prior.seq != 0 {
		t.Fatalf("selector changed the old pinned Origin: %+v/%v", prior, err)
	}
	if err := errors.Join(before.Close(), rt.Close()); err != nil || budget.Observe() != (scratch.VolumeObservation{Refusals: 1}) {
		t.Fatalf("shutdown retained the selected Snapshot image charge: %+v/%v", budget.Observe(), err)
	}
}

func TestNamespacedGraphSnapshotOriginScratchAndFullReopen(t *testing.T) {
	t.Run("failed early unlink", func(t *testing.T) { testSnapshotOriginScratchReopen(t, true) })
	t.Run("canceled anonymous candidate", func(t *testing.T) { testSnapshotOriginScratchReopen(t, false) })
}

func testSnapshotOriginScratchReopen(t *testing.T, failUnlink bool) {
	t.Helper()
	ctx, dir := t.Context(), t.TempDir()
	rt := openDurableD3SnapshotTestRuntime(t, dir, 1)
	executor, db, owner := rt.Executor(), rt.GraphStore(), &rt.tarp.recoveryOrigins
	node := rt.NodeID()
	const capacity = 32 << 20
	budget := scratch.NewVolumeBudget(capacity)
	if err := db.SetVolumeBudget(budget); err != nil {
		t.Fatal(err)
	}
	if err := rt.CertifyInstallation(executor, rt.Replication()); err != nil {
		t.Fatal(err)
	}
	const key, value = "prior", "selected payload"
	if _, err := executor.Public().PutVertex(ctx, &pb.PutVertexRequest{
		Vertex: &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: value}},
	}); err != nil {
		t.Fatal(err)
	}
	prior, err := executor.pinPublishedOrigins(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer prior.close()
	before, ack := readTestRelayRetention(t, rt), *prior.acknowledged
	originalKey := tarpEntryKey(prior.view.Generation, prior.relayTip)
	original, err := prior.view.Snapshot.Get(originalKey)
	if err != nil {
		t.Fatal(err)
	}
	local, err := prior.origin(ctx, node)
	if err != nil {
		t.Fatal(err)
	}
	peer, stamp := hlc.NodeID{0x42}, rt.clock.Now()
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	const count = tarpOriginChunkRows + 1
	const imageBytes = uint64(count) * originRecoveryRecordBytes
	cutoffVector := snapshotTestOriginCutoffs(peer, 1, count-1)
	incoming := make([]snapshotOriginCutoff, 0, len(cutoffVector))
	for encoded, seq := range cutoffVector {
		raw, err := hex.DecodeString(encoded)
		if err != nil {
			t.Fatal(err)
		}
		id := hlc.NodeID(raw)
		incoming = append(incoming, snapshotOriginCutoff{origin: id, seq: seq,
			stamp: hlc.Timestamp{NodeID: id, WallNs: stamp.WallNs - 1}})
	}
	checkInventory := func(path string) {
		t.Helper()
		names, err := os.ReadDir(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range names {
			if strings.HasPrefix(name.Name(), originRecoveryScratchPrefix) || strings.HasPrefix(name.Name(), originScratchWorkPrefix) {
				t.Fatalf("Origin scratch reached the Tarp inventory: %s", name.Name())
			}
		}
	}
	selectorSeen := false
	begin := func(cancelCandidate bool) func(bool) error {
		t.Helper()
		// Larger aborted generations outlast the one admission-time chunk.
		// Join GraphStore reclaim without releasing the old pin or Origin debt.
		if err := db.Reclaim(ctx); err != nil {
			t.Fatal(err)
		}
		header := &pb.SnapshotHeader{
			Format: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1, NamespaceFormat: keyspace.Version,
			CutoffSeqPerOrigin: cutoffVector,
		}
		initial := &initialTarpGraphSnapshot{rows: rows, seededMerge: true, recaptureSeed: true, header: header}
		if err := initial.certifyColdBase(ctx, db, rt.graph); err != nil {
			t.Fatal(err)
		}
		admitted := false
		finish, err := executor.beginSnapshotInstallChecked(ctx, func() error {
			if admitted && executor.snapshotGenerationAttempted {
				candidate := owner.snapshotCleanup
				if !owner.snapshotActive || candidate == nil || candidate.file == nil || candidate == owner.base {
					t.Fatal("257-row replacement did not reach the selector with a private image")
				}
				info, err := candidate.file.Stat()
				if err != nil || info.Size() != int64(imageBytes) || budget.Observe().AccountedBytes == 0 {
					t.Fatalf("selector has no entitled %d-byte image: %v/%v", imageBytes, info, err)
				}
				if filepath.IsAbs(candidate.file.Name()) {
					if _, err := os.Lstat(candidate.file.Name()); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("selector still has a payload name: %v", err)
					}
				}
				checkInventory(db.Directory())
				selectorSeen = true
				t.Logf("selector: anonymous FD %d, %d encoded bytes, %d volume bytes",
					candidate.file.Fd(), info.Size(), budget.Observe().AccountedBytes)
				if cancelCandidate {
					return context.Canceled
				}
			}
			return nil
		}, initial)
		if err != nil {
			t.Fatalf("begin checked Snapshot: %v", err)
		}
		admitted = true
		done := false
		complete := func(verified bool) error {
			done = true
			defer initial.target.Abort()
			return errors.Join(finish(verified), initial.vertexMerge.Close())
		}
		t.Cleanup(func() {
			if !done {
				if err := complete(false); err != nil {
					t.Error(err)
				}
			}
		})
		if err := initial.vertexMerge.Seed(rt.graph); err != nil {
			t.Fatal(err)
		}
		if err := initial.vertexMerge.Finish(); err != nil {
			t.Fatal(err)
		}
		// Supply the exact validated per-Origin cutoffs to the active test install.
		executor.replicationCutMu.Lock()
		executor.activeSnapshotInstall.Load().watermarks = newGraphSnapshotWatermarks(slices.Clone(incoming), stamp)
		executor.replicationCutMu.Unlock()
		return complete
	}
	checkPrior := func(cut tarpPublishedOriginCut) {
		t.Helper()
		if got, err := cut.view.Snapshot.Get(originalKey); err != nil || !bytes.Equal(got, original) {
			t.Fatalf("prior Original changed: %x/%v", got, err)
		}
		if got, found, err := rows.GetVertex(cut.view.Snapshot, cut.view.Generation, keyspace.DataPrefix+key); err != nil ||
			!found || got.Value.GetString_() != value {
			t.Fatalf("prior Graph changed: %v/%t/%v", got.Value, found, err)
		}
		if got, err := cut.origin(ctx, peer); err != nil || got != (originRow{}) {
			t.Fatalf("prior cut acquired the incoming Origin: %+v/%v", got, err)
		}
		if got, err := cut.origin(ctx, node); err != nil || got != local || *cut.acknowledged != ack {
			t.Fatalf("prior local frontier changed: %+v/%v", got, err)
		}
	}

	var blocked *originScratchWorkspace
	var unlinkErr error
	if failUnlink {
		blockOriginScratchUnlink(&owner.scratch)
		unlinkErr = errTestOriginUnlink
		for range 2 {
			if err := begin(false)(true); connect.CodeOf(err) != connect.CodeUnavailable || selectorSeen {
				t.Fatalf("empty scratch acquired authority: %v", err)
			}
			work := requireEmptyOriginScratch(t, &owner.scratch, db.Directory())
			if blocked != nil && blocked != work {
				t.Fatal("retry accumulated another workspace")
			}
			blocked = work
		}
	} else if err := begin(true)(true); !errors.Is(err, context.Canceled) || !selectorSeen {
		t.Fatalf("expected a pre-selection cancellation with a charged anonymous image: %v", err)
	}
	revision := prior.view.Revision
	if db.CommittedRevision() != revision || readTestRelayRetention(t, rt) != before ||
		owner.snapshotActive || owner.snapshotCleanup != nil ||
		rt.OriginRecoveryScratchBytes() != 0 || budget.Observe().AccountedBytes != 0 {
		t.Fatal("definite refusal changed the selected cut or leaked a reservation")
	}
	checkInventory(db.Directory())
	checkPrior(prior)
	prior.close()
	var empty os.FileInfo
	if blocked != nil {
		empty, err = blocked.file.Stat()
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := rt.Close(); !errors.Is(err, unlinkErr) || budget.Observe().AccountedBytes != 0 {
		t.Fatalf("Close = %v, shared volume = %+v", err, budget.Observe())
	}
	reopen := func() *ServingRuntime {
		t.Helper()
		db, err := graphstore.OpenExisting(ctx, dir, node)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.SetVolumeBudget(budget); err != nil {
			t.Fatal(errors.Join(err, db.Close()))
		}
		runtime := restoreDurableD3SnapshotTestRuntime(t, db)
		if err := runtime.CertifyInstallation(runtime.Executor(), runtime.Replication()); err != nil {
			t.Fatal(err)
		}
		return runtime
	}
	rt = reopen()
	executor, db, owner = rt.Executor(), rt.GraphStore(), &rt.tarp.recoveryOrigins
	if cut := readTestRelayRetention(t, rt); cut != before || db.CommittedRevision() != revision || budget.Observe().AccountedBytes != 0 {
		t.Fatalf("Full after refusal did not reopen the exact cut with the same free budget: %+v", cut)
	}
	current, err := executor.pinPublishedOrigins(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer current.close()
	checkPrior(current)
	selectorSeen = false
	if blocked != nil {
		allow := blockOriginScratchUnlink(&owner.scratch)
		allow() // Force the supported fallback, but no longer inject unlink failure.
		if err := begin(false)(true); connect.CodeOf(err) != connect.CodeUnavailable || selectorSeen {
			t.Fatalf("Full adopted an old workspace without its owner: %v", err)
		}
		named, err := os.Lstat(blocked.file.Name())
		if err != nil || !os.SameFile(empty, named) || named.Size() != 0 || owner.scratch.files.pending != nil {
			t.Fatalf("unowned empty sibling did not survive Full and refused reuse: %v/%v", named, err)
		}
		t.Logf("Full accepted the old cut with one untouched empty sibling (%d B) and no quota debt", named.Size())
		// The fixture has the original inode identity. Open never removes
		// unclaimed workspaces, even if they contain only an empty name.
		if err := os.Remove(blocked.file.Name()); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(blocked.dir.Name()); err != nil {
			t.Fatal(err)
		}
	}
	if err := begin(false)(true); err != nil || !selectorSeen {
		t.Fatalf("retry could not select once with a real same-volume reservation: %v", err)
	}
	charge := budget.Observe().AccountedBytes
	if owner.snapshotCleanup != nil || owner.snapshotActive || rt.OriginRecoveryScratchBytes() != imageBytes ||
		charge == 0 || owner.base.volume == nil {
		t.Fatal("selection did not preserve the selected file charge after retiring the overlap")
	}

	want := readTestRelayRetention(t, rt)
	wantTip := before.cut.last + 1
	if want.cut.last != wantTip || want.cut.first != wantTip+1 || !stamp.Less(want.cut.floor) ||
		db.CommittedRevision() != revision+1 {
		t.Fatalf("retry did not select exactly one boundary: %+v revision=%d", want, db.CommittedRevision())
	}
	wantRows := []OriginState{{Origin: node, LastSeq: local.seq, LastHLC: local.hlc}}
	for _, row := range incoming {
		wantRows = append(wantRows, OriginState{Origin: row.origin, LastSeq: row.seq, LastHLC: row.stamp})
	}
	slices.SortFunc(wantRows, func(a, b OriginState) int { return bytes.Compare(a.Origin[:], b.Origin[:]) })
	checkOrigins := func(runtime *ServingRuntime) {
		t.Helper()
		ack := runtime.tarp.acknowledgedOrigins.Load()
		recovery := &runtime.tarp.recoveryOrigins
		if ack.tarpOriginWitness != want.cut.originWitness() || ack.count != uint64(count) || ack.localSeq != local.seq ||
			recovery.base.file == nil || runtime.OriginRecoveryScratchBytes() != imageBytes {
			t.Fatalf("wrong recovery custody for %d rows: witness=%+v bytes=%d", count, ack, runtime.OriginRecoveryScratchBytes())
		}
		var gotRows []OriginState
		if owned, err := recovery.visit(ctx, ack, func(row OriginState) error {
			gotRows = append(gotRows, row)
			return nil
		}); !owned || err != nil || !slices.Equal(gotRows, wantRows) {
			t.Fatalf("independent ordered Origin visit = %t/%v (%d rows; want %d exact rows)", owned, err, len(gotRows), count)
		}
		if owned, seq, err := recovery.point(ctx, ack, peer); !owned || seq != 1 || err != nil {
			t.Fatalf("independent Origin point = %t/%d/%v", owned, seq, err)
		}
	}
	check := func(runtime *ServingRuntime) {
		t.Helper()
		checkOrigins(runtime)
		if tip, _ := runtime.log.LastSeq(); tip != wantTip || runtime.log.Len() != 0 ||
			runtime.GraphStore().CommittedRevision() != revision+1 {
			t.Fatalf("published Relay differs: tip=%d", tip)
		}
		if got, err := runtime.Executor().Public().GetVertex(ctx, &pb.GetVertexRequest{Key: key}); err != nil || got.GetVertex().GetString_() != value {
			t.Fatalf("selected Graph = %v/%v", got, err)
		}
	}
	check(rt)
	checkPrior(current)
	current.close()
	if err := rt.Close(); err != nil || budget.Observe().AccountedBytes != 0 {
		t.Fatalf("Close = %v, shared volume = %+v", err, budget.Observe())
	}
	reopened := reopen()
	check(reopened)
	if got := budget.Observe().AccountedBytes; got != charge {
		t.Fatalf("reopen selected volume bytes = %d, want %d", got, charge)
	}
	if got := readTestRelayRetention(t, reopened); got != want {
		t.Fatalf("Full reopen changed the selected cut: %+v, want %+v", got, want)
	}
	checkInventory(reopened.GraphStore().Directory())
}

func TestNamespacedGraphSnapshotReusesOnlyVerifiedOriginRecovery(t *testing.T) {
	for _, name := range []string{"refusal and retry", "indeterminate", "indeterminate with charged image", "corrupt image", "lost image after staging", "different proof"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			peer := hlc.NodeID{0x42}
			rt := openSparseTarpGraphOnlyTestRuntime(t, dir, 1, keyspace.Version)
			apply := func(seq uint64) {
				t.Helper()
				if err := rt.Executor().ApplyMutation(ctx, &pb.Mutation{
					NamespaceFormat: keyspace.Version, Origin: peer[:], Seq: seq, Hlc: newHLC(int64(seq)*100, peer),
					Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: keyspace.DataPrefix + "peer"}}}},
				}); err != nil {
					t.Fatal(err)
				}
			}
			apply(1)
			if err := rt.Close(); err != nil {
				t.Fatal(err)
			}
			rt = openSparseTarpGraphOnlyTestRuntime(t, dir, 1, keyspace.Version)
			if name == "corrupt image" || name == "lost image after staging" {
				foldTestOriginRecovery(t, rt)
			}
			apply(2)
			executor := rt.Executor()
			owner := &rt.tarp.recoveryOrigins
			base := owner.base
			prior := rt.tarp.acknowledgedOrigins.Load()
			var budget *scratch.VolumeBudget
			switch name {
			case "refusal and retry":
				// No new file fits. Equivalent recovery still reuses its proof.
				budget = scratch.NewVolumeBudget(1)
			case "indeterminate with charged image":
				budget = scratch.NewVolumeBudget(32 << 20)
			}
			if budget != nil {
				if err := rt.GraphStore().SetVolumeBudget(budget); err != nil {
					t.Fatal(err)
				}
			}
			priorBytes := base.scratchBytes
			if len(owner.delta) != 1 || prior.count != 1 || rt.OriginRecoveryScratchBytes() != priorBytes {
				t.Fatal("test requires a selected base and an acknowledged update")
			}
			before, err := rt.GraphStore().Read()
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = before.Close() }()
			pinned := executor.publishedOriginsOn(before)
			if name == "corrupt image" {
				// Change a byte without changing the file length. The base
				// record is beneath the current acknowledged update.
				data := make([]byte, 1)
				if _, err := base.file.ReadAt(data, 0); err != nil {
					t.Fatal(err)
				}
				data[0] ^= 1
				if _, err := base.file.WriteAt(data, 0); err != nil {
					t.Fatal(err)
				}
			}
			finish, err := executor.BeginSnapshotInstallChecked(ctx, func() error { return nil })
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = finish(false) }()
			wantSeq := uint64(2)
			fileBacked := name == "indeterminate with charged image"
			differentProof := name == "different proof" || fileBacked
			if differentProof {
				wantSeq = 3
			}
			incoming := 1
			if fileBacked {
				incoming = tarpOriginChunkRows + 1
			}
			// A different donor's cutoff stamp is not an advance of an
			// already acknowledged Origin at the same sequence.
			if err := executor.ApplySnapshotWatermarks(snapshotTestOriginCutoffs(peer, wantSeq, incoming), hlc.Timestamp{NodeID: hlc.NodeID{0x43}, WallNs: 500}); err != nil {
				t.Fatal(err)
			}
			prepared, err := executor.prepareTarpGraphSnapshot(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer prepared.projection.target.Abort()
			defer prepared.origins.seal.closeRecovery()
			canReuse := name != "corrupt image" && !differentProof
			wantBytes, selectedBytes := priorBytes, priorBytes
			if !canReuse {
				selectedBytes = 0
				if fileBacked {
					selectedBytes = uint64(incoming) * originRecoveryRecordBytes
					wantBytes += selectedBytes
				}
			}
			seal := &prepared.origins.seal
			if (seal.reuse.base == base) != canReuse || (seal.recovery != nil) == canReuse || rt.OriginRecoveryScratchBytes() != wantBytes {
				t.Fatalf("staged independent recovery image: reuse=%v fresh=%v bytes=%d", seal.reuse.base == base, seal.recovery != nil, rt.OriginRecoveryScratchBytes())
			}
			candidateDelta := seal.delta
			if !canReuse && !fileBacked && (len(candidateDelta) != 1 || &candidateDelta[0] == &owner.delta[0]) {
				t.Fatal("changed frontier did not stage its own ordered delta")
			}
			publish := func(check func() error) error {
				executor.replicationCutMu.Lock()
				defer executor.replicationCutMu.Unlock()
				_, err := executor.publishTarpGraphSnapshot(ctx, prepared, check)
				return err
			}
			indeterminate := name == "indeterminate" || name == "indeterminate with charged image"
			if name == "refusal and retry" || indeterminate {
				cause := errors.New("selector refused")
				beforeCharge := budget.Observe()
				if indeterminate {
					cause = mutationlog.ErrWALIndeterminate
				}
				if err := publish(func() error { return cause }); !errors.Is(err, cause) {
					t.Fatalf("selector result = %v, want %v", err, cause)
				}
				if rt.tarp.acknowledgedOrigins.Load() != prior || owner.base != base || rt.OriginRecoveryScratchBytes() != wantBytes {
					t.Fatal("unacknowledged selector transferred recovery ownership")
				}
				if owned, seq, err := owner.point(ctx, prior, peer); !owned || seq != 2 || err != nil {
					t.Fatalf("unacknowledged selector lost the original: %t/%d/%v", owned, seq, err)
				}
				if indeterminate {
					if err := publish(func() error { return nil }); !errors.Is(err, mutationlog.ErrWALIndeterminate) {
						t.Fatalf("indeterminate selector did not fence the relay: %v", err)
					}
					if budget != nil {
						if beforeCharge.AccountedBytes == 0 || budget.Observe() != beforeCharge {
							t.Fatal("indeterminate selector released the candidate's live charge")
						}
						seal.closeRecovery()
						if budget.Observe() != (scratch.VolumeObservation{}) || owner.base != base ||
							rt.OriginRecoveryScratchBytes() != priorBytes {
							t.Fatal("candidate cleanup changed the independent acknowledged image")
						}
					}
					return
				}
			}
			if name == "lost image after staging" {
				if err := base.file.Truncate(0); err != nil {
					t.Fatal(err)
				}
				canReuse = false
				selectedBytes = 0
			}
			if err := publish(func() error { return nil }); err != nil {
				t.Fatal(err)
			}
			seal.closeRecovery()
			if canReuse && budget.Observe() != (scratch.VolumeObservation{}) {
				t.Fatal("equivalent proof consumed a volume reservation")
			}
			selected := rt.tarp.acknowledgedOrigins.Load()
			if selected.tip != prior.tip+1 || (owner.base == base) != canReuse || rt.OriginRecoveryScratchBytes() != selectedBytes {
				t.Fatal("confirmed selector did not publish the expected image with the new tip")
			}
			if len(candidateDelta) != 0 && (len(owner.delta) != len(candidateDelta) || &owner.delta[0] != &candidateDelta[0] || seal.delta != nil) {
				t.Fatal("selection did not transfer the candidate backing to the acknowledged delta")
			}
			if owned, seq, err := owner.point(ctx, selected, peer); !owned || seq != wantSeq || err != nil {
				t.Fatalf("selected independent recovery image: %t/%d/%v", owned, seq, err)
			}
			if owned, _, _ := owner.point(ctx, prior, peer); owned {
				t.Fatal("selected image answered for its prior relay tip")
			}
			if row, err := pinned.origin(ctx, peer); err != nil || row.seq != 2 || row.hlc.NodeID != peer {
				t.Fatalf("original pinned Origin changed: %+v/%v", row, err)
			}
		})
	}
}

func TestTarpGenerationDigestWithGraphComparison(t *testing.T) {
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	rows, err := graphstore.NewRows[string, string](tarp.StringCodec{}, tarp.StringCodec{})
	if err != nil {
		t.Fatal(err)
	}
	stage := func(gen uint64, w graphstore.Writer, first, service string) error {
		w.Put(append(graphstore.ServicePrefix(gen), 1), []byte(service))
		return errors.Join(rows.PutVertex(w, gen, "a", graphstore.Vertex[string]{Value: first}),
			rows.PutVertex(w, gen, "b", graphstore.Vertex[string]{Value: "after the mismatch"}))
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return stage(gen, w, "same Graph", "active service")
	}); err != nil {
		t.Fatal(err)
	}
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	previous := [32]byte{0x23}
	check := func(first, service string, expectEqual bool) [32]byte {
		t.Helper()
		if err := target.Apply(func(gen uint64, w graphstore.Writer) error {
			return stage(gen, w, first, service)
		}); err != nil {
			t.Fatal(err)
		}
		var result [32]byte
		if err := target.Inspect(ctx, func(active, staged graphstore.GenerationRows) error {
			want, plainEqual, err := tarpGenerationDigest(ctx, staged, previous, nil, nil)
			if err != nil || plainEqual {
				t.Fatalf("plain digest = %x/%t/%v", want, plainEqual, err)
			}
			got, equal, err := tarpGenerationDigest(ctx, staged, previous, &active, nil)
			if err != nil || equal != expectEqual || got != want {
				t.Fatalf("digest with Graph comparison = %x/%t/%v, want %x/%t", got, equal, err, want, expectEqual)
			}
			result = got
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return result
	}
	before := check("same Graph", "staged service", true)
	if next := check("same Graph", "changed staged service", true); next == before {
		t.Fatal("changing a service record did not change the digest")
	}
	check("first Graph row differs", "changed staged service", false)
}

func TestTarpReceiptBaselineRejectsIncompleteHiddenGraphBeforeMarker(t *testing.T) {
	ctx := t.Context()
	config := baselineRuntimeTestConfig("")
	image := newReceiptBaselineTestImage(t, config)
	config.BaselineCodec = image.codec
	runtime, executor := openTarpReceiptTestRuntime(t, t.TempDir(), config, true)
	target, err := runtime.GraphStore().BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	before, hadEntries := runtime.log.LastSeq()
	generation := runtime.receipt.generation
	projection := snapshotProjectionSelection{method: snapshotProjectionDetached}
	projection.bind(target, 0)
	err = executor.publishTarpReceiptBaseline(ctx, &tarpReceiptInstall{projection: projection}, receiptBaselineMarker{}, nil, nil)
	var rejected *mutationlog.DefiniteWALAbort
	if !errors.As(err, &rejected) || !errors.Is(err, graphstore.ErrInvalidRow) || receiptBaselineCommitRequiresReopen(err) {
		t.Fatalf("incomplete hidden graph = %v", err)
	}
	if after, present := runtime.log.LastSeq(); after != before || present != hadEntries || runtime.receipt.generation != generation {
		t.Fatal("rejected graph advanced the log or receipt generation")
	}
	target.Abort()
	if err := executor.InstallReceiptBaseline(ctx, image.capture); err != nil {
		t.Fatalf("valid receipt baseline after rejection = %v", err)
	}
}

func TestTarpReceiptBaselineRejectsMalformedActiveRelayBeforeMarker(t *testing.T) {
	ctx := t.Context()
	config := baselineRuntimeTestConfig("")
	image := newReceiptBaselineTestImage(t, config)
	config.BaselineCodec = image.codec
	rt, executor := openTarpReceiptTestRuntime(t, t.TempDir(), config, true)
	pin, err := executor.pinPublishedOrigins(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer pin.close()
	cut, err := pin.manifest(ctx)
	if err != nil {
		t.Fatal(err)
	}
	write := func(raw []byte) {
		t.Helper()
		if err := rt.GraphStore().UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
			w.Put(tarpServiceKey(gen, tarpRelayManifest), raw)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	raw := cut.encode(rt.tarp.namespace)
	write(raw[:len(raw)-1])
	target, err := rt.GraphStore().BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	before, present := rt.log.LastSeq()
	receiptGeneration := rt.receipt.generation
	acknowledged := rt.tarp.acknowledgedOrigins.Load()
	projection := snapshotProjectionSelection{method: snapshotProjectionDetached}
	projection.bind(target, 0)
	err = executor.publishTarpReceiptBaseline(ctx, &tarpReceiptInstall{projection: projection}, receiptBaselineMarker{}, nil, nil)
	if !errors.Is(err, errInvalidTarpRelayManifestWidth) || !receiptBaselineCommitRequiresReopen(err) {
		t.Fatalf("malformed active relay cut = %v", err)
	}
	if after, ok := rt.log.LastSeq(); after != before || ok != present ||
		rt.receipt.generation != receiptGeneration || rt.tarp.acknowledgedOrigins.Load() != acknowledged {
		t.Fatal("malformed active relay advanced receipt or Origin publication")
	}
	if err := target.Inspect(ctx, func(active, hidden graphstore.GenerationRows) error {
		if active.ID() != pin.view.Generation {
			t.Fatalf("refusal selected generation %d instead of %d", active.ID(), pin.view.Generation)
		}
		if _, err := hidden.ServiceRecord(tarpReceiptBaseline); !errors.Is(err, tarp.ErrNotFound) {
			t.Fatalf("refusal staged a receipt baseline marker: %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	target.Abort()
	write(raw)
	if err := executor.InstallReceiptBaseline(ctx, image.capture); err != nil {
		t.Fatalf("valid receipt baseline after correcting the active relay = %v", err)
	}
	if last, _ := rt.log.LastSeq(); last != before+1 {
		t.Fatalf("corrected baseline selected relay position %d, want %d", last, before+1)
	}
	if got, err := pin.manifest(ctx); err != nil || got != cut {
		t.Fatalf("corrected baseline changed the prior pin: %+v/%v", got, err)
	}
}

func TestNamespacedTarpReceiptBaselineReusesVerifiedOriginRecovery(t *testing.T) {
	t.Run("resident", func(t *testing.T) { testReceiptBaselineOriginRecovery(t, 1) })
	t.Run("file-backed", func(t *testing.T) { testReceiptBaselineOriginRecovery(t, tarpOriginChunkRows+1) })
}

func testReceiptBaselineOriginRecovery(t *testing.T, count int) {
	t.Helper()
	ctx := t.Context()
	config := baselineRuntimeTestConfig("")
	config.NamespaceFormat = keyspace.Version
	image := newReceiptBaselineTestImage(t, config)
	wantBytes := uint64(0)
	if count > tarpOriginChunkRows {
		wantBytes = uint64(count) * originRecoveryRecordBytes
		for i := 1; i < count; i++ {
			origin := hlc.NodeID{2, byte(i >> 8), byte(i)}
			stamp := image.cutoff
			stamp.NodeID = origin
			image.capture.Origins = append(image.capture.Origins, OriginState{Origin: origin, LastSeq: 1, LastHLC: stamp})
		}
		slices.SortFunc(image.capture.Origins, func(a, b OriginState) int { return bytes.Compare(a.Origin[:], b.Origin[:]) })
	}
	build := image.codec.build
	image.codec.build = func() (*ReceiptBaselineCandidate, error) {
		candidate, err := build()
		if err != nil {
			return nil, err
		}
		candidate.Graph = graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](config.DefaultTTL)
		if err := durableRuntimeGraphPolicy(config)(candidate.Graph); err != nil {
			return nil, err
		}
		candidate.Origins = image.capture.Origins
		return candidate, nil
	}
	config.BaselineCodec = image.codec
	dir := t.TempDir()
	runtime, executor := openTarpReceiptTestRuntime(t, dir, config, true)
	install := func() error {
		// A 257-row canceled generation can outlast the first reclaim turn.
		if err := runtime.GraphStore().Reclaim(ctx); err != nil {
			return err
		}
		return executor.InstallReceiptBaseline(ctx, image.capture)
	}
	owner := &runtime.tarp.recoveryOrigins
	revision, before := runtime.GraphStore().CommittedRevision(), runtime.tarp.acknowledgedOrigins.Load()
	beforeEndpoint := runtime.receipt.generation
	staged := false
	runtime.receipt.installFault = func(point receiptBaselineInstallFaultPoint) error {
		if point != receiptBaselineAfterStageBeforeFinalCut {
			return nil
		}
		staged = true
		base := owner.snapshotCleanup
		if !owner.snapshotActive || base == nil || (base.file != nil) != (wantBytes != 0) || runtime.OriginRecoveryScratchBytes() != wantBytes ||
			runtime.tarp.acknowledgedOrigins.Load() != before || runtime.receipt.generation != beforeEndpoint {
			t.Error("initial baseline staged the wrong Origin backing or advanced the selection")
		}
		if base != nil && base.file != nil {
			info, err := base.file.Stat()
			if err != nil || info.Size() != int64(wantBytes) {
				t.Fatalf("Receipt candidate has the wrong encoded image: %v/%v", info, err)
			}
			t.Logf("Receipt before selection: %d rows, FD %d, %d encoded bytes", count, base.file.Fd(), info.Size())
		}
		return context.Canceled
	}
	if err := install(); !errors.Is(err, context.Canceled) || !staged {
		t.Fatalf("canceling non-reuse baseline = %v (staged=%t)", err, staged)
	}
	if runtime.GraphStore().CommittedRevision() != revision || runtime.tarp.acknowledgedOrigins.Load() != before ||
		runtime.receipt.generation != beforeEndpoint || owner.snapshotActive || owner.snapshotCleanup != nil ||
		runtime.OriginRecoveryScratchBytes() != 0 {
		t.Fatal("canceled candidate changed the selected baseline or retained custody")
	}
	runtime.receipt.installFault = nil
	if err := install(); err != nil {
		t.Fatal(err)
	}
	base := owner.base
	prior := runtime.tarp.acknowledgedOrigins.Load()
	endpoint := runtime.receipt.generation
	checkOriginBacking := func(rt *ServingRuntime) {
		t.Helper()
		ack := rt.tarp.acknowledgedOrigins.Load()
		origin := &rt.tarp.recoveryOrigins
		if origin.base == nil || (origin.base.file != nil) != (wantBytes != 0) ||
			rt.OriginRecoveryScratchBytes() != wantBytes {
			t.Fatal("Receipt has the wrong selected Origin backing")
		}
		var got []OriginState
		if owned, err := origin.visit(ctx, ack, func(row OriginState) error {
			got = append(got, row)
			return nil
		}); !owned || err != nil || !slices.Equal(got, image.capture.Origins) {
			t.Fatalf("Receipt did not establish the exact ordered Origin frontier: %d/%t/%v", len(got), owned, err)
		}
	}
	checkOriginBacking(runtime)
	runtime.receipt.installFault = func(point receiptBaselineInstallFaultPoint) error {
		if point == receiptBaselineAfterStageBeforeFinalCut || point == receiptBaselineAfterMarkerBeforePublish {
			if owner.snapshotActive || runtime.OriginRecoveryScratchBytes() != wantBytes || runtime.tarp.acknowledgedOrigins.Load() != prior {
				t.Error("repeated install duplicated Origin scratch or transferred its witness before publication")
			}
		}
		return nil
	}
	if err := install(); err != nil {
		t.Fatal(err)
	}
	selected := runtime.tarp.acknowledgedOrigins.Load()
	if runtime.receipt.generation == endpoint || selected.tip != prior.tip+1 || owner.base != base {
		t.Fatal("repeated install did not bind the same image to the confirmed marker and rotate the receipt endpoint")
	}
	if owned, seq, err := owner.point(ctx, selected, image.origin); !owned || seq != 1 || err != nil {
		t.Fatalf("selected Receipt independent recovery image: %t/%d/%v", owned, seq, err)
	}
	want := readTestRelayRetention(t, runtime)
	if err := runtime.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, _ := openTarpReceiptTestRuntime(t, dir, config, false)
	if got := readTestRelayRetention(t, reopened); got != want || *reopened.tarp.acknowledgedOrigins.Load() != *selected {
		t.Fatalf("Full reopen changed the Receipt cut: %+v, want %+v", got, want)
	}
	checkOriginBacking(reopened)
	active, err := captureTestActiveReceipts(reopened)
	if err != nil || len(active.Receipts) != 1 || active.Receipts[0].ID != image.id ||
		!bytes.Equal(active.Receipts[0].Result, image.capture.Receipts.Receipts[0].Result) {
		t.Fatalf("Full reopen changed the baseline Original receipt: %+v/%v", active, err)
	}
}

func TestReceiptGraphReuseProbeError(t *testing.T) {
	ctx := t.Context()
	unavailable := fmt.Errorf("sealed row: %w", errors.Join(tarp.ErrDataUnavailable, tarp.ErrCorrupt))
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	expired, cancelDeadline := context.WithDeadline(ctx, time.Unix(1, 0))
	defer cancelDeadline()
	for _, tc := range []struct {
		name    string
		ctx     context.Context
		err     error
		latched error
		want    error
	}{
		{name: "localized unavailable DATA declines reuse", ctx: ctx, err: unavailable},
		{name: "corrupt unrelated to localized DATA", ctx: ctx, err: tarp.ErrCorrupt, want: tarp.ErrCorrupt},
		{name: "unhealthy database", ctx: ctx, err: errors.Join(tarp.ErrUnhealthy, unavailable), want: tarp.ErrUnhealthy},
		{name: "latched serving storage fault", ctx: ctx, err: unavailable, latched: unavailable, want: unavailable},
		{name: "wrapped cancellation", ctx: ctx, err: errors.Join(context.Canceled, unavailable), want: context.Canceled},
		{name: "wrapped deadline", ctx: ctx, err: errors.Join(context.DeadlineExceeded, unavailable), want: context.DeadlineExceeded},
		{name: "caller canceled", ctx: canceled, err: unavailable, want: context.Canceled},
		{name: "caller deadline elapsed", ctx: expired, err: unavailable, want: context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			relay := &tarpRelay{}
			if tc.latched != nil {
				relay.replayReadFault.Store(&tc.latched)
			}
			executor := &Executor{runtime: &ServingRuntime{tarp: relay}}
			if err := executor.snapshotGraphReuseProbeError(tc.ctx, tc.err); !errors.Is(err, tc.want) {
				t.Fatalf("reuse-probe error = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestReusableReceiptGraphRequiresStagedMetadata(t *testing.T) {
	ctx := t.Context()
	db, err := graphstore.Open(ctx, t.TempDir(), hlc.NodeID{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	write := func(gen uint64, w graphstore.Writer) error {
		return rows.PutVertex(w, gen, "same", graphstore.Vertex[*pb.Vertex]{Value: &pb.Vertex{Key: "same"}})
	}
	if err := db.UpdateRows(ctx, func(gen uint64, _ *tarp.Snapshot, w graphstore.Writer) error {
		return write(gen, w)
	}); err != nil {
		t.Fatal(err)
	}
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	if err := target.Apply(write); err != nil {
		t.Fatal(err)
	}
	if err := target.Inspect(ctx, func(active, staged graphstore.GenerationRows) error {
		equal, err := staged.EqualGraph(ctx, active)
		if err != nil || !equal {
			t.Fatalf("incomplete physical Graph rows = %t/%v, want equality", equal, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Missing mandatory staged projections must stop the attempt before the
	// optional serving-descriptor certification runs.
	executor := &Executor{}
	if proof, err := executor.reusableReceiptGraph(ctx, rows, target, time.Now()); proof != nil || !errors.Is(err, graphstore.ErrInvalidRow) {
		t.Fatalf("reuse of incomplete matching Graph rows = %v/%v", proof, err)
	}
}
