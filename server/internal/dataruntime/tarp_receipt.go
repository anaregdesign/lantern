package dataruntime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"time"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/dataruntime/internal/receiptdeadline"
	"github.com/anaregdesign/lantern/server/internal/protoschema"
	"github.com/anaregdesign/tarp"
	"google.golang.org/protobuf/proto"
)

const (
	tarpReceiptManifest byte = 4
	tarpReceiptRow      byte = 5
	tarpRetiredPolicy   byte = 6
	tarpRetiredRow      byte = 7
	tarpReceiptBaseline byte = 8
)

type tarpReceiptCut struct {
	epoch          mutationreceipt.Epoch
	policy         [32]byte
	endpoint       [16]byte
	highWater      int64
	count          uint64
	bytes          uint64
	digest         [32]byte
	retiredCount   uint64
	retiredDigest  [32]byte
	baselineDigest [32]byte
	deadlineRoot   [32]byte
}

// matchesPublished checks the serving identity while the caller holds the
// publication cut. The snapshot's clock is checked separately by borrowers
// that also sample the active Store.
func (c tarpReceiptCut) matchesPublished(runtime *receiptServingRuntime) bool {
	return runtime != nil && runtime.store != nil && c.epoch == runtime.epoch && c.endpoint == runtime.generation &&
		c.policy == runtime.store.PolicyFingerprint() && c.baselineDigest == runtime.committedBaseline
}

func (c tarpReceiptCut) encode() []byte {
	out := append([]byte("LNRC3"), c.epoch[:]...)
	out = append(out, c.policy[:]...)
	out = append(out, c.endpoint[:]...)
	out = binary.BigEndian.AppendUint64(out, uint64(c.highWater))
	out = binary.BigEndian.AppendUint64(out, c.count)
	out = append(out, c.digest[:]...)
	out = binary.BigEndian.AppendUint64(out, c.retiredCount)
	out = append(out, c.retiredDigest[:]...)
	out = append(out, c.baselineDigest[:]...)
	out = binary.BigEndian.AppendUint64(out, c.bytes)
	return append(out, c.deadlineRoot[:]...)
}
func readTarpReceiptCut(snap *tarp.Snapshot, gen uint64) (tarpReceiptCut, error) {
	var c tarpReceiptCut
	raw, err := snap.Get(tarpServiceKey(gen, tarpReceiptManifest))
	if err != nil {
		return c, err
	}
	if len(raw) >= 5 && string(raw[:5]) != "LNRC3" {
		return c, fmt.Errorf("unsupported Tarp receipt manifest format %q", raw[:5])
	}
	if len(raw) != 229 {
		return c, errors.New("invalid Tarp receipt manifest")
	}
	copy(c.epoch[:], raw[5:21])
	copy(c.policy[:], raw[21:53])
	copy(c.endpoint[:], raw[53:69])
	c.highWater = int64(binary.BigEndian.Uint64(raw[69:77]))
	c.count = binary.BigEndian.Uint64(raw[77:85])
	copy(c.digest[:], raw[85:117])
	c.retiredCount = binary.BigEndian.Uint64(raw[117:125])
	copy(c.retiredDigest[:], raw[125:157])
	copy(c.baselineDigest[:], raw[157:189])
	c.bytes = binary.BigEndian.Uint64(raw[189:197])
	copy(c.deadlineRoot[:], raw[197:229])
	if c.epoch == (mutationreceipt.Epoch{}) || c.endpoint == ([16]byte{}) || c.highWater < 0 || c.highWater > math.MaxInt64/int64(time.Millisecond) {
		return c, errors.New("invalid Tarp receipt binding or high-water")
	}
	marker, err := snap.Get(tarpServiceKey(gen, tarpReceiptBaseline))
	if c.baselineDigest == ([32]byte{}) && errors.Is(err, tarp.ErrNotFound) {
		return c, nil
	}
	if err != nil {
		return c, err
	}
	m, err := unmarshalReceiptBaselineMarker(marker)
	if err != nil || m.Digest != c.baselineDigest || m.Epoch != c.epoch || m.PolicyFingerprint != c.policy || m.RotatedGeneration != c.endpoint || m.ReceiptHighWaterMillis > c.highWater {
		return c, errors.New("invalid Tarp receipt baseline binding")
	}
	return c, nil
}

// Each row contributes its canonical hash to the order-independent active
// ledger checksum. Updates and removals change the checksum in the same batch.
func (c *tarpReceiptCut) toggleRow(data []byte) {
	c.xorRowHash(sha256.Sum256(data))
}

func (c *tarpReceiptCut) xorRowHash(hash [sha256.Size]byte) {
	for i, v := range hash {
		c.digest[i] ^= v
	}
}

// Retired rows and policies are immutable for a generation. Their family
// and identity bind each checksum to its physical catalog membership.
func (c *tarpReceiptCut) addRetired(family byte, key, data []byte) {
	h := sha256.New()
	h.Write([]byte{family})
	h.Write(key)
	h.Write(data)
	var sum [32]byte
	h.Sum(sum[:0])
	for i := range sum {
		c.retiredDigest[i] ^= sum[i]
	}
	c.retiredCount++
}

func encodeTarpReceipt(receipt mutationreceipt.Receipt) ([]byte, error) {
	row, err := receiptSnapshotRow(receipt)
	if err != nil {
		return nil, err
	}
	return proto.MarshalOptions{Deterministic: true}.Marshal(row)
}
func decodeTarpReceipt(raw, keyID []byte) (mutationreceipt.Receipt, error) {
	row := new(pb.SnapshotReceipt)
	if err := proto.Unmarshal(raw, row); err != nil {
		return mutationreceipt.Receipt{}, err
	}
	if !bytes.Equal(row.GetOperationId(), keyID) || protoschema.RejectUnknownFields(row.ProtoReflect()) != nil {
		return mutationreceipt.Receipt{}, errors.New("invalid stored receipt identity")
	}
	return receiptFromSnapshotRow(row)
}

// observeReceiptStatuses pins after clock persistence while the Store still
// owns the clock. The caller holds the shared graph publication cut and the
// public receipt operation lease, which fence mutation and baseline install.
func (r *tarpRelay) observeReceiptStatuses(
	ctx context.Context,
	runtime *receiptServingRuntime,
	ids []mutationreceipt.ID,
	now time.Time,
) ([]mutationreceipt.Observation, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var view *graphstore.ReadView
	defer func() {
		if view != nil {
			_ = view.Close()
		}
	}()
	var retiredRetentions map[mutationreceipt.Epoch]int64
	_, observations, err := runtime.store.ObserveManyFrom(ids, now, func(
		id mutationreceipt.ID, epoch mutationreceipt.Epoch, issued int64, effective time.Time,
	) (mutationreceipt.Receipt, bool, error) {
		var receipt mutationreceipt.Receipt
		if err := ctx.Err(); err != nil {
			return receipt, false, err
		}
		if view == nil {
			var err error
			view, err = r.db.Read()
			if err != nil {
				return receipt, false, err
			}
			cut, err := readTarpReceiptCut(view.Snapshot, view.Generation)
			if err != nil {
				return receipt, false, err
			}
			if !cut.matchesPublished(runtime) || cut.highWater != effective.UnixMilli() {
				return receipt, false, errors.New("tarp receipt status does not match the certified cut")
			}
		}
		retired := epoch != runtime.epoch
		key := tarpServiceKey(view.Generation, tarpReceiptRow)
		if retired {
			key = append(tarpServiceKey(view.Generation, tarpRetiredRow), epoch[:]...)
		}
		raw, err := view.Snapshot.Get(append(key, id[:]...))
		if errors.Is(err, tarp.ErrNotFound) {
			return receipt, false, nil
		}
		if err != nil {
			return receipt, false, err
		}
		receipt, err = decodeTarpReceipt(raw, id[:])
		if err != nil {
			return receipt, false, err
		}
		retention := runtime.policy.Retention.Milliseconds()
		if retired {
			var cached bool
			retention, cached = retiredRetentions[epoch]
			if !cached {
				retention, err = readTarpRetiredReceiptRetention(view, epoch, effective.UnixMilli())
				if err != nil {
					return receipt, false, err
				}
				if retiredRetentions == nil {
					retiredRetentions = make(map[mutationreceipt.Epoch]int64)
				}
				retiredRetentions[epoch] = retention
			}
		}
		if issued > math.MaxInt64-retention || receipt.DeadlineMillis != issued+retention {
			return receipt, false, errors.New("invalid Tarp receipt deadline for committed epoch policy")
		}
		return receipt, true, nil
	})
	return observations, err
}

func readTarpRetiredReceiptRetention(view *graphstore.ReadView, epoch mutationreceipt.Epoch, highWater int64) (int64, error) {
	raw, err := view.Snapshot.Get(append(tarpServiceKey(view.Generation, tarpRetiredPolicy), epoch[:]...))
	if err != nil {
		return 0, err
	}
	var wire pb.ReceiptPolicy
	if err := proto.Unmarshal(raw, &wire); err != nil {
		return 0, err
	}
	if err := protoschema.RejectUnknownFields(wire.ProtoReflect()); err != nil {
		return 0, err
	}
	cfg, _, err := receiptSnapshotStoreState(&wire, uint64(highWater))
	if err != nil {
		return 0, err
	}
	if cfg.Epoch != epoch {
		return 0, errors.New("stored retired receipt policy identity mismatch")
	}
	return cfg.Retention.Milliseconds(), nil
}

func (c *tarpReceiptCut) addActiveReceipt(policy mutationreceipt.Config, row mutationreceipt.Receipt, digest [sha256.Size]byte) error {
	cost := row.LogicalBytes()
	if c.count >= uint64(policy.MaxEntries) || c.bytes > policy.MaxBytes || cost > policy.MaxBytes-c.bytes {
		return mutationreceipt.ErrCapacity
	}
	c.count++
	c.bytes += cost
	c.xorRowHash(digest)
	return nil
}

// stageReceipts persists original results independently of the bounded relay
// window. Expired follower evidence is not resurrected on replay.
func (r *tarpRelay) stageReceipts(gen uint64, snap *tarp.Snapshot, b graphstore.Writer, meta receiptWALEnvelopeMetadata) error {
	if r.receiptPolicy == nil {
		return errors.New("receipt-bearing envelope in graph-only Tarp profile")
	}
	cut, err := readTarpReceiptCut(snap, gen)
	if err != nil {
		return err
	}
	if cut.epoch != meta.epoch || cut.policy != meta.policy {
		return errors.New("Tarp receipt epoch or policy mismatch")
	}
	indexes := tarpReceiptIndexChanges{
		tarpReceiptAdmission: tarpReceiptAdmission{gen: gen, snap: snap, policy: *r.receiptPolicy, highWater: cut.highWater},
		writer:               b,
	}
	prior := cut.deadlineWitness()
	var effects []receiptdeadline.Effect
	for _, receipt := range meta.receipts {
		if receipt.DeadlineMillis <= cut.highWater {
			continue
		}
		raw, e := encodeTarpReceipt(receipt)
		if e != nil {
			return e
		}
		key := append(tarpServiceKey(gen, tarpReceiptRow), receipt.ID[:]...)
		existing, e := snap.Get(key)
		if e == nil {
			if !bytes.Equal(existing, raw) {
				return mutationreceipt.ErrIntentConflict
			}
			if err := indexes.checkRowBindings(receipt); err != nil {
				return err
			}
			continue
		}
		if !errors.Is(e, tarp.ErrNotFound) {
			return e
		}
		digest := sha256.Sum256(raw)
		if err := cut.addActiveReceipt(*r.receiptPolicy, receipt, digest); err != nil {
			return err
		}
		if err := indexes.add(receipt); err != nil {
			return err
		}
		b.Put(key, raw)
		effects = append(effects, receiptdeadline.Effect{Entry: receiptDeadlineEntry(receipt, digest)})
	}
	indexes.flushGroups()
	if err := stageTarpReceiptDeadlineEffects(context.Background(), gen, snap, b, prior, &cut, effects); err != nil {
		return err
	}
	b.Put(tarpServiceKey(gen, tarpReceiptManifest), cut.encode())
	return nil
}

// advanceReceiptClock is the synchronous time observation boundary, including
// read-only status and rejected admission. Active IDs are ordered by issue time
// within their fixed epoch and retention policy. Physically expired rows can
// be cleared in bounded commits once the high-water is durable.
func (r *tarpRelay) advanceReceiptClock(ms int64) error {
	if ms < 0 || ms > math.MaxInt64/int64(time.Millisecond) {
		return mutationreceipt.ErrInvalidClock
	}
	for {
		more := false
		err := r.db.Update(func(gen uint64, snap *tarp.Snapshot, b *tarp.WriteBatch) error {
			cut, err := readTarpReceiptCut(snap, gen)
			if err != nil {
				return err
			}
			if ms < cut.highWater {
				return mutationreceipt.ErrInvalidClock
			}
			changed := ms > cut.highWater
			cut.highWater = ms
			prior := cut.deadlineWitness()
			lo, hi := tarp.PrefixRange(tarpServiceKey(gen, tarpReceiptRow))
			var effects []receiptdeadline.Effect
			indexes := tarpReceiptIndexChanges{
				tarpReceiptAdmission: tarpReceiptAdmission{gen: gen, snap: snap, policy: *r.receiptPolicy, highWater: cut.highWater},
				writer:               b,
			}
			for row, e := range snap.ScanRange(context.Background(), lo, hi) {
				if e != nil {
					return e
				}
				rec, e := decodeTarpReceipt(row.Value, row.Key[len(lo):])
				if e != nil {
					return e
				}
				if rec.DeadlineMillis > ms {
					break
				}
				if len(effects) == 256 {
					more = true
					break
				}
				cost := rec.LogicalBytes()
				if cut.count == 0 || cut.bytes < cost {
					return errors.New("tarp receipt usage underflow")
				}
				if err := indexes.remove(rec); err != nil {
					return err
				}
				b.Delete(row.Key)
				cut.count--
				cut.bytes -= cost
				digest := sha256.Sum256(row.Value)
				cut.xorRowHash(digest)
				effects = append(effects, receiptdeadline.Effect{Entry: receiptDeadlineEntry(rec, digest), Remove: true})
				changed = true
			}
			indexes.flushGroups()
			if err := stageTarpReceiptDeadlineEffects(context.Background(), gen, snap, b, prior, &cut, effects); err != nil {
				return err
			}
			if changed {
				b.Put(tarpServiceKey(gen, tarpReceiptManifest), cut.encode())
			}
			return nil
		})
		if err != nil || !more {
			return err
		}
	}
}

// NewTarpReceiptServingRuntime binds a fresh or existing Tarp data cut to
// an explicitly configured receipt policy. Fresh and restart are distinct:
// neither may silently replace or initialize the other's state.
func NewTarpReceiptServingRuntime(ctx context.Context, graph *graphcache.GraphCache[string, *pb.Vertex], db *graphstore.DB, stage TarpGraphStager, config ReceiptDatabaseConfig, fresh bool) (*ServingRuntime, error) {
	if db == nil || db.NodeID() != config.NodeID || config.NodeID == (hlc.NodeID{}) || config.BaselineCodec == nil || config.ConfigureGraph == nil {
		return nil, errors.New("invalid Tarp receipt runtime configuration")
	}
	policy := clearReceiptClockHighWater(config.Receipt)
	validator, err := mutationreceipt.New(policy)
	if err != nil {
		return nil, err
	}
	view, err := db.Read()
	if err != nil {
		return nil, err
	}
	revision := view.Revision
	_ = view.Close()
	if (revision == 0) != fresh {
		if fresh {
			return nil, fmt.Errorf("fresh Tarp receipt directory already initialized: %w", fs.ErrExist)
		}
		return nil, fmt.Errorf("missing persisted Tarp receipt initialization: %w", fs.ErrNotExist)
	}
	// The Receipt baseline workspace belongs to this process lock and has
	// no selected state. Discard any interrupted attempt before admission.
	retiredSpoolPath := db.Directory() + retiredBaselineSpoolSuffix
	if err := reclaimRetiredBaselineSpool(retiredSpoolPath); err != nil {
		return nil, fmt.Errorf("remove interrupted receipt baseline spool: %w", err)
	}
	rt, err := newTarpServingRuntime(ctx, graph, db, config.Log, stage, config.NamespaceFormat, &policy, validator.PolicyFingerprint())
	if err != nil {
		return nil, err
	}
	view, err = db.Read()
	if err != nil {
		return nil, errors.Join(err, rt.log.Close())
	}
	cut, err := readTarpReceiptStartupState(ctx, view.Snapshot, view.Generation, policy, retiredSpoolPath)
	_ = view.Close()
	if err != nil {
		return nil, errors.Join(err, rt.log.Close())
	}
	now := config.Now
	if now.IsZero() {
		now = time.Now()
	}
	startup := config.Receipt
	if startup.ClockHighWater.Before(now) {
		startup.ClockHighWater = now
	}
	if recovered := time.UnixMilli(cut.highWater); startup.ClockHighWater.Before(recovered) {
		startup.ClockHighWater = recovered
	}
	store, err := mutationreceipt.NewExternalAdmissionStore(startup, rt.tarp.advanceReceiptClock)
	if err != nil {
		return nil, errors.Join(err, rt.log.Close())
	}
	ms := store.Stats().HighWaterMillis
	if err = rt.clock.RestoreFloor(hlc.Timestamp{WallNs: ms * int64(time.Millisecond), NodeID: db.NodeID()}); err != nil {
		return nil, errors.Join(err, rt.log.Close())
	}
	rt.receipt = &receiptServingRuntime{receiptLedger: &receiptLedger{store: store}, policy: policy, epoch: policy.Epoch, generation: cut.endpoint, operationAdmission: newReceiptOperationAdmission(), baselineCodec: config.BaselineCodec, retiredSpoolPath: retiredSpoolPath, defaultTTL: config.DefaultTTL, configureGraph: config.ConfigureGraph}
	if cut.baselineDigest != ([32]byte{}) {
		rt.receipt.committedBaseline = cut.baselineDigest
	}
	if err = rt.tarp.trimRelay(ctx); err != nil {
		return nil, errors.Join(err, rt.log.Close())
	}
	if err = graph.CompleteStorageRecovery(ctx); err != nil {
		return nil, errors.Join(err, rt.log.Close())
	}
	if err = db.EnsureTombstoneDeadlines(ctx); err != nil {
		return nil, errors.Join(err, rt.log.Close())
	}
	if err = graph.CertifyStorageVertexTombstones(ctx); err != nil {
		return nil, errors.Join(err, rt.log.Close())
	}
	if err = graph.CertifyStorageContributionTombstones(ctx); err != nil {
		return nil, errors.Join(err, rt.log.Close())
	}
	if err = graph.CertifyStorageEdgeTombstones(ctx); err != nil {
		return nil, errors.Join(err, rt.log.Close())
	}
	return rt, nil
}

// readTarpReceiptStartupState certifies both ledger families before attaching
// the Store's clock sink. Active groups are joined in index order; retired
// relationships use fixed-width scratch runs. Result bytes stay in the scan.
func readTarpReceiptStartupState(ctx context.Context, snap *tarp.Snapshot, gen uint64, policy mutationreceipt.Config, scratchDir string) (_ tarpReceiptCut, err error) {
	t, err := openTarpReceiptTable(ctx, gen, snap, policy)
	if err != nil {
		return tarpReceiptCut{}, err
	}
	if t.cut.count > uint64(policy.MaxEntries) || t.cut.bytes > policy.MaxBytes {
		return tarpReceiptCut{}, mutationreceipt.ErrCapacity
	}
	if err := verifyTarpReceiptDeadlines(ctx, gen, snap, policy, t.cut, nil); err != nil {
		return tarpReceiptCut{}, err
	}
	retiredConfig, _, err := retiredCatalogConfig(policy, t.cut.highWater)
	if err != nil {
		return tarpReceiptCut{}, err
	}
	policies := uint64(len(t.retired))
	if t.cut.retiredCount < policies {
		return tarpReceiptCut{}, errors.New("receipt ledger differs from committed witness")
	}
	maxRetiredRows := min(uint64(retiredConfig.MaxEntries), t.cut.retiredCount-policies)
	// Small histories use an explicit, fixed bound without requiring scratch
	// beside the database. Larger histories use the same owner as native install.
	const maxInMemoryRetiredRelationships = 256
	if maxRetiredRows <= maxInMemoryRetiredRelationships {
		retiredConfig.MaxEntries = int(max(1, maxRetiredRows))
		retired, err := mutationreceipt.NewRetiredSnapshotValidator(retiredConfig)
		if err != nil {
			return tarpReceiptCut{}, err
		}
		return t.cut, t.validateStartupRows(ctx, retired)
	}
	if err := prepareRetiredBaselineSpoolDirectory(scratchDir); err != nil {
		return tarpReceiptCut{}, err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(scratchDir)) }()
	err = verifyReceiptSnapshotRelationships(ctx, scratchDir, maxRetiredRows, policy.Epoch,
		func(record func(mutationreceipt.SnapshotRelationship) error) error {
			retired, err := mutationreceipt.NewRetiredSnapshotValidatorRecordingRelationships(retiredConfig, record)
			if err != nil {
				return err
			}
			return t.validateStartupRows(ctx, retired)
		})
	return t.cut, err
}
