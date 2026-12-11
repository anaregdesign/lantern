package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"iter"
	"math"
	"time"

	"github.com/anaregdesign/lantern/core/mutationreceipt"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
)

const (
	receiptCombinedBaselineMagic      = "LANTCBLN"
	receiptCombinedBaselineVersion    = uint16(3)
	receiptCombinedBaselineReserved   = uint16(0)
	receiptCombinedBaselineHeaderSize = 8 + 2 + 2 + 2 + 2 + 8 + 8 + 2*sha256.Size
	receiptCombinedBaselineFooterSize = sha256.Size
	receiptCombinedBaselineMaxBytes   = 2*wholeStateArchiveMaxBytes +
		receiptCombinedBaselineHeaderSize + receiptCombinedBaselineFooterSize

	retiredCatalogArchiveMagic   = "LANTRET1"
	retiredCatalogArchiveVersion = uint16(2)
	retiredCatalogEpochRecord    = byte(1)
	retiredCatalogReceiptRecord  = byte(2)
)

var errReceiptCombinedBaseline = errors.New("backup: invalid combined receipt baseline")

// ReceiptBaselineCodec stages captured state and derives the canonical
// identity binding its active and retired sections to one native baseline.
type ReceiptBaselineCodec struct{}

type retiredArchiveSource interface {
	Metadata() (highWater int64, epochs, receipts uint64)
	Epochs(context.Context) iter.Seq2[dataruntime.RetiredBaselineEpoch, error]
}

func retiredArchiveRows(capture dataruntime.ReceiptWholeStateCapture) retiredArchiveSource {
	if capture.RetiredSource != nil {
		return capture.RetiredSource
	}
	if capture.RetiredSpool != nil {
		return capture.RetiredSpool
	}
	return nil
}

// DigestCombinedReceiptBaseline hashes the canonical archive without retaining
// either encoded section. The first pass provides the section lengths and
// checksums for the header. The second hashes the complete ordered container.
func (ReceiptBaselineCodec) DigestCombinedReceiptBaseline(
	ctx context.Context,
	capture dataruntime.ReceiptWholeStateCapture,
) ([32]byte, uint64, error) {
	archive, retired, err := validateReceiptBaselineCapture(ctx, capture)
	if err != nil {
		return [32]byte{}, 0, err
	}
	// A chunked native cut has its own identity. Bind the verified
	// parts and both receipt sections without constructing an archive
	// or reassembling an Edge.
	if source, ok := archive.graphSource.(*sealedReceiptGraph); ok && source.hasSourceParts {
		archive.nativeIdentity = true
	}
	activeHash := sha256.New()
	activeSize, err := writeValidatedWholeStateArchive(ctx, activeHash, archive)
	if err != nil {
		return [32]byte{}, 0, err
	}
	retiredHash := sha256.New()
	source := retiredArchiveRows(capture)
	retiredSize, err := writeRetiredCatalogArchiveSource(ctx, retiredHash, capture.Policy, retired, source)
	if err != nil {
		return [32]byte{}, 0, err
	}
	var activeDigest, retiredDigest [sha256.Size]byte
	activeHash.Sum(activeDigest[:0])
	retiredHash.Sum(retiredDigest[:0])
	header, size, err := receiptBaselineHeader(activeSize, retiredSize, activeDigest, retiredDigest)
	if err != nil {
		return [32]byte{}, 0, err
	}
	h := sha256.New()
	h.Write(header[:])
	if _, err := writeValidatedWholeStateArchive(ctx, h, archive); err != nil {
		return [32]byte{}, 0, err
	}
	if _, err := writeRetiredCatalogArchiveSource(ctx, h, capture.Policy, retired, source); err != nil {
		return [32]byte{}, 0, err
	}
	var digest [32]byte
	h.Sum(digest[:0])
	h.Write(digest[:])
	h.Sum(digest[:0])
	if graph, ok := archive.graphSource.(*sealedReceiptGraph); ok && graph.retirement != nil {
		digest = graph.retirement.bindDigest(digest)
	}
	if err := ctx.Err(); err != nil {
		return [32]byte{}, 0, err
	}
	return digest, uint64(size), nil
}

func validateReceiptBaselineCapture(ctx context.Context, capture dataruntime.ReceiptWholeStateCapture) (wholeStateArchive, mutationreceipt.RetiredCatalogSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return wholeStateArchive{}, mutationreceipt.RetiredCatalogSnapshot{}, err
	}
	if capture.Retired.ClockHighWaterMillis != capture.Receipts.ClockHighWaterMillis {
		return wholeStateArchive{}, mutationreceipt.RetiredCatalogSnapshot{}, fmt.Errorf("%w: active and retired high-water differ", errReceiptCombinedBaseline)
	}
	if _, sealed := capture.GraphSource.(*sealedReceiptGraph); capture.GraphSource != nil && !sealed {
		return wholeStateArchive{}, mutationreceipt.RetiredCatalogSnapshot{}, wholeStateArchiveError("graph source is not owned by the native collector")
	}
	archive := wholeStateArchive{
		Graph:        capture.Graph,
		graphSource:  capture.GraphSource,
		activeSource: capture.ActiveSource,
		originSource: capture.OriginSource,
		Receipts:     capture.Receipts,
		Policy:       capture.Policy,
		Origins:      capture.Origins,
	}
	if err := validateWholeStateArchive(archive); err != nil {
		return wholeStateArchive{}, mutationreceipt.RetiredCatalogSnapshot{}, err
	}
	if capture.RetiredSource != nil &&
		(capture.RetiredSpool != nil || capture.GraphSource == nil || !capture.RetiredSource.MatchesGraph(capture.GraphSource)) {
		return wholeStateArchive{}, mutationreceipt.RetiredCatalogSnapshot{}, errReceiptCombinedBaseline
	}
	if source := retiredArchiveRows(capture); source != nil {
		highWater, epochs, receipts := source.Metadata()
		if len(capture.Retired.Epochs) != 0 || highWater != capture.Retired.ClockHighWaterMillis ||
			epochs > receipts || receipts > uint64(capture.Policy.MaxEntries) {
			return wholeStateArchive{}, mutationreceipt.RetiredCatalogSnapshot{}, errReceiptCombinedBaseline
		}
	} else if err := validateRetiredCatalogArchive(capture.Policy, capture.Receipts.ClockHighWaterMillis, capture.Retired); err != nil {
		return wholeStateArchive{}, mutationreceipt.RetiredCatalogSnapshot{}, err
	}
	return archive, capture.Retired, ctx.Err()
}

func receiptBaselineCandidate(archive wholeStateArchive, stage *receiptWholeStateStage, retired mutationreceipt.RetiredCatalogSnapshot) *dataruntime.ReceiptBaselineCandidate {
	return &dataruntime.ReceiptBaselineCandidate{
		NamespaceFormat: archive.Graph[0].GetHeader().GetNamespaceFormat(),
		Graph:           stage.graph,
		PrepareGraph:    stage.prepareGraph,
		Receipts:        stage.receipts,
		Retired:         retired,
		Policy:          stage.policy,
		Origins:         append([]dataruntime.OriginState(nil), stage.origins...),
		OriginSource:    archive.originSource,
		CutoffLocalSeq:  stage.cutoffLocalSeq,
		CutoffHLC:       stage.cutoffHLC,
	}
}

func receiptBaselineHeader(activeSize, retiredSize int, activeDigest, retiredDigest [sha256.Size]byte) ([receiptCombinedBaselineHeaderSize]byte, int, error) {
	var raw [receiptCombinedBaselineHeaderSize]byte
	if activeSize == 0 || activeSize > wholeStateArchiveMaxBytes ||
		retiredSize == 0 || retiredSize > wholeStateArchiveMaxBytes ||
		activeSize > math.MaxInt-retiredSize-receiptCombinedBaselineHeaderSize-receiptCombinedBaselineFooterSize {
		return raw, 0, fmt.Errorf("%w: section size exceeds limit", errReceiptCombinedBaseline)
	}
	total := receiptCombinedBaselineHeaderSize + activeSize + retiredSize + receiptCombinedBaselineFooterSize
	if total > receiptCombinedBaselineMaxBytes {
		return raw, 0, fmt.Errorf("%w: container exceeds byte limit", errReceiptCombinedBaseline)
	}
	copy(raw[:], receiptCombinedBaselineMagic)
	binary.BigEndian.PutUint16(raw[8:10], receiptCombinedBaselineVersion)
	binary.BigEndian.PutUint16(raw[10:12], wholeStateArchiveVersion)
	binary.BigEndian.PutUint16(raw[12:14], retiredCatalogArchiveVersion)
	binary.BigEndian.PutUint16(raw[14:16], receiptCombinedBaselineReserved)
	binary.BigEndian.PutUint64(raw[16:24], uint64(activeSize))
	binary.BigEndian.PutUint64(raw[24:32], uint64(retiredSize))
	copy(raw[32:64], activeDigest[:])
	copy(raw[64:96], retiredDigest[:])
	return raw, total, nil
}

func writeRetiredCatalogArchiveSource(
	ctx context.Context, w io.Writer, active mutationreceipt.Config, state mutationreceipt.RetiredCatalogSnapshot,
	source retiredArchiveSource,
) (int, error) {
	epochCount := uint64(len(state.Epochs))
	receiptCount := uint64(0)
	if source != nil {
		_, epochCount, receiptCount = source.Metadata()
	} else {
		for _, member := range state.Epochs {
			if uint64(len(member.State.Receipts)) > math.MaxUint64-receiptCount {
				return 0, fmt.Errorf("%w: receipt count overflow", errReceiptCombinedBaseline)
			}
			receiptCount += uint64(len(member.State.Receipts))
		}
	}
	if epochCount > math.MaxUint32 {
		return 0, fmt.Errorf("%w: retired epoch count overflow", errReceiptCombinedBaseline)
	}
	var header bytes.Buffer
	header.WriteString(retiredCatalogArchiveMagic)
	writeArchiveU16(&header, retiredCatalogArchiveVersion)
	writeArchiveU16(&header, 0)
	writeArchiveU32(&header, 0)
	header.Write(active.Epoch[:])
	writeArchiveU64(&header, uint64(state.ClockHighWaterMillis))
	writeArchiveU64(&header, uint64(active.MaxEntries))
	writeArchiveU64(&header, active.MaxBytes)
	writeArchiveU32(&header, uint32(epochCount))
	writeArchiveU64(&header, receiptCount)
	counts := []uint64{epochCount, receiptCount}
	return writeArchiveSection(ctx, w, header.Bytes(), counts, func(visit archiveRecordVisitor) error {
		visitEpoch := func(policy mutationreceipt.RetiredEpochPolicy, fingerprint [32]byte, count uint64) error {
			var payload bytes.Buffer
			payload.Write(policy.Epoch[:])
			writeArchiveU64(&payload, uint64(policy.Retention/time.Millisecond))
			writeArchiveU64(&payload, uint64(policy.MaxEntries))
			writeArchiveU64(&payload, policy.MaxBytes)
			payload.Write(fingerprint[:])
			writeArchiveU64(&payload, count)
			return visit.raw(retiredCatalogEpochRecord, payload.Bytes())
		}
		if source != nil {
			for member, err := range source.Epochs(ctx) {
				if err != nil {
					return err
				}
				if err := visitEpoch(member.Policy, member.Fingerprint, member.Count); err != nil {
					return err
				}
				for row, err := range member.Rows {
					if err != nil {
						return err
					}
					if err := visit.receipt(retiredCatalogReceiptRecord, row); err != nil {
						return err
					}
				}
			}
			return nil
		}
		for _, member := range state.Epochs {
			if err := visitEpoch(member.Policy, member.State.PolicyFingerprint, uint64(len(member.State.Receipts))); err != nil {
				return err
			}
			for _, row := range member.State.Receipts {
				if err := visit.receipt(retiredCatalogReceiptRecord, row); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func validateRetiredCatalogArchive(
	active mutationreceipt.Config,
	activeHighWaterMillis int64,
	state mutationreceipt.RetiredCatalogSnapshot,
) error {
	if state.ClockHighWaterMillis != activeHighWaterMillis {
		return fmt.Errorf("%w: retired high-water differs from active Store", errReceiptCombinedBaseline)
	}
	config, err := retiredCatalogConfigFromActive(active, activeHighWaterMillis)
	if err != nil {
		return err
	}
	if err := mutationreceipt.ValidateCanonicalRetiredCatalogSnapshot(config, state); err != nil {
		return errors.Join(errReceiptCombinedBaseline, err)
	}
	// The archive's empty catalog uses a non-nil epoch slice.
	if state.Epochs == nil {
		return fmt.Errorf("%w: retired catalog is not canonical", errReceiptCombinedBaseline)
	}
	return nil
}

func retiredCatalogConfigFromActive(
	active mutationreceipt.Config,
	highWaterMillis int64,
) (mutationreceipt.RetiredCatalogConfig, error) {
	if highWaterMillis < 0 {
		return mutationreceipt.RetiredCatalogConfig{}, mutationreceipt.ErrInvalidClock
	}
	config := mutationreceipt.RetiredCatalogConfig{
		ActiveEpoch:    active.Epoch,
		MaxEntries:     active.MaxEntries,
		MaxBytes:       active.MaxBytes,
		ClockHighWater: time.UnixMilli(highWaterMillis),
	}
	if _, err := mutationreceipt.NewRetiredCatalog(config); err != nil {
		return mutationreceipt.RetiredCatalogConfig{}, err
	}
	return config, nil
}
