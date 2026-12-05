package replication

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"connectrpc.com/connect"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
)

type observedSnapshotResponse struct {
	io.Reader
	io.Closer
	closed  *atomic.Bool
	onClose func()
}

func (b observedSnapshotResponse) Close() error {
	if !b.closed.Swap(true) {
		b.onClose()
	}
	return b.Closer.Close()
}

type refusingPeerSnapshotInstaller struct {
	*scriptedSnapshotInstaller
	err error
}

func (i refusingPeerSnapshotInstaller) Install(context.Context, SnapshotStream) (SnapshotInstallResult, error) {
	return SnapshotInstallResult{}, i.err
}

func TestReceivePeerSnapshotResponseLifetime(t *testing.T) {
	importErr := errors.New("Snapshot import refused")
	for _, tc := range []struct {
		name         string
		interrupt    bool
		headerFormat pb.SnapshotFormat
		installed    bool
		installErr   error
	}{
		{name: "installed", installed: true, headerFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT},
		{name: "interrupted", headerFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT, interrupt: true},
		{name: "format refused", headerFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1},
		{name: "import refused", headerFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT, installErr: importErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			token := strings.Repeat("ab", 32)
			peer := &installerTestPeer{header: &pb.SnapshotHeader{Format: tc.headerFormat, CutoffLocalSeq: 41}, snapshotTailValues: []string{token}}
			server := startInstallerTestPeer(t, peer)
			installer := &scriptedSnapshotInstaller{required: pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT}
			var selected SnapshotInstaller = installer
			if tc.installErr != nil {
				selected = refusingPeerSnapshotInstaller{installer, tc.installErr}
			}
			receiver := NewPeerSnapshotReceiver(selected)
			client := defaultH2CClient()
			next := client.Transport
			var closed atomic.Bool
			var admission *snapshotResponseAdmission
			client.Transport = snapshotRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				admission, _ = req.Context().Value(snapshotAdmissionContextKey{}).(*snapshotResponseAdmission)
				resp, err := next.RoundTrip(req)
				if err != nil {
					return nil, err
				}
				body := observedSnapshotResponse{Reader: resp.Body, Closer: resp.Body, closed: &closed, onClose: func() {
					if !receiver.active.Load() {
						t.Error("receive slot released before its response closed")
					}
				}}
				if tc.interrupt {
					body.Reader = iotest.ErrReader(io.ErrUnexpectedEOF)
				}
				resp.Body = body
				return resp, nil
			})
			var completed bool
			afterErr := errors.New("tail refused")
			err := receivePeerSnapshot(t.Context(), server.URL, client, nil, "", receiver, "reserve", func(ctx context.Context, snapshot installedPeerSnapshot) error {
				completed = true
				if admission == nil || ctx.Value(snapshotAdmissionContextKey{}) != admission || closed.Load() {
					t.Fatal("completion lost the original open response or its admission")
				}
				if snapshot.baseURL != server.URL || snapshot.tail != token || snapshot.Header.GetCutoffLocalSeq() != 41 || snapshot.started.IsZero() {
					t.Fatalf("installed Snapshot = %+v", snapshot)
				}
				if err := receivePeerSnapshot(ctx, server.URL, client, nil, "", receiver, "reserve", nil); connect.CodeOf(err) != connect.CodeResourceExhausted {
					t.Fatalf("receive slot released while completing native tail: %v", err)
				}
				return afterErr
			})
			if !closed.Load() {
				t.Fatal("Snapshot response still open after return")
			}
			if tc.installed {
				if !completed || !errors.Is(err, afterErr) || installer.installCount() != 1 {
					t.Fatalf("tail result = %t, %v, installs %d", completed, err, installer.installCount())
				}
			} else if completed || err == nil || installer.installCount() != 0 {
				t.Fatalf("failed Snapshot reached completion: %t, %v, installs %d", completed, err, installer.installCount())
			}
			if tc.installErr != nil && !errors.Is(err, tc.installErr) {
				t.Fatalf("Snapshot import returned %v, want %v", err, tc.installErr)
			}
			if receiver.active.Load() {
				t.Fatal("closed Snapshot response still owns its receive slot")
			}
		})
	}
}

func TestPeerSnapshotReceiverRejectsCompetingWorkerBeforeDispatch(t *testing.T) {
	for _, format := range []pb.SnapshotFormat{pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1, pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT} {
		t.Run(format.String(), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			owner := NewPeerSnapshotReceiver(&scriptedSnapshotInstaller{required: format})
			var calls atomic.Int32
			entered := make(chan struct{})
			secondErr := errors.New("second admitted dispatch")
			client := &http.Client{Transport: snapshotRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				if calls.Add(1) == 1 {
					close(entered)
					<-req.Context().Done()
					return nil, req.Context().Err()
				}
				return nil, secondErr
			})}
			pump := NewPump(Config{HTTPClient: client}, nil, owner)
			anti := NewAntiEntropy(AntiEntropyConfig{HTTPClient: client}, nil, nil, owner)
			pull, stopPull := context.WithCancel(ctx)
			defer stopPull()
			const addr = "http://snapshot.invalid"
			pumpDone := make(chan error, 1)
			go func() {
				_, err := pump.snapshot(pull, addr)
				pumpDone <- err
			}()
			select {
			case <-entered:
			case <-ctx.Done():
				t.Fatal("first Snapshot never reached its transport")
			}
			if err := anti.snapshotFrom(ctx, addr); connect.CodeOf(err) != connect.CodeResourceExhausted || calls.Load() != 1 {
				t.Fatalf("competing anti-entropy pull = %v, dispatches = %d", err, calls.Load())
			}
			stopPull()
			if err := <-pumpDone; connect.CodeOf(err) != connect.CodeCanceled {
				t.Fatalf("canceled Pump Snapshot = %v", err)
			}
			if err := anti.snapshotFrom(ctx, addr); !errors.Is(err, secondErr) || calls.Load() != 2 {
				t.Fatalf("next anti-entropy pull = %v, dispatches = %d", err, calls.Load())
			}
		})
	}
}
