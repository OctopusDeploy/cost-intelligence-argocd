package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"

	"github.com/OctopusDeploy/cost-intelligence-argocd/pkg/backfill"
	"github.com/OctopusDeploy/cost-intelligence-argocd/pkg/clustermap"
	"github.com/OctopusDeploy/cost-intelligence-argocd/pkg/clusterscope"
	"github.com/OctopusDeploy/cost-intelligence-argocd/pkg/config"
	"github.com/OctopusDeploy/cost-intelligence-argocd/pkg/exporter"
	"github.com/OctopusDeploy/cost-intelligence-argocd/pkg/history"
	"github.com/OctopusDeploy/cost-intelligence-argocd/pkg/hook"
	"github.com/OctopusDeploy/cost-intelligence-argocd/pkg/models"
	"github.com/OctopusDeploy/cost-intelligence-argocd/pkg/opencost"
	"github.com/OctopusDeploy/cost-intelligence-argocd/pkg/rightsizing"
	"github.com/OctopusDeploy/cost-intelligence-argocd/pkg/server"
	"github.com/OctopusDeploy/cost-intelligence-argocd/pkg/storage"
	"github.com/OctopusDeploy/cost-intelligence-argocd/pkg/telemetry"
)

// schemaTimeout bounds checking and migrating the schema at start, including the wait for another
// replica that is migrating. It is longer than the Helm startup probe allows on purpose: the probe is
// the limit that applies in a cluster, and a shorter value here would restart a waiting replica while
// the migrating one is still working.
const schemaTimeout = 5 * time.Minute

func main() {
	logger := log.New(os.Stdout, "[cost-intelligence] ", log.LstdFlags|log.Lshortfile)

	// Load configuration
	cfg, err := config.LoadConfig()
	if err != nil {
		logger.Fatalf("Failed to load configuration: %v", err)
	}

	if err := cfg.Validate(); err != nil {
		logger.Fatalf("Invalid configuration: %v", err)
	}
	if err := models.ConfigureOwnership(cfg.OwnerLabels, cfg.NonOwnerKinds); err != nil {
		logger.Fatalf("Invalid OWNER_LABELS: %v", err)
	}
	if err := models.ConfigureUnownedPodLabels(cfg.UnownedPodLabels); err != nil {
		logger.Fatalf("Invalid UNOWNED_POD_LABELS: %v", err)
	}

	if cfg.Mode == config.ModeExporter {
		runExporter(cfg, logger)
		return
	}
	runAPI(cfg, logger)
}

// runAPI serves the REST API and the sync webhook, records daily cost history, and serves the
// process's own metrics on the metrics port.
func runAPI(cfg *config.Config, logger *log.Logger) {
	registry := prometheus.NewRegistry()
	var metrics *telemetry.Metrics
	if cfg.MetricsPort != 0 {
		metrics = telemetry.NewMetrics(registry)
	}

	// Applications are read live: to tell those deploying to another cluster, which OpenCost does not
	// measure, and to find the one gating cluster-wide cost data. Outside a cluster there are none.
	kubeClient, err := inClusterClient()
	if err != nil {
		logger.Printf("Not reading Argo CD Applications: %v\n", err)
	}

	serverOpts := []server.Option{server.WithWebhookSecret(cfg.WebhookSecret), server.WithMetrics(metrics)}
	if cfg.RetentionDays() > 0 {
		serverOpts = append(serverOpts, server.WithWeeklyAggregates())
	}
	opencostClient := newOpenCostClient(cfg, metrics, logger)
	measured := costScope(cfg, opencostClient, logger)
	serverOpts = append(serverOpts, server.WithScope(measured))
	if clusters, ok := measured.(*clustermap.Map); ok {
		others := make([]server.MeasuredCluster, 0, len(clusters.Clusters()))
		for _, c := range clusters.Clusters() {
			others = append(others, server.MeasuredCluster{Server: c.Server, Name: c.Name})
		}
		serverOpts = append(serverOpts, server.WithMeasuredClusters(others))
		choices := []server.ClusterChoice{{ID: cfg.KubecostClusterID, Local: true}}
		seen := map[string]bool{cfg.KubecostClusterID: true}
		for _, c := range clusters.Clusters() {
			if !seen[c.ID] {
				seen[c.ID] = true
				choices = append(choices, server.ClusterChoice{ID: c.ID})
			}
		}
		serverOpts = append(serverOpts, server.WithClusters(choices))
		if cfg.KubecostDiscoverClusters {
			serverOpts = append(serverOpts, server.WithDiscoveredClusters(clusters.Known), server.WithDiscoveryRead(clusters.Read))
		}
	}
	if scope := clusterScope(cfg, kubeClient, logger); scope != nil {
		serverOpts = append(serverOpts, server.WithClusterScope(scope))
	}
	if cfg.ClusterAccessApp != "" {
		access, _ := models.ParseAppRef(cfg.ClusterAccessApp) // checked by Validate
		serverOpts = append(serverOpts, server.WithUnmeasuredApp(access))
	}

	logger.Print("Starting Cost Intelligence for Argo CD Service")
	logger.Printf("Server listening on port %d\n", cfg.Server.Port)
	logger.Printf("OpenCost endpoint: %s\n", cfg.OpenCost.BaseURL)
	logger.Printf("Database: %s@%s:%d/%s\n", cfg.Database.User, cfg.Database.Host, cfg.Database.Port, cfg.Database.Database)

	// Initialize PostgreSQL storage
	postgres, err := storage.NewPostgresCostStorage(cfg.Database.DSN(), storage.WithPool(cfg.Database.MaxOpen, cfg.Database.MaxIdle))
	if err != nil {
		logger.Fatalf("Failed to initialize PostgreSQL storage: %v", err)
	}
	defer postgres.Close()
	var costStorage storage.CostStorage = postgres
	if metrics != nil {
		costStorage = storage.Instrumented(postgres, metrics.ObserveDatabase)
	}

	// Initialize database schema. A replica waits here while another one migrates, so the bound is
	// generous; in a cluster the startup probe ends a wait that runs too long.
	ctx, cancel := context.WithTimeout(context.Background(), schemaTimeout)
	if err := costStorage.InitializeSchema(ctx); err != nil {
		logger.Fatalf("Failed to initialize database schema: %v", err)
	}
	cancel()

	// Initialize sync hook
	syncHook := hook.NewSyncHook(
		opencostClient,
		costStorage,
		5*time.Second, // Delay before measuring to allow metrics to propagate
		logger,
	).WithScope(measured)

	// Read VerticalPodAutoscaler recommendations for rightsizing, when running in a cluster.
	if cfg.VPAEnabled {
		if lister, err := rightsizing.NewInClusterLister(); err != nil {
			logger.Printf("VPA rightsizing off: not running in a Kubernetes cluster (%v)\n", err)
		} else {
			serverOpts = append(serverOpts, server.WithVPALister(rightsizing.NewCachedLister(lister, time.Minute)))
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			logVPAAvailability(ctx, lister, logger)
			cancel()
		}
	} else {
		logger.Print("VPA rightsizing off (VPA_ENABLED=false)")
	}

	var applications exporter.ApplicationLister
	if kubeClient != nil {
		applications = exporter.NewKubeApplicationLister(kubeClient)
		// The waste ranking is read by every viewer of the Idle spend tab, which refreshes it often, and
		// every sync asks whether its application is alone in its namespace.
		cached := exporter.NewCachedApplicationLister(applications, time.Minute)
		syncHook.WithApplications(cached)
		serverOpts = append(serverOpts, server.WithApplications(cached))
	}

	// Initialize API server
	apiServer := server.NewCostAPIServer(
		syncHook,
		costStorage,
		opencostClient,
		logger,
		serverOpts...,
	)

	background, stopBackground := context.WithCancel(context.Background())
	defer stopBackground()
	startDiscovery(background, measured)

	// A sync whose namespace OpenCost has no data for yet, as for one the sync created, is measured
	// again a few times rather than left without a cost until the application syncs again.
	syncHook.RetryWithoutData(background, hook.RetryDelays, metrics.ObserveRetry)

	// Record each application's daily cost, so long ranges do not depend on Prometheus retention.
	var recorder *history.Recorder
	if cfg.DailyHistoryDays > 0 {
		recorder = history.NewRecorder(costStorage, opencostClient, cfg.DailyHistoryDays, logger).WithScope(measured).WithRetention(cfg.RetentionDays())
		if cfg.CostProvider == config.ProviderKubecost {
			recorder.WithReconcile(cfg.ReconcileDays).WithCatchUp(reconcileCatchUpDays)
		}
		if applications != nil {
			recorder.WithApplications(applications)
			if cfg.PruneRemoteCost {
				recorder.PruneRemote()
			}
		}
		if metrics != nil {
			recorder.OnRun(metrics.ObserveHistoryRun)
		}
		go recorder.Run(background)
		logger.Printf("Recording daily cost history, keeping %d days\n", cfg.DailyHistoryDays)
	} else {
		logger.Print("Daily cost history disabled (DAILY_HISTORY_DAYS=0)")
	}

	// Measure the applications with no cost record yet, so a fresh install shows costs before each
	// application syncs again.
	switch {
	case cfg.BackfillConcurrency == 0:
		logger.Print("Startup backfill disabled (BACKFILL_CONCURRENCY=0)")
	case applications == nil:
		logger.Print("Startup backfill off: it lists the Argo CD Applications")
	default:
		b := backfill.New(applications, costStorage, opencostClient, cfg.BackfillConcurrency, logger).WithScope(measured)
		if cfg.PruneRemoteCost {
			b.PruneRemote()
		}
		go runBackfill(background, b, recorder, logger)
		if cfg.RefreshInterval > 0 {
			go runRefresh(background, b, cfg.RefreshInterval, recorder, logger)
			logger.Printf("Measuring each application again when its latest record is older than %s\n", cfg.RefreshInterval)
		} else {
			logger.Print("Daily refresh disabled (REFRESH_INTERVAL=0)")
		}
	}

	servers := []*http.Server{{
		Addr:         fmt.Sprintf(":%d", cfg.Server.Port),
		Handler:      apiServer,
		ReadTimeout:  cfg.Server.ReadTimeout,
		WriteTimeout: cfg.Server.WriteTimeout,
		IdleTimeout:  cfg.Server.IdleTimeout,
	}}
	if metrics != nil {
		mux := http.NewServeMux()
		mux.Handle("/metrics", telemetry.Handler(registry))
		servers = append(servers, metricsServer(cfg.MetricsPort, mux))
		logger.Printf("Metrics on port %d\n", cfg.MetricsPort)
	} else {
		logger.Print("Metrics disabled (METRICS_PORT=0)")
	}

	serveUntilSignal(logger, servers, stopBackground)
}

// inClusterClient reads the cluster the service runs in.
func inClusterClient() (dynamic.Interface, error) {
	kubeConfig, err := rest.InClusterConfig()
	if err != nil {
		return nil, fmt.Errorf("not running in a Kubernetes cluster: %w", err)
	}
	kubeConfig.Timeout = 30 * time.Second
	client, err := dynamic.NewForConfig(kubeConfig)
	if err != nil {
		return nil, err // not a nil *DynamicClient in a non-nil interface
	}
	return client, nil
}

// clusterScope finds the Application that gates cluster-wide cost data: CLUSTER_SCOPE_APP when set,
// else the Application that installed the service, else the chart's access Application. Nil turns
// cluster-wide data off.
func clusterScope(cfg *config.Config, kubeClient dynamic.Interface, logger *log.Logger) server.ClusterScope {
	switch cfg.ClusterScopeApp {
	case config.ClusterScopeOff:
		logger.Printf("Cluster-wide cost data disabled (CLUSTER_SCOPE_APP=%s)\n", config.ClusterScopeOff)
		return nil
	case "":
	default:
		app, _ := models.ParseAppRef(cfg.ClusterScopeApp) // checked by Validate
		logger.Printf("Cluster-wide cost data gated by application %s (CLUSTER_SCOPE_APP)\n", app)
		return server.FixedClusterScope(app)
	}
	if kubeClient == nil {
		logger.Print("Cluster-wide cost data disabled: not running in a cluster and CLUSTER_SCOPE_APP not set")
		return nil
	}
	var access *models.AppRef
	if cfg.ClusterAccessApp != "" {
		app, _ := models.ParseAppRef(cfg.ClusterAccessApp) // checked by Validate
		access = &app
	}
	resolver := clusterscope.NewResolver(kubeClient,
		clusterscope.Workload{Namespace: cfg.PodNamespace, Name: cfg.DeploymentName}, cfg.ArgoCDNamespace, access, logger)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	resolver.App(ctx) // logs what it finds
	return resolver
}

// runBackfill runs b after any other replica's run, then has the recorder record the new records'
// history. It runs again a few times while namespaces are left unmeasured.
func runBackfill(ctx context.Context, b *backfill.Backfill, recorder *history.Recorder, logger *log.Logger) {
	b.RunWithRetries(ctx, backfill.RetryDelays, func(result backfill.Result, err error) {
		if err != nil {
			logger.Printf("Startup backfill: %v\n", err)
			return
		}
		logger.Printf("Startup backfill: %d measured, %d already recorded, %d on other clusters (%d with stored cost deleted), "+
			"%d without a destination namespace, %d in namespaces OpenCost has no data for yet, %d failed\n",
			result.Saved, result.Recorded, result.Remote, result.Removed, result.NoNamespace, result.NoData, result.Failed)
		if result.Saved > 0 && recorder != nil {
			recorder.RecordSoon()
		}
	})
}

// reconcileCatchUpDays is how many days the first reconciliation after a start covers: Kubecost's
// EKS-optimized retention, so every day it still has is fetched again once.
const reconcileCatchUpDays = 15

// refreshCheck is how often runRefresh looks for records older than the refresh interval.
const refreshCheck = time.Hour

// runRefresh measures again, every refreshCheck, the applications whose latest record is older than
// after, and those still without one. Costs then refresh daily whatever the syncs do; the startup
// backfill's own retries cover the first minutes.
func runRefresh(ctx context.Context, b *backfill.Backfill, after time.Duration, recorder *history.Recorder, logger *log.Logger) {
	ticker := time.NewTicker(refreshCheck)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		runCtx, cancel := context.WithTimeout(ctx, backfill.RunTimeout)
		result, err := b.Refresh(runCtx, after)
		cancel()
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			logger.Printf("Daily refresh: %v\n", err)
			continue
		}
		if result.Refreshed+result.Saved+result.NoData+result.Failed > 0 {
			logger.Printf("Daily refresh: %d measured again, %d first records, %d in namespaces with no data yet, %d failed\n",
				result.Refreshed, result.Saved, result.NoData, result.Failed)
		}
		if result.Saved > 0 && recorder != nil {
			recorder.RecordSoon()
		}
	}
}

// runExporter exports every Argo CD Application's cost to Prometheus. It runs as a single replica:
// see pkg/exporter.
func runExporter(cfg *config.Config, logger *log.Logger) {
	logger.Printf("Starting Cost Intelligence for Argo CD exporter, refreshing every %s\n", cfg.ExporterInterval)
	registry := prometheus.NewRegistry()
	metrics := telemetry.NewExporterMetrics(registry)

	postgres, err := storage.NewPostgresCostStorage(cfg.Database.DSN(), storage.WithPool(cfg.Database.MaxOpen, cfg.Database.MaxIdle))
	if err != nil {
		logger.Fatalf("Failed to initialize PostgreSQL storage: %v", err)
	}
	defer postgres.Close()
	// The API owns the schema; the exporter only reads cloud estimates.
	costStorage := storage.Instrumented(postgres, metrics.ObserveDatabase)

	kubeConfig, err := rest.InClusterConfig()
	if err != nil {
		logger.Fatalf("The exporter lists Argo CD Applications, so it must run in the cluster: %v", err)
	}
	kubeClient, err := dynamic.NewForConfig(kubeConfig)
	if err != nil {
		logger.Fatalf("Failed to create Kubernetes client: %v", err)
	}

	opencostClient := newOpenCostClient(cfg, metrics, logger)
	scope := costScope(cfg, opencostClient, logger)
	exp := exporter.New(
		exporter.NewKubeApplicationLister(kubeClient),
		exporter.NewOpenCostSource(opencostClient),
		costStorage,
		cfg.ExporterInterval,
		logger,
		registry,
	).WithScope(scope)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	startDiscovery(ctx, scope)
	go exp.Run(ctx)

	mux := http.NewServeMux()
	mux.Handle("/metrics", telemetry.Handler(registry))
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("/ready", func(w http.ResponseWriter, _ *http.Request) {
		if !exp.Ready() {
			http.Error(w, "first refresh not finished", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	logger.Printf("Metrics on port %d\n", cfg.MetricsPort)

	serveUntilSignal(logger, []*http.Server{metricsServer(cfg.MetricsPort, mux)}, stop)
}

// vpaChecker tells whether the VPA API can be read.
type vpaChecker interface {
	Check(ctx context.Context) error
}

// logVPAAvailability logs whether rightsizing can read VPA recommendations now. The lister keeps
// asking, so a VPA installed later is picked up without a restart.
func logVPAAvailability(ctx context.Context, vpa vpaChecker, logger *log.Logger) {
	err := vpa.Check(ctx)
	switch {
	case err == nil:
		logger.Print("VPA rightsizing on")
	case errors.Is(err, rightsizing.ErrUnavailable):
		logger.Printf("VPA rightsizing waiting for the VerticalPodAutoscaler API (%v); the app tab suggests CPU from OpenCost data until it can be read\n", err)
	default:
		logger.Printf("VPA rightsizing on, but checking the VerticalPodAutoscaler API failed: %v\n", err)
	}
}

// costScope says which cluster of the cost backend each Application is measured in: OpenCost measures
// only the cluster it runs in; Kubecost, the local cluster and those of the cluster map.
func costScope(cfg *config.Config, client *opencost.Client, logger *log.Logger) exporter.Scope {
	if cfg.CostProvider != config.ProviderKubecost {
		return exporter.LocalOnly{}
	}
	clusters, err := clustermap.Load(cfg.KubecostClusterID, cfg.KubecostClusterMapFile)
	if err != nil {
		logger.Fatalf("Failed to load the Kubecost cluster map: %v", err)
	}
	if cfg.KubecostDiscoverClusters {
		clusters.WithDiscovery(clustermap.NewDiscovery(client.ListClusters, 10*time.Minute))
	}
	return clusters
}

// startDiscovery has a scope that learns the cost backend's clusters read them in the background.
func startDiscovery(ctx context.Context, scope exporter.Scope) {
	if clusters, ok := scope.(*clustermap.Map); ok {
		clusters.StartDiscovery(ctx)
	}
}

// newOpenCostClient creates the OpenCost client, timing its requests when metrics are on.
func newOpenCostClient(cfg *config.Config, metrics *telemetry.Metrics, logger *log.Logger) *opencost.Client {
	var opts []opencost.ClientOption
	if cfg.CostProvider == config.ProviderKubecost {
		opts = append(opts, opencost.WithKubecost(cfg.KubecostClusterID))
		opts = append(opts, opencost.WithSharedCosts(cfg.KubecostShareTenancyCosts, cfg.KubecostShareNamespaces))
		opts = append(opts, opencost.WithExternalCosts(cfg.KubecostExternalCosts))
		opts = append(opts, opencost.WithCloudCostURL(cfg.KubecostCloudCostURL))
		if name, value := cfg.APIKeyHeader(); name != "" {
			opts = append(opts, opencost.WithHeader(name, value))
		}
	}
	if cfg.UnmanagedGroupLabels != "" {
		opts = append(opts, opencost.WithPodGroupLabels(strings.Split(cfg.UnmanagedGroupLabels, ",")))
	}
	if metrics != nil {
		// Validate has checked the URL.
		base, _ := url.Parse(cfg.OpenCost.BaseURL)
		opts = append(opts, opencost.WithTransport(metrics.InstrumentRoundTripper(base.Path, http.DefaultTransport)))
	}
	return opencost.NewClient(cfg.OpenCost.BaseURL, cfg.OpenCost.Timeout, openCostLogger(cfg, logger), opts...)
}

// openCostLogger is the logger the OpenCost client writes to: none unless LOG_LEVEL is debug, as it
// logs every request URL and response body.
func openCostLogger(cfg *config.Config, logger *log.Logger) *log.Logger {
	if !cfg.Debug() {
		return nil
	}
	return logger
}

// metricsServer serves handler on port. Scrapes are small and quick, so the timeouts are short.
func metricsServer(port int, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              fmt.Sprintf(":%d", port),
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
}

// serveUntilSignal serves every server until SIGINT or SIGTERM, then stops background work and shuts
// the servers down gracefully.
func serveUntilSignal(logger *log.Logger, servers []*http.Server, stopBackground func()) {
	for _, srv := range servers {
		go func() {
			logger.Printf("HTTP server starting on %s", srv.Addr)
			if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				logger.Fatalf("Server error: %v", err)
			}
		}()
	}

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)
	<-sigChan
	logger.Println("Shutdown signal received")

	stopBackground()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, srv := range servers {
		if err := srv.Shutdown(ctx); err != nil {
			logger.Printf("Server shutdown error: %v", err)
		}
	}
	logger.Println("Server stopped")
}
