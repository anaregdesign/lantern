package dataruntime

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/replicationstatus"
)

type deliveryTestSender struct {
	send      func() error
	interrupt func()
}

func (s deliveryTestSender) Send(*pb.SubscribeResponse) error { return s.send() }
func (s deliveryTestSender) Interrupt()                       { s.interrupt() }

func TestReplicationDeliveryInterruptsBlockedSend(t *testing.T) {
	for _, cause := range []string{"overflow", "publication fault", "request cancellation"} {
		t.Run(cause, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				log := mutationlog.New(mutationlog.Options{Capacity: 10000, SubscriberBuffer: 512})
				defer func(closeOwned func() error) {
					if err := closeOwned(); err != nil {
						t.Errorf("close mutation log: %v", err)
					}
				}(log.Close)
				subscription, err := log.SubscribeStream(1, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer func(closeOwned func() error) {
					if err := closeOwned(); err != nil {
						t.Errorf("close mutation subscription: %v", err)
					}
				}(subscription.Close)
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				entered, interrupted := make(chan struct{}), make(chan struct{})
				var once sync.Once
				sender := deliveryTestSender{
					send:      func() error { close(entered); <-interrupted; return errors.New("transport interrupted") },
					interrupt: func() { once.Do(func() { close(interrupted) }) },
				}
				fault := make(chan struct{})
				delivery := newReplicationDelivery(ctx, sender, subscription, fault)
				defer delivery.Close()
				done := make(chan error, 1)
				go func() { done <- delivery.Send(&pb.SubscribeResponse{}) }()
				<-entered
				switch cause {
				case "overflow":
					for i := 1; i <= 514; i++ {
						if _, err := log.Append(i, hlc.Timestamp{}); err != nil {
							t.Fatal(err)
						}
						if i == 1 {
							synctest.Wait()
						}
					}
				case "publication fault":
					close(fault)
				case "request cancellation":
					cancel()
				}
				synctest.Wait()
				select {
				case <-interrupted:
				default:
					t.Fatal("terminal signal did not interrupt the in-flight Send")
				}
				err = <-done
				if cause == "request cancellation" {
					if connect.CodeOf(err) != connect.CodeCanceled {
						t.Fatalf("cancel error = %v", err)
					}
				} else if transient, detailErr := replicationstatus.IsTransientGap(err); detailErr != nil || !transient {
					t.Fatalf("terminal error = %v; transient=%t detail=%v", err, transient, detailErr)
				}
				delivery.Close()
				select {
				case <-delivery.stopped:
				default:
					t.Fatal("delivery watcher survived Close")
				}
			})
		})
	}
}

func TestReplicationDeliveryChecksLossBeforeStartingSend(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		log := mutationlog.New(mutationlog.Options{Capacity: 10000, SubscriberBuffer: 512})
		defer func(closeOwned func() error) {
			if err := closeOwned(); err != nil {
				t.Errorf("close mutation log: %v", err)
			}
		}(log.Close)
		subscription, err := log.SubscribeStream(1, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func(closeOwned func() error) {
			if err := closeOwned(); err != nil {
				t.Errorf("close mutation subscription: %v", err)
			}
		}(subscription.Close)
		for i := 1; i <= 514; i++ {
			if _, err := log.Append(i, hlc.Timestamp{}); err != nil {
				t.Fatal(err)
			}
			if i == 1 {
				synctest.Wait()
			}
		}
		synctest.Wait()
		var sends atomic.Int32
		sender := deliveryTestSender{send: func() error { sends.Add(1); return nil }, interrupt: func() {}}
		delivery := newReplicationDelivery(context.Background(), sender, subscription, nil)
		defer delivery.Close()
		if err := delivery.Send(&pb.SubscribeResponse{}); err == nil || sends.Load() != 0 {
			t.Fatalf("loss allowed a new Send: sends=%d error=%v", sends.Load(), err)
		}
	})
}

func TestReplicationDeliveryStopsWatcherBeforeNormalCleanup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		log := mutationlog.New(mutationlog.Options{})
		defer func(closeOwned func() error) {
			if err := closeOwned(); err != nil {
				t.Errorf("close mutation log: %v", err)
			}
		}(log.Close)
		subscription, err := log.SubscribeStream(1, nil)
		if err != nil {
			t.Fatal(err)
		}
		var interrupted atomic.Int32
		sender := deliveryTestSender{send: func() error { return nil }, interrupt: func() { interrupted.Add(1) }}
		delivery := newReplicationDelivery(context.Background(), sender, subscription, nil)
		if err := delivery.Send(&pb.SubscribeResponse{}); err != nil {
			t.Fatal(err)
		}
		delivery.Close()
		if err := subscription.Close(); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if interrupted.Load() != 0 {
			t.Fatal("normal cleanup interrupted an already completed HTTP request")
		}
	})
}

func TestReplicationDeliveryReportsLateHistoricalPressure(t *testing.T) {
	for _, publishedFault := range []bool{false, true} {
		name := "ordered replay refusal"
		if publishedFault {
			name = "publication fault still interrupts"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				log := mutationlog.New(mutationlog.Options{Capacity: 3})
				defer func() { _ = log.Close() }()
				budget, err := newNativeReplayBudget(1)
				if err != nil {
					t.Fatal(err)
				}
				appendEntry := func(value int) {
					t.Helper()
					if _, err := log.Append(value, hlc.Timestamp{}); err != nil {
						t.Fatal(err)
					}
				}
				open := func(from uint64) *mutationlog.Subscription {
					t.Helper()
					s, err := log.SubscribeStreamWithReplayBudget(from, nil, budget)
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = s.Close() })
					return s
				}
				appendEntry(1)
				first := open(1)
				synctest.Wait() // The first decoded window has refunded its one reference.

				entered, proceed, interrupted := make(chan struct{}), make(chan struct{}), make(chan struct{})
				release := sync.OnceFunc(func() { close(proceed) })
				defer release()
				sender := deliveryTestSender{
					send: func() error {
						close(entered)
						select {
						case <-proceed:
							return nil
						case <-interrupted:
							return errors.New("transport interrupted")
						}
					},
					interrupt: func() { close(interrupted) },
				}
				fault := make(chan struct{})
				delivery := newReplicationDelivery(t.Context(), sender, first, fault)
				defer delivery.Close()
				sent := make(chan error, 1)
				go func() { sent <- delivery.Send(&pb.SubscribeResponse{}) }()
				<-entered

				appendEntry(2)
				appendEntry(3)
				open(2)
				if entry := <-first.Entries(); entry.Seq != 1 {
					t.Fatalf("first retained sequence = %d, want 1", entry.Seq)
				}
				<-first.Done()
				synctest.Wait()
				if !errors.Is(first.Err(), mutationlog.ErrReplayBudgetExceeded) {
					t.Fatalf("later window = %v", first.Err())
				}
				select {
				case <-interrupted:
					t.Fatal("budget pressure interrupted an already-started frame")
				default:
				}
				if publishedFault {
					close(fault)
					synctest.Wait()
					if transient, detailErr := replicationstatus.IsTransientGap(<-sent); detailErr != nil || !transient {
						t.Fatalf("publication fault became replay pressure: transient=%t detail=%v", transient, detailErr)
					}
					return
				}
				release()
				if err := <-sent; err != nil {
					t.Fatalf("already-started frame = %v", err)
				}
				if code := connect.CodeOf(delivery.Send(&pb.SubscribeResponse{})); code != connect.CodeResourceExhausted {
					t.Fatalf("late replay pressure = %v, want ResourceExhausted", code)
				}
			})
		})
	}
}
