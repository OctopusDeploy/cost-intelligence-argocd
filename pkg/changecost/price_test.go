package changecost

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/OctopusDeploy/cost-intelligence-argocd/pkg/models"
)

const (
	gib = float64(1 << 30)
	ns  = "shop"
)

// run is a container of a pod that OpenCost measured, charged at cpuRate per core-hour and ramRate
// per GiB-hour for the larger of request and usage.
func run(kind, controller, pod, container string, hours, cpuReq, ramReqGiB, cpuUse, ramUseGiB, cpuRate, ramRate float64) models.ContainerAllocation {
	coreHours := math.Max(cpuReq, cpuUse) * hours
	byteHours := math.Max(ramReqGiB, ramUseGiB) * gib * hours
	return models.ContainerAllocation{
		Pod: pod, Container: container, ControllerKind: kind, Controller: controller, Hours: hours,
		CPURequestCores: cpuReq, CPUUsageCores: cpuUse, RAMRequestBytes: ramReqGiB * gib, RAMUsageBytes: ramUseGiB * gib,
		CPUCoreHours: coreHours, RAMByteHours: byteHours,
		CPUCost: coreHours * cpuRate, RAMCost: byteHours / gib * ramRate,
	}
}

// measured is the namespace as OpenCost saw it over the last day: checkout-api's two pods at $0.02
// per core-hour and $0.005 per GiB-hour, cart's one at $0.06 and $0.015, so the namespace averages
// $0.04 and $0.01. A run of the export CronJob took two hours, at $0.04 and $0.01.
func measured() []models.ContainerAllocation {
	return []models.ContainerAllocation{
		run("deployment", "checkout-api", "checkout-api-a", "api", 24, 0.5, 1, 0.1, 0.5, 0.02, 0.005),
		run("deployment", "checkout-api", "checkout-api-b", "api", 24, 0.5, 1, 0.1, 0.5, 0.02, 0.005),
		run("deployment", "cart", "cart-a", "cart", 24, 1, 2, 0.2, 1, 0.06, 0.015),
		run("job", "export-29000000", "export-29000000-x", "export", 2, 1, 1, 0.2, 0.5, 0.04, 0.01),
	}
}

// app owns checkout-api and the export CronJob, but not cart, another application's.
var app = models.ManagedResources{
	{Kind: "Deployment", Name: "checkout-api", Namespace: ns},
	{Kind: "CronJob", Name: "export", Namespace: ns},
}

// at places a run in the day, from hour from to hour from + its hours.
func at(c models.ContainerAllocation, from float64) models.ContainerAllocation {
	day := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
	c.Start = day.Add(time.Duration(from * float64(time.Hour)))
	c.End = c.Start.Add(time.Duration(c.Hours * float64(time.Hour)))
	return c
}

func deployment(name string, replicas *int, containers ...models.ContainerSpec) models.WorkloadSpec {
	return models.WorkloadSpec{Kind: "Deployment", Name: name, Replicas: replicas, Containers: containers}
}

func container(name string, cpu, ramGiB float64) models.ContainerSpec {
	return models.ContainerSpec{Name: name, Requests: models.Resources{CPUCores: cpu, MemoryBytes: ramGiB * gib}}
}

func input() Input {
	return Input{Namespace: ns, App: app, Containers: measured()}
}

func TestPrice(t *testing.T) {
	t.Parallel()

	api := container("api", 0.5, 1)
	tests := []struct {
		name       string
		base, head []models.WorkloadSpec
		in         func(*Input)
		change     string
		basis      string
		monthly    *float64 // nil: not priced
		autoscaled bool
	}{
		{
			// $0.02 × 0.5 cores + $0.005 × 1 GiB = $0.015 a pod-hour; two more pods for 720 hours.
			name:   "more replicas, at the workload's own rate",
			base:   []models.WorkloadSpec{deployment("checkout-api", new(2), api)},
			head:   []models.WorkloadSpec{deployment("checkout-api", new(4), api)},
			change: models.WorkloadChanged, basis: models.BasisMeasured, monthly: new(21.6),
		},
		{
			// It uses 0.1 cores, so a request of 0.05 is billed at 0.1: $0.007 a pod-hour instead of $0.015.
			name:   "a smaller request is billed at what the container uses",
			base:   []models.WorkloadSpec{deployment("checkout-api", new(2), api)},
			head:   []models.WorkloadSpec{deployment("checkout-api", new(2), container("api", 0.05, 1))},
			change: models.WorkloadChanged, basis: models.BasisMeasured, monthly: new(-11.52),
		},
		{
			// $0.02 × 0.1 + $0.005 × 0.125 = $0.002625 a pod-hour, never measured, so billed at its request.
			name:   "a new container in a workload that runs",
			base:   []models.WorkloadSpec{deployment("checkout-api", new(2), api)},
			head:   []models.WorkloadSpec{deployment("checkout-api", new(2), api, container("proxy", 0.1, 0.125))},
			change: models.WorkloadChanged, basis: models.BasisMeasured, monthly: new(3.78),
		},
		{
			name:   "a removed workload",
			base:   []models.WorkloadSpec{deployment("checkout-api", new(2), api)},
			change: models.WorkloadRemoved, basis: models.BasisMeasured, monthly: new(-21.6),
		},
		{
			// $0.04 × 0.25 + $0.01 × 0.25 = $0.0125 a pod-hour, two pods.
			name:   "a new workload, at the namespace's rate",
			head:   []models.WorkloadSpec{deployment("checkout-worker", new(2), container("worker", 0.25, 0.25))},
			change: models.WorkloadAdded, basis: models.BasisNamespace, monthly: new(18.0),
		},
		{
			// $0.03 × 0.25 + $0.004 × 0.25 = $0.0085 a pod-hour, two pods.
			name: "a new workload in a namespace with nothing measured, at the cluster's rate",
			head: []models.WorkloadSpec{deployment("checkout-worker", new(2), container("worker", 0.25, 0.25))},
			in: func(in *Input) {
				in.Containers = nil
				in.ClusterRate = &models.Rate{CPUPerCoreHour: 0.03, RAMPerByteHour: 0.004 / gib}
			},
			change: models.WorkloadAdded, basis: models.BasisCluster, monthly: new(12.24),
		},
		{
			name:   "a new workload with no rate at all",
			head:   []models.WorkloadSpec{deployment("checkout-worker", new(2), container("worker", 0.25, 0.25))},
			in:     func(in *Input) { in.Containers = nil },
			change: models.WorkloadAdded, basis: models.BasisNone,
		},
		{
			// Replicas left out of the manifest are one: $0.015 × 720.
			name:   "replicas left out are one",
			base:   []models.WorkloadSpec{deployment("checkout-api", new(2), api)},
			head:   []models.WorkloadSpec{deployment("checkout-api", nil, api)},
			change: models.WorkloadChanged, basis: models.BasisMeasured, monthly: new(-10.8),
		},
		{
			// The pods of another application are no measure of this one's workload, even by name.
			name:   "a workload the application does not own is priced as new",
			base:   []models.WorkloadSpec{deployment("cart", new(1), container("cart", 1, 2))},
			head:   []models.WorkloadSpec{deployment("cart", new(2), container("cart", 1, 2))},
			change: models.WorkloadChanged, basis: models.BasisNamespace, monthly: new(43.2),
		},
		{
			// It ran 2 hours of 24: 1/12 of a pod on average. $0.05 a pod-hour before, $0.03 after.
			name:   "a CronJob, scaled from its measured runs",
			base:   []models.WorkloadSpec{{Kind: "CronJob", Name: "export", Containers: []models.ContainerSpec{container("export", 1, 1)}}},
			head:   []models.WorkloadSpec{{Kind: "CronJob", Name: "export", Containers: []models.ContainerSpec{container("export", 0.5, 1)}}},
			change: models.WorkloadChanged, basis: models.BasisMeasured, monthly: new(-1.2),
		},
		{
			name:   "a CronJob that has not run",
			head:   []models.WorkloadSpec{{Kind: "CronJob", Name: "import", Containers: []models.ContainerSpec{container("import", 1, 1)}}},
			change: models.WorkloadAdded, basis: models.BasisNone,
		},
		{
			name:   "a DaemonSet that has not run",
			head:   []models.WorkloadSpec{{Kind: "DaemonSet", Name: "agent", Containers: []models.ContainerSpec{container("agent", 0.1, 0.1)}}},
			change: models.WorkloadAdded, basis: models.BasisNone,
		},
		{
			// Two pods measured, whatever the manifest's replicas: $0.01 more a pod-hour.
			name:   "an autoscaled workload keeps the pods it was measured with",
			base:   []models.WorkloadSpec{{Kind: "Deployment", Name: "checkout-api", Replicas: new(5), Autoscaled: true, Containers: []models.ContainerSpec{api}}},
			head:   []models.WorkloadSpec{{Kind: "Deployment", Name: "checkout-api", Replicas: new(9), Autoscaled: true, Containers: []models.ContainerSpec{container("api", 1, 1)}}},
			change: models.WorkloadChanged, basis: models.BasisMeasured, monthly: new(14.4), autoscaled: true,
		},
		{
			// Rolled out at noon: four pods ran twelve hours each, two at a time. $0.01 more a pod-hour.
			name: "an autoscaled workload rolled out during the day",
			base: []models.WorkloadSpec{{Kind: "Deployment", Name: "checkout-api", Autoscaled: true, Containers: []models.ContainerSpec{api}}},
			head: []models.WorkloadSpec{{Kind: "Deployment", Name: "checkout-api", Autoscaled: true, Containers: []models.ContainerSpec{container("api", 1, 1)}}},
			in: func(in *Input) {
				in.Containers = []models.ContainerAllocation{
					at(run("deployment", "checkout-api", "checkout-api-a", "api", 12, 0.5, 1, 0.1, 0.5, 0.02, 0.005), 0),
					at(run("deployment", "checkout-api", "checkout-api-b", "api", 12, 0.5, 1, 0.1, 0.5, 0.02, 0.005), 0),
					at(run("deployment", "checkout-api", "checkout-api-c", "api", 12, 0.5, 1, 0.1, 0.5, 0.02, 0.005), 12),
					at(run("deployment", "checkout-api", "checkout-api-d", "api", 12, 0.5, 1, 0.1, 0.5, 0.02, 0.005), 12),
				}
			},
			change: models.WorkloadChanged, basis: models.BasisMeasured, monthly: new(14.4), autoscaled: true,
		},
		{
			// Started six hours ago with two pods: two pods, not half of one.
			name: "a DaemonSet younger than a day",
			base: []models.WorkloadSpec{{Kind: "DaemonSet", Name: "checkout-api", Containers: []models.ContainerSpec{api}}},
			head: []models.WorkloadSpec{{Kind: "DaemonSet", Name: "checkout-api", Containers: []models.ContainerSpec{container("api", 1, 1)}}},
			in: func(in *Input) {
				in.App = models.ManagedResources{{Kind: "DaemonSet", Name: "checkout-api", Namespace: ns}}
				in.Containers = []models.ContainerAllocation{
					at(run("daemonset", "checkout-api", "checkout-api-a", "api", 6, 0.5, 1, 0.1, 0.5, 0.02, 0.005), 18),
					at(run("daemonset", "checkout-api", "checkout-api-b", "api", 6, 0.5, 1, 0.1, 0.5, 0.02, 0.005), 18),
				}
			},
			change: models.WorkloadChanged, basis: models.BasisMeasured, monthly: new(14.4),
		},
		{
			// It had no autoscaler at base, and has not run: base's replicas, then head's, as declared.
			name:   "an autoscaler added to a workload that has not run",
			base:   []models.WorkloadSpec{deployment("checkout-worker", new(2), container("worker", 0.25, 0.25))},
			head:   []models.WorkloadSpec{{Kind: "Deployment", Name: "checkout-worker", Replicas: new(3), Autoscaled: true, Containers: []models.ContainerSpec{container("worker", 0.25, 0.25)}}},
			change: models.WorkloadChanged, basis: models.BasisNamespace, monthly: new(0.0125 * 720), autoscaled: true,
		},
		{
			// Its autoscaler is removed, and it has not run: base's replicas as declared, then head's.
			name:   "an autoscaler removed from a workload that has not run",
			base:   []models.WorkloadSpec{{Kind: "Deployment", Name: "checkout-worker", Replicas: new(2), Autoscaled: true, Containers: []models.ContainerSpec{container("worker", 0.25, 0.25)}}},
			head:   []models.WorkloadSpec{deployment("checkout-worker", new(3), container("worker", 0.25, 0.25))},
			change: models.WorkloadChanged, basis: models.BasisNamespace, monthly: new(0.0125 * 720),
		},
		{
			// OpenCost rounds each allocation to five decimals: core-hours with no cost are no rate of $0.
			name: "runs whose cost rounded to nothing fall back to the namespace's rate",
			base: []models.WorkloadSpec{deployment("checkout-api", new(1), api)},
			head: []models.WorkloadSpec{deployment("checkout-api", new(2), api)},
			in: func(in *Input) {
				for i := range in.Containers {
					if in.Containers[i].Controller == "checkout-api" {
						in.Containers[i].CPUCost = 0
					}
				}
			},
			// The namespace's CPU rate counts checkout-api's core-hours at $0: $1.52 / 50 core-hours.
			change: models.WorkloadChanged, basis: models.BasisNamespace, monthly: new((1.52/50*0.5 + 0.01*1) * 720),
		},
		{
			// A run with a negative cost sets no rate, its workload's or its namespace's: ($1.44 + $0.08) / 26
			// core-hours and ($0.72 + $0.02) / 50 GiB-hours.
			name: "a negative cost is no rate",
			base: []models.WorkloadSpec{deployment("checkout-api", new(1), api)},
			head: []models.WorkloadSpec{deployment("checkout-api", new(2), api)},
			in: func(in *Input) {
				for i := range in.Containers {
					if in.Containers[i].Controller == "checkout-api" {
						in.Containers[i].RAMCost = -in.Containers[i].RAMCost
					}
				}
			},
			change: models.WorkloadChanged, basis: models.BasisNamespace, monthly: new((1.52/26*0.5 + 0.74/50*1) * 720),
		},
		{
			// Its runs were charged nothing, so they set no rate: the namespace's is used.
			name: "runs charged nothing fall back to the namespace's rate",
			base: []models.WorkloadSpec{deployment("checkout-api", new(1), api)},
			head: []models.WorkloadSpec{deployment("checkout-api", new(2), api)},
			in: func(in *Input) {
				for i := range in.Containers {
					if in.Containers[i].Controller == "checkout-api" {
						in.Containers[i].CPUCost, in.Containers[i].CPUCoreHours = 0, 0
					}
				}
			},
			// One more pod at the namespace's rate, which for CPU is now cart's and export's alone:
			// ($1.44 + $0.08) / 26 core-hours. Memory stays $0.01 a GiB-hour.
			change: models.WorkloadChanged, basis: models.BasisNamespace, monthly: new((1.52/26*0.5 + 0.01*1) * 720),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			in := input()
			if tt.in != nil {
				tt.in(&in)
			}
			got := Price(models.ChangeRequest{Base: tt.base, Head: tt.head}, in)

			require.Len(t, got.Workloads, 1)
			w := got.Workloads[0]
			assert.Equal(t, tt.change, w.Change)
			assert.Equal(t, tt.basis, w.Basis)
			assert.Equal(t, tt.autoscaled, w.Autoscaled)
			if tt.monthly == nil {
				assert.Nil(t, w.MonthlyChange)
				assert.InDelta(t, 0, got.MonthlyChange, 1e-9)
				return
			}
			require.NotNil(t, w.MonthlyChange)
			assert.InDelta(t, *tt.monthly, *w.MonthlyChange, 1e-9)
			assert.InDelta(t, *tt.monthly, got.MonthlyChange, 1e-9)
		})
	}
}

func TestPrice_ReportsOnlyWorkloadsThatChange(t *testing.T) {
	t.Parallel()

	api := container("api", 0.5, 1)
	got := Price(models.ChangeRequest{
		Base: []models.WorkloadSpec{
			deployment("checkout-api", new(2), api),
			{Kind: "Deployment", Name: "scaled", Replicas: new(2), Autoscaled: true, Containers: []models.ContainerSpec{api}},
		},
		Head: []models.WorkloadSpec{
			{Kind: "deployment", Name: "checkout-api", Replicas: new(2), Containers: []models.ContainerSpec{api}},
			{Kind: "Deployment", Name: "scaled", Replicas: new(7), Autoscaled: true, Containers: []models.ContainerSpec{api}},
		},
	}, input())

	assert.Empty(t, got.Workloads, "kinds compare without case, and an autoscaled workload's replicas are not its pods")
	assert.Empty(t, got.Skipped)
}

func TestPrice_ReportsTheStateBeforeAndAfter(t *testing.T) {
	t.Parallel()

	got := Price(models.ChangeRequest{
		Base: []models.WorkloadSpec{deployment("checkout-api", new(2), container("api", 0.5, 1))},
		Head: []models.WorkloadSpec{deployment("checkout-api", new(4), container("api", 0.5, 1))},
	}, input())

	require.Len(t, got.Workloads, 1)
	w := got.Workloads[0]
	assert.Equal(t, "Deployment", w.Kind)
	assert.Equal(t, "checkout-api", w.Name)
	require.NotNil(t, w.Before)
	require.NotNil(t, w.After)
	assert.Equal(t, new(2.0), w.Before.Pods)
	assert.Equal(t, new(4.0), w.After.Pods)
	assert.Equal(t, []models.ContainerSpec{container("api", 0.5, 1)}, w.After.Containers)
}

func TestPrice_SkipsWorkloadsOutsideTheApplicationsNamespace(t *testing.T) {
	t.Parallel()

	other := deployment("audit", new(1), container("audit", 1, 1))
	other.Namespace = "security"
	same := deployment("checkout-worker", new(1), container("worker", 0.25, 0.25))
	same.Namespace = ns

	got := Price(models.ChangeRequest{Head: []models.WorkloadSpec{other, same}}, input())

	require.Len(t, got.Skipped, 1)
	assert.Equal(t, "audit", got.Skipped[0].Name)
	assert.Contains(t, got.Skipped[0].Reason, "security")
	require.Len(t, got.Workloads, 1)
	assert.Equal(t, "checkout-worker", got.Workloads[0].Name)
}

func TestPrice_PairsWorkloadsByNamespaceToo(t *testing.T) {
	t.Parallel()

	api := container("api", 0.5, 1)
	inApp := deployment("checkout-api", new(2), api)
	explicit := inApp
	explicit.Namespace = ns
	elsewhere := deployment("checkout-api", new(2), api)
	elsewhere.Namespace = "security"

	t.Run("the application's namespace, named or not, is one workload", func(t *testing.T) {
		t.Parallel()
		got := Price(models.ChangeRequest{Base: []models.WorkloadSpec{inApp}, Head: []models.WorkloadSpec{explicit}}, input())
		assert.Empty(t, got.Workloads)
		assert.Empty(t, got.Skipped)
	})
	t.Run("one name in two namespaces", func(t *testing.T) {
		t.Parallel()
		req := models.ChangeRequest{Head: []models.WorkloadSpec{inApp, elsewhere}}
		require.NoError(t, Validate(req))
		got := Price(req, input())
		require.Len(t, got.Workloads, 1)
		assert.Equal(t, models.WorkloadAdded, got.Workloads[0].Change)
		require.Len(t, got.Skipped, 1)
	})
	t.Run("moved out of the application's namespace", func(t *testing.T) {
		t.Parallel()
		got := Price(models.ChangeRequest{Base: []models.WorkloadSpec{inApp}, Head: []models.WorkloadSpec{elsewhere}}, input())
		require.Len(t, got.Workloads, 1)
		assert.Equal(t, models.WorkloadRemoved, got.Workloads[0].Change)
		require.NotNil(t, got.Workloads[0].MonthlyChange)
		assert.InDelta(t, -21.6, *got.Workloads[0].MonthlyChange, 1e-9)
		require.Len(t, got.Skipped, 1, "where it goes is not measured here")
	})
}

func TestPrice_SumsTheWorkloadsInOrder(t *testing.T) {
	t.Parallel()

	api := container("api", 0.5, 1)
	got := Price(models.ChangeRequest{
		Base: []models.WorkloadSpec{deployment("checkout-api", new(2), api)},
		Head: []models.WorkloadSpec{
			deployment("checkout-worker", new(2), container("worker", 0.25, 0.25)),
			{Kind: "CronJob", Name: "import", Containers: []models.ContainerSpec{container("import", 1, 1)}},
		},
	}, input())

	names := make([]string, 0, len(got.Workloads))
	for _, w := range got.Workloads {
		names = append(names, w.Name)
	}
	assert.Equal(t, []string{"checkout-worker", "import", "checkout-api"}, names, "head's order, then what it removes")
	assert.InDelta(t, 18.0-21.6, got.MonthlyChange, 1e-9, "the CronJob that was not priced adds nothing")
}

func TestNamespaceRate(t *testing.T) {
	t.Parallel()

	rate, ok := NamespaceRate(measured())
	require.True(t, ok)
	assert.InDelta(t, 0.04, rate.CPUPerCoreHour, 1e-12)
	assert.InDelta(t, 0.01, rate.RAMPerByteHour*gib, 1e-12)

	_, ok = NamespaceRate(nil)
	assert.False(t, ok)
}

func TestValidate(t *testing.T) {
	t.Parallel()

	good := func() models.ChangeRequest {
		return models.ChangeRequest{Head: []models.WorkloadSpec{deployment("checkout-api", new(2), container("api", 0.5, 1))}}
	}
	require.NoError(t, Validate(good()))

	tooMany := good()
	for range MaxWorkloads {
		tooMany.Head = append(tooMany.Head, deployment("w", new(1)))
	}
	tooManyContainers := good()
	for range MaxContainers {
		tooManyContainers.Head[0].Containers = append(tooManyContainers.Head[0].Containers, container("c", 0, 0))
	}

	for name, tc := range map[string]struct {
		edit func(*models.ChangeRequest)
		want string
	}{
		"an unknown kind":          {func(r *models.ChangeRequest) { r.Head[0].Kind = "Pod" }, "kind"},
		"no name":                  {func(r *models.ChangeRequest) { r.Head[0].Name = "" }, "name"},
		"a long name":              {func(r *models.ChangeRequest) { r.Head[0].Name = strings.Repeat("a", 254) }, "name"},
		"negative replicas":        {func(r *models.ChangeRequest) { r.Head[0].Replicas = new(-1) }, "replicas"},
		"too many replicas":        {func(r *models.ChangeRequest) { r.Head[0].Replicas = new(MaxReplicas + 1) }, "replicas"},
		"a negative request":       {func(r *models.ChangeRequest) { r.Head[0].Containers[0].Requests.CPUCores = -1 }, "request"},
		"an infinite request":      {func(r *models.ChangeRequest) { r.Head[0].Containers[0].Requests.MemoryBytes = math.Inf(1) }, "request"},
		"a request not a number":   {func(r *models.ChangeRequest) { r.Head[0].Containers[0].Requests.CPUCores = math.NaN() }, "request"},
		"an absurd CPU request":    {func(r *models.ChangeRequest) { r.Head[0].Containers[0].Requests.CPUCores = 1e308 }, "request"},
		"an absurd memory request": {func(r *models.ChangeRequest) { r.Head[0].Containers[0].Requests.MemoryBytes = 1e30 }, "request"},
		"a container with no name": {func(r *models.ChangeRequest) { r.Head[0].Containers[0].Name = "" }, "container"},
		"a workload listed twice": {func(r *models.ChangeRequest) {
			r.Head = append(r.Head, models.WorkloadSpec{Kind: "deployment", Name: "checkout-api"})
		}, "twice"},
		"a container listed twice": {func(r *models.ChangeRequest) {
			r.Head[0].Containers = append(r.Head[0].Containers, container("api", 0, 0))
		}, "twice"},
		"too many workloads":  {func(r *models.ChangeRequest) { *r = tooMany }, "workloads"},
		"too many containers": {func(r *models.ChangeRequest) { *r = tooManyContainers }, "containers"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			req := good()
			tc.edit(&req)
			err := Validate(req)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

func TestValidateFor(t *testing.T) {
	t.Parallel()

	// One workload, once without a namespace and once with the application's.
	req := models.ChangeRequest{Head: []models.WorkloadSpec{
		deployment("checkout-api", new(1), container("api", 0.5, 1)),
		{Kind: "Deployment", Name: "checkout-api", Namespace: "shop", Replicas: new(2), Containers: []models.ContainerSpec{container("api", 0.5, 1)}},
	}}
	require.NoError(t, Validate(req), "the two are told apart until the application's namespace is known")

	err := ValidateFor(req, "shop")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "twice")

	assert.NoError(t, ValidateFor(req, "other"), "in another namespace they are two workloads")
}
