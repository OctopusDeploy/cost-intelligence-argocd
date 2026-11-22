// API client for Cost Intelligence service

import type { DayRange } from './ranges';
import type { MeasuredCluster } from './destination';

// The cluster part of the service's /config.
interface ClusterConfig {
  measuredClusters?: MeasuredCluster[];
  knownClusters?: string[];
}

// A cluster the cluster-wide pages can show, by its name in the cost backend.
export interface ClusterChoice {
  id: string;
  local?: boolean;
}

// The clusters the cluster-wide pages can show, and whether that list is final.
export interface ClusterList {
  clusters: ClusterChoice[];
  complete: boolean;
}

// Calls go through ArgoCD's extension proxy (/extensions/cost-intel → backend service).
// This works from any browser context without exposing the backend externally.
const DEFAULT_BASE_URL = '/extensions/cost-intel';

export interface EfficiencyMetrics {
  cpuEfficiency: number;
  ramEfficiency: number;
  totalEfficiency: number;
  cpuCoresRequested: number;
  cpuCoresUsed: number;
  ramBytesRequested: number;
  ramBytesUsed: number;
  cpuIdleCost: number;
  ramIdleCost: number;
  cpuCoresLimit: number;
  ramBytesLimit: number;
  cpuCoresUsedMax: number;
  ramBytesUsedMax: number;
}

export interface PodCost {
  name: string;
  namespace: string;
  controller: string;
  controllerKind: string;
  cpuCost: number;
  ramCost: number;
  // storageCost, networkCost (load balancers included) and gpuCost are the rest of what the pod costs
  // besides CPU and memory. Absent on records stored before they were kept.
  storageCost?: number;
  networkCost?: number;
  gpuCost?: number;
  // sharedCost is the part of totalCost that is shared cost spread over the pod, not its own usage.
  sharedCost?: number;
  // externalCost is the part of totalCost that is external cost (cloud services Kubecost attributes to
  // the pod), present only when the backend counts external costs.
  externalCost?: number;
  totalCost: number;
  // group names the team or project the pod belongs to, from the labels the backend is configured
  // to group unmanaged pods by. Presentation only.
  group?: string;
}

export interface CostBreakdown {
  cpuCost: number;
  memoryCost: number;
  storageCost: number;
  gpuCost: number;
  networkCost: number;
  networkCrossZoneCost?: number;
  networkCrossRegionCost?: number;
  networkInternetCost?: number;
  networkNatGatewayCost?: number;
  loadBalancerCost: number;
  totalCost: number;
  carbonCost?: number;
  sharedCost?: number;
  // sharedCostIncluded says sharedCost is part of totalCost, rather than only reported beside it.
  sharedCostIncluded?: boolean;
  sharedCostBreakdown?: Record<string, number>;
  // externalCost is what Kubecost attributes to the allocations from outside the cluster;
  // externalCostIncluded says it is part of totalCost, rather than only reported beside it.
  externalCost?: number;
  externalCostIncluded?: boolean;
}

export interface CostAnomaly {
  severity: 'warning' | 'alert';
  score: number;
  rollingAvg: number;
  recordCount: number;
  message: string;
}

export interface CloudServiceResource {
  name: string;
  resourceType: string;
  monthlyCost: number;
}

export interface CloudServiceEstimate {
  source: 'infracost' | 'terracost';
  totalMonthlyCost: number;
  currency: string;
  resources: CloudServiceResource[];
  pushedAt: string;
}

export interface CostData {
  applicationName: string;
  // applicationNamespace is the namespace of the Application resource itself;
  // deploymentNamespace is where the application deploys and what OpenCost measured.
  applicationNamespace?: string;
  deploymentNamespace?: string;
  // scope says what the cost fields cover on the application routes: only the pods of the application's
  // controllers ('application'), or its whole deployment namespace ('namespace', for records stored
  // before applications were measured on their own). Absent on the namespace routes, whose records
  // always cover the namespace.
  scope?: 'application' | 'namespace';
  totalMonthlyCost: number;
  measuredAt: string;
  // measuredOn says what took the measurement: a sync ('sync'), the service when it started and found
  // the application had no record yet ('install'), or its daily refresh ('daily'); the last two have no
  // syncTimestamp. Absent on records stored before it was, which were all taken after a sync.
  measuredOn?: 'sync' | 'install' | 'daily';
  syncTimestamp?: string;
  // measuredHours is how much of its 24-hour window OpenCost had data for; monthly costs are projected
  // from it. Absent on records measured before it was stored.
  opencostOutput?: { allocationTotals: CostBreakdown; measuredHours?: number };
  resources?: ResourceCost[];
  efficiency?: EfficiencyMetrics;
  pods?: PodCost[];
  // ownedPods are the pods the application owns by the backend's rules, sent on the namespace routes.
  ownedPods?: Array<{ name: string; controller?: string; controllerKind?: string }>;
  anomaly?: CostAnomaly;
  cloudEstimate?: CloudServiceEstimate;
}

export interface ResourceCost {
  name: string;
  kind: string;
  namespace: string;
  actualMonthlyCost: number;
  cpuCost: number;
  memoryCost: number;
  cpuUsage: string;
  memoryUsage: string;
}

export interface CostTrend {
  applicationName: string;
  trend: CostData[];
  statistics: {
    average: number;
    maximum: number;
    minimum: number;
    total: number;
  };
  count: number;
  days: number;
}

export interface DailyCost {
  date: string;
  totalCost: number;
  cpuCost: number;
  memoryCost: number;
  networkCost: number;
  storageCost: number;
}

export interface DailyCostData {
  applicationName: string;
  namespace: string;
  days: number;
  // scope says what the figures cover: the application's pods, or its whole namespace (records from
  // before the service measured applications alone).
  scope?: 'application' | 'namespace';
  dailyCosts: DailyCost[];
  // "week" when the service's cost backend keeps too little history for monthly aggregates.
  maxGranularity?: 'week';
}

export interface MonthCost {
  // The calendar month (UTC), "2026-11".
  month: string;
  // What the application has cost from the 1st through today, pods that no longer exist included.
  toDate: number;
  // toDate plus the rest of the month at the run rate of the last complete days.
  projected: number;
  dailyRunRate: number;
  // How many complete days the run rate averages: up to 7, fewer for an application whose history is shorter.
  runRateDays: number;
  // Set when no day is complete yet: the run rate is then the first hours of data stretched over a day,
  // an early figure.
  estimated?: boolean;
  daysElapsed: number;
  daysInMonth: number;
}

export interface MonthCostData {
  applicationName: string;
  namespace: string;
  available: boolean;
  // scope is what the figures cover, as for DailyCostData.
  scope?: 'application' | 'namespace';
  month?: MonthCost;
}

export interface AppContext {
  namespace: string;
  name: string;
  project: string;
}

export interface NamespaceSummary {
  namespace: string;
  // cluster is the cluster the namespace was measured in, in the cost backend's name. Absent when the
  // backend measures a single cluster, and for costs stored before it was recorded.
  cluster?: string;
  // totalCost and idleCost come from the namespace's most recent measurement, counted once. idleCost
  // is null when that measurement predates it, until an application in the namespace syncs again.
  totalCost: number;
  idleCost: number | null;
  appCount: number;
  measuredAt: string;
  // clusters are the clusters the applications deploying to the namespace run on, in the cost backend's
  // names. Absent when the backend measures a single cluster.
  clusters?: string[];
}

// NamespaceCostSummary is the average cost of a namespace over a number of days.
export interface NamespaceCostSummary {
  namespace: string;
  days: number;
  averageCost: number;
}

export interface NamespaceAppsResponse {
  apps: CostData[];
}

export interface OrphanedPod {
  name: string;
  namespace: string;
  controller: string;
  controllerKind: string;
  cpuCost: number;
  ramCost: number;
  storageCost: number;
  totalCost: number;
}

// Resources is an amount of CPU (cores) and memory (bytes).
export interface Resources {
  cpuCores: number;
  memoryBytes: number;
}

export interface ContainerRightsizing {
  name: string;
  // requests are per pod; memoryLimitBytes is 0 without a limit.
  requests: Resources;
  memoryLimitBytes: number;
  target: Resources;
  lowerBound: Resources;
  upperBound: Resources;
  // suggested is the VPA's target rounded up to 10m of CPU and 16Mi of memory.
  suggested: Resources;
  // unsettled: the VPA's upper bound is still far above its target, as it is while the VPA has
  // little history, so it says little about what the container needs.
  unsettled: boolean;
  // monthlyChange is what requesting suggested changes the monthly cost by: negative saves.
  monthlyChange: { cpu: number; memory: number };
}

// recommended: a recommendation-only VPA has advice; learning: it has a recommendation, but from less
// than a day of history, so no advice yet; managed: a VPA sets the requests itself; pending: the VPA
// has no recommendation yet; none: no VPA covers the workload.
export type RightsizingStatus = 'recommended' | 'learning' | 'managed' | 'pending' | 'none';

export interface WorkloadRightsizing {
  kind: string;
  name: string;
  status: RightsizingStatus;
  updateMode?: string;
  lowConfidence: boolean;
  pods: number;
  containers: ContainerRightsizing[];
  monthlyChange: number;
}

export interface Rightsizing {
  // available is false when the cluster has no VPA, or the service may not read it.
  available: boolean;
  workloads: WorkloadRightsizing[];
  monthlySaving: number;
  monthlyIncrease: number;
}

export interface OrphanedPodsResponse {
  orphanedPods: OrphanedPod[];
  totalWastedCost: number;
}

export interface ChargebackEntry {
  labelValue: string;
  cpuCost: number;
  ramCost: number;
  // Missing from a backend older than the UI, during an upgrade.
  gpuCost?: number;
  storageCost: number;
  networkCost: number;
  lbCost: number;
  sharedCost?: number;
  externalCost?: number;
  totalCost: number;
  efficiency: number;
  // Set when the value's pods request no CPU or memory, so efficiency has nothing to measure against.
  noRequests?: boolean;
}

export interface ClusterOverhead {
  controlPlaneCost: number;
  provider: string;
  cluster: string;
}

export interface DataQuality {
  pricingSource: 'real' | 'estimated' | 'unknown';
  message: string;
}

// ClusterAccessError explains, in words meant for the viewer, why cluster-wide cost data is not
// available to them.
export class ClusterAccessError extends Error {}

// ClusterUnavailableError is the service refusing a cluster it does not list right now: just after a
// restart, or while the cluster is missing from what the cost backend reports. It passes by itself once
// the cluster is listed again.
export class ClusterUnavailableError extends Error {}

export interface ChargebackData {
  labelKey: string;
  namespace: string;
  entries: ChargebackEntry[];
  totalCost: number;
}

// AppWaste is one application's idle spend, from its own pods' measurement.
export interface AppWaste {
  applicationNamespace: string;
  applicationName: string;
  deploymentNamespace: string;
  // cluster is the cluster the application was measured in, in the cost backend's name. Absent when the
  // backend measures a single cluster, and for costs stored before it was recorded.
  cluster?: string;
  measuredAt: string;
  monthlyCost: number;
  cpuCost: number;
  idleCost: number;
  efficiency: EfficiencyMetrics;
  // measuredHours is how much of the day OpenCost had data for; absent when it did not say.
  measuredHours?: number;
}

// WasteRanking ranks the applications deploying to this cluster by idle spend, most first.
// namespaceOnly and noPods count the applications it could not rank.
export interface WasteRanking {
  apps: AppWaste[];
  idleCost: number;
  namespaceOnly: number;
  noPods: number;
}

// ApplicationListError says the service couldn't list the Argo CD applications, so it couldn't tell
// which applications deploy to this cluster.
export class ApplicationListError extends Error {}

const APPLICATION_LIST_FAILED = 'failed to list Argo CD applications';

// How long the cluster parts of /config are kept. The service reads the cost backend's cluster names in
// the background, so an answer given just after it started can miss clusters it finds a minute later.
const CONFIG_TTL_MS = 60_000;

// The code the service gives with an unlisted cluster (pkg/server ClusterUnavailableCode).
const CLUSTER_UNAVAILABLE_CODE = 'cluster_unavailable';

function isClusterUnavailable(body: string): boolean {
  try {
    return (JSON.parse(body) as { code?: unknown }).code === CLUSTER_UNAVAILABLE_CODE;
  } catch {
    return false;
  }
}

class CostIntelligenceAPI {
  private baseUrl: string;
  // undefined = not fetched yet; null = fetched but no apps found
  private cachedProxyAppRef: string | null | undefined = undefined;
  private clusterHeadersRequest: Promise<HeadersInit> | null = null;

  constructor(baseUrl: string = DEFAULT_BASE_URL) {
    this.baseUrl = baseUrl;
  }

  private headers(ctx?: AppContext): HeadersInit {
    if (!ctx) return {};
    return {
      'Argocd-Application-Name': `${ctx.namespace}:${ctx.name}`,
      'Argocd-Project-Name': ctx.project,
    };
  }

  // The ArgoCD extension proxy validates both Argocd-Application-Name and
  // Argocd-Project-Name on every request, even for system-level extensions that
  // have no app context. We resolve any valid app from ArgoCD's own
  // session-cookie-authenticated API and cache the result for the session.
  // The specific app doesn't matter — RBAC only checks that the user can see it — so these
  // headers only reach endpoints that reveal nothing about a particular application.
  // The cluster the cluster-wide pages show, empty for the one the service runs in.
  private selectedCluster = '';
  private clustersRequest: Promise<ClusterList | null> | null = null;
  private clustersRequestAt = 0;

  // setCluster picks the cluster the cluster-wide calls read: one of getClusters, or empty for this one.
  setCluster(id: string): void {
    this.selectedCluster = id;
  }

  // The cluster the namespaces and the ranking are filtered to, by name, empty for all of them. Unlike
  // selectedCluster it names this cluster too, as the stored costs are not read from any one.
  private filteredCluster = '';

  setClusterFilter(id: string): void {
    this.filteredCluster = id;
  }

  // scoped adds the selected cluster to the URL of a cluster-wide call.
  private scoped(url: string): string {
    if (!this.selectedCluster) return url;
    return `${url}${url.includes('?') ? '&' : '?'}cluster=${encodeURIComponent(this.selectedCluster)}`;
  }

  // loadClusters lists the clusters the cluster-wide pages can show, this one first, or null when the
  // service did not answer. An empty list is an answer: the cost backend measures only this cluster.
  // complete is false while the service has not read the cluster names yet, when the list may lack
  // clusters that exist.
  async loadClusters(): Promise<ClusterList | null> {
    if (!this.clustersRequest || Date.now() - this.clustersRequestAt > CONFIG_TTL_MS) {
      this.clustersRequestAt = Date.now();
      this.clustersRequest = (async () => {
        const response = await fetch(`${this.baseUrl}/api/cost-analysis/config`, { headers: await this.anyAppHeaders() });
        if (!response.ok) {
          // Not kept: a refusal (or a proxy hiccup) must not hide the cluster picker until the answer expires.
          this.clustersRequest = null;
          return null;
        }
        const { clusters, clustersPending } = (await response.json()) as { clusters?: ClusterChoice[]; clustersPending?: boolean };
        const complete = !clustersPending;
        // Not kept either: the names are read within seconds, and this answer would hide them for a minute.
        if (!complete) this.clustersRequest = null;
        return { clusters: clusters ?? [], complete };
      })().catch(() => {
        this.clustersRequest = null;
        return null;
      });
    }
    return this.clustersRequest;
  }

  // getClusters is loadClusters with a failure taken for nothing to choose.
  async getClusters(): Promise<ClusterChoice[]> {
    return (await this.loadClusters())?.clusters ?? [];
  }

  private clusterConfigRequest: Promise<ClusterConfig> | null = null;
  private clusterConfigRequestAt = 0;

  private async anyAppHeaders(): Promise<HeadersInit> {
    if (this.cachedProxyAppRef === undefined) {
      try {
        // Argo CD 3.4 returns no spec at all for a nested field such as items.spec.project.
        const resp = await fetch(
          '/api/v1/applications?limit=1&fields=items.metadata.name,items.metadata.namespace,items.spec'
        );
        if (resp.ok) {
          const data = await resp.json();
          const app = data.items?.[0];
          this.cachedProxyAppRef = app
            ? `${app.metadata.namespace}:${app.metadata.name}:${app.spec?.project ?? 'default'}`
            : null;
        } else {
          this.cachedProxyAppRef = null;
        }
      } catch {
        this.cachedProxyAppRef = null;
      }
    }
    if (!this.cachedProxyAppRef) return {};
    const [ns, name, project] = this.cachedProxyAppRef.split(':');
    return {
      'Argocd-Application-Name': `${ns}:${name}`,
      'Argocd-Project-Name': project,
    };
  }

  // Cluster-wide endpoints only answer requests naming the Application the backend is configured
  // with, and Argo CD's proxy only forwards those for viewers allowed to get it. The backend says
  // which Application that is; Argo CD's own API gives its project, and returns nothing when the
  // viewer can't see it. A success is kept for the session; a failure is retried on the next call.
  private clusterHeaders(): Promise<HeadersInit> {
    if (!this.clusterHeadersRequest) {
      this.clusterHeadersRequest = this.resolveClusterHeaders().catch(error => {
        this.clusterHeadersRequest = null;
        throw error;
      });
    }
    return this.clusterHeadersRequest;
  }

  private async resolveClusterHeaders(): Promise<HeadersInit> {
    const response = await fetch(`${this.baseUrl}/api/cost-analysis/config`, { headers: await this.anyAppHeaders() });
    if (!response.ok) await this.throwWithBody(response);
    const { clusterScopeApp } = (await response.json()) as {
      clusterScopeApp: { namespace: string; name: string } | null;
    };
    if (!clusterScopeApp) {
      throw new ClusterAccessError(
        'cluster-wide costs are turned off, either on purpose or because no Argo CD application was found to decide ' +
          'who sees them; the service log says which. An administrator can choose one by setting the Helm value ' +
          'costIntelligence.clusterScopeApp (environment variable CLUSTER_SCOPE_APP) to an Argo CD application ' +
          'as <namespace>:<name>, for example argocd:my-app. People allowed to view that application will see these pages.'
      );
    }

    const { namespace, name } = clusterScopeApp;
    const params = new URLSearchParams({
      name,
      appNamespace: namespace,
      // Not items.spec.project: Argo CD 3.4 drops the whole spec for a nested field.
      fields: 'items.metadata.name,items.spec',
    });
    const apps = await fetch(`/api/v1/applications?${params}`);
    const project = apps.ok ? (await apps.json()).items?.[0]?.spec?.project : undefined;
    if (!project) {
      throw new ClusterAccessError(
        `cluster-wide costs are shown to viewers of the Argo CD application ${namespace}/${name}. Ask an administrator for access to it.`
      );
    }
    return {
      'Argocd-Application-Name': `${namespace}:${name}`,
      'Argocd-Project-Name': project,
    };
  }

  private async throwWithBody(response: Response): Promise<never> {
    let detail = response.statusText;
    try {
      const body = await response.text();
      if (body) detail = body;
    } catch { /* ignore */ }
    if (response.status === 400 && isClusterUnavailable(detail)) {
      throw new ClusterUnavailableError(`${response.status}: ${detail}`);
    }
    throw new Error(`${response.status}: ${detail}`);
  }

  async getLatestCost(appName: string, ctx?: AppContext): Promise<CostData | null> {
    try {
      const response = await fetch(
        `${this.baseUrl}/api/cost-analysis/${encodeURIComponent(appName)}/actual`,
        {headers: this.headers(ctx)}
      );

      if (!response.ok) {
        if (response.status === 404) return null;
        await this.throwWithBody(response);
      }

      return await response.json();
    } catch (error) {
      console.error('Failed to fetch latest cost:', error);
      throw error;
    }
  }

  async getCostTrend(appName: string, days: number = 30, ctx?: AppContext): Promise<CostTrend | null> {
    try {
      const response = await fetch(
        `${this.baseUrl}/api/cost-analysis/${encodeURIComponent(appName)}/trend?days=${days}`,
        {headers: this.headers(ctx)}
      );

      if (!response.ok) {
        if (response.status === 404) return null;
        await this.throwWithBody(response);
      }

      return await response.json();
    } catch (error) {
      console.error('Failed to fetch cost trend:', error);
      throw error;
    }
  }

  async getNamespaceSummary(namespace: string, days: number = 30): Promise<NamespaceCostSummary | null> {
    try {
      const response = await fetch(
        this.scoped(`${this.baseUrl}/api/cost-analysis/namespace/${encodeURIComponent(namespace)}/summary?days=${days}`),
        { headers: await this.clusterHeaders() }
      );

      if (!response.ok) {
        if (response.status === 404) {
          return null;
        }
        throw new Error(`API error: ${response.statusText}`);
      }

      return await response.json();
    } catch (error) {
      console.error('Failed to fetch namespace summary:', error);
      throw error;
    }
  }

  // getMeasuredClusters lists the other clusters whose applications the service measures (Kubecost
  // with a cluster map). A failure answers none, as before the feature: the application then shows
  // as deploying elsewhere.
  async getMeasuredClusters(): Promise<MeasuredCluster[]> {
    return (await this.clusterConfig()).measuredClusters ?? [];
  }

  // getKnownClusters lists the cluster names the cost backend has cost for (Kubecost), none when it
  // cannot tell. They are what a cluster map entry's id can be.
  async getKnownClusters(): Promise<string[]> {
    return (await this.clusterConfig()).knownClusters ?? [];
  }

  // clusterConfig reads the cluster part of /config, again once CONFIG_TTL_MS has passed. A failure answers nothing, as before the
  // feature: the application then shows as deploying elsewhere.
  private clusterConfig(): Promise<ClusterConfig> {
    if (!this.clusterConfigRequest || Date.now() - this.clusterConfigRequestAt > CONFIG_TTL_MS) {
      this.clusterConfigRequestAt = Date.now();
      this.clusterConfigRequest = (async () => {
        const response = await fetch(`${this.baseUrl}/api/cost-analysis/config`, { headers: await this.anyAppHeaders() });
        if (!response.ok) {
          // Not kept: a refusal (or a proxy hiccup) must not make every application look remote until reload.
          this.clusterConfigRequest = null;
          return {};
        }
        return (await response.json()) as ClusterConfig;
      })().catch(() => {
        this.clusterConfigRequest = null;
        return {};
      });
    }
    return this.clusterConfigRequest;
  }

  // getDailyCosts fetches the last `window` days, or the UTC days of a DayRange.
  async getDailyCosts(
    appName: string,
    window: number | DayRange = 30,
    ctx?: AppContext
  ): Promise<DailyCostData | null> {
    try {
      const params = new URLSearchParams(
        typeof window === 'number' ? { days: String(window) } : { from: window.from, to: window.to }
      );
      const response = await fetch(
        `${this.baseUrl}/api/cost-analysis/${encodeURIComponent(appName)}/daily?${params}`,
        { headers: this.headers(ctx) }
      );

      if (!response.ok) {
        if (response.status === 404) return null;
        await this.throwWithBody(response);
      }

      return await response.json();
    } catch (error) {
      console.error('Failed to fetch daily costs:', error);
      throw error;
    }
  }

  async getMonthCost(appName: string, ctx?: AppContext): Promise<MonthCostData | null> {
    const response = await fetch(
      `${this.baseUrl}/api/cost-analysis/${encodeURIComponent(appName)}/month`,
      { headers: this.headers(ctx) }
    );
    if (!response.ok) {
      if (response.status === 404) return null;
      await this.throwWithBody(response);
    }
    return await response.json();
  }

  async listNamespaces(): Promise<NamespaceSummary[]> {
    try {
      const response = await fetch(
        this.scoped(`${this.baseUrl}/api/cost-analysis/namespaces`),
        { headers: await this.clusterHeaders() }
      );
      if (!response.ok) {
        await this.throwWithBody(response);
      }
      const body = await response.json();
      return body.namespaces ?? [];
    } catch (error) {
      console.error('Failed to fetch namespaces:', error);
      throw error;
    }
  }

  // getOrphanedPods reads the namespace of cluster when given one (the "All clusters" view lists
  // namespaces of several), else of the selected cluster.
  async getOrphanedPods(namespace: string, cluster?: string): Promise<OrphanedPodsResponse> {
    try {
      const url = `${this.baseUrl}/api/cost-analysis/namespace/${encodeURIComponent(namespace)}/orphaned-pods`;
      const response = await fetch(cluster ? `${url}?cluster=${encodeURIComponent(cluster)}` : this.scoped(url), {
        headers: await this.clusterHeaders(),
      });
      if (!response.ok) {
        await this.throwWithBody(response);
      }
      return await response.json();
    } catch (error) {
      console.error('Failed to fetch orphaned pods:', error);
      throw error;
    }
  }

  // getRightsizing returns what the Vertical Pod Autoscaler recommends for the application's workloads.
  async getRightsizing(appName: string, ctx?: AppContext): Promise<Rightsizing> {
    const response = await fetch(`${this.baseUrl}/api/cost-analysis/${encodeURIComponent(appName)}/rightsizing`, {
      headers: this.headers(ctx),
    });
    if (!response.ok) await this.throwWithBody(response);
    return response.json();
  }

  // getAppOrphanedPods returns the orphaned pods in the namespace the application deploys to.
  async getAppOrphanedPods(appName: string, ctx?: AppContext): Promise<OrphanedPodsResponse> {
    try {
      const response = await fetch(
        `${this.baseUrl}/api/cost-analysis/${encodeURIComponent(appName)}/orphaned-pods`,
        { headers: this.headers(ctx) }
      );
      if (!response.ok) {
        await this.throwWithBody(response);
      }
      return await response.json();
    } catch (error) {
      console.error('Failed to fetch orphaned pods:', error);
      throw error;
    }
  }

  async getChargeback(labelKey: string, namespace?: string): Promise<ChargebackData> {
    try {
      const params = new URLSearchParams({ label: labelKey });
      if (namespace) params.set('namespace', namespace);
      const response = await fetch(
        this.scoped(`${this.baseUrl}/api/cost-analysis/chargeback?${params}`),
        { headers: await this.clusterHeaders() }
      );
      if (!response.ok) {
        await this.throwWithBody(response);
      }
      return await response.json();
    } catch (error) {
      console.error('Failed to fetch chargeback data:', error);
      throw error;
    }
  }

  // getChargebackLabels lists the label keys pods carry, in a namespace or across the cluster.
  async getChargebackLabels(namespace?: string): Promise<string[]> {
    try {
      const params = new URLSearchParams();
      if (namespace) params.set('namespace', namespace);
      const response = await fetch(
        this.scoped(`${this.baseUrl}/api/cost-analysis/chargeback/labels?${params}`),
        { headers: await this.clusterHeaders() }
      );
      if (!response.ok) {
        await this.throwWithBody(response);
      }
      const body = await response.json();
      return body.labelKeys ?? [];
    } catch (error) {
      console.error('Failed to fetch chargeback label keys:', error);
      throw error;
    }
  }

  async getClusterOverhead(): Promise<ClusterOverhead> {
    try {
      const response = await fetch(
        this.scoped(`${this.baseUrl}/api/cost-analysis/cluster/overhead`),
        { headers: await this.clusterHeaders() }
      );
      if (!response.ok) {
        await this.throwWithBody(response);
      }
      return await response.json();
    } catch (error) {
      console.error('Failed to fetch cluster overhead:', error);
      throw error;
    }
  }

  async getWasteRanking(): Promise<WasteRanking> {
    try {
      const response = await fetch(`${this.baseUrl}/api/cost-analysis/waste${this.filteredCluster ? `?cluster=${encodeURIComponent(this.filteredCluster)}` : ''}`, { headers: await this.clusterHeaders() });
      if (!response.ok) {
        // The service answers 503 with this error when it can't list the applications; a proxy in
        // front of it could answer 503 for its own reasons.
        const body = await response.text().catch(() => '');
        if (response.status === 503 && body.includes(APPLICATION_LIST_FAILED)) {
          throw new ApplicationListError(
            'Could not list the Argo CD applications, so apps on other clusters cannot be left out.'
          );
        }
        throw new Error(`${response.status}: ${body || response.statusText}`);
      }
      return await response.json();
    } catch (error) {
      console.error('Failed to fetch the idle spend ranking:', error);
      throw error;
    }
  }

  // getNamespaceApps reads the applications of a namespace of the cluster it names, else of the cluster
  // picked on the page: with all clusters picked, one name on two clusters would otherwise be one namespace.
  async getNamespaceApps(namespace: string, cluster?: string): Promise<CostData[]> {
    try {
      const url = `${this.baseUrl}/api/cost-analysis/namespace/${encodeURIComponent(namespace)}/apps`;
      const response = await fetch(
        cluster ? `${url}?cluster=${encodeURIComponent(cluster)}` : this.scoped(url),
        { headers: await this.clusterHeaders() }
      );
      if (!response.ok) {
        if (response.status === 404) return [];
        await this.throwWithBody(response);
      }
      const body = await response.json();
      return body.apps ?? [];
    } catch (error) {
      console.error('Failed to fetch namespace apps:', error);
      throw error;
    }
  }

  async getDataQuality(): Promise<DataQuality> {
    try {
      const response = await fetch(
        `${this.baseUrl}/api/cost-analysis/data-quality`,
        { headers: await this.anyAppHeaders() }
      );
      if (!response.ok) {
        return { pricingSource: 'unknown', message: '' };
      }
      return await response.json();
    } catch {
      return { pricingSource: 'unknown', message: '' };
    }
  }

  async isHealthy(): Promise<boolean> {
    try {
      const response = await fetch(`${this.baseUrl}/health`);
      return response.ok;
    } catch {
      return false;
    }
  }
}

// One instance for the default export and the fetch* helpers: the cluster picked on the page (setCluster,
// setClusterFilter) lives on it, so two would have the helpers ignore the page's choice.
const _api = new CostIntelligenceAPI();

export default _api;

export async function fetchNamespaces(): Promise<NamespaceSummary[]> {
  return _api.listNamespaces();
}

export async function fetchNamespaceApps(namespace: string, cluster?: string): Promise<CostData[]> {
  return _api.getNamespaceApps(namespace, cluster);
}

export async function fetchOrphanedPods(namespace: string, cluster?: string): Promise<OrphanedPodsResponse> {
  return _api.getOrphanedPods(namespace, cluster);
}

export async function fetchAppOrphanedPods(appName: string, ctx?: AppContext): Promise<OrphanedPodsResponse> {
  return _api.getAppOrphanedPods(appName, ctx);
}

export async function fetchChargeback(labelKey: string, namespace?: string): Promise<ChargebackData> {
  return _api.getChargeback(labelKey, namespace);
}

export async function fetchChargebackLabels(namespace?: string): Promise<string[]> {
  return _api.getChargebackLabels(namespace);
}

export async function fetchClusterOverhead(): Promise<ClusterOverhead> {
  return _api.getClusterOverhead();
}

export async function fetchDataQuality(): Promise<DataQuality> {
  return _api.getDataQuality();
}

export async function fetchWasteRanking(): Promise<WasteRanking> {
  return _api.getWasteRanking();
}
