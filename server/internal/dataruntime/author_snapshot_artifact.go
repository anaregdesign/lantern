package dataruntime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"io"
	"math"
	"time"

	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/authorcustody"
	"github.com/anaregdesign/lantern/server/internal/dataruntime/internal/receiptsnapshot"
	"github.com/anaregdesign/lantern/server/internal/historycoverage"
	"github.com/anaregdesign/lantern/server/internal/protoschema"
	"github.com/anaregdesign/lantern/server/internal/prototime"
	"github.com/anaregdesign/lantern/server/internal/snapshotorigin"
	"github.com/anaregdesign/lantern/server/internal/snapshotretirement"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

const (
	authorSnapshotMagic      = "LAS1\x00\x00\x00\x00"
	authorSnapshotHeaderSize = len(authorSnapshotMagic) + 16
	authorSnapshotSizeWidth  = 8
	authorSnapshotMaxFrame   = 32 << 20
	authorSnapshotMaxFields  = 1 << 18
)

var ErrAuthorSnapshotArtifact = errors.New("invalid authored Snapshot artifact")

// AuthorSnapshotArtifactLimits bound one offline donor or receiver artifact.
// MaxBytes includes the fixed header and all frame prefixes.
type AuthorSnapshotArtifactLimits struct {
	MaxFrameBytes int
	MaxBytes      uint64
	MaxFrames     uint64
}

func (l AuthorSnapshotArtifactLimits) valid() bool {
	return l.MaxFrameBytes > 0 && l.MaxFrameBytes <= authorSnapshotMaxFrame &&
		l.MaxBytes >= uint64(authorSnapshotHeaderSize+2*(authorSnapshotSizeWidth+1)) &&
		l.MaxBytes <= math.MaxInt64 && uint64(l.MaxFrameBytes) <= l.MaxBytes && l.MaxFrames >= 2
}

// WriteAuthorSnapshotArtifact emits a stopped donor's exact frozen native cut.
// The caller owns the stopped database and custody checkpoint for the entire
// operation, and chooses the fixed normalization sample. Only a successful
// return identifies a complete artifact suitable for signing.
func WriteAuthorSnapshotArtifact(ctx context.Context, db *graphstore.DB, owner *authorcustody.Owner,
	namespace string, receipt *mutationreceipt.Config, sampledAt time.Time, limits AuthorSnapshotArtifactLimits,
	output io.Writer,
) (historycoverage.Cut, error) {
	return writeAuthorSnapshotArtifact(ctx, db, owner, namespace, receipt, nil, 0, sampledAt, limits, output, nil)
}

// WriteReceiptHandoffSnapshotArtifact streams the frozen donor Graph and the
// independently staged successor Receipt ledger into a canonical artifact.
func WriteReceiptHandoffSnapshotArtifact(ctx context.Context, db *graphstore.DB, owner *authorcustody.Owner,
	namespace string, predecessor, successor mutationreceipt.Config, sampledAt time.Time, highWater int64,
	limits AuthorSnapshotArtifactLimits, output io.Writer,
) (historycoverage.Cut, historycoverage.ReceiptHandoffWitness, error) {
	var witness historycoverage.ReceiptHandoffWitness
	cut, err := writeAuthorSnapshotArtifact(ctx, db, owner, namespace, &predecessor, &successor, highWater, sampledAt, limits, output, &witness)
	return cut, witness, err
}

func writeAuthorSnapshotArtifact(ctx context.Context, db *graphstore.DB, owner *authorcustody.Owner,
	namespace string, receipt, successor *mutationreceipt.Config, highWater int64, sampledAt time.Time,
	limits AuthorSnapshotArtifactLimits, output io.Writer, proof *historycoverage.ReceiptHandoffWitness,
) (result historycoverage.Cut, err error) {
	if db == nil || owner == nil || output == nil || !limits.valid() || sampledAt.IsZero() || namespace == "" || validateDataFormat(namespace) != nil {
		return historycoverage.Cut{}, ErrAuthorSnapshotArtifact
	}
	view, err := db.Read()
	if err != nil {
		return historycoverage.Cut{}, err
	}
	defer func() { err = errors.Join(err, view.Close()) }()
	state, err := owner.State()
	if err != nil {
		return historycoverage.Cut{}, err
	}
	bound, err := graphstore.ReadNodeBinding(ctx, view.Snapshot)
	if err != nil {
		return historycoverage.Cut{}, err
	}
	if bound != state.Identity.Digest() || state.Identity.Origin != db.NodeID() || state.Phase != authorcustody.Frozen {
		return historycoverage.Cut{}, authorcustody.ErrConflict
	}
	frozen, err := ReadAuthorCustodyCut(ctx, view, namespace, true)
	if err != nil {
		return historycoverage.Cut{}, err
	}
	fence, err := owner.CheckFrozen(state.Epoch, frozen)
	if err != nil || fence.Transition.Donor != state.Identity.Member {
		return historycoverage.Cut{}, errors.Join(authorcustody.ErrConflict, err)
	}
	handoff := fence.Transition.ReceiptHandoff
	if handoff.IsRotation() != (successor != nil) {
		return historycoverage.Cut{}, authorcustody.ErrConflict
	}
	manifest, err := readTarpRelayCutContext(ctx, view.Snapshot, view.Generation, namespace, db.NodeID())
	if err != nil {
		return historycoverage.Cut{}, err
	}
	if manifest.receipts != (receipt != nil) {
		return historycoverage.Cut{}, ErrAuthorSnapshotArtifact
	}
	header := &pb.SnapshotHeader{
		Format: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1, NamespaceFormat: namespace, CutoffLocalSeq: manifest.last,
	}
	var policy mutationreceipt.Config
	var next *ReceiptWholeStateCapture
	clock := frozen.Receipt.HighWaterMillis
	if receipt != nil {
		policy = clearReceiptClockHighWater(*receipt)
		header.Format = pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT
		header.ReceiptMetadata = &pb.SnapshotReceiptMetadata{}
		limits.MaxFrameBytes = min(limits.MaxFrameBytes, receiptsnapshot.MaxFrameBytes)
	}
	if successor != nil {
		if !manifest.receipts || highWater < clock || highWater > sampledAt.UnixMilli() {
			return historycoverage.Cut{}, authorcustody.ErrConflict
		}
		capture, err := PrepareStoppedReceiptHandoff(ctx, db, view, policy, *successor, highWater, nil)
		if err != nil {
			return historycoverage.Cut{}, err
		}
		defer func() { err = errors.Join(err, capture.RetiredSpool.Close()) }()
		profile := historycoverage.ReceiptEpochPolicy{Epoch: capture.Policy.Epoch, Fingerprint: capture.Receipts.PolicyFingerprint}
		if profile != handoff.Successor || frozen.Receipt.Profile() != handoff.Predecessor {
			return historycoverage.Cut{}, authorcustody.ErrConflict
		}
		next, clock = &capture, highWater
	}
	rows, err := diskRows()
	if err != nil {
		return historycoverage.Cut{}, err
	}
	section := &tarpSnapshotOriginSection{cut: tarpPublishedOriginCut{view: view}, manifest: manifest, graphOnly: receipt == nil}
	coveredClock, err := authorSnapshotCoverageClock(ctx, rows, view.Rows(), section, manifest.floor, clock)
	if err != nil {
		return historycoverage.Cut{}, err
	}
	header.CutoffHlc = prototime.EncodeHLC(coveredClock)
	prefix := binary.BigEndian.AppendUint64([]byte(authorSnapshotMagic), view.Generation)
	prefix = binary.BigEndian.AppendUint64(prefix, view.Revision)
	artifact := newAuthorArtifactState(prefix, limits)
	if err := writeAuthorArtifactBytes(ctx, output, prefix); err != nil {
		return historycoverage.Cut{}, err
	}
	emit := func(frame *pb.SnapshotResponse) error {
		size := proto.Size(frame)
		if err := artifact.canAdd(uint64(size)); err != nil {
			return err
		}
		if err := artifact.verifyFrame(frame, nil); err != nil {
			return err
		}
		raw, err := (proto.MarshalOptions{Deterministic: true}).Marshal(frame)
		if err != nil || len(raw) != size {
			return errors.Join(ErrAuthorSnapshotArtifact, err)
		}
		if err := checkAuthorArtifactWire(raw, receipt == nil); err != nil {
			return err
		}
		var frameSize [authorSnapshotSizeWidth]byte
		binary.BigEndian.PutUint64(frameSize[:], uint64(size))
		if err := writeAuthorArtifactBytes(ctx, output, frameSize[:]); err != nil {
			return err
		}
		if err := writeAuthorArtifactBytes(ctx, output, raw); err != nil {
			return err
		}
		artifact.add(frameSize[:], raw)
		return nil
	}
	if err := emitTarpSnapshot(ctx, rows, view, section, sampledAt, header, policy, next, limits.MaxFrameBytes, emit); err != nil {
		return historycoverage.Cut{}, err
	}
	if db.CommittedRevision() != view.Revision {
		return historycoverage.Cut{}, graphstore.ErrGenerationChanged
	}
	if _, err := owner.CheckFrozen(state.Epoch, frozen); err != nil {
		return historycoverage.Cut{}, err
	}
	if proof != nil {
		*proof, err = artifact.receiptHandoffWitness()
		if err != nil {
			return historycoverage.Cut{}, err
		}
	}
	return artifact.witness()
}

// The portable cutoff covers the exact pinned Origin and D4 evidence,
// including Originals whose remote wall time was clamped by the local Relay.
// The independent custody check still uses the unchanged local Relay clock.
func authorSnapshotCoverageClock(ctx context.Context, rows *graphstore.Rows[string, *pb.Vertex], cut graphstore.GenerationRows,
	origins *tarpSnapshotOriginSection, floor hlc.Timestamp, receiptHighWaterMillis int64,
) (hlc.Timestamp, error) {
	if receiptHighWaterMillis < 0 || receiptHighWaterMillis > math.MaxInt64/int64(time.Millisecond) {
		return hlc.Timestamp{}, ErrAuthorSnapshotArtifact
	}
	latest := floor
	cover := func(stamp hlc.Timestamp) {
		if latest.Less(stamp) {
			latest = stamp
		}
	}
	cover(hlc.Timestamp{WallNs: receiptHighWaterMillis * int64(time.Millisecond), NodeID: floor.NodeID})
	if err := origins.cut.visitRows(ctx, origins.manifest, func(row OriginState) error {
		cover(row.LastHLC)
		return nil
	}); err != nil {
		return hlc.Timestamp{}, err
	}
	for cell, err := range cut.RetiredD4Cells(ctx) {
		if err != nil {
			return hlc.Timestamp{}, err
		}
		cover(cell.HLC)
	}
	for family := graphstore.VertexTombstone; family <= graphstore.ContributionTombstone; family++ {
		for row, err := range rows.Recovery(cut).FloorsOfKind(ctx, family) {
			if err != nil {
				return hlc.Timestamp{}, err
			}
			cover(row.Floor.HLC)
		}
	}
	if err := ctx.Err(); err != nil {
		return hlc.Timestamp{}, err
	}
	return authorSnapshotDonorClock(floor.NodeID, latest)
}

func authorSnapshotDonorClock(donor hlc.NodeID, latest hlc.Timestamp) (hlc.Timestamp, error) {
	result := hlc.Timestamp{WallNs: latest.WallNs, Logical: latest.Logical, NodeID: donor}
	if !result.Less(latest) {
		return result, nil
	}
	if result.Logical < math.MaxUint32 {
		result.Logical++
		return result, nil
	}
	if result.WallNs == math.MaxInt64 {
		return hlc.Timestamp{}, ErrAuthorSnapshotArtifact
	}
	result.WallNs++
	result.Logical = 0
	return result, nil
}

func writeAuthorArtifactBytes(ctx context.Context, output io.Writer, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	n, err := output.Write(data)
	if err == nil && n != len(data) {
		return io.ErrShortWrite
	}
	return err
}

// AuthorSnapshotArtifactReader streams bounded canonical SnapshotResponse
// frames from an immutable artifact. Its Cut only describes a complete stream.
// The caller independently verifies that cut against the signed certificate
// and runs the normal Graph or Receipt Snapshot semantic validation.
type AuthorSnapshotArtifactReader struct {
	ctx     context.Context
	input   io.Reader
	state   authorArtifactState
	current *pb.SnapshotResponse
	raw     []byte
	points  map[hlc.NodeID]historycoverage.OriginPoint
	err     error
}

func NewAuthorSnapshotArtifactReader(ctx context.Context, input io.Reader, limits AuthorSnapshotArtifactLimits) (*AuthorSnapshotArtifactReader, error) {
	if input == nil || !limits.valid() {
		return nil, ErrAuthorSnapshotArtifact
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var prefix [authorSnapshotHeaderSize]byte
	if _, err := io.ReadFull(input, prefix[:]); err != nil {
		return nil, errors.Join(ErrAuthorSnapshotArtifact, err)
	}
	if string(prefix[:len(authorSnapshotMagic)]) != authorSnapshotMagic ||
		binary.BigEndian.Uint64(prefix[len(authorSnapshotMagic):]) == 0 || binary.BigEndian.Uint64(prefix[len(authorSnapshotMagic)+8:]) == 0 {
		return nil, ErrAuthorSnapshotArtifact
	}
	return &AuthorSnapshotArtifactReader{ctx: ctx, input: input, state: newAuthorArtifactState(prefix[:], limits)}, nil
}

// TrackOrigins records at most the two certified cohorts' requested points;
// all other Origin rows are verified and discarded. Call before Receive.
func (r *AuthorSnapshotArtifactReader) TrackOrigins(origins []hlc.NodeID) error {
	if r.state.frames != 0 || r.points != nil || len(origins) > 2*historycoverage.MaxAuthors {
		return ErrAuthorSnapshotArtifact
	}
	points := make(map[hlc.NodeID]historycoverage.OriginPoint, len(origins))
	for _, id := range origins {
		if id == (hlc.NodeID{}) {
			return ErrAuthorSnapshotArtifact
		}
		points[id] = historycoverage.OriginPoint{}
	}
	r.points = points
	return nil
}

// OriginPoint returns an exact selected point or proven absence for a tracked
// author after the complete Origin section and terminal artifact were verified.
func (r *AuthorSnapshotArtifactReader) OriginPoint(id hlc.NodeID) (historycoverage.OriginPoint, error) {
	if _, err := r.Cut(); err != nil {
		return historycoverage.OriginPoint{}, err
	}
	point, tracked := r.points[id]
	if !tracked {
		return historycoverage.OriginPoint{}, ErrAuthorSnapshotArtifact
	}
	return point, nil
}

func (r *AuthorSnapshotArtifactReader) Receive() bool {
	r.current, r.raw = nil, nil
	if r.err != nil || r.state.footer {
		return false
	}
	r.err = r.receive()
	return r.err == nil
}

func (r *AuthorSnapshotArtifactReader) Msg() *pb.SnapshotResponse { return r.current }
func (r *AuthorSnapshotArtifactReader) Err() error                { return r.err }

// ReceiptSnapshotWireBytes lends the verified canonical encoded frame until
// the next Receive, through the existing Receipt collector's wire seam.
func (r *AuthorSnapshotArtifactReader) ReceiptSnapshotWireBytes() []byte { return r.raw }

func (r *AuthorSnapshotArtifactReader) Cut() (historycoverage.Cut, error) {
	if r.err != nil {
		return historycoverage.Cut{}, r.err
	}
	return r.state.witness()
}

// ReceiptHandoffWitness derives the next profile and exact staged row digest
// from complete canonical bytes. Installation verifies the catalog separately.
func (r *AuthorSnapshotArtifactReader) ReceiptHandoffWitness() (historycoverage.ReceiptHandoffWitness, error) {
	if r.err != nil {
		return historycoverage.ReceiptHandoffWitness{}, r.err
	}
	return r.state.receiptHandoffWitness()
}

func (r *AuthorSnapshotArtifactReader) receive() error {
	if err := r.ctx.Err(); err != nil {
		return err
	}
	var frameSize [authorSnapshotSizeWidth]byte
	if _, err := io.ReadFull(r.input, frameSize[:]); err != nil {
		return errors.Join(ErrAuthorSnapshotArtifact, err)
	}
	size := binary.BigEndian.Uint64(frameSize[:])
	if err := r.state.canAdd(size); err != nil {
		return err
	}
	raw := make([]byte, int(size))
	if _, err := io.ReadFull(r.input, raw); err != nil {
		return errors.Join(ErrAuthorSnapshotArtifact, err)
	}
	if err := checkAuthorArtifactWire(raw, r.state.cut.Format == pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1); err != nil {
		return err
	}
	frame := new(pb.SnapshotResponse)
	if err := (proto.UnmarshalOptions{RecursionLimit: 32}).Unmarshal(raw, frame); err != nil {
		return errors.Join(ErrAuthorSnapshotArtifact, err)
	}
	canonical, err := (proto.MarshalOptions{Deterministic: true}).Marshal(frame)
	if err != nil || !bytes.Equal(canonical, raw) {
		return errors.Join(ErrAuthorSnapshotArtifact, err)
	}
	if err := r.state.verifyFrame(frame, r.points); err != nil {
		return err
	}
	if r.state.footer {
		if _, err := io.ReadFull(r.input, frameSize[:1]); err != io.EOF {
			return errors.Join(ErrAuthorSnapshotArtifact, err)
		}
		// Keep the verified footer length prefix intact for the digest.
		binary.BigEndian.PutUint64(frameSize[:], size)
	}
	if err := r.ctx.Err(); err != nil {
		return err
	}
	r.state.add(frameSize[:], raw)
	r.current, r.raw = frame, raw
	return nil
}

type authorArtifactState struct {
	limits        AuthorSnapshotArtifactLimits
	cut           historycoverage.Cut
	digest        hash.Hash
	receiptRows   hash.Hash
	receiptProof  historycoverage.ReceiptHandoffWitness
	receiptActive bool
	bytes         uint64
	frames        uint64
	phase         int
	origins       *snapshotorigin.Proof
	originRows    uint64
	retired       *snapshotretirement.Verifier
	footer        bool
}

func newAuthorArtifactState(prefix []byte, limits AuthorSnapshotArtifactLimits) authorArtifactState {
	digest := historycoverage.NewSnapshotArtifactDigest()
	_, _ = digest.Write(prefix)
	return authorArtifactState{limits: limits, cut: historycoverage.Cut{
		Generation: binary.BigEndian.Uint64(prefix[len(authorSnapshotMagic):]),
		Revision:   binary.BigEndian.Uint64(prefix[len(authorSnapshotMagic)+8:]),
	}, digest: digest, bytes: uint64(len(prefix))}
}

func (s *authorArtifactState) canAdd(size uint64) error {
	if s.footer || s.frames >= s.limits.MaxFrames || size == 0 || size > uint64(s.limits.MaxFrameBytes) ||
		size+authorSnapshotSizeWidth > s.limits.MaxBytes-s.bytes {
		return ErrAuthorSnapshotArtifact
	}
	return nil
}

func (s *authorArtifactState) add(prefix, raw []byte) {
	_, _ = s.digest.Write(prefix)
	_, _ = s.digest.Write(raw)
	if s.receiptRows != nil {
		_, _ = s.receiptRows.Write(prefix)
		_, _ = s.receiptRows.Write(raw)
	}
	s.frames++
	s.bytes += uint64(len(prefix) + len(raw))
}

func (s *authorArtifactState) receiptHandoffWitness() (historycoverage.ReceiptHandoffWitness, error) {
	if !s.footer || s.receiptRows == nil || s.receiptActive || s.receiptProof.Candidate.HighWaterMillis <= 0 {
		return historycoverage.ReceiptHandoffWitness{}, ErrAuthorSnapshotArtifact
	}
	witness := s.receiptProof
	s.receiptRows.Sum(witness.Candidate.Rows[:0])
	return witness, nil
}

func (s *authorArtifactState) witness() (historycoverage.Cut, error) {
	if !s.footer {
		return historycoverage.Cut{}, ErrAuthorSnapshotArtifact
	}
	cut := s.cut
	s.digest.Sum(cut.SnapshotDigest[:0])
	return cut, nil
}

func (s *authorArtifactState) verifyFrame(frame *pb.SnapshotResponse, points map[hlc.NodeID]historycoverage.OriginPoint) error {
	if s.frames == 0 {
		return s.head(frame.GetHeader())
	}
	if chunk := frame.GetOriginChunk(); chunk != nil {
		if s.origins == nil || s.phase != 0 || chunk.GetStart() != s.originRows {
			return ErrAuthorSnapshotArtifact
		}
		raw := chunk.GetRows()
		const rowBytes = snapshotorigin.RowBytes
		if len(raw) == 0 || len(raw) > 256*rowBytes || len(raw)%rowBytes != 0 || uint64(len(raw)/rowBytes) > s.cut.OriginCount-s.originRows {
			return ErrAuthorSnapshotArtifact
		}
		for len(raw) != 0 {
			row := raw[:rowBytes]
			if err := s.origins.Add(row); err != nil {
				return err
			}
			id := hlc.NodeID(row[:16])
			if _, tracked := points[id]; tracked {
				points[id] = historycoverage.OriginPoint{LastSeq: binary.BigEndian.Uint64(row[16:24]), LastHLC: hlc.Timestamp{
					WallNs: int64(binary.BigEndian.Uint64(row[24:32])), Logical: binary.BigEndian.Uint32(row[32:36]), NodeID: hlc.NodeID(row[36:52]),
				}}
			}
			s.originRows++
			raw = raw[rowBytes:]
		}
		return nil
	}
	if s.origins != nil {
		count, digest := s.origins.Witness()
		if count != s.cut.OriginCount || digest != s.cut.OriginDigest {
			return ErrAuthorSnapshotArtifact
		}
		s.origins = nil
	}
	if chunk := frame.GetRetiredD4Chunk(); chunk != nil {
		if s.retired == nil || s.phase != 0 {
			return ErrAuthorSnapshotArtifact
		}
		return s.retired.Append(chunk, nil)
	}
	if s.retired != nil {
		if err := s.retired.Finish(); err != nil {
			return err
		}
		s.retired = nil
	}
	phase := authorSnapshotBodyPhase(frame)
	if phase == 0 || phase < s.phase || phase == 1 && s.cut.Format != pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT {
		return ErrAuthorSnapshotArtifact
	}
	s.phase = phase
	if row := frame.GetReceipt(); row != nil {
		id, err := mutationreceipt.DecodeID(row.GetOperationId())
		if err != nil {
			return err
		}
		if receiptSnapshotReceiptEpoch(id) == s.receiptProof.Policy.Epoch {
			s.receiptActive = true
		}
	}
	if footer := frame.GetFooter(); footer != nil {
		if footer.GetOriginCount() != s.cut.OriginCount {
			return ErrAuthorSnapshotArtifact
		}
		s.receiptActive = s.receiptActive || footer.GetActiveReceiptCount() != 0
		s.footer = true
	}
	return nil
}

func (s *authorArtifactState) head(header *pb.SnapshotHeader) error {
	stamp := header.GetCutoffHlc()
	if header.GetNamespaceFormat() == "" || validateDataFormat(header.GetNamespaceFormat()) != nil ||
		len(header.GetCutoffSeqPerOrigin()) != 0 || stamp.GetWallNs() <= 0 ||
		len(stamp.GetNodeId()) != len(hlc.NodeID{}) || hlc.NodeID(stamp.GetNodeId()) == (hlc.NodeID{}) {
		return ErrAuthorSnapshotArtifact
	}
	s.cut.Format, s.cut.LocalSeq, s.cut.HLC = header.GetFormat(), header.GetCutoffLocalSeq(), hlcFromProto(stamp)
	var section *pb.SnapshotOriginSection
	switch s.cut.Format {
	case pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1:
		if header.GetReceiptMetadata() != nil {
			return ErrAuthorSnapshotArtifact
		}
		section = header.GetGraphOriginSection()
		s.origins = snapshotorigin.NewGraphSnapshotProof(s.cut.HLC)
	case pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT:
		if header.GetGraphOriginSection() != nil || header.GetReceiptMetadata() == nil || len(header.GetReceiptMetadata().GetOriginCutoffs()) != 0 ||
			ValidateReceiptSnapshotFrame(&pb.SnapshotResponse{Entry: &pb.SnapshotResponse_Header{Header: header}}) != nil {
			return ErrAuthorSnapshotArtifact
		}
		s.limits.MaxFrameBytes = min(s.limits.MaxFrameBytes, receiptsnapshot.MaxFrameBytes)
		metadata := header.GetReceiptMetadata()
		policy := metadata.GetActivePolicy()
		if len(policy.GetDeploymentEpoch()) != len(mutationreceipt.Epoch{}) || len(policy.GetFingerprint()) != sha256.Size ||
			metadata.GetClockHighWaterUnixMs() > math.MaxInt64 {
			return ErrAuthorSnapshotArtifact
		}
		s.receiptRows = historycoverage.NewReceiptHandoffRowsDigest()
		s.receiptProof.Policy = historycoverage.ReceiptEpochPolicy{Epoch: [16]byte(policy.GetDeploymentEpoch()), Fingerprint: [32]byte(policy.GetFingerprint())}
		s.receiptProof.Candidate.HighWaterMillis = int64(metadata.GetClockHighWaterUnixMs())
		section = metadata.GetOriginSection()
		s.origins = snapshotorigin.NewProof(s.cut.HLC)
	default:
		return ErrAuthorSnapshotArtifact
	}
	if section == nil || len(section.GetSha256()) != sha256.Size || section.GetCount() > s.limits.MaxBytes/snapshotorigin.RowBytes {
		return ErrAuthorSnapshotArtifact
	}
	s.cut.OriginCount, s.cut.OriginDigest = section.GetCount(), [32]byte(section.GetSha256())
	retired := header.GetRetiredD4Section()
	var err error
	s.retired, err = snapshotretirement.NewVerifier(retired, s.cut.HLC)
	if err == nil {
		s.cut.RetirementCount, s.cut.RetirementDigest = retired.GetCount(), [32]byte(retired.GetSha256())
	}
	return err
}

func authorSnapshotBodyPhase(frame *pb.SnapshotResponse) int {
	switch {
	case frame.GetReceipt() != nil:
		return 1
	case frame.GetVertexCausalBarrier() != nil:
		return 2
	case frame.GetEdgeCausalBarrier() != nil:
		return 3
	case frame.GetVertexTombstone() != nil:
		return 4
	case frame.GetEdgeTombstone() != nil:
		return 5
	case frame.GetEdgeContributionTombstone() != nil:
		return 6
	case frame.GetVertex() != nil:
		return 7
	case frame.GetEdge() != nil:
		return 8
	case frame.GetFooter() != nil:
		return 9
	default:
		return 0
	}
}

// Preflight the bounded generated-frame structure before allocating its tree.
// GraphOnly explicitly preserves opaque Vertex payload fields. Snapshot
// structure, including the Receipt profile's wire rules, is strict.
func checkAuthorArtifactWire(raw []byte, graphOnly bool) error {
	scan := authorArtifactWireScan{fields: authorSnapshotMaxFields, graphOnly: graphOnly}
	if err := scan.message(raw, (&pb.SnapshotResponse{}).ProtoReflect().Descriptor(), 0, false); err != nil {
		return fmt.Errorf("%w: frame structure", err)
	}
	return nil
}

type authorArtifactWireScan struct {
	fields    int
	graphOnly bool
}

func (s *authorArtifactWireScan) message(raw []byte, schema protoreflect.MessageDescriptor, depth int, opaque bool) error {
	if depth > 32 {
		return ErrAuthorSnapshotArtifact
	}
	opaque = opaque || s.graphOnly && schema.FullName() == "graph.v1.Vertex"
	for len(raw) != 0 {
		s.fields--
		number, wire, size := protowire.ConsumeTag(raw)
		if s.fields < 0 || size < 0 || !number.IsValid() || wire == protowire.EndGroupType {
			return ErrAuthorSnapshotArtifact
		}
		raw = raw[size:]
		field := schema.Fields().ByNumber(number)
		if field == nil || !receiptVertexWireTypeAllowed(field, wire) {
			if !opaque {
				return ErrAuthorSnapshotArtifact
			}
			n := s.unknownField(raw, number, wire, depth)
			if n < 0 {
				return ErrAuthorSnapshotArtifact
			}
			raw = raw[n:]
			continue
		}
		if field.IsMap() {
			return ErrAuthorSnapshotArtifact
		}
		if field.Kind() == protoreflect.MessageKind {
			child, n := protowire.ConsumeBytes(raw)
			if n < 0 {
				return ErrAuthorSnapshotArtifact
			}
			if err := s.message(child, field.Message(), depth+1, opaque); err != nil {
				return err
			}
			raw = raw[n:]
			continue
		}
		if field.IsPacked() && wire == protowire.BytesType {
			packed, n := protowire.ConsumeBytes(raw)
			if n < 0 {
				return ErrAuthorSnapshotArtifact
			}
			for len(packed) != 0 {
				s.fields--
				width := protoschema.PackedScalarSize(packed, field.Kind())
				if s.fields < 0 || width < 0 {
					return ErrAuthorSnapshotArtifact
				}
				packed = packed[width:]
			}
			raw = raw[n:]
			continue
		}
		n := protowire.ConsumeFieldValue(number, wire, raw)
		if n < 0 {
			return ErrAuthorSnapshotArtifact
		}
		raw = raw[n:]
	}
	return nil
}

func (s *authorArtifactWireScan) unknownField(raw []byte, number protowire.Number, wire protowire.Type, depth int) int {
	if wire != protowire.StartGroupType {
		return protowire.ConsumeFieldValue(number, wire, raw)
	}
	if depth >= 32 {
		return -1
	}
	start := len(raw)
	for len(raw) != 0 {
		s.fields--
		child, wire, size := protowire.ConsumeTag(raw)
		if s.fields < 0 || size < 0 || !child.IsValid() {
			return -1
		}
		raw = raw[size:]
		if wire == protowire.EndGroupType {
			if child == number {
				return start - len(raw)
			}
			return -1
		}
		n := s.unknownField(raw, child, wire, depth+1)
		if n < 0 {
			return -1
		}
		raw = raw[n:]
	}
	return -1
}
