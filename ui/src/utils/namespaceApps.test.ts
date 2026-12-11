import { describe, expect, it } from 'vitest';
import { CostData, PodCost } from './api';
import { ArgoApplication, splitNamespaceByApp } from './namespaceApps';

const pod = (name: string, controller: string, totalCost: number): PodCost => ({
  name,
  namespace: 'argocd',
  controller,
  controllerKind: 'Deployment',
  cpuCost: totalCost * 0.6,
  ramCost: totalCost * 0.4,
  totalCost,
});

const record = (applicationName: string, measuredAt: string, pods: PodCost[]): CostData =>
  ({ applicationName, applicationNamespace: 'argocd', measuredAt, totalMonthlyCost: 0, pods }) as CostData;

const argoApp = (name: string, resources: ArgoApplication['resources'], namespace = 'argocd'): ArgoApplication => ({
  name,
  namespace,
  resources,
});

const deployment = (name: string, namespace = 'argocd') => ({ kind: 'Deployment', name, namespace });

// Both apps deploy to argocd, so each record carries the same snapshot of the namespace's pods.
const snapshot = [pod('redis-66b8cb-1', 'redis', 1642.5), pod('guestbook-ui-abc-1', 'guestbook-ui', 375.6)];
const records = [record('redis', '2026-09-01T14:57:05Z', snapshot), record('test-app', '2026-09-01T14:57:05Z', snapshot)];
const argoApps = [
  argoApp('redis', [deployment('redis'), { kind: 'Service', name: 'redis', namespace: 'argocd' }]),
  argoApp('test-app', [deployment('guestbook-ui'), { kind: 'Service', name: 'guestbook-ui', namespace: 'argocd' }]),
];

describe('splitNamespaceByApp', () => {
  it('counts each pod once, under the app that manages its controller', () => {
    const { apps, totalCost } = splitNamespaceByApp('argocd', records, argoApps);

    expect(totalCost).toBeCloseTo(2018.1);
    expect(apps.map(app => [app.name, app.podCount, Number(app.totalCost.toFixed(2))])).toEqual([
      ['redis', 1, 1642.5],
      ['test-app', 1, 375.6],
    ]);
    expect(apps[0].share).toBeCloseTo(0.8139, 4);
    expect(apps[0].controllers.map(group => group.name)).toEqual(['redis']);
    expect(apps[0].namespace).toBe('argocd');
    expect(apps[0].measuredAt).toBe('2026-09-01T14:57:05Z');
  });

  it('takes the pods from the most recent measurement only', () => {
    const older = record('redis', '2026-08-30T10:00:00Z', [...snapshot, pod('old-worker-1', 'redis', 500)]);
    const { apps, latest } = splitNamespaceByApp('argocd', [older, records[1]], argoApps);

    expect(latest?.applicationName).toBe('test-app');
    expect(apps.find(app => app.name === 'redis')?.totalCost).toBeCloseTo(1642.5);
  });

  it('groups pods that no application manages last', () => {
    const withStray = [record('redis', '2026-09-01T14:57:05Z', [...snapshot, pod('debug-shell', '', 12)])];
    const { apps, totalCost } = splitNamespaceByApp('argocd', withStray, argoApps);

    expect(apps.map(app => app.name)).toEqual(['redis', null]);
    expect(apps[1].controllers.map(group => group.name)).toEqual(['guestbook-ui', 'debug-shell']);
    expect(totalCost).toBeCloseTo(2030.1);
  });

  it('lists pods the backend grouped by label as their own rows, after the ungrouped ones', () => {
    const job = (name: string, group: string | undefined, cost: number): PodCost => ({ ...pod(name, '', cost), controllerKind: 'Pod', group });
    const pods = [...snapshot, job('runner-a', 'design / git-cleaner', 10), job('runner-b', 'design / git-cleaner', 5), job('runner-c', 'infra', 50), job('debug', undefined, 1)];
    const { apps, totalCost } = splitNamespaceByApp('argocd', [record('redis', '2026-09-01T14:57:05Z', pods)], argoApps);

    expect(apps.map(app => [app.name, app.group, app.podCount])).toEqual([
      ['redis', undefined, 1],
      [null, undefined, 2], // guestbook-ui (its app has no record here) and debug
      [null, 'infra', 1],
      [null, 'design / git-cleaner', 2],
    ]);
    expect(totalCost).toBeCloseTo(1642.5 + 375.6 + 1 + 50 + 15);
  });

  it('lists an app Argo CD did not return with no pods, and counts its pods as unmanaged', () => {
    const { apps } = splitNamespaceByApp('argocd', records, [argoApps[0]]);

    expect(apps.map(app => [app.name, app.visible, app.podCount])).toEqual([
      ['redis', true, 1],
      ['test-app', false, 0],
      [null, true, 1],
    ]);
  });

  it('ignores resources of other kinds or namespaces', () => {
    const serviceOnly = argoApp('test-app', [
      { kind: 'Service', name: 'guestbook-ui', namespace: 'argocd' },
      deployment('guestbook-ui', 'elsewhere'),
    ]);
    const { apps } = splitNamespaceByApp('argocd', records, [argoApps[0], serviceOnly]);

    expect(apps.find(app => app.name === 'test-app')?.podCount).toBe(0);
    expect(apps.find(app => app.name === null)?.podCount).toBe(1);
  });

  it('matches applications by namespace as well as name', () => {
    const sameNameElsewhere = argoApp('test-app', [deployment('guestbook-ui')], 'tenant-a');
    const { apps } = splitNamespaceByApp('argocd', records, [argoApps[0], sameNameElsewhere]);

    expect(apps.find(app => app.name === 'test-app')?.visible).toBe(false);
  });

  it('gives a pod claimed by two applications to the first by name', () => {
    const both = [argoApp('redis', [deployment('redis')]), argoApp('test-app', [deployment('redis'), deployment('guestbook-ui')])];
    const { apps } = splitNamespaceByApp('argocd', records, both);

    expect(apps.find(app => app.name === 'redis')?.podCount).toBe(1);
    expect(apps.find(app => app.name === 'test-app')?.controllers.map(group => group.name)).toEqual(['guestbook-ui']);
  });

  it("counts a CronJob's Job pods under the app, as the app's own tab does", () => {
    const job = { ...pod('nightly-report-29906660-24tnl', 'nightly-report-29906660', 21), controllerKind: 'job' };
    const other = { ...pod('cleanup-1-x', 'nightly-report-weekly', 5), controllerKind: 'job' };
    const latest = [record('storefront', '2026-11-11T12:25:05Z', [pod('web-5686dd67d9-2nzqd', 'web', 700), job, other])];
    const storefront = argoApp('storefront', [deployment('web'), { kind: 'CronJob', name: 'nightly-report', namespace: 'argocd' }]);
    const { apps } = splitNamespaceByApp('argocd', latest, [storefront]);

    expect(apps.map(app => [app.name, app.podCount, app.controllers.map(group => group.name)])).toEqual([
      ['storefront', 2, ['web', 'nightly-report-29906660']],
      [null, 1, ['nightly-report-weekly']],
    ]);
  });

  it("counts a Rollout's ReplicaSet pods under the app", () => {
    const replicaSet = { ...pod('api-6f7c9b8d5-x', 'api-6f7c9b8d5', 40), controllerKind: 'replicaset' };
    const latest = [record('shop', '2026-11-11T12:25:05Z', [replicaSet])];
    const { apps } = splitNamespaceByApp('argocd', latest, [argoApp('shop', [{ kind: 'Rollout', name: 'api', namespace: 'argocd' }])]);

    expect(apps.map(app => [app.name, app.podCount])).toEqual([['shop', 1]]);
  });

  it('gives an application the pods the backend lists as its own, whatever their kind', () => {
    const operator = [
      { ...pod('chi-clickhouse-0-0-0', 'chi-clickhouse-0-0', 40), controllerKind: 'StatefulSet' },
      { ...pod('airflow-worker-xyz', '', 7), controllerKind: '' },
      pod('stray-1', 'stray', 3),
    ];
    const owned = {
      ...record('redis', '2026-09-01T14:57:05Z', operator),
      ownedPods: [{ name: 'chi-clickhouse-0-0-0', controller: 'chi-clickhouse-0-0', controllerKind: 'StatefulSet' }, { name: 'airflow-worker-xyz' }],
    };
    const { apps } = splitNamespaceByApp('argocd', [owned], [argoApp('redis', [deployment('redis')])]);

    expect(apps.map(app => [app.name, app.podCount])).toEqual([
      ['redis', 2],
      [null, 1],
    ]);
  });

  it('returns nothing without records', () => {
    expect(splitNamespaceByApp('argocd', [], argoApps)).toEqual({ apps: [], totalCost: 0, latest: null });
  });
});

describe('splitNamespaceByApp with pods reported without a controller', () => {
  it('attaches them by the shape of their name and groups them under the controller', () => {
    const bare = (name: string): PodCost => ({ ...pod(name, '', 10), controllerKind: '' });
    const stg = [record('studio', '2026-09-01T14:57:05Z', [bare('core-58c7cc68c8-8xz4n'), bare('core-58c7cc68c8-tjzlt'), bare('other-58c7cc68c8-aaaaa')])];
    const apps = [argoApp('studio', [deployment('core')])];

    const { apps: result } = splitNamespaceByApp('argocd', stg, apps);

    expect(result.map(app => [app.name, app.podCount, app.controllers.map(group => group.key)])).toEqual([
      ['studio', 2, ['Deployment/core']],
      [null, 1, ['Pod/other-58c7cc68c8-aaaaa']],
    ]);
  });

  it('attaches the pods of a CloudNativePG Cluster, reported with or without their controller', () => {
    const owned = { ...pod('pg-1', 'pg', 5), controllerKind: 'Cluster' };
    const bare = { ...pod('pg-2', '', 5), controllerKind: '' };
    const { apps } = splitNamespaceByApp('argocd', [record('db', '2026-09-01T14:57:05Z', [owned, bare])], [
      argoApp('db', [{ kind: 'Cluster', name: 'pg', namespace: 'argocd' }]),
    ]);

    expect(apps.map(app => [app.name, app.podCount])).toEqual([['db', 2]]);
  });
});
