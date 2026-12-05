package dataruntime

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/graphstorage"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/tarp"
)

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

func TestNamespacedGraphSnapshotRequiresAnIndependentOriginImage(t *testing.T) {
	ctx := t.Context()
	rt := openSparseTarpGraphOnlyTestRuntime(t, t.TempDir(), 1, keyspace.Version)
	executor := rt.Executor()
	if _, err := executor.Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "prior"}}); err != nil {
		t.Fatal(err)
	}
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
	if err := executor.ApplySnapshotWatermarks(map[string]uint64{hex.EncodeToString(peer[:]): 2}, rt.clock.Now()); err != nil {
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
	prepared.origins.seal.recovery = nil
	refused := publish()
	prepared.origins.seal.recovery = image
	if connect.CodeOf(refused) != connect.CodeUnavailable || rt.GraphStore().CommittedRevision() != before.Revision ||
		requireCommittedOriginSequence(t, executor, peer) != 0 {
		t.Fatalf("selector advanced without the prepared recovery image: %v", refused)
	}
	if err := publish(); err != nil {
		t.Fatal(err)
	}
	if executor.origins.m != nil || requireCommittedOriginSequence(t, executor, peer) != 2 {
		t.Fatal("selected Origin was not served from the certified cut")
	}
	if prior, err := old.origin(ctx, peer); err != nil || prior.seq != 0 {
		t.Fatalf("selector changed the old pinned Origin: %+v/%v", prior, err)
	}
}

func TestNamespacedGraphSnapshotReusesOnlyVerifiedOriginRecovery(t *testing.T) {
	for _, name := range []string{"refusal and retry", "indeterminate", "corrupt image", "lost image after staging", "different proof"} {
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
			apply(2)
			executor := rt.Executor()
			owner := &rt.tarp.recoveryOrigins
			base := owner.base
			prior := rt.tarp.acknowledgedOrigins.Load()
			if len(owner.delta) != 1 || prior.count != 1 || rt.OriginRecoveryScratchBytes() != originRecoveryRecordBytes {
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
			if name == "different proof" {
				wantSeq = 3
			}
			// A different donor's cutoff stamp is not an advance of an
			// already acknowledged Origin at the same sequence.
			if err := executor.ApplySnapshotWatermarks(map[string]uint64{hex.EncodeToString(peer[:]): wantSeq}, hlc.Timestamp{NodeID: hlc.NodeID{0x43}, WallNs: 500}); err != nil {
				t.Fatal(err)
			}
			prepared, err := executor.prepareTarpGraphSnapshot(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer prepared.projection.target.Abort()
			defer prepared.origins.seal.closeRecovery()
			canReuse := name != "corrupt image" && name != "different proof"
			wantBytes := originRecoveryRecordBytes
			if !canReuse {
				wantBytes *= 2
			}
			seal := &prepared.origins.seal
			if (seal.reuse.base == base) != canReuse || (seal.recovery != nil) == canReuse || rt.OriginRecoveryScratchBytes() != wantBytes {
				t.Fatalf("staged independent recovery image: reuse=%v fresh=%v bytes=%d", seal.reuse.base == base, seal.recovery != nil, rt.OriginRecoveryScratchBytes())
			}
			publish := func(check func() error) error {
				executor.replicationCutMu.Lock()
				defer executor.replicationCutMu.Unlock()
				_, err := executor.publishTarpGraphSnapshot(ctx, prepared, check)
				return err
			}
			if name == "refusal and retry" || name == "indeterminate" {
				cause := errors.New("selector refused")
				if name == "indeterminate" {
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
				if name == "indeterminate" {
					if err := publish(func() error { return nil }); !errors.Is(err, mutationlog.ErrWALIndeterminate) {
						t.Fatalf("indeterminate selector did not fence the relay: %v", err)
					}
					return
				}
			}
			if name == "lost image after staging" {
				if err := base.file.Truncate(0); err != nil {
					t.Fatal(err)
				}
				canReuse = false
			}
			if err := publish(func() error { return nil }); err != nil {
				t.Fatal(err)
			}
			selected := rt.tarp.acknowledgedOrigins.Load()
			if selected.tip != prior.tip+1 || (owner.base == base) != canReuse || rt.OriginRecoveryScratchBytes() != originRecoveryRecordBytes {
				t.Fatal("confirmed selector did not publish the expected image with the new tip")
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
	runtime, executor := openTarpReceiptTestRuntime(t, t.TempDir(), config, true)
	if err := executor.InstallReceiptBaseline(ctx, image.capture); err != nil {
		t.Fatal(err)
	}
	owner := &runtime.tarp.recoveryOrigins
	base := owner.base
	prior := runtime.tarp.acknowledgedOrigins.Load()
	endpoint := runtime.receipt.generation
	if base == nil || runtime.OriginRecoveryScratchBytes() != originRecoveryRecordBytes {
		t.Fatal("first install did not establish an independent Origin image")
	}
	runtime.receipt.installFault = func(point receiptBaselineInstallFaultPoint) error {
		if point == receiptBaselineAfterStageBeforeFinalCut || point == receiptBaselineAfterMarkerBeforePublish {
			if runtime.OriginRecoveryScratchBytes() != originRecoveryRecordBytes || runtime.tarp.acknowledgedOrigins.Load() != prior {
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
	if proof, err := executor.reusableReceiptGraph(ctx, rows, target, time.Now(), false); proof != nil || !errors.Is(err, graphstore.ErrInvalidRow) {
		t.Fatalf("reuse of incomplete matching Graph rows = %v/%v", proof, err)
	}
}
