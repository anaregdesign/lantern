package replication

import (
	"errors"
	"math"
	"sync"

	"connectrpc.com/connect"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/peerauth"
	"github.com/anaregdesign/lantern/server/internal/protoschema"
	"google.golang.org/protobuf/proto"
)

var errPeerMutationReceiveCapacity = errors.New("active peer mutation receive capacity exhausted")

// peerMutationReceiveBudget covers decoded frames and their synchronous
// consumers. Connect owns the raw and decompressed bytes before codec entry.
type peerMutationReceiveBudget struct {
	mu    sync.Mutex
	limit int64
	bytes int64
	count int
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
	// One structurally dense legal frame can use the entire owner. Acquiring
	// its credits exclusively keeps that case separate from concurrent reads.
	if b.count == peerauth.MaxMembers || b.count != 0 && charge > b.limit-b.bytes {
		return false
	}
	b.bytes += charge
	b.count++
	return true
}

func (b *peerMutationReceiveBudget) release(charge int64) {
	b.mu.Lock()
	b.bytes -= charge
	b.count--
	b.mu.Unlock()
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

func peerMutationReceiveError(err error) error {
	// Connect wraps codec failures in InvalidArgument. Only local, identified
	// admission failure is transient capacity; malformed frames keep their code.
	if errors.Is(err, errPeerMutationReceiveCapacity) {
		return connect.NewError(connect.CodeResourceExhausted, errPeerMutationReceiveCapacity)
	}
	return err
}
