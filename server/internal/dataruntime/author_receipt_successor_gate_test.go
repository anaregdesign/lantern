package dataruntime_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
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
	"github.com/anaregdesign/lantern/core/storage/tarp"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
	"github.com/anaregdesign/lantern/server/backup"
	"github.com/anaregdesign/lantern/server/internal/authorcustody"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/internal/historycoverage"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/peerauth"
	"github.com/anaregdesign/lantern/server/provider"
	"github.com/anaregdesign/lantern/server/replication"
	"github.com/anaregdesign/lantern/server/service"
	"github.com/anaregdesign/tarp"
	"google.golang.org/protobuf/proto"
)

func TestNativeReceiptAuthorSuccessorRetainsOriginalOutcomeOnColdReopen(t *testing.T) {
	t.Run("same epoch", func(t *testing.T) { nativeReceiptAuthorSuccessor(t, false, nil) })
	t.Run("rotating epoch", func(t *testing.T) { nativeReceiptAuthorSuccessor(t, true, nil) })
}

type receiptSelectorPressure struct {
	path    string
	exhaust func() func()
}

func TestNativeReceiptEpochHandoffPhysicalSelectorENOSPC(t *testing.T) {
	workspace, exhaust := dataruntime.PhysicalENOSPCWorkspace(t)
	nativeReceiptAuthorSuccessor(t, true, &receiptSelectorPressure{path: filepath.Join(workspace, "receiver"), exhaust: exhaust})
}

func nativeReceiptAuthorSuccessor(t *testing.T, rotating bool, pressure *receiptSelectorPressure) {
	t.Helper()
	ctx := t.Context()
	now := time.Now().UTC()
	successorAt := now.Add(20 * time.Second)
	policy := mutationreceipt.Config{Epoch: mutationreceipt.Epoch{9}, Retention: time.Hour, MaxEntries: 32, MaxBytes: 1 << 20}
	ledger, err := mutationreceipt.New(policy)
	if err != nil {
		t.Fatal(err)
	}
	previousProfile := historycoverage.ReceiptEpochPolicy{Epoch: policy.Epoch, Fingerprint: ledger.PolicyFingerprint()}
	nextPolicy := policy
	if rotating {
		nextPolicy.Epoch = mutationreceipt.Epoch{10}
		nextPolicy.Retention = 2 * time.Hour
	}
	nextLedger, err := mutationreceipt.New(nextPolicy)
	if err != nil {
		t.Fatal(err)
	}
	nextProfile := historycoverage.ReceiptEpochPolicy{Epoch: nextPolicy.Epoch, Fingerprint: nextLedger.PolicyFingerprint()}
	operator := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{61}, ed25519.SeedSize))
	operatorPublic := operator.Public().(ed25519.PublicKey)
	domain := peerauth.Domain{Deployment: [16]byte{62}, NamespaceFormat: keyspace.Version, AuthMode: "off", TrustDigest: [32]byte{63}}
	overlap := rotating && pressure == nil
	var ca *x509.Certificate
	var caKey ed25519.PrivateKey
	var peerPaths [2]enrolledGraphPeer
	if overlap {
		ca, caKey = newReceiptSuccessorWorkloadCA(t, now)
		domain.TrustDigest = sha256.Sum256(ca.Raw)
		peerPaths[1].listener = httptest.NewUnstartedServer(nil)
		t.Cleanup(peerPaths[1].listener.Close)
	}
	manifest := peerauth.Manifest{Version: 1, CohortRevision: 1, Domain: domain,
		IssuedAt: now.Add(-time.Minute), ExpiresAt: now.Add(3 * time.Minute)}
	root := t.TempDir()
	type node struct {
		identity      authorcustody.Identity
		key           ed25519.PrivateKey
		path, journal string
		db            *graphstore.DB
		owner         *authorcustody.Owner
		coverage      *historycoverage.Verified
		runtime       *dataruntime.ServingRuntime
		backupper     *backup.Backupper
		frozen        authorcustody.Cut
	}
	var peers [2]node
	for i := range peers {
		item := &peers[i]
		member := peerauth.Member{ID: [16]byte{byte(i + 1)}, Identity: fmt.Sprintf("spiffe://receipt-successor.test/node-%d", i),
			Origin: fmt.Sprintf("https://127.0.0.1:%d", 17910+i)}
		item.key = ed25519.NewKeyFromSeed(bytes.Repeat([]byte{byte(64 + i)}, ed25519.SeedSize))
		if overlap {
			peerPaths[i].workload, item.key = enrolledGraphCertificate(t, ca, caKey, int64(i+2), member.Identity)
			if peerPaths[i].listener != nil {
				member.Origin = "https://" + peerPaths[i].listener.Listener.Addr().String()
			}
		}
		public := item.key.Public().(ed25519.PublicKey)
		spki, err := x509.MarshalPKIXPublicKey(public)
		if err != nil {
			t.Fatal(err)
		}
		member.SPKI = sha256.Sum256(spki)
		manifest.Members = append(manifest.Members, member)
		item.identity = authorcustody.Identity{Domain: domain.Digest(), Member: member.ID, Origin: hlc.NodeID{byte(i + 1)}, Key: [32]byte(public)}
		if overlap {
			peerPaths[i].member = member
			peerPaths[i].identity = item.identity
		}
		item.path, item.journal = filepath.Join(root, fmt.Sprintf("node-%d", i)), filepath.Join(root, fmt.Sprintf("custody-%d", i))
	}
	donor, receiver := &peers[0], &peers[1]
	if pressure != nil {
		receiver.path = pressure.path
	}
	backupConfig := backup.Config{Dir: filepath.Join(root, "points"), InstanceID: "receipt-donor", NamespaceFormat: keyspace.Version, Interval: time.Hour}
	roster, err := peerauth.SignManifest(manifest, operator)
	if err != nil {
		t.Fatal(err)
	}
	genesisCut, err := historycoverage.EmptyGenesisCut(pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT, donor.identity.Origin, previousProfile)
	if err != nil {
		t.Fatal(err)
	}
	rosterDigest := historycoverage.RosterDigest(roster)
	genesis := historycoverage.Certificate{Domain: domain.Digest(), Epoch: 1, ActiveRoster: rosterDigest,
		Donor: donor.identity.Member, Starts: now.Add(-time.Second).UnixNano(), Ends: successorAt.UnixNano(), Cut: genesisCut}
	for i, member := range manifest.Members {
		binding, err := historycoverage.BindAuthor(manifest.Cohort(), member, peers[i].identity.Origin, peers[i].identity.Key[:])
		if err != nil {
			t.Fatal(err)
		}
		genesis.Authors = append(genesis.Authors, historycoverage.Author{Binding: binding, FirstSeq: 1})
	}
	signDonor := func(cert historycoverage.Certificate) historycoverage.Certificate {
		t.Helper()
		donorMessage, err := cert.DonorSigningMessage()
		if err != nil {
			t.Fatal(err)
		}
		copy(cert.DonorSignature[:], ed25519.Sign(donor.key, donorMessage))
		return cert
	}
	sign := func(cert historycoverage.Certificate) []byte {
		t.Helper()
		cert = signDonor(cert)
		operatorMessage, err := cert.OperatorSigningMessage()
		if err != nil {
			t.Fatal(err)
		}
		copy(cert.OperatorSignature[:], ed25519.Sign(operator, operatorMessage))
		raw, err := cert.MarshalBinary()
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	configure := func(graph *graphcache.GraphCache[string, *pb.Vertex]) error {
		graph.RetainDanglingEdgeHistory()
		graphcache.EnableStorageKeyPrefixIndex(graph)
		return nil
	}
	newGraph := func() *graphcache.GraphCache[string, *pb.Vertex] {
		t.Helper()
		graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](time.Hour)
		if err := configure(graph); err != nil {
			t.Fatal(err)
		}
		return graph
	}
	config := func(item *node, at time.Time, receiptPolicy mutationreceipt.Config) dataruntime.ReceiptDatabaseConfig {
		return dataruntime.ReceiptDatabaseConfig{NamespaceFormat: keyspace.Version, Receipt: receiptPolicy, Log: mutationlog.Options{Capacity: 8},
			DefaultTTL: time.Hour, ConfigureGraph: configure, NodeID: item.identity.Origin, Now: at, BaselineCodec: backup.ReceiptBaselineCodec{}}
	}
	start := func(item *node, selected *historycoverage.Verified, at time.Time, receiptPolicy mutationreceipt.Config) {
		t.Helper()
		graph := newGraph()
		stage, err := dataruntime.RestoreNamespacedReceiptStorage(ctx, graph, item.db)
		if err != nil {
			t.Fatal(err)
		}
		cfg := config(item, at, receiptPolicy)
		cfg.AuthorCustody = &dataruntime.AuthorCustodyRuntime{Owner: item.owner, Coverage: selected,
			Authorize: func(_ context.Context, epoch authorcustody.Epoch) error {
				return dataruntime.CheckAuthorCoverageEpoch(selected, item.identity, epoch)
			}, SignOriginal: func(_ context.Context, epoch authorcustody.Epoch, original historycoverage.Original) ([]byte, error) {
				return selected.SignOriginal(item.key, original, epoch.Cohort, at, at)
			}}
		item.runtime, err = dataruntime.NewTarpReceiptServingRuntime(ctx, graph, item.db, stage, cfg, false)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = item.runtime.Close() })
		item.runtime.RequireManagedGraphProjection()
		executor, rep := item.runtime.Executor().WithTombstoneTTL(time.Hour), item.runtime.Replication()
		certified, err := provider.NewRuntimeCertified(item.runtime, executor, rep, provider.NetConfig{MaxSendMsgBytes: 1 << 20})
		if err != nil {
			t.Fatal(err)
		}
		if item == donor {
			item.backupper, err = provider.NewBackupper(backupConfig, provider.ReceiptConfig{Mode: provider.ReceiptModeRestart},
				item.runtime, executor, certified, provider.NewPrometheusRegistry(), nil)
		} else {
			err = item.runtime.CertifyReceiptBackup(executor, rep)
		}
		if err != nil {
			t.Fatal(err)
		}
		if err := item.runtime.ActivatePublicReceipts(executor, rep); err != nil {
			t.Fatal(err)
		}
	}
	genesisRaw := sign(genesis)
	for i := range peers {
		item := &peers[i]
		item.db, err = graphstore.Open(ctx, item.path, item.identity.Origin)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = item.db.Close() })
		if err := dataruntime.EnrollAuthorCustody(ctx, item.db, item.identity); err != nil {
			t.Fatal(err)
		}
		if err := dataruntime.InitializeAuthorCustodyCut(ctx, item.db, keyspace.Version, &policy, now); err != nil {
			t.Fatal(err)
		}
		item.owner, err = authorcustody.CreateUnenrolled(item.journal, item.identity)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = item.owner.Close() })
		item.coverage, err = dataruntime.SelectAuthorGenesis(ctx, item.db, item.owner, keyspace.Version,
			dataruntime.AuthorCoverageSelection{Certificate: genesisRaw, Roster: roster}, domain, operatorPublic,
			func() (time.Time, time.Time, error) { return now, now, nil })
		if err != nil {
			t.Fatal(err)
		}
		start(item, item.coverage, now, policy)
	}
	backupPoint := func() (string, [32]byte) {
		t.Helper()
		stats, err := donor.backupper.BackupNow(ctx)
		if err != nil || stats.PointID == 0 || stats.Members != 2 || stats.Bytes == 0 || stats.RetentionError != nil {
			t.Fatalf("physical Receipt Backup was not published: %+v, %v", stats, err)
		}
		points, err := filepath.Glob(filepath.Join(backupConfig.Dir, fmt.Sprintf("lantern-tarp-*-%020d", stats.PointID)))
		if err != nil || len(points) != 1 {
			t.Fatalf("physical catalog point %d = %v, %v", stats.PointID, points, err)
		}
		operatorCut, err := os.ReadFile(filepath.Join(points[0], "cut.json"))
		if err != nil || len(operatorCut) == 0 {
			t.Fatalf("could not retain the witnessed point %d: %v", stats.PointID, err)
		}
		return points[0], sha256.Sum256(operatorCut)
	}
	olderPoint, olderDigest := backupPoint()
	public := donor.runtime.Executor().Public()
	capability, err := public.GetReceiptCapability(ctx, &pb.GetReceiptCapabilityRequest{})
	if err != nil || !capability.GetEnabled() {
		t.Fatalf("donor Receipt capability = %v, %v", capability, err)
	}
	receiverCapability, err := receiver.runtime.Executor().Public().GetReceiptCapability(ctx, &pb.GetReceiptCapabilityRequest{})
	if err != nil || !receiverCapability.GetEnabled() {
		t.Fatalf("receiver Receipt capability = %v, %v", receiverCapability, err)
	}
	operation, err := mutationreceipt.NewID(policy.Epoch, now.Add(-time.Second), [24]byte{70})
	if err != nil {
		t.Fatal(err)
	}
	const key, value = "receipt-successor-vertex", "original committed value"
	group := [16]byte{71}
	put, err := public.PutVertices(ctx, &pb.PutVerticesRequest{
		Vertices:       []*pb.Vertex{{Key: key, Value: &pb.Vertex_String_{String_: value}}},
		ReceiptContext: &pb.MutationReceiptContext{OperationIds: [][]byte{operation.Bytes()}, LogicalCallId: group[:], Endpoint: capability.GetEndpoint()},
	})
	if err != nil || len(put.GetOutcomes()) != 1 || put.GetOutcomes()[0] != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
		t.Fatalf("authorized Receipt Put = %v, %v", put, err)
	}
	request := &pb.GetReceiptStatusRequest{OperationId: operation.Bytes()}
	status, err := public.GetReceiptStatus(ctx, request)
	if err != nil || status.GetStatus().GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED || status.GetStatus().GetReceipt().GetOriginalResult() == nil {
		t.Fatalf("donor lost the original outcome: %v, %v", status, err)
	}
	accepted := proto.CloneOf(status.GetStatus().GetReceipt())
	var receiverRequest *pb.GetReceiptStatusRequest
	var receiverAccepted *pb.MutationReceipt
	var receiverOldCount uint64
	if overlap {
		peerPaths[0].runtime, peerPaths[1].runtime = donor.runtime, receiver.runtime
		receiverRequest, receiverAccepted = replicateReceiptSuccessorNoop(t, peerPaths, ca, root, domain,
			operatorPublic, roster, policy.Epoch, receiverCapability.GetEndpoint(), now)
		receiverOldCount = 1
	}
	finalPoint, finalDigest := backupPoint()
	if finalPoint == olderPoint || finalDigest == olderDigest {
		t.Fatal("the empty and retained-Receipt cuts must be independently witnessed")
	}
	for i := range peers {
		if err := peers[i].runtime.Close(); err != nil {
			t.Fatal(err)
		}
	}
	openStopped := func(item *node) {
		t.Helper()
		item.db, err = graphstore.OpenExisting(ctx, item.path, item.identity.Origin)
		if err != nil {
			t.Fatal(err)
		}
		item.owner, err = authorcustody.OpenBound(item.journal, item.identity.Digest())
		if err != nil {
			t.Fatal(err)
		}
	}
	restored := filepath.Join(root, "restored-donor")
	restore := func(point string, cut [32]byte, journal string) error {
		return backup.RestoreGraphStoreWithAuthorCustody(ctx, point, restored, backupConfig.InstanceID,
			donor.identity.Origin, cut, tarpstorage.Budgets{}, journal)
	}
	refused := func(reason string, err error, cause error) {
		t.Helper()
		if err == nil || cause != nil && !errors.Is(err, cause) {
			t.Fatalf("physical Receipt restore with %s = %v, want refusal %v", reason, err, cause)
		}
		if _, statErr := os.Lstat(restored); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("restore with %s exposed a target: %v", reason, statErr)
		}
	}
	refused("active journal", restore(finalPoint, finalDigest, donor.journal), authorcustody.ErrConflict)
	successor := historycoverage.Certificate{Domain: domain.Digest(), PreviousEpoch: 1, Epoch: 2,
		PreviousCertificate: donor.coverage.Digest(), PredecessorRoster: rosterDigest, ActiveRoster: rosterDigest,
		Donor: donor.identity.Member, Starts: successorAt.UnixNano(), Ends: successorAt.Add(time.Minute).UnixNano()}
	if rotating {
		successor.ReceiptHandoff = historycoverage.ReceiptEpochHandoff{Predecessor: previousProfile, Successor: nextProfile}
	}
	for i := range peers {
		item := &peers[i]
		openStopped(item)
		item.frozen, err = dataruntime.VerifyStoppedAuthorCut(ctx, item.db, keyspace.Version, item.coverage, &policy, item == donor)
		if err != nil {
			t.Fatal(err)
		}
		state, err := item.owner.State()
		if err != nil {
			t.Fatal(err)
		}
		fence, err := item.owner.Freeze(state.Epoch, item.frozen, successor.Transition(), item.key)
		if err != nil {
			t.Fatal(err)
		}
		successor.Fences = append(successor.Fences, fence.Fence)
		successor.Authors = append(successor.Authors, historycoverage.Author{Binding: genesis.Authors[i].Binding, FirstSeq: fence.Fence.LastSeq + 1})
		if err := errors.Join(item.owner.Close(), item.db.Close()); err != nil {
			t.Fatal(err)
		}
	}
	if donor.frozen.Origin.LastSeq != 1 || donor.frozen.Original == ([32]byte{}) ||
		donor.frozen.Receipt.Count != 1+receiverOldCount || receiver.frozen.Receipt.Count != receiverOldCount ||
		receiver.frozen.Origin.LastSeq != receiverOldCount {
		t.Fatalf("fixture did not freeze the expected Receipt Originals: donor=%+v receiver=%+v", donor.frozen, receiver.frozen)
	}
	refused("missing journal", restore(finalPoint, finalDigest, ""), nil)
	refused("older valid point with the same Origin", restore(olderPoint, olderDigest, donor.journal), authorcustody.ErrConflict)
	if err := restore(finalPoint, finalDigest, donor.journal); err != nil {
		t.Fatalf("restore the exact frozen Receipt point: %v", err)
	}
	// The restored image is the sole donor for the signed successor artifact.
	// It reopens frozen and cannot regain ordinary write authority by restore.
	donor.path = restored
	openStopped(donor)
	state, err := donor.owner.State()
	if err != nil || state.Phase != authorcustody.Frozen || state.Acknowledged != donor.frozen {
		t.Fatalf("physical Receipt restore changed the frozen custody checkpoint: %+v, %v", state, err)
	}
	restoredCut, err := dataruntime.VerifyStoppedAuthorCut(ctx, donor.db, keyspace.Version, donor.coverage, &policy, true)
	if err != nil || restoredCut != donor.frozen {
		t.Fatalf("physical Receipt restore lost the exact Graph, signed Relay, or Receipt cut: %+v, %v", restoredCut, err)
	}
	if err := donor.owner.CheckActive(state.Epoch, restoredCut); !errors.Is(err, authorcustody.ErrFrozen) {
		t.Fatalf("restored frozen Receipt point obtained ordinary write authority: %v", err)
	}
	limits := dataruntime.AuthorSnapshotArtifactLimits{MaxFrameBytes: 1 << 20, MaxBytes: 2 << 20, MaxFrames: 128}
	var artifact bytes.Buffer
	var predecessorReceipt *mutationreceipt.Config
	var writtenWitness historycoverage.ReceiptHandoffWitness
	if rotating {
		predecessorReceipt = &policy
		successor.Cut, writtenWitness, err = dataruntime.WriteReceiptHandoffSnapshotArtifact(ctx, donor.db, donor.owner,
			keyspace.Version, policy, nextPolicy, successorAt, successorAt.UnixMilli(), limits, &artifact)
		successor.ReceiptCandidate = writtenWitness.Candidate
	} else {
		successor.Cut, err = dataruntime.WriteAuthorSnapshotArtifact(ctx, donor.db, donor.owner, keyspace.Version, &policy, successorAt, limits, &artifact)
	}
	if err != nil || successor.Cut.Format != pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT ||
		successor.Cut.LocalSeq != 1+receiverOldCount || successor.Cut.OriginCount != 1+receiverOldCount {
		t.Fatalf("frozen Receipt artifact cut = %+v, %v", successor.Cut, err)
	}
	trust := historycoverage.Trust{Domain: domain, OperatorKey: operatorPublic, Prior: receiver.coverage.Anchor(), PredecessorRoster: roster, ActiveRoster: roster}
	var portable []byte
	if rotating {
		proofReader, err := dataruntime.NewAuthorSnapshotArtifactReader(ctx, bytes.NewReader(artifact.Bytes()), limits)
		if err != nil {
			t.Fatal(err)
		}
		if err := proofReader.TrackOrigins([]hlc.NodeID{donor.identity.Origin, receiver.identity.Origin}); err != nil {
			t.Fatal(err)
		}
		for proofReader.Receive() {
		}
		cut, err := proofReader.Cut()
		if err != nil || cut != successor.Cut {
			t.Fatalf("operator observed a different stopped donor cut: %+v, %v", cut, err)
		}
		observedWitness, err := proofReader.ReceiptHandoffWitness()
		if err != nil || observedWitness != writtenWitness || observedWitness.Policy != nextProfile {
			t.Fatalf("operator observed a different Receipt handoff witness: %+v, %v", observedWitness, err)
		}
		proposal, err := signDonor(successor).MarshalBinary()
		if err != nil {
			t.Fatal(err)
		}
		portable, err = historycoverage.SignReceiptHandoffProposal(proposal, successor, trust, cut, observedWitness,
			proofReader.OriginPoint, operator, func() error { return nil })
		if err != nil {
			t.Fatal(err)
		}
	} else {
		portable = sign(successor)
	}
	verified, err := historycoverage.Verify(portable, trust, successorAt, successorAt)
	if err != nil {
		t.Fatal(err)
	}
	stream, err := dataruntime.NewAuthorSnapshotArtifactReader(ctx, bytes.NewReader(artifact.Bytes()), limits)
	if err != nil {
		t.Fatal(err)
	}
	openStopped(receiver)
	installConfig := config(receiver, successorAt, nextPolicy)
	spool, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const graphFrames = 32
	interrupted := errors.New("interrupted after preparing the Receipt selector")
	currentPath := filepath.Join(receiver.path, "CURRENT")
	var predecessorCurrent []byte
	var releasePressure func()
	defer func() {
		if releasePressure != nil {
			releasePressure()
		}
	}()
	observe := func(context.Context, authorcustody.Identity, authorcustody.Epoch) (time.Time, time.Time, error) {
		return successorAt, successorAt, nil
	}
	err = dataruntime.InstallStoppedAuthorSuccessor(ctx, receiver.db, newGraph(), keyspace.Version, &installConfig, false,
		dataruntime.AuthorSuccessorSnapshot{Owner: receiver.owner, Prior: receiver.coverage, Successor: verified,
			Roster: roster, Stream: stream, PredecessorReceipt: predecessorReceipt, Observe: func() (time.Time, time.Time, error) {
				state, err := receiver.owner.State()
				if err != nil {
					return time.Time{}, time.Time{}, err
				}
				if state.Phase == authorcustody.Selecting {
					if pressure == nil {
						return time.Time{}, time.Time{}, interrupted
					}
					if releasePressure == nil {
						predecessorCurrent, err = os.ReadFile(currentPath)
						if err != nil {
							return time.Time{}, time.Time{}, err
						}
						releasePressure = pressure.exhaust()
					}
				}
				return successorAt, successorAt, nil
			}},
		func(rt *dataruntime.ServingRuntime) (replication.SnapshotInstaller, error) {
			collector, err := backup.NewReceiptSnapshotCollector(backup.ReceiptSnapshotCollectorConfig{TempDir: spool,
				ExpectedNamespaceFormat: keyspace.Version, ExpectedPolicy: nextPolicy, DefaultTTL: time.Hour, ConfigureGraph: configure,
				ExpectedRetiredConfig: mutationreceipt.RetiredCatalogConfig{ActiveEpoch: nextPolicy.Epoch, MaxEntries: nextPolicy.MaxEntries, MaxBytes: nextPolicy.MaxBytes},
				Limits: backup.ReceiptSnapshotCollectorLimits{MaxFrameBytes: 1 << 20, MaxTransportBytes: 2 << 20, MaxCanonicalSpoolBytes: 2 << 20,
					MaxActiveReceipts: 32, MaxRetiredEpochs: 32, MaxRetiredReceipts: 32, MaxOrigins: 16, MaxGraphFrames: graphFrames,
					MaxFrames: 2 + 32 + 32 + graphFrames}, VerifyRelationshipKeys: rt.GraphStore().VerifyOrderedScratchKeys,
			})
			if err != nil {
				return nil, err
			}
			return backup.NewReceiptSnapshotInstaller(collector, rt.Executor(), nil)
		})
	var selectorFailure *tarp.OpError
	if pressure != nil {
		if releasePressure == nil || !errors.Is(err, syscall.ENOSPC) || !errors.As(err, &selectorFailure) ||
			selectorFailure.Operation != "apply" || selectorFailure.Outcome != tarp.NotApplied ||
			(selectorFailure.Phase != "data.write" && selectorFailure.Phase != "current.write") {
			t.Fatalf("prepared rotating Receipt selector did not reach a definite native ENOSPC refusal: %v", err)
		}
		t.Logf("kernel ENOSPC prevented Receipt successor selection at %s (%s)", selectorFailure.Phase, selectorFailure.Outcome)
		current, err := os.ReadFile(currentPath)
		if err != nil || !bytes.Equal(current, predecessorCurrent) {
			t.Fatalf("native selector refusal changed the predecessor's CURRENT: %v", err)
		}
		releasePressure()
		releasePressure = nil
	} else if !errors.Is(err, interrupted) {
		t.Fatalf("Receipt selector did not stop after preparation: %v", err)
	}
	if err := receiver.owner.Close(); err != nil {
		t.Fatalf("close the independent prepared custody: %v", err)
	}
	if err := receiver.db.Close(); err != nil {
		// Tarp Close may report the terminal storage cause without the Apply
		// operation wrapper. Require the exact syscall failure this selector hit.
		var selectedPath, retainedPath *os.PathError
		if selectorFailure == nil || !errors.As(selectorFailure, &selectedPath) || !errors.As(err, &retainedPath) ||
			selectedPath.Op != retainedPath.Op || selectedPath.Path != retainedPath.Path || !errors.Is(retainedPath, syscall.ENOSPC) {
			t.Fatalf("close the stopped GraphStore after selection refusal: %v", err)
		}
	}
	openStopped(receiver)
	verify := func(selected dataruntime.AuthorCoverageSelection, _ authorcustody.Identity, epoch authorcustody.Epoch) (*historycoverage.Verified, error) {
		return historycoverage.RestoreSelected(selected.Certificate, domain, operatorPublic, selected.Roster,
			historycoverage.Selection{Epoch: epoch.Number, Certificate: epoch.Certificate, ActiveRoster: epoch.Roster})
	}
	wrongEpoch, wrongFingerprint := nextPolicy, nextPolicy
	wrongEpoch.Epoch[0]++
	wrongFingerprint.MaxEntries++
	type incorrectProfile struct {
		name   string
		policy *mutationreceipt.Config
	}
	mismatches := []incorrectProfile{{"profile", nil}, {"epoch", &wrongEpoch}, {"policy fingerprint", &wrongFingerprint}}
	if rotating {
		mismatches = append(mismatches, incorrectProfile{"predecessor configuration", &policy})
	}
	for _, mismatch := range mismatches {
		if err := dataruntime.SelectStoppedAuthorPrepared(ctx, receiver.db, receiver.owner, keyspace.Version, mismatch.policy, verify, observe); !errors.Is(err, authorcustody.ErrConflict) {
			t.Fatalf("prepared Receipt selection accepted an incorrect %s: %v", mismatch.name, err)
		}
		cut, err := dataruntime.VerifyStoppedAuthorCut(ctx, receiver.db, keyspace.Version, receiver.coverage, &policy, false)
		if err != nil || cut != receiver.frozen {
			t.Fatalf("incorrect %s changed the frozen predecessor: %+v, %v", mismatch.name, cut, err)
		}
	}
	if err := dataruntime.SelectStoppedAuthorPrepared(ctx, receiver.db, receiver.owner, keyspace.Version, &nextPolicy, verify, observe); err != nil {
		t.Fatal(err)
	}
	resolve := func(ctx context.Context, id authorcustody.Identity, epoch authorcustody.Epoch) (*historycoverage.Verified, error) {
		selected, err := dataruntime.ReadAuthorCoverageSelection(ctx, receiver.db)
		if err != nil {
			return nil, err
		}
		return verify(selected, id, epoch)
	}
	if rotating {
		if err := errors.Join(receiver.owner.Close(), receiver.db.Close()); err != nil {
			t.Fatal(err)
		}
		openStopped(receiver)
		if _, err := dataruntime.ReconcileAuthorSuccessor(ctx, receiver.db, receiver.owner, keyspace.Version, &policy, resolve, observe); err == nil {
			t.Fatal("stale Receipt configuration settled the already selected successor")
		}
		state, err := receiver.owner.State()
		if err != nil || state.Phase != authorcustody.Selecting || state.Selection == nil {
			t.Fatalf("stale configuration released independent custody: %+v, %v", state, err)
		}
	}
	if _, err := dataruntime.ReconcileAuthorSuccessor(ctx, receiver.db, receiver.owner, keyspace.Version, &nextPolicy, resolve, observe); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(receiver.owner.Close(), receiver.db.Close()); err != nil {
		t.Fatal(err)
	}
	openStopped(receiver)
	state, err = receiver.owner.State()
	wantActive, wantRetired := uint64(1), uint64(0)
	if rotating {
		wantActive, wantRetired = 0, 2+receiverOldCount // The retired Originals and one shared policy row.
	}
	if err != nil || state.Phase != authorcustody.Active || state.Epoch.Number != 2 || state.Pending != nil ||
		state.Acknowledged.Generation <= receiver.frozen.Generation || state.Acknowledged.Origin != receiver.frozen.Origin ||
		state.Acknowledged.Original != receiver.frozen.Original ||
		state.Acknowledged.Receipt.Profile() != nextProfile || state.Acknowledged.Receipt.Count != wantActive ||
		state.Acknowledged.Receipt.RetiredCount != wantRetired {
		t.Fatalf("cold Receipt selection differs from its independent witness: %+v, %v", state, err)
	}
	selected, err := dataruntime.ReadAuthorCoverageSelection(ctx, receiver.db)
	if err != nil || !bytes.Equal(selected.Certificate, portable) || !bytes.Equal(selected.Roster, roster) {
		t.Fatalf("cold Receipt cut lost its selected authority: %v", err)
	}
	cold, err := historycoverage.RestoreSelected(selected.Certificate, domain, operatorPublic, selected.Roster,
		historycoverage.Selection{Epoch: state.Epoch.Number, Certificate: state.Epoch.Certificate, ActiveRoster: state.Epoch.Roster})
	if err != nil {
		t.Fatal(err)
	}
	if cut, err := dataruntime.VerifyStoppedAuthorCut(ctx, receiver.db, keyspace.Version, cold, &nextPolicy, false); err != nil || cut != state.Acknowledged {
		t.Fatalf("cold native Receipt state differs from exact selector witness: %+v, %v", cut, err)
	}
	start(receiver, cold, successorAt, nextPolicy)
	executor := receiver.runtime.Executor()
	if seq, err := executor.CommittedOriginSequence(ctx, donor.identity.Origin); err != nil || seq != donor.frozen.Origin.LastSeq {
		t.Fatalf("cold Receipt cut lost the donor's frozen Original position: %d, %v", seq, err)
	}
	got, err := executor.Public().GetVertex(ctx, &pb.GetVertexRequest{Key: key})
	if err != nil || got.GetVertex().GetString_() != value {
		t.Fatalf("cold Receipt cut lost the accepted Vertex: %v, %v", got, err)
	}
	status, err = executor.Public().GetReceiptStatus(ctx, request)
	if err != nil || status.GetStatus().GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED ||
		!proto.Equal(status.GetStatus().GetReceipt(), accepted) {
		t.Fatalf("cold Receipt cut changed the original accepted outcome: %v, %v", status, err)
	}
	if !rotating {
		return
	}
	public = executor.Public()
	if overlap {
		retired, err := public.GetReceiptStatus(ctx, receiverRequest)
		if err != nil || retired.GetStatus().GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED ||
			!proto.Equal(retired.GetStatus().GetReceipt(), receiverAccepted) {
			t.Fatalf("retiring the overlapping histories changed the receiver's signed no-op: %v, %v", retired, err)
		}
	}
	nextCapability, err := public.GetReceiptCapability(ctx, &pb.GetReceiptCapabilityRequest{})
	if err != nil || !nextCapability.GetEnabled() ||
		!bytes.Equal(nextCapability.GetPolicy().GetDeploymentEpoch(), nextProfile.Epoch[:]) ||
		!bytes.Equal(nextCapability.GetPolicy().GetFingerprint(), nextProfile.Fingerprint[:]) ||
		!bytes.Equal(nextCapability.GetEndpoint().GetNodeId(), receiver.identity.Origin[:]) ||
		bytes.Equal(nextCapability.GetEndpoint().GetGeneration(), receiverCapability.GetEndpoint().GetGeneration()) {
		t.Fatalf("reopened Receipt capability did not select a fresh endpoint and successor policy: %v, %v", nextCapability, err)
	}
	unknownOld, err := mutationreceipt.NewID(policy.Epoch, successorAt, [24]byte{72})
	if err != nil {
		t.Fatal(err)
	}
	const nextKey = "receipt-successor-new-vertex"
	nextGroup := [16]byte{73}
	requestFor := func(id mutationreceipt.ID, endpoint *pb.ReceiptEndpoint) *pb.PutVerticesRequest {
		return &pb.PutVerticesRequest{
			Vertices:       []*pb.Vertex{{Key: nextKey, Value: &pb.Vertex_String_{String_: value}}},
			ReceiptContext: &pb.MutationReceiptContext{OperationIds: [][]byte{id.Bytes()}, LogicalCallId: nextGroup[:], Endpoint: endpoint},
		}
	}
	for _, old := range []mutationreceipt.ID{operation, unknownOld} {
		if _, err := public.PutVertices(ctx, requestFor(old, nextCapability.GetEndpoint())); connect.CodeOf(err) != connect.CodeFailedPrecondition {
			t.Fatalf("old Receipt ID obtained mutation admission on the exact new endpoint: %v", err)
		}
	}
	unknownStatus, err := public.GetReceiptStatus(ctx, &pb.GetReceiptStatusRequest{OperationId: unknownOld.Bytes()})
	if err != nil || unknownStatus.GetStatus().GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_NO_LONGER_PROVABLE {
		t.Fatalf("unknown predecessor ID gained an Original: %v, %v", unknownStatus, err)
	}
	if _, err := public.GetVertex(ctx, &pb.GetVertexRequest{Key: nextKey}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("attempted old Receipts changed the Graph: %v", err)
	}
	nextID, err := mutationreceipt.NewID(nextPolicy.Epoch, time.UnixMilli(int64(nextCapability.GetServerNowUnixMs())), [24]byte{74})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := public.PutVertices(ctx, requestFor(nextID, receiverCapability.GetEndpoint())); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("retired endpoint generation obtained successor mutation admission: %v", err)
	}
	result, err := public.PutVertices(ctx, requestFor(nextID, nextCapability.GetEndpoint()))
	if err != nil || len(result.GetOutcomes()) != 1 || result.GetOutcomes()[0] != pb.PutOutcome_PUT_OUTCOME_APPLIED_AND_LIVE {
		t.Fatalf("successor Receipt did not execute on the reopened endpoint: %v, %v", result, err)
	}
	nextStatus, err := public.GetReceiptStatus(ctx, &pb.GetReceiptStatusRequest{OperationId: nextID.Bytes()})
	if err != nil || nextStatus.GetStatus().GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED ||
		nextStatus.GetStatus().GetReceipt().GetOriginalResult() == nil {
		t.Fatalf("successor Receipt did not retain its result: %v, %v", nextStatus, err)
	}
}

func newReceiptSuccessorWorkloadCA(t *testing.T, now time.Time) (*x509.Certificate, ed25519.PrivateKey) {
	t.Helper()
	public, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: now.Add(-time.Minute), NotAfter: now.Add(5 * time.Minute),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	raw, err := x509.CreateCertificate(rand.Reader, template, template, public, key)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := x509.ParseCertificate(raw)
	if err != nil {
		t.Fatal(err)
	}
	return ca, key
}

func replicateReceiptSuccessorNoop(t *testing.T, peers [2]enrolledGraphPeer, ca *x509.Certificate,
	root string, domain peerauth.Domain, operator ed25519.PublicKey, roster []byte, epoch mutationreceipt.Epoch,
	endpoint *pb.ReceiptEndpoint, now time.Time,
) (*pb.GetReceiptStatusRequest, *pb.MutationReceipt) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	for i := range peers {
		peer := &peers[i]
		store, err := peerauth.CreateStore(peerauth.StoreOptions{Path: filepath.Join(root, fmt.Sprintf("lease-%d", i)),
			Key: operator, Domain: domain, Self: peer.member, Now: time.Now,
			SelfCertificates: []peerauth.CertificateWindow{{Start: ca.NotBefore, End: ca.NotAfter}},
		}, roster)
		if err != nil {
			t.Fatal(err)
		}
		peer.store = store
		t.Cleanup(func() { _ = store.Close() })
	}
	donor, receiver := &peers[0], &peers[1]
	mux := http.NewServeMux()
	mux.Handle(graphv1connect.NewLanternReplicationServiceHandler(service.NewLanternReplicationServiceConnectHandler(receiver.runtime.Replication())))
	receiver.listener.Config.Handler = receiver.store.ProtectHandler(mux)
	receiver.listener.TLS = &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{receiver.workload},
		ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: roots, SessionTicketsDisabled: true}
	receiver.listener.EnableHTTP2 = true
	receiver.listener.StartTLS()
	donor.client = peerauth.NewHTTPClient(donor.store, donor.workload, roots)

	applied := make(chan error, 1)
	executor := donor.runtime.Executor()
	applier := &enrolledGraphApply{Executor: executor, apply: func(ctx context.Context, mutation *pb.Mutation) error {
		err := executor.ApplyMutation(ctx, mutation)
		select {
		case applied <- err:
		default:
		}
		return err
	}}
	stop := startEnrolledGraphPump(t, ctx, receiver, donor, applier, pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT)
	defer stop()
	operation, err := mutationreceipt.NewID(epoch, now, [24]byte{75})
	if err != nil {
		t.Fatal(err)
	}
	group := [16]byte{76}
	deleted, err := receiver.runtime.Executor().Public().DeleteVertices(ctx, &pb.DeleteVerticesRequest{
		Keys:           []string{"receipt-successor-never-existing"},
		ReceiptContext: &pb.MutationReceiptContext{OperationIds: [][]byte{operation.Bytes()}, LogicalCallId: group[:], Endpoint: endpoint},
	})
	if err != nil || deleted.GetDeleted() != 0 || len(deleted.GetExisted()) != 1 || deleted.GetExisted()[0] {
		t.Fatalf("receiver did not commit the exact missing-Vertex Delete outcome: %v, %v", deleted, err)
	}
	select {
	case err := <-applied:
		if err != nil {
			t.Fatalf("donor refused the receiver's signed predecessor Original: %v", err)
		}
	case <-ctx.Done():
		t.Fatalf("donor did not apply the receiver's signed predecessor Original: %v", ctx.Err())
	}
	request := &pb.GetReceiptStatusRequest{OperationId: operation.Bytes()}
	status, err := receiver.runtime.Executor().Public().GetReceiptStatus(ctx, request)
	if err != nil || status.GetStatus().GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED {
		t.Fatalf("receiver did not retain its signed Outcome: %v, %v", status, err)
	}
	accepted := status.GetStatus().GetReceipt()
	replicated, err := donor.runtime.Executor().Public().GetReceiptStatus(ctx, request)
	if err != nil || replicated.GetStatus().GetState() != pb.MutationReceiptState_MUTATION_RECEIPT_STATE_CONFIRMED ||
		!proto.Equal(replicated.GetStatus().GetReceipt(), accepted) {
		t.Fatalf("donor did not carry the exact receiver Receipt: %v, %v", replicated, err)
	}
	return request, proto.CloneOf(accepted)
}
