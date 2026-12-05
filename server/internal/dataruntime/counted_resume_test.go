package dataruntime

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	"github.com/anaregdesign/lantern/core/storage/scratch"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/replicationstatus"
	"github.com/anaregdesign/lantern/server/internal/snapshotorigin"
	"github.com/anaregdesign/tarp"
	"golang.org/x/sync/semaphore"
	"google.golang.org/protobuf/proto"
)

func openCountedResumeReceipt(t *testing.T) (*ServingRuntime, *Executor, *Replication) {
	t.Helper()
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
	return rt, owner, replication
}

func TestCountedNativeReceiptResumeValidatesAndSendsOriginalEnvelope(t *testing.T) {
	fixture := newSnapshotTailAdmissionFixture(t, 1)
	ctx, cancel := fixture.context(t, 0, 10*time.Second)
	defer cancel()
	rt, owner, replication := openCountedResumeReceipt(t)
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

func TestCountedNativeResumeReleasesUploadAtLiveCut(t *testing.T) {
	for _, tc := range []struct {
		name          string
		donorLast     uint64
		multipleAhead bool
	}{
		{name: "donor behind", donorLast: 1},
		{name: "origin absent"},
		{name: "two ahead", donorLast: 1, multipleAhead: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newSnapshotTailAdmissionFixture(t, 1)
			ctx, cancel := fixture.context(t, 0, 10*time.Second)
			defer cancel()
			rt, owner, replication := openCountedResumeReceipt(t)
			first, ahead, covered, otherAhead := hlc.NodeID{3}, hlc.NodeID{7}, hlc.NodeID{9}, hlc.NodeID{10}
			if tc.donorLast != 0 {
				commitResumeTarget(t, owner, ahead, tc.donorLast)
			}
			commitResumeTarget(t, owner, first, 1)
			commitResumeTarget(t, owner, covered, 1)
			commitResumeTarget(t, owner, covered, 2)

			raw := snapshotorigin.AppendGraphRow(nil, ahead, 2)
			raw = snapshotorigin.AppendGraphRow(raw, covered, 1)
			if tc.multipleAhead {
				raw = snapshotorigin.AppendGraphRow(raw, otherAhead, 3)
			}
			released := make(chan struct{})
			upload := countedResumeTestUpload(t, ctx, raw, true, func() { close(released) })
			replies := make(chan *pb.Mutation, 1)
			done := make(chan error, 1)
			flushed, resume := make(chan struct{}), make(chan struct{})
			go func() {
				err := replication.SubscribeCounted(ctx, upload, func(m *pb.Mutation) error {
					if m == nil {
						close(flushed)
						select {
						case <-resume:
							return nil
						case <-ctx.Done():
							return ctx.Err()
						}
					}
					if hlc.NodeID(m.GetOrigin()) == covered {
						select {
						case <-released:
							if m.GetSeq() == 2 {
								return errors.New("released upload before delivering the historical suffix")
							}
						default:
							if m.GetSeq() == 3 {
								return errors.New("sent a live row before releasing the full upload")
							}
						}
					}
					select {
					case replies <- m:
						return nil
					case <-ctx.Done():
						return ctx.Err()
					}
				})
				done <- errors.Join(err, upload.Close())
			}()
			select {
			case <-flushed:
			case err := <-done:
				t.Fatalf("counted stream stopped before its proved cut: %v", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			// Already queued when the historical page is copied, but on the
			// live side of the original donor cut.
			commitResumeTarget(t, owner, covered, 3)
			close(resume)
			read := func(origin hlc.NodeID, seq uint64) {
				t.Helper()
				select {
				case m := <-replies:
					if hlc.NodeID(m.GetOrigin()) != origin || m.GetSeq() != seq {
						t.Fatalf("got %x/%d, want %x/%d", m.GetOrigin(), m.GetSeq(), origin, seq)
					}
				case err := <-done:
					t.Fatalf("counted stream stopped before %x/%d: %v", origin, seq, err)
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
			read(first, 1)
			read(covered, 2)
			read(covered, 3)
			for seq := tc.donorLast + 1; seq <= 3; seq++ {
				commitResumeTarget(t, owner, ahead, seq)
			}
			read(ahead, 3)
			if tc.multipleAhead {
				for seq := uint64(1); seq <= 4; seq++ {
					commitResumeTarget(t, owner, otherAhead, seq)
				}
				read(otherAhead, 4)
				if err := rt.log.Close(); err != nil {
					t.Fatal(err)
				}
				err := <-done
				transient, classificationErr := replicationstatus.IsTransientGap(err)
				if !transient || classificationErr != nil {
					t.Fatalf("closed live relay changed reconnect classification: %v", err)
				}
			} else {
				cancel()
				if err := <-done; !errors.Is(err, context.Canceled) {
					t.Fatalf("counted stream shutdown = %v", err)
				}
			}
		})
	}
}

func TestCountedNativeResumeChargesOnlyAheadRowsDuringLiveDelivery(t *testing.T) {
	for _, tc := range []struct {
		name    string
		covered int
	}{{"short history", 1}, {"large history", 96}} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newSnapshotTailAdmissionFixture(t, 1)
			rt, owner := openNamespacedStoredPrefixRuntime(t, t.TempDir())
			replication := rt.Replication()
			if err := rt.CertifyInstallationWithReplicationSendLimit(owner, replication, 1<<20); err != nil {
				t.Fatal(err)
			}
			ahead, excluded, covered, absent := hlc.NodeID{3}, hlc.NodeID{4}, hlc.NodeID{8, 1}, hlc.NodeID{9}
			commitResumeTarget(t, owner, ahead, 1)
			raw := snapshotorigin.AppendGraphRow(nil, ahead, 3)
			raw = snapshotorigin.AppendGraphRow(raw, excluded, 100)
			for i := range tc.covered {
				id := hlc.NodeID{8, byte(i + 1)}
				commitResumeTarget(t, owner, id, 1)
				raw = snapshotorigin.AppendGraphRow(raw, id, 1)
			}
			raw = snapshotorigin.AppendGraphRow(raw, absent, 5)
			header := resumeTestHeader(raw)
			header.Options.ExcludedGraphOrigin = excluded
			uploadBytes, _ := snapshotorigin.GraphStorageBytes(header.OriginCount)
			liveBytes, _ := snapshotorigin.GraphStorageBytes(2)

			const capacity = 8 << 20
			volume := scratch.NewVolumeBudget(capacity)
			if err := rt.GraphStore().SetVolumeBudget(volume); err != nil {
				t.Fatal(err)
			}
			ctx, _ := fixture.context(t, 0, 10*time.Second)
			var charged uint64
			limits := resumeTestLimits(t, func(bytes uint64) func() {
				charged += bytes
				return func() { charged -= bytes }
			})
			limits.MaxChunkBytes = 64 << 10
			limits.MaxScratchBytes = 64 << 10
			limits.VolumeBudget = volume
			dir, err := os.Open(limits.ScratchDirectory)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = dir.Close() })
			charge := func(payload uint64) uint64 {
				t.Helper()
				probe, err := volume.Reserve(ctx, dir, payload, 1)
				if err != nil {
					t.Fatal(err)
				}
				defer probe.Release()
				return volume.Observe().AccountedBytes
			}
			uploadCharge, liveCharge := charge(uploadBytes), charge(liveBytes)
			rawDir, err := dir.SyscallConn()
			if err != nil {
				t.Fatal(err)
			}
			competingBytes := capacity - uploadCharge
			competing, err := volume.ReserveConnection(ctx, rawDir, competingBytes, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer competing.Release()
			subscribe := func(send func(*pb.Mutation) error) error {
				t.Helper()
				upload, err := ReceiveResumeUpload(ctx, limits, resumeTestFrames(header, &ResumeUploadChunk{Rows: raw}, &ResumeUploadSeal{}))
				if err != nil {
					t.Fatal(err)
				}
				return errors.Join(replication.SubscribeCounted(ctx, upload, send), upload.Close())
			}
			err = subscribe(func(*pb.Mutation) error {
				t.Fatal("underfunded handoff started the stream")
				return nil
			})
			if connect.CodeOf(err) != connect.CodeResourceExhausted || !errors.Is(err, scratch.ErrVolumeBudget) {
				t.Fatalf("handoff with room only for the source upload = %v", err)
			}
			if got := volume.Observe(); got.Refusals != 1 || got.AccountedBytes != competingBytes || charged != 0 {
				t.Fatalf("refused handoff leaked credit: %+v; request bytes %d", got, charged)
			}
			competing.Release()

			stop := errors.New("finished observing live scratch")
			err = subscribe(func(m *pb.Mutation) error {
				if m == nil {
					if vol := volume.Observe().AccountedBytes; vol != uploadCharge+liveCharge || charged != uploadBytes+liveBytes {
						t.Fatalf("overlapping upload and handoff: volume %d, request %d", vol, charged)
					}
					commitResumeTarget(t, owner, covered, 2)
					return nil
				}
				if hlc.NodeID(m.GetOrigin()) != covered || m.GetSeq() != 2 {
					t.Fatalf("unexpected live row: %v", m)
				}
				if vol := volume.Observe().AccountedBytes; vol != liveCharge || charged != liveBytes {
					t.Fatalf("live scratch depended on %d historical Origins: volume %d, request %d", tc.covered, vol, charged)
				}
				return stop
			})
			if !errors.Is(err, stop) {
				t.Fatalf("counted stream shutdown = %v", err)
			}
			if vol := volume.Observe().AccountedBytes; vol != 0 || charged != 0 {
				t.Fatalf("failed Send retained scratch: volume %d, request %d", vol, charged)
			}
			requireNoResumeScratch(t, limits.ScratchDirectory)
		})
	}
}

func TestCountedNativeReceiptResumeValidatesSuppressedLiveEnvelope(t *testing.T) {
	fixture := newSnapshotTailAdmissionFixture(t, 1)
	ctx, cancel := fixture.context(t, 0, 10*time.Second)
	defer cancel()
	rt, owner, replication := openCountedResumeReceipt(t)
	raw := snapshotorigin.AppendGraphRow(nil, rt.NodeID(), 1)
	header := resumeTestHeader(raw)
	header.Options.AcceptReceiptEnvelopes = true
	header.Options.AcceptGraphMutations = false
	released := make(chan struct{})
	limits := resumeTestLimits(t, func(uint64) func() { return func() { close(released) } })
	limits.RequireReceiptEnvelopes = true
	upload, err := ReceiveResumeUpload(ctx, limits, resumeTestFrames(header, &ResumeUploadChunk{Rows: raw}, &ResumeUploadSeal{}))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		err := replication.SubscribeCounted(ctx, upload, func(m *pb.Mutation) error {
			if m != nil {
				return errors.New("delivered a suppressed live mutation")
			}
			return nil
		})
		done <- errors.Join(err, upload.Close())
	}()
	select {
	case <-released:
	case err := <-done:
		t.Fatalf("counted Receipt stream stopped before releasing the upload: %v", err)
	case <-ctx.Done():
		t.Fatal("counted Receipt stream did not release the upload")
	}
	if _, err := owner.Public().MutateGraph(t.Context(), graphMutationTestRequest(t, rt, 1)); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Fatalf("suppressed live Graph envelope ignored the admitted Receipt options: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("suppressed live Graph envelope bypassed validation")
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
	if got := rt.GraphStore().StorageObservation().GraphReadViews; got != 0 || len(replication.countedResumeProofs.active) != 0 {
		t.Fatalf("corruption retained %d read views and %d proof slots", got, len(replication.countedResumeProofs.active))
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
	limits := resumeTestLimits(t, func(uint64) func() {
		original := release
		release = func() {}
		return original
	})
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
	budget := countedResumeSlots{}
	first, err := budget.reserveResponse(ctx, anchor, delivery)
	if err != nil {
		t.Fatal(err)
	}
	second, err := budget.reserveResponse(ctx, anchor, delivery)
	if err != nil {
		t.Fatal(err)
	}
	defer second()
	waitCtx, stop := context.WithCancel(ctx)
	stop()
	if release, err := budget.reserveResponse(waitCtx, anchor, delivery); release != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled response credit wait = %v, %v", release == nil, err)
	}
	gained := make(chan error, 1)
	go func() {
		release, err := budget.reserveResponse(ctx, anchor, delivery)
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

func TestCountedNativeResumeSharesRelayDeliveryBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := newSnapshotTailAdmissionFixture(t, 2)
		rt, owner, replication := openCountedResumeReceipt(t)
		origin := hlc.NodeID{9}
		commitResumeTarget(t, owner, origin, 1)
		commitResumeTarget(t, owner, origin, 2)
		if _, err := owner.Public().PutVertices(t.Context(), &pb.PutVerticesRequest{
			Vertices:       []*pb.Vertex{{Key: "receipt"}},
			ReceiptContext: publicReceiptContext(t, rt, 1, 1),
		}); err != nil {
			t.Fatal(err)
		}
		const fromLocal, liveLocal = 2, 4
		cursor := snapshotorigin.AppendGraphRow(nil, origin, 1)
		marshal := proto.MarshalOptions{Deterministic: true}
		var retained [][]byte
		if err := rt.log.VisitRetained(func(entry mutationlog.Entry) error {
			if entry.Seq < fromLocal {
				return nil
			}
			frame, err := subscribeMutationFrame(entry.Op)
			if err != nil {
				return err
			}
			wire, err := marshal.Marshal(frame.GetMutation())
			retained = append(retained, wire)
			return err
		}); err != nil || len(retained) != 2 {
			t.Fatalf("seeded relay rows = %d: %v", len(retained), err)
		}

		relay := rt.tarp
		budget := relay.relayDeliveryBudget
		// One raw read, one small Graph decode, one two-entry replay, two live queues.
		budget.raw = semaphore.NewWeighted(relayRawReadBytes)
		budget.decodedLimit = (1 << 20) + (64 << 10)
		budget.decoded = semaphore.NewWeighted(budget.decodedLimit)
		var err error
		if relay.ordinaryReplay, err = newNativeReplayBudget(1); err != nil {
			t.Fatal(err)
		}
		queueBytes, err := mutationlog.LiveQueueBytes(baselineRuntimeTestConfig("").Log.EffectiveSubscriberBuffer())
		if err != nil {
			t.Fatal(err)
		}
		relay.peerLiveQueues = mutationlog.NewLiveQueueBudget(2 * queueBytes)

		from := func(seq uint64) *pb.SubscribeRequest {
			return &pb.SubscribeRequest{FromLocalSeq: seq, NamespaceFormat: keyspace.Version, AcceptReceiptEnvelopes: true}
		}
		start := func(run func() error) <-chan error {
			done := make(chan error, 1)
			go func() {
				defer close(done)
				done <- run()
			}()
			return done
		}
		ctx, cancel := fixture.context(t, 0, 10*time.Second)
		entered, interrupted := make(chan struct{}, 1), make(chan struct{})
		unwind := make(chan error, 1)
		stop := errors.New("test Send finished")
		sender := deliveryTestSender{
			send: func() error {
				entered <- struct{}{}
				return <-unwind // Transport observes Interrupt before its Send actually returns.
			},
			interrupt: func() { close(interrupted) },
		}
		ordinaryDone := start(func() error { return replication.Subscribe(ctx, from(fromLocal), sender) })
		defer func() { cancel(); close(unwind); <-ordinaryDone }()

		requireReady := func(signal <-chan struct{}, phase string) {
			t.Helper()
			synctest.Wait()
			select {
			case <-signal:
			default:
				t.Fatalf("did not reach %s", phase)
			}
		}
		requireOwners := func(views uint64, responses int) {
			t.Helper()
			if got := rt.GraphStore().StorageObservation().GraphReadViews; got != views {
				t.Fatalf("GraphStore views = %d, want %d", got, views)
			}
			if proof, frame := len(replication.countedResumeProofs.active), len(replication.countedResumeResponses.active); proof != 0 || frame != responses {
				t.Fatalf("counted Resume owns %d proof and %d response slots, want 0 and %d", proof, frame, responses)
			}
			if fault := relay.replayReadFault.Load(); fault != nil {
				t.Fatalf("relay admission fenced durable reads: %v", *fault)
			}
		}
		requireCredit := func(name string, pool *semaphore.Weighted, size int64, wantFree bool) {
			t.Helper()
			free := pool.TryAcquire(size)
			if free {
				pool.Release(size)
			}
			if free != wantFree {
				t.Fatalf("%s full credit available = %t, want %t", name, free, wantFree)
			}
		}
		unexpected := errors.New("pressure admitted a mutation")
		refuseOrdinary := func(seq uint64, cause error) {
			t.Helper()
			peer, stop := fixture.context(t, 1, 10*time.Second)
			defer stop()
			err := replication.Subscribe(peer, from(seq), subscribeTestSender(func(*pb.SubscribeResponse) error { return unexpected }))
			if connect.CodeOf(err) != connect.CodeResourceExhausted || !errors.Is(err, cause) {
				t.Fatalf("signed Subscribe from %d = %v, want resource exhaustion from %v", seq, err, cause)
			}
		}
		replay := func(peer context.Context, send func(*pb.Mutation) error) func() error {
			t.Helper()
			upload := countedResumeTestUpload(t, peer, cursor, true, func() {})
			return func() error {
				defer func() { _ = upload.Close() }()
				return replication.SubscribeCounted(peer, upload, send)
			}
		}
		rejectMutation := func(m *pb.Mutation) error {
			if m != nil {
				return unexpected
			}
			return nil
		}

		requireReady(entered, "ordinary Graph Send")
		refuseOrdinary(fromLocal, mutationlog.ErrReplayBudgetExceeded)
		idleCtx, stopIdle := fixture.context(t, 1, 10*time.Second)
		idle := &snapshotTailClaimSender{ctx: idleCtx, ready: make(chan struct{})}
		idleDone := start(func() error { return replication.Subscribe(idleCtx, from(liveLocal), idle) })
		defer func() { stopIdle(); <-idleDone }()
		requireReady(idle.ready, "live-only Subscribe after the replay refusal refunded its queue")
		refuseOrdinary(liveLocal, mutationlog.ErrLiveQueueBudgetExceeded)
		peer, stopPeer := fixture.context(t, 1, 10*time.Second)
		defer stopPeer()
		err = replay(peer, rejectMutation)()
		if connect.CodeOf(err) != connect.CodeResourceExhausted || !errors.Is(err, errRelayDeliveryBudget) {
			t.Fatalf("counted Resume did not reach the shared decoder independently of ordinary replay and queues: %v", err)
		}
		requireOwners(1, 0) // Only the ordinary replay pin for the next retained row.
		stopIdle()
		if err := <-idleDone; connect.CodeOf(err) != connect.CodeCanceled {
			t.Fatalf("idle Subscribe cancellation = %v", err)
		}

		unwind <- nil
		requireReady(entered, "ordinary Receipt Send")
		requireOwners(0, 0) // Last replay ticket; the raw buffer, not the view, follows Send.
		requireCredit("raw", budget.raw, relayRawReadBytes, false)
		requireCredit("decoded", budget.decoded, budget.decodedLimit, true)
		waitCtx, stopWait := fixture.context(t, 1, 10*time.Second)
		waitDone := start(replay(waitCtx, rejectMutation))
		defer func() { stopWait(); <-waitDone }()
		synctest.Wait()
		requireOwners(0, 1)
		cancel()
		requireReady(interrupted, "transport interrupt while ordinary Send unwinds")
		stopWait()
		if err := <-waitDone; connect.CodeOf(err) != connect.CodeCanceled {
			t.Fatalf("counted Resume raw wait cancellation = %v", err)
		}
		requireOwners(0, 0)
		requireCredit("raw during canceled Send", budget.raw, relayRawReadBytes, false)
		requireCredit("fallback during canceled Send", budget.fallback, 1, false)
		unwind <- stop
		if err := <-ordinaryDone; connect.CodeOf(err) != connect.CodeCanceled {
			t.Fatalf("ordinary Send cancellation = %v", err)
		}
		requireOwners(0, 0)
		release, err := relay.peerLiveQueues.Reserve(2 * queueBytes)
		if err != nil {
			t.Fatalf("closed subscriptions did not refund their queues: %v", err)
		}
		release()

		next := 0
		err = replay(peer, func(m *pb.Mutation) error {
			if m == nil {
				return nil
			}
			wire, err := marshal.Marshal(m)
			if err != nil || next >= len(retained) || !bytes.Equal(wire, retained[next]) {
				t.Fatalf("retry diverged from retained mutation %d: %v (%v)", next+1, m, err)
			}
			requireOwners(0, 1)
			requireCredit("retry raw", budget.raw, relayRawReadBytes, next == 0)
			requireCredit("retry decoded", budget.decoded, budget.decodedLimit, next != 0)
			next++
			if next == len(retained) {
				return stop
			}
			return nil
		})()
		if !errors.Is(err, stop) || next != len(retained) {
			t.Fatalf("same counted Resume did not retry the two exact rows: delivered %d, error %v", next, err)
		}
		requireOwners(0, 0)
		requireCredit("raw after retry", budget.raw, relayRawReadBytes, true)
		requireCredit("decoded after retry", budget.decoded, budget.decodedLimit, true)
		requireCredit("fallback after retry", budget.fallback, 1, true)
	})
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

func TestCountedResumeProofSlotsWaitBeforePinAndReleaseBeforeHandoff(t *testing.T) {
	fixture := newSnapshotTailAdmissionFixture(t, 1)
	ctx, cancel := fixture.context(t, 0, 10*time.Second)
	defer cancel()
	rt, owner := openNamespacedStoredPrefixRuntime(t, t.TempDir())
	replication := rt.Replication()
	if err := rt.CertifyInstallationWithReplicationSendLimit(owner, replication, 1<<20); err != nil {
		t.Fatal(err)
	}
	target := hlc.NodeID{7}
	commitResumeTarget(t, owner, target, 1)
	proofs := &replication.countedResumeProofs
	acquire := func() func() {
		t.Helper()
		release, err := proofs.reserveProof(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return release
	}
	first, second := acquire(), acquire()
	defer second()

	canceled, stop := context.WithCancel(ctx)
	defer stop()
	canceledUpload := countedResumeTestUpload(t, canceled, nil, false, func() {})
	defer func() { _ = canceledUpload.Close() }()
	cancelProbe := &countedResumeProofWaitContext{Context: canceled, waiting: make(chan struct{})}
	waitCanceled := make(chan error, 1)
	go func() {
		waitCanceled <- replication.SubscribeCounted(cancelProbe, canceledUpload, func(*pb.Mutation) error {
			return errors.New("canceled proof waiter reached Send")
		})
	}()
	select {
	case <-cancelProbe.waiting:
	case result := <-waitCanceled:
		t.Fatalf("proof wait returned before cancellation: %v", result)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if got := rt.GraphStore().StorageObservation().GraphReadViews; got != 0 {
		t.Fatalf("proof waiter acquired %d GraphStore views", got)
	}
	stop()
	select {
	case err := <-waitCanceled:
		if !errors.Is(err, context.Canceled) || len(proofs.active) != 2 {
			t.Fatalf("cancellation changed admitted proof slots: %v, used %d", err, len(proofs.active))
		}
	case <-ctx.Done():
		t.Fatal("canceled proof waiter did not terminate")
	}

	upload := countedResumeTestUpload(t, ctx, nil, false, func() {})
	defer func() { _ = upload.Close() }()
	probe := &countedResumeProofWaitContext{Context: ctx, waiting: make(chan struct{})}
	flush, continueSend := make(chan struct{}), make(chan struct{})
	replies, done := make(chan *pb.Mutation, 2), make(chan error, 1)
	go func() {
		done <- replication.SubscribeCounted(probe, upload, func(m *pb.Mutation) error {
			if m == nil {
				close(flush)
				select {
				case <-continueSend:
				case <-ctx.Done():
					return ctx.Err()
				}
				return nil
			}
			replies <- m
			return nil
		})
	}()
	select {
	case <-probe.waiting:
	case err := <-done:
		t.Fatalf("second proof waiter returned early: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	// The proof waiter must not hold either a publication gate or an old
	// origin view. This append finishes while both proof slots remain busy.
	commitResumeTarget(t, owner, target, 2)
	first()
	select {
	case <-flush:
	case err := <-done:
		t.Fatalf("proof did not resume through the released slot: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if got := rt.GraphStore().StorageObservation().GraphReadViews; got != 0 || len(proofs.active) != 1 {
		t.Fatalf("handoff retained %d views and used %d proof slots", got, len(proofs.active))
	}
	available := acquire() // Another proof fits before this stream sends anything.
	available()
	close(continueSend)
	for expected := range 2 {
		select {
		case mutation := <-replies:
			if mutation.GetSeq() != uint64(expected+1) {
				t.Fatalf("proof waiter used a stale cut: %v", mutation)
			}
		case err := <-done:
			t.Fatalf("proof stream ended before delivery: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	available = acquire() // Idle live delivery holds no proof workspace.
	available()
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("counted Resume stop = %v", err)
	}
}

type countedResumeProofWaitContext struct {
	context.Context
	waiting chan struct{}
	once    sync.Once
}

func (c *countedResumeProofWaitContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}
