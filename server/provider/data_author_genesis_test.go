package provider

import (
	"bytes"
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

	"github.com/anaregdesign/lantern/core/graphstore"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	"github.com/anaregdesign/lantern/server/backup"
	"github.com/anaregdesign/lantern/server/internal/authorcustody"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/internal/historycoverage"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
)

func TestDetachedDataAuthorGenesisProposalAndOperatorSigning(t *testing.T) {
	ctx := t.Context()
	identityConfig, roster, operator := generatedPeerIdentityFixture(t, 1)
	peer := PeerPlaneConfig{ListenAddress: "127.0.0.1:0", Identity: identityConfig}
	member := roster.Members[0]
	key, err := ReadDataAuthorSigningKey(identityConfig.KeyFile)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(key)
	root := t.TempDir()
	graph, journal := filepath.Join(root, "graph"), filepath.Join(root, "custody")
	id := authorcustody.Identity{Domain: roster.Domain.Digest(), Member: member.ID, Key: [32]byte(key.Public().(ed25519.PublicKey))}
	id.Origin, err = backup.InitializeAuthorGraphStore(ctx, graph, tarpstorage.Budgets{}, journal, id, nil)
	if err != nil {
		t.Fatal(err)
	}
	db, err := graphstore.OpenExisting(ctx, graph, id.Origin)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	owner, err := authorcustody.Open(journal, id)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	now := identityConfig.Now()
	plan := genesisPlan{Domain: fmt.Sprintf("%x", id.Domain), Donor: fmt.Sprintf("%x", id.Member), Format: "graph-only",
		Starts: now, Ends: now.Add(time.Minute), Authors: []genesisAuthorPlan{{
			Member: fmt.Sprintf("%x", id.Member), Origin: fmt.Sprintf("%x", id.Origin), Key: fmt.Sprintf("%x", id.Key),
		}}}
	planPath, proposalPath := filepath.Join(root, "plan.json"), filepath.Join(root, "proposal")
	writePlan := func(v genesisPlan) {
		t.Helper()
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(planPath, raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	writePlan(plan)
	proposal, err := ProposeDataAuthorGenesis(ctx, db, owner, peer, planPath, identityConfig.ManifestFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(proposalPath, proposal, 0600); err != nil {
		t.Fatal(err)
	}
	operatorPKCS8, err := x509.MarshalPKCS8PrivateKey(operator)
	if err != nil {
		t.Fatal(err)
	}
	operatorFile := filepath.Join(t.TempDir(), "offline-operator.pem")
	if err := os.WriteFile(operatorFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: operatorPKCS8}), 0600); err != nil {
		t.Fatal(err)
	}
	clear(operatorPKCS8)
	if _, err := SignDataAuthorGenesis(planPath, identityConfig.ManifestFile, proposalPath, identityConfig.KeyFile, ""); err == nil {
		t.Fatal("workload key signed as offline operator")
	}
	changed := plan
	changed.Ends = changed.Ends.Add(time.Second)
	writePlan(changed)
	if _, err := SignDataAuthorGenesis(planPath, identityConfig.ManifestFile, proposalPath, operatorFile, ""); err == nil {
		t.Fatal("operator accepted a proposal for a different plan")
	}
	writePlan(plan)
	signed, err := SignDataAuthorGenesis(planPath, identityConfig.ManifestFile, proposalPath, operatorFile, "")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(signed, proposal) {
		t.Fatal("operator did not attach its own portable signature")
	}
	selectedRoster, err := os.ReadFile(identityConfig.ManifestFile)
	if err != nil {
		t.Fatal(err)
	}
	activate := func(raw []byte) error {
		_, err := dataruntime.SelectAuthorGenesis(ctx, db, owner, keyspace.Version,
			dataruntime.AuthorCoverageSelection{Certificate: raw, Roster: selectedRoster},
			roster.Domain, operator.Public().(ed25519.PublicKey), func() (time.Time, time.Time, error) { return now, now, nil })
		return err
	}
	if err := activate(proposal); err == nil {
		t.Fatal("activated a donor-only artifact")
	}
	if err := activate(signed); err != nil {
		t.Fatal(err)
	}
	if _, err := ProposeDataAuthorGenesis(ctx, db, owner, peer, planPath, identityConfig.ManifestFile); !errors.Is(err, authorcustody.ErrConflict) {
		t.Fatalf("proposed another genesis after activation: %v", err)
	}
	state, err := owner.State()
	if err != nil {
		t.Fatal(err)
	}
	identityConfig.Now = func() time.Time {
		t.Fatal("stopped historical restore consulted live time")
		return time.Time{}
	}
	coverage, err := RestoreDataAuthorCoverage(ctx, db, state, identityConfig)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dataruntime.VerifyStoppedAuthorCut(ctx, db, keyspace.Version, coverage, nil, true); err == nil {
		t.Fatal("stopped cut without a retained Original could settle a pending publication")
	}
	cut, err := dataruntime.VerifyStoppedAuthorCut(ctx, db, keyspace.Version, coverage, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	transition := historycoverage.Transition{
		Domain: id.Domain, PreviousEpoch: state.Epoch.Number, Epoch: state.Epoch.Number + 1,
		PreviousCertificate: state.Epoch.Certificate, PredecessorRoster: state.Epoch.Roster, ActiveRoster: state.Epoch.Roster,
		Starts: now.Add(time.Minute).UnixNano(), Ends: now.Add(2 * time.Minute).UnixNano(), Donor: id.Member,
	}
	fence, err := owner.Freeze(state.Epoch, cut, transition, key)
	if err != nil {
		t.Fatal(err)
	}
	frozen, err := owner.State()
	if err != nil {
		t.Fatal(err)
	}
	coverage, err = RestoreDataAuthorCoverage(ctx, db, frozen, identityConfig)
	if err != nil {
		t.Fatal(err)
	}
	retry, err := dataruntime.VerifyStoppedAuthorCut(ctx, db, keyspace.Version, coverage, nil, false)
	if err != nil || retry != cut {
		t.Fatalf("stopped verification changed the frozen cut: %+v -> %+v, %v", cut, retry, err)
	}
	replayed, err := owner.Freeze(state.Epoch, retry, transition, nil)
	if err != nil || replayed != fence {
		t.Fatalf("reopening the frozen cut changed its signed proof: %v", err)
	}

}
