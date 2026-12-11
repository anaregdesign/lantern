package dataruntime

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/authorcustody"
	"github.com/anaregdesign/lantern/server/internal/historycoverage"
	"github.com/anaregdesign/lantern/server/internal/peerauth"
	"github.com/anaregdesign/tarp"
)

const (
	tarpAuthorCoverage byte = 32
	coverageRowMagic        = "LDA1"
	coverageRowHeader       = len(coverageRowMagic) + 4
)

// AuthorCoverageSelection is the exact portable selected artifact and the
// historical authorization roster. Reloaders independently pin both digests.
type AuthorCoverageSelection struct {
	Certificate, Roster []byte
}

// LiveSnapshotCoverage exposes the immutable certificate of a running native
// runtime to its single shared Pump and anti-entropy receive owner. Stopped
// recovery has a separate, operator-approved authority.
func (r *ServingRuntime) LiveSnapshotCoverage() *historycoverage.Verified {
	if r == nil || r.closed.Load() || r.tarp == nil || r.tarp.author == nil || r.tarp.author.stopped != nil {
		return nil
	}
	return r.tarp.author.Coverage
}

// ActivatedAuthorCoverage returns the exact eligible successor already
// selected by this serving runtime's independent author custody.
func (r *ServingRuntime) ActivatedAuthorCoverage(ctx context.Context) (*historycoverage.Verified, error) {
	if r == nil || r.closed.Load() || r.tarp == nil || r.tarp.author == nil {
		return nil, ErrAuthorCustodyRequired
	}
	author := r.tarp.author
	epoch, err := author.epoch(ctx)
	if err != nil {
		return nil, err
	}
	if author.Coverage == nil || author.Coverage.IsEmptyGenesis() || epoch.Certificate != author.Coverage.Digest() {
		return nil, ErrAuthorCustodyRequired
	}
	return author.Coverage, nil
}

func (s AuthorCoverageSelection) marshal() ([]byte, error) {
	if len(s.Certificate) == 0 || len(s.Certificate) > historycoverage.MaxCertificateBytes ||
		len(s.Roster) == 0 || len(s.Roster) > peerauth.MaxManifestBytes {
		return nil, authorcustody.ErrInvalid
	}
	raw := binary.BigEndian.AppendUint32([]byte(coverageRowMagic), uint32(len(s.Certificate)))
	raw = append(raw, s.Certificate...)
	return append(raw, s.Roster...), nil
}

func parseAuthorCoverageSelection(raw []byte) (AuthorCoverageSelection, error) {
	if len(raw) <= coverageRowHeader || !bytes.HasPrefix(raw, []byte(coverageRowMagic)) {
		return AuthorCoverageSelection{}, authorcustody.ErrInvalid
	}
	certSize := binary.BigEndian.Uint32(raw[len(coverageRowMagic):coverageRowHeader])
	if certSize == 0 || certSize > uint32(historycoverage.MaxCertificateBytes) {
		return AuthorCoverageSelection{}, authorcustody.ErrInvalid
	}
	certEnd := coverageRowHeader + int(certSize)
	if certEnd >= len(raw) || len(raw)-certEnd > peerauth.MaxManifestBytes {
		return AuthorCoverageSelection{}, authorcustody.ErrInvalid
	}
	return AuthorCoverageSelection{Certificate: raw[coverageRowHeader:certEnd], Roster: raw[certEnd:]}, nil
}

func readAuthorCoverageRow(ctx context.Context, snapshot *tarp.Snapshot, generation uint64) ([]byte, error) {
	return tarpstorage.GraphRecords.Read(ctx, snapshot, tarpServiceKey(generation, tarpAuthorCoverage), func(width int64) error {
		if width <= int64(coverageRowHeader) || width > int64(coverageRowHeader+historycoverage.MaxCertificateBytes+peerauth.MaxManifestBytes) {
			return authorcustody.ErrInvalid
		}
		return nil
	})
}

// ReadAuthorCoverageSelection reads exactly one bounded row from the
// currently selected Graph generation.
func ReadAuthorCoverageSelection(ctx context.Context, db *graphstore.DB) (selection AuthorCoverageSelection, err error) {
	if db == nil {
		return AuthorCoverageSelection{}, ErrAuthorCustodyRequired
	}
	view, err := db.Read()
	if err != nil {
		return AuthorCoverageSelection{}, err
	}
	defer func() { err = errors.Join(err, view.Close()) }()
	raw, err := readAuthorCoverageRow(ctx, view.Snapshot, view.Generation)
	if err != nil {
		return AuthorCoverageSelection{}, err
	}
	return parseAuthorCoverageSelection(raw)
}

// SelectAuthorGenesis verifies the signed common genesis against an exact
// stopped, newly enrolled native Graph. The caller holds both exclusive
// owners through this operation. The independent checkpoint binds the exact
// artifact and both native cuts before the coverage row is selected.
func SelectAuthorGenesis(ctx context.Context, db *graphstore.DB, owner *authorcustody.Owner, namespace string,
	selection AuthorCoverageSelection, domain peerauth.Domain, operator ed25519.PublicKey,
	observe func() (time.Time, time.Time, error)) (*historycoverage.Verified, error) {
	if db == nil || owner == nil || observe == nil {
		return nil, authorcustody.ErrInvalid
	}
	raw, err := selection.marshal()
	if err != nil {
		return nil, err
	}
	selection, err = parseAuthorCoverageSelection(raw)
	if err != nil {
		return nil, err
	}
	marker, err := ReadAuthorCustodyEnrollment(ctx, db)
	if err != nil {
		return nil, err
	}
	state, err := owner.State()
	if err != nil {
		return nil, err
	}
	if marker == ([32]byte{}) || marker != state.Identity.Digest() || state.Identity.Origin != db.NodeID() ||
		state.Identity.Domain != domain.Digest() ||
		state.Phase != authorcustody.Unenrolled && state.Phase != authorcustody.Active && !state.IsSelectingGenesis() {
		return nil, authorcustody.ErrConflict
	}
	lower, upper, err := observe()
	if err != nil {
		return nil, err
	}
	var verified *historycoverage.Verified
	var nativeSelected bool
	var before, after authorcustody.Cut
	var preimageSequence uint64
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		preimageSequence = view.Snapshot.Sequence()
		var err error
		format, policy, existing, err := readEmptyAuthorGenesis(ctx, view, namespace)
		if err != nil {
			return err
		}
		nativeSelected = len(existing) != 0
		if nativeSelected && !bytes.Equal(existing, raw) ||
			nativeSelected && state.Phase == authorcustody.Unenrolled ||
			!nativeSelected && state.Phase == authorcustody.Active {
			return authorcustody.ErrConflict
		}
		verified, err = historycoverage.VerifyGenesis(selection.Certificate, domain, operator, selection.Roster, format, policy, lower, upper)
		if err != nil {
			return err
		}
		local, ok := verified.Author(state.Identity.Member)
		if !ok || local.Binding.Origin != state.Identity.Origin || local.Binding.Key != state.Identity.Key {
			return authorcustody.ErrConflict
		}
		if nativeSelected {
			if state.IsSelectingGenesis() {
				after = state.Selection.After
				return CheckAuthorCoverageEpoch(verified, state.Identity, state.Selection.Epoch)
			}
			after = state.Acknowledged
			return CheckAuthorCoverageEpoch(verified, state.Identity, state.Epoch)
		}
		before, err = ReadAuthorCustodyCut(ctx, view, namespace, true)
		if err != nil {
			return err
		}
		after = before
		after.Revision++
		after.Rows, err = graphstore.StateDigestWithInsertedServiceRow(ctx, view.Generation, view.Snapshot,
			tarpServiceKey(view.Generation, tarpAuthorCoverage), raw)
		return err
	}); err != nil {
		return nil, err
	}
	if !nativeSelected {
		if err := owner.PrepareGenesis(verified, before, after, lower, upper); err != nil {
			return nil, err
		}
		if err := db.UpdateServiceRows(ctx, func(gen uint64, snap *tarp.Snapshot, writer graphstore.Writer) error {
			if gen != 1 || snap.Sequence() != preimageSequence {
				return authorcustody.ErrConflict
			}
			if _, err := readAuthorCoverageRow(ctx, snap, gen); !errors.Is(err, tarp.ErrNotFound) {
				return authorcustody.ErrConflict
			}
			lower, upper, err := observe()
			if err != nil {
				return err
			}
			if !verified.ValidAt(lower, upper) {
				return authorcustody.ErrConflict
			}
			writer.Put(tarpServiceKey(gen, tarpAuthorCoverage), raw)
			return nil
		}); err != nil {
			return nil, err
		}
	}
	if err := db.WithReadView(func(view *graphstore.ReadView) error {
		_, _, existing, err := readEmptyAuthorGenesis(ctx, view, namespace)
		if err != nil {
			return err
		}
		if !bytes.Equal(existing, raw) {
			return authorcustody.ErrConflict
		}
		cut, err := ReadAuthorCustodyCut(ctx, view, namespace, true)
		if err != nil {
			return err
		}
		if cut != after {
			return authorcustody.ErrConflict
		}
		lower, upper, err := observe()
		if err != nil {
			return err
		}
		return owner.FinishSelection(verified, cut, lower, upper)
	}); err != nil {
		return nil, err
	}
	return verified, nil
}

func readEmptyAuthorGenesis(ctx context.Context, view *graphstore.ReadView, namespace string) (pb.SnapshotFormat, historycoverage.ReceiptEpochPolicy, []byte, error) {
	const graphOnly = pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1
	const receipt = pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT
	const unspecified = pb.SnapshotFormat_SNAPSHOT_FORMAT_UNSPECIFIED
	if view.Generation != 1 || view.Revision < 1 || view.Revision > 2 {
		return unspecified, historycoverage.ReceiptEpochPolicy{}, nil, authorcustody.ErrConflict
	}
	raw, err := readAuthorCoverageRow(ctx, view.Snapshot, view.Generation)
	if err != nil && !errors.Is(err, tarp.ErrNotFound) {
		return unspecified, historycoverage.ReceiptEpochPolicy{}, nil, err
	}
	if (len(raw) > 0) != (view.Revision == 2) {
		return unspecified, historycoverage.ReceiptEpochPolicy{}, nil, authorcustody.ErrConflict
	}
	node := view.Database().NodeID()
	relay, err := readTarpRelayCutContext(ctx, view.Snapshot, view.Generation, namespace, node)
	if err != nil {
		return unspecified, historycoverage.ReceiptEpochPolicy{}, nil, err
	}
	if relay != (tarpRelayCut{first: 1, receipts: relay.receipts, floor: hlc.Timestamp{NodeID: node}}) {
		return unspecified, historycoverage.ReceiptEpochPolicy{}, nil, authorcustody.ErrConflict
	}
	for _, err := range view.Snapshot.KeysPrefix(ctx, binary.BigEndian.AppendUint64([]byte{'G'}, view.Generation)) {
		return unspecified, historycoverage.ReceiptEpochPolicy{}, nil, errors.Join(authorcustody.ErrConflict, err)
	}
	var ledgerPresent, relayPresent, coveragePresent bool
	for key, err := range view.Snapshot.KeysPrefix(ctx, graphstore.ServicePrefix(view.Generation)) {
		if err != nil {
			return unspecified, historycoverage.ReceiptEpochPolicy{}, nil, err
		}
		switch {
		case bytes.Equal(key, tarpServiceKey(view.Generation, tarpRelayManifest)):
			relayPresent = true
		case bytes.Equal(key, tarpServiceKey(view.Generation, tarpReceiptManifest)):
			ledgerPresent = true
		case bytes.Equal(key, tarpServiceKey(view.Generation, tarpAuthorCoverage)):
			coveragePresent = true
		default:
			return unspecified, historycoverage.ReceiptEpochPolicy{}, nil, authorcustody.ErrConflict
		}
	}
	if !relayPresent || coveragePresent != (len(raw) > 0) || ledgerPresent != relay.receipts {
		return unspecified, historycoverage.ReceiptEpochPolicy{}, nil, authorcustody.ErrConflict
	}
	if !relay.receipts {
		return graphOnly, historycoverage.ReceiptEpochPolicy{}, raw, nil
	}
	ledger, err := readTarpReceiptCut(view.Snapshot, view.Generation)
	if err != nil {
		return unspecified, historycoverage.ReceiptEpochPolicy{}, nil, err
	}
	if ledger.highWater <= 0 || ledger.policy == ([32]byte{}) ||
		ledger != (tarpReceiptCut{epoch: ledger.epoch, policy: ledger.policy, endpoint: ledger.endpoint, highWater: ledger.highWater}) {
		return unspecified, historycoverage.ReceiptEpochPolicy{}, nil, authorcustody.ErrConflict
	}
	return receipt, historycoverage.ReceiptEpochPolicy{Epoch: ledger.epoch, Fingerprint: ledger.policy}, raw, nil
}

// CheckAuthorCoverageEpoch joins the restored signed policy to the independent
// selected author slot, cohort and full coverage window.
func CheckAuthorCoverageEpoch(verified *historycoverage.Verified, identity authorcustody.Identity, epoch authorcustody.Epoch) error {
	if verified == nil {
		return authorcustody.ErrConflict
	}
	transition := verified.Transition()
	author, ok := verified.Author(identity.Member)
	if !ok || author.Binding != epoch.Binding || verified.ActiveCohort() != epoch.Cohort ||
		verified.Epoch() != epoch.Number || verified.Digest() != epoch.Certificate || verified.ActiveRosterDigest() != epoch.Roster ||
		transition.Domain != identity.Domain || transition.Starts != epoch.Starts || transition.Ends != epoch.Ends {
		return authorcustody.ErrConflict
	}
	return nil
}

// ReadAuthorGenesisProfile validates the stopped local empty cut for donor
// attestation. The separate selector remains the only way to activate it.
func ReadAuthorGenesisProfile(ctx context.Context, db *graphstore.DB, owner *authorcustody.Owner, namespace string) (pb.SnapshotFormat, historycoverage.ReceiptEpochPolicy, error) {
	return readAuthorGenesisProfile(ctx, db, owner, namespace, nil)
}

// CheckAuthorGenesisPreimage validates the exact stopped profile before opening
// live workload time. A retry must match the independent selection and may
// find its native coverage row already committed.
func CheckAuthorGenesisPreimage(ctx context.Context, db *graphstore.DB, owner *authorcustody.Owner, namespace string,
	selection AuthorCoverageSelection, format pb.SnapshotFormat, policy historycoverage.ReceiptEpochPolicy,
) error {
	expected, err := selection.marshal()
	if err != nil {
		return err
	}
	actualFormat, actualPolicy, err := readAuthorGenesisProfile(ctx, db, owner, namespace, expected)
	if err != nil {
		return err
	}
	if actualFormat != format || actualPolicy != policy {
		return authorcustody.ErrConflict
	}
	return nil
}

func readAuthorGenesisProfile(ctx context.Context, db *graphstore.DB, owner *authorcustody.Owner, namespace string,
	expected []byte,
) (pb.SnapshotFormat, historycoverage.ReceiptEpochPolicy, error) {
	const unspecified = pb.SnapshotFormat_SNAPSHOT_FORMAT_UNSPECIFIED
	state, err := owner.State()
	if err != nil {
		return unspecified, historycoverage.ReceiptEpochPolicy{}, err
	}
	marker, err := ReadAuthorCustodyEnrollment(ctx, db)
	if err != nil {
		return unspecified, historycoverage.ReceiptEpochPolicy{}, err
	}
	if marker != state.Identity.Digest() || db.NodeID() != state.Identity.Origin {
		return unspecified, historycoverage.ReceiptEpochPolicy{}, authorcustody.ErrConflict
	}
	pending := state.IsSelectingGenesis()
	if state.Phase != authorcustody.Unenrolled && (!pending || len(expected) == 0) {
		return unspecified, historycoverage.ReceiptEpochPolicy{}, authorcustody.ErrConflict
	}
	if pending {
		selection, err := parseAuthorCoverageSelection(expected)
		if err != nil {
			return unspecified, historycoverage.ReceiptEpochPolicy{}, err
		}
		if state.Selection.Epoch.Certificate != sha256.Sum256(selection.Certificate) ||
			state.Selection.Epoch.Roster != historycoverage.RosterDigest(selection.Roster) {
			return unspecified, historycoverage.ReceiptEpochPolicy{}, authorcustody.ErrConflict
		}
	}
	var format pb.SnapshotFormat
	var policy historycoverage.ReceiptEpochPolicy
	err = db.WithReadView(func(view *graphstore.ReadView) error {
		var existing []byte
		var err error
		format, policy, existing, err = readEmptyAuthorGenesis(ctx, view, namespace)
		if err != nil {
			return err
		}
		if len(existing) != 0 && (!pending || !bytes.Equal(existing, expected)) {
			return authorcustody.ErrConflict
		}
		if pending {
			cut, err := ReadAuthorCustodyCut(ctx, view, namespace, true)
			if err != nil {
				return err
			}
			if len(existing) == 0 && cut != state.Selection.Before || len(existing) != 0 && cut != state.Selection.After {
				return authorcustody.ErrConflict
			}
			if err := owner.CheckPreparedSelection(*state.Selection); err != nil {
				return err
			}
		}
		return nil
	})
	return format, policy, err
}
