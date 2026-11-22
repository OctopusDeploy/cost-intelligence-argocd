# CLAUDE.md

Guidance for AI coding assistants working in this repository. Setup: [Installation](docs/installation.md). Internals and the reasons behind the rules below: [Architecture](docs/architecture.md). Local setup, a cluster and troubleshooting: [Development](docs/development.md). Process: [CONTRIBUTING.md](CONTRIBUTING.md). Plugin details: [ui/README.md](ui/README.md).

## Overview

A Kubernetes-native service that records the actual cost of Argo CD applications. Argo CD Notifications posts a webhook after each sync; the service queries OpenCost, stores the result in PostgreSQL and serves it over a REST API to a React plugin in the Argo CD UI.

- **Backend:** Go, chi v5, PostgreSQL (`cmd/`, `pkg/`). **UI plugin:** React + TypeScript, webpack (`ui/`).
- **Deploy:** Helm chart (`helm/`), raw manifests (`deploy/`). `mock-opencost-server.js` is the local OpenCost, copied into `deploy/mock-opencost.yaml` by `make sync-mock` (CI checks it).

## Commands

```bash
make build / make test / make lint / make fmt
make test-integration # storage via testcontainers (needs Docker); OpenCost client tests skip unless the mock answers on :9003 (docker compose up -d mock-opencost)
docker compose up -d  # service :8080 + PostgreSQL + mock OpenCost :9003
go test -v -run TestName ./pkg/server/...
make docs             # docs site; fails on a broken link or anchor
```

`make lint` runs every linter (Go, UI, Helm, Prometheus rules, workflows, manifests, Dockerfiles, scripts). UI (`cd ui`): a change is done when `npm run lint`, `knip`, `duplicates`, `typecheck`, `test` and `build` all pass and `find src -name '*.d.ts'` prints nothing.

## Request flow

```
sync-succeeded → Argo CD Notifications → POST /api/cost-analysis/on-sync (202 at once)
  → goroutine: wait 5s → OpenCost /allocation (24h window) → project to a 30-day month → upsert cost_actuals
  → REST API serves stored records
```

## Packages

| Package | Responsibility |
|---|---|
| `cmd/` | Entry. `MODE=api`: config → DB → OpenCost client → SyncHook → HTTP server, plus `/metrics`. `MODE=exporter`: the cost exporter |
| `pkg/config` | Env parsing (`envconfig`), DSN |
| `pkg/models` | Shared types: `CostActual`, `SyncNotification`, `CloudServiceEstimate`, ... |
| `pkg/server` | Router, auth middleware, handlers |
| `pkg/hook` | Sync orchestration: delay → OpenCost → storage |
| `pkg/opencost` | Allocation client and cost transformation |
| `pkg/cloudcost` | Normalises IaC cost JSON (Infracost) into `CloudServiceEstimate` |
| `pkg/storage` | `CostStorage` interface, PostgreSQL implementation |
| `pkg/backfill` | At startup measures each local Application without a record (`measured_on = 'install'`), one replica at a time under an advisory lock |
| `pkg/history` | `Recorder` stores each app's cost per UTC day; `Daily` serves `/daily` |
| `pkg/telemetry` | Each API replica's own Prometheus metrics; nil-safe |
| `pkg/exporter` | Singleton exporter: lists Applications live, exports each app's cost per hour over the last hour |
| `pkg/rightsizing` | VPA recommendations (`KubeLister`) priced from OpenCost (`Recommend`) |
| `pkg/changecost` | Prices a proposed change to an app's workloads (base vs head, from CI); stores nothing |

## Design rules

Invariants a well-meant change most often breaks. [Architecture](docs/architecture.md) explains them.

**Monthly projection.** OpenCost is queried over 24h and projected to a 30-day month from the period it actually has data for (`monthlyFactor` / `measuredPeriod`, `pkg/opencost/client.go`); a namespace younger than a day gets a larger factor. Never multiply by a fixed 30.

**Namespace vs. application scope.** A record's own columns measure the whole deployment namespace; `app_json` (`CostActual.App`) holds the app's share: pods of the controllers in the webhook's `resources` (`models.ManagedResources.OwnsPod`).
- Measure both from one pod-level answer (`PodAllocations.Namespace` / `ForApplication`); the namespace query is only the fallback when pods can't be read (separate rounding can put a namespace below its only app).
- Aggregate namespaces once (`ListNamespaces`); summing app records in one namespace double-counts.
- Each pod and volume goes to one app (`ownedAllocations`): pods its controllers own; operator workloads by `OWNER_LABELS` (`models.OwnsPodAmong`, which yields a pod another app of the namespace also owns, `exporter.PeerWorkloads`; a pod several apps match only by label stays in the namespace); and, only for the sole app (`exporter.SoleApplication`), unowned pods with a `UNOWNED_POD_LABELS` label. Unmounted volumes go to the app that lists their claim, else to the sole app; with several apps they stay in the namespace. `UNMANAGED_GROUP_LABELS` only changes how pods are listed.
- App routes serve `CostActual.ForApplication()` (`scope: "application"`, or `"namespace"` for old records without `app_json`). Never mix scopes in one comparison (`comparableHistory`).
- The notifications template sends `{{.app.spec.destination.namespace}}`, the app's `resources`, `destinationServer` and `destinationName` (`deploy/argocd-notifications-patch.yaml`).

**Only this cluster.** An Application deploying elsewhere (`exporter.Destination.Local`, `hook.DeploysHere`) is never measured (webhook, exporter, backfill) nor recorded by history; a same-named local namespace is not its namespace. This is expected, never an error. With `PRUNE_REMOTE_COST` (off by default, irreversible) the backfill and recorder delete its stored cost (`DeleteMeasurements`), driven only by the live Application list, never a webhook. The UI shows `RemoteClusterPanel` (`otherCluster` in `ui/src/utils/destination.ts`, same rule).

**Application identity** is `application_namespace` plus name (`team-a:web` ≠ `team-b:web`). Every per-app query filters, and every per-app grouping groups, on both.

**Idempotent writes.** `cost_actuals` upserts `ON CONFLICT (id) DO UPDATE`, so replayed webhooks are safe; history recorder replicas may run at once for the same reason.

**Storage behind an interface.** Depend on `storage.CostStorage`, never the PostgreSQL type. Schema changes are numbered up/down migrations in `pkg/storage/migrations/`.

**Measured at install and daily.** Only a sync, the backfill or its hourly refresh writes `cost_actuals`. A backfilled record has `measured_on = 'install'`; a refresh record (`'daily'`, written when the latest record is older than `REFRESH_INTERVAL`) is treated alike: no sync timestamp in the API (the column holds its measurement time for older replicas during a rollout), never the baseline of a change since the last sync (`models.FollowsSync`, `measuredAfterSync` in the UI); anomalies may use it. Only an install record is a first record (`SaveFirstActual`). With Kubecost, `history.Recorder` also re-fetches the last `RECONCILE_DAYS` days once a day, because Kubecost reconciles a day up to 72 h late.

**Daily history.** OpenCost keeps only what its Prometheus retains, so `history.Recorder` stores each app's cost per UTC day in `cost_daily` (progress in `cost_daily_progress`). Days keep their scope and are never served in another. Each day keeps the hours it covers (`coverage_hours`): the month's run rate leaves out a first day covering less than a whole one (`SummariseMonth`), but only for an app with an always-on workload (`models.IsAlwaysOnKind`; a CronJob's or runner's first activity says nothing about its creation), and never extrapolates from fewer than `minExtrapolationHours` (6). `DAILY_HISTORY_DAYS` (default 400, `0` = off) bounds retention.

**Rightsizing.** `/rightsizing` matches `VerticalPodAutoscaler`s in the app's namespace to its controllers. Only an `Off`-mode VPA is advice, once its recommendation has a day of history (`minHistory`; before that `learning`). Current requests and savings come from OpenCost per-container allocations, not manifests. Requests only, never limits. Without the VPA API, permission or in-cluster config: `available: false`.

**Change cost.** `POST /{appName}/change-cost` prices base vs head workloads (never live state) and writes nothing.
- Rate: the workload's own pods, else `changecost.NamespaceRate`, else `GetClusterRate`; billed at max(request, measured use) over `opencost.MonthHours`. Zero or negative costs set no rate.
- Use comes only from pods the app owns (the live Application's workloads and its destination namespace if named; the record's only when the Application isn't listed). Namespace and resources never come from the caller; 503 when Applications can't be listed, outside a cluster too. Workloads without a namespace take the app's before duplicates are checked.
- Autoscaled workloads and DaemonSets run the pods measured over the period their runs cover (a rollout replaces pods); Jobs and CronJobs those measured over the day.
- Another cluster → `notEstimated`; a namespace-scope record gives no `currentMonthly`.

**Prometheus metrics** ([Metrics](docs/metrics.md)). Each API replica serves its own health on `METRICS_PORT` (9102), never the API port (which trusts proxy headers); the NetworkPolicy admits only `metrics.allowedFrom`.
- App cost comes only from the exporter Deployment (`MODE=exporter`, 1 replica, `Recreate`); API replicas' identical series would multiply sums.
- Gauges are measured cost per hour over the last hour (`PodAllocations.HourlyCostOf`), partitioned by `resource`, no total. Never export projections, derived values (change since sync, anomaly) or old values: those are PromQL and rules in `helm/files/prometheus-rules.yaml`, tested with promtool (`test/prometheus/`).
- `namespace` / `name` are the Application's (as `argocd_app_info`); scraped with `honorLabels`. Unmeasured apps are absent, counted by `exporter_refresh_errors_total`.
- Storage calls are timed via `storage.Instrumented`; a missing record is `storage.ErrNotFound`, not an error.

## Authorization

`pkg/server/auth.go`. Argo CD's proxy checks `Argocd-Application-Name` against RBAC but not the path, so the service enforces the rest:

- `/{appName}/...` routes require the header's app to equal `{appName}`: mount with `appScoped(...)`, look up by the context's `models.AppRef`, never `chi.URLParam(r, "appName")`.
- Cluster-wide routes require the header to name the gate Application: `CLUSTER_SCOPE_APP` (`off` disables them), else the one `pkg/clusterscope` resolves (the tracking annotation on the service's own Deployment, verified against its status, then the chart's labelled access Application). Read it via `s.clusterScopeApp(ctx)`; it changes at runtime.
- The access Application deploys nothing and is never measured (`models.ClusterAccessLabel`). Its empty chart is served unauthenticated at `/charts/`; keep it free of templates.
- `/on-sync` is not proxied; it requires `Authorization: Bearer <WEBHOOK_SECRET>`.
- Never trust `Argocd-Username` / `Argocd-User-Groups` (clients can set them through the proxy).
- New routes go in the group matching their scope; app-scoped routes never take a namespace from the caller.

## Configuration

Required: `DB_PASSWORD`, `OPENCOST_BASE_URL`, `WEBHOOK_SECRET` (16+ chars). Optional: `CLUSTER_SCOPE_APP` (`<namespace>:<name>`, empty = find one, `off`), `CLUSTER_ACCESS_APP`, `DAILY_HISTORY_DAYS`, `BACKFILL_CONCURRENCY` (4, `0` = off), `PRUNE_REMOTE_COST` (off), `VPA_ENABLED`, `METRICS_PORT` (9102, `0` = off in API mode, must differ from `SERVER_PORT`). `MODE=exporter` needs no `WEBHOOK_SECRET` and refreshes every `EXPORTER_INTERVAL` (5m, min 1m). Full list: [.env.example](.env.example), [Configuration](docs/configuration.md#running-without-helm).

## Go conventions

golangci-lint v2 (`.golangci.yaml`), formatting with `gofumpt` + `goimports` (`golangci-lint fmt`).
- Use `github.com/golang-jwt/jwt/v5`, `dario.cat/mergo`, stdlib `errors`; jwt v4, `github.com/imdario/mergo` and `github.com/pkg/errors` are rejected.
- Import aliases per `importas`: `appsv1`, `corev1`, `rbacv1`, `apierrors`, `metav1`, `stderrors` (stdlib errors).
- `unparam` skips `_test.go`.

Read [Writing tests](CONTRIBUTING.md#writing-tests) before writing a Go or UI test (jsdom limits, fake timers, stubbing widths).

Before pushing, review the change with the `review-change` skill (`.claude/skills/review-change`): checklists per area plus scenario checks. It posts nothing to GitHub; its probes run the change's code, so for a fork PR run them only in a sandbox without host credentials, sockets or writable host mounts; a worktree is not a sandbox.

## UI plugin

Two extensions (`src/index.tsx`): the app tab `CostPanel` and the system page `NamespaceDashboard` at `/cost-intelligence`; the latter registers inside `setTimeout(0)` on purpose. Full conventions: [ui/README.md](ui/README.md#conventions).

- **React is not bundled**: it's Argo CD's (16.14 on 3.4, 19 on 3.5 and 3.6). Only React 16.14 APIs (no `useSyncExternalStore`, `useId`, `useTransition`, `react-dom/client`); keep `"jsx": "react"`.
- **API**: calls go through Argo CD's proxy (`DEFAULT_BASE_URL` in `src/utils/api.ts`). A new endpoint goes in `api.ts` with its route in `pkg/server/api.go`; app calls send `headers(ctx)` (`Argocd-Application-Name` / `Argocd-Project-Name`), cluster calls `clusterHeaders()` (the app named by `/config`'s `clusterScopeApp`).
- **Design system** (Octopus look, bundled Inter): colours only from `useTokens()` (`src/theme/tokens.ts`), never hardcoded; `cardStyle(t)`, `series`. Reuse shared components first (`PluginFrame`, `CardHeader`/`IconTile`, `TabBar`, `StatStrip`, `Notice`/`ErrorNotice`/`Callout`, `ReloadButton`, `MeasuredLabel`, `Share`, `AdviceCard`, `Chip`, `levelIcon`/`LEVEL_LABELS`, `icons.tsx`); keep `BrandMark`'s path. Money and percent via `src/utils/format.ts` (`formatMoney`, `formatPercent`), never `toFixed`. Same concept, same words and icon everywhere; columns beside a total add up to it.
- **CSS**: every root view renders in `PluginFrame`. Never set `outline: 'none'`; focus and hover styles live in `src/theme/globalStyles.ts`, every rule scoped to `.cost-intel` (tested).
- **Layout** adapts to the plugin's own width (`useContainerWidth`, `src/utils/layout.ts`), not the window's. Tables scroll in their own wrapper; nothing overflows horizontally; unmeasured views (and jsdom) get the ordinary layout.
- **Accessibility**: clickables are `<button>`/`<a>`, never `<span onClick>`; toggles `aria-pressed`, disclosures `aria-expanded` + `aria-controls`. Tables are CSS grids with `role="table"`/`row`/`columnheader`/`cell` in an `overflowX: 'auto'` wrapper. Inputs have `<label htmlFor>`; result changes go to a hidden `role="status"`. Charts: keyboard-readable, y-axis from zero, resize with the container, table view.
- **Interaction**: no filter submit buttons (text debounced 400ms, Enter at once; chips, selects, tabs immediate). View state in the URL via `src/hooks/useUrlState.ts` (`costTab`, `costNs`, `costLabel`, `costScope`, `costRange`, `costFrom`, `costTo`): `push` to navigate, `replace` to refine; Idle spend and Chargeback share `costScope`; never touch Argo CD's own parameters. Refresh every 30s without a spinner, keeping the last good data on failure. Theme comes from Argo CD's `view_preferences` via the shared poller in `src/hooks/useTheme.ts`; no per-component timers.

## Docs

New pages need a `nav` entry in `mkdocs.yml`. Link pages by title, not file name. Screenshots: Argo CD dark theme, mock OpenCost, WebP in `docs/images/`. More in [Development](docs/development.md#documentation-site).
