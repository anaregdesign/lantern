package replication

// Anti-entropy driver (#186).
//
// The Pump (#185) is the steady-state replication engine: each peer
// holds an open Subscribe stream and pushes deltas as they happen.
// In production every dropped or stalled stream is healed by the
// pump's reconnect loop, but the pump can only detect "my stream
// broke" — not "the peer applied a write but I never received the
// frame" (e.g. silent HTTP/2 keepalive miss, OS-level connection
// reset that the kernel hid from us).
//
// The AntiEntropy driver closes that hole. It periodically calls
// the unary LanternReplicationService.PeerStatus RPC on every
// configured peer and compares the peer's per-origin watermark to
// the local one. When the peer is ahead on its OWN origin (the
// only case anti-entropy can repair via this peer — remote-origin
// gaps must be healed by talking to the originating node, which is
// outside the scope of one peer's mutation log), the driver opens
// a bounded Subscribe(from_seq_per_origin = local_for_peer + 1) and applies
// up to the peer-reported target seq. Missing retained history triggers a
// Snapshot; transient buffer or publication faults defer to the next tick,
// which resumes from the committed origin vector.
//
// LANTERN_ANTI_ENTROPY_INTERVAL controls the tick cadence. The
// default 30s is a deliberate compromise: short enough that a
// permanently-stuck pump heals before users notice divergence,
// long enough that the unary RPC load on healthy clusters is
// negligible. Set to 0 to disable.

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/anaregdesign/lantern/core/hlc"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
	"github.com/anaregdesign/lantern/server/internal/replicationstatus"

	"connectrpc.com/connect"
)

// LocalStateProvider provides a contiguous committed origin watermark.
// Durable executors additionally provide a checked, context-bound read.
type LocalStateProvider interface {
	LocalSeq(origin hlc.NodeID) uint64
}

type committedOriginSequenceProvider interface {
	CommittedOriginSequence(context.Context, hlc.NodeID) (uint64, error)
}

func localOriginSequence(ctx context.Context, source any, origin hlc.NodeID) (seq uint64, found bool, err error) {
	if local, ok := source.(committedOriginSequenceProvider); ok {
		seq, err = local.CommittedOriginSequence(ctx, origin)
		return seq, true, err
	}
	if local, ok := source.(LocalStateProvider); ok {
		return local.LocalSeq(origin), true, nil
	}
	return 0, false, nil
}

// AntiEntropyMetrics is the narrow surface the driver uses to publish
// per-tick counters. Wired by provider/metrics so the driver stays
// independent of prometheus.
//
// origin is the lowercase-hex encoding of the peer's self HLC NodeID
// (i.e. the origin row the driver is comparing against). peer is the
// peer's RPC address as configured in LANTERN_PEERS or resolved by DNS.
type AntiEntropyMetrics interface {
	OnAntiEntropyCycle()
	OnAntiEntropyTick(peer string)
	OnAntiEntropyBehind(peer, origin string, gap uint64)
	OnAntiEntropyCaughtUp(peer, origin string, applied uint64)
	OnAntiEntropyError(peer, reason string)
	OnSearchConfig(peer string, matched bool)
}

type nopAntiEntropyMetrics struct{}

func (nopAntiEntropyMetrics) OnAntiEntropyCycle()                          {}
func (nopAntiEntropyMetrics) OnAntiEntropyTick(string)                     {}
func (nopAntiEntropyMetrics) OnAntiEntropyBehind(string, string, uint64)   {}
func (nopAntiEntropyMetrics) OnAntiEntropyCaughtUp(string, string, uint64) {}
func (nopAntiEntropyMetrics) OnAntiEntropyError(string, string)            {}
func (nopAntiEntropyMetrics) OnSearchConfig(string, bool)                  {}

// AntiEntropyConfig groups the driver's inputs. All fields except
// Peers / Source / Interval are optional; NewAntiEntropy fills defaults.
type AntiEntropyConfig struct {
	// NodeID is the local node's HLC NodeID. Used to skip
	// PeerStatus rows where self_origin == local NodeID (the
	// peer should never be ahead of us on our OWN origin).
	NodeID hlc.NodeID

	// Peers is the static list of peer addresses to poll. Empty (or nil)
	// yields a no-op driver only when Source is also nil.
	Peers []string

	// Source, when non-nil, takes precedence over Peers and is resolved on
	// every anti-entropy cycle. This keeps periodic repair aligned with a
	// dynamic Pump topology such as Kubernetes headless-Service DNS.
	Source PeerSource

	// Interval is the tick cadence. 0 disables the driver
	// entirely (Run returns immediately). A negative value is
	// clamped to the default.
	Interval time.Duration

	// SubscribeTimeout caps the duration of a single
	// catch-up Subscribe stream. Defaults to 30s. Bounding the
	// stream avoids tying up resources when a peer reports a
	// huge gap that would take minutes to drain — the next
	// tick will resume from where we stopped.
	SubscribeTimeout time.Duration

	// Pump, when present, owns the ongoing stream from the same peers.
	// Anti-entropy defers a competing catch-up while that stream is
	// recently active and the peer's origin watermark is advancing.
	Pump *Pump

	// GapWarnThreshold escalates the per-peer catch-up log from
	// info to an additional warn when (peer_seq - local_seq)
	// exceeds this many mutations. 0 disables the warn (the
	// info log still fires). The standard catch-up info log is
	// always emitted regardless of this knob.
	GapWarnThreshold uint64

	// PeerTransport is the same validated HTTPS peer policy used by the
	// pump. It covers PeerStatus, catch-up Subscribe and Snapshot.
	PeerTransport *PeerTransport

	// SearchConfigFingerprint is compared with every PeerStatus response.
	// Empty disables the comparison for narrow unit-test wiring; production
	// always supplies the LanternService fingerprint.
	SearchConfigFingerprint string

	// NamespaceFormat is the exact classified physical-key representation.
	NamespaceFormat string

	// HTTPClient is the http.Client used to open Connect-Go streams
	// against each bearer-free peer. Defaults to defaultH2CClient().
	HTTPClient *http.Client

	// Logger receives lifecycle events. slog.Default() when nil.
	Logger *slog.Logger

	// Metrics receives per-tick events. nopAntiEntropyMetrics{} when nil.
	Metrics AntiEntropyMetrics

	// Lifecycle receives replication observations that affect serving.
	Lifecycle LifecycleObserver
}

// AntiEntropy is the periodic convergence driver. Construct with
// NewAntiEntropy and start with Run(ctx). Run blocks until ctx is
// cancelled (or returns immediately when both Peers and Source are empty, or
// Interval is 0), so it is meant to run alongside the Connect listener and
// pump in an errgroup.
type AntiEntropy struct {
	cfg         AntiEntropyConfig
	local       LocalStateProvider
	apply       MutationApplier
	installer   SnapshotInstaller
	resumeMu    sync.Mutex
	resumeLocal map[string]uint64
	observedMu  sync.Mutex
	observedSeq map[string]uint64
}

// SearchConfigFingerprint returns the immutable effective fingerprint captured
// at construction, independently of later desired Search policy.
func (a *AntiEntropy) SearchConfigFingerprint() string {
	if a == nil {
		return ""
	}
	return a.cfg.SearchConfigFingerprint
}

// UsesPump checks the exact worker installed for progress coordination.
func (a *AntiEntropy) UsesPump(pump *Pump) bool {
	return a != nil && pump != nil && a.cfg.Pump == pump
}

// NewAntiEntropy constructs the driver. local MUST be the same LanternService
// that backs ApplyMutation so the watermark observed at compare-time matches
// the state that newly-applied mutations will update. The installer must use
// the same local state and format as the Pump.
func NewAntiEntropy(cfg AntiEntropyConfig, local LocalStateProvider, apply MutationApplier, installer SnapshotInstaller) *AntiEntropy {
	if cfg.Interval < 0 {
		cfg.Interval = 30 * time.Second
	}
	if cfg.SubscribeTimeout <= 0 {
		cfg.SubscribeTimeout = 30 * time.Second
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.Metrics == nil {
		cfg.Metrics = nopAntiEntropyMetrics{}
	}
	if cfg.Lifecycle == nil {
		cfg.Lifecycle = nopLifecycle{}
	}
	if cfg.PeerTransport != nil {
		cfg.HTTPClient = cfg.PeerTransport.client
	} else if cfg.HTTPClient == nil {
		cfg.HTTPClient = defaultH2CClient()
	}
	return &AntiEntropy{
		cfg: cfg, local: local, apply: apply, installer: installer,
		resumeLocal: make(map[string]uint64),
		observedSeq: make(map[string]uint64),
	}
}

// Run starts the periodic tick loop and blocks until ctx is
// cancelled. Returns nil after all in-flight ticks have completed.
// A driver with neither peers nor a Source, or with a zero interval, is a
// no-op.
func (a *AntiEntropy) Run(ctx context.Context) error {
	if (len(a.cfg.Peers) == 0 && a.cfg.Source == nil) || a.cfg.Interval == 0 {
		a.cfg.Logger.Info("anti-entropy: disabled",
			slog.Int("peers", len(a.cfg.Peers)),
			slog.Bool("dynamic_source", a.cfg.Source != nil),
			slog.Duration("interval", a.cfg.Interval))
		return nil
	}
	a.cfg.Logger.Info("anti-entropy: starting",
		slog.Int("peers", len(a.cfg.Peers)),
		slog.Bool("dynamic_source", a.cfg.Source != nil),
		slog.Duration("interval", a.cfg.Interval))

	t := time.NewTicker(a.cfg.Interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			a.cfg.Logger.Info("anti-entropy: stopped")
			return nil
		case <-t.C:
			a.tickAll(ctx)
		}
	}
}

// tickAll fans out one PeerStatus probe per peer in parallel.
// Per-peer errors are logged and metric'd but never propagated —
// anti-entropy is best-effort.
func (a *AntiEntropy) tickAll(ctx context.Context) {
	a.cfg.Metrics.OnAntiEntropyCycle()
	peers := a.cfg.Peers
	if a.cfg.Source != nil {
		resolved, err := a.cfg.Source.Resolve(ctx)
		if err != nil {
			a.cfg.Logger.Warn("anti-entropy: peer discovery failed", slog.Any("err", err))
			a.cfg.Metrics.OnAntiEntropyError("discovery", "discovery_failed")
			return
		}
		peers = resolved
	}
	a.observedMu.Lock()
	for addr := range a.observedSeq {
		if !slices.Contains(peers, addr) {
			delete(a.observedSeq, addr)
		}
	}
	a.observedMu.Unlock()
	var wg sync.WaitGroup
	for _, addr := range peers {
		wg.Add(1)
		go func(addr string) {
			defer wg.Done()
			a.tickPeer(ctx, addr)
		}(addr)
	}
	wg.Wait()
}

// tickPeer runs one PeerStatus probe + optional catch-up against a
// single peer. Errors are logged and metric'd; the next tick will
// retry.
func (a *AntiEntropy) tickPeer(ctx context.Context, addr string) {
	a.cfg.Metrics.OnAntiEntropyTick(addr)
	log := a.cfg.Logger.With(slog.String("peer", addr))
	baseURL, err := peerURL(addr, a.cfg.PeerTransport)
	if err != nil {
		log.Warn("anti-entropy: unapproved peer", slog.Any("err", err))
		a.cfg.Metrics.OnAntiEntropyError(addr, "peer_rejected")
		return
	}

	cli := graphv1connect.NewLanternReplicationServiceClient(
		a.cfg.HTTPClient, baseURL,
	)

	resp, err := cli.PeerStatus(ctx, connect.NewRequest(&pb.PeerStatusRequest{
		NamespaceFormat: a.cfg.NamespaceFormat,
		OriginScope:     &pb.PeerStatusRequest_ResponderOriginOnly{ResponderOriginOnly: true},
	}))
	if err != nil {
		log.Warn("anti-entropy: PeerStatus failed", slog.Any("err", err))
		a.cfg.Metrics.OnAntiEntropyError(addr, "peerstatus_failed")
		return
	}
	msg := resp.Msg
	if err := compatibleDataNamespace(a.cfg.NamespaceFormat, msg.GetNamespaceFormat()); err != nil {
		log.Error("anti-entropy: peer namespace format is incompatible")
		a.cfg.Metrics.OnAntiEntropyError(addr, "namespace_format_mismatch")
		return
	}
	if !snapshotInstallerCompatible(a.installer, msg.GetRequiredSnapshotFormat()) {
		log.Error("anti-entropy: peer Snapshot format is incompatible with installer",
			slog.String("peer_format", msg.GetRequiredSnapshotFormat().String()),
			slog.String("required_format", requiredSnapshotFormat(a.installer).String()))
		a.cfg.Metrics.OnAntiEntropyError(addr, "snapshot_format_mismatch")
		return
	}
	if a.cfg.SearchConfigFingerprint != "" {
		remote := msg.GetSearchConfigFingerprint()
		matched := remote != "" && remote == a.cfg.SearchConfigFingerprint
		a.cfg.Metrics.OnSearchConfig(addr, matched)
		a.cfg.Lifecycle.SetSearchConfig(addr, matched)
		if !matched {
			log.Error("anti-entropy: search config mismatch",
				slog.String("local_fingerprint", a.cfg.SearchConfigFingerprint),
				slog.String("peer_fingerprint", remote))
		}
	}
	if len(msg.GetSelfOrigin()) == 0 {
		// Peer cannot identify itself — older binary or
		// replication unwired on the peer side. Nothing to do.
		return
	}
	var peerNID hlc.NodeID
	copy(peerNID[:], msg.GetSelfOrigin())
	// Self-skip: a configured peer pointing back to ourselves (e.g.
	// stale DNS in a single-node test) should be ignored.
	if peerNID == a.cfg.NodeID {
		return
	}

	// Find the peer's own row in its OriginStates list. That row
	// is the only one we can repair via this peer — non-self
	// origins represent mutations the peer learned from elsewhere,
	// and the peer's mutation log does not contain them (apply
	// bypasses logMutation), so Subscribe to this peer would not
	// replay them.
	var target uint64
	found := false
	for _, row := range msg.GetOrigins() {
		if len(row.GetOrigin()) != len(peerNID) {
			continue
		}
		match := true
		for i := range peerNID {
			if row.GetOrigin()[i] != peerNID[i] {
				match = false
				break
			}
		}
		if match {
			target = row.GetLastSeq()
			found = true
			break
		}
	}
	if !found || target == 0 {
		// Peer has never appended anything, or no row for self.
		return
	}

	localSeq, _, err := localOriginSequence(ctx, a.local, peerNID)
	if err != nil {
		log.Warn("anti-entropy: local origin cut unavailable", slog.Any("err", err))
		a.cfg.Metrics.OnAntiEntropyError(addr, "local_origin_unavailable")
		return
	}
	pumpAdvancing := a.pumpAdvancing(addr, localSeq)
	if localSeq >= target {
		return
	}
	gap := target - localSeq
	originHex := hex.EncodeToString(peerNID[:])
	a.cfg.Metrics.OnAntiEntropyBehind(addr, originHex, gap)
	a.cfg.Lifecycle.SetLag(addr, originHex, gap)
	log.Info("anti-entropy: peer ahead, catching up",
		slog.Uint64("local_seq", localSeq),
		slog.Uint64("peer_seq", target),
		slog.Uint64("gap", gap))
	if a.cfg.GapWarnThreshold > 0 && gap > a.cfg.GapWarnThreshold {
		log.Warn("anti-entropy: gap exceeds warn threshold",
			slog.String("origin", originHex),
			slog.Uint64("gap", gap),
			slog.Uint64("threshold", a.cfg.GapWarnThreshold))
	}
	if pumpAdvancing {
		log.Debug("anti-entropy: active pump is advancing peer origin",
			slog.Uint64("local_seq", localSeq), slog.Uint64("peer_seq", target))
		return
	}

	applied, err := a.catchUp(ctx, addr, cli, peerNID, localSeq+1, target)
	if err != nil {
		log.Warn("anti-entropy: catch-up failed", append([]any{
			slog.Any("err", err), slog.Uint64("applied", applied)}, snapshotFailureAttrs(err)...)...)
		a.cfg.Metrics.OnAntiEntropyError(addr, "catchup_failed")
		return
	}
	a.cfg.Metrics.OnAntiEntropyCaughtUp(addr, originHex, applied)
	a.cfg.Lifecycle.SetLag(addr, originHex, 0)
	log.Info("anti-entropy: caught up",
		slog.Uint64("applied", applied),
		slog.Uint64("target_seq", target))
}

func (a *AntiEntropy) pumpAdvancing(addr string, localSeq uint64) bool {
	if a.cfg.Pump == nil {
		return false
	}
	a.observedMu.Lock()
	previous, seen := a.observedSeq[addr]
	a.observedSeq[addr] = localSeq
	a.observedMu.Unlock()
	if seen && localSeq <= previous {
		return false
	}
	state, lastEvent := a.cfg.Pump.tracker.activity(addr)
	return !lastEvent.IsZero() && state != PeerStateClosed && time.Since(lastEvent) < a.cfg.SubscribeTimeout
}

// catchUp opens a bounded Subscribe stream and applies mutations
// until the local tracker for peerNID has reached or exceeded
// target. FailedPrecondition triggers a Snapshot install (which itself
// advances the selected format's publication cut) after which catchUp returns
// — the next tick will re-probe.
//
// The responder may have retained mutations from other origins. Include our
// complete committed vector so unrelated evictions do not force a Snapshot;
// the peer's own origin still resumes from the compared watermark.
//
// Returns the number of mutations applied during this call.
func (a *AntiEntropy) catchUp(ctx context.Context, addr string, cli graphv1connect.LanternReplicationServiceClient, peerNID hlc.NodeID, fromSeq, target uint64) (uint64, error) {
	return a.catchUpWithTail(ctx, addr, cli, peerNID, fromSeq, target, nil, "", nil)
}

func (a *AntiEntropy) catchUpWithTail(ctx context.Context, addr string, cli graphv1connect.LanternReplicationServiceClient, peerNID hlc.NodeID, fromSeq, target uint64, tailCursor *snapshotResumeCursor, tailToken string, tailTargets []*pb.OriginState) (uint64, error) {
	tctx, cancel := context.WithTimeout(ctx, a.cfg.SubscribeTimeout)
	defer cancel()
	caughtUp := func() (bool, error) {
		if tailToken == "" {
			seq, _, err := localOriginSequence(ctx, a.local, peerNID)
			return seq >= target, err
		}
		for _, row := range tailTargets {
			seq, _, err := localOriginSequence(ctx, a.local, hlc.NodeID(row.GetOrigin()))
			if err != nil || seq < row.GetLastSeq() {
				return false, err
			}
		}
		return true, nil
	}

	cursor := map[string]uint64{hex.EncodeToString(peerNID[:]): fromSeq}
	fromLocal := a.snapshotResumeLocal(addr)
	if tailCursor != nil {
		fromLocal = tailCursor.local
		for origin, next := range tailCursor.origins {
			if err := tctx.Err(); err != nil {
				return 0, err
			}
			if next > cursor[origin] {
				cursor[origin] = next
			}
		}
	}
	committed, found, err := committedResumeCursor(tctx, a.local)
	if err != nil {
		return 0, err
	}
	if found {
		for origin, next := range committed {
			if err := tctx.Err(); err != nil {
				return 0, err
			}
			if next > cursor[origin] {
				cursor[origin] = next
			}
		}
		origin := hex.EncodeToString(peerNID[:])
		if cursor[origin] < fromSeq {
			cursor[origin] = fromSeq
		}
	}
	request := connect.NewRequest(&pb.SubscribeRequest{
		NamespaceFormat:        a.cfg.NamespaceFormat,
		FromSeqPerOrigin:       cursor,
		FromLocalSeq:           fromLocal,
		AcceptGraphMutations:   true,
		AcceptReceiptEnvelopes: snapshotAcceptsReceiptEnvelopes(a.installer),
	})
	if tailToken != "" {
		request.Header().Set(snapshotTailHeader, tailToken)
	}
	if err := tctx.Err(); err != nil {
		return 0, err
	}
	stream, err := cli.Subscribe(tctx, request)
	if err != nil {
		if tailToken == "" && connect.CodeOf(err) == connect.CodeFailedPrecondition {
			transient, classifyErr := replicationstatus.IsTransientGap(err)
			if classifyErr != nil {
				return 0, classifyErr
			}
			if transient {
				return 0, err
			}
			return 0, a.snapshotAfterGap(ctx, addr, err)
		}
		return 0, err
	}
	defer func() { _ = stream.Close() }()
	// Opening the native stream claims the reservation even when the latest
	// target vector is already covered. Close promptly rather than retaining an
	// unused token until a later anti-entropy tick.
	if tailToken != "" {
		if reached, checkErr := caughtUp(); checkErr != nil || reached {
			return 0, checkErr
		}
	}
	var applied uint64
	for stream.Receive() {
		resp := stream.Msg()
		mu := resp.GetMutation()
		if mu == nil {
			continue
		}
		if err := validateDataMutation(mu, a.cfg.NamespaceFormat); err != nil {
			return applied, err
		}
		if err := a.apply.ApplyMutation(ctx, mu); err != nil {
			return applied, err
		}
		applied++
		// Ordinary catch-up targets the compared peer origin. A reserved
		// Snapshot tail also covers every relayed origin advertised after
		// install, so a covered own-origin row cannot discard other deltas.
		if reached, checkErr := caughtUp(); checkErr != nil || reached {
			return applied, checkErr
		}
	}
	recvErr := stream.Err()
	if tailToken != "" {
		reached, checkErr := caughtUp()
		if checkErr != nil {
			return applied, checkErr
		}
		if !reached {
			if recvErr == nil || errors.Is(recvErr, io.EOF) {
				return applied, connect.NewError(connect.CodeFailedPrecondition, errors.New("Snapshot tail ended before its target vector"))
			}
			return applied, recvErr
		}
	}
	if recvErr == nil || errors.Is(recvErr, io.EOF) {
		return applied, nil
	}
	if tailToken == "" && connect.CodeOf(recvErr) == connect.CodeFailedPrecondition {
		transient, classifyErr := replicationstatus.IsTransientGap(recvErr)
		if classifyErr != nil {
			return applied, classifyErr
		}
		if transient {
			return applied, recvErr
		}
		return applied, a.snapshotAfterGap(ctx, addr, recvErr)
	}
	// Deadline-exceeded from the subscribe timeout is expected
	// when the catch-up window is shorter than the gap — surface as
	// nil so the tick is accounted as a partial success, the next
	// tick will resume.
	if errors.Is(recvErr, context.DeadlineExceeded) || connect.CodeOf(recvErr) == connect.CodeDeadlineExceeded {
		return applied, nil
	}
	return applied, recvErr
}

func (a *AntiEntropy) snapshotAfterGap(ctx context.Context, addr string, reason error) error {
	a.cfg.Logger.Info("anti-entropy: Subscribe gapped, requesting Snapshot",
		slog.String("peer", addr), slog.Any("err", reason))
	return a.snapshotFrom(ctx, addr)
}

// snapshotFrom delegates a full peer Snapshot to the selected installer.
// Triggered by FailedPrecondition on Subscribe. After this returns, the next
// anti-entropy tick will re-probe PeerStatus and resume normal catch-up.
func (a *AntiEntropy) snapshotFrom(ctx context.Context, addr string) error {
	return receivePeerSnapshot(ctx, addr, a.cfg.HTTPClient, a.cfg.PeerTransport, a.cfg.NamespaceFormat, a.installer, a.cfg.PeerTransport != nil,
		func(ctx context.Context, snapshot installedPeerSnapshot) error {
			if snapshot.searchIndexErr != nil {
				a.cfg.Logger.Warn("anti-entropy: snapshot rebuilt graph but search index remains incomplete",
					slog.Any("err", snapshot.searchIndexErr))
			}
			resume := resumeAfterSnapshot(snapshot.Header)
			a.resumeMu.Lock()
			a.resumeLocal[addr] = resume.local
			a.resumeMu.Unlock()
			if snapshot.tail != "" {
				return a.catchUpSnapshotTail(ctx, addr, snapshot.baseURL, resume, snapshot.tail)
			}
			return nil
		})
}

func (a *AntiEntropy) snapshotResumeLocal(addr string) uint64 {
	a.resumeMu.Lock()
	defer a.resumeMu.Unlock()
	return a.resumeLocal[addr]
}

// catchUpSnapshotTail consumes a native Snapshot reservation in the same tick.
// The original reservation deadline may be shorter than the tick interval.
// Capture a fresh finite vector after install, including relayed origins, then
// consume the exact reserved stream until every advertised target is covered.
func (a *AntiEntropy) catchUpSnapshotTail(ctx context.Context, addr, baseURL string, resume snapshotResumeCursor, token string) error {
	cli := graphv1connect.NewLanternReplicationServiceClient(a.cfg.HTTPClient, baseURL)
	status, err := cli.PeerStatus(ctx, connect.NewRequest(&pb.PeerStatusRequest{NamespaceFormat: a.cfg.NamespaceFormat}))
	if err != nil {
		return err
	}
	if err := compatibleDataNamespace(a.cfg.NamespaceFormat, status.Msg.GetNamespaceFormat()); err != nil {
		return err
	}
	if !snapshotInstallerCompatible(a.installer, status.Msg.GetRequiredSnapshotFormat()) {
		return connect.NewError(connect.CodeFailedPrecondition, errors.New("Snapshot tail peer format changed"))
	}
	var peer hlc.NodeID
	if len(status.Msg.GetSelfOrigin()) != len(peer) {
		return connect.NewError(connect.CodeFailedPrecondition, errors.New("Snapshot tail peer origin is invalid"))
	}
	copy(peer[:], status.Msg.GetSelfOrigin())
	if peer == (hlc.NodeID{}) || peer == a.cfg.NodeID {
		return connect.NewError(connect.CodeFailedPrecondition, errors.New("Snapshot tail peer origin is invalid"))
	}
	targets := status.Msg.GetOrigins()
	target, err := snapshotTailTargetSequence(targets, peer)
	if err != nil {
		return err
	}
	from := resume.origins[hex.EncodeToString(peer[:])]
	if from == 0 {
		from = 1
	}
	_, err = a.catchUpWithTail(ctx, addr, cli, peer, from, target, &resume, token, targets)
	return err
}

// Validate and order the owned PeerStatus rows in place. Catch-up uses this
// exact complete vector without building another entry per Origin.
func snapshotTailTargetSequence(targets []*pb.OriginState, peer hlc.NodeID) (uint64, error) {
	invalid := func() (uint64, error) {
		return 0, connect.NewError(connect.CodeFailedPrecondition, errors.New("Snapshot tail target vector is invalid"))
	}
	for _, row := range targets {
		if len(row.GetOrigin()) != len(peer) || row.GetLastSeq() == 0 || hlc.NodeID(row.GetOrigin()) == (hlc.NodeID{}) {
			return invalid()
		}
	}
	slices.SortFunc(targets, func(a, b *pb.OriginState) int {
		return bytes.Compare(a.GetOrigin(), b.GetOrigin())
	})
	var target uint64
	for i, row := range targets {
		if i != 0 && bytes.Equal(targets[i-1].GetOrigin(), row.GetOrigin()) {
			return invalid()
		}
		if bytes.Equal(row.GetOrigin(), peer[:]) {
			target = row.GetLastSeq()
		}
	}
	return target, nil
}
