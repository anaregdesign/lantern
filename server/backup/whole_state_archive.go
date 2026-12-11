package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
)

// This private framing defines the active section of a native Receipt
// baseline identity (ADR 0010). Its caller certifies Graph, Receipts, and
// Origins at one publication cut. Neither physical Tarp restore nor logical
// Graph dumps consume this format.
const (
	wholeStateArchiveMagic      = "LANTARCH"
	wholeStateArchiveVersion    = uint16(4)
	wholeStateArchiveReceipts   = uint16(1)
	wholeStateArchiveMaxFrame   = 32 << 20
	wholeStateArchiveMaxBytes   = 512 << 20
	wholeStateArchiveHeaderSize = 8 + 2 + 2 + 4 + 16 + 32 + 8 + 8 + 4 + 8
	wholeStateArchiveFooterSize = 8 + 8 + 8 + sha256.Size
	wholeStateArchiveReceiptMin = 49 + 16 + 4 + 4 + 1 + 32 + 24 + 1 + 8 + 4 + 1 + 4 + 4
	archiveReceiptFragmentBytes = 4 << 10

	wholeStateGraphRecord   = byte(1)
	wholeStateReceiptRecord = byte(2)
	wholeStateOriginRecord  = byte(3)
	wholeStateFooterRecord  = byte(255)
)

var errWholeStateArchive = errors.New("backup: invalid whole-state archive")

type wholeStateArchive struct {
	// Graph is an ordered, counted replication Snapshot frame stream, retaining
	// causal floors and the per-contribution edge decomposition that .lbk
	// discards. The codec validates each graph payload but cannot prove that
	// Graph, Receipts, and Origins came from one atomic publication cut; a
	// producer and installer must establish that cut before serving.
	Graph          []*pb.SnapshotResponse
	graphSource    dataruntime.ReceiptBaselineGraphSource
	activeSource   *dataruntime.SealedActiveReceiptSource
	originSource   *dataruntime.SealedReceiptOriginSource
	nativeIdentity bool
	Receipts       mutationreceipt.Snapshot
	Policy         mutationreceipt.Config
	Origins        []dataruntime.OriginState
}

func wholeStateArchiveError(format string, args ...any) error {
	return fmt.Errorf("%w: %s", errWholeStateArchive, fmt.Sprintf(format, args...))
}

func writeValidatedWholeStateArchive(ctx context.Context, w io.Writer, a wholeStateArchive) (int, error) {
	var header bytes.Buffer
	if a.nativeIdentity {
		header.WriteString("LANTNAT1")
	} else {
		header.WriteString(wholeStateArchiveMagic)
	}
	writeArchiveU16(&header, wholeStateArchiveVersion)
	writeArchiveU16(&header, wholeStateArchiveReceipts)
	writeArchiveU32(&header, 0)
	header.Write(a.Receipts.Epoch[:])
	header.Write(a.Receipts.PolicyFingerprint[:])
	writeArchiveU64(&header, uint64(a.Receipts.ClockHighWaterMillis))
	writeArchiveU64(&header, uint64(a.Policy.Retention/time.Millisecond))
	writeArchiveU32(&header, uint32(a.Policy.MaxEntries))
	writeArchiveU64(&header, a.Policy.MaxBytes)
	graphCount := len(a.Graph)
	if a.graphSource != nil {
		graphCount += a.graphSource.BodyCount()
	}
	activeCount := uint64(len(a.Receipts.Receipts))
	if a.activeSource != nil {
		activeCount = a.activeSource.Count()
	}
	originCount := uint64(len(a.Origins))
	if a.originSource != nil {
		originCount = a.originSource.Count()
	}
	counts := []uint64{uint64(graphCount), activeCount, originCount}
	var streamedHeader *archiveStreamRecord
	if a.hasCountedOriginHeader() {
		var err error
		streamedHeader, err = orderedOriginArchiveHeader(ctx, a.Graph[0], a.originSource)
		if err != nil {
			return 0, err
		}
	}
	return writeArchiveSectionWithHeader(ctx, w, header.Bytes(), counts, streamedHeader, func(visit archiveRecordVisitor) error {
		return visitWholeStateArchiveRecordsAfterHeader(ctx, a, visit, streamedHeader != nil)
	})
}

// writeArchiveSection emits one canonical section with a digest over its header
// and body. The sink can be a hash when an installer only needs the identity.
func writeArchiveSection(ctx context.Context, w io.Writer, header []byte, counts []uint64, records func(archiveRecordVisitor) error) (int, error) {
	return writeArchiveSectionWithHeader(ctx, w, header, counts, nil, records)
}

// Each callback consumes its borrowed record synchronously.
type archiveRecordVisitor struct {
	raw     func(byte, []byte) error
	receipt func(byte, mutationreceipt.Receipt) error
}

// archiveStreamRecord projects the canonical first Graph record in bounded
// fragments. The archive prefixes it with the same previously checked length.
type archiveStreamRecord struct {
	size  int
	parts func(func([]byte) error) error
}

func writeArchiveSectionWithHeader(
	ctx context.Context, w io.Writer, header []byte, counts []uint64, first *archiveStreamRecord,
	records func(archiveRecordVisitor) error,
) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	checksum := sha256.New()
	body := io.MultiWriter(w, checksum)
	if err := writeArchiveBytes(body, header); err != nil {
		return 0, err
	}
	size := len(header)
	if first != nil {
		var err error
		size, err = checkedArchiveRecordSize(size, first.size)
		if err != nil {
			return 0, err
		}
		if err := writeArchiveRecordPrefix(body, wholeStateGraphRecord, first.size); err != nil {
			return 0, err
		}
		remaining := first.size
		if err := first.parts(func(part []byte) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if len(part) > remaining {
				return wholeStateArchiveError("streamed Graph header exceeds its framed size")
			}
			remaining -= len(part)
			return writeArchiveBytes(body, part)
		}); err != nil {
			return 0, err
		}
		if remaining != 0 {
			return 0, wholeStateArchiveError("streamed Graph header is shorter than its framed size")
		}
	}
	var receipts archiveReceiptWriter
	if err := records(archiveRecordVisitor{
		raw: func(kind byte, payload []byte) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			var err error
			size, err = checkedArchiveRecordSize(size, len(payload))
			if err != nil {
				return err
			}
			return writeArchiveRecordBytes(body, kind, payload)
		},
		receipt: func(kind byte, receipt mutationreceipt.Receipt) error {
			var err error
			size, err = receipts.writeRecord(ctx, body, kind, size, receipt)
			return err
		},
	}); err != nil {
		return 0, err
	}
	var footer bytes.Buffer
	for _, count := range counts {
		writeArchiveU64(&footer, count)
	}
	footer.Write(checksum.Sum(nil))
	size, err := checkedArchiveRecordSize(size, footer.Len())
	if err != nil {
		return 0, err
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if err := writeArchiveRecordBytes(w, wholeStateFooterRecord, footer.Bytes()); err != nil {
		return 0, err
	}
	return size, nil
}

func writeArchiveRecordBytes(w io.Writer, kind byte, payload []byte) error {
	if err := writeArchiveRecordPrefix(w, kind, len(payload)); err != nil {
		return err
	}
	return writeArchiveBytes(w, payload)
}

func writeArchiveRecordPrefix(w io.Writer, kind byte, size int) error {
	var prefix [5]byte
	prefix[0] = kind
	binary.BigEndian.PutUint32(prefix[1:], uint32(size))
	return writeArchiveBytes(w, prefix[:])
}

func writeArchiveBytes(w io.Writer, p []byte) error {
	n, err := w.Write(p)
	if err == nil && n != len(p) {
		return io.ErrShortWrite
	}
	return err
}

// validateWholeStateArchiveEncoding checks that already owned decoded state
// can be emitted in the private archive format without allocating that image.
func validateWholeStateArchiveEncoding(ctx context.Context, a wholeStateArchive) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := validateWholeStateArchive(a); err != nil {
		return err
	}
	size, err := measureWholeStateArchiveRecords(ctx, a, nil)
	if err != nil {
		return err
	}
	if size+5+wholeStateArchiveFooterSize > wholeStateArchiveMaxBytes {
		return wholeStateArchiveError("archive exceeds byte limit")
	}
	return nil
}

func measureWholeStateArchiveRecords(ctx context.Context, a wholeStateArchive, graph func([]byte) error) (int, error) {
	size := wholeStateArchiveHeaderSize
	admit := func(payloadSize int) error {
		var err error
		size, err = checkedArchiveRecordSize(size, payloadSize)
		return err
	}
	if err := visitWholeStateArchiveRecordsAfterHeader(ctx, a, archiveRecordVisitor{
		raw: func(kind byte, payload []byte) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := admit(len(payload)); err != nil {
				return err
			}
			if kind == wholeStateGraphRecord && graph != nil {
				return graph(payload)
			}
			return nil
		},
		receipt: func(_ byte, receipt mutationreceipt.Receipt) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			payloadSize, err := archiveReceiptSize(receipt)
			if err != nil {
				return err
			}
			return admit(payloadSize)
		},
	}, false); err != nil {
		return 0, err
	}
	return size, nil
}

func visitWholeStateArchiveRecordsAfterHeader(
	ctx context.Context, a wholeStateArchive, visit archiveRecordVisitor, firstWritten bool,
) error {
	if a.hasCountedOriginHeader() != firstWritten {
		return wholeStateArchiveError("counted Origin source requires its streamed Graph header")
	}
	var scratch []byte
	writeGraphFrame := func(frame *pb.SnapshotResponse) error {
		payload, err := (proto.MarshalOptions{Deterministic: true}).MarshalAppend(scratch[:0], frame)
		if err != nil {
			return wholeStateArchiveError("marshal graph frame: %v", err)
		}
		if err := validateArchiveGraphFrameWire(payload); err != nil {
			return err
		}
		if err := visit.raw(wholeStateGraphRecord, payload); err != nil {
			return err
		}
		scratch = payload
		return nil
	}
	if a.graphSource != nil {
		if !firstWritten {
			if err := writeGraphFrame(a.Graph[0]); err != nil {
				return err
			}
		}
		validateWire := validateArchiveGraphFrameWire
		if a.nativeIdentity {
			validateWire = validateReceiptSnapshotFrameWire
		}
		var count int
		for raw, err := range a.graphSource.BodyRecords(ctx) {
			if err != nil {
				return err
			}
			if err := validateWire(raw); err != nil {
				return err
			}
			if err := visit.raw(wholeStateGraphRecord, raw); err != nil {
				return err
			}
			count++
		}
		if count != a.graphSource.BodyCount() {
			return wholeStateArchiveError("streamed graph frame count changed")
		}
		if err := writeGraphFrame(a.Graph[1]); err != nil {
			return err
		}
	} else {
		for _, frame := range a.Graph {
			if err := writeGraphFrame(frame); err != nil {
				return err
			}
		}
	}
	if a.activeSource != nil {
		for receipt, err := range a.activeSource.Rows(ctx) {
			if err != nil {
				return err
			}
			if err := visit.receipt(wholeStateReceiptRecord, receipt); err != nil {
				return err
			}
		}
	} else {
		for _, receipt := range a.Receipts.Receipts {
			if err := visit.receipt(wholeStateReceiptRecord, receipt); err != nil {
				return err
			}
		}
	}
	writeOrigin := func(origin dataruntime.OriginState) error {
		payload := encodeArchiveOrigin(origin)
		return visit.raw(wholeStateOriginRecord, payload)
	}
	if a.originSource != nil {
		for origin, err := range a.originSource.Rows(ctx) {
			if err != nil {
				return err
			}
			if err := writeOrigin(origin); err != nil {
				return err
			}
		}
	} else {
		for _, origin := range a.Origins {
			if err := writeOrigin(origin); err != nil {
				return err
			}
		}
	}
	return nil
}

func (a wholeStateArchive) hasCountedOriginHeader() bool {
	return a.originSource != nil && a.originSource.UsesCountedHeader()
}

func validateWholeStateArchive(a wholeStateArchive) error {
	if a.Receipts.Version != 1 || a.Receipts.Epoch == (mutationreceipt.Epoch{}) || a.Policy.Epoch != a.Receipts.Epoch ||
		a.Receipts.ClockHighWaterMillis < 0 ||
		a.Policy.ClockHighWater.UnixMilli() != a.Receipts.ClockHighWaterMillis {
		return wholeStateArchiveError("invalid receipt header or policy")
	}
	if _, err := archiveMaxEntries(a.Policy.MaxEntries); err != nil {
		return err
	}
	if a.activeSource != nil && (a.graphSource == nil || !a.activeSource.Matches(a.graphSource, a.Receipts) ||
		a.activeSource.Count() > uint64(a.Policy.MaxEntries)) {
		return wholeStateArchiveError("active receipt source differs from its sealed cut")
	}
	if a.originSource != nil && (a.graphSource == nil || len(a.Origins) != 0 || !a.originSource.MatchesGraph(a.graphSource)) {
		return wholeStateArchiveError("Origin source differs from its sealed cut")
	}
	validateReceipts := mutationreceipt.ValidateSnapshot
	if a.graphSource != nil {
		validateReceipts = mutationreceipt.ValidateCanonicalSnapshot
	}
	if err := validateReceipts(a.Policy, a.Receipts); err != nil {
		return wholeStateArchiveError("invalid receipt snapshot: %v", err)
	}
	if a.graphSource == nil {
		return validateArchiveGraph(a.Graph, a.Origins)
	}
	// The native collector validated the complete original cut before
	// splitting the normalized envelope. Each reader independently checks
	// that it consumed those same sealed bytes.
	if len(a.Graph) != 2 || a.Graph[0].GetHeader() == nil || a.Graph[1].GetFooter() == nil ||
		a.graphSource.BodyCount() < 0 || a.graphSource.BodyCount() > wholeStateArchiveMaxBytes-2 {
		return wholeStateArchiveError("invalid sealed graph framing")
	}
	return nil
}

// The v4 header uses uint32, but its capacity contract is positive MaxInt32
// on every architecture. Keep the narrowing next to its checked bound.
func archiveMaxEntries(value int) (uint32, error) {
	if value <= 0 || value > math.MaxInt32 {
		return 0, wholeStateArchiveError("invalid receipt capacity")
	}
	return uint32(value), nil
}

func validateArchiveGraph(frames []*pb.SnapshotResponse, origins []dataruntime.OriginState) error {
	if err := dataruntime.ValidateReceiptSnapshotGraphCapture(frames, origins); err != nil {
		return wholeStateArchiveError("%v", err)
	}
	return nil
}

func checkedArchiveRecordSize(current, payload int) (int, error) {
	if payload == 0 || payload > wholeStateArchiveMaxFrame || current > wholeStateArchiveMaxBytes-5-payload {
		return 0, wholeStateArchiveError("record exceeds byte limit")
	}
	return current + 5 + payload, nil
}

func writeArchiveU16(w *bytes.Buffer, value uint16) {
	var b [2]byte
	binary.BigEndian.PutUint16(b[:], value)
	w.Write(b[:])
}
func writeArchiveU32(w *bytes.Buffer, value uint32) {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], value)
	w.Write(b[:])
}
func writeArchiveU64(w *bytes.Buffer, value uint64) {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], value)
	w.Write(b[:])
}

func archiveReceiptSize(r mutationreceipt.Receipt) (int, error) {
	left := wholeStateArchiveMaxFrame - wholeStateArchiveReceiptMin
	for _, width := range [...]int{len(r.Result), len(r.Resource.Key), len(r.Resource.Head)} {
		if width > left {
			return 0, wholeStateArchiveError("record exceeds byte limit")
		}
		left -= width
	}
	return wholeStateArchiveMaxFrame - left, nil
}

type archiveReceiptWriter struct {
	scratch *[archiveReceiptFragmentBytes]byte
}

func (w *archiveReceiptWriter) writeRecord(ctx context.Context, dst io.Writer, kind byte, current int, r mutationreceipt.Receipt) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	payloadSize, err := archiveReceiptSize(r)
	if err != nil {
		return 0, err
	}
	end, err := checkedArchiveRecordSize(current, payloadSize)
	if err != nil {
		return 0, err
	}
	if err := writeArchiveRecordPrefix(dst, kind, payloadSize); err != nil {
		return 0, err
	}
	if w.scratch == nil {
		w.scratch = new([archiveReceiptFragmentBytes]byte)
	}
	if err := writeArchiveReceiptParts(r, w.scratch[:], func(part []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return writeArchiveBytes(dst, part)
	}); err != nil {
		return 0, err
	}
	return end, nil
}

// The frame and section lengths have already been checked. Use the section's
// scratch for fixed fields and string fragments; Result is borrowed directly.
func writeArchiveReceiptParts(r mutationreceipt.Receipt, scratch []byte, write func([]byte) error) error {
	fields := append(scratch[:0], r.ID[:]...)
	fields = append(fields, r.Group[:]...)
	fields = binary.BigEndian.AppendUint32(fields, r.Index)
	fields = binary.BigEndian.AppendUint32(fields, r.Count)
	fields = append(fields, byte(r.Kind))
	fields = append(fields, r.Digest[:]...)
	fields = append(fields, r.ContribID[:]...)
	var flag byte
	if r.HasContrib {
		flag = 1
	}
	fields = append(fields, flag)
	fields = binary.BigEndian.AppendUint64(fields, uint64(r.DeadlineMillis))
	fields = binary.BigEndian.AppendUint32(fields, uint32(len(r.Result)))
	if err := write(fields); err != nil {
		return err
	}
	for result := r.Result; len(result) > 0; {
		n := min(len(result), len(scratch))
		if err := write(result[:n]); err != nil {
			return err
		}
		result = result[n:]
	}
	flag = 0
	if r.LifecycleReduction {
		flag = 1
	}
	if err := write(binary.BigEndian.AppendUint32(append(scratch[:0], flag), uint32(len(r.Resource.Key)))); err != nil {
		return err
	}
	if err := writeArchiveReceiptKey(r.Resource.Key, scratch, write); err != nil {
		return err
	}
	if err := write(binary.BigEndian.AppendUint32(scratch[:0], uint32(len(r.Resource.Head)))); err != nil {
		return err
	}
	return writeArchiveReceiptKey(r.Resource.Head, scratch, write)
}

func writeArchiveReceiptKey(key string, scratch []byte, write func([]byte) error) error {
	for len(key) > 0 {
		n := copy(scratch, key)
		if err := write(scratch[:n]); err != nil {
			return err
		}
		key = key[n:]
	}
	return nil
}

func encodeArchiveOrigin(o dataruntime.OriginState) []byte {
	var b bytes.Buffer
	b.Write(o.Origin[:])
	writeArchiveU64(&b, o.LastSeq)
	writeArchiveU64(&b, uint64(o.LastHLC.WallNs))
	writeArchiveU32(&b, o.LastHLC.Logical)
	b.Write(o.LastHLC.NodeID[:])
	return b.Bytes()
}
