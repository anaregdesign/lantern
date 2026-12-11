package dataruntime

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	"github.com/anaregdesign/lantern/core/storage/scratch"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/decisiontrace"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/prototime"
	"github.com/anaregdesign/lantern/server/replication"
	"github.com/anaregdesign/tarp"
	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestStagedPublicationAcquisitionPanicReleasesCuts(t *testing.T) {
	for _, stage := range []string{"origin_lock_wait", "receipt_begin"} {
		t.Run(stage, func(t *testing.T) {
			s := &Executor{}
			func() {
				defer func() {
					if got := recover(); got != stage {
						t.Fatalf("acquisition panic = %v", got)
					}
				}()
				pub := stagedPublication{service: s, observe: func(_ context.Context, point string) {
					if point == stage {
						panic(point)
					}
				}}
				defer pub.leave()
				_ = pub.enterLocal(t.Context())
			}()
			if !s.replicationCutMu.TryLock() {
				t.Fatal("replication cut remained locked")
			}
			defer s.replicationCutMu.Unlock()
			if !s.receiptOriginCutMu.TryLock() {
				t.Fatal("origin cut remained locked")
			}
			s.receiptOriginCutMu.Unlock()
		})
	}
}

func TestStagedPublicationRecoveryClassification(t *testing.T) {
	knownCommit := &mutationlog.CommittedWALInterruption{Cause: graphstore.ErrInvalidRow}
	for _, tc := range []struct {
		err  error
		want publicationDisposition
	}{
		{nil, publicationPublished},
		{&mutationlog.DefiniteWALAbort{Cause: mutationlog.ErrSeqExhausted}, publicationNotApplied},
		{mutationlog.ErrPublicationInterrupted, publicationInterrupted},
		{knownCommit, publicationInterrupted},
		{fmt.Errorf("nested commit assertion: %w", knownCommit), publicationIndeterminate},
		{errors.Join(mutationlog.ErrWALIndeterminate, knownCommit), publicationIndeterminate},
		{errors.Join(mutationlog.ErrWALIndeterminate, mutationlog.ErrPublicationInterrupted), publicationIndeterminate},
		{&mutationlog.DefiniteWALAbort{Cause: mutationlog.ErrPublicationInterrupted}, publicationIndeterminate},
	} {
		if got := classifyPublication(tc.err); got != tc.want {
			t.Errorf("classifyPublication(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}

	for _, uncertainty := range []error{mutationlog.ErrWALIndeterminate, mutationlog.ErrPublicationInterrupted} {
		for _, err := range []error{&mutationlog.DefiniteWALAbort{Cause: uncertainty},
			fmt.Errorf("wrapped abort: %w", &mutationlog.DefiniteWALAbort{Cause: uncertainty})} {
			if !stagedPublicationRequiresRecovery(err) {
				t.Errorf("typed abort containing uncertainty classified as safe: %v", err)
			}
		}
		for _, abort := range []error{mutationlog.ErrClosed, mutationlog.ErrSeqExhausted,
			&mutationlog.DefiniteWALAbort{Cause: errors.New("claimed abort")}} {
			for _, joined := range []error{errors.Join(uncertainty, abort), errors.Join(abort, uncertainty)} {
				for _, err := range []error{joined, fmt.Errorf("wrapped publication: %w", joined)} {
					if !stagedPublicationRequiresRecovery(err) {
						t.Errorf("uncertain publication classified as safe: %v", err)
					}
				}
			}
		}
	}
	for _, err := range []error{nil, mutationlog.ErrClosed, mutationlog.ErrSeqExhausted,
		fmt.Errorf("closed: %w", mutationlog.ErrClosed), fmt.Errorf("exhausted: %w", mutationlog.ErrSeqExhausted),
		&mutationlog.DefiniteWALAbort{Cause: context.Canceled},
		fmt.Errorf("wrapped abort: %w", &mutationlog.DefiniteWALAbort{Cause: mutationlog.ErrClosed})} {
		if stagedPublicationRequiresRecovery(err) {
			t.Errorf("proven abort/readiness rejection requires recovery: %v", err)
		}
	}
	for _, err := range []error{errors.New("lost acknowledgement"), context.Canceled,
		context.DeadlineExceeded, mutationlog.ErrLegacyWALUncertain} {
		if !stagedPublicationRequiresRecovery(err) {
			t.Errorf("unproven outcome classified as safe: %v", err)
		}
	}
}

func TestNativeStagedEdgeResetReopensAfterInterruptedSelection(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	rt, s := openNamespacedStoredPrefixRuntime(t, dir)
	if _, err := s.Public().PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: "a", Head: "b", Weight: 2}}); err != nil {
		t.Fatal(err)
	}
	db := rt.GraphStore()
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	key := graphstore.EdgeKey[string]{Tail: keyspace.DataPrefix + "a", Head: keyspace.DataPrefix + "b"}
	interrupt := errors.New("interrupt Edge Reset after Tarp selection")
	var original []byte
	func() {
		defer func() {
			if got := recover(); got != interrupt {
				t.Fatalf("publication panic = %v, want %v", got, interrupt)
			}
		}()
		gate := s.lockPublicationGate("test_interrupted_edge_reset", false)
		defer gate.Unlock()
		if err := s.prepareLocalMutationLocked(); err != nil {
			t.Fatal(err)
		}
		stamp := s.clock.Now()
		publication := stagedPublication{service: s}
		defer publication.leave()
		if err := publication.enterOrigin(ctx); err != nil {
			t.Fatal(err)
		}
		stage, err := rt.graph.BeginStoredLocalEdgePuts(ctx, []graphcache.EdgeItem[string]{{Tail: key.Tail, Head: key.Head, Weight: 7}}, stamp, nil)
		if err != nil || stage == nil {
			t.Fatalf("staged Edge Reset = %v, %v", stage, err)
		}
		publication.graph = stage
		outcomes := stage.Result()
		op := replicatedPutEdgesMutation([]*pb.Edge{{Tail: key.Tail, Head: key.Head, Weight: 7}}, outcomes)
		if op == nil {
			t.Fatalf("Edge Reset outcomes = %v", outcomes)
		}
		effect, err := newGraphPutEffectEnvelope(s.newLocalMutationLocked(op, stamp), acceptedPutOutcomes(outcomes))
		if err != nil {
			t.Fatal(err)
		}
		original, err = encodeRelayRecord(effect, 0)
		if err != nil {
			t.Fatal(err)
		}
		publication.applyWindow = func(_, _ uint64, active bool) {
			if !active && db.CommittedRevision() == old.Revision+1 {
				panic(interrupt)
			}
		}
		retained, err := publication.commitEdgeReset(ctx, stage, effect, stamp, true)
		t.Fatalf("interrupted Edge Reset returned %d owners, %v", len(retained), err)
	}()
	if !s.receiptCommitFaulted || s.pendingLocalMutation != nil || s.LocalSeq(rt.NodeID()) != 1 {
		t.Fatal("interrupted Edge Reset acknowledged Origin or was retained for append-only repair")
	}
	rows, err := diskRows()
	if err != nil {
		t.Fatal(err)
	}
	if source, found, err := rows.GetSource(old.Snapshot, old.Generation, key, graphstore.SourceID{}); err != nil || !found || source.Weight != 2 {
		t.Fatalf("old pin Source = %v, %t, %v", source, found, err)
	}
	if err := errors.Join(old.Close(), rt.Close()); err != nil {
		t.Fatal(err)
	}
	reopened, service := openNamespacedStoredPrefixRuntime(t, dir)
	edge, err := service.Public().GetEdge(ctx, &pb.GetEdgeRequest{Tail: "a", Head: "b"})
	if err != nil || edge.GetEdge().GetWeight() != 7 || service.LocalSeq(reopened.NodeID()) != 2 {
		t.Fatalf("reopened Edge Reset = %v, %v", edge, err)
	}
	entries := mustRetainedPayloads(t, reopened.log)
	if len(entries) != 2 {
		t.Fatalf("reopened Relay count = %d", len(entries))
	}
	actual, err := encodeRelayRecord(entries[1].Op, 0)
	if err != nil || !bytes.Equal(original, actual) {
		t.Fatalf("reopened Relay changed the original Edge Reset: %v", err)
	}
}

func TestNativeStagedGraphPublicationReopensAfterInterruptedRelease(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	rt := openSparseTarpGraphOnlyTestRuntime(t, dir, 1, keyspace.Version)
	s := rt.Executor()
	rt.tarp.trackSearch = true
	key, err := keyspace.LogicalKey("selected").Encode()
	if err != nil {
		t.Fatal(err)
	}
	vertex := func(value string) *pb.Vertex {
		return &pb.Vertex{Key: string(key), Value: &pb.Vertex_String_{String_: value}}
	}
	prior, next := vertex("prior"), vertex("committed")
	if _, err := s.PutVertex(ctx, &pb.PutVertexRequest{Vertex: prior}); err != nil {
		t.Fatal(err)
	}
	db := rt.GraphStore()
	old, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = old.Close() })
	oldSearch, err := readTarpSearchCut(ctx, old.Snapshot, old.Generation)
	if err != nil {
		t.Fatal(err)
	}
	oldRelay, err := rt.TarpBackupWitness(old.Snapshot, old.Generation)
	if err != nil || oldRelay.LocalSeq != 1 {
		t.Fatalf("initial relay = %+v, %v", oldRelay, err)
	}
	var original []byte
	var stamp hlc.Timestamp
	interrupt := errors.New("interrupt native publication after Tarp Apply")
	func() {
		defer func() {
			if got := recover(); got != interrupt {
				t.Fatalf("publication panic = %v, want %v", got, interrupt)
			}
		}()
		gate := s.lockPublicationGate("test_native_interrupted_put", false)
		defer gate.Unlock()
		if err := s.admitOriginWrite(ctx, rt.NodeID(), 1, false); err != nil {
			t.Fatal(err)
		}
		stamp = s.clock.Now()
		items := []graphcache.VertexItem[string, *pb.Vertex]{{Key: string(key), Value: next}}
		stage, err := rt.graph.BeginGraphOnlyVertexPut(ctx, items, stamp, false, nil)
		if err != nil {
			t.Fatal(err)
		}
		publication := stagedPublication{service: s, graph: stage}
		defer publication.leave()
		effect, err := s.localVertexPutEffectLocked(items, stage.Result().Outcomes, stamp)
		if err != nil || effect == nil {
			t.Fatalf("staged effect = %v, %v", effect, err)
		}
		original, err = encodeRelayRecord(effect, 0)
		if err != nil {
			t.Fatal(err)
		}
		entered := false
		publication.applyWindow = func(generation, revision uint64, active bool) {
			if generation != old.Generation || revision != old.Revision {
				t.Fatalf("Apply base = (%d, %d), want (%d, %d)", generation, revision, old.Generation, old.Revision)
			}
			if active {
				entered = true
				return
			}
			if selected := db.CommittedRevision(); !entered || selected != old.Revision+1 {
				t.Fatalf("Apply did not select one durable revision: entered=%t revision=%d", entered, selected)
			}
			panic(interrupt)
		}
		writer := &localVertexWALWriter{StorageRowWriter: stage, effect: effect}
		disposition, err := publication.commitGraph(ctx, effect, effect.Mutation, stamp, writer, nil, stage.Commit)
		t.Fatalf("interrupted native commit returned %v, %v", disposition, err)
	}()
	if !s.receiptCommitFaulted || s.pendingLocalMutation != nil {
		t.Fatal("interrupted native commit did not fence writes or was retained for append-only repair")
	}
	if _, err := s.PutVertex(ctx, &pb.PutVertexRequest{Vertex: next}); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("write crossed the interrupted cut: %v", err)
	}
	if seq, err := s.CommittedOriginSequence(ctx, rt.NodeID()); err != nil || seq != 1 {
		t.Fatalf("interrupted runtime acknowledged Origin = %d, %v", seq, err)
	}
	rows, err := diskRows()
	if err != nil {
		t.Fatal(err)
	}
	if row, found, err := rows.GetVertex(old.Snapshot, old.Generation, string(key)); err != nil || !found || !proto.Equal(row.Value, prior) {
		t.Fatalf("old Graph pin = %v, %t, %v", row.Value, found, err)
	}
	if cut, err := readTarpSearchCut(ctx, old.Snapshot, old.Generation); err != nil || cut != oldSearch {
		t.Fatalf("old Search pin = %v, %v", cut, err)
	}
	if witness, err := rt.TarpBackupWitness(old.Snapshot, old.Generation); err != nil || witness != oldRelay {
		t.Fatalf("old relay pin = %+v, %v", witness, err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	if err := rt.Close(); err != nil {
		t.Fatal(err)
	}

	reopened := openSparseTarpGraphOnlyTestRuntime(t, dir, 1, keyspace.Version)
	recovered := reopened.Executor()
	if got, err := recovered.GetVertex(ctx, &pb.GetVertexRequest{Key: string(key)}); err != nil || !proto.Equal(got.GetVertex(), next) {
		t.Fatalf("reopened Graph = %v, %v", got, err)
	}
	if seq, err := recovered.CommittedOriginSequence(ctx, reopened.NodeID()); err != nil || seq != 2 {
		t.Fatalf("reopened Origin = %d, %v", seq, err)
	}
	if err := reopened.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		witness, err := reopened.TarpBackupWitness(view.Snapshot, view.Generation)
		if err != nil || witness.LocalSeq != oldRelay.LocalSeq+1 || witness.Digest != tarpEntryDigest(oldRelay.Digest, witness.LocalSeq, original) {
			t.Fatalf("reopened relay = %+v, %v", witness, err)
		}
		cut, err := readTarpSearchCut(ctx, view.Snapshot, view.Generation)
		if err != nil {
			return err
		}
		row, found, err := rows.GetVertex(view.Snapshot, view.Generation, string(key))
		if err != nil || !found || !proto.Equal(row.Value, next) || row.HLC != stamp {
			t.Fatalf("reopened Graph/Search cut = %+v, %t, %v", row, found, err)
		}
		checkSearchJournalPublications(t, view, oldSearch, cut, searchJournalPublication{digest: witness.Digest, keys: []string{string(key)}})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	entry := mustMutationLogEntry(t, reopened.log, oldRelay.LocalSeq+1)
	encoded, err := encodeRelayRecord(entry.Op, 0)
	if err != nil || !bytes.Equal(encoded, original) || entry.HLC != stamp {
		t.Fatalf("reopened relay changed original bytes or HLC: %v", err)
	}
}

func TestStagedGraphPublicationChecksOriginAndCancellationBeforeApply(t *testing.T) {
	log := mutationlog.New(mutationlog.Options{Capacity: 4})
	t.Cleanup(func() { _ = log.Close() })
	origin := hlc.NodeID{1}
	s := NewExecutor(newFakeBackend()).WithReplication(log, hlc.New(origin, hlc.Options{}), nil)
	s.replicationCutMu.Lock()
	defer s.replicationCutMu.Unlock()
	s.receiptOriginCutMu.Lock()
	defer s.receiptOriginCutMu.Unlock()
	stamp := hlc.Timestamp{WallNs: 1, NodeID: origin}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, tc := range []struct {
		name string
		ctx  context.Context
		seq  uint64
		want connect.Code
	}{
		{"gap", t.Context(), 2, connect.CodeInternal},
		{"cancelled", ctx, 1, connect.CodeCanceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mutation := &pb.Mutation{Origin: origin[:], Seq: tc.seq, Hlc: newHLC(stamp.WallNs, origin),
				Op: &pb.MutationOp{Op: &pb.MutationOp_DeleteVertex{DeleteVertex: &pb.DeleteVertexRequest{Key: "key"}}}}
			effect, err := newOwnedGraphDeleteEffectEnvelope(mutation, []int{0})
			if err != nil {
				t.Fatal(err)
			}
			pub := stagedPublication{service: s}
			unexpected := func() { t.Fatal("refused stage reached Graph application or release") }
			err = pub.publishStagedGraph(tc.ctx, effect, stamp, nil, unexpected, unexpected)
			if connect.CodeOf(err) != tc.want || pub.attempted || s.origins.LocalSeq(origin) != 0 || log.Len() != 0 {
				t.Fatalf("refused stage = %v, attempted=%t, origin=%d, log=%d", err, pub.attempted, s.origins.LocalSeq(origin), log.Len())
			}
		})
	}
}

// Exercise each typed adapter through its normal public or ApplyMutation route:
// five local receipt families, five relay families, and standalone Create with
// and without receipts (eleven adapters, twelve runtime/request configurations).
func TestStagedPublicationWALSentinelAcrossAdapters(t *testing.T) {
	fault := errors.New("injected publication interruption")
	for _, failure := range []struct {
		name                      string
		cause                     error
		uncertain, panics, stored bool
	}{
		{name: "WAL closed", cause: mutationlog.ErrClosed, uncertain: true},
		{name: "WAL exhausted", cause: mutationlog.ErrSeqExhausted, uncertain: true},
		{name: "lost acknowledgement", cause: fault, uncertain: true, stored: true},
		{name: "joined WAL evidence", cause: errors.Join(&mutationlog.DefiniteWALAbort{Cause: mutationlog.ErrSeqExhausted}, mutationlog.ErrWALIndeterminate), uncertain: true},
		{name: "WAL panic", cause: fault, panics: true, uncertain: true},
		{name: "after WAL before ring", cause: fault, panics: true, uncertain: true, stored: true},
		{name: "definite closed", cause: &mutationlog.DefiniteWALAbort{Cause: mutationlog.ErrClosed}},
		{name: "definite exhausted", cause: &mutationlog.DefiniteWALAbort{Cause: mutationlog.ErrSeqExhausted}},
	} {
		for _, operation := range []string{"graph mutation", "vertex put", "vertex delete", "edge add", "edge delete", "contribution delete", "create", "create without receipt"} {
			for _, relay := range []bool{false, true} {
				if relay && (operation == "create" || operation == "create without receipt") {
					continue // Create has no distributed absence/arbitration contract.
				}
				t.Run(fmt.Sprintf("%s/%s/relay=%v", failure.name, operation, relay), func(t *testing.T) {
					// WAL classification is independent of elapsed Core admission budgets.
					synctest.Test(t, func(t *testing.T) {
						writes := 0
						var attempted mutationlog.MutationOp
						var durable mutationlog.MutationOp
						wal := receiptEdgeDeleteWALFunc(func(entry mutationlog.Entry) error {
							writes++
							attempted = entry.Op
							if writes == 1 {
								if failure.stored {
									durable = entry.Op
								}
								if failure.panics {
									if failure.stored {
										return nil // Interrupt in CheckReference after this WAL success.
									}
									panic(fault)
								}
								return failure.cause
							}
							return nil
						})
						options := mutationlog.Options{Capacity: 32, WAL: wal}
						if failure.panics && failure.stored {
							options.Retained = interruptedRing{cause: fault}
						}
						f := newReceiptFixtureWithLog(t, hlc.NodeID{0x52}, mutationreceipt.Config{
							Epoch: mutationreceipt.Epoch{0x42}, Retention: time.Hour, MaxEntries: 32, MaxBytes: 1 << 20,
						}, hlc.Options{}, options)
						var diagnostics bytes.Buffer
						f.service.WithLogger(slog.New(slog.NewJSONHandler(&diagnostics,
							&slog.HandlerOptions{Level: slog.LevelWarn})))
						runtime := bindPublicReceiptFixtureForConcurrencyTest(t, f)
						invoke, id, graphRequest := stagedPublicationAdapterCall(t, f, runtime, operation)
						var originalGraphRequest *pb.MutateGraphRequest
						if graphRequest != nil {
							originalGraphRequest = proto.Clone(graphRequest).(*pb.MutateGraphRequest)
						}
						originID := f.service.clock.NodeID()
						if relay {
							origin := newReceiptEdgeDeleteFixtureWithLimits(t, nil, hlc.NodeID{0x51}, 32, 1<<20)
							originRuntime := bindPublicReceiptFixtureForConcurrencyTest(t, origin)
							publish, originReceiptID, _ := stagedPublicationAdapterCall(t, origin, originRuntime, operation)
							if err := publish(); err != nil {
								t.Fatal(err)
							}
							entry := origin.log.RetainedEntries()[0]
							wire, err := entry.Op.(interface{ ReplicationMutation() (*pb.Mutation, error) }).ReplicationMutation()
							if err != nil {
								t.Fatal(err)
							}
							invoke = func() error { return f.service.ApplyMutation(t.Context(), wire) }
							id, originID = originReceiptID, origin.service.clock.NodeID()
						}
						var err error
						var recovered any
						func() {
							defer func() { recovered = recover() }()
							err = invoke()
						}()
						if (recovered != nil) != failure.panics || (failure.panics && recovered != fault) {
							t.Fatalf("unexpected panic %v", recovered)
						}
						if (durable != nil) != failure.stored || (failure.stored && durable != attempted) {
							t.Fatal("durable evidence differs from attempted mutation")
						}
						wantCode := connect.CodeUnavailable
						if errors.Is(failure.cause, mutationlog.ErrSeqExhausted) && !failure.uncertain {
							wantCode = connect.CodeResourceExhausted
						}
						if writes != 1 || !failure.panics && (connect.CodeOf(err) != wantCode || errors.Is(err, mutationlog.ErrWALIndeterminate) != failure.uncertain) {
							t.Fatalf("WAL failure = %v, writes=%d", err, writes)
						}
						if f.service.receiptCommitFaulted != failure.uncertain ||
							(f.service.publicationFaultCount != 0) != failure.uncertain {
							t.Fatalf("service fault=%v count=%d", f.service.receiptCommitFaulted, f.service.publicationFaultCount)
						}
						if f.log.Len() != 0 || f.coordinator.store.Stats().Entries != 0 || f.service.LocalSeq(originID) != 0 {
							t.Fatal("failed WAL attempt published Store/log/origin state")
						}
						for _, key := range []string{"tail", "head"} {
							v, live := f.cache.GetVertex(key)
							if !live || v.GetString_() != "before" {
								t.Fatalf("Vertex rollback lost %s: %v", key, v)
							}
						}
						if _, live := f.cache.GetVertex("created"); live {
							t.Fatal("failed Put leaked a Vertex")
						}
						if weight, live := f.cache.GetWeight("tail", "head"); !live || weight != 3 {
							t.Fatalf("Edge rollback = (%v, %v)", weight, live)
						}
						if _, live := f.cache.GetWeight("head", "tail"); live {
							t.Fatal("failed Create leaked an Edge")
						}
						if relay {
							pending := f.service.pendingMutations[originID][1]
							if pending == nil || pending.localReceipt != attempted {
								t.Fatal("relay lost exact receiver-local WAL evidence")
							}
						}
						if failure.uncertain {
							assertStagedPublicationFaultViews(t, f, id)
							if err := invoke(); connect.CodeOf(err) != connect.CodeFailedPrecondition || writes != 1 {
								t.Fatalf("uncertain retry reached WAL or cleared fail-stop: %v, writes=%d", err, writes)
							}
							poison := mutationlog.ErrWALIndeterminate
							if failure.panics && failure.stored {
								poison = mutationlog.ErrPublicationInterrupted
							}
							if _, err := f.log.CommitWithPostRingPublication("must reject", f.service.clock.Now(), nil); !errors.Is(err, poison) {
								t.Fatalf("Log did not retain poison: %v", err)
							}
						} else {
							status, _, err := f.coordinator.Lookup(id, time.Now())
							if err != nil || status != mutationreceipt.NotYetObserved {
								t.Fatalf("definite abort lookup = %v, %v", status, err)
							}
							retained := attempted
							retry := invoke
							if operation == "graph mutation" && !relay {
								retry = func() error {
									return stagedPublicationDefiniteGraphRetry(t, t.Context(), f, runtime, graphRequest,
										originalGraphRequest, func() int { return writes }, func() mutationlog.MutationOp { return attempted })
								}
							}
							if err := retry(); err != nil || writes != 2 || f.log.Len() != 1 || f.service.LocalSeq(originID) != 1 {
								t.Fatalf("definite retry failed to publish exactly once: %v, writes=%d", err, writes)
							}
							if relay && attempted != retained {
								t.Fatal("definite relay retry replaced immutable evidence")
							}
							if operation != "create without receipt" {
								metadata, ok := receiptWALEnvelopeInfo(attempted)
								status, receipt, err := f.coordinator.Lookup(id, time.Now())
								wantCount := 1
								if operation == "graph mutation" {
									wantCount = 2
								}
								if !ok || len(metadata.receipts) != wantCount || status != mutationreceipt.Confirmed || err != nil ||
									!bytes.Equal(receipt.Result, metadata.receipts[0].Result) {
									t.Fatalf("retry did not retain original receipt result: %v, %v", status, err)
								}
							}
						}
						assertReceiptCommitFaultDiagnostics(t, &diagnostics, failure.uncertain)
					})
				})
			}
		}
	}
}

// CheckReference runs after a successful write and before installing the ring entry.
type interruptedRing struct {
	cause           error
	verifiedThrough uint64
	beforeInterrupt func()
}

func (r interruptedRing) WriteReference(wal mutationlog.WAL, entry mutationlog.Entry, _ mutationlog.RetentionPlanner) (mutationlog.MutationOp, error) {
	return nil, wal.Write(entry)
}

func (r interruptedRing) CheckReference(entry mutationlog.Entry, _ mutationlog.MutationOp) {
	if entry.Seq > r.verifiedThrough {
		if r.beforeInterrupt != nil {
			r.beforeInterrupt()
		}
		panic(r.cause)
	}
}

func (r interruptedRing) Pin() (mutationlog.RetainedReader, error) { return nil, r.cause }

func stagedPublicationAdapterCall(t *testing.T, f receiptEdgeDeleteFixture, runtime *ServingRuntime, operation string) (func() error, mutationreceipt.ID, *pb.MutateGraphRequest) {
	t.Helper()
	for _, key := range []string{"tail", "head"} {
		if err := f.cache.PutVertex(key, &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: "before"}}); err != nil {
			t.Fatal(err)
		}
	}
	contribution := graphcache.ContribID{0x80}
	f.cache.AddEdgeWithExpirationContrib("tail", "head", 3, time.Now().Add(time.Hour), contribution)
	count := 1
	if operation == "graph mutation" {
		count = 2
	}
	context := publicReceiptContext(t, runtime, 0x71, count)
	id, err := mutationreceipt.DecodeID(context.OperationIds[0])
	if err != nil {
		t.Fatal(err)
	}
	var graphRequest *pb.MutateGraphRequest
	if operation == "graph mutation" {
		added := graphcache.ContribID{0x81}
		graphRequest = &pb.MutateGraphRequest{ReceiptContext: context, Items: []*pb.GraphMutationItem{
			{Operation: &pb.GraphMutationItem_PutVertex{PutVertex: &pb.Vertex{Key: "created"}}},
			{Operation: &pb.GraphMutationItem_AddEdge{AddEdge: &pb.GraphMutationEdgeAdd{Edge: &pb.Edge{Tail: "tail", Head: "head", Weight: 2}, ContribId: added[:]}}},
		}}
	}
	return func() error {
		var err error
		switch operation {
		case "graph mutation":
			_, err = f.service.MutateGraph(t.Context(), graphRequest)
		case "vertex put":
			_, err = f.service.PutVertices(t.Context(), &pb.PutVerticesRequest{Vertices: []*pb.Vertex{{Key: "created"}}, IfAbsent: true, ReceiptContext: context})
		case "vertex delete":
			_, err = f.service.DeleteVertices(t.Context(), &pb.DeleteVerticesRequest{Keys: []string{"tail"}, ReceiptContext: context})
		case "edge add":
			added := graphcache.ContribID{0x81}
			_, err = f.service.AddEdges(t.Context(), &pb.AddEdgesRequest{Edges: []*pb.Edge{{Tail: "tail", Head: "head", Weight: 2}}, ContribIds: [][]byte{added[:]}, ReceiptContext: context})
		case "edge delete":
			_, err = f.service.DeleteEdges(t.Context(), &pb.DeleteEdgesRequest{Edges: []*pb.EdgeKey{{Tail: "tail", Head: "head"}}, ReceiptContext: context})
		case "contribution delete":
			_, err = f.service.DeleteEdgeContributions(t.Context(), &pb.DeleteEdgeContributionsRequest{Contributions: []*pb.EdgeContributionKey{{Tail: "tail", Head: "head", ContribId: contribution[:]}}, ReceiptContext: context})
		case "create", "create without receipt":
			request := &pb.CreateEdgesRequest{Edges: []*pb.Edge{{Tail: "head", Head: "tail", Weight: 2}}}
			if operation == "create" {
				request.ReceiptContext = context
			}
			_, err = f.service.CreateEdges(t.Context(), request)
		default:
			t.Fatalf("unknown operation %s", operation)
		}
		return err
	}, id, graphRequest
}

// The WAL sentinel matrix owns durable abort/retry behavior, not successful
// timed Core admission. Only the definite local retry may reacquire its
// pre-WAL admission, with all committed state and the original call intact.
func stagedPublicationDefiniteGraphRetry(t *testing.T, ctx context.Context, f receiptEdgeDeleteFixture, runtime *ServingRuntime,
	request, originalRequest *pb.MutateGraphRequest, walCalls func() int, walOp func() mutationlog.MutationOp,
) error {
	t.Helper()
	if request == nil || originalRequest == nil || !proto.Equal(request, originalRequest) || ctx.Err() != nil || walCalls() != 1 {
		t.Fatal("invalid definite graph retry precondition")
	}
	capture := captureGraphMutationForTest(t)
	beforeGraph := f.cache.SnapshotReplication()
	canonicalizeReceiptReplicationSnapshot(&beforeGraph)
	beforeLog, beforeEvicted := f.log.RetainedEntries(), f.log.Evicted()
	beforeOrigins := f.service.origins.States()
	beforeReceipts, err := captureTestActiveReceipts(runtime)
	if err != nil {
		t.Fatal(err)
	}
	beforeStats := runtime.ReceiptStats()
	beforeFaultCh := f.service.publicationFaultCh
	beforeWALOp := walOp()
	lastHighWater := beforeStats.HighWaterMillis
	assertPublicationFree := func() {
		t.Helper()
		if !f.service.graphMutationAdmission.TryLock() {
			t.Fatal("definite retry retained mixed mutation admission")
		}
		f.service.graphMutationAdmission.Unlock()
		admission := runtime.receipt.operationAdmission
		if !admission.mu.TryLock() {
			t.Fatal("definite retry retained receipt admission ownership")
		}
		readers, exclusive := admission.readers, admission.exclusive
		admission.mu.Unlock()
		if readers != 0 || exclusive {
			t.Fatal("definite retry retained receipt admission", readers, exclusive)
		}
		// Probe exclusive ownership without publishing a transition: the gate's
		// TryLock/Unlock would change its certificate and generation. Shared
		// probes and a stable certificate alone cannot detect leaked readers.
		if !f.service.replicationCutMu.mu.TryLock() {
			t.Fatal("definite retry retained publication ownership")
		}
		defer f.service.replicationCutMu.mu.Unlock()
		certificate := f.service.replicationCutMu.readCertificate.Load()
		if !certificate.stable() || certificate.faulted || f.service.publicationFaultCount != 0 ||
			f.service.receiptCommitFaulted || f.service.snapshotInstallFaulted ||
			f.service.pendingLocalMutation != nil || len(f.service.pendingMutations) != 0 ||
			f.service.pendingCount != 0 || f.service.pendingBytes != 0 ||
			f.service.activeSnapshotInstall.Load() != nil || f.service.publicationFaultCh != beforeFaultCh {
			t.Fatal("definite retry changed publication/fault state")
		}
		if !f.service.receiptOriginCutMu.TryLock() {
			t.Fatal("definite retry retained receipt origin ownership")
		}
		defer f.service.receiptOriginCutMu.Unlock()
		afterGraph := f.cache.SnapshotReplication()
		canonicalizeReceiptReplicationSnapshot(&afterGraph)
		if !reflect.DeepEqual(beforeGraph, afterGraph) {
			t.Fatal("definite retry refusal published graph state")
		}
		if !reflect.DeepEqual(beforeLog, f.log.RetainedEntries()) || f.log.Evicted() != beforeEvicted {
			t.Fatal("definite retry refusal published log state")
		}
		if !reflect.DeepEqual(beforeOrigins, f.service.origins.States()) {
			t.Fatal("definite retry refusal published origin state")
		}
		receipts, snapshotErr := captureTestActiveReceipts(runtime)
		if snapshotErr != nil {
			t.Fatal("definite retry left receipt state unavailable", snapshotErr)
		}
		stats := runtime.ReceiptStats()
		if receipts.Version != beforeReceipts.Version || receipts.Epoch != beforeReceipts.Epoch ||
			receipts.PolicyFingerprint != beforeReceipts.PolicyFingerprint ||
			!reflect.DeepEqual(receipts.Receipts, beforeReceipts.Receipts) ||
			stats.Entries != beforeStats.Entries || stats.Bytes != beforeStats.Bytes ||
			stats.OldestDeadlineMillis != beforeStats.OldestDeadlineMillis ||
			stats.LocalAdmissionRejects != beforeStats.LocalAdmissionRejects ||
			stats.ReplicationCapacityStalls != beforeStats.ReplicationCapacityStalls ||
			stats.NoLongerProvableLookups != beforeStats.NoLongerProvableLookups {
			t.Fatal("definite retry refusal changed committed receipts/accounting", stats)
		}
		// Begin/Abort may retain monotonic clock observations, never new rows.
		if stats.HighWaterMillis < lastHighWater || receipts.ClockHighWaterMillis != stats.HighWaterMillis {
			t.Fatal("definite retry moved receipt clock backwards", stats.HighWaterMillis, lastHighWater)
		}
		lastHighWater = stats.HighWaterMillis
	}
	assertPublicationFree()
	var previousObject uint64
	for attempt := 1; attempt <= 4; attempt++ {
		response, callErr := f.service.MutateGraph(ctx, request)
		stages := stagedPublicationGraphDiagnosticStages(t, capture)
		if object := stages["admission"].Object; object <= previousObject {
			t.Fatal("definite retry reused an admission observation", object, previousObject)
		} else {
			previousObject = object
		}
		t.Logf("definite retry admission attempt=%d WAL calls=%d code=%v stages=%v", attempt, walCalls(), connect.CodeOf(callErr), stages)
		if !proto.Equal(request, originalRequest) {
			t.Fatal("definite retry changed the original request")
		}
		if callErr == nil {
			if response == nil || walCalls() != 2 || stages["publication_enter"].Object == 0 || stages["publication_complete"].Object == 0 {
				t.Fatal("definite retry did not complete its second WAL publication", response, walCalls(), stages)
			}
			return nil
		}
		budgetErr, exactBudget := callErr.(*connect.Error)
		if !exactBudget || budgetErr.Code() != connect.CodeResourceExhausted || budgetErr.Unwrap() != graphcache.ErrGraphMutationBudget ||
			response != nil || ctx.Err() != nil || walCalls() != 1 || walOp() != beforeWALOp ||
			stages["operation_budget"].Object == 0 || stages["graph_begin"].Object == 0 ||
			stages["publication_enter"].Object != 0 || stages["publication_complete"].Object != 0 {
			t.Fatal("definite retry refusal was not publication-free Core admission", response, callErr, ctx.Err(), walCalls(), stages)
		}
		assertPublicationFree()
		if attempt == 4 {
			t.Fatal("Core admission exhausted before definite WAL retry invariant was exercised")
		}
	}
	panic("unreachable definite retry acquisition")
}

func stagedPublicationGraphDiagnosticStages(t *testing.T, capture *decisiontrace.Capture) map[string]decisiontrace.Event {
	t.Helper()
	events, dropped := capture.Drain()
	if dropped != 0 || len(events) == 0 || events[0].Stage != "admission" {
		t.Fatal("missing or lossy definite retry admission observation", events, dropped)
	}
	object := events[0].Object
	stages := make(map[string]decisiontrace.Event, len(events))
	var prior int64
	for _, event := range events {
		if event.Kind != "graph_mutation" || object == 0 || event.Object != object || event.Stage == "" || event.Elapsed < prior {
			t.Fatal("mixed or invalid definite retry observation", event)
		}
		if _, duplicate := stages[event.Stage]; duplicate {
			t.Fatal("duplicate definite retry stage", event)
		}
		prior = event.Elapsed
		stages[event.Stage] = event
	}
	budget := stages["operation_budget"]
	if !budget.HasDeadline || budget.DeadlineLeft > int64(time.Second) {
		t.Fatal("definite retry operation budget changed or was not entered", budget)
	}
	return stages
}

func assertStagedPublicationFaultViews(t *testing.T, f receiptEdgeDeleteFixture, id mutationreceipt.ID) {
	t.Helper()
	select {
	case <-f.service.publicationFaultCh:
	default:
		t.Fatal("publication fault did not invalidate the generation")
	}
	_, _, lookupErr := f.coordinator.Lookup(id, time.Now())
	_, statusErr := f.service.GetReceiptStatus(t.Context(), &pb.GetReceiptStatusRequest{OperationId: id.Bytes()})
	_, readErr := f.service.Public().GetVertex(t.Context(), &pb.GetVertexRequest{Key: "tail"})
	_, peerErr := f.replication.PeerStatus(t.Context(), &pb.PeerStatusRequest{})
	snapshotErr := f.replication.Snapshot(t.Context(), &pb.SnapshotRequest{RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1}, &replicationSnapshotRecorder{})
	subscribeErr := f.replication.Subscribe(t.Context(), &pb.SubscribeRequest{AcceptReceiptEnvelopes: true}, &replicationSubscribeRecorder{})
	for name, err := range map[string]error{"lookup": lookupErr, "status": statusErr, "read": readErr, "peer": peerErr, "snapshot": snapshotErr, "subscribe": subscribeErr} {
		wantCode := connect.CodeFailedPrecondition
		if name == "status" {
			// Preserve receiptLookupError's existing public error mapping.
			wantCode = connect.CodeInternal
		}
		if connect.CodeOf(err) != wantCode {
			t.Errorf("faulted %s exposed a view: %v", name, err)
		}
	}
}

func TestStagedPublicationHeldWALSentinelRejectsWaitingViews(t *testing.T) {
	for _, operation := range []string{"edge delete", "graph mutation"} {
		t.Run(operation, func(t *testing.T) {
			entered := make(chan struct{})
			release := make(chan struct{})
			f := newReceiptEdgeDeleteFixture(t, receiptEdgeDeleteWALFunc(func(mutationlog.Entry) error {
				close(entered)
				<-release
				return mutationlog.ErrClosed
			}))
			defer func() {
				select {
				case <-release:
				default:
					close(release)
				}
			}()
			runtime := bindPublicReceiptFixtureForConcurrencyTest(t, f)
			invoke, id, _ := stagedPublicationAdapterCall(t, f, runtime, operation)
			var capture *decisiontrace.Capture
			if operation == "graph mutation" {
				capture = captureGraphMutationForTest(t)
			}
			failAdmission := func(outcome string, returned bool, callErr error) {
				t.Helper()
				var events []decisiontrace.Event
				var dropped uint64
				if capture != nil {
					events, dropped = capture.Drain()
				}
				budgetErr, exactBudget := callErr.(*connect.Error)
				exactBudget = exactBudget && budgetErr.Code() == connect.CodeResourceExhausted &&
					budgetErr.Unwrap() == graphcache.ErrGraphMutationBudget
				t.Fatalf("WAL not reached: outcome=%s returned=%v error=%v error_type=%T code=%v exact_graph_budget=%v caller_error=%v trace_dropped=%d trace=%v",
					outcome, returned, callErr, callErr, connect.CodeOf(callErr), exactBudget, t.Context().Err(), dropped, events)
			}
			committed := make(chan error, 1)
			go func() { committed <- invoke() }()
			select {
			case <-entered:
				if capture != nil {
					// Later mixed waiters are a different admission observation.
					capture.Stop()
				}
			case err := <-committed:
				failAdmission("returned_before_wal", true, err)
			case <-time.After(time.Second):
				// Observe only what is already ready. A pending result or missing
				// trace stage is not proof of nonexecution; keep the original limit.
				select {
				case err := <-committed:
					failAdmission("deadline_result_ready", true, err)
				default:
					failAdmission("deadline_result_pending", false, nil)
				}
			}
			if operation == "graph mutation" {
				if _, err := f.service.MutateGraph(t.Context(), graphMutationTestRequest(t, runtime, 0x69)); connect.CodeOf(err) != connect.CodeResourceExhausted {
					t.Fatalf("mixed waiter was queued: %v", err)
				}
			}
			views := map[string]func() error{
				"read": func() error {
					_, err := f.service.Public().GetVertex(t.Context(), &pb.GetVertexRequest{Key: "tail"})
					return err
				},
				"receipt": func() error {
					_, err := f.service.GetReceiptStatus(t.Context(), &pb.GetReceiptStatusRequest{OperationId: id.Bytes()})
					return err
				},
				"peer": func() error {
					_, err := f.replication.PeerStatus(t.Context(), &pb.PeerStatusRequest{})
					return err
				},
				"snapshot": func() error {
					return f.replication.Snapshot(t.Context(), &pb.SnapshotRequest{RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1}, &replicationSnapshotRecorder{})
				},
			}
			completed := make(chan error, len(views))
			started := make(chan struct{}, len(views))
			for name, read := range views {
				go func() {
					started <- struct{}{}
					err := read()
					wantCode := connect.CodeFailedPrecondition
					if name == "receipt" {
						wantCode = connect.CodeInternal
					}
					if connect.CodeOf(err) != wantCode {
						completed <- fmt.Errorf("waiting %s returned %v", name, err)
						return
					}
					completed <- nil
				}()
			}
			for range views {
				<-started
			}
			select {
			case err := <-completed:
				t.Fatalf("view completed while WAL was held: %v", err)
			case <-time.After(25 * time.Millisecond):
			}
			close(release)
			if err := waitReceiptTest(t, "held WAL completion", committed); !errors.Is(err, mutationlog.ErrWALIndeterminate) {
				t.Fatalf("held WAL outcome = %v", err)
			}
			for range views {
				select {
				case err := <-completed:
					if err != nil {
						t.Error(err)
					}
				case <-time.After(time.Second):
					t.Fatal("view did not resolve after WAL failure")
				}
			}
		})
	}
}

func TestStagedPublicationUncertaintyThenPanicFaultsOnce(t *testing.T) {
	walFailure := fmt.Errorf("private WAL evidence: %w", mutationlog.ErrClosed)
	f := newReceiptEdgeDeleteFixture(t, receiptEdgeDeleteWALFunc(func(mutationlog.Entry) error { return walFailure }))
	var diagnostics bytes.Buffer
	f.service.WithLogger(slog.New(slog.NewJSONHandler(&diagnostics,
		&slog.HandlerOptions{Level: slog.LevelWarn})))
	const interruption = "cleanup interrupted after uncertain WAL"
	var recovered any
	func() {
		defer func() { recovered = recover() }()
		f.service.replicationCutMu.Lock()
		defer f.service.replicationCutMu.Unlock()
		f.service.receiptOriginCutMu.Lock()
		defer f.service.receiptOriginCutMu.Unlock()
		publication := stagedPublication{service: f.service}
		defer publication.failClosedOnPanic()
		if err := publication.commit("fault proof", f.service.clock.Now(), nil, func() {
			t.Error("uncertain WAL reached graph release")
		}, nil, nil); !errors.Is(err, mutationlog.ErrWALIndeterminate) || !errors.Is(err, walFailure) {
			t.Fatalf("WAL outcome = %v", err)
		}
		panic(interruption)
	}()
	if recovered != interruption || !f.service.receiptCommitFaulted || f.service.publicationFaultCount != 1 {
		t.Fatalf("panic=%v fault=%v count=%d", recovered, f.service.receiptCommitFaulted, f.service.publicationFaultCount)
	}
	select {
	case <-f.service.publicationFaultCh:
	default:
		t.Fatal("fault generation remained open")
	}
	assertReceiptCommitFaultDiagnostics(t, &diagnostics, true, "private WAL evidence", interruption)
}

func TestStagedPublicationLostAcknowledgementFencesAndPreservesOriginalEvidence(t *testing.T) {
	for _, sentinel := range []error{mutationlog.ErrClosed, mutationlog.ErrSeqExhausted} {
		t.Run(sentinel.Error(), func(t *testing.T) {
			var durable mutationlog.Entry
			wal := receiptEdgeDeleteWALFunc(func(entry mutationlog.Entry) error {
				durable = entry
				return sentinel // durable success, lost acknowledgement
			})
			f := newReceiptVertexPutFixture(t, wal, hlc.NodeID{0x74}, 8, nil)
			call := receiptVertexPutTestCall(t, f.epoch, 0x79, true,
				&pb.Vertex{Key: "durable", Value: &pb.Vertex_String_{String_: "original"}})
			if _, err := f.coordinator.commitVertexPut(t.Context(), call); !errors.Is(err, mutationlog.ErrWALIndeterminate) {
				t.Fatalf("lost acknowledgement = %v", err)
			}
			if _, live := f.cache.GetVertex("durable"); live || f.log.Len() != 0 || f.store.Stats().Entries != 0 || !f.service.receiptCommitFaulted {
				t.Fatal("uncertain local generation did not roll back and fault")
			}
			if _, _, err := f.coordinator.Lookup(call.Items[0].ID, time.Now()); connect.CodeOf(err) != connect.CodeFailedPrecondition {
				t.Fatalf("old generation exposed absence: %v", err)
			}
			metadata, ok := receiptWALEnvelopeInfo(durable.Op)
			if !ok || len(metadata.receipts) != 1 {
				t.Fatal("lost durable receipt evidence")
			}
			if metadata.receipts[0].ID != call.Items[0].ID || metadata.originSeq != 1 {
				t.Fatal("lost acknowledgement did not preserve the original decision")
			}
		})
	}
}

func TestStagedPublicationReleaseAndPanicBoundaries(t *testing.T) {
	for _, phase := range []string{"before WAL", "during release", "after publication", "success"} {
		t.Run(phase, func(t *testing.T) {
			walWritten := false
			f := newReceiptEdgeDeleteFixture(t, receiptEdgeDeleteWALFunc(func(mutationlog.Entry) error {
				walWritten = true
				return nil
			}))
			var diagnostics bytes.Buffer
			f.service.WithLogger(slog.New(slog.NewJSONHandler(&diagnostics,
				&slog.HandlerOptions{Level: slog.LevelWarn})))
			f.cache.AddEdge("tail", "head", 3)
			call := receiptDeleteCall(t, f.epoch, graphcache.EdgeKey[string]{Tail: "tail", Head: "head"})
			keys, intents, err := prepareEdgeDeleteReceiptCall(call, f.service.namespaceFormat)
			if err != nil {
				t.Fatal(err)
			}
			panicValue := errors.New("publication boundary interrupted")
			var recovered any
			func() {
				defer func() { recovered = recover() }()
				s := f.service
				s.replicationCutMu.Lock()
				defer s.replicationCutMu.Unlock()
				s.receiptOriginCutMu.Lock()
				defer s.receiptOriginCutMu.Unlock()
				publication := stagedPublication{service: s}
				defer publication.failClosedOnPanic()
				store, err := f.coordinator.store.Begin(time.Now())
				if err != nil {
					t.Fatal(err)
				}
				defer store.Abort()
				if _, _, err := store.Classify(intents); err != nil {
					t.Fatal(err)
				}
				if err := store.Reserve([][]byte{{1}}); err != nil {
					t.Fatal(err)
				}
				ts := s.clock.Now()
				graph, err := f.cache.BeginEdgeDelete(keys, ts, time.Now().Add(time.Hour))
				if err != nil {
					t.Fatal(err)
				}
				defer graph.Abort()
				origin, ok := s.origins.stageNext(ts.NodeID, 1, ts)
				if !ok {
					t.Fatal("origin stage rejected")
				}
				defer origin.Abort()
				if err := store.Stage(); err != nil {
					t.Fatal(err)
				}
				if phase == "before WAL" {
					panic(panicValue)
				}
				err = publication.commit("staged publication proof", ts, store, func() {
					if !walWritten {
						t.Error("graph release preceded WAL success")
					}
					// A completed raw Store read proves its release precedes the
					// graph callback. The origin gate must still be held here.
					read := make(chan mutationreceipt.Status, 1)
					go func() {
						status, _, _ := f.coordinator.store.Lookup(call.Items[0].ID, time.Now())
						read <- status
					}()
					select {
					case status := <-read:
						if status != mutationreceipt.Confirmed {
							t.Errorf("post-ring Store status = %v", status)
						}
					case <-time.After(time.Second):
						panic("Store remained locked during graph release")
					}
					if s.origins.mu.TryLock() {
						s.origins.mu.Unlock()
						t.Error("origin released before graph")
					}
					if s.replicationCutMu.TryLock() {
						s.replicationCutMu.Unlock()
						t.Error("outer publication gate released before graph")
					}
					if phase == "during release" {
						panic(panicValue)
					}
					graph.Commit()
				}, origin, nil)
				if err != nil {
					t.Fatal(err)
				}
				if phase == "after publication" {
					panic(panicValue)
				}
			}()
			if (phase == "success" && recovered != nil) || (phase != "success" && recovered != panicValue) {
				t.Fatalf("recovered = %v", recovered)
			}
			faulted := phase == "during release" || phase == "after publication"
			if f.service.receiptCommitFaulted != faulted {
				t.Fatalf("service faulted = %v, want %v", f.service.receiptCommitFaulted, faulted)
			}
			assertReceiptCommitFaultDiagnostics(t, &diagnostics, faulted, panicValue.Error())
			status, _, lookupErr := f.coordinator.Lookup(call.Items[0].ID, time.Now())
			if faulted {
				if connect.CodeOf(lookupErr) != connect.CodeFailedPrecondition {
					t.Fatalf("partial publication exposed receipt status %v, %v", status, lookupErr)
				}
			} else if lookupErr != nil || (phase == "success" && status != mutationreceipt.Confirmed) ||
				(phase == "before WAL" && status != mutationreceipt.NotYetObserved) {
				t.Fatalf("receipt lookup = %v, %v", status, lookupErr)
			}
			_, live := f.cache.GetWeight("tail", "head")
			rolledBack := phase == "before WAL" || phase == "during release"
			if live != rolledBack || (f.service.origins.LocalSeq(f.service.clock.NodeID()) == 0) != rolledBack {
				t.Fatal("graph/origin resolution differs from publication boundary")
			}
			if phase == "during release" {
				if f.log.Len() != 1 {
					t.Fatal("release panic did not follow ring installation")
				}
				_, err := f.log.CommitWithPostRingPublication("must reject", f.service.clock.Now(), nil)
				if !errors.Is(err, mutationlog.ErrPublicationInterrupted) {
					t.Fatalf("interrupted log accepted later publication: %v", err)
				}
			}
		})
	}
}

// assertReceiptCommitFaultDiagnostics checks only this setter's fixed schema;
// existing error/panic identity and fail-stop assertions remain in each caller.
func assertReceiptCommitFaultDiagnostics(t *testing.T, diagnostics *bytes.Buffer, want bool, privateValues ...string) {
	t.Helper()
	for _, private := range privateValues {
		if bytes.Contains(diagnostics.Bytes(), []byte(private)) {
			t.Fatal("receipt fault diagnostic exposed private error or panic text")
		}
	}
	raw := bytes.TrimSpace(diagnostics.Bytes())
	if !want {
		if len(raw) != 0 {
			t.Fatalf("safe staged publication emitted a fault diagnostic: %s", raw)
		}
		return
	}
	lines := bytes.Split(raw, []byte{'\n'})
	if len(lines) != 1 {
		t.Fatalf("first receipt fault emitted %d rows, want one", len(lines))
	}
	var row map[string]any
	if err := json.Unmarshal(lines[0], &row); err != nil {
		t.Fatal(err)
	}
	wantFields := map[string]any{
		"level": "WARN", "msg": "publication fault transition",
		"event": "receipt_commit_fault_set", "fault_source": "receipt_commit",
		"source": "mark_receipt_commit_fault", "receipt_fault_before": false,
		"receipt_fault_after": true, "snapshot_fault_at_set": false,
		"fault_count_before": float64(0), "fault_count_after": float64(1),
	}
	if len(row) != len(wantFields)+1 { // The JSON handler adds its timestamp.
		t.Fatalf("receipt fault diagnostic contains unexpected attributes: %v", row)
	}
	if timestamp, ok := row["time"].(string); !ok || timestamp == "" {
		t.Fatal("receipt fault diagnostic has no log timestamp")
	}
	for key, value := range wantFields {
		if row[key] != value {
			t.Errorf("receipt fault diagnostic %s = %v, want %v", key, row[key], value)
		}
	}
}

func TestNativeReceiptPrepareErrorDoesNotProveWALCommit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, dir := t.Context(), t.TempDir()
		rt, executor := openTarpReceiptTestRuntime(t, dir, certifiedReceiptOrdinaryAddConfig(dir), true)
		revision := rt.GraphStore().CommittedRevision()
		otherWrite := errors.New("earlier operation committed")
		stage := rt.tarp.stage
		rt.tarp.stage = func(context.Context, uint64, *tarp.Snapshot, graphstore.Writer,
			graphcache.StorageKeys[string], graphcache.StorageRowWriter[string, *pb.Vertex],
		) error {
			// This producer cannot know the outcome of the outer GraphStore
			// transaction even when its own error reports another commit.
			return fmt.Errorf("prepare Graph: %w", &tarp.OpError{Outcome: tarp.Committed, Err: otherWrite})
		}
		response, err := executor.Public().PutVertices(ctx, &pb.PutVerticesRequest{
			Vertices:       []*pb.Vertex{{Key: "uncommitted"}},
			ReceiptContext: publicReceiptContext(t, rt, 0x69, 1),
		})
		rt.tarp.stage = stage
		if response != nil || connect.CodeOf(err) != connect.CodeUnavailable ||
			!errors.Is(err, mutationlog.ErrWALIndeterminate) || errors.Is(err, mutationlog.ErrPublicationInterrupted) ||
			!errors.Is(err, otherWrite) {
			t.Fatalf("nested prepare error claimed a commit: %v/%v", response, err)
		}
		if got := rt.GraphStore().CommittedRevision(); got != revision || rt.log.Len() != 0 {
			t.Fatalf("prepare error advanced revision from %d to %d or installed relay entries: %d", revision, got, rt.log.Len())
		}
	})
}

func TestNativeReceiptGraphHandoffFailurePreservesCommittedOutcome(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, dir := t.Context(), t.TempDir()
		cfg := certifiedReceiptOrdinaryAddConfig(dir)
		seed, executor := openTarpReceiptTestRuntime(t, dir, cfg, true)
		if _, err := executor.Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "seed"}}); err != nil {
			t.Fatal(err)
		}
		older := seed.graph.AppliedVertexTombstoneWitness()
		if result, err := executor.Public().DeleteVertex(ctx, &pb.DeleteVertexRequest{Key: "seed"}); err != nil || !result.GetExisted() {
			t.Fatalf("advance the selected D4 witness: %v/%v", result, err)
		}
		if err := seed.Close(); err != nil {
			t.Fatal(err)
		}

		rt, executor := reopenCertifiedReceiptOrdinaryAddRuntime(t, cfg, 0)
		public, db := executor.Public(), rt.GraphStore()
		selected := rt.graph.AppliedVertexTombstoneWitness()
		if !older.Certified() || !selected.Certified() || older == selected {
			t.Fatal("fixture requires two different certified Vertex D4 witnesses")
		}
		previous, _ := rt.log.LastSeq()
		revision := db.CommittedRevision()
		acknowledged := rt.tarp.acknowledgedOrigins.Load()
		stream, err := rt.log.SubscribeStream(previous+1, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = stream.Close() })
		request := &pb.PutVerticesRequest{
			Vertices:       []*pb.Vertex{{Key: "new", Value: &pb.Vertex_String_{String_: "original"}}},
			IfAbsent:       true,
			ReceiptContext: publicReceiptContext(t, rt, 0x6a, 1),
		}

		stage := rt.tarp.stage
		rt.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, writer graphstore.Writer,
			keys graphcache.StorageKeys[string], graphWriter graphcache.StorageRowWriter[string, *pb.Vertex],
		) error {
			if err := stage(ctx, gen, snap, writer, keys, graphWriter); err != nil {
				return err
			}
			// Only the in-memory acknowledgement drifts. The original
			// Graph, Receipt, Origin and relay rows all commit normally.
			return rt.graph.StorageVertexTombstonesPublished(selected, older)
		}
		response, err := public.PutVertices(ctx, request)
		rt.tarp.stage = stage
		if response != nil || connect.CodeOf(err) != connect.CodeUnavailable ||
			!errors.Is(err, mutationlog.ErrPublicationInterrupted) || errors.Is(err, mutationlog.ErrWALIndeterminate) ||
			!errors.Is(err, graphstore.ErrInvalidRow) || !executor.receiptCommitFaulted ||
			executor.pendingLocalMutation != nil || rt.tarp.acknowledgedOrigins.Load() != acknowledged {
			t.Fatalf("committed Graph handoff = %v/%v, faulted %t, Origin changed %t",
				response, err, executor.receiptCommitFaulted, rt.tarp.acknowledgedOrigins.Load() != acknowledged)
		}
		if got, _ := rt.log.LastSeq(); got != previous {
			t.Fatalf("interruption advanced visible relay from %d to %d", previous, got)
		}
		if err := stream.Err(); err != mutationlog.ErrPublicationInterrupted {
			t.Fatalf("live subscriber terminal outcome = %v", err)
		}
		if _, err := public.GetVertex(ctx, &pb.GetVertexRequest{Key: "new"}); err == nil {
			t.Fatal("faulted runtime served the new Vertex before recovery")
		}
		if _, err := public.GetReceiptStatuses(ctx, &pb.GetReceiptStatusesRequest{
			OperationIds: request.GetReceiptContext().GetOperationIds(),
		}); err == nil {
			t.Fatal("faulted runtime exposed Receipt status before recovery")
		}
		readOwned, err := rt.tarp.uncertainOrigins.read(func(cut tarpPublishedOriginCut) error {
			manifest, err := cut.manifest(ctx)
			if err != nil || manifest.last != previous || cut.acknowledged != acknowledged {
				t.Fatalf("recovery did not retain the prior admitted Origin cut: %+v/%v", manifest, err)
			}
			return nil
		})
		if err != nil || !readOwned {
			t.Fatalf("prior Origin recovery custody = %t/%v", readOwned, err)
		}

		var digest [32]byte
		var relay []byte
		tip := previous + 1
		if err := db.WithReadView(func(view *graphstore.ReadView) error {
			if view.Revision != revision+1 {
				t.Fatalf("durable Graph revision = %d, want %d", view.Revision, revision+1)
			}
			row, err := view.Snapshot.Get(tarpEntryKey(view.Generation, tip))
			if err != nil {
				return err
			}
			relay = bytes.Clone(row)
			digest, err = graphstore.StateDigest(ctx, view.Generation, view.Snapshot)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if err := rt.Close(); err != nil {
			t.Fatal(err)
		}
		rt, executor = reopenCertifiedReceiptOrdinaryAddRuntime(t, cfg, 0)
		public = executor.Public()
		if got, _ := rt.log.LastSeq(); got != tip || requireCommittedOriginSequence(t, executor, rt.NodeID()) != tip {
			t.Fatalf("reopen did not restore the committed relay and Origin at %d", tip)
		}
		if result, err := public.PutVertices(ctx, request); err != nil ||
			!reflect.DeepEqual(result.GetOutcomes(), []pb.PutOutcome{pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE}) {
			t.Fatalf("reopen changed the original if-absent result: %v/%v", result, err)
		}
		if got, err := public.GetVertex(ctx, &pb.GetVertexRequest{Key: "new"}); err != nil ||
			!proto.Equal(got.GetVertex(), request.GetVertices()[0]) {
			t.Fatalf("recovered Vertex = %v/%v", got, err)
		}
		if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
			got, err := graphstore.StateDigest(ctx, view.Generation, view.Snapshot)
			if err != nil || got != digest || view.Revision != revision+1 {
				t.Fatalf("reopen or replay changed the committed cut: revision %d, digest %x/%v", view.Revision, got, err)
			}
			row, err := view.Snapshot.Get(tarpEntryKey(view.Generation, tip))
			if err != nil || !bytes.Equal(row, relay) {
				t.Fatalf("reopen changed the original retained relay bytes: %v", err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})
}

func TestCommittedReceiptRestartsWithFullScratchVolume(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, dir := t.Context(), t.TempDir()
		cfg := certifiedReceiptOrdinaryAddConfig(dir)
		const capacity = 32 << 20
		budget := scratch.NewVolumeBudget(capacity)
		open := func(fresh bool) *ServingRuntime {
			t.Helper()
			openDB := graphstore.OpenExisting
			if fresh {
				openDB = graphstore.Open
			}
			db, err := openDB(ctx, dir, cfg.NodeID)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			if err := db.SetVolumeBudget(budget); err != nil {
				t.Fatal(err)
			}
			graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](cfg.DefaultTTL)
			if err := cfg.ConfigureGraph(graph); err != nil {
				t.Fatal(err)
			}
			stage, err := RestoreNamespacedReceiptStorage(ctx, graph, db)
			if err != nil {
				t.Fatal(err)
			}
			rt, err := NewTarpReceiptServingRuntime(ctx, graph, db, stage, cfg, fresh)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = rt.Close() })
			executor, replication := rt.Executor().WithTombstoneTTL(time.Hour), rt.Replication()
			if err := rt.CertifyInstallation(executor, replication); err != nil {
				t.Fatal(err)
			}
			if err := rt.CertifyReceiptBackup(executor, replication); err != nil {
				t.Fatal(err)
			}
			if err := rt.ActivatePublicReceipts(executor, replication); err != nil {
				t.Fatal(err)
			}
			return rt
		}

		rt := open(true)
		executor := rt.Executor()
		volume, err := os.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = volume.Close() }()
		connection, err := volume.SyscallConn()
		if err != nil {
			t.Fatal(err)
		}
		request := &pb.PutVerticesRequest{
			Vertices:       []*pb.Vertex{{Key: "committed", Value: &pb.Vertex_String_{String_: "original"}}},
			IfAbsent:       true,
			ReceiptContext: publicReceiptContext(t, rt, 0x61, 1),
		}
		operationID := request.GetReceiptContext().GetOperationIds()[0]
		before := rt.GraphStore().CommittedRevision()
		fault := errors.New("stop after atomic WAL before publication")
		var full *scratch.VolumeLease
		var fillErr error
		log := mutationlog.New(mutationlog.Options{
			Capacity: cfg.Log.Capacity,
			WAL:      rt.tarp,
			Retained: interruptedRing{cause: fault, beforeInterrupt: func() {
				// The exact original has committed and released its preparation
				// scratch. Another cooperating owner now takes the whole budget
				// before the log can publish that original in memory.
				full, fillErr = budget.ReserveConnection(ctx, connection, capacity, 0)
			}},
		})
		executor.log = log
		var interrupted any
		var commitErr error
		func() {
			defer func() { interrupted = recover() }()
			defer forceGraphRowRunForTest(rt)()
			_, commitErr = executor.Public().PutVertices(ctx, request)
		}()
		defer full.Release()
		if interrupted != fault || fillErr != nil || !executor.receiptCommitFaulted || log.Len() != 0 {
			t.Fatalf("post-WAL interruption = %v, Put = %v, fill = %v, faulted=%t, published entries=%d",
				interrupted, commitErr, fillErr, executor.receiptCommitFaulted, log.Len())
		}
		if err := log.Close(); err != nil {
			t.Fatal(err)
		}
		if usage := rt.GraphStore().StorageObservation(); usage.GraphRowRunPeakOpenFiles == 0 || usage.GraphRowRunOpenFiles != 0 {
			t.Fatalf("committed Original did not finish its staged scratch lifetime: %+v", usage)
		}
		fullVolume := scratch.VolumeObservation{AccountedBytes: capacity}
		if got := budget.Observe(); got != fullVolume {
			t.Fatalf("volume at interruption = %+v, want %+v", got, fullVolume)
		}

		var publishedDigest [32]byte
		var originalRelay []byte
		committed := before + 1
		if err := rt.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
			if view.Revision != committed {
				t.Fatalf("interrupted operation's durable revision = %d, want %d", view.Revision, committed)
			}
			cut, err := rt.tarp.readCut(view.Snapshot, view.Generation)
			if err != nil || cut.last != 1 {
				t.Fatalf("interrupted relay tip = %d/%v", cut.last, err)
			}
			record, err := view.Snapshot.Get(tarpEntryKey(view.Generation, 1))
			if err != nil {
				return err
			}
			if len(record) <= len(cut.digest) {
				t.Fatalf("interrupted relay entry has no original: %d bytes", len(record))
			}
			originalRelay = bytes.Clone(record[len(cut.digest):])
			publishedDigest, err = graphstore.StateDigest(ctx, view.Generation, view.Snapshot)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if err := rt.Close(); err != nil {
			t.Fatal(err)
		}

		rt = open(false)
		executor = rt.Executor()
		public, db := executor.Public(), rt.GraphStore()
		checkCommitted := func() {
			t.Helper()
			if err := db.WithReadView(func(view *graphstore.ReadView) error {
				digest, err := graphstore.StateDigest(ctx, view.Generation, view.Snapshot)
				if err != nil || digest != publishedDigest || view.Revision != committed {
					t.Fatalf("recovered cut = %d/%x/%v, want %d/%x", view.Revision, digest, err, committed, publishedDigest)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if got := requireCommittedOriginSequence(t, executor, rt.NodeID()); got != 1 {
				t.Fatalf("recovered Origin = %d, want 1", got)
			}
			entries := mustRetainedPayloads(t, rt.log)
			if len(entries) != 1 || entries[0].Seq != 1 {
				t.Fatalf("recovered relay = %+v", entries)
			}
			encoded, err := encodeRelayRecord(entries[0].Op, 0)
			if err != nil || !bytes.Equal(encoded, originalRelay) {
				t.Fatalf("recovered relay changed the exact original: %v", err)
			}
			vertex, err := public.GetVertex(ctx, &pb.GetVertexRequest{Key: "committed"})
			if err != nil || !proto.Equal(vertex.GetVertex(), request.GetVertices()[0]) {
				t.Fatalf("recovered Vertex = %v/%v", vertex, err)
			}
		}
		checkCommitted()
		response, err := public.PutVertices(ctx, request)
		want := pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE
		if err != nil || !reflect.DeepEqual(response.GetOutcomes(), []pb.PutOutcome{want}) {
			t.Fatalf("original if-absent replay = %v/%v", response, err)
		}
		status, err := public.GetReceiptStatus(ctx, &pb.GetReceiptStatusRequest{OperationId: operationID})
		if err != nil || status.GetStatus().GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED ||
			status.GetStatus().GetReceipt().GetOriginalResult().GetPutVertexOutcome() != want {
			t.Fatalf("original Receipt status = %v/%v", status, err)
		}
		if got := budget.Observe(); got != fullVolume || db.VolumeBudget() != budget {
			t.Fatalf("recovery and exact replay changed external volume ownership: %+v", got)
		}

		refused := &pb.PutVerticesRequest{
			Vertices:       []*pb.Vertex{{Key: "refused"}},
			ReceiptContext: publicReceiptContext(t, rt, 0x62, 1),
		}
		// Force the normal writer onto its bounded row-run path. Without
		// pressure this helper emits only missing-key deletes besides the Put.
		restoreStage := forceGraphRowRunForTest(rt)
		_, err = public.PutVertices(ctx, refused)
		restoreStage()
		if connect.CodeOf(err) != connect.CodeResourceExhausted || !errors.Is(err, scratch.ErrVolumeBudget) {
			t.Fatalf("fresh operation under full volume = %v, want definite volume refusal", err)
		}
		if executor.pendingLocalMutation != nil || executor.pendingCount != 0 ||
			executor.publicationFaultCount != 0 || executor.receiptCommitFaulted {
			t.Fatal("capacity refusal took ownership of an Original or fenced the runtime")
		}
		refusedStatus, err := public.GetReceiptStatus(ctx, &pb.GetReceiptStatusRequest{OperationId: refused.GetReceiptContext().GetOperationIds()[0]})
		if err != nil || refusedStatus.GetStatus().GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_NOT_YET_OBSERVED {
			t.Fatalf("fresh refusal left a Receipt: %v/%v", refusedStatus, err)
		}
		if vertex, err := public.GetVertex(ctx, &pb.GetVertexRequest{Key: "refused"}); connect.CodeOf(err) != connect.CodeNotFound {
			t.Fatalf("fresh refusal left a Vertex: %v/%v", vertex, err)
		}
		checkCommitted()
		if got := budget.Observe(); got != (scratch.VolumeObservation{AccountedBytes: capacity, Refusals: 1}) {
			t.Fatalf("new operation consumed or released another owner's volume charge: %+v", got)
		}
	})
}

func TestStagedOrdinaryPublicationRefusesVolumeBeforeAcceptance(t *testing.T) {
	for _, name := range []string{"Vertex Put", "Edge Add", "Edge Put"} {
		t.Run(name, func(t *testing.T) {
			ctx, dir := t.Context(), t.TempDir()
			rt := openDurableD3SnapshotTestRuntime(t, dir, 1)
			db, executor := rt.GraphStore(), rt.Executor().WithTombstoneTTL(time.Hour)
			public := executor.Public()
			seed := &pb.Edge{Tail: "tail", Head: "head", Weight: 2}
			if _, err := public.PutEdge(ctx, &pb.PutEdgeRequest{Edge: seed}); err != nil {
				t.Fatal(err)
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
			connection, err := volume.SyscallConn()
			if err != nil {
				t.Fatal(err)
			}
			full, err := budget.ReserveConnection(ctx, connection, capacity, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer full.Release()

			write := func() error {
				switch name {
				case "Vertex Put":
					_, err := public.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "new", Value: &pb.Vertex_String_{String_: "value"}}})
					return err
				case "Edge Add":
					id := graphcache.ContribID{1}
					_, err := public.AddEdge(ctx, &pb.AddEdgeRequest{
						Edge: &pb.Edge{Tail: "tail", Head: "head", Weight: 3}, ContribId: id[:],
					})
					return err
				default:
					_, err := public.PutEdge(ctx, &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: "tail", Head: "head", Weight: 3}})
					return err
				}
			}
			revision, origin, entries := db.CommittedRevision(), requireCommittedOriginSequence(t, executor, rt.NodeID()), rt.log.Len()
			undo := forceGraphRowRunForTest(rt)
			defer undo()
			err = write()
			if connect.CodeOf(err) != connect.CodeResourceExhausted || !errors.Is(err, scratch.ErrVolumeBudget) {
				t.Fatalf("staged publication under full volume = %v, want a definite volume refusal", err)
			}
			if db.CommittedRevision() != revision || requireCommittedOriginSequence(t, executor, rt.NodeID()) != origin ||
				rt.log.Len() != entries || executor.pendingLocalMutation != nil || executor.publicationFaultCount != 0 ||
				executor.receiptCommitFaulted {
				t.Fatal("definite refusal left a durable effect or a pending Original")
			}
			if observed := budget.Observe(); observed.AccountedBytes != capacity || observed.Refusals != 1 {
				t.Fatalf("shared volume after refusal = %+v", observed)
			}
			if current, err := public.GetEdge(ctx, &pb.GetEdgeRequest{Tail: seed.Tail, Head: seed.Head}); err != nil ||
				current.GetEdge().GetWeight() != seed.Weight {
				t.Fatalf("observed Edge after refusal = %v, %v", current, err)
			}

			full.Release()
			if err := write(); err != nil {
				t.Fatal(err)
			}
			if requireCommittedOriginSequence(t, executor, rt.NodeID()) != origin+1 || rt.log.Len() != entries+1 ||
				budget.Observe().AccountedBytes != 0 || db.StorageObservation().GraphRowRunOpenFiles != 0 {
				t.Fatal("retry did not settle exactly once and release its workspace")
			}
			switch name {
			case "Vertex Put":
				v, err := public.GetVertex(ctx, &pb.GetVertexRequest{Key: "new"})
				if err != nil || v.GetVertex().GetString_() != "value" {
					t.Fatalf("Vertex after retry = %v, %v", v, err)
				}
			case "Edge Add", "Edge Put":
				edge, err := public.GetEdge(ctx, &pb.GetEdgeRequest{Tail: seed.Tail, Head: seed.Head})
				want := float32(3)
				if name == "Edge Add" {
					want += seed.Weight
				}
				if err != nil || edge.GetEdge().GetWeight() != want {
					t.Fatalf("Edge after retry = %v, %v, want weight %v", edge, err, want)
				}
			}
		})
	}
}

func TestStagedPublicationKeepsOriginalAcrossPhysicalSpaceRefusal(t *testing.T) {
	ctx := t.Context()
	rt := openDurableD3SnapshotTestRuntime(t, t.TempDir(), 1)
	executor := rt.Executor()
	public := executor.Public()
	primary := rt.tarp.stage
	failure := tarp.ErrNoSpace
	rt.tarp.stage = func(ctx context.Context, generation uint64, snap *tarp.Snapshot, writer graphstore.Writer,
		keys graphcache.StorageKeys[string], rows graphcache.StorageRowWriter[string, *pb.Vertex],
	) error {
		if failure != nil {
			return &tarp.OpError{Operation: "test staged publication", Outcome: tarp.NotApplied, Err: failure}
		}
		return primary(ctx, generation, snap, writer, keys, rows)
	}
	defer func() { rt.tarp.stage = primary }()
	put := func(key string) error {
		_, err := public.PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{
			Key: key, Value: &pb.Vertex_String_{String_: key},
		}})
		return err
	}
	db := rt.GraphStore()
	revision := db.CommittedRevision()
	if err := put("refused"); connect.CodeOf(err) != connect.CodeResourceExhausted || !errors.Is(err, tarp.ErrNoSpace) ||
		executor.pendingLocalMutation != nil || executor.publicationFaultCount != 0 || db.CommittedRevision() != revision {
		t.Fatalf("fresh physical refusal changed publication state: %v", err)
	}

	failure = errors.New("retain this definitely rejected Original for repair")
	if err := retainLocalVertexOriginalForTest(t, executor, &pb.PutVertexRequest{Vertex: &pb.Vertex{
		Key: "original", Value: &pb.Vertex_String_{String_: "original"},
	}}); connect.CodeOf(err) != connect.CodeUnavailable || executor.pendingLocalMutation == nil {
		t.Fatalf("expected an exact Original for repair: %v", err)
	}
	original := executor.pendingLocalMutation
	failure = tarp.ErrNoSpace
	if err := put("later"); connect.CodeOf(err) != connect.CodeUnavailable || !errors.Is(err, tarp.ErrNoSpace) ||
		executor.pendingLocalMutation != original || executor.publicationFaultCount != 1 || db.CommittedRevision() != revision {
		t.Fatalf("physical refusal abandoned an already owned Original: %v", err)
	}

	failure = nil
	if err := put("later"); err != nil {
		t.Fatal(err)
	}
	if entries := mustRetainedPayloads(t, rt.log); len(entries) != 2 ||
		!proto.Equal(entries[0].Op.(*graphPutEffectEnvelope).GraphMutation(), original.mutation) ||
		executor.pendingLocalMutation != nil || executor.publicationFaultCount != 0 {
		t.Fatal("the Original and the later operation did not settle in order")
	}
	refused, err := public.GetVertex(ctx, &pb.GetVertexRequest{Key: "refused"})
	if connect.CodeOf(err) != connect.CodeNotFound || refused != nil {
		t.Fatalf("operation refused before acceptance became visible: %v, %v", refused, err)
	}
}

// TestNativeTarpPhysicalENOSPC expects an already-mounted, disposable volume.
// It never creates or mounts a filesystem and is skipped by the normal suite.
func TestNativeTarpPhysicalENOSPC(t *testing.T) {
	volume := requirePhysicalENOSPCVolume(t)
	if oracle, child := os.LookupEnv(physicalReceiptOriginChildOracle); child {
		testPhysicalENOSPCReceiptOriginChild(t, volume, oracle)
		return
	}
	volume.requireEmpty(t)
	for _, tc := range []struct {
		name string
		run  func(*testing.T, physicalENOSPCVolume, string)
	}{
		{"StartupExpiry", testPhysicalENOSPCStartupExpiry},
		{"ReceiptClockHighWater", testPhysicalENOSPCReceiptClockHighWater},
		{"RetainedPeerOriginal", testPhysicalENOSPCRetainedPeerOriginal},
		{"PinnedGenerationRetirement", testPhysicalENOSPCPinnedGenerationRetirement},
		{"ReceiptOriginRebuild", testPhysicalENOSPCReceiptOriginRebuild},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.run(t, volume, volume.workspace(t))
		})
	}
}

// PhysicalENOSPCWorkspace shares the guarded disposable-volume setup with the
// external native peer tests. Only their receiver spool belongs in this directory.
func PhysicalENOSPCWorkspace(t *testing.T) (string, func() func()) {
	t.Helper()
	volume := requirePhysicalENOSPCVolume(t)
	volume.requireEmpty(t)
	workspace := volume.workspace(t)
	return workspace, func() func() { return volume.exhaust(t, workspace) }
}

func requirePhysicalENOSPCVolume(t *testing.T) physicalENOSPCVolume {
	t.Helper()
	root := os.Getenv("LANTERN_TEST_PHYSICAL_ENOSPC_DIR")
	confirmation := os.Getenv("LANTERN_TEST_PHYSICAL_ENOSPC_CONFIRM")
	if root == "" && confirmation == "" {
		t.Skip("requires an explicitly supplied disposable filesystem")
	}
	if confirmation != "disposable-fs-only" || !filepath.IsAbs(root) || filepath.Clean(root) != root || filepath.Dir(root) == root {
		t.Fatal("supply a canonical absolute mount root and disposable-fs-only confirmation")
	}
	canonical, err := filepath.EvalSymlinks(root)
	if err != nil || canonical != root {
		t.Fatalf("disposable mount root must resolve to itself: %v", err)
	}

	var mount, parent unix.Stat_t
	var fs, parentFS unix.Statfs_t
	if err := errors.Join(unix.Stat(root, &mount), unix.Stat(filepath.Dir(root), &parent),
		unix.Statfs(root, &fs), unix.Statfs(filepath.Dir(root), &parentFS)); err != nil {
		t.Fatal(err)
	}
	const maxVolume = 256 << 20
	block := uint64(fs.Bsize)
	if mount.Mode&unix.S_IFMT != unix.S_IFDIR || mount.Dev == parent.Dev || fs.Fsid == parentFS.Fsid || block == 0 ||
		block > 1<<20 || fs.Blocks == 0 || uint64(fs.Blocks) > maxVolume/block {
		t.Fatal("test requires a separate mount and device with a filesystem of at most 256 MiB")
	}
	return physicalENOSPCVolume{root: root, fs: fs, bytes: int64(uint64(fs.Blocks) * block)}
}

type physicalENOSPCVolume struct {
	root  string
	fs    unix.Statfs_t
	bytes int64
}

func (v physicalENOSPCVolume) requireEmpty(t *testing.T) {
	t.Helper()
	entries, err := os.ReadDir(v.root)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		switch entry.Name() {
		case "lost+found", ".fseventsd", ".Spotlight-V100", ".Trashes", ".TemporaryItems", ".metadata_never_index":
			// OS-managed mount contents can exist on a newly created volume.
		default:
			t.Fatal("disposable mount root contains existing files")
		}
	}
	t.Logf("disposable filesystem: %d bytes, %d-byte blocks", v.bytes, v.fs.Bsize)
}

func (v physicalENOSPCVolume) workspace(t *testing.T) string {
	t.Helper()
	workspace, err := os.MkdirTemp(v.root, "lantern-enospc-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(workspace); err != nil {
			t.Error(err)
		}
	})
	return workspace
}

func (v physicalENOSPCVolume) exhaust(t *testing.T, workspace string) func() {
	t.Helper()
	path := filepath.Join(workspace, "filler")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Error(err)
		}
	})
	var fs unix.Statfs_t
	if err := unix.Fstatfs(int(file.Fd()), &fs); err != nil || fs.Fsid != v.fs.Fsid || fs.Blocks != v.fs.Blocks {
		_ = file.Close()
		t.Fatalf("the opened filler is outside the verified mounted filesystem: %v", err)
	}
	buffer := bytes.Repeat([]byte{0xd9}, 1<<20)
	chunk, block := len(buffer), int(fs.Bsize)
	var written int64
	exhausted := false
	for attempt := 0; attempt < 1024 && written < v.bytes; attempt++ {
		size := min(int64(chunk), v.bytes-written)
		n, failure := file.Write(buffer[:size])
		written += int64(n)
		if failure == nil {
			failure = file.Sync()
		}
		if failure == nil {
			continue
		}
		if !errors.Is(failure, syscall.ENOSPC) {
			_ = file.Close()
			t.Fatalf("filler failed before kernel ENOSPC: %v", failure)
		}
		if chunk != block {
			// A large write can fail even though one more block fits.
			chunk = block
			continue
		}
		if err := unix.Fstatfs(int(file.Fd()), &fs); err != nil {
			_ = file.Close()
			t.Fatal(err)
		}
		exhausted = true
		t.Logf("kernel ENOSPC after %d filler bytes, %d available blocks: %v", written, fs.Bavail, failure)
		break
	}
	if err := file.Close(); err != nil && !errors.Is(err, syscall.ENOSPC) {
		t.Fatal(err)
	}
	if !exhausted {
		t.Fatal("bounded filler did not observe a kernel ENOSPC")
	}
	return func() {
		t.Helper()
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
}

func requirePhysicalCapacityFailure(t *testing.T, err error) *tarp.OpError {
	t.Helper()
	var failure *tarp.OpError
	if !errors.Is(err, tarp.ErrNoSpace) || !errors.As(err, &failure) || !errors.Is(failure, syscall.ENOSPC) {
		t.Fatalf("expected a native typed Tarp space failure caused by syscall.ENOSPC: %v", err)
	}
	t.Logf("Lantern Tarp phase=%s outcome=%s syscall_ENOSPC=true", failure.Phase, failure.Outcome)
	return failure
}

func testPhysicalENOSPCPinnedGenerationRetirement(t *testing.T, volume physicalENOSPCVolume, workspace string) {
	ctx, dir := t.Context(), filepath.Join(workspace, "graph")
	node := hlc.NodeID{1}
	receiver := openDurableD3SnapshotTestRuntime(t, dir, node[0])
	db := receiver.GraphStore()
	vertex := func(key, value string) *pb.Vertex {
		return &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: value}}
	}
	oldVertices := make([]*pb.Vertex, 257)
	oldVertices[0] = vertex("shared", "predecessor")
	for i := 1; i < len(oldVertices); i++ {
		oldVertices[i] = vertex(fmt.Sprintf("old-%03d-%s", i, strings.Repeat("k", 256)), "predecessor")
	}
	put, err := receiver.Executor().Public().PutVertices(ctx, &pb.PutVerticesRequest{Vertices: oldVertices})
	if err != nil || len(put.GetOutcomes()) != len(oldVertices) {
		t.Fatalf("seed predecessor: %v/%v", put, err)
	}
	for _, outcome := range put.GetOutcomes() {
		if outcome != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
			t.Fatalf("predecessor write was not live: %v", outcome)
		}
	}
	old, err := db.ReadForQuery()
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	digest := func(view *graphstore.ReadView) [32]byte {
		t.Helper()
		got, err := graphstore.StateDigest(ctx, view.Generation, view.Snapshot)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	oldDigest := digest(old)

	donor := openDurableD3SnapshotTestRuntime(t, filepath.Join(workspace, "donor"), 2)
	if _, err := donor.Executor().Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: vertex("shared", "selected")}); err != nil {
		t.Fatal(err)
	}
	sink := new(snapshotFrameSink)
	if err := donor.Replication().Snapshot(ctx, &pb.SnapshotRequest{
		NamespaceFormat: keyspace.Version, RequiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1,
	}, sink); err != nil {
		t.Fatal(err)
	}
	if err := donor.Close(); err != nil {
		t.Fatal(err)
	}
	spool, err := os.MkdirTemp(workspace, "snapshot-spool-")
	if err != nil {
		t.Fatal(err)
	}
	executor := receiver.Executor()
	probe := &initialSnapshotTargetProbe{Executor: executor}
	installer := replication.NewStoredGraphOnlySnapshotInstaller(executor, receiver.graph, probe,
		replication.GraphSnapshotSpoolConfig{Directory: spool, MaxDiskBytes: 8 << 20, MaxFrameBytes: 1 << 20})
	if _, err := installer.Install(ctx, &initialSnapshotTestStream{frames: sink.frames}); err != nil || !probe.installed {
		t.Fatalf("managed namespace Snapshot installed=%t: %v", probe.installed, err)
	}

	// The pinned predecessor admits no reclaim write. Also leave an unpinned
	// inactive range so the ordinary reclaim pass must face ENOSPC while the
	// predecessor is still borrowed.
	abandoned, err := db.BeginGenerationContext(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer abandoned.Abort()
	if err := abandoned.ApplyContext(ctx, func(gen uint64, w graphstore.Writer) error {
		for i := range 257 {
			key := fmt.Appendf(append(graphstore.ServicePrefix(gen), 1), "/abandoned/%03d/%s", i, strings.Repeat("k", 256))
			w.Put(key, []byte("unselected"))
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	abandoned.Abort()

	readCurrent := func() []byte {
		t.Helper()
		got, err := os.ReadFile(filepath.Join(dir, "CURRENT"))
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	selectedCurrent := readCurrent()
	rowCount := func(view *graphstore.ReadView, generation uint64) (count int) {
		t.Helper()
		for _, domain := range []byte{'G', 'S'} {
			prefix := binary.BigEndian.AppendUint64([]byte{domain}, generation)
			for _, err := range view.Snapshot.KeysPrefix(ctx, prefix) {
				if err != nil {
					t.Fatal(err)
				}
				count++
			}
		}
		return count
	}
	capture, err := db.Read()
	if err != nil {
		t.Fatal(err)
	}
	defer capture.Close()
	selectedGeneration, selectedRevision := capture.Generation, capture.Revision
	selectedDigest, selectedSequence := digest(capture), capture.Snapshot.Sequence()
	oldRows, abandonedRows := rowCount(capture, old.Generation), rowCount(capture, abandoned.ID())
	if selectedGeneration == old.Generation || oldRows <= 256 || abandonedRows != 257 {
		t.Fatalf("invalid selected and inactive work: generation=%d/%d rows=%d/%d", selectedGeneration, old.Generation, oldRows, abandonedRows)
	}
	if err := capture.Close(); err != nil {
		t.Fatal(err)
	}
	check := func(db *graphstore.DB, predecessor, unselected int, checkPhysicalCut bool) {
		t.Helper()
		if checkPhysicalCut && !bytes.Equal(readCurrent(), selectedCurrent) {
			t.Fatal("refusal changed the native CURRENT selector")
		}
		if err := db.WithReadView(func(view *graphstore.ReadView) error {
			if db.NodeID() != node || view.Generation != selectedGeneration || view.Revision != selectedRevision ||
				digest(view) != selectedDigest || checkPhysicalCut && view.Snapshot.Sequence() != selectedSequence {
				t.Fatal("retirement changed the selected namespace cut")
			}
			if got := rowCount(view, old.Generation); got != predecessor {
				t.Fatalf("predecessor rows = %d, want %d", got, predecessor)
			}
			if got := rowCount(view, abandoned.ID()); got != unselected {
				t.Fatalf("abandoned rows = %d, want %d", got, unselected)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	release := volume.exhaust(t, workspace)
	if err := db.PrepareSnapshotGeneration(ctx); !errors.Is(err, graphstore.ErrSnapshotReclaimPending) {
		t.Fatalf("managed slot ignored the borrowed predecessor: %v", err)
	}
	check(db, oldRows, abandonedRows, true)
	if digest(old) != oldDigest {
		t.Fatal("pressure changed the readable predecessor before a failed write")
	}
	t.Logf("borrowed predecessor readable at zero blocks; selected generation %d revision %d, predecessor rows %d", selectedGeneration, selectedRevision, oldRows)
	failed := requirePhysicalCapacityFailure(t, db.Reclaim(ctx))
	if failed.Operation != "apply" || failed.Phase != "data.write" || failed.Outcome != tarp.NotApplied {
		t.Fatalf("retirement did not stop at the active DATA append: %v", failed)
	}
	if !bytes.Equal(readCurrent(), selectedCurrent) || db.CommittedRevision() != selectedRevision {
		t.Fatal("refusal changed the native selector or selected Graph revision")
	}
	rows, err := diskRows()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := rows.GetVertex(old.Snapshot, old.Generation, keyspace.DataPrefix+"shared"); !errors.Is(err, tarp.ErrUnhealthy) {
		t.Fatalf("borrowed predecessor did not observe the native health fence: %v", err)
	}
	if got := db.StorageObservation(); got.GraphRetiredQueryReadViews != 1 || got.GraphRetiredPinnedGenerations != 1 ||
		got.GraphSnapshotGenerationReservations != 1 {
		t.Fatalf("capacity refusal released predecessor ownership: %+v", got)
	}
	if competing, err := graphstore.OpenExisting(ctx, dir, node); competing != nil || !errors.Is(err, tarp.ErrLocked) {
		if competing != nil {
			t.Cleanup(func() { _ = competing.Close() })
		}
		t.Fatalf("fenced storage lost directory ownership: %v", err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	if err := db.PrepareSnapshotGeneration(ctx); !errors.Is(err, tarp.ErrUnhealthy) {
		t.Fatalf("pin release reopened a fenced owner: %v", err)
	}
	if got := db.StorageObservation(); got.GraphRetiredPinnedGenerations != 0 || got.GraphSnapshotGenerationReservations != 1 {
		t.Fatalf("pin release discarded durable retirement work: %+v", got)
	}
	t.Log("failed DATA append fenced Graph reads, retained the directory owner and left CURRENT unchanged")
	release()
	if err := receiver.Close(); !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("closing the fenced owner lost the native capacity error: %v", err)
	}
	db, err = graphstore.OpenExisting(ctx, dir, node)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	check(db, oldRows, abandonedRows, true)
	for left := oldRows; left > 0; {
		left = max(0, left-256)
		err := db.PrepareSnapshotGeneration(ctx)
		if left > 0 && !errors.Is(err, graphstore.ErrSnapshotReclaimPending) || left == 0 && err != nil {
			t.Fatalf("bounded reclaim with %d rows remaining: %v", left, err)
		}
		check(db, left, abandonedRows, false)
		t.Logf("bounded managed retirement: %d predecessor rows remain", left)
	}
	if got := db.StorageObservation(); got.GraphRetiredPinnedGenerations != 0 || got.GraphSnapshotGenerationReservations != 0 {
		t.Fatalf("completed retirement still holds the managed reservation: %+v", got)
	}
	if err := db.Reclaim(ctx); err != nil {
		t.Fatal(err)
	}
	check(db, 0, 0, false)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := graphstore.OpenExisting(ctx, dir, node)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	check(reopened, 0, 0, false)
	runtime := restoreDurableD3SnapshotTestRuntime(t, reopened)
	response, err := runtime.Executor().Public().GetVertex(ctx, &pb.GetVertexRequest{Key: "shared"})
	if err != nil || response.GetVertex().GetString_() != "selected" {
		t.Fatalf("reopen changed the public namespace value: %v/%v", response, err)
	}
}

func testPhysicalENOSPCStartupExpiry(t *testing.T, volume physicalENOSPCVolume, workspace string) {
	ctx, dir := t.Context(), filepath.Join(workspace, "graph")
	node := hlc.NodeID{1}
	runtime := openDurableD3SnapshotTestRuntime(t, dir, node[0])
	deadline := time.Now().Add(2 * time.Second).UTC()
	vertices := make([]*pb.Vertex, 32)
	for i := range vertices {
		vertices[i] = &pb.Vertex{Key: fmt.Sprintf("expiry-%02d-%s", i, strings.Repeat("k", 512)),
			Expiration: timestamppb.New(deadline)}
	}
	response, err := runtime.Executor().Public().PutVertices(ctx, &pb.PutVerticesRequest{Vertices: vertices})
	if err != nil || len(response.GetOutcomes()) != len(vertices) {
		t.Fatalf("seed ordinary Vertex write: %v/%v", response, err)
	}
	for _, outcome := range response.GetOutcomes() {
		if outcome != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
			t.Fatalf("seed Vertex was not live: %v", outcome)
		}
	}
	if err := runtime.Close(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Until(deadline))

	open := func() (*graphstore.DB, *graphcache.GraphCache[string, *pb.Vertex], TarpGraphStager) {
		t.Helper()
		db, err := graphstore.OpenExisting(ctx, dir, node)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](time.Hour)
		graph.RetainDanglingEdgeHistory()
		graphcache.EnableStorageKeyPrefixIndex(graph)
		stage, err := RestoreNamespacedGraphOnlyStorage(ctx, graph, db)
		if err != nil {
			t.Fatal(err)
		}
		return db, graph, stage
	}
	db, graph, _ := open()
	rows, err := diskRows()
	if err != nil {
		t.Fatal(err)
	}
	stamps := make([]hlc.Timestamp, len(vertices))
	selected := func(db *graphstore.DB, readStamps bool) (reclaimed bool) {
		t.Helper()
		if err := db.WithReadView(func(view *graphstore.ReadView) error {
			count := 0
			for i, probe := range vertices {
				key := keyspace.DataPrefix + probe.GetKey()
				meta, present, err := rows.GetVertexMetadata(view.Snapshot, view.Generation, key)
				floor, retained, floorErr := rows.GetFloor(view.Snapshot, view.Generation, graphstore.FloorKey[string]{Kind: graphstore.VertexBarrier, Key: key})
				if err != nil || floorErr != nil || present == retained {
					t.Fatalf("expiry selected mixed Vertex and D3 rows at slot %d: %t/%t/%v", i, present, retained, errors.Join(err, floorErr))
				}
				if present {
					if readStamps {
						stamps[i] = meta.HLC
					}
					if meta.HLC == (hlc.Timestamp{}) || meta.HLC != stamps[i] || !meta.Expiration.Equal(deadline) {
						t.Fatalf("expiry changed the original metadata at slot %d: %+v", i, meta)
					}
				} else {
					count++
					if floor.HLC != stamps[i] {
						t.Fatalf("expiry selected the wrong D3 at slot %d: %+v", i, floor)
					}
				}
			}
			watermark, err := graphstore.VertexExpiryWatermark(ctx, view.Snapshot, view.Generation)
			reclaimed = count == len(vertices)
			if err != nil || count != 0 && !reclaimed ||
				reclaimed && !watermark.Equal(deadline) || !reclaimed && !watermark.IsZero() {
				t.Fatalf("expiry selected a partial page or watermark: %d/%v/%v", count, watermark, err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return reclaimed
	}
	if selected(db, true) {
		t.Fatal("expiry was reclaimed before startup certification")
	}
	before := db.CommittedRevision()
	release := volume.exhaust(t, workspace)
	failure := requirePhysicalCapacityFailure(t, graph.CompleteStorageRecovery(ctx))
	if failure.Outcome == tarp.NotApplied && db.CommittedRevision() != before {
		t.Fatal("definitely refused expiry advanced the selected page")
	}
	release()
	if err := db.Close(); err != nil && !errors.Is(err, tarp.ErrNoSpace) {
		t.Fatal(err)
	}
	db, graph, stage := open()
	reclaimed := selected(db, false)
	if failure.Outcome == tarp.NotApplied && reclaimed || failure.Outcome == tarp.Committed && !reclaimed {
		t.Fatalf("reopen contradicted expiry outcome %s", failure.Outcome)
	}
	ready, err := NewTarpGraphServingRuntime(ctx, graph, db, mutationlog.Options{Capacity: 16}, stage, keyspace.Version)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ready.Close() })
	if !selected(db, false) || ready.Executor().LocalSeq(node) != 1 {
		t.Fatal("startup did not settle the complete expiry page and preserve the previous Origin")
	}
}

func testPhysicalENOSPCReceiptClockHighWater(t *testing.T, volume physicalENOSPCVolume, workspace string) {
	ctx, dir := t.Context(), filepath.Join(workspace, "receipt")
	cfg := durableRuntimeTestConfig(dir)
	cfg.NamespaceFormat = keyspace.Version
	cfg.ConfigureGraph = func(graph *graphcache.GraphCache[string, *pb.Vertex]) error {
		graph.RetainDanglingEdgeHistory()
		graphcache.EnableStorageKeyPrefixIndex(graph)
		return nil
	}
	open := func(fresh bool) (*graphstore.DB, *graphcache.GraphCache[string, *pb.Vertex], TarpGraphStager) {
		t.Helper()
		openDB := graphstore.OpenExisting
		if fresh {
			openDB = graphstore.Open
		}
		db, err := openDB(ctx, dir, cfg.NodeID)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](cfg.DefaultTTL)
		if err := cfg.ConfigureGraph(graph); err != nil {
			t.Fatal(err)
		}
		stage, err := RestoreNamespacedReceiptStorage(ctx, graph, db)
		if err != nil {
			t.Fatal(err)
		}
		return db, graph, stage
	}
	receiptCut := func(db *graphstore.DB) (tarpReceiptCut, []byte) {
		t.Helper()
		var cut tarpReceiptCut
		var original []byte
		err := db.WithReadView(func(view *graphstore.ReadView) error {
			var err error
			cut, err = readTarpReceiptCut(view.Snapshot, view.Generation)
			if err != nil {
				return err
			}
			for row, err := range view.Snapshot.ScanPrefix(ctx, tarpServiceKey(view.Generation, tarpReceiptRow)) {
				if err != nil {
					return err
				}
				if original != nil {
					return errors.New("unexpected second receipt row")
				}
				original = bytes.Clone(row.Value)
			}
			if original == nil {
				return errors.New("missing selected receipt row")
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return cut, original
	}

	db, graph, stage := open(true)
	seed, err := NewTarpReceiptServingRuntime(ctx, graph, db, stage, cfg, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = seed.Close() })
	executor, replica := seed.Executor().WithTombstoneTTL(time.Hour), seed.Replication()
	if err := seed.CertifyInstallation(executor, replica); err != nil {
		t.Fatal(err)
	}
	if err := seed.CertifyReceiptBackup(executor, replica); err != nil {
		t.Fatal(err)
	}
	if err := seed.ActivatePublicReceipts(executor, replica); err != nil {
		t.Fatal(err)
	}
	request := &pb.PutVerticesRequest{
		Vertices:       []*pb.Vertex{{Key: "receipt-clock", Value: &pb.Vertex_String_{String_: "original"}}},
		IfAbsent:       true,
		ReceiptContext: publicReceiptContext(t, seed, 0x62, 1),
	}
	response, err := executor.Public().PutVertices(ctx, request)
	if err != nil || len(response.GetOutcomes()) != 1 || response.GetOutcomes()[0] != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
		t.Fatalf("seed receipt: %v/%v", response, err)
	}
	originalCut, original := receiptCut(db)
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}

	cfg.Now = time.UnixMilli(originalCut.highWater + 30_000)
	db, graph, stage = open(false)
	policy := clearReceiptClockHighWater(cfg.Receipt)
	validator, err := mutationreceipt.New(policy)
	if err != nil {
		t.Fatal(err)
	}
	// Establish the real process-owned Origin recovery image before filling
	// the volume, so this case reaches the later mandatory clock write.
	preflight, err := newTarpServingRuntime(ctx, graph, db, cfg.Log, stage, cfg.NamespaceFormat, &policy, validator.PolicyFingerprint(), 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = preflight.Close() })
	startup := cfg.Receipt
	startup.ClockHighWater = cfg.Now
	revision := db.CommittedRevision()
	release := volume.exhaust(t, workspace)
	store, err := mutationreceipt.NewExternalAdmissionStore(startup, preflight.tarp.advanceReceiptClock)
	if store != nil {
		t.Fatal("the startup Receipt store was returned before publishing its clock")
	}
	failure := requirePhysicalCapacityFailure(t, err)
	if failure.Outcome == tarp.NotApplied && db.CommittedRevision() != revision {
		t.Fatal("definite Receipt clock refusal changed the selected revision")
	}
	release()
	if err := preflight.Close(); err != nil && !errors.Is(err, tarp.ErrNoSpace) {
		t.Fatal(err)
	}

	db, graph, stage = open(false)
	reopened, reopenedOriginal := receiptCut(db)
	if !bytes.Equal(reopenedOriginal, original) ||
		failure.Outcome == tarp.NotApplied && reopened.highWater != originalCut.highWater ||
		failure.Outcome == tarp.Committed && reopened.highWater != cfg.Now.UnixMilli() {
		t.Fatalf("reopen contradicted Receipt clock outcome %s", failure.Outcome)
	}
	ready, err := NewTarpReceiptServingRuntime(ctx, graph, db, stage, cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ready.Close() })
	expected := originalCut
	expected.highWater = cfg.Now.UnixMilli()
	selected, settledOriginal := receiptCut(db)
	if selected != expected || !bytes.Equal(settledOriginal, original) || ready.Executor().LocalSeq(cfg.NodeID) != 1 {
		t.Fatal("Receipt clock recovery changed the Original ledger or Origin")
	}
}

func testPhysicalENOSPCRetainedPeerOriginal(t *testing.T, volume physicalENOSPCVolume, workspace string) {
	ctx, dir := t.Context(), filepath.Join(workspace, "graph")
	runtime := openDurableD3SnapshotTestRuntime(t, dir, 1)
	executor := runtime.Executor()
	peer := hlc.NodeID{2}
	stamp := runtime.clock.Now()
	stamp.NodeID = peer
	value := bytes.Repeat([]byte("o"), 512<<10)
	original := &pb.Mutation{
		Origin: peer[:], Seq: 1, Hlc: prototime.EncodeHLC(stamp), NamespaceFormat: keyspace.Version,
		Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{Vertex: &pb.Vertex{
			Key: keyspace.DataPrefix + "retained", Value: &pb.Vertex_Bytes{Bytes: value},
		}}}},
	}
	write := runtime.tarp.stage
	refusal := &tarp.OpError{Operation: "hold peer Original", Phase: "prepare", Outcome: tarp.NotApplied, Err: errors.New("fixture: hold exact Original before filling")}
	runtime.tarp.stage = func(ctx context.Context, gen uint64, snap *tarp.Snapshot, writer graphstore.Writer,
		keys graphcache.StorageKeys[string], rows graphcache.StorageRowWriter[string, *pb.Vertex],
	) error {
		if err := write(ctx, gen, snap, writer, keys, rows); err != nil {
			return err
		}
		return refusal
	}
	err := retainPeerGraphOriginalForTest(t, executor, original)
	runtime.tarp.stage = write
	pending := executor.pendingMutations[peer][1]
	if !errors.Is(err, refusal) || pending == nil || !pending.applied || !pending.faulted ||
		requireCommittedOriginSequence(t, executor, peer) != 0 {
		t.Fatalf("fixture did not retain one exact unapplied-to-WAL Original: %v", err)
	}
	expected, err := encodeGraphPutEffectWAL(pending.walOp)
	if err != nil {
		t.Fatal(err)
	}
	revision := runtime.GraphStore().CommittedRevision()
	release := volume.exhaust(t, workspace)
	// The production writer is restored above. This attempt receives its
	// failure from the filled filesystem, after acquiring the known Original.
	err = executor.ApplyMutation(ctx, original)
	failure := requirePhysicalCapacityFailure(t, err)
	if connect.CodeOf(err) != connect.CodeUnavailable || executor.pendingMutations[peer][1] != pending ||
		failure.Outcome == tarp.NotApplied && runtime.GraphStore().CommittedRevision() != revision {
		t.Fatalf("capacity failure abandoned the exact peer Original or its old cut: %v", err)
	}
	retained, err := encodeGraphPutEffectWAL(pending.walOp)
	if err != nil || !bytes.Equal(retained, expected) {
		t.Fatalf("capacity failure changed the retained Original: %v", err)
	}
	release()
	if err := runtime.Close(); err != nil && !errors.Is(err, tarp.ErrNoSpace) {
		t.Fatal(err)
	}
	reopened := openDurableD3SnapshotTestRuntime(t, dir, 1)
	rows, err := diskRows()
	if err != nil {
		t.Fatal(err)
	}
	verifyVertex := func(present bool) {
		t.Helper()
		if err := reopened.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
			key := original.GetOp().GetPutVertex().GetVertex().GetKey()
			vertex, found, err := rows.GetVertex(view.Snapshot, view.Generation, key)
			if err != nil || found != present || present && (vertex.HLC != stamp || !bytes.Equal(vertex.Value.GetBytes(), value)) {
				t.Fatalf("recovered Vertex differs from the selected Origin cut: present=%t expected=%t err=%v", found, present, err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	sequence := requireCommittedOriginSequence(t, reopened.Executor(), peer)
	if sequence > 1 || failure.Outcome == tarp.NotApplied && sequence != 0 || failure.Outcome == tarp.Committed && sequence != 1 {
		t.Fatalf("reopen contradicted the Original outcome %s: Origin sequence %d", failure.Outcome, sequence)
	}
	verifyVertex(sequence == 1)
	for range 2 {
		if err := reopened.Executor().ApplyMutation(ctx, original); err != nil {
			t.Fatal(err)
		}
	}
	if requireCommittedOriginSequence(t, reopened.Executor(), peer) != 1 || reopened.log.Len() != 1 {
		t.Fatal("exact replay did not select the peer Original once")
	}
	verifyVertex(true)
	if err := reopened.log.VisitRetained(func(entry mutationlog.Entry) error {
		encoded, err := encodeGraphPutEffectWAL(entry.Op)
		if err != nil || !bytes.Equal(encoded, expected) {
			return fmt.Errorf("replay changed the original decisions or bytes: %v", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

const physicalReceiptOriginChildOracle = "LANTERN_TEST_PHYSICAL_RECEIPT_ORIGIN_CHILD"
const physicalReceiptOriginCount = tarpOriginChunkRows + 1

type physicalReceiptOriginCut struct {
	Generation, Revision uint64
	HighWater            int64
	Digest               [32]byte
}

type physicalReceiptOriginExpected struct {
	Workspace   string
	Phase       string
	Cut         physicalReceiptOriginCut
	Retained    int
	Request     []byte
	Original    []byte
	StoppedRows []tarp.Entry
}

func openPhysicalReceiptOriginGraph(t *testing.T, cfg ReceiptDatabaseConfig, fresh bool) (*graphstore.DB, *graphcache.GraphCache[string, *pb.Vertex], TarpGraphStager) {
	t.Helper()
	ctx := t.Context()
	openDB := graphstore.OpenExisting
	if fresh {
		openDB = graphstore.Open
	}
	db, err := openDB(ctx, cfg.Path, cfg.NodeID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](cfg.DefaultTTL)
	if err := cfg.ConfigureGraph(graph); err != nil {
		t.Fatal(err)
	}
	stage, err := RestoreNamespacedReceiptStorage(ctx, graph, db)
	if err != nil {
		t.Fatal(err)
	}
	return db, graph, stage
}

func activatePhysicalReceiptOriginRuntime(t *testing.T, rt *ServingRuntime) *PublicAPI {
	t.Helper()
	executor, replica := rt.Executor().WithTombstoneTTL(time.Hour), rt.Replication()
	if err := rt.CertifyInstallation(executor, replica); err != nil {
		t.Fatal(err)
	}
	if err := rt.CertifyReceiptBackup(executor, replica); err != nil {
		t.Fatal(err)
	}
	if err := rt.ActivatePublicReceipts(executor, replica); err != nil {
		t.Fatal(err)
	}
	return executor.Public()
}

func observePhysicalReceiptOriginCut(t *testing.T, db *graphstore.DB) physicalReceiptOriginCut {
	t.Helper()
	var observed physicalReceiptOriginCut
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		receipt, err := readTarpReceiptCut(view.Snapshot, view.Generation)
		if err != nil {
			return err
		}
		digest, err := graphstore.StateDigest(t.Context(), view.Generation, view.Snapshot)
		observed = physicalReceiptOriginCut{view.Generation, view.Revision, receipt.highWater, digest}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return observed
}

func testPhysicalENOSPCReceiptOriginRebuild(t *testing.T, _ physicalENOSPCVolume, workspace string) {
	ctx := t.Context()
	cfg := certifiedReceiptOrdinaryAddConfig(filepath.Join(workspace, "receipt-origins"))
	db, graph, stage := openPhysicalReceiptOriginGraph(t, cfg, true)
	seed, err := NewTarpReceiptServingRuntime(ctx, graph, db, stage, cfg, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = seed.Close() })
	request := &pb.PutVerticesRequest{
		Vertices:       []*pb.Vertex{{Key: "origin-rebuild", Value: &pb.Vertex_String_{String_: "accepted Original"}}},
		IfAbsent:       true,
		ReceiptContext: publicReceiptContext(t, seed, 0x63, 1),
	}
	public := activatePhysicalReceiptOriginRuntime(t, seed)
	original, err := public.PutVertices(ctx, request)
	want := pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE
	if err != nil || !reflect.DeepEqual(original.GetOutcomes(), []pb.PutOutcome{want}) ||
		requireCommittedOriginSequence(t, seed.Executor(), cfg.NodeID) != 1 {
		t.Fatalf("seed Receipt Original = %v/%v", original, err)
	}
	// A cold Full cut only requires an Origin file beyond the resident delta.
	wall := seed.clock.Now().WallNs
	for i := 1; i < physicalReceiptOriginCount; i++ {
		if err := seed.Executor().ApplyMutation(ctx, testStartupPeerOrigin(i, wall, "other-origin")); err != nil {
			t.Fatal(err)
		}
	}
	expected := physicalReceiptOriginExpected{
		Workspace: filepath.Base(workspace), Cut: observePhysicalReceiptOriginCut(t, seed.GraphStore()), Retained: seed.log.Len(),
	}
	operationID := request.GetReceiptContext().GetOperationIds()[0]
	if err := seed.GraphStore().WithReadView(func(view *graphstore.ReadView) error {
		keys := [][]byte{
			tarpServiceKey(view.Generation, tarpReceiptManifest),
			append(tarpServiceKey(view.Generation, tarpReceiptRow), operationID...),
			tarpServiceKey(view.Generation, tarpRelayManifest),
			tarpOriginKey(view.Generation, cfg.NodeID),
		}
		for _, key := range keys {
			value, err := view.Snapshot.Get(key)
			if err != nil {
				return err
			}
			expected.StoppedRows = append(expected.StoppedRows, tarp.Entry{Key: key, Value: value})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if expected.Request, err = proto.Marshal(request); err != nil {
		t.Fatal(err)
	}
	if expected.Original, err = proto.Marshal(original); err != nil {
		t.Fatal(err)
	}
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, phase := range []string{"refuse-open", "refuse", "refuse-index", "reopen"} {
		t.Run(phase, func(t *testing.T) {
			if phase == "refuse-index" {
				// The authoritative DATA and CURRENT stay in place. Removing
				// the closed store's derived INDEX forces native Full rebuild.
				indexes, err := filepath.Glob(filepath.Join(cfg.Path, "INDEX-*"))
				if err != nil || len(indexes) == 0 {
					t.Fatalf("expected a closed Tarp INDEX checkpoint: %v/%v", indexes, err)
				}
				for _, index := range indexes {
					if err := os.Remove(index); err != nil {
						t.Fatal(err)
					}
				}
			}
			expected.Phase = phase
			oracle, err := json.Marshal(expected)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			cmd := exec.CommandContext(ctx, exe, "-test.run=^TestNativeTarpPhysicalENOSPC$", "-test.v")
			cmd.Env = append(os.Environ(), physicalReceiptOriginChildOracle+"="+string(oracle))
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("%s child: %v\n%s", phase, err, out)
			}
			t.Logf("%s child PID %d:\n%s", phase, cmd.ProcessState.Pid(), out)
		})
		if t.Failed() {
			return
		}
	}
}

func testPhysicalENOSPCReceiptOriginChild(t *testing.T, volume physicalENOSPCVolume, oracle string) {
	var expected physicalReceiptOriginExpected
	if len(oracle) > 8<<10 || json.Unmarshal([]byte(oracle), &expected) != nil ||
		!strings.HasPrefix(expected.Workspace, "lantern-enospc-") || filepath.Base(expected.Workspace) != expected.Workspace ||
		len(expected.StoppedRows) != 4 || (expected.Phase != "refuse-open" && expected.Phase != "refuse" &&
		expected.Phase != "refuse-index" && expected.Phase != "reopen") {
		t.Fatal("invalid physical Receipt Origin child oracle")
	}
	ctx, workspace := t.Context(), filepath.Join(volume.root, expected.Workspace)
	path := filepath.Join(workspace, "receipt-origins")
	canonical, err := filepath.EvalSymlinks(path)
	var fs unix.Statfs_t
	if err != nil || canonical != path || unix.Statfs(path, &fs) != nil || fs.Fsid != volume.fs.Fsid {
		t.Fatal("physical Receipt Origin child requires its workspace on the verified filesystem")
	}
	cfg := certifiedReceiptOrdinaryAddConfig(path)
	cfg.Now = time.UnixMilli(expected.Cut.HighWater)
	cfg.Receipt.ClockHighWater = cfg.Now
	if expected.Phase == "refuse-open" {
		// Preserve the stopped store's INDEX. This boundary is the actual
		// Tarp cold open, before Lantern can construct a serving runtime.
		current := filepath.Join(path, "CURRENT")
		selected, err := os.ReadFile(current)
		if err != nil {
			t.Fatal(err)
		}
		release := volume.exhaust(t, workspace)
		if err := unix.Statfs(path, &fs); err != nil || fs.Fsid != volume.fs.Fsid || fs.Bavail != 0 {
			t.Fatalf("cold open requires zero available blocks on the verified filesystem: %d, %v", fs.Bavail, err)
		}
		db, err := graphstore.OpenExisting(ctx, path, cfg.NodeID)
		if db != nil {
			t.Cleanup(func() { _ = db.Close() })
			t.Fatal("a cold Graph owner was returned on the exhausted filesystem")
		}
		failure := requirePhysicalCapacityFailure(t, err)
		if failure.Operation != "open" || failure.Outcome != tarp.NotApplied {
			t.Fatalf("cold native open did not report a definite refusal: %v", failure)
		}
		for _, row := range expected.StoppedRows {
			got, err := tarp.InspectKey(ctx, path, row.Key)
			if err != nil || !bytes.Equal(got, row.Value) {
				t.Fatalf("stopped inspection changed or could not verify service row %x: %v", row.Key, err)
			}
		}
		if observed, err := os.ReadFile(current); err != nil || !bytes.Equal(observed, selected) {
			t.Fatalf("refused native open or stopped inspection changed CURRENT: %v", err)
		}
		release()
		if err := unix.Statfs(path, &fs); err != nil || fs.Fsid != volume.fs.Fsid || fs.Bavail == 0 {
			t.Fatalf("releasing the filler did not return capacity to the same volume: %d, %v", fs.Bavail, err)
		}
		t.Logf("cold open refused; stopped inspection matched four exact service rows and CURRENT, then released %d available blocks", fs.Bavail)
		return
	}
	if expected.Phase == "refuse-index" {
		current := filepath.Join(path, "CURRENT")
		selected, err := os.ReadFile(current)
		if err != nil {
			t.Fatal(err)
		}
		// Let the opener begin replay/index work before hitting the full
		// filesystem. The workspace is derived and carries no selected rows.
		if err := os.MkdirAll(filepath.Join(path, ".tarp-work"), 0700); err != nil {
			t.Fatal(err)
		}
		release := volume.exhaust(t, workspace)
		db, err := graphstore.OpenExisting(ctx, path, cfg.NodeID)
		if db != nil {
			t.Cleanup(func() { _ = db.Close() })
			t.Fatal("cold native open returned a Graph on a full volume without its INDEX")
		}
		failure := requirePhysicalCapacityFailure(t, err)
		if failure.Operation != "open" || failure.Outcome != tarp.NotApplied ||
			!strings.Contains(failure.Error(), ".tarp-work/") {
			t.Fatalf("cold native open did not refuse reconstruction in its workspace: %v", failure)
		}
		if observed, err := os.ReadFile(current); err != nil || !bytes.Equal(observed, selected) {
			t.Fatalf("refused native INDEX rebuild changed CURRENT: %v", err)
		}
		release()
		return
	}
	db, graph, stage := openPhysicalReceiptOriginGraph(t, cfg, false)
	if expected.Phase == "refuse" {
		// Isolate the Origin recovery write after Tarp's native index has opened.
		release := volume.exhaust(t, workspace)
		refused, err := NewTarpReceiptServingRuntime(ctx, graph, db, stage, cfg, false)
		if refused != nil {
			t.Cleanup(func() { _ = refused.Close() })
		}
		if refused != nil || !errors.Is(err, syscall.ENOSPC) || !strings.Contains(err.Error(), "build acknowledged Origin recovery image") {
			t.Fatalf("cold startup did not stop at Origin image capacity: ready=%t err=%v", refused != nil, err)
		}
		t.Logf("cold startup refused with kernel ENOSPC: %v", err)
		if stopped := observePhysicalReceiptOriginCut(t, db); stopped != expected.Cut {
			t.Fatalf("stopped startup changed the selected Graph, Origin, relay or Receipt bytes: got %+v, want %+v", stopped, expected.Cut)
		}
		// Closing Tarp checkpoints the index and needs headroom of its own.
		release()
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		return
	}

	ready, err := NewTarpReceiptServingRuntime(ctx, graph, db, stage, cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ready.Close() })
	if recovered := observePhysicalReceiptOriginCut(t, ready.GraphStore()); recovered != expected.Cut ||
		ready.OriginRecoveryScratchBytes() != physicalReceiptOriginCount*originRecoveryRecordBytes || ready.log.Len() != expected.Retained ||
		requireCommittedOriginSequence(t, ready.Executor(), cfg.NodeID) != 1 {
		t.Fatalf("reopen changed the selected cut or Original: got %+v, want %+v", recovered, expected.Cut)
	}
	var request pb.PutVerticesRequest
	var original pb.PutVerticesResponse
	if err := errors.Join(proto.Unmarshal(expected.Request, &request), proto.Unmarshal(expected.Original, &original)); err != nil {
		t.Fatal(err)
	}
	public := activatePhysicalReceiptOriginRuntime(t, ready)
	vertex, err := public.GetVertex(ctx, &pb.GetVertexRequest{Key: request.GetVertices()[0].GetKey()})
	if err != nil || !proto.Equal(vertex.GetVertex(), request.GetVertices()[0]) {
		t.Fatalf("exact Original Vertex after cold reopen = %v/%v", vertex, err)
	}
	replay, err := public.PutVertices(ctx, &request)
	if err != nil || !proto.Equal(replay, &original) || ready.log.Len() != expected.Retained {
		t.Fatalf("exact if-absent original retry = %v/%v", replay, err)
	}
	operationID := request.GetReceiptContext().GetOperationIds()[0]
	status, err := public.GetReceiptStatus(ctx, &pb.GetReceiptStatusRequest{OperationId: operationID})
	if err != nil || status.GetStatus().GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED ||
		status.GetStatus().GetReceipt().GetOriginalResult().GetPutVertexOutcome() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
		t.Fatalf("exact original Receipt status = %v/%v", status, err)
	}
}

func TestStagedStorageSpaceFailureKeepsAmbiguousOutcome(t *testing.T) {
	err := fmt.Errorf("%w: %w", mutationlog.ErrWALIndeterminate, tarp.ErrNoSpace)
	disposition := classifyPublication(err)
	if !disposition.requiresRecovery() || connect.CodeOf(publicationRPCError(err, disposition)) != connect.CodeUnavailable ||
		canRetainStagedGraphWAL(disposition, err) {
		t.Fatal("physical space failure hid an indeterminate outcome")
	}
}
