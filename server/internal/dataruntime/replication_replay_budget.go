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

func (s *Replication) subscribeOrdinary(ctx context.Context, fromLocalSeq uint64, cursor map[string]uint64) (*mutationlog.Subscription, error) {
	// The private peer HTTP handler already owns the signed request lifetime.
	// Only a native request carrying that admission uses the shared pool.
	filter := s.cursorEntryFilter(cursor)
	if _, authenticated := peerauth.AdmissionFromContext(ctx); !authenticated || s.runtime == nil || s.runtime.tarp == nil {
		return s.log.SubscribeStream(fromLocalSeq, filter)
	}
	if err := ctx.Err(); err != nil {
		return nil, rpcwire.ContextError(err)
	}
	budget := s.runtime.tarp.ordinaryReplay
	if budget == nil {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("native replay budget unavailable"))
	}
	subscription, err := s.log.SubscribeStreamWithLiveTickets(fromLocalSeq, filter, budget)
	if pressure := replayBudgetRPCError(err); pressure != nil {
		return nil, pressure
	}
	return subscription, err
}

func replicationLiveReadError(err error) error {
	switch {
	case errors.Is(err, mutationlog.ErrSubscriptionLost), errors.Is(err, mutationlog.ErrGapped), errors.Is(err, mutationlog.ErrClosed):
		// The next committed cursor check alone can prove missing history.
		return replicationStreamClosedError()
	case errors.Is(err, mutationlog.ErrWALIndeterminate), errors.Is(err, mutationlog.ErrPublicationInterrupted):
		return publicationGapError()
	case errors.Is(err, mutationlog.ErrInvalidLiveTicket):
		return connect.NewError(connect.CodeDataLoss, err)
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
