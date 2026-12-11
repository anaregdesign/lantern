package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/backup"
	"github.com/anaregdesign/lantern/server/internal/authorcustody"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/internal/envconfig"
	"github.com/anaregdesign/lantern/server/internal/historycoverage"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/security"
	"github.com/anaregdesign/lantern/server/provider"
)

func dataAuthor(ctx context.Context, args []string, out io.Writer, environment []string) error {
	if len(args) == 0 {
		return errors.New("data-author requires a subcommand")
	}
	switch args[0] {
	case "enrollment":
		return describeDataAuthorEnrollment(args[1:], out, environment)
	case "init":
		return initDataAuthor(ctx, args[1:], out, environment)
	case "propose-genesis":
		return proposeDataAuthorGenesis(ctx, args[1:], out, environment)
	case "sign-genesis":
		return signDataAuthorGenesis(args[1:], out)
	case "activate-genesis":
		return activateDataAuthorGenesis(ctx, args[1:], out, environment)
	case "propose-successor":
		return proposeDataAuthorSuccessor(ctx, args[1:], out, environment)
	case "sign-successor":
		return signDataAuthorSuccessor(ctx, args[1:], out)
	case "install-successor":
		return installDataAuthorSuccessor(ctx, args[1:], out, environment)
	case "resume-successor":
		return resumeDataAuthorSuccessor(ctx, args[1:], out, environment)
	case "status":
		return statusDataAuthor(ctx, args[1:], out, environment)
	case "fence":
		return fenceDataAuthor(ctx, args[1:], out, environment)
	case "--help", "-h", "help":
		_, err := fmt.Fprintln(out, "Usage: data-author {enrollment|init|propose-genesis|sign-genesis|activate-genesis|status|fence|propose-successor|sign-successor|install-successor|resume-successor}")
		return err
	default:
		return errors.New("unknown data-author operation")
	}
}

func describeDataAuthorEnrollment(args []string, out io.Writer, environment []string) error {
	flags := flag.NewFlagSet("data-author enrollment", flag.ContinueOnError)
	flags.SetOutput(out)
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("data-author enrollment accepts no arguments")
	}
	cfg, err := provider.NewConfig(environment)
	if err != nil {
		return err
	}
	enrollment, err := provider.ReadDataAuthorEnrollment(provider.NewPeerPlaneConfig(cfg))
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(enrollment)
}

func initDataAuthor(ctx context.Context, args []string, out io.Writer, environment []string) error {
	flags := flag.NewFlagSet("data-author init", flag.ContinueOnError)
	flags.SetOutput(out)
	target := flags.String("target", "", "new node-owned Graph directory")
	domain := flags.String("domain-sha256", "", "independently retained data workload Domain digest in hex")
	member := flags.String("member-id", "", "operator-approved 16-byte data workload Member ID in hex")
	key := flags.String("public-key", "", "operator-approved raw Ed25519 workload public key in hex")
	jsonOutput := flags.Bool("json", false, "emit the initialized Origin as JSON")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 || *target == "" {
		return errors.New("data-author init requires --target, --domain-sha256, --member-id, and --public-key")
	}
	var identity authorcustody.Identity
	for _, field := range []struct {
		name, input string
		dst         []byte
	}{
		{"--domain-sha256", *domain, identity.Domain[:]},
		{"--member-id", *member, identity.Member[:]},
		{"--public-key", *key, identity.Key[:]},
	} {
		if err := parseAuthorHex(field.name, field.input, field.dst); err != nil {
			return err
		}
	}
	path, err := dataAuthorPath(environment)
	if err != nil {
		return err
	}
	budgets, err := graphCommandBudgets(environment)
	if err != nil {
		return err
	}
	receipt, err := provider.ReadDataAuthorReceiptPolicy(envconfig.NewReader(environment))
	if err != nil {
		return err
	}
	if receipt != nil {
		lease, err := security.OpenWorkloadTime(ctx)
		if err != nil {
			return err
		}
		lower, upper, err := lease.TimeBounds()
		if err = errors.Join(err, lease.Close()); err != nil {
			return err
		}
		if lower.IsZero() || upper.IsZero() || lower.After(upper) {
			return errors.New("data-author receipt initialization requires a qualified UTC interval")
		}
		receipt.ClockHighWater = upper
	}
	node, err := backup.InitializeAuthorGraphStore(ctx, *target, budgets, path, identity, receipt)
	if err != nil {
		return err
	}
	if *jsonOutput {
		return json.NewEncoder(out).Encode(struct {
			Origin string `json:"origin"`
		}{Origin: hex.EncodeToString(node[:])})
	}
	_, err = fmt.Fprintf(out, "Initialized D4-enrolled Graph with new Origin %x. Author custody is unenrolled until verified selection.\n", node)
	return err
}

func activateDataAuthorGenesis(ctx context.Context, args []string, out io.Writer, environment []string) (err error) {
	flags := flag.NewFlagSet("data-author activate-genesis", flag.ContinueOnError)
	flags.SetOutput(out)
	target := flags.String("target", "", "newly enrolled stopped Graph directory")
	certificate := flags.String("certificate", "", "absolute path to the donor- and operator-signed empty genesis certificate")
	roster := flags.String("roster", "", "absolute path to the certificate's operator-signed workload roster")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 || *target == "" || *certificate == "" || *roster == "" {
		return errors.New("data-author activate-genesis requires --target, --certificate, and --roster")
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
	verified, err := provider.ActivateDataAuthorGenesis(ctx, db, owner, provider.NewPeerPlaneConfig(cfg), *certificate, *roster)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "Selected data author genesis epoch %d, certificate %x.\n", verified.Epoch(), verified.Digest())
	return err
}

func statusDataAuthor(ctx context.Context, args []string, out io.Writer, environment []string) (err error) {
	flags := flag.NewFlagSet("data-author status", flag.ContinueOnError)
	flags.SetOutput(out)
	target := flags.String("target", "", "existing Graph directory of a stopped Lantern node")
	jsonOutput := flags.Bool("json", false, "emit the stopped custody and initialized genesis profile as JSON")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 || *target == "" {
		return errors.New("data-author status requires --target")
	}
	db, owner, err := openStoppedDataAuthor(ctx, *target, environment)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close(), owner.Close()) }()
	state, err := owner.State()
	if err != nil {
		return err
	}
	if *jsonOutput {
		return writeDataAuthorStatus(ctx, out, db, owner, state)
	}
	if _, err = fmt.Fprintf(out, "Custody Origin %x, phase %s, epoch %d, pending publication %t.\n", state.Identity.Origin, state.Phase, state.Epoch.Number, state.Pending != nil); err != nil {
		return err
	}
	if state.Phase == authorcustody.Unenrolled {
		if format, policy, profileErr := dataruntime.ReadAuthorGenesisProfile(ctx, db, owner, keyspace.Version); profileErr == nil {
			_, err = fmt.Fprintf(out, "Genesis profile %s, receipt policy SHA-256 %x.\n", format, policy)
		}
	}
	return err
}

type dataAuthorStatus struct {
	Origin              string              `json:"origin"`
	Domain              string              `json:"domain_sha256"`
	Member              string              `json:"member_id"`
	PublicKey           string              `json:"public_key"`
	Phase               authorcustody.Phase `json:"phase"`
	Epoch               uint64              `json:"epoch"`
	Pending             bool                `json:"pending_publication"`
	Format              string              `json:"format,omitempty"`
	ReceiptPolicySHA256 string              `json:"receipt_policy_sha256,omitempty"`
	ReceiptEpoch        string              `json:"receipt_epoch,omitempty"`
}

func writeDataAuthorStatus(ctx context.Context, out io.Writer, db *graphstore.DB, owner *authorcustody.Owner, state authorcustody.State) error {
	report := dataAuthorStatus{
		Origin: fmt.Sprintf("%x", state.Identity.Origin), Domain: fmt.Sprintf("%x", state.Identity.Domain),
		Member: fmt.Sprintf("%x", state.Identity.Member), PublicKey: fmt.Sprintf("%x", state.Identity.Key),
		Phase: state.Phase, Epoch: state.Epoch.Number, Pending: state.Pending != nil,
	}
	if state.Phase == authorcustody.Unenrolled {
		format, policy, err := dataruntime.ReadAuthorGenesisProfile(ctx, db, owner, keyspace.Version)
		if err != nil {
			return err
		}
		report.Format = "graph-only"
		if format == pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT {
			report.Format, report.ReceiptPolicySHA256 = "receipt", fmt.Sprintf("%x", policy)
			err := db.WithReadView(func(view *graphstore.ReadView) error {
				cut, err := dataruntime.ReadAuthorCustodyCut(ctx, view, keyspace.Version, false)
				if err != nil {
					return err
				}
				report.ReceiptEpoch = fmt.Sprintf("%x", cut.Receipt.Epoch)
				return nil
			})
			if err != nil {
				return err
			}
		}
	}
	return json.NewEncoder(out).Encode(report)
}

func fenceDataAuthor(ctx context.Context, args []string, out io.Writer, environment []string) (err error) {
	flags := flag.NewFlagSet("data-author fence", flag.ContinueOnError)
	flags.SetOutput(out)
	target := flags.String("target", "", "existing Graph directory of a stopped Lantern node")
	signer := flags.String("workload-key-file", "", "private PKCS#8 PEM file for the pinned workload signer")
	epoch := flags.Uint64("successor-epoch", 0, "proposed history epoch number")
	roster := flags.String("successor-roster-sha256", "", "SHA-256 of the operator-signed successor membership artifact")
	donor := flags.String("donor-member-id", "", "16-byte Member ID of the selected stopped donor")
	starts := flags.String("starts", "", "start of the successor coverage interval (RFC3339)")
	ends := flags.String("ends", "", "end of the successor coverage interval (RFC3339)")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 || *target == "" || *signer == "" || *epoch == 0 {
		return errors.New("data-author fence requires --target, --workload-key-file, --successor-epoch, --successor-roster-sha256, --donor-member-id, --starts, and --ends")
	}
	transition := historycoverage.Transition{Epoch: *epoch}
	if err := parseAuthorHex("--successor-roster-sha256", *roster, transition.ActiveRoster[:]); err != nil {
		return err
	}
	if err := parseAuthorHex("--donor-member-id", *donor, transition.Donor[:]); err != nil {
		return err
	}
	lower, err := time.Parse(time.RFC3339Nano, *starts)
	if err != nil {
		return errors.New("--starts requires an RFC3339 timestamp")
	}
	upper, err := time.Parse(time.RFC3339Nano, *ends)
	if err != nil || !lower.Before(upper) || lower.UnixNano() <= 0 || upper.UnixNano() <= lower.UnixNano() ||
		!time.Unix(0, lower.UnixNano()).Equal(lower) || !time.Unix(0, upper.UnixNano()).Equal(upper) {
		return errors.New("--ends must be an RFC3339 timestamp after --starts within the supported history interval")
	}
	transition.Starts, transition.Ends = lower.UnixNano(), upper.UnixNano()
	cfg, err := provider.NewConfig(environment)
	if err != nil {
		return err
	}
	receipt, err := provider.ReadDataAuthorReceiptPolicy(envconfig.NewReader(environment))
	if err != nil {
		return err
	}
	db, owner, err := openStoppedDataAuthor(ctx, *target, environment)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close(), owner.Close()) }()
	state, err := owner.State()
	if err != nil {
		return err
	}
	if state.Phase != authorcustody.Active && state.Phase != authorcustody.Frozen {
		return authorcustody.ErrConflict
	}
	transition.Domain = state.Identity.Domain
	transition.PreviousEpoch, transition.PreviousCertificate, transition.PredecessorRoster =
		state.Epoch.Number, state.Epoch.Certificate, state.Epoch.Roster
	key, err := provider.ReadDataAuthorSigningKey(*signer)
	if err != nil {
		return err
	}
	defer clear(key)
	coverage, err := provider.RestoreDataAuthorCoverage(ctx, db, state, provider.NewPeerPlaneConfig(cfg).Identity)
	if err != nil {
		return err
	}
	cut, err := dataruntime.VerifyStoppedAuthorCut(ctx, db, keyspace.Version, coverage, receipt, state.Pending != nil)
	if err != nil {
		return err
	}
	if state.Pending != nil {
		if err := owner.Commit(cut.Original, cut); err != nil {
			return err
		}
	}
	fence, err := owner.Freeze(state.Epoch, cut, transition, key)
	if err != nil {
		return err
	}
	raw, err := fence.MarshalBinary()
	if err != nil {
		return err
	}
	return writeAuthorArtifact(out, raw)
}

func dataAuthorPath(environment []string) (string, error) {
	reader := envconfig.NewReader(environment)
	path, err := provider.ReadDataAuthorCustodyFile(reader)
	if err != nil {
		return "", err
	}
	if path == "" {
		return "", fmt.Errorf("%s is required", envconfig.DataAuthorCustodyFile.Key())
	}
	if err := authorcustody.CheckLocation(path, envconfig.BackupDir.Read(reader)); err != nil {
		return "", err
	}
	return path, nil
}

func openStoppedDataAuthor(ctx context.Context, target string, environment []string) (*graphstore.DB, *authorcustody.Owner, error) {
	path, err := dataAuthorPath(environment)
	if err != nil {
		return nil, nil, err
	}
	if err := authorcustody.CheckLocation(path, target, target+".search"); err != nil {
		return nil, nil, err
	}
	budgets, err := graphCommandBudgets(environment)
	if err != nil {
		return nil, nil, err
	}
	db, err := graphstore.OpenExistingWithBudgets(ctx, target, hlc.NodeID{}, budgets)
	if err != nil {
		return nil, nil, err
	}
	marker, err := dataruntime.ReadAuthorCustodyEnrollment(ctx, db)
	if err != nil {
		return nil, nil, errors.Join(err, db.Close())
	}
	owner, err := authorcustody.OpenBound(path, marker)
	if err != nil {
		return nil, nil, errors.Join(err, db.Close())
	}
	return db, owner, nil
}

func parseAuthorHex(name, raw string, dst []byte) error {
	value, err := hex.DecodeString(raw)
	if err != nil || len(value) != len(dst) {
		return fmt.Errorf("%s requires %d bytes in hex", name, len(dst))
	}
	var nonzero byte
	for _, b := range value {
		nonzero |= b
	}
	if nonzero == 0 {
		return fmt.Errorf("%s requires a nonzero value", name)
	}
	copy(dst, value)
	return nil
}
