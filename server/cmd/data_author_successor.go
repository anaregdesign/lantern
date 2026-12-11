package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"

	"github.com/anaregdesign/lantern/server/provider"
)

func installDataAuthorSuccessor(ctx context.Context, args []string, out io.Writer, environment []string) (result error) {
	flags := flag.NewFlagSet("data-author install-successor", flag.ContinueOnError)
	flags.SetOutput(out)
	target := flags.String("target", "", "Graph directory of the stopped frozen or newly enrolled receiver")
	certificate := flags.String("certificate", "", "absolute file containing the signed successor certificate")
	roster := flags.String("roster", "", "absolute file containing the signed successor workload roster")
	artifact := flags.String("artifact", "", "absolute file containing the exact certified donor Snapshot")
	fromPeer := flags.Bool("from-peer", false, "fetch the exact Snapshot from the signed donor over the private workload plane")
	var prior provider.DataAuthorSuccessorPriorFiles
	flags.StringVar(&prior.Plan, "plan", "", "absolute file containing the reviewed successor plan for Receipt rotation or an unenrolled receiver")
	flags.StringVar(&prior.Certificate, "prior-certificate", "", "absolute file containing the reviewed predecessor certificate")
	flags.StringVar(&prior.Roster, "prior-roster", "", "absolute file containing the signed predecessor workload roster")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 || *target == "" || *certificate == "" || *roster == "" {
		return errors.New("data-author install-successor requires --target, --certificate and --roster")
	}
	if *fromPeer == (*artifact != "") {
		return errors.New("data-author install-successor requires exactly one of --artifact or --from-peer")
	}
	if (prior.Certificate != "" || prior.Roster != "") && (prior.Plan == "" || prior.Certificate == "" || prior.Roster == "") {
		return errors.New("data-author install-successor requires --plan, --prior-certificate, and --prior-roster together")
	}
	cfg, err := provider.NewConfig(environment)
	if err != nil {
		return err
	}
	db, owner, err := openStoppedDataAuthor(ctx, *target, environment)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, db.Close(), owner.Close()) }()
	if *fromPeer {
		err = provider.InstallPeerDataAuthorSuccessor(ctx, db, owner, cfg, *certificate, *roster, prior)
	} else {
		err = provider.InstallDataAuthorSuccessor(ctx, db, owner, cfg, *certificate, *roster, *artifact, prior)
	}
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, "Selected the verified D4 successor and settled author custody.")
	return err
}

func resumeDataAuthorSuccessor(ctx context.Context, args []string, out io.Writer, environment []string) (result error) {
	flags := flag.NewFlagSet("data-author resume-successor", flag.ContinueOnError)
	flags.SetOutput(out)
	target := flags.String("target", "", "Graph directory of the stopped receiver with a prepared successor")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 || *target == "" {
		return errors.New("data-author resume-successor requires --target")
	}
	cfg, err := provider.NewConfig(environment)
	if err != nil {
		return err
	}
	db, owner, err := openStoppedDataAuthor(ctx, *target, environment)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, db.Close(), owner.Close()) }()
	if err := provider.ResumeDataAuthorSuccessor(ctx, db, owner, cfg); err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, "Resumed the exact prepared D4 successor and settled author custody.")
	return err
}
