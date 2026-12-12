package integration_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationlog"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
	"github.com/anaregdesign/lantern/server/provider"
	"github.com/anaregdesign/lantern/server/replication"
	"github.com/anaregdesign/lantern/server/service"
	"google.golang.org/protobuf/proto"
)

type peerSocketWrite struct {
	id         uint64
	remote     string
	size       int
	written    int
	start, end time.Time
	failed     bool
}

type peerSocketProbe struct {
	mu                 sync.Mutex
	next               uint64
	active             map[uint64]peerSocketWrite
	writes             []peerSocketWrite
	observeInitialConn atomic.Bool
	boundInitialSend   atomic.Bool
	boundClients       sync.Map
	observeConn        func(net.Conn, bool, bool)
}

type peerClientSocket struct {
	tcp *net.TCPConn
	err error
}

func (p *peerSocketProbe) clientTrace() *httptrace.ClientTrace {
	return &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) {
		initial := p.observeInitialConn.Load()
		if p.observeConn != nil {
			p.observeConn(info.Conn, initial, info.Reused)
		}
		if !initial {
			return
		}
		var socket peerClientSocket
		if connection, ok := info.Conn.(*tls.Conn); ok {
			socket.tcp, ok = connection.NetConn().(*net.TCPConn)
			if !ok {
				socket.err = fmt.Errorf("private client connection is not TCP")
			}
		} else {
			socket.err = fmt.Errorf("private client connection is not TLS")
		}
		p.boundClients.Store(info.Conn.LocalAddr().String(), socket)
	}}
}

func (p *peerSocketProbe) clientSocket(remote string) (*net.TCPConn, error) {
	value, ok := p.boundClients.Load(remote)
	if !ok {
		return nil, fmt.Errorf("private subscriber did not identify its owned TLS/TCP socket")
	}
	socket := value.(peerClientSocket)
	return socket.tcp, socket.err
}

// blockedWrite observes real socket backpressure before the test overflows the
// subscription. No test barrier is inserted in Send or net.Conn.Write.
func (p *peerSocketProbe) blockedWrite(ctx context.Context, remote string, after time.Time) (peerSocketWrite, error) {
	stacks := make([]byte, 1<<20)
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	var observedID uint64
	var observedAt time.Time
	var stackBytes int
	for ctx.Err() == nil {
		var candidate peerSocketWrite
		waiting := false
		p.mu.Lock()
		if len(p.active) == 1 {
			for _, write := range p.active {
				if write.remote == remote && !write.start.Before(after) {
					candidate = write
				}
			}
		}
		if candidate.id != 0 {
			stackBytes = runtime.Stack(stacks, true)
			for stackBytes == len(stacks) && len(stacks) < 8<<20 {
				stacks = make([]byte, 2*len(stacks))
				stackBytes = runtime.Stack(stacks, true)
			}
			for _, stack := range bytes.Split(stacks[:stackBytes], []byte("\n\n")) {
				if bytes.Contains(stack, []byte("[IO wait]")) &&
					bytes.Contains(stack, []byte("internal/poll.(*FD).Write(")) &&
					bytes.Contains(stack, []byte("(*peerProbeConn).Write(")) {
					waiting = true
					break
				}
			}
		}
		p.mu.Unlock()
		if waiting {
			if observedID != candidate.id {
				observedID, observedAt = candidate.id, time.Now()
			} else if time.Since(observedAt) >= time.Second {
				return candidate, nil
			}
		} else {
			observedID = 0
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	var completed, written, pending int
	for _, write := range p.writes {
		if write.remote == remote && !write.start.Before(after) {
			completed++
			written += write.written
		}
	}
	for _, write := range p.active {
		if write.remote == remote {
			pending += write.size
		}
	}
	return peerSocketWrite{}, fmt.Errorf("%w (socket %s, completed writes %d, written bytes %d, pending bytes %d, active writes %d, stack bytes %d, stack truncated %t)",
		ctx.Err(), remote, completed, written, pending, len(p.active), stackBytes, stackBytes == len(stacks))
}

type peerProbeListener struct {
	net.Listener
	probe *peerSocketProbe
}

func (l peerProbeListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	// Apply pressure only to the initial interruption connection. Recovery
	// must use normal socket defaults, never the artificial transfer bound.
	if l.probe.boundInitialSend.Load() {
		if tcp, ok := conn.(*net.TCPConn); ok {
			if err := tcp.SetWriteBuffer(1024); err != nil {
				_ = conn.Close()
				return nil, err
			}
		}
	}
	return &peerProbeConn{Conn: conn, probe: l.probe}, nil
}

type peerProbeConn struct {
	net.Conn
	probe *peerSocketProbe
}

func (c *peerProbeConn) Write(data []byte) (int, error) {
	c.probe.mu.Lock()
	c.probe.next++
	write := peerSocketWrite{id: c.probe.next, remote: c.RemoteAddr().String(), size: len(data), start: time.Now()}
	c.probe.active[write.id] = write
	c.probe.mu.Unlock()
	n, err := c.Conn.Write(data)
	c.probe.mu.Lock()
	delete(c.probe.active, write.id)
	write.end, write.failed, write.written = time.Now(), err != nil, n
	c.probe.writes = append(c.probe.writes, write)
	c.probe.mu.Unlock()
	return n, err
}

type peerStreamStarted struct {
	started chan struct{}
	once    sync.Once
}

func (m *peerStreamStarted) OnSubscribeStarted()     { m.once.Do(func() { close(m.started) }) }
func (*peerStreamStarted) OnSubscribeEnded()         {}
func (*peerStreamStarted) OnSubscribeDropped(string) {}

type peerStreamEnd struct {
	remote    string
	at        time.Time
	cancelled bool
	proto     int
}

type peerApplySnapshot struct {
	ActiveSeq                      uint64
	ActiveStart, ActiveAge         time.Duration
	CompletedSeq, CompletedCalls   uint64
	CompletedAt, CompletedAge      time.Duration
	CompletedDuration              time.Duration
	CompletedError                 bool
	PreflightCalls                 uint64
	PreflightTotal, PreflightMax   time.Duration
	GateCalls                      uint64
	GateWait, GateBody, GateUnlock time.Duration
	PublicationWaiters             int64
}

// peerApplyObservation observes this fixture's serial receiver without holding
// its mutex across the delegate. Completed calls and passive service callbacks
// are separate counters; neither includes the age of an unfinished delegate.
// All storage is fixed-size and contains no mutation keys or payloads.
type peerApplyObservation struct {
	mu                       sync.Mutex
	start                    time.Time
	now                      func() time.Time
	activeStart, completedAt time.Time
	state                    peerApplySnapshot
	waiters                  func(string) int64
}

func (o *peerApplyObservation) clock() time.Time {
	if o.now != nil {
		return o.now()
	}
	return time.Now()
}

func (o *peerApplyObservation) apply(ctx context.Context, mutation *pb.Mutation, delegate func(context.Context, *pb.Mutation) error) error {
	seq := mutation.GetSeq()
	o.mu.Lock()
	started := o.clock()
	o.activeStart = started
	o.state.ActiveSeq, o.state.ActiveStart = seq, started.Sub(o.start)
	o.mu.Unlock()
	err := delegate(ctx, mutation)
	finished := o.clock()
	o.mu.Lock()
	o.completedAt = finished
	o.state.CompletedSeq, o.state.CompletedAt = seq, finished.Sub(o.start)
	o.state.CompletedDuration, o.state.CompletedError = finished.Sub(started), err != nil
	o.state.CompletedCalls++
	o.state.ActiveSeq, o.state.ActiveStart = 0, 0
	o.activeStart = time.Time{}
	o.mu.Unlock()
	return err
}

func (o *peerApplyObservation) snapshot() peerApplySnapshot {
	o.mu.Lock()
	now, result, waiters := o.clock(), o.state, o.waiters
	if result.ActiveSeq != 0 {
		result.ActiveAge = now.Sub(o.activeStart)
	}
	if result.CompletedCalls != 0 {
		result.CompletedAge = now.Sub(o.completedAt)
	}
	o.mu.Unlock()
	// This executor-owned atomic is a separate passive sample, not a phase
	// assertion tied to the active sequence or a callback into publication.
	if waiters != nil {
		result.PublicationWaiters = waiters("remote_apply")
	}
	return result
}

func (o *peerApplyObservation) BindPublicationWaiters(waiters func(string) int64) {
	o.mu.Lock()
	o.waiters = waiters
	o.mu.Unlock()
}

func (o *peerApplyObservation) OnPublicationGate(category string, wait, body, unlock time.Duration) {
	if category != "remote_apply" {
		return
	}
	o.mu.Lock()
	o.state.GateCalls++
	o.state.GateWait += wait
	o.state.GateBody += body
	o.state.GateUnlock += unlock
	o.mu.Unlock()
}

func (o *peerApplyObservation) OnPublicationApply(_, _ string, preflight time.Duration, _ bool, _ uint64, _ int) {
	o.mu.Lock()
	o.state.PreflightCalls++
	o.state.PreflightTotal += preflight
	o.state.PreflightMax = max(o.state.PreflightMax, preflight)
	o.mu.Unlock()
}

func (*peerApplyObservation) OnPublicationRead(int, string, time.Duration) {}
func (*peerApplyObservation) OnIlluminate(string, string, string, string, int, int, time.Duration, time.Duration) {
}
func (*peerApplyObservation) OnIlluminateResult(string, string, string, string, string, string) {
}
func (*peerApplyObservation) OnScan(string, int, time.Duration)                            {}
func (*peerApplyObservation) OnSearchExecution(context.Context, service.SearchObservation) {}
func (*peerApplyObservation) OnBatch(string, int)                                          {}
func (*peerApplyObservation) OnGetVertices(int, int)                                       {}
func (*peerApplyObservation) OnGetEdges(int, int)                                          {}
func (*peerApplyObservation) OnEdgeContribDeduped(int)                                     {}

type peerHeldApply struct {
	*service.LanternService
	entered                                        chan struct{}
	release                                        <-chan struct{}
	seed                                           chan struct{}
	committed                                      chan uint64
	installStarted, installFinished                chan struct{}
	installRelease                                 <-chan struct{}
	seedOnce, enteredOnce, installOnce, finishOnce sync.Once
	applyStarted, applyFinished                    atomic.Uint64
	applyCalls, applyNanos, lastApplyNanos         atomic.Uint64
	applyError                                     atomic.Int64
	observe                                        func(string, ...any)
	observation                                    *peerApplyObservation
}

func (a *peerHeldApply) ApplyMutation(ctx context.Context, mutation *pb.Mutation) error {
	a.applyStarted.Store(mutation.GetSeq())
	if mutation.GetSeq() == 2 {
		a.enteredOnce.Do(func() { close(a.entered) })
		select {
		case <-a.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	started := time.Now()
	var err error
	if a.observation != nil {
		err = a.observation.apply(ctx, mutation, a.LanternService.ApplyMutation)
	} else {
		err = a.LanternService.ApplyMutation(ctx, mutation)
	}
	elapsed := uint64(time.Since(started))
	a.applyCalls.Add(1)
	a.applyNanos.Add(elapsed)
	a.lastApplyNanos.Store(elapsed)
	if err != nil {
		a.applyError.Store(int64(connect.CodeOf(err)))
		return err
	}
	a.applyFinished.Store(mutation.GetSeq())
	if mutation.GetSeq() == 1 {
		a.seedOnce.Do(func() { close(a.seed) })
	}
	select {
	case a.committed <- mutation.GetSeq():
	default:
	}
	return nil
}

func (a *peerHeldApply) BeginSnapshotInstall() (func(bool), error) {
	if a.observe != nil {
		a.observe("snapshot_install_begin")
	}
	finish, err := a.LanternService.BeginSnapshotInstall()
	if err != nil {
		return nil, err
	}
	a.installOnce.Do(func() { close(a.installStarted) })
	return func(verified bool) {
		finish(verified)
		if a.observe != nil {
			a.observe("snapshot_install_finish", "verified", verified)
		}
		if verified {
			a.finishOnce.Do(func() { close(a.installFinished) })
		}
	}, nil
}

func (a *peerHeldApply) BeginSnapshotInstallChecked(ctx context.Context, check func() error) (func(bool) error, error) {
	if a.observe != nil {
		a.observe("snapshot_install_begin")
	}
	finish, err := a.LanternService.BeginSnapshotInstallChecked(ctx, check)
	if err != nil {
		return nil, err
	}
	a.installOnce.Do(func() { close(a.installStarted) })
	// Pause after the real publication fence is held. Receiving an unverified
	// remote Header must no longer enter this phase of a disk-staged install.
	if a.installRelease != nil {
		select {
		case <-a.installRelease:
		case <-ctx.Done():
			return nil, errors.Join(ctx.Err(), finish(false))
		}
	}
	return func(verified bool) error {
		err := finish(verified)
		verified = verified && err == nil
		if a.observe != nil {
			a.observe("snapshot_install_finish", "verified", verified)
		}
		if verified {
			a.finishOnce.Do(func() { close(a.installFinished) })
		}
		return err
	}, nil
}

type peerBarrierSnapshotHandler struct {
	graphv1connect.LanternReplicationServiceHandler
	peer    *service.LanternReplicationService
	release <-chan struct{}
	header  chan<- struct{}
	calls   *atomic.Int32
}

func (h peerBarrierSnapshotHandler) Snapshot(ctx context.Context, req *connect.Request[pb.SnapshotRequest], stream *connect.ServerStream[pb.SnapshotResponse]) error {
	h.calls.Add(1)
	// This Send decorator replaces the Connect adapter's Snapshot method;
	// preserve that adapter's metadata seam and the original native admission.
	ctx = service.WithReplicationTailMetadata(ctx, req.Header().Values(service.SnapshotTailHeader), stream.ResponseHeader())
	return h.peer.Snapshot(ctx, req.Msg, peerBarrierSnapshotSender{ServerStream: stream, ctx: ctx, release: h.release, header: h.header})
}

type peerBarrierSnapshotSender struct {
	*connect.ServerStream[pb.SnapshotResponse]
	ctx     context.Context
	release <-chan struct{}
	header  chan<- struct{}
}

func (s peerBarrierSnapshotSender) Send(frame *pb.SnapshotResponse) error {
	if err := s.ServerStream.Send(frame); err != nil {
		return err
	}
	if frame.GetHeader() != nil {
		select {
		case s.header <- struct{}{}:
		default:
		}
		select {
		case <-s.release:
		case <-s.ctx.Done():
			return s.ctx.Err()
		}
	}
	return nil
}

type peerPhaseLedger struct {
	mu      sync.Mutex
	start   time.Time
	entries []string
	dropped int
	stacks  string
}

func (l *peerPhaseLedger) add(name string, fields ...any) {
	at := time.Since(l.start)
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.entries) == 64 {
		l.dropped++
		return
	}
	l.entries = append(l.entries, fmt.Sprintf("%s %s %v", at, name, fields))
}

func (l *peerPhaseLedger) dump(t *testing.T) {
	l.mu.Lock()
	entries, dropped := append([]string(nil), l.entries...), l.dropped
	l.mu.Unlock()
	for _, entry := range entries {
		t.Log("PHASE", entry)
	}
	t.Log("PHASE dropped", dropped)
	if l.stacks != "" {
		t.Log("FAILURE_STACKS", l.stacks)
	}
}

func TestPeerApplyObservationSeparatesUnfinishedDelegate(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{{name: "success"}, {name: "error", err: errors.New("held delegate failure")}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			start := time.Now()
			var clockNanos, waiters atomic.Int64
			observation := &peerApplyObservation{start: start, now: func() time.Time {
				return start.Add(time.Duration(clockNanos.Load()))
			}}
			observation.BindPublicationWaiters(func(category string) int64 {
				if category == "remote_apply" {
					return waiters.Load()
				}
				return -1
			})
			if err := observation.apply(ctx, &pb.Mutation{Seq: 502}, func(context.Context, *pb.Mutation) error {
				clockNanos.Store(int64(2 * time.Millisecond))
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			observation.OnPublicationGate("local_put", time.Millisecond, time.Millisecond, time.Millisecond)
			observation.OnPublicationGate("remote_apply", 500*time.Microsecond, 500*time.Microsecond, 100*time.Microsecond)
			observation.OnPublicationApply("new_sequence", "committed", 900*time.Microsecond, true, 1, 0)
			clockNanos.Store(int64(3 * time.Millisecond))
			entered, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var releaseOnce sync.Once
			releaseHeld := func() { releaseOnce.Do(func() { close(release) }) }
			result := make(chan error, 1)
			var snapshotFinished <-chan struct{}
			t.Cleanup(func() {
				releaseHeld()
				timer := time.NewTimer(5 * time.Second)
				defer timer.Stop()
				for _, done := range []<-chan struct{}{finished, snapshotFinished} {
					if done == nil {
						continue
					}
					select {
					case <-done:
					case <-timer.C:
						t.Error("owned observation regression goroutine did not stop")
						return
					}
				}
			})
			go func() {
				defer close(finished)
				result <- observation.apply(ctx, &pb.Mutation{Seq: 503}, func(context.Context, *pb.Mutation) error {
					close(entered)
					<-release
					clockNanos.Store(int64(11 * time.Millisecond))
					return tc.err
				})
			}()
			select {
			case <-entered:
			case <-ctx.Done():
				t.Fatal("delegate did not enter", ctx.Err())
			}
			clockNanos.Store(int64(9 * time.Millisecond))
			waiters.Store(1)
			snapshots, snapshotDone := make(chan peerApplySnapshot, 1), make(chan struct{})
			snapshotFinished = snapshotDone
			go func() {
				defer close(snapshotDone)
				snapshots <- observation.snapshot()
			}()
			select {
			case got := <-snapshots:
				if got.ActiveSeq != 503 || got.ActiveStart != 3*time.Millisecond || got.ActiveAge != 6*time.Millisecond ||
					got.CompletedSeq != 502 || got.CompletedCalls != 1 || got.CompletedAt != 2*time.Millisecond ||
					got.CompletedDuration != 2*time.Millisecond || got.CompletedAge != 7*time.Millisecond || got.CompletedError {
					t.Fatalf("unfinished delegate was mixed with completed call: %+v", got)
				}
				if got.PreflightCalls != 1 || got.PreflightTotal != 900*time.Microsecond || got.PreflightMax != 900*time.Microsecond ||
					got.GateCalls != 1 || got.GateWait != 500*time.Microsecond || got.GateBody != 500*time.Microsecond ||
					got.GateUnlock != 100*time.Microsecond || got.PublicationWaiters != 1 {
					t.Fatalf("passive publication observations = %+v", got)
				}
			case <-ctx.Done():
				t.Fatal("observation blocked behind the held delegate", ctx.Err())
			}
			releaseHeld()
			select {
			case err := <-result:
				if err != tc.err {
					t.Fatalf("delegate error = %v, want %v", err, tc.err)
				}
			case <-ctx.Done():
				t.Fatal("released delegate did not finish", ctx.Err())
			}
			clockNanos.Store(int64(13 * time.Millisecond))
			waiters.Store(0)
			got := observation.snapshot()
			if got.ActiveSeq != 0 || got.ActiveStart != 0 || got.ActiveAge != 0 || got.CompletedSeq != 503 || got.CompletedCalls != 2 ||
				got.CompletedAt != 11*time.Millisecond || got.CompletedDuration != 8*time.Millisecond || got.CompletedAge != 2*time.Millisecond ||
				got.CompletedError != (tc.err != nil) || got.PublicationWaiters != 0 {
				t.Fatalf("released delegate observation = %+v", got)
			}
		})
	}
}

func TestPeerSecurityOverflowInterruptsRealPrivateSendAndRepairsCursor(t *testing.T) {
	const phaseTimeout = 15 * time.Second
	const ringCapacity, subscriberCapacity = 256, 96
	const pressureReadBuffer, drainReadBuffer = 32 << 10, 1 << 20
	for _, evict := range []bool{false, true} {
		name := "retained history"
		if evict {
			name = "evicted history"
		}
		t.Run(name, func(t *testing.T) {
			ledger := &peerPhaseLedger{start: time.Now()}
			applyObservation := &peerApplyObservation{start: ledger.start}
			defer func() { ledger.dump(t) }()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			pressureCtx, cancelPressure := context.WithTimeout(ctx, phaseTimeout)
			defer cancelPressure()
			probe := &peerSocketProbe{active: make(map[uint64]peerSocketWrite)}
			probe.observeInitialConn.Store(true)
			probe.boundInitialSend.Store(true)
			probe.observeConn = func(conn net.Conn, initial, reused bool) {
				ledger.add("client_got_conn", "tls", fmt.Sprintf("%T@%p", conn, conn), "local", conn.LocalAddr(), "remote", conn.RemoteAddr(), "initial_trace", initial, "reused", reused)
			}
			streamStarted := &peerStreamStarted{started: make(chan struct{})}
			startedRemote := make(chan string, 1)
			dropped := make(chan struct{})
			ended := make(chan peerStreamEnd, 8)
			applyRelease, snapshotRelease, installRelease := make(chan struct{}), make(chan struct{}), make(chan struct{})
			snapshotHeader := make(chan struct{}, 1)
			var applyOnce, snapshotOnce, installOnce, dropOnce sync.Once
			releaseApply := func() { applyOnce.Do(func() { close(applyRelease) }) }
			releaseSnapshot := func() { snapshotOnce.Do(func() { close(snapshotRelease) }) }
			releaseInstall := func() { installOnce.Do(func() { close(installRelease) }) }
			defer releaseApply()
			defer releaseSnapshot()
			defer releaseInstall()
			var snapshotCalls atomic.Int32
			var receiveGraph *graphcache.GraphCache[string, *pb.Vertex]
			f := newPeerSecurityFixture(t, peerSecurityOptions{
				Listener: func(i int, listener net.Listener) net.Listener {
					if i == 0 {
						return peerProbeListener{Listener: listener, probe: probe}
					}
					return listener
				},
				LogOptions: func(i int) mutationlog.Options {
					options := mutationlog.Options{Capacity: ringCapacity, SubscriberBuffer: subscriberCapacity}
					if i == 0 {
						options.OnDrop = func(cause string) {
							if cause == mutationlog.DropCauseBufferFull {
								dropOnce.Do(func() { close(dropped) })
							}
						}
					}
					return options
				},
				Mount: func(f *peerSecurityFixture, i int, runtime *service.ServingRuntime, mux *http.ServeMux) {
					if i == 1 {
						f.primary[i].WithHotPathMetrics(applyObservation)
						receiveGraph = runtime.GraphCache()
						return
					}
					peer := runtime.Replication()
					peer.WithMetrics(streamStarted)
					base := service.NewLanternReplicationServiceConnectHandler(peer)
					wrapped := peerBarrierSnapshotHandler{LanternReplicationServiceHandler: base, peer: peer, release: snapshotRelease, header: snapshotHeader, calls: &snapshotCalls}
					_, handler := graphv1connect.NewLanternReplicationServiceHandler(wrapped)
					mux.Handle("/graph.v1.LanternReplicationService/Subscribe", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						ledger.add("source_subscribe_begin", "remote", r.RemoteAddr)
						select {
						case startedRemote <- r.RemoteAddr:
						default:
						}
						handler.ServeHTTP(w, r)
						completion := peerStreamEnd{remote: r.RemoteAddr, at: time.Now(), cancelled: r.Context().Err() != nil, proto: r.ProtoMajor}
						ledger.add("source_subscribe_end", "remote", r.RemoteAddr, "at", completion.at.Sub(ledger.start), "cancelled", completion.cancelled)
						select {
						case ended <- completion:
						default:
						}
					}))
					mux.Handle("/graph.v1.LanternReplicationService/Snapshot", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						ledger.add("source_snapshot_begin", "remote", r.RemoteAddr)
						handler.ServeHTTP(w, r)
						ledger.add("source_snapshot_end", "remote", r.RemoteAddr)
					}))
				},
			})
			write := func(writeCtx context.Context, key string, value []byte) {
				t.Helper()
				if _, err := f.primary[0].PutVertex(writeCtx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: key, Value: &pb.Vertex_Bytes{Bytes: value}}}); err != nil {
					t.Fatal(err)
				}
			}
			apply := &peerHeldApply{LanternService: f.primary[1], entered: make(chan struct{}), release: applyRelease, seed: make(chan struct{}), committed: make(chan uint64, 2048), installStarted: make(chan struct{}), installFinished: make(chan struct{}), installRelease: installRelease, observation: applyObservation}
			apply.observe = ledger.add
			var observedCursor, targetCursor uint64
			defer func() {
				ledger.add("apply_summary", "started", apply.applyStarted.Load(), "finished", apply.applyFinished.Load(), "calls", apply.applyCalls.Load(), "backend_nanos", apply.applyNanos.Load(), "last_backend_nanos", apply.lastApplyNanos.Load(), "error_code", apply.applyError.Load(), "last_observed_cursor", observedCursor, "target", targetCursor, "backend_observation", fmt.Sprintf("%+v", applyObservation.snapshot()))
			}()
			transport, err := provider.NewWorkloadPeerTransport(f.runtimes[1], provider.NetConfig{})
			if err != nil {
				t.Fatal(err)
			}
			pump := replication.NewPump(replication.Config{NodeID: hlc.NodeID{4}, NamespaceFormat: "namespaced-v1", Peers: []string{f.servers[0].URL}, PeerTransport: transport, BackoffMin: 5 * time.Millisecond, BackoffMax: 20 * time.Millisecond}, apply, replication.NewGraphOnlySnapshotInstaller(apply, receiveGraph, graphSnapshotSpoolConfig(t)))
			pumpCtx, stopPump := context.WithCancel(ctx)
			pumpCtx = httptrace.WithClientTrace(pumpCtx, probe.clientTrace())
			pumpDone := make(chan error, 1)
			go func() { pumpDone <- pump.Run(pumpCtx) }()
			t.Cleanup(func() {
				stopPump()
				releaseApply()
				releaseSnapshot()
				releaseInstall()
				select {
				case <-pumpDone:
				case <-time.After(5 * time.Second):
					t.Error("owned pump did not stop")
				}
			})
			select {
			case <-streamStarted.started:
			case <-pressureCtx.Done():
				t.Fatal("pump did not open the initially empty live subscription", pressureCtx.Err())
			}
			probe.observeInitialConn.Store(false)
			ledger.add("initial_socket_identity_recorded")
			var initialRemote string
			select {
			case initialRemote = <-startedRemote:
			case <-pressureCtx.Done():
				t.Fatal("private subscriber did not identify its owned socket", pressureCtx.Err())
			}
			initialSocket, err := probe.clientSocket(initialRemote)
			if err != nil {
				t.Fatal(err)
			}
			// An empty log registers its live subscriber synchronously, so the
			// pressure below cannot be mistaken for an unbounded replay window.
			write(pressureCtx, "data:seed", []byte("seed"))
			select {
			case <-apply.seed:
			case <-pressureCtx.Done():
				t.Fatal("pump did not establish committed seed", pressureCtx.Err())
			}
			payload := make([]byte, 64<<10)
			if _, err := rand.Read(payload); err != nil {
				t.Fatal(err)
			}
			write(pressureCtx, "data:pressure", payload)
			select {
			case <-apply.entered:
			case <-pressureCtx.Done():
				t.Fatal("receiver did not hold second application", pressureCtx.Err())
			}
			// Limit only the stalled subscription's receive queue. Otherwise the
			// host's TCP window can absorb the finite burst before Write blocks.
			if err := initialSocket.SetReadBuffer(pressureReadBuffer); err != nil {
				t.Fatalf("limit original subscriber receive buffer: %v", err)
			}
			heldAt := time.Now()
			ledger.add("receiver_held", "apply_started", apply.applyStarted.Load(), "receive_buffer_request", pressureReadBuffer)
			// Leave one subscriber slot free until the kernel reports a blocked
			// Write on the original TLS socket. Only then trigger overflow.
			for range subscriberCapacity - 1 {
				write(pressureCtx, "data:pressure", payload)
			}
			blocked, err := probe.blockedWrite(pressureCtx, initialRemote, heldAt)
			if err != nil {
				t.Fatal("private socket did not enter actual I/O wait before loss", err)
			}
			ledger.add("blocked_write_selected", "id", blocked.id, "remote", blocked.remote, "size", blocked.size, "start", blocked.start.Sub(ledger.start))
			select {
			case <-dropped:
				t.Fatal("subscription overflowed before the blocked socket observation")
			default:
			}
		produce:
			for i := 0; i < 1024; i++ {
				select {
				case <-dropped:
					break produce
				default:
				}
				write(pressureCtx, "data:pressure", payload)
			}
			select {
			case <-dropped:
			case <-pressureCtx.Done():
				t.Fatal("finite private stream did not overflow", pressureCtx.Err())
			}
			var end peerStreamEnd
			select {
			case end = <-ended:
			case <-pressureCtx.Done():
				t.Fatal("overflow did not interrupt the actual private handler", pressureCtx.Err())
			}
			if end.proto != 1 || !end.cancelled || pressureCtx.Err() != nil {
				t.Fatalf("private stream end: HTTP%d cancelled=%t pressure=%v", end.proto, end.cancelled, pressureCtx.Err())
			}
			if end.remote != initialRemote {
				t.Fatalf("interrupted socket %s, want original subscriber %s", end.remote, initialRemote)
			}
			probe.mu.Lock()
			interruptedWrite := false
			var completedObservation peerSocketWrite
			failedWrites := 0
			for _, write := range probe.writes {
				if write.id == blocked.id {
					completedObservation = write
				}
				if write.remote == end.remote && write.failed {
					failedWrites++
				}
				if write.id == blocked.id && write.remote == end.remote && write.failed && !write.end.After(end.at) {
					interruptedWrite = true
				}
			}
			probe.mu.Unlock()
			if !interruptedWrite {
				t.Fatalf("observed socket Write did not fail before handler return: observed=%+v completed=%+v failed_writes=%d", blocked, completedObservation, failedWrites)
			}
			ledger.add("exact_write_interrupted", "id", blocked.id, "end", completedObservation.end.Sub(ledger.start), "written", completedObservation.written, "handler_end", end.at.Sub(ledger.start))
			if requireOriginSequence(t, f.primary[1], hlc.NodeID{3}) != 1 {
				t.Fatal("held receiver advanced its committed cursor")
			}
			if _, _, evicted := f.data[0].MutationLogStats(); evicted != 0 {
				t.Fatal("retention was lost before the intended branch")
			}
			// The interruption proof is complete. Evicting the retained ring
			// is finite fixture preparation, not part of its elapsed deadline.
			// Cancel completed phases so later work cannot borrow their context.
			cancelPressure()
			probe.boundInitialSend.Store(false)
			// Let the old stream drain normally before releasing Apply. Its
			// replacement has never had the artificial buffer limit.
			if err := initialSocket.SetReadBuffer(drainReadBuffer); err != nil && !errors.Is(err, net.ErrClosed) {
				t.Fatalf("reopen original subscriber receive buffer for drain: %v", err)
			}
			ledger.add("pressure_proof_complete_source_send_control_disabled_for_replacement")
			if evict {
				// The interrupted connection can still deliver already-buffered
				// frames after Apply is released. Evict even the successor of
				// the maximum cursor that connection could possibly supply.
				beforeDisconnect := requireOriginSequence(t, f.primary[0], hlc.NodeID{3})
				for range ringCapacity + 1 {
					if _, _, gone := f.data[0].MutationLogStats(); gone > beforeDisconnect {
						break
					}
					write(ctx, "data:pressure", []byte("later"))
				}
				if _, _, evicted := f.data[0].MutationLogStats(); evicted <= beforeDisconnect {
					t.Fatal("finite fixture failed to evict the committed resume cursor")
				}
			}
			recoveryCtx, cancelRecovery := context.WithTimeout(ctx, phaseTimeout)
			defer cancelRecovery()
			last := requireOriginSequence(t, f.primary[0], hlc.NodeID{3})
			targetCursor = last
			ledger.add("receiver_release_recovery_begin", "target", last)
			releaseApply()
			if evict {
				select {
				case <-snapshotHeader:
				case <-recoveryCtx.Done():
					t.Fatal("missing prefix did not trigger private Snapshot", recoveryCtx.Err())
				}
				select {
				case <-apply.installStarted:
					t.Fatal("unverified Snapshot Header began live installation")
				default:
				}
				if f.primary[1].SnapshotInstallActive() {
					t.Fatal("unverified Snapshot Header fenced the receiver")
				}
				if _, err := f.primary[1].GetVertex(recoveryCtx, &pb.GetVertexRequest{Key: "data:seed"}); err != nil {
					t.Fatal("unverified Snapshot withdrew the committed seed", err)
				}
				// Capture has completed before Header. This one update must be
				// received after the verified image, without another Snapshot.
				write(recoveryCtx, "data:after-snapshot-cut", []byte("tail"))
				last = requireOriginSequence(t, f.primary[0], hlc.NodeID{3})
				targetCursor = last
				releaseSnapshot()
				select {
				case <-apply.installStarted:
				case <-recoveryCtx.Done():
					t.Fatal("verified private Snapshot did not begin installation", recoveryCtx.Err())
				}
				if _, err := f.primary[1].GetVertex(recoveryCtx, &pb.GetVertexRequest{Key: "data:seed"}); connect.CodeOf(err) != connect.CodeFailedPrecondition {
					t.Fatalf("incomplete Snapshot exposed public data: %v", err)
				}
				select {
				case <-apply.installFinished:
					t.Fatal("paused Snapshot install reported verified completion")
				default:
				}
				releaseInstall()
				select {
				case <-apply.installFinished:
				case <-recoveryCtx.Done():
					t.Fatal("verified Snapshot did not reopen publication", recoveryCtx.Err())
				}
				for requireOriginSequence(t, f.primary[1], hlc.NodeID{3}) < last {
					select {
					case <-apply.committed:
					case <-recoveryCtx.Done():
						t.Fatal("post-cut tail did not converge", recoveryCtx.Err())
					}
				}
				for key, want := range map[string][]byte{"data:seed": []byte("seed"), "data:pressure": []byte("later"), "data:after-snapshot-cut": []byte("tail")} {
					got, err := f.primary[1].GetVertex(recoveryCtx, &pb.GetVertexRequest{Key: key})
					if err != nil || !bytes.Equal(got.GetVertex().GetBytes(), want) {
						t.Fatalf("verified image/tail value %q = %v, %v; want %q", key, got, err, want)
					}
				}
				if got := snapshotCalls.Load(); got != 1 {
					t.Fatalf("evicted branch used %d Snapshots, want exactly one", got)
				}
			} else {
				for {
					observedCursor = requireOriginSequence(t, f.primary[1], hlc.NodeID{3})
					if observedCursor >= last {
						break
					}
					select {
					case <-apply.committed:
					case <-recoveryCtx.Done():
						ledger.add("retained_timeout", "cursor", observedCursor, "target", last, "apply_started", apply.applyStarted.Load(), "apply_finished", apply.applyFinished.Load(), "backend_observation", fmt.Sprintf("%+v", applyObservation.snapshot()))
						stacks := make([]byte, 1<<20)
						ledger.stacks = string(stacks[:runtime.Stack(stacks, true)])
						t.Fatal("retained prefix did not converge", recoveryCtx.Err())
					}
				}
				if snapshotCalls.Load() != 0 {
					t.Fatal("retained prefix unnecessarily used Snapshot")
				}
			}
			if requireOriginSequence(t, f.primary[1], hlc.NodeID{3}) < last {
				t.Fatal("recovery did not certify the expected origin frontier")
			}
			select {
			case remote := <-startedRemote:
				if remote == end.remote {
					t.Fatal("recovery reused the pressure-limited socket")
				}
			default:
				t.Fatal("recovery did not open a normal replacement socket")
			}
			if _, err := f.primary[1].GetVertex(recoveryCtx, &pb.GetVertexRequest{Key: "data:seed"}); err != nil {
				t.Fatal("verified recovery did not restore public read", err)
			}
			stopPump()
			ledger.add("test_success", "evicted", evict)
			t.Logf("HTTP/1 private socket Write interrupted before handler return; evicted=%t SnapshotCalls=%d", evict, snapshotCalls.Load())
		})
	}
}

// Independent operator wire fixture: root tests do not import Server internals
// or rely on their signing/serialization helpers to validate the same contract.
type peerOperatorDomain struct {
	Deployment         [16]byte `json:"deployment"`
	NamespaceFormat    string   `json:"namespace_format"`
	AuthMode           string   `json:"auth_mode"`
	SecurityGeneration [16]byte `json:"security_generation"`
	WriterPublicKey    [32]byte `json:"writer_public_key"`
	TrustDigest        [32]byte `json:"trust_digest"`
	CurrentProfile     string   `json:"current_profile,omitempty"`
}

type peerOperatorMember struct {
	ID       [16]byte `json:"id"`
	Identity string   `json:"identity"`
	SPKI     [32]byte `json:"spki"`
	Origin   string   `json:"origin"`
}

type peerOperatorManifest struct {
	Version        uint64               `json:"version"`
	CohortRevision uint64               `json:"cohort_revision"`
	Domain         peerOperatorDomain   `json:"domain"`
	IssuedAt       time.Time            `json:"issued_at"`
	ExpiresAt      time.Time            `json:"expires_at"`
	Members        []peerOperatorMember `json:"members"`
}

type peerSecurityFixture struct {
	servers  [2]*httptest.Server
	runtimes [2]*provider.PeerIdentityRuntime
	primary  [2]*service.LanternService
	configs  [2]provider.PeerIdentityConfig
	manifest peerOperatorManifest
	key      ed25519.PrivateKey
	roots    *x509.CertPool
	certs    [2]tls.Certificate
	data     [2]*service.ServingRuntime
	dataDirs [2]string
}

// All fixture mutations pass through the certified runtime. Its evictions
// count committed positions preceding the current retained suffix.
func (f *peerSecurityFixture) firstSeq(node int) (uint64, bool) {
	length, _, evicted := f.data[node].MutationLogStats()
	return evicted + 1, length > 0
}
func (f *peerSecurityFixture) lastSeq(node int) (uint64, bool) {
	length, _, evicted := f.data[node].MutationLogStats()
	last := evicted + uint64(length)
	return last, last != 0
}

type peerSecurityOptions struct {
	Generation     [16]byte
	CurrentProfile string
	Now            func() time.Time
	TimeBounds     func() (time.Time, time.Time, error)
	Time           func() (provider.PeerTimeObservation, error)
	IssuedBefore   time.Duration
	Mount          func(*peerSecurityFixture, int, *service.ServingRuntime, *http.ServeMux)
	LogOptions     func(int) mutationlog.Options
	Listener       func(int, net.Listener) net.Listener
	OpenData       func(int, string, hlc.NodeID, mutationlog.Options) (*service.ServingRuntime, error)
}

func peerSecurityPEM(t *testing.T, directory, name, kind string, raw []byte) string {
	t.Helper()
	path := filepath.Join(directory, name)
	if err := createPrivateTestFile(path, pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: raw})); err != nil {
		t.Fatal(err)
	}
	return path
}

func peerSecuritySign(t *testing.T, manifest peerOperatorManifest, key ed25519.PrivateKey) []byte {
	t.Helper()
	payload, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(struct {
		Payload   json.RawMessage `json:"payload"`
		Signature []byte          `json:"signature"`
	}{payload, ed25519.Sign(key, append([]byte("lantern.peer.membership.v2\x00"), payload...))})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func newPeerSecurityFixture(t *testing.T, options ...peerSecurityOptions) *peerSecurityFixture {
	t.Helper()
	f := &peerSecurityFixture{}
	dir := t.TempDir()
	pub, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	f.key = private
	publicDER, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	operatorPath := peerSecurityPEM(t, dir, "operator.pub", "PUBLIC KEY", publicDER)
	caPub, caKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Lantern peer test CA"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, caPub, caKey)
	if err != nil {
		t.Fatal(err)
	}
	ca, err = x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	caPath := peerSecurityPEM(t, dir, "ca.pem", "CERTIFICATE", caDER)
	caPEM, err := os.ReadFile(caPath)
	if err != nil {
		t.Fatal(err)
	}
	f.roots = x509.NewCertPool()
	f.roots.AddCert(ca)
	f.manifest = peerOperatorManifest{Version: 1, CohortRevision: 1, Domain: peerOperatorDomain{Deployment: [16]byte{1}, NamespaceFormat: "namespaced-v1", AuthMode: "off", TrustDigest: sha256.Sum256(caPEM)}, IssuedAt: now, ExpiresAt: now.Add(5 * time.Minute)}
	if len(options) != 0 && options[0].IssuedBefore != 0 {
		f.manifest.IssuedAt = now.Add(-options[0].IssuedBefore)
	}
	if len(options) != 0 && options[0].CurrentProfile != "" {
		f.manifest.Domain.AuthMode = "oidc"
		f.manifest.Domain.SecurityGeneration = options[0].Generation
		f.manifest.Domain.CurrentProfile = options[0].CurrentProfile
	}
	for i := range f.servers {
		server := httptest.NewUnstartedServer(nil)
		if len(options) != 0 && options[0].Listener != nil {
			server.Listener = options[0].Listener(i, server.Listener)
		}
		f.servers[i] = server
		identity := "spiffe://lantern.test/node-" + string(rune('a'+i))
		uri, _ := url.Parse(identity)
		certPub, certKey, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		leafTemplate := &x509.Certificate{SerialNumber: big.NewInt(int64(i + 2)),
			NotBefore: now.Add(-time.Minute), NotAfter: now.Add(time.Hour), URIs: []*url.URL{uri},
			IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, KeyUsage: x509.KeyUsageDigitalSignature,
			ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}}
		leafDER, err := x509.CreateCertificate(rand.Reader, leafTemplate, ca, certPub, caKey)
		if err != nil {
			t.Fatal(err)
		}
		leaf, err := x509.ParseCertificate(leafDER)
		if err != nil {
			t.Fatal(err)
		}
		keyDER, err := x509.MarshalPKCS8PrivateKey(certKey)
		if err != nil {
			t.Fatal(err)
		}
		certPath := peerSecurityPEM(t, dir, "cert-"+string(rune('a'+i))+".pem", "CERTIFICATE", leafDER)
		keyPath := peerSecurityPEM(t, dir, "key-"+string(rune('a'+i))+".pem", "PRIVATE KEY", keyDER)
		f.certs[i], err = tls.LoadX509KeyPair(certPath, keyPath)
		if err != nil {
			t.Fatal(err)
		}
		origin := "https://" + server.Listener.Addr().String()
		f.manifest.Members = append(f.manifest.Members, peerOperatorMember{ID: [16]byte{byte(i + 2)}, Identity: identity, SPKI: sha256.Sum256(leaf.RawSubjectPublicKeyInfo), Origin: origin})
		f.configs[i] = provider.PeerIdentityConfig{AuthMode: "off", Deployment: [16]byte{1}, CAFile: caPath, OperatorKeyFile: operatorPath,
			ManifestFile: filepath.Join(dir, "membership-"+string(rune('a'+i))+".json"), StateFile: filepath.Join(dir, "floor-"+string(rune('a'+i))),
			StateMode: "fresh", CertFile: certPath, KeyFile: keyPath, SelfIdentity: identity}
		f.configs[i].AuthMode = f.manifest.Domain.AuthMode
		f.configs[i].SecurityGeneration = f.manifest.Domain.SecurityGeneration
		f.configs[i].WriterPublicKey = f.manifest.Domain.WriterPublicKey
		f.configs[i].CurrentProfile = f.manifest.Domain.CurrentProfile
		if len(options) != 0 {
			f.configs[i].Now, f.configs[i].TimeBounds, f.configs[i].Time = options[0].Now, options[0].TimeBounds, options[0].Time
		}
	}
	raw := peerSecuritySign(t, f.manifest, f.key)
	for i := range f.servers {
		if err := os.WriteFile(f.configs[i].ManifestFile, raw, 0600); err != nil {
			t.Fatal(err)
		}
		runtime, cleanup, err := provider.NewPeerIdentityRuntime(f.configs[i])
		if err != nil {
			t.Fatal(err)
		}
		f.runtimes[i] = runtime
		t.Cleanup(cleanup)
		logOptions := mutationlog.Options{Capacity: 16}
		if len(options) != 0 && options[0].LogOptions != nil {
			logOptions = options[0].LogOptions(i)
		}
		f.dataDirs[i] = filepath.Join(t.TempDir(), "graph")
		nodeID := hlc.NodeID{byte(i + 3)}
		var data *service.ServingRuntime
		if len(options) != 0 && options[0].OpenData != nil {
			data, err = options[0].OpenData(i, f.dataDirs[i], nodeID, logOptions)
		} else {
			graph := provider.NewGraphCache(provider.CacheConfig{CacheSettings: provider.CacheSettings{TTL: time.Hour}}, provider.SearchConfig{})
			data, err = service.OpenGraphDatabase(t.Context(), f.dataDirs[i], nodeID, graph, logOptions, "namespaced-v1")
		}
		f.data[i] = data
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = data.Close() })
		primary := data.Executor().WithDataNamespace()
		f.primary[i] = primary
		peer := data.Replication()
		if err := data.CertifyInstallation(primary, peer); err != nil {
			t.Fatal(err)
		}
		mux := http.NewServeMux()
		mux.Handle(graphv1connect.NewLanternReplicationServiceHandler(service.NewLanternReplicationServiceConnectHandler(peer)))
		if len(options) != 0 && options[0].Mount != nil {
			options[0].Mount(f, i, data, mux)
		}
		server := f.servers[i]
		server.Config.Handler = runtime.ProtectPeerHTTPHandler(mux)
		server.TLS = runtime.TLSConfig()
		server.EnableHTTP2 = true
		server.StartTLS()
		t.Cleanup(server.Close)
	}
	return f
}

func TestPeerSecurityRealConnectAdmissionRemovalAndRestart(t *testing.T) {
	f := newPeerSecurityFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	client := graphv1connect.NewLanternReplicationServiceClient(f.runtimes[1].HTTPClient(), f.servers[0].URL)
	request := func() *connect.Request[pb.PeerStatusRequest] {
		return connect.NewRequest(&pb.PeerStatusRequest{NamespaceFormat: "namespaced-v1"})
	}
	if response, err := client.PeerStatus(ctx, request()); err != nil || response.Msg.GetNamespaceFormat() != "namespaced-v1" {
		t.Fatal("approved mTLS peer failed", err)
	}
	credential := request()
	credential.Header().Set("Authorization", "Bearer "+testToken)
	if _, err := client.PeerStatus(ctx, credential); err == nil {
		t.Fatal("public credential entered workload transport")
	}
	plainClient := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: f.roots, Certificates: []tls.Certificate{f.certs[1]}}}}
	plain := graphv1connect.NewLanternReplicationServiceClient(plainClient, f.servers[0].URL)
	if _, err := plain.PeerStatus(ctx, request()); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatal("missing domain admitted", err)
	}
	wrongDomain := request()
	wrongDomain.Header().Set("Lantern-Peer-Domain", hex.EncodeToString(make([]byte, 32)))
	if _, err := plain.PeerStatus(ctx, wrongDomain); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatal("mixed domain admitted", err)
	}
	if _, err := f.primary[0].PutVertices(ctx, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{{Key: "data:visible"}}}); err != nil {
		t.Fatal(err)
	}
	stream, err := client.Subscribe(ctx, connect.NewRequest(&pb.SubscribeRequest{NamespaceFormat: "namespaced-v1", AcceptReceiptEnvelopes: true}))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stream.Close() }()
	if !stream.Receive() {
		t.Fatal("approved stream did not deliver mutation", stream.Err())
	}
	f.manifest.Version++
	f.manifest.CohortRevision++
	f.manifest.Members = f.manifest.Members[:1]
	raw := peerSecuritySign(t, f.manifest, f.key)
	if err := os.WriteFile(f.configs[0].ManifestFile, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err := f.runtimes[0].ReloadMembership(); err != nil {
		t.Fatal(err)
	}
	if stream.Receive() || stream.Err() == nil {
		t.Fatal("removed workload retained active stream")
	}
	if _, err := client.PeerStatus(ctx, request()); err == nil {
		t.Fatal("removed workload opened another RPC")
	}
	if err := os.WriteFile(f.configs[1].ManifestFile, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err := f.runtimes[1].ReloadMembership(); err != nil {
		t.Fatal(err)
	}
	if _, err := f.runtimes[1].ApprovedOrigins(); err == nil {
		t.Fatal("locally removed replica retained outbound authority")
	}
}

type withdrawalDiscovery struct {
	replication.PeerSource
	entered, step chan struct{}
	results       chan withdrawalResolution
}

type withdrawalResolution struct {
	peers []string
	err   error
}

func (s withdrawalDiscovery) Resolve(ctx context.Context) ([]string, error) {
	return s.poll(ctx, s.PeerSource.Resolve)
}

func (s withdrawalDiscovery) ResolvePumpPeers(ctx context.Context) ([]string, error) {
	if pump, ok := s.PeerSource.(interface {
		ResolvePumpPeers(context.Context) ([]string, error)
	}); ok {
		return s.poll(ctx, pump.ResolvePumpPeers)
	}
	return s.Resolve(ctx)
}

func (s withdrawalDiscovery) poll(ctx context.Context, resolve func(context.Context) ([]string, error)) ([]string, error) {
	select {
	case s.entered <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	select {
	case <-s.step:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	peers, err := resolve(ctx)
	s.results <- withdrawalResolution{peers, err}
	return peers, err
}

type withdrawalApply struct {
	*service.LanternService
	held    chan context.Context
	unwind  <-chan struct{}
	settled chan withdrawalSettlement
	calls   atomic.Uint32
}

type withdrawalSettlement struct {
	seq uint64
	err error
}

func (a *withdrawalApply) ApplyMutation(ctx context.Context, m *pb.Mutation) error {
	call := a.calls.Add(1)
	err := a.LanternService.ApplyMutation(ctx, m)
	if m.GetSeq() == 2 && call == 2 && err == nil {
		// The mutation has committed, but the receive frame still belongs to
		// this worker until its synchronous Apply callback returns.
		a.held <- ctx
		<-a.unwind
	}
	a.settled <- withdrawalSettlement{m.GetSeq(), err}
	return err
}

type withdrawalMetrics struct {
	snapshotCountMetrics
	connects atomic.Uint32
}

func (m *withdrawalMetrics) OnPumpConnect(string) { m.connects.Add(1) }

func receiveWithdrawalPhase[T any](t *testing.T, ctx context.Context, events <-chan T, phase string) T {
	t.Helper()
	select {
	case event := <-events:
		return event
	case <-ctx.Done():
		t.Fatalf("waiting for %s: %v", phase, ctx.Err())
		var zero T
		return zero
	}
}

func TestPeerSecurityPumpDrainsSelectedLocalWithdrawal(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	var timeUnavailable atomic.Bool
	f := newPeerSecurityFixture(t, peerSecurityOptions{Now: time.Now, TimeBounds: func() (time.Time, time.Time, error) {
		if timeUnavailable.Load() {
			return time.Time{}, time.Time{}, errors.New("test time unavailable")
		}
		now := time.Now()
		return now, now, nil
	}})
	const namespace = "namespaced-v1"
	member := f.runtimes[1]
	remote := f.servers[0].URL
	resolver := provider.NewWorkloadPeerResolver(member)
	discovery := withdrawalDiscovery{
		PeerSource: resolver.Source, entered: make(chan struct{}), step: make(chan struct{}),
		results: make(chan withdrawalResolution, 1),
	}
	transport, err := provider.NewWorkloadPeerTransport(member, provider.NetConfig{MaxSendMsgBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	unwind := sync.OnceFunc(func() { close(release) })
	apply := &withdrawalApply{
		LanternService: f.primary[1], held: make(chan context.Context, 1), unwind: release,
		settled: make(chan withdrawalSettlement, 8),
	}
	metrics := &withdrawalMetrics{}
	installer := replication.NewCertifiedGraphOnlySnapshotInstaller(f.primary[1], graphSnapshotSpoolConfig(t), nil)
	pump := replication.NewPump(replication.Config{
		Source: discovery, PeerTransport: transport, NamespaceFormat: namespace, NodeID: f.data[1].NodeID(),
		DiscoveryInterval: time.Millisecond, BackoffMin: time.Hour, BackoffMax: time.Hour,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Metrics: metrics,
	}, apply, installer)
	done := make(chan struct{})
	var runErr error
	go func() {
		defer close(done)
		runErr = pump.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		unwind()
		select {
		case <-done:
			if runErr != nil {
				t.Error(runErr)
			}
		case <-time.After(5 * time.Second):
			t.Error("Pump did not join after cancellation")
		}
	})
	receiveWithdrawalPhase(t, ctx, discovery.entered, "initial discovery")
	step := func() withdrawalResolution {
		t.Helper()
		select {
		case discovery.step <- struct{}{}:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		out := receiveWithdrawalPhase(t, ctx, discovery.results, "resolve result")
		// Entering the next Resolve proves Run already handled this result.
		receiveWithdrawalPhase(t, ctx, discovery.entered, "reconciled discovery")
		return out
	}
	resolve := func(phase string, want ...string) {
		t.Helper()
		got := step()
		if got.err != nil || !slices.Equal(got.peers, want) {
			t.Fatalf("%s: discovery = %v/%v, want %v", phase, got.peers, got.err, want)
		}
		t.Logf("WITHDRAWAL %s discovery_peers=%d", phase, len(want))
	}
	manifest := f.manifest
	reload := func(members ...peerOperatorMember) {
		t.Helper()
		manifest.Version++
		if !slices.Equal(manifest.Members, members) {
			manifest.CohortRevision++
		}
		manifest.Members = members
		if err := os.WriteFile(f.configs[1].ManifestFile, peerSecuritySign(t, manifest, f.key), 0600); err != nil {
			t.Fatal(err)
		}
		if err := member.ReloadMembership(); err != nil {
			t.Fatal(err)
		}
	}
	write := func(key string) {
		t.Helper()
		if _, err := f.primary[0].PutVertex(ctx, &pb.PutVertexRequest{
			Vertex: &pb.Vertex{Key: key, Value: &pb.Vertex_String_{String_: key}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	settled := func(seq uint64) {
		t.Helper()
		result := receiveWithdrawalPhase(t, ctx, apply.settled, "settled Apply")
		if result.seq != seq || result.err != nil {
			t.Fatalf("Apply sequence %d = %+v", seq, result)
		}
	}
	drain := func() {
		t.Helper()
		poll := time.NewTicker(time.Millisecond)
		defer poll.Stop()
		for {
			regular, frames, dense, refused := transport.MutationReceiveSample()
			if len(pump.Snapshot()) == 0 && regular == 0 && frames == 0 && dense == 0 && refused == 0 {
				return
			}
			receiveWithdrawalPhase(t, ctx, poll.C, "worker and receive credit drain")
		}
	}
	checkHeld := func(phase string) {
		t.Helper()
		regular, frames, dense, refused := transport.MutationReceiveSample()
		rows := pump.Snapshot()
		if len(rows) != 1 || rows[0].Address != remote || regular <= 0 || frames != 1 || dense != 0 || refused != 0 ||
			apply.calls.Load() != 2 || metrics.connects.Load() != 2 {
			t.Fatalf("%s: worker/credit changed: rows=%v bytes=%d frames=%d dense=%d refused=%d calls=%d connects=%d",
				phase, rows, regular, frames, dense, refused, apply.calls.Load(), metrics.connects.Load())
		}
		t.Logf("WITHDRAWAL %s workers=1 frames=%d receive_bytes=%d", phase, frames, regular)
	}
	origin := f.data[0].NodeID()
	checkCut := func(key string, seq, revision uint64) {
		t.Helper()
		read, err := f.primary[1].GetVertex(ctx, &pb.GetVertexRequest{Key: key})
		originSeq, originErr := f.primary[1].CommittedOriginSequence(ctx, origin)
		last, found := f.lastSeq(1)
		if err != nil || originErr != nil || read.GetVertex().GetString_() != key || originSeq != seq ||
			!found || last != seq || f.data[1].GraphStore().CommittedRevision() != revision {
			t.Fatalf("committed cut for %q: origin=%d relay=%d revision=%d read=%v errors=%v/%v",
				key, originSeq, last, f.data[1].GraphStore().CommittedRevision(), read, err, originErr)
		}
	}

	resolve("initial", remote)
	write("data:pump-before")
	settled(1)
	reload(f.manifest.Members[1])
	resolve("ordinary-remote-removal")
	if err := member.CheckWorkload(ctx); err != nil {
		t.Fatal("remote removal withdrew local authority", err)
	}
	drain()
	reload(f.manifest.Members...)
	resolve("ordinary-remote-return", remote)
	const heldKey = "data:pump-withdrawal"
	before := f.data[1].GraphStore().CommittedRevision()
	write(heldKey)
	worker := receiveWithdrawalPhase(t, ctx, apply.held, "committed Apply with borrowed frame")
	checkCut(heldKey, 2, before+1)
	checkHeld("before-withdrawal")

	// Neither an invalid file nor a validly signed older self-excluding
	// roster can select a new desired set.
	older := f.manifest
	older.Members = older.Members[:1]
	for _, raw := range [][]byte{[]byte("invalid signed roster"), peerSecuritySign(t, older, f.key)} {
		if err := os.WriteFile(f.configs[1].ManifestFile, raw, 0600); err != nil {
			t.Fatal(err)
		}
		if err := member.ReloadMembership(); err == nil {
			t.Fatal("invalid or stale roster was accepted")
		}
	}
	resolve("rejected-reloads", remote)
	timeUnavailable.Store(true)
	if got := step(); got.err == nil || len(got.peers) != 0 || worker.Err() != nil {
		t.Fatalf("unavailable discovery did not retain its old worker: %+v, worker=%v", got, worker.Err())
	}
	checkHeld("temporarily-unavailable")
	timeUnavailable.Store(false)

	reload(f.manifest.Members[0])
	if _, err := member.ApprovedOrigins(); err == nil || member.CheckWorkload(ctx) == nil {
		t.Fatal("selected local withdrawal retained transport authority")
	}
	if _, err := resolver.Source.Resolve(ctx); err == nil {
		t.Fatal("ordinary discovery no longer fails closed after withdrawal")
	}
	for i, runtime := range f.runtimes {
		client := graphv1connect.NewLanternReplicationServiceClient(runtime.HTTPClient(), f.servers[1-i].URL)
		if _, err := client.PeerStatus(ctx, connect.NewRequest(&pb.PeerStatusRequest{NamespaceFormat: namespace})); err == nil {
			t.Fatalf("signed transport admitted PeerStatus in direction %d after local withdrawal", i)
		}
	}
	t.Logf("WITHDRAWAL selected version=%d inbound_denied=true outbound_denied=true", manifest.Version)
	got := step()
	checkHeld("selected-withdrawal-unwinding")
	if got.err != nil || len(got.peers) != 0 || !errors.Is(worker.Err(), context.Canceled) {
		t.Fatalf("selected local withdrawal kept the worker: discovery=%+v worker_context=%v", got, worker.Err())
	}
	checkCut(heldKey, 2, before+1)

	reload(f.manifest.Members...)
	resolve("authorized-rejoin-during-unwind", remote)
	checkHeld("rejoin-still-owns-old-slot")
	const afterKey = "data:pump-rejoined"
	write(afterKey)
	unwind()
	settled(2)
	settled(3) // Starts from the committed cursor without another discovery result.
	checkCut(afterKey, 3, before+2)

	reload(f.manifest.Members[0])
	resolve("withdrawal-without-rejoin")
	drain()
	if apply.calls.Load() != 3 || metrics.connects.Load() != 3 || metrics.snapshots.Load() != 0 {
		t.Fatalf("rejoin duplicated workers or Apply: connects=%d apply=%d snapshots=%d",
			metrics.connects.Load(), apply.calls.Load(), metrics.snapshots.Load())
	}
	t.Log("WITHDRAWAL drained workers=0 mutation_frames=0 origin=3 relay=3 apply_calls=3 connections=3")
}

func TestPeerSecurityOriginPointStatusOverPrivateTLS(t *testing.T) {
	f := newPeerSecurityFixture(t, peerSecurityOptions{
		Mount: func(f *peerSecurityFixture, i int, runtime *service.ServingRuntime, _ *http.ServeMux) {
			runtime.Replication().WithSearchConfig(f.primary[i])
		},
	})
	ctx := t.Context()
	const namespace = "namespaced-v1"
	responder, foreign, absent := f.data[0].NodeID(), hlc.NodeID{0x70}, hlc.NodeID{0x71}
	client := graphv1connect.NewLanternReplicationServiceClient(f.runtimes[1].HTTPClient(), f.servers[0].URL)
	self := &pb.PeerStatusRequest{NamespaceFormat: namespace, OriginScope: &pb.PeerStatusRequest_ResponderOriginOnly{ResponderOriginOnly: true}}
	point := func(origin hlc.NodeID) *pb.PeerStatusRequest {
		return &pb.PeerStatusRequest{NamespaceFormat: namespace, OriginScope: &pb.PeerStatusRequest_Origin{Origin: origin[:]}}
	}
	get := func(req *pb.PeerStatusRequest) *pb.PeerStatusResponse {
		t.Helper()
		resp, err := client.PeerStatus(ctx, connect.NewRequest(req))
		if err != nil {
			t.Fatal(err)
		}
		return resp.Msg
	}
	if status := get(self); len(status.GetOrigins()) != 0 || !bytes.Equal(status.GetSelfOrigin(), responder[:]) {
		t.Fatalf("fresh responder status = %v", status)
	}
	if _, err := f.primary[0].PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "data:local"}}); err != nil {
		t.Fatal(err)
	}
	stamp := &pb.HLCTimestamp{WallNs: time.Now().UnixNano(), NodeId: foreign[:]}
	if err := f.primary[0].ApplyMutation(ctx, &pb.Mutation{
		Origin: foreign[:], Seq: 1, Hlc: stamp, NamespaceFormat: namespace,
		Op: &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{
			Vertex: &pb.Vertex{Key: "data:relayed"},
		}}},
	}); err != nil {
		t.Fatal(err)
	}
	whole := get(&pb.PeerStatusRequest{NamespaceFormat: namespace})
	if len(whole.GetOrigins()) != 2 || whole.GetSearchConfigFingerprint() == "" {
		t.Fatalf("complete PeerStatus = %v", whole)
	}
	expected := make(map[hlc.NodeID]*pb.OriginState)
	for _, row := range whole.GetOrigins() {
		expected[hlc.NodeID(row.GetOrigin())] = row
	}
	if !proto.Equal(expected[foreign].GetLastHlc(), stamp) {
		t.Fatalf("relayed Origin lost its accepted HLC: %v", expected[foreign])
	}
	check := func(status *pb.PeerStatusResponse, want *pb.OriginState) {
		t.Helper()
		if status.GetNamespaceFormat() != whole.GetNamespaceFormat() ||
			status.GetRequiredSnapshotFormat() != whole.GetRequiredSnapshotFormat() ||
			status.GetSearchConfigFingerprint() != whole.GetSearchConfigFingerprint() ||
			!bytes.Equal(status.GetSelfOrigin(), whole.GetSelfOrigin()) {
			t.Fatalf("point PeerStatus changed readiness metadata: %v", status)
		}
		if origins := status.GetOrigins(); want == nil && len(origins) != 0 ||
			want != nil && (len(origins) != 1 || !proto.Equal(origins[0], want)) {
			t.Fatalf("point PeerStatus Origins = %v, want %v", origins, want)
		}
	}
	check(get(self), expected[responder])
	check(get(point(foreign)), expected[foreign])
	check(get(point(absent)), nil)
	for _, invalid := range []*pb.PeerStatusRequest{
		point(hlc.NodeID{}),
		{NamespaceFormat: namespace, OriginScope: &pb.PeerStatusRequest_Origin{Origin: []byte{1}}},
		{NamespaceFormat: namespace, OriginScope: &pb.PeerStatusRequest_ResponderOriginOnly{}},
	} {
		if _, err := client.PeerStatus(ctx, connect.NewRequest(invalid)); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Fatalf("invalid point selection admitted: %v", err)
		}
	}
	unauthorized := connect.NewRequest(point(foreign))
	unauthorized.Header().Set("Authorization", "Bearer "+testToken)
	if _, err := client.PeerStatus(ctx, unauthorized); err == nil {
		t.Fatal("public credential entered the private point lookup")
	}
}

func TestPeerSecurityRefusesRollbackAcrossProcessReconstruction(t *testing.T) {
	f := newPeerSecurityFixture(t)
	// Use a third independent state path so live fixture ownership is preserved.
	config := f.configs[0]
	config.StateFile = filepath.Join(t.TempDir(), "restart-floor")
	runtime, cleanup, err := provider.NewPeerIdentityRuntime(config)
	if err != nil {
		t.Fatal(err)
	}
	f.manifest.Version++
	newer := peerSecuritySign(t, f.manifest, f.key)
	if err := os.WriteFile(config.ManifestFile, newer, 0600); err != nil {
		t.Fatal(err)
	}
	if err := runtime.ReloadMembership(); err != nil {
		t.Fatal(err)
	}
	cleanup()
	f.manifest.Version--
	if err := os.WriteFile(config.ManifestFile, peerSecuritySign(t, f.manifest, f.key), 0600); err != nil {
		t.Fatal(err)
	}
	config.StateMode = "resume"
	if runtime, cleanup, err := provider.NewPeerIdentityRuntime(config); err == nil || runtime != nil || cleanup != nil {
		t.Fatal("operator file rolled persisted floor backward", err)
	}
	if err := os.WriteFile(config.ManifestFile, newer, 0600); err != nil {
		t.Fatal(err)
	}
	runtime, cleanup, err = provider.NewPeerIdentityRuntime(config)
	if err != nil {
		t.Fatal("current signed checkpoint restart failed", err)
	}
	defer cleanup()
	if _, err := runtime.ApprovedOrigins(); err != nil {
		t.Fatal(err)
	}
}

func TestPeerSecurityIdleSubscribeFlushesHeadersWithoutAnEvent(t *testing.T) {
	f := newPeerSecurityFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	client := graphv1connect.NewLanternReplicationServiceClient(f.runtimes[1].HTTPClient(), f.servers[0].URL)
	// Bound only the opening handshake. An empty log must not need a Mutation
	// to finish Subscribe, nor should opening fabricate a protobuf event.
	opening := time.AfterFunc(500*time.Millisecond, cancel)
	stream, err := client.Subscribe(ctx, connect.NewRequest(&pb.SubscribeRequest{NamespaceFormat: "namespaced-v1", AcceptReceiptEnvelopes: true}))
	opening.Stop()
	if err != nil {
		t.Fatal("empty private subscription did not open promptly", err)
	}
	defer func() { _ = stream.Close() }()
	first := make(chan bool, 1)
	go func() { first <- stream.Receive() }()
	select {
	case <-first:
		t.Fatal("idle subscription emitted a synthetic frame", stream.Err())
	case <-time.After(30 * time.Millisecond):
	}
	if _, err := f.primary[0].PutVertices(ctx, &pb.PutVerticesRequest{Vertices: []*pb.Vertex{{Key: "data:first", Value: &pb.Vertex_String_{String_: "committed"}}}}); err != nil {
		t.Fatal(err)
	}
	select {
	case received := <-first:
		if !received {
			t.Fatal("first real mutation missing", stream.Err())
		}
		mutation := stream.Msg().GetMutation()
		if mutation == nil || mutation.Seq != 1 || len(mutation.GetOp().GetReplicatedPutVertices().GetEntries()) != 1 || mutation.GetOp().GetReplicatedPutVertices().Entries[0].GetLive().GetKey() != "data:first" {
			t.Fatal("mutation/cursor changed", stream.Msg())
		}
	case <-ctx.Done():
		t.Fatal("real mutation was not delivered", ctx.Err())
	}
	cancel()
	if stream.Receive() || connect.CodeOf(stream.Err()) != connect.CodeCanceled {
		t.Fatal("cancel did not release the idle stream", stream.Err())
	}
	rejected, err := client.Subscribe(t.Context(), connect.NewRequest(&pb.SubscribeRequest{NamespaceFormat: "namespaced-v1", FromSeqPerOrigin: map[string]uint64{"malformed": 1}, AcceptReceiptEnvelopes: true}))
	if err == nil {
		defer func() { _ = rejected.Close() }()
		if rejected.Receive() || connect.CodeOf(rejected.Err()) != connect.CodeInvalidArgument {
			t.Fatal("malformed cursor admitted", rejected.Err())
		}
	} else if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatal(err)
	}
}

// Origin authorization is covered by the OIDC Head-managed real-wire cases.
// Here the same immutable accepted effects cross the OFF operator mTLS peer plane,
// including an actual Subscribe gap repaired by private Snapshot.
func TestPeerSecurityEdgeOnlyHistorySubscribeSnapshotAndTombstoneRealConnect(t *testing.T) {
	var graphs [2]*graphcache.GraphCache[string, *pb.Vertex]
	var snapshots atomic.Int32
	f := newPeerSecurityFixture(t, peerSecurityOptions{Mount: func(f *peerSecurityFixture, index int, runtime *service.ServingRuntime, mux *http.ServeMux) {
		graphs[index] = runtime.GraphCache()
		graphs[index].RetainDanglingEdgeHistory()
		f.primary[index].WithTombstoneTTL(time.Hour)
		if index == 0 {
			peer := runtime.Replication()
			_, handler := graphv1connect.NewLanternReplicationServiceHandler(service.NewLanternReplicationServiceConnectHandler(peer))
			mux.Handle("/graph.v1.LanternReplicationService/Snapshot", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { snapshots.Add(1); handler.ServeHTTP(w, r) }))
		}
	}})
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	origin := hlc.NodeID{9}
	apply := func(seq uint64, op *pb.MutationOp) {
		t.Helper()
		ts := &pb.HLCTimestamp{WallNs: time.Now().UnixNano(), NodeId: origin[:]}
		if err := f.primary[0].ApplyMutation(ctx, &pb.Mutation{NamespaceFormat: "namespaced-v1", Seq: seq, Origin: origin[:], Hlc: ts, Op: op}); err != nil {
			t.Fatal(err)
		}
	}
	apply(1, &pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_PutEdge{PutEdge: &pb.PutEdgeRequest{Edge: &pb.Edge{Tail: "data:tail", Head: "data:head", Weight: 2}}}})
	apply(2, &pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_AddEdge{AddEdge: &pb.AddEdgeRequest{Edge: &pb.Edge{Tail: "data:tail", Head: "data:head", Weight: 3}}}})
	transport, err := provider.NewWorkloadPeerTransport(f.runtimes[1], provider.NetConfig{})
	if err != nil {
		t.Fatal(err)
	}
	start := func() (context.CancelFunc, <-chan error) {
		pctx, stop := context.WithCancel(ctx)
		done := make(chan error, 1)
		pump := replication.NewPump(replication.Config{NodeID: hlc.NodeID{4}, NamespaceFormat: "namespaced-v1", Peers: []string{f.servers[0].URL}, PeerTransport: transport, BackoffMin: 10 * time.Millisecond, BackoffMax: 20 * time.Millisecond}, f.primary[1], replication.NewGraphOnlySnapshotInstaller(f.primary[1], graphs[1], graphSnapshotSpoolConfig(t)))
		go func() { done <- pump.Run(pctx) }()
		return stop, done
	}
	wait := func(message string, condition func() bool) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for !condition() && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if !condition() {
			t.Fatal(message)
		}
	}
	stop, done := start()
	wait("private Subscribe did not apply sources", func() bool { return requireOriginSequence(t, f.primary[1], origin) == 2 })
	stop()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	assertHiddenHistory := func() {
		t.Helper()
		if _, ok := graphs[1].GetVertex("data:head"); ok {
			t.Fatal("peer fabricated/revived head")
		}
		if _, ok := graphs[1].GetWeight("data:tail", "data:head"); ok {
			t.Fatal("dangling Edge exposed")
		}
		rows := graphs[1].SnapshotReplication().Graph.Edges
		if len(rows) != 1 || len(rows[0].Contributions) != 2 {
			t.Fatal("private accepted history lost", rows)
		}
	}
	assertHiddenHistory()
	for _, graph := range graphs {
		gctx, gcancel := context.WithCancel(ctx)
		ended := make(chan struct{})
		graph.SetGCHooks(nil, func(time.Duration) { gcancel() })
		go func() { defer close(ended); graph.Watch(gctx, time.Millisecond) }()
		select {
		case <-ended:
		case <-ctx.Done():
			gcancel()
			t.Fatal(ctx.Err())
		}
	}
	assertHiddenHistory()
	// Evict the original relay log window. The next pump must use Snapshot,
	// whose graph contains pending sources but neither missing endpoint.
	for i := range 20 {
		if _, err := f.primary[0].PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: fmt.Sprintf("data:noise:%02d", i)}}); err != nil {
			t.Fatal(err)
		}
	}
	stop, done = start()
	wait("private Snapshot did not repair the gap", func() bool {
		return snapshots.Load() > 0 && requireOriginSequence(t, f.primary[1], hlc.NodeID{3}) == 20
	})
	assertHiddenHistory()
	for _, key := range []string{"data:tail", "data:head"} {
		if _, err := f.primary[0].PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: key}}); err != nil {
			t.Fatal(err)
		}
	}
	wait("explicit endpoints did not expose original converged sources", func() bool { weight, ok := graphs[1].GetWeight("data:tail", "data:head"); return ok && weight == 5 })
	if _, err := f.primary[0].DeleteVertex(ctx, &pb.DeleteVertexRequest{Key: "data:head"}); err != nil {
		t.Fatal(err)
	}
	wait("Vertex tombstone did not replicate", func() bool { return requireOriginSequence(t, f.primary[1], hlc.NodeID{3}) == 23 })
	apply(3, &pb.MutationOp{NoEndpointCreation: true, Op: &pb.MutationOp_AddEdge{AddEdge: &pb.AddEdgeRequest{Edge: &pb.Edge{Tail: "data:tail", Head: "data:head", Weight: 1}}}})
	wait("post-tombstone Edge-only Add did not replicate", func() bool { return requireOriginSequence(t, f.primary[1], origin) == 3 })
	if _, ok := graphs[1].GetVertex("data:head"); ok {
		t.Fatal("accepted Edge revived tombstoned head")
	}
	if _, ok := graphs[1].GetWeight("data:tail", "data:head"); ok {
		t.Fatal("post-tombstone dangling Edge exposed")
	}
	stop()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestCurrentDataPeerIntervalRecoveryOverPrivateTLS(t *testing.T) {
	var mu sync.RWMutex
	low := time.Now().UTC().Add(2 * time.Second)
	high := low.Add(time.Second)
	unavailable := false
	bounds := func() (time.Time, time.Time, error) {
		mu.RLock()
		defer mu.RUnlock()
		if unavailable {
			return time.Time{}, time.Time{}, fmt.Errorf("no qualified interval")
		}
		return low, high, nil
	}
	now := func() time.Time {
		_, high, err := bounds()
		if err != nil {
			return time.Unix(0, int64(^uint64(0)>>1)).UTC()
		}
		return high
	}
	clockID := new(byte)
	started := time.Now()
	observe := func() (provider.PeerTimeObservation, error) {
		low, high, err := bounds()
		if err != nil {
			return nil, err
		}
		return peerWireObservation{clockID, low, high, time.Since(started)}, nil
	}
	f := newPeerSecurityFixture(t, peerSecurityOptions{Generation: [16]byte{7}, CurrentProfile: "current-v2:abababababababababababababababababababababababababababababababab", Now: now, TimeBounds: bounds, Time: observe})
	client := graphv1connect.NewLanternReplicationServiceClient(f.runtimes[0].HTTPClient(), f.servers[1].URL)
	check := func(want bool) {
		t.Helper()
		_, err := client.PeerStatus(t.Context(), connect.NewRequest(&pb.PeerStatusRequest{NamespaceFormat: "namespaced-v1"}))
		if (err == nil) != want {
			t.Fatal("current data TLS interval admission", want, err)
		}
	}
	before := make([][]byte, len(f.configs))
	for i, cfg := range f.configs {
		var err error
		before[i], err = os.ReadFile(cfg.StateFile)
		if err != nil {
			t.Fatal(err)
		}
		if f.runtimes[i].TLSConfig().Time == nil {
			t.Fatal("current TLS lost qualified verification clock")
		}
	}
	check(true)
	mu.Lock()
	low = low.Add(time.Millisecond)
	high = high.Add(-time.Millisecond)
	mu.Unlock()
	check(true)
	mu.Lock()
	unavailable = true
	mu.Unlock()
	check(false)
	for _, r := range f.runtimes {
		if _, err := r.ApprovedOrigins(); err == nil || r.ReloadMembership() == nil || r.CheckWorkload(t.Context()) == nil {
			t.Fatal("source loss retained workload authority")
		}
	}
	mu.Lock()
	unavailable = false
	mu.Unlock()
	check(true)
	for i, cfg := range f.configs {
		if r := f.runtimes[i]; r.ReloadMembership() != nil || r.CheckWorkload(t.Context()) != nil {
			t.Fatal("qualified interval did not recover data workload")
		}
		after, err := os.ReadFile(cfg.StateFile)
		if err != nil || string(before[i]) != string(after) {
			t.Fatal("interval recovery changed signed checkpoint", err)
		}
	}
}

// Controlled mechanism input only, never native-source qualification evidence.
type peerWireObservation struct {
	owner     *byte
	low, high time.Time
	elapsed   time.Duration
}

func (o peerWireObservation) Bounds() (time.Time, time.Time) { return o.low, o.high }
func (o peerWireObservation) ElapsedSince(prior provider.PeerTimeObservation) (time.Duration, error) {
	p, ok := prior.(peerWireObservation)
	if !ok || o.owner != p.owner || o.elapsed < p.elapsed {
		return 0, fmt.Errorf("foreign or backward test observation")
	}
	return o.elapsed - p.elapsed, nil
}

func TestOFFQualifiedPrivateRPCOriginalBudgetOverTLS(t *testing.T) {
	var mu sync.Mutex
	base := time.Now().UTC().Add(2 * time.Second)
	low, high := base, base.Add(2*time.Second)
	elapsed := time.Duration(0)
	id := new(byte)
	bounds := func() (time.Time, time.Time, error) { mu.Lock(); defer mu.Unlock(); return low, high, nil }
	observe := func() (provider.PeerTimeObservation, error) {
		mu.Lock()
		defer mu.Unlock()
		return peerWireObservation{id, low, high, elapsed}, nil
	}
	now := func() time.Time { _, h, _ := bounds(); return h }
	entered, joined := make(chan struct{}), make(chan struct{})
	f := newPeerSecurityFixture(t, peerSecurityOptions{Now: now, TimeBounds: bounds, Time: observe, IssuedBefore: 2 * time.Minute, Mount: func(_ *peerSecurityFixture, i int, _ *service.ServingRuntime, mux *http.ServeMux) {
		if i != 1 {
			return
		}
		mux.HandleFunc("/budget", func(w http.ResponseWriter, r *http.Request) {
			defer close(joined)
			w.WriteHeader(http.StatusOK)
			if _, err := w.Write([]byte("ready")); err != nil {
				return
			}
			if err := http.NewResponseController(w).Flush(); err != nil {
				return
			}
			close(entered)
			<-r.Context().Done()
		})
	}})
	response, err := f.runtimes[0].HTTPClient().Get(f.servers[1].URL + "/budget")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	<-entered
	ready := make([]byte, 5)
	if _, err = io.ReadFull(response.Body, ready); err != nil || string(ready) != "ready" {
		t.Fatal(err, string(ready))
	}
	mu.Lock()
	high = base
	elapsed = 30 * time.Second
	mu.Unlock()
	if _, err = response.Body.Read(make([]byte, 1)); err == nil {
		t.Fatal("UTC tightening renewed original private RPC")
	}
	select {
	case <-joined:
	case <-time.After(2 * time.Second):
		t.Fatal("native expiry did not interrupt/join handler")
	}
	// A fresh RPC receives a fresh budget; no Store fault was latched by narrowing.
	client := graphv1connect.NewLanternReplicationServiceClient(f.runtimes[0].HTTPClient(), f.servers[1].URL)
	if _, err = client.PeerStatus(t.Context(), connect.NewRequest(&pb.PeerStatusRequest{NamespaceFormat: "namespaced-v1"})); err != nil {
		t.Fatal("honest narrowing poisoned future OFF admission", err)
	}
	leaf := f.certs[0].Leaf
	if leaf == nil {
		leaf, err = x509.ParseCertificate(f.certs[0].Certificate[0])
		if err != nil {
			t.Fatal(err)
		}
	}
	mu.Lock()
	low = leaf.NotBefore.Add(-time.Nanosecond)
	high = leaf.NotBefore.Add(time.Second)
	mu.Unlock()
	if f.runtimes[0].CheckWorkload(t.Context()) == nil {
		t.Fatal("self NotBefore checked against high only")
	}
	mu.Lock()
	low = leaf.NotBefore
	mu.Unlock()
	if err = f.runtimes[0].CheckWorkload(t.Context()); err != nil {
		t.Fatal("NotBefore equality refused", err)
	}
	mu.Lock()
	low = leaf.NotAfter.Add(-time.Second)
	high = leaf.NotAfter
	mu.Unlock()
	if f.runtimes[0].CheckWorkload(t.Context()) == nil {
		t.Fatal("self expiry equality admitted")
	}
}

func TestOFFPrivatePostBodyReleasesOnOriginalBudgetOverTLS(t *testing.T) {
	for _, major := range []int{1, 2} {
		t.Run(fmt.Sprintf("HTTP%d", major), func(t *testing.T) {
			var mu sync.Mutex
			base := time.Now().UTC().Add(2 * time.Second)
			elapsed := time.Duration(0)
			owner := new(byte)
			observe := func() (provider.PeerTimeObservation, error) {
				mu.Lock()
				defer mu.Unlock()
				return peerWireObservation{owner, base, base, elapsed}, nil
			}
			entered := make(chan error, 1)
			finished := make(chan error, 1)
			const path = "/body-lifetime"
			fixture := newPeerSecurityFixture(t, peerSecurityOptions{
				Now: func() time.Time { return base }, Time: observe, IssuedBefore: 2 * time.Minute,
				Mount: func(_ *peerSecurityFixture, i int, _ *service.ServingRuntime, mux *http.ServeMux) {
					if i != 1 {
						return
					}
					mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
						if r.Header.Get("Test-Request") == "blocked" {
							var first, last [1]byte
							_, err := io.ReadFull(r.Body, first[:])
							entered <- err
							if err == nil {
								_, err = io.ReadFull(r.Body, last[:])
							}
							finished <- err
							return
						}
						body, err := io.ReadAll(r.Body)
						if err != nil || string(body) != "ok" || r.Context().Err() != nil {
							t.Errorf("healthy peer lost request body or admission: %q, %v, %v", body, err, r.Context().Err())
							w.WriteHeader(http.StatusInternalServerError)
							return
						}
						if r.Header.Get("Test-Request") == "exhausted" {
							_ = connect.NewErrorWriter().Write(w, r, connect.NewError(connect.CodeResourceExhausted, errors.New("fixture capacity")))
							return
						}
						_, _ = io.WriteString(w, "ok")
					})
				},
			})
			domain, err := json.Marshal(fixture.manifest.Domain)
			if err != nil {
				t.Fatal(err)
			}
			digest := sha256.Sum256(append([]byte("lantern.peer.domain.v1\x00"), domain...))
			protocols := new(http.Protocols)
			protocols.SetHTTP1(major == 1)
			protocols.SetHTTP2(major == 2)
			transport := &http.Transport{Protocols: protocols, TLSClientConfig: &tls.Config{
				MinVersion: tls.VersionTLS13, RootCAs: fixture.roots, Certificates: []tls.Certificate{fixture.certs[0]},
			}}
			t.Cleanup(transport.CloseIdleConnections)
			// The real peer client has its own deadline watcher. A plain native
			// TLS client proves the server releases the read independently.
			client := &http.Client{Transport: transport}
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			makeRequest := func(ctx context.Context, name string, body io.Reader) *http.Request {
				t.Helper()
				req, err := http.NewRequestWithContext(ctx, http.MethodPost, fixture.servers[1].URL+path, body)
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Lantern-Peer-Domain", hex.EncodeToString(digest[:]))
				req.Header.Set("Content-Type", "application/proto")
				req.Header.Set("Test-Request", name)
				return req
			}
			complete := func(name string, status int, reuse bool) {
				t.Helper()
				var reused atomic.Bool
				traced := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) {
					reused.Store(info.Reused)
				}})
				response, err := client.Do(makeRequest(traced, name, bytes.NewBufferString("ok")))
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = response.Body.Close() }()
				payload, err := io.ReadAll(response.Body)
				if err != nil || response.ProtoMajor != major || response.StatusCode != status || reuse && !reused.Load() {
					t.Fatalf("request %s: protocol=%s status=%d reused=%t body=%q err=%v", name, response.Proto, response.StatusCode, reused.Load(), payload, err)
				}
				if status == http.StatusTooManyRequests && !bytes.Contains(payload, []byte(`"code":"resource_exhausted"`)) {
					t.Fatalf("live admission changed exhaustion status: %s", payload)
				}
			}
			complete("initial", http.StatusOK, false)
			complete("exhausted", http.StatusTooManyRequests, true)
			complete("refreshed", http.StatusOK, true)

			returned := make(chan error, 1)
			if major == 1 {
				// Go's HTTP/1 client can still be joining its own upload while
				// the application keeps its Body open. Observe the TLS socket
				// directly so that cannot mask the server's release.
				request := makeRequest(ctx, "blocked", nil)
				config := transport.TLSClientConfig.Clone()
				config.NextProtos = []string{"http/1.1"}
				dialer := tls.Dialer{Config: config}
				conn, err := dialer.DialContext(ctx, "tcp", request.URL.Host)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = conn.Close() }()
				deadline, _ := ctx.Deadline()
				if err := conn.SetDeadline(deadline); err != nil {
					t.Fatal(err)
				}
				if _, err := fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: %s\r\nLantern-Peer-Domain: %s\r\nContent-Type: application/proto\r\nContent-Length: 2\r\nTest-Request: blocked\r\n\r\nx", path, request.URL.Host, hex.EncodeToString(digest[:])); err != nil {
					t.Fatal(err)
				}
				go func() {
					response, err := http.ReadResponse(bufio.NewReader(conn), request)
					if response != nil {
						_ = response.Body.Close()
					}
					returned <- err
				}()
			} else {
				body, upload := io.Pipe()
				defer func() { _ = upload.Close() }()
				request := makeRequest(ctx, "blocked", body)
				request.ContentLength = 2
				go func() {
					response, err := client.Do(request)
					if response != nil {
						_ = response.Body.Close()
					}
					returned <- err
				}()
				go func() { _, _ = upload.Write([]byte{1}) }()
			}
			select {
			case err := <-entered:
				if err != nil {
					t.Fatal("valid TLS peer did not deliver the initial byte", err)
				}
			case err := <-returned:
				t.Fatal("RPC ended before the stalled body was admitted", err)
			case <-ctx.Done():
				t.Fatal("stalled body never reached the private handler", ctx.Err())
			}
			mu.Lock()
			elapsed = 30 * time.Second
			mu.Unlock()
			select {
			case err := <-finished:
				if err == nil || major == 1 && !errors.Is(err, os.ErrDeadlineExceeded) {
					t.Fatal("stalled native read was not interrupted by the authority deadline", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("original peer budget did not release the blocked body read")
			}
			select {
			case err := <-returned:
				if err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
					t.Fatal("withdrawn admission did not close the native transport", err)
				}
			case <-ctx.Done():
				t.Fatal("original budget did not finish the private transport", ctx.Err())
			}
			complete("new admission", http.StatusOK, false)
		})
	}
}
