package dataruntime

import (
	"context"
	"errors"
	"sync"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/tarp"
)

type tarpPublishedOriginCut struct {
	relay    *tarpRelay
	view     *graphstore.ReadView
	relayTip uint64
}

// tarpSnapshotOriginCut owns one prior cut while native Snapshot publication
// is faulted. A successful marker releases it at the Origin/log publication
// boundary even if the selected Graph projection still needs rebuilding.
type tarpSnapshotOriginCut struct {
	mu       sync.RWMutex
	prior    tarpPublishedOriginCut
	selected bool
	closed   bool
}

// pinSnapshotPriorOrigins proves the complete acknowledged frontier before a
// live Snapshot attempt can change it. Refused retries retain the same pin.
func (s *Executor) pinSnapshotPriorOrigins(ctx context.Context) (tarpPublishedOriginCut, error) {
	cut, err := s.pinPublishedOrigins(ctx)
	if err != nil {
		return tarpPublishedOriginCut{}, err
	}
	ok := false
	defer func() {
		if !ok {
			cut.close()
		}
	}()
	if err := s.visitAcknowledgedOrigins(ctx, cut, nil, func(OriginState) error { return nil }); err != nil {
		return tarpPublishedOriginCut{}, err
	}
	ok = true
	return cut, nil
}

// Pending proofs are owned by this read. Consume them to detect both a
// missing previously committed Origin and an unexpected first publication.
func (s *Executor) visitAcknowledgedOrigins(ctx context.Context, cut tarpPublishedOriginCut, pending map[hlc.NodeID]originRow, visit func(OriginState) error) error {
	manifest, err := cut.manifest(ctx)
	if err != nil {
		return err
	}
	tracker := s.origins
	tracker.mu.RLock()
	defer tracker.mu.RUnlock()
	if manifest.origins != uint64(len(tracker.m)) {
		return connect.NewError(connect.CodeDataLoss, errors.New("published Tarp origin count differs from frontier"))
	}
	if err := cut.visitRows(ctx, manifest, func(row OriginState) error {
		expected, owned := pending[row.Origin]
		if owned {
			delete(pending, row.Origin)
		} else {
			expected = tracker.m[row.Origin]
		}
		if expected != (originRow{seq: row.LastSeq, hlc: row.LastHLC}) {
			return connect.NewError(connect.CodeDataLoss, errors.New("published Tarp origin row differs from frontier"))
		}
		return visit(row)
	}); err != nil {
		return err
	}
	for _, expected := range pending {
		if expected.seq != 0 {
			return connect.NewError(connect.CodeDataLoss, errors.New("missing published Tarp origin"))
		}
	}
	return nil
}

// The publication read cut keeps the acknowledged frontier stable while the
// latest durable vector and all definite pending preimages are checked.
func (s *Executor) visitGraphFirstResumeOrigins(ctx context.Context, visit func(OriginState) error) (bool, error) {
	pending, covered := s.graphFirstResumeProofs()
	if !covered {
		return false, nil
	}
	cut, err := s.pinPublishedOrigins(ctx)
	if err != nil {
		return true, err
	}
	defer cut.close()
	return true, s.visitAcknowledgedOrigins(ctx, cut, pending, visit)
}

func (state *tarpSnapshotOriginCut) adopt(cut tarpPublishedOriginCut) error {
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.closed || state.prior.view != nil {
		return publicationGapError()
	}
	state.prior = cut
	state.selected = false
	return nil
}

func (state *tarpSnapshotOriginCut) publish() {
	state.mu.Lock()
	defer state.mu.Unlock()
	state.prior.close()
	state.prior = tarpPublishedOriginCut{}
	state.selected = true
}

func (state *tarpSnapshotOriginCut) close() {
	state.mu.Lock()
	defer state.mu.Unlock()
	state.closed = true
	state.prior.close()
	state.prior = tarpPublishedOriginCut{}
}

// The caller holds the publication read cut. Keep the prior pin borrowed
// during the read so marker publication and shutdown cannot release it.
func (s *Executor) readSnapshotOrigins(ctx context.Context, read func(tarpPublishedOriginCut, bool) error) (bool, error) {
	state := &s.runtime.tarp.snapshotOrigins
	state.mu.RLock()
	defer state.mu.RUnlock()
	if state.closed {
		return true, publicationGapError()
	}
	if state.prior.view != nil {
		return true, read(state.prior, true)
	}
	if !state.selected {
		return false, nil
	}
	cut, err := s.pinPublishedOrigins(ctx)
	if err != nil {
		return true, err
	}
	defer cut.close()
	return true, read(cut, false)
}

// pinPublishedOrigins is called under the publication gate. The caller must
// establish that the live view is healthy enough to borrow; the immutable pin
// lets it enumerate the captured frontier after releasing the gate.
func (s *Executor) pinPublishedOrigins(ctx context.Context) (tarpPublishedOriginCut, error) {
	if err := ctx.Err(); err != nil {
		return tarpPublishedOriginCut{}, graphReadError(err)
	}
	relay := s.runtime.tarp
	view, err := relay.db.Read()
	if err != nil {
		return tarpPublishedOriginCut{}, graphReadError(err)
	}
	published, _ := s.log.LastSeq()
	return tarpPublishedOriginCut{relay: relay, view: view, relayTip: published}, nil
}

func (cut tarpPublishedOriginCut) close() {
	if cut.view != nil {
		_ = cut.view.Close()
	}
}

func (cut tarpPublishedOriginCut) manifest(ctx context.Context) (tarpRelayCut, error) {
	view := cut.view
	raw, err := view.Snapshot.GetContext(ctx, tarpServiceKey(view.Generation, tarpRelayManifest))
	if errors.Is(err, tarp.ErrNotFound) {
		return tarpRelayCut{}, connect.NewError(connect.CodeDataLoss, errors.New("missing Tarp relay manifest"))
	}
	if err != nil {
		return tarpRelayCut{}, graphReadError(err)
	}
	manifest, err := decodeTarpRelayCut(raw, cut.relay.namespace, cut.relay.db.NodeID())
	if err != nil || manifest.receipts != (cut.relay.receiptPolicy != nil) {
		return tarpRelayCut{}, connect.NewError(connect.CodeDataLoss, errors.New("invalid Tarp relay manifest"))
	}
	if manifest.last != cut.relayTip {
		return tarpRelayCut{}, connect.NewError(connect.CodeDataLoss, errors.New("published Tarp origin frontier differs from relay"))
	}
	return manifest, nil
}

func (cut tarpPublishedOriginCut) origin(ctx context.Context, id hlc.NodeID, expected originRow, count int) (uint64, error) {
	manifest, err := cut.manifest(ctx)
	if err != nil {
		return 0, err
	}
	if manifest.origins != uint64(count) {
		return 0, connect.NewError(connect.CodeDataLoss, errors.New("published Tarp origin count differs from frontier"))
	}
	row, err := cut.readOrigin(ctx, id, manifest)
	if err != nil {
		return 0, err
	}
	if row.seq == 0 && expected.seq != 0 {
		return 0, connect.NewError(connect.CodeDataLoss, errors.New("missing published Tarp origin"))
	}
	if row != expected {
		return 0, connect.NewError(connect.CodeDataLoss, errors.New("published Tarp origin row differs from frontier"))
	}
	return row.seq, nil
}

func (cut tarpPublishedOriginCut) readOrigin(ctx context.Context, id hlc.NodeID, manifest tarpRelayCut) (originRow, error) {
	view := cut.view
	raw, err := view.Snapshot.GetContext(ctx, tarpOriginKey(view.Generation, id))
	if errors.Is(err, tarp.ErrNotFound) {
		return originRow{}, nil
	}
	if err != nil {
		return originRow{}, graphReadError(err)
	}
	row, err := readTarpOrigin(raw, id)
	if err != nil || (manifest.receipts && row.LastHLC.NodeID != row.Origin) {
		return originRow{}, connect.NewError(connect.CodeDataLoss, errors.New("invalid stored origin frontier"))
	}
	return originRow{seq: row.LastSeq, hlc: row.LastHLC}, nil
}

func (cut tarpPublishedOriginCut) visit(ctx context.Context, visit func(OriginState) error) error {
	manifest, err := cut.manifest(ctx)
	if err != nil {
		return err
	}
	return cut.visitRows(ctx, manifest, visit)
}

func (cut tarpPublishedOriginCut) visitRows(ctx context.Context, manifest tarpRelayCut, visit func(OriginState) error) error {
	view := cut.view
	lower, upper := tarp.PrefixRange(tarpServiceKey(view.Generation, tarpRelayOrigin))
	var count uint64
	for item, scanErr := range view.Snapshot.ScanRange(ctx, lower, upper) {
		if scanErr != nil {
			return graphReadError(scanErr)
		}
		row, err := decodeTarpOriginEntry(item, len(lower))
		if err != nil || (manifest.receipts && row.LastHLC.NodeID != row.Origin) || count == manifest.origins {
			return connect.NewError(connect.CodeDataLoss, errors.New("invalid stored origin frontier"))
		}
		if err := visit(row); err != nil {
			return err
		}
		count++
	}
	if count != manifest.origins {
		return connect.NewError(connect.CodeDataLoss, errors.New("published Tarp origin count differs from frontier"))
	}
	return graphReadError(ctx.Err())
}

// visitOriginsAtCut reads the same frontier as the relay registration. The
// caller holds the admitted publication cut until the visitor has finished.
func visitOriginsAtCut(ctx context.Context, source OriginStatesProvider, visit func(OriginState) error) error {
	if owner, ok := source.(*Executor); ok && owner.runtime != nil && owner.runtime.tarp != nil {
		cut, err := owner.pinPublishedOrigins(ctx)
		if err != nil {
			return err
		}
		defer cut.close()
		return cut.visit(ctx, visit)
	}
	for _, row := range source.OriginStates() {
		if err := visit(row); err != nil {
			return err
		}
	}
	return graphReadError(ctx.Err())
}

func (s *Executor) visitPeerOrigins(ctx context.Context, visit func(OriginState) error) error {
	var cut tarpPublishedOriginCut
	var pinErr error
	err := s.withReplicationSnapshotCut(func() { cut, pinErr = s.pinPublishedOrigins(ctx) })
	defer cut.close()
	if err != nil {
		return err
	}
	if pinErr != nil {
		return pinErr
	}
	return cut.visit(ctx, visit)
}
