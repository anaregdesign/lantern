package dataruntime

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"io"
	"iter"
	"math"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/server/internal/peerauth"
	"github.com/anaregdesign/lantern/server/internal/rpcwire"
	"github.com/anaregdesign/lantern/server/internal/snapshotorigin"
)

// ResumeUploadFrame is the typed input to an ordinary portable Resume upload.
// The protocol adapter must reject unknown fields before constructing a frame.
type ResumeUploadFrame interface{ resumeUploadFrame() }

type ResumeUploadOptions struct {
	NamespaceFormat        string
	AcceptGraphMutations   bool
	AcceptReceiptEnvelopes bool
	// ExcludedGraphOrigin is a subscriber-requested GraphOnly self exclusion.
	// A workload Member.ID by itself says nothing about a graph Origin.
	ExcludedGraphOrigin hlc.NodeID
}

type ResumeUploadHeader struct {
	Options      ResumeUploadOptions
	OriginCount  uint64
	OriginSHA256 []byte
}

func (*ResumeUploadHeader) resumeUploadFrame() {}

type ResumeUploadChunk struct {
	Start uint64
	Rows  []byte
}

func (*ResumeUploadChunk) resumeUploadFrame() {}

type ResumeUploadSeal struct{}

func (*ResumeUploadSeal) resumeUploadFrame() {}

// ResumeUploadLimits belong to the native request owner. TryReserveScratch
// must acquire one upload slot even for an empty frontier, charging the exact
// scratch file bytes until its returned release runs. Nil means pressure.
type ResumeUploadLimits struct {
	NamespaceFormat         string
	RequireReceiptEnvelopes bool
	ScratchDirectory        string
	MaxScratchBytes         uint64
	MaxChunkBytes           int
	TryReserveScratch       func(bytes uint64) (release func())
}

// StagedResumeUpload owns the sealed cursor within the original signed
// request. The caller closes it after its final reader. Point/ordered reads
// may be repeated outside subscription and log locks.
type StagedResumeUpload struct {
	request   context.Context
	admission *peerauth.Admission
	options   ResumeUploadOptions
	spool     *snapshotorigin.Spool
	release   func()
}

type ResumePosition struct {
	Origin hlc.NodeID
	Next   uint64
}

// ReceiveResumeUpload gives custody to the caller only after the terminal
// seal, request EOF and current authority have all been verified. The reader
// borrows request I/O with its original transport interruption and deadline.
func ReceiveResumeUpload(ctx context.Context, limits ResumeUploadLimits, receive func() (ResumeUploadFrame, error)) (_ *StagedResumeUpload, resultErr error) {
	admission, _ := peerauth.AdmissionFromContext(ctx)
	if err := checkResumeUploadRequest(ctx, admission); err != nil {
		return nil, err
	}
	if limits.NamespaceFormat == "" || limits.ScratchDirectory == "" ||
		limits.MaxChunkBytes < snapshotorigin.GraphRowBytes || limits.TryReserveScratch == nil || receive == nil {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("native Resume upload unavailable"))
	}
	read := func() (ResumeUploadFrame, error) {
		if err := checkResumeUploadRequest(ctx, admission); err != nil {
			return nil, err
		}
		frame, err := receive()
		if authErr := checkResumeUploadRequest(ctx, admission); authErr != nil {
			return nil, authErr
		}
		return frame, err
	}
	frame, err := read()
	if err != nil {
		return nil, resumeUploadReceiveError(err)
	}
	header, ok := frame.(*ResumeUploadHeader)
	if !ok || header == nil || len(header.OriginSHA256) != sha256.Size || header.Options.NamespaceFormat != limits.NamespaceFormat {
		return nil, invalidResumeUpload("invalid Resume header")
	}
	options, count, digest := header.Options, header.OriginCount, [sha256.Size]byte(header.OriginSHA256)
	if limits.RequireReceiptEnvelopes && (!options.AcceptReceiptEnvelopes || options.ExcludedGraphOrigin != (hlc.NodeID{})) {
		return nil, invalidResumeUpload("invalid Receipt Resume options")
	}
	size, ok := snapshotorigin.GraphStorageBytes(count)
	if !ok || size > limits.MaxScratchBytes {
		return nil, resumeUploadPressure()
	}
	release := limits.TryReserveScratch(size)
	if err := checkResumeUploadRequest(ctx, admission); err != nil {
		if release != nil {
			release()
		}
		return nil, err
	}
	if release == nil {
		return nil, resumeUploadPressure()
	}
	upload := &StagedResumeUpload{request: ctx, admission: admission, options: options, release: release}
	ready := false
	defer func() {
		if !ready {
			if err := upload.Close(); err != nil {
				resultErr = errors.Join(resultErr, err)
			}
		}
	}()
	upload.spool, err = snapshotorigin.NewEphemeralGraphSpool(limits.ScratchDirectory, originRecoveryScratchPrefix, count, digest[:])
	if err != nil {
		return nil, graphReadError(err)
	}
	if err := receiveResumeUploadRows(ctx, upload.spool, limits.MaxChunkBytes, read); err != nil {
		return nil, err
	}
	if id := upload.options.ExcludedGraphOrigin; id != (hlc.NodeID{}) {
		_, found, err := upload.spool.Point(ctx, id)
		if err != nil {
			return nil, resumeUploadScratchReadError(err)
		}
		if !found {
			return nil, invalidResumeUpload("excluded GraphOnly Origin is missing from the Resume frontier")
		}
	}
	if err := upload.Check(ctx); err != nil {
		return nil, err
	}
	ready = true
	return upload, nil
}

func receiveResumeUploadRows(ctx context.Context, spool *snapshotorigin.Spool, maxChunkBytes int, read func() (ResumeUploadFrame, error)) error {
	for {
		frame, err := read()
		if err != nil {
			return resumeUploadReceiveError(err)
		}
		switch item := frame.(type) {
		case *ResumeUploadChunk:
			if item == nil || !validResumeUploadChunk(item.Rows, maxChunkBytes) {
				return invalidResumeUpload("invalid Resume Origin chunk")
			}
			if err := spool.Append(ctx, item.Start, item.Rows); err != nil {
				return resumeUploadSectionError(err)
			}
		case *ResumeUploadSeal:
			if item == nil {
				return invalidResumeUpload("missing Resume seal")
			}
			if err := spool.Seal(ctx); err != nil {
				return resumeUploadSectionError(err)
			}
			// A valid end is EOF after the seal, including an empty upload.
			trailer, err := read()
			if errors.Is(err, io.EOF) && trailer == nil {
				return nil
			}
			if err != nil && !errors.Is(err, io.EOF) {
				return resumeUploadReceiveError(err)
			}
			return invalidResumeUpload("trailing Resume frame")
		default:
			return invalidResumeUpload("unexpected Resume frame")
		}
	}
}

func validResumeUploadChunk(rows []byte, maxBytes int) bool {
	const stride = snapshotorigin.GraphRowBytes
	if len(rows) == 0 || len(rows) > maxBytes || len(rows)%stride != 0 {
		return false
	}
	for start := 0; start < len(rows); start += stride {
		if binary.BigEndian.Uint64(rows[start+len(hlc.NodeID{}):start+stride]) == math.MaxUint64 {
			return false
		}
	}
	return true
}

// Check revalidates the original request. A new admission, even for the same
// workload, cannot claim this upload.
func (u *StagedResumeUpload) Check(ctx context.Context) error {
	if u.spool != nil {
		return u.checkRequestOwner(ctx)
	}
	if err := ctx.Err(); err != nil {
		return rpcwire.ContextError(err)
	}
	return connect.NewError(connect.CodeUnavailable, errors.New("resume upload has been released"))
}

// checkRequestOwner also applies after delivery has released the spool and
// kept only the ahead position proved for this request.
func (u *StagedResumeUpload) checkRequestOwner(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return rpcwire.ContextError(err)
	}
	if admitted, _ := peerauth.AdmissionFromContext(ctx); admitted != u.admission {
		return connect.NewError(connect.CodeUnavailable, peerauth.ErrMembership)
	}
	if err := u.request.Err(); err != nil {
		return rpcwire.ContextError(err)
	}
	return checkResumeUploadRequest(ctx, u.admission)
}

func (u *StagedResumeUpload) Options() ResumeUploadOptions { return u.options }

func (u *StagedResumeUpload) Next(ctx context.Context, id hlc.NodeID) (uint64, error) {
	if err := u.Check(ctx); err != nil {
		return 0, err
	}
	row, found, err := u.spool.Point(ctx, id)
	if err != nil {
		return 0, resumeUploadScratchReadError(err)
	}
	if !found {
		return 1, nil
	}
	return u.next(row), nil
}

func (u *StagedResumeUpload) Rows(ctx context.Context) iter.Seq2[ResumePosition, error] {
	return func(yield func(ResumePosition, error) bool) {
		if err := u.Check(ctx); err != nil {
			yield(ResumePosition{}, err)
			return
		}
		for row, err := range u.spool.Rows(ctx) {
			if requestErr := u.request.Err(); requestErr != nil {
				yield(ResumePosition{}, rpcwire.ContextError(requestErr))
				return
			}
			if err != nil {
				yield(ResumePosition{}, resumeUploadScratchReadError(err))
				return
			}
			if !yield(ResumePosition{Origin: row.Origin, Next: u.next(row)}, nil) {
				return
			}
		}
	}
}

func (u *StagedResumeUpload) next(row snapshotorigin.Row) uint64 {
	if row.Origin == u.options.ExcludedGraphOrigin {
		return math.MaxUint64
	}
	// The upload admitted only advanceable last sequences.
	return row.LastSeq + 1
}

func (u *StagedResumeUpload) Close() error {
	var err error
	if u.spool != nil {
		err = u.spool.Close()
		u.spool = nil
	}
	if u.release != nil {
		u.release()
		u.release = nil
	}
	return err
}

func checkResumeUploadRequest(ctx context.Context, admission *peerauth.Admission) error {
	if err := ctx.Err(); err != nil {
		return rpcwire.ContextError(err)
	}
	if _, bounded := ctx.Deadline(); admission == nil || !bounded {
		return connect.NewError(connect.CodeUnavailable, peerauth.ErrMembership)
	}
	if err := admission.Check(ctx); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return rpcwire.ContextError(ctxErr)
		}
		return connect.NewError(connect.CodeUnavailable, peerauth.ErrMembership)
	}
	return nil
}

func resumeUploadReceiveError(err error) error {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return invalidResumeUpload("incomplete Resume upload")
	}
	err = rpcwire.ContextError(err)
	var status *connect.Error
	if errors.As(err, &status) {
		return err
	}
	return connect.NewError(connect.CodeUnavailable, errors.New("resume upload transport unavailable"))
}

func resumeUploadSectionError(err error) error {
	if errors.Is(err, snapshotorigin.ErrInvalid) {
		return invalidResumeUpload("Resume Origin section does not match its header")
	}
	return graphReadError(err)
}

func resumeUploadScratchReadError(err error) error {
	if errors.Is(err, snapshotorigin.ErrInvalid) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return connect.NewError(connect.CodeDataLoss, errors.New("invalid staged Resume Origin scratch"))
	}
	return graphReadError(err)
}

func invalidResumeUpload(message string) error {
	return connect.NewError(connect.CodeInvalidArgument, errors.New(message))
}

func resumeUploadPressure() error {
	return connect.NewError(connect.CodeResourceExhausted, errors.New("native Resume scratch capacity exhausted"))
}
