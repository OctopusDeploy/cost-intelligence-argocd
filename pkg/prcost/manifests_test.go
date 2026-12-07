package prcost

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/OctopusDeploy/cost-intelligence-argocd/pkg/models"
)

func TestExtractWorkloads(t *testing.T) {
	t.Parallel()

	manifests := []string{
		// Non-workload manifests are ignored.
		`{"apiVersion":"v1","kind":"Service","metadata":{"name":"checkout","namespace":"shop"}}`,
		// Deployment with HPA and two containers.
		`{
			"apiVersion": "apps/v1",
			"kind": "Deployment",
			"metadata": {"name": "checkout-api", "namespace": "shop"},
			"spec": {
				"replicas": 3,
				"template": {
					"spec": {
						"containers": [
							{"name": "api", "resources": {"requests": {"cpu": "500m", "memory": "512Mi"}}},
							{"name": "sidecar", "resources": {"requests": {"cpu": "100m", "memory": "128Mi"}}}
						]
					}
				}
			}
		}`,
		// HPA targeting the Deployment above.
		`{
			"apiVersion": "autoscaling/v2",
			"kind": "HorizontalPodAutoscaler",
			"metadata": {"name": "checkout-api", "namespace": "shop"},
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
		// YAML manifest with omitted replicas and omitted namespace.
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
		// DaemonSet ignores replicas even if present.
		`{"apiVersion":"apps/v1","kind":"DaemonSet","metadata":{"name":"agent","namespace":"shop"},"spec":{"template":{"spec":{"containers":[{"name":"agent","resources":{"requests":{"cpu":"50m","memory":"64Mi"}}}]}}}}`,
	}

	got, err := ExtractWorkloads(manifests)
	require.NoError(t, err)
	require.Len(t, got, 4)

	assert.Equal(t, models.WorkloadSpec{
		Kind:       "Deployment",
		Name:       "checkout-api",
		Namespace:  "shop",
		Replicas:   new(3),
		Autoscaled: true,
		Containers: []models.ContainerSpec{
			{Name: "api", Requests: models.Resources{CPUCores: 0.5, MemoryBytes: 512 * 1024 * 1024}},
			{Name: "sidecar", Requests: models.Resources{CPUCores: 0.1, MemoryBytes: 128 * 1024 * 1024}},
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
		Kind: "StatefulSet",
		Name: "cache",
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

	_, err := ExtractWorkloads([]string{`{invalid json`})
	require.Error(t, err)

	_, err = ExtractWorkloads([]string{`{
		"kind": "Deployment",
		"metadata": {"name": "bad"},
		"spec": {"template": {"spec": {"containers": [{"name": "app", "resources": {"requests": {"cpu": "not-a-qty"}}}]}}}
	}`})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid cpu request")
}
