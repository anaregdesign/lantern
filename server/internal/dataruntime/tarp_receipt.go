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
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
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

	tarpReceiptManifestBytes  = 229
	maxTarpReceiptClockMillis = math.MaxInt64 / int64(time.Millisecond)
	// ReceiptPolicy contains a 16-byte epoch, 32-byte fingerprint, and
	// three single-field unsigned varints.
	tarpReceiptPolicyBytes = 2 + 16 + 2 + 32 + 3*11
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
	return readTarpReceiptCutContext(context.Background(), snap, gen)
}

func readTarpReceiptCutContext(ctx context.Context, snap *tarp.Snapshot, gen uint64) (tarpReceiptCut, error) {
	var c tarpReceiptCut
	raw, err := readTarpReceiptValue(ctx, snap, tarpServiceKey(gen, tarpReceiptManifest), tarpReceiptManifestBytes)
	if err != nil {
		return c, err
	}
	if len(raw) >= 5 && string(raw[:5]) != "LNRC3" {
		return c, fmt.Errorf("unsupported Tarp receipt manifest format %q", raw[:5])
	}
	if len(raw) != tarpReceiptManifestBytes {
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
	if c.epoch == (mutationreceipt.Epoch{}) || c.endpoint == ([16]byte{}) || c.highWater < 0 || c.highWater > maxTarpReceiptClockMillis {
		return c, errors.New("invalid Tarp receipt binding or high-water")
	}
	marker, err := readTarpReceiptValue(ctx, snap, tarpServiceKey(gen, tarpReceiptBaseline), receiptBaselineMarkerSize)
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

// The transport reserves the maximum primary-row workspace before lookup.
// Admission here verifies the physical shape; it never grows client credit.
func readTarpReceiptValue(ctx context.Context, snap *tarp.Snapshot, key []byte, maxWidth int) ([]byte, error) {
	return tarpstorage.GraphRecords.Read(ctx, snap, key, func(width int64) error {
		if width < 0 || width > int64(maxWidth) {
			return graphstore.ErrInvalidRow
		}
		return nil
	})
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

// The family and identity bind each checksum to its physical catalog member.
func (c *tarpReceiptCut) addRetired(family byte, key, data []byte) {
	c.toggleRetired(family, key, data)
	c.retiredCount++
}

func (c *tarpReceiptCut) toggleRetired(family byte, key, data []byte) {
	h := sha256.New()
	h.Write([]byte{family})
	h.Write(key)
	h.Write(data)
	var sum [32]byte
	h.Sum(sum[:0])
	for i := range sum {
		c.retiredDigest[i] ^= sum[i]
	}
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

// visitReceiptStatuses pins after clock persistence while the Store still
// owns the clock. The caller holds the shared graph publication cut and the
// public receipt operation lease, which fence mutation and baseline install.
func (r *tarpRelay) visitReceiptStatuses(
	ctx context.Context,
	runtime *receiptServingRuntime,
	ids []mutationreceipt.ID,
	now time.Time,
	hashProvenance bool,
	visit func(int, mutationreceipt.Observation, [sha256.Size]byte),
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var view *graphstore.ReadView
	defer func() {
		if view != nil {
			_ = view.Close()
		}
	}()
	var retiredRetentions map[mutationreceipt.Epoch]int64
	var provenance [sha256.Size]byte
	_, err := runtime.store.VisitObservationsFrom(ids, now, func(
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
			cut, err := readTarpReceiptCutContext(ctx, view.Snapshot, view.Generation)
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
		provenance = [sha256.Size]byte{}
		raw, err := readTarpReceiptValue(ctx, view.Snapshot, append(key, id[:]...), tarpstorage.GraphMaxRecordBytes)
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
		if r.namespace != "" && receipt.Resource.Key == "" {
			return receipt, false, errUnprovenReceiptResource
		}
		if hashProvenance && receipt.DeadlineMillis > effective.UnixMilli() {
			provenance = sha256.Sum256(raw)
		}
		retention := runtime.policy.Retention.Milliseconds()
		if retired {
			var cached bool
			retention, cached = retiredRetentions[epoch]
			if !cached {
				retention, err = readTarpRetiredReceiptRetention(ctx, view, epoch, effective.UnixMilli())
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
	}, func(i int, observation mutationreceipt.Observation) {
		visit(i, observation, provenance)
	})
	return err
}

func readTarpRetiredReceiptRetention(ctx context.Context, view *graphstore.ReadView, epoch mutationreceipt.Epoch, highWater int64) (int64, error) {
	raw, err := readTarpReceiptValue(ctx, view.Snapshot, append(tarpServiceKey(view.Generation, tarpRetiredPolicy), epoch[:]...), tarpReceiptPolicyBytes)
	if err != nil {
		return 0, err
	}
	policy, err := decodeTarpReceiptPolicy(raw, highWater)
	if err != nil {
		return 0, err
	}
	if policy.Epoch != epoch {
		return 0, errors.New("stored retired receipt policy identity mismatch")
	}
	return policy.Retention.Milliseconds(), nil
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
func (r *tarpRelay) stageReceipts(gen uint64, snap *tarp.Snapshot, b graphstore.Writer, meta receiptWALEnvelopeMetadata) (tarpReceiptCut, error) {
	if r.receiptPolicy == nil {
		return tarpReceiptCut{}, errors.New("receipt-bearing envelope in graph-only Tarp profile")
	}
	cut, err := readTarpReceiptCut(snap, gen)
	if err != nil {
		return tarpReceiptCut{}, err
	}
	if cut.epoch != meta.epoch || cut.policy != meta.policy {
		return tarpReceiptCut{}, errors.New("Tarp receipt epoch or policy mismatch")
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
			return tarpReceiptCut{}, e
		}
		key := append(tarpServiceKey(gen, tarpReceiptRow), receipt.ID[:]...)
		existing, e := snap.Get(key)
		if e == nil {
			if !bytes.Equal(existing, raw) {
				return tarpReceiptCut{}, mutationreceipt.ErrIntentConflict
			}
			if err := indexes.checkRowBindings(receipt); err != nil {
				return tarpReceiptCut{}, err
			}
			continue
		}
		if !errors.Is(e, tarp.ErrNotFound) {
			return tarpReceiptCut{}, e
		}
		digest := sha256.Sum256(raw)
		if err := cut.addActiveReceipt(*r.receiptPolicy, receipt, digest); err != nil {
			return tarpReceiptCut{}, err
		}
		if err := indexes.add(receipt); err != nil {
			return tarpReceiptCut{}, err
		}
		b.Put(key, raw)
		effects = append(effects, receiptdeadline.Effect{Entry: receiptDeadlineEntry(receipt, digest)})
	}
	indexes.flushGroups()
	if err := stageTarpReceiptDeadlineEffects(context.Background(), gen, snap, b, prior, &cut, effects); err != nil {
		return tarpReceiptCut{}, err
	}
	b.Put(tarpServiceKey(gen, tarpReceiptManifest), cut.encode())
	return cut, nil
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
	startup := config.Receipt
	var freshClockMillis int64
	if fresh {
		// The empty ledger and its first clock can share the genesis commit.
		startup.ClockHighWater = tarpReceiptStartupClock(config, 0)
		if !startup.ClockHighWater.Before(time.UnixMilli(maxTarpReceiptClockMillis + 1)) {
			return nil, fmt.Errorf("initialize Tarp receipt clock: %w", mutationreceipt.ErrInvalidClock)
		}
		freshClockMillis = startup.ClockHighWater.UnixMilli()
	}
	rt, err := newTarpServingRuntime(ctx, graph, db, config.Log, stage, config.NamespaceFormat, &policy, validator.PolicyFingerprint(), freshClockMillis, config.AuthorCustody)
	if err != nil {
		return nil, err
	}
	ready := false
	defer func() {
		if !ready {
			_ = rt.tarp.recoveryOrigins.close()
		}
	}()
	view, err = db.Read()
	if err != nil {
		return nil, errors.Join(err, rt.log.Close())
	}
	cut, err := readTarpReceiptStartupState(ctx, db, view.Snapshot, view.Generation, policy, retiredSpoolPath, config.NamespaceFormat != "")
	_ = view.Close()
	if err != nil {
		return nil, errors.Join(err, rt.log.Close())
	}
	if !fresh {
		startup.ClockHighWater = tarpReceiptStartupClock(config, cut.highWater)
	}
	// Certify the exact private Graph cut before attaching the Receipt clock.
	// Its initial durable clock advance can change the application revision.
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
	store, err := mutationreceipt.NewExternalAdmissionStore(startup, rt.tarp.advanceReceiptClock)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("publish startup receipt clock: %w", err), rt.log.Close())
	}
	ms := store.Stats().HighWaterMillis
	if err = rt.clock.RestoreFloor(hlc.Timestamp{WallNs: ms * int64(time.Millisecond), NodeID: db.NodeID()}); err != nil {
		return nil, errors.Join(err, rt.log.Close())
	}
	rt.receipt = &receiptServingRuntime{receiptLedger: &receiptLedger{store: store}, policy: policy, epoch: policy.Epoch, generation: cut.endpoint, operationAdmission: newReceiptOperationAdmission(), baselineCodec: config.BaselineCodec, retiredSpoolPath: retiredSpoolPath, defaultTTL: config.DefaultTTL, configureGraph: config.ConfigureGraph}
	rt.receipt.mixedRowRunScratchBytes = config.MixedRowRunScratchBytes
	// The startup certificate fixes this serving profile for the runtime.
	// A later failed cold-base probe can retry without creating a dense copy.
	rt.receipt.requiresSelectedSnapshotGraph = graph.UsesSettledUnprojectedEdgeHeaders()
	if cut.baselineDigest != ([32]byte{}) {
		rt.receipt.committedBaseline = cut.baselineDigest
	}
	// A tighter relay suffix also advances the application revision. Keep it after
	// the private Graph recovery and certification above.
	if err = rt.tarp.selectStartupRelayRetention(ctx, rt.log); err != nil {
		return nil, errors.Join(err, rt.log.Close())
	}
	ready = true
	return rt, nil
}

func tarpReceiptStartupClock(config ReceiptDatabaseConfig, recoveredMillis int64) time.Time {
	now := config.Now
	if now.IsZero() {
		now = time.Now()
	}
	if configured := config.Receipt.ClockHighWater; now.Before(configured) {
		now = configured
	}
	if recovered := time.UnixMilli(recoveredMillis); now.Before(recovered) {
		now = recovered
	}
	return now
}

// readTarpReceiptStartupState certifies both ledger families before attaching
// the Store's clock sink. Active groups are joined in index order; retired
// relationships use fixed-width scratch runs. Result bytes stay in the scan.
func readTarpReceiptStartupState(ctx context.Context, db *graphstore.DB, snap *tarp.Snapshot, gen uint64, policy mutationreceipt.Config, scratchDir string, requireResource bool) (_ tarpReceiptCut, err error) {
	t, err := openTarpReceiptTable(ctx, gen, snap, policy, requireResource)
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
	policies := t.retiredPolicyCount
	if t.cut.retiredCount < policies {
		return tarpReceiptCut{}, errors.New("receipt ledger differs from committed witness")
	}
	maxRetiredRows := min(uint64(retiredConfig.MaxEntries), t.cut.retiredCount-policies)
	// Small histories need no sorter. Larger histories charge the shared volume
	// owner only if the accepted-state proof spills.
	const maxInMemoryRetiredRelationships = 256
	if maxRetiredRows <= maxInMemoryRetiredRelationships {
		retiredConfig.MaxEntries = int(max(1, maxRetiredRows))
		retired, err := mutationreceipt.NewRetiredSnapshotValidator(retiredConfig)
		if err != nil {
			return tarpReceiptCut{}, err
		}
		return t.cut, t.validateStartupRows(ctx, retired)
	}
	var prepared bool
	defer func() {
		if prepared {
			err = errors.Join(err, os.RemoveAll(scratchDir))
		}
	}()
	prepare := func() error {
		if err := prepareRetiredBaselineSpoolDirectory(scratchDir); err != nil {
			return err
		}
		prepared = true
		return nil
	}
	verify := func(ctx context.Context, width int, maxKeys uint64, build func(func([]byte) error) error, visit func(string) error) error {
		return db.VerifyAcceptedOrderedScratchKeysWithSpillDirectory(ctx, scratchDir, prepare, width, maxKeys, build, visit)
	}
	err = verifyReceiptSnapshotRelationships(ctx, scratchDir, maxRetiredRows, policy.Epoch, verify,
		func(record func(mutationreceipt.SnapshotRelationship) error) error {
			retired, err := mutationreceipt.NewRetiredSnapshotValidatorRecordingRelationships(retiredConfig, record)
			if err != nil {
				return err
			}
			return t.validateStartupRows(ctx, retired)
		})
	return t.cut, err
}
