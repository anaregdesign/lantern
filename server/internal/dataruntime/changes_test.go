package dataruntime

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"maps"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/tarp"
)

type changeTestSender func(*pb.WatchChangesResponse) error

func (send changeTestSender) Send(frame *pb.WatchChangesResponse) error { return send(frame) }

func TestChangesBootstrapRetentionGapAndAdmission(t *testing.T) {
	log := mutationlog.New(mutationlog.Options{Capacity: 1})
	t.Cleanup(func() { _ = log.Close() })
	clock := hlc.New(hlc.NodeID{1}, hlc.Options{})
	cache := graphcache.NewGraphCache[string, *pb.Vertex](time.Hour)
	svc := NewExecutor(cache).WithReplication(log, clock, nil).WithDataNamespace()
	options := ChangeServiceOptions{CursorKeys: []ChangeCursorKey{{Version: 1, Key: [32]byte{1}}}, CurrentKeyVersion: 1}
	handler, err := NewChangeService(svc, options)
	if err != nil {
		t.Fatal(err)
	}
	stop := errors.New("test sender stopped")
	var checkpoint []byte
	err = handler.watch(t.Context(), &pb.WatchChangesRequest{Projection: pb.ChangeProjection_CHANGE_PROJECTION_IDENTITY, Bootstrap: true}, changeTestSender(func(frame *pb.WatchChangesResponse) error {
		if !frame.Bootstrap || len(frame.Invalidations) != 0 {
			t.Fatal("bootstrap was not an empty checkpoint", frame)
		}
		checkpoint = append([]byte(nil), frame.Cursor...)
		return stop
	}))
	if !errors.Is(err, stop) || len(checkpoint) == 0 {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := svc.Public().PutVertex(t.Context(), &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "orders:1"}}); err != nil {
			t.Fatal(err)
		}
	}
	err = handler.watch(t.Context(), &pb.WatchChangesRequest{Projection: pb.ChangeProjection_CHANGE_PROJECTION_IDENTITY, Cursor: checkpoint}, changeTestSender(func(*pb.WatchChangesResponse) error { t.Fatal("gapped resume sent data"); return stop }))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || err.Error() != changeGapError().Error() {
		t.Fatal("gap leaked origin progress", err)
	}
	for _, req := range []*pb.WatchChangesRequest{{}, {Projection: pb.ChangeProjection_CHANGE_PROJECTION_IDENTITY, Bootstrap: true, Cursor: checkpoint}, {Projection: 99, Bootstrap: true}, {Projection: pb.ChangeProjection_CHANGE_PROJECTION_IDENTITY, Prefix: string([]byte{0xff}), Bootstrap: true}} {
		if err := handler.watch(t.Context(), req, changeTestSender(func(*pb.WatchChangesResponse) error { return stop })); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Fatal("invalid change request", err)
		}
	}
	svc.WithDataAuthorization(time.Now)
	if err := handler.watch(context.Background(), &pb.WatchChangesRequest{Projection: pb.ChangeProjection_CHANGE_PROJECTION_IDENTITY, Bootstrap: true}, changeTestSender(func(*pb.WatchChangesResponse) error { t.Fatal("anonymous protected CDC"); return stop })); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatal(err)
	}
	if _, err := NewChangeService(NewExecutor(cache), options); err == nil {
		t.Fatal("unnamespaced CDC enabled")
	}
}

type changeLifecycleMetrics struct{ started, ended, dropped int }

func (m *changeLifecycleMetrics) OnSubscribeStarted()       { m.started++ }
func (m *changeLifecycleMetrics) OnSubscribeEnded()         { m.ended++ }
func (m *changeLifecycleMetrics) OnSubscribeDropped(string) { m.dropped++ }
func TestChangesMetricsOnlyCountAcceptedRegisteredStreams(t *testing.T) {
	log := mutationlog.New(mutationlog.Options{Capacity: 2})
	t.Cleanup(func() { _ = log.Close() })
	clock := hlc.New(hlc.NodeID{1}, hlc.Options{})
	svc := NewExecutor(graphcache.NewGraphCache[string, *pb.Vertex](time.Hour)).WithReplication(log, clock, nil).WithDataNamespace()
	metrics := &changeLifecycleMetrics{}
	h, err := NewChangeService(svc, ChangeServiceOptions{CursorKeys: []ChangeCursorKey{{Version: 1, Key: [32]byte{1}}}, CurrentKeyVersion: 1, Metrics: metrics})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.watch(t.Context(), &pb.WatchChangesRequest{}, changeTestSender(func(*pb.WatchChangesResponse) error { t.Fatal("invalid stream send"); return nil })); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatal(err)
	}
	canceled, cancelStart := context.WithCancel(t.Context())
	cancelStart()
	err = h.watch(canceled, &pb.WatchChangesRequest{Projection: pb.ChangeProjection_CHANGE_PROJECTION_IDENTITY, Bootstrap: true}, changeTestSender(func(*pb.WatchChangesResponse) error {
		t.Fatal("canceled stream sent a checkpoint")
		return nil
	}))
	if connect.CodeOf(err) != connect.CodeCanceled {
		t.Fatalf("canceled admission did not preserve cancellation: %v", err)
	}
	if metrics.started != 0 || metrics.ended != 0 {
		t.Fatal("rejected stream counted")
	}
	stop := errors.New("send failed")
	if err := h.watch(t.Context(), &pb.WatchChangesRequest{Projection: pb.ChangeProjection_CHANGE_PROJECTION_IDENTITY, Bootstrap: true}, changeTestSender(func(*pb.WatchChangesResponse) error { return stop })); !errors.Is(err, stop) {
		t.Fatal(err)
	}
	if metrics.started != 1 || metrics.ended != 1 || metrics.dropped != 1 {
		t.Fatal("unbalanced failed sender", metrics)
	}
	ctx, cancel := context.WithCancel(t.Context())
	err = h.watch(ctx, &pb.WatchChangesRequest{Projection: pb.ChangeProjection_CHANGE_PROJECTION_IDENTITY, Bootstrap: true}, changeTestSender(func(*pb.WatchChangesResponse) error { cancel(); return ctx.Err() }))
	if !errors.Is(err, context.Canceled) || metrics.started != 2 || metrics.ended != 2 || metrics.dropped != 1 {
		t.Fatal("normal cancellation counted as failure", metrics, err)
	}
}

func TestNativeChangesAndSignedPeersHaveIndependentLiveQueueAdmission(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	const buffer = 2
	graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](time.Hour)
	runtime, err := OpenGraphDatabase(ctx, t.TempDir(), hlc.NodeID{7}, graph, mutationlog.Options{SubscriberBuffer: buffer}, keyspace.Version)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.Close() })
	bytes, err := mutationlog.LiveQueueBytes(buffer)
	if err != nil {
		t.Fatal(err)
	}
	runtime.tarp.publicLiveQueues = mutationlog.NewLiveQueueBudget(bytes)
	runtime.tarp.peerLiveQueues = mutationlog.NewLiveQueueBudget(bytes)
	changes, err := NewChangeService(runtime.Executor(), ChangeServiceOptions{
		CursorKeys: []ChangeCursorKey{{Version: 1, Key: [32]byte{1}}}, CurrentKeyVersion: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	request := &pb.WatchChangesRequest{Projection: pb.ChangeProjection_CHANGE_PROJECTION_IDENTITY, Bootstrap: true}
	active := make(chan struct{})
	done := make(chan error, 1)
	publicCtx, stopPublic := context.WithCancel(ctx)
	defer stopPublic()
	go func() {
		done <- changes.Watch(publicCtx, request, changeTestSender(func(frame *pb.WatchChangesResponse) error {
			if !frame.GetBootstrap() {
				return errors.New("expected bootstrap while holding the test sender")
			}
			close(active)
			<-publicCtx.Done()
			return publicCtx.Err()
		}))
	}()
	select {
	case <-active:
	case err := <-done:
		t.Fatalf("first public stream did not own a live queue: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := changes.Watch(ctx, request, changeTestSender(func(*pb.WatchChangesResponse) error {
		t.Fatal("refused public stream sent a checkpoint")
		return nil
	})); connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatalf("public live queue saturation = %v", err)
	}
	peerCtx, stopPeer := newSnapshotTailAdmissionFixture(t, 1).context(t, 0, 5*time.Second)
	defer stopPeer()
	peer, err := runtime.Replication().subscribeOrdinary(peerCtx, 1, nil)
	if err != nil {
		t.Fatalf("public pressure used the signed peer's live queue: %v", err)
	}
	t.Cleanup(func() { _ = peer.Close() })
	if _, err := runtime.Replication().subscribeOrdinary(peerCtx, 1, nil); connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatalf("signed queue pressure was not retryable: %v", err)
	}
	stopPublic()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("closing the public stream = %v", err)
	}
	stop := errors.New("bootstrap received")
	if err := changes.Watch(ctx, request, changeTestSender(func(*pb.WatchChangesResponse) error { return stop })); !errors.Is(err, stop) {
		t.Fatalf("closing a public queue did not admit a new Watch while the signed queue was full: %v", err)
	}
}

func TestNativeChangesStreamsBootstrapAndRetainedResumeCut(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	open := func(id hlc.NodeID) *ServingRuntime {
		t.Helper()
		graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](time.Hour)
		rt, err := OpenGraphDatabase(ctx, t.TempDir(), id, graph, mutationlog.Options{Capacity: 3}, keyspace.Version)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = rt.Close() })
		return rt
	}
	selfID, peerID := hlc.NodeID{0x31}, hlc.NodeID{0x21}
	target, peer := open(selfID), open(peerID)
	executor := target.Executor()
	put := func(rt *ServingRuntime, key string) {
		t.Helper()
		if _, err := rt.Executor().Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: key}}); err != nil {
			t.Fatal(err)
		}
	}
	applyPeer := func(key string) {
		t.Helper()
		put(peer, key)
		entries := mustRetainedPayloads(t, peer.log)
		message, ok := graphMutationFromLog(entries[len(entries)-1].Op)
		if !ok {
			t.Fatal("missing peer WAL mutation")
		}
		if err := executor.ApplyMutation(ctx, message); err != nil {
			t.Fatal(err)
		}
	}

	put(target, "local-before")
	applyPeer("peer-before")
	metrics := &changeLifecycleMetrics{}
	handler, err := NewChangeService(executor, ChangeServiceOptions{
		CursorKeys:        []ChangeCursorKey{{Version: 1, Key: [32]byte{1}}},
		CurrentKeyVersion: 1,
		Metrics:           metrics,
	})
	if err != nil {
		t.Fatal(err)
	}
	self, other := hex.EncodeToString(selfID[:]), hex.EncodeToString(peerID[:])
	bootstrap := &pb.WatchChangesRequest{Projection: pb.ChangeProjection_CHANGE_PROJECTION_IDENTITY, Bootstrap: true}
	stop := errors.New("test sender stopped")
	var cursor []byte
	checkCursor := func(frame *pb.WatchChangesResponse, want map[string]uint64) {
		t.Helper()
		got, err := handler.cursors.open(frame.GetCursor(), [32]byte{}, changeRequestBinding(bootstrap), handler.now())
		if err != nil || !maps.Equal(got, want) {
			t.Fatalf("cursor = %v, %v; want %v", got, err, want)
		}
	}
	err = handler.Watch(ctx, bootstrap, changeTestSender(func(frame *pb.WatchChangesResponse) error {
		if frame.GetBootstrap() {
			if len(frame.GetInvalidations()) != 0 || len(cursor) != 0 {
				t.Fatalf("bootstrap did not begin with an empty checkpoint: %v", frame)
			}
			checkCursor(frame, map[string]uint64{self: 2, other: 2})
			cursor = bytes.Clone(frame.GetCursor())
			// The active tail was registered under the cutoff before sending
			// the checkpoint. A write made during Send must follow that cut.
			put(target, "local-after")
			return nil
		}
		items := frame.GetInvalidations()
		if len(items) == 0 {
			return nil
		}
		if len(items) != 1 || items[0].GetVertexKey() != "local-after" {
			t.Fatalf("active stream replayed before its checkpoint: %v", frame)
		}
		checkCursor(frame, map[string]uint64{self: 3, other: 2})
		return stop
	}))
	if !errors.Is(err, stop) || len(cursor) == 0 {
		t.Fatalf("bootstrap or active tail failed: %v", err)
	}

	applyPeer("peer-after")
	put(target, "local-last")
	resume := &pb.WatchChangesRequest{Projection: bootstrap.GetProjection(), Cursor: cursor}
	want := []struct {
		key  string
		next map[string]uint64
	}{
		{"local-after", map[string]uint64{self: 3, other: 2}},
		{"peer-after", map[string]uint64{self: 3, other: 3}},
		{"local-last", map[string]uint64{self: 4, other: 3}},
	}
	index := 0
	err = handler.Watch(ctx, resume, changeTestSender(func(frame *pb.WatchChangesResponse) error {
		if frame.GetBootstrap() {
			t.Fatal("resume unexpectedly reset the checkpoint")
		}
		items := frame.GetInvalidations()
		if len(items) == 0 {
			return nil
		}
		if len(items) != 1 || items[0].GetVertexKey() != want[index].key {
			t.Fatalf("retained frame %d arrived out of local order: %v", index, frame)
		}
		checkCursor(frame, want[index].next)
		index++
		if index == len(want) {
			return stop
		}
		return nil
	}))
	if !errors.Is(err, stop) || index != len(want) {
		t.Fatalf("the same responder failed to resume retained progress: got %d changes, err=%v", index, err)
	}

	// Origin 0x21 sorts first and has a retained gap from an empty cursor.
	// Errors from the later Origin's proof must take priority over that gap.
	stale := func() error {
		var admissionErr error
		if err := executor.withReplicationSubscribeCut(func(<-chan struct{}) {
			_, _, admissionErr = handler.readChangeStartAtCut(ctx, false, map[string]uint64{})
		}); err != nil {
			return err
		}
		return admissionErr
	}
	if err := stale(); connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "gapped: origin "+other) {
		t.Fatalf("expected the earlier retained gap on a healthy cut: %v", err)
	}
	changeTestAlterOrigin(t, target, selfID)
	if err := stale(); connect.CodeOf(err) != connect.CodeDataLoss {
		t.Fatalf("retained gap masked a later invalid Origin: %v", err)
	}
	for _, req := range []*pb.WatchChangesRequest{bootstrap, resume} {
		err := handler.Watch(ctx, req, changeTestSender(func(frame *pb.WatchChangesResponse) error {
			t.Fatalf("uncertified Origin exposed a CDC frame: %v", frame)
			return nil
		}))
		if connect.CodeOf(err) != connect.CodeDataLoss || err.Error() != changeInvalidSource().Error() {
			t.Fatalf("uncertified Origin leaked details: %v", err)
		}
	}
	if metrics.started != 2 || metrics.ended != 2 {
		t.Fatalf("rejected cut registered a stream: %+v", metrics)
	}
}

func changeTestAlterOrigin(t *testing.T, runtime *ServingRuntime, id hlc.NodeID) {
	t.Helper()
	if err := runtime.GraphStore().Update(func(gen uint64, snap *tarp.Snapshot, batch *tarp.WriteBatch) error {
		key := tarpOriginKey(gen, id)
		raw, err := snap.Get(key)
		if err != nil {
			return err
		}
		state, err := readTarpOrigin(raw, id)
		if err != nil {
			return err
		}
		state.LastHLC.Logical++
		batch.Put(key, encodeTarpOrigin(state.LastSeq, state.LastHLC))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestChangesOriginBoundAppliesToBothStarts(t *testing.T) {
	log := mutationlog.New(mutationlog.Options{Capacity: 1})
	t.Cleanup(func() { _ = log.Close() })
	clock := hlc.New(hlc.NodeID{1}, hlc.Options{})
	executor := NewExecutor(graphcache.NewGraphCache[string, *pb.Vertex](time.Hour)).WithReplication(log, clock, nil).WithDataNamespace()
	handler, err := NewChangeService(executor, ChangeServiceOptions{
		CursorKeys: []ChangeCursorKey{{Version: 1, Key: [32]byte{1}}}, CurrentKeyVersion: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	record := func(i int) {
		id := hlc.NodeID{byte(i + 1)}
		if !executor.origins.Record(id, 1, hlc.Timestamp{NodeID: id, WallNs: 1}) {
			t.Fatal("test origin was not installed", id)
		}
	}
	for i := range maxChangeOrigins {
		record(i)
	}
	from, cursor, err := handler.readChangeStartAtCut(t.Context(), true, nil)
	if err != nil || from != 1 || len(cursor) != maxChangeOrigins {
		t.Fatalf("exact origin cap rejected Bootstrap: from=%d count=%d err=%v", from, len(cursor), err)
	}
	if from, _, err := handler.readChangeStartAtCut(t.Context(), false, cursor); err != nil || from != 1 {
		t.Fatalf("exact origin cap rejected Resume: from=%d err=%v", from, err)
	}
	record(maxChangeOrigins)
	for _, bootstrap := range []bool{true, false} {
		if _, _, err := handler.readChangeStartAtCut(t.Context(), bootstrap, cursor); connect.CodeOf(err) != connect.CodeFailedPrecondition {
			t.Fatalf("over-cap cut admitted Bootstrap=%t: %v", bootstrap, err)
		}
	}
}

func TestNativeWatchResumePrefixBound(t *testing.T) {
	const capacity = 4 * maxChangeOrigins
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](time.Hour)
	runtime, err := OpenGraphDatabase(ctx, t.TempDir(), hlc.NodeID{0x71}, graph, mutationlog.Options{Capacity: capacity, SubscriberBuffer: 4}, keyspace.Version)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.Close() })
	executor := runtime.Executor()
	if err := runtime.CertifyInstallation(executor, runtime.Replication()); err != nil {
		t.Fatal(err)
	}
	metrics := &changeLifecycleMetrics{}
	handler, err := NewChangeService(executor, ChangeServiceOptions{
		CursorKeys: []ChangeCursorKey{{Version: 1, Key: [32]byte{1}}}, CurrentKeyVersion: 1, Metrics: metrics,
	})
	if err != nil {
		t.Fatal(err)
	}
	var borrows, queues atomic.Int64
	ctx = WithChangeQueueAdmission(ctx, func(uint64) (func(), error) {
		borrows.Add(1)
		queues.Add(1)
		return func() { queues.Add(-1) }, nil
	})
	checkDrained := func(t *testing.T, admitted int) {
		t.Helper()
		if got, active, pins := borrows.Load(), queues.Load(), runtime.GraphStore().StorageObservation().GraphReadViews; got != int64(admitted) || active != 0 || pins != 0 ||
			metrics.started != admitted || metrics.ended != admitted {
			t.Fatalf("admitted=%d queue borrows=%d active=%d Graph pins=%d metrics=%+v", admitted, got, active, pins, metrics)
		}
	}
	bootstrap := &pb.WatchChangesRequest{Bootstrap: true, Prefix: "watch:", Projection: pb.ChangeProjection_CHANGE_PROJECTION_IDENTITY}
	stop := errors.New("test sender stopped")
	var cursor []byte
	if err := handler.Watch(ctx, bootstrap, changeTestSender(func(frame *pb.WatchChangesResponse) error {
		if !frame.GetBootstrap() || len(frame.GetInvalidations()) != 0 {
			t.Fatalf("empty cut bootstrap = %v", frame)
		}
		cursor = bytes.Clone(frame.GetCursor())
		return stop
	})); !errors.Is(err, stop) || len(cursor) == 0 {
		t.Fatalf("initial bootstrap = %v", err)
	}
	resume := &pb.WatchChangesRequest{Prefix: bootstrap.GetPrefix(), Projection: bootstrap.GetProjection(), Cursor: cursor}
	originFor := func(i int) hlc.NodeID {
		// Descending Origin order differs from retained local sequence order.
		n := capacity - i
		return hlc.NodeID{0x34, byte(n >> 8), byte(n)}
	}
	keyFor := func(i int) string { return "watch:" + strconv.Itoa(i) }
	readProof := func(t *testing.T, next map[string]uint64, wantRows int) (uint64, error) {
		t.Helper()
		var proof nativeChangeResumeProof
		var from uint64
		var resumeErr error
		if err := executor.withReplicationSubscribeCut(func(<-chan struct{}) {
			refs := 0
			for entry := range runtime.log.RetainedReferences() {
				ref, ok := entry.Op.(relayOrigin)
				if !ok || ref.Origin != originFor(refs) || ref.Seq != 1 || ref.bytes == 0 || entry.Seq != uint64(refs+1) {
					t.Fatalf("unexpected compact reference at local sequence %d", entry.Seq)
				}
				refs++
			}
			if refs != wantRows || runtime.log.Cap() != capacity {
				t.Fatalf("retained references=%d, capacity=%d; want %d/%d", refs, runtime.log.Cap(), wantRows, capacity)
			}
			from, resumeErr = proof.resumeAtCut(ctx, executor, next, runtime.log.RetainedReferences(), uint64(refs+1))
			t.Logf("relay_capacity=%d compact_refs=%d proof_slots=%d populated_slots=%d over_limit=%t from_local=%d",
				runtime.log.Cap(), refs, len(proof.origins), proof.count, proof.overLimit, from)
		}); err != nil {
			t.Fatal(err)
		}
		wantSlots := min(wantRows, maxChangeOrigins)
		if len(proof.origins) != maxChangeOrigins || proof.count != wantSlots || proof.overLimit != (wantRows > maxChangeOrigins) {
			t.Fatalf("unbounded or incomplete proof: slots=%d used=%d overLimit=%t", len(proof.origins), proof.count, proof.overLimit)
		}
		for i, row := range proof.origins[:proof.count] {
			if row.origin != originFor(wantRows-1-i) || row.last != 1 || row.prefix.next != 2 || row.prefix.gap != 0 {
				t.Fatalf("ordered proof slot %d has incorrect retained evidence: %+v", i, row)
			}
		}
		return from, resumeErr
	}
	refuse := func(t *testing.T, want error) {
		t.Helper()
		err := handler.Watch(ctx, resume, changeTestSender(func(frame *pb.WatchChangesResponse) error {
			t.Fatalf("refused resume emitted a frame: %v", frame)
			return nil
		}))
		if connect.CodeOf(err) != connect.CodeOf(want) || err.Error() != want.Error() {
			t.Fatalf("resume = %v, want %v", err, want)
		}
		checkDrained(t, 2)
		t.Logf("refused_start status=%s frames=0 new_queue_borrows=0 active_queues=0 Graph_pins=0", connect.CodeOf(err))
	}
	published := 0
	for _, group := range []struct {
		name string
		rows int
	}{{"AtCap", maxChangeOrigins}, {"OnePast", maxChangeOrigins + 1}, {"Triple", 3 * maxChangeOrigins}} {
		for ; published < group.rows; published++ {
			mutation := resumeFrontierMutation(executor, originFor(published), 1)
			mutation.GetOp().GetPutVertex().GetVertex().Key = keyspace.DataPrefix + keyFor(published)
			if err := executor.ApplyMutation(ctx, mutation); err != nil {
				t.Fatalf("normal Apply at Origin %d: %v", published+1, err)
			}
		}
		t.Run(group.name, func(t *testing.T) {
			from, err := readProof(t, nil, group.rows)
			if group.rows > maxChangeOrigins {
				if from != 0 || connect.CodeOf(err) != connect.CodeFailedPrecondition {
					t.Fatalf("over-limit proof = %d, %v", from, err)
				}
				refuse(t, changeGapError())
				return
			}
			if err != nil || from != 1 {
				t.Fatalf("exact-fit proof skipped retained replay: %d, %v", from, err)
			}
			index := 0
			next := make(map[string]uint64)
			err = handler.Watch(ctx, resume, changeTestSender(func(frame *pb.WatchChangesResponse) error {
				if frame.GetBootstrap() {
					t.Fatal("resume emitted a new bootstrap")
				}
				if len(frame.GetInvalidations()) == 0 {
					return nil
				}
				if items := frame.GetInvalidations(); len(items) != 1 || items[0].GetVertexKey() != keyFor(index) {
					t.Fatalf("retained local sequence %d = %v", index+1, frame)
				}
				id := originFor(index)
				next[hex.EncodeToString(id[:])] = 2
				got, err := handler.cursors.open(frame.GetCursor(), [32]byte{}, changeRequestBinding(resume), handler.now())
				if err != nil || !maps.Equal(got, next) {
					t.Fatalf("cursor did not settle exact positions after %d frames: %v", index+1, err)
				}
				index++
				if index == group.rows {
					return stop
				}
				return nil
			}))
			if !errors.Is(err, stop) || index != group.rows {
				t.Fatalf("exact-fit retained replay delivered %d frames: %v", index, err)
			}
			checkDrained(t, 2)
			if from, err := readProof(t, next, group.rows); err != nil || from != uint64(group.rows+1) {
				t.Fatalf("terminal opaque cursor did not reach the live tail: %d, %v", from, err)
			}
			t.Logf("exact_fit_replay ordered_frames=%d final_positions=%d next_local=%d", index, len(next), group.rows+1)
		})
	}
	t.Run("CanceledAfterReferences", func(t *testing.T) {
		late, stopScan := context.WithCancel(ctx)
		defer stopScan()
		var proof nativeChangeResumeProof
		var startErr error
		if err := executor.withReplicationSubscribeCut(func(<-chan struct{}) {
			_, startErr = proof.resumeAtCut(late, executor, nil, func(yield func(mutationlog.Entry) bool) {
				runtime.log.RetainedReferences()(yield)
				stopScan()
			}, uint64(published+1))
		}); err != nil {
			t.Fatal(err)
		}
		if !proof.overLimit || connect.CodeOf(startErr) != connect.CodeCanceled {
			t.Fatalf("deferred overflow masked cancellation: %v", startErr)
		}
		checkDrained(t, 2)
		t.Logf("post_reference_cancellation status=%s proof_slots=%d", connect.CodeOf(startErr), proof.count)
	})
	t.Run("LaterOriginRootFault", func(t *testing.T) {
		changeTestAlterOrigin(t, runtime, originFor(0)) // Sorts beyond the retained proof slots.
		refuse(t, changeInvalidSource())
	})
}
