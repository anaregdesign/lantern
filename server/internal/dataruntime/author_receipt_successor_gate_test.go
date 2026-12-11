package dataruntime_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	"github.com/anaregdesign/lantern/core/storage/tarp"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/backup"
	"github.com/anaregdesign/lantern/server/internal/authorcustody"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/internal/historycoverage"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/peerauth"
	"github.com/anaregdesign/lantern/server/provider"
	"github.com/anaregdesign/lantern/server/replication"
	"google.golang.org/protobuf/proto"
)

func TestNativeReceiptAuthorSuccessorRetainsOriginalOutcomeOnColdReopen(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC()
	successorAt := now.Add(20 * time.Second)
	policy := mutationreceipt.Config{Epoch: mutationreceipt.Epoch{9}, Retention: time.Hour, MaxEntries: 32, MaxBytes: 1 << 20}
	ledger, err := mutationreceipt.New(policy)
	if err != nil {
		t.Fatal(err)
	}
	operator := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{61}, ed25519.SeedSize))
	operatorPublic := operator.Public().(ed25519.PublicKey)
	domain := peerauth.Domain{Deployment: [16]byte{62}, NamespaceFormat: keyspace.Version, AuthMode: "off", TrustDigest: [32]byte{63}}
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
		item.key = ed25519.NewKeyFromSeed(bytes.Repeat([]byte{byte(64 + i)}, ed25519.SeedSize))
		public := item.key.Public().(ed25519.PublicKey)
		spki, err := x509.MarshalPKIXPublicKey(public)
		if err != nil {
			t.Fatal(err)
		}
		member := peerauth.Member{ID: [16]byte{byte(i + 1)}, Identity: fmt.Sprintf("spiffe://receipt-successor.test/node-%d", i),
			Origin: fmt.Sprintf("https://127.0.0.1:%d", 17910+i), SPKI: sha256.Sum256(spki)}
		manifest.Members = append(manifest.Members, member)
		item.identity = authorcustody.Identity{Domain: domain.Digest(), Member: member.ID, Origin: hlc.NodeID{byte(i + 1)}, Key: [32]byte(public)}
		item.path, item.journal = filepath.Join(root, fmt.Sprintf("node-%d", i)), filepath.Join(root, fmt.Sprintf("custody-%d", i))
	}
	donor, receiver := &peers[0], &peers[1]
	backupConfig := backup.Config{Dir: filepath.Join(root, "points"), InstanceID: "receipt-donor", NamespaceFormat: keyspace.Version, Interval: time.Hour}
	roster, err := peerauth.SignManifest(manifest, operator)
	if err != nil {
		t.Fatal(err)
	}
	genesisCut, err := historycoverage.EmptyGenesisCut(pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT, donor.identity.Origin, ledger.PolicyFingerprint())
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
	sign := func(cert historycoverage.Certificate) []byte {
		t.Helper()
		donorMessage, err := cert.DonorSigningMessage()
		if err != nil {
			t.Fatal(err)
		}
		copy(cert.DonorSignature[:], ed25519.Sign(donor.key, donorMessage))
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
	config := func(item *node, at time.Time) dataruntime.ReceiptDatabaseConfig {
		return dataruntime.ReceiptDatabaseConfig{NamespaceFormat: keyspace.Version, Receipt: policy, Log: mutationlog.Options{Capacity: 8},
			DefaultTTL: time.Hour, ConfigureGraph: configure, NodeID: item.identity.Origin, Now: at, BaselineCodec: backup.ReceiptBaselineCodec{}}
	}
	start := func(item *node, selected *historycoverage.Verified, at time.Time) {
		t.Helper()
		graph := newGraph()
		stage, err := dataruntime.RestoreNamespacedReceiptStorage(ctx, graph, item.db)
		if err != nil {
			t.Fatal(err)
		}
		cfg := config(item, at)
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
		start(item, item.coverage, now)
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
	if donor.frozen.Origin.LastSeq != 1 || donor.frozen.Original == ([32]byte{}) || donor.frozen.Receipt.Count != 1 || receiver.frozen.Receipt.Count != 0 {
		t.Fatal("fixture did not freeze a signed Receipt Original and an empty receiver")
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
	successor.Cut, err = dataruntime.WriteAuthorSnapshotArtifact(ctx, donor.db, donor.owner, keyspace.Version, &policy, successorAt, limits, &artifact)
	if err != nil || successor.Cut.Format != pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT || successor.Cut.LocalSeq != 1 || successor.Cut.OriginCount != 1 {
		t.Fatalf("frozen Receipt artifact cut = %+v, %v", successor.Cut, err)
	}
	trust := historycoverage.Trust{Domain: domain, OperatorKey: operatorPublic, Prior: receiver.coverage.Anchor(), PredecessorRoster: roster, ActiveRoster: roster}
	portable := sign(successor)
	verified, err := historycoverage.Verify(portable, trust, successorAt, successorAt)
	if err != nil {
		t.Fatal(err)
	}
	stream, err := dataruntime.NewAuthorSnapshotArtifactReader(ctx, bytes.NewReader(artifact.Bytes()), limits)
	if err != nil {
		t.Fatal(err)
	}
	openStopped(receiver)
	installConfig := config(receiver, successorAt)
	spool, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const graphFrames = 32
	interrupted := errors.New("interrupted after preparing the Receipt selector")
	observe := func(context.Context, authorcustody.Identity, authorcustody.Epoch) (time.Time, time.Time, error) {
		return successorAt, successorAt, nil
	}
	err = dataruntime.InstallStoppedAuthorSuccessor(ctx, receiver.db, newGraph(), keyspace.Version, &installConfig, false,
		dataruntime.AuthorSuccessorSnapshot{Owner: receiver.owner, Prior: receiver.coverage, Successor: verified,
			Roster: roster, Stream: stream, Observe: func() (time.Time, time.Time, error) {
				state, err := receiver.owner.State()
				if err != nil {
					return time.Time{}, time.Time{}, err
				}
				if state.Phase == authorcustody.Selecting {
					return time.Time{}, time.Time{}, interrupted
				}
				return successorAt, successorAt, nil
			}},
		func(rt *dataruntime.ServingRuntime) (replication.SnapshotInstaller, error) {
			collector, err := backup.NewReceiptSnapshotCollector(backup.ReceiptSnapshotCollectorConfig{TempDir: spool,
				ExpectedNamespaceFormat: keyspace.Version, ExpectedPolicy: policy, DefaultTTL: time.Hour, ConfigureGraph: configure,
				ExpectedRetiredConfig: mutationreceipt.RetiredCatalogConfig{ActiveEpoch: policy.Epoch, MaxEntries: policy.MaxEntries, MaxBytes: uint64(policy.MaxBytes)},
				Limits: backup.ReceiptSnapshotCollectorLimits{MaxFrameBytes: 1 << 20, MaxTransportBytes: 2 << 20, MaxCanonicalSpoolBytes: 2 << 20,
					MaxActiveReceipts: 32, MaxRetiredEpochs: 32, MaxRetiredReceipts: 32, MaxOrigins: 16, MaxGraphFrames: graphFrames,
					MaxFrames: 2 + 32 + 32 + graphFrames}, VerifyRelationshipKeys: rt.GraphStore().VerifyOrderedScratchKeys,
			})
			if err != nil {
				return nil, err
			}
			return backup.NewReceiptSnapshotInstaller(collector, rt.Executor(), nil)
		})
	if !errors.Is(err, interrupted) {
		t.Fatalf("Receipt selector did not stop after preparation: %v", err)
	}
	if err := errors.Join(receiver.owner.Close(), receiver.db.Close()); err != nil {
		t.Fatal(err)
	}
	openStopped(receiver)
	verify := func(selected dataruntime.AuthorCoverageSelection, _ authorcustody.Identity, epoch authorcustody.Epoch) (*historycoverage.Verified, error) {
		return historycoverage.RestoreSelected(selected.Certificate, domain, operatorPublic, selected.Roster,
			historycoverage.Selection{Epoch: epoch.Number, Certificate: epoch.Certificate, ActiveRoster: epoch.Roster})
	}
	wrongEpoch, wrongFingerprint := policy, policy
	wrongEpoch.Epoch[0]++
	wrongFingerprint.MaxEntries++
	for _, mismatch := range []struct {
		name   string
		policy *mutationreceipt.Config
	}{{"profile", nil}, {"epoch", &wrongEpoch}, {"policy fingerprint", &wrongFingerprint}} {
		if err := dataruntime.SelectStoppedAuthorPrepared(ctx, receiver.db, receiver.owner, keyspace.Version, mismatch.policy, verify, observe); !errors.Is(err, authorcustody.ErrConflict) {
			t.Fatalf("prepared Receipt selection accepted an incorrect %s: %v", mismatch.name, err)
		}
		cut, err := dataruntime.VerifyStoppedAuthorCut(ctx, receiver.db, keyspace.Version, receiver.coverage, &policy, false)
		if err != nil || cut != receiver.frozen {
			t.Fatalf("incorrect %s changed the frozen predecessor: %+v, %v", mismatch.name, cut, err)
		}
	}
	if err := dataruntime.SelectStoppedAuthorPrepared(ctx, receiver.db, receiver.owner, keyspace.Version, &policy, verify, observe); err != nil {
		t.Fatal(err)
	}
	if _, err := dataruntime.ReconcileAuthorSuccessor(ctx, receiver.db, receiver.owner, keyspace.Version, &policy,
		func(ctx context.Context, id authorcustody.Identity, epoch authorcustody.Epoch) (*historycoverage.Verified, error) {
			selected, err := dataruntime.ReadAuthorCoverageSelection(ctx, receiver.db)
			if err != nil {
				return nil, err
			}
			return verify(selected, id, epoch)
		}, observe); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(receiver.owner.Close(), receiver.db.Close()); err != nil {
		t.Fatal(err)
	}
	openStopped(receiver)
	state, err = receiver.owner.State()
	if err != nil || state.Phase != authorcustody.Active || state.Epoch.Number != 2 || state.Pending != nil ||
		state.Acknowledged.Generation <= receiver.frozen.Generation || state.Acknowledged.Origin != receiver.frozen.Origin ||
		state.Acknowledged.Receipt.Count != 1 {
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
	if cut, err := dataruntime.VerifyStoppedAuthorCut(ctx, receiver.db, keyspace.Version, cold, &policy, false); err != nil || cut != state.Acknowledged {
		t.Fatalf("cold native Receipt state differs from exact selector witness: %+v, %v", cut, err)
	}
	start(receiver, cold, successorAt)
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
}
