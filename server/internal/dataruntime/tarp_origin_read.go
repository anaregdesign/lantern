package dataruntime

import (
	"context"
	"errors"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphstore"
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

func (cut tarpPublishedOriginCut) visit(ctx context.Context, visit func(OriginState) error) error {
	view := cut.view
	raw, err := view.Snapshot.GetContext(ctx, tarpServiceKey(view.Generation, tarpRelayManifest))
	if errors.Is(err, tarp.ErrNotFound) {
		return connect.NewError(connect.CodeDataLoss, errors.New("missing Tarp relay manifest"))
	}
	if err != nil {
		return graphReadError(err)
	}
	manifest, err := decodeTarpRelayCut(raw, cut.relay.namespace, cut.relay.db.NodeID())
	if err != nil || manifest.receipts != (cut.relay.receiptPolicy != nil) {
		return connect.NewError(connect.CodeDataLoss, errors.New("invalid Tarp relay manifest"))
	}
	if manifest.last != cut.relayTip {
		return connect.NewError(connect.CodeDataLoss, errors.New("Tarp origin frontier differs from the published relay"))
	}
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
