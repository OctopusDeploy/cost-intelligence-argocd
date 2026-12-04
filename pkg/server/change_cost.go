package server

import (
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

	target, remote := s.changeTarget(r.Context(), app, record)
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
	if record != nil {
		view := record.ForApplication()
		out.Scope = view.Scope
		if view.Scope == models.ScopeApplication {
			out.CurrentMonthly = &view.TotalMonthlyCost
		}
	}
	render.JSON(w, r, out)
}

// changeTarget is the namespace a change is priced in and the resources that say which of its pods
// are the application's: the latest record's, or for an application not measured yet, its live
// Application's. Neither comes from the caller. It reports an application deploying to another
// cluster, which is never priced. An empty namespace means the application is unknown.
func (s *CostAPIServer) changeTarget(ctx context.Context, app models.AppRef, record *models.CostActual) (changecost.Input, bool) {
	var in changecost.Input
	if record != nil {
		in.Namespace = record.DeploymentNamespace
		in.App = record.MeasuredResources()
	}
	if s.applications == nil {
		return in, false
	}
	apps, err := s.applications.List(ctx)
	if err != nil {
		// The record alone still prices the change; only an unmeasured application needs the list.
		s.logger.Printf("Warning: listing Applications for %s: %v\n", app, err)
		return in, false
	}
	for _, a := range apps {
		if a.Ref != app {
			continue
		}
		if !a.Destination.Local() {
			return changecost.Input{}, true
		}
		if record == nil {
			in.Namespace = a.Destination.Namespace
			in.App = a.Workloads
		}
		break
	}
	return in, false
}

func writeError(w http.ResponseWriter, r *http.Request, status int, message string) {
	render.Status(r, status)
	render.JSON(w, r, map[string]string{"error": message})
}
