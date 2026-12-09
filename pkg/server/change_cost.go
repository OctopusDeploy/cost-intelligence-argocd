package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/go-chi/render"

	"github.com/OctopusDeploy/cost-intelligence-argocd/pkg/changecost"
	"github.com/OctopusDeploy/cost-intelligence-argocd/pkg/models"
	"github.com/OctopusDeploy/cost-intelligence-argocd/pkg/storage"
	"github.com/OctopusDeploy/cost-intelligence-argocd/pkg/validation"
)

// maxChangeCostBytes bounds a change's body: 500 workloads a side with a few containers each fit.
const maxChangeCostBytes = 1 << 20

// errNoApplications is why a change can't be priced outside a cluster: nothing lists the Applications.
var errNoApplications = errors.New("no Argo CD Application lister: the service runs outside a cluster")

// notEstimatedRemote is why an application deploying to another cluster gets no estimate.
const notEstimatedRemote = "deploys to another cluster, which this service does not measure"

// POST /api/cost-analysis/{appName}/change-cost
// Estimates what a proposed change to the application's workloads, the workloads its manifests render
// at a base and at a head revision, will cost a month, priced at the rates OpenCost measured in its
// namespace over the last day. Nothing is stored. CI calls it for a pull request, through Argo CD's
// extension proxy.
func (s *CostAPIServer) handlePostChangeCost(w http.ResponseWriter, r *http.Request, app models.AppRef) {
	r.Body = http.MaxBytesReader(w, r.Body, maxChangeCostBytes)
	var req models.ChangeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		if tooLarge := (*http.MaxBytesError)(nil); errors.As(err, &tooLarge) {
			writeError(w, r, http.StatusRequestEntityTooLarge, "the change is larger than 1 MiB")
			return
		}
		writeError(w, r, http.StatusBadRequest, "invalid change: "+err.Error())
		return
	}
	if err := changecost.Validate(req); err != nil {
		writeError(w, r, http.StatusBadRequest, "invalid change: "+err.Error())
		return
	}

	record, err := s.costStorage.GetLatestActual(r.Context(), app)
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		s.logger.Printf("Error reading the latest cost of %s: %v\n", app, err)
		writeError(w, r, http.StatusInternalServerError, "failed to read the application's cost")
		return
	}
	if err != nil {
		record = nil
	}

	target, remote, err := s.changeTarget(r.Context(), app, record)
	if err != nil {
		s.logger.Printf("Error listing Applications to estimate a change to %s: %v\n", app, err)
		writeError(w, r, http.StatusServiceUnavailable, "failed to read the Argo CD Applications")
		return
	}
	if remote {
		render.JSON(w, r, models.ChangeCost{
			Workloads: []models.WorkloadChange{}, Skipped: []models.SkippedWorkload{}, NotEstimated: notEstimatedRemote,
		})
		return
	}
	if target.Namespace == "" {
		writeError(w, r, http.StatusNotFound, "no cost data or Application found for "+app.String())
		return
	}
	if !validation.IsValidNamespace(target.Namespace) {
		writeError(w, r, http.StatusBadRequest, "invalid namespace: "+target.Namespace)
		return
	}
	if err := changecost.ValidateFor(req, target.Namespace); err != nil {
		writeError(w, r, http.StatusBadRequest, "invalid change: "+err.Error())
		return
	}

	target.Containers, err = s.opencostCli.GetContainerAllocations(r.Context(), target.Namespace)
	if err != nil {
		s.logger.Printf("Error retrieving container allocations for %s (namespace %s): %v\n", app, target.Namespace, err)
		writeError(w, r, http.StatusInternalServerError, "failed to retrieve container costs")
		return
	}
	if _, ok := changecost.NamespaceRate(target.Containers); !ok {
		rate, ok, err := s.opencostCli.GetClusterRate(r.Context())
		switch {
		case err != nil:
			// Workloads that need it are shown as not priced rather than failing the whole estimate.
			s.logger.Printf("Warning: reading the cluster's rate for %s: %v\n", app, err)
		case ok:
			target.ClusterRate = &rate
		}
	}

	out := changecost.Price(req, target)
	if record != nil && record.DeploymentNamespace == target.Namespace {
		view := record.ForApplication()
		out.Scope = view.Scope
		if view.Scope == models.ScopeApplication {
			out.CurrentMonthly = &view.TotalMonthlyCost
			out.CloudMonthly = s.cloudMonthly(r.Context(), app)
		}
	}
	render.JSON(w, r, out)
}

// cloudMonthly is the application's stored cloud estimate a month, 0 when it has none and nil when it
// can't be read, which leaves a budget unchecked rather than checked against too low a total.
func (s *CostAPIServer) cloudMonthly(ctx context.Context, app models.AppRef) *float64 {
	est, err := s.costStorage.GetCloudEstimate(ctx, app)
	if err != nil {
		s.logger.Printf("Warning: reading the cloud estimate of %s: %v\n", app, err)
		return nil
	}
	total := 0.0
	if est != nil {
		total = est.TotalMonthlyCost
	}
	return &total
}

// changeTarget is the namespace a change is priced in and the resources that show which of its pods
// are the application's. The live Application decides both, as the record may predate a move to
// another namespace or a workload changing hands; the record fills in a namespace it leaves out and
// stands in for an Application that isn't listed. Neither comes from the caller. It reports an
// application deploying to another cluster, which is never priced, and fails when the Applications
// can't be listed, as a record alone can't show that the application still deploys here. An empty
// namespace means the application is unknown.
func (s *CostAPIServer) changeTarget(ctx context.Context, app models.AppRef, record *models.CostActual) (changecost.Input, bool, error) {
	var in changecost.Input
	if record != nil {
		in.Namespace = record.DeploymentNamespace
		in.App = record.MeasuredResources()
	}
	if s.applications == nil {
		return changecost.Input{}, false, errNoApplications
	}
	apps, err := s.applications.List(ctx)
	if err != nil {
		return changecost.Input{}, false, err
	}
	for _, a := range apps {
		if a.Ref != app {
			continue
		}
		if !a.Destination.Local() {
			return changecost.Input{}, true, nil
		}
		in.Namespace = cmp.Or(a.Destination.Namespace, in.Namespace)
		// Its status lists the workloads it deploys now, which the record may predate: one taken over
		// from another application, or one now another application's.
		in.App = a.Workloads
		break
	}
	return in, false, nil
}

func writeError(w http.ResponseWriter, r *http.Request, status int, message string) {
	render.Status(r, status)
	render.JSON(w, r, map[string]string{"error": message})
}
