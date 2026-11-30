//go:build wireinject
// +build wireinject

package main

import (
	"context"
	"github.com/anaregdesign/lantern/server/internal/dataruntime"
	"github.com/anaregdesign/lantern/server/internal/listenerlaunch"
	"github.com/anaregdesign/lantern/server/metrics"
	"github.com/anaregdesign/lantern/server/provider"
	"github.com/anaregdesign/lantern/server/readiness"
	"github.com/anaregdesign/lantern/server/replication"
	"github.com/anaregdesign/lantern/server/service"
	"github.com/google/wire"
)

func initializeAppWithListeners(ctx context.Context, launch *listenerlaunch.Owner) (*App, func(), error) {
	wire.Build(
		provider.NewConfig,
		provider.NewNetConfig,
		provider.NewTLSConfig,
		provider.NewRateLimitConfig,
		provider.NewObservabilityConfig,
		provider.NewCacheConfig,
		provider.NewSecurityConfig,
		provider.NewChangeConfig,
		provider.NewPeerPlaneConfig,
		provider.NewLLMConfig,
		provider.NewLLMEngine,
		provider.NewShutdownConfig,
		provider.NewValidationLimits,
		provider.NewTraversalConfig,
		provider.NewScanConfig,
		provider.NewSearchConfig,
		provider.NewMutationLogConfig,
		provider.NewReceiptConfig,
		provider.NewGraphSnapshotSpoolConfig,
		provider.NewReplicationConfig,
		provider.NewReadinessConfig,
		provider.NewPeerConfig,
		provider.NewWorkloadPeerIdentity,
		provider.NewWorkloadPeerTransport,
		provider.NewWorkloadPeerResolver,
		provider.NewSecurityRuntime,
		provider.NewPeerPlaneServer,
		provider.NewSecurityWorkers,
		provider.NewPublicSecurityCertified,
		provider.NewAntiEntropyConfig,
		provider.NewServingLogger,
		provider.NewManagedLogRuntime,
		provider.NewOperationalBootstrapConfig,
		provider.NewManagedOperationalRuntime,
		provider.NewManagedSlowRPCRuntime,
		provider.NewManagedRateRuntime,
		provider.NewManagedRequestRuntime,
		provider.NewManagedBackupRuntime,
		provider.NewManagedCapacityRuntime,
		provider.NewManagedLifecycleRuntime,
		provider.NewManagedSearchRuntime,
		provider.NewManagedReplicationRuntime,
		provider.NewManagedShutdownPlan,
		provider.NewManagedOperationalCertified,
		provider.NewLogger,
		provider.NewTracing,
		provider.NewTracingConfig,
		provider.NewDomainMetrics,
		provider.NewServingRuntime,
		provider.NewRuntimeGraph,
		provider.NewGraphPolicyOwner,
		provider.NewRuntimeCertified,
		provider.NewOIDCPublicReceiptsCertified,
		provider.NewSnapshotInstallerSelection,
		provider.WireDomainMetrics,
		provider.WireCacheGCHooks,
		provider.NewServingReadinessGate,
		wire.Bind(new(replication.Metrics), new(*metrics.DomainMetrics)),
		wire.Bind(new(replication.AntiEntropyMetrics), new(*metrics.DomainMetrics)),
		wire.Bind(new(replication.LifecycleObserver), new(*readiness.Gate)),
		provider.NewListener,
		provider.NewPrometheusRegistry,
		provider.NewPrometheusInterceptor,
		provider.NewLoggingInterceptor,
		provider.NewSlowRPCInterceptorProvider,
		provider.NewValidationInterceptorProvider,
		provider.NewRateLimitInterceptorProvider,
		provider.NewRateRecoveryRuntime,
		provider.NewHealthChecker,
		provider.NewPublicLanternListener,
		provider.NewServingMetricsServer,
		provider.NewCORSConfig,
		provider.NewManagedLifecycleConfig,
		provider.NewBackupConfig,
		provider.NewBackupper,
		newLanternService,
		newLanternReplicationService,
		provider.NewManagedReplicationPump,
		provider.NewManagedAntiEntropyDriver,
		service.NewLanternServer,
		wire.Bind(new(service.Listener), new(*provider.LanternListener)),
		wire.Bind(new(service.HealthSetter), new(*provider.HealthChecker)),
		wire.Bind(new(service.Watcher), new(*dataruntime.GraphPolicyOwner)),
		newApp,
	)
	return nil, nil, nil
}
