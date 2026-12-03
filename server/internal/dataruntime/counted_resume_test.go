package dataruntime

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/snapshotorigin"
	"github.com/anaregdesign/tarp"
	"google.golang.org/protobuf/proto"
)

func TestCountedNativeReceiptResumeValidatesAndSendsOriginalEnvelope(t *testing.T) {
	fixture := newSnapshotTailAdmissionFixture(t, 1)
	ctx, cancel := fixture.context(t, 0, 10*time.Second)
	defer cancel()
	config := baselineRuntimeTestConfig(filepath.Join(t.TempDir(), "receipt"))
	config.NamespaceFormat = keyspace.Version
	rt, err := OpenReceiptDatabase(t.Context(), config, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	owner, replication := rt.Executor().WithTombstoneTTL(time.Hour), rt.Replication()
	if err := rt.CertifyInstallationWithReplicationSendLimit(owner, replication, 1<<20); err != nil {
		t.Fatal(err)
	}
	if err := rt.CertifyReceiptBackup(owner, replication); err != nil {
		t.Fatal(err)
	}
	if err := rt.ActivatePublicReceipts(owner, replication); err != nil {
		t.Fatal(err)
	}
	third := hlc.NodeID{7}
	commitResumeTarget(t, owner, third, 1)
	for digit, key := range []string{"already-covered", "new-original"} {
		if _, err := owner.Public().PutVertices(t.Context(), &pb.PutVerticesRequest{
			Vertices: []*pb.Vertex{{Key: key}}, ReceiptContext: publicReceiptContext(t, rt, byte(digit+1), 1),
		}); err != nil {
			t.Fatal(err)
		}
	}
	raw := snapshotorigin.AppendGraphRow(nil, rt.NodeID(), 1)
	released := make(chan struct{})
	upload := countedResumeTestUpload(t, ctx, raw, true, func() { close(released) })
	replies := make(chan *pb.Mutation, 8)
	done := make(chan error, 1)
	go func() {
		done <- replication.SubscribeCounted(ctx, upload, func(m *pb.Mutation) error {
			if held := rt.GraphStore().StorageObservation().GraphReadViews; held != 0 {
				return errors.New("held proof or response read view during Send")
			}
			if m != nil {
				replies <- m
			}
			return nil
		})
	}()
	read := func() *pb.Mutation {
		t.Helper()
		select {
		case m := <-replies:
			return m
		case err := <-done:
			t.Fatalf("counted Receipt stream terminated: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		return nil
	}
	if mutation := read(); hlc.NodeID(mutation.GetOrigin()) != third || mutation.GetSeq() != 1 {
		t.Fatalf("absent Origin mutation = %v", mutation)
	}
	exact := read()
	if hlc.NodeID(exact.GetOrigin()) != rt.NodeID() || exact.GetSeq() != 2 || exact.GetOp().GetReplicatedReceiptVertexPut() == nil {
		t.Fatalf("counted Receipt original = %v", exact)
	}
	var expected *pb.Mutation
	if err := rt.log.VisitRetained(func(entry mutationlog.Entry) error {
		if entry.Seq == 3 {
			frame, err := subscribeMutationFrame(entry.Op)
			expected = frame.GetMutation()
			return err
		}
		return nil
	}); err != nil || !proto.Equal(expected, exact) {
		t.Fatalf("counted Receipt differs from original retained frame: %v", err)
	}
	select {
	case <-released:
	case err := <-done:
		t.Fatalf("Receipt stream stopped before releasing settled scratch: %v", err)
	case <-ctx.Done():
		t.Fatal("caught-up Receipt stream retained the upload file")
	}
	commitResumeTarget(t, owner, third, 2)
	if m := read(); hlc.NodeID(m.GetOrigin()) != third || m.GetSeq() != 2 {
		t.Fatalf("live delivery without scratch = %v", m)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("Receipt stream shutdown = %v", err)
	}
}

func TestCountedNativeResumeCorruptionDoesNotBecomeGap(t *testing.T) {
	fixture := newSnapshotTailAdmissionFixture(t, 1)
	ctx, _ := fixture.context(t, 0, 10*time.Second)
	rt, owner := openNamespacedStoredPrefixRuntime(t, t.TempDir())
	target := hlc.NodeID{9}
	commitResumeTarget(t, owner, target, 1)
	replication := rt.Replication()
	if err := rt.CertifyInstallationWithReplicationSendLimit(owner, replication, 1<<20); err != nil {
		t.Fatal(err)
	}
	// Keep valid row encoding and count but replace part of the selected
	// Origin Proof. A positive suffix decision must not hide the mismatch.
	if err := rt.tarp.db.Update(func(gen uint64, snap *tarp.Snapshot, batch *tarp.WriteBatch) error {
		key := tarpOriginKey(gen, target)
		raw, err := snap.Get(key)
		if err != nil {
			return err
		}
		row, err := readTarpOrigin(raw, target)
		if err != nil {
			return err
		}
		row.LastHLC.Logical++
		batch.Put(key, encodeTarpOrigin(row.LastSeq, row.LastHLC))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	upload := countedResumeTestUpload(t, ctx, nil, false, func() {})
	defer func() { _ = upload.Close() }()
	if err := replication.SubscribeCounted(ctx, upload, func(*pb.Mutation) error {
		t.Fatal("corrupt cut began publishing")
		return nil
	}); connect.CodeOf(err) != connect.CodeDataLoss {
		t.Fatalf("corrupt Resume proof = %v", err)
	}
	if got := rt.GraphStore().StorageObservation().GraphReadViews; got != 0 {
		t.Fatalf("corruption retained %d read views", got)
	}
}

func countedResumeTestUpload(t *testing.T, ctx context.Context, raw []byte, receipts bool, release func()) *StagedResumeUpload {
	t.Helper()
	header := resumeTestHeader(raw)
	header.Options.AcceptReceiptEnvelopes = receipts
	frames := []ResumeUploadFrame{header}
	if len(raw) != 0 {
		frames = append(frames, &ResumeUploadChunk{Rows: raw})
	}
	frames = append(frames, &ResumeUploadSeal{})
	limits := resumeTestLimits(t, func(uint64) func() { return release })
	limits.RequireReceiptEnvelopes = receipts
	upload, err := ReceiveResumeUpload(ctx, limits, resumeTestFrames(frames...))
	if err != nil {
		t.Fatal(err)
	}
	return upload
}

func TestCountedResumeResponseCreditWaitsBeforeBorrowingView(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	rt, _ := openNamespacedStoredPrefixRuntime(t, t.TempDir())
	follower, _, _, err := rt.log.FollowRetained()
	if err != nil {
		t.Fatal(err)
	}
	defer follower.Close()
	anchor := countedResumeCut{follower: follower}
	delivery := newReplicationDelivery(ctx, nil, follower, nil)
	budget := countedResumeResponseBudget{}
	first, err := budget.reserve(ctx, anchor, delivery)
	if err != nil {
		t.Fatal(err)
	}
	second, err := budget.reserve(ctx, anchor, delivery)
	if err != nil {
		t.Fatal(err)
	}
	defer second()
	waitCtx, stop := context.WithCancel(ctx)
	stop()
	if release, err := budget.reserve(waitCtx, anchor, delivery); release != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled response credit wait = %v, %v", release == nil, err)
	}
	gained := make(chan error, 1)
	go func() {
		release, err := budget.reserve(ctx, anchor, delivery)
		if release != nil {
			release()
		}
		gained <- err
	}()
	if held := rt.GraphStore().StorageObservation().GraphReadViews; held != 0 {
		t.Fatalf("response credit wait holds %d GraphStore views", held)
	}
	first()
	select {
	case err := <-gained:
		if err != nil {
			t.Fatalf("third stream stopped instead of reusing released response credit: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("third stream starved after a frame slot was released")
	}
}

func TestCountedNativeResumeRejectsMismatchedRetainedPayload(t *testing.T) {
	fixture := newSnapshotTailAdmissionFixture(t, 1)
	ctx, _ := fixture.context(t, 0, 10*time.Second)
	rt, owner := openNamespacedStoredPrefixRuntime(t, t.TempDir())
	target := hlc.NodeID{9}
	commitResumeTarget(t, owner, target, 1)
	replication := rt.Replication()
	if err := rt.CertifyInstallationWithReplicationSendLimit(owner, replication, 1<<20); err != nil {
		t.Fatal(err)
	}
	if err := rt.tarp.db.Update(func(gen uint64, snap *tarp.Snapshot, batch *tarp.WriteBatch) error {
		key := tarpEntryKey(gen, 1)
		raw, err := snap.Get(key)
		if err != nil {
			return err
		}
		raw[len(raw)-1] ^= 1
		batch.Put(key, raw)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	upload := countedResumeTestUpload(t, ctx, nil, false, func() {})
	defer func() { _ = upload.Close() }()
	var flushed bool
	err := replication.SubscribeCounted(ctx, upload, func(m *pb.Mutation) error {
		if m != nil {
			t.Fatal("corrupt payload began publishing")
		}
		flushed = true
		return nil
	})
	if !flushed || connect.CodeOf(err) != connect.CodeDataLoss {
		t.Fatalf("corrupt retained payload = %v, flushed %t", err, flushed)
	}
}
