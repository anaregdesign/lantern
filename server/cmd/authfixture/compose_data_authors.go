package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/privatefile"
	"github.com/anaregdesign/lantern/server/internal/envconfig"
	"github.com/anaregdesign/lantern/server/internal/historycoverage"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/peerauth"
	"github.com/anaregdesign/lantern/server/provider"
)

const (
	composeAuthorConfig      = "/run/lantern-config/"
	composeAuthorGraph       = "/state/graph"
	composeAuthorCustody     = "/var/lib/lantern-author/custody.json"
	composeAuthorPlan        = "data-author-genesis-plan.json"
	composeAuthorRoster      = "data-author-genesis-roster.json"
	composeAuthorProposal    = "data-author-genesis-proposal.bin"
	composeAuthorCertificate = "data-author-genesis-certificate.bin"
	// Cover the allowed initial membership lease and the longest measured
	// workload, including its warmup and cooldown. Membership still renews
	// independently through the original 10-minute leases.
	composeAuthorCoverage = 25 * time.Minute
)

func setComposeDataAuthorEnvironment(env map[string]string) {
	env[envconfig.DataAuthorCustodyFile.Key()] = composeAuthorCustody
	env[envconfig.DataAuthorGenesisCertificateFile.Key()] = composeAuthorConfig + composeAuthorCertificate
	env[envconfig.DataAuthorGenesisRosterFile.Key()] = composeAuthorConfig + composeAuthorRoster
}

// The runner owns only the named stopped workload and invokes its exact
// serving image. The parent retains the fixture operator and signs offline.
func prepareComposeDataAuthors(ctx context.Context, dir, runner string) error {
	info, err := os.Lstat(dir)
	if err != nil || !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || !info.IsDir() || info.Mode().Perm() != 0700 {
		return errors.New("an existing private Compose fixture directory is required")
	}
	operatorPath := filepath.Join(dir, "operator.key")
	operator, err := provider.ReadDataAuthorSigningKey(operatorPath)
	if err != nil {
		return err
	}
	defer clear(operator)
	roster, err := readComposeAuthorFile(filepath.Join(dir, "membership.json"), peerauth.MaxManifestBytes)
	if err != nil {
		return err
	}
	var envelope struct {
		Payload peerauth.Manifest `json:"payload"`
	}
	if err := json.Unmarshal(roster, &envelope); err != nil {
		return peerauth.ErrMembership
	}
	manifest, err := peerauth.VerifyManifest(roster, operator.Public().(ed25519.PublicKey), envelope.Payload.Domain)
	if err != nil || manifest.Version != 1 || manifest.CohortRevision != 1 || len(manifest.Members) != 3 ||
		manifest.Domain.AuthMode != "off" || manifest.Domain.NamespaceFormat != keyspace.Version {
		return errors.New("first start requires the original OFF Compose membership")
	}
	raw, err := readComposeAuthorFile(filepath.Join(dir, "fixture.json"), 1<<20)
	if err != nil {
		return err
	}
	var metadata fixture
	if err := json.Unmarshal(raw, &metadata); err != nil || len(metadata.Nodes) != len(manifest.Members) {
		return errors.New("invalid initial Compose workload inventory")
	}

	// Check the entire mounted profile before allowing the first mutable job.
	enrollments := make([]provider.DataAuthorEnrollment, len(metadata.Nodes))
	for i, node := range metadata.Nodes {
		service := fmt.Sprintf("lantern-%d", i)
		if err := checkComposeAuthorNode(dir, service, node, roster); err != nil {
			return err
		}
		raw, err := runComposeAuthor(ctx, dir, runner, service, "enrollment")
		if err != nil {
			return err
		}
		value := &enrollments[i]
		if err := json.Unmarshal(raw, value); err != nil {
			return fmt.Errorf("%s returned invalid enrollment JSON", service)
		}
		key, err := hex.DecodeString(value.PublicKey)
		if err != nil || len(key) != ed25519.PublicKeySize {
			return fmt.Errorf("%s enrollment has an invalid Ed25519 key", service)
		}
		member := slices.IndexFunc(manifest.Members, func(member peerauth.Member) bool {
			return member.Identity == node.Environment["LANTERN_PEER_WORKLOAD_ID"] && member.Origin == node.PeerOrigin
		})
		spki, err := x509.MarshalPKIXPublicKey(ed25519.PublicKey(key))
		if member < 0 || value.DomainSHA256 != fmt.Sprintf("%x", manifest.Domain.Digest()) ||
			value.RosterSHA256 != fmt.Sprintf("%x", historycoverage.RosterDigest(roster)) ||
			value.MemberID != fmt.Sprintf("%x", manifest.Members[member].ID) ||
			err != nil || sha256.Sum256(spki) != manifest.Members[member].SPKI {
			return fmt.Errorf("%s enrollment differs from its exact signed workload slot", service)
		}
	}

	plan := fixtureAuthorPlan{Domain: fmt.Sprintf("%x", manifest.Domain.Digest()), Donor: enrollments[0].MemberID, Format: "graph-only",
		Starts: manifest.IssuedAt, Ends: manifest.IssuedAt.Add(composeAuthorCoverage)}
	origins := make(map[hlc.NodeID]bool, len(enrollments))
	for i, enrollment := range enrollments {
		service := fmt.Sprintf("lantern-%d", i)
		raw, err := runComposeAuthor(ctx, dir, runner, service, "init", "--target", composeAuthorGraph,
			"--domain-sha256", enrollment.DomainSHA256, "--member-id", enrollment.MemberID, "--public-key", enrollment.PublicKey, "--json")
		if err != nil {
			return err
		}
		var result struct {
			Origin string `json:"origin"`
		}
		var origin hlc.NodeID
		if err := json.Unmarshal(raw, &result); err != nil || len(result.Origin) != hex.EncodedLen(len(origin)) {
			return fmt.Errorf("%s did not return a canonical Graph Origin", service)
		}
		if _, err := hex.Decode(origin[:], []byte(result.Origin)); err != nil ||
			hex.EncodeToString(origin[:]) != result.Origin || origin == (hlc.NodeID{}) || origins[origin] {
			return fmt.Errorf("%s did not initialize a distinct Graph Origin", service)
		}
		origins[origin] = true
		plan.Authors = append(plan.Authors, fixtureAuthorPlanSlot{Member: enrollment.MemberID, Origin: fmt.Sprintf("%x", origin), Key: enrollment.PublicKey})
	}
	return signComposeAuthorGenesis(ctx, dir, runner, operatorPath, plan, roster)
}

func checkComposeAuthorNode(dir, service string, node fixtureNode, roster []byte) error {
	mount := filepath.Join(dir, service)
	info, err := os.Lstat(mount)
	env := node.Environment
	mode := env["LANTERN_RECEIPT_MODE"]
	if err != nil || !info.IsDir() || node.Name != "node-"+service[len("lantern-"):] || node.StartupFile != "" || node.RestartPrepared ||
		env["LANTERN_AUTH_MODE"] != "off" || mode != "" && mode != "graph-only" || env["LANTERN_PEER_MEMBERSHIP_MODE"] != "fresh" ||
		env["LANTERN_PEER_WORKLOAD_ID"] != "spiffe://lantern.fixture/"+node.Name || node.PeerOrigin != "https://"+service+":6381" ||
		env["LANTERN_PEER_MEMBERSHIP_FILE"] != composeAuthorConfig+"membership.json" || env["LANTERN_DATA_DIR"] != composeAuthorGraph ||
		env[envconfig.DataAuthorCustodyFile.Key()] != composeAuthorCustody ||
		env[envconfig.DataAuthorGenesisCertificateFile.Key()] != composeAuthorConfig+composeAuthorCertificate ||
		env[envconfig.DataAuthorGenesisRosterFile.Key()] != composeAuthorConfig+composeAuthorRoster {
		return fmt.Errorf("%s is not an original OFF GraphOnly author workload", service)
	}
	expectedEnv, err := composeEnvFile(env)
	exportedEnv, readErr := readComposeAuthorFile(filepath.Join(dir, service+".env"), 64<<10)
	if err != nil || readErr != nil || !bytes.Equal(expectedEnv, exportedEnv) {
		return fmt.Errorf("%s exported environment differs from its original workload", service)
	}
	mounted, err := readComposeAuthorFile(filepath.Join(mount, "membership.json"), peerauth.MaxManifestBytes)
	if err != nil || !bytes.Equal(mounted, roster) {
		return fmt.Errorf("%s mounted membership differs from original signed roster", service)
	}
	for _, name := range []string{composeAuthorPlan, composeAuthorRoster, composeAuthorCertificate} {
		if _, err := os.Lstat(filepath.Join(mount, name)); !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%s already has a prepared author artifact", service)
		}
	}
	return nil
}

func signComposeAuthorGenesis(ctx context.Context, dir, runner, operatorPath string, plan fixtureAuthorPlan, roster []byte) error {
	planPath, err := writeJSON(dir, composeAuthorPlan, plan)
	if err != nil {
		return err
	}
	rosterPath, err := writeFile(dir, composeAuthorRoster, roster)
	if err != nil {
		return err
	}
	donor := filepath.Join(dir, "lantern-0")
	if err := copyMountedFixtureFile(planPath, filepath.Join(donor, composeAuthorPlan)); err != nil {
		return err
	}
	if err := copyMountedFixtureFile(rosterPath, filepath.Join(donor, composeAuthorRoster)); err != nil {
		return err
	}
	line, err := runComposeAuthor(ctx, dir, runner, "lantern-0", "propose-genesis", "--target", composeAuthorGraph,
		"--plan", composeAuthorConfig+composeAuthorPlan, "--roster", composeAuthorConfig+composeAuthorRoster, "--base64")
	if err != nil {
		return err
	}
	proposal, err := base64.StdEncoding.DecodeString(string(line))
	if err != nil || len(proposal) == 0 || len(proposal) > historycoverage.MaxCertificateBytes ||
		string(line) != base64.StdEncoding.EncodeToString(proposal)+"\n" {
		return errors.New("donor returned an invalid base64 genesis proposal")
	}
	proposalPath, err := writeFile(dir, composeAuthorProposal, proposal)
	if err != nil {
		return err
	}
	certificate, err := provider.SignDataAuthorGenesis(planPath, rosterPath, proposalPath, operatorPath)
	if err != nil {
		return err
	}
	certificatePath, err := writeFile(dir, composeAuthorCertificate, certificate)
	if err != nil {
		return err
	}
	for i := range len(plan.Authors) {
		mount := filepath.Join(dir, fmt.Sprintf("lantern-%d", i))
		if i != 0 {
			if err := copyMountedFixtureFile(rosterPath, filepath.Join(mount, composeAuthorRoster)); err != nil {
				return err
			}
		}
		if err := copyMountedFixtureFile(certificatePath, filepath.Join(mount, composeAuthorCertificate)); err != nil {
			return err
		}
	}
	return nil
}

func readComposeAuthorFile(path string, limit int64) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > limit {
		return nil, errors.New("Compose author input is missing or oversized")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err = errors.Join(err, f.Close()); err != nil || int64(len(raw)) > limit {
		return nil, errors.New("could not read bounded Compose author input")
	}
	return raw, nil
}

type composeAuthorOutput struct{ buffer bytes.Buffer }

func (b *composeAuthorOutput) Write(data []byte) (int, error) {
	if len(data) > base64.StdEncoding.EncodedLen(historycoverage.MaxCertificateBytes)+1-b.buffer.Len() {
		return 0, errors.New("oversized Compose author command output")
	}
	return b.buffer.Write(data)
}

func runComposeAuthor(ctx context.Context, dir, runner, service, operation string, args ...string) ([]byte, error) {
	step := service + "-author-" + operation
	log, err := privatefile.Create(filepath.Join(dir, step+".log"), os.O_WRONLY)
	if err != nil {
		return nil, err
	}
	var result composeAuthorOutput
	cmd := exec.CommandContext(ctx, runner, append([]string{service, "data-author", operation}, args...)...)
	cmd.Stdout, cmd.Stderr = &result, log
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 10 * time.Second
	if err := errors.Join(cmd.Run(), log.Close()); err != nil {
		return nil, fmt.Errorf("%s failed; retain its private initialization log: %w", step, err)
	}
	if result.buffer.Len() == 0 {
		return nil, fmt.Errorf("%s produced no output", step)
	}
	return result.buffer.Bytes(), nil
}
