package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/OctopusDeploy/cost-intelligence-argocd/pkg/exporter"
	"github.com/OctopusDeploy/cost-intelligence-argocd/pkg/models"
	"github.com/OctopusDeploy/cost-intelligence-argocd/pkg/opencost"
	"github.com/OctopusDeploy/cost-intelligence-argocd/pkg/storage"
)

const changeCostPath = "/api/cost-analysis/redis/change-cost"

// redisScaledUp is a change that runs redis on two replicas instead of one.
var redisScaledUp = `{
  "base": [{"kind": "Deployment", "name": "redis", "replicas": 1, "containers": [{"name": "redis", "requests": {"cpuCores": 0.5, "memoryBytes": 1073741824}}]}],
  "head": [{"kind": "Deployment", "name": "redis", "replicas": 2, "containers": [{"name": "redis", "requests": {"cpuCores": 0.5, "memoryBytes": 1073741824}}]}]
}`

// changeCostOpenCost answers OpenCost's container allocations for the argocd namespace with redis's
// pod, charged $0.02 a core-hour and $0.005 a GiB-hour, or with nothing when empty; and the cluster's
// rate, $0.03 and $0.004. It records the aggregations it is asked for.
type changeCostOpenCost struct {
	mu          sync.Mutex
	aggregates  []string
	filters     []string
	empty       bool
	fail        bool
	failCluster bool
}

func (o *changeCostOpenCost) serve(w http.ResponseWriter, r *http.Request) {
	o.mu.Lock()
	o.aggregates = append(o.aggregates, r.URL.Query().Get("aggregate"))
	o.filters = append(o.filters, r.URL.Query().Get("filter"))
	o.mu.Unlock()
	if o.fail || (o.failCluster && r.URL.Query().Get("aggregate") == "namespace") {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	data := map[string]opencost.AllocationData{}
	switch {
	case r.URL.Query().Get("aggregate") == "namespace":
		data["shop"] = opencost.AllocationData{CPUCoreHours: 10, CPUCost: 0.3, RAMByteHours: 10 << 30, RAMCost: 0.04}
	case !o.empty:
		data["redis-1/redis"] = opencost.AllocationData{
			Minutes: 1440, CPUCoreRequestAverage: 0.5, CPUCoreUsageAverage: 0.1, CPUCoreHours: 12, CPUCost: 0.24,
			RAMByteRequestAverage: 1 << 30, RAMByteUsageAverage: 256 << 20, RAMByteHours: 24 << 30, RAMCost: 0.12,
			Properties: opencost.AllocationProperties{Pod: "redis-1", Container: "redis", ControllerKind: "deployment", Controller: "redis"},
		}
	}
	_ = json.NewEncoder(w).Encode(opencost.AllocationResponse{Code: 200, Data: []map[string]opencost.AllocationData{data}})
}

func (o *changeCostOpenCost) filtered() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Clone(o.filters)
}

func (o *changeCostOpenCost) asked() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Clone(o.aggregates)
}

// listedRedis is the live redis Application: it deploys to argocd on this cluster.
var listedRedis = WithApplications(stubApplications{apps: []exporter.Application{{
	Ref:         models.AppRef{Namespace: "argocd", Name: "redis"},
	Destination: exporter.Destination{Server: exporter.LocalServer, Namespace: "argocd"},
	Workloads:   redisControllers,
}}})

// newChangeCostServer lists the live redis Application unless opts give other Applications.
func newChangeCostServer(t *testing.T, record *models.CostActual, recordErr error, oc *changeCostOpenCost, opts ...Option) *CostAPIServer {
	t.Helper()
	store := &mockStorage{getLatestActualFn: func(context.Context, models.AppRef) (*models.CostActual, error) {
		return record, recordErr
	}}
	return newScopedTestServer(t, store, oc.serve, append([]Option{listedRedis}, opts...)...)
}

func postChange(t *testing.T, srv *CostAPIServer, body string) (*models.ChangeCost, int, string) {
	t.Helper()
	rr := doRequest(t, srv, http.MethodPost, changeCostPath, []byte(body))
	if rr.Code != http.StatusOK {
		return nil, rr.Code, rr.Body.String()
	}
	var got models.ChangeCost
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &got))
	return &got, rr.Code, rr.Body.String()
}

func TestHandlePostChangeCost_PricesAgainstTheApplicationsOwnMeasurement(t *testing.T) {
	t.Parallel()

	oc := &changeCostOpenCost{}
	srv := newChangeCostServer(t, redisRecord("r1", 9.55, 0.63, true), nil, oc)

	got, code, body := postChange(t, srv, redisScaledUp)

	require.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, models.ScopeApplication, got.Scope)
	require.NotNil(t, got.CurrentMonthly)
	assert.InDelta(t, 0.63, *got.CurrentMonthly, 1e-9, "the application's share, not the namespace's $9.55")
	require.Len(t, got.Workloads, 1)
	assert.Equal(t, models.BasisMeasured, got.Workloads[0].Basis)
	// $0.02 × 0.5 cores + $0.005 × 1 GiB = $0.015 a pod-hour, one more pod for 720 hours.
	assert.InDelta(t, 10.8, got.MonthlyChange, 1e-9)
	assert.Equal(t, []string{"pod,container"}, oc.asked(), "the cluster's rate is not needed")
}

func TestHandlePostChangeCost_NoBaselineFromANamespaceRecord(t *testing.T) {
	t.Parallel()

	srv := newChangeCostServer(t, redisRecord("r1", 9.55, 0, false), nil, &changeCostOpenCost{})

	got, code, body := postChange(t, srv, redisScaledUp)

	require.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, models.ScopeNamespace, got.Scope)
	assert.Nil(t, got.CurrentMonthly, "a namespace's cost is no baseline for one application's change")
	require.Len(t, got.Workloads, 1)
	assert.Equal(t, models.BasisMeasured, got.Workloads[0].Basis, "the live Application, not the record, says which pods are its")
}

func TestHandlePostChangeCost_FallsBackToTheClusterRate(t *testing.T) {
	t.Parallel()

	oc := &changeCostOpenCost{empty: true}
	srv := newChangeCostServer(t, redisRecord("r1", 9.55, 0.63, true), nil, oc)

	got, code, body := postChange(t, srv, redisScaledUp)

	require.Equal(t, http.StatusOK, code, body)
	require.Len(t, got.Workloads, 1)
	assert.Equal(t, models.BasisCluster, got.Workloads[0].Basis)
	// $0.03 × 0.5 + $0.004 × 1 = $0.019 a pod-hour.
	assert.InDelta(t, 13.68, got.MonthlyChange, 1e-9)
	assert.Equal(t, []string{"pod,container", "namespace"}, oc.asked())
}

func TestHandlePostChangeCost_AnApplicationNotMeasuredYet(t *testing.T) {
	t.Parallel()

	lister := stubApplications{apps: []exporter.Application{{
		Ref:         models.AppRef{Namespace: "argocd", Name: "redis"},
		Destination: exporter.Destination{Server: exporter.LocalServer, Namespace: "argocd"},
		Workloads:   redisControllers,
	}}}
	srv := newChangeCostServer(t, nil, storage.ErrNotFound, &changeCostOpenCost{}, WithApplications(lister))

	got, code, body := postChange(t, srv, redisScaledUp)

	require.Equal(t, http.StatusOK, code, body)
	assert.Empty(t, got.Scope)
	assert.Nil(t, got.CurrentMonthly)
	require.Len(t, got.Workloads, 1)
	assert.Equal(t, models.BasisMeasured, got.Workloads[0].Basis, "the Application's own workloads say which pods are its")
}

func TestHandlePostChangeCost_NotFoundWithoutARecordOrAnApplication(t *testing.T) {
	t.Parallel()

	for name, opts := range map[string][]Option{
		"not in Argo CD":       {WithApplications(stubApplications{})},
		"no destination given": {WithApplications(stubApplications{apps: []exporter.Application{{Ref: models.AppRef{Namespace: "argocd", Name: "redis"}}}})},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			oc := &changeCostOpenCost{}
			srv := newChangeCostServer(t, nil, storage.ErrNotFound, oc, opts...)

			_, code, _ := postChange(t, srv, redisScaledUp)

			assert.Equal(t, http.StatusNotFound, code)
			assert.Empty(t, oc.asked())
		})
	}
}

func TestHandlePostChangeCost_UnavailableWithoutTheApplications(t *testing.T) {
	t.Parallel()

	// Outside a cluster nothing lists the Applications, and a record alone can't show that redis still
	// deploys here or which pods are still its.
	oc := &changeCostOpenCost{}
	srv := newChangeCostServer(t, redisRecord("r1", 9.55, 0.63, true), nil, oc, WithApplications(nil))

	_, code, body := postChange(t, srv, redisScaledUp)

	assert.Equal(t, http.StatusServiceUnavailable, code, body)
	assert.Empty(t, oc.asked())
}

func TestHandlePostChangeCost_RejectsAWorkloadListedTwiceInTheApplicationsNamespace(t *testing.T) {
	t.Parallel()

	twice := `{"base": [], "head": [
	  {"kind": "Deployment", "name": "redis", "containers": [{"name": "redis", "requests": {"cpuCores": 0.5, "memoryBytes": 1073741824}}]},
	  {"kind": "Deployment", "name": "redis", "namespace": "argocd", "containers": [{"name": "redis", "requests": {"cpuCores": 0.5, "memoryBytes": 1073741824}}]}
	]}`
	oc := &changeCostOpenCost{}
	srv := newChangeCostServer(t, redisRecord("r1", 9.55, 0.63, true), nil, oc)

	_, code, body := postChange(t, srv, twice)

	assert.Equal(t, http.StatusBadRequest, code, body)
	assert.Contains(t, body, "twice")
	assert.Empty(t, oc.asked())
}

func TestHandlePostChangeCost_ApplicationsOnAnotherClusterAreNotEstimated(t *testing.T) {
	t.Parallel()

	lister := stubApplications{apps: []exporter.Application{{
		Ref:         models.AppRef{Namespace: "argocd", Name: "redis"},
		Destination: exporter.Destination{Server: "https://eu.example.com", Namespace: "argocd"},
	}}}
	oc := &changeCostOpenCost{}
	srv := newChangeCostServer(t, redisRecord("r1", 9.55, 0.63, true), nil, oc, WithApplications(lister))

	got, code, body := postChange(t, srv, redisScaledUp)

	require.Equal(t, http.StatusOK, code, body)
	assert.Contains(t, got.NotEstimated, "another cluster")
	assert.Empty(t, got.Workloads)
	assert.Nil(t, got.CurrentMonthly)
	assert.Empty(t, oc.asked(), "OpenCost is not asked about another cluster's namespace")
}

// Without the Application list, a stored record can't show that the application still deploys here.
func TestHandlePostChangeCost_UnavailableWhenTheApplicationsCannotBeListed(t *testing.T) {
	t.Parallel()

	lister := stubApplications{err: errors.New("forbidden")}
	oc := &changeCostOpenCost{}
	srv := newChangeCostServer(t, redisRecord("r1", 9.55, 0.63, true), nil, oc, WithApplications(lister))

	_, code, _ := postChange(t, srv, redisScaledUp)

	assert.Equal(t, http.StatusServiceUnavailable, code)
	assert.Empty(t, oc.asked())
}

func TestHandlePostChangeCost_TheLiveApplicationWinsOverItsRecord(t *testing.T) {
	t.Parallel()

	moved := exporter.Application{
		Ref:         models.AppRef{Namespace: "argocd", Name: "redis"},
		Destination: exporter.Destination{Server: exporter.LocalServer, Namespace: "cache"},
		Workloads:   models.ManagedResources{{Kind: "Deployment", Name: "redis", Namespace: "cache"}},
	}
	t.Run("moved to another namespace", func(t *testing.T) {
		t.Parallel()
		oc := &changeCostOpenCost{}
		srv := newChangeCostServer(t, redisRecord("r1", 9.55, 0.63, true), nil, oc, WithApplications(stubApplications{apps: []exporter.Application{moved}}))

		got, code, body := postChange(t, srv, redisScaledUp)

		require.Equal(t, http.StatusOK, code, body)
		assert.Equal(t, []string{`namespace:"cache"`}, oc.filtered())
		assert.Nil(t, got.CurrentMonthly, "the record measured another namespace")
	})
	t.Run("a record with no namespace", func(t *testing.T) {
		t.Parallel()
		record := redisRecord("r1", 9.55, 0.63, true)
		record.DeploymentNamespace = ""
		oc := &changeCostOpenCost{}
		srv := newChangeCostServer(t, record, nil, oc, WithApplications(stubApplications{apps: []exporter.Application{moved}}))

		_, code, body := postChange(t, srv, redisScaledUp)

		require.Equal(t, http.StatusOK, code, body)
		assert.Equal(t, []string{`namespace:"cache"`}, oc.filtered())
	})
	t.Run("the same namespace with other workloads", func(t *testing.T) {
		t.Parallel()
		// The record predates the app taking over redis: it still lists old, which redis's pods aren't.
		record := redisRecord("r1", 9.55, 0.63, true)
		record.App.Controllers = nil
		record.App.Pods = []models.PodCost{{Name: "old-1", Controller: "old"}}
		live := exporter.Application{
			Ref:         models.AppRef{Namespace: "argocd", Name: "redis"},
			Destination: exporter.Destination{Server: exporter.LocalServer, Namespace: "argocd"},
			Workloads:   models.ManagedResources{{Kind: "Deployment", Name: "redis", Namespace: "argocd"}},
		}
		srv := newChangeCostServer(t, record, nil, &changeCostOpenCost{}, WithApplications(stubApplications{apps: []exporter.Application{live}}))

		got, code, body := postChange(t, srv, redisScaledUp)

		require.Equal(t, http.StatusOK, code, body)
		require.Len(t, got.Workloads, 1)
		assert.Equal(t, models.BasisMeasured, got.Workloads[0].Basis, "redis's pods are the live app's")
	})
	t.Run("an application that isn't listed keeps its record", func(t *testing.T) {
		t.Parallel()
		other := exporter.Application{
			Ref:         models.AppRef{Namespace: "argocd", Name: "web"},
			Destination: exporter.Destination{Server: exporter.LocalServer, Namespace: "argocd"},
			Workloads:   models.ManagedResources{},
		}
		srv := newChangeCostServer(t, redisRecord("r1", 9.55, 0.63, true), nil, &changeCostOpenCost{}, WithApplications(stubApplications{apps: []exporter.Application{other}}))

		got, code, body := postChange(t, srv, redisScaledUp)

		require.Equal(t, http.StatusOK, code, body)
		require.Len(t, got.Workloads, 1)
		assert.Equal(t, models.BasisMeasured, got.Workloads[0].Basis, "the record shows which pods are redis's")
	})
	t.Run("no longer listing a workload of the record", func(t *testing.T) {
		t.Parallel()
		// redis moved to another application of the namespace, or Argo CD lists no workloads for the
		// app: an empty list means it owns no pods, so another application's never price its change.
		live := exporter.Application{
			Ref:         models.AppRef{Namespace: "argocd", Name: "redis"},
			Destination: exporter.Destination{Server: exporter.LocalServer, Namespace: "argocd"},
			Workloads:   models.ManagedResources{},
		}
		srv := newChangeCostServer(t, redisRecord("r1", 9.55, 0.63, true), nil, &changeCostOpenCost{}, WithApplications(stubApplications{apps: []exporter.Application{live}}))

		got, code, body := postChange(t, srv, redisScaledUp)

		require.Equal(t, http.StatusOK, code, body)
		require.Len(t, got.Workloads, 1)
		assert.Equal(t, models.BasisNamespace, got.Workloads[0].Basis, "another application's pods don't price this one's change")
	})
}

func TestHandlePostChangeCost_PricesWithoutTheClusterRateWhenItCannotBeRead(t *testing.T) {
	t.Parallel()

	srv := newChangeCostServer(t, redisRecord("r1", 9.55, 0.63, true), nil, &changeCostOpenCost{empty: true, failCluster: true})

	got, code, body := postChange(t, srv, redisScaledUp)

	require.Equal(t, http.StatusOK, code, body)
	require.Len(t, got.Workloads, 1)
	assert.Equal(t, models.BasisNone, got.Workloads[0].Basis)
	assert.Nil(t, got.Workloads[0].MonthlyChange)
}

func TestHandlePostChangeCost_RejectsABadChange(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		body string
		code int
	}{
		"not JSON":        {`{`, http.StatusBadRequest},
		"an unknown kind": {`{"head": [{"kind": "Pod", "name": "x", "containers": []}]}`, http.StatusBadRequest},
		"too large":       {`{"head": [], "padding": "` + strings.Repeat("a", maxChangeCostBytes) + `"}`, http.StatusRequestEntityTooLarge},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			oc := &changeCostOpenCost{}
			srv := newChangeCostServer(t, redisRecord("r1", 9.55, 0.63, true), nil, oc)

			_, code, _ := postChange(t, srv, tc.body)

			assert.Equal(t, tc.code, code)
			assert.Empty(t, oc.asked())
		})
	}
}

func TestHandlePostChangeCost_ReportsFailures(t *testing.T) {
	t.Parallel()

	t.Run("storage", func(t *testing.T) {
		t.Parallel()
		srv := newChangeCostServer(t, nil, errors.New("connection refused"), &changeCostOpenCost{})
		_, code, _ := postChange(t, srv, redisScaledUp)
		assert.Equal(t, http.StatusInternalServerError, code)
	})
	t.Run("OpenCost", func(t *testing.T) {
		t.Parallel()
		srv := newChangeCostServer(t, redisRecord("r1", 9.55, 0.63, true), nil, &changeCostOpenCost{fail: true})
		_, code, _ := postChange(t, srv, redisScaledUp)
		assert.Equal(t, http.StatusInternalServerError, code)
	})
}

// The stored cloud estimate is the one a push to /cloud-estimate replaces; a change must leave it.
func TestHandlePostChangeCost_LeavesTheStoredEstimate(t *testing.T) {
	t.Parallel()

	var writes int
	store := &mockStorage{
		getLatestActualFn: func(context.Context, models.AppRef) (*models.CostActual, error) {
			return redisRecord("r1", 9.55, 0.63, true), nil
		},
		saveCloudEstimateFn: func(context.Context, models.AppRef, *models.CloudServiceEstimate) error { writes++; return nil },
	}
	srv := newScopedTestServer(t, store, (&changeCostOpenCost{}).serve, listedRedis)

	rr := doRequest(t, srv, http.MethodPost, changeCostPath, []byte(redisScaledUp))

	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	assert.Zero(t, writes)
}

func TestHandlePostChangeCost_SendsTheApplicationsCloudEstimate(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		cloud *models.CloudServiceEstimate
		err   error
		want  *float64
	}{
		{"an estimate", &models.CloudServiceEstimate{TotalMonthlyCost: 40.5}, nil, new(40.5)},
		{"none stored", nil, nil, new(0.0)},
		{"unreadable", nil, errors.New("db down"), nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var asked models.AppRef
			store := &mockStorage{
				getLatestActualFn: func(context.Context, models.AppRef) (*models.CostActual, error) {
					return redisRecord("r1", 9.55, 0.63, true), nil
				},
				getCloudEstimateFn: func(_ context.Context, app models.AppRef) (*models.CloudServiceEstimate, error) {
					asked = app
					return tt.cloud, tt.err
				},
			}
			srv := newScopedTestServer(t, store, (&changeCostOpenCost{}).serve, listedRedis)

			got, code, body := postChange(t, srv, redisScaledUp)

			require.Equal(t, http.StatusOK, code, body)
			assert.Equal(t, models.AppRef{Namespace: "argocd", Name: "redis"}, asked)
			if tt.want == nil {
				assert.Nil(t, got.CloudMonthly, "an unreadable estimate is unknown, not zero")
				return
			}
			require.NotNil(t, got.CloudMonthly)
			assert.InDelta(t, *tt.want, *got.CloudMonthly, 1e-9)
		})
	}
}

func TestHandlePostChangeCost_NoCloudEstimateWithoutAnApplicationBaseline(t *testing.T) {
	t.Parallel()

	store := &mockStorage{
		getLatestActualFn: func(context.Context, models.AppRef) (*models.CostActual, error) {
			return redisRecord("r1", 9.55, 0, false), nil
		},
		getCloudEstimateFn: func(context.Context, models.AppRef) (*models.CloudServiceEstimate, error) {
			return &models.CloudServiceEstimate{TotalMonthlyCost: 40.5}, nil
		},
	}
	srv := newScopedTestServer(t, store, (&changeCostOpenCost{}).serve, listedRedis)

	got, code, body := postChange(t, srv, redisScaledUp)

	require.Equal(t, http.StatusOK, code, body)
	assert.Nil(t, got.CloudMonthly, "no budget can be checked without the application's own cost")
}
