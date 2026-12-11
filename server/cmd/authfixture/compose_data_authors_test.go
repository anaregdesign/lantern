package main

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/envconfig"
	"github.com/anaregdesign/lantern/server/internal/historycoverage"
	"github.com/anaregdesign/lantern/server/internal/security"
)

func TestComposeAuthorPreparationRunsRealStoppedDataCommands(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(root, "trust")
	metadata, err := generateTopology(directory, []int{16380, 16381, 16382}, []int{6381, 6382, 6383}, "off", "", true)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(metadata.dataOperator)
	if err := exportComposeFixture(&metadata, directory); err != nil {
		t.Fatal(err)
	}
	runner := newComposeAuthorTestRunner(t, root)
	if err := prepareComposeDataAuthors(t.Context(), directory, runner); err != nil {
		logs, _ := filepath.Glob(filepath.Join(directory, "lantern-*-author-*.log"))
		for _, path := range logs {
			raw, _ := os.ReadFile(path)
			t.Logf("%s: %s", filepath.Base(path), raw)
		}
		t.Fatal(err)
	}
	roster, err := os.ReadFile(filepath.Join(directory, composeAuthorRoster))
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := os.ReadFile(filepath.Join(directory, composeAuthorCertificate))
	if err != nil {
		t.Fatal(err)
	}
	signed, err := historycoverage.CheckGenesisArtifact(certificate, metadata.dataMembership.Domain,
		metadata.dataOperator.Public().(ed25519.PublicKey), roster, pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1, historycoverage.ReceiptEpochPolicy{})
	if err != nil || len(signed.Authors) != 3 ||
		signed.Ends != metadata.dataMembership.IssuedAt.Add(composeAuthorCoverage).UnixNano() ||
		signed.Ends <= metadata.dataMembership.ExpiresAt.UnixNano() {
		t.Fatal("missing three-member signed empty genesis", err)
	}
	for i := range metadata.Nodes {
		service := fmt.Sprintf("lantern-%d", i)
		graph := filepath.Join(root, "graph-"+service, "graph")
		custody := filepath.Join(root, "author-"+service, "custody.json")
		state, _, _, err := fixtureInitializedAuthor(t.Context(), graph, custody, nil)
		if err != nil || !slices.ContainsFunc(signed.Authors, func(author historycoverage.Author) bool {
			return author.Binding.Origin == state.Origin && author.Binding.Key == state.Key && author.Binding.Member == state.Member
		}) {
			t.Fatal("signed membership differs from the actual stopped Graph and custody", service, err)
		}
		mounted := filepath.Join(directory, service)
		for name, expected := range map[string][]byte{composeAuthorRoster: roster, composeAuthorCertificate: certificate} {
			observed, err := os.ReadFile(filepath.Join(mounted, name))
			if err != nil || !bytes.Equal(observed, expected) {
				t.Fatal("published workload got different first-start bytes", service, name, err)
			}
		}
		if _, err := os.Lstat(filepath.Join(mounted, "operator.key")); !os.IsNotExist(err) {
			t.Fatal("workload mount contains operator custody", service, err)
		}
	}
	if err := prepareComposeDataAuthors(t.Context(), directory, runner); err == nil {
		t.Fatal("already-prepared Compose fixture was accepted again")
	}
}

func TestComposeReceiptAuthorPreparationUsesStoppedNativeProfile(t *testing.T) {
	if !security.NativeWorkloadTimeTarget() {
		t.Skip("controlled OIDC Receipt preparation requires an eligible native target")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "trust")
	metadata, err := generateTopology(dir, []int{16380, 16381, 16382}, []int{6381, 6382, 6383}, "oidc", "", true)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(metadata.dataOperator)
	// Retain the Compose service addresses and configure the real stopped
	// command for this host. The test runner maps the container paths below.
	metadata.compose = false
	if err := addFixtureReceipts(&metadata, dir); err != nil {
		t.Fatal(err)
	}
	if err := provisionFixtureAuthority(t.Context(), &metadata, dir, ""); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LANTERN_BENCH_RECEIPT_RETENTION", "90m")
	t.Setenv("LANTERN_BENCH_RECEIPT_MAX_ENTRIES", "31")
	t.Setenv("LANTERN_BENCH_RECEIPT_MAX_BYTES", "6291456")
	if err := exportComposeFixture(&metadata, dir); err != nil {
		t.Fatal(err)
	}
	runner := newComposeAuthorTestRunner(t, root)
	for i, node := range metadata.Nodes {
		env := node.Environment
		if env["LANTERN_RECEIPT_MODE"] != "restart" || env["LANTERN_NODE_ID"] != "" || env["LANTERN_RECEIPT_RETENTION"] != "90m" ||
			env["LANTERN_RECEIPT_MAX_ENTRIES"] != "31" || env["LANTERN_RECEIPT_MAX_BYTES"] != "6291456" {
			t.Fatal("Compose did not export the exact requested Receipt policy and restart profile")
		}
		service := fmt.Sprintf("lantern-%d", i)
		init := exec.CommandContext(t.Context(), runner, service, "init-security", "--data-author")
		if raw, err := init.CombinedOutput(); err != nil {
			t.Fatalf("explicit Receipt author initialization on %s: %v\n%s", service, err, raw)
		}
	}
	if err := prepareComposeDataAuthors(t.Context(), dir, runner); err != nil {
		logs, _ := filepath.Glob(filepath.Join(dir, "lantern-*-author-*.log"))
		for _, path := range logs {
			raw, _ := os.ReadFile(path)
			t.Logf("%s: %s", filepath.Base(path), raw)
		}
		t.Fatal(err)
	}
	_, policy, err := composeReceiptPlan(metadata.Nodes[0].Environment)
	if err != nil {
		t.Fatal(err)
	}
	roster, err := os.ReadFile(filepath.Join(dir, composeAuthorRoster))
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := os.ReadFile(filepath.Join(dir, composeAuthorCertificate))
	if err != nil {
		t.Fatal(err)
	}
	signed, err := historycoverage.CheckGenesisArtifact(certificate, metadata.dataMembership.Domain,
		metadata.dataOperator.Public().(ed25519.PublicKey), roster, pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT, policy)
	if err != nil || len(signed.Authors) != 3 {
		t.Fatal("missing signed genesis for the actual stopped Receipt policy", err)
	}
	for i := range metadata.Nodes {
		service := fmt.Sprintf("lantern-%d", i)
		state, _, storedPolicy, err := fixtureInitializedAuthor(t.Context(), filepath.Join(root, "graph-"+service, "graph"),
			filepath.Join(root, "author-"+service, "custody.json"), nil)
		if err != nil || storedPolicy != policy || !slices.ContainsFunc(signed.Authors, func(author historycoverage.Author) bool {
			return author.Binding.Origin == state.Origin && author.Binding.Member == state.Member && author.Binding.Key == state.Key
		}) {
			t.Fatal("certificate did not bind exact stopped Receipt enrollment", service, err)
		}
		mounted := filepath.Join(dir, service)
		for name, expected := range map[string][]byte{composeAuthorRoster: roster, composeAuthorCertificate: certificate} {
			observed, err := os.ReadFile(filepath.Join(mounted, name))
			if err != nil || !bytes.Equal(observed, expected) {
				t.Fatal("workload mounted different first-start bytes", service, name, err)
			}
		}
	}
}

func newComposeAuthorTestRunner(t *testing.T, root string) string {
	t.Helper()
	t.Setenv("COMPOSE_AUTHOR_TEST_SERVER", fixtureServerBinary(t))
	testBinary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("COMPOSE_AUTHOR_TEST_BINARY", testBinary)
	t.Setenv("COMPOSE_AUTHOR_TEST_ROOT", root)
	runner := filepath.Join(root, "runner")
	const script = "#!/bin/sh\nexec \"$COMPOSE_AUTHOR_TEST_BINARY\" -test.run '^TestComposeAuthorRunnerProcess$' -- \"$@\"\n"
	if err := os.WriteFile(runner, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		service := fmt.Sprintf("lantern-%d", i)
		for _, volume := range []string{"graph-" + service, "author-" + service, "snapshot-" + service} {
			if err := os.Mkdir(filepath.Join(root, volume), 0700); err != nil {
				t.Fatal(err)
			}
		}
	}
	return runner
}

func TestComposeAuthorRunnerProcess(t *testing.T) {
	at := slices.Index(os.Args, "--")
	if at < 0 {
		return
	}
	args := os.Args[at+1:]
	initializingSecurity := len(args) == 3 && args[1] == "init-security" && args[2] == "--data-author"
	if !initializingSecurity && (len(args) < 3 || args[1] != "data-author" || !slices.Contains([]string{"enrollment", "init", "status", "propose-genesis"}, args[2])) {
		t.Fatal("unexpected real Server runner command", args)
	}
	service := args[0]
	i, err := strconv.Atoi(strings.TrimPrefix(service, "lantern-"))
	if err != nil || i < 0 || i >= 3 || service != fmt.Sprintf("lantern-%d", i) {
		t.Fatal("unexpected Compose runner service", service)
	}
	root := os.Getenv("COMPOSE_AUTHOR_TEST_ROOT")
	dir := filepath.Join(root, "trust")
	raw, err := os.ReadFile(filepath.Join(dir, "fixture.json"))
	if err != nil {
		t.Fatal(err)
	}
	var metadata fixture
	if err := json.Unmarshal(raw, &metadata); err != nil {
		t.Fatal(err)
	}
	rewrite := func(value string) string {
		if name, ok := strings.CutPrefix(value, composeAuthorConfig); ok {
			return filepath.Join(dir, service, name)
		}
		if name, ok := strings.CutPrefix(value, "/state/"); ok {
			return filepath.Join(root, "graph-"+service, name)
		}
		if value == composeAuthorCustody {
			return filepath.Join(root, "author-"+service, "custody.json")
		}
		if value == composeGraphSnapshotSpoolDirectory {
			return filepath.Join(root, "snapshot-"+service)
		}
		return value
	}
	node := metadata.Nodes[i]
	if initializingSecurity {
		delete(node.Environment, envconfig.DataAuthorGenesisCertificateFile.Key())
		delete(node.Environment, envconfig.DataAuthorGenesisRosterFile.Key())
	}
	for key, value := range node.Environment {
		node.Environment[key] = rewrite(value)
	}
	for i := range args {
		args[i] = rewrite(args[i])
	}
	env, err := fixtureEnvironment(node, nil)
	if err != nil {
		t.Fatal(err)
	}
	server := exec.CommandContext(t.Context(), os.Getenv("COMPOSE_AUTHOR_TEST_SERVER"), args[1:]...)
	server.Env, server.Stdout, server.Stderr = env, os.Stdout, os.Stderr
	if err := server.Run(); err != nil {
		t.Fatal(err)
	}
	// The wrapper stdout is the command's protocol rather than Go test output.
	os.Exit(0)
}
