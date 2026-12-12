package main

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/envconfig"
	"github.com/anaregdesign/lantern/server/internal/historycoverage"
	"github.com/anaregdesign/lantern/server/internal/security"
)

func TestFixturePreparesOFFReceiptAuthorStartup(t *testing.T) {
	if !security.NativeWorkloadTimeTarget() {
		t.Skip("requires controlled native workload time")
	}
	binary := fixtureServerBinary(t)
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	directory := filepath.Join(t.TempDir(), "trust")
	launches, public, peer, err := reserveFixtureCohort(ctx, binary, directory, 3, true, 45*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer closeFixtureLaunches(launches)
	f, err := generate(directory, public, peer, "off", "")
	if err != nil {
		t.Fatal(err)
	}
	operator := f.dataOperator.Public().(ed25519.PublicKey)
	if err := addFixtureOFFAuthorReceipts(&f); err != nil {
		t.Fatal(err)
	}
	if err := initializeFixtureDataAuthors(ctx, &f, binary, directory, nil, true); err != nil {
		for _, node := range f.Nodes {
			raw, _ := os.ReadFile(filepath.Join(directory, node.Name+"-author-init-stderr.log"))
			if len(raw) != 0 {
				t.Logf("%s initializer: %s", node.Name, raw)
			}
		}
		t.Fatal(err)
	}
	if len(f.dataOperator) != 0 {
		t.Fatal("the fixture retained its offline operator signing key")
	}
	var selected historycoverage.ReceiptEpochPolicy
	origins := make(map[hlc.NodeID]bool, len(f.Nodes))
	for _, node := range f.Nodes {
		env := node.Environment
		if env[envconfig.AuthMode.Key()] != "off" || env[envconfig.ReceiptMode.Key()] != "restart" {
			t.Fatal("a node retained a different startup profile")
		}
		raw, err := os.ReadFile(filepath.Join(directory, node.Name+"-author-init.log"))
		if err != nil {
			t.Fatal(err)
		}
		var observed fixtureAuthorReceiptInit
		if err := json.Unmarshal(raw, &observed); err != nil || observed.Kind != "receipt_init_time" || !observed.Counters.terminal() {
			t.Fatalf("%s retained invalid time observation: %v", node.Name, err)
		}
		identity, format, policy, err := fixtureInitializedAuthor(ctx, env[envconfig.DataDir.Key()], env[envconfig.DataAuthorCustodyFile.Key()], &observed)
		if err != nil || format != pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT || origins[identity.Origin] {
			t.Fatalf("%s has an invalid stopped Receipt cut: %v", node.Name, err)
		}
		origins[identity.Origin] = true
		if selected == (historycoverage.ReceiptEpochPolicy{}) {
			selected = policy
		}
		if policy != selected || fmt.Sprintf("%x", policy.Epoch) != env[envconfig.ReceiptEpoch.Key()] {
			t.Fatalf("%s differs from the shared Receipt profile", node.Name)
		}
		certificate, err := os.ReadFile(env[envconfig.DataAuthorGenesisCertificateFile.Key()])
		if err != nil {
			t.Fatal(err)
		}
		roster, err := os.ReadFile(env[envconfig.DataAuthorGenesisRosterFile.Key()])
		if err != nil {
			t.Fatal(err)
		}
		verified, err := historycoverage.CheckGenesisArtifact(certificate, f.dataMembership.Domain, operator, roster, format, selected)
		if err != nil || len(verified.Authors) != 3 {
			t.Fatalf("%s has no exact three-member Receipt genesis: %v", node.Name, err)
		}
	}
	var workers sync.WaitGroup
	var launchErr [3]error
	var children [3]*fixtureProcess
	for i, node := range f.Nodes {
		node.Environment["LANTERN_DRAIN_DELAY_SECONDS"] = "0"
		node.Environment["LANTERN_BACKUP_ENABLED"] = "false"
		node.Environment["LANTERN_BACKUP_RESTORE_ON_START"] = "false"
		environment, err := fixtureEnvironment(node, nil)
		if err != nil {
			t.Fatal(err)
		}
		children[i] = launches[i].process
		workers.Go(func() { launchErr[i] = launches[i].configure(ctx, environment) })
	}
	workers.Wait()
	for i, err := range launchErr {
		if err != nil {
			log, readErr := os.ReadFile(children[i].log.Name())
			t.Errorf("%s failed App construction: %v\nchild log (%v):\n%s", f.Nodes[i].Name, err, readErr, log)
		}
	}
	if t.Failed() {
		return
	}
	if err := waitFixtureReady(ctx, f, children[:]); err != nil {
		t.Fatal(err)
	}
}

func TestFixtureDataAuthorBootstrapAdoptsProvisionedOIDC(t *testing.T) {
	if !security.NativeWorkloadTimeTarget() {
		t.Skip("requires controlled native workload time")
	}
	binary := fixtureServerBinary(t)
	for _, profile := range []struct {
		nodes   int
		receipt bool
	}{{nodes: 1}, {nodes: 3}, {nodes: 3, receipt: true}} {
		t.Run(fmt.Sprintf("members_%d_receipt_%t", profile.nodes, profile.receipt), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
			defer cancel()
			directory := filepath.Join(t.TempDir(), "trust")
			launches, public, peer, err := reserveFixtureCohort(ctx, binary, directory, profile.nodes, true, 45*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer closeFixtureLaunches(launches)
			result, err := generate(directory, public, peer, "oidc", "")
			if err != nil {
				t.Fatal(err)
			}
			result.launches = launches
			result.qualifyGraphOnly = profile.nodes == 3 && !profile.receipt
			if profile.receipt {
				if err := addFixtureReceipts(&result, directory); err != nil {
					t.Fatal(err)
				}
			}
			if err := provisionFixtureAuthority(ctx, &result, directory, ""); err != nil {
				t.Fatal(err)
			}
			if err := initializeFixtureNodes(ctx, &result, binary, directory, nil); err != nil {
				t.Fatal(err)
			}
			if len(result.dataOperator) != 0 {
				t.Fatal("the author bootstrap left the offline operator signer in the fixture's serving state")
			}
			graphOnlyProof := result.qualifyGraphOnly
			if (result.graphOnlyGenesis != nil) != graphOnlyProof {
				t.Fatal("three-member OIDC GraphOnly did not defer signed genesis to its Apps")
			}
			children := make([]*fixtureProcess, len(result.Nodes))
			for i, node := range result.Nodes {
				if !filepath.IsAbs(node.Environment[envconfig.DataAuthorCustodyFile.Key()]) ||
					profile.receipt && node.Environment["LANTERN_RECEIPT_MODE"] != "restart" {
					t.Fatal("initialized native author profile lost custody or receipt continuity")
				}
				if graphOnlyProof {
					if _, err := os.Stat(filepath.Join(directory, node.Name+"-author-select.log")); !os.IsNotExist(err) {
						t.Fatalf("%s constructed a separate stopped selection owner: %v", node.Name, err)
					}
					identity, format, _, err := fixtureInitializedAuthor(ctx, node.Environment[envconfig.DataDir.Key()], node.Environment[envconfig.DataAuthorCustodyFile.Key()], nil)
					if err != nil || format != pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1 || fmt.Sprintf("%x", identity.Origin) != result.graphOnlyGenesis.origins[i] {
						t.Fatalf("%s GraphOnly preparation did not retain its distinct unselected Graph: %v", node.Name, err)
					}
				}
				environment, err := fixtureEnvironment(node, nil)
				if err != nil {
					t.Fatal(err)
				}
				if err := launches[i].configure(ctx, environment); err != nil {
					t.Fatal(err)
				}
				children[i] = launches[i].process
			}
			if err := waitFixtureReady(ctx, result, children); err != nil {
				t.Fatal(err)
			}
			if graphOnlyProof {
				proof, err := proveOIDCGraphOnlyFixture(ctx, result)
				if err != nil || !proof.GraphReplicated || !proof.PublicReceiptDisabled || proof.Origins != result.graphOnlyGenesis.origins || proof.SnapshotFormat != pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1.String() {
					t.Fatalf("missing public and private GraphOnly evidence: %+v, %v", proof, err)
				}
			}
		})
	}
}
