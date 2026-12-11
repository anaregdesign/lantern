package main

import (
	"context"
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"

	"github.com/anaregdesign/lantern/core/privatefile"
	"github.com/anaregdesign/lantern/core/storage/scratch"
	"github.com/anaregdesign/lantern/server/internal/authorcustody"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/internal/envconfig"
	"github.com/anaregdesign/lantern/server/internal/historycoverage"
	"github.com/anaregdesign/lantern/server/provider"
)

func addAuthorSuccessorFlags(flags *flag.FlagSet, inputs *provider.DataAuthorSuccessorInputs, limits *dataruntime.AuthorSnapshotArtifactLimits) {
	flags.StringVar(&inputs.Plan, "plan", "", "absolute path to the independently reviewed successor plan JSON")
	flags.StringVar(&inputs.Roster, "roster", "", "absolute path to the operator-signed successor roster")
	flags.Func("fence", "absolute path to one predecessor fence, repeated for every predecessor", func(path string) error {
		if !filepath.IsAbs(path) || len(inputs.Fences) == historycoverage.MaxAuthors {
			return authorcustody.ErrInvalid
		}
		inputs.Fences = append(inputs.Fences, path)
		return nil
	})
	flags.IntVar(&limits.MaxFrameBytes, "max-frame-bytes", limits.MaxFrameBytes, "maximum encoded Snapshot frame bytes")
	flags.Uint64Var(&limits.MaxBytes, "max-artifact-bytes", limits.MaxBytes, "maximum complete Snapshot artifact bytes")
	flags.Uint64Var(&limits.MaxFrames, "max-artifact-frames", limits.MaxFrames, "maximum Snapshot frame count")
}

func proposeDataAuthorSuccessor(ctx context.Context, args []string, out io.Writer, environment []string) (err error) {
	flags := flag.NewFlagSet("data-author propose-successor", flag.ContinueOnError)
	flags.SetOutput(out)
	var inputs provider.DataAuthorSuccessorInputs
	var requested dataruntime.AuthorSnapshotArtifactLimits
	addAuthorSuccessorFlags(flags, &inputs, &requested)
	target := flags.String("target", "", "existing Graph directory of the frozen stopped donor")
	artifact := flags.String("artifact", "", "new absolute destination for the complete Snapshot artifact")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 || *target == "" || *artifact == "" || inputs.Plan == "" || inputs.Roster == "" || len(inputs.Fences) == 0 {
		return errors.New("data-author propose-successor requires --target, --plan, --roster, --fence, and --artifact")
	}
	cfg, err := provider.NewConfig(environment)
	if err != nil {
		return err
	}
	limits, err := provider.DataAuthorArtifactLimits(cfg)
	if err != nil {
		return err
	}
	if requested.MaxFrameBytes < 0 || requested.MaxFrameBytes > limits.MaxFrameBytes ||
		requested.MaxBytes > limits.MaxBytes || requested.MaxFrames > limits.MaxFrames {
		return errors.New("donor artifact limits must fit the configured Snapshot receiver limits")
	}
	if requested.MaxFrameBytes > 0 {
		limits.MaxFrameBytes = requested.MaxFrameBytes
	}
	if requested.MaxBytes > 0 {
		limits.MaxBytes = requested.MaxBytes
	}
	if requested.MaxFrames > 0 {
		limits.MaxFrames = requested.MaxFrames
	}
	receipt, err := provider.ReadDataAuthorReceiptPolicy(envconfig.NewReader(environment))
	if err != nil {
		return err
	}
	if err := authorcustody.CheckLocation(*artifact, *target, *target+".search"); err != nil {
		return err
	}
	db, owner, err := openStoppedDataAuthor(ctx, *target, environment)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close(), owner.Close()) }()
	budget := provider.NewCacheConfig(cfg).StorageVolumeBudget
	if budget != nil {
		if err := db.SetVolumeBudget(budget); err != nil {
			return err
		}
	}
	file, err := privatefile.CreateTemp(filepath.Dir(*artifact), ".lantern-author-snapshot-")
	if err != nil {
		return err
	}
	var reservation *scratch.VolumeLease
	defer func() {
		err = errors.Join(err, file.Close(), os.Remove(file.Name()))
		reservation.Release()
	}()
	if budget != nil {
		reservation, err = budget.Reserve(ctx, file, limits.MaxBytes, 1)
		if err != nil {
			return err
		}
	}
	proposal, err := provider.ProposeDataAuthorSuccessor(ctx, db, owner, provider.NewPeerPlaneConfig(cfg), receipt, inputs, limits, file)
	if err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if err := os.Link(file.Name(), *artifact); err != nil {
		return err
	}
	if err := privatefile.SyncDirectory(filepath.Dir(*artifact)); err != nil {
		return err
	}
	return writeAuthorArtifact(out, proposal)
}

func signDataAuthorSuccessor(ctx context.Context, args []string, out io.Writer) error {
	flags := flag.NewFlagSet("data-author sign-successor", flag.ContinueOnError)
	flags.SetOutput(out)
	var inputs provider.DataAuthorSuccessorInputs
	limits := dataruntime.AuthorSnapshotArtifactLimits{MaxFrameBytes: 32 << 20, MaxBytes: 512 << 20, MaxFrames: (512 << 20) / 9}
	addAuthorSuccessorFlags(flags, &inputs, &limits)
	prior := flags.String("prior-certificate", "", "absolute path to the independently selected predecessor certificate")
	priorRoster := flags.String("prior-roster", "", "absolute path to the signed roster bound to that predecessor certificate")
	artifact := flags.String("artifact", "", "absolute path to the complete frozen donor Snapshot artifact")
	proposal := flags.String("proposal", "", "absolute path to the binary donor proposal")
	operator := flags.String("operator-key-file", "", "absolute path to the offline operator's PKCS#8 Ed25519 key")
	flags.StringVar(&inputs.IssuanceDirectory, "issuance-directory", "", "absolute path to the private offline Receipt epoch issuance directory, required for rotation")
	flags.StringVar(&inputs.VerificationScratch, "verification-scratch-dir", "", "absolute path to an independent private verification scratch directory, required for Receipt rotation")
	flags.Uint64Var(&inputs.VerificationScratchBytes, "verification-scratch-bytes", 0, "maximum combined verification scratch bytes, defaults to the artifact limit plus 128 MiB")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 || inputs.Plan == "" || inputs.Roster == "" || len(inputs.Fences) == 0 || *prior == "" ||
		*priorRoster == "" || *artifact == "" || *proposal == "" || *operator == "" {
		return errors.New("data-author sign-successor requires --plan, --prior-certificate, --prior-roster, --roster, --fence, --artifact, --proposal, and --operator-key-file")
	}
	raw, err := provider.SignDataAuthorSuccessor(ctx, inputs, *prior, *priorRoster, *artifact, *proposal, *operator, limits)
	if err != nil {
		return err
	}
	return writeAuthorArtifact(out, raw)
}

func reserveDataAuthorReceiptEpoch(args []string, out io.Writer) error {
	flags := flag.NewFlagSet("data-author reserve-receipt-epoch", flag.ContinueOnError)
	flags.SetOutput(out)
	plan := flags.String("plan", "", "absolute path to the independently reviewed successor plan JSON")
	operator := flags.String("operator-key-file", "", "absolute path to the offline operator's PKCS#8 Ed25519 key")
	issuance := flags.String("issuance-directory", "", "absolute path to the private offline Receipt epoch issuance directory")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 || *plan == "" || *operator == "" || *issuance == "" {
		return errors.New("data-author reserve-receipt-epoch requires --plan, --operator-key-file, and --issuance-directory")
	}
	return provider.ReserveDataAuthorReceiptEpoch(*plan, *operator, *issuance)
}
