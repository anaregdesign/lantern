package client

import (
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"
)

// expirationFromTTL converts a relative TTL into the absolute expiration
// the wire carries. A non-positive ttl means "no expiration" (permanent):
// it yields the zero time.Time, which omits the wire expiration field
// and is stored by the server as never-expiring (see #523).
// Decay is therefore strictly opt-in via a positive
// ttl. This keeps the relative-TTL convenience methods consistent with the
// absolute *At variants, which already treat a zero expiration as permanent.
func expirationFromTTL(ttl time.Duration) time.Time {
	return expirationFromTTLAt(ttl, time.Now())
}

func expirationFromTTLAt(ttl time.Duration, observedAt time.Time) time.Time {
	if ttl <= 0 {
		return time.Time{}
	}
	return observedAt.Add(ttl)
}

// expirationTimestamp omits the wire field when the SDK expiration is zero.
func expirationTimestamp(expiration time.Time) *timestamppb.Timestamp {
	if expiration.IsZero() {
		return nil
	}
	return timestamppb.New(expiration)
}
