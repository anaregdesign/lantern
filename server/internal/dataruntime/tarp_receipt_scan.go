package dataruntime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"iter"
	"math"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/dataruntime/internal/receiptsnapshot"
	"github.com/anaregdesign/lantern/server/internal/protoschema"
	"github.com/anaregdesign/tarp"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

// The table retains only the active policy and the verified, physical retired
// policy summary. A row stream borrows one retired policy at a time on the pin.
type tarpReceiptTable struct {
	gen                uint64
	snap               *tarp.Snapshot
	requireResource    bool
	cut                tarpReceiptCut
	active             tarpReceiptPolicy
	retiredPolicyCount uint64
	policyWitness      tarpReceiptCut
}

type tarpReceiptPolicy struct {
	mutationreceipt.Config
	fingerprint [32]byte
}

func decodeTarpReceiptPolicy(raw []byte, highWater int64) (tarpReceiptPolicy, error) {
	var wire pb.ReceiptPolicy
	if err := proto.Unmarshal(raw, &wire); err != nil {
		return tarpReceiptPolicy{}, err
	}
	if err := protoschema.RejectUnknownFields(wire.ProtoReflect()); err != nil {
		return tarpReceiptPolicy{}, err
	}
	config, state, err := receiptSnapshotStoreState(&wire, uint64(highWater))
	if err != nil {
		return tarpReceiptPolicy{}, err
	}
	return tarpReceiptPolicy{Config: config, fingerprint: state.PolicyFingerprint}, nil
}

func (t *tarpReceiptTable) retiredPolicy(ctx context.Context, epoch mutationreceipt.Epoch) (tarpReceiptPolicy, error) {
	raw, err := t.snap.GetContext(ctx, append(tarpServiceKey(t.gen, tarpRetiredPolicy), epoch[:]...))
	if err != nil {
		return tarpReceiptPolicy{}, err
	}
	policy, err := decodeTarpReceiptPolicy(raw, t.cut.highWater)
	if err != nil {
		return tarpReceiptPolicy{}, err
	}
	if policy.Epoch != epoch || epoch == t.cut.epoch {
		return tarpReceiptPolicy{}, errors.New("stored retired receipt policy identity mismatch")
	}
	return policy, nil
}

func openTarpReceiptTable(ctx context.Context, gen uint64, snap *tarp.Snapshot, active mutationreceipt.Config, requireResource bool) (*tarpReceiptTable, error) {
	cut, err := readTarpReceiptCutContext(ctx, snap, gen)
	if err != nil {
		return nil, err
	}
	return openTarpReceiptTableAtCut(ctx, gen, snap, active, cut, requireResource)
}

func openTarpReceiptTableAtCut(ctx context.Context, gen uint64, snap *tarp.Snapshot, active mutationreceipt.Config,
	cut tarpReceiptCut, requireResource bool,
) (*tarpReceiptTable, error) {
	validator, err := mutationreceipt.New(active)
	if err != nil {
		return nil, err
	}
	if cut.epoch != active.Epoch || cut.policy != validator.PolicyFingerprint() {
		return nil, errors.New("incompatible active Tarp receipt policy")
	}
	t := &tarpReceiptTable{
		gen: gen, snap: snap, cut: cut, requireResource: requireResource,
		active: tarpReceiptPolicy{Config: active, fingerprint: cut.policy},
	}
	lower, upper := tarp.PrefixRange(tarpServiceKey(gen, tarpRetiredPolicy))
	for row, err := range snap.ScanRange(ctx, lower, upper) {
		if err != nil {
			return nil, err
		}
		policy, err := decodeTarpReceiptPolicy(row.Value, cut.highWater)
		if err != nil {
			return nil, err
		}
		if policy.Epoch == cut.epoch || !bytes.Equal(row.Key[len(lower):], policy.Epoch[:]) {
			return nil, errors.New("stored retired receipt policy identity mismatch")
		}
		if t.retiredPolicyCount >= uint64(active.MaxEntries) {
			return nil, mutationreceipt.ErrCapacity
		}
		t.retiredPolicyCount++
		t.policyWitness.addRetired(tarpRetiredPolicy, policy.Epoch[:], row.Value)
	}
	return t, nil
}

type tarpReceiptRecord struct {
	keyID, key, raw []byte
	retired         bool
}

func (t *tarpReceiptTable) records(ctx context.Context, family byte) iter.Seq2[tarpReceiptRecord, error] {
	return func(yield func(tarpReceiptRecord, error) bool) {
		lower, upper := tarp.PrefixRange(tarpServiceKey(t.gen, family))
		for row, err := range t.snap.ScanRange(ctx, lower, upper) {
			if err != nil {
				yield(tarpReceiptRecord{}, err)
				return
			}
			record := tarpReceiptRecord{key: row.Key[len(lower):], raw: row.Value, retired: family == tarpRetiredRow}
			record.keyID = record.key
			if record.retired {
				if len(record.key) != len(mutationreceipt.Epoch{})+len(mutationreceipt.ID{}) {
					yield(tarpReceiptRecord{}, errors.New("invalid retired receipt key"))
					return
				}
				record.keyID = record.key[len(mutationreceipt.Epoch{}):]
				if !bytes.Equal(record.key[:len(mutationreceipt.Epoch{})], record.keyID[1:17]) {
					yield(tarpReceiptRecord{}, errors.New("retired receipt epoch mismatch"))
					return
				}
			}
			if !yield(record, nil) {
				return
			}
		}
	}
}

// scanAt verifies the physical ledger and reports the exact live suffix of
// that same cut at highWater. A later observation may hide retained rows;
// an earlier observation cannot reconstruct rows already pruned from the cut.
// The two physical families merge in canonical operation ID order.
func (t *tarpReceiptTable) scanAt(ctx context.Context, highWater int64, checkActive func(mutationreceipt.Receipt) error, visit func(tarpReceiptPolicy, mutationreceipt.Receipt) error) (tarpActiveReceiptWitness, error) {
	if highWater < t.cut.highWater || highWater > math.MaxInt64/int64(time.Millisecond) {
		return tarpActiveReceiptWitness{}, mutationreceipt.ErrInvalidClock
	}
	physical := t.policyWitness
	live := tarpReceiptCut{epoch: t.cut.epoch, policy: t.cut.policy, highWater: highWater}
	relationships := tarpRetiredReceiptRelationshipVerifier{snap: t.snap, gen: t.gen}
	nextA, closeA := iter.Pull2(t.records(ctx, tarpReceiptRow))
	defer closeA()
	nextB, closeB := iter.Pull2(t.records(ctx, tarpRetiredRow))
	defer closeB()
	a, ea, hasA := nextA()
	b, eb, hasB := nextB()
	var retiredPolicy tarpReceiptPolicy
	var retiredEntries int
	for hasA || hasB {
		if err := errors.Join(ea, eb); err != nil {
			return tarpActiveReceiptWitness{}, err
		}
		useActive := hasA && (!hasB || bytes.Compare(a.keyID, b.keyID) < 0)
		record := b
		if useActive {
			record = a
		}
		rec, err := decodeTarpReceipt(record.raw, record.keyID)
		if err != nil {
			return tarpActiveReceiptWitness{}, err
		}
		if t.requireResource && rec.Resource.Key == "" {
			return tarpActiveReceiptWitness{}, errUnprovenReceiptResource
		}
		epoch := receiptSnapshotReceiptEpoch(rec.ID)
		if record.retired == (epoch == t.cut.epoch) {
			return tarpActiveReceiptWitness{}, errors.New("receipt outside its committed epoch")
		}
		isLive := rec.DeadlineMillis > highWater
		policy := t.active
		if record.retired {
			// IDs use one checked version and sort by epoch before issue
			// time. The active rows cannot split any retired epoch.
			if retiredPolicy.Epoch != epoch {
				retiredPolicy, err = t.retiredPolicy(ctx, epoch)
				if errors.Is(err, tarp.ErrNotFound) {
					return tarpActiveReceiptWitness{}, errors.New("receipt outside its committed epoch")
				}
				if err != nil {
					return tarpActiveReceiptWitness{}, err
				}
				retiredEntries = 0
			}
			policy = retiredPolicy
			if err := mutationreceipt.ValidateStoredActiveReceiptRow(policy.Config, t.cut.highWater, rec); err != nil {
				return tarpActiveReceiptWitness{}, errors.Join(mutationreceipt.ErrInvalidRetiredCatalogSnapshot, err)
			}
			if err := relationships.check(ctx, epoch, rec); err != nil {
				return tarpActiveReceiptWitness{}, err
			}
			physical.addRetired(tarpRetiredRow, record.key, record.raw)
			if isLive {
				if retiredEntries == policy.MaxEntries {
					return tarpActiveReceiptWitness{}, mutationreceipt.ErrCapacity
				}
				retiredEntries++
			}
		} else {
			if err := mutationreceipt.ValidateStoredActiveReceiptRow(policy.Config, t.cut.highWater, rec); err != nil {
				return tarpActiveReceiptWitness{}, err
			}
			cost := rec.LogicalBytes()
			if physical.count == t.cut.count || cost > t.cut.bytes-physical.bytes {
				return tarpActiveReceiptWitness{}, errTarpReceiptIndex
			}
			hash := sha256.Sum256(record.raw)
			physical.count++
			physical.bytes += cost
			physical.xorRowHash(hash)
			if checkActive != nil {
				if err = checkActive(rec); err != nil {
					return tarpActiveReceiptWitness{}, err
				}
			}
			if isLive {
				if live.count >= uint64(policy.MaxEntries) || cost > policy.MaxBytes-live.bytes {
					return tarpActiveReceiptWitness{}, mutationreceipt.ErrCapacity
				}
				live.count++
				live.bytes += cost
				live.xorRowHash(hash)
			}
		}
		if isLive && visit != nil {
			if err := visit(policy, rec); err != nil {
				return tarpActiveReceiptWitness{}, err
			}
		}
		if useActive {
			a, ea, hasA = nextA()
		} else {
			b, eb, hasB = nextB()
		}
	}
	if physical.count != t.cut.count || physical.bytes != t.cut.bytes {
		return tarpActiveReceiptWitness{}, errTarpReceiptIndex
	}
	if physical.digest != t.cut.digest || physical.retiredCount != t.cut.retiredCount || physical.retiredDigest != t.cut.retiredDigest {
		return tarpActiveReceiptWitness{}, errors.New("receipt ledger differs from committed witness")
	}
	if err := relationships.finish(ctx); err != nil {
		return tarpActiveReceiptWitness{}, err
	}
	return live.activeWitness(), nil
}

func tarpRetiredEpochPolicy(config mutationreceipt.Config) mutationreceipt.RetiredEpochPolicy {
	return mutationreceipt.RetiredEpochPolicy{
		Epoch: config.Epoch, Retention: config.Retention, MaxEntries: config.MaxEntries, MaxBytes: config.MaxBytes,
	}
}

func (t *tarpReceiptTable) scanCertified(ctx context.Context, visit func(tarpReceiptPolicy, mutationreceipt.Receipt) error) error {
	policy := t.active.Config
	if t.cut.count > uint64(policy.MaxEntries) || t.cut.bytes > policy.MaxBytes {
		return mutationreceipt.ErrCapacity
	}
	indexes := tarpReceiptIndexVerifier{
		tarpReceiptAdmission: tarpReceiptAdmission{gen: t.gen, snap: t.snap, policy: policy, highWater: t.cut.highWater},
		positionLimit:        t.cut.count,
	}
	if _, err := t.scanAt(ctx, t.cut.highWater, indexes.check, visit); err != nil {
		return err
	}
	return indexes.finish(ctx)
}

func (t *tarpReceiptTable) certifyLedger(ctx context.Context) error {
	policy := t.active.Config
	if t.cut.count > uint64(policy.MaxEntries) || t.cut.bytes > policy.MaxBytes {
		return mutationreceipt.ErrCapacity
	}
	if err := verifyTarpReceiptDeadlines(ctx, t.gen, t.snap, policy, t.cut, nil); err != nil {
		return err
	}
	retired := retiredBaselineInput{active: t.active.Config, highWater: t.cut.highWater}
	return t.scanCertified(ctx, func(policy tarpReceiptPolicy, receipt mutationreceipt.Receipt) error {
		if policy.Epoch != t.cut.epoch {
			return retired.check(retiredBaselineRecord{receipt, tarpRetiredEpochPolicy(policy.Config), policy.fingerprint})
		}
		return nil
	})
}

func sealTarpReceiptLedger(ctx context.Context, target *graphstore.Generation, policy mutationreceipt.Config, cut tarpReceiptCut,
	requireResource bool,
) (graphstore.GenerationServiceSeal, error) {
	return target.SealServiceRows(ctx, func(view *graphstore.ReadView, staged graphstore.GenerationRows) error {
		table, err := openTarpReceiptTableAtCut(ctx, staged.ID(), view.Snapshot, policy, cut, requireResource)
		if err != nil {
			return err
		}
		return table.certifyLedger(ctx)
	}, tarpReceiptLedgerFamilies[:]...)
}

func (t *tarpReceiptTable) capture(ctx context.Context) (mutationreceipt.Snapshot, mutationreceipt.RetiredCatalogSnapshot, error) {
	active := mutationreceipt.Snapshot{
		Version: 1, Epoch: t.cut.epoch, PolicyFingerprint: t.cut.policy, ClockHighWaterMillis: t.cut.highWater,
		Receipts: make([]mutationreceipt.Receipt, 0),
	}
	retired, err := t.captureRetired(ctx, func(receipt mutationreceipt.Receipt) {
		active.Receipts = append(active.Receipts, receipt)
	})
	return active, retired, err
}

// captureRetired certifies the whole pinned ledger and hands each live active
// row to the caller in ID order. Only the retired section is detached here.
func (t *tarpReceiptTable) captureRetired(ctx context.Context, active func(mutationreceipt.Receipt)) (mutationreceipt.RetiredCatalogSnapshot, error) {
	retired := mutationreceipt.RetiredCatalogSnapshot{
		Version: 1, ClockHighWaterMillis: t.cut.highWater, Epochs: []mutationreceipt.RetiredEpochSnapshot{},
	}
	var member *mutationreceipt.RetiredEpochSnapshot
	err := t.scanCertified(ctx, func(policy tarpReceiptPolicy, receipt mutationreceipt.Receipt) error {
		if policy.Epoch == t.cut.epoch {
			active(receipt)
			return nil
		}
		if member == nil || member.Policy.Epoch != policy.Epoch {
			retired.Epochs = append(retired.Epochs, mutationreceipt.RetiredEpochSnapshot{
				Policy: tarpRetiredEpochPolicy(policy.Config),
				State: mutationreceipt.Snapshot{
					Version: 1, Epoch: policy.Epoch, PolicyFingerprint: policy.fingerprint,
					ClockHighWaterMillis: t.cut.highWater,
				},
			})
			member = &retired.Epochs[len(retired.Epochs)-1]
		}
		member.State.Receipts = append(member.State.Receipts, receipt)
		return nil
	})
	if err != nil {
		retired.Epochs = []mutationreceipt.RetiredEpochSnapshot{}
		return retired, err
	}
	return retired, nil
}

// tarpReceiptIdentity binds the checked witnesses to the selected baseline.
// Physical graph commits may change Generation while preserving Lineage.
type tarpReceiptIdentity struct {
	lineage uint64
	cut     tarpReceiptCut
}

func validateTarpRetiredReceiptState(policy mutationreceipt.Config, retired mutationreceipt.RetiredCatalogSnapshot) error {
	config, _, err := retiredCatalogConfig(policy, retired.ClockHighWaterMillis)
	if err != nil {
		return err
	}
	return mutationreceipt.ValidateCanonicalRetiredCatalogSnapshot(config, retired)
}

func certifiedTarpReceiptIdentity(view *graphstore.ReadView, cut tarpReceiptCut, runtime *receiptServingRuntime, highWater int64) (tarpReceiptIdentity, error) {
	if !cut.matchesPublished(runtime) || cut.highWater != highWater {
		return tarpReceiptIdentity{}, errors.New("tarp receipt state does not match the certified cut")
	}
	return tarpReceiptIdentity{lineage: view.Lineage(), cut: cut}, nil
}

// The caller owns the Store clock and the publication cut while selecting
// the view. The returned pin may outlive those locks.
func (r *tarpRelay) pinReceiptTable(ctx context.Context, runtime *receiptServingRuntime, highWater int64) (*graphstore.ReadView, *tarpReceiptTable, tarpReceiptIdentity, error) {
	view, err := r.db.Read()
	if err != nil {
		return nil, nil, tarpReceiptIdentity{}, err
	}
	table, err := openTarpReceiptTable(ctx, view.Generation, view.Snapshot, runtime.policy, r.namespace != "")
	if err == nil {
		var identity tarpReceiptIdentity
		identity, err = certifiedTarpReceiptIdentity(view, table.cut, runtime, highWater)
		if err == nil {
			return view, table, identity, nil
		}
	}
	return nil, nil, tarpReceiptIdentity{}, errors.Join(err, view.Close())
}

// captureReceiptState detaches the active and retired sections and returns
// their certified pin. The caller closes it after borrowing matching Graph
// and Origin rows. A failed capture releases its own pin.
func (r *tarpRelay) captureReceiptState(ctx context.Context, runtime *receiptServingRuntime) (
	active mutationreceipt.Snapshot, retired mutationreceipt.RetiredCatalogSnapshot, view *graphstore.ReadView, err error,
) {
	err = runtime.store.WithClock(func(highWater int64) error {
		pin, table, _, err := r.pinReceiptTable(ctx, runtime, highWater)
		if err != nil {
			return err
		}
		view = pin
		active, retired, err = table.capture(ctx)
		if err != nil {
			return err
		}
		return validateTarpRetiredReceiptState(runtime.policy, retired)
	})
	if err != nil && view != nil {
		err = errors.Join(err, view.Close())
		view = nil
	}
	return active, retired, view, err
}

// prepareFrames adds Receipt policies to the prebuilt Origin header only
// while they fit. It returns the complete header's frame size so the caller
// can defer a negotiated refusal until after Graph validation. The observer
// borrows one intrinsically valid Receipt frame at a time and must not retain it.
func (t *tarpReceiptTable) prepareFrames(ctx context.Context, header *pb.SnapshotHeader, footer *pb.SnapshotFooter, maxFrame int,
	observe func(*pb.SnapshotResponse),
) (tarpActiveReceiptWitness, int, error) {
	metadata := header.ReceiptMetadata
	metadata.ActivePolicy = receiptSnapshotPolicy(t.active.Config, t.cut.policy)
	metadata.ClockHighWaterUnixMs = uint64(t.cut.highWater)
	const metadataField, headerField = 5, 1
	metadataBytes := proto.Size(metadata)
	headerBase := proto.Size(header) - protowire.SizeTag(metadataField) - protowire.SizeBytes(metadataBytes)
	frameBytes := func() int {
		return protowire.SizeTag(headerField) +
			protowire.SizeBytes(headerBase+protowire.SizeTag(metadataField)+protowire.SizeBytes(metadataBytes))
	}
	headerBytes := frameBytes()
	var previousRetired mutationreceipt.Epoch
	witness, err := t.scanAt(ctx, t.cut.highWater, nil, func(policy tarpReceiptPolicy, rec mutationreceipt.Receipt) error {
		frame, err := t.frame(rec)
		if err != nil {
			return err
		}
		observe(frame)
		if policy.Epoch != t.cut.epoch {
			if policy.Epoch != previousRetired {
				footer.RetiredEpochCount++
				if headerBytes <= receiptsnapshot.MaxFrameBytes {
					metadataBytes += retiredSnapshotPolicyFieldBytes(policy.Config)
					headerBytes = frameBytes()
					if headerBytes <= maxFrame {
						metadata.RetiredPolicies = append(metadata.RetiredPolicies, receiptSnapshotPolicy(policy.Config, policy.fingerprint))
					}
				}
				previousRetired = policy.Epoch
			}
			footer.RetiredReceiptCount++
		}
		return nil
	})
	if err != nil {
		return tarpActiveReceiptWitness{}, 0, err
	}
	indexed, err := readTarpReceiptLiveUsage(ctx, t.gen, t.snap, t.cut)
	if err != nil {
		return tarpActiveReceiptWitness{}, 0, err
	}
	if indexed.Count != witness.count || indexed.Bytes != witness.bytes || indexed.Digest != witness.digest {
		return tarpActiveReceiptWitness{}, 0, errTarpReceiptIndex
	}
	if footer.RetiredEpochCount > uint64(snapshotRetiredPolicyLimit) {
		return tarpActiveReceiptWitness{}, 0, errors.New("receipt Snapshot header exceeds the frame limit")
	}
	if headerBytes > receiptsnapshot.MaxFrameBytes {
		return tarpActiveReceiptWitness{}, 0, fmt.Errorf("receipt Snapshot frame is nil or exceeds %d bytes", receiptsnapshot.MaxFrameBytes)
	}
	footer.ActiveReceiptCount = witness.count
	footer.OriginCount = uint64(len(metadata.OriginCutoffs))
	if metadata.OriginSection != nil {
		footer.OriginCount = metadata.OriginSection.Count
	}
	return witness, headerBytes, ValidateReceiptSnapshotFrame(&pb.SnapshotResponse{Entry: &pb.SnapshotResponse_Header{Header: header}})
}

func retiredSnapshotPolicyFieldBytes(policy mutationreceipt.Config) int {
	// Decoded, validated ReceiptPolicy rows encode all five fields. Size the
	// repeated entry without constructing policy objects for a refused suffix.
	size := protowire.SizeTag(1) + protowire.SizeBytes(len(policy.Epoch)) +
		protowire.SizeTag(2) + protowire.SizeBytes(sha256.Size) +
		protowire.SizeTag(3) + protowire.SizeVarint(uint64(policy.Retention/time.Millisecond)) +
		protowire.SizeTag(4) + protowire.SizeVarint(uint64(policy.MaxEntries)) +
		protowire.SizeTag(5) + protowire.SizeVarint(policy.MaxBytes)
	return protowire.SizeTag(4) + protowire.SizeBytes(size)
}

func (t *tarpReceiptTable) frame(rec mutationreceipt.Receipt) (*pb.SnapshotResponse, error) {
	row, err := receiptSnapshotRow(rec)
	if err != nil {
		return nil, err
	}
	f := &pb.SnapshotResponse{Entry: &pb.SnapshotResponse_Receipt{Receipt: row}}
	return f, ValidateReceiptSnapshotFrame(f)
}
