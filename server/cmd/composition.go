package main

import (
	"context"
	"slices"

	"github.com/anaregdesign/lantern/server/cmd/commandenv"
	"github.com/anaregdesign/lantern/server/internal/listenerlaunch"
	"github.com/anaregdesign/lantern/server/provider"
	"github.com/anaregdesign/lantern/server/service"
)

// initializeAppWithListeners assembles the owned runtime before wiring its network consumers.
func initializeAppWithListeners(ctx context.Context, launch *listenerlaunch.Owner) (*App, func(), error) {
	config, err := provider.NewConfig(commandenv.Capture())
	if err != nil {
		return nil, nil, err
	}
	// Both startup rollback and the caller's final cleanup release resources in
	// reverse acquisition order. App.Run owns the separate orderly drain.
	var cleanups []func()
	cleanup := func() {
		for _, closeOwner := range slices.Backward(cleanups) {
			closeOwner()
		}
	}
	initialized := false
	defer func() {
		if !initialized {
			cleanup()
		}
	}()

	observabilityConfig := provider.NewObservabilityConfig(config)
	servingLogger := provider.NewServingLogger(observabilityConfig)
	logger := provider.NewLogger(servingLogger)
	receiptConfig := provider.NewReceiptConfig(config)
	cacheConfig := provider.NewCacheConfig(config)
	searchConfig := provider.NewSearchConfig(config)
	mutationLogConfig := provider.NewMutationLogConfig(config)
	replicationConfig := provider.NewReplicationConfig(config)
	backupConfig := provider.NewBackupConfig(config)
	peerPlaneConfig := provider.NewPeerPlaneConfig(config)
	securityConfig := provider.NewSecurityConfig(config)
	securityRuntime, closeSecurityRuntime, err := provider.PrepareSecurityRuntime(ctx, securityConfig)
	if err != nil {
		return nil, nil, err
	}
	cleanups = append(cleanups, closeSecurityRuntime)
	preparedPeer, closePreparedPeer, err := provider.PrepareDataAuthorStartup(ctx, cacheConfig, peerPlaneConfig, backupConfig, securityRuntime.PrepareOIDCPeer)
	if err != nil {
		return nil, nil, err
	}
	if closePreparedPeer != nil {
		cleanups = append(cleanups, closePreparedPeer)
	}
	registry := provider.NewPrometheusRegistry()
	domainMetrics := provider.NewDomainMetrics(registry, observabilityConfig)
	servingRuntime, closeServingRuntime, err := provider.NewServingRuntime(
		receiptConfig, cacheConfig, searchConfig, mutationLogConfig,
		replicationConfig, backupConfig, domainMetrics,
	)
	if err != nil {
		return nil, nil, err
	}
	cleanups = append(cleanups, closeServingRuntime)
	scanConfig := provider.NewScanConfig(config)
	validationLimits := provider.NewValidationLimits(config)
	traversalConfig := provider.NewTraversalConfig(config)
	tlsConfig := provider.NewTLSConfig(config)
	executor := newLanternService(
		servingRuntime, scanConfig, searchConfig, replicationConfig, validationLimits,
		traversalConfig, tlsConfig, cacheConfig, observabilityConfig, logger, domainMetrics,
	)
	netConfig := provider.NewNetConfig(config)
	replication := newLanternReplicationService(servingRuntime, logger, domainMetrics)
	runtimeCertified, err := provider.NewRuntimeCertified(servingRuntime, executor, replication, netConfig)
	if err != nil {
		return nil, nil, err
	}
	if err = provider.BindSecurityData(ctx, securityRuntime, servingRuntime); err != nil {
		return nil, nil, err
	}
	backupper, err := provider.NewBackupper(backupConfig, receiptConfig, servingRuntime, executor, runtimeCertified, registry, logger)
	if err != nil {
		return nil, nil, err
	}
	peerIdentityRuntime, closePeerIdentity, err := provider.NewWorkloadPeerIdentity(ctx, peerPlaneConfig, securityRuntime, preparedPeer)
	if err != nil {
		return nil, nil, err
	}
	if closePeerIdentity != nil {
		cleanups = append(cleanups, closePeerIdentity)
	}
	if err := provider.CertifyDataAuthorStartup(ctx, cacheConfig, peerIdentityRuntime); err != nil {
		return nil, nil, err
	}
	managedLogCertified, err := provider.NewManagedLogRuntime(ctx, securityRuntime, servingLogger)
	if err != nil {
		return nil, nil, err
	}

	// Bind the managed operations to the instances used by the running server.
	operationalBootstrapConfig := provider.NewOperationalBootstrapConfig(config)
	managedOperationalRuntime, err := provider.NewManagedOperationalRuntime(ctx, securityRuntime, operationalBootstrapConfig)
	if err != nil {
		return nil, nil, err
	}
	slowRPCInterceptor := provider.NewSlowRPCInterceptorProvider(observabilityConfig, logger)
	managedSlowRPCCertified, err := provider.NewManagedSlowRPCRuntime(ctx, managedOperationalRuntime, slowRPCInterceptor, observabilityConfig)
	if err != nil {
		return nil, nil, err
	}
	rateLimitConfig := provider.NewRateLimitConfig(config)
	rateLimitInterceptor := provider.NewRateLimitInterceptorProvider(rateLimitConfig, domainMetrics)
	rateRecoveryRuntime, err := provider.NewRateRecoveryRuntime(securityRuntime, rateLimitInterceptor)
	if err != nil {
		return nil, nil, err
	}
	managedRateCertified, err := provider.NewManagedRateRuntime(ctx, managedOperationalRuntime, rateLimitInterceptor, rateRecoveryRuntime)
	if err != nil {
		return nil, nil, err
	}
	validationInterceptor := provider.NewValidationInterceptorProvider(validationLimits, domainMetrics, logger)
	managedRequestRuntime, err := provider.NewManagedRequestRuntime(ctx, managedOperationalRuntime, executor, validationInterceptor)
	if err != nil {
		return nil, nil, err
	}
	managedBackupCertified, err := provider.NewManagedBackupRuntime(ctx, managedOperationalRuntime, backupper)
	if err != nil {
		return nil, nil, err
	}
	graphPolicyOwner, err := provider.NewGraphPolicyOwner(cacheConfig, servingRuntime, executor, runtimeCertified)
	if err != nil {
		return nil, nil, err
	}
	managedCapacityCertified, err := provider.NewManagedCapacityRuntime(ctx, managedOperationalRuntime, graphPolicyOwner)
	if err != nil {
		return nil, nil, err
	}
	shutdownConfig := provider.NewShutdownConfig(config)
	readinessConfig := provider.NewReadinessConfig(config)
	peerConfig := provider.NewPeerConfig(config)
	peerResolver := provider.NewWorkloadPeerResolver(peerIdentityRuntime)
	healthChecker := provider.NewHealthChecker()
	gate := provider.NewServingReadinessGate(
		readinessConfig, peerConfig, peerResolver, healthChecker, securityRuntime,
	)
	managedLifecycleCertified, err := provider.NewManagedLifecycleRuntime(ctx, managedOperationalRuntime, shutdownConfig, readinessConfig, gate)
	if err != nil {
		return nil, nil, err
	}
	managedSearchCertified, err := provider.NewManagedSearchRuntime(ctx, managedOperationalRuntime, executor)
	if err != nil {
		return nil, nil, err
	}

	// Certify the complete replication bundle and its shared readiness gate.
	antiEntropyConfig := provider.NewAntiEntropyConfig(config)
	peerTransport, err := provider.NewWorkloadPeerTransport(peerIdentityRuntime, netConfig)
	if err != nil {
		return nil, nil, err
	}
	graphCache := provider.NewRuntimeGraph(servingRuntime)
	snapshotSpoolConfig := provider.NewGraphSnapshotSpoolConfig(config)
	snapshotInstallerSelection, err := provider.NewSnapshotInstallerSelection(
		receiptConfig, snapshotSpoolConfig, peerPlaneConfig, cacheConfig, searchConfig,
		servingRuntime, executor, logger, runtimeCertified,
	)
	if err != nil {
		return nil, nil, err
	}
	managedReplicationCertified, err := provider.NewManagedReplicationRuntime(
		ctx, managedOperationalRuntime, peerConfig, antiEntropyConfig, peerResolver, replicationConfig,
		peerTransport, executor, graphCache, domainMetrics, domainMetrics,
		gate, logger, snapshotInstallerSelection, runtimeCertified, managedSearchCertified,
	)
	if err != nil {
		return nil, nil, err
	}
	managedOperationalCertified, err := provider.NewManagedOperationalCertified(
		ctx, securityRuntime, managedOperationalRuntime, executor,
		managedSlowRPCCertified, managedRateCertified, managedRequestRuntime, managedBackupCertified,
		managedCapacityCertified, managedLifecycleCertified, managedSearchCertified, managedReplicationCertified,
	)
	if err != nil {
		return nil, nil, err
	}
	publicSecurityCertified, err := provider.NewPublicSecurityCertified(
		securityRuntime, tlsConfig, peerIdentityRuntime, servingRuntime, executor,
		runtimeCertified, managedLogCertified, managedOperationalCertified,
	)
	if err != nil {
		return nil, nil, err
	}
	publicReceiptsCertified, err := provider.NewOIDCPublicReceiptsCertified(
		receiptConfig, securityRuntime, servingRuntime, executor, backupper,
		runtimeCertified, publicSecurityCertified,
	)
	if err != nil {
		return nil, nil, err
	}

	// Acquire the public listener only after the security and receipt checks.
	listener, closePublicListener, err := provider.NewListener(netConfig, runtimeCertified, publicReceiptsCertified, launch)
	if err != nil {
		return nil, nil, err
	}
	cleanups = append(cleanups, closePublicListener)
	corsConfig := provider.NewCORSConfig(config)
	changeConfig := provider.NewChangeConfig(config, domainMetrics)
	loggingInterceptor := provider.NewLoggingInterceptor(logger)
	prometheusInterceptor := provider.NewPrometheusInterceptor(registry)
	lanternListener, err := provider.NewPublicLanternListener(
		listener, netConfig, tlsConfig, observabilityConfig, corsConfig,
		executor, securityRuntime, changeConfig, validationInterceptor,
		rateLimitInterceptor, loggingInterceptor, prometheusInterceptor, slowRPCInterceptor,
		healthChecker, logger, publicSecurityCertified, rateRecoveryRuntime,
	)
	if err != nil {
		return nil, nil, err
	}
	lifecycleConfig, err := provider.NewManagedLifecycleConfig(managedLifecycleCertified)
	if err != nil {
		return nil, nil, err
	}
	lanternServer := service.NewLanternServer(
		lanternListener, logger, lifecycleConfig, healthChecker, graphPolicyOwner, executor, replication,
	)
	shutdownPlan, err := provider.NewManagedShutdownPlan(managedLifecycleCertified)
	if err != nil {
		return nil, nil, err
	}
	metricsServer, err := provider.NewServingMetricsServer(
		observabilityConfig, registry, gate, logger, runtimeCertified, lanternListener,
	)
	if err != nil {
		return nil, nil, err
	}
	tracingConfig := provider.NewTracingConfig(config)
	tracing, err := provider.NewTracing(tracingConfig, logger)
	if err != nil {
		return nil, nil, err
	}
	pump, err := provider.NewManagedReplicationPump(managedReplicationCertified)
	if err != nil {
		return nil, nil, err
	}
	antiEntropy, err := provider.NewManagedAntiEntropyDriver(managedReplicationCertified)
	if err != nil {
		return nil, nil, err
	}
	llmConfig := provider.NewLLMConfig(config)
	llmEngine, err := provider.NewLLMEngine(llmConfig)
	if err != nil {
		return nil, nil, err
	}
	peerPlaneServer, closePeerPlane, err := provider.NewPeerPlaneServer(
		peerPlaneConfig, peerIdentityRuntime, replication, netConfig, logger, runtimeCertified, launch,
	)
	if err != nil {
		return nil, nil, err
	}
	cleanups = append(cleanups, closePeerPlane)
	securityWorkers := provider.NewSecurityWorkers(securityRuntime, peerIdentityRuntime, gate, logger)
	domainMetricsWired := provider.WireDomainMetrics(graphCache, servingRuntime, domainMetrics)
	domainMetrics.BindPeerMutationReceiveSampler(peerTransport.MutationReceiveSample)
	domainMetrics.BindPeerMutationWireSampler(peerTransport.MutationWireReceiveSample)
	cacheGCHooksWired := provider.WireCacheGCHooks(graphCache, domainMetrics, logger)
	app, err := newApp(
		config, logger, executor, lanternServer, shutdownPlan, graphPolicyOwner,
		metricsServer, tracing, domainMetrics, healthChecker, pump, antiEntropy, gate,
		shutdownConfig, backupper, peerConfig, llmEngine, servingRuntime, peerPlaneServer,
		securityWorkers, securityRuntime, peerIdentityRuntime, peerPlaneConfig, domainMetricsWired, cacheGCHooksWired,
	)
	if err != nil {
		return nil, nil, err
	}
	initialized = true
	return app, cleanup, nil
}
