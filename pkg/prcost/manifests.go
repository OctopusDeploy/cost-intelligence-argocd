package prcost

import (
	"encoding/json"
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/yaml"

	"github.com/OctopusDeploy/cost-intelligence-argocd/pkg/models"
)

// supportedKinds matches the pod-owning workload kinds priced by pkg/changecost.
var supportedKinds = map[string]bool{
	"deployment":  true,
	"statefulset": true,
	"daemonset":   true,
	"replicaset":  true,
	"rollout":     true,
	"job":         true,
	"cronjob":     true,
}

type manifestObject struct {
	Kind     string `json:"kind"`
	Metadata struct {
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
	} `json:"metadata"`
	Spec manifestSpec `json:"spec"`
}

type manifestSpec struct {
	Replicas       *int             `json:"replicas"`
	Template       *podTemplateSpec `json:"template"`
	JobTemplate    *jobTemplateSpec `json:"jobTemplate"`
	ScaleTargetRef *scaleTargetRef  `json:"scaleTargetRef"`
}

type jobTemplateSpec struct {
	Spec struct {
		Template *podTemplateSpec `json:"template"`
	} `json:"spec"`
}

type podTemplateSpec struct {
	Spec struct {
		Containers []manifestContainer `json:"containers"`
	} `json:"spec"`
}

type manifestContainer struct {
	Name      string `json:"name"`
	Resources struct {
		Requests map[string]string `json:"requests"`
	} `json:"resources"`
}

type scaleTargetRef struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
}

// ExtractWorkloads parses Argo CD's rendered manifests (JSON or YAML strings) into the pod-owning
// workloads expected by POST /{app}/change-cost. Workloads targeted by a HorizontalPodAutoscaler in
// the same manifest set are marked Autoscaled.
func ExtractWorkloads(manifests []string) ([]models.WorkloadSpec, error) {
	var workloads []models.WorkloadSpec
	autoscaled := map[string]bool{}

	for i, raw := range manifests {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		var obj manifestObject
		if err := unmarshalManifest(raw, &obj); err != nil {
			return nil, fmt.Errorf("manifest %d: %w", i, err)
		}
		kindLower := strings.ToLower(obj.Kind)
		if kindLower == "horizontalpodautoscaler" {
			if obj.Spec.ScaleTargetRef != nil && obj.Spec.ScaleTargetRef.Kind != "" && obj.Spec.ScaleTargetRef.Name != "" {
				autoscaled[hpaKey(obj.Spec.ScaleTargetRef.Kind, obj.Metadata.Namespace, obj.Spec.ScaleTargetRef.Name)] = true
			}
			continue
		}
		if !supportedKinds[kindLower] || obj.Metadata.Name == "" {
			continue
		}

		tmpl := obj.Spec.Template
		if kindLower == "cronjob" && obj.Spec.JobTemplate != nil {
			tmpl = obj.Spec.JobTemplate.Spec.Template
		}
		var containers []models.ContainerSpec
		if tmpl != nil {
			containers = make([]models.ContainerSpec, 0, len(tmpl.Spec.Containers))
			for _, c := range tmpl.Spec.Containers {
				req, err := parseRequests(obj.Kind, obj.Metadata.Name, c)
				if err != nil {
					return nil, err
				}
				containers = append(containers, models.ContainerSpec{
					Name:     c.Name,
					Requests: req,
				})
			}
		}

		var replicas *int
		if kindLower != "daemonset" && kindLower != "job" && kindLower != "cronjob" && obj.Spec.Replicas != nil {
			r := *obj.Spec.Replicas
			replicas = &r
		}

		workloads = append(workloads, models.WorkloadSpec{
			Kind:       obj.Kind,
			Name:       obj.Metadata.Name,
			Namespace:  obj.Metadata.Namespace,
			Replicas:   replicas,
			Containers: containers,
		})
	}

	for i := range workloads {
		w := &workloads[i]
		if autoscaled[hpaKey(w.Kind, w.Namespace, w.Name)] {
			w.Autoscaled = true
		}
	}
	return workloads, nil
}

func unmarshalManifest(raw string, out *manifestObject) error {
	trimmed := strings.TrimSpace(raw)
	if strings.HasPrefix(trimmed, "{") {
		return json.Unmarshal([]byte(trimmed), out)
	}
	return yaml.Unmarshal([]byte(trimmed), out)
}

func parseRequests(kind, workloadName string, c manifestContainer) (models.Resources, error) {
	var res models.Resources
	if cpuStr := strings.TrimSpace(c.Resources.Requests["cpu"]); cpuStr != "" {
		q, err := resource.ParseQuantity(cpuStr)
		if err != nil {
			return models.Resources{}, fmt.Errorf("%s %q container %q: invalid cpu request %q: %w", kind, workloadName, c.Name, cpuStr, err)
		}
		res.CPUCores = q.AsApproximateFloat64()
	}
	if memStr := strings.TrimSpace(c.Resources.Requests["memory"]); memStr != "" {
		q, err := resource.ParseQuantity(memStr)
		if err != nil {
			return models.Resources{}, fmt.Errorf("%s %q container %q: invalid memory request %q: %w", kind, workloadName, c.Name, memStr, err)
		}
		res.MemoryBytes = float64(q.Value())
	}
	return res, nil
}

func hpaKey(kind, namespace, name string) string {
	return strings.ToLower(kind) + "/" + namespace + "/" + name
}
