package main

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/server/internal/envconfig"
	"github.com/anaregdesign/lantern/server/internal/security"
)

func TestFixtureDataAuthorBootstrapAdoptsProvisionedOIDC(t *testing.T) {
	if !security.NativeWorkloadTimeTarget() {
		t.Skip("requires controlled native workload time")
	}
	binary := fixtureServerBinary(t)
	for _, profile := range []struct {
		nodes   int
		receipt bool
	}{{nodes: 1}, {nodes: 3, receipt: true}} {
		t.Run(fmt.Sprintf("members_%d", profile.nodes), func(t *testing.T) {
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
			children := make([]*fixtureProcess, len(result.Nodes))
			for i, node := range result.Nodes {
				if !filepath.IsAbs(node.Environment[envconfig.DataAuthorCustodyFile.Key()]) ||
					profile.receipt && node.Environment["LANTERN_RECEIPT_MODE"] != "restart" {
					t.Fatal("initialized native author profile lost custody or receipt continuity")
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
		})
	}
}
