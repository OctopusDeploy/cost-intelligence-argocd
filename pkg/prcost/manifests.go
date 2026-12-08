package prcost

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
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

type manifestHeader struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Metadata   struct {
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
	} `json:"metadata"`
}

// scalerManifest is a HorizontalPodAutoscaler or a KEDA ScaledObject: both name the workload they
// scale in spec.scaleTargetRef.
type scalerManifest struct {
	Spec struct {
		ScaleTargetRef *scaleTargetRef `json:"scaleTargetRef"`
	} `json:"spec"`
}

type workloadManifest struct {
	Spec workloadSpec `json:"spec"`
}

type workloadSpec struct {
	Replicas    *int             `json:"replicas"`
	Template    *podTemplateSpec `json:"template"`
	JobTemplate *jobTemplateSpec `json:"jobTemplate"`
	WorkloadRef *workloadRef     `json:"workloadRef"`
}

type workloadRef struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
}

type jobTemplateSpec struct {
	Spec struct {
		Template *podTemplateSpec `json:"template"`
	} `json:"spec"`
}

type podTemplateSpec struct {
	Spec struct {
		InitContainers []manifestContainer `json:"initContainers"`
		Containers     []manifestContainer `json:"containers"`
	} `json:"spec"`
}

type manifestContainer struct {
	Name          string `json:"name"`
	RestartPolicy string `json:"restartPolicy"`
	Resources     struct {
		Requests map[string]resource.Quantity `json:"requests"`
		Limits   map[string]resource.Quantity `json:"limits"`
	} `json:"resources"`
}

type scaleTargetRef struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
}

// errWorkloadRef is returned for an Argo Rollout that takes its pod template from another workload.
var errWorkloadRef = errors.New("uses spec.workloadRef, which is not supported yet")

// ExtractWorkloads parses Argo CD's rendered manifests (JSON or YAML strings) into the pod-owning
// workloads expected by POST /{app}/change-cost. Workloads targeted by a HorizontalPodAutoscaler or a
// KEDA ScaledObject in the same manifest set are marked Autoscaled, normalizing omitted namespaces to
// defaultNamespace.
func ExtractWorkloads(manifests []string, defaultNamespace string) ([]models.WorkloadSpec, error) {
	ex, err := extractManifests(manifests, defaultNamespace)
	if err != nil {
		return nil, err
	}
	return ex.workloads, nil
}

// extracted is what one revision's manifests render: the workloads the change-cost API prices, and
// the extended resources it does not price, such as nvidia.com/gpu.
type extracted struct {
	workloads []models.WorkloadSpec
	// unpriced maps a key of the workload, then a slash and the container, requests or limits, and
	// resource (NUL-separated, as container and resource names may contain a slash) to the quantity in
	// its canonical form, so 1Gi and 1024Mi compare equal, and the workload's pod count.
	unpriced map[string]string
}

func extractManifests(manifests []string, defaultNamespace string) (extracted, error) {
	var workloads []models.WorkloadSpec
	autoscaled := map[string]bool{}
	// unpricedOf holds each workload's unpriced resources by container, until its pod count is known.
	unpricedOf := map[string]map[string]string{}

	for i, raw := range manifests {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		jsonBytes, err := toJSON(raw)
		if err != nil {
			return extracted{}, fmt.Errorf("manifest %d: %w", i, err)
		}
		// Decode only kind and metadata first so custom resources with unrelated spec shapes
		// (e.g. a non-integer spec.replicas) are ignored instead of failing extraction.
		var hdr manifestHeader
		if err := json.Unmarshal(jsonBytes, &hdr); err != nil {
			return extracted{}, fmt.Errorf("manifest %d: %w", i, err)
		}
		kindLower := strings.ToLower(hdr.Kind)
		if defaultKind, ok := scalerDefaultKind(hdr); ok {
			var scaler scalerManifest
			if err := json.Unmarshal(jsonBytes, &scaler); err != nil {
				return extracted{}, fmt.Errorf("manifest %d (%s %q): %w", i, hdr.Kind, hdr.Metadata.Name, err)
			}
			if ref := scaler.Spec.ScaleTargetRef; ref != nil && ref.Name != "" {
				if kind := cmp.Or(ref.Kind, defaultKind); kind != "" {
					ns := cmp.Or(hdr.Metadata.Namespace, defaultNamespace)
					autoscaled[hpaKey(kind, ns, ref.Name)] = true
				}
			}
			continue
		}
		if !supportedKinds[kindLower] || hdr.Metadata.Name == "" {
			continue
		}

		var obj workloadManifest
		if err := json.Unmarshal(jsonBytes, &obj); err != nil {
			return extracted{}, fmt.Errorf("manifest %d (%s %q): %w", i, hdr.Kind, hdr.Metadata.Name, err)
		}

		if kindLower == "rollout" && obj.Spec.WorkloadRef != nil && obj.Spec.Template == nil {
			return extracted{}, fmt.Errorf("rollout %q: %w", hdr.Metadata.Name, errWorkloadRef)
		}

		tmpl := obj.Spec.Template
		if kindLower == "cronjob" && obj.Spec.JobTemplate != nil {
			tmpl = obj.Spec.JobTemplate.Spec.Template
		}
		var containers []models.ContainerSpec
		if tmpl != nil {
			workloadKey := hpaKey(hdr.Kind, cmp.Or(hdr.Metadata.Namespace, defaultNamespace), hdr.Metadata.Name)
			containersUnpriced := map[string]string{}
			for _, c := range append(slices.Clone(tmpl.Spec.InitContainers), tmpl.Spec.Containers...) {
				recordUnpriced(containersUnpriced, c.Name, c)
			}
			if len(containersUnpriced) > 0 {
				unpricedOf[workloadKey] = containersUnpriced
			}
			containers = make([]models.ContainerSpec, 0, len(tmpl.Spec.Containers)+len(tmpl.Spec.InitContainers))
			for _, c := range tmpl.Spec.InitContainers {
				// Native Kubernetes sidecars (restartPolicy: Always) run for the pod's full lifetime;
				// ordinary one-shot init containers do not.
				if strings.EqualFold(c.RestartPolicy, "Always") {
					containers = append(containers, models.ContainerSpec{
						Name:     c.Name,
						Requests: effectiveRequests(c),
					})
				}
			}
			for _, c := range tmpl.Spec.Containers {
				containers = append(containers, models.ContainerSpec{
					Name:     c.Name,
					Requests: effectiveRequests(c),
				})
			}
		}

		var replicas *int
		if kindLower != "daemonset" && kindLower != "job" && kindLower != "cronjob" && obj.Spec.Replicas != nil {
			r := *obj.Spec.Replicas
			replicas = &r
		}

		workloads = append(workloads, models.WorkloadSpec{
			Kind:       hdr.Kind,
			Name:       hdr.Metadata.Name,
			Namespace:  hdr.Metadata.Namespace,
			Replicas:   replicas,
			Containers: containers,
		})
	}

	unpriced := map[string]string{}
	for i := range workloads {
		w := &workloads[i]
		workloadKey := hpaKey(w.Kind, cmp.Or(w.Namespace, defaultNamespace), w.Name)
		if autoscaled[workloadKey] {
			w.Autoscaled = true
		}
		// A pod's unpriced resources are used once per pod, so a change in how many pods run changes
		// them as much as a change in the quantity does.
		pods := podCount(*w)
		for key, q := range unpricedOf[workloadKey] {
			unpriced[workloadKey+"/"+key] = q + " x " + pods
		}
	}
	return extracted{workloads: workloads, unpriced: unpriced}, nil
}

// podCount describes how many pods a workload runs as far as its manifests show: "autoscaled" when an
// autoscaler sets it, else its replicas, which default to 1 (a DaemonSet or Job has none, so it never
// changes).
func podCount(w models.WorkloadSpec) string {
	if w.Autoscaled {
		return "autoscaled"
	}
	if w.Replicas == nil {
		return "1"
	}
	return strconv.Itoa(*w.Replicas)
}

// recordUnpriced adds a container's requests and limits of every extended resource, keyed by container
// name, section and resource name, NUL-separated.
func recordUnpriced(into map[string]string, containerKey string, c manifestContainer) {
	for section, list := range map[string]map[string]resource.Quantity{"requests": c.Resources.Requests, "limits": c.Resources.Limits} {
		for name, q := range list {
			if !isExtendedResource(name) {
				continue
			}
			into[containerKey+"\x00"+section+"\x00"+name] = q.String()
		}
	}
}

// isExtendedResource reports whether a resource is an extended resource, such as nvidia.com/gpu: its
// name has a domain prefix other than kubernetes.io. Kubernetes' own resources (cpu, memory,
// ephemeral-storage, storage, hugepages-*) are not, so changing them never makes an estimate partial.
func isExtendedResource(name string) bool {
	domain, _, ok := strings.Cut(name, "/")
	return ok && domain != "kubernetes.io" && !strings.HasSuffix(domain, ".kubernetes.io")
}

// changedUnpricedResources returns the names of the unpriced resources whose requests or limits
// differ between base and head, sorted, or nil when none do.
func changedUnpricedResources(base, head map[string]string) []string {
	changed := map[string]bool{}
	for _, m := range []struct{ a, b map[string]string }{{base, head}, {head, base}} {
		for key, q := range m.a {
			if other, ok := m.b[key]; !ok || other != q {
				changed[resourceName(key)] = true
			}
		}
	}
	if len(changed) == 0 {
		return nil
	}
	return slices.Sorted(maps.Keys(changed))
}

// resourceName is the resource a key of extracted.unpriced is about: the part after its last NUL.
func resourceName(key string) string {
	return key[strings.LastIndexByte(key, 0)+1:]
}

// scalerDefaultKind reports whether a manifest is an autoscaler that scales the workload named in its
// spec.scaleTargetRef, and the kind that reference defaults to when it names none: a KEDA
// ScaledObject's defaults to Deployment, an HPA's has no default.
func scalerDefaultKind(hdr manifestHeader) (string, bool) {
	switch {
	case strings.EqualFold(hdr.Kind, "HorizontalPodAutoscaler"):
		return "", true
	case strings.EqualFold(hdr.Kind, "ScaledObject") && strings.HasPrefix(hdr.APIVersion, "keda.sh/"):
		return "Deployment", true
	default:
		return "", false
	}
}

func toJSON(raw string) ([]byte, error) {
	trimmed := strings.TrimSpace(raw)
	if strings.HasPrefix(trimmed, "{") {
		return []byte(trimmed), nil
	}
	return yaml.YAMLToJSON([]byte(trimmed))
}

// effectiveRequests returns a container's CPU and memory requests, defaulting an omitted request to
// its corresponding limit the way Kubernetes admission defaulting does, while preserving an explicit
// zero request.
func effectiveRequests(c manifestContainer) models.Resources {
	var res models.Resources
	if q, ok := c.Resources.Requests["cpu"]; ok {
		res.CPUCores = q.AsApproximateFloat64()
	} else if q, ok := c.Resources.Limits["cpu"]; ok {
		res.CPUCores = q.AsApproximateFloat64()
	}
	if q, ok := c.Resources.Requests["memory"]; ok {
		res.MemoryBytes = float64(q.Value())
	} else if q, ok := c.Resources.Limits["memory"]; ok {
		res.MemoryBytes = float64(q.Value())
	}
	return res
}

func hpaKey(kind, namespace, name string) string {
	return strings.ToLower(kind) + "/" + namespace + "/" + name
}
