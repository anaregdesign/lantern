package peerauth

import (
	"bytes"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// closeStoreForTest reports owned lease cleanup failures without replacing the
// test's original admission or persistence failure.
func closeStoreForTest(t testing.TB, store *Store) {
	t.Helper()
	if err := store.Close(); err != nil {
		t.Errorf("close membership store: %v", err)
	}
}

func TestStoreFixedTopologyRenewalRejectsLiveExpansionAndRemoval(t *testing.T) {
	for _, change := range []string{"expand", "replace", "remove"} {
		t.Run(change, func(t *testing.T) {
			m, key, options, _ := membershipFixture(t)
			other := Member{ID: [16]byte{8}, Identity: "spiffe://lantern.test/node-b", SPKI: [32]byte{9}, Origin: "https://localhost:6382"}
			if change == "remove" {
				m.Members = append(m.Members, other)
			}
			options.FixedMembers = slices.Clone(m.Members)
			raw := signFixture(t, m, key)
			store, err := CreateStore(options, raw)
			if err != nil {
				t.Fatal(err)
			}
			defer closeStoreForTest(t, store)
			if store.FixedMemberCount() != len(m.Members) {
				t.Fatal("original topology not pinned")
			}
			// A correctly signed ordinary renewal still advances the durable floor.
			m.Version++
			if err := store.Apply(signFixture(t, m, key)); err != nil {
				t.Fatal("fixed renewal failed", err)
			}
			before, err := os.ReadFile(options.Path)
			if err != nil {
				t.Fatal(err)
			}
			m.Version++
			m.CohortRevision++
			switch change {
			case "expand":
				m.Members = append(m.Members, other)
			case "replace":
				m.Members = []Member{other}
			case "remove":
				m.Members = m.Members[:1]
			}
			if err := store.Apply(signFixture(t, m, key)); !errors.Is(err, ErrMembership) || store.FaultReason() != "membership_topology" {
				t.Fatal("changed fixed topology retained peer authority", err)
			}
			after, err := os.ReadFile(options.Path)
			if err != nil || !bytes.Equal(before, after) {
				t.Fatal("refused topology changed durable membership", err)
			}
			if _, _, err := store.Member(options.FixedMembers[0].Identity); err == nil {
				t.Fatal("topology fault retained inbound authority")
			}
			if _, err := store.Origins(); err == nil {
				t.Fatal("topology fault retained outbound authority")
			}
			if _, err := store.PumpOrigins(); !errors.Is(err, ErrMembership) {
				t.Fatal("rejected topology became a successful scheduling result", err)
			}
		})
	}
	t.Run("construction and reopen pin original members", func(t *testing.T) {
		m, key, options, _ := membershipFixture(t)
		options.FixedMembers = slices.Clone(m.Members)
		wrong := options
		wrong.FixedMembers = slices.Clone(m.Members)
		wrong.FixedMembers[0].Origin = "https://localhost:6382"
		if _, err := CreateStore(wrong, signFixture(t, m, key)); !errors.Is(err, ErrMembership) {
			t.Fatal("fresh state accepted foreign fixed topology", err)
		}
		store, err := CreateStore(options, signFixture(t, m, key))
		if err != nil {
			t.Fatal(err)
		}
		options.FixedMembers[0].Origin = "https://localhost:6382"
		m.Version++
		if err := store.Apply(signFixture(t, m, key)); err != nil {
			t.Fatal("caller changed owned immutable topology", err)
		}
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := ResumeStore(options); !errors.Is(err, ErrMembership) {
			t.Fatal("reopen accepted different fixed topology", err)
		}
	})
}

func TestStorePersistedVersionFloorAndExpiredRecovery(t *testing.T) {
	m, key, options, now := membershipFixture(t)
	raw := signFixture(t, m, key)
	s, err := CreateStore(options, raw)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ResumeStore(options); err == nil {
		t.Fatal("path ownership not enforced")
	}
	m.Version = 2
	newer := signFixture(t, m, key)
	if err := s.Apply(newer); err != nil {
		t.Fatal("higher membership revision failed", err)
	}
	if err := s.Apply(newer); err != nil {
		t.Fatal("idempotent membership replay failed", err)
	}
	if s.Apply(raw) == nil {
		t.Fatal("older membership revision accepted")
	}
	equivocation := m
	equivocation.ExpiresAt = equivocation.ExpiresAt.Add(time.Second)
	if s.Apply(signFixture(t, equivocation, key)) == nil {
		t.Fatal("same-version renewal accepted")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(2 * time.Minute)
	s, err = ResumeStore(options)
	if err != nil {
		t.Fatal("expired checkpoint lost version floor", err)
	}
	defer func() { _ = s.Close() }()
	if _, _, err := s.Member(m.Members[0].Identity); err == nil || s.Apply(raw) == nil {
		t.Fatal("expired/rollback membership admitted")
	}
	m.Version = 3
	m.IssuedAt, m.ExpiresAt = *now, now.Add(time.Minute)
	if s.Apply(signFixture(t, m, key)) != nil {
		t.Fatal("fresh signed update rejected")
	}
	if _, _, err := s.Member(m.Members[0].Identity); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(-time.Second)
	if _, _, err := s.Member(m.Members[0].Identity); err == nil {
		t.Fatal("backwards clock retained authority")
	}
}

func TestStoreRefusesLostDamagedOrPartialCheckpoint(t *testing.T) {
	m, key, options, _ := membershipFixture(t)
	raw := signFixture(t, m, key)
	s, err := CreateStore(options, raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := CreateStore(options, raw); err == nil {
		t.Fatal("fresh genesis overwrote previous state")
	}
	if err := os.WriteFile(options.Path, []byte(checkpointMagic), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := ResumeStore(options); err == nil {
		t.Fatal("damaged state accepted")
	}
	if err := os.Remove(options.Path); err != nil {
		t.Fatal(err)
	}
	if _, err := ResumeStore(options); err == nil {
		t.Fatal("lost state created anonymous fallback")
	}
}

func TestStoreLocalRemovalStopsAllPeerAuthority(t *testing.T) {
	m, key, options, _ := membershipFixture(t)
	options.Self = m.Members[0]
	other := Member{ID: [16]byte{8}, Identity: "spiffe://lantern.test/node-b", SPKI: [32]byte{9}, Origin: "https://localhost:6382"}
	m.Members = append(m.Members, other)
	s, err := CreateStore(options, signFixture(t, m, key))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if origins, err := s.Origins(); err != nil || len(origins) != 1 || origins[0] != other.Origin {
		t.Fatal("self-filter failed", origins, err)
	}
	m.Version++
	m.CohortRevision++
	m.Members = []Member{other}
	if err := s.Apply(signFixture(t, m, key)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Member(other.Identity); err == nil {
		t.Fatal("removed local member kept inbound authority")
	}
	if _, err := s.Origins(); err == nil {
		t.Fatal("removed local member kept outbound authority")
	}
}

func TestStorePumpOriginsOnSelectedWithdrawal(t *testing.T) {
	for _, tc := range []struct {
		name    string
		replace bool
	}{
		{name: "omission_then_roster_expiry"},
		{name: "replacement_then_certificate_expiry", replace: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, key, options, now := membershipFixture(t)
			options.Self = m.Members[0]
			remote := Member{ID: [16]byte{8}, Identity: "spiffe://lantern.test/node-b", SPKI: [32]byte{9}, Origin: "https://localhost:6382"}
			m.Members = append(m.Members, remote)
			expiry, certEnd := m.ExpiresAt, m.ExpiresAt.Add(time.Minute)
			if tc.replace {
				certEnd = m.IssuedAt.Add(30 * time.Second)
				expiry = certEnd
			}
			options.SelfCertificates = []CertificateWindow{{Start: m.IssuedAt, End: certEnd}}
			available, samples := true, 0
			options.TimeBounds = func() (time.Time, time.Time, error) {
				samples++
				if !available {
					return time.Time{}, time.Time{}, errors.New("test time unavailable")
				}
				return *now, *now, nil
			}
			store, err := CreateStore(options, signFixture(t, m, key))
			if err != nil {
				t.Fatal(err)
			}
			defer closeStoreForTest(t, store)
			expect := func(phase string, wantErr error, want ...string) {
				t.Helper()
				prior := samples
				got, err := store.PumpOrigins()
				if !errors.Is(err, wantErr) || !slices.Equal(got, want) || samples != prior+1 {
					t.Fatalf("%s: PumpOrigins = %v, %v using %d time samples; want %v, %v using one",
						phase, got, err, samples-prior, want, wantErr)
				}
			}

			expect("enrolled", nil, remote.Origin)
			m.Version++
			m.CohortRevision++
			m.Members = []Member{remote}
			if tc.replace {
				replacement := options.Self
				replacement.SPKI = [32]byte{7}
				m.Members = []Member{replacement, remote}
			}
			if err := store.Apply(signFixture(t, m, key)); err != nil {
				t.Fatal(err)
			}
			expect("selected withdrawal", nil)
			if _, err := store.Origins(); !errors.Is(err, ErrMembership) {
				t.Fatalf("withdrawn endpoint retained authority: %v", err)
			}
			available = false
			expect("unavailable time", ErrMembership)
			available = true
			*now = expiry.Add(-ClockMargin)
			expect("expired", ErrMembership)
		})
	}
}

func TestStorePrivateFaultReasonIsLatchedAndReadOnly(t *testing.T) {
	for _, cause := range []string{"clock_rollback", "checkpoint_failure", "closed"} {
		t.Run(cause, func(t *testing.T) {
			m, key, options, now := membershipFixture(t)
			calls := 0
			options.Now = func() time.Time { calls++; return *now }
			store, err := CreateStore(options, signFixture(t, m, key))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = store.Close() }()
			before := calls
			if store.FaultReason() != "none" || calls != before {
				t.Fatal("healthy diagnostic sampled time")
			}
			switch cause {
			case "clock_rollback":
				*now = now.Add(-time.Second)
				if _, _, err := store.Member(m.Members[0].Identity); err == nil {
					t.Fatal("rollback did not fence authority")
				}
			case "checkpoint_failure":
				if err := os.Remove(options.Path); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(options.Path, 0700); err != nil {
					t.Fatal(err)
				}
				m.Version++
				if store.Apply(signFixture(t, m, key)) == nil {
					t.Fatal("failed checkpoint retained authority")
				}
			case "closed":
				if err := store.Close(); err != nil {
					t.Fatal(err)
				}
			}
			before = calls
			wall, digest := store.lastWall, store.current.digest
			for range 10 {
				if store.FaultReason() != cause {
					t.Fatal("latched fault lost its private category")
				}
			}
			if calls != before || store.lastWall != wall || store.current.digest != digest {
				t.Fatal("inspection changed time/state")
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			if store.FaultReason() != cause {
				t.Fatal("cleanup overwrote the original fault")
			}
		})
	}
}

func TestCurrentDataStoreUsesWholeTimeInterval(t *testing.T) {
	m, key, options, now := membershipFixture(t)
	m.Domain.AuthMode, m.Domain.SecurityGeneration = "oidc", [16]byte{1}
	m.Domain.CurrentProfile = "current-v2:" + strings.Repeat("ab", 32)
	options.Domain = m.Domain
	low, high := *now, now.Add(time.Second)
	var sourceErr error
	options.TimeBounds = func() (time.Time, time.Time, error) { return low, high, sourceErr }
	// This scalar port is for TLS/deadlines only; it must never seed rollback.
	options.Now = func() time.Time {
		if sourceErr != nil {
			return time.Unix(0, int64(^uint64(0)>>1)).UTC()
		}
		return high
	}
	raw := signFixture(t, m, key)
	for _, missing := range []string{"interval", "verification"} {
		candidate := options
		if missing == "interval" {
			candidate.TimeBounds = nil
		} else {
			candidate.Now = nil
		}
		if s, err := CreateStore(candidate, raw); err == nil {
			closeStoreForTest(t, s)
			t.Fatal("current clock fell back", missing)
		}
	}
	for _, invalid := range []string{"before_not_before", "expiry_equality", "zero_low", "zero_high", "inverted", "source_error"} {
		t.Run("fresh_"+invalid, func(t *testing.T) {
			low, high, sourceErr = *now, now.Add(time.Second), nil
			switch invalid {
			case "before_not_before":
				low = now.Add(-time.Nanosecond)
			case "expiry_equality":
				high = m.ExpiresAt.Add(-ClockMargin)
			case "zero_low":
				low = time.Time{}
			case "zero_high":
				high = time.Time{}
			case "inverted":
				low = high.Add(time.Nanosecond)
			case "source_error":
				sourceErr = errors.New("no qualified sample")
			}
			if s, err := CreateStore(options, raw); err == nil {
				closeStoreForTest(t, s)
				t.Fatal("invalid interval created membership")
			}
			if _, err := os.Stat(options.Path); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("declined creation published a checkpoint", err)
			}
		})
	}
	low, high, sourceErr = *now, now.Add(time.Second), nil
	s, err := CreateStore(options, raw)
	if err != nil {
		t.Fatal(err)
	}
	defer closeStoreForTest(t, s)
	before, err := os.ReadFile(options.Path)
	if err != nil {
		t.Fatal(err)
	}
	check := func(want bool) {
		t.Helper()
		_, _, memberErr := s.Member(m.Members[0].Identity)
		_, _, originErr := s.MemberAtOrigin(m.Members[0].Origin)
		_, originsErr := s.Origins()
		if (memberErr == nil) != want || (originErr == nil) != want || (originsErr == nil) != want {
			t.Fatal("interval admission", want, memberErr, originErr, originsErr)
		}
	}
	check(true)
	low, high = low.Add(time.Millisecond), high.Add(-time.Millisecond)
	check(true)
	sourceErr = errors.New("temporarily no qualified interval")
	check(false)
	if s.Apply(raw) == nil || s.FaultReason() != "none" {
		t.Fatal("source loss ignored or latched")
	}
	sourceErr = nil
	check(true)
	for _, invalid := range []string{"before_not_before", "expiry_equality", "source_error"} {
		low, high, sourceErr = *now, now.Add(time.Second), nil
		next := m
		next.Version++
		switch invalid {
		case "before_not_before":
			next.IssuedAt = low.Add(time.Nanosecond)
		case "expiry_equality":
			high = next.ExpiresAt.Add(-ClockMargin)
		case "source_error":
			sourceErr = errors.New("no qualified interval")
		}
		if s.Apply(signFixture(t, next, key)) == nil {
			t.Fatal("invalid Apply published", invalid)
		}
		after, err := os.ReadFile(options.Path)
		if err != nil || !bytes.Equal(before, after) || s.current.manifest.Version != m.Version || s.FaultReason() != "none" {
			t.Fatal("declined Apply changed checkpoint/floor", invalid, err)
		}
	}
	low, high, sourceErr = *now, now.Add(time.Second), nil
	check(true)
	m.Version++
	if s.Apply(signFixture(t, m, key)) != nil {
		t.Fatal("valid higher revision refused after interval recovery")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	low, high = m.ExpiresAt, m.ExpiresAt.Add(time.Second)
	resumed, err := ResumeStore(options)
	if err != nil {
		t.Fatal("expired checkpoint floor was lost", err)
	}
	defer closeStoreForTest(t, resumed)
	if _, _, err := resumed.Member(m.Members[0].Identity); err == nil || resumed.current.manifest.Version != m.Version {
		t.Fatal("expired resume authorized or lost its floor")
	}
}

func TestCurrentDataIntervalCannotRepairPermanentStoreFault(t *testing.T) {
	for _, fault := range []string{"checkpoint_failure", "closed"} {
		t.Run(fault, func(t *testing.T) {
			m, key, options, now := membershipFixture(t)
			m.Domain.AuthMode, m.Domain.SecurityGeneration = "oidc", [16]byte{1}
			m.Domain.CurrentProfile = "current-v2:" + strings.Repeat("ab", 32)
			options.Domain = m.Domain
			low, high := *now, now.Add(time.Second)
			options.TimeBounds = func() (time.Time, time.Time, error) { return low, high, nil }
			s, err := CreateStore(options, signFixture(t, m, key))
			if err != nil {
				t.Fatal(err)
			}
			defer closeStoreForTest(t, s)
			if fault == "closed" {
				closeStoreForTest(t, s)
			} else {
				if err := os.Remove(options.Path); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(options.Path, 0700); err != nil {
					t.Fatal(err)
				}
				m.Version++
				if s.Apply(signFixture(t, m, key)) == nil {
					t.Fatal("failed checkpoint accepted")
				}
			}
			low, high = low.Add(time.Millisecond), high.Add(-time.Millisecond)
			if _, _, err := s.Member(m.Members[0].Identity); err == nil || s.FaultReason() != fault {
				t.Fatal("valid interval cleared permanent fault", fault, err)
			}
		})
	}
}

func TestStorePreservesSignedCohortAcrossMissedWithdrawalAndRestart(t *testing.T) {
	initial, key, options, now := membershipFixture(t)
	store, err := CreateStore(options, signFixture(t, initial, key))
	if err != nil {
		t.Fatal(err)
	}
	defer closeStoreForTest(t, store)
	origin := initial.Members[0].Origin
	previous, err := store.admitOrigin(origin, time.Now())
	if err != nil || previous.Cohort() != initial.Cohort() {
		t.Fatalf("initial cohort admission: %v", err)
	}
	deadline := previous.ExpiresAt()
	renewal := initial
	renewal.Version++
	*now = now.Add(time.Second)
	renewal.IssuedAt, renewal.ExpiresAt = *now, now.Add(4*time.Minute)
	if err := store.Apply(signFixture(t, renewal, key)); err != nil {
		t.Fatal(err)
	}
	refreshed, err := store.admitOrigin(origin, time.Now())
	if err != nil || !refreshed.SamePeer(previous) || refreshed.Cohort() != previous.Cohort() || previous.ExpiresAt() != deadline {
		t.Fatalf("lease renewal changed the earlier cohort or deadline: %v", err)
	}
	removed := renewal
	removed.Version++
	removed.CohortRevision++
	removed.Members = []Member{{ID: [16]byte{9}, SPKI: [32]byte{8}, Identity: "spiffe://lantern.test/replacement", Origin: "https://localhost:6382"}}
	signFixture(t, removed, key) // This receiver misses the signed removal.
	returned := renewal
	returned.Version = removed.Version + 1
	returned.CohortRevision = removed.CohortRevision + 1
	if err := store.Apply(signFixture(t, returned, key)); err != nil {
		t.Fatalf("explicit successor with identical member tuple: %v", err)
	}
	if _, err := previous.CheckWithDiagnostics(t.Context()); !errors.Is(err, ErrMembership) {
		t.Fatalf("old admission survived a missed withdrawal: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = ResumeStore(options)
	if err != nil {
		t.Fatal(err)
	}
	defer closeStoreForTest(t, store)
	cohort, err := store.LiveCohort()
	if err != nil || cohort != returned.Cohort() || cohort == initial.Cohort() {
		t.Fatalf("cold restart lost the signed cohort revision: %+v/%v", cohort, err)
	}
	for _, candidate := range []Manifest{renewal, removed} {
		candidate.Version = returned.Version + 1
		if err := store.Apply(signFixture(t, candidate, key)); !errors.Is(err, ErrMembership) {
			t.Fatalf("higher lease version rolled back the restarted cohort: %v", err)
		}
	}
	equivocated := returned
	equivocated.Version++
	equivocated.Members = removed.Members
	if err := store.Apply(signFixture(t, equivocated, key)); !errors.Is(err, ErrMembership) {
		t.Fatalf("changed members reused a signed cohort revision: %v", err)
	}
	current, err := store.admitOrigin(origin, time.Now())
	if err != nil || current.Cohort() != cohort || current.SamePeer(previous) {
		t.Fatalf("refusals changed the selected live cohort or reactivated old evidence: %v", err)
	}
}

func TestCheckLocalTimeBoundsJoinsOneLiveSelfObservation(t *testing.T) {
	m, key, options, now := membershipFixture(t)
	options.Self = m.Members[0]
	options.SelfCertificates = []CertificateWindow{{Start: *now, End: now.Add(30 * time.Second)}}
	low, high := now.Add(time.Second), now.Add(2*time.Second)
	samples := 0
	options.TimeBounds = func() (time.Time, time.Time, error) {
		samples++
		return low, high, nil
	}
	store, err := CreateStore(options, signFixture(t, m, key))
	if err != nil {
		t.Fatal(err)
	}
	defer closeStoreForTest(t, store)
	before := samples
	member, cohort, checkedLow, checkedHigh, err := store.CheckLocalTimeBounds(t.Context())
	if err != nil || samples != before+1 || member != options.Self || cohort != m.Cohort() ||
		!checkedLow.Equal(low) || !checkedHigh.Equal(high) {
		t.Fatalf("checked self = %v / %+v / [%v, %v], samples %d, err %v", member, cohort, checkedLow, checkedHigh, samples-before, err)
	}
	// The signed membership lease remains live after the local certificate.
	high = options.SelfCertificates[0].End.Add(-ClockMargin)
	if member, cohort, low, high, err := store.CheckLocalTimeBounds(t.Context()); !errors.Is(err, ErrMembership) ||
		member != (Member{}) || cohort != (Cohort{}) || !low.IsZero() || !high.IsZero() {
		t.Fatalf("expired local certificate retained positive signing authority: %v / %+v / [%v, %v], %v", member, cohort, low, high, err)
	}
}
