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
	ctx := t.Context()
	cfg, roster, operator := generatedPeerIdentityFixture(t, 1)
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
	identity := authorcustody.Identity{Domain: roster.Domain.Digest(), Member: roster.Members[0].ID, Key: [32]byte(key.Public().(ed25519.PublicKey))}
	identity.Origin, err = backup.InitializeAuthorGraphStore(ctx, graphPath, tarpstorage.Budgets{}, journal, identity, nil)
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
	base := genesisPlan{Domain: fmt.Sprintf("%x", identity.Domain), Donor: fmt.Sprintf("%x", identity.Member), Format: "graph-only",
		Starts: now, Ends: now.Add(time.Minute), Authors: []genesisAuthorPlan{{Member: fmt.Sprintf("%x", identity.Member),
			Origin: fmt.Sprintf("%x", identity.Origin), Key: fmt.Sprintf("%x", identity.Key)}}}
	genesisPath := writePlan("genesis.json", base)
	genesis, err := ProposeDataAuthorGenesis(ctx, db, owner, peer, genesisPath, cfg.ManifestFile)
	if err != nil {
		t.Fatal(err)
	}
	priorRaw, err := SignDataAuthorGenesis(genesisPath, cfg.ManifestFile, write("genesis.proposal", genesis), operatorPath)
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
	stage, err := dataruntime.RestoreNamespacedGraphOnlyStorage(ctx, graph, db)
	if err != nil {
		t.Fatal(err)
	}
	runtime, err := dataruntime.NewTarpGraphServingRuntimeWithAuthor(ctx, graph, db, mutationlog.Options{Capacity: 8}, stage, keyspace.Version,
		&dataruntime.AuthorCustodyRuntime{Owner: owner, Coverage: prior, Authorize: func(context.Context, authorcustody.Epoch) error { return nil },
			SignOriginal: func(_ context.Context, epoch authorcustody.Epoch, original historycoverage.Original) ([]byte, error) {
				return prior.SignOriginal(key, original, epoch.Cohort, now, now)
			}})
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()
	runtime.RequireManagedGraphProjection()
	executor := runtime.Executor().WithTombstoneTTL(time.Hour)
	if err := runtime.CertifyStartupInstallation(executor, runtime.Replication(), 0); err != nil {
		t.Fatal(err)
	}
	const value = "from frozen donor"
	if _, err := executor.PutVertices(ctx, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{
		{Key: "data:retained", Value: &pb.Vertex_String_{String_: value}},
	}}); err != nil {
		t.Fatal(err)
	}
	cut, err := dataruntime.VerifyStoppedAuthorCut(ctx, db, keyspace.Version, prior, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	state, err := owner.State()
	if err != nil {
		t.Fatal(err)
	}
	transition := historycoverage.Transition{Domain: identity.Domain, PreviousEpoch: 1, Epoch: 2, Donor: identity.Member,
		PreviousCertificate: prior.Digest(), PredecessorRoster: prior.ActiveRosterDigest(), ActiveRoster: prior.ActiveRosterDigest(),
		Starts: now.UnixNano(), Ends: now.Add(time.Minute).UnixNano()}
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
	plan := successorAuthorPlan{genesisPlan: base, PreviousEpoch: 1, Epoch: 2,
		PreviousCertificate: fmt.Sprintf("%x", prior.Digest()), PreviousRoster: fmt.Sprintf("%x", prior.ActiveRosterDigest()), ActiveRoster: fmt.Sprintf("%x", prior.ActiveRosterDigest())}
	inputs := DataAuthorSuccessorInputs{Plan: writePlan("successor.json", plan), Roster: cfg.ManifestFile, Fences: []string{write("fence", fenceRaw)}}
	limits := dataruntime.AuthorSnapshotArtifactLimits{MaxFrameBytes: 1 << 20, MaxBytes: 2 << 20, MaxFrames: 32}
	artifactPath := filepath.Join(root, "frozen.snapshot")
	artifact, err := os.OpenFile(artifactPath, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	proposal, err := proposeDataAuthorSuccessor(ctx, stopped, frozen, peer, nil, inputs, limits, artifact,
		func(context.Context, peerauth.Manifest) (time.Time, error) { return now, nil })
	if err := errors.Join(err, artifact.Close()); err != nil {
		t.Fatal(err)
	}
	proposalPath := write("successor.proposal", proposal)
	sign := func(inputs DataAuthorSuccessorInputs, artifact string) ([]byte, error) {
		return SignDataAuthorSuccessor(ctx, inputs, priorPath, cfg.ManifestFile, artifact, proposalPath, operatorPath, limits)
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
	rawArtifact, err := os.ReadFile(artifactPath)
	if err != nil || bytes.Count(rawArtifact, []byte(value)) != 1 {
		t.Fatalf("missing exact donor Vertex in artifact: %v", err)
	}
	tampered := bytes.Replace(rawArtifact, []byte(value), []byte("from different db"), 1)
	if result, err := sign(inputs, write("tampered.snapshot", tampered)); !errors.Is(err, historycoverage.ErrInvalid) || result != nil {
		t.Fatalf("operator signed a substituted artifact: %x %v", result, err)
	}
	plan.PreviousCertificate = fmt.Sprintf("%x", [32]byte{1})
	inputs.Plan = writePlan("wrong-anchor.json", plan)
	if result, err := sign(inputs, artifactPath); !errors.Is(err, historycoverage.ErrInvalid) || result != nil {
		t.Fatalf("operator signed against a different reviewed anchor: %x %v", result, err)
	}
}
