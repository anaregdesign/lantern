package security

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestAuthorityHistoricalVersionAndBounds(t *testing.T) {
	for _, count := range []int{1, 2, 3, 4, 30, 31} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			f, keys := authorityTestFixture(t, count)
			h, op := authorityTestHeader(t, f)
			raw := authorityTestSealHeader(t, f, keys[1], h, op)
			v, err := verifyHistoricalH(f.trust, raw)
			if err != nil || v.raw != string(raw) || v.handoff.operation != op {
				t.Fatal(err)
			}
			headerBytes := binary.BigEndian.Uint32(raw[len(authorityHistoricalMagic):])
			t.Logf("voters=%d H_bytes=%d header_bytes=%d certificate_bytes=%d", count, len(raw), headerBytes, len(h.Renewal))
			var decoded authorityHistoricalHeader
			if err := json.Unmarshal(raw[len(authorityHistoricalMagic)+4:len(authorityHistoricalMagic)+4+int(headerBytes)], &decoded); err != nil || !bytes.Equal(decoded.Renewal, h.Renewal) {
				t.Fatal("binary certificate was text normalized", err)
			}
			legacy := s2cTestCluster(t, count)
			if _, err := verifyHistoricalH(legacy.trust, raw); err == nil {
				t.Fatal("v2 adopted in v1 scope")
			}
			for _, offset := range []int{0, len(authorityHistoricalMagic) - 1, len(authorityHistoricalMagic), len(raw) - 1} {
				bad := bytes.Clone(raw)
				bad[offset] ^= 1
				if _, err := verifyHistoricalH(f.trust, bad); err == nil {
					t.Fatal("tampered frame", offset)
				}
			}
			for _, n := range []int{0, len(authorityHistoricalMagic) + 3, len(raw) - 1} {
				if _, err := verifyHistoricalH(f.trust, raw[:n]); err == nil {
					t.Fatal("truncated frame", n)
				}
			}
			bounds := f.trust.bounds
			bounds.HeaderBytes = uint64(headerBytes) - 1
			if _, err := authorityHistoricalBody(decoded, op.Encode(), bounds); err == nil {
				t.Fatal("header ceiling ignored")
			}
		})
	}
}

func TestAuthorityHistoricalTimeAssociation(t *testing.T) {
	for name, edit := range map[string]func(*authorityHistoricalHeader){
		"time profile":        func(h *authorityHistoricalHeader) { h.Time.Profile[0] ^= 1 },
		"missing host epoch":  func(h *authorityHistoricalHeader) { h.Time.HostBoot = [32]byte{} },
		"other receiver boot": func(h *authorityHistoricalHeader) { h.Time.Process[0] ^= 1 },
		"sequence absent":     func(h *authorityHistoricalHeader) { h.Time.SourceSequence = 0 },
		"counter regression":  func(h *authorityHistoricalHeader) { h.Time.Counter = h.Time.StartCounter - 1 },
		"lifetime expired":    func(h *authorityHistoricalHeader) { h.Time.Counter += authorityRenewalLifetime },
		"UTC range":           func(h *authorityHistoricalHeader) { h.Time.UTCLow = 0 },
		"UTC inverted":        func(h *authorityHistoricalHeader) { h.Time.UTCLow = h.Time.UTCHigh + 1 },
		"UTC expiry equality": func(h *authorityHistoricalHeader) {
			h.Time.UTCHigh = authorityOperationalTimePremises().validUTC.high
		},
		"fake scalar consume":   func(h *authorityHistoricalHeader) { h.ConsumeUpper = h.ConsumeUpper.Add(-1) },
		"workload binding":      func(h *authorityHistoricalHeader) { h.Workloads[0] ^= 1 },
		"quorum signature":      func(h *authorityHistoricalHeader) { h.Renewal[len(h.Renewal)-1] ^= 1 },
		"wrong retry namespace": func(h *authorityHistoricalHeader) { h.ID.Namespace++ },
	} {
		t.Run(name, func(t *testing.T) {
			f, keys := authorityTestFixture(t, 3)
			h, op := authorityTestHeader(t, f)
			edit(&h)
			if _, err := verifyHistoricalH(f.trust, authorityTestSealHeader(t, f, keys[1], h, op)); err == nil {
				t.Fatal("invalid current attestation")
			}
		})
	}
}

func TestAuthorityHistoricalNativeReservationRequired(t *testing.T) {
	n, keys := authorityTestNativeCluster(t, 3)
	o := n.nodes[1]
	h, op := authorityTestHeader(t, n.fixture)
	raw := authorityTestSealHeader(t, n.fixture, keys[1], h, op)
	if _, err := o.persistSealedOriginH(raw); err == nil {
		t.Fatal("v2 H without reservation")
	}
	o.gate.Lock()
	reservation, err := o.reserveOriginLocked(h.ID, op.digest, s2cCredit{})
	o.gate.Unlock()
	if err != nil || reservation.Serial != h.Serial {
		t.Fatal(err)
	}
	digest, err := o.persistSealedOriginH(raw)
	if err != nil {
		t.Fatal(err)
	}
	n.restart(1)
	o = n.nodes[1]
	if o.originSerial != h.Serial || o.origins[digest].raw != string(raw) {
		t.Fatal("recovered H changed")
	}
	before := o.p.floor
	if again, err := o.persistSealedOriginH(raw); err != nil || again != digest || o.p.floor != before {
		t.Fatal("exact original H retried by resealing", err)
	}
	// The same bytes can first choose/apply from historical time, without any
	// new purpose or time owner. Current disclosure remains a separate path.
	n.selectValue(1, digest, 1, 2)
	n.choose(1, 1, 2)
	state, outcome, _, err := o.LookupOriginal(h.ID)
	if err != nil || state != S1Known || outcome == nil {
		t.Fatal(state, err)
	}
}

func TestAuthorityHistoricalBrowserIssueRequiresExplicitProfile(t *testing.T) {
	f, keys := authorityTestFixture(t, 3)
	h, operation := authorityTestHeader(t, f)
	low, _ := h.Time.utcTimes()
	evidence := h.Credential.Token
	evidence.Mode, evidence.Profile, evidence.Nonce = "code", "oidc-id", [32]byte{7}
	evidence.Code = CodeAuthenticationEvidence{Flow: "login", Transaction: [32]byte{8}, Exchange: [32]byte{9}, Nonce: evidence.Nonce, PKCE: [32]byte{10}, CreatedAt: low.Add(-20 * time.Second), ConsumedAt: low.Add(-10 * time.Second), ExpiresAt: low.Add(time.Minute)}
	h.Authentication.Provenance = BrowserCode
	h.Credential.Kind = "code"
	h.Credential.Enrollment, h.Credential.HumanNamespace = [32]byte{}, [32]byte{}
	h.Credential.DerivedStart = authorityCredentialStart(h.Credential)
	verification, err := evidence.Commitment()
	if err != nil {
		t.Fatal(err)
	}
	h.Credential.Verification = verification
	session := &Session{Profile: BrowserCookieProfile, IssuerConfigRevision: 1, Identity: operation.actor, CSRFDigest: strings.Repeat("b", 64), Digest: strings.Repeat("a", 64), CreatedAt: low, ExpiresAt: low.Add(MaxSessionLifetime)}
	op, err := NewS1Operation(operation.actor, operation.reviewed, S1Command{Kind: S1IssueSession, Session: session, SessionLineage: h.Lineage}, DefaultPolicyLimits())
	if err != nil {
		t.Fatal(err)
	}
	h.OperationDigest = op.digest
	explicit := authorityTestSealHeader(t, f, keys[1], h, op)
	if verified, err := verifyHistoricalH(f.trust, explicit); err != nil || verified.handoff.operation != op {
		t.Fatal("explicit browser profile lost its signed operation", err)
	}
	for _, field := range []string{"", `"profile":"",`} {
		retired := op
		retired.canonical = strings.Replace(op.canonical, `"profile":"browser_cookie",`, field, 1)
		if retired.canonical == op.canonical {
			t.Fatal("fixture did not encode a retired browser profile")
		}
		retired.digest = sha256.Sum256(retired.Encode())
		h.OperationDigest = retired.digest
		signed := authorityTestSealHeader(t, f, keys[1], h, retired)
		if _, err := verifyHistoricalH(f.trust, signed); err == nil {
			t.Fatal("signed browser issue without an explicit profile was accepted")
		}
	}
}

func TestAuthorityHistoricalWideInterval(t *testing.T) {
	f, keys := authorityTestFixture(t, 3)
	h, op := authorityTestHeader(t, f)
	h.Time.UTCLow = h.Time.UTCHigh - uint64(10_000_000_000)
	if _, err := verifyHistoricalH(f.trust, authorityTestSealHeader(t, f, keys[1], h, op)); err != nil {
		t.Fatal("wide historical interval refused despite valid deadlines", err)
	}
}
