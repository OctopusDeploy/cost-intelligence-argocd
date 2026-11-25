package opencost

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/OctopusDeploy/cost-intelligence-argocd/pkg/models"
)

// ---- parseSummaryResponse ----

func TestParseSummaryResponse_EmptyData(t *testing.T) {
	t.Parallel()

	got := parseSummaryResponse(SummaryAllocationResponse{})
	assert.Nil(t, got)
}

func summaryResp(allocs map[string]SummaryAllocationData) SummaryAllocationResponse {
	return SummaryAllocationResponse{
		Data: SummaryAllocationResponseData{
			Sets: []SummaryAllocationSet{{Allocations: allocs}},
		},
	}
}

func TestParseSummaryResponse_SingleWindow(t *testing.T) {
	t.Parallel()

	resp := summaryResp(map[string]SummaryAllocationData{
		"my-namespace": {
			CPUCoreRequestAverage: 1.0,
			CPUCoreUsageAverage:   0.4,
			CPUCoreLimitAverage:   2.0,
			RAMByteRequestAverage: 512 * 1024 * 1024,
			RAMByteUsageAverage:   358 * 1024 * 1024,
			RAMByteLimitAverage:   1024 * 1024 * 1024,
			CPUCost:               0.3,
			RAMCost:               0.1,
		},
	})
	got := parseSummaryResponse(resp)
	require.NotNil(t, got)

	assert.InDelta(t, 0.4, got.CPUEfficiency, 1e-9)
	assert.InDelta(t, float64(358*1024*1024)/float64(512*1024*1024), got.RAMEfficiency, 1e-9)
	assert.InDelta(t, (0.4*0.3+358.0/512*0.1)/0.4, got.TotalEfficiency, 1e-9) // weighted by cost
	assert.InDelta(t, 1.0, got.CPUCoresRequested, 1e-9)
	assert.InDelta(t, 0.4, got.CPUCoresUsed, 1e-9)
	assert.InDelta(t, float64(512*1024*1024), got.RAMBytesRequested, 1e-9)
	assert.InDelta(t, float64(358*1024*1024), got.RAMBytesUsed, 1e-9)
	assert.Zero(t, got.CPUIdleCost, "the summary has no idle cost: it is measured from the pods")
	assert.Zero(t, got.RAMIdleCost)
	assert.InDelta(t, 2.0, got.CPUCoresLimit, 1e-9)
	assert.InDelta(t, float64(1024*1024*1024), got.RAMBytesLimit, 1e-9)
}

func TestParseSummaryResponse_ZeroRequests_NoDivisionByZero(t *testing.T) {
	t.Parallel()

	// Zero request averages must not cause division by zero.
	resp := summaryResp(map[string]SummaryAllocationData{
		"my-namespace": {CPUCoreUsageAverage: 0.2, CPUCost: 0.3},
	})
	got := parseSummaryResponse(resp)
	require.NotNil(t, got)

	assert.InDelta(t, 0.0, got.CPUEfficiency, 1e-9)
	assert.InDelta(t, 0.0, got.RAMEfficiency, 1e-9)
	assert.InDelta(t, 0.0, got.TotalEfficiency, 1e-9)
}

func TestParseSummaryResponse_MultipleNamespaces_Aggregated(t *testing.T) {
	t.Parallel()

	resp := summaryResp(map[string]SummaryAllocationData{
		"ns-1": {CPUCoreRequestAverage: 1.0, CPUCoreUsageAverage: 0.5, CPUCost: 0.2},
		"ns-2": {CPUCoreRequestAverage: 1.0, CPUCoreUsageAverage: 0.3, CPUCost: 0.2},
	})
	got := parseSummaryResponse(resp)
	require.NotNil(t, got)

	// cpuEff = (0.5+0.3) / (1.0+1.0) = 0.4
	assert.InDelta(t, 0.4, got.CPUEfficiency, 1e-9)
	assert.InDelta(t, 0.4, got.TotalEfficiency, 1e-9)
}

func TestParseSummaryResponse_LimitFields_Forwarded(t *testing.T) {
	t.Parallel()

	resp := summaryResp(map[string]SummaryAllocationData{
		"my-namespace": {
			CPUCoreRequestAverage: 1.0,
			CPUCoreUsageAverage:   0.4,
			CPUCoreLimitAverage:   4.0,
			RAMByteRequestAverage: 512 * 1024 * 1024,
			RAMByteUsageAverage:   256 * 1024 * 1024,
			RAMByteLimitAverage:   2 * 1024 * 1024 * 1024,
		},
	})
	got := parseSummaryResponse(resp)
	require.NotNil(t, got)

	assert.InDelta(t, 4.0, got.CPUCoresLimit, 1e-9, "CPUCoresLimit should be forwarded from cpuCoreLimitAverage")
	assert.InDelta(t, float64(2*1024*1024*1024), got.RAMBytesLimit, 1e-9, "RAMBytesLimit should be forwarded from ramByteLimitAverage")
}

// ---- parseOpenCostResponse ----

func TestParseOpenCostResponse_EmptyData(t *testing.T) {
	t.Parallel()

	start := time.Now().Add(-24 * time.Hour)
	end := time.Now()
	got := parseOpenCostResponse(AllocationResponse{Data: nil}, start, end)
	require.NotNil(t, got)

	assert.InDelta(t, 0.0, got.AllocationTotals.TotalCost, 1e-9)
	assert.Len(t, got.Window, 2)
}

func TestParseOpenCostResponse_StoresWindowInUTC(t *testing.T) {
	t.Parallel()

	athens := time.FixedZone("EEST", 3*60*60)
	end := time.Date(2026, 10, 1, 18, 43, 58, 0, athens)
	got := parseOpenCostResponse(AllocationResponse{}, end.Add(-24*time.Hour), end)

	assert.Equal(t, []string{"2026-09-30T15:43:58Z", "2026-10-01T15:43:58Z"}, got.Window)
}

func TestParseOpenCostResponse_AppliesMonthlyMultiplier(t *testing.T) {
	t.Parallel()

	start := time.Now().Add(-24 * time.Hour)
	end := time.Now()
	resp := AllocationResponse{
		Data: []map[string]AllocationData{
			{
				"my-ns": {
					CPUCost: 10.0, RAMCost: 5.0, PVCost: 1.0, GPUCost: 0.5,
					RawAllocationOnly: &RawAllocationOnly{CPUCoreUsageMax: 0.8, RAMByteUsageMax: 500},
				},
			},
		},
	}
	got := parseOpenCostResponse(resp, start, end)

	assert.InDelta(t, 300.0, got.AllocationTotals.CPUCost, 1e-9)    // 10 * 30
	assert.InDelta(t, 150.0, got.AllocationTotals.MemoryCost, 1e-9) // 5 * 30
	assert.InDelta(t, 30.0, got.AllocationTotals.StorageCost, 1e-9) // 1 * 30
	assert.InDelta(t, 15.0, got.AllocationTotals.GPUCost, 1e-9)     // 0.5 * 30
	assert.InDelta(t, 495.0, got.AllocationTotals.TotalCost, 1e-9)  // 16.5 * 30
	// Peak is instantaneous — no monthly multiplier
	assert.InDelta(t, 0.8, got.PeakCPUCores, 1e-9)
	assert.InDelta(t, 500.0, got.PeakRAMBytes, 1e-9)
}

func TestParseOpenCostResponse_PeakUsage_ExtractedFromRawAllocation(t *testing.T) {
	t.Parallel()

	start := time.Now().Add(-24 * time.Hour)
	end := time.Now()
	resp := AllocationResponse{
		Data: []map[string]AllocationData{
			{
				"ns-a": {
					CPUCost: 5.0, RAMCost: 2.0,
					RawAllocationOnly: &RawAllocationOnly{CPUCoreUsageMax: 1.5, RAMByteUsageMax: 300 * 1024 * 1024},
				},
				"ns-b": {
					CPUCost: 3.0, RAMCost: 1.0,
					RawAllocationOnly: &RawAllocationOnly{CPUCoreUsageMax: 0.5, RAMByteUsageMax: 100 * 1024 * 1024},
				},
			},
		},
	}
	got := parseOpenCostResponse(resp, start, end)

	// Peak values are summed across allocations
	assert.InDelta(t, 2.0, got.PeakCPUCores, 1e-9, "peak CPU should sum across allocations")
	assert.InDelta(t, float64(400*1024*1024), got.PeakRAMBytes, 1e-9, "peak RAM should sum across allocations")
}

func TestParseOpenCostResponse_NilRawAllocation_PeakIsZero(t *testing.T) {
	t.Parallel()

	start := time.Now().Add(-24 * time.Hour)
	end := time.Now()
	resp := AllocationResponse{
		Data: []map[string]AllocationData{
			{
				"my-ns": {CPUCost: 10.0, RAMCost: 5.0},
			},
		},
	}
	got := parseOpenCostResponse(resp, start, end)

	assert.InDelta(t, 0.0, got.PeakCPUCores, 1e-9, "PeakCPUCores should be zero when rawAllocationOnly is absent")
	assert.InDelta(t, 0.0, got.PeakRAMBytes, 1e-9, "PeakRAMBytes should be zero when rawAllocationOnly is absent")
}

func TestParseOpenCostResponse_MultipleAllocations(t *testing.T) {
	t.Parallel()

	start := time.Now().Add(-24 * time.Hour)
	end := time.Now()
	resp := AllocationResponse{
		Data: []map[string]AllocationData{
			{
				"pod-a": {CPUCost: 5.0, RAMCost: 2.0},
				"pod-b": {CPUCost: 3.0, RAMCost: 1.0},
			},
		},
	}
	got := parseOpenCostResponse(resp, start, end)

	assert.InDelta(t, 240.0, got.AllocationTotals.CPUCost, 1e-9)   // (5+3) * 30
	assert.InDelta(t, 90.0, got.AllocationTotals.MemoryCost, 1e-9) // (2+1) * 30
}

func TestParseOpenCostResponse_NetworkSubcosts_Extracted(t *testing.T) {
	t.Parallel()

	start := time.Now().Add(-24 * time.Hour)
	end := time.Now()
	resp := AllocationResponse{
		Data: []map[string]AllocationData{
			{
				"my-ns": {
					NetworkCost:                  1.0,
					NetworkCrossZoneCost:         0.4,
					NetworkCrossRegionCost:       0.3,
					NetworkInternetCost:          0.2,
					NetworkNatGatewayEgressCost:  0.07,
					NetworkNatGatewayIngressCost: 0.03,
				},
			},
		},
	}
	got := parseOpenCostResponse(resp, start, end)

	assert.InDelta(t, 30.0, got.AllocationTotals.NetworkCost, 1e-9)           // 1.0 * 30
	assert.InDelta(t, 12.0, got.AllocationTotals.NetworkCrossZoneCost, 1e-9)  // 0.4 * 30
	assert.InDelta(t, 9.0, got.AllocationTotals.NetworkCrossRegionCost, 1e-9) // 0.3 * 30
	assert.InDelta(t, 6.0, got.AllocationTotals.NetworkInternetCost, 1e-9)    // 0.2 * 30
	assert.InDelta(t, 3.0, got.AllocationTotals.NetworkNatGatewayCost, 1e-9)  // (0.07+0.03) * 30
}

// ---- GetNamespaceCost ----

func TestGetNamespaceCost_Success(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/allocation", r.URL.Path)
		assert.Equal(t, "namespace", r.URL.Query().Get("aggregate"))

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(AllocationResponse{
			Code: 200,
			Data: []map[string]AllocationData{
				{
					"test-ns": {CPUCost: 10.0, RAMCost: 5.0},
				},
			},
		})
	}))
	defer srv.Close()

	client := NewClient(srv.URL, 5*time.Second, nil)
	got, err := client.GetNamespaceCost(context.Background(), "test-ns")
	require.NoError(t, err)

	assert.InDelta(t, 300.0, got.AllocationTotals.CPUCost, 1e-9)
	assert.InDelta(t, 450.0, got.AllocationTotals.TotalCost, 1e-9)
}

func TestGetNamespaceCost_Non200Response(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
	}))
	defer srv.Close()

	client := NewClient(srv.URL, 5*time.Second, nil)
	_, err := client.GetNamespaceCost(context.Background(), "missing-ns")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "404")
}

func TestGetNamespaceCost_InvalidJSON(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("not-valid-json"))
	}))
	defer srv.Close()

	client := NewClient(srv.URL, 5*time.Second, nil)
	_, err := client.GetNamespaceCost(context.Background(), "test-ns")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to decode")
}

// ---- GetNamespaceSummary ----

func TestGetNamespaceSummary_Success(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/allocation/summary", r.URL.Path)

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(summaryResp(map[string]SummaryAllocationData{
			"test-ns": {
				CPUCoreRequestAverage: 1.0,
				CPUCoreUsageAverage:   0.4,
				RAMByteRequestAverage: 512 * 1024 * 1024,
				RAMByteUsageAverage:   358 * 1024 * 1024,
				CPUCost:               0.3,
				RAMCost:               0.1,
			},
		}))
	}))
	defer srv.Close()

	client := NewClient(srv.URL, 5*time.Second, nil)
	got, err := client.GetNamespaceSummary(context.Background(), "test-ns")
	require.NoError(t, err)
	require.NotNil(t, got)

	assert.IsType(t, &models.EfficiencyMetrics{}, got)
	assert.InDelta(t, 0.4, got.CPUEfficiency, 1e-9)
	assert.InDelta(t, (0.4*0.3+358.0/512*0.1)/0.4, got.TotalEfficiency, 1e-9)
}

func TestGetNamespaceSummary_Non200Response(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":"service unavailable"}`, http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	client := NewClient(srv.URL, 5*time.Second, nil)
	_, err := client.GetNamespaceSummary(context.Background(), "test-ns")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "503")
}

func TestGetNamespaceSummary_EmptyResponse_ReturnsNil(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(SummaryAllocationResponse{Code: 200})
	}))
	defer srv.Close()

	client := NewClient(srv.URL, 5*time.Second, nil)
	got, err := client.GetNamespaceSummary(context.Background(), "test-ns")
	require.NoError(t, err)
	assert.Nil(t, got)
}

// ---- parsePodBreakdown ----

func TestParsePodBreakdown_Empty(t *testing.T) {
	t.Parallel()

	got := parsePodBreakdown(AllocationResponse{Data: nil})
	assert.Empty(t, got)
}

func TestPodAllocations_PodsCarryTheirGroup(t *testing.T) {
	t.Parallel()

	pod := func(name string, labels map[string]string) AllocationData {
		return AllocationData{
			CPUCost: 1, TotalCost: 1,
			Properties: AllocationProperties{Pod: name, Namespace: "ci", Labels: labels},
		}
	}
	resp := AllocationResponse{Data: []map[string]AllocationData{{
		"job":       pod("job", map[string]string{"team": "design", "project_runner_gitlab_com_name": "git-cleaner"}),
		"team-only": pod("team-only", map[string]string{"team": "infra"}),
		"plain":     pod("plain", nil),
	}}}
	groupLabels := []string{"team", sanitizeLabelKey("project.runner.gitlab.com/name")}

	got := map[string]string{}
	for _, p := range (&PodAllocations{resp: resp, groupLabels: groupLabels}).Pods() {
		got[p.Name] = p.Group
	}
	assert.Equal(t, map[string]string{"job": "design / git-cleaner", "team-only": "infra", "plain": ""}, got)

	for _, p := range (&PodAllocations{resp: resp}).Pods() {
		assert.Empty(t, p.Group, "grouping is off without labels")
	}
}

func TestSanitizeLabelKey(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "project_runner_gitlab_com_name", sanitizeLabelKey("project.runner.gitlab.com/name"))
	assert.Equal(t, "team", sanitizeLabelKey("team"))
}

func TestParsePodBreakdown_ExtractsPropertiesAndAppliesMultiplier(t *testing.T) {
	t.Parallel()

	resp := AllocationResponse{
		Data: []map[string]AllocationData{
			{
				"redis-0": {
					CPUCost:   5.0,
					RAMCost:   2.0,
					TotalCost: 7.0,
					Properties: AllocationProperties{
						Pod:            "redis-0",
						Namespace:      "argocd",
						ControllerKind: "StatefulSet",
					},
				},
				"nginx-abc": {
					CPUCost:   3.0,
					RAMCost:   1.0,
					TotalCost: 4.0,
					Properties: AllocationProperties{
						Pod:            "nginx-abc",
						Namespace:      "argocd",
						ControllerKind: "Deployment",
					},
				},
			},
		},
	}
	got := parsePodBreakdown(resp)
	require.Len(t, got, 2)

	byName := make(map[string]models.PodCost)
	for _, p := range got {
		byName[p.Name] = p
	}

	redis := byName["redis-0"]
	assert.Equal(t, "StatefulSet", redis.ControllerKind)
	assert.Equal(t, "argocd", redis.Namespace)
	assert.InDelta(t, 150.0, redis.CPUCost, 1e-9)   // 5 * 30
	assert.InDelta(t, 60.0, redis.RAMCost, 1e-9)    // 2 * 30
	assert.InDelta(t, 210.0, redis.TotalCost, 1e-9) // 7 * 30
}

func TestParsePodBreakdown_FallsBackToMapKey(t *testing.T) {
	t.Parallel()

	resp := AllocationResponse{
		Data: []map[string]AllocationData{
			{
				"some-pod": {CPUCost: 1.0, RAMCost: 1.0, TotalCost: 2.0},
			},
		},
	}
	got := parsePodBreakdown(resp)
	require.Len(t, got, 1)
	assert.Equal(t, "some-pod", got[0].Name)
}

func TestParsePodBreakdown_AggregatesAcrossWindows(t *testing.T) {
	t.Parallel()

	resp := AllocationResponse{
		Data: []map[string]AllocationData{
			{"pod-a": {CPUCost: 2.0, RAMCost: 1.0, TotalCost: 3.0}},
			{"pod-a": {CPUCost: 3.0, RAMCost: 2.0, TotalCost: 5.0}},
		},
	}
	got := parsePodBreakdown(resp)
	require.Len(t, got, 1)
	assert.InDelta(t, 150.0, got[0].CPUCost, 1e-9)   // (2+3) * 30
	assert.InDelta(t, 240.0, got[0].TotalCost, 1e-9) // (3+5) * 30
}

// ---- GetPodAllocations ----

func TestGetPodAllocations_Success(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/allocation", r.URL.Path)
		assert.Equal(t, "pod", r.URL.Query().Get("aggregate"))
		assert.Equal(t, `namespace:"test-ns"`, r.URL.Query().Get("filter"))
		assert.Equal(t, "true", r.URL.Query().Get("includeRawAllocation"), "peaks are needed per pod")

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(AllocationResponse{
			Code: 200,
			Data: []map[string]AllocationData{
				{
					"redis-0": {
						CPUCost: 5.0, RAMCost: 2.0, TotalCost: 7.0,
						Properties: AllocationProperties{Pod: "redis-0", ControllerKind: "StatefulSet"},
					},
					"redis-1": {
						CPUCost: 5.0, RAMCost: 2.0, TotalCost: 7.0,
						Properties: AllocationProperties{Pod: "redis-1", ControllerKind: "StatefulSet"},
					},
				},
			},
		})
	}))
	defer srv.Close()

	client := NewClient(srv.URL, 5*time.Second, nil)
	allocations, err := client.GetPodAllocations(context.Background(), "test-ns")
	require.NoError(t, err)
	got := allocations.Pods()
	assert.Len(t, got, 2)

	var totalCost float64
	for _, p := range got {
		totalCost += p.TotalCost
	}
	assert.InDelta(t, 420.0, totalCost, 1e-9) // (7+7) * 30
}

func TestGetPodAllocations_Non200Response(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
	}))
	defer srv.Close()

	client := NewClient(srv.URL, 5*time.Second, nil)
	_, err := client.GetPodAllocations(context.Background(), "test-ns")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "404")
}

// ---- monthly projection from the measured period ----

func TestMonthlyFactor(t *testing.T) {
	t.Parallel()

	end := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name       string
		start, end time.Time
		want       float64
	}{
		{name: "full day", start: end.Add(-24 * time.Hour), end: end, want: 30},
		{name: "six hours", start: end.Add(-6 * time.Hour), end: end, want: 120},
		{name: "thirty minutes", start: end.Add(-30 * time.Minute), end: end, want: 1440},
		{name: "no start reported", end: end, want: 30},
		{name: "no end reported", start: end, want: 30},
		{name: "empty period", start: end, end: end, want: 30},
		{name: "end before start", start: end, end: end.Add(-time.Hour), want: 30},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.InDelta(t, tt.want, monthlyFactor(tt.start, tt.end), 1e-9)
		})
	}
}

func TestParseOpenCostResponse_NewNamespace_ScalesByMeasuredPeriod(t *testing.T) {
	t.Parallel()

	// The namespace has existed for 6 of the 24 queried hours: $1 over 6h is $120 a month,
	// not the $30 a fixed ×30 would give.
	queryEnd := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	queryStart := queryEnd.Add(-24 * time.Hour)
	resp := AllocationResponse{
		Data: []map[string]AllocationData{
			{"new-ns": {Start: queryEnd.Add(-6 * time.Hour), End: queryEnd, CPUCost: 0.6, RAMCost: 0.4, TotalCost: 1.0}},
		},
	}
	got := parseOpenCostResponse(resp, queryStart, queryEnd)

	assert.InDelta(t, 72.0, got.AllocationTotals.CPUCost, 1e-9)    // 0.6 * 120
	assert.InDelta(t, 48.0, got.AllocationTotals.MemoryCost, 1e-9) // 0.4 * 120
	assert.InDelta(t, 120.0, got.AllocationTotals.TotalCost, 1e-9)
	assert.InDelta(t, 6.0, got.MeasuredHours, 1e-9)
}

func TestParseOpenCostResponse_IgnoresVirtualEntriesForPeriod(t *testing.T) {
	t.Parallel()

	end := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	resp := AllocationResponse{
		Data: []map[string]AllocationData{{
			"new-ns":   {Start: end.Add(-6 * time.Hour), End: end, CPUCost: 1.0},
			"__idle__": {Start: end.Add(-24 * time.Hour), End: end},
		}},
	}
	got := parseOpenCostResponse(resp, end.Add(-24*time.Hour), end)

	assert.InDelta(t, 6.0, got.MeasuredHours, 1e-9)
	assert.InDelta(t, 120.0, got.AllocationTotals.CPUCost, 1e-9)
}

func TestParsePodBreakdown_ReplacedPod_SharesNamespacePeriod(t *testing.T) {
	t.Parallel()

	// The namespace is 12h old, and a sync replaced old-pod with new-pod 6h ago. Scaling each
	// pod by its own 6h would project both onto a full month and double the namespace; sharing
	// the namespace's 12h keeps the pods adding up to what the namespace costs.
	end := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	replacedAt := end.Add(-6 * time.Hour)
	resp := AllocationResponse{
		Data: []map[string]AllocationData{{
			"old-pod": {Start: end.Add(-12 * time.Hour), End: replacedAt, CPUCost: 0.5, TotalCost: 0.5},
			"new-pod": {Start: replacedAt, End: end, CPUCost: 0.5, TotalCost: 0.5},
		}},
	}
	got := parsePodBreakdown(resp)
	require.Len(t, got, 2)

	var total float64
	for _, p := range got {
		total += p.TotalCost
	}
	assert.InDelta(t, 60.0, total, 1e-9) // $1 over 12h
}

// Pods that came and went, like the jobs an Airflow worker launches, are not projected from their
// seconds of life: nothing is running at the end of the window, so it is the whole window.
func TestParsePodBreakdown_EndedPodsAreProjectedFromTheWholeWindow(t *testing.T) {
	t.Parallel()

	end := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	jobStart := end.Add(-10 * time.Hour)
	resp := AllocationResponse{
		Data: []map[string]AllocationData{{
			"job-1": {Start: jobStart, End: jobStart.Add(20 * time.Second), CPUCost: 0.0001, TotalCost: 0.0001},
		}},
		windowStart: end.Add(-24 * time.Hour),
		windowEnd:   end,
	}

	got := parsePodBreakdown(resp)
	require.Len(t, got, 1)
	assert.InDelta(t, 0.0001*30, got[0].TotalCost, 1e-9, "a day's cost projected onto a month, not 20 seconds' onto 30 days")

	// A job still running beside them does not date the period: the span from the first job is hours,
	// not the application's age.
	resp.Data[0]["job-2"] = AllocationData{Start: end.Add(-time.Hour), End: end, CPUCost: 1, TotalCost: 1}
	assert.InDelta(t, 30.0, monthlyFactor(measuredPeriod(resp)), 1e-9)

	// With every pod still running, the earliest start dates a young application.
	running := AllocationResponse{
		Data: []map[string]AllocationData{{
			"web-1": {Start: end.Add(-6 * time.Hour), End: end, CPUCost: 1, TotalCost: 1},
			"web-2": {Start: end.Add(-10 * time.Hour), End: end, CPUCost: 1, TotalCost: 1},
		}},
		windowStart: resp.windowStart,
		windowEnd:   end,
	}
	assert.InDelta(t, 720.0/10, monthlyFactor(measuredPeriod(running)), 1e-9)
}

// An always-on workload dates its application: a Deployment created an hour ago whose first pod was
// replaced by a rollout has an hour of data, so the ended pod must not stretch the period to the whole
// window and project the application a day too low. Jobs and pods without a controller still say
// nothing about the application's age.
func TestMeasuredPeriod_AnAlwaysOnWorkloadDatesAnApplicationWithEndedPods(t *testing.T) {
	t.Parallel()

	end := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	windowStart := end.Add(-24 * time.Hour)
	props := func(kind string) AllocationProperties { return AllocationProperties{ControllerKind: kind} }

	// A rollout one hour in: the first pod ended 20 minutes ago, its replacement runs.
	rollout := AllocationResponse{
		Data: []map[string]AllocationData{{
			"api-old": {Start: end.Add(-time.Hour), End: end.Add(-20 * time.Minute), Properties: props("deployment")},
			"api-new": {Start: end.Add(-20 * time.Minute), End: end, Properties: props("deployment")},
		}},
		windowStart: windowStart,
		windowEnd:   end,
	}
	assert.InDelta(t, 720.0, monthlyFactor(measuredPeriod(rollout)), 1e-9, "an hour of data projected onto a month")

	// A finished job beside a young Deployment: pods share one period, and the job would be priced
	// as a month of runs if it shrank to the Deployment's age, so the whole window stays.
	withJob := AllocationResponse{
		Data: []map[string]AllocationData{{
			"web": {Start: end.Add(-time.Hour), End: end, Properties: props("deployment")},
			"job": {Start: end.Add(-3 * time.Hour), End: end.Add(-2 * time.Hour), Properties: props("job")},
		}},
		windowStart: windowStart,
		windowEnd:   end,
	}
	assert.InDelta(t, 30.0, monthlyFactor(measuredPeriod(withJob)), 1e-9)

	// Only jobs and bare pods, as an Airflow worker launches: the whole window.
	jobs := AllocationResponse{
		Data: []map[string]AllocationData{{
			"job":  {Start: end.Add(-3 * time.Hour), End: end.Add(-2 * time.Hour), Properties: props("job")},
			"bare": {Start: end.Add(-time.Hour), End: end.Add(-30 * time.Minute)},
		}},
		windowStart: windowStart,
		windowEnd:   end,
	}
	assert.InDelta(t, 30.0, monthlyFactor(measuredPeriod(jobs)), 1e-9)

	// A mature application rolled out mid-window: OpenCost clamps the replaced pod's start to the
	// window, so it still dates the application to the whole window.
	matureRollout := AllocationResponse{
		Data: []map[string]AllocationData{{
			"api-old": {Start: windowStart, End: end.Add(-4 * time.Hour), Properties: props("deployment")},
			"api-new": {Start: end.Add(-4 * time.Hour), End: end, Properties: props("deployment")},
		}},
		windowStart: windowStart,
		windowEnd:   end,
	}
	assert.InDelta(t, 30.0, monthlyFactor(measuredPeriod(matureRollout)), 1e-9)

	// A Deployment that has run since the start of the window: the whole window.
	old := AllocationResponse{
		Data: []map[string]AllocationData{{
			"web": {Start: windowStart, End: end, Properties: props("deployment")},
			"job": {Start: end.Add(-3 * time.Hour), End: end.Add(-2 * time.Hour), Properties: props("job")},
		}},
		windowStart: windowStart,
		windowEnd:   end,
	}
	assert.InDelta(t, 30.0, monthlyFactor(measuredPeriod(old)), 1e-9)

	// A bare pod that has run the whole window beside a Deployment started an hour ago: its cost
	// covers the day, so the period does too (another application's pod in the same namespace).
	sharedNamespace := AllocationResponse{
		Data: []map[string]AllocationData{{
			"web":  {Start: end.Add(-time.Hour), End: end, Properties: props("deployment")},
			"bare": {Start: windowStart, End: end},
			"job":  {Start: end.Add(-3 * time.Hour), End: end.Add(-2 * time.Hour), Properties: props("job")},
		}},
		windowStart: windowStart,
		windowEnd:   end,
	}
	assert.InDelta(t, 30.0, monthlyFactor(measuredPeriod(sharedNamespace)), 1e-9)

	// A rollout an hour in beside a bare pod that ran the whole window: the pod's cost covers the day.
	rolloutBesideOldPod := AllocationResponse{
		Data: []map[string]AllocationData{{
			"api-old": {Start: end.Add(-time.Hour), End: end.Add(-20 * time.Minute), Properties: props("deployment")},
			"api-new": {Start: end.Add(-20 * time.Minute), End: end, Properties: props("deployment")},
			"bare":    {Start: windowStart, End: end},
		}},
		windowStart: windowStart,
		windowEnd:   end,
	}
	assert.InDelta(t, 30.0, monthlyFactor(measuredPeriod(rolloutBesideOldPod)), 1e-9)

	// Less than MinMeasuredPeriod of an always-on workload is too little to project from.
	fresh := AllocationResponse{
		Data: []map[string]AllocationData{{
			"web": {Start: end.Add(-time.Minute), End: end, Properties: props("deployment")},
			"job": {Start: end.Add(-3 * time.Hour), End: end.Add(-2 * time.Hour), Properties: props("job")},
		}},
		windowStart: windowStart,
		windowEnd:   end,
	}
	assert.InDelta(t, 30.0, monthlyFactor(measuredPeriod(fresh)), 1e-9)
}

// Kubecost reports its reconciliation with the cloud bill beside each cost, not in it: a pod's
// $2.99 of cross-zone network cost the provider never charged carries an adjustment of -$2.99, and
// Kubecost's own total is the sum.
func TestAllocationData_FoldsCostAdjustmentsIntoTheCosts(t *testing.T) {
	t.Parallel()

	var got AllocationData
	require.NoError(t, json.Unmarshal([]byte(`{
		"cpuCost": 0.33689, "cpuCostAdjustment": -0.24182,
		"ramCost": 0.06773, "ramCostAdjustment": -0.04862,
		"networkCost": 2.99116, "networkCostAdjustment": -2.99111,
		"totalCost": 0.11425
	}`), &got))

	assert.InDelta(t, 0.09507, got.CPUCost, 1e-9)
	assert.InDelta(t, 0.01911, got.RAMCost, 1e-9)
	assert.InDelta(t, 0.00005, got.NetworkCost, 1e-9)
	assert.InDelta(t, 0.11423, got.componentCost(), 1e-9, "Kubecost's own total, 0.11425, rounds each field on its own")
}

func TestParseChargebackEntries_ScalesByMeasuredPeriod(t *testing.T) {
	t.Parallel()

	end := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	alloc := AllocationResponse{
		Data: []map[string]AllocationData{{
			"team-a": {Start: end.Add(-12 * time.Hour), End: end, CPUCost: 1.0, TotalCost: 1.0},
		}},
	}
	got := parseChargebackEntries(alloc, SummaryAllocationResponse{})
	require.Len(t, got, 1)
	assert.InDelta(t, 60.0, got[0].TotalCost, 1e-9) // 1.0 * 720/12
}

// A workload that started an hour ago is projected from its own hour, not from the day the
// cluster's oldest workload has been running, as its namespace's record is.
func TestParseChargebackEntries_ScalesEachValueByItsOwnPeriod(t *testing.T) {
	t.Parallel()

	end := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	alloc := AllocationResponse{
		Data: []map[string]AllocationData{{
			"old":   {Start: end.Add(-24 * time.Hour), End: end, CPUCost: 2.4, TotalCost: 2.4},
			"young": {Start: end.Add(-time.Hour), End: end, CPUCost: 0.1, TotalCost: 0.1},
		}},
	}
	got := parseChargebackEntries(alloc, SummaryAllocationResponse{})
	require.Len(t, got, 2)
	byValue := map[string]float64{}
	for _, e := range got {
		byValue[e.LabelValue] = e.TotalCost
	}
	assert.InDelta(t, 72.0, byValue["old"], 1e-9)   // 2.4 * 720/24
	assert.InDelta(t, 72.0, byValue["young"], 1e-9) // 0.1 * 720/1
}

// A value OpenCost has seen for less than MinMeasuredPeriod is left out: seconds of data project its
// rounding onto dollars.
func TestParseChargebackEntries_LeavesOutValuesWithTooLittleData(t *testing.T) {
	t.Parallel()

	end := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	alloc := AllocationResponse{
		Data: []map[string]AllocationData{{
			"old":    {Start: end.Add(-24 * time.Hour), End: end, CPUCost: 2.4, TotalCost: 2.4},
			"enough": {Start: end.Add(-MinMeasuredPeriod), End: end, CPUCost: 0.00001, TotalCost: 0.00001},
			"new":    {Start: end.Add(-MinMeasuredPeriod + time.Second), End: end, CPUCost: 0.00001, TotalCost: 0.00001},
		}},
	}
	got := parseChargebackEntries(alloc, SummaryAllocationResponse{})
	values := make([]string, 0, len(got))
	for _, e := range got {
		values = append(values, e.LabelValue)
	}
	assert.ElementsMatch(t, []string{"old", "enough"}, values)
}

// A value whose period OpenCost doesn't report is kept and projected by the default factor, as
// monthlyFactor projects any unknown period.
func TestParseChargebackEntries_UnknownPeriodUsesDefaultFactor(t *testing.T) {
	t.Parallel()

	alloc := AllocationResponse{
		Data: []map[string]AllocationData{{"team-a": {CPUCost: 1.0, TotalCost: 1.0}}},
	}
	got := parseChargebackEntries(alloc, SummaryAllocationResponse{})
	require.Len(t, got, 1)
	assert.InDelta(t, defaultMonthlyFactor, got[0].TotalCost, 1e-9)
}

// A value's pods in several sets share its own period, the earliest start to the latest end, not the
// period of an older value beside it.
func TestParseChargebackEntries_ValuePeriodSpansItsPods(t *testing.T) {
	t.Parallel()

	end := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	alloc := AllocationResponse{
		Data: []map[string]AllocationData{
			{
				"old":    {Start: end.Add(-24 * time.Hour), End: end, CPUCost: 2.4, TotalCost: 2.4},
				"team-a": {Start: end.Add(-6 * time.Hour), End: end.Add(-time.Hour), CPUCost: 1.0, TotalCost: 1.0},
			},
			{"team-a": {Start: end.Add(-2 * time.Hour), End: end, CPUCost: 1.0, TotalCost: 1.0}},
		},
	}
	got := parseChargebackEntries(alloc, SummaryAllocationResponse{})
	require.Len(t, got, 2)
	byValue := map[string]float64{}
	for _, e := range got {
		byValue[e.LabelValue] = e.TotalCost
	}
	assert.InDelta(t, 240.0, byValue["team-a"], 1e-9) // 2.0 * 720/6
}

// roundedAllocation is a pod as OpenCost reports it ten minutes after it started: each field is
// rounded to five decimals on its own, so totalCost (0.00149) is not cpuCost + ramCost (0.00150).
func roundedAllocation(end time.Time) AllocationData {
	return AllocationData{
		Start:     end.Add(-10 * time.Minute),
		End:       end,
		CPUCost:   0.00132,
		RAMCost:   0.00018,
		TotalCost: 0.00149,
	}
}

func TestParsePodBreakdown_TotalIsTheSumOfItsParts(t *testing.T) {
	t.Parallel()

	end := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	pod := roundedAllocation(end)
	pod.PVCost = 0.00002
	pod.NetworkCost = 0.00001
	got := parsePodBreakdown(AllocationResponse{Data: []map[string]AllocationData{{"web-1": pod}}})
	require.Len(t, got, 1)

	// Ten minutes project onto a month by 4320: OpenCost's own total would give 6.4368, $0.04 short
	// of CPU + memory.
	assert.InDelta(t, 5.7024, got[0].CPUCost, 1e-9)
	assert.InDelta(t, 0.7776, got[0].RAMCost, 1e-9)
	assert.InDelta(t, (0.00132+0.00018+0.00002+0.00001)*4320, got[0].TotalCost, 1e-9, "storage and network stay in the total")
}

func TestParsePodBreakdown_ReportsStorageNetworkAndGPU(t *testing.T) {
	t.Parallel()

	end := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	pod := roundedAllocation(end)
	pod.PVCost = 0.00002
	pod.NetworkCost = 0.00001
	pod.LoadBalancerCost = 0.00003
	pod.GPUCost = 0.00004
	got := parsePodBreakdown(AllocationResponse{Data: []map[string]AllocationData{{"web-1": pod}}})
	require.Len(t, got, 1)

	// The columns a reader sees beside the total add up to it.
	p := got[0]
	assert.InDelta(t, 0.00002*4320, p.StorageCost, 1e-9)
	assert.InDelta(t, 0.00004*4320, p.NetworkCost, 1e-9, "load balancers count as network")
	assert.InDelta(t, 0.00004*4320, p.GPUCost, 1e-9)
	assert.InDelta(t, p.CPUCost+p.RAMCost+p.StorageCost+p.NetworkCost+p.GPUCost, p.TotalCost, 1e-9)
}

func TestParseChargebackEntries_TotalIsTheSumOfItsParts(t *testing.T) {
	t.Parallel()

	end := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	team := roundedAllocation(end)
	team.PVCost = 0.00002
	team.LoadBalancerCost = 0.00001
	team.GPUCost = 0.00004
	got := parseChargebackEntries(AllocationResponse{Data: []map[string]AllocationData{{"team-a": team}}}, SummaryAllocationResponse{})
	require.Len(t, got, 1)

	e := got[0]
	assert.InDelta(t, e.CPUCost+e.RAMCost+e.GPUCost+e.StorageCost+e.NetworkCost+e.LBCost, e.TotalCost, 1e-9)
	assert.InDelta(t, 0.00004*4320, e.GPUCost, 1e-9)
	assert.InDelta(t, (0.00132+0.00018+0.00002+0.00001+0.00004)*4320, e.TotalCost, 1e-9)
}

func TestParseOrphanedPods_TotalIsTheSumOfItsParts(t *testing.T) {
	t.Parallel()

	end := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	pod := AllocationData{Start: end.Add(-10 * time.Minute), End: end, PVCost: 0.00031, LoadBalancerCost: 0.00002, TotalCost: 0.00034}
	got := parseOrphanedPods(AllocationResponse{Data: []map[string]AllocationData{{"stuck-1": pod}}})
	require.Len(t, got, 1)

	assert.InDelta(t, 0.00031*4320, got[0].StorageCost, 1e-9)
	assert.InDelta(t, (0.00031+0.00002)*4320, got[0].TotalCost, 1e-9)
}

func TestParseDailyTimeSeries_TotalIsTheSumOfItsParts(t *testing.T) {
	t.Parallel()

	end := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	got := parseDailyTimeSeries(AllocationResponse{Data: []map[string]AllocationData{{"web-1": roundedAllocation(end)}}}, end.AddDate(0, 0, 2))
	require.Len(t, got, 1)

	assert.InDelta(t, got[0].CPUCost+got[0].MemoryCost, got[0].TotalCost, 1e-12)
}

// Kubecost keeps hourly data for a few days, then a day per entry, then a month per entry. A daily
// series asked over a period it has only consolidated comes back as one entry spanning the period,
// which must not be stored as the cost of its first day.
func TestParseDailyTimeSeries_SkipsConsolidatedBuckets(t *testing.T) {
	t.Parallel()

	day := time.Date(2026, 11, 17, 0, 0, 0, 0, time.UTC)
	month := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	got := parseDailyTimeSeries(AllocationResponse{Data: []map[string]AllocationData{
		{"web": {Start: month, End: month.AddDate(0, 1, 0), CPUCost: 30}},
		{"web": {Start: day, End: day.Add(24 * time.Hour), CPUCost: 1}},
	}}, day.AddDate(0, 0, 2))

	require.Len(t, got, 1)
	assert.Equal(t, "2026-11-17", got[0].Date)
}

// The hours a day's cost covers run from the first time its workload ran to the end of the day, so the
// day an application was created is told from a whole one.
func TestParseDailyTimeSeries_CoverageIsTheHoursFromTheFirstAlwaysOnActivityToTheEndOfTheDay(t *testing.T) {
	t.Parallel()

	day := func(d int, h, m int) time.Time { return time.Date(2026, 11, d, h, m, 0, 0, time.UTC) }
	deploy := AllocationProperties{ControllerKind: "Deployment"}
	cron := AllocationProperties{ControllerKind: "CronJob"}
	now := day(20, 15, 0)
	got := parseDailyTimeSeries(AllocationResponse{Data: []map[string]AllocationData{
		{"web": {Start: day(17, 15, 0), End: day(18, 0, 0), CPUCost: 1, Properties: deploy}}, // created at 15:00
		{"web": {Start: day(18, 0, 0), End: day(19, 0, 0), CPUCost: 1, Properties: deploy}},  // a whole day
		{"job": {Start: day(19, 2, 0), End: day(19, 2, 5), CPUCost: 1, Properties: cron}},    // a CronJob run at 02:00
		{"web": {Start: day(20, 0, 0), End: day(20, 15, 0), CPUCost: 1, Properties: deploy}}, // today, to now
		{
			"web":    {Start: day(21, 9, 0), End: day(22, 0, 0), CPUCost: 1, Properties: deploy},
			"backup": {Start: day(21, 2, 0), End: day(21, 2, 5), CPUCost: 1, Properties: cron},
		}, // a nightly job does not start the Deployment's day
		{"runner": {Start: day(22, 8, 0), End: day(22, 19, 0), CPUCost: 1}}, // ephemeral pods, no controller
	}}, day(23, 0, 0))

	hours := map[string]float64{}
	for _, d := range got {
		hours[d.Date] = d.CoverageHours
	}
	assert.InDelta(t, 9, hours["2026-11-17"], 1e-9, "from 15:00 to midnight")
	assert.InDelta(t, 24, hours["2026-11-18"], 1e-9)
	assert.Zero(t, hours["2026-11-19"], "a CronJob has no coverage: its first run says nothing about its creation")
	assert.InDelta(t, 24, hours["2026-11-20"], 1e-9, "a past day, to its end")
	assert.InDelta(t, 15, hours["2026-11-21"], 1e-9, "from the Deployment's start, not the job's")
	assert.Zero(t, hours["2026-11-22"], "ephemeral pods have no coverage")

	today := parseDailyTimeSeries(AllocationResponse{Data: []map[string]AllocationData{
		{"web": {Start: day(20, 0, 0), End: day(20, 15, 0), CPUCost: 1, Properties: deploy}},
	}}, now)
	require.Len(t, today, 1)
	assert.InDelta(t, 15, today[0].CoverageHours, 1e-9, "today: from the first activity to now")
}

func TestParseChargebackEntries_Efficiency(t *testing.T) {
	t.Parallel()

	end := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	alloc := AllocationResponse{Data: []map[string]AllocationData{{
		"requested":   {Start: end.Add(-24 * time.Hour), End: end, CPUCost: 0.3, RAMCost: 0.1},
		"cpu-only":    {Start: end.Add(-24 * time.Hour), End: end, CPUCost: 0.3, RAMCost: 0.1},
		"no-requests": {Start: end.Add(-24 * time.Hour), End: end, CPUCost: 0.3, RAMCost: 0.1},
		"unmeasured":  {Start: end.Add(-24 * time.Hour), End: end, CPUCost: 0.3, RAMCost: 0.1},
	}}}
	// OpenCost reports efficiency 1.0 for pods that use CPU and memory without requesting any, and
	// counts the unrequested memory of "cpu-only" as 100% efficient.
	summary := summaryResp(map[string]SummaryAllocationData{
		"requested": {
			CPUCoreRequestAverage: 1, CPUCoreUsageAverage: 0.4, CPUCost: 0.3,
			RAMByteRequestAverage: 512, RAMByteUsageAverage: 256, RAMCost: 0.1,
		},
		"cpu-only":    {CPUCoreRequestAverage: 1, CPUCoreUsageAverage: 0.4, CPUCost: 0.3, RAMByteUsageAverage: 256, RAMCost: 0.1},
		"no-requests": {CPUCoreUsageAverage: 0.4, CPUCost: 0.3, RAMByteUsageAverage: 256, RAMCost: 0.1},
	})
	byLabel := map[string]models.ChargebackEntry{}
	for _, e := range parseChargebackEntries(alloc, summary) {
		byLabel[e.LabelValue] = e
	}

	assert.InDelta(t, (0.4*0.3+0.5*0.1)/0.4, byLabel["requested"].Efficiency, 1e-9, "weighted by cost")
	assert.False(t, byLabel["requested"].NoRequests)
	assert.InDelta(t, 0.4, byLabel["cpu-only"].Efficiency, 1e-9, "memory without a request stays out")
	assert.False(t, byLabel["cpu-only"].NoRequests)
	assert.Zero(t, byLabel["no-requests"].Efficiency)
	assert.True(t, byLabel["no-requests"].NoRequests)
	assert.Zero(t, byLabel["unmeasured"].Efficiency)
	assert.False(t, byLabel["unmeasured"].NoRequests, "a value the summary lacks is not measured, not unrequested")
}

func TestParseSummaryResponse_ResourceWithoutRequestsStaysOutOfTheTotal(t *testing.T) {
	t.Parallel()

	// OpenCost would report 0.7 here (0.4 for CPU, 100% for unrequested memory, weighted by cost).
	got := parseSummaryResponse(summaryResp(map[string]SummaryAllocationData{
		"ns": {CPUCoreRequestAverage: 1, CPUCoreUsageAverage: 0.4, CPUCost: 0.2, RAMByteUsageAverage: 256, RAMCost: 0.2},
	}))
	require.NotNil(t, got)

	assert.InDelta(t, 0.4, got.TotalEfficiency, 1e-9)
}

func TestGetNamespaceCost_DecodesMeasuredPeriodFromWire(t *testing.T) {
	t.Parallel()

	// OpenCost's own wire format: start and end are RFC 3339 strings, with fractional
	// seconds on the end of the window.
	// The namespace is still running at the end of the window, so its own six hours are the period.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		end := time.Now().UTC().Truncate(time.Second)
		_, _ = w.Write([]byte(`{"code":200,"data":[{"new-ns":{` +
			`"start":"` + end.Add(-6*time.Hour).Format(time.RFC3339) + `","end":"` + end.Format("2006-01-02T15:04:05.000000000Z07:00") + `",` +
			`"cpuCost":0.5,"ramCost":0.5,"totalCost":1.0}}]}`))
	}))
	defer srv.Close()

	client := NewClient(srv.URL, 5*time.Second, nil)
	got, err := client.GetNamespaceCost(context.Background(), "new-ns")
	require.NoError(t, err)

	assert.InDelta(t, 6.0, got.MeasuredHours, 1e-9)
	assert.InDelta(t, 120.0, got.AllocationTotals.TotalCost, 1e-9)
}

// ---- GetLabelKeys ----

func TestGetLabelKeys_QueriesAutocompleteForTheNamespace(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/allocation/autocomplete", r.URL.Path)
		assert.Equal(t, "label", r.URL.Query().Get("field"))
		assert.Equal(t, `namespace:"payments"`, r.URL.Query().Get("filter"))

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":200,"data":{"data":` +
			`["team","app_kubernetes_io_name","kubernetes_io_hostname","pod_template_hash"]}}`))
	}))
	defer srv.Close()

	client := NewClient(srv.URL, 5*time.Second, nil)
	got, err := client.GetLabelKeys(context.Background(), "payments")
	require.NoError(t, err)
	assert.Equal(t, []string{"app_kubernetes_io_name", "team"}, got)
}

func TestGetLabelKeys_ClusterWideSendsNoFilter(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, hasFilter := r.URL.Query()["filter"]
		assert.False(t, hasFilter)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":200,"data":{"data":[]}}`))
	}))
	defer srv.Close()

	client := NewClient(srv.URL, 5*time.Second, nil)
	got, err := client.GetLabelKeys(context.Background(), "")
	require.NoError(t, err)
	assert.NotNil(t, got)
	assert.Empty(t, got)
}

func TestGetLabelKeys_Non200Response(t *testing.T) {
	t.Parallel()

	// OpenCost older than 1.120.3 has no autocomplete route.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "404 page not found", http.StatusNotFound)
	}))
	defer srv.Close()

	client := NewClient(srv.URL, 5*time.Second, nil)
	_, err := client.GetLabelKeys(context.Background(), "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "404")
}

func TestChargebackLabelKeys(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		keys []string
		want []string
	}{
		{
			name: "keeps labels teams set, sorted",
			keys: []string{"team", "app", "cost_center", "app_kubernetes_io_part_of", "helm_sh_chart"},
			want: []string{"app", "app_kubernetes_io_part_of", "cost_center", "helm_sh_chart", "team"},
		},
		{
			name: "drops node and namespace labels",
			keys: []string{
				"kubernetes_io_hostname", "kubernetes_io_metadata_name", "beta_kubernetes_io_arch",
				"node_kubernetes_io_instance_type", "node_role_kubernetes_io_control_plane",
				"topology_kubernetes_io_zone", "eks_amazonaws_com_nodegroup", "karpenter_sh_capacity_type",
				"team",
			},
			want: []string{"team"},
		},
		{
			name: "drops controller bookkeeping",
			keys: []string{
				"controller_revision_hash", "pod_template_hash", "pod_template_generation", "controller_uid",
				"job_name", "batch_kubernetes_io_job_name", "apps_kubernetes_io_pod_index",
				"statefulset_kubernetes_io_pod_name", "providerID", "app",
			},
			want: []string{"app"},
		},
		{
			name: "removes duplicates and empty keys",
			keys: []string{"team", "", "team"},
			want: []string{"team"},
		},
		{
			name: "nothing left is an empty list, not nil",
			keys: []string{"pod_template_hash"},
			want: []string{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, chargebackLabelKeys(tt.keys))
		})
	}
}

// ---- window parameter ----

// OpenCost rejects a window carrying a UTC offset (2026-10-01T18:43:58+03:00) as an "illegal
// window", so every request must write both ends in UTC whatever the backend's time zone. The
// test sets time.Local, so it must not run in parallel with tests that read the local zone.
func TestRequests_WriteWindowInUTC(t *testing.T) {
	athens := time.FixedZone("EEST", 3*60*60)
	saved := time.Local
	time.Local = athens
	t.Cleanup(func() { time.Local = saved })

	var mu sync.Mutex
	var windows []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		windows = append(windows, r.URL.Query().Get("window"))
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/allocation/summary":
			_, _ = w.Write([]byte(`{"code":200,"data":{"sets":[]}}`))
		case "/allocation/autocomplete":
			_, _ = w.Write([]byte(`{"code":200,"data":{"data":[]}}`))
		default:
			_, _ = w.Write([]byte(`{"code":200,"data":[]}`))
		}
	}))
	defer srv.Close()

	client := NewClient(srv.URL, 5*time.Second, nil)
	calls := map[string]struct {
		call     func() error
		requests int
	}{
		"GetNamespaceCost": {func() error { _, err := client.GetNamespaceCost(t.Context(), "ns"); return err }, 1},
		"GetNamespaceSummary": {
			func() error { _, err := client.GetNamespaceSummary(t.Context(), "ns"); return err }, 1,
		},
		"GetPodAllocations": {func() error { _, err := client.GetPodAllocations(t.Context(), "ns"); return err }, 1},
		"GetOrphanedPods":   {func() error { _, err := client.GetOrphanedPods(t.Context(), "ns"); return err }, 1},
		"GetChargeback": {
			func() error { _, err := client.GetChargeback(t.Context(), "team", "ns"); return err }, 2,
		},
		"GetLabelKeys": {func() error { _, err := client.GetLabelKeys(t.Context(), "ns"); return err }, 1},
	}

	for name, tc := range calls {
		t.Run(name, func(t *testing.T) {
			mu.Lock()
			windows = nil
			mu.Unlock()

			require.NoError(t, tc.call())

			mu.Lock()
			defer mu.Unlock()
			require.Len(t, windows, tc.requests)
			for _, window := range windows {
				start, end, ok := strings.Cut(window, ",")
				require.True(t, ok, window)
				assert.True(t, strings.HasSuffix(start, "Z"), "window start not in UTC: %s", window)
				assert.True(t, strings.HasSuffix(end, "Z"), "window end not in UTC: %s", window)
			}
		})
	}
}

// ---- dayWindow ----

func TestDayWindow(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 10, 3, 17, 42, 31, 0, time.UTC)
	date := func(s string) time.Time {
		d, err := time.Parse(time.DateOnly, s)
		require.NoError(t, err)
		return d
	}
	for _, tt := range []struct {
		name     string
		from, to time.Time
		want     string
	}{
		{"a past range ends after its last day", date("2026-09-01"), date("2026-09-30"), "2026-09-01T00:00:00Z,2026-10-01T00:00:00Z"},
		{"a range reaching today ends now", date("2026-10-01"), date("2026-10-31"), "2026-10-01T00:00:00Z,2026-10-03T17:42:00Z"},
		{"only the dates count", date("2026-09-01").Add(13 * time.Hour), date("2026-09-02").Add(5 * time.Hour), "2026-09-01T00:00:00Z,2026-09-03T00:00:00Z"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, dayWindow(tt.from, tt.to, now))
		})
	}

	// Just after midnight a range starting today still covers a moment, not nothing.
	justAfterMidnight := time.Date(2026, 10, 3, 0, 0, 20, 0, time.UTC)
	assert.Equal(t, "2026-10-03T00:00:00Z,2026-10-03T00:01:00Z", dayWindow(date("2026-10-03"), date("2026-10-03"), justAfterMidnight))
}

// ---- GetContainerAllocations ----

func TestGetContainerAllocations_OneEntryPerContainerOfEachPod(t *testing.T) {
	t.Parallel()

	day := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
	var query url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.Query()
		_ = json.NewEncoder(w).Encode(AllocationResponse{Code: 200, Data: []map[string]AllocationData{{
			"web-1/web": {
				Start: day, End: day.Add(24 * time.Hour),
				Minutes: 1440, CPUCoreRequestAverage: 0.5, CPUCoreUsageAverage: 0.05, CPUCoreHours: 12, CPUCost: 0.38,
				RAMByteRequestAverage: 1 << 30, RAMByteUsageAverage: 300 << 20, RAMByteLimitAverage: 512 << 20, RAMByteHours: 24 << 30, RAMCost: 0.1,
				Properties: AllocationProperties{Pod: "web-1", Container: "web", ControllerKind: "deployment", Controller: "web"},
			},
			"web-1/istio-proxy": {Minutes: 720, Properties: AllocationProperties{Pod: "web-1", Container: "istio-proxy", ControllerKind: "deployment", Controller: "web"}},
			"__idle__":          {CPUCost: 5},
			"lonely":            {Properties: AllocationProperties{Pod: "lonely"}},
		}}})
	}))
	defer srv.Close()

	got, err := NewClient(srv.URL, 5*time.Second, nil).GetContainerAllocations(context.Background(), "shop")

	require.NoError(t, err)
	assert.Equal(t, "pod,container", query.Get("aggregate"))
	assert.Equal(t, `namespace:"shop"`, query.Get("filter"))
	require.Len(t, got, 2, "virtual entries and allocations without a container are left out")
	assert.Equal(t, "istio-proxy", got[0].Container)
	assert.InDelta(t, 12, got[0].Hours, 1e-9)
	web := got[1]
	assert.Equal(t, models.ContainerAllocation{
		Pod: "web-1", Container: "web", ControllerKind: "deployment", Controller: "web", Hours: 24, Start: day, End: day.Add(24 * time.Hour),
		CPURequestCores: 0.5, CPUUsageCores: 0.05, RAMRequestBytes: 1 << 30, RAMUsageBytes: 300 << 20, RAMLimitBytes: 512 << 20,
		CPUCoreHours: 12, RAMByteHours: 24 << 30, CPUCost: 0.38, RAMCost: 0.1,
	}, web)
}

func TestGetClusterRate_AveragesWhatEveryNamespaceWasCharged(t *testing.T) {
	t.Parallel()

	var query url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.Query()
		_ = json.NewEncoder(w).Encode(AllocationResponse{Code: 200, Data: []map[string]AllocationData{{
			"shop":     {CPUCoreHours: 30, CPUCost: 0.9, RAMByteHours: 60 << 30, RAMCost: 0.3},
			"payments": {CPUCoreHours: 10, CPUCost: 0.7, RAMByteHours: 40 << 30, RAMCost: 0.7},
			"refunds":  {CPUCoreHours: 10, CPUCost: -0.7, RAMByteHours: 40 << 30, RAMCost: 0.7},
			"__idle__": {CPUCoreHours: 100, CPUCost: 9, RAMByteHours: 100 << 30, RAMCost: 9},
		}}})
	}))
	defer srv.Close()

	rate, ok, err := NewClient(srv.URL, 5*time.Second, nil).GetClusterRate(context.Background())

	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "namespace", query.Get("aggregate"))
	assert.Empty(t, query.Get("filter"))
	assert.InDelta(t, 1.6/40, rate.CPUPerCoreHour, 1e-12, "idle cost and a negative cost are no workload's rate")
	assert.InDelta(t, 0.01, rate.RAMPerByteHour*(1<<30), 1e-12)
}

func TestGetClusterRate_NotKnownWhenNothingWasCharged(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(AllocationResponse{Code: 200, Data: []map[string]AllocationData{{
			"__idle__": {CPUCost: 5},
			"shop":     {CPUCoreHours: 10, RAMByteHours: 10 << 30, RAMCost: 0.01},
		}}})
	}))
	defer srv.Close()

	_, ok, err := NewClient(srv.URL, 5*time.Second, nil).GetClusterRate(context.Background())

	require.NoError(t, err)
	assert.False(t, ok)
}

func TestGetClusterRate_ReportsAFailedRequest(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer srv.Close()

	_, _, err := NewClient(srv.URL, 5*time.Second, nil).GetClusterRate(context.Background())

	require.Error(t, err)
}

// ---- GetClusterOverhead ----

// assetsFixture is GET /assets as OpenCost 1.121.3 (Helm chart 2.5.33) returns it: one set of
// assets keyed by their properties, not a list of sets keyed by type.
const assetsFixture = `{
  "code": 200,
  "data": {
    "AWS/__undefined__/__undefined__/Compute/prod/Node/Kubernetes/i-0abc/ip-10-0-1-5": {
      "type": "Node",
      "properties": {"category": "Compute", "provider": "AWS", "service": "Kubernetes", "cluster": "prod", "name": "ip-10-0-1-5", "providerID": "i-0abc"},
      "labels": {},
      "window": {"start": "2026-10-23T00:00:00Z", "end": "2026-10-24T00:00:00Z"},
      "start": "2026-10-23T00:00:00Z",
      "end": "2026-10-24T00:00:00Z",
      "minutes": 1440,
      "totalCost": 9.5
    },
    "AWS/__undefined__/__undefined__/Management/prod/ClusterManagement/Kubernetes/__undefined__/__undefined__": {
      "type": "ClusterManagement",
      "properties": {"category": "Management", "provider": "AWS", "service": "Kubernetes", "cluster": "prod"},
      "labels": {},
      "window": {"start": "2026-10-23T00:00:00Z", "end": "2026-10-24T00:00:00Z"},
      "start": "2026-10-23T00:00:00Z",
      "end": "2026-10-24T00:00:00Z",
      "minutes": 1440,
      "totalCost": 2.4
    }
  }
}`

func TestGetClusterOverhead_FindsClusterManagementByType(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/assets", r.URL.Path)
		assert.Equal(t, "24h", r.URL.Query().Get("window"))
		assert.Empty(t, r.URL.Query().Get("aggregate"), "OpenCost ignores aggregate on /assets")

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(assetsFixture))
	}))
	defer srv.Close()

	client := NewClient(srv.URL, 5*time.Second, nil)
	got, err := client.GetClusterOverhead(context.Background())
	require.NoError(t, err)

	// $2.40 over 24 hours projects to $72 a month; the node's cost is not part of it.
	assert.InDelta(t, 72.0, got.ControlPlaneCost, 1e-9)
	assert.Equal(t, "AWS", got.Provider)
	assert.Equal(t, "prod", got.Cluster)
}

func TestGetClusterOverhead_NoClusterManagement_ReturnsZero(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code": 200, "data": {
			"__undefined__/__undefined__/__undefined__/Compute/local/Node/Kubernetes/__undefined__/k3d-node": {
				"type": "Node", "properties": {"category": "Compute", "cluster": "local"}, "totalCost": 0.8
			}
		}}`))
	}))
	defer srv.Close()

	client := NewClient(srv.URL, 5*time.Second, nil)
	got, err := client.GetClusterOverhead(context.Background())
	require.NoError(t, err)
	assert.Equal(t, &models.ClusterOverhead{}, got)
}

func TestGetClusterOverhead_EmptySet_ReturnsZero(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code": 200, "data": {}}`))
	}))
	defer srv.Close()

	client := NewClient(srv.URL, 5*time.Second, nil)
	got, err := client.GetClusterOverhead(context.Background())
	require.NoError(t, err)
	assert.Equal(t, &models.ClusterOverhead{}, got)
}

func TestGetClusterOverhead_SeveralClusterManagementAssets_AddsFees(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code": 200, "data": {
			"GCP/__undefined__/__undefined__/Management/prod/ClusterManagement/Kubernetes/__undefined__/__undefined__": {
				"type": "ClusterManagement", "properties": {"provider": "GCP", "cluster": "prod"},
				"start": "2026-10-23T00:00:00Z", "end": "2026-10-24T00:00:00Z", "totalCost": 2.4
			},
			"AWS/__undefined__/__undefined__/Management/prod/ClusterManagement/Kubernetes/__undefined__/__undefined__": {
				"type": "ClusterManagement", "properties": {"provider": "AWS", "cluster": "prod"},
				"start": "2026-10-23T00:00:00Z", "end": "2026-10-24T00:00:00Z", "totalCost": 1.2
			}
		}}`))
	}))
	defer srv.Close()

	client := NewClient(srv.URL, 5*time.Second, nil)
	got, err := client.GetClusterOverhead(context.Background())
	require.NoError(t, err)

	assert.InDelta(t, 108.0, got.ControlPlaneCost, 1e-9)
	// The first key in sorted order names the provider, whatever order the map is read in.
	assert.Equal(t, "AWS", got.Provider)
	assert.Equal(t, "prod", got.Cluster)
}

func TestGetClusterOverhead_Non200Response(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "Error getting assets: boom", http.StatusInternalServerError)
	}))
	defer srv.Close()

	client := NewClient(srv.URL, 5*time.Second, nil)
	_, err := client.GetClusterOverhead(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "500")
}

// The parts of the network cost shrink with the adjustment, so they still add up to it.
func TestAllocationData_ScalesNetworkPartsWithTheirAdjustment(t *testing.T) {
	t.Parallel()

	var got AllocationData
	require.NoError(t, json.Unmarshal([]byte(`{
		"networkCost": 7.77333, "networkCrossZoneCost": 7.77286, "networkInternetCost": 0.00047,
		"networkCostAdjustment": -7.77318
	}`), &got))

	assert.InDelta(t, 0.00015, got.NetworkCost, 1e-9)
	assert.InDelta(t, got.NetworkCost, got.NetworkCrossZoneCost+got.NetworkInternetCost, 1e-9)
	assert.Less(t, got.NetworkCrossZoneCost, 0.001)
}

// The volumes an allocation lists carry their own costs, which the PV adjustment corrects with the
// allocation's: otherwise an application's share of the unmounted volumes would be priced apart from
// the entry that holds them.
func TestAllocationData_ScalesVolumeCostsWithTheirAdjustment(t *testing.T) {
	t.Parallel()

	var got AllocationData
	require.NoError(t, json.Unmarshal([]byte(`{
		"pvCost": 10, "pvCostAdjustment": -2.5,
		"pvs": {"cluster=c:name=pv-a": {"cost": 6}, "cluster=c:name=pv-b": {"cost": 4}}
	}`), &got))

	assert.InDelta(t, 7.5, got.PVCost, 1e-9)
	assert.InDelta(t, 4.5, got.PVs["cluster=c:name=pv-a"].Cost, 1e-9)
	assert.InDelta(t, 3.0, got.PVs["cluster=c:name=pv-b"].Cost, 1e-9)
	assert.InDelta(t, got.PVCost, got.PVs["cluster=c:name=pv-a"].Cost+got.PVs["cluster=c:name=pv-b"].Cost, 1e-9)
}

func TestOwnedControllers_KubecostReportsNoControllerKind(t *testing.T) {
	t.Parallel()

	resp := AllocationResponse{Data: []map[string]AllocationData{{
		"__idle__":                {Properties: AllocationProperties{Controller: "__idle__"}},
		"argo-rollouts":           {Properties: AllocationProperties{Controller: "argo-rollouts"}, CPUCost: 1},
		"argo-rollouts-dashboard": {Properties: AllocationProperties{Controller: "argo-rollouts-dashboard"}, CPUCost: 2},
	}}}
	resources := models.ManagedResources{{Kind: "Deployment", Name: "argo-rollouts", Namespace: "argo-rollouts"}}

	owned := ownedControllers(resp, "argo-rollouts", resources)

	require.Len(t, owned.Data, 1)
	assert.Equal(t, []string{"argo-rollouts"}, slices.Collect(maps.Keys(owned.Data[0])), "only the application's controller, not the idle entry or its neighbour")
}

func TestOwnedControllers_KeepsMatchingByKindWhenTheBackendReportsIt(t *testing.T) {
	t.Parallel()

	resp := AllocationResponse{Data: []map[string]AllocationData{{
		"web": {Properties: AllocationProperties{Controller: "web", ControllerKind: "statefulset"}},
	}}}
	resources := models.ManagedResources{{Kind: "Deployment", Name: "web", Namespace: "shop"}}

	owned := ownedControllers(resp, "shop", resources)

	assert.Empty(t, owned.Data[0], "a StatefulSet named like the Deployment is not its")
}

func TestOwnedDailyPods_FollowTheRulesOfTheCurrentCost(t *testing.T) {
	resources := models.ManagedResources{
		{Kind: "StatefulSet", Namespace: "kc", Name: "keycloak-x-pf-keycloakx"},
		{Kind: "Cluster", Namespace: "kc", Name: "keycloak-database"},
	}
	day := map[string]AllocationData{
		"keycloak-x-pf-keycloakx-0": {Properties: AllocationProperties{Namespace: "kc", Pod: "keycloak-x-pf-keycloakx-0", Controller: "keycloak-x-pf-keycloakx"}, CPUCost: 1},
		"keycloak-database-1":       {Properties: AllocationProperties{Namespace: "kc", Pod: "keycloak-database-1", Labels: map[string]string{"cnpg.io/cluster": "keycloak-database"}}, CPUCost: 2},
		"other-0":                   {Properties: AllocationProperties{Namespace: "kc", Pod: "other-0"}, CPUCost: 4},
		"kc-unmounted-pvcs":         {Properties: AllocationProperties{Namespace: "kc", Pod: "kc-unmounted-pvcs"}, PVCost: 3},
		"__idle__":                  {CPUCost: 8},
	}
	resp := AllocationResponse{Data: []map[string]AllocationData{day}}

	keys := func(sole bool) []string {
		return slices.Sorted(maps.Keys(ownedDailyPods(resp, "kc", resources.PodOwners(), Neighbours{Sole: sole}).Data[0]))
	}
	if got, want := keys(false), []string{"keycloak-database-1", "keycloak-x-pf-keycloakx-0"}; !slices.Equal(got, want) {
		t.Fatalf("with several applications kept %v, want %v", got, want)
	}
	if got := keys(true); !slices.Contains(got, "kc-unmounted-pvcs") || slices.Contains(got, "__idle__") {
		t.Fatalf("the only application must own the unmounted volumes and never the idle entry, kept %v", got)
	}
}

func TestWindowLimitDays_ReadsKubecostsRefusal(t *testing.T) {
	refusal := stderrors.New("opencost returned status 402: Enterprise feature: requested window of 2026-10-26T00:00:00Z,2026-11-24T10:54:00Z is greater than maximum of 360h0m0s")
	if got := windowLimitDays(refusal); got != 14 {
		t.Fatalf("limit = %d days, want 14", got)
	}
	if got := windowLimitDays(stderrors.New("opencost returned status 500: boom")); got != 0 {
		t.Fatalf("limit = %d days for another error, want 0", got)
	}
}

func TestParseDailyTimeSeries_LeavesOutTheClustersIdleEntry(t *testing.T) {
	start := time.Date(2026, 11, 23, 0, 0, 0, 0, time.UTC)
	resp := AllocationResponse{Data: []map[string]AllocationData{{
		"__idle__":             {Start: start, End: start.Add(24 * time.Hour), CPUCost: 17.6},
		"team-data-df1-prdata": {Start: start, End: start.Add(24 * time.Hour), CPUCost: 12},
	}}}

	days := parseDailyTimeSeries(resp, start.AddDate(0, 0, 2))

	if len(days) != 1 || days[0].CPUCost != 12 || days[0].TotalCost != 12 {
		t.Fatalf("days = %+v, want the namespace's 12 without idle", days)
	}
}
