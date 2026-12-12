package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

type fixtureGraphOnlyPreparation struct {
	CertificateSHA256 string    `json:"author_genesis_certificate_sha256"`
	RosterSHA256      string    `json:"author_genesis_roster_sha256"`
	Origins           [3]string `json:"graph_origins"`
}

type graphOnlyPreparationRequest struct {
	directory, binary, exporter  string
	mode, publicPorts, peerPorts string
	timeout                      time.Duration
}

func (f fixture) hasGraphOnlyLaunchPlan() bool {
	if len(f.Nodes) != 3 {
		return false
	}
	if f.prepareGraphOnly {
		return len(f.launches) == 0
	}
	return len(f.launches) == 3
}

func runOIDCGraphOnlyPreparation(request graphOnlyPreparationRequest, flags *flag.FlagSet, output io.Writer) error {
	valid := flags.NArg() == 0 && request.mode == "oidc" && filepath.IsAbs(request.directory) &&
		filepath.IsAbs(request.binary) && filepath.IsAbs(request.exporter) &&
		request.timeout >= time.Second && request.timeout <= 5*time.Minute
	flags.Visit(func(value *flag.Flag) {
		switch value.Name {
		case "qualify-oidc-graph-only", "prepare-data-author-startup", "directory", "mode", "public-ports", "peer-ports", "authority-provisioner", "ready-timeout":
		default:
			valid = false
		}
	})
	public, publicErr := ports(request.publicPorts)
	peer, peerErr := ports(request.peerPorts)
	if !valid || publicErr != nil || peerErr != nil || len(public) != 3 || len(peer) != 3 {
		return errors.New("three externally reserved OIDC GraphOnly port pairs, absolute Server and exporter paths, and a new private directory required")
	}
	for _, port := range public {
		for _, privatePort := range peer {
			if port == privatePort {
				return errors.New("public and private reservations must be distinct")
			}
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, request.timeout)
	defer cancel()
	result, err := generate(request.directory, public, peer, request.mode, "")
	if err != nil {
		return err
	}
	defer func() { clear(result.dataOperator) }()
	result.qualifyGraphOnly, result.prepareGraphOnly = true, true
	for _, node := range result.Nodes {
		node.Environment["LANTERN_DRAIN_DELAY_SECONDS"] = "0"
	}
	if err := provisionFixtureAuthority(ctx, &result, request.directory, request.exporter); err != nil {
		return err
	}
	if err := initializeFixtureNodes(ctx, &result, request.binary, request.directory, nil); err != nil {
		return err
	}
	genesis := result.graphOnlyGenesis
	if genesis == nil {
		return errors.New("signed GraphOnly preparation missing")
	}
	result.GraphOnlyPreparation = &fixtureGraphOnlyPreparation{
		CertificateSHA256: hex.EncodeToString(genesis.certificateSHA256[:]),
		RosterSHA256:      hex.EncodeToString(genesis.rosterSHA256[:]),
		Origins:           genesis.origins,
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return json.NewEncoder(output).Encode(result)
}

func initializePreparedGraphOnlySecurity(ctx context.Context, f *fixture, binary, dir string) error {
	// Independent security state and listeners permit one stopped initializer per
	// node to run in parallel. Join all children before signing the donor proposal.
	var workers sync.WaitGroup
	var failures [3]error
	for i := range f.Nodes {
		workers.Go(func() {
			failures[i] = initializeFixtureSecurityNode(ctx, &f.Nodes[i], binary, dir, nil, []string{"init-security"})
		})
	}
	workers.Wait()
	return errors.Join(failures[:]...)
}
