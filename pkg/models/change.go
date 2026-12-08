package models

// ChangeRequest is a proposed change to an application's workloads: the pod-owning workloads its
// manifests render at a base revision and at a head revision, for example a pull request's.
type ChangeRequest struct {
	Base []WorkloadSpec `json:"base"`
	Head []WorkloadSpec `json:"head"`
}

// WorkloadSpec is a pod-owning workload as its manifest declares it.
type WorkloadSpec struct {
	// Kind is the workload's kind: Deployment, StatefulSet, DaemonSet, ReplicaSet, Rollout, Job or
	// CronJob.
	Kind string `json:"kind"`
	Name string `json:"name"`
	// Namespace is the workload's own namespace, empty when it takes the application's.
	Namespace string `json:"namespace,omitempty"`
	// Replicas is spec.replicas, nil when the manifest leaves it out (one replica).
	Replicas *int `json:"replicas,omitempty"`
	// Autoscaled is set when a HorizontalPodAutoscaler scales the workload, so its replicas are what
	// was measured running, not Replicas.
	Autoscaled bool            `json:"autoscaled,omitzero"`
	Containers []ContainerSpec `json:"containers"`
}

// ContainerSpec is a container of a workload's pod template and its resource requests.
type ContainerSpec struct {
	Name     string    `json:"name"`
	Requests Resources `json:"requests"`
}

// Rate is what CPU and memory cost per hour: per core and per byte.
type Rate struct {
	CPUPerCoreHour float64 `json:"cpuPerCoreHour"`
	RAMPerByteHour float64 `json:"ramPerByteHour"`
}

// How a workload's change was priced: at the rate its own pods were measured at, at the average rate
// of the pods in its namespace or of the cluster, or not at all.
const (
	BasisMeasured  = "measured"
	BasisNamespace = "namespace"
	BasisCluster   = "cluster"
	BasisNone      = "none"
)

// What a proposed change does to a workload.
const (
	WorkloadAdded   = "added"
	WorkloadRemoved = "removed"
	WorkloadChanged = "changed"
)

// ChangeCost is the estimated monthly cost of a proposed change to an application's workloads.
type ChangeCost struct {
	// Scope and CurrentMonthly are the application's stored cost, the baseline the change applies to:
	// CurrentMonthly is nil when there is none, or when the record measured the whole namespace (Scope
	// "namespace"), which the change of one application can't be added to.
	Scope          string   `json:"scope,omitempty"`
	CurrentMonthly *float64 `json:"currentMonthly"`
	// CloudMonthly is the application's stored cloud estimate a month, 0 when it has none, sent
	// beside CurrentMonthly so a budget covers the same total as the application's tab. It is nil
	// when there is no CurrentMonthly or the estimate could not be read.
	CloudMonthly *float64 `json:"cloudMonthly,omitempty"`
	// MonthlyChange is the sum of the workloads' priced changes.
	MonthlyChange float64          `json:"monthlyChange"`
	Workloads     []WorkloadChange `json:"workloads"`
	// Skipped are the workloads the change touches that were not estimated, with why.
	Skipped []SkippedWorkload `json:"skipped"`
	// NotEstimated, when set, is why nothing was estimated for the application.
	NotEstimated string `json:"notEstimated,omitempty"`
}

// WorkloadChange is one workload whose requests or replicas differ between base and head.
type WorkloadChange struct {
	Kind       string `json:"kind"`
	Name       string `json:"name"`
	Change     string `json:"change"`
	Basis      string `json:"basis"`
	Autoscaled bool   `json:"autoscaled,omitzero"`
	// Before and After are the workload at base and at head, nil where it does not exist.
	Before *WorkloadState `json:"before"`
	After  *WorkloadState `json:"after"`
	// MonthlyChange is nil when the change could not be priced (Basis "none").
	MonthlyChange *float64 `json:"monthlyChange"`
}

// WorkloadState is a workload's pods, on average over a day, and its containers' requests.
type WorkloadState struct {
	// Pods is nil when it is not known: a DaemonSet, Job or CronJob that has not run yet.
	Pods       *float64        `json:"pods"`
	Containers []ContainerSpec `json:"containers"`
}

// SkippedWorkload is a workload that was not estimated.
type SkippedWorkload struct {
	Kind   string `json:"kind"`
	Name   string `json:"name"`
	Reason string `json:"reason"`
}
