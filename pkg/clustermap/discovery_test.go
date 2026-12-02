package clustermap

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/OctopusDeploy/cost-intelligence-argocd/pkg/exporter"
)

func TestDiscovery_AskingForTheNamesNeverReadsThem(t *testing.T) {
	t.Parallel()

	calls := 0
	d := NewDiscovery(func(context.Context) ([]string, error) { calls++; return []string{"eks-a"}, nil }, time.Hour)

	assert.Empty(t, d.IDs(), "nothing read yet")
	_, found := d.Match("eks-a")
	assert.False(t, found)
	assert.False(t, d.Settled())
	assert.Zero(t, calls, "a request never waits for the backend")

	assert.Equal(t, time.Hour, d.refresh(context.Background()))
	assert.Equal(t, []string{"eks-a"}, d.IDs())
	assert.True(t, d.Settled())
	assert.Equal(t, 1, calls)
}

func TestDiscovery_AFailureKeepsTheLastNamesAndRetriesSoon(t *testing.T) {
	t.Parallel()

	fail := false
	d := NewDiscovery(func(context.Context) ([]string, error) {
		if fail {
			return nil, errors.New("aggregator down")
		}
		return []string{"eks-a"}, nil
	}, time.Hour)
	d.refresh(context.Background())
	fail = true

	assert.Equal(t, retryAfter, d.refresh(context.Background()), "tried again after a minute, not after the ttl")
	assert.Equal(t, []string{"eks-a"}, d.IDs(), "the last names")
	assert.True(t, d.Settled(), "a later failure keeps the names it has")
}

func TestDiscovery_IsNotSettledUntilARead(t *testing.T) {
	t.Parallel()

	d := NewDiscovery(func(context.Context) ([]string, error) { return nil, errors.New("aggregator down") }, time.Hour)

	assert.Equal(t, retryAfter, d.refresh(context.Background()))
	assert.False(t, d.Settled(), "never read: a cluster it doesn't name may only be one it doesn't know yet")
}

func TestDiscovery_RunReadsInTheBackgroundUntilCancelled(t *testing.T) {
	t.Parallel()

	d := NewDiscovery(func(context.Context) ([]string, error) { return []string{"eks-a"}, nil }, time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { d.Run(ctx); close(done) }()

	require.Eventually(t, d.Settled, 5*time.Second, 5*time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop when its context was cancelled")
	}
}

func TestDiscovery_MatchIgnoresCase(t *testing.T) {
	t.Parallel()

	d := NewDiscovery(func(context.Context) ([]string, error) { return []string{"eks-prod-eu"}, nil }, time.Hour)
	d.refresh(context.Background())

	id, ok := d.Match("EKS-Prod-EU")
	assert.True(t, ok)
	assert.Equal(t, "eks-prod-eu", id)
	_, ok = d.Match("eks-prod-us")
	assert.False(t, ok)
	_, ok = d.Match("")
	assert.False(t, ok)
}

func TestMap_IsSettledWithoutDiscoveryAndAfterItReads(t *testing.T) {
	t.Parallel()

	m, err := New("eks-local", nil)
	require.NoError(t, err)
	assert.True(t, m.Settled())

	d := NewDiscovery(func(context.Context) ([]string, error) { return nil, errors.New("down") }, time.Hour)
	assert.False(t, m.WithDiscovery(d).Settled())
	assert.True(t, exporter.Settled(exporter.LocalOnly{}), "a scope that can't tell is settled")
	assert.False(t, exporter.Settled(m))
}

func TestClusterFor_TakesAClusterNamedAsTheBackendNamesIt(t *testing.T) {
	t.Parallel()

	d := NewDiscovery(func(context.Context) ([]string, error) { return []string{"eks-prod-us", "eks-prod-eu"}, nil }, time.Hour)
	d.refresh(context.Background())
	m := testMap(t).WithDiscovery(d)

	id, ok := m.ClusterFor(exporter.Destination{Name: "eks-prod-us"})
	require.True(t, ok)
	assert.Equal(t, "eks-prod-us", id, "named as Kubecost names it")

	id, ok = m.ClusterFor(exporter.Destination{Name: "prod-eu"})
	require.True(t, ok)
	assert.Equal(t, "eks-prod-eu", id, "an entry of the map comes first")

	_, ok = m.ClusterFor(exporter.Destination{Name: "unknown"})
	assert.False(t, ok)
	_, ok = m.ClusterFor(exporter.Destination{Server: "https://eks-prod-us"})
	assert.False(t, ok, "a server URL is not a name")
}
