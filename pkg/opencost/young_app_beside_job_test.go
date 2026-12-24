package opencost

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/OctopusDeploy/cost-intelligence-argocd/pkg/models"
)

// youngBesideJob is a namespace younger than a day: a Deployment whose pod began an hour ago and
// costs $1 an hour, and a Job whose pod ran for ten minutes two hours ago.
func youngBesideJob() *PodAllocations {
	end := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	web := AllocationData{
		Start: end.Add(-time.Hour), End: end, Minutes: 60, CPUCost: 1, TotalCost: 1,
		Properties: AllocationProperties{Namespace: "shop", Pod: "web-1", ControllerKind: "deployment", Controller: "web"},
	}
	job := AllocationData{
		Start: end.Add(-130 * time.Minute), End: end.Add(-120 * time.Minute), Minutes: 10, CPUCost: 0.1, TotalCost: 0.1,
		Properties: AllocationProperties{Namespace: "shop", Pod: "migrate-x", ControllerKind: "job", Controller: "migrate"},
	}
	return &PodAllocations{
		namespace: "shop",
		start:     end.Add(-24 * time.Hour), end: end,
		resp: AllocationResponse{
			Data:        []map[string]AllocationData{{"web-1": web, "migrate-x": job}},
			windowStart: end.Add(-24 * time.Hour), windowEnd: end,
		},
	}
}

// Pins a known limit (documented in the 0.2 to 0.3 upgrade notes): every pod of one measurement
// shares one projection period, so a young Deployment beside an ended Job is projected from the
// whole window. Pricing the Job from its own period would project ten minutes of it to a month.
func TestYoungDeploymentBesideAFinishedJob_SharesTheWholeWindow(t *testing.T) {
	t.Parallel()

	both := models.ManagedResources{
		{Kind: "Deployment", Name: "web", Namespace: "shop"},
		{Kind: "Job", Name: "migrate", Namespace: "shop"},
	}
	webOnly := models.ManagedResources{{Kind: "Deployment", Name: "web", Namespace: "shop"}}

	ns := youngBesideJob().Namespace()
	app := youngBesideJob().ForApplication(both)
	alone := youngBesideJob().ForApplication(webOnly)

	// The Deployment costs $1 an hour: a month of it is $720.
	assert.InDelta(t, 720.0, alone.TotalMonthlyCost, 1e-6, "a job owned by another application does not touch it")
	assert.InDelta(t, 24.0, ns.MeasuredHours, 1e-9, "the namespace shares the whole window")
	assert.InDelta(t, 24.0, app.OpenCostOutput.MeasuredHours, 1e-9)
	assert.InDelta(t, 1.1*30, app.TotalMonthlyCost, 1e-6, "an hour of the Deployment spread over 24")
}
