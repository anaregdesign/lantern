package dataruntime

import (
	"context"
	"errors"
	"math"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/server/internal/snapshotorigin"
)

// CaptureSubscribeResumeFrontier returns the last committed sequences from one
// checked native Origin cut. The owned spool can be read repeatedly, including
// by point, until Close. Its lifetime holds no GraphStore or recovery read cut.
// maxScratchBytes is the caller's reservation for the complete file.
func (s *Executor) CaptureSubscribeResumeFrontier(ctx context.Context, maxScratchBytes uint64) (*snapshotorigin.Spool, error) {
	if err := ctx.Err(); err != nil {
		return nil, graphReadError(err)
	}
	if s.runtime == nil || s.runtime.tarp == nil || !s.runtime.tarp.requiresOriginRecovery() {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("certified native Resume frontier unavailable"))
	}
	spool, err := snapshotorigin.CaptureGraphOrigins(ctx, s.runtime.tarp.db.Directory(), originRecoveryScratchPrefix, maxScratchBytes, func(appendRow func(hlc.NodeID, uint64) error, reset func() error) error {
		return s.visitSubscribeResumeOrigins(ctx, func(state OriginState) error {
			return appendRow(state.Origin, state.LastSeq)
		}, reset, nil)
	})
	switch {
	case errors.Is(err, snapshotorigin.ErrScratchLimit):
		return nil, connect.NewError(connect.CodeResourceExhausted, err)
	case errors.Is(err, snapshotorigin.ErrInvalid):
		return nil, connect.NewError(connect.CodeDataLoss, err)
	case err != nil:
		return nil, originRecoveryReadError(err)
	default:
		return spool, nil
	}
}

// visitSubscribeResumeOrigins only visits rows from an admitted cut. A sink
// must keep all attempts private until success and discard a partial attempt
// when reset is called. The standalone owner keeps its original map export.
func (s *Executor) visitSubscribeResumeOrigins(ctx context.Context, add func(OriginState) error, reset, legacy func() error) error {
	if err := ctx.Err(); err != nil {
		return graphReadError(err)
	}
	visit := func(state OriginState) error {
		if err := ctx.Err(); err != nil {
			return graphReadError(err)
		}
		if state.LastSeq == math.MaxUint64 {
			return exhaustedOriginResumeCursor(state.Origin)
		}
		return add(state)
	}
	s.replicationCutMu.RLock()
	held := true
	defer func() {
		if held {
			s.replicationCutMu.RUnlock()
		}
	}()
	if err := ctx.Err(); err != nil {
		return graphReadError(err)
	}
	if s.runtime != nil && s.runtime.tarp != nil {
		relay := s.runtime.tarp
		visitCut := func(cut tarpPublishedOriginCut) error { return cut.visit(ctx, visit) }
		if s.snapshotInstallFaulted {
			if handled, err := s.readSnapshotOrigins(ctx, visitCut); handled {
				return err
			}
		}
		if s.receiptCommitFaulted {
			if handled, err := relay.uncertainOrigins.read(visitCut); handled {
				return err
			}
		}
		if handled, err := s.visitGraphFirstResumeOrigins(ctx, visit); handled {
			if err == nil || !s.runtime.ReceiptsEnabled() || connect.CodeOf(err) != connect.CodeUnavailable {
				return err
			}
			if err := reset(); err != nil {
				return err
			}
		}
		// Selected and healthy origins use the pinned cut. Graph-first faults
		// with incomplete ownership use the independently acknowledged image.
		if s.publicationFaultCount == 0 || s.snapshotInstallFaulted || s.receiptCommitFaulted {
			cut, err := s.pinPublishedOrigins(ctx)
			if err == nil {
				s.replicationCutMu.RUnlock()
				held = false
				defer cut.close()
				return visitCut(cut)
			}
			if connect.CodeOf(err) != connect.CodeUnavailable || !s.publicGraphFaultLocked() {
				return err
			}
		}
		if owned, err := relay.recoveryOrigins.visit(ctx, relay.acknowledgedOrigins.Load(), visit); owned {
			return err
		}
		if relay.requiresOriginRecovery() {
			return errOriginRecoveryUnavailable
		}
	}
	if legacy != nil {
		return legacy()
	}
	return errOriginRecoveryUnavailable
}
