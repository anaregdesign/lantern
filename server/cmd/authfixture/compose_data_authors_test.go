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
	"github.com/anaregdesign/lantern/server/internal/historycoverage"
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
	binary := fixtureServerBinary(t)
	testBinary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("COMPOSE_AUTHOR_TEST_SERVER", binary)
	t.Setenv("COMPOSE_AUTHOR_TEST_BINARY", testBinary)
	t.Setenv("COMPOSE_AUTHOR_TEST_ROOT", root)
	runner := filepath.Join(root, "runner")
	const script = "#!/bin/sh\nexec \"$COMPOSE_AUTHOR_TEST_BINARY\" -test.run '^TestComposeAuthorRunnerProcess$' -- \"$@\"\n"
	if err := os.WriteFile(runner, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	for i := range metadata.Nodes {
		service := fmt.Sprintf("lantern-%d", i)
		for _, volume := range []string{"graph-" + service, "author-" + service, "snapshot-" + service} {
			if err := os.Mkdir(filepath.Join(root, volume), 0700); err != nil {
				t.Fatal(err)
			}
		}
	}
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
		metadata.dataOperator.Public().(ed25519.PublicKey), roster, pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1, [32]byte{})
	if err != nil || len(signed.Authors) != 3 ||
		signed.Ends != metadata.dataMembership.IssuedAt.Add(composeAuthorCoverage).UnixNano() ||
		signed.Ends <= metadata.dataMembership.ExpiresAt.UnixNano() {
		t.Fatal("missing three-member signed empty genesis", err)
	}
	for i := range metadata.Nodes {
		service := fmt.Sprintf("lantern-%d", i)
		graph := filepath.Join(root, "graph-"+service, "graph")
		custody := filepath.Join(root, "author-"+service, "custody.json")
		state, _, _, err := fixtureInitializedAuthor(t.Context(), graph, custody)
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

func TestComposeAuthorRunnerProcess(t *testing.T) {
	at := slices.Index(os.Args, "--")
	if at < 0 {
		return
	}
	args := os.Args[at+1:]
	if len(args) < 3 || args[1] != "data-author" || !slices.Contains([]string{"enrollment", "init", "propose-genesis"}, args[2]) {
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
