package replication

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"io"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"google.golang.org/protobuf/proto"
)

func (i *graphOnlySnapshotInstaller) SnapshotTransportLimits() SnapshotTransportLimits {
	return SnapshotTransportLimits{
		MaxFrameBytes: i.spool.MaxFrameBytes, MaxStreamBytes: i.spool.MaxDiskBytes,
		GraphOriginSection: i.supportsCountedGraphOrigins(),
	}
}

func graphSnapshotLimitError(dimension string) error {
	return connect.NewError(connect.CodeResourceExhausted, fmt.Errorf("Snapshot staging %s limit exceeded", dimension))
}

// Install owns one private disk flight, including its exact identity index and
// merge workspace. Complete remote EOF/final status, semantic validation and a
// sealed canonical-spool digest precede any live publication transition. Every
// pass retains the original native admission and caller deadline.
func (i *graphOnlySnapshotInstaller) Install(ctx context.Context, stream SnapshotStream) (result SnapshotInstallResult, err error) {
	diagnostic := newSnapshotInstallDiagnostic(time.Now())
	// Registered first: final cleanup errors and scalar counts survive all
	// scratch-release defers before one immutable failure envelope is returned.
	defer func() {
		if err != nil {
			err = diagnostic.failure(err, time.Now(), snapshotAdmissionDiagnostic(ctx))
		}
	}()
	if err := ctx.Err(); err != nil {
		return SnapshotInstallResult{}, err
	}
	if i.configurationError != nil {
		return SnapshotInstallResult{}, connect.NewError(connect.CodeFailedPrecondition, i.configurationError)
	}
	countedOrigins, _ := ctx.Value(graphSnapshotOriginRequestKey{}).(bool)
	if countedOrigins && !i.supportsCountedGraphOrigins() {
		return SnapshotInstallResult{}, snapshotProtocolError("counted GraphOnly Snapshot requires a checked Origin publisher")
	}
	diagnostic.enter("flight_admission")
	if !i.stageMu.TryLock() {
		return SnapshotInstallResult{}, connect.NewError(connect.CodeUnavailable, errors.New("Snapshot staging already in progress"))
	}
	defer i.stageMu.Unlock()
	diagnostic.enter("scratch_setup")
	scratch, err := i.newScratch(ctx, i.spool)
	if err != nil {
		return SnapshotInstallResult{}, err
	}
	defer func() {
		if closeErr := scratch.Close(); closeErr != nil {
			diagnostic.cleanupFailed = true
			err = errors.Join(err, fmt.Errorf("close Snapshot staging owner: %w", closeErr))
		}
	}()
	file, err := scratch.create()
	if err != nil {
		return SnapshotInstallResult{}, err
	}
	stage := &graphSnapshotStage{
		ctx: ctx, source: stream, maxFrameBytes: i.spool.MaxFrameBytes, file: file,
		digest: sha256.New(), complete: scratch.Close, diagnostic: diagnostic,
		scratch: scratch, allowOrigins: countedOrigins,
	}
	defer stage.release()
	defer func() {
		if err != nil {
			diagnostic.observeFailureReturn(time.Now())
		}
	}()
	identities, err := newSnapshotIdentityIndex(ctx, scratch)
	if err != nil {
		return SnapshotInstallResult{}, err
	}
	diagnostic.enter("capture_and_validate")
	var initial *initialGraphSnapshotEligibility
	if i.initialTarget != nil {
		initial = &initialGraphSnapshotEligibility{}
	}
	capture, err := i.replaySnapshot(ctx, stage, false, identities, initial, nil)
	if err != nil {
		return SnapshotInstallResult{}, err
	}
	diagnostic.enter("identity_index")
	if err := identities.Finish(); err != nil {
		return SnapshotInstallResult{}, err
	}
	diagnostic.enter("seal")
	if err := stage.seal(); err != nil {
		return SnapshotInstallResult{}, err
	}
	if initial != nil && initial.eligible(capture) {
		diagnostic.enter("initial_stage")
		hasEdges := capture.Graph.hasEdgeEffects()
		source := &InitialGraphSnapshotSource{
			stage: stage, header: capture.Header,
			vertexDeadline: initial.vertexDeadline, edgeSourceDeadline: initial.edgeSourceDeadline,
			graph: capture.Graph, protectedEdges: !initial.ordinaryEdge && hasEdges,
			seededMerge: capture.Graph.vertexOnly() || hasEdges, wireOrderMerge: initial.wireOrderMerge(capture),
		}
		installed, indexErr, err := i.initialTarget.InstallInitialGraphSnapshot(ctx, source)
		source.stage = nil
		if err != nil {
			return SnapshotInstallResult{}, err
		}
		if installed {
			if !source.complete || stage.origins != nil && !stage.origins.released {
				return SnapshotInstallResult{}, snapshotProtocolError("initial graph target did not complete sealed replay and cleanup")
			}
			capture.searchIndexErr = indexErr
			return capture, nil
		}
		if source.started || indexErr != nil {
			return SnapshotInstallResult{}, snapshotProtocolError("initial graph target declined after beginning replay")
		}
	}
	if capture.Header.GetRetiredD4Section().GetCount() != 0 {
		return SnapshotInstallResult{}, snapshotProtocolError("retired D4 evidence requires an atomic hidden GraphOnly Snapshot")
	}
	diagnostic.enter("live_begin")
	if capture.Graph.edgesOnlyFloors() {
		ctx = context.WithValue(ctx, snapshotEdgeFloorsOnlyKey{}, true)
	}
	if i.liveTarget != nil {
		return i.installCheckedLiveGraphSnapshot(ctx, stage, capture)
	}
	return i.replaySnapshot(ctx, stage, true, nil, nil, diagnostic)
}

func (i *graphOnlySnapshotInstaller) installCheckedLiveGraphSnapshot(
	ctx context.Context, stage *graphSnapshotStage, capture SnapshotInstallResult,
) (SnapshotInstallResult, error) {
	// Keep the first digest check ahead of the live publication fence.
	if !stage.Receive() {
		if err := stage.Err(); err != nil {
			return SnapshotInstallResult{}, err
		}
		return SnapshotInstallResult{}, snapshotProtocolError("missing sealed GraphOnly Snapshot header")
	}
	stage.diagnostic.liveFramesRead++
	if err := checkSnapshotContext(ctx); err != nil {
		return SnapshotInstallResult{}, err
	}
	if !proto.Equal(stage.Msg().GetHeader(), capture.Header) {
		return SnapshotInstallResult{}, snapshotProtocolError("sealed GraphOnly Snapshot header changed")
	}
	stage.current = nil
	var effects atomic.Bool
	ctx = context.WithValue(ctx, snapshotReplayKey{}, &effects)
	source := &InitialGraphSnapshotSource{
		stage: stage, header: capture.Header, graph: capture.Graph, liveEffects: &effects,
	}
	defer func() { source.stage = nil }()
	searchErr, err := i.liveTarget.InstallLiveGraphSnapshot(ctx, source)
	if err != nil {
		return SnapshotInstallResult{}, err
	}
	if !source.complete || stage.origins != nil && !stage.origins.released {
		return SnapshotInstallResult{}, snapshotProtocolError("live graph target did not complete sealed replay and cleanup")
	}
	capture.searchIndexErr = searchErr
	return capture, nil
}

// graphSnapshotStage retains no dataset-sized frame slice. Each frame is
// encoded, length-prefixed and checksummed in the one owned spool. Replay holds
// one encoded/decoded frame at a time. The configured frame budget bounds that
// work. A negotiated Origin section uses a second slot under the same
// scratch allowance. An inline legacy header retains its decoded vector.
type graphSnapshotStage struct {
	ctx           context.Context
	source        SnapshotStream
	maxFrameBytes int
	file          *snapshotScratchFile
	digest        hash.Hash
	bytes         uint64
	frameCount    uint64
	index         uint64
	replaying     bool
	current       *pb.SnapshotResponse
	raw           []byte
	failure       error
	complete      func() error
	diagnostic    *snapshotInstallDiagnostic
	scratch       *snapshotScratch
	origins       *GraphSnapshotOriginSource
	retirement    *graphSnapshotRetirement
	allowOrigins  bool
}

func (s *graphSnapshotStage) Receive() bool {
	s.current = nil
	if s.failure != nil {
		return false
	}
	// The transport's stored Do error may be its only result before the first
	// Receive. Do not replace it with missing native evidence at that boundary.
	s.failure = s.ctx.Err()
	if s.failure == nil && s.replaying {
		s.failure = checkSnapshotContext(s.ctx)
	}
	if s.failure != nil {
		return false
	}
	if s.replaying {
		return s.receiveStaged()
	}
	for s.source.Receive() {
		if s.failure = checkSnapshotContext(s.ctx); s.failure != nil {
			return false
		}
		frame := s.source.Msg()
		if proto.Size(frame) > s.maxFrameBytes {
			s.failure = graphSnapshotLimitError("frame bytes")
			return false
		}
		chunk, err := s.admitGraphOrigins(frame)
		if err != nil {
			s.failure = err
			return false
		}
		if chunk {
			continue
		}
		chunk, err = s.admitRetiredD4(frame)
		if err != nil {
			s.failure = err
			return false
		}
		if !chunk {
			return s.writeFrame(frame)
		}
	}
	s.failure = s.source.Err()
	if err := s.ctx.Err(); err != nil {
		s.failure = err
	} else if s.failure == nil || errors.Is(s.failure, io.EOF) {
		s.failure = checkSnapshotContext(s.ctx)
	}
	return false
}

func (s *graphSnapshotStage) writeFrame(frame *pb.SnapshotResponse) bool {
	raw, err := (proto.MarshalOptions{Deterministic: true}).Marshal(frame)
	if err != nil {
		s.failure = err
		return false
	}
	if len(raw) > s.maxFrameBytes {
		s.failure = graphSnapshotLimitError("frame bytes")
		return false
	}
	var size [8]byte
	binary.BigEndian.PutUint64(size[:], uint64(len(raw)))
	checksum := sha256.Sum256(raw)
	for _, chunk := range [][]byte{size[:], raw, checksum[:]} {
		if s.failure = checkSnapshotContext(s.ctx); s.failure != nil {
			return false
		}
		n, err := s.file.Write(chunk)
		if err == nil && n != len(chunk) {
			err = io.ErrShortWrite
		}
		if err != nil {
			s.failure = err
			return false
		}
		_, _ = s.digest.Write(chunk)
		s.bytes += uint64(n)
	}
	s.frameCount++
	if s.diagnostic != nil {
		s.diagnostic.stagedFrames, s.diagnostic.stagedBytes = s.frameCount, s.bytes
	}
	s.current = frame
	return true
}

func (s *graphSnapshotStage) receiveStaged() bool {
	if s.file == nil {
		return false
	}
	if s.index == s.frameCount {
		// The graph frame file ends here. Counted Origin rows still belong
		// to the hidden publication attempt, which closes the scratch before
		// selection. Legacy replay has no remaining borrower.
		s.failure = s.file.Close()
		s.file = nil
		s.raw = nil
		if s.failure == nil {
			if s.origins != nil {
				s.origins.replayed = true
			} else if s.complete != nil {
				s.failure = s.complete()
			}
		}
		if s.failure != nil && s.diagnostic != nil {
			s.diagnostic.cleanupFailed = true
		}
		return false
	}
	return s.readStagedFrame(s.file)
}

func (s *graphSnapshotStage) readStagedFrame(reader io.Reader) bool {
	s.current = nil
	var size [8]byte
	if _, s.failure = io.ReadFull(reader, size[:]); s.failure != nil {
		return false
	}
	length := binary.BigEndian.Uint64(size[:])
	if length > uint64(s.maxFrameBytes) || length > s.bytes {
		s.failure = snapshotProtocolError("invalid staged frame length")
		return false
	}
	sizeBytes := int(length)
	if cap(s.raw) < sizeBytes {
		// Unmarshal owns the decoded fields. Reuse the encoded frame
		// buffer without retaining the previous decoded payload.
		capacity := cap(s.raw) + min(cap(s.raw), s.maxFrameBytes-cap(s.raw))
		s.raw = make([]byte, 0, max(sizeBytes, capacity))
	}
	raw := s.raw[:sizeBytes]
	if _, s.failure = io.ReadFull(reader, raw); s.failure != nil {
		return false
	}
	var want [sha256.Size]byte
	if _, s.failure = io.ReadFull(reader, want[:]); s.failure != nil {
		return false
	}
	if sha256.Sum256(raw) != want {
		s.failure = snapshotProtocolError("staged frame digest mismatch")
		return false
	}
	if s.failure = checkSnapshotContext(s.ctx); s.failure != nil {
		return false
	}
	frame := new(pb.SnapshotResponse)
	if s.failure = proto.Unmarshal(raw, frame); s.failure != nil {
		return false
	}
	s.index++
	s.current = frame
	return true
}

// seal verifies the full canonical spool before the first live Begin. Files
// have no directory link and their only writer is this owner; the source never
// receives a handle. Per-frame digests additionally check each replay read.
func (s *graphSnapshotStage) seal() error {
	var read uint64
	readAttempted, readEOF := false, false
	defer func() {
		if s.diagnostic != nil {
			s.diagnostic.sealReadAttempted, s.diagnostic.sealReadEOF = readAttempted, readEOF
			s.diagnostic.sealReadBytes = read
		}
	}()
	if err := checkSnapshotContext(s.ctx); err != nil {
		return err
	}
	if s.failure != nil || s.file.Size() != s.bytes {
		return snapshotProtocolError("incomplete canonical spool")
	}
	if _, err := s.file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	verified := sha256.New()
	var buffer [64 << 10]byte
	for {
		if err := checkSnapshotContext(s.ctx); err != nil {
			return err
		}
		// This records the existing scratch Read call, not an OS-read probe.
		readAttempted = true
		n, err := s.file.Read(buffer[:])
		read += uint64(n)
		_, _ = verified.Write(buffer[:n])
		if errors.Is(err, io.EOF) {
			readEOF = true
			break
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrNoProgress
		}
	}
	if read != s.bytes || !equalSnapshotDigest(verified.Sum(nil), s.digest.Sum(nil)) {
		return snapshotProtocolError("canonical spool digest mismatch")
	}
	if _, err := s.file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if err := checkSnapshotContext(s.ctx); err != nil {
		return err
	}
	s.source, s.current, s.failure, s.digest = nil, nil, nil, nil
	s.replaying = true
	return nil
}

func equalSnapshotDigest(a, b []byte) bool {
	if len(a) != sha256.Size || len(b) != sha256.Size {
		return false
	}
	var mismatch byte
	for index := range a {
		mismatch |= a[index] ^ b[index]
	}
	return mismatch == 0
}

func (s *graphSnapshotStage) Msg() *pb.SnapshotResponse { return s.current }
func (s *graphSnapshotStage) Err() error                { return s.failure }

func (s *graphSnapshotStage) release() {
	s.source, s.current, s.digest, s.complete = nil, nil, nil, nil
	if s.file != nil {
		_ = s.file.Close() // The enclosing scratch owner retries/reports cleanup.
		s.file = nil
	}
	s.bytes, s.frameCount = 0, 0
	s.raw = nil
}
