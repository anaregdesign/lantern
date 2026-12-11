package dataruntime

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/authorcustody"
	"github.com/anaregdesign/lantern/server/internal/historycoverage"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/peerauth"
	"github.com/anaregdesign/tarp"
	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/proto"
)

func TestAuthorCustodyOwnsNativePublicationAndRejectsOldImage(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	dataDir, journal := filepath.Join(dir, "data"), filepath.Join(dir, "custody")
	node := hlc.NodeID{0x15}
	db, err := graphstore.Open(ctx, dataDir, node)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	now := time.Now().UTC()
	identity, owner, verified, private := selectTestAuthorEpoch(t, ctx, db, journal, now)
	t.Cleanup(func() { _ = owner.Close() })
	older := filepath.Join(dir, "old-backup")
	if _, err := db.Backup(ctx, older, nil, func(uint64, uint64, *tarp.Snapshot) error { return nil }); err != nil {
		t.Fatal(err)
	}

	denyAfterPrep := true
	leaseEnded := errors.New("test signed lease ended during checkpoint sync")
	authorize := func(_ context.Context, epoch authorcustody.Epoch) error {
		state, err := owner.State()
		if err != nil {
			return err
		}
		if epoch != state.Epoch || denyAfterPrep && state.Pending != nil {
			return leaseEnded
		}
		return nil
	}
	openRuntime := func(db *graphstore.DB, author *AuthorCustodyRuntime) (*ServingRuntime, error) {
		graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](time.Hour)
		graph.RetainDanglingEdgeHistory()
		stage, err := RestoreNamespacedGraphOnlyStorage(ctx, graph, db)
		if err != nil {
			return nil, err
		}
		return NewTarpGraphServingRuntimeWithAuthor(ctx, graph, db, mutationlog.Options{Capacity: 4}, stage, keyspace.Version, author)
	}
	if runtime, err := openRuntime(db, nil); !errors.Is(err, ErrAuthorCustodyRequired) {
		if runtime != nil {
			_ = runtime.Close()
		}
		t.Fatalf("runtime without independent custody accepted marked image: %v", err)
	}
	author := &AuthorCustodyRuntime{Owner: owner, Coverage: verified, Authorize: authorize,
		SignOriginal: func(_ context.Context, epoch authorcustody.Epoch, original historycoverage.Original) ([]byte, error) {
			return verified.SignOriginal(private, original, epoch.Cohort, now, now)
		},
	}
	runtime, err := openRuntime(db, author)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.Close() })
	runtime.RequireManagedGraphProjection()
	executor := runtime.Executor()
	if err := runtime.CertifyStartupInstallation(executor, runtime.Replication(), 0); err != nil {
		t.Fatal(err)
	}
	put := func() error {
		_, err := executor.PutVertices(ctx, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{{Key: "data:author"}}})
		return err
	}
	revision := db.CommittedRevision()
	if err := put(); !errors.Is(err, leaseEnded) || db.CommittedRevision() != revision {
		t.Fatalf("lost lease crossed the native commit: revision=%d error=%v", db.CommittedRevision(), err)
	}
	state, err := owner.State()
	if err != nil || state.Pending != nil || state.Acknowledged.Origin.LastSeq != 0 {
		t.Fatalf("definite refusal did not settle the exact intent: %+v %v", state, err)
	}
	denyAfterPrep = false
	live, err := runtime.log.SubscribeTail(1, 4, func(entry mutationlog.Entry) (mutationlog.Entry, error) {
		frame, err := subscribeMutationFrame(entry.Op)
		entry.Op = frame.GetMutation()
		return entry, err
	})
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close()
	if err := put(); err != nil {
		t.Fatal(err)
	}
	state, err = owner.State()
	if err != nil || state.Pending != nil || state.Acknowledged.Origin.LastSeq != 1 || state.Acknowledged.Original == ([32]byte{}) {
		t.Fatalf("acknowledged write does not have a settled native intent: %+v %v", state, err)
	}
	var proof []byte
	select {
	case entry := <-live.Entries():
		mutation, ok := entry.Op.(*pb.Mutation)
		if !ok {
			t.Fatalf("live tail lost the Original: %v", live.Err())
		}
		proof = mutation.GetD4OriginalProof()
		statement, err := incomingOriginalStatement(withoutAuthorProof(mutation), false)
		if err != nil || verified.VerifyRetainedOriginal(statement, proof) != nil {
			t.Fatalf("live tail lost the author's exact proof: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("live tail did not release the Original")
	}
	if err := live.Close(); err != nil {
		t.Fatal(err)
	}
	if err := runtime.Close(); err != nil {
		t.Fatal(err)
	}
	owner, err = authorcustody.OpenBound(journal, identity.Digest())
	if err != nil {
		t.Fatal(err)
	}
	author.Owner = owner
	staleDir := filepath.Join(dir, "old-restored")
	if err := graphstore.Restore(ctx, older, staleDir); err != nil {
		t.Fatal(err)
	}
	stale, err := graphstore.OpenExisting(ctx, staleDir, node)
	if err != nil {
		t.Fatal(err)
	}
	defer stale.Close()
	if restored, err := openRuntime(stale, author); !errors.Is(err, authorcustody.ErrConflict) {
		if restored != nil {
			_ = restored.Close()
		}
		t.Fatalf("older Graph image restored prior write authority: %v", err)
	}
	current, err := graphstore.OpenExisting(ctx, dataDir, node)
	if err != nil {
		t.Fatal(err)
	}
	defer current.Close()
	reopened, err := openRuntime(current, author)
	if err != nil {
		t.Fatalf("settled native cut failed to reopen: %v", err)
	}
	defer reopened.Close()
	reader, err := reopened.tarp.Pin()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	ref, ok := reopened.log.LookupRetainedReference(1)
	if !ok {
		t.Fatal("reopen lost the retained Original reference")
	}
	entry, err := reader.Read(ref)
	if err != nil {
		t.Fatal(err)
	}
	frame, err := subscribeMutationFrame(entry.Op)
	if err != nil || !bytes.Equal(frame.GetMutation().GetD4OriginalProof(), proof) {
		t.Fatalf("reopened Relay proof differs from live tail: %v", err)
	}
	if err := errors.Join(reader.Close(), reopened.Close()); err != nil {
		t.Fatal(err)
	}
	stopped, err := graphstore.OpenExisting(ctx, dataDir, node)
	if err != nil {
		t.Fatal(err)
	}
	defer stopped.Close()
	if cut, err := VerifyStoppedAuthorCut(ctx, stopped, keyspace.Version, verified, nil, true); err != nil || cut.Original != state.Acknowledged.Original {
		t.Fatalf("stopped fence lost settled Original: %+v %v", cut, err)
	}
	// Corrupt only the retained signature bytes. The selected manifest and
	// latest local Origin still report their previous, matching evidence.
	if err := stopped.UpdateServiceRows(ctx, func(gen uint64, snap *tarp.Snapshot, writer graphstore.Writer) error {
		key := tarpEntryKey(gen, 1)
		raw, err := snap.GetContext(ctx, key)
		if err != nil {
			return err
		}
		raw[len(raw)-1] ^= 1
		writer.Put(key, raw)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if cut, err := VerifyStoppedAuthorCut(ctx, stopped, keyspace.Version, verified, nil, true); err == nil || cut != (authorcustody.Cut{}) {
		t.Fatalf("stopped fence authorized corrupted retained history: %+v %v", cut, err)
	}
}

func TestAuthorCustodyOriginalPhysicalENOSPC(t *testing.T) {
	t.Run("GraphOnly", func(t *testing.T) {
		testAuthorCustodyOriginalPhysicalENOSPC(t, nil)
	})
	t.Run("Receipt", func(t *testing.T) {
		policy := mutationreceipt.Config{Epoch: mutationreceipt.Epoch{0x45}, Retention: time.Hour, MaxEntries: 32, MaxBytes: 1 << 20}
		testAuthorCustodyOriginalPhysicalENOSPC(t, &policy)
	})
}

func testAuthorCustodyOriginalPhysicalENOSPC(t *testing.T, policy *mutationreceipt.Config) {
	t.Helper()
	workspace, exhaust := PhysicalENOSPCWorkspace(t)
	ctx := t.Context()
	dir := t.TempDir()
	var held, graphVolume unix.Stat_t
	if err := errors.Join(unix.Stat(workspace, &held), unix.Stat(dir, &graphVolume)); err != nil || held.Dev == graphVolume.Dev {
		t.Fatalf("original custody pressure must leave the native Graph filesystem writable: %v", err)
	}
	path, journal := filepath.Join(dir, "graph"), filepath.Join(workspace, "custody")
	node := hlc.NodeID{0x16}
	db, err := graphstore.Open(ctx, path, node)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	now := time.Now().UTC()
	identity, owner, verified, private := selectTestAuthorEpochWithReceipt(t, ctx, db, journal, now, policy)
	var ready func(authorcustody.State)
	author := &AuthorCustodyRuntime{Owner: owner, Coverage: verified,
		Authorize: func(_ context.Context, epoch authorcustody.Epoch) error {
			state, err := owner.State()
			if err != nil {
				return err
			}
			if state.Epoch != epoch || now.UnixNano() < epoch.Starts || now.UnixNano() >= epoch.Ends {
				return authorcustody.ErrConflict
			}
			if ready != nil && state.Pending != nil {
				ready(state)
			}
			return nil
		},
		SignOriginal: func(_ context.Context, epoch authorcustody.Epoch, original historycoverage.Original) ([]byte, error) {
			return verified.SignOriginal(private, original, epoch.Cohort, now, now)
		},
	}
	openRuntime := func(db *graphstore.DB) *ServingRuntime {
		graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](time.Hour)
		configureGraph := func(graph *graphcache.GraphCache[string, *pb.Vertex]) error {
			graph.RetainDanglingEdgeHistory()
			graphcache.EnableStorageKeyPrefixIndex(graph)
			return nil
		}
		if err := configureGraph(graph); err != nil {
			t.Fatal(err)
		}
		log := mutationlog.Options{Capacity: 8}
		var rt *ServingRuntime
		if policy == nil {
			stage, err := RestoreNamespacedGraphOnlyStorage(ctx, graph, db)
			if err != nil {
				t.Fatal(err)
			}
			rt, err = NewTarpGraphServingRuntimeWithAuthor(ctx, graph, db, log, stage, keyspace.Version, author)
			if err != nil {
				t.Fatal(err)
			}
		} else {
			stage, err := RestoreNamespacedReceiptStorage(ctx, graph, db)
			if err != nil {
				t.Fatal(err)
			}
			rt, err = NewTarpReceiptServingRuntime(ctx, graph, db, stage, ReceiptDatabaseConfig{
				NamespaceFormat: keyspace.Version, Receipt: *policy, Log: log, DefaultTTL: time.Hour,
				ConfigureGraph: configureGraph, NodeID: node, Now: now, BaselineCodec: &receiptBaselineTestCodec{}, AuthorCustody: author,
			}, false)
			if err != nil {
				t.Fatal(err)
			}
		}
		t.Cleanup(func() { _ = rt.Close() })
		rt.RequireManagedGraphProjection()
		executor, replication := rt.Executor().WithTombstoneTTL(time.Hour), rt.Replication()
		if err := rt.CertifyStartupInstallation(executor, replication, 1<<20); err != nil {
			t.Fatal(err)
		}
		if policy != nil {
			if err := rt.CertifyReceiptBackup(executor, replication); err != nil {
				t.Fatal(err)
			}
			if err := rt.ActivatePublicReceipts(executor, replication); err != nil {
				t.Fatal(err)
			}
		}
		return rt
	}
	runtime := openRuntime(db)
	public := runtime.Executor().Public()
	const key = "custody-original"
	request := &pb.PutVerticesRequest{Vertices: []*pb.Vertex{{Key: key, Value: &pb.Vertex_String_{String_: key}}}}
	var statusRequest *pb.GetReceiptStatusRequest
	if policy != nil {
		capability, err := public.GetReceiptCapability(ctx, &pb.GetReceiptCapabilityRequest{})
		if err != nil || !capability.GetEnabled() {
			t.Fatalf("receipt capability unavailable: %v, %v", capability, err)
		}
		operation, err := mutationreceipt.NewID(policy.Epoch, now.Add(-time.Second), [24]byte{1})
		if err != nil {
			t.Fatal(err)
		}
		group := [16]byte{1}
		request.ReceiptContext = &pb.MutationReceiptContext{OperationIds: [][]byte{operation.Bytes()},
			LogicalCallId: group[:], Endpoint: capability.GetEndpoint()}
		statusRequest = &pb.GetReceiptStatusRequest{OperationId: operation.Bytes()}
	}
	readCut := func(db *graphstore.DB) authorcustody.Cut {
		view, err := db.Read()
		if err != nil {
			t.Fatal(err)
		}
		cut, err := ReadAuthorCustodyCut(ctx, view, keyspace.Version, false)
		if err := errors.Join(err, view.Close()); err != nil {
			t.Fatal(err)
		}
		return cut
	}
	before := readCut(db)
	checkpoint, err := os.ReadFile(journal)
	if err != nil {
		t.Fatal(err)
	}
	release := exhaust()
	out, err := public.PutVertices(ctx, request)
	var storage *tarp.OpError
	if out != nil || connect.CodeOf(err) != connect.CodeResourceExhausted || !errors.Is(err, syscall.ENOSPC) ||
		!errors.As(err, &storage) || storage.Outcome != tarp.NotApplied {
		t.Fatalf("fresh Original without space was not definitively refused: %v, %v", out, err)
	}
	stored, err := os.ReadFile(journal)
	if err != nil || !bytes.Equal(stored, checkpoint) {
		t.Fatalf("refused preparation replaced the active checkpoint: %v", err)
	}
	refused := readCut(db)
	if refused.Generation != before.Generation || refused.Graph != before.Graph || refused.LocalSeq != before.LocalSeq ||
		refused.Relay != before.Relay || refused.Original != before.Original || refused.Origin != before.Origin ||
		refused.Receipt.Count != before.Receipt.Count || refused.Receipt.Digest != before.Receipt.Digest {
		t.Fatalf("refused preparation left Graph data or Receipt effects: %+v", refused)
	}
	get := &pb.GetVertexRequest{Key: key}
	if vertex, err := public.GetVertex(ctx, get); vertex != nil || connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("refused Graph value was visible: %v, %v", vertex, err)
	}
	if statusRequest != nil {
		value, err := public.GetReceiptStatus(ctx, statusRequest)
		if err != nil || value.GetStatus().GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_NOT_YET_OBSERVED {
			t.Fatalf("refused preparation exposed an Original Receipt: %v, %v", value, err)
		}
	}
	release()

	var pending authorcustody.State
	ready = func(state authorcustody.State) {
		if pending.Pending == nil {
			pending = state
			release = exhaust()
		}
	}
	out, err = public.PutVertices(ctx, request)
	if err != nil || len(out.GetOutcomes()) != 1 || out.GetOutcomes()[0] != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE || pending.Pending == nil {
		t.Fatalf("prepared Original did not publish under exhausted custody: %v, %v", out, err)
	}
	ready = nil
	selected := readCut(db)
	active, err := owner.State()
	if err != nil || active.Phase != authorcustody.Active || active.Pending != nil || active.Epoch != pending.Epoch ||
		active.Revision != pending.Revision+1 || active.Acknowledged != selected || selected.Original != pending.Pending.Digest ||
		selected.Origin != pending.Pending.Origin || selected.LocalSeq != before.LocalSeq+1 {
		t.Fatalf("custody did not settle the exact native Original: %+v, %v", active, err)
	}
	status := func(api *PublicAPI) *pb.GetReceiptStatusResponse {
		if statusRequest == nil {
			return nil
		}
		value, err := api.GetReceiptStatus(ctx, statusRequest)
		if err != nil || value.GetStatus().GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED ||
			value.GetStatus().GetReceipt().GetOriginalResult().GetPutVertexOutcome() != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
			t.Fatalf("settled Original lost its Receipt: %v, %v", value, err)
		}
		return value
	}
	liveStatus := status(public)
	if err := runtime.Close(); err != nil {
		t.Fatal(err)
	}
	owner, err = authorcustody.OpenBound(journal, identity.Digest())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = owner.Close() })
	author.Owner = owner
	db, err = graphstore.OpenExisting(ctx, path, node)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	cold := openRuntime(db).Executor().Public()
	recovered, err := owner.State()
	if err != nil || recovered.Pending != nil || recovered.Revision != active.Revision || recovered.Acknowledged != selected {
		t.Fatalf("cold custody did not preserve the exact active cut at zero available blocks: %+v, %v", recovered, err)
	}
	if value, err := cold.GetVertex(ctx, get); err != nil || value.GetVertex().GetString_() != key {
		t.Fatalf("cold Graph did not preserve the Original: %v, %v", value, err)
	}
	if !proto.Equal(liveStatus, status(cold)) {
		t.Fatal("cold Receipt does not equal the original response")
	}
	release()
	t.Logf("verified definite preparation refusal and exact live and cold Original sequence %d with custody at zero blocks", selected.Origin.LastSeq)
}

func selectTestAuthorEpoch(t *testing.T, ctx context.Context, db *graphstore.DB, journal string, now time.Time) (authorcustody.Identity, *authorcustody.Owner, *historycoverage.Verified, ed25519.PrivateKey) {
	t.Helper()
	return selectTestAuthorEpochWithReceipt(t, ctx, db, journal, now, nil)
}

func selectTestAuthorEpochWithReceipt(t *testing.T, ctx context.Context, db *graphstore.DB, journal string, now time.Time, receipt *mutationreceipt.Config) (authorcustody.Identity, *authorcustody.Owner, *historycoverage.Verified, ed25519.PrivateKey) {
	t.Helper()
	operator, operatorPrivate, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(public)
	if err != nil {
		t.Fatal(err)
	}
	domain := peerauth.Domain{Deployment: [16]byte{7}, NamespaceFormat: keyspace.Version, AuthMode: "off", TrustDigest: [32]byte{8}}
	member := peerauth.Member{ID: [16]byte{9}, Identity: "spiffe://author-custody.test/node-a", Origin: "https://127.0.0.1:17300", SPKI: sha256.Sum256(der)}
	manifest := peerauth.Manifest{Version: 1, CohortRevision: 1, Domain: domain,
		IssuedAt: now.Add(-time.Minute), ExpiresAt: now.Add(3 * time.Minute), Members: []peerauth.Member{member}}
	roster, err := peerauth.SignManifest(manifest, operatorPrivate)
	if err != nil {
		t.Fatal(err)
	}
	identity := authorcustody.Identity{Domain: domain.Digest(), Member: member.ID, Origin: db.NodeID(), Key: [32]byte(public)}
	if err := EnrollAuthorCustody(ctx, db, identity); err != nil {
		t.Fatal(err)
	}
	if err := InitializeAuthorCustodyCut(ctx, db, keyspace.Version, receipt, now); err != nil {
		t.Fatal(err)
	}
	owner, err := authorcustody.CreateUnenrolled(journal, identity)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = owner.Close() })
	binding, err := historycoverage.BindAuthor(manifest.Cohort(), member, db.NodeID(), public)
	if err != nil {
		t.Fatal(err)
	}
	format := pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1
	var policy historycoverage.ReceiptEpochPolicy
	if receipt != nil {
		format = pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT
		store, err := mutationreceipt.New(*receipt)
		if err != nil {
			t.Fatal(err)
		}
		policy = historycoverage.ReceiptEpochPolicy{Epoch: receipt.Epoch, Fingerprint: store.PolicyFingerprint()}
	}
	cut, err := historycoverage.EmptyGenesisCut(format, db.NodeID(), policy)
	if err != nil {
		t.Fatal(err)
	}
	certificate := historycoverage.Certificate{Domain: domain.Digest(), Epoch: 1, ActiveRoster: historycoverage.RosterDigest(roster),
		Starts: now.Add(-time.Second).UnixNano(), Ends: now.Add(time.Minute).UnixNano(), Donor: member.ID, Cut: cut,
		Authors: []historycoverage.Author{{Binding: binding, FirstSeq: 1}}}
	donorMessage, err := certificate.DonorSigningMessage()
	if err != nil {
		t.Fatal(err)
	}
	certificate.DonorSignature = [ed25519.SignatureSize]byte(ed25519.Sign(private, donorMessage))
	operatorMessage, err := certificate.OperatorSigningMessage()
	if err != nil {
		t.Fatal(err)
	}
	certificate.OperatorSignature = [ed25519.SignatureSize]byte(ed25519.Sign(operatorPrivate, operatorMessage))
	raw, err := certificate.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	verified, err := SelectAuthorGenesis(ctx, db, owner, keyspace.Version, AuthorCoverageSelection{Certificate: raw, Roster: roster}, domain, operator,
		func() (time.Time, time.Time, error) { return now, now, nil })
	if err != nil {
		t.Fatal(err)
	}
	return identity, owner, verified, private
}
