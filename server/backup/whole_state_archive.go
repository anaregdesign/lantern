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
	"unicode/utf8"

	"google.golang.org/protobuf/proto"

	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
)

// This private codec is a framing prerequisite for ADR 0010, not a backup
// producer or restore path. Its caller must capture Graph, Receipts, and
// Origins under one publication cut, then verify the WAL frontier and choose
// the active epoch before installing anything. A graph-only Snapshot header
// is rejected even when receipt rows happen to be present. The existing .lbk
// graph dump never enters this codec and cannot certify receipt continuity.
const (
	wholeStateArchiveMagic      = "LANTARCH"
	wholeStateArchiveVersion    = uint16(4)
	wholeStateArchiveReceipts   = uint16(1)
	wholeStateArchiveMaxFrame   = 32 << 20
	wholeStateArchiveMaxBytes   = 512 << 20
	wholeStateArchiveHeaderSize = 8 + 2 + 2 + 4 + 16 + 32 + 8 + 8 + 4 + 8
	wholeStateArchiveFooterSize = 8 + 8 + 8 + sha256.Size
	wholeStateArchiveReceiptMin = 49 + 16 + 4 + 4 + 1 + 32 + 24 + 1 + 8 + 4 + 1 + 4 + 4
	wholeStateArchiveOriginSize = 16 + 8 + 8 + 4 + 16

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

// encodeWholeStateArchive writes a deterministic, bounded v4 container. A
// SHA-256 footer detects accidental truncation or corruption; it is not an
// authenticity signature and cannot prove that the producer captured one
// atomic graph/receipt/origin cut.
func encodeWholeStateArchive(w io.Writer, a wholeStateArchive) error {
	if err := validateWholeStateArchive(a); err != nil {
		return err
	}
	var out bytes.Buffer
	if _, err := writeValidatedWholeStateArchive(context.Background(), &out, a); err != nil {
		return err
	}
	if err := writeArchiveBytes(w, out.Bytes()); err != nil {
		return fmt.Errorf("backup: write whole-state archive: %w", err)
	}
	return nil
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
	return writeArchiveSectionWithHeader(ctx, w, header.Bytes(), counts, streamedHeader, func(visit func(byte, []byte) error) error {
		return visitWholeStateArchiveRecordsAfterHeader(ctx, a, visit, streamedHeader != nil)
	})
}

// writeArchiveSection emits one canonical section with a digest over its header
// and body. The sink can be a hash when an installer only needs the identity.
func writeArchiveSection(ctx context.Context, w io.Writer, header []byte, counts []uint64, records func(func(byte, []byte) error) error) (int, error) {
	return writeArchiveSectionWithHeader(ctx, w, header, counts, nil, records)
}

// archiveStreamRecord projects the legacy first Graph record in bounded
// fragments. The archive prefixes it with the same previously checked length.
type archiveStreamRecord struct {
	size  int
	parts func(func([]byte) error) error
}

func writeArchiveSectionWithHeader(
	ctx context.Context, w io.Writer, header []byte, counts []uint64, first *archiveStreamRecord,
	records func(func(byte, []byte) error) error,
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
	if err := records(func(kind byte, payload []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		var err error
		size, err = checkedArchiveRecordSize(size, len(payload))
		if err != nil {
			return err
		}
		return writeArchiveRecordBytes(body, kind, payload)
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
	size := wholeStateArchiveHeaderSize
	if err := visitWholeStateArchiveRecords(ctx, a, func(_ byte, payload []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		var err error
		size, err = checkedArchiveRecordSize(size, len(payload))
		return err
	}); err != nil {
		return err
	}
	if size+5+wholeStateArchiveFooterSize > wholeStateArchiveMaxBytes {
		return wholeStateArchiveError("archive exceeds byte limit")
	}
	return nil
}

// The visitor consumes each payload before returning. The graph encoder
// reuses a single frame buffer across validation, digest and archive writes.
func visitWholeStateArchiveRecords(ctx context.Context, a wholeStateArchive, visit func(byte, []byte) error) error {
	return visitWholeStateArchiveRecordsAfterHeader(ctx, a, visit, false)
}

func visitWholeStateArchiveRecordsAfterHeader(
	ctx context.Context, a wholeStateArchive, visit func(byte, []byte) error, firstWritten bool,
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
		if err := visit(wholeStateGraphRecord, payload); err != nil {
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
			if err := visit(wholeStateGraphRecord, raw); err != nil {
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
			if err := visit(wholeStateReceiptRecord, encodeArchiveReceipt(receipt)); err != nil {
				return err
			}
		}
	} else {
		for _, receipt := range a.Receipts.Receipts {
			if err := visit(wholeStateReceiptRecord, encodeArchiveReceipt(receipt)); err != nil {
				return err
			}
		}
	}
	writeOrigin := func(origin dataruntime.OriginState) error {
		payload := encodeArchiveOrigin(origin)
		return visit(wholeStateOriginRecord, payload)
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

// decodeWholeStateArchive returns no partial state. It rejects missing,
// reordered, duplicate, unknown, oversized, or damaged records before a
// future installer may inspect the decoded value.
func decodeWholeStateArchive(r io.Reader) (wholeStateArchive, error) {
	raw, err := io.ReadAll(io.LimitReader(r, wholeStateArchiveMaxBytes+1))
	if err != nil {
		return wholeStateArchive{}, fmt.Errorf("backup: read whole-state archive: %w", err)
	}
	return decodeWholeStateArchiveBytes(raw, false)
}

// decodeWholeStateArchiveBytes can enforce the canonical baseline encoding by
// comparing each record's bytes as it decodes. The fixed header, ordered record
// lengths and checked footer already determine the remaining encoding.
func decodeWholeStateArchiveBytes(raw []byte, canonical bool) (wholeStateArchive, error) {
	if len(raw) > wholeStateArchiveMaxBytes || len(raw) < wholeStateArchiveHeaderSize+5+wholeStateArchiveFooterSize {
		return wholeStateArchive{}, wholeStateArchiveError("invalid archive size")
	}
	if string(raw[:8]) != wholeStateArchiveMagic || binary.BigEndian.Uint16(raw[8:10]) != wholeStateArchiveVersion ||
		binary.BigEndian.Uint16(raw[10:12]) != wholeStateArchiveReceipts || binary.BigEndian.Uint32(raw[12:16]) != 0 {
		return wholeStateArchive{}, wholeStateArchiveError("unknown magic, version, features, or reserved header")
	}
	var a wholeStateArchive
	a.Receipts.Version = 1
	copy(a.Receipts.Epoch[:], raw[16:32])
	copy(a.Receipts.PolicyFingerprint[:], raw[32:64])
	highWater := binary.BigEndian.Uint64(raw[64:72])
	retentionMS := binary.BigEndian.Uint64(raw[72:80])
	maxEntries := binary.BigEndian.Uint32(raw[80:84])
	maxBytes := binary.BigEndian.Uint64(raw[84:92])
	if highWater > math.MaxInt64 || retentionMS > uint64(math.MaxInt64/int64(time.Millisecond)) || maxEntries > math.MaxInt32 {
		return wholeStateArchive{}, wholeStateArchiveError("out-of-range receipt policy")
	}
	a.Receipts.ClockHighWaterMillis = int64(highWater)
	a.Policy = mutationreceipt.Config{
		Epoch: a.Receipts.Epoch, Retention: time.Duration(retentionMS) * time.Millisecond,
		MaxEntries: int(maxEntries), MaxBytes: maxBytes, ClockHighWater: time.UnixMilli(a.Receipts.ClockHighWaterMillis),
	}
	off, phase := wholeStateArchiveHeaderSize, byte(wholeStateGraphRecord)
	for off < len(raw) {
		start := off
		if len(raw)-off < 5 {
			return wholeStateArchive{}, wholeStateArchiveError("truncated record prefix")
		}
		kind, size := raw[off], binary.BigEndian.Uint32(raw[off+1:off+5])
		off += 5
		if size == 0 || size > wholeStateArchiveMaxFrame || uint64(size) > uint64(len(raw)-off) {
			return wholeStateArchive{}, wholeStateArchiveError("invalid record length")
		}
		payload := raw[off : off+int(size)]
		off += int(size)
		if kind == wholeStateFooterRecord {
			if off != len(raw) || len(payload) != wholeStateArchiveFooterSize {
				return wholeStateArchive{}, wholeStateArchiveError("missing or trailing footer bytes")
			}
			want := sha256.Sum256(raw[:start])
			if !bytes.Equal(payload[24:], want[:]) || binary.BigEndian.Uint64(payload[:8]) != uint64(len(a.Graph)) ||
				binary.BigEndian.Uint64(payload[8:16]) != uint64(len(a.Receipts.Receipts)) ||
				binary.BigEndian.Uint64(payload[16:24]) != uint64(len(a.Origins)) {
				return wholeStateArchive{}, wholeStateArchiveError("footer count or checksum mismatch")
			}
			if err := validateWholeStateArchive(a); err != nil {
				return wholeStateArchive{}, err
			}
			return a, nil
		}
		if kind < phase || kind > wholeStateOriginRecord {
			return wholeStateArchive{}, wholeStateArchiveError("unknown or reordered record kind %d", kind)
		}
		phase = kind
		switch kind {
		case wholeStateGraphRecord:
			if err := validateArchiveGraphFrameWire(payload); err != nil {
				return wholeStateArchive{}, err
			}
			frame := &pb.SnapshotResponse{}
			if err := proto.Unmarshal(payload, frame); err != nil || frame.GetEntry() == nil {
				return wholeStateArchive{}, wholeStateArchiveError("invalid graph frame")
			}
			if canonical {
				encoded, err := (proto.MarshalOptions{Deterministic: true}).Marshal(frame)
				if err != nil || !bytes.Equal(payload, encoded) {
					return wholeStateArchive{}, wholeStateArchiveError("archive is not canonical")
				}
			}
			a.Graph = append(a.Graph, frame)
		case wholeStateReceiptRecord:
			receipt, err := decodeArchiveReceipt(payload)
			if err != nil {
				return wholeStateArchive{}, err
			}
			if canonical && !bytes.Equal(payload, encodeArchiveReceipt(receipt)) {
				return wholeStateArchive{}, wholeStateArchiveError("archive is not canonical")
			}
			a.Receipts.Receipts = append(a.Receipts.Receipts, receipt)
		case wholeStateOriginRecord:
			origin, err := decodeArchiveOrigin(payload)
			if err != nil {
				return wholeStateArchive{}, err
			}
			if canonical && !bytes.Equal(payload, encodeArchiveOrigin(origin)) {
				return wholeStateArchive{}, wholeStateArchiveError("archive is not canonical")
			}
			a.Origins = append(a.Origins, origin)
		}
	}
	return wholeStateArchive{}, wholeStateArchiveError("missing footer")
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

func encodeArchiveReceipt(r mutationreceipt.Receipt) []byte {
	var b bytes.Buffer
	b.Write(r.ID[:])
	b.Write(r.Group[:])
	writeArchiveU32(&b, r.Index)
	writeArchiveU32(&b, r.Count)
	b.WriteByte(byte(r.Kind))
	b.Write(r.Digest[:])
	b.Write(r.ContribID[:])
	if r.HasContrib {
		b.WriteByte(1)
	} else {
		b.WriteByte(0)
	}
	writeArchiveU64(&b, uint64(r.DeadlineMillis))
	writeArchiveU32(&b, uint32(len(r.Result)))
	b.Write(r.Result)
	if r.LifecycleReduction {
		b.WriteByte(1)
	} else {
		b.WriteByte(0)
	}
	writeArchiveU32(&b, uint32(len(r.Resource.Key)))
	b.WriteString(r.Resource.Key)
	writeArchiveU32(&b, uint32(len(r.Resource.Head)))
	b.WriteString(r.Resource.Head)
	return b.Bytes()
}

func decodeArchiveReceipt(raw []byte) (mutationreceipt.Receipt, error) {
	var r mutationreceipt.Receipt
	if len(raw) < wholeStateArchiveReceiptMin {
		return r, wholeStateArchiveError("short receipt record")
	}
	copy(r.ID[:], raw[:49])
	copy(r.Group[:], raw[49:65])
	r.Index = binary.BigEndian.Uint32(raw[65:69])
	r.Count = binary.BigEndian.Uint32(raw[69:73])
	r.Kind = mutationreceipt.Kind(raw[73])
	copy(r.Digest[:], raw[74:106])
	copy(r.ContribID[:], raw[106:130])
	if raw[130] > 1 {
		return r, wholeStateArchiveError("invalid contribution flag")
	}
	r.HasContrib = raw[130] == 1
	r.DeadlineMillis = int64(binary.BigEndian.Uint64(raw[131:139]))
	size := binary.BigEndian.Uint32(raw[139:143])
	if uint64(size) > uint64(len(raw)-wholeStateArchiveReceiptMin) {
		return r, wholeStateArchiveError("receipt result length mismatch")
	}
	r.Result = append([]byte(nil), raw[143:143+int(size)]...)
	off := 143 + int(size)
	if raw[off] > 1 {
		return r, wholeStateArchiveError("invalid original lifecycle effect")
	}
	r.LifecycleReduction = raw[off] == 1
	off++
	keySize := binary.BigEndian.Uint32(raw[off : off+4])
	off += 4
	if uint64(keySize) > uint64(len(raw)-off-4) || keySize > mutationreceipt.MaxResourceIdentityBytes {
		return r, wholeStateArchiveError("receipt resource length mismatch")
	}
	r.Resource.Key = string(raw[off : off+int(keySize)])
	off += int(keySize)
	headSize := binary.BigEndian.Uint32(raw[off : off+4])
	off += 4
	if uint64(headSize) != uint64(len(raw)-off) || uint64(keySize)+uint64(headSize) > mutationreceipt.MaxResourceIdentityBytes {
		return r, wholeStateArchiveError("receipt resource length mismatch")
	}
	r.Resource.Head = string(raw[off:])
	if !utf8.ValidString(r.Resource.Key) || !utf8.ValidString(r.Resource.Head) || (r.Resource.Key == "" && r.Resource.Head != "") {
		return r, wholeStateArchiveError("invalid receipt resource identity")
	}
	return r, nil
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

func decodeArchiveOrigin(raw []byte) (dataruntime.OriginState, error) {
	var o dataruntime.OriginState
	if len(raw) != wholeStateArchiveOriginSize {
		return o, wholeStateArchiveError("invalid origin record length")
	}
	copy(o.Origin[:], raw[:16])
	o.LastSeq = binary.BigEndian.Uint64(raw[16:24])
	o.LastHLC.WallNs = int64(binary.BigEndian.Uint64(raw[24:32]))
	o.LastHLC.Logical = binary.BigEndian.Uint32(raw[32:36])
	copy(o.LastHLC.NodeID[:], raw[36:52])
	return o, nil
}
