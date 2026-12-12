package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/server/internal/authorcustody"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
)

func compactGraphStore(ctx context.Context, args []string, out io.Writer, environment []string) error {
	flags := flag.NewFlagSet("compact-graph-store", flag.ContinueOnError)
	flags.SetOutput(out)
	target := flags.String("target", "", "existing data directory of a stopped Lantern node")
	flags.Usage = func() {
		_, _ = fmt.Fprintln(out, "Usage: compact-graph-store --target DIRECTORY")
		_, _ = fmt.Fprintln(out, "Repack the node's Tarp data in key order. Allow temporary space for a full checkpoint.")
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 || *target == "" {
		return errors.New("compact-graph-store requires --target DIRECTORY")
	}
	budgets, err := graphCommandBudgets(environment)
	if err != nil {
		return err
	}
	db, err := graphstore.OpenExistingWithBudgets(ctx, *target, hlc.NodeID{}, budgets)
	if err != nil {
		return err
	}
	owner, err := openGraphCompactionCustody(ctx, db, environment)
	if err != nil {
		return errors.Join(err, db.Close())
	}
	node := db.NodeID()
	result, compactErr := db.CompactByKey(ctx)
	if owner != nil {
		compactErr = errors.Join(compactErr, owner.Close())
	}
	if err := errors.Join(compactErr, db.Close()); err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "Compacted graph storage in key order. Node %x, unlinked %d bytes, retired data still pinned %d bytes.\n", node, result.UnlinkedBytes, result.PinnedRetiredDataBytes)
	return err
}

// Keep the independent custody lock through compaction. A stopped selector's
// hidden generation must survive until its prepared checkpoint is settled.
func openGraphCompactionCustody(ctx context.Context, db *graphstore.DB, environment []string) (*authorcustody.Owner, error) {
	binding, err := dataruntime.ReadAuthorCustodyEnrollment(ctx, db)
	if err != nil || binding == ([32]byte{}) {
		return nil, err
	}
	path, err := dataAuthorPath(environment)
	if err != nil {
		return nil, err
	}
	directory := db.Directory()
	if err := authorcustody.CheckLocation(path, directory, directory+".search"); err != nil {
		return nil, err
	}
	owner, err := authorcustody.OpenBound(path, binding)
	if err != nil {
		return nil, err
	}
	state, err := owner.State()
	if err != nil {
		return nil, errors.Join(err, owner.Close())
	}
	if state.Identity.Origin != db.NodeID() || state.Phase != authorcustody.Active || state.Pending != nil {
		return nil, errors.Join(fmt.Errorf("compaction requires settled data author custody (phase %s): %w", state.Phase, authorcustody.ErrConflict),
			owner.Close())
	}
	return owner, nil
}
