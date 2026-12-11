//go:build unix

package security

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestMachineSocketProvisionsRotatesRevokesAndRestores(t *testing.T) {
	image, _, _ := machineImageFixture(t)
	machine := image.MachineCredentials[0].Identity
	image.MachineCredentials = nil
	dir := machineTestDirectory(t)
	keyPath := filepath.Join(dir, "key.pem")
	var publicPEM bytes.Buffer
	if err := GenerateMachineCredentialOperatorKey(keyPath, &publicPEM); err != nil {
		t.Fatal("offline key generation", err)
	}
	if err := GenerateMachineCredentialOperatorKey(keyPath, &bytes.Buffer{}); err == nil {
		t.Fatal("operator key generation overwrote existing custody")
	}
	publicPath := filepath.Join(dir, "key.pub")
	if err := os.WriteFile(publicPath, publicPEM.Bytes(), 0660); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(publicPath, 0660); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadMachineCredentialOperatorPublicKey(publicPath); err == nil {
		t.Fatal("cohort accepted a writable operator enrollment input")
	}
	if err := os.Chmod(publicPath, 0600); err != nil {
		t.Fatal(err)
	}
	public, err := LoadMachineCredentialOperatorPublicKey(publicPath)
	if err != nil {
		t.Fatal("offline public key enrollment", err)
	}
	n, owners, _ := authorityTestCompositeWithOperator(t, 3, 3, &image, nil, false, nil, public)
	owner := owners[1]
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	sock := filepath.Join(dir, "m.sock")
	s, err := bindMachineSocket(sock)
	if err != nil {
		t.Fatal(err)
	}
	s.start(ctx, owner)
	t.Cleanup(func() { _ = s.close() })
	if _, err := bindMachineSocket(sock); err == nil {
		t.Fatal("second listener replaced occupied socket")
	}

	turn := func(label, previous string, validFor time.Duration) (string, string, machineCredentialWitness) {
		t.Helper()
		authorityTestConvergeContext(t, ctx, owners)
		if err := owner.network.renewAuthority(ctx); err != nil {
			t.Fatal("qualified majority renewal", err)
		}
		var reviewed bytes.Buffer
		if err := ReviewMachineCredentialOperator(ctx, sock, &reviewed); err != nil {
			t.Fatal("review", err)
		}
		reviewPath := filepath.Join(dir, label+".review")
		if err := os.WriteFile(reviewPath, reviewed.Bytes(), 0600); err != nil {
			t.Fatal(err)
		}
		var tokenPath string
		if validFor > 0 {
			tokenPath = filepath.Join(dir, label+".secret")
		}
		var signed bytes.Buffer
		if err := SignMachineCredentialOperator(reviewPath, keyPath, machine.MachineName, previous, tokenPath, validFor, time.Minute, &signed); err != nil {
			t.Fatal("sign", err)
		}
		var token string
		if tokenPath != "" {
			raw, err := s3aReadProvisioned(tokenPath, 8192)
			if err != nil {
				t.Fatal(err)
			}
			token = string(raw)
			if bytes.Contains(signed.Bytes(), raw) {
				t.Fatal("signed change includes raw secret")
			}
		}
		changePath := filepath.Join(dir, label+".change")
		if err := os.WriteFile(changePath, signed.Bytes(), 0600); err != nil {
			t.Fatal(err)
		}
		var witness machineCredentialWitness
		if err := json.Unmarshal(signed.Bytes(), &witness); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if err := SubmitMachineCredentialOperator(ctx, sock, changePath, true, &out); !errors.Is(err, errS2CUnknown) {
			t.Fatal("status invented a result", err)
		}
		mutated := witness
		mutated.Signature[0] ^= 1
		if response, err := requestMachineOperator(ctx, sock, machineSocketRequest{Method: "apply", Witness: &mutated}); err != nil || response.Status != "refused" {
			t.Fatal("invalid signer entered native Apply", response, err)
		}
		if err := SubmitMachineCredentialOperator(ctx, sock, changePath, false, &out); err != nil {
			t.Fatal("apply", err)
		}
		confirmed := out.String()
		for _, status := range []bool{true, false} {
			out.Reset()
			if err := SubmitMachineCredentialOperator(ctx, sock, changePath, status, &out); err != nil || out.String() != confirmed {
				t.Fatal("status/retry changed the selected original", err)
			}
		}
		return token, changePath, witness
	}
	provisioned, _, p := turn("new", "", time.Hour)
	check := func(o *authorityOriginOwner, token string, expected bool) {
		t.Helper()
		k := o.network.kernel
		k.gate.Lock()
		defer k.gate.Unlock()
		_, _, known := k.replayState.projection.snapshot.MachineAccess(token, p.Change.NotBefore)
		if known != expected || bytes.Contains(k.replayState.projection.snapshot.image, []byte(token)) {
			t.Fatal("incorrect credential admission or leaked raw bearer")
		}
	}
	check(owner, provisioned, true)
	authorityTestConvergeContext(t, ctx, owners)
	if err := owner.network.renewAuthority(ctx); err != nil {
		t.Fatal("renew after provision", err)
	}
	current := &CurrentAuthority{origin: owner}
	admission, err := current.Admit(ctx, machineSocketTestCredential(provisioned))
	if err != nil || admission.Identity() != machine || admission.Authentication().Class != MachineActor ||
		!admission.Access().Allows(VertexRead, "orders:public:1") {
		t.Fatal("selected machine credential did not enter ordinary data admission", err)
	}
	if err := current.currentAdmission(ctx, admission, true); !errors.Is(err, ErrPermissionDenied) {
		t.Fatal("selected machine credential obtained human management authority", err)
	}
	rotated, _, rotation := turn("rotate", p.Change.Replacement.Digest, time.Hour)
	check(owner, provisioned, false)
	check(owner, rotated, true)
	if err := admission.Check(ctx, time.Time{}); err == nil {
		t.Fatal("old machine admission survived installed rotation")
	}
	_, revokedPath, revoke := turn("revoke", rotation.Change.Replacement.Digest, 0)
	check(owner, rotated, false)
	authorityTestConvergeContext(t, ctx, owners)
	for _, peer := range owners {
		check(peer, provisioned, false)
		check(peer, rotated, false)
	}
	floors, err := owner.network.Floors()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.close(); err != nil {
		t.Fatal(err)
	}
	if err = owner.network.Close(); err != nil {
		t.Fatal(err)
	}
	restarted, err := resumeS3AOwner(n.configs[1], floors)
	if err != nil {
		t.Fatal("historical machine H did not replay", err)
	}
	n.nodes[1] = restarted
	originKey, err := loadAuthorityOriginKey(n.configs[1], filepath.Join(filepath.Dir(n.configs[1].Identity.VotingKey), "origin.key"))
	if err != nil {
		t.Fatal(err)
	}
	resumed, err := attachAuthorityOrigin(restarted, originKey, "https://admin.example")
	if err != nil {
		t.Fatal(err)
	}
	check(resumed, rotated, false)
	op, err := machineCredentialOperation(revoke)
	if err != nil {
		t.Fatal(err)
	}
	proof, err := resumed.machineResultLocked(op, revoke.Change)
	if err != nil || !proof.Applied || proof.Slot != revoke.Change.Slot+1 || restarted.receiver.active != nil {
		t.Fatal("replay changed original or reused current authority", err)
	}
	if _, err := os.Stat(revokedPath); err != nil {
		t.Fatal(err)
	}
}

type machineSocketTestCredential string

func (c machineSocketTestCredential) VerifyCurrentCredential(context.Context, CurrentCredentialView) (CurrentCredentialFacts, error) {
	digest, ok := MachineTokenDigest(string(c))
	if !ok {
		return CurrentCredentialFacts{}, ErrPermissionDenied
	}
	return CurrentCredentialFacts{MachineDigest: digest}, nil
}

func TestMachineSocketRejectsUntrustedPath(t *testing.T) {
	dir := machineTestDirectory(t)
	if validMachineSocketPath(filepath.Join(dir, "m.sock\x00foreign")) {
		t.Fatal("NUL socket path allowed")
	}
	if err := os.Chmod(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if validateMachineSocketParent(filepath.Join(dir, "m.sock")) {
		t.Fatal("world-accessible socket parent allowed")
	}
	symlink := filepath.Join(machineTestDirectory(t), "alias")
	if err := os.Symlink(dir, symlink); err != nil {
		t.Fatal(err)
	}
	if validateMachineSocketParent(filepath.Join(symlink, "m.sock")) {
		t.Fatal("symlink socket parent allowed")
	}
}

func machineTestDirectory(t *testing.T) string {
	t.Helper()
	tmp, err := filepath.EvalSymlinks(os.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp(tmp, "lm-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}
