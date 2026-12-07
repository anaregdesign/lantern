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
	foldTestOriginRecovery(t, rt) // Keep a real predecessor for the retirement failure.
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
		owner.snapshotCleanup.image != nil || owner.snapshotActive || rt.OriginRecoveryScratchBytes() != priorBytes ||
		budget.Observe() != (scratch.VolumeObservation{AccountedBytes: capacity, Refusals: 1}) {
		t.Fatal("refused image changed the selected proof or leaked custody")
	}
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
		if image := union.seal.recovery; image == nil || image.file == nil ||
			rt.OriginRecoveryScratchBytes() != priorBytes+(tarpOriginChunkRows+1)*originRecoveryRecordBytes ||
			budget.Observe() != (scratch.VolumeObservation{AccountedBytes: capacity, Refusals: 1}) {
			t.Fatal("accepted-repair staging did not retain the file without fresh volume")
		}
	}()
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
	if charge.AccountedBytes == 0 || charge.Refusals != 1 || !owner.snapshotActive || owner.snapshotCleanup.image != image {
		t.Fatalf("staged candidate lost its overlap charge: %+v", charge)
	}
	prepared.origins.seal.recovery = nil
	refused := publish()
	prepared.origins.seal.recovery = image
	if connect.CodeOf(refused) != connect.CodeUnavailable || rt.GraphStore().CommittedRevision() != before.Revision ||
		requireCommittedOriginSequence(t, executor, peer) != 0 || budget.Observe() != charge {
		t.Fatalf("selector advanced without the prepared recovery image: %v", refused)
	}
	blocked := t.TempDir()
	child := filepath.Join(blocked, "child")
	if err := os.WriteFile(child, nil, 0600); err != nil {
		t.Fatal(err)
	}
	base.path = blocked
	if err := publish(); err != nil {
		t.Fatal(err)
	}
	if owner.base != image || owner.snapshotCleanup.image != base || budget.Observe() != charge {
		t.Fatal("known selection released the charge before old-image cleanup")
	}
	prepared.origins.seal.closeRecovery()
	if owner.snapshotActive || owner.snapshotCleanup.image != base || budget.Observe() != charge {
		t.Fatal("failed removal of a retired image released the overlap charge")
	}
	if err := os.Remove(child); err != nil {
		t.Fatal(err)
	}
	_, next, err := owner.beginSnapshotRecovery(ctx, dir, image.witness, budget)
	if err != nil {
		t.Fatal(err)
	}
	if owner.snapshotCleanup.image != next.image || base.scratch != nil {
		t.Fatal("retry retained the previous cleanup owner")
	}
	owner.finishSnapshotRecovery()
	if budget.Observe() != (scratch.VolumeObservation{Refusals: 1}) || owner.snapshotActive {
		t.Fatal("finished retry retained the overlap charge")
	}
	if executor.origins.m != nil || requireCommittedOriginSequence(t, executor, peer) != 2 {
		t.Fatal("selected Origin was not served from the certified cut")
	}
	if prior, err := old.origin(ctx, peer); err != nil || prior.seq != 0 {
		t.Fatalf("selector changed the old pinned Origin: %+v/%v", prior, err)
	}
}

func TestNamespacedGraphSnapshotRetainsUnbudgetedOriginCleanup(t *testing.T) {
	t.Run("canceled candidate", func(t *testing.T) { testUnbudgetedSnapshotOriginCleanup(t, true) })
	t.Run("retired predecessor", func(t *testing.T) { testUnbudgetedSnapshotOriginCleanup(t, false) })
}

func testUnbudgetedSnapshotOriginCleanup(t *testing.T, cancelCandidate bool) {
	t.Helper()
	ctx, dir := t.Context(), t.TempDir()
	rt := openDurableD3SnapshotTestRuntime(t, dir, 1)
	executor, db, owner := rt.Executor(), rt.GraphStore(), &rt.tarp.recoveryOrigins
	const key, value = "prior", "selected payload"
	if _, err := executor.Public().PutVertex(ctx, &pb.PutVertexRequest{
		Vertex: &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: value}},
	}); err != nil {
		t.Fatal(err)
	}
	foldTestOriginRecovery(t, rt)
	prior, err := executor.pinPublishedOrigins(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer prior.close()
	base := owner.base
	if db.VolumeBudget() != nil || base.file == nil {
		t.Fatal("expected a file-backed predecessor and no volume budget")
	}
	originalKey := tarpEntryKey(prior.view.Generation, prior.relayTip)
	original, err := prior.view.Snapshot.Get(originalKey)
	if err != nil {
		t.Fatal(err)
	}
	local, err := prior.origin(ctx, rt.NodeID())
	if err != nil {
		t.Fatal(err)
	}
	peer, stamp := hlc.NodeID{0x42}, rt.clock.Now()
	rows, err := graphstorage.Rows()
	if err != nil {
		t.Fatal(err)
	}
	count := tarpOriginChunkRows
	if cancelCandidate {
		count++ // Only a genuinely file-backed candidate can leave name debt.
	}
	begin := func(seq uint64) (*initialTarpGraphSnapshot, func(bool) error) {
		t.Helper()
		// Larger aborted generations outlast the one admission-time chunk.
		// Join GraphStore reclaim without releasing the old pin or Origin debt.
		if err := db.Reclaim(ctx); err != nil {
			t.Fatal(err)
		}
		header := &pb.SnapshotHeader{
			Format: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1, NamespaceFormat: keyspace.Version,
			CutoffSeqPerOrigin: snapshotTestOriginCutoffs(peer, seq, count-1),
		}
		initial := &initialTarpGraphSnapshot{rows: rows, seededMerge: true, recaptureSeed: true, header: header}
		if err := initial.certifyColdBase(ctx, db, rt.graph); err != nil {
			t.Fatal(err)
		}
		admitted := false
		finish, err := executor.beginSnapshotInstallChecked(ctx, func() error {
			if admitted && !cancelCandidate && executor.snapshotGenerationAttempted {
				candidate := owner.snapshotCleanup.image
				if !owner.snapshotActive || candidate == nil || candidate.file != nil || candidate == owner.base {
					t.Error("256-row replacement did not hold a separate fileless candidate at the selector")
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
		if err := executor.ApplySnapshotWatermarks(header.GetCutoffSeqPerOrigin(), stamp); err != nil {
			t.Fatal(err)
		}
		return initial, complete
	}
	initial, finish := begin(1)
	var prepared *preparedTarpGraphSnapshot
	image := base
	if cancelCandidate {
		prepared, err = executor.prepareStagedTarpGraphSnapshot(ctx, initial.target, initial)
		if err != nil {
			t.Fatalf("stage candidate: %v", err)
		}
		defer prepared.origins.seal.closeRecovery()
		image = prepared.origins.seal.recovery
	}
	if image == nil || image.file == nil {
		t.Fatal("expected a staged Origin image with a real descriptor")
	}
	// Close the real descriptor, but make removal of its simulated name fail.
	blocked := t.TempDir()
	child := filepath.Join(blocked, "child")
	if err := os.WriteFile(child, nil, 0600); err != nil {
		t.Fatal(err)
	}
	originalPath := image.path
	image.path = blocked
	t.Cleanup(func() {
		if err := os.Remove(child); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Error(err)
		}
		if err := image.close(); err != nil {
			t.Error(err)
		}
		if originalPath != "" {
			if err := os.Remove(originalPath); err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Error(err)
			}
		}
	})

	nextSeq, wantTip := uint64(1), prior.relayTip+1
	if cancelCandidate {
		executor.replicationCutMu.Lock()
		_, err = executor.publishTarpGraphSnapshot(ctx, prepared, func() error { return context.Canceled })
		executor.replicationCutMu.Unlock()
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("final Snapshot check = %v, want cancellation", err)
		}
		prepared.origins.seal.closeRecovery()
		if db.CommittedRevision() != prior.view.Revision || rt.tarp.acknowledgedOrigins.Load() != prior.acknowledged {
			t.Fatal("canceling the candidate changed the selected cut")
		}
		if err := finish(false); err != nil {
			t.Fatal(err)
		}
	} else {
		if err := finish(true); err != nil {
			t.Fatalf("selected Snapshot reported a retirement failure: %v", err)
		}
		if got := rt.tarp.acknowledgedOrigins.Load(); owner.base == base || got.tip != wantTip ||
			requireCommittedOriginSequence(t, executor, peer) != 1 {
			t.Fatalf("Snapshot selection did not publish the exact winner: %+v", got)
		}
		nextSeq, wantTip = 2, wantTip+1
	}
	selected := owner.base
	retainedBytes := selected.scratchBytes + image.scratchBytes
	t.Logf("closed=%t close error=%v cleanup owner=%t retained=%d B (selected %d B + cleanup %d B)",
		image.fileClosed, image.fileCloseErr, owner.snapshotCleanup.image == image, rt.OriginRecoveryScratchBytes(), selected.scratchBytes, image.scratchBytes)
	if !image.fileClosed || image.fileCloseErr != nil || rt.OriginRecoveryScratchBytes() != retainedBytes {
		t.Fatal("named removal did not leave the closed image charged")
	}
	if owner.snapshotActive || owner.snapshotCleanup.image != image || owner.snapshotCleanup.lease != nil {
		t.Fatal("failed named cleanup lost its unbudgeted owner")
	}

	witness, revision := rt.tarp.acknowledgedOrigins.Load(), db.CommittedRevision()
	_, finish = begin(nextSeq)
	if err := finish(true); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("next stage did not refuse while the cleanup name was blocked: %v", err)
	}
	if owner.snapshotCleanup.image != image || owner.base != selected || rt.OriginRecoveryScratchBytes() != retainedBytes ||
		db.CommittedRevision() != revision || rt.tarp.acknowledgedOrigins.Load() != witness {
		t.Fatal("blocked retry changed custody or the selected cut")
	}
	t.Logf("blocked retry retained the same %d B at revision=%d tip=%d", retainedBytes, revision, witness.tip)
	if err := os.Remove(child); err != nil {
		t.Fatal(err)
	}
	_, finish = begin(nextSeq)
	if err := finish(true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(blocked); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("retry left the retired name: %v", err)
	}
	var selectedBytes uint64
	if cancelCandidate {
		selectedBytes = uint64(count) * originRecoveryRecordBytes
	}
	if owner.snapshotCleanup.image != nil || owner.snapshotActive || image.scratch != nil ||
		rt.OriginRecoveryScratchBytes() != selectedBytes {
		t.Fatal("retry did not retire exactly the old charge")
	}
	if got, err := prior.view.Snapshot.Get(originalKey); err != nil || !bytes.Equal(got, original) {
		t.Fatalf("Snapshot changed the independently pinned Original: %x/%v", got, err)
	}
	if got, found, err := rows.GetVertex(prior.view.Snapshot, prior.view.Generation, keyspace.DataPrefix+key); err != nil || !found || got.Value.GetString_() != value {
		t.Fatalf("Snapshot changed the independently pinned Graph: %v/%t/%v", got.Value, found, err)
	}
	if got, err := prior.origin(ctx, peer); err != nil || got != (originRow{}) {
		t.Fatalf("old pin acquired the new Origin: %+v/%v", got, err)
	}

	want := readTestRelayRetention(t, rt)
	if want.cut.last != wantTip || want.cut.first != wantTip+1 || !stamp.Less(want.cut.floor) ||
		db.CommittedRevision() != revision+1 {
		t.Fatalf("retry did not select exactly one boundary: %+v revision=%d", want, db.CommittedRevision())
	}
	t.Logf("reclaimed old name; selected %d B at revision=%d tip=%d peer seq=%d", rt.OriginRecoveryScratchBytes(), revision+1, wantTip, nextSeq)
	wantRows := []OriginState{{Origin: rt.NodeID(), LastSeq: local.seq, LastHLC: local.hlc}}
	for encoded, seq := range snapshotTestOriginCutoffs(peer, nextSeq, count-1) {
		id, err := hex.DecodeString(encoded)
		if err != nil {
			t.Fatal(err)
		}
		wantRows = append(wantRows, OriginState{Origin: hlc.NodeID(id), LastSeq: seq, LastHLC: stamp})
	}
	slices.SortFunc(wantRows, func(a, b OriginState) int { return bytes.Compare(a.Origin[:], b.Origin[:]) })
	checkOrigins := func(runtime *ServingRuntime) {
		t.Helper()
		ack := runtime.tarp.acknowledgedOrigins.Load()
		recovery := &runtime.tarp.recoveryOrigins
		if ack.tarpOriginWitness != want.cut.originWitness() || ack.count != uint64(count) || ack.localSeq != local.seq ||
			(recovery.base.file != nil) != cancelCandidate || runtime.OriginRecoveryScratchBytes() != selectedBytes {
			t.Fatalf("wrong recovery custody for %d rows: witness=%+v bytes=%d", count, ack, runtime.OriginRecoveryScratchBytes())
		}
		if !cancelCandidate && (len(recovery.delta) != count || cap(recovery.delta) != tarpOriginChunkRows || recovery.base.witness != (tarpOriginWitness{})) {
			t.Fatal("resident frontier is not the fixed delta and empty base")
		}
		var gotRows []OriginState
		if owned, err := recovery.visit(ctx, ack, func(row OriginState) error {
			gotRows = append(gotRows, row)
			return nil
		}); !owned || err != nil || !slices.Equal(gotRows, wantRows) {
			t.Fatalf("independent ordered Origin visit = %t/%v (%d rows; want %d exact rows)", owned, err, len(gotRows), count)
		}
		if owned, seq, err := recovery.point(ctx, ack, peer); !owned || seq != nextSeq || err != nil {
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
	prior.close()
	if !cancelCandidate {
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Read(); err == nil {
			t.Fatal("GraphStore still provides a read pin")
		}
		checkOrigins(rt)
	}
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := openDurableD3SnapshotTestRuntime(t, dir, 1)
	check(reopened)
	if got := readTestRelayRetention(t, reopened); got != want {
		t.Fatalf("Full reopen changed the selected cut: %+v, want %+v", got, want)
	}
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
	ctx := t.Context()
	config := baselineRuntimeTestConfig("")
	config.NamespaceFormat = keyspace.Version
	image := newReceiptBaselineTestImage(t, config)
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
		return candidate, nil
	}
	config.BaselineCodec = image.codec
	dir := t.TempDir()
	runtime, executor := openTarpReceiptTestRuntime(t, dir, config, true)
	owner := &runtime.tarp.recoveryOrigins
	revision, before := runtime.GraphStore().CommittedRevision(), runtime.tarp.acknowledgedOrigins.Load()
	beforeEndpoint := runtime.receipt.generation
	staged := false
	runtime.receipt.installFault = func(point receiptBaselineInstallFaultPoint) error {
		if point != receiptBaselineAfterStageBeforeFinalCut {
			return nil
		}
		staged = true
		base := owner.snapshotCleanup.image
		if !owner.snapshotActive || base == nil || base.file != nil || runtime.OriginRecoveryScratchBytes() != 0 ||
			runtime.tarp.acknowledgedOrigins.Load() != before || runtime.receipt.generation != beforeEndpoint {
			t.Error("initial baseline staged an Origin file or advanced the selection")
		}
		return context.Canceled
	}
	if err := executor.InstallReceiptBaseline(ctx, image.capture); !errors.Is(err, context.Canceled) || !staged {
		t.Fatalf("canceling non-reuse baseline = %v (staged=%t)", err, staged)
	}
	if runtime.GraphStore().CommittedRevision() != revision || runtime.tarp.acknowledgedOrigins.Load() != before ||
		runtime.receipt.generation != beforeEndpoint || owner.snapshotActive || owner.snapshotCleanup.image != nil {
		t.Fatal("canceled candidate changed the selected baseline or retained custody")
	}
	runtime.receipt.installFault = nil
	if err := executor.InstallReceiptBaseline(ctx, image.capture); err != nil {
		t.Fatal(err)
	}
	base := owner.base
	prior := runtime.tarp.acknowledgedOrigins.Load()
	endpoint := runtime.receipt.generation
	if base == nil || base.file != nil || runtime.OriginRecoveryScratchBytes() != 0 || !slices.Equal(owner.delta, image.capture.Origins) {
		t.Fatal("first install did not establish the exact fileless Origin frontier")
	}
	runtime.receipt.installFault = func(point receiptBaselineInstallFaultPoint) error {
		if point == receiptBaselineAfterStageBeforeFinalCut || point == receiptBaselineAfterMarkerBeforePublish {
			if owner.snapshotActive || runtime.OriginRecoveryScratchBytes() != 0 || runtime.tarp.acknowledgedOrigins.Load() != prior {
				t.Error("repeated install duplicated Origin scratch or transferred its witness before publication")
			}
		}
		return nil
	}
	if err := executor.InstallReceiptBaseline(ctx, image.capture); err != nil {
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
	if got := readTestRelayRetention(t, reopened); got != want || *reopened.tarp.acknowledgedOrigins.Load() != *selected ||
		reopened.OriginRecoveryScratchBytes() != 0 || !slices.Equal(reopened.tarp.recoveryOrigins.delta, image.capture.Origins) {
		t.Fatalf("Full reopen changed the fileless Receipt cut: %+v, want %+v", got, want)
	}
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
