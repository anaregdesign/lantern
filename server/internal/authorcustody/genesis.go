package authorcustody

import (
	"time"

	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/server/internal/historycoverage"
)

// IsSelectingGenesis distinguishes the first authority of an empty native
// Graph from a successor that changes the selected generation.
func (s State) IsSelectingGenesis() bool {
	return s.Phase == Selecting && s.Selection != nil && s.Epoch == (Epoch{}) &&
		s.Selection.Epoch.Number == 1 && genesisCutChange(s.Selection.Before, s.Selection.After)
}

func genesisCutChange(before, after Cut) bool {
	expected := before
	expected.Revision = 2
	expected.Rows = after.Rows
	return before.Generation == 1 && before.Revision == 1 && before.LocalSeq == 0 &&
		before.Origin == (historycoverage.OriginPoint{}) && before.Receipt.Count == 0 &&
		before.Receipt.RetiredCount == 0 && before.Rows != after.Rows && after == expected
}

// PrepareGenesis durably binds an explicitly verified empty history to the
// exact native preimage and postimage. The caller has proved that every Origin
// point is absent on that preimage. FinishSelection still requires the actual
// selected cut and a fresh qualified interval.
func (o *Owner) PrepareGenesis(verified *historycoverage.Verified, before, after Cut, lower, upper time.Time) error {
	if !verified.IsEmptyGenesis() || !verified.ValidAt(lower, upper) || !genesisCutChange(before, after) {
		return ErrConflict
	}
	return o.BeginSelection(verified, verified.Cut(), func(hlc.NodeID) (historycoverage.OriginPoint, error) {
		return historycoverage.OriginPoint{}, nil
	}, before, after)
}
