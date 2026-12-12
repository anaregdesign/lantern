package integration_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
	"github.com/anaregdesign/lantern/server/provider"
	"github.com/anaregdesign/lantern/server/service"
)

const currentControlledReceiptCohortEnv = "LANTERN_CURRENT_CONTROLLED_RECEIPT_COHORT"

type currentReceiptCohort struct {
	binary, operatorFile string
	certificate, roster  string
	digest, rosterDigest [32]byte
	nodes                [3]currentReceiptNode
}

type currentReceiptNode struct {
	env          []string
	graph        string
	origin       [16]byte
	receiptEpoch []byte
	policy       []byte
}

func newCurrentReceiptCohort(t *testing.T) *currentReceiptCohort {
	t.Helper()
	operator, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal("canonical offline fixture directory", err)
	}
	binary := filepath.Join(t.TempDir(), "lantern-server")
	build := exec.CommandContext(t.Context(), "go", "build", "-o", binary, "./server/cmd")
	build.Dir = filepath.Join("..", "..")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build stopped author command: %v\n%s", err, out)
	}
	return &currentReceiptCohort{binary: binary, operatorFile: filepath.Join(operator, "data-signing-key.pem")}
}

func (c *currentReceiptCohort) initializationConfig(t *testing.T, dir string, id int, securityJSON []byte) provider.SecurityConfig {
	t.Helper()
	node := &c.nodes[id-1]
	node.graph = filepath.Join(dir, fmt.Sprintf("graph-%d", id))
	// Keep security, graph, and independently bound author journals in separate
	// locations. The data operator key only lives in its separate offline fixture.
	policy := durableReceiptWireConfig("", [16]byte{}).Receipt
	node.receiptEpoch = policy.Epoch[:]
	settings := []string{
		"LANTERN_AUTH_MODE=oidc", "LANTERN_SECURITY_CONFIG_JSON=" + string(securityJSON),
		"LANTERN_DATA_DIR=" + node.graph,
		fmt.Sprintf("LANTERN_DATA_AUTHOR_CUSTODY_FILE=%s", filepath.Join(dir, fmt.Sprintf("author-%d.json", id))),
		"LANTERN_RECEIPT_MODE=restart", "LANTERN_RECEIPT_RETENTION=" + policy.Retention.String(),
		fmt.Sprintf("LANTERN_RECEIPT_EPOCH=%x", policy.Epoch),
		fmt.Sprintf("LANTERN_RECEIPT_MAX_ENTRIES=%d", policy.MaxEntries),
		fmt.Sprintf("LANTERN_RECEIPT_MAX_BYTES=%d", policy.MaxBytes),
		"LANTERN_DEFAULT_TTL_SECONDS=3600", "LANTERN_BACKUP_RESTORE_ON_START=false",
	}
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(key, "LANTERN_") {
			continue
		}
		node.env = append(node.env, entry)
	}
	node.env = append(node.env, settings...)
	cfg, err := provider.LoadSecurityConfig(node.env)
	if err != nil {
		t.Fatal("load exact stopped Receipt cohort input", id, err)
	}
	return cfg
}

func (c *currentReceiptCohort) startupConfig(t *testing.T, id int) *provider.Config {
	t.Helper()
	environment := append([]string{}, c.nodes[id-1].env...)
	if c.certificate != "" {
		environment = append(environment, "LANTERN_DATA_AUTHOR_GENESIS_CERTIFICATE_FILE="+c.certificate,
			"LANTERN_DATA_AUTHOR_GENESIS_ROSTER_FILE="+c.roster)
	}
	config, err := provider.NewConfig(environment)
	if err != nil {
		t.Fatal("load native Receipt cohort serving input", id, err)
	}
	return config
}

func (c *currentReceiptCohort) dataAuthor(t *testing.T, env []string, operation string, args ...string) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, c.binary, append([]string{"data-author", operation}, args...)...)
	command.Env = env
	out, err := command.Output()
	if err != nil {
		var exited *exec.ExitError
		if errors.As(err, &exited) {
			t.Fatalf("stopped data-author %s: %v\n%s", operation, err, exited.Stderr)
		}
		t.Fatalf("stopped data-author %s: %v", operation, err)
	}
	return out
}

func (c *currentReceiptCohort) signGenesis(t *testing.T) {
	t.Helper()
	type author struct {
		Member string `json:"member_id"`
		Origin string `json:"origin"`
		Key    string `json:"public_key"`
	}
	var plan struct {
		Domain  string                         `json:"domain_sha256"`
		Donor   string                         `json:"donor_member_id"`
		Format  string                         `json:"format"`
		Receipt provider.DataAuthorReceiptPlan `json:"receipt"`
		Starts  time.Time                      `json:"starts"`
		Ends    time.Time                      `json:"ends"`
		Authors []author                       `json:"authors"`
	}
	var roster []byte
	for i := range c.nodes {
		node := &c.nodes[i]
		config := c.startupConfig(t, i+1)
		peer := provider.NewPeerPlaneConfig(config)
		enrollment, err := provider.ReadDataAuthorEnrollment(peer)
		if err != nil {
			t.Fatal("read stopped data author enrollment", i+1, err)
		}
		raw, err := os.ReadFile(peer.Identity.ManifestFile)
		if err != nil || fmt.Sprintf("%x", sha256.Sum256(raw)) != enrollment.RosterSHA256 {
			t.Fatal("data roster changed during stopped enrollment", i+1, err)
		}
		var stopped struct {
			Domain        string `json:"domain_sha256"`
			Member        string `json:"member_id"`
			Key           string `json:"public_key"`
			Origin        string `json:"origin"`
			Phase         string `json:"phase"`
			Epoch         uint64 `json:"epoch"`
			Pending       bool   `json:"pending_publication"`
			Format        string `json:"format"`
			ReceiptEpoch  string `json:"receipt_epoch"`
			ReceiptPolicy string `json:"receipt_policy_sha256"`
		}
		status := c.dataAuthor(t, node.env, "status", "--target", node.graph, "--json")
		if err := json.Unmarshal(status, &stopped); err != nil {
			t.Fatal("decode stopped native Receipt author status", i+1, err)
		}
		n, originErr := hex.Decode(node.origin[:], []byte(stopped.Origin))
		policy, policyErr := hex.DecodeString(stopped.ReceiptPolicy)
		if stopped.Phase != "unenrolled" || stopped.Epoch != 0 || stopped.Pending || stopped.Format != "receipt" ||
			stopped.Domain != enrollment.DomainSHA256 || stopped.Member != enrollment.MemberID || stopped.Key != enrollment.PublicKey ||
			originErr != nil || n != len(node.origin) || node.origin == [16]byte{} || stopped.ReceiptEpoch != hex.EncodeToString(node.receiptEpoch) ||
			policyErr != nil || len(policy) != 32 {
			t.Fatal("expected exact stopped native Receipt author", i+1)
		}
		node.policy = policy
		if i == 0 {
			var signed struct {
				Payload struct {
					IssuedAt  time.Time `json:"issued_at"`
					ExpiresAt time.Time `json:"expires_at"`
				} `json:"payload"`
			}
			if err := json.Unmarshal(raw, &signed); err != nil || !signed.Payload.IssuedAt.Before(signed.Payload.ExpiresAt) {
				t.Fatal("signed data membership interval", err)
			}
			roster = raw
			plan.Domain, plan.Donor, plan.Format = enrollment.DomainSHA256, enrollment.MemberID, "receipt"
			plan.Starts, plan.Ends = signed.Payload.IssuedAt, signed.Payload.ExpiresAt
			plan.Receipt = provider.DataAuthorReceiptPlan{Epoch: stopped.ReceiptEpoch, Retention: config.Receipts.Retention.String(),
				MaxEntries: config.Receipts.MaxEntries, MaxBytes: config.Receipts.MaxBytes}
		} else if !bytes.Equal(roster, raw) || enrollment.DomainSHA256 != plan.Domain ||
			stopped.ReceiptEpoch != plan.Receipt.Epoch || !bytes.Equal(policy, c.nodes[0].policy) {
			t.Fatal("data authors disagree on the initial signed roster or Receipt policy", i+1)
		}
		plan.Authors = append(plan.Authors, author{Member: enrollment.MemberID, Origin: stopped.Origin, Key: enrollment.PublicKey})
	}
	write := func(name string, raw []byte) string {
		t.Helper()
		path := filepath.Join(filepath.Dir(c.operatorFile), name)
		if err := createPrivateTestFile(path, raw); err != nil {
			t.Fatal("store offline data author artifact", err)
		}
		return path
	}
	planRaw, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	planFile, rosterFile := write("data-plan.json", planRaw), write("data-roster.json", roster)
	donor := c.nodes[0]
	proposal := c.dataAuthor(t, donor.env, "propose-genesis", "--target", donor.graph, "--plan", planFile, "--roster", rosterFile)
	issuance := filepath.Join(filepath.Dir(c.operatorFile), "receipt-issuance")
	if err := os.Mkdir(issuance, 0700); err != nil {
		t.Fatal("create independent Receipt issuance directory", err)
	}
	signed, err := provider.SignDataAuthorGenesis(planFile, rosterFile, write("data-proposal.bin", proposal), c.operatorFile, issuance)
	if err != nil {
		t.Fatal("sign the reviewed stopped Receipt genesis", err)
	}
	c.certificate, c.roster = write("data-certificate.bin", signed), rosterFile
	c.digest, c.rosterDigest = sha256.Sum256(signed), sha256.Sum256(roster)
	if err := os.Remove(c.operatorFile); err != nil {
		t.Fatal("retire fixture operator signing key before serving", err)
	}
}

func (c *currentReceiptCohort) confirmServing(t *testing.T, ctx context.Context, transport *http.Client, servers []*httptest.Server, data map[int]*service.ServingRuntime, token string) {
	t.Helper()
	if len(servers) != len(c.nodes) || len(data) != len(c.nodes) {
		t.Fatal("expected the one configured Receipt cohort")
	}
	origins := make(map[[16]byte]bool, len(c.nodes))
	for i, node := range c.nodes {
		id := i + 1
		owner := data[id]
		if owner == nil || owner.NodeID() != node.origin || origins[node.origin] || !owner.ReceiptsEnabled() {
			t.Fatal("serving Receipt author differs from stopped enrollment", id)
		}
		origins[node.origin] = true
		coverage := owner.LiveSnapshotCoverage()
		_, _, receipts, native := owner.Replication().CountedResumeProfile()
		if coverage == nil || coverage.Epoch() != 1 || coverage.Digest() != c.digest ||
			coverage.ActiveRosterDigest() != c.rosterDigest || !native || !receipts {
			t.Fatal("serving Receipt author lacks the shared native genesis", id)
		}
		cut := coverage.Cut()
		if coverage.Transition().PreviousEpoch != 0 || cut.Format != pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT ||
			cut.Generation != 1 || cut.Revision != 1 || cut.LocalSeq != 0 {
			t.Fatal("serving Receipt author lacks the exact empty genesis cut", id)
		}
		waitCurrentReceiptHealth(t, ctx, transport, servers[i].URL)
		public := graphv1connect.NewLanternServiceClient(transport, servers[i].URL)
		capability, err := public.GetReceiptCapability(ctx, securityWireRequest(token, &pb.GetReceiptCapabilityRequest{}))
		if err != nil || !capability.Msg.GetEnabled() ||
			!bytes.Equal(capability.Msg.GetEndpoint().GetNodeId(), node.origin[:]) ||
			!bytes.Equal(capability.Msg.GetPolicy().GetDeploymentEpoch(), node.receiptEpoch) ||
			!bytes.Equal(capability.Msg.GetPolicy().GetFingerprint(), node.policy) {
			t.Fatal("public native Receipt capability differs from the exact cohort", id, err)
		}
		t.Logf("current_data_author node=%d origin=%x certificate=%x roster=%x receipt_epoch=%x receipt_policy=%x", id,
			node.origin, coverage.Digest(), coverage.ActiveRosterDigest(), capability.Msg.GetPolicy().GetDeploymentEpoch(), capability.Msg.GetPolicy().GetFingerprint())
	}
}

func waitCurrentReceiptHealth(t *testing.T, ctx context.Context, transport *http.Client, endpoint string) {
	t.Helper()
	for {
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint+"/grpc.health.v1.Health/Check", strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Connect-Protocol-Version", "1")
		if response, err := transport.Do(request); err == nil {
			var health struct{ Status string }
			decodeErr := json.NewDecoder(response.Body).Decode(&health)
			_ = response.Body.Close()
			if response.StatusCode == http.StatusOK && decodeErr == nil && (health.Status == "SERVING" || health.Status == "SERVING_STATUS_SERVING") {
				return
			}
		}
		select {
		case <-ctx.Done():
			t.Fatal("native public Health did not reach SERVING", ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
}
