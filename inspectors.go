package debugagent

// initInspectors registers all built-in tools.
// Called by NewDebugEngine.
func initInspectors() {
	registerRuntimeInspector()
	registerHTTPTrackerInspector()
	registerSystemInspector()
	registerGoroutineInspector()
	registerDatabaseInspector()
	registerBuildInfoInspector()
	registerAllocInspector()
	registerNetworkInspector()
	registerResourceLimitsInspector()
	registerRedisInspector()
	registerRoutesInspector()
	registerGormInspector()
	registerPprofInspector()

	// v0.4.0 inspectors
	registerLoggingInspector()
	registerCacheInspector()
	registerHttpClientInspector()
	registerFdInspector()
	registerMetricsInspector()
	registerContextInspector()
	registerSyncInspector()

	// v0.5.0 inspectors
	registerSecurityInspector()
	registerHealthInspector()
	registerSchedulerInspector()
	registerErrorInspector()
	registerWebSocketInspector()

	// v0.6.0 inspectors
	registerLocksInspector()
	registerMigrationInspector()
	registerConfigInspector()
	registerFeatureFlagInspector()
	registerEndpointTestInspector()
	registerPoolInspector()

	// v0.7.0 inspectors
	registerCPUProfileInspector()
	registerLeakInspector()
	registerDeploymentInspector()
	registerSnapshotInspector()
	registerRegistryInspector()

	// flight recorder: metric history and trends
	registerHistoryInspector()

	// M8 contracts: get_config_sources, get_cors_config, get_routes
	registerConfigSourcesInspector()
	registerCorsInspector()
	registerUnifiedRoutesInspector()

	// M8 step 3: get_alloc_profile, get_runtime_metrics, diff_goroutines
	registerAllocProfileInspector()
	registerRuntimeMetricsInspector()
	registerGoroutineDiffInspector()
}
