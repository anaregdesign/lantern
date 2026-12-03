package dataruntime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"iter"
	"math"
	"slices"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/protoschema"
	"github.com/anaregdesign/lantern/server/internal/prototime"
	"github.com/anaregdesign/tarp"
	"google.golang.org/protobuf/proto"
)

// The policy catalog is bounded by the configured receipt capacity. All
// original outcome bytes are read one operation at a time from a pinned cut.
type tarpReceiptTable struct {
	gen           uint64
	snap          *tarp.Snapshot
	cut           tarpReceiptCut
	policies      map[mutationreceipt.Epoch]mutationreceipt.Config
	retired       []mutationreceipt.Epoch
	policyWitness tarpReceiptCut
}

func openTarpReceiptTable(ctx context.Context, gen uint64, snap *tarp.Snapshot, active mutationreceipt.Config) (*tarpReceiptTable, error) {
	cut, err := readTarpReceiptCut(snap, gen)
	if err != nil {
		return nil, err
	}
	validator, err := mutationreceipt.New(active)
	if err != nil {
		return nil, err
	}
	if cut.epoch != active.Epoch || cut.policy != validator.PolicyFingerprint() {
		return nil, errors.New("incompatible active Tarp receipt policy")
	}
	t := &tarpReceiptTable{gen: gen, snap: snap, cut: cut, policies: map[mutationreceipt.Epoch]mutationreceipt.Config{active.Epoch: active}}
	lower, upper := tarp.PrefixRange(tarpServiceKey(gen, tarpRetiredPolicy))
	for row, err := range snap.ScanRange(ctx, lower, upper) {
		if err != nil {
			return nil, err
		}
		var wire pb.ReceiptPolicy
		if err = proto.Unmarshal(row.Value, &wire); err != nil {
			return nil, err
		}
		if err := protoschema.RejectUnknownFields(wire.ProtoReflect()); err != nil {
			return nil, err
		}
		cfg, _, err := receiptSnapshotStoreState(&wire, uint64(cut.highWater))
		if err != nil {
			return nil, err
		}
		if _, dup := t.policies[cfg.Epoch]; dup || !bytes.Equal(row.Key[len(lower):], cfg.Epoch[:]) {
			return nil, errors.New("stored retired receipt policy identity mismatch")
		}
		if len(t.retired) >= active.MaxEntries {
			return nil, mutationreceipt.ErrCapacity
		}
		t.retired = append(t.retired, cfg.Epoch)
		t.policies[cfg.Epoch] = cfg
		t.policyWitness.addRetired(tarpRetiredPolicy, cfg.Epoch[:], row.Value)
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

type tarpReceiptScanWitness struct {
	active  tarpActiveReceiptWitness
	retired map[mutationreceipt.Epoch]uint64
}

// scanAt verifies the physical ledger and reports the exact live suffix of
// that same cut at highWater. A later observation may hide retained rows;
// an earlier observation cannot reconstruct rows already pruned from the cut.
// The two physical families merge in canonical operation ID order.
func (t *tarpReceiptTable) scanAt(ctx context.Context, highWater int64, checkActive func(mutationreceipt.Receipt) error, visit func(mutationreceipt.Epoch, mutationreceipt.Receipt) error) (tarpReceiptScanWitness, error) {
	if highWater < t.cut.highWater || highWater > math.MaxInt64/int64(time.Millisecond) {
		return tarpReceiptScanWitness{}, mutationreceipt.ErrInvalidClock
	}
	physical := t.policyWitness
	live := tarpReceiptCut{epoch: t.cut.epoch, policy: t.cut.policy, highWater: highWater}
	nextA, closeA := iter.Pull2(t.records(ctx, tarpReceiptRow))
	defer closeA()
	nextB, closeB := iter.Pull2(t.records(ctx, tarpRetiredRow))
	defer closeB()
	a, ea, hasA := nextA()
	b, eb, hasB := nextB()
	retired := make(map[mutationreceipt.Epoch]uint64, len(t.retired))
	for hasA || hasB {
		if err := errors.Join(ea, eb); err != nil {
			return tarpReceiptScanWitness{}, err
		}
		useActive := hasA && (!hasB || bytes.Compare(a.keyID, b.keyID) < 0)
		record := b
		if useActive {
			record = a
		}
		rec, err := decodeTarpReceipt(record.raw, record.keyID)
		if err != nil {
			return tarpReceiptScanWitness{}, err
		}
		epoch := receiptSnapshotReceiptEpoch(rec.ID)
		cfg, known := t.policies[epoch]
		if !known || record.retired == (epoch == t.cut.epoch) {
			return tarpReceiptScanWitness{}, errors.New("receipt outside its committed epoch")
		}
		isLive := rec.DeadlineMillis > highWater
		if record.retired {
			physical.addRetired(tarpRetiredRow, record.key, record.raw)
			if isLive {
				retired[epoch]++
				if retired[epoch] > uint64(cfg.MaxEntries) {
					return tarpReceiptScanWitness{}, mutationreceipt.ErrCapacity
				}
			}
		} else {
			if err := mutationreceipt.ValidateStoredActiveReceiptRow(cfg, t.cut.highWater, rec); err != nil {
				return tarpReceiptScanWitness{}, err
			}
			cost := rec.LogicalBytes()
			if physical.count == t.cut.count || cost > t.cut.bytes-physical.bytes {
				return tarpReceiptScanWitness{}, errTarpReceiptIndex
			}
			hash := sha256.Sum256(record.raw)
			physical.count++
			physical.bytes += cost
			physical.xorRowHash(hash)
			if checkActive != nil {
				if err = checkActive(rec); err != nil {
					return tarpReceiptScanWitness{}, err
				}
			}
			if isLive {
				if live.count >= uint64(cfg.MaxEntries) || cost > cfg.MaxBytes-live.bytes {
					return tarpReceiptScanWitness{}, mutationreceipt.ErrCapacity
				}
				live.count++
				live.bytes += cost
				live.xorRowHash(hash)
			}
		}
		if isLive && visit != nil {
			if err := visit(epoch, rec); err != nil {
				return tarpReceiptScanWitness{}, err
			}
		}
		if useActive {
			a, ea, hasA = nextA()
		} else {
			b, eb, hasB = nextB()
		}
	}
	if physical.count != t.cut.count || physical.bytes != t.cut.bytes {
		return tarpReceiptScanWitness{}, errTarpReceiptIndex
	}
	if physical.digest != t.cut.digest || physical.retiredCount != t.cut.retiredCount || physical.retiredDigest != t.cut.retiredDigest {
		return tarpReceiptScanWitness{}, errors.New("receipt ledger differs from committed witness")
	}
	if err := ctx.Err(); err != nil {
		return tarpReceiptScanWitness{}, err
	}
	return tarpReceiptScanWitness{active: live.activeWitness(), retired: retired}, nil
}

func tarpRetiredEpochPolicy(config mutationreceipt.Config) mutationreceipt.RetiredEpochPolicy {
	return mutationreceipt.RetiredEpochPolicy{
		Epoch: config.Epoch, Retention: config.Retention, MaxEntries: config.MaxEntries, MaxBytes: config.MaxBytes,
	}
}

func (t *tarpReceiptTable) scanCertified(ctx context.Context, visit func(mutationreceipt.Epoch, mutationreceipt.Receipt) error) error {
	policy := t.policies[t.cut.epoch]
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

func (t *tarpReceiptTable) validateStartupRows(ctx context.Context, retired *mutationreceipt.RetiredSnapshotValidator) error {
	return t.scanCertified(ctx, func(epoch mutationreceipt.Epoch, receipt mutationreceipt.Receipt) error {
		if epoch != t.cut.epoch {
			return retired.Add(tarpRetiredEpochPolicy(t.policies[epoch]), receipt)
		}
		return nil
	})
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
	members := make(map[mutationreceipt.Epoch]*mutationreceipt.RetiredEpochSnapshot)
	for _, epoch := range t.retired {
		cfg := t.policies[epoch]
		validator, err := mutationreceipt.New(cfg)
		if err != nil {
			return retired, err
		}
		members[epoch] = &mutationreceipt.RetiredEpochSnapshot{
			Policy: tarpRetiredEpochPolicy(cfg),
			State: mutationreceipt.Snapshot{
				Version: 1, Epoch: epoch, PolicyFingerprint: validator.PolicyFingerprint(),
				ClockHighWaterMillis: t.cut.highWater,
			},
		}
	}
	err := t.scanCertified(ctx, func(epoch mutationreceipt.Epoch, receipt mutationreceipt.Receipt) error {
		if epoch == t.cut.epoch {
			active(receipt)
		} else {
			m := members[epoch]
			m.State.Receipts = append(m.State.Receipts, receipt)
		}
		return nil
	})
	if err != nil {
		return retired, err
	}
	for _, e := range t.retired {
		m := members[e]
		if len(m.State.Receipts) != 0 {
			retired.Epochs = append(retired.Epochs, *m)
		}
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

func (r *tarpRelay) withReceiptTable(ctx context.Context, runtime *receiptServingRuntime, read func(*tarpReceiptTable, tarpReceiptIdentity) error) error {
	return runtime.store.WithClock(func(highWater int64) error {
		view, table, identity, err := r.pinReceiptTable(ctx, runtime, highWater)
		if err != nil {
			return err
		}
		defer func() { _ = view.Close() }()
		return read(table, identity)
	})
}

// The caller owns the Store clock and the publication cut while selecting
// the view. The returned pin may outlive those locks.
func (r *tarpRelay) pinReceiptTable(ctx context.Context, runtime *receiptServingRuntime, highWater int64) (*graphstore.ReadView, *tarpReceiptTable, tarpReceiptIdentity, error) {
	view, err := r.db.Read()
	if err != nil {
		return nil, nil, tarpReceiptIdentity{}, err
	}
	table, err := openTarpReceiptTable(ctx, view.Generation, view.Snapshot, runtime.policy)
	if err == nil {
		var identity tarpReceiptIdentity
		identity, err = certifiedTarpReceiptIdentity(view, table.cut, runtime, highWater)
		if err == nil {
			return view, table, identity, nil
		}
	}
	return nil, nil, tarpReceiptIdentity{}, errors.Join(err, view.Close())
}

// captureReceiptState detaches the active and retired sections from the same
// certified ledger cut. The caller owns the temporary export rows.
func (r *tarpRelay) captureReceiptState(ctx context.Context, runtime *receiptServingRuntime) (active mutationreceipt.Snapshot, retired mutationreceipt.RetiredCatalogSnapshot, identity tarpReceiptIdentity, err error) {
	err = r.withReceiptTable(ctx, runtime, func(table *tarpReceiptTable, selected tarpReceiptIdentity) error {
		identity = selected
		var err error
		active, retired, err = table.capture(ctx)
		if err != nil {
			return err
		}
		return validateTarpRetiredReceiptState(runtime.policy, retired)
	})
	return active, retired, identity, err
}

func (t *tarpReceiptTable) prepareFrames(ctx context.Context, header *pb.SnapshotHeader, footer *pb.SnapshotFooter, origins []OriginState) (tarpActiveReceiptWitness, error) {
	metadata := &pb.SnapshotReceiptMetadata{ActivePolicy: receiptSnapshotPolicy(t.policies[t.cut.epoch], t.cut.policy), ClockHighWaterUnixMs: uint64(t.cut.highWater)}
	for _, o := range origins {
		metadata.OriginCutoffs = append(metadata.OriginCutoffs, &pb.OriginState{Origin: slices.Clone(o.Origin[:]), LastSeq: o.LastSeq, LastHlc: prototime.EncodeHLC(o.LastHLC)})
	}
	witness, err := t.scanAt(ctx, t.cut.highWater, nil, func(_ mutationreceipt.Epoch, rec mutationreceipt.Receipt) error {
		_, err := t.frame(rec)
		return err
	})
	if err != nil {
		return tarpActiveReceiptWitness{}, err
	}
	indexed, err := readTarpReceiptLiveUsage(ctx, t.gen, t.snap, t.cut)
	if err != nil {
		return tarpActiveReceiptWitness{}, err
	}
	if indexed.Count != witness.active.count || indexed.Bytes != witness.active.bytes || indexed.Digest != witness.active.digest {
		return tarpActiveReceiptWitness{}, errTarpReceiptIndex
	}
	footer.ActiveReceiptCount = witness.active.count
	footer.OriginCount = uint64(len(origins))
	for _, epoch := range t.retired {
		count := witness.retired[epoch]
		if count == 0 {
			continue
		}
		cfg := t.policies[epoch]
		validator, err := mutationreceipt.New(cfg)
		if err != nil {
			return tarpActiveReceiptWitness{}, err
		}
		metadata.RetiredPolicies = append(metadata.RetiredPolicies, receiptSnapshotPolicy(cfg, validator.PolicyFingerprint()))
		footer.RetiredReceiptCount += count
		footer.RetiredEpochCount++
	}
	header.ReceiptMetadata = metadata
	return witness.active, ValidateReceiptSnapshotFrame(&pb.SnapshotResponse{Entry: &pb.SnapshotResponse_Header{Header: header}})
}

func (t *tarpReceiptTable) frame(rec mutationreceipt.Receipt) (*pb.SnapshotResponse, error) {
	row, err := receiptSnapshotRow(rec)
	if err != nil {
		return nil, err
	}
	f := &pb.SnapshotResponse{Entry: &pb.SnapshotResponse_Receipt{Receipt: row}}
	return f, ValidateReceiptSnapshotFrame(f)
}
