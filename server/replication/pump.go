// Package replication implements the outbound peer-replication pump (#185).
//
// One *Pump owns one goroutine per peer address in LANTERN_PEERS. Each
// goroutine maintains a long-lived Connect-Go HTTP/2 stream to its peer
// and, in order:
//
//  1. Verifies PeerStatus search-config compatibility, then opens
//     LanternReplicationService.Subscribe with the local committed origin
//     vector (empty only for a cold node).
//  2. If the server proves retained history is missing, opens Snapshot,
//     installs it, and resumes at its cutoffs. A transient buffer overrun or
//     peer publication fault instead retries from the committed origin cursor.
//  3. Applies every received Mutation via the local MutationApplier
//     (LanternService.ApplyMutation). Reading B appends a newly-observed remote
//     mutation to the local log so any replica can serve the full cluster
//     stream; the per-origin watermark prevents relay loops.
//  4. On any other error (connection drop, peer crash, transient
//     Unavailable) the goroutine reconnects with exponential backoff
//     capped at BackoffMax.
//
// Self-echo suppression: a graph-only receiver with proven committed local
// history asks the peer to omit its origin. A cold stream reopens once after
// its first committed self-echo so subsequent frames are filtered at source.
// Any self-origin frame beyond the local committed prefix requires Snapshot
// repair. Receipt-WAL streams retain the full origin history.
//
// LANTERN_PEERS="" (the default) yields a no-op pump: Run returns
// immediately and no goroutines are spawned. This is single-instance
// mode; the rest of the server behaves identically.
package replication

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	coregraph "github.com/anaregdesign/lantern/core/graph"
	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/storage/scratch"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/pb/graph/v1/graphv1connect"
	"github.com/anaregdesign/lantern/server/internal/peerauth"
	"github.com/anaregdesign/lantern/server/internal/prototime"
	"github.com/anaregdesign/lantern/server/internal/replicationstatus"
	"github.com/anaregdesign/lantern/server/internal/rpcwire"
	"github.com/anaregdesign/lantern/server/internal/snapshotedge"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// MutationApplier is the narrow surface the pump uses to replay a
// remote Mutation against the local cache. *service.LanternService
// satisfies it (its ApplyMutation deliberately bypasses logMutation so
// peer-applied writes are not re-broadcast).
type MutationApplier interface {
	// ApplyMutation borrows the frame for the call. Any pending or accepted
	// work that survives the call must have its own owner.
	ApplyMutation(ctx context.Context, m *pb.Mutation) error
}

// A native owner borrows the caller's lifetime for its complete certified
// cursor. In-process standalone helpers can still supply the older method.
type contextualResumeCursorProvider interface {
	SubscribeResumeCursorContext(context.Context) (map[string]uint64, error)
}

type subscribeResumeCursorProvider interface {
	SubscribeResumeCursor() (map[string]uint64, error)
}

func committedResumeCursor(ctx context.Context, source any) (cursor map[string]uint64, found bool, err error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	switch owner := source.(type) {
	case contextualResumeCursorProvider:
		cursor, err = owner.SubscribeResumeCursorContext(ctx)
	case subscribeResumeCursorProvider:
		cursor, err = owner.SubscribeResumeCursor()
	default:
		return nil, false, nil
	}
	if err != nil {
		return nil, true, err
	}
	if err := ctx.Err(); err != nil {
		return nil, true, err
	}
	return cursor, true, nil
}

type selfEchoSkipProvider interface {
	CanSkipSelfEcho(origin hlc.NodeID) bool
}

// SnapshotApplier is the surface the default graph-only installer uses to
// replay frames into the local graph cache. *graphcache.GraphCache[string,
// *pb.Vertex] satisfies it directly via its HLC + ContribID seams added in
// #181.
type SnapshotApplier interface {
	PutVertexWithExpirationHLC(key string, value *pb.Vertex, exp time.Time, ts hlc.Timestamp) bool
	AddEdgeWithExpirationContribHLC(tail, head string, w float32, exp time.Time, cid graphcache.ContribID, ts hlc.Timestamp) bool
	PutEdgeWithExpirationHLC(tail, head string, w float32, exp time.Time, ts hlc.Timestamp) bool
	PutEdgeDerivedAggregateWithExpirationHLC(tail, head string, w float32, exp time.Time, ts hlc.Timestamp) bool
	ApplyVertexCausalBarrierHLC(key string, ts hlc.Timestamp) bool
	ApplyEdgeCausalBarrierHLC(tail, head string, ts hlc.Timestamp) bool
	ApplySnapshotVertexTombstoneHLC(key string, ts hlc.Timestamp, expiration time.Time)
	ApplySnapshotEdgeTombstoneHLC(tail, head string, ts hlc.Timestamp, expiration time.Time)
	ApplySnapshotEdgeContributionTombstoneHLC(key graphcache.EdgeContributionKey[string], ts hlc.Timestamp, expiration time.Time) error
}

type storedSnapshotVertexReplayOpener interface {
	BeginStoredSnapshotVertexReplay(context.Context) (*graphcache.StoredSnapshotVertexReplay[string, *pb.Vertex], error)
}

// SnapshotStream is the transport-neutral receive side consumed by a
// SnapshotInstaller. Connect's client stream satisfies it directly; adapters
// in other server packages can implement the same narrow surface without
// importing Connect or creating a package cycle. The caller retains ownership
// of closing the underlying transport.
type SnapshotStream interface {
	Receive() bool
	Msg() *pb.SnapshotResponse
	Err() error
}

// SnapshotGraphCounts reports the verified graph frames installed from one
// complete Snapshot stream.
type SnapshotGraphCounts struct {
	Vertices                   uint64
	Edges                      uint64
	VertexCausalBarriers       uint64
	EdgeCausalBarriers         uint64
	VertexTombstones           uint64
	EdgeTombstones             uint64
	EdgeContributionTombstones uint64
}

func (c SnapshotGraphCounts) edgesOnlyFloors() bool {
	return (c.EdgeCausalBarriers != 0 || c.EdgeTombstones != 0) &&
		c.Vertices == 0 && c.Edges == 0 && c.VertexCausalBarriers == 0 &&
		c.VertexTombstones == 0 && c.EdgeContributionTombstones == 0
}

// SnapshotInstallResult is returned only after a complete verified install.
// Header is an owned clone, safe to retain for same-responder resume after the
// transport advances or closes.
type SnapshotInstallResult struct {
	Header *pb.SnapshotHeader
	Graph  SnapshotGraphCounts

	searchIndexErr error
}

// SnapshotInstaller owns format-specific Snapshot validation and publication.
// CompatibleFormat is consulted for both PeerStatus and the first wire header.
// RequiredFormat is sent on Snapshot requests and controls whether full
// Subscribe requests opt in to receipt-bearing mutation envelopes.
type SnapshotInstaller interface {
	RequiredFormat() pb.SnapshotFormat
	CompatibleFormat(pb.SnapshotFormat) bool
	Install(context.Context, SnapshotStream) (SnapshotInstallResult, error)
}

// SnapshotTransportLimits bound decoded Snapshot payloads before they reach an
// installer. Connect enforces MaxFrameBytes while reading/decompressing and
// before protobuf unmarshal. MaxStreamBytes counts the exact decompressed
// protobuf payload bytes supplied to the codec, including duplicate fields
// discarded by protobuf normalization.
type SnapshotTransportLimits struct {
	MaxFrameBytes  int
	MaxStreamBytes uint64

	// ReceiptOriginSection allows counted Origin rows on a signed native Receipt cut.
	ReceiptOriginSection bool
	// GraphOriginSection allows counted cutoffs on a signed native GraphOnly cut.
	GraphOriginSection bool
}

type snapshotTransportLimiter interface {
	SnapshotTransportLimits() SnapshotTransportLimits
}

const (
	defaultSnapshotMaxFrameBytes  = 32 << 20
	defaultSnapshotMaxStreamBytes = 512 << 20
)

func snapshotTransportLimitsFor(
	installer SnapshotInstaller,
) (SnapshotTransportLimits, bool, error) {
	if format := requiredSnapshotFormat(installer); !snapshotInstallerCompatible(installer, format) {
		return SnapshotTransportLimits{}, false, connect.NewError(connect.CodeFailedPrecondition,
			fmt.Errorf("no compatible Snapshot installer for local format %s", format))
	}
	configured, ok := installer.(snapshotTransportLimiter)
	if !ok {
		return SnapshotTransportLimits{}, false, nil
	}
	limits := configured.SnapshotTransportLimits()
	if limits.MaxFrameBytes <= 0 ||
		limits.MaxStreamBytes == 0 ||
		limits.MaxStreamBytes > math.MaxInt64 ||
		uint64(limits.MaxFrameBytes) > limits.MaxStreamBytes {
		return SnapshotTransportLimits{}, false, errors.New("snapshot transport limits are invalid")
	}
	return limits, true, nil
}

type boundedSnapshotProtoCodec struct {
	mu          sync.Mutex
	remaining   uint64
	graphOrigin bool
}

func (*boundedSnapshotProtoCodec) Name() string { return "proto" }

func (*boundedSnapshotProtoCodec) Marshal(message any) ([]byte, error) {
	value, ok := message.(proto.Message)
	if !ok {
		return nil, fmt.Errorf("snapshot transport: %T is not a protobuf message", message)
	}
	return proto.Marshal(value)
}

func (c *boundedSnapshotProtoCodec) Unmarshal(data []byte, message any) error {
	value, ok := message.(proto.Message)
	if !ok {
		return fmt.Errorf("snapshot transport: %T is not a protobuf message", message)
	}
	size := uint64(len(data))
	c.mu.Lock()
	if size > c.remaining {
		remaining := c.remaining
		c.mu.Unlock()
		return fmt.Errorf(
			"snapshot transport: decompressed payload size %d exceeds remaining stream budget %d",
			size,
			remaining,
		)
	}
	c.remaining -= size
	c.mu.Unlock()
	if err := proto.Unmarshal(data, value); err != nil {
		return err
	}
	if frame, ok := value.(*pb.SnapshotResponse); c.graphOrigin && ok {
		return validateGraphSnapshotOriginWire(data, frame)
	}
	return nil
}

func newSnapshotClient(
	httpClient connect.HTTPClient,
	baseURL string,
	installer SnapshotInstaller,
	graphOriginsAllowed bool,
) (graphv1connect.LanternReplicationServiceClient, SnapshotTransportLimits, error) {
	limits, bounded, err := snapshotTransportLimitsFor(installer)
	if err != nil {
		return nil, SnapshotTransportLimits{}, err
	}
	options := make([]connect.ClientOption, 0, 2)
	if bounded {
		options = append(
			options,
			connect.WithReadMaxBytes(limits.MaxFrameBytes),
			connect.WithCodec(&boundedSnapshotProtoCodec{
				remaining: limits.MaxStreamBytes, graphOrigin: graphOriginsAllowed && limits.GraphOriginSection,
			}),
		)
	}
	return graphv1connect.NewLanternReplicationServiceClient(
		httpClient,
		baseURL,
		options...,
	), limits, nil
}

type searchIndexRecovery interface {
	BeginSearchIndexRecovery()
	CompleteSearchIndexRecovery() error
}

type snapshotWatermarkApplier interface {
	ApplySnapshotWatermarks(cutoffs map[string]uint64, ts hlc.Timestamp) error
}

type graphSnapshotOriginWatermarkApplier interface {
	ApplySnapshotOriginWatermarks(context.Context, *GraphSnapshotOriginSource, hlc.Timestamp) error
}

// A peer Snapshot can change the graph without emitting each mutation into
// this replica's log. The service closes existing CDC streams before replay
// and admits new ones only after a complete, verified install.
type snapshotInstallGuard interface {
	BeginSnapshotInstallChecked(context.Context, func() error) (finish func(verified bool) error, err error)
}

type snapshotReplayKey struct{}

type snapshotEdgeFloorsOnlyKey struct{}

// SnapshotReplayEdgeFloorsOnly reports the scope verified while capturing a
// sealed GraphOnly replay spool. The marker is private to the installer.
func SnapshotReplayEdgeFloorsOnly(ctx context.Context) bool {
	only, _ := ctx.Value(snapshotEdgeFloorsOnlyKey{}).(bool)
	return only
}

// SnapshotReplayStarted reports whether this installer has attempted any live
// graph or origin change. Only the native graph installer creates the marker.
// A nil result means the caller cannot establish this through the replay loop.
func SnapshotReplayStarted(ctx context.Context) func() bool {
	started, _ := ctx.Value(snapshotReplayKey{}).(*atomic.Bool)
	if started == nil {
		return nil
	}
	return started.Load
}

func beginSnapshotInstall(ctx context.Context, applier MutationApplier) (func(bool) error, error) {
	if guard, ok := applier.(snapshotInstallGuard); ok {
		return guard.BeginSnapshotInstallChecked(ctx, func() error { return checkSnapshotContext(ctx) })
	}
	if _, legacy := applier.(interface{ BeginSnapshotInstall() (func(bool), error) }); legacy {
		return nil, snapshotProtocolError("Snapshot install guard does not support checked publication boundaries")
	}
	return nil, nil
}

type graphOnlySnapshotInstaller struct {
	apply         MutationApplier
	snap          SnapshotApplier
	marks         snapshotWatermarkApplier
	originMarks   graphSnapshotOriginWatermarkApplier
	initialTarget InitialGraphSnapshotTarget

	stageMu            sync.Mutex
	spool              GraphSnapshotSpoolConfig
	configurationError error
	newScratch         func(context.Context, GraphSnapshotSpoolConfig) (*snapshotScratch, error)
}

// NewGraphOnlySnapshotInstaller returns one disk-staged receiver strategy shared
// by a runtime's Pump and anti-entropy workers. The explicit configuration owns
// a dedicated private directory and finite total disk/frame budgets. Missing or
// invalid configuration rejects recovery before consuming any source frame;
// there is no implicit memory, temporary-directory or receipt-WAL fallback.
func NewGraphOnlySnapshotInstaller(apply MutationApplier, snap SnapshotApplier, configs ...GraphSnapshotSpoolConfig) SnapshotInstaller {
	return newGraphOnlySnapshotInstaller(apply, snap, nil, configs...)
}

// NewStoredGraphOnlySnapshotInstaller lets a durable runtime stage eligible
// GraphOnly images into an unpublished generation. Other images use the same
// checked merge path as NewGraphOnlySnapshotInstaller.
func NewStoredGraphOnlySnapshotInstaller(apply MutationApplier, snap SnapshotApplier, target InitialGraphSnapshotTarget, config GraphSnapshotSpoolConfig) SnapshotInstaller {
	return newGraphOnlySnapshotInstaller(apply, snap, target, config)
}

// NewStoredGraphOnlySnapshotInstallerWithVolumeBudget shares the spool's
// configured maximum with the other participating writers on its volume.
func NewStoredGraphOnlySnapshotInstallerWithVolumeBudget(apply MutationApplier, snap SnapshotApplier, target InitialGraphSnapshotTarget,
	config GraphSnapshotSpoolConfig, budget *scratch.VolumeBudget,
) SnapshotInstaller {
	installer := newGraphOnlySnapshotInstaller(apply, snap, target, config)
	installer.newScratch = func(ctx context.Context, config GraphSnapshotSpoolConfig) (*snapshotScratch, error) {
		return openSnapshotScratch(ctx, config, budget)
	}
	return installer
}

func newGraphOnlySnapshotInstaller(apply MutationApplier, snap SnapshotApplier, target InitialGraphSnapshotTarget, configs ...GraphSnapshotSpoolConfig) *graphOnlySnapshotInstaller {
	installer := &graphOnlySnapshotInstaller{apply: apply, snap: snap, initialTarget: target, newScratch: newSnapshotScratch}
	if len(configs) == 1 {
		installer.spool = configs[0]
		installer.configurationError = installer.spool.Validate()
	} else {
		installer.configurationError = errors.New("graph Snapshot recovery requires explicit private spool configuration")
	}
	installer.marks, _ = apply.(snapshotWatermarkApplier)
	installer.originMarks, _ = apply.(graphSnapshotOriginWatermarkApplier)
	return installer
}

func (i *graphOnlySnapshotInstaller) supportsCountedGraphOrigins() bool {
	_, guarded := i.apply.(snapshotInstallGuard)
	return i.initialTarget != nil && i.originMarks != nil && guarded
}

func (*graphOnlySnapshotInstaller) RequiredFormat() pb.SnapshotFormat {
	return pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1
}

func (*graphOnlySnapshotInstaller) CompatibleFormat(format pb.SnapshotFormat) bool {
	return graphOnlySnapshotFormat(format)
}

type snapshotFramePhase uint8

const (
	snapshotPhaseVertexBarrier snapshotFramePhase = iota + 1
	snapshotPhaseEdgeBarrier
	snapshotPhaseVertexTombstone
	snapshotPhaseEdgeTombstone
	snapshotPhaseEdgeContributionTombstone
	snapshotPhaseVertex
	snapshotPhaseEdge
	snapshotPhaseFooter
)

type snapshotReplayCounts struct {
	vertices                  uint64
	edges                     uint64
	vertexBarrier             uint64
	edgeBarrier               uint64
	vertexTombstone           uint64
	edgeTombstone             uint64
	edgeContributionTombstone uint64
}

func (c snapshotReplayCounts) graphCounts() SnapshotGraphCounts {
	return SnapshotGraphCounts{
		Vertices:                   c.vertices,
		Edges:                      c.edges,
		VertexCausalBarriers:       c.vertexBarrier,
		EdgeCausalBarriers:         c.edgeBarrier,
		VertexTombstones:           c.vertexTombstone,
		EdgeTombstones:             c.edgeTombstone,
		EdgeContributionTombstones: c.edgeContributionTombstone,
	}
}

// snapshotReplayState validates the default graph-only install. It fail-closes
// on truncation, duplicate framing, and body reordering before the installer
// advances durable resume watermarks.
type snapshotReplayState struct {
	gotHeader bool
	sawFooter bool
	phase     snapshotFramePhase
	header    *pb.SnapshotHeader
	counts    snapshotReplayCounts
	want      snapshotReplayCounts
}

func snapshotProtocolError(format string, args ...any) error {
	return connect.NewError(connect.CodeInternal, fmt.Errorf("snapshot: "+format, args...))
}

func graphOnlySnapshotFormat(format pb.SnapshotFormat) bool {
	return format == pb.SnapshotFormat_SNAPSHOT_FORMAT_UNSPECIFIED ||
		format == pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1
}

func requiredSnapshotFormat(installer SnapshotInstaller) pb.SnapshotFormat {
	if installer == nil {
		return pb.SnapshotFormat_SNAPSHOT_FORMAT_UNSPECIFIED
	}
	return installer.RequiredFormat()
}

func snapshotInstallerCompatible(installer SnapshotInstaller, format pb.SnapshotFormat) bool {
	switch requiredSnapshotFormat(installer) {
	case pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1:
		if !graphOnlySnapshotFormat(format) {
			return false
		}
	case pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT:
		if format != pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT {
			return false
		}
	default:
		return false
	}
	return installer.CompatibleFormat(format)
}

func snapshotAcceptsReceiptEnvelopes(installer SnapshotInstaller) bool {
	return requiredSnapshotFormat(installer) == pb.SnapshotFormat_SNAPSHOT_FORMAT_RECEIPT
}

type prefetchedSnapshotStream struct {
	stream  SnapshotStream
	first   *pb.SnapshotResponse
	current *pb.SnapshotResponse
	pending bool
}

func (s *prefetchedSnapshotStream) Receive() bool {
	if s.pending {
		s.pending = false
		s.current = s.first
		return true
	}
	if !s.stream.Receive() {
		s.current = nil
		return false
	}
	s.current = s.stream.Msg()
	return true
}

func (s *prefetchedSnapshotStream) Msg() *pb.SnapshotResponse {
	return s.current
}

func (s *prefetchedSnapshotStream) Err() error {
	return s.stream.Err()
}

// installSnapshot rejects a downgrade or incompatible first header before the
// selected installer can mutate state, then replays that header through the
// transport-neutral stream so format-specific installers still validate the
// complete framing themselves.
func installSnapshot(
	ctx context.Context,
	installer SnapshotInstaller,
	stream SnapshotStream,
) (SnapshotInstallResult, error) {
	if installer == nil {
		return SnapshotInstallResult{}, snapshotProtocolError("no installer configured")
	}
	// The bounded graph strategy owns admission before the first decoded frame
	// and validates/clones its header as part of the complete staged image.
	if graph, ok := installer.(*graphOnlySnapshotInstaller); ok {
		return graph.Install(ctx, stream)
	}
	if !stream.Receive() {
		if err := stream.Err(); err != nil && !errors.Is(err, io.EOF) {
			return SnapshotInstallResult{}, err
		}
		return SnapshotInstallResult{}, snapshotProtocolError("stream ended before header")
	}
	first := stream.Msg()
	header := first.GetHeader()
	if header == nil {
		return SnapshotInstallResult{}, snapshotProtocolError("first frame is not a header")
	}
	if !snapshotInstallerCompatible(installer, header.GetFormat()) {
		return SnapshotInstallResult{}, connect.NewError(
			connect.CodeFailedPrecondition,
			fmt.Errorf(
				"snapshot: installer requires %s, peer sent %s",
				installer.RequiredFormat(), header.GetFormat(),
			),
		)
	}
	ownedHeader := proto.Clone(header).(*pb.SnapshotHeader)
	result, err := installer.Install(ctx, &prefetchedSnapshotStream{
		stream: stream, first: first, pending: true,
	})
	if err != nil {
		return SnapshotInstallResult{}, err
	}
	result.Header = ownedHeader
	return result, nil
}

func (s *snapshotReplayState) acceptHeader(header *pb.SnapshotHeader) error {
	if header == nil {
		return snapshotProtocolError("nil header frame")
	}
	if s.gotHeader || s.phase != 0 || s.sawFooter {
		return snapshotProtocolError("duplicate or out-of-order header frame")
	}
	// This receiver installs only graph state. Receipt format is handled by
	// the staged graph+receipt installer, never by this path.
	if !graphOnlySnapshotFormat(header.GetFormat()) {
		return connect.NewError(connect.CodeFailedPrecondition, errors.New("graph-only receiver cannot install this Snapshot format"))
	}
	s.gotHeader = true
	s.header = header
	return nil
}

func (s *snapshotReplayState) acceptBody(kind string, next snapshotFramePhase) error {
	if !s.gotHeader {
		return snapshotProtocolError("%s frame before header", kind)
	}
	if s.sawFooter {
		return snapshotProtocolError("%s frame after footer", kind)
	}
	if next < s.phase {
		return snapshotProtocolError("out-of-order %s frame", kind)
	}
	s.phase = next
	return nil
}

func (s *snapshotReplayState) acceptFooter(footer *pb.SnapshotFooter) error {
	if footer == nil {
		return snapshotProtocolError("nil footer frame")
	}
	if !s.gotHeader {
		return snapshotProtocolError("footer frame before header")
	}
	if s.sawFooter {
		return snapshotProtocolError("duplicate footer frame")
	}
	s.sawFooter = true
	s.phase = snapshotPhaseFooter
	s.want = snapshotReplayCounts{
		vertices:                  footer.GetVertexCount(),
		edges:                     footer.GetEdgeCount(),
		vertexBarrier:             footer.GetVertexCausalBarrierCount(),
		edgeBarrier:               footer.GetEdgeCausalBarrierCount(),
		vertexTombstone:           footer.GetVertexTombstoneCount(),
		edgeTombstone:             footer.GetEdgeTombstoneCount(),
		edgeContributionTombstone: footer.GetEdgeContributionTombstoneCount(),
	}
	return nil
}

func (s *snapshotReplayState) validateComplete() error {
	if !s.gotHeader {
		return snapshotProtocolError("stream ended before header")
	}
	if !s.sawFooter {
		return snapshotProtocolError("stream ended before footer")
	}
	if s.counts != s.want {
		return snapshotProtocolError(
			"footer count mismatch: applied vertices=%d edges=%d vertex_barriers=%d edge_barriers=%d vertex_tombstones=%d edge_tombstones=%d edge_contribution_tombstones=%d; footer vertices=%d edges=%d vertex_barriers=%d edge_barriers=%d vertex_tombstones=%d edge_tombstones=%d edge_contribution_tombstones=%d",
			s.counts.vertices, s.counts.edges, s.counts.vertexBarrier, s.counts.edgeBarrier, s.counts.vertexTombstone, s.counts.edgeTombstone, s.counts.edgeContributionTombstone,
			s.want.vertices, s.want.edges, s.want.vertexBarrier, s.want.edgeBarrier, s.want.vertexTombstone, s.want.edgeTombstone, s.want.edgeContributionTombstone,
		)
	}
	return nil
}

func snapshotFloorHLC(stamp *pb.HLCTimestamp) (hlc.Timestamp, error) {
	if stamp == nil || stamp.GetWallNs() <= 0 || len(stamp.GetNodeId()) != len(hlc.NodeID{}) {
		return hlc.Timestamp{}, snapshotProtocolError("invalid causal floor HLC")
	}
	ts := snapshotHLC(stamp)
	if ts.NodeID == (hlc.NodeID{}) {
		return hlc.Timestamp{}, snapshotProtocolError("zero causal floor NodeID")
	}
	return ts, nil
}

func snapshotTombstoneFields(stamp *pb.HLCTimestamp, expiration *timestamppb.Timestamp) (hlc.Timestamp, time.Time, error) {
	ts, err := snapshotFloorHLC(stamp)
	if err != nil {
		return hlc.Timestamp{}, time.Time{}, err
	}
	if expiration == nil || expiration.CheckValid() != nil ||
		!expiration.AsTime().After(time.Unix(0, 0)) {
		return hlc.Timestamp{}, time.Time{}, snapshotProtocolError("invalid Delete tombstone expiration")
	}
	return ts, expiration.AsTime(), nil
}

// applySnapshotEdge re-applies one snapshot edge contribution into the local
// cache via snap. A Put-origin (LWW-Register) contribution carries a zero
// ContribID: re-applying it through AddEdgeWithExpirationContribHLC hits the
// dedup-disabled branch of addWithExpirationContrib (a zero cid disables dedup)
// and G-Set-APPENDs a fresh weight value on every snapshot pass, so a node that
// keeps re-snapshotting — e.g. anti-entropy re-syncs under sustained write load
// — accumulates unbounded duplicate contributions and leaks heap (#735). Routing
// zero-cid contributions through the LWW PutEdgeWithExpirationHLC makes the
// re-apply an idempotent overwrite; non-zero (AddEdge-origin) contributions keep
// their ContribID and the dedup-aware AddEdge path.
func applySnapshotEdge(snap SnapshotApplier, tail, head string, weight float32, exp time.Time, cid graphcache.ContribID, ts hlc.Timestamp) {
	if cid.IsZero() {
		snap.PutEdgeWithExpirationHLC(tail, head, weight, exp, ts)
		return
	}
	snap.AddEdgeWithExpirationContribHLC(tail, head, weight, exp, cid, ts)
}

// A flag-bearing private frame requires the generic batch effect seams. It is
// never downgraded to legacy endpoint creation by a narrow adapter.
type snapshotEdgeEffectApplier interface {
	PutEdgesWithExpirationHLCOutcomes([]graphcache.EdgeItem[string], hlc.Timestamp) []graphcache.PutOutcome
	AddEdgesWithExpirationContribHLC([]graphcache.EdgeItem[string], hlc.Timestamp) graphcache.EdgeAddOutcomes
}

func applySnapshotEdgeEffect(snap SnapshotApplier, edge *pb.SnapshotEdge, row snapshotEdgeRow) error {
	if !edge.GetNoEndpointCreation() {
		if row.derivedAggregate {
			snap.PutEdgeDerivedAggregateWithExpirationHLC(edge.GetTail(), edge.GetHead(), row.weight, row.expiration, row.hlc)
		} else {
			applySnapshotEdge(snap, edge.GetTail(), edge.GetHead(), row.weight, row.expiration, row.contribID, row.hlc)
		}
		return nil
	}
	effects, ok := snap.(snapshotEdgeEffectApplier)
	if !ok {
		return snapshotProtocolError("snapshot installer does not support Edge-only effects")
	}
	items := []graphcache.EdgeItem[string]{{Tail: edge.GetTail(), Head: edge.GetHead(), Weight: row.weight,
		Expiration: row.expiration, ContribID: row.contribID, DerivedAggregate: row.derivedAggregate, NoEndpointCreation: true}}
	if row.contribID.IsZero() {
		effects.PutEdgesWithExpirationHLCOutcomes(items, row.hlc)
	} else {
		effects.AddEdgesWithExpirationContribHLC(items, row.hlc)
	}
	return nil
}

type snapshotEdgeRow struct {
	weight           float32
	expiration       time.Time
	contribID        graphcache.ContribID
	hlc              hlc.Timestamp
	derivedAggregate bool
}

// walkSnapshotEdgeRows validates row syntax and visits rows in wire order.
// The installer certifies identity uniqueness in its disk index before the
// live pass. Each Add retains its own causal HLC across a Put reset.
func walkSnapshotEdgeRows(edge *pb.SnapshotEdge, visit func(snapshotEdgeRow) error) error {
	if edge == nil || edge.GetTail() == "" || edge.GetHead() == "" ||
		(edge.GetDerivedAggregate() == nil && len(edge.GetContributions()) == 0) ||
		(edge.GetDerivedAggregate() != nil && len(edge.GetContributions()) != 0) {
		return snapshotProtocolError("nil or empty live edge payload")
	}
	var putHLC hlc.Timestamp
	if edge.GetHlc() != nil {
		var err error
		putHLC, err = snapshotFloorHLC(edge.GetHlc())
		if err != nil {
			return snapshotProtocolError("invalid live edge Put floor")
		}
	}
	contributions := edge.GetContributions()
	seenPut := false
	if aggregate := edge.GetDerivedAggregate(); aggregate != nil {
		if putHLC != (hlc.Timestamp{}) ||
			coregraph.IsFiniteEdgeSourceWeight(aggregate.GetWeight()) {
			return snapshotProtocolError("invalid derived live edge aggregate")
		}
		expiration, err := prototime.CheckedExpiration(aggregate.GetExpiration())
		if err != nil {
			return snapshotProtocolError("invalid derived live edge aggregate expiration: %v", err)
		}
		if visit != nil {
			if err := visit(snapshotEdgeRow{
				weight: aggregate.GetWeight(), expiration: expiration, derivedAggregate: true,
			}); err != nil {
				return err
			}
		}
		contributions = aggregate.GetAdds()
		seenPut = true
	}
	for _, contribution := range contributions {
		if contribution == nil {
			return snapshotProtocolError("nil live edge contribution")
		}
		if !coregraph.IsFiniteEdgeSourceWeight(contribution.GetWeight()) {
			return snapshotProtocolError("non-finite live edge contribution weight")
		}
		expiration, err := prototime.CheckedExpiration(contribution.GetExpiration())
		if err != nil {
			return snapshotProtocolError("invalid live edge contribution expiration: %v", err)
		}
		var id graphcache.ContribID
		rawID := contribution.GetContribId()
		if len(rawID) != 0 && len(rawID) != len(id) {
			return snapshotProtocolError("invalid live edge ContribID length")
		}
		copy(id[:], rawID)
		row := snapshotEdgeRow{
			weight: contribution.GetWeight(), expiration: expiration,
			contribID: id,
		}
		if id.IsZero() {
			if seenPut || len(rawID) != 0 {
				return snapshotProtocolError("duplicate or zero live edge Put identity")
			}
			if stamp := contribution.GetHlc(); stamp != nil && snapshotHLC(stamp) != putHLC {
				return snapshotProtocolError("live edge Put HLC differs from floor")
			}
			seenPut = true
			row.hlc = putHLC
		} else {
			addHLC, err := snapshotFloorHLC(contribution.GetHlc())
			if err != nil {
				return snapshotProtocolError("invalid live edge Add HLC")
			}
			// The frame's reset cutoff is known even before reading its Put row.
			if !putHLC.Less(addHLC) {
				return snapshotProtocolError("live edge Add is not newer than the Put floor")
			}
			row.hlc = addHLC
		}
		if visit != nil {
			if err := visit(row); err != nil {
				return err
			}
		}
	}
	return nil
}

func (i *graphOnlySnapshotInstaller) replaySnapshot(ctx context.Context, stream *graphSnapshotStage, publish bool, identities *snapshotIdentityIndex, initial *initialGraphSnapshotEligibility, diagnostic *snapshotInstallDiagnostic) (_ SnapshotInstallResult, resultErr error) {
	var started atomic.Bool
	if publish {
		ctx = context.WithValue(ctx, snapshotReplayKey{}, &started)
	}
	var finishInstall func(bool) error
	var vertexReplay *graphcache.StoredSnapshotVertexReplay[string, *pb.Vertex]
	defer func() {
		if vertexReplay != nil {
			if err := vertexReplay.Close(); err != nil {
				resultErr = errors.Join(resultErr, err)
			}
		}
		if finishInstall != nil {
			_ = finishInstall(false)
		}
	}()
	var recovery searchIndexRecovery
	var searchIndexErr error
	var replay snapshotReplayState
	var edgeSequence snapshotedge.Sequence
	var edgeIdentity snapshotIdentityEdgeFrame
	for stream.Receive() {
		if diagnostic != nil {
			diagnostic.liveFramesRead++
		}
		if err := checkSnapshotContext(ctx); err != nil {
			return SnapshotInstallResult{}, err
		}
		resp := stream.Msg()
		if publish && finishInstall != nil && !started.Load() {
			switch resp.GetEntry().(type) {
			case *pb.SnapshotResponse_Header, *pb.SnapshotResponse_Footer:
			default:
				started.Store(true)
			}
		}
		switch e := resp.GetEntry().(type) {
		case *pb.SnapshotResponse_Header:
			if err := replay.acceptHeader(e.Header); err != nil {
				return SnapshotInstallResult{}, err
			}
			if !publish {
				// The transport can reuse its Header before later causal
				// checks and before the sealed source is passed to a target.
				replay.header = proto.Clone(replay.header).(*pb.SnapshotHeader)
				continue
			}
			if err := checkSnapshotContext(ctx); err != nil {
				return SnapshotInstallResult{}, err
			}
			var err error
			finishInstall, err = beginSnapshotInstall(ctx, i.apply)
			if err != nil {
				return SnapshotInstallResult{}, err
			}
			if opener, ok := i.snap.(storedSnapshotVertexReplayOpener); ok && finishInstall != nil {
				vertexReplay, err = opener.BeginStoredSnapshotVertexReplay(ctx)
				if err != nil {
					return SnapshotInstallResult{}, err
				}
			}
			if diagnostic != nil {
				diagnostic.liveStarted = true
				diagnostic.enter("live_replay")
			}
			// A mismatched or malformed first header must not mark an intact
			// search index incomplete. Begin recovery only after format and
			// install admission have both succeeded.
			if candidate, ok := i.snap.(searchIndexRecovery); ok {
				recovery = candidate
				recovery.BeginSearchIndexRecovery()
			}
		case *pb.SnapshotResponse_VertexCausalBarrier:
			if err := replay.acceptBody("vertex causal barrier", snapshotPhaseVertexBarrier); err != nil {
				return SnapshotInstallResult{}, err
			}
			barrier := e.VertexCausalBarrier
			if barrier == nil {
				return SnapshotInstallResult{}, snapshotProtocolError("nil vertex causal barrier")
			}
			ts, err := snapshotFloorHLC(barrier.GetHlc())
			if err != nil || barrier.GetKey() == "" {
				return SnapshotInstallResult{}, snapshotProtocolError("invalid vertex causal barrier")
			}
			if initial != nil {
				initial.vertexBarrier(barrier.GetKey())
			}
			if vertexReplay != nil {
				if err := vertexReplay.ApplyBarrier(barrier.GetKey(), ts); err != nil {
					return SnapshotInstallResult{}, err
				}
			} else if publish {
				i.snap.ApplyVertexCausalBarrierHLC(barrier.GetKey(), ts)
			}
			replay.counts.vertexBarrier++
		case *pb.SnapshotResponse_EdgeCausalBarrier:
			if err := replay.acceptBody("edge causal barrier", snapshotPhaseEdgeBarrier); err != nil {
				return SnapshotInstallResult{}, err
			}
			barrier := e.EdgeCausalBarrier
			if barrier == nil {
				return SnapshotInstallResult{}, snapshotProtocolError("nil edge causal barrier")
			}
			ts, err := snapshotFloorHLC(barrier.GetHlc())
			if err != nil || barrier.GetTail() == "" || barrier.GetHead() == "" {
				return SnapshotInstallResult{}, snapshotProtocolError("invalid edge causal barrier")
			}
			if initial != nil {
				initial.edgeBarrier(barrier.GetTail(), barrier.GetHead())
			}
			if publish {
				i.snap.ApplyEdgeCausalBarrierHLC(barrier.GetTail(), barrier.GetHead(), ts)
			}
			replay.counts.edgeBarrier++
		case *pb.SnapshotResponse_VertexTombstone:
			if err := replay.acceptBody("vertex tombstone", snapshotPhaseVertexTombstone); err != nil {
				return SnapshotInstallResult{}, err
			}
			marker := e.VertexTombstone
			if marker == nil || marker.GetKey() == "" {
				return SnapshotInstallResult{}, snapshotProtocolError("nil or empty vertex tombstone")
			}
			ts, exp, err := snapshotTombstoneFields(marker.GetHlc(), marker.GetExpiration())
			if err != nil {
				return SnapshotInstallResult{}, err
			}
			if initial != nil {
				initial.vertexTombstone(marker.GetKey())
			}
			if vertexReplay != nil {
				if err := vertexReplay.ApplyTombstone(marker.GetKey(), ts, exp); err != nil {
					return SnapshotInstallResult{}, err
				}
			} else if publish {
				i.snap.ApplySnapshotVertexTombstoneHLC(marker.GetKey(), ts, exp)
			}
			replay.counts.vertexTombstone++
		case *pb.SnapshotResponse_EdgeTombstone:
			if err := replay.acceptBody("edge tombstone", snapshotPhaseEdgeTombstone); err != nil {
				return SnapshotInstallResult{}, err
			}
			marker := e.EdgeTombstone
			if marker == nil || marker.GetTail() == "" || marker.GetHead() == "" {
				return SnapshotInstallResult{}, snapshotProtocolError("nil or empty edge tombstone")
			}
			ts, exp, err := snapshotTombstoneFields(marker.GetHlc(), marker.GetExpiration())
			if err != nil {
				return SnapshotInstallResult{}, err
			}
			if initial != nil {
				initial.edgeTombstone(marker.GetTail(), marker.GetHead())
			}
			if publish {
				i.snap.ApplySnapshotEdgeTombstoneHLC(marker.GetTail(), marker.GetHead(), ts, exp)
			}
			replay.counts.edgeTombstone++
		case *pb.SnapshotResponse_EdgeContributionTombstone:
			if err := replay.acceptBody("edge contribution tombstone", snapshotPhaseEdgeContributionTombstone); err != nil {
				return SnapshotInstallResult{}, err
			}
			marker := e.EdgeContributionTombstone
			if marker == nil || marker.GetTail() == "" || marker.GetHead() == "" {
				return SnapshotInstallResult{}, snapshotProtocolError("nil or empty edge contribution tombstone")
			}
			idBytes := marker.GetContribId()
			if len(idBytes) != len(graphcache.ContribID{}) {
				return SnapshotInstallResult{}, snapshotProtocolError("invalid edge contribution tombstone ContribID length")
			}
			var id graphcache.ContribID
			copy(id[:], idBytes)
			if id.IsZero() {
				return SnapshotInstallResult{}, snapshotProtocolError("zero edge contribution tombstone ContribID")
			}
			ts, exp, err := snapshotTombstoneFields(marker.GetHlc(), marker.GetExpiration())
			if err != nil {
				return SnapshotInstallResult{}, err
			}
			cutoff, err := snapshotFloorHLC(replay.header.GetCutoffHlc())
			if err != nil || cutoff.Less(ts) {
				return SnapshotInstallResult{}, snapshotProtocolError("edge contribution tombstone exceeds snapshot causal cutoff or has an unknown origin")
			}
			known, err := graphSnapshotOriginKnown(ctx, replay.header, stream.origins, ts.NodeID)
			if err != nil {
				return SnapshotInstallResult{}, err
			}
			if !known {
				return SnapshotInstallResult{}, snapshotProtocolError("edge contribution tombstone exceeds snapshot causal cutoff or has an unknown origin")
			}
			key := graphcache.EdgeContributionKey[string]{
				Tail: marker.GetTail(), Head: marker.GetHead(), ContribID: id,
			}
			if initial != nil {
				initial.contributionTombstone(key)
			}
			if identities != nil {
				if err := identities.AddContribution(key.Tail, key.Head, id, true); err != nil {
					return SnapshotInstallResult{}, err
				}
			}
			if publish {
				if err := i.snap.ApplySnapshotEdgeContributionTombstoneHLC(key, ts, exp); err != nil {
					return SnapshotInstallResult{}, snapshotProtocolError("apply edge contribution tombstone: %v", err)
				}
			}
			replay.counts.edgeContributionTombstone++
		case *pb.SnapshotResponse_Vertex:
			if err := replay.acceptBody("vertex", snapshotPhaseVertex); err != nil {
				return SnapshotInstallResult{}, err
			}
			sv := e.Vertex
			if sv == nil || sv.GetVertex() == nil {
				return SnapshotInstallResult{}, snapshotProtocolError("nil vertex payload")
			}
			v := sv.GetVertex()
			if value, ok := v.GetValue().(*pb.Vertex_Timestamp); ok &&
				(value == nil || value.Timestamp == nil || value.Timestamp.CheckValid() != nil) {
				return SnapshotInstallResult{}, snapshotProtocolError("invalid live vertex timestamp value")
			}
			expiration, err := prototime.CheckedExpiration(v.GetExpiration())
			if err != nil {
				return SnapshotInstallResult{}, snapshotProtocolError("invalid live vertex expiration: %v", err)
			}
			if initial != nil {
				initial.vertex(v.GetKey(), sv.GetHlc(), expiration)
			}
			if vertexReplay != nil {
				if err := vertexReplay.Put(v.GetKey(), v, expiration, snapshotHLC(sv.GetHlc())); err != nil {
					return SnapshotInstallResult{}, err
				}
			} else if publish {
				i.snap.PutVertexWithExpirationHLC(v.GetKey(), v, expiration, snapshotHLC(sv.GetHlc()))
			}
			replay.counts.vertices++
		case *pb.SnapshotResponse_Edge:
			if err := replay.acceptBody("edge", snapshotPhaseEdge); err != nil {
				return SnapshotInstallResult{}, err
			}
			se := e.Edge
			first, err := edgeSequence.Accept(se)
			if err != nil {
				return SnapshotInstallResult{}, snapshotProtocolError("%v", err)
			}
			if replay.header.GetNamespaceFormat() != "" && !se.GetNoEndpointCreation() {
				return SnapshotInstallResult{}, snapshotProtocolError("namespaced Snapshot requires an Edge-only effect")
			}
			if initial != nil && !se.GetNoEndpointCreation() {
				initial.ordinaryEdge = true
			}
			// Preserve whole-frame syntax validation before staging any of
			// its identities or applying any of its live effects. The second
			// walk uses the same decoded frame and needs no row array.
			if err := walkSnapshotEdgeRows(se, nil); err != nil {
				return SnapshotInstallResult{}, err
			}
			if identities != nil {
				if first {
					edgeIdentity, err = identities.addEdgeFrame(se.GetTail(), se.GetHead())
					if err != nil {
						return SnapshotInstallResult{}, err
					}
				}
				if err := walkSnapshotEdgeRows(se, func(row snapshotEdgeRow) error {
					if initial != nil && !initial.ineligible {
						initial.edgeSourceDeadline = earliestSnapshotDeadline(initial.edgeSourceDeadline, row.expiration)
					}
					if row.contribID.IsZero() {
						return nil
					}
					return edgeIdentity.addContribution(row.contribID)
				}); err != nil {
					return SnapshotInstallResult{}, err
				}
			}
			if se.GetNoEndpointCreation() {
				if _, ok := i.snap.(snapshotEdgeEffectApplier); !ok {
					return SnapshotInstallResult{}, snapshotProtocolError("snapshot installer does not support Edge-only effects")
				}
			}
			if publish {
				if err := walkSnapshotEdgeRows(se, func(row snapshotEdgeRow) error {
					return applySnapshotEdgeEffect(i.snap, se, row)
				}); err != nil {
					return SnapshotInstallResult{}, err
				}
			}
			if first {
				replay.counts.edges++
			}
		case *pb.SnapshotResponse_Footer:
			if err := edgeSequence.Finish(); err != nil {
				return SnapshotInstallResult{}, snapshotProtocolError("%v", err)
			}
			if err := replay.acceptFooter(e.Footer); err != nil {
				return SnapshotInstallResult{}, err
			}
			if stream.origins != nil && e.Footer.GetOriginCount() != stream.origins.Count() {
				return SnapshotInstallResult{}, snapshotProtocolError("GraphOnly Snapshot footer Origin count differs from its section")
			}
		default:
			return SnapshotInstallResult{}, snapshotProtocolError("unknown or empty response frame %T", e)
		}
	}
	if err := stream.Err(); err != nil && !errors.Is(err, io.EOF) {
		return SnapshotInstallResult{}, err
	}
	if err := replay.validateComplete(); err != nil {
		return SnapshotInstallResult{}, err
	}
	if err := checkSnapshotContext(ctx); err != nil {
		return SnapshotInstallResult{}, err
	}
	if !publish {
		return SnapshotInstallResult{Header: replay.header, Graph: replay.counts.graphCounts()}, nil
	}
	if vertexReplay != nil {
		if err := vertexReplay.Close(); err != nil {
			return SnapshotInstallResult{}, err
		}
		vertexReplay = nil
	}
	diagnostic.enter("index_rebuild")
	if recovery != nil {
		if err := recovery.CompleteSearchIndexRecovery(); err != nil {
			searchIndexErr = err
		}
	}
	if err := checkSnapshotContext(ctx); err != nil {
		return SnapshotInstallResult{}, err
	}
	diagnostic.enter("watermarks")
	if stream.origins != nil {
		started.Store(true)
		if err := i.originMarks.ApplySnapshotOriginWatermarks(ctx, stream.origins, snapshotHLC(replay.header.GetCutoffHlc())); err != nil {
			return SnapshotInstallResult{}, err
		}
	} else if i.marks != nil {
		started.Store(true)
		if err := i.marks.ApplySnapshotWatermarks(
			replay.header.GetCutoffSeqPerOrigin(),
			snapshotHLC(replay.header.GetCutoffHlc()),
		); err != nil {
			return SnapshotInstallResult{}, err
		}
	}
	if err := checkSnapshotContext(ctx); err != nil {
		return SnapshotInstallResult{}, err
	}
	diagnostic.enter("verified_finish")
	if finishInstall != nil {
		finish := finishInstall
		finishInstall = nil
		if err := finish(true); err != nil {
			return SnapshotInstallResult{}, err
		}
	}
	if stream.origins != nil && !stream.origins.released {
		return SnapshotInstallResult{}, snapshotProtocolError("GraphOnly Snapshot replay did not release sealed Origin scratch")
	}
	return SnapshotInstallResult{
		Header:         proto.Clone(replay.header).(*pb.SnapshotHeader),
		Graph:          replay.counts.graphCounts(),
		searchIndexErr: searchIndexErr,
	}, nil
}

// Metrics receives per-peer telemetry from the pump.
type Metrics interface {
	OnPumpConnect(peer string)
	OnPumpDisconnect(peer string, reason string)
	OnPumpApply(peer string)
	OnPumpDropSelfEcho(peer string)
	OnPumpSnapshotReplayed(peer string, vertices, edges uint64, duration time.Duration)
	OnSearchConfig(peer string, matched bool)
}

type nopMetrics struct{}

func (nopMetrics) OnPumpConnect(string)                                         {}
func (nopMetrics) OnPumpDisconnect(string, string)                              {}
func (nopMetrics) OnPumpApply(string)                                           {}
func (nopMetrics) OnPumpDropSelfEcho(string)                                    {}
func (nopMetrics) OnPumpSnapshotReplayed(string, uint64, uint64, time.Duration) {}
func (nopMetrics) OnSearchConfig(string, bool)                                  {}

// Config groups the inputs every Pump goroutine needs. All fields
// except Peers are required to be valid; NewPump fills sensible
// defaults for the optional ones.
type Config struct {
	// NodeID is the local node's HLC NodeID. Mutations whose
	// Origin matches NodeID are dropped on receipt to suppress
	// self-echo. The zero value disables self-filtering entirely
	// (use only in tests where every node has a distinct NodeID).
	NodeID hlc.NodeID

	// Peers is the static list of peer addresses to subscribe to.
	// Without bearer auth, entries are bare "host:port". With a
	// PeerTransport, they are approved explicit HTTPS origins.
	// Empty (or nil) is valid when Source is set; otherwise yields
	// a no-op pump.
	Peers []string

	// Source, when non-nil, takes precedence over Peers and is the
	// dynamic peer-set resolver consulted at startup and (when
	// DiscoveryInterval > 0) on every tick. The pump reconciles
	// added / removed addresses by spawning / cancelling per-peer
	// goroutines. nil means "use StaticSource{Peers}", which
	// preserves the historical LANTERN_PEERS contract.
	Source PeerSource

	// DiscoveryInterval is the polling cadence for Source. Zero
	// means "resolve once at startup and never re-poll" — the
	// static behaviour. A positive value enables dynamic peer
	// discovery (e.g. periodic DNS lookups against a k8s headless
	// Service per #190). Resolution errors are logged and the
	// previously-active peer set is retained so a transient DNS
	// failure does not tear down established subscriptions.
	DiscoveryInterval time.Duration

	// PeerTransport is the validated HTTPS client and origin policy shared
	// with anti-entropy when HA peers use bearer authentication. It takes
	// precedence over HTTPClient and covers PeerStatus, Subscribe and Snapshot.
	PeerTransport *PeerTransport

	// SearchConfigFingerprint is the local search capability fingerprint.
	// When non-empty, every peer session verifies PeerStatus before opening
	// Subscribe. A mismatch does not block graph replication, but readiness
	// and metrics remain degraded until every observed peer matches.
	SearchConfigFingerprint string

	// NamespaceFormat is the exact classified physical-key representation.
	NamespaceFormat string

	// HTTPClient is the http.Client used to open Connect-Go streams
	// against each bearer-free peer. When nil, defaultH2CClient() is
	// used. This client never receives the HA deployment bearer.
	HTTPClient *http.Client

	// BackoffMin is the initial reconnect delay after a session
	// error. Doubles on each successive failure, capped at
	// BackoffMax. Reset to BackoffMin on every successful Subscribe
	// frame.
	BackoffMin time.Duration

	// BackoffMax is the upper cap on the reconnect delay.
	BackoffMax time.Duration

	// Logger is used for connection lifecycle and self-echo
	// warnings. slog.Default() is used when nil.
	Logger *slog.Logger

	// Metrics receives per-peer telemetry when configured.
	Metrics Metrics

	// Lifecycle receives replication observations that affect serving.
	Lifecycle LifecycleObserver
}

// Pump is the long-running peer-replication driver. Construct with
// NewPump and start with Run(ctx). Run blocks until ctx is cancelled
// (or returns immediately when Peers is empty), so it is meant to be
// invoked from inside an errgroup alongside the Connect listener.
type Pump struct {
	cfg       Config
	apply     MutationApplier
	installer SnapshotInstaller
	tracker   *peerTracker
}

// SearchConfigFingerprint returns the immutable effective fingerprint captured
// when this worker was constructed. It does not report a staged desired policy.
func (p *Pump) SearchConfigFingerprint() string {
	if p == nil {
		return ""
	}
	return p.cfg.SearchConfigFingerprint
}

// NewPump constructs the pump. apply MUST be the local LanternService instance
// so replayed mutations are not re-broadcast. The installer selects the
// format and owns the matching Snapshot validation and publication path.
func NewPump(cfg Config, apply MutationApplier, installer SnapshotInstaller) *Pump {
	if cfg.BackoffMin <= 0 {
		cfg.BackoffMin = 250 * time.Millisecond
	}
	if cfg.BackoffMax <= 0 || cfg.BackoffMax < cfg.BackoffMin {
		cfg.BackoffMax = 30 * time.Second
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.Metrics == nil {
		cfg.Metrics = nopMetrics{}
	}
	if cfg.Lifecycle == nil {
		cfg.Lifecycle = nopLifecycle{}
	}
	if cfg.PeerTransport != nil {
		cfg.HTTPClient = cfg.PeerTransport.client
	} else if cfg.HTTPClient == nil {
		cfg.HTTPClient = defaultH2CClient()
	}
	return &Pump{
		cfg: cfg, apply: apply, installer: installer, tracker: newPeerTracker(),
	}
}

// Run starts one goroutine per peer and blocks until ctx is
// cancelled. Returns nil after all goroutines have exited. A pump
// with no configured peers AND no dynamic Source is a no-op and
// returns immediately.
//
// When Config.Source is set (or Config.Peers is non-empty — which
// is wrapped in a StaticSource), Run:
//
//  1. Resolves the initial peer set and spawns one goroutine per
//     address.
//  2. If Config.DiscoveryInterval > 0, polls Source on every tick
//     and reconciles add/remove against the active goroutine set.
//     A resolution error logs and preserves the previous set
//     (defensive: a transient DNS failure must not silently drop
//     established peer streams).
//  3. On ctx cancellation, cancels every per-peer goroutine and
//     waits for them to exit before returning.
func (p *Pump) Run(ctx context.Context) error {
	source := p.cfg.Source
	if source == nil {
		if len(p.cfg.Peers) == 0 {
			p.cfg.Logger.Info("replication pump: no peers configured, running in single-instance mode")
			return nil
		}
		source = StaticSource{Peers: p.cfg.Peers}
	}

	var workerLimit int
	if p.cfg.PeerTransport != nil && p.cfg.PeerTransport.approvedOrigin != nil {
		workerLimit = peerauth.MaxMembers
	}
	sup := newPeerSupervisor(ctx, p.runPeer, workerLimit)
	defer sup.shutdown()

	initial, err := source.Resolve(ctx)
	if err != nil {
		p.cfg.Logger.Warn("replication pump: initial peer resolution failed",
			slog.Any("err", err))
	}
	if len(initial) == 0 && p.cfg.DiscoveryInterval == 0 {
		p.cfg.Logger.Info("replication pump: no peers resolved and no discovery interval, running in single-instance mode")
		return nil
	}
	sup.reconcile(initial)
	p.cfg.Logger.Info("replication pump: starting",
		slog.Int("peers", len(initial)),
		slog.Duration("discovery_interval", p.cfg.DiscoveryInterval))

	if p.cfg.DiscoveryInterval <= 0 {
		<-ctx.Done()
		p.cfg.Logger.Info("replication pump: stopped")
		return nil
	}

	ticker := time.NewTicker(p.cfg.DiscoveryInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			p.cfg.Logger.Info("replication pump: stopped")
			return nil
		case <-ticker.C:
			peers, err := source.Resolve(ctx)
			if err != nil {
				p.cfg.Logger.Warn("replication pump: peer resolution failed (keeping previous set)",
					slog.Any("err", err))
				continue
			}
			sup.reconcile(peers)
		}
	}
}

// runPeer is the per-peer reconnect loop. Each iteration represents
// one Subscribe (and optional Snapshot) session. On remote EOF or error,
// the loop sleeps for the current backoff (doubling, capped at
// BackoffMax) and retries until ctx is cancelled.
//
// Ordinary reconnects capture the committed per-origin cursor. After a
// verified Snapshot, the pump resumes from the later of its header cutoffs
// and the local committed cursor so it does not request unavailable history.
func (p *Pump) runPeer(ctx context.Context, addr string) {
	log := p.cfg.Logger.With(slog.String("peer", addr))
	defer p.tracker.removePeer(addr)
	backoff := p.cfg.BackoffMin

	for ctx.Err() == nil {
		p.tracker.setState(addr, PeerStateConnecting)
		_, lastEvent := p.tracker.activity(addr)
		err := p.session(ctx, addr)
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, errSelfEchoUpgrade) {
			backoff = p.cfg.BackoffMin
			continue
		}
		if _, latest := p.tracker.activity(addr); latest.After(lastEvent) {
			backoff = p.cfg.BackoffMin
		}
		if err == nil {
			p.tracker.setState(addr, PeerStateBackoff)
		} else {
			p.tracker.recordError(addr, err)
			log.Warn("replication pump: peer session error",
				slog.Any("err", err), slog.Duration("backoff", backoff))
		}

		t := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
		backoff *= 2
		if backoff > p.cfg.BackoffMax {
			backoff = p.cfg.BackoffMax
		}
	}
}

type pumpPeerAttempt struct {
	addr    string
	observe PeerObservation
}

func (p *Pump) beginPeerAttempt(addr string) pumpPeerAttempt {
	return pumpPeerAttempt{addr: addr, observe: capturePeerObservation(p.cfg.Source, addr)}
}

// session runs one Subscribe attempt against addr, using Snapshot only for
// a missing-history gap. Transient peer gaps return to the bounded reconnect
// loop so it can retry from the newly captured committed origin cursor.
func (p *Pump) session(ctx context.Context, addr string) error {
	peer := p.beginPeerAttempt(addr)
	observe := peer.observe
	log := p.cfg.Logger.With(slog.String("peer", addr))
	baseURL, err := peerURL(addr, p.cfg.PeerTransport)
	if err != nil {
		return err
	}
	// Connect-Go clients are cheap to construct and own no
	// connection state of their own — the underlying http.Client
	// pools connections internally. No defer-close needed.
	//
	// The default Connect-Go wire protocol is used. Both ends of the
	// replication channel are Connect handlers in the same process
	// family, so the gRPC binary framing pin from earlier cutover
	// builds (§A of #393) is no longer needed.
	cli := graphv1connect.NewLanternReplicationServiceClient(
		p.cfg.HTTPClient, baseURL,
	)
	statusRequest := &pb.PeerStatusRequest{NamespaceFormat: p.cfg.NamespaceFormat}
	if p.cfg.NodeID != (hlc.NodeID{}) {
		statusRequest.OriginScope = &pb.PeerStatusRequest_Origin{Origin: p.cfg.NodeID[:]}
	}
	status, err := cli.PeerStatus(ctx, connect.NewRequest(statusRequest))
	if err != nil {
		return fmt.Errorf("peer capability status: %w", err)
	}
	if err := compatibleDataNamespace(p.cfg.NamespaceFormat, status.Msg.GetNamespaceFormat()); err != nil {
		return err
	}
	if !snapshotInstallerCompatible(p.installer, status.Msg.GetRequiredSnapshotFormat()) {
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf(
			"peer Snapshot format %s is incompatible with installer requiring %s",
			status.Msg.GetRequiredSnapshotFormat(), requiredSnapshotFormat(p.installer),
		))
	}
	if p.cfg.SearchConfigFingerprint != "" {
		remote := status.Msg.GetSearchConfigFingerprint()
		matched := remote != "" && remote == p.cfg.SearchConfigFingerprint
		observe.record(func() {
			p.cfg.Metrics.OnSearchConfig(addr, matched)
			p.cfg.Lifecycle.SetSearchConfig(addr, matched)
		})
		if !matched {
			log.Error("replication pump: search config mismatch",
				slog.String("local_fingerprint", p.cfg.SearchConfigFingerprint),
				slog.String("peer_fingerprint", remote))
		}
	}

	observe.record(func() {
		p.cfg.Metrics.OnPumpConnect(addr)
		p.cfg.Lifecycle.MarkBootstrapped()
	})
	disconnectPeer := func(reason string) {
		observe.record(func() { p.cfg.Metrics.OnPumpDisconnect(addr, reason) })
	}
	log.Info("replication pump: peer transition",
		slog.String("transition", "connect"))

	err, preparationErr := p.subscribeCommitted(ctx, cli, baseURL, peer, status.Msg)
	if preparationErr != nil {
		return preparationErr
	}
	if err == nil {
		disconnectPeer("clean")
		log.Info("replication pump: peer transition",
			slog.String("transition", "disconnect"),
			slog.String("reason", "clean"))
		return nil
	}
	if ctx.Err() != nil {
		disconnectPeer("ctx_cancel")
		log.Info("replication pump: peer transition",
			slog.String("transition", "disconnect"),
			slog.String("reason", "ctx_cancel"))
		return nil
	}
	disconnect := func(failure error) error {
		disconnectPeer("subscribe_failed")
		log.Warn("replication pump: peer transition",
			slog.String("transition", "disconnect"),
			slog.String("reason", "subscribe_failed"),
			slog.Any("err", failure))
		return failure
	}
	if connect.CodeOf(err) == connect.CodeFailedPrecondition {
		var peerErr *peerSubscribeError
		if errors.As(err, &peerErr) {
			transient, classifyErr := replicationstatus.IsTransientGap(peerErr.err)
			if classifyErr != nil {
				return disconnect(classifyErr)
			}
			if transient {
				return disconnect(err)
			}
		}
		if local, ok := p.apply.(interface{ SnapshotInstallActive() bool }); ok && local.SnapshotInstallActive() {
			return disconnect(err)
		}
		// Gapped: snapshot, then resume after the snapshot cutoffs. Sending
		// an empty cursor here would request the unavailable log prefix again
		// and loop through snapshots indefinitely.
		log.Info("replication pump: peer transition",
			slog.String("transition", "snapshot_start"),
			slog.String("reason", "gapped"),
			slog.Any("err", err))
		header, tailToken, sErr := p.snapshotCapture(ctx, peer, p.cfg.PeerTransport != nil)
		if sErr != nil {
			disconnectPeer("snapshot_failed")
			log.Warn("replication pump: peer transition", append([]any{
				slog.String("transition", "snapshot_finish"),
				slog.String("reason", "snapshot_failed"),
				slog.Any("err", sErr)}, snapshotFailureAttrs(sErr)...)...)
			return sErr
		}
		log.Info("replication pump: peer transition",
			slog.String("transition", "snapshot_finish"),
			slog.String("reason", "applied"))
		if err := ctx.Err(); err != nil {
			return disconnect(err)
		}
		if tailToken != "" {
			from := header.GetCutoffLocalSeq() + 1
			if from == 0 {
				return disconnect(connect.NewError(connect.CodeFailedPrecondition, errors.New("Snapshot tail local cursor exhausted")))
			}
			if err := p.checkOwnOriginAfterSnapshot(ctx, status.Msg); err != nil {
				return disconnect(err)
			}
			err = p.subscribeWithTail(ctx, cli, peer, nil, from, false, tailToken)
		} else {
			resume := resumeAfterSnapshot(header)
			skipSelf := false
			fresh, found, cursorErr := committedResumeCursor(ctx, p.apply)
			if cursorErr != nil {
				return disconnect(fmt.Errorf("local Subscribe cursor after Snapshot: %w", cursorErr))
			}
			if found {
				// Another peer may already have committed past this Snapshot.
				if resume.origins == nil {
					resume.origins = make(map[string]uint64, len(fresh))
				}
				for origin, next := range fresh {
					if err := ctx.Err(); err != nil {
						return disconnect(err)
					}
					if next > resume.origins[origin] {
						resume.origins[origin] = next
					}
				}
				own, planErr := p.selfEchoResume(status.Msg, p.selfResumeNext(fresh))
				if planErr != nil {
					return disconnect(fmt.Errorf("peer origin status after Snapshot: %w", planErr))
				}
				if own.needsSnapshot {
					return disconnect(connect.NewError(connect.CodeFailedPrecondition,
						errors.New("gapped: Snapshot did not cover peer's committed local-origin history")))
				}
				skipSelf = own.skip
			}
			err = p.subscribe(ctx, cli, peer, resume.origins, resume.local, skipSelf)
		}
		if err == nil {
			disconnectPeer("clean")
			log.Info("replication pump: peer transition",
				slog.String("transition", "disconnect"),
				slog.String("reason", "clean"))
			return nil
		}
	}
	if errors.Is(err, errSelfEchoUpgrade) {
		disconnectPeer("self_echo_upgrade")
		log.Info("replication pump: peer transition",
			slog.String("transition", "disconnect"),
			slog.String("reason", "self_echo_upgrade"))
		return err
	}
	return disconnect(err)
}

func (p *Pump) subscribeCommitted(ctx context.Context, cli graphv1connect.LanternReplicationServiceClient, baseURL string, peer pumpPeerAttempt, status *pb.PeerStatusResponse) (resultErr, preparationErr error) {
	var transport *nativeResumeTransport
	if p.cfg.PeerTransport != nil {
		transport = p.cfg.PeerTransport.resume
	}
	resume, err := transport.capture(ctx, p.apply, status.GetNativeResume())
	if err != nil {
		return nil, fmt.Errorf("local counted Resume frontier: %w", err)
	}
	defer func() { preparationErr = errors.Join(preparationErr, resume.close()) }()
	var cursor map[string]uint64
	var next uint64
	if resume != nil {
		next, err = resume.next(ctx, p.cfg.NodeID)
	} else {
		cursor, _, err = committedResumeCursor(ctx, p.apply)
		next = p.selfResumeNext(cursor)
	}
	if err != nil {
		return nil, fmt.Errorf("local Subscribe resume cursor: %w", err)
	}
	own, err := p.selfEchoResume(status, next)
	if err != nil {
		return nil, fmt.Errorf("peer origin status: %w", err)
	}
	if local, ok := p.apply.(interface{ SnapshotRepairRequired() bool }); ok && local.SnapshotRepairRequired() {
		// A failed local replay may have no missing peer mutation to deliver.
		return connect.NewError(connect.CodeFailedPrecondition, errors.New("gapped: local Snapshot install requires verified repair")), nil
	}
	if own.needsSnapshot {
		return connect.NewError(connect.CodeFailedPrecondition, errors.New("gapped: peer has committed local-origin history beyond this replica's cursor")), nil
	}
	if resume == nil {
		return p.subscribe(ctx, cli, peer, cursor, 0, own.skip), nil
	}
	var exclude hlc.NodeID
	if own.skip {
		exclude = p.cfg.NodeID
	}
	stream, err := transport.open(ctx, baseURL, p.cfg.NamespaceFormat, snapshotAcceptsReceiptEnvelopes(p.installer), exclude, resume)
	if err != nil {
		return &peerSubscribeError{err}, nil
	}
	return p.applySubscribedMutations(ctx, peer, stream, own.skip, false), nil
}

// A failed local ApplyMutation may also return FailedPrecondition, but unlike
// a peer-side stream fault it must still trigger local Snapshot repair.
type peerSubscribeError struct{ err error }

func (e *peerSubscribeError) Error() string { return e.err.Error() }
func (e *peerSubscribeError) Unwrap() error { return e.err }

var errSelfEchoUpgrade = errors.New("reopen Subscribe to filter committed self-origin frames")

type selfEchoResumePlan struct {
	skip          bool
	needsSnapshot bool
}

func (p *Pump) checkOwnOriginAfterSnapshot(ctx context.Context, status *pb.PeerStatusResponse) error {
	if p.cfg.NodeID == (hlc.NodeID{}) {
		return nil
	}
	seq, known, err := localOriginSequence(ctx, p.apply, p.cfg.NodeID)
	if err != nil || !known {
		return err
	}
	if seq == math.MaxUint64 {
		return connect.NewError(connect.CodeResourceExhausted, errors.New("local Origin sequence exhausted"))
	}
	own, err := p.selfEchoResume(status, seq+1)
	if err != nil {
		return err
	}
	if own.needsSnapshot {
		return connect.NewError(connect.CodeFailedPrecondition, errors.New("gapped: Snapshot did not cover peer's committed local-origin history"))
	}
	return nil
}

func (p *Pump) selfResumeNext(cursor map[string]uint64) uint64 {
	if cursor == nil {
		return 0
	}
	return max(1, cursor[hex.EncodeToString(p.cfg.NodeID[:])])
}

func (p *Pump) selfEchoResume(status *pb.PeerStatusResponse, next uint64) (selfEchoResumePlan, error) {
	var zero hlc.NodeID
	if p.cfg.NodeID == zero || len(status.GetSelfOrigin()) != len(p.cfg.NodeID) {
		return selfEchoResumePlan{}, nil
	}
	if bytes.Equal(status.GetSelfOrigin(), p.cfg.NodeID[:]) {
		return selfEchoResumePlan{}, connect.NewError(connect.CodeFailedPrecondition,
			errors.New("peer and local replica share a NodeID"))
	}
	if next == 0 {
		return selfEchoResumePlan{}, nil
	}
	var remoteSeq uint64
	found := false
	for _, origin := range status.GetOrigins() {
		if !bytes.Equal(origin.GetOrigin(), p.cfg.NodeID[:]) {
			continue
		}
		if found {
			return selfEchoResumePlan{}, connect.NewError(connect.CodeFailedPrecondition,
				errors.New("peer reported duplicate local-origin watermarks"))
		}
		found = true
		remoteSeq = origin.GetLastSeq()
	}
	if !found {
		return selfEchoResumePlan{}, nil
	}
	if remoteSeq >= next {
		return selfEchoResumePlan{needsSnapshot: true}, nil
	}
	if next == 1 {
		return selfEchoResumePlan{}, nil
	}
	if requiredSnapshotFormat(p.installer) != pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1 {
		return selfEchoResumePlan{}, nil
	}
	if local, ok := p.apply.(selfEchoSkipProvider); ok && local.CanSkipSelfEcho(p.cfg.NodeID) {
		return selfEchoResumePlan{skip: true}, nil
	}
	return selfEchoResumePlan{}, nil
}

// subscribe opens a Subscribe stream and applies every received
// Mutation. Self-origin mutations are dropped before dispatch.
// Returns any error from Receive / Apply; a clean stream end
// returns nil.
//
// Under the leaderless Subscribe contract (#415), the peer's local log carries
// mutations from every cluster origin, not just the peer's own writes. Ordinary
// reconnects pass the local committed origin vector, so a peer can prove a
// retained tail after ring eviction without an unnecessary Snapshot. Snapshot
// recovery passes the later of the header-derived and committed origin cursors
// so the live tail starts after the latest verified local cut.
func (p *Pump) subscribe(ctx context.Context, cli graphv1connect.LanternReplicationServiceClient, peer pumpPeerAttempt, cursor map[string]uint64, fromLocalSeq uint64, skipSelf bool) error {
	return p.subscribeWithTail(ctx, cli, peer, cursor, fromLocalSeq, skipSelf, "")
}

func (p *Pump) subscribeWithTail(ctx context.Context, cli graphv1connect.LanternReplicationServiceClient, peer pumpPeerAttempt, cursor map[string]uint64, fromLocalSeq uint64, skipSelf bool, tailToken string) error {
	if skipSelf {
		// The origin cannot advance beyond this cursor; only a proven
		// locally committed graph-only origin uses the exclusion.
		cursor = maps.Clone(cursor)
		cursor[hex.EncodeToString(p.cfg.NodeID[:])] = math.MaxUint64
	}
	request := connect.NewRequest(&pb.SubscribeRequest{
		NamespaceFormat:        p.cfg.NamespaceFormat,
		FromSeqPerOrigin:       cursor,
		FromLocalSeq:           fromLocalSeq,
		AcceptGraphMutations:   true,
		AcceptReceiptEnvelopes: snapshotAcceptsReceiptEnvelopes(p.installer),
	})
	if tailToken != "" {
		request.Header().Set(snapshotTailHeader, tailToken)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	stream, err := p.cfg.PeerTransport.subscribe(ctx, cli, peer.addr, request)
	if err != nil {
		return &peerSubscribeError{err}
	}
	return p.applySubscribedMutations(ctx, peer, stream, skipSelf, tailToken != "")
}

func (p *Pump) applySubscribedMutations(ctx context.Context, peer pumpPeerAttempt, stream mutationReceiveStream, skipSelf, reserved bool) error {
	defer func() { _ = stream.close() }()
	for {
		recvErr, applyErr := stream.receiveMutation(func(m *pb.Mutation) error {
			return p.applySubscribedMutation(ctx, peer, m, skipSelf, reserved)
		})
		if errors.Is(recvErr, io.EOF) {
			return nil
		}
		if recvErr != nil {
			return &peerSubscribeError{recvErr}
		}
		if applyErr != nil {
			return applyErr
		}
	}
}

func (p *Pump) applySubscribedMutation(ctx context.Context, peer pumpPeerAttempt, mu *pb.Mutation, skipSelf, reserved bool) error {
	if mu == nil {
		return nil
	}
	if err := validateDataMutation(mu, p.cfg.NamespaceFormat); err != nil {
		return err
	}
	if p.isSelfEcho(mu) {
		localSeq, hasLocalSeq, err := localOriginSequence(ctx, p.apply, p.cfg.NodeID)
		if err != nil {
			return err
		}
		if hasLocalSeq && mu.GetSeq() > localSeq {
			return connect.NewError(connect.CodeFailedPrecondition,
				fmt.Errorf("gapped: peer sent uncommitted local-origin seq %d; Snapshot repair required", mu.GetSeq()))
		}
		peer.observe.record(func() { p.cfg.Metrics.OnPumpDropSelfEcho(peer.addr) })
		if !reserved && !skipSelf && hasLocalSeq &&
			requiredSnapshotFormat(p.installer) == pb.SnapshotFormat_SNAPSHOT_FORMAT_GRAPH_ONLY_V1 {
			if safe, ok := p.apply.(selfEchoSkipProvider); ok && safe.CanSkipSelfEcho(p.cfg.NodeID) {
				return errSelfEchoUpgrade
			}
		}
		return nil
	}
	if err := p.apply.ApplyMutation(ctx, mu); err != nil {
		return err
	}
	peer.observe.record(func() { p.cfg.Metrics.OnPumpApply(peer.addr) })
	p.tracker.recordEvent(peer.addr, mu.GetSeq(), time.Now())
	return nil
}

// snapshot opens a Snapshot stream and delegates its complete receive/install
// lifecycle to the selected format strategy.
//
// The returned header supplies the exact per-origin resume cursor and local
// watermark cut for the live tail. Replaying those cutoffs before Subscribe
// prevents both duplicate application and an infinite gapped-snapshot loop.
func (p *Pump) snapshot(ctx context.Context, addr string) (*pb.SnapshotHeader, error) {
	header, _, err := p.snapshotCapture(ctx, p.beginPeerAttempt(addr), false)
	return header, err
}

func (p *Pump) snapshotCapture(ctx context.Context, peer pumpPeerAttempt, reserveTail bool) (*pb.SnapshotHeader, string, error) {
	addr := peer.addr
	var header *pb.SnapshotHeader
	var token, reservation string
	if reserveTail {
		reservation = rpcwire.SnapshotTailReserveLive
	}
	err := receivePeerSnapshot(ctx, addr, p.cfg.HTTPClient, p.cfg.PeerTransport, p.cfg.NamespaceFormat, p.installer, reservation,
		func(_ context.Context, snapshot installedPeerSnapshot) error {
			if snapshot.searchIndexErr != nil {
				p.cfg.Logger.Warn("replication pump: snapshot rebuilt graph but search index remains incomplete",
					slog.String("peer", addr), slog.Any("err", snapshot.searchIndexErr))
			}
			peer.observe.record(func() {
				p.cfg.Metrics.OnPumpSnapshotReplayed(addr, snapshot.Graph.Vertices, snapshot.Graph.Edges, time.Since(snapshot.started))
				p.cfg.Lifecycle.MarkBootstrapped()
			})
			header, token = snapshot.Header, snapshot.tail
			return nil
		})
	return header, token, err
}

type snapshotResumeCursor struct {
	origins map[string]uint64
	local   uint64
}

func resumeAfterSnapshot(header *pb.SnapshotHeader) snapshotResumeCursor {
	if header == nil {
		return snapshotResumeCursor{}
	}
	resume := snapshotResumeCursor{
		origins: make(map[string]uint64, len(header.GetCutoffSeqPerOrigin())),
	}
	for origin, cutoff := range header.GetCutoffSeqPerOrigin() {
		if cutoff == ^uint64(0) {
			resume.origins[origin] = cutoff
			continue
		}
		resume.origins[origin] = cutoff + 1
	}
	if cutoff := header.GetCutoffLocalSeq(); cutoff == ^uint64(0) {
		resume.local = cutoff
	} else {
		resume.local = cutoff + 1
	}
	return resume
}

// isSelfEcho returns true when mu was originated by the local node.
// The zero NodeID disables filtering entirely (test-only path —
// production always sets a non-zero NodeID, either from
// LANTERN_NODE_ID or the crypto/rand fallback).
func (p *Pump) isSelfEcho(mu *pb.Mutation) bool {
	var zero hlc.NodeID
	if p.cfg.NodeID == zero {
		return false
	}
	return bytes.Equal(mu.GetOrigin(), p.cfg.NodeID[:])
}

// snapshotHLC converts the wire HLCTimestamp into an in-process
// hlc.Timestamp. Mirrors server/service.hlcFromProto (which is
// package-internal there).
func snapshotHLC(p *pb.HLCTimestamp) hlc.Timestamp {
	if p == nil {
		return hlc.Timestamp{}
	}
	var nid hlc.NodeID
	copy(nid[:], p.GetNodeId())
	return hlc.Timestamp{
		WallNs:  p.GetWallNs(),
		Logical: p.GetLogical(),
		NodeID:  nid,
	}
}
