package dataruntime

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/tarp"
)

func TestTarpReceiptClockRetriesDefinitePressureWithoutRewritingOriginal(t *testing.T) {
	ctx := t.Context()
	cfg := certifiedReceiptOrdinaryAddConfig(t.TempDir() + "/graph.db")
	runtime, executor := openTarpReceiptTestRuntime(t, cfg.Path, cfg, true)
	replication := runtime.Replication()
	request := &pb.PutVerticesRequest{
		Vertices:       []*pb.Vertex{{Key: "receipt-clock", Value: &pb.Vertex_String_{String_: "original"}}},
		IfAbsent:       true,
		ReceiptContext: publicReceiptContext(t, runtime, 0x62, 1),
	}
	response, err := executor.Public().PutVertices(ctx, request)
	if err != nil || len(response.GetOutcomes()) != 1 || response.GetOutcomes()[0] != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
		t.Fatalf("seed receipt: %v/%v", response, err)
	}
	statusRequest := &pb.GetReceiptStatusesRequest{OperationIds: request.GetReceiptContext().GetOperationIds()}
	snapshotRequest := &pb.SnapshotRequest{
		RequiredFormat:  pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT,
		NamespaceFormat: cfg.NamespaceFormat,
	}
	type selected struct {
		cut                       tarpReceiptCut
		generation, rev, sequence uint64
		receipt, relay            []byte
	}
	read := func() (cut selected) {
		t.Helper()
		if err := runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
			cut.generation, cut.rev = view.Generation, view.Revision
			cut.sequence = view.Snapshot.Sequence()
			var err error
			cut.cut, err = readTarpReceiptCut(view.Snapshot, view.Generation)
			if err != nil {
				return err
			}
			key := append(tarpServiceKey(view.Generation, tarpReceiptRow), statusRequest.OperationIds[0]...)
			cut.receipt, err = view.Snapshot.Get(key)
			if err != nil {
				return err
			}
			cut.relay, err = view.Snapshot.Get(tarpEntryKey(view.Generation, 1))
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return cut
	}
	before := read()
	startup := cfg.Receipt
	startup.ClockHighWater = time.UnixMilli(before.cut.highWater)
	refusal := &tarp.OpError{Operation: "apply", Phase: "space reserve", Outcome: tarp.NotApplied, Err: tarp.ErrNoSpace}
	for _, err := range []error{
		&tarp.OpError{Operation: "get", Phase: "read", Outcome: tarp.NotApplied, Err: tarp.ErrNoSpace},
		&tarp.OpError{Operation: "apply", Phase: "commit", Outcome: tarp.Committed, Err: tarp.ErrNoSpace},
		&tarp.OpError{Operation: "apply", Phase: "commit", Outcome: tarp.Unknown, Err: tarp.ErrNoSpace},
		&tarp.OpError{Operation: "apply", Phase: "commit", Outcome: tarp.NotApplied, Err: errors.Join(tarp.ErrNoSpace, tarp.ErrCorrupt)},
		errors.Join(refusal, tarp.ErrUnhealthy),
	} {
		if got := runtime.tarp.receiptClockWriteError(err); got != err {
			t.Fatalf("uncertain or unrelated failure gained retry authority: %v", got)
		}
	}
	var attempted []int64
	fail := false
	store, err := mutationreceipt.NewExternalAdmissionStore(startup, func(ms int64) error {
		attempted = append(attempted, ms)
		if fail {
			return runtime.tarp.receiptClockWriteError(refusal)
		}
		return runtime.tarp.advanceReceiptClock(ms)
	})
	if err != nil {
		t.Fatal(err)
	}
	runtime.receipt.store = store
	future := startup.ClockHighWater.Add(cfg.Receipt.Retention + time.Minute)
	fail = true
	if tx, err := store.Begin(future); tx != nil || !errors.Is(err, mutationreceipt.ErrHighWaterRetryable) || !errors.Is(err, refusal) {
		t.Fatalf("clock refusal = %p/%v", tx, err)
	}
	if got, err := executor.GetReceiptStatuses(ctx, statusRequest); got != nil ||
		connect.CodeOf(err) != connect.CodeResourceExhausted || !errors.Is(err, refusal) {
		t.Fatalf("pending clock exposed status: %v/%v", got, err)
	}
	if got, err := executor.GetReceiptCapability(ctx, nil); err != nil || got.GetEnabled() || got.GetServerNowUnixMs() != 0 {
		t.Fatalf("pending clock exposed capability: %v/%v", got, err)
	}
	if got, err := executor.Public().PutVertices(ctx, request); got != nil ||
		connect.CodeOf(err) != connect.CodeResourceExhausted || !errors.Is(err, refusal) {
		t.Fatalf("pending clock exposed a durable mutation outcome: %v/%v", got, err)
	}
	stream := &snapshotFrameSink{}
	if err := replication.Snapshot(ctx, snapshotRequest, stream); !errors.Is(err, refusal) || len(stream.frames) != 0 {
		t.Fatalf("pending clock emitted a Snapshot: %d frames, %v", len(stream.frames), err)
	}
	rejected := read()
	if rejected.rev != before.rev || rejected.sequence != before.sequence || rejected.cut != before.cut || !bytes.Equal(rejected.receipt, before.receipt) ||
		!bytes.Equal(rejected.relay, before.relay) || executor.LocalSeq(runtime.NodeID()) != 1 {
		t.Fatalf("clock pressure changed the selected previous publication: %+v", rejected.cut)
	}
	fail = false
	status, err := executor.GetReceiptStatuses(ctx, statusRequest)
	if err != nil || len(status.GetStatuses()) != 1 ||
		status.GetStatuses()[0].GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_NO_LONGER_PROVABLE {
		t.Fatalf("retry at the rolled-back wall exposed original evidence: %v/%v", status, err)
	}
	capability, err := executor.GetReceiptCapability(ctx, nil)
	if err != nil || !capability.GetEnabled() || capability.GetServerNowUnixMs() != uint64(future.UnixMilli()) {
		t.Fatalf("capability did not use the recovered floor: %v/%v", capability, err)
	}
	if err := replication.Snapshot(ctx, snapshotRequest, stream); err != nil || len(stream.frames) == 0 ||
		stream.frames[0].GetHeader().GetReceiptMetadata().GetClockHighWaterUnixMs() != uint64(future.UnixMilli()) {
		t.Fatalf("Snapshot did not use the recovered floor: %d frames, %v", len(stream.frames), err)
	}
	for _, frame := range stream.frames {
		if frame.GetReceipt() != nil {
			t.Fatal("Snapshot exported expired receipt evidence")
		}
	}
	if len(attempted) != 6 || attempted[0] != before.cut.highWater {
		t.Fatalf("unexpected clock writes: %v", attempted)
	}
	for _, sample := range attempted[1:] {
		if sample != future.UnixMilli() {
			t.Fatalf("sample regressed while retrying: %v", attempted)
		}
	}
	after := read()
	expected := before.cut
	expected.highWater = future.UnixMilli()
	// The clock and GraphStore manifest are the only two new Tarp records.
	if after.cut != expected || after.generation != before.generation || after.rev != before.rev+1 || after.sequence != before.sequence+2 ||
		!bytes.Equal(after.receipt, before.receipt) || !bytes.Equal(after.relay, before.relay) || executor.LocalSeq(runtime.NodeID()) != 1 {
		t.Fatalf("retry changed more than the durable Receipt clock: %+v", after.cut)
	}
}

func TestTarpReceiptStatusLeavesBoundedMaintenanceDebt(t *testing.T) {
	cfg := durableRuntimeTestConfig(t.TempDir() + "/graph.db")
	cfg.Receipt.MaxEntries = tarpReceiptPruneRows + 2
	runtime, executor, _ := newActivatedReceiptServiceWithConfig(t, cfg)
	policy := runtime.receipt.policy
	issued := cfg.Now.Add(-3 * time.Minute).Truncate(time.Millisecond)
	expires := issued.Add(policy.Retention)
	var first, last mutationreceipt.ID
	for start, group := 0, byte(1); start < cfg.Receipt.MaxEntries; start, group = start+64, group+1 {
		count := min(64, cfg.Receipt.MaxEntries-start)
		receiptContext := publicReceiptContext(t, runtime, group, 1)
		receiptContext.OperationIds = make([][]byte, count)
		vertices := make([]*pb.Vertex, count)
		for i := range vertices {
			var nonce [24]byte
			binary.BigEndian.PutUint64(nonce[:], uint64(start+i+1))
			at := issued
			if start+i == cfg.Receipt.MaxEntries-1 {
				at = at.Add(time.Minute)
			}
			id, err := mutationreceipt.NewID(policy.Epoch, at, nonce)
			if err != nil {
				t.Fatal(err)
			}
			receiptContext.OperationIds[i] = id.Bytes()
			vertices[i] = &pb.Vertex{Key: fmt.Sprintf("receipt-expiry-%d", start+i)}
			if start+i == 0 {
				first = id
			}
			last = id
		}
		if _, err := executor.PutVertices(t.Context(), &pb.PutVerticesRequest{
			Vertices: vertices, IfAbsent: true, ReceiptContext: receiptContext,
		}); err != nil {
			t.Fatal(err)
		}
	}

	view, err := runtime.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = view.Close() }()
	priorCut, err := readTarpReceiptCut(view.Snapshot, view.Generation)
	if err != nil {
		t.Fatal(err)
	}
	prior := tarpReceiptAdmission{gen: view.Generation, snap: view.Snapshot, policy: policy, highWater: priorCut.highWater}
	row, found, err := prior.Receipt(first)
	if err != nil || !found {
		t.Fatalf("original pinned receipt: %v, %v", found, err)
	}

	ids := []mutationreceipt.ID{first, last}
	err = executor.withCommittedView(func() error {
		obs, err := runtime.tarp.observeReceiptStatuses(t.Context(), runtime.receipt, ids, expires)
		if err != nil {
			return err
		}
		if obs[0].Status != mutationreceipt.NoLongerProvable || obs[1].Status != mutationreceipt.Confirmed {
			t.Fatalf("status at expiry boundary: %+v", obs)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	published, err := executor.GetReceiptStatuses(t.Context(), &pb.GetReceiptStatusesRequest{
		OperationIds: [][]byte{first.Bytes(), last.Bytes()},
	})
	statuses := published.GetStatuses()
	if err != nil || len(statuses) != 2 ||
		statuses[0].GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_NO_LONGER_PROVABLE ||
		statuses[0].GetReceipt() != nil ||
		statuses[1].GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED {
		t.Fatalf("public status while expired rows are present: %v, %v", published, err)
	}

	checkCurrent := func(rt *ServingRuntime, wantPhysical uint64, checkSnapshot bool) {
		t.Helper()
		err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
			cut, err := readTarpReceiptCut(view.Snapshot, view.Generation)
			if err != nil {
				return err
			}
			if cut.highWater != expires.UnixMilli() || cut.count != wantPhysical {
				t.Fatalf("physical entries and clock: %d, %d, want %d, %d", cut.count, cut.highWater, wantPhysical, expires.UnixMilli())
			}
			reader := tarpReceiptAdmission{gen: view.Generation, snap: view.Snapshot, policy: policy, highWater: cut.highWater}
			live, found, err := reader.Receipt(last)
			if err != nil || !found {
				t.Fatalf("last live row: %+v, %t, %v", live, found, err)
			}
			// Use the borrowed view here so tests cannot introduce another lock
			// order through ReceiptStats and obscure an ownership regression.
			var stats mutationreceipt.Stats
			if err := receiptUsageOnView(t.Context(), view, cut, policy, &stats); err != nil {
				return err
			}
			if stats.Entries != 1 || stats.Bytes != live.LogicalBytes() ||
				stats.OldestDeadlineMillis != expires.Add(time.Minute).UnixMilli() {
				t.Fatalf("logical usage across expiry debt: %+v", stats)
			}
			if checkSnapshot {
				table, err := openTarpReceiptTable(t.Context(), view.Generation, view.Snapshot, policy, false)
				if err != nil {
					return err
				}
				active, _, err := table.capture(t.Context())
				if err != nil || len(active.Receipts) != 1 || active.Receipts[0].ID != last ||
					!bytes.Equal(active.Receipts[0].Result, live.Result) {
					t.Fatalf("Snapshot active evidence: %+v, %v", active, err)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	checkCurrent(runtime, uint64(cfg.Receipt.MaxEntries), true)

	release, err := runtime.receipt.operationAdmission.acquireExclusive(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	err = executor.pruneReceiptMaintenanceTurn(t.Context())
	release()
	if err != nil {
		t.Fatal(err)
	}
	checkCurrent(runtime, uint64(cfg.Receipt.MaxEntries), false)
	if err := executor.pruneReceiptMaintenanceTurn(t.Context()); err != nil {
		t.Fatal(err)
	}
	checkCurrent(runtime, 2, true)
	rowAfter, found, err := prior.Receipt(first)
	if err != nil || !found || !bytes.Equal(rowAfter.Result, row.Result) {
		t.Fatalf("maintenance invalidated original pin: %+v, %t, %v", rowAfter, found, err)
	}
	if err := errors.Join(view.Close(), runtime.Close()); err != nil {
		t.Fatal(err)
	}
	if err := executor.pruneReceiptMaintenanceTurn(t.Context()); !errors.Is(err, tarp.ErrClosed) {
		t.Fatalf("closed runtime accepted maintenance: %v", err)
	}
	if _, err := executor.GetReceiptStatuses(t.Context(), &pb.GetReceiptStatusesRequest{
		OperationIds: [][]byte{first.Bytes()},
	}); connect.CodeOf(err) != connect.CodeFailedPrecondition || !errors.Is(err, errReceiptsDisabled) {
		t.Fatalf("closed runtime answered Receipt status: %v", err)
	}
	if closed, err := runtime.GraphStore().Read(); err == nil {
		_ = closed.Close()
		t.Fatal("runtime Close did not release its DB")
	}

	reopened, err := OpenReceiptDatabase(t.Context(), cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := reopened.Close(); err != nil {
			t.Error(err)
		}
	})
	checkCurrent(reopened, 2, true)
	if err := reopened.Executor().pruneReceiptMaintenanceTurn(t.Context()); err != nil {
		t.Fatal(err)
	}
	checkCurrent(reopened, 1, true)
	if err := reopened.Executor().pruneReceiptMaintenanceTurn(t.Context()); err != nil {
		t.Fatal(err)
	}
	checkCurrent(reopened, 1, false)
}

func TestTarpRetiredReceiptMaintenanceReclaimsBoundedEvidence(t *testing.T) {
	ctx := t.Context()
	config := baselineRuntimeTestConfig(filepath.Join(t.TempDir(), "graph.db"))
	config.Receipt.Retention = 3 * time.Hour
	config.Receipt.MaxEntries = tarpReceiptPruneRows + 8
	image := newReceiptBaselineTestImage(t, config)
	issued := image.capture.Receipts.ClockHighWater()
	live, liveID := mustRetiredCatalogSnapshot(t, config.Receipt, issued.UnixMilli(), 0x41)
	older := issued.Add(-time.Minute)
	retired, _ := mustRetiredCatalogSnapshot(t, config.Receipt, older.UnixMilli(), 0x42)
	member := &retired.Epochs[0]
	seed := member.State.Receipts[0]
	member.State.ClockHighWaterMillis = issued.UnixMilli()
	member.State.Receipts = make([]mutationreceipt.Receipt, tarpReceiptPruneRows+1)
	for i := range member.State.Receipts {
		var nonce [24]byte
		binary.BigEndian.PutUint64(nonce[:], uint64(i+1))
		row := seed
		id, err := mutationreceipt.NewID(member.Policy.Epoch, older, nonce)
		if err != nil {
			t.Fatal(err)
		}
		row.ID = id
		copy(row.Group[:], nonce[:])
		member.State.Receipts[i] = row
	}
	first := member.State.Receipts[0]
	last := member.State.Receipts[len(member.State.Receipts)-1]
	liveReceipt := live.Epochs[0].State.Receipts[0]
	live.Epochs = append(live.Epochs, *member)
	setReceiptBaselineTestRetired(&image, live)
	config.BaselineCodec = image.codec
	runtime, executor, _ := newActivatedReceiptServiceWithConfig(t, config)
	if err := executor.InstallReceiptBaseline(ctx, image.capture); err != nil {
		t.Fatal(err)
	}
	before, err := runtime.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = before.Close() }()
	want, err := runtime.TarpBackupWitness(before.Snapshot, before.Generation)
	if err != nil {
		t.Fatal(err)
	}
	status, found, err := lookupTestActiveReceipt(runtime, first.ID, issued)
	if err != nil || status != mutationreceipt.Confirmed || !sameReceiptWALDecision(found, first) {
		t.Fatalf("retired Original before expiry = %+v/%v, %v", found, status, err)
	}
	read := func(rt *ServingRuntime) TarpBackupWitness {
		t.Helper()
		var witness TarpBackupWitness
		if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
			var err error
			witness, err = rt.TarpBackupWitness(view.Snapshot, view.Generation)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return witness
	}
	expires := time.UnixMilli(first.DeadlineMillis)
	statuses := func(rt *ServingRuntime, expectedLive bool) {
		t.Helper()
		got, err := observeTestActiveReceipts(rt, []mutationreceipt.ID{first.ID, last.ID, liveID}, issued)
		if err != nil || len(got) != 3 || got[0].Status != mutationreceipt.NoLongerProvable || got[1].Status != mutationreceipt.NoLongerProvable {
			t.Fatalf("expired retired statuses after clock rollback = %+v, %v", got, err)
		}
		if expectedLive && (got[2].Status != mutationreceipt.Confirmed || !sameReceiptWALDecision(got[2].Receipt, liveReceipt)) ||
			!expectedLive && got[2].Status != mutationreceipt.NoLongerProvable {
			t.Fatalf("other retired status = %+v", got[2])
		}
	}
	if _, _, err := runtime.receipt.store.ObserveMany(nil, expires); err != nil {
		t.Fatal(err)
	}
	statuses(runtime, true)
	for turn, count := range []uint64{uint64(len(member.State.Receipts)) + 3, 4, 4, 4, 2} {
		if err := executor.pruneReceiptMaintenanceTurn(ctx); err != nil {
			t.Fatalf("turn %d: %v", turn, err)
		}
		got := read(runtime)
		if got.ReceiptRetiredCount != count || got.ReceiptHighWaterMillis != expires.UnixMilli() {
			t.Fatalf("turn %d retired count/clock = %d/%d, want %d/%d", turn, got.ReceiptRetiredCount, got.ReceiptHighWaterMillis, count, expires.UnixMilli())
		}
		got.ReceiptRetiredCount, got.ReceiptRetiredDigest, got.ReceiptHighWaterMillis = want.ReceiptRetiredCount, want.ReceiptRetiredDigest, want.ReceiptHighWaterMillis
		if got != want {
			t.Fatal("retired maintenance changed the selected generation, Receipt policy/baseline or Origin/Original/Relay evidence")
		}
	}
	statuses(runtime, true)
	captured := mustReadDurableRetiredState(t, runtime)
	if len(captured.Epochs) != 1 || captured.Epochs[0].Policy != live.Epochs[0].Policy {
		t.Fatalf("retired capture after removing empty policy = %+v", captured)
	}
	old, err := openTarpReceiptTable(ctx, before.Generation, before.Snapshot, config.Receipt, false)
	if err != nil {
		t.Fatal(err)
	}
	_, pinned, err := old.capture(ctx)
	if err != nil || len(pinned.Epochs) != 2 || len(pinned.Epochs[1].State.Receipts) != len(member.State.Receipts) ||
		!sameReceiptWALDecision(pinned.Epochs[1].State.Receipts[0], first) {
		t.Fatalf("retired maintenance lost Original on an old pin: %v", err)
	}
	requestContext := publicReceiptContext(t, runtime, 0x80, 1)
	requestContext.OperationIds[0] = first.ID.Bytes()
	request := &pb.PutVerticesRequest{Vertices: []*pb.Vertex{{Key: "expired-retired-retry"}}, IfAbsent: true, ReceiptContext: requestContext}
	prior := read(runtime)
	if reply, err := executor.PutVertices(ctx, request); reply != nil || connect.CodeOf(err) != connect.CodeFailedPrecondition || read(runtime) != prior {
		t.Fatalf("retired ID became executable after reclamation: %v, %v", reply, err)
	}
	if _, _, err := runtime.receipt.store.ObserveMany(nil, time.UnixMilli(liveReceipt.DeadlineMillis)); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := executor.pruneReceiptMaintenanceTurn(ctx); err != nil {
			t.Fatal(err)
		}
	}
	settled := read(runtime)
	if settled.ReceiptRetiredCount != 0 || settled.ReceiptRetiredDigest != ([sha256.Size]byte{}) {
		t.Fatalf("empty retired catalog = %d/%x", settled.ReceiptRetiredCount, settled.ReceiptRetiredDigest)
	}
	if err := errors.Join(before.Close(), runtime.Close()); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenReceiptDatabase(ctx, config, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	if got := read(reopened); got != settled {
		t.Fatal("cold reopen changed the settled Receipt or Graph witness")
	}
	statuses(reopened, false)
}

func TestTarpReceiptWriterDrainsDebtBeforeCapacity(t *testing.T) {
	for _, peer := range []bool{false, true} {
		name := "local"
		if peer {
			name = "peer"
		}
		t.Run(name, func(t *testing.T) {
			rt, executor, _ := newActivatedReceiptService(t, 1)
			issued := time.Now().Add(-3 * time.Minute).Truncate(time.Millisecond)
			expires := issued.Add(rt.receipt.policy.Retention)
			oldID := receiptOperationID(t, rt.receipt.epoch, issued, 0x41)
			old := publicReceiptContext(t, rt, 0x41, 1)
			old.OperationIds[0] = oldID.Bytes()
			if _, err := executor.PutVertices(t.Context(), &pb.PutVerticesRequest{
				Vertices: []*pb.Vertex{{Key: "old"}}, IfAbsent: true, ReceiptContext: old,
			}); err != nil {
				t.Fatal(err)
			}
			if _, _, err := rt.receipt.store.ObserveMany(nil, expires); err != nil {
				t.Fatal(err)
			}
			if rt.ReceiptStats().Entries != 0 {
				t.Fatal("expired row still consumes logical capacity")
			}
			confirmPhysical := func(expected mutationreceipt.ID) {
				t.Helper()
				err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
					cut, err := readTarpReceiptCut(view.Snapshot, view.Generation)
					if err != nil {
						return err
					}
					_, err = view.Snapshot.Get(append(tarpServiceKey(view.Generation, tarpReceiptRow), expected[:]...))
					if cut.count != 1 || err != nil {
						t.Fatalf("physical ledger has %d rows, expected %x: %v", cut.count, expected, err)
					}
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			confirmPhysical(oldID)
			newID := receiptOperationID(t, rt.receipt.epoch, expires.Add(-time.Second), 0x42)
			sender := executor
			origin := rt
			if peer {
				cfg := durableRuntimeTestConfig(t.TempDir() + "/origin.db")
				cfg.NodeID = hlc.NodeID{0x44}
				cfg.Receipt.MaxEntries = 1
				cfg.Receipt.ClockHighWater = expires
				origin, sender, _ = newActivatedReceiptServiceWithConfig(t, cfg)
			}
			replacement := publicReceiptContext(t, origin, 0x42, 1)
			replacement.OperationIds[0] = newID.Bytes()
			if _, err := sender.PutVertices(t.Context(), &pb.PutVerticesRequest{
				Vertices: []*pb.Vertex{{Key: "new"}}, IfAbsent: true, ReceiptContext: replacement,
			}); err != nil {
				t.Fatalf("writer refused the only available slot: %v", err)
			}
			if peer {
				envelope := mustRetainedPayloads(t, origin.log)[0].Op.(*vertexPutReceiptEnvelope)
				wire, err := envelope.ReplicationMutation()
				if err != nil {
					t.Fatal(err)
				}
				if err := executor.ApplyMutation(t.Context(), wire); err != nil {
					t.Fatalf("peer writer refused the only available slot: %v", err)
				}
			}
			confirmPhysical(newID)
			additional := publicReceiptContext(t, rt, 0x43, 1)
			additional.OperationIds[0] = receiptOperationID(t, rt.receipt.epoch, expires, 0x43).Bytes()
			if _, err := executor.PutVertices(t.Context(), &pb.PutVerticesRequest{
				Vertices: []*pb.Vertex{{Key: "over-capacity"}}, IfAbsent: true, ReceiptContext: additional,
			}); connect.CodeOf(err) != connect.CodeResourceExhausted {
				t.Fatalf("writer exceeded physical capacity: %v", err)
			}
		})
	}
}

func TestTarpReceiptWriterPrunesOnlyByteDeficit(t *testing.T) {
	cfg := durableRuntimeTestConfig(t.TempDir() + "/graph.db")
	// The requests below all use five-byte keys and one-byte Put outcomes.
	resource, err := receiptResourceIdentity(cfg.NamespaceFormat, "old-a", "")
	if err != nil {
		t.Fatal(err)
	}
	cost := (mutationreceipt.Receipt{
		Intent: mutationreceipt.Intent{Kind: mutationreceipt.PutVertex, Resource: resource},
		Result: []byte{1},
	}).LogicalBytes()
	cfg.Receipt.MaxEntries = 8
	cfg.Receipt.MaxBytes = 4 * cost
	runtime, executor, _ := newActivatedReceiptServiceWithConfig(t, cfg)
	issued := cfg.Now.Add(-3 * time.Minute).Truncate(time.Millisecond)
	expires := issued.Add(runtime.receipt.policy.Retention)
	old := receiptExpiryPutRequest(t, runtime, 1, issued, []string{"old-a", "old-b", "old-c"})
	if _, err := executor.PutVertices(t.Context(), old); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runtime.receipt.store.ObserveMany(nil, expires); err != nil {
		t.Fatal(err)
	}

	checkDebt := func(wantOldFrom int, entries uint64) {
		t.Helper()
		err := runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
			cut, err := readTarpReceiptCut(view.Snapshot, view.Generation)
			if err != nil {
				return err
			}
			if cut.count != entries || cut.bytes != entries*cost {
				t.Fatalf("physical usage = (%d, %d), want (%d, %d)", cut.count, cut.bytes, entries, entries*cost)
			}
			for i, id := range old.GetReceiptContext().GetOperationIds() {
				_, err := view.Snapshot.Get(append(tarpServiceKey(view.Generation, tarpReceiptRow), id...))
				if i < wantOldFrom {
					if !errors.Is(err, tarp.ErrNotFound) {
						t.Fatalf("expired row %d was not pruned: %v", i, err)
					}
				} else if err != nil {
					t.Fatalf("unneeded expiry credit pruned row %d: %v", i, err)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	checkDebt(0, 3)

	// Reuse the expired group's binding with a different size while all
	// earlier members still exist. Physical capacity has room for this row.
	first := receiptExpiryPutRequest(t, runtime, 1, expires, []string{"new-a"})
	result, err := executor.PutVertices(t.Context(), first)
	if err != nil || len(result.GetOutcomes()) != 1 || result.GetOutcomes()[0] != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
		t.Fatalf("no-pressure write: %v, %v", result, err)
	}
	checkDebt(0, 4)
	if replay, err := executor.PutVertices(t.Context(), first); err != nil ||
		len(replay.GetOutcomes()) != 1 || replay.GetOutcomes()[0] != result.GetOutcomes()[0] {
		t.Fatalf("exact duplicate with physical debt: %v, %v", replay, err)
	}
	checkDebt(0, 4)

	second := receiptExpiryPutRequest(t, runtime, 2, expires, []string{"new-b"})
	if _, err := executor.PutVertices(t.Context(), second); err != nil {
		t.Fatal(err)
	}
	checkDebt(1, 4)

	over := receiptExpiryPutRequest(t, runtime, 3, expires, []string{"new-c", "new-d", "new-e"})
	if _, err := executor.PutVertices(t.Context(), over); connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatalf("write exceeded authenticated logical capacity: %v", err)
	}
	checkDebt(1, 4)
	if got := runtime.ReceiptStats(); got.Entries != 2 || got.Bytes != 2*cost || got.LocalAdmissionRejects != 1 {
		t.Fatalf("logical bytes and admission counters: %+v", got)
	}
	if tip, _ := runtime.log.LastSeq(); tip != 3 {
		t.Fatalf("duplicate or rejected request acquired a WAL position: %d", tip)
	}
}

func TestTarpReceiptWriterAcceptsConfiguredMaximumAcrossPruneTurns(t *testing.T) {
	const entries = tarpReceiptPruneRows + 1
	cfg := durableRuntimeTestConfig(t.TempDir() + "/graph.db")
	cfg.Receipt.MaxEntries = entries
	runtime, executor, _ := newActivatedReceiptServiceWithConfig(t, cfg)
	issued := cfg.Now.Add(-3 * time.Minute).Truncate(time.Millisecond)
	expires := issued.Add(runtime.receipt.policy.Retention)

	oldKeys, newKeys := make([]string, entries), make([]string, entries)
	for i := range oldKeys {
		oldKeys[i] = fmt.Sprintf("max-old-%03d", i)
		newKeys[i] = fmt.Sprintf("max-new-%03d", i)
	}
	old := receiptExpiryPutRequest(t, runtime, 1, issued, oldKeys)
	if _, err := executor.PutVertices(t.Context(), old); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runtime.receipt.store.ObserveMany(nil, expires); err != nil {
		t.Fatal(err)
	}
	prior, err := runtime.GraphStore().Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := prior.Close(); err != nil {
			t.Error(err)
		}
	})

	newBatch := receiptExpiryPutRequest(t, runtime, 2, expires, newKeys)
	response, err := executor.PutVertices(t.Context(), newBatch)
	if err != nil || len(response.GetOutcomes()) != entries {
		t.Fatalf("maximum batch at the configured entry cap: %d, %v", len(response.GetOutcomes()), err)
	}
	status, err := executor.GetReceiptStatuses(t.Context(), &pb.GetReceiptStatusesRequest{
		OperationIds: newBatch.GetReceiptContext().GetOperationIds(),
	})
	if err != nil || len(status.GetStatuses()) != entries {
		t.Fatalf("maximum batch status: %d, %v", len(status.GetStatuses()), err)
	}
	for i, observed := range status.GetStatuses() {
		if observed.GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED ||
			observed.GetReceipt().GetOriginalResult().GetPutVertexOutcome() != response.GetOutcomes()[i] {
			t.Fatalf("maximum batch result %d did not publish intact: %v", i, observed)
		}
	}
	err = runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		cut, err := readTarpReceiptCut(view.Snapshot, view.Generation)
		if err != nil {
			return err
		}
		if cut.count != entries {
			t.Fatalf("physical usage after exact count repayment = %d", cut.count)
		}
		id := old.GetReceiptContext().GetOperationIds()[entries-1]
		key := append(tarpServiceKey(view.Generation, tarpReceiptRow), id...)
		if _, err := view.Snapshot.Get(key); !errors.Is(err, tarp.ErrNotFound) {
			t.Fatalf("second prune turn did not retire the last old row: %v", err)
		}
		_, err = prior.Snapshot.Get(append(tarpServiceKey(prior.Generation, tarpReceiptRow), id...))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if tip, _ := runtime.log.LastSeq(); tip != 2 {
		t.Fatalf("maximal replacement did not publish as one WAL operation: %d", tip)
	}
}

func TestTarpReceiptPruneDefersWideLookahead(t *testing.T) {
	ctx := t.Context()
	cfg := certifiedReceiptOrdinaryAddConfig(t.TempDir())
	cfg.Receipt.MaxBytes = 8 << 20
	wide := strings.Repeat("w", tarpReceiptPruneBytes)

	seedDB, err := graphstore.Open(ctx, cfg.Path, cfg.NodeID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = seedDB.Close() })
	graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](cfg.DefaultTTL)
	if err := cfg.ConfigureGraph(graph); err != nil {
		t.Fatal(err)
	}
	stage, err := RestoreNamespacedReceiptStorage(ctx, graph, seedDB)
	if err != nil {
		t.Fatal(err)
	}
	seed, err := NewTarpReceiptServingRuntime(ctx, graph, seedDB, stage, cfg, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = seed.Close() })
	executor, replication := seed.Executor().WithTombstoneTTL(time.Hour), seed.Replication()
	if _, err := executor.BootstrapRequestPolicy(RequestValidationLimits{MaxKeyLen: len(wide)}); err != nil {
		t.Fatal(err)
	}
	if err := seed.CertifyInstallationWithReplicationSendLimit(executor, replication, 16<<20); err != nil {
		t.Fatal(err)
	}
	if err := seed.CertifyReceiptBackup(executor, replication); err != nil {
		t.Fatal(err)
	}
	if err := seed.ActivatePublicReceipts(executor, replication); err != nil {
		t.Fatal(err)
	}
	issued := cfg.Now.Add(-time.Minute).Truncate(time.Millisecond)
	expires := issued.Add(cfg.Receipt.Retention)
	receiptContext := publicReceiptContext(t, seed, 1, 3)
	for i := range receiptContext.OperationIds {
		receiptContext.OperationIds[i] = receiptOperationID(t, seed.receipt.epoch, issued, byte(i+1)).Bytes()
	}
	request := &pb.DeleteVerticesRequest{Keys: []string{"control", "narrow", wide}, ReceiptContext: receiptContext}
	if result, err := executor.Public().DeleteVertices(ctx, request); err != nil ||
		!slices.Equal(result.GetExisted(), []bool{false, false, false}) {
		t.Fatalf("write legal namespaced receipts: %v/%v", result, err)
	}
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}

	runtime, _ := reopenCertifiedReceiptOrdinaryAddRuntime(t, cfg, 0)
	db := runtime.GraphStore()
	pin, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pin.Close() })
	key := func(gen uint64, i int) []byte {
		return append(tarpServiceKey(gen, tarpReceiptRow), request.GetReceiptContext().GetOperationIds()[i]...)
	}
	var original [3][]byte
	for i := range original {
		original[i], err = pin.Snapshot.Get(key(pin.Generation, i))
		if err != nil {
			t.Fatal(err)
		}
	}
	narrow, wideRaw := original[1], original[2]
	if len(narrow) == 0 || len(narrow) > tarpReceiptPruneBytes || len(wideRaw) <= tarpReceiptPruneBytes {
		t.Fatalf("stored rows do not exercise the soft boundary: narrow=%d wide=%d", len(narrow), len(wideRaw))
	}
	wideHash := sha256.Sum256(wideRaw)
	row, err := decodeTarpReceipt(wideRaw, request.GetReceiptContext().GetOperationIds()[2])
	if err != nil || row.Resource.Key != wide || row.DeadlineMillis != expires.UnixMilli() {
		t.Fatalf("wide row does not bind the original legal resource and deadline: %v", err)
	}
	wideCost := row.LogicalBytes()
	if _, _, err := runtime.receipt.store.ObserveMany(nil, expires); err != nil {
		t.Fatal(err)
	}
	valueLookups := func() uint64 {
		cache := db.StorageObservation().Engine.ValueCache
		return cache.Hits + cache.Misses
	}
	prune := func(limit *receiptPhysicalLimit, wantMore bool) uint64 {
		t.Helper()
		before := valueLookups()
		if more, err := runtime.tarp.pruneExpiredReceiptTurn(ctx, runtime.receipt, expires.UnixMilli(), limit); err != nil || more != wantMore {
			t.Fatalf("prune more=%t, err=%v, want more=%t", more, err, wantMore)
		}
		return valueLookups() - before
	}
	// Both turns delete one member of the same group and deadline. The second
	// may fetch one extra value to check its width, but must leave it unpruned.
	controlLookups := prune(&receiptPhysicalLimit{entries: 2, bytes: cfg.Receipt.MaxBytes}, false)
	if got := prune(nil, true); got > controlLookups+1 {
		t.Errorf("prune with wide lookahead did %d value lookups, exact-stop control did %d", got, controlLookups)
	}
	checkCut := func(wantCount, wantCost uint64, wantDigest [sha256.Size]byte, widePresent bool) {
		t.Helper()
		err := db.WithReadView(func(view *graphstore.ReadView) error {
			cut, err := readTarpReceiptCut(view.Snapshot, view.Generation)
			if err != nil {
				return err
			}
			if cut.count != wantCount || cut.bytes != wantCost || cut.digest != wantDigest {
				t.Fatalf("physical Receipt witness = (%d, %d, %x), want (%d, %d, %x)",
					cut.count, cut.bytes, cut.digest, wantCount, wantCost, wantDigest)
			}
			for i := 0; i < 2; i++ {
				if _, err := view.Snapshot.Get(key(view.Generation, i)); !errors.Is(err, tarp.ErrNotFound) {
					t.Fatalf("narrow Receipt %d was not pruned: %v", i, err)
				}
			}
			raw, err := view.Snapshot.Get(key(view.Generation, 2))
			if widePresent {
				if err != nil || sha256.Sum256(raw) != wideHash {
					t.Fatalf("prune changed the deferred Receipt: %v", err)
				}
			} else if !errors.Is(err, tarp.ErrNotFound) {
				t.Fatalf("next turn did not prune the first wide Receipt: %v", err)
			}
			return verifyTarpReceiptDeadlines(ctx, view.Generation, view.Snapshot, runtime.receipt.policy, cut, nil)
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	checkCut(1, wideCost, wideHash, true)
	prune(nil, false)
	checkCut(0, 0, [sha256.Size]byte{}, false)
	for i, want := range original {
		raw, err := pin.Snapshot.Get(key(pin.Generation, i))
		if err != nil || !bytes.Equal(raw, want) {
			t.Fatalf("prune changed original pin row %d: %v", i, err)
		}
	}
	if tip, _ := runtime.log.LastSeq(); tip != 1 {
		t.Fatalf("prune acquired another relay position: %d", tip)
	}
	t.Logf("physical receipt widths: accepted %d, deferred %d with %d bytes left", len(narrow), len(wideRaw), tarpReceiptPruneBytes-len(narrow))
}

func receiptExpiryPutRequest(t *testing.T, rt *ServingRuntime, group byte, issued time.Time, keys []string) *pb.PutVerticesRequest {
	t.Helper()
	receiptContext := publicReceiptContext(t, rt, group, 1)
	receiptContext.OperationIds = make([][]byte, len(keys))
	vertices := make([]*pb.Vertex, len(keys))
	for i, key := range keys {
		nonce := [24]byte{group}
		binary.BigEndian.PutUint64(nonce[1:], uint64(i+1))
		id, err := mutationreceipt.NewID(rt.receipt.epoch, issued, nonce)
		if err != nil {
			t.Fatal(err)
		}
		receiptContext.OperationIds[i] = id.Bytes()
		vertices[i] = &pb.Vertex{Key: key}
	}
	return &pb.PutVerticesRequest{Vertices: vertices, IfAbsent: true, ReceiptContext: receiptContext}
}
