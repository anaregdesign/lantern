package service

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/server/internal/dataruntime"
)

func TestLanternServerUsesOnlyTheExactManagedWatcher(t *testing.T) {
	owner, foreign := &dataruntime.GraphPolicyOwner{}, &dataruntime.GraphPolicyOwner{}
	server := &LanternServer{watcher: owner}
	var absent *LanternServer
	if !server.UsesWatcher(owner) || server.UsesWatcher(foreign) || server.UsesWatcher(nil) || absent.UsesWatcher(owner) {
		t.Fatal("server watcher identity is not exact")
	}
	var nilOwner *dataruntime.GraphPolicyOwner
	server.watcher = nilOwner
	if server.UsesWatcher(nilOwner) {
		t.Fatal("typed nil watcher accepted")
	}
	// Generic Watcher implementations remain valid for isolated lifecycle
	// tests, but cannot substitute for the installed production graph owner.
	server.watcher = &serverJoinWatcher{}
	if server.UsesWatcher(owner) {
		t.Fatal("unmanaged watcher accepted as the managed owner")
	}
}

type lifecyclePlanTestListener struct{ server *http.Server }

func (l lifecyclePlanTestListener) Server() *http.Server   { return l.server }
func (l lifecyclePlanTestListener) Listener() net.Listener { return nil }
func (l lifecyclePlanTestListener) TLSEnabled() bool       { return false }

func TestLanternServerConstructorBindsExactShutdownPlan(t *testing.T) {
	owner, err := NewLifecyclePolicyOwner(LifecyclePolicySnapshot{Generation: 1})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := NewShutdownPlan(owner)
	if err != nil {
		t.Fatal(err)
	}
	server := NewLanternServer(lifecyclePlanTestListener{&http.Server{}}, slog.New(slog.DiscardHandler), LifecycleConfig{ShutdownPlan: plan}, nil, nil, nil, nil)
	other, err := NewShutdownPlan(owner)
	if err != nil {
		t.Fatal(err)
	}
	if !server.UsesShutdownPlan(plan) || server.UsesShutdownPlan(other) || server.UsesShutdownPlan(nil) {
		t.Fatal("HTTP server constructor did not bind exact shared plan")
	}
	if plan.Current().Generation != 1 {
		t.Fatal("identity check captured or changed plan")
	}
}

// TestLanternServer_gracefulShutdown_TimeoutForcesClose pins an
// in-flight HTTP request open so http.Server.Shutdown cannot drain,
// then asserts gracefulShutdown honours ShutdownTimeout by escalating
// to Close after the deadline elapses.
//
// Verified behaviour: gracefulShutdown returns within
// (ShutdownTimeout, 5s) — i.e. it waited the full timeout (proving
// Shutdown was called) but did not block forever (proving Close was
// the fallback).
func TestLanternServer_gracefulShutdown_TimeoutForcesClose(t *testing.T) {
	released := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/slow", func(w http.ResponseWriter, r *http.Request) {
		// Block until either the test releases the handler (clean
		// path) or the underlying connection is force-closed
		// (gracefulShutdown's Close branch cancels r.Context).
		select {
		case <-released:
		case <-r.Context().Done():
		}
	})
	ts := httptest.NewServer(mux)
	t.Cleanup(func() {
		close(released)
		ts.Close()
	})

	// Fire a slow request in the background. The handler blocks, so
	// http.Server.Shutdown will see one active connection until the
	// deadline trips.
	reqStarted := make(chan struct{})
	go func() {
		req, _ := http.NewRequest(http.MethodGet, ts.URL+"/slow", nil)
		close(reqStarted)
		// Use the test server's client so the connection is tracked
		// by ts.Server (the same server LanternServer.Shutdown will
		// drain).
		resp, _ := ts.Client().Do(req)
		if resp != nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}
	}()
	<-reqStarted
	// Give the handler a moment to enter; httptest.Server's
	// connection-active counter increments inside ServeHTTP. 50ms is
	// plenty for the goroutine + TCP handshake on loopback.
	time.Sleep(50 * time.Millisecond)

	s := &LanternServer{
		server:          ts.Config, // *http.Server backing the test server
		logger:          slog.New(slog.NewTextHandler(io.Discard, nil)),
		shutdownTimeout: 200 * time.Millisecond,
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // gracefulShutdown waits on ctx.Done, so pre-cancel.

	start := time.Now()
	if err := s.gracefulShutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("shutdown timeout was hidden from App", err)
	}
	elapsed := time.Since(start)

	if elapsed < s.shutdownTimeout {
		t.Fatalf("gracefulShutdown returned before timeout: %v < %v", elapsed, s.shutdownTimeout)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("gracefulShutdown blocked far past timeout: %v", elapsed)
	}
}

func TestLanternServerRunJoinsHandlersAndWatcher(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	server := &http.Server{Handler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		close(entered)
		<-release
	})}
	t.Cleanup(func() { _ = server.Close() })
	watcher := &serverJoinWatcher{stopped: make(chan struct{}), release: make(chan struct{})}
	s := &LanternServer{server: server, listener: listener, logger: slog.New(slog.NewTextHandler(io.Discard, nil)), shutdownTimeout: 3 * time.Second, watcher: watcher}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	request := make(chan struct{})
	go func() {
		defer close(request)
		response, _ := http.Get("http://" + listener.Addr().String())
		if response != nil {
			_ = response.Body.Close()
		}
	}()
	<-entered
	cancel()
	<-watcher.stopped
	select {
	case err := <-done:
		t.Fatal("Serve return bypassed shutdown join", err)
	default:
	}
	close(release)
	<-request
	select {
	case err := <-done:
		t.Fatal("runtime returned before owned watcher joined", err)
	default:
	}
	close(watcher.release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("drained runtime did not join")
	}
}

type serverJoinWatcher struct{ stopped, release chan struct{} }

func (w *serverJoinWatcher) RunGC(ctx context.Context) error {
	<-ctx.Done()
	close(w.stopped)
	<-w.release
	return nil
}

type immediateGCResult struct{ err error }

func (result immediateGCResult) RunGC(context.Context) error { return result.err }

func TestLanternServerRunReportsEarlyGCExit(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"duplicate owner", dataruntime.ErrGraphPolicyRunning},
		{"stopped owner", dataruntime.ErrGraphPolicyStopped},
		{"clean early exit", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = listener.Close() })
			server := &LanternServer{
				server:          &http.Server{},
				listener:        listener,
				logger:          slog.New(slog.DiscardHandler),
				shutdownTimeout: time.Second,
				watcher:         immediateGCResult{tc.err},
			}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			err = server.Run(ctx)
			if err == nil || (tc.err != nil && !errors.Is(err, tc.err)) || ctx.Err() != nil {
				t.Fatalf("Run did not report the early GC exit: result=%v, context=%v", err, ctx.Err())
			}
			if conn, err := net.DialTimeout("tcp", listener.Addr().String(), time.Second); err == nil {
				_ = conn.Close()
				t.Fatal("listener was still open after GC exited")
			}
		})
	}
}
