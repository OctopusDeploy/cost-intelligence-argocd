package prcost

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/OctopusDeploy/cost-intelligence-argocd/pkg/models"
)

func TestExtractWorkloads(t *testing.T) {
	t.Parallel()

	manifests := []string{
		// Non-workload manifests are ignored, even with custom spec.replicas shapes.
		`{"apiVersion":"v1","kind":"Service","metadata":{"name":"checkout","namespace":"shop"}}`,
		`{"apiVersion":"kustomize.toolkit.fluxcd.io/v1","kind":"Kustomization","metadata":{"name":"flux-app","namespace":"shop"},"spec":{"replicas":["not-an-int"]}}`,
		// Deployment with HPA (omitted namespace on HPA, explicit on Deployment) and numeric quantities.
		`{
			"apiVersion": "apps/v1",
			"kind": "Deployment",
			"metadata": {"name": "checkout-api", "namespace": "shop"},
			"spec": {
				"replicas": 3,
				"template": {
					"spec": {
						"initContainers": [
							{"name": "migrate", "resources": {"requests": {"cpu": "500m", "memory": "256Mi"}}},
							{"name": "mesh-proxy", "restartPolicy": "Always", "resources": {"requests": {"cpu": "100m", "memory": "64Mi"}}}
						],
						"containers": [
							{"name": "api", "resources": {"requests": {"cpu": 1, "memory": 536870912}}},
							{"name": "sidecar", "resources": {"limits": {"cpu": "200m", "memory": "128Mi"}}},
							{"name": "zero-req", "resources": {"requests": {"cpu": "0", "memory": "0"}, "limits": {"cpu": "500m", "memory": "256Mi"}}}
						]
					}
				}
			}
		}`,
		// HPA omitting namespace matches Deployment in defaultNamespace "shop".
		`{
			"apiVersion": "autoscaling/v2",
			"kind": "HorizontalPodAutoscaler",
			"metadata": {"name": "checkout-api"},
			"spec": {"scaleTargetRef": {"apiVersion": "apps/v1", "kind": "Deployment", "name": "checkout-api"}}
		}`,
		// CronJob (containers nested under jobTemplate, no replicas).
		`{
			"apiVersion": "batch/v1",
			"kind": "CronJob",
			"metadata": {"name": "nightly-export", "namespace": "shop"},
			"spec": {
				"jobTemplate": {
					"spec": {
						"template": {
							"spec": {
								"containers": [
									{"name": "export", "resources": {"requests": {"cpu": "1", "memory": "1Gi"}}}
								]
							}
						}
					}
				}
			}
		}`,
		// YAML manifest with omitted replicas and omitted namespace, targeted by namespaced HPA.
		`apiVersion: apps/v1
kind: StatefulSet
metadata:
  name: cache
spec:
  template:
    spec:
      containers:
        - name: redis
          resources:
            requests:
              cpu: 250m
              memory: 256Mi
`,
		`{"apiVersion":"autoscaling/v2","kind":"HorizontalPodAutoscaler","metadata":{"name":"cache","namespace":"shop"},"spec":{"scaleTargetRef":{"kind":"StatefulSet","name":"cache"}}}`,
		// DaemonSet ignores replicas even if present.
		`{"apiVersion":"apps/v1","kind":"DaemonSet","metadata":{"name":"agent","namespace":"shop"},"spec":{"template":{"spec":{"containers":[{"name":"agent","resources":{"requests":{"cpu":"50m","memory":"64Mi"}}}]}}}}`,
	}

	got, err := ExtractWorkloads(manifests, "shop")
	require.NoError(t, err)
	require.Len(t, got, 4)

	assert.Equal(t, models.WorkloadSpec{
		Kind:       "Deployment",
		Name:       "checkout-api",
		Namespace:  "shop",
		Replicas:   new(3),
		Autoscaled: true,
		Containers: []models.ContainerSpec{
			{Name: "mesh-proxy", Requests: models.Resources{CPUCores: 0.1, MemoryBytes: 64 * 1024 * 1024}},
			{Name: "api", Requests: models.Resources{CPUCores: 1.0, MemoryBytes: 512 * 1024 * 1024}},
			{Name: "sidecar", Requests: models.Resources{CPUCores: 0.2, MemoryBytes: 128 * 1024 * 1024}},
			{Name: "zero-req", Requests: models.Resources{CPUCores: 0, MemoryBytes: 0}},
		},
	}, got[0])

	assert.Equal(t, models.WorkloadSpec{
		Kind:      "CronJob",
		Name:      "nightly-export",
		Namespace: "shop",
		Containers: []models.ContainerSpec{
			{Name: "export", Requests: models.Resources{CPUCores: 1.0, MemoryBytes: 1024 * 1024 * 1024}},
		},
	}, got[1])

	assert.Equal(t, models.WorkloadSpec{
		Kind:       "StatefulSet",
		Name:       "cache",
		Autoscaled: true,
		Containers: []models.ContainerSpec{
			{Name: "redis", Requests: models.Resources{CPUCores: 0.25, MemoryBytes: 256 * 1024 * 1024}},
		},
	}, got[2])

	assert.Equal(t, models.WorkloadSpec{
		Kind:      "DaemonSet",
		Name:      "agent",
		Namespace: "shop",
		Containers: []models.ContainerSpec{
			{Name: "agent", Requests: models.Resources{CPUCores: 0.05, MemoryBytes: 64 * 1024 * 1024}},
		},
	}, got[3])
}

func TestExtractWorkloads_Errors(t *testing.T) {
	t.Parallel()

	_, err := ExtractWorkloads([]string{`{invalid json`}, "shop")
	require.Error(t, err)

	_, err = ExtractWorkloads([]string{`{
		"kind": "Deployment",
		"metadata": {"name": "bad"},
		"spec": {"template": {"spec": {"containers": [{"name": "app", "resources": {"requests": {"cpu": "not-a-qty"}}}]}}}
	}`}, "shop")
	require.Error(t, err)

	// Argo Rollout using spec.workloadRef instead of spec.template returns an explicit error.
	_, err = ExtractWorkloads([]string{`{
		"apiVersion": "argoproj.io/v1alpha1",
		"kind": "Rollout",
		"metadata": {"name": "web", "namespace": "shop"},
		"spec": {"workloadRef": {"apiVersion": "apps/v1", "kind": "Deployment", "name": "web"}}
	}`}, "shop")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "workloadRef")
}

func TestChangedUnpricedResources(t *testing.T) {
	t.Parallel()

	pod := func(resources string) string {
		return `{"kind":"Deployment","metadata":{"name":"api"},"spec":{"template":{"spec":{"containers":[{"name":"api","resources":` + resources + `}]}}}}`
	}
	// scaled renders the Deployment with the given replicas, or none when replicas is 0.
	scaled := func(replicas int, resources string) string {
		spec := ""
		if replicas > 0 {
			spec = fmt.Sprintf(`"replicas":%d,`, replicas)
		}
		return `{"kind":"Deployment","metadata":{"name":"api"},"spec":{` + spec + `"template":{"spec":{"containers":[{"name":"api","resources":` + resources + `}]}}}}`
	}
	gpu := `{"requests":{"cpu":"1"},"limits":{"nvidia.com/gpu":1}}`
	cpuOnly := `{"requests":{"cpu":"1"}}`
	hpa := `{"kind":"HorizontalPodAutoscaler","metadata":{"name":"api"},"spec":{"scaleTargetRef":{"kind":"Deployment","name":"api"}}}`
	tests := []struct {
		name       string
		base, head string
		want       []string
	}{
		{"GPU limit added", pod(`{"requests":{"cpu":"1"}}`), pod(`{"requests":{"cpu":"1"},"limits":{"nvidia.com/gpu":1}}`), []string{"nvidia.com/gpu"}},
		{"GPU request changed", pod(`{"requests":{"nvidia.com/gpu":"1"}}`), pod(`{"requests":{"nvidia.com/gpu":"2"}}`), []string{"nvidia.com/gpu"}},
		{"same quantity written another way", pod(`{"limits":{"example.com/cache":"1Gi"}}`), pod(`{"limits":{"example.com/cache":"1024Mi"}}`), nil},
		{"ephemeral storage changed", pod(`{"requests":{"ephemeral-storage":"1Gi"}}`), pod(`{"requests":{"ephemeral-storage":"2Gi"}}`), nil},
		{"hugepages changed", pod(`{"limits":{"hugepages-2Mi":"100Mi"}}`), pod(`{"limits":{"hugepages-2Mi":"200Mi"}}`), nil},
		{"resource in a kubernetes.io domain changed", pod(`{"limits":{"example.kubernetes.io/thing":"1"}}`), pod(`{"limits":{"example.kubernetes.io/thing":"2"}}`), nil},
		{"workload with ephemeral storage scaled", scaled(2, `{"requests":{"cpu":"1","ephemeral-storage":"1Gi"}}`), scaled(3, `{"requests":{"cpu":"1","ephemeral-storage":"1Gi"}}`), nil},
		{"only CPU and memory change", pod(`{"requests":{"cpu":"1","memory":"1Gi"}}`), pod(`{"requests":{"cpu":"2","memory":"2Gi"}}`), nil},
		{"GPU workload scaled", scaled(2, gpu), scaled(4, gpu), []string{"nvidia.com/gpu"}},
		{"GPU workload's replicas set to the default", scaled(0, gpu), scaled(1, gpu), nil},
		{"workload without a GPU scaled", scaled(2, cpuOnly), scaled(4, cpuOnly), nil},
		{"GPU workload handed to an autoscaler", scaled(2, gpu), scaled(2, gpu) + "\x00" + hpa, []string{"nvidia.com/gpu"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			base, err := extractManifests(strings.Split(tt.base, "\x00"), "shop")
			require.NoError(t, err)
			head, err := extractManifests(strings.Split(tt.head, "\x00"), "shop")
			require.NoError(t, err)
			assert.Equal(t, tt.want, changedUnpricedResources(base.unpriced, head.unpriced))
		})
	}
}
