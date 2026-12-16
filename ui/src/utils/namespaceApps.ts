import { CostData, PodCost } from './api';
import { ManagedResource, ownedByAny, ownsPod, podOwners } from './ownership';
import { ControllerGroup, groupPodsByController } from './podGroups';

// ArgoApplication is an Argo CD application and the resources it manages, as listed by
// Argo CD's /api/v1/applications.
export interface ArgoApplication {
  name: string;
  namespace: string;
  resources: ManagedResource[];
}

export interface AppCost {
  // name is null for the group of pods that no visible application manages.
  name: string | null;
  // group names one of those groups when the pods carry the labels the backend groups them by (a
  // team or project). Unset for an application and for the pods with no group.
  group?: string;
  // namespace is the Application resource's own namespace, used to link to it.
  namespace: string | null;
  // visible is false for an application that has cost records but that Argo CD did not list,
  // for example because the viewer may not see it. Its pods count as unmanaged.
  visible: boolean;
  controllers: ControllerGroup[];
  podCount: number;
  cpuCost: number;
  ramCost: number;
  gpuCost: number;
  storageCost: number;
  networkCost: number;
  sharedCost: number;
  externalCost: number;
  totalCost: number;
  // share is the fraction (0–1) of the namespace's pods' cost. The table shows shares of the whole
  // namespace instead, with the cost no pod accounts for.
  share: number;
  measuredAt: string | null;
}

export interface NamespaceBreakdown {
  apps: AppCost[];
  // totalCost sums the namespace's pods, each counted once.
  totalCost: number;
  // latest is the most recent measurement; its pods, efficiency and totals describe the namespace.
  latest: CostData | null;
}

// BackendOwned indexes the pods and controllers a measurement lists as the application's own, so each
// pod of the namespace is looked up without scanning the list.
interface BackendOwned {
  names: Set<string>;
  controllers: Set<string>;
}

const controllerKey = (controller: string, kind: string | undefined) => `${kind ?? ''}/${controller}`;

function indexOwned(record: CostData): BackendOwned {
  const owned: BackendOwned = { names: new Set(), controllers: new Set() };
  for (const pod of record.ownedPods ?? []) {
    owned.names.add(pod.name);
    if (pod.controller) owned.controllers.add(controllerKey(pod.controller, pod.controllerKind));
  }
  return owned;
}

interface PodOwner {
  record: CostData;
  argoApp: ArgoApplication | undefined;
  controllers: ReturnType<typeof podOwners>;
  owned: BackendOwned;
  pods: PodCost[];
}

// ownerOf finds the application a pod belongs to: the first whose measurement lists the pod, else the
// first whose controllers (or the backend's own rule, which knows the labels and kinds the UI cannot)
// claim it.
function ownerOf(owners: PodOwner[], pod: PodCost): PodOwner | undefined {
  return (
    owners.find(candidate => candidate.argoApp && candidate.owned.names.has(pod.name)) ??
    owners.find(
      candidate =>
        (candidate.argoApp &&
          Boolean(pod.controller) &&
          candidate.owned.controllers.has(controllerKey(pod.controller, pod.controllerKind))) ||
        ownedByAny(candidate.controllers, pod)
    )
  );
}

// splitNamespaceByApp counts each pod in a namespace once and assigns it to the Argo CD application
// that manages its controller, by the rule the backend measures an application's own cost with
// (ownsPod): a CronJob owns the pods of its Jobs and a Rollout those of its ReplicaSets. Every cost record measures the whole
// namespace, so pods come from the most recent record only. Pods whose controller no listed
// application manages form a final group with a null name. A pod claimed by several applications
// goes to the first by name.
export function splitNamespaceByApp(
  namespace: string,
  records: CostData[],
  argoApps: ArgoApplication[]
): NamespaceBreakdown {
  if (records.length === 0) return { apps: [], totalCost: 0, latest: null };

  const latest = records.reduce((newest, record) =>
    Date.parse(record.measuredAt) > Date.parse(newest.measuredAt) ? record : newest
  );

  const owners = [...records]
    .sort((a, b) => a.applicationName.localeCompare(b.applicationName))
    .map((record): PodOwner => {
      const argoApp = argoApps.find(
        app =>
          app.name === record.applicationName &&
          (!record.applicationNamespace || app.namespace === record.applicationNamespace)
      );
      const controllers = podOwners(argoApp?.resources ?? []).filter(
        resource => (resource.namespace ?? namespace) === namespace
      );
      return { record, argoApp, controllers, owned: indexOwned(record), pods: [] as PodCost[] };
    });

  const unmanaged: PodCost[] = [];
  for (const pod of latest.pods ?? []) {
    const owner = ownerOf(owners, pod);
    // A pod reported without a controller is grouped under the one that owns it.
    const resource = owner?.controllers.find(candidate => ownsPod(candidate, pod));
    const named =
      resource && !pod.controller && resource.kind.toLowerCase() !== 'pod'
        ? { ...pod, controller: resource.name, controllerKind: resource.kind }
        : pod;
    (owner ? owner.pods : unmanaged).push(named);
  }

  const toAppCost = (
    name: string | null,
    appNamespace: string | null,
    visible: boolean,
    pods: PodCost[],
    measuredAt: string | null
  ): AppCost => {
    const controllers = groupPodsByController(pods);
    return {
      name,
      namespace: appNamespace,
      visible,
      controllers,
      podCount: controllers.reduce((sum, group) => sum + group.pods.length, 0),
      cpuCost: controllers.reduce((sum, group) => sum + group.cpuCost, 0),
      ramCost: controllers.reduce((sum, group) => sum + group.ramCost, 0),
      gpuCost: controllers.reduce((sum, group) => sum + group.gpuCost, 0),
      storageCost: controllers.reduce((sum, group) => sum + group.storageCost, 0),
      networkCost: controllers.reduce((sum, group) => sum + group.networkCost, 0),
      sharedCost: controllers.reduce((sum, group) => sum + group.sharedCost, 0),
      externalCost: controllers.reduce((sum, group) => sum + group.externalCost, 0),
      totalCost: controllers.reduce((sum, group) => sum + group.totalCost, 0),
      share: 0,
      measuredAt,
    };
  };

  const apps = owners
    .map(owner =>
      toAppCost(
        owner.record.applicationName,
        owner.argoApp?.namespace ?? (owner.record.applicationNamespace || null),
        Boolean(owner.argoApp),
        owner.pods,
        owner.record.measuredAt
      )
    )
    .sort((a, b) => b.totalCost - a.totalCost);

  const unmanagedCost = toAppCost(null, null, true, unmanaged.filter(pod => !pod.group), null);
  if (unmanagedCost.podCount > 0) apps.push(unmanagedCost);

  // Pods the backend grouped by label (CI job pods by team and project) follow, largest first.
  const groups = new Map<string, PodCost[]>();
  for (const pod of unmanaged) {
    if (!pod.group) continue;
    const grouped = groups.get(pod.group);
    if (grouped) grouped.push(pod);
    else groups.set(pod.group, [pod]);
  }
  apps.push(
    ...[...groups]
      .map(([group, pods]) => ({ ...toAppCost(null, null, true, pods, null), group }))
      .sort((a, b) => b.totalCost - a.totalCost || (a.group ?? '').localeCompare(b.group ?? ''))
  );

  const totalCost = apps.reduce((sum, app) => sum + app.totalCost, 0);
  for (const app of apps) {
    app.share = totalCost > 0 ? app.totalCost / totalCost : 0;
  }

  return { apps, totalCost, latest };
}
