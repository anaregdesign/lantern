package security

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"time"

	"github.com/anaregdesign/lantern/core/privatefile"
)

var errMachineOperator = errors.New("invalid or unsafe machine operator input")

// GenerateMachineCredentialOperatorKey keeps the dedicated signer in a new
// private offline file and writes only its public SPKI PEM for provisioning.
func GenerateMachineCredentialOperatorKey(path string, out io.Writer) error {
	public, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return errMachineOperator
	}
	defer clear(key)
	privatePEM, err := provisioningKeyPEM(key)
	if err != nil {
		return errMachineOperator
	}
	defer clear(privatePEM)
	der, err := x509.MarshalPKIXPublicKey(public)
	if err != nil {
		return errMachineOperator
	}
	if err = writeMachineOfflineFile(path, privatePEM); err != nil {
		return err
	}
	return pem.Encode(out, &pem.Block{Type: "PUBLIC KEY", Bytes: der})
}

// ReviewMachineCredentialOperator reads a fresh digest-only review from the
// private serving-owner socket. A review provides no mutation authority.
func ReviewMachineCredentialOperator(ctx context.Context, path string, out io.Writer) error {
	response, err := requestMachineOperator(ctx, path, machineSocketRequest{Method: "review"})
	if err != nil {
		return err
	}
	if response.Status != "reviewed" || response.Review == nil {
		return ErrAuthorityUnavailable
	}
	return json.NewEncoder(out).Encode(response.Review)
}

// SignMachineCredentialOperator creates the exact digest-only witness away
// from the serving owner. For provisioning or rotation it places the raw
// replacement in a new private custody file before writing any signed witness.
// With no replacement lifetime, the exact predecessor is revoked.
func SignMachineCredentialOperator(reviewPath, keyPath, name, predecessor, secretPath string, credentialLifetime, approvalLifetime time.Duration, out io.Writer) error {
	if approvalLifetime <= 0 || approvalLifetime > MaxMachineCredentialLifetime ||
		credentialLifetime < 0 || credentialLifetime > MaxMachineCredentialLifetime ||
		(credentialLifetime > 0) != (secretPath != "") ||
		credentialLifetime == 0 && predecessor == "" {
		return errMachineOperator
	}
	reviewRaw, err := s3aReadProvisioned(reviewPath, MachineCredentialRequestLimit)
	if err != nil {
		return errMachineOperator
	}
	var review MachineCredentialReview
	if s2StrictJSON(bytes.TrimSuffix(reviewRaw, []byte{'\n'}), &review, DefaultPolicyLimits()) != nil || !s2cValidPublicKey(review.Operator) || !s2cCanonicalTime(review.NotBefore, false) {
		return errMachineOperator
	}
	key, err := readMachineOperatorKey(keyPath, review.Operator)
	if err != nil {
		return err
	}
	defer clear(key)

	change := machineCredentialChange{Version: machineCredentialChangeVersion, Scope: review.Scope, Reviewed: review.Cut, Prefix: review.Prefix, Slot: review.Slot, Origin: review.Origin,
		NotBefore: review.NotBefore, ExpiresAt: review.NotBefore.Add(approvalLifetime), Identity: Identity{Kind: MachinePrincipal, MachineName: name}, ReplacesDigest: predecessor}
	var token string
	if credentialLifetime != 0 {
		token, err = NewMachineToken()
		if err != nil {
			return err
		}
		digest, ok := MachineTokenDigest(token)
		if !ok {
			return errMachineOperator
		}
		change.Replacement = &MachineCredential{Identity: change.Identity, Digest: digest, CreatedAt: change.NotBefore, ExpiresAt: change.NotBefore.Add(credentialLifetime)}
	}
	unsigned, err := change.signingBytes()
	if err != nil {
		return errMachineOperator
	}
	witness := machineCredentialWitness{change, [ed25519.SignatureSize]byte(ed25519.Sign(key, unsigned))}
	if token != "" {
		secret := []byte(token)
		defer clear(secret)
		if err := writeMachineOfflineFile(secretPath, secret); err != nil {
			return err
		}
	}
	return json.NewEncoder(out).Encode(witness)
}

func writeMachineOfflineFile(path string, raw []byte) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || !validateMachinePrivateDirectory(filepath.Dir(path)) {
		return errMachineOperator
	}
	f, err := privatefile.Create(path, os.O_WRONLY)
	if err != nil {
		return errMachineOperator
	}
	_, writeErr := f.Write(raw)
	if err := errors.Join(writeErr, f.Sync(), f.Close()); err != nil {
		return errMachineOperator
	}
	if privatefile.SyncDirectory(filepath.Dir(path)) != nil {
		return errMachineOperator
	}
	return nil
}

// LoadMachineCredentialOperatorPublicKey accepts an explicitly delivered PEM
// in trusted operator custody. The read checks the opened descriptor and its
// owner because the bytes permanently select the machine signer for the cohort.
func LoadMachineCredentialOperatorPublicKey(path string) ([32]byte, error) {
	raw, err := readMachineOperatorKeyFile(path)
	if err != nil {
		return [32]byte{}, err
	}
	block, trailing := pem.Decode(raw)
	if block == nil || block.Type != "PUBLIC KEY" || len(bytes.TrimSpace(trailing)) != 0 {
		return [32]byte{}, errMachineOperator
	}
	decoded, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return [32]byte{}, errMachineOperator
	}
	public, ok := decoded.(ed25519.PublicKey)
	if !ok || len(public) != ed25519.PublicKeySize || !s2cValidPublicKey([32]byte(public)) {
		return [32]byte{}, errMachineOperator
	}
	return [32]byte(public), nil
}

func readMachineOperatorKeyFile(path string) ([]byte, error) {
	const limit = 16 << 10
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || !validateMachinePrivateDirectory(filepath.Dir(path)) {
		return nil, errMachineOperator
	}
	before, err := os.Lstat(path)
	if err != nil || !before.Mode().IsRegular() || before.Size() <= 0 || before.Size() > limit {
		return nil, errMachineOperator
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, errMachineOperator
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(before, opened) || privatefile.Check(f) != nil {
		return nil, errMachineOperator
	}
	uid, ok := machineSocketOwner(opened)
	if !ok || uid != os.Geteuid() {
		return nil, errMachineOperator
	}
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || len(raw) == 0 || len(raw) > limit {
		clear(raw)
		return nil, errMachineOperator
	}
	return raw, nil
}

func readMachineOperatorKey(path string, public [32]byte) (ed25519.PrivateKey, error) {
	raw, err := readMachineOperatorKeyFile(path)
	if err != nil {
		return nil, err
	}
	defer clear(raw)
	block, trailing := pem.Decode(raw)
	if block == nil || block.Type != "PRIVATE KEY" || len(bytes.TrimSpace(trailing)) != 0 {
		return nil, errMachineOperator
	}
	defer clear(block.Bytes)
	decoded, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, errMachineOperator
	}
	key, ok := decoded.(ed25519.PrivateKey)
	if !ok || len(key) != ed25519.PrivateKeySize || !bytes.Equal(key.Public().(ed25519.PublicKey), public[:]) {
		clear(key)
		return nil, errMachineOperator
	}
	return key, nil
}

// SubmitMachineCredentialOperator submits or queries one exact signed witness.
// An unresolved response keeps that witness and any replacement in custody.
func SubmitMachineCredentialOperator(ctx context.Context, path, witnessPath string, statusOnly bool, out io.Writer) error {
	raw, err := s3aReadProvisioned(witnessPath, MachineCredentialRequestLimit)
	if err != nil {
		return errMachineOperator
	}
	var witness machineCredentialWitness
	if s2StrictJSON(bytes.TrimSuffix(raw, []byte{'\n'}), &witness, DefaultPolicyLimits()) != nil {
		return errMachineOperator
	}
	method := "apply"
	if statusOnly {
		method = "status"
	}
	result, err := requestMachineOperator(ctx, path, machineSocketRequest{Method: method, Witness: &witness})
	if err != nil {
		return err
	}
	switch result.Status {
	case "applied":
		if result.Slot == 0 || result.Slot != witness.Change.Slot+1 || result.Review != nil {
			return errMachineSocket
		}
	case "conflict":
		return ErrRevisionConflict
	case "unresolved":
		return errS2CUnknown
	default:
		return ErrAuthorityUnavailable
	}
	return json.NewEncoder(out).Encode(result)
}

func requestMachineOperator(ctx context.Context, path string, req machineSocketRequest) (machineSocketResponse, error) {
	var resp machineSocketResponse
	if !validateMachineSocketParent(path) {
		return resp, errMachineSocket
	}
	if _, valid := machineSocketInfo(path); !valid {
		return resp, errMachineSocket
	}
	ctx, cancel := context.WithTimeout(ctx, machineSocketLifetime)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", path)
	if err != nil {
		return resp, errMachineSocket
	}
	defer conn.Close()
	unixConn, ok := conn.(*net.UnixConn)
	if !ok || !machineSocketSameUser(unixConn) {
		return resp, errMachineSocket
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	deadline, _ := ctx.Deadline()
	if conn.SetDeadline(deadline) != nil || writeMachineSocketFrame(conn, req) != nil || readMachineSocketFrame(conn, &resp) != nil {
		return machineSocketResponse{}, errMachineSocket
	}
	return resp, nil
}
