package client

import (
	"testing"
	"time"
)

// TestExpirationFromTTL pins the opt-in decay contract (#523): a
// non-positive ttl yields the zero time.Time (encoded as an absent wire
// expiration), while a positive ttl materialises an absolute expiration
// at now+ttl. The relative-TTL convenience methods (PutVertex, AddEdge,
// PutEdge) route through this helper, so an omitted/zero TTL stores a
// vertex/edge permanently rather than injecting a hidden default.
func TestExpirationFromTTL(t *testing.T) {
	t.Run("zero ttl is permanent", func(t *testing.T) {
		if got := expirationFromTTL(0); !got.IsZero() {
			t.Fatalf("expirationFromTTL(0) = %v, want zero time", got)
		}
	})
	t.Run("negative ttl is permanent", func(t *testing.T) {
		if got := expirationFromTTL(-time.Hour); !got.IsZero() {
			t.Fatalf("expirationFromTTL(-1h) = %v, want zero time", got)
		}
	})
	t.Run("positive ttl materialises now+ttl", func(t *testing.T) {
		const ttl = time.Minute
		before := time.Now().Add(ttl)
		got := expirationFromTTL(ttl)
		after := time.Now().Add(ttl)
		if got.IsZero() {
			t.Fatalf("expirationFromTTL(%v) = zero time, want absolute expiration", ttl)
		}
		if got.Before(before) || got.After(after) {
			t.Fatalf("expirationFromTTL(%v) = %v, want within [%v, %v]", ttl, got, before, after)
		}
	})
	t.Run("explicit sample is used exactly", func(t *testing.T) {
		sampledAt := time.Date(2026, 8, 13, 1, 2, 3, 4, time.UTC)
		if got, want := expirationFromTTLAt(time.Minute, sampledAt), sampledAt.Add(time.Minute); !got.Equal(want) {
			t.Fatalf("expirationFromTTLAt = %v, want %v", got, want)
		}
	})
}
