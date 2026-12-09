package clustermap

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	listTimeout = 10 * time.Second
	retryAfter  = time.Minute
)

// Discovery knows the cluster names the cost backend reports, so an Argo CD cluster registered under
// the name Kubecost uses needs no entry in the map. Run reads the names in the background, at start
// and again every ttl; a failure keeps the last names and is tried again after a minute. Asking for the
// names never waits for the backend: a request reads what was last read.
//
// A name stays known until it is missing from two successful reads in a row, so a read that is empty
// or incomplete cannot make that cluster's Applications look remote. The reads cover a week of cost, so
// a cluster quiet for a day or two is still named; one quiet for longer is not, and is told from a
// remote one by the cost already stored for it (see exporter.Destination.IsClusterOf).
type Discovery struct {
	list func(ctx context.Context) ([]string, error)
	ttl  time.Duration

	mu    sync.Mutex
	ids   []string // the last read
	prev  []string // the read before it
	reads int      // successful reads, so far
	first chan struct{}
}

// NewDiscovery returns a Discovery reading the names with list.
func NewDiscovery(list func(ctx context.Context) ([]string, error), ttl time.Duration) *Discovery {
	return &Discovery{list: list, ttl: ttl, first: make(chan struct{})}
}

// Run reads the names until ctx is done.
func (d *Discovery) Run(ctx context.Context) {
	for {
		timer := time.NewTimer(d.refresh(ctx))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// refresh reads the names once, holding the lock only to store them, and returns how long to wait
// before the next read.
func (d *Discovery) refresh(ctx context.Context) time.Duration {
	ctx, cancel := context.WithTimeout(ctx, listTimeout)
	ids, err := d.list(ctx)
	cancel()
	if err != nil {
		return retryAfter
	}
	d.mu.Lock()
	d.prev, d.ids = d.ids, ids
	d.reads++
	if d.reads == 1 {
		close(d.first)
	}
	d.mu.Unlock()
	return d.ttl
}

// IDs are the cluster names known: those of the last read and of the one before it, none before the
// first read.
func (d *Discovery) IDs() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Compact(slices.Sorted(slices.Values(slices.Concat(d.ids, d.prev))))
}

// Read says whether the names were read at least once. Until then, a cluster missing from them may only
// be one that has not been read yet, and an Application deploying there is not known to be elsewhere.
func (d *Discovery) Read() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.reads > 0
}

// WaitRead waits for the first read, or for ctx to be done, and says whether the names were read.
func (d *Discovery) WaitRead(ctx context.Context) bool {
	select {
	case <-d.first:
		return true
	case <-ctx.Done():
		return d.Read()
	}
}

// Settled says whether the names were read twice, so that a name missing now is missing for good and
// not because of one read. Deleting the cost of an Application that deploys to a cluster missing from
// them waits for it.
func (d *Discovery) Settled() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.reads > 1
}

// Match is the cluster name equal to name, ignoring case, if the backend reports one.
func (d *Discovery) Match(name string) (string, bool) {
	if name == "" {
		return "", false
	}
	for _, id := range d.IDs() {
		if strings.EqualFold(id, name) {
			return id, true
		}
	}
	return "", false
}
