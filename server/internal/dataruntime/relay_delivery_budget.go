package dataruntime

import (
	"context"
	"errors"

	"github.com/anaregdesign/lantern/core/mutationlog"
	tarpstorage "github.com/anaregdesign/lantern/core/storage/tarp"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/dataruntime/internal/walwire"
	"github.com/anaregdesign/lantern/server/internal/historycoverage"
	"github.com/anaregdesign/lantern/server/internal/protoschema"
	"github.com/anaregdesign/lantern/server/internal/rpcwire"
	"golang.org/x/sync/semaphore"
)

var errRelayDeliveryBudget = errors.New("native relay delivery capacity exhausted")

// Snapshot.GetContext has no caller-sized read limit. Reserve the graph record
// ceiling for both possible DATA reads (one repair retry) and the cache-to-caller
// copy. Tarp's small-record scratch adds at most one 8 KiB read buffer at a time.
const relayRawReadBytes = 3*tarpstorage.GraphMaxRecordBytes + (8 << 10)

// The decoded carrier and its detached protobuf projection can overlap.
// Include their fixed object and allocation overhead.
const relayOriginalProofWorkspaceBytes = 2*int64(historycoverage.OriginalProofBytes) + 256

type relayDeliveryBudget struct {
	raw          *semaphore.Weighted
	decoded      *semaphore.Weighted
	decodedLimit int64
	fallback     *semaphore.Weighted
}

func newRelayDeliveryBudget() *relayDeliveryBudget {
	// Keep the two admitted replay windows independent of active read bytes.
	// Live and historical reads share the same two physical workspaces.
	const concurrentRaw = 2
	// Reserve two maximum-size byte payload decoder allowances. Structural
	// credit also consumes these bytes and can support more small deliveries.
	workspace, _ := protoschema.CheckedBinaryDecodeCharge(&pb.Mutation{}, walwire.MaxRecordBytes, 0)
	decoded := 2 * workspace
	return &relayDeliveryBudget{
		raw:          semaphore.NewWeighted(concurrentRaw * relayRawReadBytes),
		decoded:      semaphore.NewWeighted(decoded),
		decodedLimit: decoded,
		fallback:     semaphore.NewWeighted(1),
	}
}

type relayDeliveryKey struct{}

type relayDelivery struct {
	budget       *relayDeliveryBudget
	raw          bool
	decodedBytes int64
	fallback     bool
}

func (d *relayDelivery) releaseRaw() {
	if d.raw {
		d.raw = false
		d.budget.raw.Release(relayRawReadBytes)
	}
}

func (d *relayDelivery) reserveGraph(shape walwire.GraphDecodeShape, extraBytes int64) error {
	// A message, a field occurrence and a repeated element each have a credit.
	// Counts include duplicate scalars and empty (including nil) slot messages.
	nodes := shape.Messages + shape.Fields + shape.RepeatedElements
	bytes, certified := protoschema.CheckedBinaryDecodeCharge(&pb.Mutation{}, shape.ProtobufBytes, nodes)
	bytes += extraBytes // Effect workspace is bounded by the checked WAL record.
	if !certified || bytes > d.budget.decodedLimit-d.decodedBytes {
		return d.reserveFallback()
	}
	return d.reserveDecoded(bytes)
}

func (d *relayDelivery) reserveOriginalProof() error {
	return d.reserveDecoded(relayOriginalProofWorkspaceBytes)
}

func (d *relayDelivery) reserveDecoded(bytes int64) error {
	if !d.budget.decoded.TryAcquire(bytes) {
		return errRelayDeliveryBudget
	}
	d.decodedBytes += bytes
	return nil
}

func (d *relayDelivery) reserveFallback() error {
	// Complex WAL arms can make extra copies during validation and projection.
	// Admit one such original at a time. The same slot preserves support for a
	// structurally dense Graph whose checked charge exceeds the regular pool.
	if !d.budget.fallback.TryAcquire(1) {
		return errRelayDeliveryBudget
	}
	d.fallback = true
	return nil
}

func (d *relayDelivery) release() {
	d.releaseRaw()
	if d.decodedBytes != 0 {
		d.budget.decoded.Release(d.decodedBytes)
	}
	if d.fallback {
		d.budget.fallback.Release(1)
	}
}

// withRelayDelivery lends a retained reader an active workspace. The
// synchronous consumer owns the credit through projection and Send, even
// when the context is canceled while Send is still unwinding.
func (r *ServingRuntime) withRelayDelivery(ctx context.Context, deliver func(context.Context) error) error {
	if r != nil && r.tarp != nil && r.tarp.relayDeliveryBudget != nil {
		budget := r.tarp.relayDeliveryBudget
		// Only a ready reference reaches this scope. Wait without opening
		// a new read view or consuming a live/historical ticket. The full
		// DATA allocation cannot begin until this workspace is owned.
		if err := budget.raw.Acquire(ctx, relayRawReadBytes); err != nil {
			return rpcwire.ContextError(err)
		}
		d := &relayDelivery{budget: budget, raw: true}
		defer d.release()
		ctx = context.WithValue(ctx, relayDeliveryKey{}, d)
	}
	return deliver(ctx)
}

func (r *ServingRuntime) withRelayTicket(ctx context.Context, subscription *mutationlog.Subscription, ticket mutationlog.Entry,
	readError func(error) error, deliver func(mutationlog.Entry) error) error {
	return r.withRelayDelivery(ctx, func(ctx context.Context) error {
		entry, needed, err := subscription.ResolveDelivery(ctx, ticket)
		if err != nil {
			return readError(err)
		}
		if !needed {
			return nil
		}
		return deliver(entry)
	})
}
