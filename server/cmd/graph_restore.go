package main

import (
	"context"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"

	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/storage/scratch"
	"github.com/anaregdesign/lantern/core/storage/tarp"
	"github.com/anaregdesign/lantern/server/backup"
	"github.com/anaregdesign/lantern/server/internal/config"
	"github.com/anaregdesign/lantern/server/internal/envconfig"
	"github.com/anaregdesign/lantern/server/provider"
)

func restoreGraphStore(ctx context.Context, args []string, out io.Writer, environment []string) error {
	flags := flag.NewFlagSet("restore-graph-store", flag.ContinueOnError)
	flags.SetOutput(out)
	source := flags.String("source", "", "private recovery point directory")
	target := flags.String("target", "", "new graph storage directory")
	instance := flags.String("instance", "", "backup producer's instance ID")
	expected := flags.String("cut-sha256", "", "independently retained SHA-256 of the fenced issuer's final cut")
	origin := flags.String("node-id", "", "independently retained 16-byte node ID in hex")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 || *source == "" || *target == "" || *instance == "" {
		return errors.New("restore-graph-store requires --source, --target, --instance, --node-id and --cut-sha256")
	}
	hash, err := hex.DecodeString(*expected)
	if err != nil || len(hash) != 32 {
		return errors.New("--cut-sha256 requires 32 bytes in hex")
	}
	id, err := hex.DecodeString(*origin)
	if err != nil || len(id) != len(hlc.NodeID{}) || hlc.NodeID(id) == (hlc.NodeID{}) {
		return errors.New("--node-id requires a nonzero 16-byte node ID in hex")
	}
	budgets, err := graphCommandBudgets(environment)
	if err != nil {
		return err
	}
	reader := envconfig.NewReader(environment)
	custodyFile, err := provider.ReadDataAuthorCustodyFile(reader)
	if err != nil {
		return err
	}
	volumeLimit := envconfig.StorageVolumeBudgetBytes.Read(reader)
	if findings := reader.Findings(); len(findings) != 0 {
		return fmt.Errorf("%s: %s", findings[0].Key, findings[0].Reason)
	}
	var volumeBudget *scratch.VolumeBudget
	if volumeLimit != 0 {
		volumeBudget = scratch.NewVolumeBudget(volumeLimit)
	}
	if err := backup.RestoreGraphStoreWithAuthorCustody(ctx, *source, *target, *instance, hlc.NodeID(id), [32]byte(hash), budgets, custodyFile, volumeBudget); err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, "Restored and verified private graph storage.")
	return err
}

func graphCommandBudgets(environment []string) (tarpstorage.Budgets, error) {
	reader := envconfig.NewReader(environment)
	budgets := config.ReadGraphTarpBudgets(reader)
	if findings := reader.Findings(); len(findings) != 0 {
		finding := findings[0]
		return tarpstorage.Budgets{}, fmt.Errorf("%s: %s", finding.Key, finding.Reason)
	}
	if _, err := budgets.GraphOptions(); err != nil {
		return tarpstorage.Budgets{}, fmt.Errorf("%s / %s: %w", envconfig.GraphTarpBTreeBudget.Key(), envconfig.GraphTarpValueBudget.Key(), err)
	}
	return budgets, nil
}
