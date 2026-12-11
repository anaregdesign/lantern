package dataruntime

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	"github.com/anaregdesign/lantern/core/storage/scratch"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"google.golang.org/protobuf/proto"
)

func TestOriginRecoveryScratchReservesBeforeBuildAndRefundsAfterCleanup(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	var scratch originRecoveryScratch
	witness := tarpOriginWitness{count: 2}
	if builder, err := scratch.newBuilder(ctx, filepath.Join(dir, "missing"), witness, nil, false); builder != nil || !errors.Is(err, os.ErrNotExist) || scratch.reserved.Load() != 0 {
		t.Fatalf("failed open retained a scratch lease: %d/%v", scratch.reserved.Load(), err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if builder, err := scratch.newBuilder(canceled, dir, witness, nil, false); builder != nil || !errors.Is(err, context.Canceled) || scratch.reserved.Load() != 0 {
		t.Fatalf("canceled builder retained a scratch lease: %d/%v", scratch.reserved.Load(), err)
	}
	overflow := tarpOriginWitness{count: uint64(math.MaxInt64)/originRecoveryRecordBytes + 1}
	if builder, err := scratch.newBuilder(ctx, dir, overflow, nil, false); builder != nil || !errors.Is(err, errInvalidTarpOriginProof) || scratch.reserved.Load() != 0 {
		t.Fatalf("impossible witness acquired scratch: %d/%v", scratch.reserved.Load(), err)
	}
	builder, err := scratch.newBuilder(ctx, dir, witness, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	defer builder.close()
	want := witness.count * originRecoveryRecordBytes
	if reserved := scratch.reserved.Load(); reserved != want {
		t.Fatalf("scratch before first row = %d bytes, want %d", reserved, want)
	}
	image := builder.image
	for range 2 {
		if err := image.close(); err != nil || scratch.reserved.Load() != 0 {
			t.Fatalf("anonymous file close retained scratch: %d/%v", scratch.reserved.Load(), err)
		}
	}
}

var errTestOriginUnlink = errors.New("test: block empty Origin scratch unlink")

func blockOriginScratchUnlink(s *originRecoveryScratch) func() {
	s.files.openAnonymous = func(*os.File) (*os.File, error) { return nil, nil }
	s.files.unlink = func(*os.File, string) error { return errTestOriginUnlink }
	return func() { s.files.unlink = nil }
}

func requireEmptyOriginScratch(t *testing.T, s *originRecoveryScratch, graphDir string) *originScratchWorkspace {
	t.Helper()
	work := s.files.pending
	if work == nil || work.file == nil {
		t.Fatal("expected the owned empty fallback file")
	}
	info, err := work.file.Stat()
	named, nameErr := os.Lstat(work.file.Name())
	if err != nil || nameErr != nil || !os.SameFile(info, named) || !info.Mode().IsRegular() ||
		info.Size() != 0 || filepath.Dir(work.dir.Name()) != filepath.Dir(graphDir) {
		t.Fatalf("wrong empty sibling backing: %v/%v, %v/%v", info, err, named, nameErr)
	}
	return work
}

func TestFreshNativeOriginRotationRefusesVolumeBeforeAcceptance(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	rt, executor := openNamespacedStoredPrefixRuntime(t, dir)
	foldTestOriginRecovery(t, rt)
	state := &rt.tarp.recoveryOrigins
	// One distinct committed Origin fills the otherwise production-shaped
	// delta. A fresh local write will need to build a successor image.
	state.delta = make([]OriginState, 0, 1)
	peer := hlc.NodeID{2}
	if err := executor.ApplyMutation(ctx, &pb.Mutation{
		NamespaceFormat: keyspace.Version, Origin: peer[:], Seq: 1,
		Hlc: newHLC(rt.clock.Now().WallNs, peer),
		Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{
			Vertex: &pb.Vertex{Key: keyspace.DataPrefix + "original"},
		}}},
	}); err != nil {
		t.Fatal(err)
	}
	prior := rt.tarp.acknowledgedOrigins.Load()
	base, db := state.base, rt.GraphStore()
	revision, entries := db.CommittedRevision(), rt.log.Len()
	checkPrior := func() {
		t.Helper()
		owned, seq, err := state.point(ctx, prior, peer)
		if !owned || seq != 1 || err != nil {
			t.Fatalf("independent Origin proof = %t/%d/%v", owned, seq, err)
		}
		if db.CommittedRevision() != revision || rt.log.Len() != entries ||
			executor.pendingLocalMutation != nil || executor.publicationFaultCount != 0 ||
			executor.receiptCommitFaulted || rt.tarp.acknowledgedOrigins.Load() != prior {
			t.Fatal("failed preparation changed the selected operation cut")
		}
	}
	const capacity = 32 << 20
	budget := scratch.NewVolumeBudget(capacity)
	if err := db.SetVolumeBudget(budget); err != nil {
		t.Fatal(err)
	}
	volume, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = volume.Close() }()
	raw, err := volume.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	full, err := budget.ReserveConnection(ctx, raw, capacity, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer full.Release()
	request := &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "fresh"}}
	public := executor.Public()
	if _, err := public.PutVertex(ctx, request); connect.CodeOf(err) != connect.CodeResourceExhausted || !errors.Is(err, scratch.ErrVolumeBudget) {
		t.Fatalf("fresh operation under full volume = %v", err)
	}
	checkPrior()
	if got := budget.Observe(); got != (scratch.VolumeObservation{AccountedBytes: capacity, Refusals: 1}) ||
		state.base != base || len(state.delta) != 1 || state.rotationCleanup != nil {
		t.Fatalf("refused Origin rotation changed ownership: %+v", got)
	}
	full.Release()

	allow := blockOriginScratchUnlink(&state.scratch)
	if _, err := public.PutVertex(ctx, request); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("fresh operation without unlinked scratch = %v", err)
	}
	work := requireEmptyOriginScratch(t, &state.scratch, db.Directory())
	checkPrior()
	if got := budget.Observe(); got != (scratch.VolumeObservation{Refusals: 1}) ||
		state.base != base || len(state.delta) != 1 || state.rotationCleanup != nil {
		t.Fatalf("an empty named file acquired an overlap charge: %+v", got)
	}
	allow()
	if _, err := public.PutVertex(ctx, request); err != nil {
		t.Fatal(err)
	}
	if got := budget.Observe(); got.AccountedBytes == 0 || got.Refusals != 1 || state.base.volume == nil ||
		state.scratch.files.pending != nil || state.rotationCleanup != nil || db.CommittedRevision() != revision+1 ||
		rt.log.Len() != entries+1 || requireCommittedOriginSequence(t, executor, rt.NodeID()) != 1 ||
		requireCommittedOriginSequence(t, executor, peer) != 1 {
		t.Fatalf("retry did not settle once with a charged selected image: %+v", got)
	}
	if _, err := os.Lstat(work.dir.Name()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rotation retry left the fallback workspace: %v", err)
	}
	if err := rt.Close(); err != nil || budget.Observe() != (scratch.VolumeObservation{Refusals: 1}) {
		t.Fatalf("shutdown retained the selected rotation charge: %+v/%v", budget.Observe(), err)
	}
}

func TestNativeOriginRotationRetriesEmptyScratch(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	rt, executor := openNamespacedStoredPrefixRuntime(t, dir)
	const key = "one-vertex"
	if _, err := executor.Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: key}}); err != nil {
		t.Fatal(err)
	}
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}
	rt, executor = openNamespacedStoredPrefixRuntime(t, dir)
	foldTestOriginRecovery(t, rt)
	state, db := &rt.tarp.recoveryOrigins, rt.GraphStore()
	base := state.base
	const slots = tarpOriginChunkRows
	if db.VolumeBudget() != nil || base.witness.count != 1 || len(state.delta) != 0 || cap(state.delta) != slots {
		t.Fatal("expected the default delta and a nonempty certified base without volume admission")
	}
	wall := rt.clock.Now().WallNs
	mutation := func(i, tick int) *pb.Mutation {
		origin := hlc.NodeID{2, byte(i >> 8), byte(i)}
		return &pb.Mutation{Origin: origin[:], Seq: 1, Hlc: newHLC(wall+int64(tick), origin), NamespaceFormat: keyspace.Version,
			Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{Vertex: &pb.Vertex{
				Key: keyspace.DataPrefix + key, Value: &pb.Vertex_Int64{Int64: int64(i)},
			}}}},
		}
	}
	fill := func(first int) {
		t.Helper()
		for i := first; i < first+slots; i++ {
			if err := executor.ApplyMutation(ctx, mutation(i, i)); err != nil {
				t.Fatalf("peer Origin %d: %v", i, err)
			}
		}
		if len(state.delta) != slots || rt.graph.VertexCount() != 1 || rt.log.Len() != 16 {
			t.Fatalf("expected full delta and stable Graph/Relay counts: %d/%d/%d", len(state.delta), rt.graph.VertexCount(), rt.log.Len())
		}
	}
	fill(1)
	old, err := executor.pinPublishedOrigins(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer old.close()
	last := mutation(slots, slots)
	lastID, lastStamp := hlc.NodeID(last.GetOrigin()), hlcFromProto(last.GetHlc())
	original := mutation(slots+1, 2*slots+2)
	id, stamp := hlc.NodeID(original.GetOrigin()), hlcFromProto(original.GetHlc())

	allow := blockOriginScratchUnlink(&state.scratch)
	prior := old.acknowledged
	checkRefusal := func(err error) {
		t.Helper()
		pending := executor.pendingMutations[id][1]
		tip, _ := rt.log.LastSeq()
		if connect.CodeOf(err) != connect.CodeUnavailable || executor.publicationFaultCount != 0 ||
			pending == nil || pending.applied || pending.faulted || !proto.Equal(pending.mutation, original) ||
			rt.tarp.acknowledgedOrigins.Load() != prior || db.CommittedRevision() != old.view.Revision || tip != prior.tip ||
			state.base != base || state.rotationCleanup != nil || len(state.delta) != slots ||
			base.fileClosed || state.scratch.reserved.Load() != base.scratchBytes {
			t.Fatalf("blocked creation changed the exact prior cut or unapplied delivery: %v", err)
		}
	}
	checkRefusal(executor.ApplyMutation(ctx, original))
	work := requireEmptyOriginScratch(t, &state.scratch, db.Directory())
	checkRefusal(executor.ApplyMutation(ctx, original))
	if got := requireEmptyOriginScratch(t, &state.scratch, db.Directory()); got != work {
		t.Fatal("repeat refusal used a new fallback workspace")
	}
	wantPrior := OriginState{Origin: lastID, LastSeq: 1, LastHLC: lastStamp}
	revision := old.view.Revision
	allow()
	for range 2 {
		if err := executor.ApplyMutation(ctx, original); err != nil {
			t.Fatal(err)
		}
	}
	after := rt.tarp.acknowledgedOrigins.Load()
	if _, err := os.Stat(work.dir.Name()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("recovered retry did not remove the empty workspace: %v", err)
	}
	if state.scratch.files.pending != nil || !base.fileClosed || state.rotationCleanup != nil ||
		state.scratch.reserved.Load() != prior.count*originRecoveryRecordBytes ||
		state.base.witness != prior.tarpOriginWitness || len(state.delta) != 1 ||
		after.count != prior.count+1 || after.tip != prior.tip+1 || db.CommittedRevision() != revision+1 {
		t.Fatal("recovered retry did not select once with a single base and delta point")
	}
	if row, err := state.base.point(ctx, prior.tarpOriginWitness, lastID); err != nil || row != wantPrior {
		t.Fatalf("rotated prior Origin = %+v/%v, want %+v", row, err, wantPrior)
	}
	t.Logf("reclaimed the empty sibling: revision=%d->%d relay=%d->%d base=%d rows/%d bytes delta=%d/%d",
		revision, db.CommittedRevision(), prior.tip, after.tip, state.base.witness.count, state.scratch.reserved.Load(),
		len(state.delta), cap(state.delta))
	want := OriginState{Origin: id, LastSeq: 1, LastHLC: stamp}
	checked := 0
	if err := rt.log.VisitRetained(func(entry mutationlog.Entry) error {
		if entry.Seq == after.tip {
			m, ok := graphMutationFromLog(entry.Op)
			if !ok || hlc.NodeID(m.GetOrigin()) != id || m.GetSeq() != want.LastSeq || hlcFromProto(m.GetHlc()) != stamp {
				t.Fatalf("selected Relay entry differs from the exact delivery: %v", m)
			}
			checked++
		}
		return nil
	}); err != nil || checked != 1 {
		t.Fatalf("selected Relay entry visits = %d/%v", checked, err)
	}
	rows, err := diskRows()
	if err != nil {
		t.Fatal(err)
	}
	row, found, err := rows.GetVertex(old.view.Snapshot, old.view.Generation, keyspace.DataPrefix+key)
	if err != nil || !found || row.Value.GetInt64() != slots {
		t.Fatalf("independent old Graph pin = %v/%t/%v", row.Value, found, err)
	}
	if row, err := old.origin(ctx, id); err != nil || row != (originRow{}) {
		t.Fatalf("old pin acquired the new Origin: %+v/%v", row, err)
	}
	old.close()
	if err := rt.Close(); err != nil || state.scratch.reserved.Load() != 0 {
		t.Fatalf("close left Origin scratch: %d/%v", state.scratch.reserved.Load(), err)
	}
	rt, executor = openNamespacedStoredPrefixRuntime(t, dir)
	state = &rt.tarp.recoveryOrigins
	if state.base.witness != after.tarpOriginWitness || len(state.delta) != 0 ||
		state.scratch.reserved.Load() != after.count*originRecoveryRecordBytes {
		t.Fatal("reopen did not certify the exact selected Origin base")
	}
	if row, err := state.base.point(ctx, after.tarpOriginWitness, id); err != nil || row != want {
		t.Fatalf("reopened independent Origin = %+v/%v", row, err)
	}
	if err := executor.ApplyMutation(ctx, original); err != nil {
		t.Fatal(err)
	}
	tip, _ := rt.log.LastSeq()
	got, err := executor.Public().GetVertex(ctx, &pb.GetVertexRequest{Key: key})
	if err != nil || got.GetVertex().GetInt64() != slots+1 || tip != after.tip ||
		rt.GraphStore().CommittedRevision() != revision+1 {
		t.Fatalf("reopened duplicate changed Graph/Relay: %v, tip=%d, err=%v", got, tip, err)
	}
	t.Logf("recovered relay=%d, Full reopen base=%d rows/%d bytes, delta=%d/%d",
		tip, state.base.witness.count, state.scratch.reserved.Load(), len(state.delta), cap(state.delta))
}

func TestOriginRecoveryScratchHoldsOldAndNewThroughReaderAndReplacement(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	var state tarpOriginRecovery
	volume := scratch.NewVolumeBudget(1 << 20)
	id := hlc.NodeID{1}
	build := func(seq uint64) (*originRecoveryImage, tarpAcknowledgedOrigins, OriginState) {
		t.Helper()
		row := OriginState{Origin: id, LastSeq: seq, LastHLC: hlc.Timestamp{WallNs: int64(seq), NodeID: id}}
		var proof tarpOriginProofBuilder
		if err := proof.add(id, encodeTarpOrigin(seq, row.LastHLC)); err != nil {
			t.Fatal(err)
		}
		root, err := proof.finish()
		if err != nil {
			t.Fatal(err)
		}
		witness := tarpOriginWitness{tip: seq, count: 1, root: root}
		builder, err := state.scratch.newBuilder(ctx, dir, witness, volume, false)
		if err != nil {
			t.Fatal(err)
		}
		defer builder.close()
		if err := builder.add(ctx, row); err != nil {
			t.Fatal(err)
		}
		image, err := builder.finish(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = image.close() })
		return image, tarpAcknowledgedOrigins{tarpOriginWitness: witness}, row
	}
	base, prior, previous := build(1)
	state.adoptInitial(base, nil, base.witness)
	imageCharge := volume.Observe().AccountedBytes
	if imageCharge == 0 {
		t.Fatal("selected recovery image is uncharged")
	}
	next, after, current := build(2)
	entered, release := make(chan struct{}), make(chan struct{})
	finishRead := sync.OnceFunc(func() { close(release) })
	var workers sync.WaitGroup
	defer func() {
		finishRead()
		workers.Wait()
		_ = state.close()
	}()
	readDone := make(chan error, 1)
	workers.Go(func() {
		owned, err := state.visit(ctx, &prior, func(row OriginState) error {
			if row != previous {
				t.Errorf("old reader received %+v, want %+v", row, previous)
			}
			close(entered)
			<-release
			return nil
		})
		if !owned {
			t.Error("old reader lost the acknowledged image")
		}
		readDone <- err
	})
	select {
	case <-entered:
	case err := <-readDone:
		t.Fatalf("reader did not acquire the acknowledged image: %v", err)
	}
	if state.mu.TryLock() {
		state.mu.Unlock()
		t.Fatal("Origin reader did not pin the selected recovery image")
	}
	replaced := make(chan *originRecoveryImage, 1)
	workers.Go(func() {
		old, ok := state.replace(next, nil, after)
		if !ok {
			t.Error("replacement lost its sealed image")
		}
		replaced <- old
	})
	select {
	case <-replaced:
		t.Fatal("replacement retired the image before its reader finished")
	default:
	}
	if reserved := state.scratch.reserved.Load(); reserved != 2*originRecoveryRecordBytes || volume.Observe().AccountedBytes != 2*imageCharge {
		t.Fatalf("overlap reserved %d logical bytes and %+v on the volume", reserved, volume.Observe())
	}
	finishRead()
	if err := <-readDone; err != nil {
		t.Fatal(err)
	}
	old := <-replaced
	if old != base || state.scratch.reserved.Load() != 2*originRecoveryRecordBytes || volume.Observe().AccountedBytes != 2*imageCharge {
		t.Fatal("published replacement released the retired file before close")
	}
	if err := old.close(); err != nil || state.scratch.reserved.Load() != originRecoveryRecordBytes || volume.Observe().AccountedBytes != imageCharge {
		t.Fatalf("retired image lease = %d/%+v/%v", state.scratch.reserved.Load(), volume.Observe(), err)
	}
	if owned, err := state.visit(ctx, &after, func(row OriginState) error {
		if row != current {
			t.Errorf("selected row = %+v, want %+v", row, current)
		}
		return nil
	}); !owned || err != nil {
		t.Fatalf("replacement image ownership = %t/%v", owned, err)
	}
	if err := state.close(); err != nil || state.scratch.reserved.Load() != 0 || volume.Observe().AccountedBytes != 0 {
		t.Fatalf("shutdown retained scratch = %d/%+v/%v", state.scratch.reserved.Load(), volume.Observe(), err)
	}
}
