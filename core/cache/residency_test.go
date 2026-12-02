package cache

import (
	"slices"
	"testing"
	"time"
)

func TestPrepareColdExpirationChangesVerifiesAllSlotsBeforeCommit(t *testing.T) {
	now := time.Unix(100, 0)
	old, next := now.Add(time.Hour), now.Add(2*time.Hour)
	store := NewCache[string, string](0)
	store.SetValueLoader(func(key string, expiry time.Time) (string, error) {
		if !expiry.Equal(next) {
			t.Errorf("loader for %q got deadline %v, want %v", key, expiry, next)
		}
		return key + " stored", nil
	})
	store.PutWithExpiration("finite", "original", old)
	store.PutWithExpiration("permanent", "original", time.Time{})
	store.PutWithExpiration("warm", "resident", old)
	store.ReleaseValue("finite")
	store.ReleaseValue("permanent")

	change := ColdExpirationChange[string]{Key: "finite", Before: old, After: next}
	assertFinite := func(deadline time.Time) {
		t.Helper()
		value, expiry, present, cold := store.PeekResident("finite")
		if value != "" || !expiry.Equal(deadline) || !present || !cold {
			t.Fatalf("finite slot = %q/%v/%t/%t, want cold deadline %v", value, expiry, present, cold, deadline)
		}
	}
	for _, bad := range []ColdExpirationChange[string]{
		{Key: "absent", Before: old, After: next},
		{Key: "warm", Before: old, After: next},
		{Key: "permanent", Before: old, After: next},
	} {
		if commit, ok := store.PrepareColdExpirationChanges(slices.Values([]ColdExpirationChange[string]{change, bad})); commit != nil || ok {
			t.Fatalf("mismatched preimage accepted for %q", bad.Key)
		}
		assertFinite(old)
	}
	changes := []ColdExpirationChange[string]{change, {Key: "permanent", After: next}}
	if _, ok := store.PrepareColdExpirationChanges(slices.Values(changes)); !ok {
		t.Fatal("valid proof refused")
	}
	assertFinite(old)
	commit, ok := store.PrepareColdExpirationChanges(slices.Values(changes))
	if !ok {
		t.Fatal("valid retry refused")
	}
	commit()
	assertFinite(next)
	for _, key := range []string{"finite", "permanent"} {
		if got, present, err := store.GetAtChecked(key, old); got != key+" stored" || !present || err != nil {
			t.Fatalf("at prior deadline, %q = %q/%t/%v", key, got, present, err)
		}
		if _, present, err := store.GetAtChecked(key, next); present || err != nil {
			t.Fatalf("at new deadline, %q = %t/%v", key, present, err)
		}
	}
	if got, expiry, present, cold := store.PeekResident("warm"); got != "resident" || !expiry.Equal(old) || !present || cold {
		t.Fatalf("untouched slot = %q/%v/%t/%t", got, expiry, present, cold)
	}
}

func TestColdReleasePreservesLiveMembershipWithoutLoading(t *testing.T) {
	now := time.Unix(200, 0)
	store := NewCache[string, string](0)
	store.PutWithExpiration("live", "resident", time.Time{})
	store.PutWithExpiration("expired", "resident", now)
	store.ReleaseValue("live")
	store.ReleaseValues()
	if value, _, present, cold := store.PeekResident("live"); value != "resident" || !present || cold {
		t.Fatalf("release without a loader changed membership: %q/%t/%t", value, present, cold)
	}
	store.SetValueLoader(func(key string, _ time.Time) (string, error) {
		t.Fatalf("residency operation loaded %q from the backing store", key)
		return "", nil
	})
	store.ReleaseValue("absent")
	store.ReleaseValue("live")
	store.ReleaseValue("live")
	store.ReleaseValues()
	if store.Count() != 2 {
		t.Fatal("releasing values removed physical slots")
	}
	visits := 0
	store.RangeResidentAt(now, func(key, value string, expiry time.Time, cold bool) bool {
		if key != "live" || value != "" || !expiry.IsZero() || !cold {
			t.Fatalf("live scan visited %q/%q/%v/%t", key, value, expiry, cold)
		}
		visits++
		return true
	})
	if visits != 1 {
		t.Fatalf("live resident slots = %d, want 1", visits)
	}
	store.RangeResidentAt(now, func(string, string, time.Time, bool) bool { return false })
}
