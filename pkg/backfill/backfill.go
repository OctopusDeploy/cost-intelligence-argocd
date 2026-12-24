// Package backfill measures, when the service starts, each Argo CD Application that has no cost record
// yet. Records are otherwise written after a sync, so without it a fresh install shows no costs until
// every application syncs again.
//
// A backfilled record is the one the sync hook writes, from the same OpenCost queries and with the
// application's share taken from the controllers in its status, but measured at install: its sync
// timestamp is empty and it is never the baseline of a change since the last sync. It is only ever a
// first record. An application that has one, even one a sync saved while the backfill ran, keeps it.
//
// Every API replica runs the backfill when it starts, one at a time: a replica waits for another's to
// finish, then measures only what is still missing, so OpenCost is not queried once per replica.
package backfill

import (
	"context"
	"fmt"
	"log"
	"sort"
	"sync"
	"time"

	"github.com/OctopusDeploy/cost-intelligence-argocd/pkg/exporter"
	"github.com/OctopusDeploy/cost-intelligence-argocd/pkg/hook"
	"github.com/OctopusDeploy/cost-intelligence-argocd/pkg/models"
	"github.com/OctopusDeploy/cost-intelligence-argocd/pkg/opencost"
	"github.com/OctopusDeploy/cost-intelligence-argocd/pkg/validation"
)

// lockName is the lock replicas take turns on.
const lockName = "startup-backfill"

// RunTimeout bounds one run, waiting for the lock included, so a dependency that hangs cannot keep
// the lock other replicas wait on.
const RunTimeout = 15 * time.Minute

// discoveryWait bounds how long a run waits for the first read of the cost backend's cluster names.
const discoveryWait = 30 * time.Second

// RetryDelays are the waits before running again while a run left Applications unmeasured: on a fresh
// install OpenCost may start alongside the service and have no data, or not answer, at first.
var RetryDelays = []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute}

// Store is the storage the backfill reads and writes.
type Store interface {
	ListLatestActuals(ctx context.Context) ([]models.CostActual, error)
	SaveFirstActual(ctx context.Context, actual *models.CostActual) (bool, error)
	SaveActual(ctx context.Context, actual *models.CostActual) error
	Lock(ctx context.Context, name string) (unlock func(), err error)
	DeleteMeasurements(ctx context.Context, app models.AppRef) (bool, error)
}

// Result counts the Applications a run saw, by what it did with them.
type Result struct {
	// Saved got their first record.
	Saved int
	// Refreshed already had a record, and got a new one from a daily refresh.
	Refreshed int
	// Recorded already had a record, or got one from a sync during the run.
	Recorded int
	// Remote deploy to a cluster other than the one OpenCost measures.
	Remote int
	// Removed are the Remote ones whose stored cost PruneRemote deleted: it measured a namespace of
	// this cluster, not theirs.
	Removed int
	// NoNamespace have no valid destination namespace to measure.
	NoNamespace int
	// NoData deploy to a namespace OpenCost has no data for yet.
	NoData int
	// Failed could not be measured or saved; a retry or the next start tries again.
	Failed int
}

func (r *Result) add(o Result) {
	r.Saved += o.Saved
	r.Refreshed += o.Refreshed
	r.Recorded += o.Recorded
	r.Remote += o.Remote
	r.Removed += o.Removed
	r.NoNamespace += o.NoNamespace
	r.NoData += o.NoData
	r.Failed += o.Failed
}

// Backfill measures the Applications without a cost record.
type Backfill struct {
	apps        exporter.ApplicationLister
	store       Store
	client      *opencost.Client
	concurrency int
	logger      *log.Logger
	// pruneRemote deletes the stored cost of the Applications deploying to another cluster.
	pruneRemote bool
	// scope says which cluster of the cost backend each Application is measured in.
	scope exporter.Scope
}

// unit is what one measurement covers: a namespace of one cluster of the cost backend.
type unit struct{ cluster, namespace string }

// New returns a backfill measuring up to concurrency namespaces at once.
func New(apps exporter.ApplicationLister, store Store, client *opencost.Client, concurrency int, logger *log.Logger) *Backfill {
	return &Backfill{apps: apps, store: store, client: client, concurrency: max(concurrency, 1), logger: logger, scope: exporter.LocalOnly{}}
}

// WithScope has the backfill measure the clusters scope maps, instead of only the one Argo CD runs in.
func (b *Backfill) WithScope(scope exporter.Scope) *Backfill {
	b.scope = scope
	return b
}

// PruneRemote has each run also delete the stored cost of the Applications that deploy to another
// cluster. It can't be undone, so it is off unless asked for.
func (b *Backfill) PruneRemote() *Backfill {
	b.pruneRemote = true
	return b
}

// Run measures every Application without a cost record, and with PruneRemote deletes the stored cost
// of those that deploy to another cluster, once another replica's run, if any, is over. A namespace
// that fails is counted in Result.Failed rather than returned; the error is for what stops the
// whole run.
func (b *Backfill) Run(ctx context.Context) (Result, error) {
	return b.run(ctx, 0)
}

// Refresh is a run that also measures again the Applications whose latest record is older than
// after, saving a MeasuredOnDaily record beside the sync ones, which stay the baselines of a change
// since the last sync. A namespace with no data keeps its last record. Applications without a record,
// such as new ones the cost backend has only just seen, are measured as in Run.
func (b *Backfill) Refresh(ctx context.Context, after time.Duration) (Result, error) {
	return b.run(ctx, after)
}

func (b *Backfill) run(ctx context.Context, after time.Duration) (Result, error) {
	unlock, err := b.store.Lock(ctx, lockName)
	if err != nil {
		return Result{}, fmt.Errorf("taking the backfill lock: %w", err)
	}
	defer unlock()

	// The names of the cost backend's clusters are read in the background; an Application deploying to
	// one of them looks remote until they are.
	exporter.WaitRead(ctx, b.scope, discoveryWait)
	apps, err := b.apps.List(ctx)
	if err != nil {
		return Result{}, err
	}
	recorded, err := b.store.ListLatestActuals(ctx)
	if err != nil {
		return Result{}, fmt.Errorf("listing cost records: %w", err)
	}

	has := make(map[models.AppRef]bool, len(recorded))
	for _, r := range recorded {
		has[models.AppRef{Namespace: r.ApplicationNamespace, Name: r.ApplicationName}] = true
	}
	var result Result
	byNamespace, stale := b.pending(apps, recorded, after, time.Now(), &result)
	if b.pruneRemote && len(stale) > 0 && !exporter.Settled(b.scope) {
		// An Application only the discovery of clusters would place looks remote while it is down.
		b.logger.Printf("Backfill: not deleting the stored cost of %d Applications that look to deploy to another cluster: the cost backend's clusters were not read twice yet", len(stale))
		stale = nil
	}
	if !b.pruneRemote {
		stale = nil
	}
	for _, app := range stale {
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		deleted, err := b.store.DeleteMeasurements(ctx, app)
		switch {
		case err != nil:
			b.logger.Printf("Backfill: deleting the stored cost of %s, which deploys to another cluster: %v", app, err)
			result.Failed++
		case deleted:
			result.Removed++
		}
	}
	units := make([]unit, 0, len(byNamespace))
	for u := range byNamespace {
		units = append(units, u)
	}
	sort.Slice(units, func(i, j int) bool {
		if units[i].cluster != units[j].cluster {
			return units[i].cluster < units[j].cluster
		}
		return units[i].namespace < units[j].namespace
	})

	var (
		mu  sync.Mutex
		wg  sync.WaitGroup
		sem = make(chan struct{}, b.concurrency)
	)
	for _, u := range units {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			wg.Wait()
			return result, ctx.Err()
		}
		wg.Add(1)
		go func() {
			defer func() {
				<-sem
				wg.Done()
			}()
			counts := b.measure(ctx, u, byNamespace[u], apps, has)
			mu.Lock()
			result.add(counts)
			mu.Unlock()
		}()
	}
	wg.Wait()
	return result, ctx.Err()
}

// RunWithRetries runs the backfill, then again after each of delays while a run fails or leaves
// namespaces without OpenCost data. Each run is bounded by RunTimeout and measures only what is still
// missing. report is called after each run, and not once ctx is done.
func (b *Backfill) RunWithRetries(ctx context.Context, delays []time.Duration, report func(Result, error)) {
	for attempt := 0; ; attempt++ {
		runCtx, cancel := context.WithTimeout(ctx, RunTimeout)
		result, err := b.Run(runCtx)
		cancel()
		if ctx.Err() != nil {
			return
		}
		report(result, err)
		if err == nil && result.NoData == 0 && result.Failed == 0 || attempt == len(delays) {
			return
		}
		timer := time.NewTimer(delays[attempt])
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return
		}
	}
}

// recordedAlready says whether ref has a cost record.
func recordedAlready(has map[models.AppRef]string, ref models.AppRef) bool {
	_, ok := has[ref]
	return ok
}

// pending groups the Applications to measure by the namespace they deploy to, and counts the others in
// result by why they are left out. stale are the Applications deploying to another cluster that have
// a cost record anyway, stored before such Applications were skipped. A record measured in the cluster
// the Application is named after is not stale: that cluster is quiet or missing from the backend's list
// for now, and the record is its own. An Application whose record is older than after is measured again.
func (b *Backfill) pending(apps []exporter.Application, recorded []models.CostActual, after time.Duration, now time.Time, result *Result) (byNamespace map[unit][]exporter.Application, stale []models.AppRef) {
	// has is the cluster of the backend each recorded Application was measured in.
	has := make(map[models.AppRef]string, len(recorded))
	due := make(map[models.AppRef]bool, len(recorded))
	for _, r := range recorded {
		ref := models.AppRef{Namespace: r.ApplicationNamespace, Name: r.ApplicationName}
		has[ref] = r.Cluster
		due[ref] = after > 0 && now.Sub(r.MeasuredAt) >= after
	}
	byNamespace = map[unit][]exporter.Application{}
	for _, app := range apps {
		cluster, measurable := b.scope.ClusterFor(app.Destination)
		switch ns := app.Destination.Namespace; {
		case !measurable && !exporter.Read(b.scope):
			// Not known to be elsewhere: the cost backend's clusters were not read yet. A retry or the
			// next start tells.
			result.Failed++
		case !measurable:
			// The cost backend measures the clusters it is mapped to; another cluster's namespace of
			// the same name would be measured instead.
			result.Remote++
			if measuredIn, ok := has[app.Ref]; ok && !app.Destination.IsClusterOf(measuredIn) {
				stale = append(stale, app.Ref)
			}
		case recordedAlready(has, app.Ref) && !(due[app.Ref] && ns != "" && validation.IsValidNamespace(ns)):
			result.Recorded++
		case ns == "" || !validation.IsValidNamespace(ns):
			// The sync hook falls back to the Application's own namespace, where it does not deploy.
			result.NoNamespace++
		default:
			byNamespace[unit{cluster, ns}] = append(byNamespace[unit{cluster, ns}], app)
		}
	}
	return byNamespace, stale
}

// measure measures one namespace and saves the first record of each Application deploying there. all
// are every Application, to tell whether one is the only one deploying to the namespace. has are
// the Applications with a record, which get a refreshed one instead of a first one.
func (b *Backfill) measure(ctx context.Context, u unit, apps, all []exporter.Application, has map[models.AppRef]bool) Result {
	var result Result
	namespace := u.namespace
	measured, err := hook.MeasureNamespace(opencost.WithCluster(ctx, u.cluster), b.client, namespace, b.logger)
	if err != nil {
		b.logger.Printf("Backfill: measuring namespace %s: %v", namespace, err)
		result.Failed = len(apps)
		return result
	}
	if !measured.HasData() {
		// An empty answer is unknown cost, not zero; a later sync or start measures it.
		result.NoData = len(apps)
		return result
	}
	_, sole := exporter.SoleApplication(all, b.scope, u.cluster, namespace)
	measured.SoleApplication(sole)
	for _, app := range apps {
		owners := app.Workloads
		if owners == nil {
			owners = models.ManagedResources{}
		}
		measured.Peers(exporter.PeerWorkloads(all, b.scope, u.cluster, namespace, app.Ref))
		if has[app.Ref] {
			actual := measured.Record(app.Ref, owners, time.Time{}, models.MeasuredOnDaily)
			if err := b.store.SaveActual(ctx, actual); err != nil {
				b.logger.Printf("Backfill: saving the refreshed %s: %v", app.Ref, err)
				result.Failed++
			} else {
				result.Refreshed++
			}
			continue
		}
		actual := measured.Record(app.Ref, owners, time.Time{}, models.MeasuredOnInstall)
		saved, err := b.store.SaveFirstActual(ctx, actual)
		switch {
		case err != nil:
			b.logger.Printf("Backfill: saving %s: %v", app.Ref, err)
			result.Failed++
		case saved:
			result.Saved++
		default:
			result.Recorded++
		}
	}
	return result
}
