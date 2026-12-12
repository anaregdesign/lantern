package provider

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/anaregdesign/lantern/core/hlc"
	"github.com/anaregdesign/lantern/core/mutationreceipt"
	pb "github.com/anaregdesign/lantern/pb/graph/v1"
	"github.com/anaregdesign/lantern/server/backup"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/internal/keyspace"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func validReceiptProviderConfig(mode ReceiptMode) ReceiptConfig {
	return ReceiptConfig{
		Mode:       mode,
		Epoch:      mutationreceipt.Epoch{0x42},
		Retention:  time.Hour,
		MaxEntries: 32,
		MaxBytes:   1 << 20,
	}
}

func TestOIDCPublicReceiptsCertificationRequiresExactManagedBackupper(t *testing.T) {
	data := securityDataFixture(t)
	primary := data.Executor()
	peer := data.Replication()
	certified, err := NewRuntimeCertified(data, primary, peer, NetConfig{})
	if err != nil {
		t.Fatal(err)
	}
	runtime, cleanup, err := NewSecurityRuntime(t.Context(), SecurityConfig{Mode: "off"}, data)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	logOwner := newServingLogger(ObservabilityConfig{}, io.Discard)
	logging, err := NewManagedLogRuntime(t.Context(), runtime, logOwner)
	if err != nil {
		t.Fatal(err)
	}
	operational := operationalPublicTestCertification(t, runtime, primary, NewSlowRPCInterceptor(0, logOwner.logger), certified)
	public, err := NewPublicSecurityCertified(runtime, TLSConfig{}, nil, data, primary, certified, logging, operational)
	if err != nil {
		t.Fatal(err)
	}
	config := ReceiptConfig{Mode: ReceiptModeGraphOnly}
	if _, err := NewOIDCPublicReceiptsCertified(config, runtime, data, primary, operational.backup, certified, public); err != nil {
		t.Fatal("exact certified producer refused", err)
	}
	for name, owner := range map[string]*backup.Backupper{
		"absent":                            nil,
		"same executor, different producer": backup.NewGraphStore(data, backup.Config{Interval: time.Hour}, nil, nil),
		"foreign runtime":                   backup.NewGraphStore(securityDataFixture(t), backup.Config{Interval: time.Hour}, nil, nil),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := NewOIDCPublicReceiptsCertified(config, runtime, data, primary, owner, certified, public); err == nil {
				t.Fatal("uncertified producer reached receipt activation")
			}
		})
	}
}

func TestValidateReceiptConfig(t *testing.T) {
	replication := ReplicationConfig{NodeID: hlc.NodeID{0x31}, nodeIDExplicit: true}
	if err := validateReceiptConfig(ReceiptConfig{Mode: ReceiptModeGraphOnly}, backup.Config{}, ReplicationConfig{}); err != nil {
		t.Fatalf("graph-only default: %v", err)
	}
	valid := validReceiptProviderConfig(ReceiptModeFresh)
	if err := validateReceiptConfig(valid, backup.Config{}, replication); err != nil {
		t.Fatalf("valid fresh config: %v", err)
	}
	valid.Mode = ReceiptModeRestart
	if err := validateReceiptConfig(valid, backup.Config{}, replication); err != nil {
		t.Fatalf("valid restart config: %v", err)
	}

	tests := []struct {
		name    string
		config  ReceiptConfig
		backups backup.Config
		want    string
	}{
		{
			name:   "unknown mode",
			config: ReceiptConfig{Mode: "auto"},
			want:   "must be exactly",
		},
		{
			name: "graph-only mixed settings",
			config: ReceiptConfig{
				Mode:      ReceiptModeGraphOnly,
				Retention: time.Hour,
			},
			want: "cannot be combined",
		},
		{
			name: "zero epoch",
			config: func() ReceiptConfig {
				config := validReceiptProviderConfig(ReceiptModeFresh)
				config.Epoch = mutationreceipt.Epoch{}
				return config
			}(),
			want: "nonzero",
		},
		{
			name: "short retention",
			config: func() ReceiptConfig {
				config := validReceiptProviderConfig(ReceiptModeFresh)
				config.Retention = time.Minute
				return config
			}(),
			want: "policy",
		},
		{
			name: "sub-millisecond retention",
			config: func() ReceiptConfig {
				config := validReceiptProviderConfig(ReceiptModeFresh)
				config.Retention = time.Hour + time.Nanosecond
				return config
			}(),
			want: "policy",
		},
		{
			name: "zero entries",
			config: func() ReceiptConfig {
				config := validReceiptProviderConfig(ReceiptModeFresh)
				config.MaxEntries = 0
				return config
			}(),
			want: "policy",
		},
		{
			name: "zero bytes",
			config: func() ReceiptConfig {
				config := validReceiptProviderConfig(ReceiptModeFresh)
				config.MaxBytes = 0
				return config
			}(),
			want: "must be positive",
		},
		{
			name:    "required restore disabled",
			config:  validReceiptProviderConfig(ReceiptModeFresh),
			backups: backup.Config{RestoreRequired: true},
			want:    "RESTORE_REQUIRED requires",
		},
	}
	if err := validateReceiptConfig(
		validReceiptProviderConfig(ReceiptModeFresh),
		backup.Config{Enabled: true},
		replication,
	); err != nil {
		t.Fatalf("durable receipt backup production: %v", err)
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validateReceiptConfig(tc.config, tc.backups, replication)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("validateReceiptConfig error = %v, want %q", err, tc.want)
			}
		})
	}
	valid.Mode = ReceiptModeRestart
	if err := validateReceiptConfig(valid, backup.Config{}, ReplicationConfig{NodeID: hlc.NodeID{0x31}}); err == nil ||
		!strings.Contains(err.Error(), "explicitly set") {
		t.Fatalf("implicit node ID validation error = %v", err)
	}
	if err := validateReceiptConfig(valid, backup.Config{}, ReplicationConfig{nodeIDExplicit: true}); err == nil ||
		!strings.Contains(err.Error(), "nonzero") {
		t.Fatalf("zero node ID validation error = %v", err)
	}
}

func TestLoadReceiptConfig(t *testing.T) {

	path := filepath.Join(t.TempDir(), "receipts.wal")
	t.Setenv("LANTERN_RECEIPT_MODE", "restart")
	t.Setenv("LANTERN_DATA_DIR", path)
	t.Setenv("LANTERN_RECEIPT_EPOCH", "42424242424242424242424242424242")
	t.Setenv("LANTERN_RECEIPT_RETENTION", "2h")
	t.Setenv("LANTERN_RECEIPT_MAX_ENTRIES", "37")
	t.Setenv("LANTERN_RECEIPT_MAX_BYTES", "4096")
	t.Setenv("LANTERN_NODE_ID", "31313131313131313131313131313131")
	t.Setenv("LANTERN_BACKUP_ENABLED", "false")
	t.Setenv("LANTERN_BACKUP_RESTORE_ON_START", "false")

	config, err := NewConfig(os.Environ())
	if err != nil {
		t.Fatal(err)
	}
	if config.Receipts.Mode != ReceiptModeRestart ||
		config.Cache.DataDir != path ||
		config.Receipts.Epoch != (mutationreceipt.Epoch{
			0x42, 0x42, 0x42, 0x42, 0x42, 0x42, 0x42, 0x42,
			0x42, 0x42, 0x42, 0x42, 0x42, 0x42, 0x42, 0x42,
		}) ||
		config.Receipts.Retention != 2*time.Hour ||
		config.Receipts.MaxEntries != 37 ||
		config.Receipts.MaxBytes != 4096 {
		t.Fatalf("loaded receipt WAL config = %+v", config.Receipts)
	}

	t.Setenv("LANTERN_RECEIPT_EPOCH", "not-hex")
	if _, err := NewConfig(os.Environ()); err == nil || !strings.Contains(err.Error(), "LANTERN_RECEIPT_EPOCH") {
		t.Fatalf("malformed epoch NewConfig error = %v", err)
	}

	t.Setenv("LANTERN_RECEIPT_MODE", "graph-only")
	t.Setenv("LANTERN_DATA_DIR", "")
	t.Setenv("LANTERN_RECEIPT_EPOCH", "")
	t.Setenv("LANTERN_RECEIPT_RETENTION", "")
	t.Setenv("LANTERN_RECEIPT_MAX_ENTRIES", "")
	t.Setenv("LANTERN_RECEIPT_MAX_BYTES", "")
	t.Setenv("LANTERN_NODE_ID", "")
	graphOnly, err := NewConfig(os.Environ())
	if err != nil {
		t.Fatalf("graph-only random NodeID fallback: %v", err)
	}
	if graphOnly.Replication.NodeID != (hlc.NodeID{}) || graphOnly.Replication.nodeIDExplicit {
		t.Fatalf("graph-only fallback NodeID = %x, explicit %v", graphOnly.Replication.NodeID, graphOnly.Replication.nodeIDExplicit)
	}
}

func TestNewServingRuntimeSelectsExplicitMode(t *testing.T) {
	cacheConfig := CacheConfig{CacheSettings: CacheSettings{DataDir: filepath.Join(t.TempDir(), "graph"), TTL: time.Hour}}
	searchConfig := SearchConfig{Enabled: true, Positions: true}
	logConfig := MutationLogConfig{Capacity: 8, SubscriberBuffer: 2}
	replicationConfig := ReplicationConfig{NodeID: hlc.NodeID{0x51}, nodeIDExplicit: true}

	graphOnly, cleanup, err := NewServingRuntime(
		ReceiptConfig{Mode: ReceiptModeGraphOnly},
		cacheConfig,
		searchConfig,
		logConfig,
		replicationConfig,
		backup.Config{},
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	if cleanup == nil || graphOnly.ReceiptsEnabled() {
		t.Fatalf("graph-only runtime = %p, cleanup %v, durable %v", graphOnly, cleanup != nil, graphOnly.ReceiptsEnabled())
	}
	cleanup()
}

func TestNewServingRuntimeSelectsDurableModes(t *testing.T) {
	cacheConfig := CacheConfig{CacheSettings: CacheSettings{DataDir: filepath.Join(t.TempDir(), "graph"), TTL: time.Hour}}
	searchConfig := SearchConfig{Enabled: true, Positions: true}
	logConfig := MutationLogConfig{Capacity: 8, SubscriberBuffer: 2}
	replicationConfig := ReplicationConfig{NodeID: hlc.NodeID{0x51}, nodeIDExplicit: true}
	path := cacheConfig.DataDir
	freshConfig := validReceiptProviderConfig(ReceiptModeFresh)
	implicitNode := replicationConfig
	implicitNode.nodeIDExplicit = false
	if runtime, cleanup, err := NewServingRuntime(
		freshConfig,
		cacheConfig,
		searchConfig,
		logConfig,
		implicitNode,
		backup.Config{},
		nil,
	); runtime != nil || cleanup != nil || err == nil || !strings.Contains(err.Error(), "LANTERN_NODE_ID") {
		if cleanup != nil {
			cleanup()
		}
		t.Fatalf("implicit durable node ID = %p, %v, %v", runtime, cleanup != nil, err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("implicit durable node ID created WAL bytes: %v", err)
	}
	fresh, cleanupFresh, err := NewServingRuntime(
		freshConfig,
		cacheConfig,
		searchConfig,
		logConfig,
		replicationConfig,
		backup.Config{},
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	if cleanupFresh == nil || !fresh.ReceiptsEnabled() {
		t.Fatalf("fresh runtime = %p, cleanup %v, durable %v", fresh, cleanupFresh != nil, fresh.ReceiptsEnabled())
	}
	cleanupFresh()

	restartConfig := freshConfig
	restartConfig.Mode = ReceiptModeRestart
	restarted, cleanupRestart, err := NewServingRuntime(
		restartConfig,
		cacheConfig,
		searchConfig,
		logConfig,
		replicationConfig,
		backup.Config{},
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	if cleanupRestart == nil || !restarted.ReceiptsEnabled() {
		t.Fatalf("restart runtime = %p, cleanup %v, durable %v", restarted, cleanupRestart != nil, restarted.ReceiptsEnabled())
	}
	cleanupRestart()

	if runtime, cleanup, err := NewServingRuntime(
		freshConfig,
		cacheConfig,
		searchConfig,
		logConfig,
		replicationConfig,
		backup.Config{},
		nil,
	); runtime != nil || cleanup != nil || !errors.Is(err, os.ErrExist) {
		t.Fatalf("fresh reused existing generation = %p, %v, %v", runtime, cleanup != nil, err)
	}
}

func TestRuntimeCertificationRejectsIncompleteServices(t *testing.T) {
	certified, err := NewRuntimeCertified(nil, nil, nil, NetConfig{})
	if certified.valid || err == nil {
		t.Fatalf("incomplete runtime certification = %+v, %v", certified, err)
	}
	listener, cleanup, err := NewListener(NetConfig{}, certified, publicReceiptsCertified{}, nil)
	if listener != nil || cleanup != nil || err == nil {
		if cleanup != nil {
			cleanup()
		}
		t.Fatalf("uncertified listener = %v, %v, %v", listener, cleanup != nil, err)
	}

	newGraphOnly := func(t *testing.T) (*dataruntime.ServingRuntime, func()) {
		t.Helper()
		runtime, cleanup, err := NewServingRuntime(
			ReceiptConfig{Mode: ReceiptModeGraphOnly},
			CacheConfig{CacheSettings: CacheSettings{DataDir: t.TempDir(), TTL: time.Hour}},
			SearchConfig{},
			MutationLogConfig{Capacity: 8},
			ReplicationConfig{NodeID: hlc.NodeID{0x61}},
			backup.Config{},
			nil,
		)
		if err != nil {
			t.Fatal(err)
		}
		return runtime, cleanup
	}
	first, cleanupFirst := newGraphOnly(t)
	defer cleanupFirst()
	firstPrimary := first.Executor()
	firstReplication := first.Replication()
	certified, err = NewRuntimeCertified(first, firstPrimary, firstReplication, NetConfig{})
	if err != nil || !certified.valid {
		t.Fatalf("valid runtime certification = %+v, %v", certified, err)
	}

	second, cleanupSecond := newGraphOnly(t)
	defer cleanupSecond()
	secondPrimary := second.Executor()
	secondReplication := second.Replication()
	for _, foreign := range []struct {
		primary     *dataruntime.Executor
		replication *dataruntime.Replication
	}{
		{secondPrimary, firstReplication},
		{firstPrimary, secondReplication},
		{secondPrimary, secondReplication},
	} {
		if certified, err := NewRuntimeCertified(first, foreign.primary, foreign.replication, NetConfig{}); certified.valid || err == nil {
			t.Fatalf("mismatched runtime certification = %+v, %v", certified, err)
		}
	}
}

type startupFrameWitness func(*pb.SubscribeResponse) error

func (send startupFrameWitness) Send(frame *pb.SubscribeResponse) error { return send(frame) }

func TestRuntimeCertificationChecksExactRetainedSuffixOnFullReopen(t *testing.T) {
	const seedCapacity, capacity = 128, 96
	const key = "startup:retained"
	expiry := timestamppb.New(time.Now().Add(time.Hour))
	for _, writes := range []int{4, 104} {
		count := min(writes, capacity)
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			ctx := t.Context()
			cache := CacheConfig{
				CacheSettings:   CacheSettings{DataDir: filepath.Join(t.TempDir(), "graph"), TTL: time.Hour},
				namespaceFormat: keyspace.Version,
			}
			node := ReplicationConfig{NodeID: hlc.NodeID{0x54}, nodeIDExplicit: true}
			open := func(mode ReceiptMode, ringCapacity int) *dataruntime.ServingRuntime {
				t.Helper()
				runtime, closeRuntime, err := NewServingRuntime(validReceiptProviderConfig(mode), cache, SearchConfig{},
					MutationLogConfig{Capacity: ringCapacity, SubscriberBuffer: 2}, node, backup.Config{}, nil)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(closeRuntime)
				return runtime
			}
			seed := open(ReceiptModeFresh, seedCapacity)
			primary, replication := seed.Executor().WithTombstoneTTL(time.Hour), seed.Replication()
			if _, err := NewRuntimeCertified(seed, primary, replication, NetConfig{}); err != nil {
				t.Fatal(err)
			}
			wantValue := func(seq int) []byte {
				width := 16
				if seq == writes-1 {
					width = 2048
				}
				if seq == 1 && writes > capacity {
					width = 8192 // Outside the logical suffix when startup tightens its floor.
				}
				return bytes.Repeat([]byte{0x5a}, width)
			}
			for seq := 1; seq <= writes; seq++ {
				if _, err := primary.Public().PutVertex(ctx, &pb.PutVertexRequest{Vertex: &pb.Vertex{
					Key: key, Value: &pb.Vertex_Bytes{Bytes: wantValue(seq)}, Expiration: expiry,
				}}); err != nil {
					t.Fatal(err)
				}
			}
			first := writes - count + 1
			fit, next := 0, first
			finished := errors.New("witnessed retained frames")
			err := replication.Subscribe(ctx, &pb.SubscribeRequest{
				FromLocalSeq: uint64(first), NamespaceFormat: keyspace.Version, AcceptReceiptEnvelopes: true, AcceptGraphMutations: true,
			}, startupFrameWitness(func(frame *pb.SubscribeResponse) error {
				if seq := frame.GetMutation().GetSeq(); seq != uint64(next) {
					return fmt.Errorf("seed frame seq %d, want %d", seq, next)
				}
				fit = max(fit, proto.Size(frame))
				next++
				if next > writes {
					return finished
				}
				return nil
			}))
			if !errors.Is(err, finished) || fit <= 2048 || fit >= 8192 {
				t.Fatalf("exact retained frame bound = %d, %v", fit, err)
			}
			if err := seed.Close(); err != nil {
				t.Fatal(err)
			}

			reopened := open(ReceiptModeRestart, capacity)
			primary, replication = reopened.Executor().WithTombstoneTTL(time.Hour), reopened.Replication()
			if debt, err := reopened.MutationLogRetiredRowsPending(ctx); err != nil || debt != uint64(first-1) {
				t.Fatalf("physical obsolete prefix = %d, want %d: %v", debt, first-1, err)
			}
			checkCut := func() {
				t.Helper()
				if length, ringCapacity, _ := reopened.MutationLogStats(); length != count || ringCapacity != capacity {
					t.Fatalf("reopened relay = %d/%d, want %d/%d", length, ringCapacity, count, capacity)
				}
				if seq := primary.LocalSeq(node.NodeID); seq != uint64(writes) {
					t.Fatalf("reopened Origin tip = %d, want %d", seq, writes)
				}
				if views := reopened.GraphStore().StorageObservation().GraphReadViews; views != 0 {
					t.Fatalf("certification retained %d Graph views", views)
				}
			}
			checkCut()
			t.Logf("certifying retained local range %d..%d with %d obsolete rows; frame bound %d", first, writes, first-1, fit)
			failed, err := NewRuntimeCertified(reopened, primary, replication, NetConfig{MaxSendMsgBytes: fit - 1})
			want := fmt.Sprintf("retained replication frame at local log seq %d is not streamable", writes-1)
			if failed.valid || err == nil || !strings.Contains(err.Error(), want) ||
				!strings.Contains(err.Error(), fmt.Sprintf("LANTERN_MAX_SEND_MSG_BYTES=%d", fit-1)) {
				t.Fatalf("one-byte-low runtime certification = %+v, %v", failed, err)
			}
			if _, err := primary.ReceiptWholeStateSource(); err == nil {
				t.Fatal("failed certification installed the receipt coordinator")
			}
			checkCut()
			certified, err := NewRuntimeCertified(reopened, primary, replication, NetConfig{MaxSendMsgBytes: fit})
			if err != nil || !certified.valid {
				t.Fatalf("exact-fit runtime retry = %+v, %v", certified, err)
			}
			if _, _, err := reopened.ReceiptWholeStateBackupSource(primary, replication); err != nil {
				t.Fatalf("exact-fit retry did not install the shared proof and Receipt source: %v", err)
			}
			res, err := primary.Public().GetVertex(ctx, &pb.GetVertexRequest{Key: key})
			if err != nil || res.GetVertex().GetKey() != key || !bytes.Equal(res.GetVertex().GetBytes(), wantValue(writes)) ||
				!proto.Equal(res.GetVertex().GetExpiration(), expiry) {
				t.Fatalf("exact-fit certification changed the Full-reopened value or TTL: %v, %v", res, err)
			}
			checkCut()
		})
	}
}
