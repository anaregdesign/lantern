package replication

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"hash"
	"io"
	"net/http"
	"strconv"
	"sync/atomic"

	"github.com/anaregdesign/lantern/core/storage/scratch"
	"github.com/anaregdesign/lantern/server/internal/historycoverage"
	"github.com/anaregdesign/lantern/server/internal/peerauth"
)

// AuthorSnapshotArtifactProcedure belongs to the authenticated workload mux.
const AuthorSnapshotArtifactProcedure = "/graph.v1.LanternNativeRecoveryService/FetchAuthorSnapshotArtifact"

const (
	authorSnapshotArtifactMediaType = "application/vnd.lantern.author-snapshot.v1+octet-stream"
	authorSnapshotArtifactIOBytes   = 32 << 10
)

var ErrAuthorSnapshotArtifactTransport = errors.New("invalid authored Snapshot artifact transport")
var ErrAuthorSnapshotArtifactBusy = errors.New("authored Snapshot artifact transfer already in progress")

// AuthorSnapshotArtifactPublication owns one pre-approved immutable artifact.
// Its handler serves only its exact certificate through the private mux.
type AuthorSnapshotArtifactPublication struct {
	approved *historycoverage.Verified
	scratch  *snapshotScratch
	file     *snapshotScratchFile
	size     int64
	active   atomic.Bool
	closed   atomic.Bool
}

// PrepareAuthorSnapshotArtifactPublication takes a bounded private copy of
// the exact artifact approved by the operator. Spool MaxDiskBytes bounds
// the artifact bytes. The copy reserves its rounded extent and the two
// existing scratch metadata charges. The supplied context owns the
// publication lifetime, and Close releases its exclusive spool slot.
func PrepareAuthorSnapshotArtifactPublication(ctx context.Context, approved *historycoverage.Verified, self peerauth.Member,
	source io.Reader, size int64, spool GraphSnapshotSpoolConfig, volume *scratch.VolumeBudget,
) (_ *AuthorSnapshotArtifactPublication, result error) {
	if !approvedAuthorArtifact(approved) || approved.Donor() != self || source == nil || size <= 0 || uint64(size) > spool.MaxDiskBytes {
		return nil, ErrAuthorSnapshotArtifactTransport
	}
	extent := ((uint64(size) + snapshotScratchBlockBytes - 1) / snapshotScratchBlockBytes) * snapshotScratchBlockBytes
	spool.MaxDiskBytes = extent + 2*snapshotScratchMetadataBytes
	spool.MaxFrameBytes = int(min(uint64(authorSnapshotArtifactIOBytes), spool.MaxDiskBytes))
	owned, err := openSnapshotScratch(ctx, spool, volume)
	if err != nil {
		return nil, err
	}
	defer func() {
		if result != nil {
			result = errors.Join(result, owned.Close())
		}
	}()
	file, err := owned.createForSize(uint64(size))
	if err != nil {
		return nil, err
	}
	digest := historycoverage.NewSnapshotArtifactDigest()
	limited := &io.LimitedReader{R: source, N: size}
	if _, err := io.CopyBuffer(io.MultiWriter(file, digest), limited, make([]byte, authorSnapshotArtifactIOBytes)); err != nil {
		return nil, err
	}
	if limited.N != 0 {
		return nil, io.ErrUnexpectedEOF
	}
	if err := requireAuthorArtifactEOF(source); err != nil {
		return nil, err
	}
	if !sameAuthorArtifactDigest(digest, approved.Cut().SnapshotDigest) {
		return nil, ErrAuthorSnapshotArtifactTransport
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &AuthorSnapshotArtifactPublication{approved: approved, scratch: owned, file: file, size: size}, nil
}

func approvedAuthorArtifact(approved *historycoverage.Verified) bool {
	return approved != nil && approved.Transition().PreviousEpoch != 0 &&
		approved.Cut().SnapshotDigest != ([sha256.Size]byte{})
}

func requireAuthorArtifactEOF(reader io.Reader) error {
	var extra [1]byte
	if _, err := io.ReadFull(reader, extra[:]); err != io.EOF {
		return errors.Join(ErrAuthorSnapshotArtifactTransport, err)
	}
	return nil
}

func sameAuthorArtifactDigest(digest hash.Hash, expected [sha256.Size]byte) bool {
	var actual [sha256.Size]byte
	digest.Sum(actual[:0])
	return actual == expected
}

func (p *AuthorSnapshotArtifactPublication) Close() error {
	if p == nil {
		return nil
	}
	p.closed.Store(true)
	return p.scratch.Close()
}

func (p *AuthorSnapshotArtifactPublication) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != AuthorSnapshotArtifactProcedure || r.URL.RawPath != "" || r.URL.RawQuery != "" || r.URL.ForceQuery {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
		return
	}
	ctx := r.Context()
	admission, ok := peerauth.AdmissionFromContext(ctx)
	if p == nil || p.closed.Load() || !ok {
		http.Error(w, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
		return
	}
	if _, err := p.approved.CheckAdmission(ctx, admission); err != nil {
		http.Error(w, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
		return
	}
	if r.Body == nil || r.ContentLength != sha256.Size || len(r.TransferEncoding) != 0 ||
		!singleAuthorArtifactHeader(r.Header, "Content-Type", authorSnapshotArtifactMediaType) ||
		len(r.Header.Values("Content-Encoding")) != 0 || len(r.Header.Values("Range")) != 0 {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}
	var selected [sha256.Size]byte
	if _, err := io.ReadFull(r.Body, selected[:]); err != nil || requireAuthorArtifactEOF(r.Body) != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}
	if selected != p.approved.Digest() {
		http.NotFound(w, r)
		return
	}
	if !p.active.CompareAndSwap(false, true) {
		http.Error(w, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
		return
	}
	defer p.active.Store(false)
	if _, err := p.approved.CheckAdmission(ctx, admission); err != nil {
		http.Error(w, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", authorSnapshotArtifactMediaType)
	w.Header().Set("Content-Length", strconv.FormatInt(p.size, 10))
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	buf := make([]byte, authorSnapshotArtifactIOBytes)
	reader := io.NewSectionReader(p.file, 0, p.size)
	for remaining := p.size; remaining != 0; {
		chunk := buf[:min(remaining, int64(len(buf)))]
		if _, err := io.ReadFull(reader, chunk); err != nil {
			return
		}
		if p.closed.Load() {
			return
		}
		if _, err := p.approved.CheckAdmission(ctx, admission); err != nil {
			return
		}
		if n, err := w.Write(chunk); err != nil || n != len(chunk) {
			return
		}
		remaining -= int64(len(chunk))
	}
}

func singleAuthorArtifactHeader(header http.Header, key, expected string) bool {
	values := header.Values(key)
	return len(values) == 1 && values[0] == expected
}

// AuthorSnapshotArtifactFetcher owns one authenticated receipt and its bounded
// body. Share it for all automated recovery requests of a serving runtime.
type AuthorSnapshotArtifactFetcher struct {
	transport *PeerTransport
	maxBytes  int64
	active    atomic.Bool
}

func NewAuthorSnapshotArtifactFetcher(transport *PeerTransport, maxBytes int64) (*AuthorSnapshotArtifactFetcher, error) {
	if transport == nil || transport.client == nil || transport.approvedOrigin == nil || maxBytes <= 0 {
		return nil, ErrAuthorSnapshotArtifactTransport
	}
	return &AuthorSnapshotArtifactFetcher{transport: transport, maxBytes: maxBytes}, nil
}

// Fetch exposes one verified workload response to the callback. It rejects
// responses larger than its bound before passing any body bytes. Consume must
// read the complete artifact and use CheckAuthorSnapshotArtifactAdmission
// immediately before any irreversible selection.
func (f *AuthorSnapshotArtifactFetcher) Fetch(ctx context.Context, approved *historycoverage.Verified,
	consume func(context.Context, io.Reader) error,
) (result error) {
	if f == nil || f.transport == nil || f.maxBytes <= 0 || !approvedAuthorArtifact(approved) || consume == nil {
		return ErrAuthorSnapshotArtifactTransport
	}
	if !f.active.CompareAndSwap(false, true) {
		return ErrAuthorSnapshotArtifactBusy
	}
	defer f.active.Store(false)
	baseURL, err := f.transport.BaseURL(approved.Donor().Origin)
	if err != nil {
		return err
	}
	ctx, client := snapshotRequestContext(ctx, f.transport.client, true)
	selected := approved.Digest()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+AuthorSnapshotArtifactProcedure, bytes.NewReader(selected[:]))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", authorSnapshotArtifactMediaType)
	request.Header.Set("Accept-Encoding", "identity")
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	body := &authorArtifactResponseReader{source: response.Body}
	defer func() { result = errors.Join(result, body.close()) }()
	admission, ok := peerauth.ResponseAdmission(response)
	if !ok || admission.Member() != approved.Donor() {
		return peerauth.ErrMembership
	}
	if _, err := approved.CheckAdmission(ctx, admission); err != nil {
		return err
	}
	if response.StatusCode != http.StatusOK || response.ContentLength <= 0 || response.ContentLength > f.maxBytes ||
		len(response.TransferEncoding) != 0 || len(response.Header.Values("Content-Encoding")) != 0 ||
		!singleAuthorArtifactHeader(response.Header, "Content-Type", authorSnapshotArtifactMediaType) {
		return ErrAuthorSnapshotArtifactTransport
	}
	authority := &authorArtifactResponseAuthority{approved: approved, admission: admission}
	authority.borrowed.Store(true)
	defer authority.borrowed.Store(false)
	ctx = context.WithValue(peerauth.WithResponseAdmission(ctx, admission), authorArtifactResponseKey{}, authority)
	body.ctx, body.authority = ctx, authority
	body.digest, body.remaining = historycoverage.NewSnapshotArtifactDigest(), response.ContentLength
	if err := consume(ctx, body); err != nil {
		return err
	}
	if !authority.sealed.Load() {
		return ErrAuthorSnapshotArtifactTransport
	}
	return nil
}

type authorArtifactResponseKey struct{}

type authorArtifactResponseAuthority struct {
	approved  *historycoverage.Verified
	admission *peerauth.Admission
	borrowed  atomic.Bool
	sealed    atomic.Bool
}

// CheckAuthorSnapshotArtifactAdmission binds a fully received artifact and the
// original response's live donor admission to the current selection attempt.
func CheckAuthorSnapshotArtifactAdmission(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	authority, _ := ctx.Value(authorArtifactResponseKey{}).(*authorArtifactResponseAuthority)
	if authority == nil || !authority.borrowed.Load() || !authority.sealed.Load() ||
		peerauth.OriginalResponseAdmission(ctx) != authority.admission {
		return ErrAuthorSnapshotArtifactTransport
	}
	_, err := authority.approved.CheckAdmission(ctx, authority.admission)
	return err
}

type authorArtifactResponseReader struct {
	ctx       context.Context
	source    io.ReadCloser
	authority *authorArtifactResponseAuthority
	digest    hash.Hash
	remaining int64
	final     error
}

func (r *authorArtifactResponseReader) close() error {
	if r.source == nil {
		return nil
	}
	err := r.source.Close()
	r.source = nil
	return err
}

func (r *authorArtifactResponseReader) Read(data []byte) (int, error) {
	if r.final != nil {
		return 0, r.final
	}
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	if !r.authority.borrowed.Load() {
		return 0, ErrAuthorSnapshotArtifactTransport
	}
	if len(data) == 0 {
		return 0, nil
	}
	data = data[:min(int64(len(data)), r.remaining)]
	n, err := r.source.Read(data)
	if err != nil && err != io.EOF {
		r.final = err
		return 0, err
	}
	_, _ = r.digest.Write(data[:n])
	r.remaining -= int64(n)
	if r.remaining != 0 {
		if err == io.EOF {
			r.final = io.ErrUnexpectedEOF
			return 0, r.final
		}
		return n, nil
	}
	if err == nil {
		if err := requireAuthorArtifactEOF(r.source); err != nil {
			r.final = err
			return 0, err
		}
	}
	if !sameAuthorArtifactDigest(r.digest, r.authority.approved.Cut().SnapshotDigest) {
		r.final = ErrAuthorSnapshotArtifactTransport
		return 0, r.final
	}
	if err := r.close(); err != nil {
		r.final = err
		return 0, err
	}
	if _, err := r.authority.approved.CheckAdmission(r.ctx, r.authority.admission); err != nil {
		r.final = err
		return 0, err
	}
	r.authority.sealed.Store(true)
	r.final = io.EOF
	return n, io.EOF
}
