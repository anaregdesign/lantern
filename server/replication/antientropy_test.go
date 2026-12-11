package replication

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
	"github.com/anaregdesign/lantern/server/internal/replicationstatus"
	"github.com/anaregdesign/lantern/server/internal/rpcwire"
	"github.com/anaregdesign/lantern/server/readiness"
)

func TestAntiEntropyUsesInjectedSnapshotInstallerAndResumes(t *testing.T) {
	origin := hlc.NodeID{0x41}
	peer := &installerTestPeer{
		requiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT,
		header: &pb.SnapshotHeader{
			Format:             pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT,
			CutoffSeqPerOrigin: map[string]uint64{hex.EncodeToString(origin[:]): 7},
			CutoffLocalSeq:     20,
		},
		selfOrigin:        origin,
		originSeq:         1,
		gapFirstSubscribe: true,
	}
	server := startInstallerTestPeer(t, peer)
	installer := &scriptedSnapshotInstaller{
		required: pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT,
	}
	config := AntiEntropyConfig{
		HTTPClient:       defaultH2CClient(),
		SubscribeTimeout: time.Second,
	}
	driver := NewAntiEntropy(config, fixedLocalState{}, nil, installer)
	foreign := &Pump{}
	config.SearchConfigFingerprint, config.Pump = "later-desired-search", foreign
	var absent *AntiEntropy
	if absent.SearchConfigFingerprint() != "" || absent.UsesPump(foreign) ||
		driver.SearchConfigFingerprint() != "" || driver.UsesPump(foreign) || driver.UsesPump(nil) {
		t.Fatal("worker did not retain its actual constructor Search/Pump binding")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	driver.tickPeer(ctx, server.URL)
	if got := installer.installCount(); got != 1 {
		t.Fatalf("installer calls = %d, want 1", got)
	}
	if got := driver.snapshotResumeLocal(server.URL); got != 21 {
		t.Fatalf("remembered local resume = %d, want 21", got)
	}
	subscribes, snapshots := peer.requests()
	if len(subscribes) != 1 || !subscribes[0].GetAcceptReceiptEnvelopes() {
		t.Fatalf("initial Subscribe requests = %+v, want one receipt-aware request", subscribes)
	}
	if got := subscribes[0].GetFromSeqPerOrigin()[hex.EncodeToString(origin[:])]; got != 1 {
		t.Fatalf("initial origin cursor = %d, want 1", got)
	}
	if len(snapshots) != 1 ||
		snapshots[0].GetRequiredFormat() != pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT {
		t.Fatalf("Snapshot requests = %+v, want one RECEIPT request", snapshots)
	}

	driver.tickPeer(ctx, server.URL)
	subscribes, snapshots = peer.requests()
	if len(subscribes) != 2 {
		t.Fatalf("Subscribe requests after resume = %d, want 2", len(subscribes))
	}
	if got := subscribes[1].GetFromLocalSeq(); got != 21 {
		t.Fatalf("same-responder local resume = %d, want 21", got)
	}
	if !subscribes[1].GetAcceptReceiptEnvelopes() {
		t.Fatal("resumed full Subscribe did not accept receipt envelopes")
	}
	if len(snapshots) != 1 || installer.installCount() != 1 {
		t.Fatalf("resume unexpectedly repeated Snapshot: snapshots=%d installs=%d", len(snapshots), installer.installCount())
	}
}

func TestAntiEntropyCatchUpUsesCommittedOriginVector(t *testing.T) {
	peerOrigin := hlc.NodeID{0x42}
	peerKey := hex.EncodeToString(peerOrigin[:])
	otherOrigin := hlc.NodeID{0x43}
	otherKey := hex.EncodeToString(otherOrigin[:])
	state := &cursorTestState{
		fixedLocalState: fixedLocalState{seq: 2},
		cursor:          map[string]uint64{peerKey: 2, otherKey: 8},
	}
	peer := &installerTestPeer{
		requiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1,
		selfOrigin:     peerOrigin,
		originSeq:      5,
	}
	server := startInstallerTestPeer(t, peer)
	driver := NewAntiEntropy(AntiEntropyConfig{
		HTTPClient: defaultH2CClient(), SubscribeTimeout: time.Second,
	}, state, state, NewGraphOnlySnapshotInstaller(state, nil))
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	driver.tickPeer(ctx, server.URL)
	if status := peer.statusRequests(); len(status) != 1 || !status[0].GetResponderOriginOnly() {
		t.Fatalf("ordinary anti-entropy must request the responder's point: %v", status)
	}
	subscribes, snapshots := peer.requests()
	want := map[string]uint64{peerKey: 3, otherKey: 8}
	if len(subscribes) != 1 || len(snapshots) != 0 ||
		!maps.Equal(subscribes[0].GetFromSeqPerOrigin(), want) {
		t.Fatalf("catch-up = (%+v, %+v), want complete vector %v", subscribes, snapshots, want)
	}
	if state.cursor[peerKey] != 2 {
		t.Fatalf("catch-up mutated the committed vector: %v", state.cursor)
	}

	state.err = errors.New("committed cursor unavailable")
	if _, err := driver.catchUp(ctx, server.URL, server.URL, peerOrigin, 3, 5, nativeResumeCapability{}); !errors.Is(err, state.err) {
		t.Fatalf("cursor capture error = %v, want %v", err, state.err)
	}
	subscribes, snapshots = peer.requests()
	if len(subscribes) != 1 || len(snapshots) != 0 {
		t.Fatalf("cursor capture failure opened a stream or Snapshot: (%d, %d)", len(subscribes), len(snapshots))
	}
}

func TestAntiEntropyDiscardsDepartedPeerResumePosition(t *testing.T) {
	const present = "invalid current peer"
	const departed = "invalid departed peer"
	driver := NewAntiEntropy(AntiEntropyConfig{Source: StaticSource{Peers: []string{present}}}, fixedLocalState{}, nil, nil)
	driver.resumeLocal[present], driver.resumeLocal[departed] = 20, 30
	driver.observedSeq[present], driver.observedSeq[departed] = 4, 5
	driver.tickAll(t.Context())
	if driver.snapshotResumeLocal(present) != 20 || driver.snapshotResumeLocal(departed) != 0 {
		t.Fatalf("resume state retained outside current discovery: %v", driver.resumeLocal)
	}
	if got := driver.observedSeq; !maps.Equal(got, map[string]uint64{present: 4}) {
		t.Fatalf("observed state retained outside current discovery: %v", got)
	}
	driver.ForgetPeerCheckpoints(present)
	if driver.snapshotResumeLocal(present) != 0 || len(driver.observedSeq) != 0 {
		t.Fatalf("retired peer still owns checkpoints: resume=%v observed=%v", driver.resumeLocal, driver.observedSeq)
	}
}

type retireDuringProbeSource struct {
	StaticSource
	retired *atomic.Bool
}

func (s retireDuringProbeSource) ObservePeer(string) PeerObservation {
	return func(_ string, _ uint64, record func()) {
		if !s.retired.Load() {
			record()
		}
	}
}

func TestAntiEntropyPeerRetiredDuringProbeDropsProgress(t *testing.T) {
	for _, retire := range []bool{false, true} {
		t.Run(fmt.Sprintf("retired=%t", retire), func(t *testing.T) {
			peer := &installerTestPeer{
				requiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1,
				selfOrigin:     hlc.NodeID{0x4a},
				originSeq:      6,
			}
			server := startInstallerTestPeer(t, peer)
			var retired atomic.Bool
			client := defaultH2CClient()
			next := client.Transport
			client.Transport = snapshotRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				resp, err := next.RoundTrip(req)
				if req.URL.Path == graphv1connect.LanternReplicationServicePeerStatusProcedure {
					retired.Store(retire)
				}
				return resp, err
			})
			source := retireDuringProbeSource{StaticSource{Peers: []string{server.URL}}, &retired}
			pump := &Pump{tracker: newPeerTracker()}
			installer := &scriptedSnapshotInstaller{required: peer.requiredFormat}
			driver := NewAntiEntropy(AntiEntropyConfig{Source: source, HTTPClient: client, Pump: pump}, fixedLocalState{}, nil, installer)
			driver.tickPeer(t.Context(), server.URL)
			if status := peer.statusRequests(); len(status) != 1 || retired.Load() != retire {
				t.Fatalf("retirement fixture: PeerStatus calls=%d, retired=%t", len(status), retired.Load())
			}
			want := 1
			if retire {
				want = 0
			}
			if subs, snaps := peer.requests(); len(subs) != want || len(snaps) != 0 || len(driver.observedSeq) != want {
				t.Fatalf("observation fence: observed=%v Subscribe=%d Snapshot=%d; want %d checkpoint(s) and Subscribe(s)",
					driver.observedSeq, len(subs), len(snaps), want)
			}
		})
	}
}

func TestAntiEntropyCatchUpTimeoutCancelsOriginCursor(t *testing.T) {
	peerOrigin := hlc.NodeID{0x42}
	peer := &installerTestPeer{requiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1, selfOrigin: peerOrigin}
	server := startInstallerTestPeer(t, peer)
	calls := 0
	state := &contextualCursorTestState{
		cursorTestState: cursorTestState{err: errors.New("native AntiEntropy used context-free capture")},
		capture: func(ctx context.Context) (map[string]uint64, error) {
			calls++
			if _, ok := ctx.Deadline(); !ok {
				t.Fatal("cursor capture missed the existing Subscribe deadline")
			}
			<-ctx.Done()
			return map[string]uint64{hex.EncodeToString(peerOrigin[:]): 8}, nil
		},
	}
	driver := NewAntiEntropy(AntiEntropyConfig{
		HTTPClient: defaultH2CClient(), SubscribeTimeout: 100 * time.Millisecond,
	}, state, state, NewGraphOnlySnapshotInstaller(state, nil))
	parent, cancel := context.WithCancel(t.Context())
	defer cancel()
	if _, err := driver.catchUp(parent, server.URL, server.URL, peerOrigin, 3, 5, nativeResumeCapability{}); !errors.Is(err, context.DeadlineExceeded) || calls != 1 || parent.Err() != nil {
		t.Fatalf("catch-up capture = %v, calls=%d parent=%v", err, calls, parent.Err())
	}
	if subscribes, snapshots := peer.requests(); len(subscribes) != 0 || len(snapshots) != 0 {
		t.Fatalf("expired vector opened a stream or Snapshot: %d/%d", len(subscribes), len(snapshots))
	}
}

func TestAntiEntropyTransientPeerGapWaitsForCommittedRetry(t *testing.T) {
	origin := hlc.NodeID{0x47}
	key := hex.EncodeToString(origin[:])
	for _, test := range []struct {
		name string
		err  error
	}{
		{"subscriber stream closed", replicationstatus.TransientGap(replicationstatus.ReasonSubscriberStreamClosed, errors.New("gapped"))},
		{"remote publication fault", replicationstatus.TransientGap(replicationstatus.ReasonPublicationFault, errors.New("gapped"))},
		{"untyped precondition", connect.NewError(connect.CodeFailedPrecondition, errors.New("gapped"))},
	} {
		t.Run(test.name, func(t *testing.T) {
			peer := &installerTestPeer{
				requiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1,
				selfOrigin:     origin, originSeq: 5,
				firstSubscribeErr: test.err,
			}
			server := startInstallerTestPeer(t, peer)
			state := &cursorTestState{fixedLocalState: fixedLocalState{seq: 2}, cursor: map[string]uint64{key: 2}}
			driver := NewAntiEntropy(AntiEntropyConfig{
				HTTPClient: defaultH2CClient(), SubscribeTimeout: time.Second,
			}, state, state, NewGraphOnlySnapshotInstaller(state, nil))
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()

			driver.tickPeer(ctx, server.URL)
			subscribes, snapshots := peer.requests()
			if len(subscribes) != 1 || len(snapshots) != 0 || subscribes[0].GetFromSeqPerOrigin()[key] != 3 {
				t.Fatalf("transient tick: subscribes=%+v snapshots=%+v", subscribes, snapshots)
			}
			state.cursor = map[string]uint64{key: 4}
			driver.tickPeer(ctx, server.URL)
			subscribes, snapshots = peer.requests()
			if len(subscribes) != 2 || len(snapshots) != 0 ||
				subscribes[1].GetFromSeqPerOrigin()[key] != 4 {
				t.Fatalf("retry: subscribes=%+v snapshots=%+v, want origin 4 without Snapshot", subscribes, snapshots)
			}
		})
	}
}

func TestAntiEntropyPumpAdvancingPeerActivity(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name  string
		state PeerState
		at    time.Time
		want  bool
	}{
		{"streaming", PeerStateStreaming, now, true},
		{"reconnecting", PeerStateConnecting, now, true},
		{"backoff", PeerStateBackoff, now, true},
		{"closed", PeerStateClosed, now, false},
		{"stale", PeerStateStreaming, now.Add(-2 * time.Hour), false},
		{"no event", PeerStateStreaming, time.Time{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pump := &Pump{tracker: newPeerTracker()}
			pump.tracker.recordEvent("other", 10, now)
			pump.tracker.recordEvent("target", 1, tc.at)
			pump.tracker.setState("target", tc.state)
			ae := NewAntiEntropy(AntiEntropyConfig{Pump: pump, SubscribeTimeout: time.Hour}, nil, nil, nil)
			if got := ae.pumpAdvancing("target", 1); got != tc.want {
				t.Fatalf("first observation = %v, want %v", got, tc.want)
			}
			if ae.pumpAdvancing("target", 1) || ae.pumpAdvancing("target", 0) {
				t.Fatal("stalled or decreasing local sequence deferred catch-up")
			}
			if got := ae.pumpAdvancing("target", 2); got != tc.want {
				t.Fatalf("advancing local sequence = %v, want %v", got, tc.want)
			}
			pump.tracker.removePeer("target")
			if ae.pumpAdvancing("target", 3) {
				t.Fatal("a removed peer deferred catch-up")
			}
		})
	}
	ae := NewAntiEntropy(AntiEntropyConfig{Pump: &Pump{}}, nil, nil, nil)
	if ae.pumpAdvancing("target", 1) {
		t.Fatal("an uninitialized tracker deferred catch-up")
	}
}

func BenchmarkAntiEntropyPumpAdvancing(b *testing.B) {
	for _, peers := range []int{1, 16, 128, 1024} {
		b.Run(fmt.Sprintf("peers-%d", peers), func(b *testing.B) {
			pump := &Pump{tracker: newPeerTracker()}
			now := time.Now()
			var target string
			for i := range peers {
				target = fmt.Sprintf("peer-%04d", i)
				pump.tracker.recordEvent(target, 1, now)
			}
			ae := NewAntiEntropy(AntiEntropyConfig{Pump: pump, SubscribeTimeout: time.Hour}, nil, nil, nil)
			var seq uint64
			b.ReportAllocs()
			for b.Loop() {
				seq++
				if !ae.pumpAdvancing(target, seq) {
					b.Fatal("expected an advancing peer")
				}
			}
		})
	}
}

type advancingLocalState struct{ seq atomic.Uint64 }

func (s *advancingLocalState) LocalSeq(hlc.NodeID) uint64 { return s.seq.Load() }

func TestAntiEntropyDefersToAdvancingPumpButRepairsStalledOrigin(t *testing.T) {
	origin := hlc.NodeID{0x52}
	peer := &installerTestPeer{
		requiredFormat:    pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1,
		selfOrigin:        origin,
		originSeq:         10,
		gapFirstSubscribe: true,
	}
	server := startInstallerTestPeer(t, peer)
	pump := NewPump(Config{}, nil, NewGraphOnlySnapshotInstaller(nil, nil))
	pump.tracker.setState(server.URL, PeerStateStreaming)
	pump.tracker.recordEvent(server.URL, 2, time.Now())
	local := &advancingLocalState{}
	local.seq.Store(2)
	installer := &scriptedSnapshotInstaller{required: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1}
	driver := NewAntiEntropy(AntiEntropyConfig{
		HTTPClient: defaultH2CClient(), SubscribeTimeout: time.Second,
		Pump: pump,
	}, local, nil, installer)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	driver.tickPeer(ctx, server.URL)
	local.seq.Store(3)
	pump.tracker.recordEvent(server.URL, 3, time.Now())
	driver.tickPeer(ctx, server.URL)
	subscribes, snapshots := peer.requests()
	if len(subscribes) != 0 || len(snapshots) != 0 {
		t.Fatalf("advancing pump triggered redundant repair: subscribes=%d snapshots=%d",
			len(subscribes), len(snapshots))
	}

	pump.tracker.recordEvent(server.URL, 3, time.Now())
	driver.tickPeer(ctx, server.URL)
	subscribes, snapshots = peer.requests()
	if len(subscribes) != 1 || len(snapshots) != 1 || installer.installCount() != 1 {
		t.Fatalf("stalled origin did not Snapshot on proven gap: subscribes=%d snapshots=%d installs=%d",
			len(subscribes), len(snapshots), installer.installCount())
	}
}

func TestAntiEntropyClearsLagWhenPumpCatchesUp(t *testing.T) {
	origin := hlc.NodeID{0x54}
	peer := &installerTestPeer{
		requiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1,
		selfOrigin:     origin,
		originSeq:      10,
	}
	server := startInstallerTestPeer(t, peer)
	pump := NewPump(Config{}, nil, NewGraphOnlySnapshotInstaller(nil, nil))
	local := &advancingLocalState{}
	local.seq.Store(1)
	pump.tracker.recordEvent(server.URL, 1, time.Now())
	gate := readiness.NewGate(2, true, nil)
	gate.MarkBootstrapped()
	driver := NewAntiEntropy(AntiEntropyConfig{
		HTTPClient: defaultH2CClient(), SubscribeTimeout: time.Second,
		Pump: pump, Lifecycle: gate,
	}, local, nil, NewGraphOnlySnapshotInstaller(nil, nil))

	driver.tickPeer(t.Context(), server.URL)
	if gate.Ready() {
		t.Fatal("readiness omitted the observed gap while the Pump was advancing")
	}
	local.seq.Store(10)
	pump.tracker.recordEvent(server.URL, 10, time.Now())
	driver.tickPeer(t.Context(), server.URL)
	if !gate.Ready() {
		t.Fatal("a certified current Origin did not clear the previous gap")
	}
	if subscribes, snapshots := peer.requests(); len(subscribes) != 0 || len(snapshots) != 0 {
		t.Fatalf("the active Pump was duplicated by repair: Subscribes=%d Snapshots=%d", len(subscribes), len(snapshots))
	}
}

func TestAntiEntropyClearsReplayedLagAfterVerifiedOriginPoint(t *testing.T) {
	origin := hlc.NodeID{0x55}
	const initial, target = 2, 5
	for _, tc := range []struct {
		name    string
		through uint64
	}{
		{"partial EOF", 3},
		{"complete", target},
	} {
		t.Run(tc.name, func(t *testing.T) {
			peer := &installerTestPeer{
				requiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1,
				selfOrigin:     origin, originSeq: target,
			}
			for seq := uint64(initial + 1); seq <= tc.through; seq++ {
				peer.subscribeMutations = append(peer.subscribeMutations, &pb.Mutation{Origin: origin[:], Seq: seq})
			}
			server, transport := startTailMetadataPeer(t, peer)
			state := &tailVectorState{seqs: map[hlc.NodeID]uint64{origin: initial}}
			gate := readiness.NewGate(1, true, nil)
			gate.MarkBootstrapped()
			driver := NewAntiEntropy(AntiEntropyConfig{PeerTransport: transport, Lifecycle: gate, SubscribeTimeout: time.Second},
				state, state, NewGraphOnlySnapshotInstaller(nil, nil))

			driver.tickPeer(t.Context(), server.URL)
			if seq := state.LocalSeq(origin); seq != tc.through || gate.Ready() != (seq == target) {
				t.Fatalf("post-replay Origin=%d ready=%t; want Origin=%d ready=%t", seq, gate.Ready(), tc.through, tc.through == target)
			}
		})
	}
}

func TestAntiEntropyStalePumpDoesNotDeferRepair(t *testing.T) {
	origin := hlc.NodeID{0x53}
	peer := &installerTestPeer{
		requiredFormat:    pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1,
		selfOrigin:        origin,
		originSeq:         10,
		gapFirstSubscribe: true,
	}
	server := startInstallerTestPeer(t, peer)
	pump := NewPump(Config{}, nil, NewGraphOnlySnapshotInstaller(nil, nil))
	pump.tracker.recordEvent(server.URL, 2, time.Now().Add(-time.Minute))
	local := &advancingLocalState{}
	local.seq.Store(2)
	installer := &scriptedSnapshotInstaller{required: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1}
	driver := NewAntiEntropy(AntiEntropyConfig{
		HTTPClient: defaultH2CClient(), SubscribeTimeout: time.Second,
		Pump: pump,
	}, local, nil, installer)

	driver.tickPeer(t.Context(), server.URL)
	subscribes, snapshots := peer.requests()
	if len(subscribes) != 1 || len(snapshots) != 1 || installer.installCount() != 1 {
		t.Fatalf("stale pump skipped required repair: subscribes=%d snapshots=%d installs=%d",
			len(subscribes), len(snapshots), installer.installCount())
	}
}

func TestAntiEntropyInjectedSnapshotInstallerRejectsIncompatibleFormats(t *testing.T) {
	origin := hlc.NodeID{0x51}
	for _, tc := range []struct {
		name           string
		statusFormat   pb.SnapshotFormat
		headerFormat   pb.SnapshotFormat
		wantSubscribes int
		wantSnapshots  int
	}{
		{
			name:         "legacy PeerStatus is not receipt compatible",
			statusFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_UNSPECIFIED,
		},
		{
			name:         "graph PeerStatus is not receipt compatible",
			statusFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1,
		},
		{
			name:         "removed numeric PeerStatus is not receipt compatible",
			statusFormat: pb.SnapshotFormat(2),
		},
		{
			name:           "legacy header is rejected before installer",
			statusFormat:   pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT,
			headerFormat:   pb.SnapshotFormat_SNAPSHOT_FORMAT_UNSPECIFIED,
			wantSubscribes: 1,
			wantSnapshots:  1,
		},
		{
			name:           "graph header is rejected before installer",
			statusFormat:   pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT,
			headerFormat:   pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1,
			wantSubscribes: 1,
			wantSnapshots:  1,
		},
		{
			name:           "removed numeric header is rejected before installer",
			statusFormat:   pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT,
			headerFormat:   pb.SnapshotFormat(2),
			wantSubscribes: 1,
			wantSnapshots:  1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			peer := &installerTestPeer{
				requiredFormat:    tc.statusFormat,
				header:            &pb.SnapshotHeader{Format: tc.headerFormat},
				selfOrigin:        origin,
				originSeq:         1,
				gapFirstSubscribe: true,
			}
			server := startInstallerTestPeer(t, peer)
			installer := &scriptedSnapshotInstaller{
				required:   pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT,
				compatible: func(pb.SnapshotFormat) bool { return true },
			}
			driver := NewAntiEntropy(AntiEntropyConfig{
				HTTPClient:       defaultH2CClient(),
				SubscribeTimeout: time.Second,
			}, fixedLocalState{}, nil, installer)
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()

			driver.tickPeer(ctx, server.URL)
			if got := installer.installCount(); got != 0 {
				t.Fatalf("installer calls = %d, want 0 before mutation", got)
			}
			if got := driver.snapshotResumeLocal(server.URL); got != 0 {
				t.Fatalf("resume advanced after rejected format to %d", got)
			}
			subscribes, snapshots := peer.requests()
			if len(subscribes) != tc.wantSubscribes {
				t.Fatalf("Subscribe calls = %d, want %d", len(subscribes), tc.wantSubscribes)
			}
			if len(snapshots) != tc.wantSnapshots {
				t.Fatalf("Snapshot calls = %d, want %d", len(snapshots), tc.wantSnapshots)
			}
		})
	}
}

func TestAntiEntropySnapshotTailClaimedInSameTick(t *testing.T) {
	origin := hlc.NodeID{0x65}
	key := hex.EncodeToString(origin[:])
	token := strings.Repeat("cd", 32)
	for _, format := range []pb.SnapshotFormat{pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1, pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT} {
		t.Run(format.String(), func(t *testing.T) {
			peer := &installerTestPeer{
				requiredFormat: format, gapFirstSubscribe: true, selfOrigin: origin, originSeq: 8,
				header:             &pb.SnapshotHeader{Format: format, CutoffSeqPerOrigin: map[string]uint64{key: 7}, CutoffLocalSeq: 20},
				snapshotTailValues: []string{token},
				subscribeMutation:  &pb.Mutation{Origin: append([]byte(nil), origin[:]...), Seq: 8},
			}
			server, transport := startTailMetadataPeer(t, peer)
			installer := &scriptedSnapshotInstaller{required: format}
			receiver := NewPeerSnapshotReceiver(installer)
			next := transport.client.Transport
			var original atomic.Pointer[snapshotResponseAdmission]
			var claimUsedOriginal atomic.Bool
			transport.client.Transport = snapshotRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				owner, _ := req.Context().Value(snapshotAdmissionContextKey{}).(*snapshotResponseAdmission)
				switch req.URL.Path {
				case graphv1connect.LanternReplicationServiceSnapshotProcedure:
					original.Store(owner)
				case graphv1connect.LanternReplicationServiceSubscribeProcedure:
					if req.Header.Get(snapshotTailHeader) == rpcwire.SnapshotTailFinitePrefix+token {
						claimUsedOriginal.Store(owner != nil && owner == original.Load() && CheckSnapshotAdmission(req.Context()) == nil)
						if !receiver.active.Load() {
							t.Error("receive slot released before finite tail claim")
						}
					}
				}
				return next.RoundTrip(req)
			})
			state := &tailAppliedState{origin: origin}
			driver := NewAntiEntropy(AntiEntropyConfig{PeerTransport: transport, SubscribeTimeout: time.Second}, state, state, receiver)
			driver.cfg.HTTPClient = &http.Client{Transport: snapshotRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				t.Errorf("verified Snapshot used the worker client: %s", req.URL.Path)
				return nil, errors.New("unexpected worker HTTP request")
			})}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			driver.tickPeer(ctx, server.URL)
			if !claimUsedOriginal.Load() {
				t.Fatal("tail claim lost the Snapshot request's original admission")
			}
			if receiver.active.Load() {
				t.Fatal("completed finite tail retained the receive slot")
			}
			peer.mu.Lock()
			defer peer.mu.Unlock()
			if len(peer.snapshotTailMetadata) != 1 || len(peer.snapshotTailMetadata[0]) != 1 || peer.snapshotTailMetadata[0][0] != rpcwire.SnapshotTailReserveFinite {
				t.Fatalf("Snapshot tail request = %v", peer.snapshotTailMetadata)
			}
			if len(peer.subscribeTailMetadata) != 2 || len(peer.subscribeTailMetadata[1]) != 1 || peer.subscribeTailMetadata[1][0] != rpcwire.SnapshotTailFinitePrefix+token {
				t.Fatalf("same-tick Subscribe metadata = %v", peer.subscribeTailMetadata)
			}
			resume := peer.subscribeRequests[1]
			if resume.GetFromLocalSeq() != 21 || len(resume.GetFromSeqPerOrigin()) != 0 || state.seq.Load() != 8 || installer.installCount() != 1 {
				t.Fatalf("tail resume=%v seq=%d installs=%d", resume, state.seq.Load(), installer.installCount())
			}
		})
	}
}

type tailVectorState struct {
	mu      sync.Mutex
	seqs    map[hlc.NodeID]uint64
	applied []*pb.Mutation
}

func (s *tailVectorState) LocalSeq(origin hlc.NodeID) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.seqs[origin]
}

func (s *tailVectorState) SubscribeResumeCursorContext(context.Context) (map[string]uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cursor := make(map[string]uint64, len(s.seqs))
	for origin, seq := range s.seqs {
		cursor[hex.EncodeToString(origin[:])] = seq + 1
	}
	return cursor, nil
}

func (s *tailVectorState) ApplyMutation(_ context.Context, mutation *pb.Mutation) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var origin hlc.NodeID
	copy(origin[:], mutation.GetOrigin())
	if mutation.GetSeq() != s.seqs[origin]+1 {
		return errors.New("noncontiguous test tail")
	}
	s.seqs[origin] = mutation.GetSeq()
	s.applied = append(s.applied, proto.Clone(mutation).(*pb.Mutation))
	return nil
}

func TestAntiEntropySnapshotTailDrainsForeignOriginRange(t *testing.T) {
	peerOrigin := hlc.NodeID{0x67}
	first := hlc.NodeID{0x68}
	second := hlc.NodeID{0x69}
	peerKey := hex.EncodeToString(peerOrigin[:])
	firstKey := hex.EncodeToString(first[:])
	secondKey := hex.EncodeToString(second[:])
	for _, format := range []pb.SnapshotFormat{pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1, pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT} {
		for _, ownRow := range []bool{false, true} {
			name := format.String() + "/no_own_writes"
			if ownRow {
				name = format.String() + "/own_already_covered"
			}
			t.Run(name, func(t *testing.T) {
				cut := map[string]uint64{firstKey: 7, secondKey: 4}
				state := &tailVectorState{seqs: map[hlc.NodeID]uint64{first: 7, second: 4}}
				peer := &installerTestPeer{
					requiredFormat: format, selfOrigin: peerOrigin,
					extraOrigins:       []*pb.OriginState{{Origin: second[:], LastSeq: 6}, {Origin: first[:], LastSeq: 9}},
					snapshotTailValues: []string{strings.Repeat("ef", 32)},
				}
				if ownRow {
					peer.originSeq, cut[peerKey], state.seqs[peerOrigin] = 3, 3, 3
				}
				peer.header = &pb.SnapshotHeader{Format: format, CutoffSeqPerOrigin: cut, CutoffLocalSeq: 20}
				for _, item := range []struct {
					origin hlc.NodeID
					seq    uint64
				}{{first, 8}, {second, 5}, {first, 9}, {second, 6}} {
					mutation := &pb.Mutation{Origin: append([]byte(nil), item.origin[:]...), Seq: item.seq}
					if format == pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT {
						mutation.Op = &pb.MutationOp{Op: &pb.MutationOp_ReplicatedReceiptVertexPut{
							ReplicatedReceiptVertexPut: &pb.ReplicatedReceiptVertexPut{DeploymentEpoch: []byte("epoch"), PolicyFingerprint: []byte("policy")},
						}}
					} else {
						mutation.Op = &pb.MutationOp{Op: &pb.MutationOp_PutVertex{PutVertex: &pb.PutVertexRequest{Vertex: &pb.Vertex{Key: "foreign"}}}}
					}
					peer.subscribeMutations = append(peer.subscribeMutations, mutation)
				}
				server, transport := startTailMetadataPeer(t, peer)
				installer := &scriptedSnapshotInstaller{required: format}
				driver := NewAntiEntropy(AntiEntropyConfig{PeerTransport: transport, SubscribeTimeout: time.Second}, state, state, installer)
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				if err := driver.snapshotFrom(ctx, server.URL); err != nil {
					t.Fatalf("foreign tail catch-up: %v", err)
				}
				if status := peer.statusRequests(); len(status) != 0 {
					t.Fatalf("finite Snapshot tail requested an Origin vector: %v", status)
				}
				if cursor := driver.snapshotResumeLocal(server.URL); cursor != 0 {
					t.Fatalf("signed tail retained a local-only checkpoint: %d", cursor)
				}
				state.mu.Lock()
				defer state.mu.Unlock()
				if len(state.applied) != 4 || state.seqs[first] != 9 || state.seqs[second] != 6 {
					t.Fatalf("foreign tail discarded: applied=%d frontier=%v", len(state.applied), state.seqs)
				}
				for index, expected := range peer.subscribeMutations {
					if !proto.Equal(state.applied[index], expected) {
						t.Fatalf("foreign mutation %d changed in transit", index)
					}
				}
				peer.mu.Lock()
				defer peer.mu.Unlock()
				if len(peer.subscribeRequests) != 1 || len(peer.subscribeTailMetadata[0]) != 1 || peer.subscribeTailMetadata[0][0] != rpcwire.SnapshotTailFinitePrefix+strings.Repeat("ef", 32) {
					t.Fatalf("foreign tail claim metadata = %v", peer.subscribeTailMetadata)
				}
				request := peer.subscribeRequests[0]
				if request.GetFromLocalSeq() != 21 || len(request.GetFromSeqPerOrigin()) != 0 {
					t.Fatalf("foreign tail claim cursor = %v", request)
				}
			})
		}
	}
}

func TestAntiEntropySnapshotTailRequiresExplicitExactCompletion(t *testing.T) {
	foreign := hlc.NodeID{0x6d}
	for _, test := range []struct {
		name       string
		through    []string
		completion []string
		wantSeq    uint64
	}{
		{name: "missing range", through: []string{}, wantSeq: 7},
		{name: "ambiguous range", through: []string{"21", "21"}, wantSeq: 7},
		{name: "invalid range", through: []string{"4999"}, wantSeq: 7},
		{name: "extra frame", through: []string{"20"}, wantSeq: 7},
		{name: "short range", through: []string{"22"}, completion: []string{"22"}, wantSeq: 8},
		{name: "missing completion", completion: []string{}, wantSeq: 8},
		{name: "wrong completion", completion: []string{"20"}, wantSeq: 8},
		{name: "duplicate completion", completion: []string{"21", "21"}, wantSeq: 8},
	} {
		t.Run(test.name, func(t *testing.T) {
			peer := &installerTestPeer{
				finiteTailThrough: test.through, finiteTailCompletion: test.completion,
				subscribeMutation: &pb.Mutation{Origin: foreign[:], Seq: 8},
			}
			server := startInstallerTestPeer(t, peer)
			state := &tailVectorState{seqs: map[hlc.NodeID]uint64{foreign: 7}}
			driver := NewAntiEntropy(AntiEntropyConfig{HTTPClient: defaultH2CClient()}, state, state, NewGraphOnlySnapshotInstaller(state, nil))
			err := driver.catchUpSnapshotTail(t.Context(), server.URL, 21, strings.Repeat("ab", 32))
			if connect.CodeOf(err) != connect.CodeFailedPrecondition || state.LocalSeq(foreign) != test.wantSeq {
				t.Fatalf("tail = %v, frontier = %d, want %d", err, state.LocalSeq(foreign), test.wantSeq)
			}
		})
	}
}

func TestAntiEntropySnapshotFailureLogsOneLocalDiagnosticOutcome(t *testing.T) {
	origin := hlc.NodeID{0x41}
	peer := &installerTestPeer{requiredFormat: pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1,
		frames: graphInstallerLifecycleFrames(), selfOrigin: origin, originSeq: 1, gapFirstSubscribe: true}
	server := startInstallerTestPeer(t, peer)
	var events []string
	cause := connect.NewError(connect.CodeUnavailable, errors.New("controlled live Begin refusal"))
	apply := &snapshotLifecycleMutationApplier{events: &events, beginErr: cause}
	graph := &snapshotLifecycleGraph{events: &events}
	var logs bytes.Buffer
	driver := NewAntiEntropy(AntiEntropyConfig{HTTPClient: defaultH2CClient(),
		SubscribeTimeout: time.Second,
		Logger:           slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn}))}, fixedLocalState{}, apply, testGraphOnlySnapshotInstaller(t, apply, graph))
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	driver.tickPeer(ctx, server.URL)
	lines := strings.Split(strings.TrimSpace(logs.String()), "\n")
	if len(lines) != 1 || !strings.Contains(lines[0], `"msg":"anti-entropy: catch-up failed"`) || !strings.Contains(lines[0], `"snapshot_phase":"live_begin"`) || !strings.Contains(lines[0], `"snapshot_live_started":false`) || !strings.Contains(lines[0], `"snapshot_staged_frames":3`) {
		t.Fatalf("expected one attributed failure outcome: %s", &logs)
	}
}
