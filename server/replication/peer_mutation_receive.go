package replication

import (
	"context"
	"errors"
	"io"
	"math"
	"sync"

	"connectrpc.com/connect"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/peerauth"
	"github.com/anaregdesign/lantern/server/internal/protoschema"
	"github.com/anaregdesign/lantern/server/internal/rpcwire"
	"google.golang.org/protobuf/proto"
)

var errPeerMutationReceiveCapacity = errors.New("active peer mutation receive capacity exhausted")

// peerMutationReceiveBudget covers decoded frames and their synchronous
// consumers. Connect owns the raw and decompressed bytes before codec entry.
type peerMutationReceiveBudget struct {
	mu           sync.Mutex
	limit        int64
	regularBytes int64
	regularCount int
	denseBytes   int64
	refused      uint64
}

func newPeerMutationReceiveBudget(frameBytes int) *peerMutationReceiveBudget {
	if frameBytes == 0 {
		return nil
	}
	limit, ok := protoschema.CheckedBinaryDecodeCharge(&pb.SubscribeWithResumeResponse{}, uint64(frameBytes), 0)
	if !ok {
		// The configured wire limit can exceed a representable byte-only
		// charge. Every actual frame must still yield a checked charge.
		limit = math.MaxInt64
	}
	return &peerMutationReceiveBudget{limit: limit}
}

func (b *peerMutationReceiveBudget) reserve(charge int64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if charge > b.limit {
		// Leave one slot for a dense frame even when regular frames keep
		// the receiver busy. Dense frames still compete for a single slot.
		if b.denseBytes != 0 {
			b.refused++
			return false
		}
		b.denseBytes = charge
		return true
	}
	if b.regularCount == peerauth.MaxMembers-1 || charge > b.limit-b.regularBytes {
		b.refused++
		return false
	}
	b.regularBytes += charge
	b.regularCount++
	return true
}

func (b *peerMutationReceiveBudget) release(charge int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if charge > b.limit {
		b.denseBytes = 0
		return
	}
	b.regularBytes -= charge
	b.regularCount--
}

// MutationReceiveSample observes the shared decoded-frame budget for ordinary
// and counted Subscribe. Refused counts only denials by that budget. An absent
// or uncapped transport reports zero.
func (t *PeerTransport) MutationReceiveSample() (regularBytes int64, regularFrames int, denseBytes int64, refused uint64) {
	if t == nil || t.activeMutationFrames == nil {
		return 0, 0, 0, 0
	}
	budget := t.activeMutationFrames
	budget.mu.Lock()
	defer budget.mu.Unlock()
	return budget.regularBytes, budget.regularCount, budget.denseBytes, budget.refused
}

// A codec belongs to one mutation Subscribe stream. Connect serializes its
// Receive calls. Marshal is stateless even with the duplex upload.
type peerMutationCodec struct {
	budget *peerMutationReceiveBudget
	charge int64
}

func (c *peerMutationCodec) Name() string   { return "proto" }
func (c *peerMutationCodec) IsBinary() bool { return true }

func (c *peerMutationCodec) Marshal(value any) ([]byte, error) {
	return c.MarshalAppend(nil, value)
}

func (c *peerMutationCodec) MarshalAppend(dst []byte, value any) ([]byte, error) {
	message, ok := value.(proto.Message)
	if !ok {
		return nil, errors.New("peer mutation stream requires a protobuf message")
	}
	return proto.MarshalOptions{}.MarshalAppend(dst, message)
}

func (c *peerMutationCodec) Unmarshal(raw []byte, value any) error {
	message, ok := value.(*pb.SubscribeWithResumeResponse)
	if !ok {
		return errors.New("peer mutation stream requires a full mutation response")
	}
	charge, err := protoschema.CheckedBinaryWireDecodeCharge(raw, message)
	if err != nil {
		return err
	}
	if !c.budget.reserve(charge) {
		return errPeerMutationReceiveCapacity
	}
	c.charge = charge
	if err := proto.Unmarshal(raw, message); err != nil {
		message.Reset()
		c.release()
		return err
	}
	return nil
}

func (c *peerMutationCodec) release() {
	if c != nil && c.charge != 0 {
		c.budget.release(c.charge)
		c.charge = 0
	}
}

func peerMutationReceiveError(ctx context.Context, err error) error {
	// Connect wraps codec failures in InvalidArgument. Only local, identified
	// admission failure is transient capacity; malformed frames keep their code.
	if errors.Is(err, errPeerMutationReceiveCapacity) {
		return connect.NewError(connect.CodeResourceExhausted, errPeerMutationReceiveCapacity)
	}
	// Closing the HTTP response during local cancellation can reach the
	// reader before the transport returns the context error.
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		if err := ctx.Err(); err != nil {
			return rpcwire.ContextError(err)
		}
	}
	return err
}
