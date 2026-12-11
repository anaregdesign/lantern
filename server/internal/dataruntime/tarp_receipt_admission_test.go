package dataruntime

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/dataruntime/internal/receiptdeadline"
	"github.com/anaregdesign/tarp"
)

func TestTarpReceiptRejectsTwoLiveContributionOwners(t *testing.T) {
	runtime, primary, _ := newActivatedReceiptService(t, 8)
	request := publicReceiptEdgeAddRequest(t, runtime, 0x66, &pb.Edge{Tail: "tail", Head: "head", Weight: 1})
	if _, err := primary.AddEdges(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	meta, ok := receiptWALEnvelopeInfo(mustRetainedPayloads(t, runtime.log)[0].Op)
	if !ok || len(meta.receipts) != 1 {
		t.Fatalf("original receipt metadata = %+v", meta)
	}
	duplicate := meta.receipts[0]
	duplicate.Group[0] ^= 1
	policy := runtime.receipt.policy
	db := runtime.GraphStore()
	if err := db.UpdateRows(t.Context(), func(gen uint64, snap *tarp.Snapshot, writer graphstore.Writer) error {
		cut, err := readTarpReceiptCut(snap, gen)
		if err != nil {
			return err
		}
		prior := cut.deadlineWitness()
		issued := time.UnixMilli(cut.highWater)
		duplicate.ID = receiptOperationID(t, policy.Epoch, issued, 0x61)
		duplicate.DeadlineMillis = issued.Add(policy.Retention).UnixMilli()
		raw, err := encodeTarpReceipt(duplicate)
		if err != nil {
			return err
		}
		digest := sha256.Sum256(raw)
		if err := cut.addActiveReceipt(policy, duplicate, digest); err != nil {
			return err
		}
		// Inject two individually complete owners and an exact manifest.
		// The only inconsistency is overlap in the live Contribution binding.
		writer.Put(append(tarpServiceKey(gen, tarpReceiptRow), duplicate.ID[:]...), raw)
		putTarpReceiptBindings(writer, gen, duplicate)
		head := tarpReceiptGroupState{count: 1, members: 1, bornAfter: cut.highWater, latest: duplicate.ID}
		writer.Put(receiptGroupKey(gen, duplicate.Group), head.encode())
		effects := []receiptdeadline.Effect{{Entry: receiptDeadlineEntry(duplicate, digest)}}
		if err := stageTarpReceiptDeadlineEffects(t.Context(), gen, snap, writer, prior, &cut, effects); err != nil {
			return err
		}
		writer.Put(tarpServiceKey(gen, tarpReceiptManifest), cut.encode())
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		cut, err := readTarpReceiptCut(view.Snapshot, view.Generation)
		if err != nil {
			return err
		}
		reader := tarpReceiptAdmission{gen: view.Generation, snap: view.Snapshot, policy: policy, highWater: cut.highWater}
		if _, found, err := reader.Contribution(duplicate.ContribID); !errors.Is(err, errTarpReceiptIndex) || found {
			t.Fatalf("point read chose a live owner: %t, %v", found, err)
		}
		if _, err := readTarpReceiptStartupState(t.Context(), runtime.GraphStore(), view.Snapshot, view.Generation, policy, runtime.receipt.retiredSpoolPath, false); !errors.Is(err, errTarpReceiptIndex) {
			t.Fatalf("Full reopen certification accepted overlapping owners: %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestTarpReceiptReusesExpiredBindingsBeforePruning(t *testing.T) {
	config := durableRuntimeTestConfig(t.TempDir() + "/graph.db")
	runtime, primary, _ := newActivatedReceiptServiceWithConfig(t, config)
	policy := runtime.receipt.policy
	issued := time.Now().Add(-3 * time.Minute).Truncate(time.Millisecond)
	firstID := receiptOperationID(t, policy.Epoch, issued, 0x31)
	secondID := receiptOperationID(t, policy.Epoch, issued.Add(time.Minute), 0x32)
	request := publicReceiptEdgeAddRequest(t, runtime, 0x39,
		&pb.Edge{Tail: "first", Head: "head", Weight: 1},
		&pb.Edge{Tail: "second", Head: "head", Weight: 2})
	request.ReceiptContext.OperationIds = [][]byte{firstID.Bytes(), secondID.Bytes()}
	if _, err := primary.AddEdges(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	meta, ok := receiptWALEnvelopeInfo(mustRetainedPayloads(t, runtime.log)[0].Op)
	if !ok || len(meta.receipts) != 2 {
		t.Fatalf("original receipt metadata = %+v", meta)
	}
	oldFirst, oldSecond := meta.receipts[0], meta.receipts[1]
	db := runtime.GraphStore()
	prior, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = prior.Close() }()
	readCut := func(view *graphstore.ReadView) (tarpReceiptCut, tarpReceiptAdmission) {
		t.Helper()
		cut, err := readTarpReceiptCut(view.Snapshot, view.Generation)
		if err != nil {
			t.Fatal(err)
		}
		return cut, tarpReceiptAdmission{gen: view.Generation, snap: view.Snapshot, policy: policy, highWater: cut.highWater}
	}
	advancePhysicalCut := func(ms int64) {
		t.Helper()
		// Reproduce a committed high-water advance with outstanding physical
		// debt. Normal serving still finishes pruning before it admits work.
		if err := db.Update(func(gen uint64, snap *tarp.Snapshot, batch *tarp.WriteBatch) error {
			cut, err := readTarpReceiptCut(snap, gen)
			if err != nil {
				return err
			}
			cut.highWater = ms
			batch.Put(tarpServiceKey(gen, tarpReceiptManifest), cut.encode())
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}

	advancePhysicalCut(oldFirst.DeadlineMillis)
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		cut, reader := readCut(view)
		if cut.count != 2 {
			t.Fatalf("test unexpectedly pruned %d committed rows", cut.count)
		}
		if count, found, err := reader.Group(oldFirst.Group); err != nil || !found || count != 2 {
			t.Fatalf("partially expired group = %d, %t, %v", count, found, err)
		}
		if _, found, err := reader.GroupPosition(oldFirst.Group, oldFirst.Index); err != nil || found {
			t.Fatalf("expired group position = %t, %v", found, err)
		}
		if _, found, err := reader.Contribution(oldFirst.ContribID); err != nil || found {
			t.Fatalf("expired contribution = %t, %v", found, err)
		}
		if id, found, err := reader.Contribution(oldSecond.ContribID); err != nil || !found || id != oldSecond.ID {
			t.Fatalf("still-live contribution = %x, %t, %v", id, found, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	reuseAt := time.UnixMilli(oldSecond.DeadlineMillis)
	advancePhysicalCut(reuseAt.UnixMilli())
	replacement := oldFirst
	replacement.ID = receiptOperationID(t, policy.Epoch, reuseAt, 0x52)
	replacement.Count = 1
	replacement.DeadlineMillis = reuseAt.Add(policy.Retention).UnixMilli()
	replacement.Result = []byte{0x40, 0xa0, 0, 0}
	replacement.Digest[0] ^= 1
	meta.receipts = []mutationreceipt.Receipt{replacement}

	admissionStoreConfig := policy
	admissionStoreConfig.ClockHighWater = reuseAt
	store, err := mutationreceipt.NewExternalAdmissionStore(admissionStoreConfig, func(int64) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	local, err := store.Begin(reuseAt)
	if err != nil {
		t.Fatal(err)
	}
	defer local.Abort()
	if err := runtime.tarp.withReceiptAdmissionCut(t.Context(), runtime.receipt, reuseAt.UnixMilli(), func(cut mutationreceipt.AdmissionCut) error {
		class, _, err := local.ClassifyFrom([]mutationreceipt.Intent{replacement.Intent}, cut)
		if err != nil || class != mutationreceipt.Fresh {
			t.Fatalf("local reuse before physical cleanup = %v, %v", class, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	local.Abort()

	peer, err := store.Begin(reuseAt)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Abort()
	if err := peer.PrepareCommittedFrom(meta.receipts, reuseAt.UnixMilli(), func(ms int64, use func(mutationreceipt.AdmissionCut) error) error {
		return runtime.tarp.withReceiptAdmissionCut(t.Context(), runtime.receipt, ms, use)
	}); err != nil {
		t.Fatalf("peer reuse before physical cleanup: %v", err)
	}
	peer.Abort()

	if err := db.UpdateRows(t.Context(), func(gen uint64, snap *tarp.Snapshot, writer graphstore.Writer) error {
		_, err := runtime.tarp.stageReceipts(gen, snap, writer, meta)
		return err
	}); err != nil {
		t.Fatalf("shared Receipt writer refused reuse: %v", err)
	}
	checkReplacement := func(view *graphstore.ReadView, wantPhysicalCount uint64) {
		t.Helper()
		cut, reader := readCut(view)
		if cut.count != wantPhysicalCount {
			t.Fatalf("physical count %d, want %d", cut.count, wantPhysicalCount)
		}
		if count, found, err := reader.Group(replacement.Group); err != nil || !found || count != 1 {
			t.Fatalf("reused group = %d, %t, %v", count, found, err)
		}
		if id, found, err := reader.GroupPosition(replacement.Group, replacement.Index); err != nil || !found || id != replacement.ID {
			t.Fatalf("reused position = %x, %t, %v", id, found, err)
		}
		if _, found, err := reader.GroupPosition(oldSecond.Group, oldSecond.Index); err != nil || found {
			t.Fatalf("old trailing position = %t, %v", found, err)
		}
		if id, found, err := reader.Contribution(replacement.ContribID); err != nil || !found || id != replacement.ID {
			t.Fatalf("reused contribution = %x, %t, %v", id, found, err)
		}
		if row, found, err := reader.Receipt(replacement.ID); err != nil || !found || !bytes.Equal(replacement.Result, row.Result) {
			t.Fatalf("original result of replacement = %x, %t, %v", row.Result, found, err)
		}
		if _, found, err := reader.Receipt(oldFirst.ID); err != nil || found {
			t.Fatalf("expired original returned from current cut = %t, %v", found, err)
		}
		if _, err := readTarpReceiptStartupState(t.Context(), runtime.GraphStore(), view.Snapshot, view.Generation, policy, runtime.receipt.retiredSpoolPath, false); err != nil {
			t.Fatalf("certify active physical and logical evidence: %v", err)
		}
		table, err := openTarpReceiptTable(t.Context(), view.Generation, view.Snapshot, policy, false)
		if err != nil {
			t.Fatal(err)
		}
		active, _, err := table.capture(t.Context())
		if err != nil || len(active.Receipts) != 1 || active.Receipts[0].ID != replacement.ID ||
			!bytes.Equal(active.Receipts[0].Result, replacement.Result) {
			t.Fatalf("Snapshot ledger contains ineligible evidence: %+v, %v", active, err)
		}
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		checkReplacement(view, 3)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	_, original := readCut(prior)
	if id, found, err := original.Contribution(oldFirst.ContribID); err != nil || !found || id != oldFirst.ID {
		t.Fatalf("original pin lost its owner: %x, %t, %v", id, found, err)
	}
	if row, found, err := original.Receipt(oldFirst.ID); err != nil || !found || !bytes.Equal(row.Result, oldFirst.Result) {
		t.Fatalf("original pin lost exact result bytes: %x, %t, %v", row.Result, found, err)
	}
	if err := errors.Join(prior.Close(), runtime.Close()); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenReceiptDatabase(t.Context(), config, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := reopened.Close(); err != nil {
			t.Error(err)
		}
	})
	if err := reopened.Executor().pruneReceiptMaintenanceTurn(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := reopened.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		checkReplacement(view, 1)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestStageTarpReceiptGroupsFoldsAcrossBatches(t *testing.T) {
	db, err := graphstore.Open(t.Context(), t.TempDir(), hlc.NodeID{0x41})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	target, err := db.BeginGeneration()
	if err != nil {
		t.Fatal(err)
	}
	defer target.Abort()
	batch := target.NewBatch(t.Context(), 128, 1<<20)
	const groups = 131
	issued := time.UnixMilli(1_800_000_000_000)
	epoch := mutationreceipt.Epoch{0x31}
	for _, index := range []uint32{1, 3} {
		for i := 1; i <= groups; i++ {
			id, err := mutationreceipt.NewID(epoch, issued, [24]byte{byte(i), byte(index)})
			if err != nil {
				t.Fatal(err)
			}
			row := mutationreceipt.Receipt{
				Intent:         mutationreceipt.Intent{ID: id, Group: mutationreceipt.GroupID{byte(i)}, Count: 4, Index: index, Kind: mutationreceipt.PutVertex},
				DeadlineMillis: issued.Add(time.Hour).UnixMilli(),
			}
			raw, err := encodeTarpReceipt(row)
			if err != nil {
				t.Fatal(err)
			}
			batch.Put(append(tarpServiceKey(batch.ID(), tarpReceiptRow), row.ID[:]...), raw)
			putTarpReceiptBindings(batch, batch.ID(), row)
		}
	}
	if err := batch.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := stageTarpReceiptGroups(t.Context(), target, issued.UnixMilli(), 2*groups); err != nil {
		t.Fatal(err)
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		admission := tarpReceiptAdmission{gen: batch.ID(), snap: view.Snapshot}
		for i := 1; i <= groups; i++ {
			group, found, err := admission.readGroup(mutationreceipt.GroupID{byte(i)})
			latest, idErr := mutationreceipt.NewID(epoch, issued, [24]byte{byte(i), 3})
			if err != nil || idErr != nil || !found || group != (tarpReceiptGroupState{count: 4, members: 2, bornAfter: issued.UnixMilli(), latest: latest}) {
				t.Fatalf("staged group %d = %+v/%t/%v", i, group, found, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := stageTarpReceiptGroups(t.Context(), target, issued.UnixMilli(), 2*groups+1); !errors.Is(err, errTarpReceiptIndex) {
		t.Fatalf("staged fewer group positions than original receipts: %v", err)
	}
}

func TestTarpLocalReceiptAdmissionUsesCertifiedDurableDecision(t *testing.T) {
	runtime, svc, _ := newActivatedReceiptService(t, 8)
	input := &pb.PutVerticesRequest{
		Vertices: []*pb.Vertex{{Key: "durable-admission", Value: &pb.Vertex_Nil{Nil: true}}},
		IfAbsent: true, ReceiptContext: publicReceiptContext(t, runtime, 0x61, 1),
	}
	first, err := svc.PutVertices(t.Context(), input)
	if err != nil || first.GetOutcomes()[0] != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
		t.Fatalf("first receipt = %v, %v", first, err)
	}
	id := input.GetReceiptContext().GetOperationIds()[0]
	receiptID, err := mutationreceipt.DecodeID(id)
	if err != nil {
		t.Fatal(err)
	}
	var group mutationreceipt.GroupID
	var certifiedCut tarpReceiptCut
	err = runtime.GraphStore().Update(func(gen uint64, view *tarp.Snapshot, batch *tarp.WriteBatch) error {
		cut, err := readTarpReceiptCut(view, gen)
		if err != nil {
			return err
		}
		key := append(tarpServiceKey(gen, tarpReceiptRow), id...)
		raw, err := view.Get(key)
		if err != nil {
			return err
		}
		row, err := decodeTarpReceipt(raw, id)
		if err != nil {
			return err
		}
		group = row.Group
		prior := cut.deadlineWitness()
		before := receiptDeadlineEntry(row, sha256.Sum256(raw))
		row.Result = []byte{byte(pb.PutOutcome_PUT_OUTCOME_EXPIRED)}
		replacement, err := encodeTarpReceipt(row)
		if err != nil {
			return err
		}
		cut.toggleRow(raw)
		cut.toggleRow(replacement)
		batch.Put(key, replacement)
		effects := []receiptdeadline.Effect{
			{Entry: before, Remove: true},
			{Entry: receiptDeadlineEntry(row, sha256.Sum256(replacement))},
		}
		if err := stageTarpReceiptDeadlineEffects(t.Context(), gen, view, batch, prior, &cut, effects); err != nil {
			return err
		}
		batch.Put(tarpServiceKey(gen, tarpReceiptManifest), cut.encode())
		certifiedCut = cut
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	replay, err := svc.PutVertices(t.Context(), input)
	if err != nil || replay.GetOutcomes()[0] != pb.PutOutcome_PUT_OUTCOME_EXPIRED {
		t.Fatalf("replay did not read durable proof: %v, %v", replay, err)
	}
	if err := runtime.GraphStore().Update(func(gen uint64, view *tarp.Snapshot, batch *tarp.WriteBatch) error {
		cut, err := readTarpReceiptCut(view, gen)
		if err != nil {
			return err
		}
		cut.bytes = runtime.receipt.policy.MaxBytes
		batch.Put(tarpServiceKey(gen, tarpReceiptManifest), cut.encode())
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	fresh := &pb.PutVerticesRequest{
		Vertices: []*pb.Vertex{{Key: "denied-by-durable-bytes", Value: &pb.Vertex_Nil{Nil: true}}},
		IfAbsent: true, ReceiptContext: publicReceiptContext(t, runtime, 0x62, 1),
	}
	if _, err := svc.PutVertices(t.Context(), fresh); !errors.Is(err, receiptdeadline.ErrProof) ||
		connect.CodeOf(err) != connect.CodeInternal {
		t.Fatalf("put accepted a manifest that disagreed with the deadline proof: %v", err)
	}
	if err := runtime.GraphStore().Update(func(gen uint64, view *tarp.Snapshot, batch *tarp.WriteBatch) error {
		cut, err := readTarpReceiptCut(view, gen)
		if err != nil {
			return err
		}
		certifiedCut.highWater = cut.highWater
		batch.Put(tarpServiceKey(gen, tarpReceiptManifest), certifiedCut.encode())
		batch.Delete(receiptGroupPositionKey(gen, group, 0, receiptID))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.PutVertices(t.Context(), input); connect.CodeOf(err) != connect.CodeInternal {
		t.Fatalf("replay with missing durable group position = %v", err)
	}
	if seq, found := runtime.log.LastSeq(); !found || seq != 1 {
		t.Fatalf("replay or rejected admission advanced the relay: %d, %t", seq, found)
	}
}

func TestTarpPeerReceiptAdmissionPinsFinalClockAndRefusesReadFault(t *testing.T) {
	originConfig := durableRuntimeTestConfig(t.TempDir() + "/origin.db")
	originConfig.NodeID = hlc.NodeID{0x72}
	origin, sender, _ := newActivatedReceiptServiceWithConfig(t, originConfig)
	input := &pb.PutVerticesRequest{
		Vertices: []*pb.Vertex{{Key: "peer-only", Value: &pb.Vertex_Nil{Nil: true}}},
		IfAbsent: true, ReceiptContext: publicReceiptContext(t, origin, 0x73, 1),
	}
	original, err := sender.PutVertices(t.Context(), input)
	if err != nil {
		t.Fatal(err)
	}
	originEnvelope := mustRetainedPayloads(t, origin.log)[0].Op.(*vertexPutReceiptEnvelope)
	row := originEnvelope.Receipts[0]
	wire, err := originEnvelope.ReplicationMutation()
	if err != nil {
		t.Fatal(err)
	}
	accepted := originEnvelope.HLC.WallNs / int64(time.Millisecond)

	t.Run("failed point read leaves the original queued and retryable", func(t *testing.T) {
		receiver, target, _ := newActivatedReceiptService(t, originConfig.Receipt.MaxEntries)
		if err := receiver.GraphStore().Update(func(gen uint64, _ *tarp.Snapshot, batch *tarp.WriteBatch) error {
			batch.Put(receiptGroupKey(gen, row.Group), []byte{0xff})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := target.ApplyMutation(t.Context(), wire); !errors.Is(err, errTarpReceiptIndex) || connect.CodeOf(err) != connect.CodeInternal {
			t.Fatalf("peer admission ignored its committed read fault: %v", err)
		}
		if target.LocalSeq(originConfig.NodeID) != 0 || receiver.log.Len() != 0 || receiver.graph.VertexCount() != 0 {
			t.Fatal("failed read advanced peer origin, relay, or Graph")
		}
		if got := receiver.ReceiptStats().HighWaterMillis; got < accepted {
			t.Fatalf("final clock after failed read = %d, want at least %d", got, accepted)
		}
		if err := receiver.GraphStore().Update(func(gen uint64, _ *tarp.Snapshot, batch *tarp.WriteBatch) error {
			batch.Delete(receiptGroupKey(gen, row.Group))
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := target.ApplyMutation(t.Context(), wire); err != nil {
			t.Fatal(err)
		}
		status, err := target.GetReceiptStatus(t.Context(), &pb.GetReceiptStatusRequest{OperationId: row.ID.Bytes()})
		if err != nil || status.GetStatus().GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED ||
			status.GetStatus().GetReceipt().GetOriginalResult().GetPutVertexOutcome() != original.GetOutcomes()[0] ||
			target.LocalSeq(originConfig.NodeID) != 1 || receiver.log.Len() != 1 {
			t.Fatalf("retry did not publish the original once: %v, %v", status, err)
		}
	})

	t.Run("expired evidence journeys in the relay without creating a live receipt", func(t *testing.T) {
		config := durableRuntimeTestConfig(t.TempDir() + "/late.db")
		config.Receipt.ClockHighWater = time.UnixMilli(row.DeadlineMillis)
		receiver, target, _ := newActivatedReceiptServiceWithConfig(t, config)
		if err := target.ApplyMutation(t.Context(), wire); err != nil {
			t.Fatal(err)
		}
		status, err := target.GetReceiptStatus(t.Context(), &pb.GetReceiptStatusRequest{OperationId: row.ID.Bytes()})
		if err != nil || status.GetStatus().GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_NO_LONGER_PROVABLE ||
			target.LocalSeq(originConfig.NodeID) != 1 || receiver.ReceiptStats().Entries != 0 {
			t.Fatalf("late receipt became live or failed to advance the origin: %v, %v", status, err)
		}
		relay := mustRetainedPayloads(t, receiver.log)[0].Op.(*vertexPutReceiptEnvelope)
		if !sameReceiptWALDecision(relay.Receipts[0], row) {
			t.Fatalf("late relay changed the original outcome: got %+v, want %+v", relay.Receipts[0], row)
		}
	})
}

func TestTarpReceiptGroupAndBytesPruneWithEachExpiredMember(t *testing.T) {
	runtime, svc, _ := newActivatedReceiptService(t, 8)
	issued := time.Now().Add(-2 * time.Minute).Truncate(time.Millisecond)
	firstID := receiptOperationID(t, runtime.receipt.epoch, issued, 0x51)
	secondID := receiptOperationID(t, runtime.receipt.epoch, issued.Add(time.Minute), 0x52)
	ctx := publicReceiptContext(t, runtime, 0x53, 2)
	ctx.OperationIds = [][]byte{firstID.Bytes(), secondID.Bytes()}
	group, err := mutationreceipt.DecodeGroupID(ctx.GetLogicalCallId())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.PutVertices(t.Context(), &pb.PutVerticesRequest{
		Vertices: []*pb.Vertex{{Key: "first-expiring"}, {Key: "second-expiring"}},
		IfAbsent: true, ReceiptContext: ctx,
	}); err != nil {
		t.Fatal(err)
	}
	firstDeadline := issued.Add(runtime.receipt.policy.Retention)
	for _, tc := range []struct {
		at        time.Time
		remaining bool
	}{
		{at: firstDeadline, remaining: true},
		{at: firstDeadline.Add(time.Minute)},
	} {
		if _, _, err := runtime.receipt.store.ObserveMany(nil, tc.at); err != nil {
			t.Fatal(err)
		}
		stats := runtime.ReceiptStats()
		if tc.remaining {
			if stats.Entries != 1 || stats.OldestDeadlineMillis != firstDeadline.Add(time.Minute).UnixMilli() {
				t.Fatalf("durable usage after partial expiry = %+v", stats)
			}
		} else if stats.Entries != 0 || stats.Bytes != 0 || stats.OldestDeadlineMillis != 0 {
			t.Fatalf("durable usage after final expiry = %+v", stats)
		}
		if err := svc.pruneReceiptMaintenanceTurn(t.Context()); err != nil {
			t.Fatal(err)
		}
		err := runtime.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
			cut, err := readTarpReceiptCut(view.Snapshot, view.Generation)
			if err != nil {
				return err
			}
			reader := tarpReceiptAdmission{gen: view.Generation, snap: view.Snapshot, policy: runtime.receipt.policy, highWater: cut.highWater}
			if _, found, err := reader.GroupPosition(group, 0); found || err != nil {
				t.Fatalf("expired first position = %t, %v", found, err)
			}
			head, found, err := reader.readGroup(group)
			if err != nil || found != tc.remaining {
				t.Fatalf("group after expiry = %+v, %t, %v", head, found, err)
			}
			row, found, err := reader.Receipt(secondID)
			if err != nil || found != tc.remaining {
				t.Fatalf("second row after expiry = %+v, %t, %v", row, found, err)
			}
			if tc.remaining {
				if head.count != 2 || head.members != 1 || head.latest != secondID ||
					cut.count != 1 || cut.bytes != row.LogicalBytes() {
					t.Fatalf("partial expiry: group=%+v entries=%d bytes=%d", head, cut.count, cut.bytes)
				}
			} else if cut.count != 0 || cut.bytes != 0 {
				t.Fatalf("complete expiry: entries=%d bytes=%d", cut.count, cut.bytes)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}

	}
}

func TestTarpReceiptReopenRejectsWrongGroupLiveCount(t *testing.T) {
	config := durableRuntimeTestConfig(t.TempDir() + "/graph.db")
	runtime, svc, _ := newActivatedReceiptServiceWithConfig(t, config)
	receiptContext := publicReceiptContext(t, runtime, 0x57, 2)
	if _, err := svc.PutVertices(t.Context(), &pb.PutVerticesRequest{
		Vertices: []*pb.Vertex{{Key: "first"}, {Key: "second"}}, ReceiptContext: receiptContext,
	}); err != nil {
		t.Fatal(err)
	}
	group, err := mutationreceipt.DecodeGroupID(receiptContext.GetLogicalCallId())
	if err != nil {
		t.Fatal(err)
	}
	if err := runtime.GraphStore().Update(func(gen uint64, snap *tarp.Snapshot, batch *tarp.WriteBatch) error {
		// Both original members and their position bindings remain intact.
		head, found, err := (tarpReceiptAdmission{gen: gen, snap: snap}).readGroup(group)
		if err != nil || !found {
			return errors.Join(errTarpReceiptIndex, err)
		}
		head.members--
		batch.Put(receiptGroupKey(gen, group), head.encode())
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := runtime.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenReceiptDatabase(t.Context(), config, false)
	if reopened != nil {
		_ = reopened.Close()
		t.Fatal("reopened with a false group live count")
	}
	if !errors.Is(err, errTarpReceiptIndex) {
		t.Fatal(err)
	}
}

func TestTarpReceiptReopenCertifiesIndexesAndFinishesPruning(t *testing.T) {
	for _, tc := range []struct {
		name     string
		change   func(uint64, *tarpReceiptCut, mutationreceipt.Receipt, *tarp.WriteBatch)
		wantFail bool
	}{
		{
			name: "pending expiry",
			change: func(_ uint64, cut *tarpReceiptCut, row mutationreceipt.Receipt, _ *tarp.WriteBatch) {
				cut.highWater = row.DeadlineMillis
			},
		},
		{
			name: "missing contribution binding",
			change: func(gen uint64, _ *tarpReceiptCut, row mutationreceipt.Receipt, batch *tarp.WriteBatch) {
				batch.Delete(receiptContributionKey(gen, row.ContribID, row.ID))
			},
			wantFail: true,
		},
		{
			name: "orphan group position",
			change: func(gen uint64, _ *tarpReceiptCut, row mutationreceipt.Receipt, batch *tarp.WriteBatch) {
				batch.Put(receiptGroupPositionKey(gen, row.Group, row.Index+1, row.ID), nil)
			},
			wantFail: true,
		},
		{
			name: "incorrect byte accounting",
			change: func(_ uint64, cut *tarpReceiptCut, _ mutationreceipt.Receipt, _ *tarp.WriteBatch) {
				cut.bytes++
			},
			wantFail: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := durableRuntimeTestConfig(t.TempDir() + "/graph.db")
			runtime, svc, _ := newActivatedReceiptServiceWithConfig(t, config)
			input := publicReceiptEdgeAddRequest(t, runtime, 0x57, &pb.Edge{Tail: "recover", Head: "contrib", Weight: 3})
			if _, err := svc.AddEdges(t.Context(), input); err != nil {
				t.Fatal(err)
			}
			id := input.GetReceiptContext().GetOperationIds()[0]
			var contribution mutationreceipt.ContribID
			err := runtime.GraphStore().Update(func(gen uint64, view *tarp.Snapshot, batch *tarp.WriteBatch) error {
				cut, err := readTarpReceiptCut(view, gen)
				if err != nil {
					return err
				}
				raw, err := view.Get(append(tarpServiceKey(gen, tarpReceiptRow), id...))
				if err != nil {
					return err
				}
				row, err := decodeTarpReceipt(raw, id)
				if err != nil {
					return err
				}
				contribution = row.ContribID
				if !row.HasContrib || cut.bytes != row.LogicalBytes() {
					t.Fatalf("durable Add accounting = %+v, %+v", row, cut)
				}
				tc.change(gen, &cut, row, batch)
				batch.Put(tarpServiceKey(gen, tarpReceiptManifest), cut.encode())
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := runtime.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := OpenReceiptDatabase(t.Context(), config, false)
			if tc.wantFail {
				if reopened != nil || !errors.Is(err, errTarpReceiptIndex) {
					t.Fatalf("invalid ledger reopened = %v, %v", reopened, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = reopened.Close() })
			if err := reopened.Executor().pruneReceiptMaintenanceTurn(t.Context()); err != nil {
				t.Fatal(err)
			}
			err = reopened.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
				cut, err := readTarpReceiptCut(view.Snapshot, view.Generation)
				if err != nil {
					return err
				}
				reader := tarpReceiptAdmission{gen: view.Generation, snap: view.Snapshot, policy: reopened.receipt.policy, highWater: cut.highWater}
				_, found, err := reader.Contribution(contribution)
				if err != nil || found || cut.count != 0 || cut.bytes != 0 {
					t.Fatalf("recovered pending expiry: bound=%t entries=%d bytes=%d err=%v", found, cut.count, cut.bytes, err)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}
