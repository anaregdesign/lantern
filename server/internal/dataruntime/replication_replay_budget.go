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
	var budget *mutationlog.ReplayBudget
	// The private peer HTTP handler already owns the signed request lifetime.
	// Only a native request carrying that admission uses the shared pool.
	if _, authenticated := peerauth.AdmissionFromContext(ctx); authenticated && s.runtime != nil && s.runtime.tarp != nil {
		if err := ctx.Err(); err != nil {
			return nil, rpcwire.ContextError(err)
		}
		budget = s.runtime.tarp.ordinaryReplay
		if budget == nil {
			return nil, connect.NewError(connect.CodeUnavailable, errors.New("native replay budget unavailable"))
		}
	}
	subscription, err := s.log.SubscribeStreamWithReplayBudget(fromLocalSeq, s.cursorEntryFilter(cursor), budget)
	if pressure := replayBudgetRPCError(err); pressure != nil {
		return nil, pressure
	}
	return subscription, err
}

func replayBudgetRPCError(err error) error {
	if errors.Is(err, mutationlog.ErrReplayBudgetExceeded) {
		return connect.NewError(connect.CodeResourceExhausted, err)
	}
	return nil
}
