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
		Name string `json:"name"`
		// GenerateName is the prefix Kubernetes completes into a name when it creates the object, as
		// hook Jobs often use.
		GenerateName string `json:"generateName"`
		Namespace    string `json:"namespace"`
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
		// Resources are pod-level resources (Kubernetes 1.32 and later): when set, they are the pod's
		// requests whatever its containers ask for.
		Resources resourceRequirements `json:"resources"`
	} `json:"spec"`
}

type manifestContainer struct {
	Name          string               `json:"name"`
	RestartPolicy string               `json:"restartPolicy"`
	Resources     resourceRequirements `json:"resources"`
}

type resourceRequirements struct {
	Requests map[string]resource.Quantity `json:"requests"`
	Limits   map[string]resource.Quantity `json:"limits"`
}

type scaleTargetRef struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
}

// Why a workload is set aside rather than sent to the change-cost API, which can't price it.
const (
	reasonGeneratedName = "has only a generated name, so its base and head can't be matched"
	reasonPodResources  = "sets pod-level resources, which are not priced yet"
)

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

// extracted is what one revision's manifests render: the workloads the change-cost API prices, the
// workloads it can't price, and the extended resources it does not price, such as nvidia.com/gpu.
type extracted struct {
	// workloads are the named workloads, those with pod-level resources included; keys holds each one's
	// key, in the same order.
	workloads []models.WorkloadSpec
	keys      []string
	// setAside holds, by key, the workloads the change-cost API can't price: those with only a generated
	// name (keyed by kind, namespace and name prefix, and never in workloads) and those with pod-level
	// resources.
	setAside map[string]models.SkippedWorkload
	// fingerprints describe, by key, the pods every workload runs: how many, and what each container and
	// the pod as a whole request. Workloads with the same generated-name prefix share one.
	fingerprints map[string]string
	// unpriced maps a key of the workload, then a slash and the container, requests or limits, and
	// resource (NUL-separated, as container and resource names may contain a slash) to the quantity in
	// its canonical form, so 1Gi and 1024Mi compare equal, and the workload's pod count.
	unpriced map[string]string
}

func extractManifests(manifests []string, defaultNamespace string) (extracted, error) {
	var all []extractedWorkload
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
		generated := hdr.Metadata.Name == "" && hdr.Metadata.GenerateName != ""
		if !supportedKinds[kindLower] || (hdr.Metadata.Name == "" && !generated) {
			continue
		}
		name := hdr.Metadata.Name
		if generated {
			name = hdr.Metadata.GenerateName
		}

		var obj workloadManifest
		if err := json.Unmarshal(jsonBytes, &obj); err != nil {
			return extracted{}, fmt.Errorf("manifest %d (%s %q): %w", i, hdr.Kind, hdr.Metadata.Name, err)
		}

		if kindLower == "rollout" && obj.Spec.WorkloadRef != nil && obj.Spec.Template == nil {
			return extracted{}, fmt.Errorf("rollout %q: %w", name, errWorkloadRef)
		}
		workloadKey := hpaKey(hdr.Kind, cmp.Or(hdr.Metadata.Namespace, defaultNamespace), name)
		if generated {
			// A generated name never matches a scaleTargetRef, and the trailing * can't clash with a name.
			workloadKey += "*"
		}

		tmpl := obj.Spec.Template
		if kindLower == "cronjob" && obj.Spec.JobTemplate != nil {
			tmpl = obj.Spec.JobTemplate.Spec.Template
		}
		var containers []models.ContainerSpec
		var podRequests *models.Resources
		var containersUnpriced map[string]string
		if tmpl != nil {
			if pr := tmpl.Spec.Resources; hasCPUOrMemory(pr) {
				r := effectiveRequests(pr)
				podRequests = &r
			}
			containersUnpriced = map[string]string{}
			for _, c := range append(slices.Clone(tmpl.Spec.InitContainers), tmpl.Spec.Containers...) {
				recordUnpriced(containersUnpriced, c.Name, c)
			}
			if len(containersUnpriced) > 0 && !generated {
				unpricedOf[workloadKey] = containersUnpriced
			}
			containers = make([]models.ContainerSpec, 0, len(tmpl.Spec.Containers)+len(tmpl.Spec.InitContainers))
			for _, c := range tmpl.Spec.InitContainers {
				// Native Kubernetes sidecars (restartPolicy: Always) run for the pod's full lifetime;
				// ordinary one-shot init containers do not.
				if strings.EqualFold(c.RestartPolicy, "Always") {
					containers = append(containers, models.ContainerSpec{
						Name:     c.Name,
						Requests: effectiveRequests(c.Resources),
					})
				}
			}
			for _, c := range tmpl.Spec.Containers {
				containers = append(containers, models.ContainerSpec{
					Name:     c.Name,
					Requests: effectiveRequests(c.Resources),
				})
			}
		}

		var replicas *int
		if kindLower != "daemonset" && kindLower != "job" && kindLower != "cronjob" && obj.Spec.Replicas != nil {
			r := *obj.Spec.Replicas
			replicas = &r
		}

		all = append(all, extractedWorkload{
			key:         workloadKey,
			generated:   generated,
			podRequests: podRequests,
			unpriced:    containersUnpriced,
			spec: models.WorkloadSpec{
				Kind:       hdr.Kind,
				Name:       name,
				Namespace:  hdr.Metadata.Namespace,
				Replicas:   replicas,
				Containers: containers,
			},
		})
	}

	ex := extracted{
		setAside:     map[string]models.SkippedWorkload{},
		fingerprints: map[string]string{},
		unpriced:     map[string]string{},
	}
	generatedPods := map[string][]string{}
	for _, e := range all {
		w := e.spec
		if autoscaled[e.key] && !e.generated {
			w.Autoscaled = true
		}
		// A pod's unpriced resources are used once per pod, so a change in how many pods run changes
		// them as much as a change in the quantity does.
		pods := podCount(w)
		for key, q := range unpricedOf[e.key] {
			ex.unpriced[e.key+"/"+key] = q + " x " + pods
		}
		fingerprint := podFingerprint(w, e.podRequests, e.unpriced)
		switch {
		case e.generated:
			generatedPods[e.key] = append(generatedPods[e.key], fingerprint)
			ex.setAside[e.key] = models.SkippedWorkload{Kind: w.Kind, Name: w.Name, Reason: reasonGeneratedName}
			continue
		case e.podRequests != nil:
			ex.setAside[e.key] = models.SkippedWorkload{Kind: w.Kind, Name: w.Name, Reason: reasonPodResources}
		}
		ex.fingerprints[e.key] = fingerprint
		ex.workloads = append(ex.workloads, w)
		ex.keys = append(ex.keys, e.key)
	}
	// Workloads sharing a generated-name prefix can't be told apart, so they are compared as a group:
	// adding, removing or changing any of them changes the group.
	for key, fingerprints := range generatedPods {
		slices.Sort(fingerprints)
		ex.fingerprints[key] = strings.Join(fingerprints, "\n")
	}
	return ex, nil
}

// extractedWorkload is a workload as one revision's manifests render it, before autoscalers are applied.
type extractedWorkload struct {
	key         string
	generated   bool
	podRequests *models.Resources // nil when the pod sets no pod-level CPU or memory
	unpriced    map[string]string // the containers' extended resources, such as GPUs, by container, section and name
	spec        models.WorkloadSpec
}

// podFingerprint describes the pods a workload runs: how many, what each container and, when set, the
// pod as a whole request, and the extended resources, such as GPUs, its containers request or limit.
// Two workloads with the same fingerprint cost the same.
func podFingerprint(w models.WorkloadSpec, podRequests *models.Resources, unpriced map[string]string) string {
	parts := make([]string, 0, len(w.Containers)+len(unpriced)+2)
	parts = append(parts, "pods="+podCount(w))
	if podRequests != nil {
		parts = append(parts, fmt.Sprintf("pod=%g,%g", podRequests.CPUCores, podRequests.MemoryBytes))
	}
	containers := make([]string, 0, len(w.Containers))
	for _, c := range w.Containers {
		containers = append(containers, fmt.Sprintf("%q=%g,%g", c.Name, c.Requests.CPUCores, c.Requests.MemoryBytes))
	}
	for _, key := range slices.Sorted(maps.Keys(unpriced)) {
		containers = append(containers, fmt.Sprintf("%q=%s", key, unpriced[key]))
	}
	slices.Sort(containers)
	return strings.Join(append(parts, containers...), " ")
}

// setAsideUnpriceable takes out of both revisions' workloads those the change-cost API can't price on
// either side, and returns the ones among them whose pods differ between base and head, so that they
// can be listed as not priced. One unchanged on both sides changes no cost, so it is not listed.
func setAsideUnpriceable(base, head extracted) (baseWorkloads, headWorkloads []models.WorkloadSpec, changed []models.SkippedWorkload) {
	both := maps.Clone(base.setAside)
	maps.Copy(both, head.setAside)
	for _, key := range slices.Sorted(maps.Keys(both)) {
		if base.fingerprints[key] == head.fingerprints[key] {
			continue
		}
		skipped, ok := head.setAside[key]
		if !ok {
			skipped = base.setAside[key]
		}
		changed = append(changed, skipped)
	}
	return keep(base, head.setAside), keep(head, base.setAside), changed
}

// keep returns the workloads of ex that neither ex nor other sets aside.
func keep(ex extracted, other map[string]models.SkippedWorkload) []models.WorkloadSpec {
	var out []models.WorkloadSpec
	for i, w := range ex.workloads {
		if _, ok := ex.setAside[ex.keys[i]]; ok {
			continue
		}
		if _, ok := other[ex.keys[i]]; ok {
			continue
		}
		out = append(out, w)
	}
	return out
}

// hasCPUOrMemory reports whether requirements request or limit CPU or memory.
func hasCPUOrMemory(r resourceRequirements) bool {
	for _, list := range []map[string]resource.Quantity{r.Requests, r.Limits} {
		if _, ok := list["cpu"]; ok {
			return true
		}
		if _, ok := list["memory"]; ok {
			return true
		}
	}
	return false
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

// effectiveRequests returns the CPU and memory requests of a container or a pod, defaulting an omitted
// request to its corresponding limit the way Kubernetes admission defaulting does, while preserving an
// explicit zero request.
func effectiveRequests(r resourceRequirements) models.Resources {
	var res models.Resources
	if q, ok := r.Requests["cpu"]; ok {
		res.CPUCores = q.AsApproximateFloat64()
	} else if q, ok := r.Limits["cpu"]; ok {
		res.CPUCores = q.AsApproximateFloat64()
	}
	if q, ok := r.Requests["memory"]; ok {
		res.MemoryBytes = float64(q.Value())
	} else if q, ok := r.Limits["memory"]; ok {
		res.MemoryBytes = float64(q.Value())
	}
	return res
}

func hpaKey(kind, namespace, name string) string {
	return strings.ToLower(kind) + "/" + namespace + "/" + name
}
