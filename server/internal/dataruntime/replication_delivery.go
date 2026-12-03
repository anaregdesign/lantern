package dataruntime

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"

	"github.com/anaregdesign/lantern/core/mutationlog"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/replicationstatus"
	"github.com/anaregdesign/lantern/server/internal/rpcwire"
)

// replicationDelivery keeps terminal observation independent of synchronous
// network delivery. The HTTP owner supplies Interrupt and owns its actual I/O
// cancellation; this layer never renews a peer admission or runs Send elsewhere.
type replicationDelivery struct {
	ctx          context.Context
	sender       Sender[pb.SubscribeResponse]
	subscription replicationDeliveryTerminal
	fault        <-chan struct{}
	sending      atomic.Bool
	stop         chan struct{}
	stopped      chan struct{}
	closeOnce    sync.Once
}

type replicationDeliveryTerminal interface {
	Done() <-chan struct{}
	Err() error
}

func newReplicationDelivery(ctx context.Context, sender Sender[pb.SubscribeResponse], subscription replicationDeliveryTerminal, fault <-chan struct{}) *replicationDelivery {
	d := &replicationDelivery{ctx: ctx, sender: sender, subscription: subscription, fault: fault}
	interrupt, ok := sender.(interface{ Interrupt() })
	if !ok {
		return d
	}
	d.stop, d.stopped = make(chan struct{}), make(chan struct{})
	go func() {
		defer close(d.stopped)
		done := subscription.Done()
		for {
			abort := false
			select {
			case <-done:
				err := subscription.Err()
				if errors.Is(err, mutationlog.ErrReplayBudgetExceeded) {
					// Let an in-flight send finish within its signed
					// lifetime while still watching authority and faults.
					done = nil
					continue
				}
				abort = err != nil
			case <-fault:
				abort = true
			case <-ctx.Done():
				abort = true
			case <-d.stop:
			}
			if abort && d.sending.Load() {
				interrupt.Interrupt()
			}
			return
		}
	}()
	return d
}

func replicationStreamClosedError() error {
	return replicationstatus.TransientGap(replicationstatus.ReasonSubscriberStreamClosed,
		errors.New("gapped: subscriber stream closed; reconnect from committed cursor"))
}

func (d *replicationDelivery) ready() error {
	select {
	case <-d.fault:
		return publicationGapError()
	default:
	}
	if err := d.subscription.Err(); err != nil {
		if pressure := replayBudgetRPCError(err); pressure != nil {
			return pressure
		}
		if errors.Is(err, context.Canceled) && d.ctx.Err() != nil {
			return rpcwire.ContextError(d.ctx.Err())
		}
		return replicationStreamClosedError()
	}
	if err := d.ctx.Err(); err != nil {
		return rpcwire.ContextError(err)
	}
	return nil
}

func (d *replicationDelivery) send(send func() error) error {
	d.sending.Store(true)
	defer d.sending.Store(false)
	// Setting sending before checking terminal state closes the race where
	// the watcher observes loss just before this goroutine begins a Send.
	if err := d.ready(); err != nil {
		return err
	}
	err := send()
	if err != nil {
		if terminal := d.ready(); terminal != nil {
			return terminal
		}
	}
	return err
}

func (d *replicationDelivery) Send(frame *pb.SubscribeResponse) error {
	return d.send(func() error { return d.sender.Send(frame) })
}

func (d *replicationDelivery) FlushHeaders() error {
	if headers, ok := d.sender.(interface{ FlushHeaders() error }); ok {
		return d.send(headers.FlushHeaders)
	}
	return nil
}

// Close runs after the handler's final synchronous Send returns. Joining the
// watcher here prevents a late interrupt after the HTTP owner resets deadlines.
func (d *replicationDelivery) Close() {
	if d.stop != nil {
		d.closeOnce.Do(func() {
			close(d.stop)
			<-d.stopped
		})
	}
}
