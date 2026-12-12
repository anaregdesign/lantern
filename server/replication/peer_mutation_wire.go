package replication

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"mime"
	"net/http"
	"sync"
	"sync/atomic"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/server/internal/peerauth"
)

// Connect reads the whole envelope before calling the codec. The shared
// wire budget covers those payloads and their maximum decompressed lengths.
// Terminal status has its own capacity so blocked data cannot suppress it.
type peerMutationWireBudget struct {
	mu                 sync.Mutex
	limit              uint64
	used, terminalUsed uint64
	refused            uint64
}

func newPeerMutationWireBudget(frameBytes int) *peerMutationWireBudget {
	if frameBytes == 0 {
		return nil
	}
	return &peerMutationWireBudget{limit: 2 * uint64(max(frameBytes, 512))}
}

type peerMutationWireReceive struct {
	client     connect.HTTPClient
	budget     *peerMutationWireBudget
	frameBytes uint64
	started    atomic.Bool
	admission  atomic.Pointer[peerauth.Admission]
	charge     uint64
	terminal   bool
}

func (r *peerMutationWireReceive) Do(req *http.Request) (*http.Response, error) {
	if !r.started.CompareAndSwap(false, true) {
		return nil, errors.New("peer mutation response cannot be reused")
	}
	response, err := r.client.Do(req)
	if err != nil || response.StatusCode != http.StatusOK {
		return response, err
	}
	// Capture once while the body is still owned by the workload transport.
	// Neither decode nor application can extend this response's admission.
	if admission, ok := peerauth.ResponseAdmission(response); ok {
		r.admission.Store(admission)
	}
	if r.budget == nil {
		return response, nil
	}
	mediaType, _, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if err == nil && mediaType == "application/connect+proto" {
		response.Body = &peerMutationWireBody{ReadCloser: response.Body, receive: r}
	}
	return response, nil
}

func (r *peerMutationWireReceive) applicationContext(ctx context.Context) context.Context {
	if r == nil {
		return peerauth.WithResponseAdmission(ctx, nil)
	}
	return peerauth.WithResponseAdmission(ctx, r.admission.Load())
}

func (r *peerMutationWireReceive) reserve(size uint64, compressed, terminal bool) error {
	if size > r.frameBytes {
		return connect.NewError(connect.CodeResourceExhausted, errors.New("peer mutation exceeds the configured frame limit"))
	}
	charge := max(size, 512)
	if compressed {
		charge += max(r.frameBytes, 512)
	}
	b := r.budget
	b.mu.Lock()
	defer b.mu.Unlock()
	used := &b.used
	if terminal {
		used = &b.terminalUsed
	}
	if charge > b.limit-*used {
		b.refused++
		return connect.NewError(connect.CodeResourceExhausted, errPeerMutationReceiveCapacity)
	}
	*used += charge
	r.charge, r.terminal = charge, terminal
	return nil
}

// MutationWireReceiveSample reports active Connect payload credits and
// refusals due to aggregate capacity, independently of protobuf decoding.
func (t *PeerTransport) MutationWireReceiveSample() (dataBytes, terminalBytes, refused uint64) {
	if t == nil || t.mutationWire == nil {
		return 0, 0, 0
	}
	b := t.mutationWire
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.used, b.terminalUsed, b.refused
}

// The stream releases these bytes after Connect returns from Receive. The
// decoded frame keeps a separate lease through Apply.
func (r *peerMutationWireReceive) release() {
	if r == nil || r.charge == 0 {
		return
	}
	b := r.budget
	b.mu.Lock()
	defer b.mu.Unlock()
	if r.terminal {
		b.terminalUsed -= r.charge
	} else {
		b.used -= r.charge
	}
	r.charge = 0
}

type peerMutationWireBody struct {
	io.ReadCloser
	receive   *peerMutationWireReceive
	remaining uint64
	header    [5]byte
	prefix    []byte
	terminal  bool
	readErr   error
}

func (b *peerMutationWireBody) Read(output []byte) (int, error) {
	if len(output) == 0 {
		return 0, nil
	}
	if len(b.prefix) != 0 {
		n := copy(output, b.prefix)
		b.prefix = b.prefix[n:]
		return n, nil
	}
	if b.remaining != 0 {
		n, err := b.ReadCloser.Read(output[:min(uint64(len(output)), b.remaining)])
		b.remaining -= uint64(n)
		return n, err
	}
	if b.readErr != nil {
		return 0, b.readErr
	}
	if b.terminal {
		// One stray byte is enough for Connect to report a corrupt stream.
		b.readErr = io.EOF
		return b.ReadCloser.Read(output[:1])
	}
	n, err := io.ReadFull(b.ReadCloser, b.header[:])
	if err != nil {
		b.readErr = err
		return copy(output, b.header[:n]), err
	}
	size := uint64(binary.BigEndian.Uint32(b.header[1:]))
	const compressed = 1
	b.terminal = b.header[0]&^compressed != 0
	if err := b.receive.reserve(size, b.header[0]&compressed != 0, b.terminal); err != nil {
		b.readErr = err
		return 0, err
	}
	n = copy(output, b.header[:])
	b.prefix, b.remaining = b.header[n:], size
	return n, nil
}
