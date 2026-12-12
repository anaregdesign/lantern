package security

import (
	"bytes"
	"crypto/ed25519"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"
)

func TestOperatorMachineCredentialChange(t *testing.T) {
	image, originalToken, now := machineImageFixture(t)
	original := image.MachineCredentials[0]
	image.MachineCredentials = nil
	state := s1Fixture(t, image)
	scope := [32]byte{42}
	public, signer, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	operator := [ed25519.PublicKeySize]byte(public)
	high := now.Add(time.Second)
	change := func(s *S1ApplyState, predecessor string, replacement *MachineCredential) machineCredentialChange {
		return machineCredentialChange{Version: machineCredentialChangeVersion, Scope: scope, Reviewed: s.projection.cut,
			Prefix: s.prefix, Slot: s.slot, Origin: 1, NotBefore: now, ExpiresAt: now.Add(time.Minute), Identity: original.Identity,
			ReplacesDigest: predecessor, Replacement: replacement}
	}
	sign := func(t *testing.T, c machineCredentialChange) machineCredentialWitness {
		t.Helper()
		signingBytes, err := c.signingBytes()
		if err != nil {
			t.Fatal(err)
		}
		return machineCredentialWitness{c, [ed25519.SignatureSize]byte(ed25519.Sign(signer, signingBytes))}
	}
	assess := func(t *testing.T, s *S1ApplyState, w machineCredentialWitness) *S1Projection {
		t.Helper()
		p, err := assessMachineCredentialChange(s, w, operator, scope, now, high)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	provision := sign(t, change(state, "", &original))
	p := assess(t, state, provision)
	if _, _, active := p.snapshot.MachineAccess(originalToken, now); !active || p.cut == state.projection.cut || len(state.projection.snapshot.machines) != 0 {
		t.Fatal("credential provisioning did not make an independent successor")
	}
	if bytes.Contains(p.snapshot.image, []byte(originalToken)) {
		t.Fatal("raw bearer reached the durable image")
	}
	got := p.Image()
	got.MachineCredentials = nil
	if !reflect.DeepEqual(got, state.projection.Image()) || !reflect.DeepEqual(p.lineage, state.projection.lineage) {
		t.Fatal("credential operation changed non-machine authority")
	}
	if replay := assess(t, state, provision); replay.cut != p.cut || !bytes.Equal(replay.snapshot.image, p.snapshot.image) {
		t.Fatal("credential operation replay changed the certified successor")
	}

	previous := s1Apply(t, state, nil).State
	if previous.projection.cut != state.projection.cut {
		t.Fatal("fixture did not preserve semantic cut")
	}
	if _, err = assessMachineCredentialChange(previous, provision, operator, scope, now, high); !errors.Is(err, ErrRevisionConflict) {
		t.Fatalf("operator proof carried to a different native prefix: %v", err)
	}
	previous.projection = p

	replacementToken, err := NewMachineToken()
	if err != nil {
		t.Fatal(err)
	}
	replacement := original
	replacement.Digest, _ = MachineTokenDigest(replacementToken)
	rotation := sign(t, change(previous, original.Digest, &replacement))
	p = assess(t, previous, rotation)
	if _, _, active := p.snapshot.MachineAccess(originalToken, now); active {
		t.Fatal("predecessor survived rotation")
	}
	if _, _, active := p.snapshot.MachineAccess(replacementToken, now); !active || bytes.Contains(p.snapshot.image, []byte(replacementToken)) {
		t.Fatal("replacement unavailable or raw material entered durable image")
	}

	rotated := s1Apply(t, previous, nil).State
	rotated.projection = p
	revoke := sign(t, change(rotated, replacement.Digest, nil))
	p = assess(t, rotated, revoke)
	if _, _, active := p.snapshot.MachineAccess(replacementToken, now); active || len(p.Image().MachineCredentials) != 0 {
		t.Fatal("revoked credential survived")
	}

	t.Run("exact-proof", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			edit func(*machineCredentialWitness, *[32]byte, *[32]byte, *time.Time, *time.Time)
		}{
			{"signature", func(w *machineCredentialWitness, _, _ *[32]byte, _, _ *time.Time) { w.Signature[0] ^= 1 }},
			{"operator", func(_ *machineCredentialWitness, k, _ *[32]byte, _, _ *time.Time) { *k = [32]byte{} }},
			{"scope", func(_ *machineCredentialWitness, _, s *[32]byte, _, _ *time.Time) { s[0] ^= 1 }},
			{"start", func(_ *machineCredentialWitness, _, _ *[32]byte, low, _ *time.Time) { *low = low.Add(-time.Nanosecond) }},
			{"expiry", func(w *machineCredentialWitness, _, _ *[32]byte, _ *time.Time, high *time.Time) {
				*high = w.Change.ExpiresAt
			}},
			{"signed intent", func(w *machineCredentialWitness, _, _ *[32]byte, _, _ *time.Time) {
				m := *w.Change.Replacement
				m.Digest = replacement.Digest
				w.Change.Replacement = &m
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				w, k, s, a, b := provision, operator, scope, now, high
				tc.edit(&w, &k, &s, &a, &b)
				if _, err := assessMachineCredentialChange(state, w, k, s, a, b); !errors.Is(err, ErrPermissionDenied) {
					t.Fatalf("invalid operator proof accepted: %v", err)
				}
			})
		}
	})

	t.Run("bindings-and-budget", func(t *testing.T) {
		if _, err := assessMachineCredentialChange(previous, sign(t, change(previous, "", &original)), operator, scope, now, high); !errors.Is(err, ErrRevisionConflict) {
			t.Fatalf("duplicate digest accepted: %v", err)
		}
		mismatch := change(previous, original.Digest, nil)
		mismatch.Identity.MachineName = "another_worker"
		if _, err := assessMachineCredentialChange(previous, sign(t, mismatch), operator, scope, now, high); !errors.Is(err, ErrRevisionConflict) {
			t.Fatalf("predecessor owned by a different machine accepted: %v", err)
		}
		mismatch = change(state, "", &original)
		mismatch.Identity.MachineName = "another_worker"
		if _, err := mismatch.signingBytes(); !errors.Is(err, ErrS1Contract) {
			t.Fatalf("replacement bound to a different machine accepted: %v", err)
		}
		future := original
		future.CreatedAt = now.Add(time.Second)
		if _, err := assessMachineCredentialChange(state, sign(t, change(state, "", &future)), operator, scope, now, high); !errors.Is(err, ErrPermissionDenied) {
			t.Fatalf("future credential allowed: %v", err)
		}
		full := state.projection.Image()
		for i := range MaxMachineCredentials {
			m := original
			m.Digest = fmt.Sprintf("%064x", i)
			full.MachineCredentials = append(full.MachineCredentials, m)
		}
		fullState := s1Fixture(t, full)
		if _, err := assessMachineCredentialChange(fullState, sign(t, change(fullState, "", &replacement)), operator, scope, now, high); !errors.Is(err, ErrControlReserve) {
			t.Fatalf("credential count over its bound accepted: %v", err)
		}
		assess(t, fullState, sign(t, change(fullState, full.MachineCredentials[0].Digest, &replacement)))

		restricted := *previous
		restricted.configuration.Capacity.ImageBytes = uint32(len(previous.projection.snapshot.image))
		restricted.configuration.Capacity.RestrictiveImageBytes = 1
		if _, err := assessMachineCredentialChange(&restricted, rotation, operator, scope, now, high); !errors.Is(err, ErrControlReserve) {
			t.Fatalf("new credential used reserved capacity: %v", err)
		}
		assess(t, &restricted, sign(t, change(&restricted, original.Digest, nil)))
	})
}
