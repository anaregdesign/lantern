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

	pb "github.com/anaregdesign/lantern/pb/graph/v1"
)

type observedSnapshotResponse struct {
	io.Reader
	io.Closer
	closed *atomic.Bool
}

func (b observedSnapshotResponse) Close() error {
	b.closed.Store(true)
	return b.Closer.Close()
}

func TestReceivePeerSnapshotResponseLifetime(t *testing.T) {
	for _, tc := range []struct {
		name         string
		interrupt    bool
		headerFormat pb.SnapshotFormat
		installed    bool
	}{
		{name: "installed", installed: true, headerFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT},
		{name: "interrupted", headerFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT, interrupt: true},
		{name: "format refused", headerFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			token := strings.Repeat("ab", 32)
			peer := &installerTestPeer{header: &pb.SnapshotHeader{Format: tc.headerFormat, CutoffLocalSeq: 41}, snapshotTailValues: []string{token}}
			server := startInstallerTestPeer(t, peer)
			installer := &scriptedSnapshotInstaller{required: pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT}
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
				body := observedSnapshotResponse{Reader: resp.Body, Closer: resp.Body, closed: &closed}
				if tc.interrupt {
					body.Reader = iotest.ErrReader(io.ErrUnexpectedEOF)
				}
				resp.Body = body
				return resp, nil
			})
			var completed bool
			afterErr := errors.New("tail refused")
			err := receivePeerSnapshot(t.Context(), server.URL, client, nil, "", installer, true, func(ctx context.Context, snapshot installedPeerSnapshot) error {
				completed = true
				if admission == nil || ctx.Value(snapshotAdmissionContextKey{}) != admission || closed.Load() {
					t.Fatal("completion lost the original open response or its admission")
				}
				if snapshot.baseURL != server.URL || snapshot.tail != token || snapshot.Header.GetCutoffLocalSeq() != 41 || snapshot.started.IsZero() {
					t.Fatalf("installed Snapshot = %+v", snapshot)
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
		})
	}
}
