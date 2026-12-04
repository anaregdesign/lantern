package dataruntime

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"testing"
	"time"

	"connectrpc.com/connect"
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
