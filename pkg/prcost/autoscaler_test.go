package prcost

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/OctopusDeploy/cost-intelligence-argocd/pkg/changecost"
	"github.com/OctopusDeploy/cost-intelligence-argocd/pkg/models"
	"github.com/OctopusDeploy/cost-intelligence-argocd/pkg/opencost"
)

const gibBytes = float64(1 << 30)

// apiDeployment is a Deployment that leaves replicas out, as KEDA suggests for a workload it scales.
func apiDeployment(cpu string) string {
	return fmt.Sprintf(`{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"api"},
		"spec":{"template":{"spec":{"containers":[{"name":"api","resources":{"requests":{"cpu":%q,"memory":"1Gi"}}}]}}}}`, cpu)
}

// scaledObject targets api with no kind, which KEDA defaults to a Deployment.
const scaledObject = `{"apiVersion":"keda.sh/v1alpha1","kind":"ScaledObject","metadata":{"name":"api"},
	"spec":{"scaleTargetRef":{"name":"api"},"minReplicaCount":2,"maxReplicaCount":20}}`

// tenPods is api as OpenCost measured it over the last day: 10 pods, each with one core and 1 GiB
// requested, charged $0.03 per core-hour and $0.001 per GiB-hour.
func tenPods() []models.ContainerAllocation {
	const cpuRate, ramRate = 0.03, 0.001
	out := make([]models.ContainerAllocation, 0, 10)
	for i := range 10 {
		out = append(out, models.ContainerAllocation{
			Pod: fmt.Sprintf("api-%d", i), Container: "api", ControllerKind: "deployment", Controller: "api", Hours: 24,
			CPURequestCores: 1, CPUUsageCores: 0.1, RAMRequestBytes: gibBytes, RAMUsageBytes: gibBytes / 2,
			CPUCoreHours: 24, RAMByteHours: 24 * gibBytes,
			CPUCost: 24 * cpuRate, RAMCost: 24 * ramRate,
		})
	}
	return out
}

func TestExtractWorkloads_KEDAScaledObjectPricesTheMeasuredPods(t *testing.T) {
	t.Parallel()

	base, err := ExtractWorkloads([]string{apiDeployment("1"), scaledObject}, "shop")
	require.NoError(t, err)
	head, err := ExtractWorkloads([]string{apiDeployment("2"), scaledObject}, "shop")
	require.NoError(t, err)
	require.Len(t, head, 1)
	assert.True(t, head[0].Autoscaled, "a ScaledObject's target is autoscaled")

	cost := changecost.Price(models.ChangeRequest{Base: base, Head: head}, changecost.Input{
		Namespace:  "shop",
		App:        models.ManagedResources{{Kind: "Deployment", Name: "api", Namespace: "shop"}},
		Containers: tenPods(),
	})
	require.Len(t, cost.Workloads, 1)
	require.NotNil(t, cost.Workloads[0].MonthlyChange)
	// One more core on each of the 10 pods KEDA runs, not on the single replica the manifest implies.
	assert.InDelta(t, 10*1*0.03*opencost.MonthHours, *cost.Workloads[0].MonthlyChange, 1e-6)
}

func TestExtractWorkloads_ScaledObjectTargets(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		manifests  []string
		autoscaled bool
	}{
		{
			name: "explicit kind and namespace",
			manifests: []string{
				`{"apiVersion":"apps/v1","kind":"StatefulSet","metadata":{"name":"db","namespace":"shop"},"spec":{"template":{"spec":{"containers":[]}}}}`,
				`{"apiVersion":"keda.sh/v1alpha1","kind":"ScaledObject","metadata":{"name":"db","namespace":"shop"},"spec":{"scaleTargetRef":{"apiVersion":"apps/v1","kind":"StatefulSet","name":"db"}}}`,
			},
			autoscaled: true,
		},
		{
			name: "omitted namespace on the workload matches the ScaledObject's",
			manifests: []string{
				`{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"db"},"spec":{"template":{"spec":{"containers":[]}}}}`,
				`{"apiVersion":"keda.sh/v1alpha1","kind":"ScaledObject","metadata":{"name":"db","namespace":"shop"},"spec":{"scaleTargetRef":{"name":"db"}}}`,
			},
			autoscaled: true,
		},
		{
			name: "kind defaults to Deployment, so a StatefulSet of that name is not its target",
			manifests: []string{
				`{"apiVersion":"apps/v1","kind":"StatefulSet","metadata":{"name":"db"},"spec":{"template":{"spec":{"containers":[]}}}}`,
				`{"apiVersion":"keda.sh/v1alpha1","kind":"ScaledObject","metadata":{"name":"db"},"spec":{"scaleTargetRef":{"name":"db"}}}`,
			},
		},
		{
			name: "a ScaledObject in another namespace",
			manifests: []string{
				`{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"db"},"spec":{"template":{"spec":{"containers":[]}}}}`,
				`{"apiVersion":"keda.sh/v1alpha1","kind":"ScaledObject","metadata":{"name":"db","namespace":"other"},"spec":{"scaleTargetRef":{"name":"db"}}}`,
			},
		},
		{
			name: "a ScaledObject kind from another API group",
			manifests: []string{
				`{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"db"},"spec":{"template":{"spec":{"containers":[]}}}}`,
				`{"apiVersion":"example.com/v1","kind":"ScaledObject","metadata":{"name":"db"},"spec":{"scaleTargetRef":{"name":"db"}}}`,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := ExtractWorkloads(tt.manifests, "shop")
			require.NoError(t, err)
			require.Len(t, got, 1)
			assert.Equal(t, tt.autoscaled, got[0].Autoscaled)
		})
	}
}
