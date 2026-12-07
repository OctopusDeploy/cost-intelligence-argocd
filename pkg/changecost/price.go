// Package changecost estimates what a proposed change to an application's workloads, such as a pull
// request to its GitOps repository, will cost a month. It compares the workloads the manifests render
// at a base revision with those at a head revision, and prices the difference at the rates OpenCost
// measured on this cluster over the last day. Nothing is stored.
package changecost

import (
	"cmp"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/OctopusDeploy/cost-intelligence-argocd/pkg/models"
	"github.com/OctopusDeploy/cost-intelligence-argocd/pkg/opencost"
)

// Bounds on a request, which comes from CI.
const (
	MaxWorkloads  = 500
	MaxContainers = 50
	MaxReplicas   = 10000
	// MaxCPUCores and MaxMemoryBytes bound a container's requests well above any node, so a priced
	// change stays a finite number.
	MaxCPUCores    = 10000
	MaxMemoryBytes = 1 << 50
	maxNameLength  = 253
)

// windowHours is the period the container allocations cover: the last day.
const windowHours = 24.0

// kinds are the workloads a change may list, by their lowercased kind.
var kinds = map[string]bool{
	"deployment": true, "statefulset": true, "daemonset": true, "replicaset": true, "rollout": true,
	"job": true, "cronjob": true,
}

// Input is what a change is priced against.
type Input struct {
	// Namespace is the application's deployment namespace, the one OpenCost measured.
	Namespace string
	// App are the resources the application's latest record measured it by. Only the pods they own
	// show what a workload uses and what it was charged; nil means none do.
	App models.ManagedResources
	// Containers are the containers OpenCost measured in Namespace over the last day.
	Containers []models.ContainerAllocation
	// ClusterRate is the cluster's average rate, for a workload with no rate of its own in a namespace
	// with none either; nil when unknown.
	ClusterRate *models.Rate
}

// Validate rejects a change that can't be priced or is larger than any application's.
func Validate(req models.ChangeRequest) error {
	for _, side := range sides(req) {
		if len(side.workloads) > MaxWorkloads {
			return fmt.Errorf("%s lists more than %d workloads", side.name, MaxWorkloads)
		}
		for _, w := range side.workloads {
			if err := validateWorkload(w); err != nil {
				return fmt.Errorf("%s: %w", side.name, err)
			}
		}
	}
	return ValidateFor(req, "")
}

// ValidateFor rejects a workload listed twice on one side once those that name no namespace take
// namespace, the application's, as Price pairs them.
func ValidateFor(req models.ChangeRequest, namespace string) error {
	for _, side := range sides(req) {
		seen := map[string]bool{}
		for _, w := range side.workloads {
			k := key(w, cmp.Or(w.Namespace, namespace))
			if seen[k] {
				return fmt.Errorf("%s lists %s %q twice", side.name, w.Kind, w.Name)
			}
			seen[k] = true
		}
	}
	return nil
}

type side struct {
	name      string
	workloads []models.WorkloadSpec
}

func sides(req models.ChangeRequest) []side {
	return []side{{"base", req.Base}, {"head", req.Head}}
}

func validateWorkload(w models.WorkloadSpec) error {
	if !kinds[strings.ToLower(w.Kind)] {
		return fmt.Errorf("workload %q: unsupported kind %q", w.Name, w.Kind)
	}
	if w.Name == "" || len(w.Name) > maxNameLength {
		return fmt.Errorf("%s: the name must be 1 to %d characters", w.Kind, maxNameLength)
	}
	if len(w.Namespace) > maxNameLength {
		return fmt.Errorf("%s %q: the namespace is longer than %d characters", w.Kind, w.Name, maxNameLength)
	}
	if w.Replicas != nil && (*w.Replicas < 0 || *w.Replicas > MaxReplicas) {
		return fmt.Errorf("%s %q: replicas must be 0 to %d", w.Kind, w.Name, MaxReplicas)
	}
	if len(w.Containers) > MaxContainers {
		return fmt.Errorf("%s %q has more than %d containers", w.Kind, w.Name, MaxContainers)
	}
	names := map[string]bool{}
	for _, c := range w.Containers {
		if c.Name == "" || len(c.Name) > maxNameLength {
			return fmt.Errorf("%s %q: a container name must be 1 to %d characters", w.Kind, w.Name, maxNameLength)
		}
		if names[c.Name] {
			return fmt.Errorf("%s %q lists container %q twice", w.Kind, w.Name, c.Name)
		}
		names[c.Name] = true
		if !amount(c.Requests.CPUCores, MaxCPUCores) || !amount(c.Requests.MemoryBytes, MaxMemoryBytes) {
			return fmt.Errorf("%s %q, container %q: a request must be from zero to %d cores and %d bytes",
				w.Kind, w.Name, c.Name, MaxCPUCores, int64(MaxMemoryBytes))
		}
	}
	return nil
}

// amount reports whether v is a number from zero to most; NaN is neither.
func amount(v, most float64) bool { return v >= 0 && v <= most }

// key identifies a workload by its kind, its namespace and its name.
func key(w models.WorkloadSpec, namespace string) string {
	return strings.ToLower(w.Kind) + "/" + namespace + "/" + w.Name
}

// NamespaceRate is the average rate OpenCost charged the containers of a namespace, or false when it
// charged none of them for both CPU and memory.
func NamespaceRate(containers []models.ContainerAllocation) (models.Rate, bool) {
	return rateOf(containers)
}

// Price estimates the monthly cost of a change, which Validate and ValidateFor have accepted. Workloads come in head's
// order, then those only base has; those whose requests and pods do not change are left out.
func Price(req models.ChangeRequest, in Input) models.ChangeCost {
	out := models.ChangeCost{Workloads: []models.WorkloadChange{}, Skipped: []models.SkippedWorkload{}}
	// A workload that names no namespace takes the application's, so it pairs with one that names it.
	keyOf := func(w models.WorkloadSpec) string { return key(w, cmp.Or(w.Namespace, in.Namespace)) }
	base := map[string]*models.WorkloadSpec{}
	for i := range req.Base {
		base[keyOf(req.Base[i])] = &req.Base[i]
	}
	inHead := map[string]bool{}
	var pairs []pair
	for i := range req.Head {
		inHead[keyOf(req.Head[i])] = true
		pairs = append(pairs, pair{before: base[keyOf(req.Head[i])], after: &req.Head[i]})
	}
	for i := range req.Base {
		if !inHead[keyOf(req.Base[i])] {
			pairs = append(pairs, pair{before: &req.Base[i]})
		}
	}

	nsRate, nsRated := NamespaceRate(in.Containers)
	for _, p := range pairs {
		spec := p.spec()
		if spec.Namespace != "" && spec.Namespace != in.Namespace {
			out.Skipped = append(out.Skipped, models.SkippedWorkload{
				Kind: spec.Kind, Name: spec.Name,
				Reason: fmt.Sprintf("deploys to namespace %s, not the application's namespace %s", spec.Namespace, in.Namespace),
			})
			continue
		}
		change, changed := price(p, in, nsRate, nsRated)
		if !changed {
			continue
		}
		if change.MonthlyChange != nil {
			out.MonthlyChange += *change.MonthlyChange
		}
		out.Workloads = append(out.Workloads, change)
	}
	return out
}

// pair is one workload at base and at head; either is nil where it does not exist.
type pair struct{ before, after *models.WorkloadSpec }

// spec is the workload as head has it, or as base had it when head removes it.
func (p pair) spec() *models.WorkloadSpec {
	if p.after != nil {
		return p.after
	}
	return p.before
}

// measurement is what OpenCost measured of one workload's pods over the last day.
type measurement struct {
	rate  models.Rate
	rated bool
	// pods is the average number of pods over the period the runs cover, and window over the whole
	// day, for kinds that run only at times. Both are 0 when nothing ran.
	pods, window float64
	// declared is the replicas head declares, for an autoscaled workload that has not run.
	declared float64
	// usage is each container's average use while it ran.
	usage map[string]models.Resources
}

// price prices one workload's change; false when neither its pods nor its requests change.
func price(p pair, in Input, nsRate models.Rate, nsRated bool) (models.WorkloadChange, bool) {
	spec := p.spec()
	kind := strings.ToLower(spec.Kind)
	m := measure(*spec, in)
	// An autoscaled side that has not run starts from the replicas head declares, so a change to the
	// replicas alone, which the autoscaler overrides, is not priced. When head removes the autoscaler,
	// base starts from its own.
	m.declared = *replicas(spec)
	mBefore := m
	if p.before != nil && (p.after == nil || !p.after.Autoscaled) {
		mBefore.declared = *replicas(p.before)
	}

	before, after := state(p.before, kind, mBefore), state(p.after, kind, m)
	if before != nil && after != nil && same(before, after) {
		return models.WorkloadChange{}, false
	}
	change := models.WorkloadChange{
		Kind: spec.Kind, Name: spec.Name, Change: models.WorkloadChanged, Autoscaled: spec.Autoscaled,
		Before: before, After: after,
	}
	switch {
	case before == nil:
		change.Change = models.WorkloadAdded
	case after == nil:
		change.Change = models.WorkloadRemoved
	}

	rate := m.rate
	switch {
	case (before != nil && before.Pods == nil) || (after != nil && after.Pods == nil):
		change.Basis = models.BasisNone
		return change, true
	case m.rated:
		change.Basis = models.BasisMeasured
	case nsRated:
		rate, change.Basis = nsRate, models.BasisNamespace
	case in.ClusterRate != nil:
		rate, change.Basis = *in.ClusterRate, models.BasisCluster
	default:
		change.Basis = models.BasisNone
		return change, true
	}
	monthly := monthlyCost(after, rate, m.usage) - monthlyCost(before, rate, m.usage)
	change.MonthlyChange = &monthly
	return change, true
}

// measure collects the runs of a workload that the application owns: never another application's
// pods, even when they carry the workload's name.
func measure(w models.WorkloadSpec, in Input) measurement {
	m := measurement{usage: map[string]models.Resources{}}
	if in.App == nil {
		return m
	}
	own := models.ManagedResources{{Kind: w.Kind, Name: w.Name, Namespace: in.Namespace}}
	var runs []models.ContainerAllocation
	for _, c := range in.Containers {
		if own.OwnsPod(in.Namespace, c.ControllerKind, c.Controller, c.Pod) &&
			in.App.OwnsPod(in.Namespace, c.ControllerKind, c.Controller, c.Pod) {
			runs = append(runs, c)
		}
	}
	m.rate, m.rated = rateOf(runs)

	podHours := map[string]float64{}
	type sums struct{ cpu, ram, hours float64 }
	usage := map[string]sums{}
	var first, last time.Time
	for _, r := range runs {
		podHours[r.Pod] = math.Max(podHours[r.Pod], r.Hours)
		if !r.Start.IsZero() && (first.IsZero() || r.Start.Before(first)) {
			first = r.Start
		}
		if r.End.After(last) {
			last = r.End
		}
		u := usage[r.Container]
		usage[r.Container] = sums{u.cpu + r.CPUUsageCores*r.Hours, u.ram + r.RAMUsageBytes*r.Hours, u.hours + r.Hours}
	}
	for name, u := range usage {
		if u.hours > 0 {
			m.usage[name] = models.Resources{CPUCores: u.cpu / u.hours, MemoryBytes: u.ram / u.hours}
		}
	}
	var total, longest float64
	for _, h := range podHours {
		total += h
		longest = math.Max(longest, h)
	}
	// The period the runs cover, from OpenCost's start and end of each pod's allocation, so a rollout
	// during the day, which replaces every pod, does not count them twice, and a workload younger than
	// a day is not counted as a fraction of a pod. A workload scaled to zero for part of the period
	// counts as fewer pods. Without times, the longest run stands for the period.
	period := longest
	if !first.IsZero() && last.After(first) {
		period = last.Sub(first).Hours()
	}
	if period > 0 {
		m.pods = total / period
	}
	m.window = total / windowHours
	return m
}

// rateOf is what OpenCost charged runs per core-hour and per byte-hour; false unless it charged them
// for both. A run with a negative cost is left out, and a cost that rounded to nothing is no rate of
// $0: OpenCost rounds each allocation's cost.
func rateOf(runs []models.ContainerAllocation) (models.Rate, bool) {
	var cpuCost, coreHours, ramCost, byteHours float64
	for _, r := range runs {
		if r.CPUCost < 0 || r.RAMCost < 0 {
			continue
		}
		cpuCost += r.CPUCost
		coreHours += r.CPUCoreHours
		ramCost += r.RAMCost
		byteHours += r.RAMByteHours
	}
	if coreHours <= 0 || byteHours <= 0 || cpuCost <= 0 || ramCost <= 0 {
		return models.Rate{}, false
	}
	return models.Rate{CPUPerCoreHour: cpuCost / coreHours, RAMPerByteHour: ramCost / byteHours}, true
}

// state is a workload's pods and requests on one side of the change, nil where it does not exist.
// Jobs and CronJobs run the pods they ran over the day, DaemonSets and autoscaled workloads the pods
// they ran (an autoscaled one that has not run, the replicas head declares), and anything else its
// replicas. Pods are nil when they can't be known: a Job, CronJob or
// DaemonSet that has not run.
func state(w *models.WorkloadSpec, kind string, m measurement) *models.WorkloadState {
	if w == nil {
		return nil
	}
	s := &models.WorkloadState{Containers: append([]models.ContainerSpec{}, w.Containers...)}
	switch {
	case kind == "job" || kind == "cronjob":
		s.Pods = known(m.window)
	case kind == "daemonset":
		s.Pods = known(m.pods)
	case w.Autoscaled && m.pods > 0:
		s.Pods = &m.pods
	case w.Autoscaled:
		s.Pods = &m.declared
	default:
		s.Pods = replicas(w)
	}
	return s
}

// replicas is what a workload declares, one when it leaves them out.
func replicas(w *models.WorkloadSpec) *float64 {
	n := 1.0
	if w.Replicas != nil {
		n = float64(*w.Replicas)
	}
	return &n
}

func known(pods float64) *float64 {
	if pods <= 0 {
		return nil
	}
	return &pods
}

// same reports whether two states bill the same: the same pods and the same requests.
func same(a, b *models.WorkloadState) bool {
	if (a.Pods == nil) != (b.Pods == nil) || (a.Pods != nil && *a.Pods != *b.Pods) || len(a.Containers) != len(b.Containers) {
		return false
	}
	requests := map[string]models.Resources{}
	for _, c := range a.Containers {
		requests[c.Name] = c.Requests
	}
	for _, c := range b.Containers {
		if r, ok := requests[c.Name]; !ok || r != c.Requests {
			return false
		}
	}
	return true
}

// monthlyCost is what a workload's pods cost a month, each container billed for the larger of its
// request and what it used, projected onto the same 30-day month as stored costs.
func monthlyCost(s *models.WorkloadState, rate models.Rate, usage map[string]models.Resources) float64 {
	if s == nil || s.Pods == nil {
		return 0
	}
	var hourly float64
	for _, c := range s.Containers {
		u := usage[c.Name]
		hourly += rate.CPUPerCoreHour*math.Max(c.Requests.CPUCores, u.CPUCores) +
			rate.RAMPerByteHour*math.Max(c.Requests.MemoryBytes, u.MemoryBytes)
	}
	return hourly * *s.Pods * opencost.MonthHours
}
