package provider

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/mutationlog"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	"github.com/anaregdesign/lantern/core/storage/scratch"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/backup"
	"github.com/anaregdesign/lantern/server/internal/authorcustody"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/internal/historycoverage"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/peerauth"
)

func TestDetachedDataAuthorSuccessorBindsFrozenDonorAndReviewedAnchor(t *testing.T) {
	t.Run("GraphOnly", func(t *testing.T) { testDetachedDataAuthorSuccessor(t, false) })
	t.Run("ReceiptRotation", func(t *testing.T) { testDetachedDataAuthorSuccessor(t, true) })
}

func testDetachedDataAuthorSuccessor(t *testing.T, rotating bool) {
	t.Helper()
	ctx := t.Context()
	cfg, roster, operator := generatedPeerIdentityFixtureAt(t, 1, time.Now().UTC().Truncate(time.Second))
	peer := PeerPlaneConfig{ListenAddress: "127.0.0.1:0", Identity: cfg}
	key, err := ReadDataAuthorSigningKey(cfg.KeyFile)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(key)
	root, now := t.TempDir(), cfg.Now()
	write := func(name string, raw []byte) string {
		t.Helper()
		path := filepath.Join(root, name)
		if err := os.WriteFile(path, raw, 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	writePlan := func(name string, plan any) string {
		t.Helper()
		raw, err := json.Marshal(plan)
		if err != nil {
			t.Fatal(err)
		}
		return write(name, raw)
	}
	encodedKey, err := x509.MarshalPKCS8PrivateKey(operator)
	if err != nil {
		t.Fatal(err)
	}
	operatorPath := write("offline-operator.pem", pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: encodedKey}))
	clear(encodedKey)
	graphPath, journal := filepath.Join(root, "graph"), filepath.Join(root, "custody")
	format, issuance := "graph-only", ""
	var receipt *mutationreceipt.Config
	var previous, next *DataAuthorReceiptPlan
	if rotating {
		format, issuance = "receipt", filepath.Join(root, "receipt-issuance")
		if err := os.Mkdir(issuance, 0700); err != nil {
			t.Fatal(err)
		}
		previous = &DataAuthorReceiptPlan{Epoch: fmt.Sprintf("%x", [16]byte{9}), Retention: "1h", MaxEntries: 16, MaxBytes: 1 << 20}
		next = &DataAuthorReceiptPlan{Epoch: fmt.Sprintf("%x", [16]byte{10}), Retention: "2h", MaxEntries: 32, MaxBytes: 2 << 20}
		receipt, err = previous.config()
		if err != nil {
			t.Fatal(err)
		}
		receipt.ClockHighWater = now
	}
	identity := authorcustody.Identity{Domain: roster.Domain.Digest(), Member: roster.Members[0].ID, Key: [32]byte(key.Public().(ed25519.PublicKey))}
	identity.Origin, err = backup.InitializeAuthorGraphStore(ctx, graphPath, tarpstorage.Budgets{}, journal, identity, receipt)
	if err != nil {
		t.Fatal(err)
	}
	db, err := graphstore.OpenExisting(ctx, graphPath, identity.Origin)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	owner, err := authorcustody.Open(journal, identity)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	base := genesisPlan{Domain: fmt.Sprintf("%x", identity.Domain), Donor: fmt.Sprintf("%x", identity.Member), Format: format, Receipt: previous,
		Starts: now, Ends: now.Add(time.Minute), Authors: []genesisAuthorPlan{{Member: fmt.Sprintf("%x", identity.Member),
			Origin: fmt.Sprintf("%x", identity.Origin), Key: fmt.Sprintf("%x", identity.Key)}}}
	genesisPath := writePlan("genesis.json", base)
	genesis, err := ProposeDataAuthorGenesis(ctx, db, owner, peer, genesisPath, cfg.ManifestFile)
	if err != nil {
		t.Fatal(err)
	}
	priorRaw, err := SignDataAuthorGenesis(genesisPath, cfg.ManifestFile, write("genesis.proposal", genesis), operatorPath, issuance)
	if err != nil {
		t.Fatal(err)
	}
	priorPath := write("previous.certificate", priorRaw)
	rosterRaw, err := os.ReadFile(cfg.ManifestFile)
	if err != nil {
		t.Fatal(err)
	}
	prior, err := dataruntime.SelectAuthorGenesis(ctx, db, owner, keyspace.Version,
		dataruntime.AuthorCoverageSelection{Certificate: priorRaw, Roster: rosterRaw},
		roster.Domain, operator.Public().(ed25519.PublicKey), func() (time.Time, time.Time, error) { return now, now, nil })
	if err != nil {
		t.Fatal(err)
	}
	graph := graphcache.NewGraphCacheWithStaging[string, *pb.Vertex](0)
	graph.RetainDanglingEdgeHistory()
	author := &dataruntime.AuthorCustodyRuntime{Owner: owner, Coverage: prior, Authorize: func(context.Context, authorcustody.Epoch) error { return nil },
		SignOriginal: func(_ context.Context, epoch authorcustody.Epoch, original historycoverage.Original) ([]byte, error) {
			return prior.SignOriginal(key, original, epoch.Cohort, now, now)
		}}
	log := mutationlog.Options{Capacity: 8}
	var runtime *dataruntime.ServingRuntime
	if rotating {
		stage, err := dataruntime.RestoreNamespacedReceiptStorage(ctx, graph, db)
		if err != nil {
			t.Fatal(err)
		}
		runtime, err = dataruntime.NewTarpReceiptServingRuntime(ctx, graph, db, stage,
			dataruntime.ReceiptDatabaseConfig{NamespaceFormat: keyspace.Version, Receipt: *receipt, Log: log,
				DefaultTTL: time.Hour, NodeID: identity.Origin, Now: now, BaselineCodec: backup.ReceiptBaselineCodec{}, AuthorCustody: author,
				ConfigureGraph: func(graph *graphcache.GraphCache[string, *pb.Vertex]) error {
					graph.RetainDanglingEdgeHistory()
					return nil
				}}, false)
		if err != nil {
			t.Fatal(err)
		}
	} else {
		stage, err := dataruntime.RestoreNamespacedGraphOnlyStorage(ctx, graph, db)
		if err != nil {
			t.Fatal(err)
		}
		runtime, err = dataruntime.NewTarpGraphServingRuntimeWithAuthor(ctx, graph, db, log, stage, keyspace.Version, author)
		if err != nil {
			t.Fatal(err)
		}
	}
	defer runtime.Close()
	runtime.RequireManagedGraphProjection()
	executor := runtime.Executor().WithTombstoneTTL(time.Hour)
	if err := runtime.CertifyStartupInstallation(executor, runtime.Replication(), 0); err != nil {
		t.Fatal(err)
	}
	const value = "from frozen donor"
	put := &pb.PutVerticesRequest{Vertices: []*pb.Vertex{
		{Key: "data:retained", Value: &pb.Vertex_String_{String_: value}},
	}}
	var operation mutationreceipt.ID
	if rotating {
		if err := runtime.CertifyReceiptBackup(executor, runtime.Replication()); err != nil {
			t.Fatal(err)
		}
		if err := runtime.ActivatePublicReceipts(executor, runtime.Replication()); err != nil {
			t.Fatal(err)
		}
		capability, err := executor.Public().GetReceiptCapability(ctx, &pb.GetReceiptCapabilityRequest{})
		if err != nil || !capability.GetEnabled() {
			t.Fatal(capability, err)
		}
		operation, err = mutationreceipt.NewID(receipt.Epoch, now, [24]byte{7})
		if err != nil {
			t.Fatal(err)
		}
		group := [16]byte{8}
		put.ReceiptContext = &pb.MutationReceiptContext{OperationIds: [][]byte{operation.Bytes()}, LogicalCallId: group[:], Endpoint: capability.GetEndpoint()}
		put.Vertices[0].Key = "retained"
		if _, err := executor.Public().PutVertices(ctx, put); err != nil {
			t.Fatal(err)
		}
	} else if _, err := executor.PutVertices(ctx, put); err != nil {
		t.Fatal(err)
	}
	cut, err := dataruntime.VerifyStoppedAuthorCut(ctx, db, keyspace.Version, prior, receipt, true)
	if err != nil {
		t.Fatal(err)
	}
	state, err := owner.State()
	if err != nil {
		t.Fatal(err)
	}
	plan := successorAuthorPlan{genesisPlan: base, PreviousEpoch: 1, Epoch: 2,
		PreviousCertificate: fmt.Sprintf("%x", prior.Digest()), PreviousRoster: fmt.Sprintf("%x", prior.ActiveRosterDigest()), ActiveRoster: fmt.Sprintf("%x", prior.ActiveRosterDigest())}
	if rotating {
		plan.PreviousReceipt, plan.Receipt = previous, next
	}
	planPath := writePlan("successor.json", plan)
	if rotating {
		if err := ReserveDataAuthorReceiptEpoch(planPath, operatorPath, issuance); err != nil {
			t.Fatal(err)
		}
	}
	transition, err := ReadDataAuthorFenceTransition(planPath, receipt)
	if err != nil {
		t.Fatal(err)
	}
	fence, err := owner.Freeze(state.Epoch, cut, transition, key)
	if err != nil {
		t.Fatal(err)
	}
	fenceRaw, err := fence.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	if err := runtime.Close(); err != nil {
		t.Fatal(err)
	}
	stopped, err := graphstore.OpenExisting(ctx, graphPath, identity.Origin)
	if err != nil {
		t.Fatal(err)
	}
	defer stopped.Close()
	frozen, err := authorcustody.OpenBound(journal, identity.Digest())
	if err != nil {
		t.Fatal(err)
	}
	defer frozen.Close()
	inputs := DataAuthorSuccessorInputs{Plan: planPath, Roster: cfg.ManifestFile, Fences: []string{write("fence", fenceRaw)}, IssuanceDirectory: issuance}
	if rotating {
		inputs.VerificationScratch = filepath.Join(root, "verification-scratch")
		if err := os.Mkdir(inputs.VerificationScratch, 0700); err != nil {
			t.Fatal(err)
		}
	}
	limits := dataruntime.AuthorSnapshotArtifactLimits{MaxFrameBytes: 1 << 20, MaxBytes: 2 << 20, MaxFrames: 32}
	artifactPath := filepath.Join(root, "frozen.snapshot")
	artifact, err := os.OpenFile(artifactPath, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	proposal, err := proposeDataAuthorSuccessor(ctx, stopped, frozen, peer, receipt, inputs, limits, artifact,
		func(context.Context, peerauth.Manifest) (time.Time, error) { return time.Now(), nil })
	if err := errors.Join(err, artifact.Close()); err != nil {
		t.Fatal(err)
	}
	proposalPath := write("successor.proposal", proposal)
	sign := func(inputs DataAuthorSuccessorInputs, artifact string) ([]byte, error) {
		return SignDataAuthorSuccessor(ctx, inputs, priorPath, cfg.ManifestFile, artifact, proposalPath, operatorPath, limits)
	}
	if rotating {
		restricted := inputs
		restricted.VerificationScratchBytes = 1
		if result, err := sign(restricted, artifactPath); !errors.Is(err, scratch.ErrVolumeBudget) || result != nil {
			t.Fatalf("operator accepted an artifact exceeding its verification scratch budget: %x %v", result, err)
		}
	}
	signed, err := sign(inputs, artifactPath)
	if err != nil {
		t.Fatal(err)
	}
	verified, err := historycoverage.Verify(signed, historycoverage.Trust{Domain: roster.Domain, OperatorKey: operator.Public().(ed25519.PublicKey),
		Prior: prior.Anchor(), PredecessorRoster: rosterRaw, ActiveRoster: rosterRaw}, now, now)
	if err != nil || verified.Cut().LocalSeq != cut.LocalSeq || verified.Cut().OriginCount != 1 {
		t.Fatalf("verified successor differs from frozen nonempty donor: %+v %v", verified, err)
	}
	if rotating && (verified.Transition().ReceiptHandoff != transition.ReceiptHandoff || verified.ReceiptCandidate().Rows == ([32]byte{})) {
		t.Fatal("verified successor lacks the reviewed Receipt pair and exact candidate")
	}
	rawArtifact, err := os.ReadFile(artifactPath)
	if err != nil || bytes.Count(rawArtifact, []byte(value)) < 1 {
		t.Fatalf("missing exact donor Vertex in artifact: %v", err)
	}
	if rotating {
		reader, err := dataruntime.NewAuthorSnapshotArtifactReader(ctx, bytes.NewReader(rawArtifact), limits)
		if err != nil {
			t.Fatal(err)
		}
		var retained int
		for reader.Receive() {
			if row := reader.Msg().GetReceipt(); row != nil {
				if !bytes.Equal(row.GetOperationId(), operation.Bytes()) || len(row.GetOriginalResult()) == 0 {
					t.Fatalf("unexpected retained Original: %v", row)
				}
				retained++
			}
		}
		if err := reader.Err(); err != nil || retained != 1 {
			t.Fatalf("artifact retained %d predecessor Originals: %v", retained, err)
		}
		if retry, err := sign(inputs, artifactPath); err != nil || !bytes.Equal(retry, signed) {
			t.Fatalf("exact offline retry changed the signed certificate: %v", err)
		}
	}
	tampered := bytes.Replace(rawArtifact, []byte(value), []byte("from different db"), 1)
	if result, err := sign(inputs, write("tampered.snapshot", tampered)); err == nil || result != nil {
		t.Fatalf("operator signed a substituted artifact: %x %v", result, err)
	}
	plan.PreviousCertificate = fmt.Sprintf("%x", [32]byte{1})
	inputs.Plan = writePlan("wrong-anchor.json", plan)
	if result, err := sign(inputs, artifactPath); !errors.Is(err, historycoverage.ErrInvalid) || result != nil {
		t.Fatalf("operator signed against a different reviewed anchor: %x %v", result, err)
	}
}
