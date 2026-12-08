package exporter

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"

	"github.com/OctopusDeploy/cost-intelligence-argocd/pkg/models"
)

// Application is an Argo CD Application and the workloads it manages now.
type Application struct {
	Ref models.AppRef
	// Destination is where the Application deploys.
	Destination Destination
	// Workloads are the pod-owning resources in the Application's status, each with its namespace.
	Workloads models.ManagedResources
}

// Destination is an Application's spec.destination: a cluster, by server URL or by name, and the
// namespace its resources go to by default.
type Destination struct {
	Server    string `json:"server"`
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
}

// IsClusterOf says whether cluster, the cluster of the cost backend a cost record was measured in, is the
// one this destination is named after. A record measured there was not taken from a same-named namespace
// of another cluster, so it is not what deleting the cost of a remote Application is for: the cluster
// may only be quiet, or missing from the backend's list for a while.
// Names are compared ignoring case, as cluster discovery does.
func (d Destination) IsClusterOf(cluster string) bool {
	return cluster != "" && strings.EqualFold(cluster, d.Name)
}

// The local cluster's server URL and name in Argo CD, the cluster Argo CD runs in.
const (
	LocalServer = "https://kubernetes.default.svc"
	LocalName   = "in-cluster"
)

// Local reports whether the destination is the cluster Argo CD runs in, the only one the OpenCost
// this service queries measures.
func (d Destination) Local() bool {
	return (d.Server == "" || d.Server == LocalServer) && (d.Name == "" || d.Name == LocalName)
}

// Scope says which cluster of the cost backend an Application's cost is read from, if any. OpenCost
// measures only the cluster it runs in; Kubecost with an aggregator measures every cluster it knows.
type Scope interface {
	// ClusterFor returns the backend's name for the cluster dest deploys to, empty for the backend's
	// own cluster, and false when the cost of what deploys there can't be measured.
	ClusterFor(dest Destination) (id string, ok bool)
}

// Settler is implemented by a Scope that cannot always tell where a destination deploys: it learns the
// clusters of the backend, which can be out of reach (a restart, a timeout). Until it has, "not measured
// here" may only mean "not known yet".
type Settler interface {
	// Settled says whether what the scope learns is known for good, not from one read.
	Settled() bool
	// Read says whether the scope has read what it learns at least once.
	Read() bool
	// WaitRead waits for the first read of what the scope learns, or for ctx to be done.
	WaitRead(ctx context.Context)
}

// Settled says whether a destination the scope reports as not measured really is one. Deleting cost
// stored for an Application of another cluster waits until it does.
func Settled(s Scope) bool {
	st, ok := s.(Settler)
	return !ok || st.Settled()
}

// Read says whether the scope has read what it learns at least once. Before that, a destination it
// reports as not measured may only be one it does not know yet.
func Read(s Scope) bool {
	st, ok := s.(Settler)
	return !ok || st.Read()
}

// WaitRead waits, for at most wait, until the scope has read what it learns once, so a destination it
// reports as not measured is not one only because it has not read yet. A scope that learns nothing
// returns at once.
func WaitRead(ctx context.Context, s Scope, wait time.Duration) {
	st, ok := s.(Settler)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	st.WaitRead(ctx)
}

// LocalOnly is the Scope of a backend that measures only the cluster Argo CD runs in.
type LocalOnly struct{}

// ClusterFor measures the local cluster, and nothing elsewhere: a namespace of the same name here is
// not the Application's.
func (LocalOnly) ClusterFor(dest Destination) (string, bool) { return "", dest.Local() }

// ApplicationLister lists every Argo CD Application in the cluster.
type ApplicationLister interface {
	List(ctx context.Context) ([]Application, error)
}

var applicationResource = schema.GroupVersionResource{Group: "argoproj.io", Version: "v1alpha1", Resource: "applications"}

// listPageSize bounds each request to the Kubernetes API, so a cluster with thousands of
// Applications is listed in pages.
const listPageSize = 500

// KubeApplicationLister reads Applications from the Kubernetes API, in every namespace, so
// apps-in-any-namespace are included.
type KubeApplicationLister struct {
	client dynamic.Interface
}

// NewKubeApplicationLister reads Applications through client.
func NewKubeApplicationLister(client dynamic.Interface) *KubeApplicationLister {
	return &KubeApplicationLister{client: client}
}

// List returns every Application, sorted by namespace and name, but the chart's access Application,
// which deploys nothing.
func (l *KubeApplicationLister) List(ctx context.Context) ([]Application, error) {
	apps := []Application{}
	opts := metav1.ListOptions{Limit: listPageSize}
	for {
		list, err := l.client.Resource(applicationResource).Namespace(metav1.NamespaceAll).List(ctx, opts)
		if err != nil {
			return nil, fmt.Errorf("listing Argo CD Applications: %w", err)
		}
		for _, item := range list.Items {
			if item.GetLabels()[models.ClusterAccessLabel] == "true" {
				continue
			}
			app, err := parseApplication(item.Object)
			if err != nil {
				return nil, fmt.Errorf("reading Application %s/%s: %w", item.GetNamespace(), item.GetName(), err)
			}
			apps = append(apps, app)
		}
		if list.GetContinue() == "" {
			break
		}
		opts.Continue = list.GetContinue()
	}
	sort.Slice(apps, func(i, j int) bool {
		if apps[i].Ref.Namespace != apps[j].Ref.Namespace {
			return apps[i].Ref.Namespace < apps[j].Ref.Namespace
		}
		return apps[i].Ref.Name < apps[j].Ref.Name
	})
	return apps, nil
}

// applicationObject is the part of an Application the exporter reads.
type applicationObject struct {
	Metadata struct {
		Namespace string `json:"namespace"`
		Name      string `json:"name"`
	} `json:"metadata"`
	Spec struct {
		Destination Destination `json:"destination"`
	} `json:"spec"`
	Status struct {
		Resources models.ManagedResources `json:"resources"`
	} `json:"status"`
}

// parseApplication keeps the Application's pod owners. Argo CD leaves out the namespace of a
// resource it deploys to the destination's default; such a resource is in the destination namespace.
// A pod owner with neither is dropped, and one listed twice is kept once.
func parseApplication(object map[string]any) (Application, error) {
	encoded, err := json.Marshal(object)
	if err != nil {
		return Application{}, err
	}
	var obj applicationObject
	if err := json.Unmarshal(encoded, &obj); err != nil {
		return Application{}, err
	}

	workloads := models.ManagedResources{}
	seen := map[models.ManagedResource]bool{}
	for _, w := range obj.Status.Resources.Measured() {
		if w.Namespace == "" {
			w.Namespace = obj.Spec.Destination.Namespace
		}
		// Without a namespace, the workload's pods cannot be told from another namespace's. Argo CD
		// lists a kind once per API group, so the same workload can appear twice.
		if w.Namespace == "" || seen[w] {
			continue
		}
		seen[w] = true
		workloads = append(workloads, w)
	}
	return Application{
		Ref:         models.AppRef{Namespace: obj.Metadata.Namespace, Name: obj.Metadata.Name},
		Destination: obj.Spec.Destination,
		Workloads:   workloads,
	}, nil
}
