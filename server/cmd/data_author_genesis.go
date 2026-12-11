package main

import (
	"context"
	"encoding/base64"
	"errors"
	"flag"
	"io"

	"github.com/anaregdesign/lantern/server/provider"
)

func proposeDataAuthorGenesis(ctx context.Context, args []string, out io.Writer, environment []string) (err error) {
	flags := flag.NewFlagSet("data-author propose-genesis", flag.ContinueOnError)
	flags.SetOutput(out)
	target := flags.String("target", "", "newly enrolled stopped donor Graph directory")
	plan := flags.String("plan", "", "absolute path to the independently reviewed genesis plan JSON")
	roster := flags.String("roster", "", "absolute path to the operator-signed workload roster")
	textOutput := flags.Bool("base64", false, "emit the donor proposal as one base64 line")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 || *target == "" || *plan == "" || *roster == "" {
		return errors.New("data-author propose-genesis requires --target, --plan, and --roster")
	}
	cfg, err := provider.NewConfig(environment)
	if err != nil {
		return err
	}
	db, owner, err := openStoppedDataAuthor(ctx, *target, environment)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close(), owner.Close()) }()
	raw, err := provider.ProposeDataAuthorGenesis(ctx, db, owner, provider.NewPeerPlaneConfig(cfg), *plan, *roster)
	if err != nil {
		return err
	}
	if *textOutput {
		return writeAuthorArtifact(out, []byte(base64.StdEncoding.EncodeToString(raw)+"\n"))
	}
	return writeAuthorArtifact(out, raw)
}

func signDataAuthorGenesis(args []string, out io.Writer) error {
	flags := flag.NewFlagSet("data-author sign-genesis", flag.ContinueOnError)
	flags.SetOutput(out)
	plan := flags.String("plan", "", "absolute path to the independently reviewed genesis plan JSON")
	roster := flags.String("roster", "", "absolute path to the operator-signed workload roster")
	proposal := flags.String("proposal", "", "absolute path to the binary donor proposal")
	key := flags.String("operator-key-file", "", "absolute path to the offline operator's PKCS#8 Ed25519 key")
	issuance := flags.String("issuance-directory", "", "absolute path to the private offline Receipt epoch issuance directory, required for Receipt genesis")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 || *plan == "" || *roster == "" || *proposal == "" || *key == "" {
		return errors.New("data-author sign-genesis requires --plan, --roster, --proposal, and --operator-key-file")
	}
	raw, err := provider.SignDataAuthorGenesis(*plan, *roster, *proposal, *key, *issuance)
	if err != nil {
		return err
	}
	return writeAuthorArtifact(out, raw)
}

func writeAuthorArtifact(out io.Writer, raw []byte) error {
	n, err := out.Write(raw)
	if err == nil && n != len(raw) {
		return io.ErrShortWrite
	}
	return err
}
