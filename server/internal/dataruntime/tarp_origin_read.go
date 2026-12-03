package dataruntime

import (
	"context"
	"errors"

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
		return tarpRelayCut{}, connect.NewError(connect.CodeDataLoss, errors.New("Tarp origin frontier differs from the published relay"))
	}
	return manifest, nil
}

func (cut tarpPublishedOriginCut) origin(ctx context.Context, id hlc.NodeID, expected originRow, count int) (uint64, error) {
	manifest, err := cut.manifest(ctx)
	if err != nil {
		return 0, err
	}
	if manifest.origins != uint64(count) {
		return 0, connect.NewError(connect.CodeDataLoss, errors.New("Tarp origin count differs from the published frontier"))
	}
	view := cut.view
	raw, err := view.Snapshot.GetContext(ctx, tarpOriginKey(view.Generation, id))
	if errors.Is(err, tarp.ErrNotFound) {
		if expected.seq != 0 {
			return 0, connect.NewError(connect.CodeDataLoss, errors.New("missing published Tarp origin"))
		}
		return 0, nil
	}
	if err != nil {
		return 0, graphReadError(err)
	}
	row, err := readTarpOrigin(raw, id)
	if err != nil || (manifest.receipts && row.LastHLC.NodeID != row.Origin) {
		return 0, connect.NewError(connect.CodeDataLoss, errors.New("invalid stored origin frontier"))
	}
	if (originRow{seq: row.LastSeq, hlc: row.LastHLC}) != expected {
		return 0, connect.NewError(connect.CodeDataLoss, errors.New("Tarp origin row differs from the published frontier"))
	}
	return row.LastSeq, nil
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
		return connect.NewError(connect.CodeDataLoss, errors.New("Tarp origin count differs from the published frontier"))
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
