package dataruntime

import (
	"context"
	"fmt"
	"runtime"
	"runtime/debug"
	"time"

	"github.com/anaregdesign/lantern/core/graphcache"
	"github.com/anaregdesign/lantern/core/graphstore"
	"github.com/anaregdesign/lantern/core/search"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/internal/query"
	"github.com/anaregdesign/tarp"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// StatusInfo is the startup fallback for GetServerStatus that the wire layer
// can populate at boot from the various Config sub-structs. A captured request
// policy overrides its request and scan ceilings with locally effective values. The
// dynamic pieces — startedAt, uptime, vertex/edge counts — are filled in
// at request time by GetServerStatus itself.
//
// Kept as a plain value struct (no constructor) so tests can build one
// inline without dragging in provider/.
type StatusInfo struct {
	Version            string
	DefaultTTL         time.Duration
	MaxBatchSize       uint32
	MaxKeyBytes        uint32
	ScanDefaultLimit   uint32
	ScanMaxLimit       uint32
	TLSEnabled         bool
	ReplicationEnabled bool
}

// WithStatusInfo records the boot-time configuration snapshot that
// GetServerStatus echoes back to admin clients. Builder-pattern sibling
// of WithScanLimits / WithReplication etc. — kept additive so existing
// tests that construct Executor without status info still compile.
func (s *Executor) WithStatusInfo(info StatusInfo) *Executor {
	s.statusInfo = info
	return s
}

// MarkStarted records the wall-clock instant the server began serving
// requests. Intended to be called from the service.LanternServer lifecycle right
// before the Connect listener starts accepting. Only the first call sets
// the timestamp, so a hot-reload that re-invokes Run preserves uptime.
func (s *Executor) MarkStarted(t time.Time) {
	s.startedAtOnce.Do(func() {
		s.startedAt = t
	})
}

// Uptime returns the duration since MarkStarted was called, or 0 when the
// server has not yet been marked started. Exposed so the gateway-side
// /v1/health probe (#316) can include uptime_seconds in its JSON body
// without re-deriving the start instant.
func (s *Executor) Uptime() time.Duration {
	if s.startedAt.IsZero() {
		return 0
	}
	return time.Since(s.startedAt)
}

// GetServerStatus returns a snapshot of the server's identity, build
// info, configuration ceilings and the retained graph counts. On durable
// runtimes, the Edge total comes from the certified topology projection.
func (s *Executor) GetServerStatus(ctx context.Context, _ *pb.GetServerStatusRequest) (*pb.GetServerStatusResponse, error) {
	ctx = s.captureRequestPolicy(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	rt := s.runtime
	if rt == nil || rt.tarp == nil || rt.tarp.diskSearch == nil {
		return s.captureServerStatus(ctx, func() (search.IndexMemoryStats, error) {
			return s.cache.SearchIndexMemoryStats(), nil
		})
	}
	probe, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	disk := rt.tarp.diskSearch
	sample := func() (search.IndexMemoryStats, error) {
		if rt.closed.Load() {
			return search.IndexMemoryStats{Health: search.IndexIncomplete}, nil
		}
		return disk.tryIndexStats(probe, rt.tarp.db)
	}
	for {
		resp, err := s.captureServerStatus(ctx, sample)
		if err != errDiskSearchPublishing {
			return resp, err
		}
		// Leave both Graph read latches while waiting for refresh. Retry the
		// full status cut, including on probe expiry, so a Graph fault still
		// takes precedence over an incomplete index sample.
		if err := disk.waitForPublication(probe); err != nil {
			return s.captureServerStatus(ctx, sample)
		}
	}
}

func (s *Executor) captureServerStatus(ctx context.Context, searchStats func() (search.IndexMemoryStats, error)) (*pb.GetServerStatusResponse, error) {
	s.snapshotReadCutMu.RLock()
	defer s.snapshotReadCutMu.RUnlock()
	var resp *pb.GetServerStatusResponse
	err := s.withCommittedView(func() error {
		stats, err := searchStats()
		if err != nil {
			return err
		}
		edges, err := s.statusEdgeCount()
		if err != nil {
			return err
		}
		resp = s.serverStatusSnapshot(ctx, stats, edges)
		return nil
	})
	return resp, err
}

// statusEdgeCount runs inside the status publication cut.
func (s *Executor) statusEdgeCount() (uint64, error) {
	db := s.runtime.GraphStore()
	if db == nil {
		return uint64(s.cache.EdgeCount()), nil
	}
	rows, err := diskRows()
	if err != nil {
		return 0, graphReadError(err)
	}
	var stats graphstore.TopologyStats
	err = db.WithCommittedSnapshot(func(gen uint64, snap *tarp.Snapshot) error {
		var found bool
		var readErr error
		stats, found, readErr = rows.GetTopologyStats(snap, gen)
		if readErr == nil && !found {
			return fmt.Errorf("%w: missing topology statistics", graphstore.ErrInvalidRow)
		}
		return readErr
	})
	return stats.Edges, graphReadError(err)
}

// serverStatusSnapshot pairs Graph and causal counters with the Search stats
// sampled under the same committed view. A direct GetServerStatus caller never
// observes a receipt publication midpoint.
func (s *Executor) serverStatusSnapshot(ctx context.Context, searchStats search.IndexMemoryStats, edges uint64) *pb.GetServerStatusResponse {
	info := s.statusInfo
	if snapshot, ok := RequestPolicyFromContext(ctx); ok {
		info.MaxBatchSize = nonnegativeRequestLimit(snapshot.Policy.Validation.MaxBatchSize)
		info.MaxKeyBytes = nonnegativeRequestLimit(snapshot.Policy.Validation.MaxKeyLen)
		info.ScanDefaultLimit = snapshot.Policy.Scan.ScanDefaultLimit
		info.ScanMaxLimit = snapshot.Policy.Scan.ScanMaxLimit
	}
	now := time.Now()
	resp := &pb.GetServerStatusResponse{
		Version:            statusVersion(info.Version),
		GoVersion:          runtime.Version(),
		DefaultTtl:         durationpb.New(info.DefaultTTL),
		MaxBatchSize:       info.MaxBatchSize,
		MaxKeyBytes:        info.MaxKeyBytes,
		ScanDefaultLimit:   info.ScanDefaultLimit,
		ScanMaxLimit:       info.ScanMaxLimit,
		TlsEnabled:         info.TLSEnabled,
		ReplicationEnabled: info.ReplicationEnabled,
		VertexCount:        uint64(s.cache.VertexCount()),
		EdgeCount:          edges,
		Search:             query.Capabilities(s.effectiveSearchEngine().Limits(), searchStats),
		CausalMetadata:     causalMetadataStatus(s.cache.CausalMetadataStats()),
	}
	if !s.startedAt.IsZero() {
		resp.StartedAt = timestamppb.New(s.startedAt)
		resp.Uptime = durationpb.New(now.Sub(s.startedAt))
	}
	return resp
}

func causalMetadataStatus(stats graphcache.CausalMetadataStats) *pb.CausalMetadataStatus {
	return &pb.CausalMetadataStatus{
		Vertices: causalMetadataKindStatus(
			stats.MaxVertexEntries,
			stats.VertexEntries,
			stats.VertexEstimatedBytes,
			stats.VertexEntriesHighWater,
			stats.VertexEstimatedBytesHighWater,
			stats.VertexRejected,
			stats.VertexOverLimit,
			stats.OldestVertexRetentionDeadline,
		),
		Edges: causalMetadataKindStatus(
			stats.MaxEdgeEntries,
			stats.EdgeEntries,
			stats.EdgeEstimatedBytes,
			stats.EdgeEntriesHighWater,
			stats.EdgeEstimatedBytesHighWater,
			stats.EdgeRejected,
			stats.EdgeOverLimit,
			stats.OldestEdgeRetentionDeadline,
		),
	}
}

func causalMetadataKindStatus(
	limit int,
	entries int,
	estimatedBytes uint64,
	entriesHighWater int,
	estimatedBytesHighWater uint64,
	rejected uint64,
	overLimit bool,
	oldestRetentionDeadline time.Time,
) *pb.CausalMetadataKindStatus {
	status := &pb.CausalMetadataKindStatus{
		Limit:                   nonNegativeUint64(limit),
		Entries:                 nonNegativeUint64(entries),
		EstimatedBytes:          estimatedBytes,
		EntriesHighWater:        nonNegativeUint64(entriesHighWater),
		EstimatedBytesHighWater: estimatedBytesHighWater,
		RejectedTotal:           rejected,
		OverLimit:               overLimit,
	}
	if !oldestRetentionDeadline.IsZero() {
		status.OldestRetentionDeadline = timestamppb.New(oldestRetentionDeadline)
	}
	return status
}

func nonNegativeUint64(value int) uint64 {
	if value <= 0 {
		return 0
	}
	return uint64(value)
}

// SearchConfigFingerprint returns the stable search-capability fingerprint
// published by GetServerStatus. The replication PeerStatus surface uses the
// same value so HA members compare exactly the contract clients discover.
func (s *Executor) SearchConfigFingerprint() string {
	return s.effectiveSearchEngine().ConfigFingerprint()
}

// statusVersion returns the configured version string, falling back to
// the VCS-stamped main module version baked in by `go build` (modern
// Go embeds it in runtime/debug.BuildInfo). When neither is available
// — typically a `go run ./server/cmd` invocation in development — the
// string "dev" is returned so admin clients always render *something*.
func statusVersion(configured string) string {
	if configured != "" {
		return configured
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		if info.Main.Version != "" && info.Main.Version != "(devel)" {
			return info.Main.Version
		}
		for _, s := range info.Settings {
			if s.Key == "vcs.revision" && s.Value != "" {
				if len(s.Value) > 12 {
					return s.Value[:12]
				}
				return s.Value
			}
		}
	}
	return "dev"
}

// Status uses zero for an unlimited validation dimension.
func nonnegativeRequestLimit(limit int) uint32 {
	if limit <= 0 {
		return 0
	}
	if uint64(limit) > uint64(^uint32(0)) {
		return ^uint32(0)
	}
	return uint32(limit)
}
