import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

type Route = (url: string) => { status?: number; body: unknown } | undefined;

const json = (body: unknown, status = 200) =>
  new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } });

// stubFetch answers each request from the first route that knows it, and records every request.
function stubFetch(...routes: Route[]) {
  const fetchMock = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
    const url = String(input);
    for (const route of routes) {
      const answer = route(url);
      if (answer) return json(answer.body, answer.status);
    }
    throw new Error(`unexpected request ${url} ${JSON.stringify(init?.headers)}`);
  });
  vi.stubGlobal('fetch', fetchMock);
  return fetchMock;
}

const headersOf = (fetchMock: ReturnType<typeof stubFetch>, fragment: string) =>
  fetchMock.mock.calls.filter(([url]) => String(url).includes(fragment)).map(([, init]) => init?.headers);

// withFields answers like Argo CD 3.4, which returns an application's spec only when the fields
// ask for all of it: a nested field such as items.spec.project drops the spec.
const withFields = (url: string, items: { metadata: object; spec: object }[]) => {
  const fields = new URL(url, 'http://x').searchParams.get('fields')?.split(',');
  return { items: items.map(({ metadata, spec }) => (fields && !fields.includes('items.spec') ? { metadata } : { metadata, spec })) };
};

// The viewer can see the application shop-web, which the borrowed headers name.
const anyApp: Route = url =>
  url.startsWith('/api/v1/applications?limit=1')
    ? { body: withFields(url, [{ metadata: { namespace: 'argocd', name: 'shop-web' }, spec: { project: 'shop' } }]) }
    : undefined;

const config =
  (clusterScopeApp: { namespace: string; name: string } | null): Route =>
  url =>
    url.endsWith('/api/cost-analysis/config') ? { body: { clusterScopeApp } } : undefined;

// gateApp answers Argo CD's application list for the gate application with the given project, or
// with no items, as Argo CD does for an application the viewer may not get.
const gateApp =
  (project: string | null): Route =>
  url =>
    url.startsWith('/api/v1/applications?name=')
      ? { body: withFields(url, project ? [{ metadata: { name: 'cost-intel' }, spec: { project } }] : []) }
      : undefined;

const namespaces: Route = url =>
  url.endsWith('/api/cost-analysis/namespaces') ? { body: { namespaces: [] } } : undefined;

// Each test gets a fresh module, because the client caches headers for the session.
const loadApi = async () => {
  vi.resetModules();
  return import('./api');
};

describe('cluster-wide requests', () => {
  beforeEach(() => {
    vi.spyOn(console, 'error').mockImplementation(() => {});
  });
  afterEach(() => {
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  it('name the gate application, not whichever application the viewer happens to see', async () => {
    const fetchMock = stubFetch(anyApp, config({ namespace: 'argocd', name: 'cost-intel' }), gateApp('platform'), namespaces);
    const { fetchNamespaces } = await loadApi();

    await fetchNamespaces();

    expect(headersOf(fetchMock, '/api/cost-analysis/config')).toEqual([
      { 'Argocd-Application-Name': 'argocd:shop-web', 'Argocd-Project-Name': 'shop' },
    ]);
    expect(headersOf(fetchMock, '/api/cost-analysis/namespaces')).toEqual([
      { 'Argocd-Application-Name': 'argocd:cost-intel', 'Argocd-Project-Name': 'platform' },
    ]);
    const lookup = new URL(String(fetchMock.mock.calls.find(([url]) => String(url).includes('?name='))![0]), 'http://x');
    expect(lookup.searchParams.get('name')).toBe('cost-intel');
    expect(lookup.searchParams.get('appNamespace')).toBe('argocd');
  });

  it('resolve the gate application once per session', async () => {
    const fetchMock = stubFetch(anyApp, config({ namespace: 'argocd', name: 'cost-intel' }), gateApp('platform'), namespaces);
    const { fetchNamespaces } = await loadApi();

    await fetchNamespaces();
    await fetchNamespaces();

    expect(headersOf(fetchMock, '/api/cost-analysis/config')).toHaveLength(1);
    expect(headersOf(fetchMock, '/api/cost-analysis/namespaces')).toHaveLength(2);
  });

  it('explain that cluster-wide costs are off when no gate application is configured', async () => {
    const fetchMock = stubFetch(anyApp, config(null));
    const { fetchNamespaces, ClusterAccessError } = await loadApi();

    const error = await fetchNamespaces().catch(err => err);

    expect(error).toBeInstanceOf(ClusterAccessError);
    expect(error.message).toContain('turned off');
    expect(error.message).toContain('costIntelligence.clusterScopeApp');
    expect(error.message).toContain('CLUSTER_SCOPE_APP');
    expect(error.message).toContain('<namespace>:<name>');
    expect(headersOf(fetchMock, '/api/cost-analysis/namespaces')).toHaveLength(0);
  });

  it('explain which application to ask for when the viewer cannot see the gate application', async () => {
    const fetchMock = stubFetch(anyApp, config({ namespace: 'argocd', name: 'cost-intel' }), gateApp(null));
    const { fetchNamespaces, ClusterAccessError } = await loadApi();

    const error = await fetchNamespaces().catch(err => err);

    expect(error).toBeInstanceOf(ClusterAccessError);
    expect(error.message).toContain('argocd/cost-intel');
    expect(headersOf(fetchMock, '/api/cost-analysis/namespaces')).toHaveLength(0);
  });

  it('tell a cluster the service does not list right now from a request that failed', async () => {
    const apps = (body: unknown): Route => url =>
      url.includes('/namespace/shop/apps') ? { status: 400, body } : undefined;
    stubFetch(anyApp, config({ namespace: 'argocd', name: 'cost-intel' }), gateApp('platform'), apps({ error: 'unknown cluster', code: 'cluster_unavailable' }));
    const { fetchNamespaceApps, ClusterUnavailableError } = await loadApi();

    const unlisted = await fetchNamespaceApps('shop', 'eks-eu').catch(err => err);

    expect(unlisted).toBeInstanceOf(ClusterUnavailableError);

    stubFetch(anyApp, config({ namespace: 'argocd', name: 'cost-intel' }), gateApp('platform'), apps({ error: 'unknown cluster' }));
    const other = await fetchNamespaceApps('shop', 'eks-eu').catch(err => err);

    expect(other).not.toBeInstanceOf(ClusterUnavailableError);
    expect(other.message).toContain('400');
  });

  it('try again after a failure, so access granted later takes effect without a page reload', async () => {
    let project: string | null = null;
    const fetchMock = stubFetch(
      anyApp,
      config({ namespace: 'argocd', name: 'cost-intel' }),
      url => gateApp(project)(url),
      namespaces
    );
    const { fetchNamespaces } = await loadApi();

    await expect(fetchNamespaces()).rejects.toThrow();
    project = 'platform';
    await fetchNamespaces();

    expect(headersOf(fetchMock, '/api/cost-analysis/config')).toHaveLength(2);
    expect(headersOf(fetchMock, '/api/cost-analysis/namespaces')).toHaveLength(1);
  });
});

describe('chargeback label keys', () => {
  beforeEach(() => {
    vi.spyOn(console, 'error').mockImplementation(() => {});
  });
  afterEach(() => {
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  const labels: Route = url =>
    url.includes('/api/cost-analysis/chargeback/labels') ? { body: { namespace: '', labelKeys: ['app', 'team'] } } : undefined;

  it('ask as the gate application, for the namespace in scope', async () => {
    const fetchMock = stubFetch(anyApp, config({ namespace: 'argocd', name: 'cost-intel' }), gateApp('platform'), labels);
    const { fetchChargebackLabels } = await loadApi();

    expect(await fetchChargebackLabels('payments')).toEqual(['app', 'team']);

    expect(headersOf(fetchMock, '/chargeback/labels')).toEqual([
      { 'Argocd-Application-Name': 'argocd:cost-intel', 'Argocd-Project-Name': 'platform' },
    ]);
    const request = new URL(String(fetchMock.mock.calls.find(([url]) => String(url).includes('/chargeback/labels'))![0]), 'http://x');
    expect(request.searchParams.get('namespace')).toBe('payments');
  });

  it('fail when the backend cannot list them', async () => {
    stubFetch(anyApp, config({ namespace: 'argocd', name: 'cost-intel' }), gateApp('platform'), url =>
      url.includes('/chargeback/labels') ? { status: 500, body: { error: 'failed to retrieve label keys' } } : undefined
    );
    const { fetchChargebackLabels } = await loadApi();

    await expect(fetchChargebackLabels()).rejects.toThrow();
  });
});

describe('waste ranking', () => {
  const gate = [anyApp, config({ namespace: 'argocd', name: 'cost-intel' }), gateApp('platform')];
  const waste =
    (status: number, body: unknown): Route =>
    url =>
      url.endsWith('/api/cost-analysis/waste') ? { status, body } : undefined;

  beforeEach(() => {
    vi.spyOn(console, 'error').mockImplementation(() => {});
  });
  afterEach(() => {
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  it('asks as the gate application', async () => {
    const ranking = { apps: [], idleCost: 0, namespaceOnly: 0, noPods: 0 };
    const fetchMock = stubFetch(...gate, waste(200, ranking));
    const { fetchWasteRanking } = await loadApi();

    expect(await fetchWasteRanking()).toEqual(ranking);
    expect(headersOf(fetchMock, '/api/cost-analysis/waste')).toEqual([
      { 'Argocd-Application-Name': 'argocd:cost-intel', 'Argocd-Project-Name': 'platform' },
    ]);
  });

  it("says when the service couldn't list the applications", async () => {
    stubFetch(...gate, waste(503, { error: 'failed to list Argo CD applications' }));
    const { fetchWasteRanking, ApplicationListError } = await loadApi();

    const error = await fetchWasteRanking().catch(err => err);

    expect(error).toBeInstanceOf(ApplicationListError);
    expect(error.message).toContain('other clusters');
  });

  it('reports any other unavailability as it is', async () => {
    stubFetch(...gate, waste(503, 'upstream connect error'));
    const { fetchWasteRanking, ApplicationListError } = await loadApi();

    const error = await fetchWasteRanking().catch(err => err);

    expect(error).not.toBeInstanceOf(ApplicationListError);
    expect(error.message).toContain('503');
  });
});

describe('application requests', () => {
  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it('ask for orphaned pods as the application, not by namespace', async () => {
    const fetchMock = stubFetch(url =>
      url.endsWith('/api/cost-analysis/shop-web/orphaned-pods') ? { body: { orphanedPods: [], totalWastedCost: 0 } } : undefined
    );
    const { fetchAppOrphanedPods } = await loadApi();

    await fetchAppOrphanedPods('shop-web', { namespace: 'argocd', name: 'shop-web', project: 'shop' });

    expect(headersOf(fetchMock, '/shop-web/orphaned-pods')).toEqual([
      { 'Argocd-Application-Name': 'argocd:shop-web', 'Argocd-Project-Name': 'shop' },
    ]);
  });
});

describe('getMonthCost', () => {
  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it('reads the calendar month of the application', async () => {
    const month = { month: '2026-11', toDate: 34.5, projected: 60, dailyRunRate: 2, runRateDays: 7, daysElapsed: 18, daysInMonth: 30 };
    const fetchMock = stubFetch(url => (url.includes('/month') ? { body: { available: true, month } } : undefined));
    const { default: api } = await loadApi();

    const got = await api.getMonthCost('redis');

    expect(String(fetchMock.mock.calls[0][0])).toBe('/extensions/cost-intel/api/cost-analysis/redis/month');
    expect(got?.month?.projected).toBe(60);
  });
});

describe('getDailyCosts', () => {
  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it('asks for the last N days, or for a range of days', async () => {
    const fetchMock = stubFetch(url => (url.includes('/daily?') ? { body: { dailyCosts: [] } } : undefined));
    const { default: api } = await loadApi();

    await api.getDailyCosts('redis', 30);
    await api.getDailyCosts('redis', { from: '2026-09-01', to: '2026-09-30' });

    expect(fetchMock.mock.calls.map(([url]) => String(url))).toEqual([
      '/extensions/cost-intel/api/cost-analysis/redis/daily?days=30',
      '/extensions/cost-intel/api/cost-analysis/redis/daily?from=2026-09-01&to=2026-09-30',
    ]);
  });

  it('reach the fetch helpers: the cluster picked on the default export is the one they read', async () => {
    const fetchMock = stubFetch(anyApp, config({ namespace: 'argocd', name: 'cost-intel' }), gateApp('platform'), url =>
      url.includes('/api/cost-analysis/waste') || url.includes('/api/cost-analysis/namespaces')
        ? { body: { namespaces: [], apps: [] } }
        : undefined
    );
    const { default: api, fetchNamespaces, fetchWasteRanking } = await loadApi();
    api.setCluster('eks-eu');
    api.setClusterFilter('eks-hub');

    await fetchNamespaces();
    await fetchWasteRanking();

    const requested = fetchMock.mock.calls.map(([url]) => String(url));
    expect(requested).toContain('/extensions/cost-intel/api/cost-analysis/namespaces?cluster=eks-eu');
    expect(requested).toContain('/extensions/cost-intel/api/cost-analysis/waste?cluster=eks-hub');
  });
});

describe('the cluster parts of /config', () => {
  afterEach(() => {
    vi.useRealTimers();
  });

  // The names the service has found so far: the first answer comes before its first read of them.
  const discovery = (answers: object[]): Route => {
    let calls = 0;
    return url => (url.endsWith('/api/cost-analysis/config') ? { body: answers[Math.min(calls++, answers.length - 1)] } : undefined);
  };

  it('does not keep a refused answer, so one 503 does not hide the clusters until it expires', async () => {
    let calls = 0;
    const flaky: Route = url =>
      url.endsWith('/api/cost-analysis/config')
        ? ++calls === 1
          ? { status: 503, body: {} }
          : { body: { clusters: [{ id: 'eks-prod' }] } }
        : undefined;
    const fetchMock = stubFetch(anyApp, flaky);
    const { default: api } = await loadApi();

    expect(await api.getClusters()).toEqual([]);
    expect(await api.getClusters()).toEqual([{ id: 'eks-prod' }]);
    expect(headersOf(fetchMock, '/api/cost-analysis/config')).toHaveLength(2);
  });

  it('reports an answer given before the cluster names were read as not complete, and asks again at once', async () => {
    const fetchMock = stubFetch(
      anyApp,
      discovery([{ clusters: [], clustersPending: true }, { clusters: [{ id: 'eks-prod' }] }]),
    );
    const { default: api } = await loadApi();

    expect(await api.loadClusters()).toEqual({ clusters: [], complete: false });
    expect(await api.loadClusters()).toEqual({ clusters: [{ id: 'eks-prod' }], complete: true });
    expect(headersOf(fetchMock, '/api/cost-analysis/config')).toHaveLength(2);
  });

  it('is asked again after a minute, so clusters found after the first answer appear', async () => {
    vi.useFakeTimers({ toFake: ['Date'] });
    const fetchMock = stubFetch(
      anyApp,
      discovery([{ clusters: [] }, { clusters: [{ id: 'eks-prod' }] }]),
    );
    const { default: api } = await loadApi();

    expect(await api.getClusters()).toEqual([]);
    expect(await api.getClusters()).toEqual([]);
    expect(headersOf(fetchMock, '/api/cost-analysis/config')).toHaveLength(1);

    vi.setSystemTime(Date.now() + 61_000);
    expect(await api.getClusters()).toEqual([{ id: 'eks-prod' }]);
    expect(headersOf(fetchMock, '/api/cost-analysis/config')).toHaveLength(2);
  });

  it('keeps measured and known clusters for a minute, then reads them again', async () => {
    vi.useFakeTimers({ toFake: ['Date'] });
    const fetchMock = stubFetch(
      anyApp,
      discovery([{ knownClusters: [] }, { knownClusters: ['eks-prod'], measuredClusters: [{ name: 'eks-prod' }] }]),
    );
    const { default: api } = await loadApi();

    expect(await api.getKnownClusters()).toEqual([]);
    expect(await api.getMeasuredClusters()).toEqual([]);
    expect(headersOf(fetchMock, '/api/cost-analysis/config')).toHaveLength(1);

    vi.setSystemTime(Date.now() + 61_000);
    expect(await api.getKnownClusters()).toEqual(['eks-prod']);
    expect(await api.getMeasuredClusters()).toHaveLength(1);
    expect(headersOf(fetchMock, '/api/cost-analysis/config')).toHaveLength(2);
  });
});

describe('orphaned pods of a namespace', () => {
  beforeEach(() => {
    vi.spyOn(console, 'error').mockImplementation(() => {});
  });
  afterEach(() => {
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  it('are read in the cluster the namespace belongs to, even with no cluster selected', async () => {
    const fetchMock = stubFetch(
      anyApp,
      config({ namespace: 'argocd', name: 'cost-intel' }),
      gateApp('platform'),
      url => (url.includes('/orphaned-pods') ? { body: { orphanedPods: [], totalWastedCost: 0 } } : undefined)
    );
    const { fetchOrphanedPods } = await loadApi();

    await fetchOrphanedPods('shop', 'eks-prod');
    await fetchOrphanedPods('shop');

    const urls = fetchMock.mock.calls.map(([url]) => String(url)).filter(url => url.includes('/orphaned-pods'));
    expect(urls).toEqual([
      '/extensions/cost-intel/api/cost-analysis/namespace/shop/orphaned-pods?cluster=eks-prod',
      '/extensions/cost-intel/api/cost-analysis/namespace/shop/orphaned-pods',
    ]);
  });
});
