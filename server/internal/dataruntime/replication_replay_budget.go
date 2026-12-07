package dataruntime

import (
	"context"
	"errors"
	"math"
	"unsafe"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/mutationlog"
	"github.com/anaregdesign/lantern/server/internal/peerauth"
	"github.com/anaregdesign/lantern/server/internal/rpcwire"
)

func newNativeReplayBudget(capacity int) (*mutationlog.ReplayBudget, error) {
	const windows = 2
	const referenceBytes = uint64(unsafe.Sizeof(relayOrigin{}))
	const bytesPerEntry = uint64(unsafe.Sizeof(mutationlog.Entry{})) + referenceBytes
	if capacity <= 0 || uint64(capacity) > math.MaxUint64/(windows*bytesPerEntry) {
		return nil, errors.New("invalid relay capacity for native replay budgeting")
	}
	return mutationlog.NewReplayBudget(windows*uint64(capacity)*bytesPerEntry, referenceBytes)
}

func newNativeLiveQueueBudgets(buffer int) (public, peer *mutationlog.LiveQueueBudget, err error) {
	// OIDC has eight concurrent public outputs. OFF can instead lend bytes
	// from its shared transport pool. A signed member can concurrently run a
	// steady Pump and an ordinary anti-entropy catch-up against this donor.
	const publicQueues = 8
	const peerQueues = 2 * (peerauth.MaxMembers - 1)
	bytes, err := mutationlog.LiveQueueBytes(buffer)
	if err != nil {
		return nil, nil, err
	}
	if bytes > uint64(math.MaxInt)/(publicQueues+peerQueues) {
		return nil, nil, errors.New("native relay queue capacity exceeds addressable bytes")
	}
	return mutationlog.NewLiveQueueBudget(publicQueues * bytes), mutationlog.NewLiveQueueBudget(peerQueues * bytes), nil
}

func (s *Replication) signedSubscriptionRelay(ctx context.Context) *tarpRelay {
	// The private peer HTTP handler already owns the signed request lifetime.
	// Only a native request carrying that admission uses the shared pool.
	if _, authenticated := peerauth.AdmissionFromContext(ctx); !authenticated || s.runtime == nil {
		return nil
	}
	return s.runtime.tarp
}

func (s *Replication) subscribeOrdinary(ctx context.Context, fromLocalSeq uint64, cursor map[string]uint64) (*mutationlog.Subscription, error) {
	filter := s.cursorEntryFilter(cursor)
	relay := s.signedSubscriptionRelay(ctx)
	if relay == nil {
		return s.log.SubscribeStream(fromLocalSeq, filter)
	}
	if err := ctx.Err(); err != nil {
		return nil, rpcwire.ContextError(err)
	}
	if relay.relayDeliveryBudget == nil || relay.ordinaryReplay == nil || relay.peerLiveQueues == nil {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("native subscription budget unavailable"))
	}
	subscription, err := s.log.SubscribeStreamWithTickets(fromLocalSeq, filter, relay.ordinaryReplay, relay.peerLiveQueues.Reserve)
	if errors.Is(err, mutationlog.ErrLiveQueueBudgetExceeded) {
		return nil, connect.NewError(connect.CodeResourceExhausted, err)
	}
	if pressure := replayBudgetRPCError(err); pressure != nil {
		return nil, pressure
	}
	return subscription, err
}

func replicationDeliveryReadError(err error) error {
	switch {
	case errors.Is(err, mutationlog.ErrSubscriptionLost), errors.Is(err, mutationlog.ErrGapped), errors.Is(err, mutationlog.ErrClosed):
		// The next committed cursor check alone can prove missing history.
		return replicationStreamClosedError()
	case errors.Is(err, mutationlog.ErrWALIndeterminate), errors.Is(err, mutationlog.ErrPublicationInterrupted):
		return publicationGapError()
	case errors.Is(err, mutationlog.ErrInvalidLiveTicket):
		return connect.NewError(connect.CodeDataLoss, err)
	case errors.Is(err, errRelayDeliveryBudget):
		return connect.NewError(connect.CodeResourceExhausted, err)
	default:
		if pressure := replayBudgetRPCError(err); pressure != nil {
			return pressure
		}
		return graphReadError(err)
	}
}

func replayBudgetRPCError(err error) error {
	if errors.Is(err, mutationlog.ErrReplayBudgetExceeded) {
		return connect.NewError(connect.CodeResourceExhausted, err)
	}
	return nil
}
