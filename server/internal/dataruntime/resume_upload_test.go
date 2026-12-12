package dataruntime

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"math"
	"os"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"github.com/anaregdesign/lantern/server/internal/peerauth"
	"github.com/anaregdesign/lantern/server/internal/snapshotorigin"
)

func TestReceiveResumeUploadSealsExactRequestOwnedCursor(t *testing.T) {
	fixture := newSnapshotTailAdmissionFixture(t, 1)
	ctx, cancel := fixture.context(t, 0, 10*time.Second)
	anotherRequest, _ := fixture.context(t, 0, 10*time.Second)
	first, excluded, last := hlc.NodeID{1}, hlc.NodeID{3}, hlc.NodeID{5}
	raw := snapshotorigin.AppendGraphRow(nil, first, 7)
	raw = snapshotorigin.AppendGraphRow(raw, excluded, 12)
	raw = snapshotorigin.AppendGraphRow(raw, last, math.MaxUint64-1)
	header := resumeTestHeader(raw)
	header.Options.ExcludedGraphOrigin = excluded

	charge, _ := snapshotorigin.GraphStorageBytes(3)
	var released, used int
	limits := resumeTestLimits(t, func(bytes uint64) func() {
		if bytes != charge {
			t.Fatalf("scratch reservation = %d, want %d", bytes, charge)
		}
		if used != 0 {
			return nil
		}
		used++
		return func() { released++; used-- }
	})
	limits.MaxScratchBytes = charge
	frames := []ResumeUploadFrame{
		header,
		&ResumeUploadChunk{Start: 0, Rows: raw[:2*snapshotorigin.GraphRowBytes]},
		&ResumeUploadChunk{Start: 2, Rows: raw[2*snapshotorigin.GraphRowBytes:]},
		&ResumeUploadSeal{},
	}
	u, err := ReceiveResumeUpload(ctx, limits, resumeTestFrames(frames...))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = u.Close() }()
	if used != 1 || released != 0 || u.Options() != header.Options {
		t.Fatalf("upload custody after Seal = used %d, released %d, options %+v", used, released, u.Options())
	}
	if next, err := u.Next(anotherRequest, first); next != 0 || connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("same peer with new admission claimed upload: %d, %v", next, err)
	}
	derived, stop := context.WithCancel(ctx)
	defer stop()
	want := []ResumePosition{{Origin: first, Next: 8}, {Origin: excluded, Next: math.MaxUint64}, {Origin: last, Next: math.MaxUint64}}
	for range 2 {
		var got []ResumePosition
		for row, err := range u.Rows(derived) {
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, row)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("replayed Origin positions = %v, want %v", got, want)
		}
	}
	for _, row := range append(want, ResumePosition{Origin: hlc.NodeID{4}, Next: 1}) {
		if next, err := u.Next(ctx, row.Origin); err != nil || next != row.Next {
			t.Fatalf("Origin %x next = %d, %v; want %d", row.Origin, next, err, row.Next)
		}
	}
	framesRead := 0
	if second, err := ReceiveResumeUpload(anotherRequest, limits, func() (ResumeUploadFrame, error) {
		framesRead++
		if framesRead != 1 {
			t.Fatal("pressure read the body")
		}
		return frames[0], nil
	}); second != nil || connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatalf("upload under aggregate pressure = %v, %v", second, err)
	}
	if used != 1 || released != 0 || framesRead != 1 {
		t.Fatalf("refused request changed the admitted owner: %d/%d/%d", used, released, framesRead)
	}
	cancel()
	if _, err := u.Next(ctx, first); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled retained read = %v", err)
	}
	if err := u.Close(); err != nil {
		t.Fatal(err)
	}
	if err := u.Close(); err != nil || released != 1 || used != 0 {
		t.Fatalf("close after cancellation = %v, used %d, released %d", err, used, released)
	}
	if err := u.Check(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled request after spool release = %v", err)
	}
	retry, err := ReceiveResumeUpload(anotherRequest, limits, resumeTestFrames(frames...))
	if err != nil {
		t.Fatal(err)
	}
	if err := retry.Close(); err != nil || released != 2 || used != 0 {
		t.Fatalf("close after retry = %v, used %d, released %d", err, used, released)
	}
	if err := retry.checkRequestOwner(anotherRequest); err != nil {
		t.Fatalf("original owner after spool release = %v", err)
	}
	differentAdmission, _ := fixture.context(t, 0, 10*time.Second)
	if err := retry.checkRequestOwner(differentAdmission); !errors.Is(err, peerauth.ErrMembership) {
		t.Fatalf("different admission after spool release = %v", err)
	}
	requireNoResumeScratch(t, limits.ScratchDirectory)
}

func TestReceiveResumeUploadRejectsMalformedOrUnownedInput(t *testing.T) {
	fixture := newSnapshotTailAdmissionFixture(t, 1)
	ctx, _ := fixture.context(t, 0, 10*time.Second)
	unsigned, stop := context.WithTimeout(t.Context(), time.Second)
	defer stop()
	first, last := hlc.NodeID{2}, hlc.NodeID{4}
	raw := snapshotorigin.AppendGraphRow(snapshotorigin.AppendGraphRow(nil, first, 5), last, 9)
	const rowBytes = snapshotorigin.GraphRowBytes
	seal := &ResumeUploadSeal{}
	header := resumeTestHeader(raw)
	badWidth, badDigest, badCount, tooLarge, badNamespace, missingExcluded := *header, *header, *header, *header, *header, *header
	badWidth.OriginSHA256 = []byte{1}
	badDigest.OriginSHA256 = make([]byte, sha256.Size)
	badCount.OriginCount++
	tooLarge.OriginCount = math.MaxUint64
	badNamespace.Options.NamespaceFormat = "foreign"
	missingExcluded.Options.ExcludedGraphOrigin = hlc.NodeID{7}
	chunk := &ResumeUploadChunk{Rows: raw}
	reverse := snapshotorigin.AppendGraphRow(snapshotorigin.AppendGraphRow(nil, last, 9), first, 5)
	duplicate := snapshotorigin.AppendGraphRow(snapshotorigin.AppendGraphRow(nil, first, 5), first, 9)
	exhausted := snapshotorigin.AppendGraphRow(nil, first, math.MaxUint64)
	for _, test := range []struct {
		name     string
		frames   []ResumeUploadFrame
		adjust   func(*ResumeUploadLimits)
		unsigned bool
		code     connect.Code
		reserved bool
		reads    int
	}{
		{name: "unsigned", unsigned: true, code: connect.CodeUnavailable},
		{name: "nil header", frames: []ResumeUploadFrame{(*ResumeUploadHeader)(nil)}, code: connect.CodeInvalidArgument, reads: 1},
		{name: "wrong first frame", frames: []ResumeUploadFrame{chunk}, code: connect.CodeInvalidArgument, reads: 1},
		{name: "digest width", frames: []ResumeUploadFrame{&badWidth}, code: connect.CodeInvalidArgument, reads: 1},
		{name: "wrong namespace", frames: []ResumeUploadFrame{&badNamespace}, code: connect.CodeInvalidArgument, reads: 1},
		{name: "Receipt capability missing", frames: []ResumeUploadFrame{header}, adjust: func(l *ResumeUploadLimits) { l.RequireReceiptEnvelopes = true }, code: connect.CodeInvalidArgument, reads: 1},
		{name: "fixed count overflow", frames: []ResumeUploadFrame{&tooLarge}, code: connect.CodeResourceExhausted, reads: 1},
		{name: "legal count exceeds scratch", frames: []ResumeUploadFrame{header}, adjust: func(l *ResumeUploadLimits) { l.MaxScratchBytes = 1 }, code: connect.CodeResourceExhausted, reads: 1},
		{name: "repeat header", frames: []ResumeUploadFrame{header, header}, code: connect.CodeInvalidArgument, reserved: true},
		{name: "noncontiguous rows", frames: []ResumeUploadFrame{header, &ResumeUploadChunk{Start: 1, Rows: raw[:rowBytes]}}, code: connect.CodeInvalidArgument, reserved: true},
		{name: "oversized chunk", frames: []ResumeUploadFrame{header, chunk}, adjust: func(l *ResumeUploadLimits) { l.MaxChunkBytes = rowBytes }, code: connect.CodeInvalidArgument, reserved: true},
		{name: "unaligned chunk", frames: []ResumeUploadFrame{header, &ResumeUploadChunk{Rows: raw[:rowBytes+1]}}, code: connect.CodeInvalidArgument, reserved: true},
		{name: "nil chunk", frames: []ResumeUploadFrame{header, (*ResumeUploadChunk)(nil)}, code: connect.CodeInvalidArgument, reserved: true},
		{name: "empty chunk", frames: []ResumeUploadFrame{header, &ResumeUploadChunk{}}, code: connect.CodeInvalidArgument, reserved: true},
		{name: "out of order", frames: []ResumeUploadFrame{resumeTestHeader(reverse), &ResumeUploadChunk{Rows: reverse}}, code: connect.CodeInvalidArgument, reserved: true},
		{name: "duplicate across chunks", frames: []ResumeUploadFrame{resumeTestHeader(duplicate), &ResumeUploadChunk{Rows: duplicate[:rowBytes]}, &ResumeUploadChunk{Start: 1, Rows: duplicate[rowBytes:]}}, code: connect.CodeInvalidArgument, reserved: true},
		{name: "sequence exhaustion", frames: []ResumeUploadFrame{resumeTestHeader(exhausted), &ResumeUploadChunk{Rows: exhausted}}, code: connect.CodeInvalidArgument, reserved: true},
		{name: "digest mismatch", frames: []ResumeUploadFrame{&badDigest, chunk, seal}, code: connect.CodeInvalidArgument, reserved: true},
		{name: "row count mismatch", frames: []ResumeUploadFrame{&badCount, chunk, seal}, code: connect.CodeInvalidArgument, reserved: true},
		{name: "physical EOF without seal", frames: []ResumeUploadFrame{header, chunk}, code: connect.CodeInvalidArgument, reserved: true},
		{name: "nil seal", frames: []ResumeUploadFrame{header, chunk, (*ResumeUploadSeal)(nil)}, code: connect.CodeInvalidArgument, reserved: true},
		{name: "late chunk", frames: []ResumeUploadFrame{header, chunk, seal, chunk}, code: connect.CodeInvalidArgument, reserved: true},
		{name: "late seal", frames: []ResumeUploadFrame{header, chunk, seal, seal}, code: connect.CodeInvalidArgument, reserved: true},
		{name: "excluded Origin missing", frames: []ResumeUploadFrame{&missingExcluded, chunk, seal}, code: connect.CodeInvalidArgument, reserved: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var opens, releases, calls int
			limits := resumeTestLimits(t, func(uint64) func() {
				opens++
				return func() { releases++ }
			})
			if test.adjust != nil {
				test.adjust(&limits)
			}
			request := ctx
			if test.unsigned {
				request = unsigned
			}
			next := resumeTestFrames(test.frames...)
			upload, err := ReceiveResumeUpload(request, limits, func() (ResumeUploadFrame, error) {
				calls++
				return next()
			})
			if upload != nil || connect.CodeOf(err) != test.code {
				t.Fatalf("rejected upload = %v, %v; want %v", upload, err, test.code)
			}
			wantCredits := 0
			if test.reserved {
				wantCredits = 1
			}
			if opens != wantCredits || releases != wantCredits {
				t.Fatalf("incorrect scratch custody: opens %d, releases %d, want %d", opens, releases, wantCredits)
			}
			if !test.reserved && calls != test.reads {
				t.Fatalf("read %d frames before refusal, want %d", calls, test.reads)
			}
			requireNoResumeScratch(t, limits.ScratchDirectory)
		})
	}
}

func TestReceiveResumeUploadCancellationAndEmptyFrontier(t *testing.T) {
	fixture := newSnapshotTailAdmissionFixture(t, 1)
	ctx, _ := fixture.context(t, 0, 10*time.Second)
	for _, test := range []struct {
		name string
		code connect.Code
	}{
		{name: "request canceled after writing a row", code: connect.CodeCanceled},
		{name: "incomplete transport frame", code: connect.CodeInvalidArgument},
		{name: "transport deadline", code: connect.CodeDeadlineExceeded},
	} {
		t.Run(test.name, func(t *testing.T) {
			request, cancel := context.WithCancel(ctx)
			defer cancel()
			first := hlc.NodeID{1}
			raw := snapshotorigin.AppendGraphRow(nil, first, 1)
			var releases, received int
			limits := resumeTestLimits(t, func(uint64) func() { return func() { releases++ } })
			upload, err := ReceiveResumeUpload(request, limits, func() (ResumeUploadFrame, error) {
				received++
				switch received {
				case 1:
					return resumeTestHeader(raw), nil
				case 2:
					return &ResumeUploadChunk{Rows: raw}, nil
				}
				switch test.code {
				case connect.CodeCanceled:
					cancel()
					return &ResumeUploadSeal{}, nil
				case connect.CodeInvalidArgument:
					return nil, io.ErrUnexpectedEOF
				default:
					return nil, context.DeadlineExceeded
				}
			})
			if upload != nil || connect.CodeOf(err) != test.code || releases != 1 || received != 3 {
				t.Fatalf("interrupted upload = %v, %v; released %d, received %d", upload, err, releases, received)
			}
			requireNoResumeScratch(t, limits.ScratchDirectory)
		})
	}
	header := resumeTestHeader(nil)
	header.Options.AcceptReceiptEnvelopes = true
	var opens, releases int
	limits := resumeTestLimits(t, func(size uint64) func() {
		if size != 0 {
			t.Fatalf("empty upload reserved %d file bytes", size)
		}
		opens++
		return func() { releases++ }
	})
	limits.MaxScratchBytes = 0
	limits.RequireReceiptEnvelopes = true
	upload, err := ReceiveResumeUpload(ctx, limits, resumeTestFrames(header, &ResumeUploadSeal{}))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = upload.Close() }()
	if opens != 1 || releases != 0 {
		t.Fatalf("empty frontier acquired no slot: opens %d, releases %d", opens, releases)
	}
	for row, err := range upload.Rows(ctx) {
		t.Fatalf("unexpected row in empty Resume frontier: %v, %v", row, err)
	}
	if next, err := upload.Next(ctx, hlc.NodeID{1}); next != 1 || err != nil {
		t.Fatalf("empty Resume cursor wanted %d, %v", next, err)
	}
}

func TestReceiveResumeUploadRechecksMembershipAtSeal(t *testing.T) {
	fixture := newSnapshotTailAdmissionFixture(t, 2)
	ctx, _ := fixture.context(t, 0, 10*time.Second)
	first := hlc.NodeID{1}
	raw := snapshotorigin.AppendGraphRow(nil, first, 1)
	var released, received int
	limits := resumeTestLimits(t, func(uint64) func() { return func() { released++ } })
	read := resumeTestFrames(resumeTestHeader(raw), &ResumeUploadChunk{Rows: raw}, &ResumeUploadSeal{})
	upload, err := ReceiveResumeUpload(ctx, limits, func() (ResumeUploadFrame, error) {
		received++
		if received == 4 {
			fixture.manifest.Version++
			fixture.manifest.CohortRevision++
			fixture.manifest.Members = fixture.manifest.Members[1:]
			signed, err := peerauth.SignManifest(fixture.manifest, fixture.key)
			if err != nil {
				t.Fatal(err)
			}
			if err := fixture.store.Apply(signed); err != nil {
				t.Fatal(err)
			}
		}
		return read()
	})
	if upload != nil || connect.CodeOf(err) != connect.CodeUnavailable || received != 4 || released != 1 {
		t.Fatalf("revoked Resume upload = %v, %v; read %d, released %d", upload, err, received, released)
	}
	requireNoResumeScratch(t, limits.ScratchDirectory)
}

func resumeTestHeader(rows []byte) *ResumeUploadHeader {
	digest := sha256.Sum256(rows)
	return &ResumeUploadHeader{
		Options: ResumeUploadOptions{
			NamespaceFormat: keyspace.Version, AcceptGraphMutations: true,
		},
		OriginCount: uint64(len(rows) / snapshotorigin.GraphRowBytes), OriginSHA256: digest[:],
	}
}

func resumeTestLimits(t *testing.T, reserve func(uint64) func()) ResumeUploadLimits {
	t.Helper()
	return ResumeUploadLimits{
		NamespaceFormat:   keyspace.Version,
		ScratchDirectory:  t.TempDir(),
		MaxScratchBytes:   4096,
		MaxChunkBytes:     512,
		TryReserveScratch: reserve,
	}
}

func resumeTestFrames(frames ...ResumeUploadFrame) func() (ResumeUploadFrame, error) {
	return func() (ResumeUploadFrame, error) {
		if len(frames) == 0 {
			return nil, io.EOF
		}
		item := frames[0]
		frames = frames[1:]
		return item, nil
	}
}

func requireNoResumeScratch(t *testing.T, dir string) {
	t.Helper()
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("upload scratch remains: %v, %v", entries, err)
	}
}
