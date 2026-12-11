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
	target := flags.String("target", "", "Graph directory of the stopped, fenced receiver")
	certificate := flags.String("certificate", "", "absolute file containing the signed successor certificate")
	roster := flags.String("roster", "", "absolute file containing the signed successor workload roster")
	artifact := flags.String("artifact", "", "absolute file containing the exact certified donor Snapshot")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 || *target == "" || *certificate == "" || *roster == "" || *artifact == "" {
		return errors.New("data-author install-successor requires --target, --certificate, --roster, and --artifact")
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
	if err := provider.InstallDataAuthorSuccessor(ctx, db, owner, cfg, *certificate, *roster, *artifact); err != nil {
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
