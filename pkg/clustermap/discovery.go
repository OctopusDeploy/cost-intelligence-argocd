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
type Discovery struct {
	list func(ctx context.Context) ([]string, error)
	ttl  time.Duration

	mu   sync.Mutex
	ids  []string
	read bool // a read succeeded
}

// NewDiscovery returns a Discovery reading the names with list.
func NewDiscovery(list func(ctx context.Context) ([]string, error), ttl time.Duration) *Discovery {
	return &Discovery{list: list, ttl: ttl}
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
	d.ids, d.read = ids, true
	d.mu.Unlock()
	return d.ttl
}

// IDs are the cluster names last read, none before the first read.
func (d *Discovery) IDs() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.ids)
}

// Settled says whether the names were read at least once. Until then, a cluster missing from them may
// only be one that has not been read yet, and an Application deploying there is not known to be
// elsewhere.
func (d *Discovery) Settled() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.read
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
