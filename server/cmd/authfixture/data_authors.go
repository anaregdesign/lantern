package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	"github.com/anaregdesign/lantern/core/privatefile"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/authorcustody"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/internal/envconfig"
	"github.com/anaregdesign/lantern/server/internal/historycoverage"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/peerauth"
	"github.com/anaregdesign/lantern/server/provider"
)

type fixtureAuthorPlanSlot struct {
	Member string `json:"member_id"`
	Origin string `json:"origin"`
	Key    string `json:"public_key"`
}

type fixtureAuthorPlan struct {
	Domain  string                          `json:"domain_sha256"`
	Donor   string                          `json:"donor_member_id"`
	Format  string                          `json:"format"`
	Receipt *provider.DataAuthorReceiptPlan `json:"receipt,omitempty"`
	Starts  time.Time                       `json:"starts"`
	Ends    time.Time                       `json:"ends"`
	Authors []fixtureAuthorPlanSlot         `json:"authors"`
}

// initializeFixtureDataAuthors provisions the exact stopped cohort before any
// Server adopts a public or peer listener. The fixture process owns the
// operator key. The first serving owner can consume a signed handoff for OFF
// GraphOnly or for OIDC Receipt after its explicit security initialization.
func initializeFixtureDataAuthors(ctx context.Context, f *fixture, binary, directory string, overrides []map[string]string, prepareStartup bool) error {
	if len(f.dataMembership.Members) == 0 {
		if prepareStartup {
			return errors.New("prepared first-start authors require an independently generated signed data roster")
		}
		return nil
	}
	if len(f.dataMembership.Members) != len(f.Nodes) || len(f.dataOperator) != ed25519.PrivateKeySize {
		return errors.New("fixture author bootstrap requires its complete original operator-owned data cohort")
	}
	defer func() {
		clear(f.dataOperator)
		f.dataOperator = nil
	}()
	preparedReceipts := prepareStartup && f.dataMembership.Domain.AuthMode == "oidc"
	if preparedReceipts {
		for _, node := range f.Nodes {
			if !node.initialized || node.StartupFile == "" || node.Environment["LANTERN_RECEIPT_MODE"] != "restart" ||
				!filepath.IsAbs(node.Environment[envconfig.DataAuthorCustodyFile.Key()]) {
				return errors.New("prepared Receipt authors require existing init-security Graph and custody")
			}
		}
	} else if prepareStartup {
		if f.dataMembership.Domain.AuthMode != "off" || len(overrides) != 0 {
			return errors.New("prepared first-start authors require the generated OFF data profile")
		}
		for _, node := range f.Nodes {
			mode := node.Environment["LANTERN_RECEIPT_MODE"]
			if node.StartupFile != "" || mode != "" && mode != "graph-only" {
				return errors.New("prepared first-start authors require GraphOnly storage")
			}
		}
	}
	custodyDir := filepath.Join(directory, "author-custody")
	if !preparedReceipts {
		if err := os.Mkdir(custodyDir, 0o700); err != nil {
			return err
		}
	}
	manifest := f.dataMembership
	domain := manifest.Domain.Digest()
	plan := fixtureAuthorPlan{Domain: fmt.Sprintf("%x", domain), Starts: manifest.IssuedAt, Ends: manifest.ExpiresAt}
	var receiptPolicy historycoverage.ReceiptEpochPolicy
	var priorRoster []byte
	environments := make([][]string, len(f.Nodes))
	for i := range f.Nodes {
		node := &f.Nodes[i]
		target := node.Environment["LANTERN_DATA_DIR"]
		if !filepath.IsAbs(target) {
			return errors.New("enrolled fixture requires an absolute native Graph target")
		}
		if !preparedReceipts {
			if mode := node.Environment["LANTERN_RECEIPT_MODE"]; mode != "" && mode != "graph-only" {
				return errors.New("OIDC Receipt fixture must enroll its author during explicit security initialization")
			}
			node.Environment["LANTERN_NODE_ID"] = ""
			node.Environment[envconfig.DataAuthorCustodyFile.Key()] = filepath.Join(custodyDir, node.Name+".json")
		}
		environment, err := fixtureEnvironment(*node, fixtureNodeOverrides(overrides, i))
		if err != nil {
			return err
		}
		environments[i] = environment
		cfg, err := provider.NewConfig(environment)
		if err != nil {
			return fmt.Errorf("fixture workload %s author configuration: %w", node.Name, err)
		}
		peer := provider.NewPeerPlaneConfig(cfg)
		enrollment, err := provider.ReadDataAuthorEnrollment(peer)
		if err != nil {
			return fmt.Errorf("fixture workload %s author identity: %w", node.Name, err)
		}
		roster, err := os.ReadFile(peer.Identity.ManifestFile)
		if err != nil || i != 0 && !bytes.Equal(priorRoster, roster) || enrollment.DomainSHA256 != plan.Domain ||
			enrollment.RosterSHA256 != fmt.Sprintf("%x", historycoverage.RosterDigest(roster)) {
			return errors.Join(errors.New("fixture authors must boot from the exact same signed data roster"), err)
		}
		if i == 0 {
			selected, err := peerauth.VerifyManifest(roster, f.dataOperator.Public().(ed25519.PublicKey), manifest.Domain)
			if err != nil || selected.Cohort() != manifest.Cohort() {
				return errors.Join(errors.New("fixture roster must match the independently provisioned cohort"), err)
			}
			plan.Donor, priorRoster = enrollment.MemberID, roster
		}
		if !preparedReceipts {
			if err := fixtureAuthorCommand(ctx, binary, directory, node.Name+"-author-init", environment, io.Discard,
				"init", "--target", target, "--domain-sha256", enrollment.DomainSHA256, "--member-id", enrollment.MemberID, "--public-key", enrollment.PublicKey); err != nil {
				return err
			}
		}
		identity, format, policy, err := fixtureInitializedAuthor(ctx, target, node.Environment[envconfig.DataAuthorCustodyFile.Key()])
		if err != nil {
			return fmt.Errorf("verify fixture workload %s empty author history: %w", node.Name, err)
		}
		if preparedReceipts && format != pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT {
			return errors.New("init-security did not select the initialized empty Receipt profile")
		}
		if identity.Domain != domain || fmt.Sprintf("%x", identity.Member) != enrollment.MemberID || fmt.Sprintf("%x", identity.Key) != enrollment.PublicKey {
			return errors.New("fixture author checkpoint differs from its enrolled workload")
		}
		formatName := "graph-only"
		var reviewed *provider.DataAuthorReceiptPlan
		if format == pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT {
			formatName = "receipt"
			var configured historycoverage.ReceiptEpochPolicy
			reviewed, configured, err = fixtureReceiptPlan(environment)
			if err != nil || policy != configured {
				return errors.Join(errors.New("fixture Receipt author differs from its configured policy"), err)
			}
		}
		if i == 0 {
			plan.Format, plan.Receipt, receiptPolicy = formatName, reviewed, policy
		} else if plan.Format != formatName || policy != receiptPolicy {
			return errors.New("fixture authors must share one native Graph or Receipt profile")
		}
		plan.Authors = append(plan.Authors, fixtureAuthorPlanSlot{Member: enrollment.MemberID, Origin: fmt.Sprintf("%x", identity.Origin), Key: enrollment.PublicKey})
	}
	planPath, err := writeJSON(directory, "data-author-genesis-plan.json", plan)
	if err != nil {
		return err
	}
	rosterPath, err := writeFile(directory, "data-author-genesis-roster.json", priorRoster)
	if err != nil {
		return err
	}
	var proposal bytes.Buffer
	donor := f.Nodes[0]
	if err := fixtureAuthorCommand(ctx, binary, directory, donor.Name+"-author-propose", environments[0], &proposal,
		"propose-genesis", "--target", donor.Environment["LANTERN_DATA_DIR"], "--plan", planPath, "--roster", rosterPath); err != nil {
		return err
	}
	if proposal.Len() == 0 || proposal.Len() > historycoverage.MaxCertificateBytes {
		return errors.New("fixture donor proposal is missing or oversized")
	}
	proposalPath, err := writeFile(directory, "data-author-genesis-proposal.bin", proposal.Bytes())
	if err != nil {
		return err
	}
	var issuance string
	if plan.Receipt != nil {
		issuance = filepath.Join(directory, "receipt-epoch-issuance")
		if err := os.Mkdir(issuance, 0700); err != nil {
			return err
		}
	}
	certificate, err := provider.SignDataAuthorGenesisWithKey(planPath, rosterPath, proposalPath, issuance, f.dataOperator)
	if err != nil {
		return err
	}
	certificatePath, err := writeFile(directory, "data-author-genesis-certificate.bin", certificate)
	if err != nil {
		return err
	}
	if prepareStartup {
		for _, node := range f.Nodes {
			node.Environment[envconfig.DataAuthorGenesisCertificateFile.Key()] = certificatePath
			node.Environment[envconfig.DataAuthorGenesisRosterFile.Key()] = rosterPath
		}
		return nil
	}
	for i, node := range f.Nodes {
		if err := fixtureAuthorCommand(ctx, binary, directory, node.Name+"-author-select", environments[i], io.Discard,
			"activate-genesis", "--target", node.Environment["LANTERN_DATA_DIR"], "--certificate", certificatePath, "--roster", rosterPath); err != nil {
			return err
		}
	}
	return nil
}

func fixtureReceiptPlan(environment []string) (*provider.DataAuthorReceiptPlan, historycoverage.ReceiptEpochPolicy, error) {
	config, err := provider.ReadDataAuthorReceiptPolicy(envconfig.NewReader(environment))
	if err != nil || config == nil {
		return nil, historycoverage.ReceiptEpochPolicy{}, errors.Join(errors.New("invalid fixture Receipt author policy"), err)
	}
	ledger, err := mutationreceipt.New(*config)
	if err != nil {
		return nil, historycoverage.ReceiptEpochPolicy{}, err
	}
	plan := &provider.DataAuthorReceiptPlan{Epoch: fmt.Sprintf("%x", config.Epoch), Retention: config.Retention.String(),
		MaxEntries: config.MaxEntries, MaxBytes: int(config.MaxBytes)}
	return plan, historycoverage.ReceiptEpochPolicy{Epoch: config.Epoch, Fingerprint: ledger.PolicyFingerprint()}, nil
}

func fixtureInitializedAuthor(ctx context.Context, target, custody string) (_ authorcustody.Identity, _ pb.SnapshotFormat, _ historycoverage.ReceiptEpochPolicy, result error) {
	var identity authorcustody.Identity
	var policy historycoverage.ReceiptEpochPolicy
	db, err := graphstore.OpenExisting(ctx, target, hlc.NodeID{})
	if err != nil {
		return identity, 0, policy, err
	}
	defer func() { result = errors.Join(result, db.Close()) }()
	bound, err := dataruntime.ReadAuthorCustodyEnrollment(ctx, db)
	if err != nil {
		return identity, 0, policy, err
	}
	owner, err := authorcustody.OpenBound(custody, bound)
	if err != nil {
		return identity, 0, policy, err
	}
	defer func() { result = errors.Join(result, owner.Close()) }()
	state, err := owner.State()
	if err != nil {
		return identity, 0, policy, err
	}
	format, policy, err := dataruntime.ReadAuthorGenesisProfile(ctx, db, owner, keyspace.Version)
	return state.Identity, format, policy, err
}

func fixtureAuthorCommand(ctx context.Context, binary, directory, step string, environment []string, output io.Writer, args ...string) error {
	log, err := privatefile.Create(filepath.Join(directory, step+".log"), os.O_WRONLY)
	if err != nil {
		return err
	}
	command := exec.CommandContext(ctx, binary, append([]string{"data-author"}, args...)...)
	command.Env, command.Stderr, command.Stdout = environment, log, output
	if err := errors.Join(command.Run(), log.Close()); err != nil {
		return fmt.Errorf("%s failed; retain private author initialization log: %w", step, err)
	}
	return nil
}
