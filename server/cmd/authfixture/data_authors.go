package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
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
	"github.com/anaregdesign/lantern/server/internal/oidc"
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

const fixtureReceiptSourceMaxAttempts = 12

type fixtureAuthorAcquisitionCounts struct {
	Attempts      uint64 `json:"attempts"`
	Writes        uint64 `json:"writes"`
	Installations uint64 `json:"installations"`
	InFlight      *bool  `json:"in_flight"`
	Failed        *bool  `json:"failed"`
	Denied        *bool  `json:"denied"`
}

func (c fixtureAuthorAcquisitionCounts) terminal() bool {
	return c.Attempts <= fixtureReceiptSourceMaxAttempts && 0 < c.Installations && c.Installations <= c.Writes && c.Writes <= c.Attempts &&
		c.InFlight != nil && !*c.InFlight && c.Failed != nil && !*c.Failed && c.Denied != nil && !*c.Denied
}

type fixtureAuthorReceiptInit struct {
	Origin               string                         `json:"origin"`
	Kind                 string                         `json:"kind"`
	Counters             fixtureAuthorAcquisitionCounts `json:"counters"`
	Repeat               fixtureAuthorAcquisitionCounts `json:"repeat"`
	QualifiedUpperMillis int64                          `json:"qualified_upper_millis"`
}

type fixtureAuthorInput struct {
	name        string
	target      string
	custody     string
	environment []string
	enrollment  provider.DataAuthorEnrollment
	reviewed    *provider.DataAuthorReceiptPlan
	policy      historycoverage.ReceiptEpochPolicy
}

func (input fixtureAuthorInput) initArgs() []string {
	return []string{"init", "--target", input.target, "--domain-sha256", input.enrollment.DomainSHA256,
		"--member-id", input.enrollment.MemberID, "--public-key", input.enrollment.PublicKey}
}

func addFixtureOFFAuthorReceipts(result *fixture) error {
	if len(result.Nodes) != 3 || len(result.dataMembership.Members) != 3 || result.dataMembership.Domain.AuthMode != "off" {
		return errors.New("Receipt author preparation requires the complete original three-member OFF workload cohort")
	}
	epoch, err := randomID()
	if err != nil {
		return err
	}
	for i := range result.Nodes {
		node := &result.Nodes[i]
		node.Environment[envconfig.AuthMode.Key()] = "off"
		setFixtureReceiptPolicy(node.Environment, "restart", epoch)
	}
	return nil
}

// initializeFixtureDataAuthors provisions the exact stopped cohort before any
// Server adopts a public or peer listener. The fixture process owns the
// operator key. The first serving owner consumes a shared signed handoff.
// OFF Receipt initializes its Graph through the stopped native command.
// OIDC Receipt arrives with its Graph from explicit security initialization.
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
	oidcStartup := prepareStartup && f.dataMembership.Domain.AuthMode == "oidc"
	oidcReceipt := oidcStartup && f.Nodes[0].Environment[envconfig.ReceiptMode.Key()] == "restart"
	offReceipt := prepareStartup && f.dataMembership.Domain.AuthMode == "off" && f.Nodes[0].Environment[envconfig.ReceiptMode.Key()] == "restart"
	if oidcReceipt {
		for _, node := range f.Nodes {
			if !node.initialized || node.StartupFile == "" || node.Environment["LANTERN_RECEIPT_MODE"] != "restart" ||
				!filepath.IsAbs(node.Environment[envconfig.DataAuthorCustodyFile.Key()]) {
				return errors.New("prepared Receipt authors require existing init-security Graph and custody")
			}
		}
	} else if oidcStartup {
		if len(f.Nodes) != 3 || len(f.launches) != 3 {
			return errors.New("prepared OIDC GraphOnly authors require three owned Apps")
		}
		for _, node := range f.Nodes {
			mode := node.Environment[envconfig.ReceiptMode.Key()]
			if !node.initialized || node.StartupFile == "" || mode != "" && mode != "graph-only" {
				return errors.New("prepared OIDC GraphOnly authors require homogeneous initialized security and new Graph targets")
			}
		}
	} else if prepareStartup {
		if f.dataMembership.Domain.AuthMode != "off" || len(overrides) != 0 {
			return errors.New("prepared first-start authors require the generated OFF workload cohort")
		}
		if offReceipt && len(f.Nodes) != 3 {
			return errors.New("prepared OFF Receipt authors require a three-member workload cohort")
		}
		for _, node := range f.Nodes {
			mode := node.Environment[envconfig.ReceiptMode.Key()]
			if node.StartupFile != "" || node.initialized || offReceipt && mode != "restart" || !offReceipt && mode != "" && mode != "graph-only" {
				return errors.New("prepared OFF authors require homogeneous uninitialized GraphOnly or restart Receipt nodes")
			}
		}
	}
	custodyDir := filepath.Join(directory, "author-custody")
	if !oidcReceipt {
		if err := os.Mkdir(custodyDir, 0o700); err != nil {
			return err
		}
	}
	manifest := f.dataMembership
	domain := manifest.Domain.Digest()
	plan := fixtureAuthorPlan{Domain: fmt.Sprintf("%x", domain), Starts: manifest.IssuedAt, Ends: manifest.ExpiresAt}
	var priorRoster []byte
	inputs := make([]fixtureAuthorInput, len(f.Nodes))
	members := make(map[string]bool, len(f.Nodes))
	targets := make(map[string]bool, len(f.Nodes))
	custodies := make(map[string]bool, len(f.Nodes))
	for i := range f.Nodes {
		node := &f.Nodes[i]
		target := node.Environment["LANTERN_DATA_DIR"]
		if !filepath.IsAbs(target) {
			return errors.New("enrolled fixture requires an absolute native Graph target")
		}
		if !oidcReceipt {
			if mode := node.Environment[envconfig.ReceiptMode.Key()]; !offReceipt && mode != "" && mode != "graph-only" {
				return errors.New("OIDC Receipt fixture must enroll its author during explicit security initialization")
			}
			node.Environment["LANTERN_NODE_ID"] = ""
			node.Environment[envconfig.DataAuthorCustodyFile.Key()] = filepath.Join(custodyDir, node.Name+".json")
		}
		environment, err := fixtureEnvironment(*node, fixtureNodeOverrides(overrides, i))
		if err != nil {
			return err
		}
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
		custody := node.Environment[envconfig.DataAuthorCustodyFile.Key()]
		if members[enrollment.MemberID] || targets[target] || custodies[custody] {
			return errors.New("prepared authors must have distinct members, Graph targets, and custody files")
		}
		members[enrollment.MemberID], targets[target], custodies[custody] = true, true, true
		input := fixtureAuthorInput{name: node.Name, target: target, custody: custody, environment: environment, enrollment: enrollment}
		if oidcReceipt || offReceipt {
			input.reviewed, input.policy, err = fixtureReceiptPlan(environment)
			if err != nil || i != 0 && input.policy != inputs[0].policy {
				return errors.Join(errors.New("prepared Receipt authors must share the exact configured policy and epoch"), err)
			}
		}
		if offReceipt {
			if node.Name != fmt.Sprintf("node-%d", i) || target != filepath.Join(directory, node.Name+"-graph") {
				return errors.New("OFF Receipt author preparation requires the original generated node locations")
			}
			if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
				return errors.Join(errors.New("OFF Receipt author preparation requires new Graph targets"), err)
			}
		}
		inputs[i] = input
	}
	var observations []fixtureAuthorReceiptInit
	if offReceipt {
		var err error
		observations, err = initializeFixtureReceiptCohort(ctx, binary, directory, inputs)
		if err != nil {
			return err
		}
	}
	var receiptPolicy historycoverage.ReceiptEpochPolicy
	origins := make(map[hlc.NodeID]bool, len(f.Nodes))
	for i, input := range inputs {
		var observed *fixtureAuthorReceiptInit
		if offReceipt {
			observed = &observations[i]
		} else if !oidcReceipt {
			if err := fixtureAuthorCommand(ctx, binary, directory, input.name+"-author-init", input.environment, io.Discard, input.initArgs()...); err != nil {
				return err
			}
		}
		identity, format, policy, err := fixtureInitializedAuthor(ctx, input.target, input.custody, observed)
		if err != nil {
			return fmt.Errorf("verify fixture workload %s empty author history: %w", input.name, err)
		}
		if (oidcReceipt || offReceipt) && format != pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT {
			return errors.New("author initialization did not select the initialized empty Receipt profile")
		}
		if origins[identity.Origin] {
			return errors.New("prepared authors share a Graph Origin")
		}
		origins[identity.Origin] = true
		if identity.Domain != domain || fmt.Sprintf("%x", identity.Member) != input.enrollment.MemberID || fmt.Sprintf("%x", identity.Key) != input.enrollment.PublicKey {
			return errors.New("fixture author checkpoint differs from its enrolled workload")
		}
		formatName := "graph-only"
		if format == pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT {
			formatName = "receipt"
			if policy != input.policy {
				return errors.New("fixture Receipt author differs from its configured policy")
			}
		}
		if i == 0 {
			plan.Format, plan.Receipt, receiptPolicy = formatName, input.reviewed, policy
		} else if plan.Format != formatName || policy != receiptPolicy {
			return errors.New("fixture authors must share one native Graph or Receipt profile")
		}
		plan.Authors = append(plan.Authors, fixtureAuthorPlanSlot{Member: input.enrollment.MemberID, Origin: fmt.Sprintf("%x", identity.Origin), Key: input.enrollment.PublicKey})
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
	donor := inputs[0]
	if err := fixtureAuthorCommand(ctx, binary, directory, donor.name+"-author-propose", donor.environment, &proposal,
		"propose-genesis", "--target", donor.target, "--plan", planPath, "--roster", rosterPath); err != nil {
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
		if oidcStartup && !oidcReceipt {
			verified, err := historycoverage.CheckGenesisArtifact(certificate, manifest.Domain, f.dataOperator.Public().(ed25519.PublicKey), priorRoster, pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1, historycoverage.ReceiptEpochPolicy{})
			if err != nil || len(verified.Authors) != 3 {
				return errors.Join(errors.New("fixture did not prepare a signed three-member GraphOnly genesis"), err)
			}
			f.graphOnlyGenesis = &fixtureGraphOnlyGenesis{
				certificateSHA256: sha256.Sum256(certificate), rosterSHA256: historycoverage.RosterDigest(priorRoster),
			}
			for i, author := range plan.Authors {
				f.graphOnlyGenesis.origins[i] = author.Origin
			}
		}
		for _, node := range f.Nodes {
			node.Environment[envconfig.DataAuthorGenesisCertificateFile.Key()] = certificatePath
			node.Environment[envconfig.DataAuthorGenesisRosterFile.Key()] = rosterPath
		}
		return nil
	}
	for _, input := range inputs {
		if err := fixtureAuthorCommand(ctx, binary, directory, input.name+"-author-select", input.environment, io.Discard,
			"activate-genesis", "--target", input.target, "--certificate", certificatePath, "--roster", rosterPath); err != nil {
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

func fixtureInitializedAuthor(ctx context.Context, target, custody string, observed *fixtureAuthorReceiptInit) (_ authorcustody.Identity, _ pb.SnapshotFormat, _ historycoverage.ReceiptEpochPolicy, result error) {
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
	if err == nil && observed != nil {
		err = db.WithReadView(func(view *graphstore.ReadView) error {
			cut, err := dataruntime.ReadAuthorCustodyCut(ctx, view, keyspace.Version, false)
			if err != nil {
				return err
			}
			if observed.Origin != hex.EncodeToString(state.Identity.Origin[:]) || observed.QualifiedUpperMillis != cut.Receipt.HighWaterMillis {
				return errors.New("Receipt initialization record does not match the native Origin and high-water")
			}
			return nil
		})
	}
	return state.Identity, format, policy, err
}

type fixtureAuthorInitOutput struct{ bytes.Buffer }

func (b *fixtureAuthorInitOutput) Write(raw []byte) (int, error) {
	if len(raw) > 4096-b.Len() {
		return 0, errors.New("Receipt author initialization record exceeds its byte limit")
	}
	return b.Buffer.Write(raw)
}

func initializeFixtureReceiptCohort(ctx context.Context, binary, directory string, inputs []fixtureAuthorInput) ([]fixtureAuthorReceiptInit, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	observations := make([]fixtureAuthorReceiptInit, len(inputs))
	var workers sync.WaitGroup
	for i, input := range inputs {
		workers.Go(func() {
			observed, err := initializeFixtureReceiptAuthor(ctx, binary, directory, input.name, input.environment, input.initArgs())
			if err != nil {
				cancel(err)
				return
			}
			observations[i] = observed
		})
	}
	workers.Wait()
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	// Each first App still needs at least one sample within the same budget.
	attempts, writes := uint64(len(inputs)), uint64(len(inputs))
	for _, observed := range observations {
		attempts += observed.Counters.Attempts
		writes += observed.Counters.Writes
	}
	if attempts > fixtureReceiptSourceMaxAttempts || writes > fixtureReceiptSourceMaxAttempts {
		return nil, errors.New("OFF Receipt initialization exhausted the first App owners' acquisition allowance")
	}
	return observations, nil
}

func initializeFixtureReceiptAuthor(ctx context.Context, binary, directory, node string, environment, args []string) (fixtureAuthorReceiptInit, error) {
	step := node + "-author-init"
	log, err := privatefile.Create(filepath.Join(directory, step+".log"), os.O_WRONLY)
	if err != nil {
		return fixtureAuthorReceiptInit{}, err
	}
	var output fixtureAuthorInitOutput
	commandErr := fixtureAuthorCommand(ctx, binary, directory, step+"-stderr", environment, io.MultiWriter(&output, log), append(args, "--json")...)
	if err := errors.Join(commandErr, log.Sync(), log.Close()); err != nil {
		return fixtureAuthorReceiptInit{}, err
	}
	var observation fixtureAuthorReceiptInit
	raw := output.Bytes()
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := oidc.ValidateJSON(raw); err != nil || decoder.Decode(&observation) != nil || observation.Kind != "receipt_init_time" ||
		observation.QualifiedUpperMillis <= 0 || !observation.Counters.terminal() || !observation.Repeat.terminal() ||
		observation.Counters.Attempts != observation.Repeat.Attempts || observation.Counters.Writes != observation.Repeat.Writes ||
		observation.Counters.Installations != observation.Repeat.Installations {
		return fixtureAuthorReceiptInit{}, fmt.Errorf("%s returned an invalid terminal Receipt initialization record", node)
	}
	return observation, nil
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
