package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"

	"github.com/anaregdesign/lantern/server/backup"
	"github.com/anaregdesign/lantern/server/internal/envconfig"
	"github.com/anaregdesign/lantern/server/provider"
)

func initGraphStore(ctx context.Context, args []string, out io.Writer, environment []string) error {
	flags := flag.NewFlagSet("init-graph-store", flag.ContinueOnError)
	flags.SetOutput(out)
	target := flags.String("target", "", "new standalone node-owned Graph directory")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 || *target == "" {
		return errors.New("init-graph-store requires --target DIRECTORY")
	}
	reader := envconfig.NewReader(environment)
	path, err := provider.ReadDataAuthorCustodyFile(reader)
	if err != nil {
		return err
	}
	if path != "" || envconfig.PeerListenAddr.Read(reader) != "" || envconfig.AuthMode.Read(reader) == "oidc" {
		return errors.New("native peer Graph initialization requires data-author init")
	}
	budgets, err := graphCommandBudgets(environment)
	if err != nil {
		return err
	}
	node, err := backup.InitializeGraphStore(ctx, *target, budgets)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "Initialized private graph storage with new NodeID %x.\n", node)
	return err
}
