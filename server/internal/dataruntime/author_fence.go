package dataruntime

import (
	"context"
	"crypto/sha256"
	"errors"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/mutationlog"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	"github.com/anaregdesign/lantern/server/internal/authorcustody"
	"github.com/anaregdesign/lantern/server/internal/historycoverage"
	"github.com/anaregdesign/tarp"
)

func checkSelectedAuthorCoverage(ctx context.Context, snap *tarp.Snapshot, generation uint64, coverage *historycoverage.Verified) error {
	if coverage == nil {
		return errAuthorHistoryProof
	}
	raw, err := readAuthorCoverageRow(ctx, snap, generation)
	if err != nil {
		return errors.Join(errAuthorHistoryProof, err)
	}
	selection, err := parseAuthorCoverageSelection(raw)
	if err != nil || sha256.Sum256(selection.Certificate) != coverage.Digest() ||
		historycoverage.RosterDigest(selection.Roster) != coverage.ActiveRosterDigest() {
		return errAuthorHistoryProof
	}
	return nil
}

// VerifyStoppedAuthorCut checks the same signed retained Originals and Origin
// proof as serving recovery before exposing a cut for an independent freeze.
// The caller owns the stopped GraphStore and the author checkpoint throughout.
func VerifyStoppedAuthorCut(ctx context.Context, db *graphstore.DB, namespace string,
	coverage *historycoverage.Verified, policy *mutationreceipt.Config, requireRetainedOriginal bool,
) (_ authorcustody.Cut, result error) {
	if db == nil || namespace == "" {
		return authorcustody.Cut{}, ErrAuthorCustodyRequired
	}
	view, err := db.Read()
	if err != nil {
		return authorcustody.Cut{}, err
	}
	defer func() { result = errors.Join(result, view.Close()) }()
	if view.Revision == 0 {
		return authorcustody.Cut{}, ErrAuthorCustodyRequired
	}
	if err := checkSelectedAuthorCoverage(ctx, view.Snapshot, view.Generation, coverage); err != nil {
		return authorcustody.Cut{}, err
	}
	relay := &tarpRelay{db: db, namespace: namespace, author: &AuthorCustodyRuntime{Coverage: coverage}}
	defer func() { result = errors.Join(result, relay.recoveryOrigins.close()) }()
	if policy != nil {
		cfg := clearReceiptClockHighWater(*policy)
		validator, err := mutationreceipt.New(cfg)
		if err != nil {
			return authorcustody.Cut{}, err
		}
		relay.receiptPolicy, relay.fingerprint = &cfg, validator.PolicyFingerprint()
	}
	// No serving handles are constructed and no retained entry is released.
	verified, err := relay.resume(ctx, func(mutationlog.Entry) error { return nil }, 0)
	if err != nil {
		return authorcustody.Cut{}, err
	}
	if verified.recovery != nil {
		defer func() { result = errors.Join(result, verified.recovery.close()) }()
	}
	if requireRetainedOriginal && !verified.localOriginalVerified {
		return authorcustody.Cut{}, authorcustody.ErrConflict
	}
	if relay.receiptPolicy != nil {
		_, err = readTarpReceiptStartupState(ctx, db, view.Snapshot, view.Generation, *relay.receiptPolicy, db.Directory()+retiredBaselineSpoolSuffix, namespace != "")
		if err != nil {
			return authorcustody.Cut{}, err
		}
	}
	cut, err := ReadAuthorCustodyCut(ctx, view, namespace, true)
	if err == nil && (cut.Relay != verified.cut.digest || cut.LocalSeq != verified.cut.last || cut.Origin.LastSeq != verified.localSeq) {
		return authorcustody.Cut{}, authorcustody.ErrConflict
	}
	return cut, err
}
