package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/go-chi/render"

	"github.com/OctopusDeploy/cost-intelligence-argocd/pkg/cloudcost"
	"github.com/OctopusDeploy/cost-intelligence-argocd/pkg/exporter"
	"github.com/OctopusDeploy/cost-intelligence-argocd/pkg/history"
	"github.com/OctopusDeploy/cost-intelligence-argocd/pkg/hook"
	"github.com/OctopusDeploy/cost-intelligence-argocd/pkg/models"
	"github.com/OctopusDeploy/cost-intelligence-argocd/pkg/opencost"
	"github.com/OctopusDeploy/cost-intelligence-argocd/pkg/rightsizing"
	"github.com/OctopusDeploy/cost-intelligence-argocd/pkg/storage"
	"github.com/OctopusDeploy/cost-intelligence-argocd/pkg/telemetry"
	"github.com/OctopusDeploy/cost-intelligence-argocd/pkg/validation"
)

const (
	// maxConcurrentSyncs caps the number of background goroutines that may be
	// processing a sync notification at any given time. Each goroutine sleeps
	// 5 s then makes up to 3 OpenCost calls and 1 DB write, so a burst of
	// uncapped requests would exhaust the connection pool.
	maxConcurrentSyncs = 20

	// maxBodyBytes limits the webhook request body to prevent memory exhaustion
	// from oversized payloads. The actual notification JSON is well under 1 KB.
	maxBodyBytes = 64 * 1024 // 64 KB

	// maxQueryDays caps the ?days= parameter on query endpoints to prevent
	// full-table-scan queries on cost_actuals.
	maxQueryDays = 365

	// maxCloudEstimateBytes limits the Infracost/Terracost JSON body size.
	// Infracost output for large Terraform projects can reach a few MB.
	maxCloudEstimateBytes = 10 * 1024 * 1024 // 10 MB

	// validCloudSources is the set of accepted ?source= values for the cloud-estimate endpoint.
	// Adding a new tool (e.g. terracost) here is the only server-side change needed for a new source.
	validCloudSources = "infracost"

	// anomaly detection constants
	anomalyHistoryLimit     = 31  // fetch up to 31 records; index 0 is current, [1:] is history
	anomalyMinRecords       = 3   // minimum historical records before anomaly detection activates
	anomalyWarningThreshold = 0.3 // >30% above rolling average → warning
	anomalyAlertThreshold   = 1.0 // >100% above rolling average → alert
)

type CostAPIServer struct {
	router      chi.Router
	syncHook    *hook.SyncHook
	costStorage storage.CostStorage
	opencostCli *opencost.Client
	logger      *log.Logger
	syncSem     chan struct{}

	// clusterScope finds the Application a caller must be allowed to get to see cluster-wide cost
	// data. Nil, or no Application found, turns cluster-wide endpoints off.
	clusterScope ClusterScope

	// unmeasuredApp is an Application a sync notification is never measured for: the chart's access
	// Application, which deploys nothing. Nil measures every one.
	unmeasuredApp *models.AppRef

	// webhookSecret is the bearer token POST /on-sync requires. Empty refuses every webhook.
	webhookSecret string

	// vpaLister reads VerticalPodAutoscalers for rightsizing. Nil turns rightsizing off.
	vpaLister rightsizing.Lister

	// applications lists the Argo CD Applications, to leave those on other clusters out of the waste
	// ranking. Nil ranks every stored application.
	applications exporter.ApplicationLister

	// metrics records the API's own metrics. Nil records nothing.
	metrics *telemetry.Metrics
	// scope says which cluster of the cost backend an Application is measured in. Default: this one only.
	scope exporter.Scope
	// clusters are the clusters the cluster-wide pages can show, the first being this one. Empty when
	// the cost backend measures only this one.
	clusters []ClusterChoice
	// discovered returns the cluster names the cost backend reports, when it is asked. Nil without discovery.
	discovered func() []string
	// discoveryRead says whether the names were read at least once. Nil means there is nothing to wait for.
	discoveryRead func() bool
	// measured lists the other clusters whose Applications are measured, for the UI.
	measured []MeasuredCluster
	// weeklyOnly has the UI aggregate long ranges by week, never by month.
	weeklyOnly bool
}

// Option configures a CostAPIServer.
type Option func(*CostAPIServer)

// WithWebhookSecret sets the bearer token Argo CD Notifications must send to POST /on-sync.
// Without it the webhook refuses every request.
func WithWebhookSecret(secret string) Option {
	return func(s *CostAPIServer) { s.webhookSecret = secret }
}

// ClusterScope finds the Application that gates cluster-wide cost data.
type ClusterScope interface {
	// App returns the gate Application, or nil when there is none.
	App(ctx context.Context) *models.AppRef
}

// FixedClusterScope is a gate Application chosen by configuration.
type FixedClusterScope models.AppRef

// App returns the configured Application.
func (f FixedClusterScope) App(context.Context) *models.AppRef {
	app := models.AppRef(f)
	return &app
}

// WithClusterScopeApp makes cluster-wide endpoints available to callers whose requests name app,
// which Argo CD's proxy only forwards for users allowed to get it.
func WithClusterScopeApp(app models.AppRef) Option {
	return WithClusterScope(FixedClusterScope(app))
}

// WithClusterScope gates cluster-wide endpoints by the Application scope finds, when it finds one.
func WithClusterScope(scope ClusterScope) Option {
	return func(s *CostAPIServer) { s.clusterScope = scope }
}

// clusterScopeApp returns the gate Application, or nil when cluster-wide data is off.
func (s *CostAPIServer) clusterScopeApp(ctx context.Context) *models.AppRef {
	if s.clusterScope == nil {
		return nil
	}
	return s.clusterScope.App(ctx)
}

// WithUnmeasuredApp answers sync notifications for app without measuring anything.
func WithUnmeasuredApp(app models.AppRef) Option {
	return func(s *CostAPIServer) { s.unmeasuredApp = &app }
}

// WithMetrics records HTTP requests, sync webhooks and measurements on m.
// MeasuredCluster is a cluster other than this one whose Applications are measured, as Argo CD names it.
type MeasuredCluster struct {
	Server string `json:"server,omitempty"`
	Name   string `json:"name,omitempty"`
}

// ClusterChoice is a cluster the cluster-wide pages can show, by its name in the cost backend.
type ClusterChoice struct {
	ID    string `json:"id"`
	Local bool   `json:"local,omitempty"`
}

// WithClusters lists the clusters the cluster-wide pages can show; the first is the one this service
// runs in. With fewer than two there is nothing to choose.
func WithClusters(clusters []ClusterChoice) Option {
	return func(s *CostAPIServer) { s.clusters = clusters }
}

// WithDiscoveredClusters adds the clusters the cost backend reports to those the cluster-wide pages can
// show, and tells the UI they are measured (an Argo CD cluster named like one is).
func WithDiscoveredClusters(names func() []string) Option {
	return func(s *CostAPIServer) { s.discovered = names }
}

// WithDiscoveryRead tells the service whether the cluster names the cost backend reports were read at
// least once. Until then /config marks its cluster list as pending, so the UI does not take a cluster
// missing from it for one that does not exist.
func WithDiscoveryRead(read func() bool) Option {
	return func(s *CostAPIServer) { s.discoveryRead = read }
}

// choices are the clusters the cluster-wide pages can show: those listed, then those discovered.
func (s *CostAPIServer) choices() []ClusterChoice {
	if len(s.clusters) == 0 || s.discovered == nil {
		return s.clusters
	}
	have := map[string]bool{}
	choices := append([]ClusterChoice(nil), s.clusters...)
	for _, c := range choices {
		have[c.ID] = true
	}
	for _, id := range s.discovered() {
		if !have[id] {
			have[id] = true
			choices = append(choices, ClusterChoice{ID: id})
		}
	}
	return choices
}

// ClusterUnavailableCode is the code of the answer to a request naming a cluster the service does not list.
const ClusterUnavailableCode = "cluster_unavailable"

// selectCluster has a cluster-wide request read the cluster named by ?cluster=, one of s.clusters.
// Without a list, or without the parameter, the request reads this cluster, as before.
func (s *CostAPIServer) selectCluster(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("cluster")
		choices := s.choices()
		if id == "" || len(choices) == 0 {
			next.ServeHTTP(w, r)
			return
		}
		for _, c := range choices {
			if c.ID == id {
				next.ServeHTTP(w, r.WithContext(opencost.WithCluster(r.Context(), id)))
				return
			}
		}
		// Never read: the name reaches the cost backend only once it is one of the listed. The code lets
		// the page explain that the cluster is not available right now (the service reads the backend's
		// cluster names at start and every ten minutes, so a recorded cluster can be missing from them).
		render.Status(r, http.StatusBadRequest)
		render.JSON(w, r, map[string]string{"error": "unknown cluster", "code": ClusterUnavailableCode})
	})
}

// requestCluster is the cluster ?cluster= named on a cluster-wide request, by its id in the cost
// backend; empty when the request names none, and it then reads the namespaces of every cluster.
func (s *CostAPIServer) requestCluster(ctx context.Context) string {
	return opencost.ClusterIn(ctx)
}

// WithScope says which cluster of the cost backend each Application is measured in.
func WithScope(scope exporter.Scope) Option {
	return func(s *CostAPIServer) { s.scope = scope }
}

// WithMeasuredClusters lists the other clusters whose Applications are measured, so the UI shows their
// cost instead of saying they deploy elsewhere.
func WithMeasuredClusters(clusters []MeasuredCluster) Option {
	return func(s *CostAPIServer) { s.measured = clusters }
}

// WithWeeklyAggregates tells the UI to draw long ranges as weekly bars, never monthly ones, as the
// history of a backend that keeps only a couple of weeks is too short for months.
func WithWeeklyAggregates() Option {
	return func(s *CostAPIServer) { s.weeklyOnly = true }
}

func WithMetrics(m *telemetry.Metrics) Option {
	return func(s *CostAPIServer) { s.metrics = m }
}

// WithVPALister reads VerticalPodAutoscaler recommendations for /rightsizing through lister.
func WithVPALister(lister rightsizing.Lister) Option {
	return func(s *CostAPIServer) { s.vpaLister = lister }
}

// WithApplications lists the Argo CD Applications through lister, so the waste ranking leaves out
// those deploying to another cluster or deleted from Argo CD.
func WithApplications(lister exporter.ApplicationLister) Option {
	return func(s *CostAPIServer) { s.applications = lister }
}

func NewCostAPIServer(
	syncHook *hook.SyncHook,
	costStorage storage.CostStorage,
	opencostCli *opencost.Client,
	logger *log.Logger,
	opts ...Option,
) *CostAPIServer {
	s := &CostAPIServer{
		router:      chi.NewRouter(),
		syncHook:    syncHook,
		costStorage: costStorage,
		opencostCli: opencostCli,
		logger:      logger,
		syncSem:     make(chan struct{}, maxConcurrentSyncs),
		scope:       exporter.LocalOnly{},
	}
	for _, opt := range opts {
		opt(s)
	}

	s.setupRoutes()
	return s
}

func (s *CostAPIServer) setupRoutes() {
	s.router.Use(s.metrics.HTTPMiddleware)
	s.router.Use(middleware.Logger)
	s.router.Use(middleware.Recoverer)
	s.router.Use(middleware.RequestID)

	// Health check endpoints — no auth so liveness/readiness probes always work.
	s.router.Get("/health", s.handleHealth)
	s.router.Get("/ready", s.handleReady)

	// The empty chart of the access Application, fetched by Argo CD's repo server. Public: it holds
	// nothing but its own name.
	s.router.Get("/charts/index.yaml", handleAccessChartIndex)
	s.router.Get("/charts/"+accessChartFile, handleAccessChart)

	s.router.Route("/api/cost-analysis", func(r chi.Router) {
		// Webhook from Argo CD's notifications controller. It does not pass through the extension
		// proxy, so it is authenticated by the shared WEBHOOK_SECRET instead; see auth.go.
		r.With(s.requireWebhookToken).Post("/on-sync", s.handleOnSync)

		// Every other endpoint is called through Argo CD's extension proxy, which has already
		// checked that the caller may get the Application named in Argocd-Application-Name.
		// Each group below decides what that Application entitles the caller to; see auth.go.
		r.Group(func(r chi.Router) {
			r.Use(requireCaller)
			r.Get("/config", s.handleGetConfig)
			r.Get("/data-quality", s.handleGetDataQuality)
		})

		r.Group(func(r chi.Router) {
			r.Use(s.requireClusterScope)
			r.Use(s.selectCluster)
			r.Get("/namespaces", s.handleListNamespaces)
			r.Get("/namespace/{namespace}/summary", s.handleGetNamespaceSummary)
			r.Get("/namespace/{ns}/apps", s.handleGetNamespaceApps)
			r.Get("/namespace/{ns}/orphaned-pods", s.handleGetOrphanedPods)
			r.Get("/chargeback", s.handleGetChargeback)
			r.Get("/chargeback/labels", s.handleGetChargebackLabels)
			r.Get("/cluster/overhead", s.handleGetClusterOverhead)
			r.Get("/waste", s.handleGetWaste)
		})

		r.Route("/{appName}", func(r chi.Router) {
			r.Use(requireApp)
			r.Get("/actual", appScoped(s.handleGetActualCost))
			r.Post("/cloud-estimate", appScoped(s.handlePostCloudEstimate))
			r.Post("/change-cost", appScoped(s.handlePostChangeCost))
			r.Get("/trend", appScoped(s.handleGetCostTrend))
			r.Get("/daily", appScoped(s.handleGetDailyCosts))
			r.Get("/month", appScoped(s.handleGetMonth))
			r.Get("/orphaned-pods", appScoped(s.handleGetAppOrphanedPods))
			r.Get("/rightsizing", appScoped(s.handleGetRightsizing))
		})
	})
}

func (s *CostAPIServer) handleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	render.JSON(w, r, map[string]string{
		"status": "ok",
	})
}

func (s *CostAPIServer) handleReady(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	render.JSON(w, r, map[string]string{
		"status": "ready",
	})
}

// POST /api/cost-analysis/on-sync
// Webhook endpoint called after Argo CD application sync
func (s *CostAPIServer) handleOnSync(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)

	var notification models.SyncNotification
	if err := json.NewDecoder(r.Body).Decode(&notification); err != nil {
		s.logger.Printf("Failed to decode sync notification: %v\n", err)
		s.metrics.ObserveWebhook(telemetry.WebhookInvalid)
		render.Status(r, http.StatusBadRequest)
		render.JSON(w, r, map[string]string{"error": "invalid request body"})
		return
	}

	// Reject a notification that could never be read back here, where the notifications
	// controller logs the error, rather than in the background.
	if err := hook.ValidateNotification(&notification); err != nil {
		s.logger.Printf("Rejected sync notification %+v: %v\n", notification, err)
		s.metrics.ObserveWebhook(telemetry.WebhookInvalid)
		render.Status(r, http.StatusBadRequest)
		render.JSON(w, r, map[string]string{"error": err.Error()})
		return
	}

	// OpenCost measures only this cluster, so an application deploying elsewhere has nothing to
	// measure here, nor does a retry of its earlier sync here. Answered before the pool, as nothing runs
	// in the background. Not while the backend's clusters are unread: the application may deploy to one
	// of them, so the hook waits for the first read and decides.
	if !s.syncHook.DeploysHere(&notification) && s.syncHook.ClustersRead() {
		s.syncHook.OnRemoteSync(models.AppRef{Namespace: notification.ApplicationNamespace, Name: notification.ApplicationName})
		s.logger.Printf("Not measuring sync notification for %s/%s: the application deploys to another cluster (server %q, name %q)\n",
			notification.ApplicationNamespace, notification.ApplicationName, notification.DestinationServer, notification.DestinationName)
		s.metrics.ObserveWebhook(telemetry.WebhookRemote)
		render.Status(r, http.StatusOK)
		render.JSON(w, r, map[string]string{"message": "not measured: the application deploys to another cluster"})
		return
	}

	// The access Application deploys nothing; measuring it would record the service's own namespace
	// under its name.
	if s.unmeasuredApp != nil && *s.unmeasuredApp == (models.AppRef{Namespace: notification.ApplicationNamespace, Name: notification.ApplicationName}) {
		s.logger.Printf("Not measuring sync notification for %s: it is the access Application, which deploys nothing\n", s.unmeasuredApp)
		s.metrics.ObserveWebhook(telemetry.WebhookIgnored)
		render.Status(r, http.StatusOK)
		render.JSON(w, r, map[string]string{"message": "not measured: the access Application deploys nothing"})
		return
	}

	// Reject the request if the goroutine pool is full rather than queuing
	// unbounded work that would exhaust DB connections and OpenCost sockets.
	select {
	case s.syncSem <- struct{}{}:
	default:
		s.metrics.ObserveWebhook(telemetry.WebhookOverloaded)
		render.Status(r, http.StatusTooManyRequests)
		render.JSON(w, r, map[string]string{"error": "too many concurrent syncs, try again later"})
		return
	}

	s.logger.Printf("Received sync notification: %+v\n", notification)
	s.metrics.ObserveWebhook(telemetry.WebhookAccepted)
	ctx := context.WithoutCancel(r.Context())
	go func() {
		defer func() { <-s.syncSem }()
		defer func() {
			if rec := recover(); rec != nil {
				s.logger.Printf("PANIC in sync goroutine for app=%s: %v\n", notification.ApplicationName, rec)
			}
		}()
		start := time.Now()
		err := s.syncHook.OnApplicationSync(ctx, &notification)
		result := hook.MeasurementResult(err)
		if result == telemetry.MeasurementError {
			// No data is expected for a namespace the sync created; the hook has logged it.
			s.logger.Printf("Error processing sync notification for app=%s: %v\n", notification.ApplicationName, err)
		}
		s.metrics.ObserveMeasurement(result, time.Since(start))
	}()

	render.Status(r, http.StatusAccepted)
	render.JSON(w, r, map[string]string{"message": "sync notification accepted for processing"})
}

// GET /api/cost-analysis/{appName}/actual
// Returns the latest actual cost for an application, with anomaly detection.
func (s *CostAPIServer) handleGetActualCost(w http.ResponseWriter, r *http.Request, app models.AppRef) {
	ctx := r.Context()
	latest, err := s.costStorage.GetLatestActual(ctx, app)
	if err != nil {
		s.logger.Printf("Error retrieving actual cost for %s: %v\n", app, err)
		render.Status(r, http.StatusNotFound)
		render.JSON(w, r, map[string]string{
			"error": "no cost data found for application " + app.String(),
		})
		return
	}
	actual := latest.ForApplication()

	recent, err := s.costStorage.GetRecentActuals(ctx, app, anomalyHistoryLimit)
	if err != nil {
		s.logger.Printf("Error retrieving recent actuals for anomaly detection (%s): %v\n", app, err)
		// Non-fatal: serve the actual without anomaly data rather than failing the request.
	} else {
		// Skip index 0 — it is the same record as actual (most recent, DESC order).
		history := recent
		if len(history) > 0 && history[0].ID == actual.ID {
			history = history[1:]
		}
		actual.Anomaly = computeAnomaly(actual.TotalMonthlyCost, comparableHistory(history, actual.Scope))
	}

	// Attach the latest cloud estimate if one exists — non-fatal if missing.
	cloudEst, err := s.costStorage.GetCloudEstimate(ctx, app)
	if err != nil {
		s.logger.Printf("Error retrieving cloud estimate for %s: %v\n", app, err)
	} else {
		actual.CloudEstimate = cloudEst
	}

	w.Header().Set("Content-Type", "application/json")
	render.JSON(w, r, actual)
}

// POST /api/cost-analysis/{appName}/cloud-estimate?source=infracost
// Accepts the raw JSON output from `infracost breakdown --format json` (or future tools)
// and stores a normalised cloud service cost estimate keyed by the application's namespace and name.
func (s *CostAPIServer) handlePostCloudEstimate(w http.ResponseWriter, r *http.Request, app models.AppRef) {
	source := r.URL.Query().Get("source")
	if source == "" {
		source = "infracost"
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxCloudEstimateBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		render.Status(r, http.StatusBadRequest)
		render.JSON(w, r, map[string]string{"error": "failed to read request body"})
		return
	}

	var estimate *models.CloudServiceEstimate
	switch source {
	case "infracost":
		estimate, err = cloudcost.ParseInfracost(body)
		if err != nil {
			render.Status(r, http.StatusBadRequest)
			render.JSON(w, r, map[string]string{"error": "invalid infracost JSON: " + err.Error()})
			return
		}
	default:
		render.Status(r, http.StatusBadRequest)
		render.JSON(w, r, map[string]string{"error": "unsupported source: " + source + " (supported: " + validCloudSources + ")"})
		return
	}

	if err := s.costStorage.SaveCloudEstimate(r.Context(), app, estimate); err != nil {
		s.logger.Printf("Error saving cloud estimate for %s: %v\n", app, err)
		render.Status(r, http.StatusInternalServerError)
		render.JSON(w, r, map[string]string{"error": "failed to save cloud estimate"})
		return
	}

	s.logger.Printf("Cloud estimate saved for app=%s source=%s total=$%.2f resources=%d\n",
		app, source, estimate.TotalMonthlyCost, len(estimate.Resources))

	render.JSON(w, r, estimate)
}

// comparableHistory returns the earlier records measured the same way as the current one, as the
// application sees them: an application's own cost is never compared with its namespace's.
func comparableHistory(history []models.CostActual, scope string) []models.CostActual {
	same := make([]models.CostActual, 0, len(history))
	for _, record := range history {
		if view := record.ForApplication(); view.Scope == scope {
			same = append(same, view)
		}
	}
	return same
}

// computeAnomaly returns a CostAnomaly when the current cost deviates significantly
// from the rolling average of historical records. Returns nil when there are
// insufficient records or no anomaly is detected.
func computeAnomaly(current float64, history []models.CostActual) *models.CostAnomaly {
	if len(history) < anomalyMinRecords {
		return nil
	}

	var sum float64
	for _, h := range history {
		sum += h.TotalMonthlyCost
	}
	avg := sum / float64(len(history))

	if avg <= 0 {
		return nil
	}

	score := (current - avg) / avg
	if score <= anomalyWarningThreshold {
		return nil
	}

	severity := "warning"
	if score > anomalyAlertThreshold {
		severity = "alert"
	}

	pct := math.Round(score * 100)
	return &models.CostAnomaly{
		Severity:    severity,
		Score:       score,
		RollingAvg:  avg,
		RecordCount: len(history),
		Message:     fmt.Sprintf("Cost is %.0f%% above the %d-record average ($%.2f/mo)", pct, len(history), avg),
	}
}

// GET /api/cost-analysis/{appName}/trend?days=30
// Returns cost trend data for an application over time
func (s *CostAPIServer) handleGetCostTrend(w http.ResponseWriter, r *http.Request, app models.AppRef) {
	daysStr := r.URL.Query().Get("days")

	days := 30
	if daysStr != "" {
		if d, err := strconv.Atoi(daysStr); err == nil && d > 0 {
			days = d
		}
	}
	if days > maxQueryDays {
		render.Status(r, http.StatusBadRequest)
		render.JSON(w, r, map[string]string{"error": "days exceeds maximum of " + strconv.Itoa(maxQueryDays)})
		return
	}

	ctx := r.Context()
	records, err := s.syncHook.GetCostTrend(ctx, app, days)
	if err != nil {
		s.logger.Printf("Error retrieving cost trend for %s: %v\n", app, err)
		render.Status(r, http.StatusInternalServerError)
		render.JSON(w, r, map[string]string{"error": "failed to retrieve cost trend"})
		return
	}
	trend := make([]models.CostActual, 0, len(records))
	for _, record := range records {
		trend = append(trend, record.ForApplication())
	}

	// Calculate statistics
	var totalCost float64
	var avgCost float64
	var maxCost float64
	var minCost float64

	for i, actual := range trend {
		totalCost += actual.TotalMonthlyCost
		if actual.TotalMonthlyCost > maxCost {
			maxCost = actual.TotalMonthlyCost
		}
		if i == 0 || actual.TotalMonthlyCost < minCost {
			minCost = actual.TotalMonthlyCost
		}
	}

	if len(trend) > 0 {
		avgCost = totalCost / float64(len(trend))
	}

	response := map[string]any{
		"applicationName": app.Name,
		"trend":           trend,
		"statistics": map[string]float64{
			"average": avgCost,
			"maximum": maxCost,
			"minimum": minCost,
			"total":   totalCost,
		},
		"count": len(trend),
		"days":  days,
	}

	w.Header().Set("Content-Type", "application/json")
	render.JSON(w, r, response)
}

// GET /api/cost-analysis/namespace/{namespace}/summary?days=30
// Returns the average daily cost of a deployment namespace
func (s *CostAPIServer) handleGetNamespaceSummary(w http.ResponseWriter, r *http.Request) {
	namespace := chi.URLParam(r, "namespace")
	if !validation.IsValidNamespace(namespace) {
		render.Status(r, http.StatusBadRequest)
		render.JSON(w, r, map[string]string{"error": "invalid namespace: " + namespace})
		return
	}
	daysStr := r.URL.Query().Get("days")

	days := 30
	if daysStr != "" {
		if d, err := strconv.Atoi(daysStr); err == nil && d > 0 {
			days = d
		}
	}
	if days > maxQueryDays {
		render.Status(r, http.StatusBadRequest)
		render.JSON(w, r, map[string]string{"error": "days exceeds maximum of " + strconv.Itoa(maxQueryDays)})
		return
	}

	ctx := r.Context()
	avgCost, err := s.costStorage.GetNamespaceCostSummary(ctx, s.requestCluster(ctx), namespace, days)
	if err != nil {
		s.logger.Printf("Error retrieving namespace summary for %s: %v\n", namespace, err)
		render.Status(r, http.StatusInternalServerError)
		render.JSON(w, r, map[string]string{"error": "failed to retrieve namespace summary"})
		return
	}

	response := map[string]any{
		"namespace":   namespace,
		"averageCost": avgCost,
		"days":        days,
	}

	w.Header().Set("Content-Type", "application/json")
	render.JSON(w, r, response)
}

// appTarget returns where app's costs are measured, from its latest stored record: the namespace it
// deploys to and, when they were recorded, the resources it manages there (nil otherwise, meaning the
// whole namespace). Both always come from the record, never the caller, so an app-scoped request can
// only reach its own application's namespace. On failure it writes the response and returns false.
func (s *CostAPIServer) appTarget(w http.ResponseWriter, r *http.Request, app models.AppRef) (string, models.ManagedResources, bool) {
	latest, err := s.costStorage.GetLatestActual(r.Context(), app)
	if err != nil {
		render.Status(r, http.StatusNotFound)
		render.JSON(w, r, map[string]string{"error": "no cost data found for application " + app.String()})
		return "", nil, false
	}

	namespace := latest.DeploymentNamespace
	if namespace == "" {
		render.Status(r, http.StatusBadRequest)
		render.JSON(w, r, map[string]string{"error": "namespace could not be determined — trigger a sync first"})
		return "", nil, false
	}

	if !validation.IsValidNamespace(namespace) {
		render.Status(r, http.StatusBadRequest)
		render.JSON(w, r, map[string]string{"error": "invalid namespace: " + namespace})
		return "", nil, false
	}

	return namespace, latest.MeasuredResources(), true
}

// GET /api/cost-analysis/{appName}/daily?days=30
// GET /api/cost-analysis/{appName}/daily?from=2026-09-01&to=2026-09-30
// Returns a day-by-day cost time series for the application: its own controllers when the latest
// sync recorded them, its whole deployment namespace otherwise. The series covers the last ?days=
// days, today included, or the UTC days ?from= through ?to=, both included. Days the history
// recorder has stored come from storage; OpenCost is asked only for the days after them.
func (s *CostAPIServer) handleGetDailyCosts(w http.ResponseWriter, r *http.Request, app models.AppRef) {
	from, to, days, rangeErr := dailyRange(r.URL.Query(), time.Now())
	if rangeErr != "" {
		render.Status(r, http.StatusBadRequest)
		render.JSON(w, r, map[string]string{"error": rangeErr})
		return
	}

	namespace, resources, ok := s.appTarget(w, r, app)
	if !ok {
		return
	}

	ctx, _, measurable := s.placement(r.Context(), app)
	sole, peers, known := s.neighbours(r.Context(), app, namespace)
	ctx = opencost.WithNeighbours(ctx, opencost.Neighbours{Sole: sole, Peers: peers, Unknown: !known})
	target := history.Target{App: app, Namespace: namespace, Resources: resources}
	dailyCosts, err := history.Daily(ctx, s.costStorage, s.liveSource(measurable), target, from, to)
	if err != nil {
		s.logger.Printf("Error retrieving daily costs for %s (namespace %s): %v\n", app, namespace, err)
		render.Status(r, http.StatusInternalServerError)
		render.JSON(w, r, map[string]string{"error": "failed to retrieve daily costs"})
		return
	}

	body := map[string]any{
		"applicationName": app.Name,
		"namespace":       namespace,
		"scope":           models.ScopeOf(resources),
		"days":            days,
		"dailyCosts":      dailyCosts,
	}
	if s.weeklyOnly {
		body["maxGranularity"] = "week"
	}
	w.Header().Set("Content-Type", "application/json")
	render.JSON(w, r, body)
}

// GET /api/cost-analysis/{appName}/month
// Returns what the application has cost so far this calendar month (UTC) and what the month will
// cost at the run rate of its last complete days, the figure AWS bills at month end. Both come from
// the daily history, so pods that no longer exist count. Without any history the answer is
// available: false.
func (s *CostAPIServer) handleGetMonth(w http.ResponseWriter, r *http.Request, app models.AppRef) {
	namespace, resources, ok := s.appTarget(w, r, app)
	if !ok {
		return
	}

	now := time.Now()
	ctx, _, measurable := s.placement(r.Context(), app)
	sole, peers, known := s.neighbours(r.Context(), app, namespace)
	ctx = opencost.WithNeighbours(ctx, opencost.Neighbours{Sole: sole, Peers: peers, Unknown: !known})
	target := history.Target{App: app, Namespace: namespace, Resources: resources}
	dailyCosts, err := history.Daily(ctx, s.costStorage, s.liveSource(measurable), target, history.MonthFrom(now), now)
	if err != nil {
		s.logger.Printf("Error retrieving month cost for %s (namespace %s): %v\n", app, namespace, err)
		render.Status(r, http.StatusInternalServerError)
		render.JSON(w, r, map[string]string{"error": "failed to retrieve month cost"})
		return
	}

	body := map[string]any{
		"applicationName": app.Name,
		"namespace":       namespace,
		"scope":           models.ScopeOf(resources),
		"available":       false,
	}
	if month, ok := history.SummariseMonth(dailyCosts, now); ok {
		body["available"] = true
		body["month"] = month
	}
	w.Header().Set("Content-Type", "application/json")
	render.JSON(w, r, body)
}

// dailyRange reads the UTC days a /daily request asks for, both included: ?from= through ?to=
// (YYYY-MM-DD) when given, the last ?days= days up to today otherwise. It returns the number of days
// covered, or a message saying why the request is invalid.
func dailyRange(query url.Values, now time.Time) (from, to time.Time, days int, errMsg string) {
	today := now.UTC().Truncate(24 * time.Hour)
	fromStr, toStr := query.Get("from"), query.Get("to")
	if fromStr == "" && toStr == "" {
		days = 30
		if d, err := strconv.Atoi(query.Get("days")); err == nil && d > 0 {
			days = d
		}
		if days > maxQueryDays {
			return from, to, 0, "days exceeds maximum of " + strconv.Itoa(maxQueryDays)
		}
		return today.AddDate(0, 0, -(days - 1)), today, days, ""
	}

	if fromStr == "" || toStr == "" {
		return from, to, 0, "from and to must be given together"
	}
	from, errFrom := time.Parse(time.DateOnly, fromStr)
	to, errTo := time.Parse(time.DateOnly, toStr)
	if errFrom != nil || errTo != nil {
		return from, to, 0, "from and to must be dates in the form YYYY-MM-DD"
	}
	if to.Before(from) {
		return from, to, 0, "from must not be after to"
	}
	if from.After(today) {
		return from, to, 0, "from must not be in the future"
	}
	days = int(to.Sub(from).Hours()/24) + 1
	if days > maxQueryDays {
		return from, to, 0, "the range exceeds the maximum of " + strconv.Itoa(maxQueryDays) + " days"
	}
	return from, to, days, ""
}

// GET /api/cost-analysis/namespaces
// Returns one row per distinct deployment namespace with aggregate cost and app count.
func (s *CostAPIServer) handleListNamespaces(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	namespaces, err := s.costStorage.ListNamespaces(ctx)
	if err != nil {
		s.logger.Printf("Error listing namespaces: %v\n", err)
		render.Status(r, http.StatusInternalServerError)
		render.JSON(w, r, map[string]string{"error": "failed to list namespaces"})
		return
	}

	s.nameClusters(ctx, namespaces)

	w.Header().Set("Content-Type", "application/json")
	render.JSON(w, r, map[string]any{"namespaces": namespaces})
}

// nameClusters sets, on each namespace, the clusters it runs on, so the page can filter namespaces by
// cluster: the cluster its cost was measured in when stored, else (records from before it was stored)
// those the live Applications deploying there run on. The latter does nothing when the backend
// measures a single cluster or the Applications can't be listed.
func (s *CostAPIServer) nameClusters(ctx context.Context, namespaces []models.NamespaceSummary) {
	for i := range namespaces {
		if namespaces[i].Cluster != "" {
			namespaces[i].Clusters = []string{namespaces[i].Cluster}
		}
	}
	choices := s.choices()
	if s.applications == nil || len(choices) < 2 {
		return
	}
	apps, err := s.applications.List(ctx)
	if err != nil {
		s.logger.Printf("Error listing Argo CD Applications to name the clusters of namespaces: %v\n", err)
		return
	}
	local := s.localClusterID()
	byNamespace := map[string]map[string]bool{}
	for _, a := range apps {
		id, ok := s.scope.ClusterFor(a.Destination)
		if !ok || a.Destination.Namespace == "" {
			continue
		}
		if id == "" {
			id = local
		}
		if id == "" {
			continue
		}
		if byNamespace[a.Destination.Namespace] == nil {
			byNamespace[a.Destination.Namespace] = map[string]bool{}
		}
		byNamespace[a.Destination.Namespace][id] = true
	}
	for i := range namespaces {
		if namespaces[i].Cluster != "" {
			continue
		}
		for id := range byNamespace[namespaces[i].Namespace] {
			namespaces[i].Clusters = append(namespaces[i].Clusters, id)
		}
		sort.Strings(namespaces[i].Clusters)
	}
}

// GET /api/cost-analysis/namespace/{ns}/apps
// Returns the latest cost record for each application in the given deployment namespace.
func (s *CostAPIServer) handleGetNamespaceApps(w http.ResponseWriter, r *http.Request) {
	ns := chi.URLParam(r, "ns")
	ctx := r.Context()

	apps, err := s.costStorage.GetLatestActualsForNamespace(ctx, s.requestCluster(ctx), ns)
	if err != nil {
		s.logger.Printf("Error retrieving apps for namespace %s: %v\n", ns, err)
		render.Status(r, http.StatusInternalServerError)
		render.JSON(w, r, map[string]string{"error": "failed to retrieve namespace apps"})
		return
	}

	// A cluster picked on the page leaves out the applications of the others: a namespace of the same
	// name elsewhere is not theirs. Without the live list the records are served as they are.
	if cluster := r.URL.Query().Get("cluster"); cluster != "" && s.applications != nil && len(s.choices()) > 0 {
		if live, err := s.applications.List(ctx); err != nil {
			s.logger.Printf("Error listing Argo CD Applications to filter the apps of namespace %s: %v\n", ns, err)
		} else {
			in := s.applicationsIn(live, cluster)
			kept := apps[:0:0]
			for _, a := range apps {
				if in[models.AppRef{Namespace: a.ApplicationNamespace, Name: a.ApplicationName}] {
					kept = append(kept, a)
				}
			}
			apps = kept
		}
	}

	if len(apps) == 0 {
		render.Status(r, http.StatusNotFound)
		render.JSON(w, r, map[string]string{"error": "no cost data found for namespace " + ns})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	views := make([]models.CostActual, len(apps))
	for i, a := range apps {
		views[i] = a.WithOwnedPods()
	}
	render.JSON(w, r, map[string]any{"apps": views})
}

// GET /api/cost-analysis/namespace/{ns}/orphaned-pods
// Returns pods that have allocated resources but zero CPU and RAM usage — likely evicted,
// stuck in Pending, or from completed Jobs still holding PVs or load balancers.
func (s *CostAPIServer) handleGetOrphanedPods(w http.ResponseWriter, r *http.Request) {
	ns := chi.URLParam(r, "ns")
	if !validation.IsValidNamespace(ns) {
		render.Status(r, http.StatusBadRequest)
		render.JSON(w, r, map[string]string{"error": "invalid namespace: " + ns})
		return
	}
	s.writeOrphanedPods(w, r, ns, nil, nil, false, false)
}

// GET /api/cost-analysis/{appName}/rightsizing
// Returns what the Vertical Pod Autoscaler recommends for the application's controllers, compared with
// their containers' requests and priced with OpenCost. available is false when the cluster has no VPA
// or the service may not read it. Applications whose latest record has no controllers get no
// workloads: which VPAs are theirs is not known.
func (s *CostAPIServer) handleGetRightsizing(w http.ResponseWriter, r *http.Request, app models.AppRef) {
	namespace, resources, ok := s.appTarget(w, r, app)
	if !ok {
		return
	}
	unavailable := models.Rightsizing{Workloads: []models.WorkloadRightsizing{}}
	ctx, here, _ := s.placement(r.Context(), app)
	if s.vpaLister == nil || !here { // the VPAs here are not those of an application deployed elsewhere
		render.JSON(w, r, unavailable)
		return
	}

	vpas, err := s.vpaLister.List(r.Context(), namespace)
	if errors.Is(err, rightsizing.ErrUnavailable) {
		render.JSON(w, r, unavailable)
		return
	}
	if err != nil {
		s.logger.Printf("Error listing VerticalPodAutoscalers for %s (namespace %s): %v\n", app, namespace, err)
		render.Status(r, http.StatusInternalServerError)
		render.JSON(w, r, map[string]string{"error": "failed to read VerticalPodAutoscaler recommendations"})
		return
	}

	var containers []models.ContainerAllocation
	if len(vpas) > 0 && resources != nil {
		if containers, err = s.opencostCli.GetContainerAllocations(ctx, namespace); err != nil {
			s.logger.Printf("Error retrieving container allocations for %s (namespace %s): %v\n", app, namespace, err)
			render.Status(r, http.StatusInternalServerError)
			render.JSON(w, r, map[string]string{"error": "failed to retrieve container costs"})
			return
		}
	}
	render.JSON(w, r, rightsizing.Recommend(namespace, resources, vpas, containers, time.Now()))
}

// GET /api/cost-analysis/{appName}/orphaned-pods
// Returns the application's orphaned pods: those its controllers own when the latest sync recorded
// them, every one in its deployment namespace otherwise.
func (s *CostAPIServer) handleGetAppOrphanedPods(w http.ResponseWriter, r *http.Request, app models.AppRef) {
	ns, resources, ok := s.appTarget(w, r, app)
	if !ok {
		return
	}
	ctx, _, measurable := s.placement(r.Context(), app)
	if !measurable {
		w.Header().Set("Content-Type", "application/json")
		render.JSON(w, r, map[string]any{"orphanedPods": []models.OrphanedPod{}, "totalWastedCost": 0.0})
		return
	}
	sole, peers, known := s.neighbours(r.Context(), app, ns)
	s.writeOrphanedPods(w, r.WithContext(ctx), ns, resources, peers, sole, !known)
}

// neighbours reports whether app is the only Application deploying to namespace in its cluster, which
// then owns the pods without a controller that carry an unowned pod label, and returns the resources of
// the others, which an owner label must not take pods from. When the Application list can't be read the
// neighbours are unknown (known is false) and no owner label claims a pod; without a lister, which can
// never tell, labels do claim.
func (s *CostAPIServer) neighbours(ctx context.Context, app models.AppRef, namespace string) (sole bool, peers models.ManagedResources, known bool) {
	if s.applications == nil {
		return false, nil, true
	}
	apps, err := s.applications.List(ctx)
	if err != nil {
		s.logger.Printf("Error listing Argo CD Applications to tell if %s is alone in %s: %v\n", app, namespace, err)
		return false, nil, false
	}
	for _, a := range apps {
		if a.Ref != app {
			continue
		}
		cluster, _ := s.scope.ClusterFor(a.Destination)
		only, ok := exporter.SoleApplication(apps, s.scope, cluster, namespace)
		return ok && only == app, exporter.PeerWorkloads(apps, s.scope, cluster, namespace, app), true
	}
	return false, nil, true
}

// writeOrphanedPods writes a namespace's orphaned pods, only those the resources own (by controller or
// owner label, and with sole the unowned pods too) unless they are nil. sole is whether the resources'
// application is alone in the namespace, peers the resources of the others, and peersUnknown that they
// could not be listed.
func (s *CostAPIServer) writeOrphanedPods(w http.ResponseWriter, r *http.Request, ns string, resources, peers models.ManagedResources, sole, peersUnknown bool) {
	all, err := s.opencostCli.GetOrphanedPods(r.Context(), ns)
	if err != nil {
		s.logger.Printf("Error retrieving orphaned pods for namespace %s: %v\n", ns, err)
		render.Status(r, http.StatusInternalServerError)
		render.JSON(w, r, map[string]string{"error": "failed to retrieve orphaned pods"})
		return
	}
	pods := all
	if resources != nil {
		pods = []models.OrphanedPod{}
		for _, p := range all {
			podNS := p.Namespace
			if podNS == "" {
				podNS = ns
			}
			owned := resources.OwnsPodAmong(podNS, p.ControllerKind, p.Controller, p.Name, p.Labels, peers)
			if peersUnknown {
				owned = resources.OwnsPodUnknownPeers(podNS, p.ControllerKind, p.Controller, p.Name)
			}
			if owned || sole && resources.OwnsUnownedPod(podNS, p.ControllerKind, p.Controller, p.Labels) {
				pods = append(pods, p)
			}
		}
	}

	var totalWasted float64
	for _, p := range pods {
		totalWasted += p.TotalCost
	}

	w.Header().Set("Content-Type", "application/json")
	render.JSON(w, r, map[string]any{
		"orphanedPods":    pods,
		"totalWastedCost": totalWasted,
	})
}

// GET /api/cost-analysis/chargeback?label=<key>&namespace=<ns>
// Returns per-label-value cost breakdown grouped by the given label key.
// namespace is optional; when omitted, results span all namespaces.
func (s *CostAPIServer) handleGetChargeback(w http.ResponseWriter, r *http.Request) {
	labelKey := r.URL.Query().Get("label")
	if !validation.IsValidLabelKey(labelKey) {
		render.Status(r, http.StatusBadRequest)
		render.JSON(w, r, map[string]string{"error": "missing or invalid label key"})
		return
	}

	namespace := r.URL.Query().Get("namespace")
	if namespace != "" && !validation.IsValidNamespace(namespace) {
		render.Status(r, http.StatusBadRequest)
		render.JSON(w, r, map[string]string{"error": "invalid namespace: " + namespace})
		return
	}

	entries, err := s.opencostCli.GetChargeback(r.Context(), labelKey, namespace)
	if err != nil {
		s.logger.Printf("Error retrieving chargeback for label=%s namespace=%s: %v\n", labelKey, namespace, err)
		render.Status(r, http.StatusInternalServerError)
		render.JSON(w, r, map[string]string{"error": "failed to retrieve chargeback data"})
		return
	}

	var total float64
	for _, e := range entries {
		total += e.TotalCost
	}

	w.Header().Set("Content-Type", "application/json")
	render.JSON(w, r, map[string]any{
		"labelKey":  labelKey,
		"namespace": namespace,
		"entries":   entries,
		"totalCost": total,
	})
}

// GET /api/cost-analysis/chargeback/labels?namespace=<ns>
// Returns the label keys pods carried over the chargeback window, for the label picker.
// namespace is optional; when omitted, the keys span all namespaces.
func (s *CostAPIServer) handleGetChargebackLabels(w http.ResponseWriter, r *http.Request) {
	namespace := r.URL.Query().Get("namespace")
	if namespace != "" && !validation.IsValidNamespace(namespace) {
		render.Status(r, http.StatusBadRequest)
		render.JSON(w, r, map[string]string{"error": "invalid namespace: " + namespace})
		return
	}

	keys, err := s.opencostCli.GetLabelKeys(r.Context(), namespace)
	if err != nil {
		s.logger.Printf("Error retrieving label keys for namespace=%s: %v\n", namespace, err)
		render.Status(r, http.StatusInternalServerError)
		render.JSON(w, r, map[string]string{"error": "failed to retrieve label keys"})
		return
	}

	render.JSON(w, r, map[string]any{
		"namespace": namespace,
		"labelKeys": keys,
	})
}

// GET /api/cost-analysis/cluster/overhead
// Returns the cluster control-plane fee (EKS/GKE/AKS) from OpenCost /assets.
// Returns controlPlaneCost=0 for self-managed clusters; only an OpenCost failure is an error.
func (s *CostAPIServer) handleGetClusterOverhead(w http.ResponseWriter, r *http.Request) {
	overhead, err := s.opencostCli.GetClusterOverhead(r.Context())
	if err != nil {
		s.logger.Printf("Error retrieving cluster overhead: %v\n", err)
		render.Status(r, http.StatusInternalServerError)
		render.JSON(w, r, map[string]string{"error": "failed to retrieve cluster overhead"})
		return
	}
	render.JSON(w, r, overhead)
}

// GET /api/cost-analysis/config
// Tells the UI which Application gates cluster-wide cost data, so it can send that Application
// in its proxy headers. clusterScopeApp is null when cluster-wide data is turned off.
func (s *CostAPIServer) handleGetConfig(w http.ResponseWriter, r *http.Request) {
	measured := s.measured
	if measured == nil {
		measured = []MeasuredCluster{}
	}
	// Asked before the names are taken: a read that ends after this point only makes the list newer than
	// the flag, while the other order could send an old list marked as final.
	pending := s.discoveryRead != nil && !s.discoveryRead()
	clusters := s.choices()
	if len(clusters) < 2 {
		clusters = []ClusterChoice{} // nothing to choose
	}
	known := []string{}
	if s.discovered != nil {
		known = s.discovered()
		for _, id := range known {
			measured = append(slices.Clip(measured), MeasuredCluster{Name: id})
		}
	}
	body := map[string]any{
		// The cluster names the cost backend reports, for the message about a cluster that is not measured.
		"knownClusters":   known,
		"clusterScopeApp": s.clusterScopeApp(r.Context()),
		// The clusters the cluster-wide pages can show, this one first, when there are several.
		"clusters": clusters,
		// Clusters other than this one whose Applications are measured (Kubecost with a cluster map).
		"measuredClusters": measured,
	}
	if pending {
		// Present only until the first read: the list may lack clusters that are not read yet.
		body["clustersPending"] = true
	}
	render.JSON(w, r, body)
}

// placement is where an Application's cost is measured: ctx carries its cluster for the cost backend,
// here is whether it deploys to the cluster this service runs in, the only one its VPAs and pods can
// be read from, and measurable whether the cost backend can measure it at all. An Application that
// can't be placed, because the Application list can't be read, it is not in it, or its cluster is not
// one the backend measures, is neither: a same-named namespace of the cluster this service runs in is
// not its namespace, so nothing is read live for it, and what was stored is all there is.
func (s *CostAPIServer) placement(ctx context.Context, app models.AppRef) (placed context.Context, here, measurable bool) {
	if s.applications == nil {
		return ctx, true, true
	}
	apps, err := s.applications.List(ctx)
	if err != nil {
		s.logger.Printf("Error listing Argo CD Applications to place %s: %v\n", app, err)
		return ctx, false, false
	}
	for _, a := range apps {
		if a.Ref != app {
			continue
		}
		id, ok := s.scope.ClusterFor(a.Destination)
		if !ok {
			return ctx, false, false
		}
		return opencost.WithCluster(ctx, id), a.Destination.Local(), true
	}
	return ctx, false, false
}

// liveSource is where the days after the recorded ones are read from: the cost backend, or nothing for
// an Application it can't measure, whose days are then only the stored ones.
func (s *CostAPIServer) liveSource(measurable bool) history.Source {
	if !measurable {
		return nil
	}
	return s.opencostCli
}

// GET /api/cost-analysis/data-quality
// Returns a DataQuality struct indicating whether OpenCost is using real
// cloud-billing prices or on-demand defaults. Always returns 200 — the
// pricingSource field ("real" | "estimated" | "unknown") carries the signal.
func (s *CostAPIServer) handleGetDataQuality(w http.ResponseWriter, r *http.Request) {
	quality, err := s.opencostCli.GetDataQuality(r.Context())
	if err != nil {
		s.logger.Printf("Error retrieving data quality: %v\n", err)
		render.JSON(w, r, &models.DataQuality{PricingSource: "unknown", Message: err.Error()})
		return
	}
	render.JSON(w, r, quality)
}

func (s *CostAPIServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.router.ServeHTTP(w, r)
}
