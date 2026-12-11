package main

import (
	"context"
	"errors"
	"flag"
	"io"
	"time"

	"github.com/anaregdesign/lantern/server/internal/security"
)

const machineCredentialHelp = `Usage: lantern machine-credential COMMAND [options]

  keygen --key-output NEW_FILE
  review --socket PATH
  sign --review FILE --operator-key FILE --machine NAME
       [--previous DIGEST] [--valid-for 24h --secret-output NEW_FILE]
       [--authorize-for 10m]
  apply --socket PATH --change FILE
  status --socket PATH --change FILE

Keygen writes only the public key to stdout for provision-security.
Review writes a digest-only exact cut. Save review and signed change files with
mode 0600. Sign away from the serving runtime, using the dedicated offline
machine-signing-key.pem. Set --valid-for and --secret-output together to create
a replacement, --previous as well to rotate, or --previous alone to revoke.
Keep the raw credential in operator custody until apply or status confirms its
selected slot. The raw credential never travels through this command's stdout,
the serving socket or the signed change. The machine Principal and Role
assignments are separate ordinary management decisions.
`

func machineCredential(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 0 || len(args) == 1 && (args[0] == "-h" || args[0] == "--help" || args[0] == "help") {
		_, err := io.WriteString(out, machineCredentialHelp)
		return err
	}
	command := args[0]
	flags := flag.NewFlagSet("machine-credential "+command, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	var socket, witness, review, key, machine, previous, secret string
	var validFor, authorizeFor time.Duration
	switch command {
	case "review", "apply", "status":
		flags.StringVar(&socket, "socket", "", "private local operator socket")
		if command != "review" {
			flags.StringVar(&witness, "change", "", "private signed change file")
		}
	case "keygen":
		flags.StringVar(&key, "key-output", "", "new offline signer key file")
	case "sign":
		flags.StringVar(&review, "review", "", "private review file")
		flags.StringVar(&key, "operator-key", "", "private operator key file")
		flags.StringVar(&machine, "machine", "", "exact machine Principal name")
		flags.StringVar(&previous, "previous", "", "exact predecessor digest")
		flags.StringVar(&secret, "secret-output", "", "new private credential file")
		flags.DurationVar(&validFor, "valid-for", 0, "replacement lifetime, or zero for revoke")
		flags.DurationVar(&authorizeFor, "authorize-for", 10*time.Minute, "finite validity of the signed change")
	default:
		return errors.New("invalid machine-credential command; use --help")
	}
	err := flags.Parse(args[1:])
	if errors.Is(err, flag.ErrHelp) {
		_, err = io.WriteString(out, machineCredentialHelp)
		return err
	}
	if err != nil || flags.NArg() != 0 {
		return errors.New("invalid machine-credential arguments; use --help")
	}
	switch command {
	case "keygen":
		return security.GenerateMachineCredentialOperatorKey(key, out)
	case "review":
		return security.ReviewMachineCredentialOperator(ctx, socket, out)
	case "sign":
		return security.SignMachineCredentialOperator(review, key, machine, previous, secret, validFor, authorizeFor, out)
	default:
		return security.SubmitMachineCredentialOperator(ctx, socket, witness, command == "status", out)
	}
}
