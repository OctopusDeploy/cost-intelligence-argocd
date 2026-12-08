# Changelog

All notable changes to this project are listed here. The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and the project uses [Semantic Versioning](https://semver.org/spec/v2.0.0.html). Until 1.0, a minor version may include breaking changes. They are listed under **Breaking**.

## [Unreleased]

### Added

- A laptop demo: `scripts/demo.sh up` (or `make demo`) creates a local k3d cluster with Argo CD, a mock OpenCost, the published chart and three sample applications, and `scripts/demo.sh down` removes it. Every cost in it is made up. See [Try it on a laptop](docs/demo.md).
- Steps to install OpenCost on a cluster that doesn't have it, with or without Prometheus, at the address the chart expects. See [Install OpenCost first](docs/installation.md#install-opencost-first).
- Pods of operator-generated workloads are attributed to the custom resource Argo CD lists, by the pod's labels: a list of built-in owner labels (ClickHouse, CloudNativePG, Strimzi, Elastic, OpenTelemetry operator, the `app`/`app.kubernetes.io/*`/`release` labels) and `OWNER_LABELS` (Helm `costIntelligence.ownerLabels`) for others. Pods of any resource kind are matched, not an allowlist; `NON_OWNER_KINDS` (`costIntelligence.nonOwnerKinds`) names kinds that never own pods.
- Pods with no controller (bare pods, such as GitLab Runner's CI job pods or Airflow's executor pods) are charged to the only Application deployed in their namespace when they carry one of `UNOWNED_POD_LABELS` (`costIntelligence.unownedPodLabels`). Off by default. With several Applications in the namespace they stay in the namespace's cost. Each pod is counted once.
- Two Applications in one namespace never claim the same pod: a pod an owner label would give to an Application is left alone when another Application of the namespace owns it, by its controller or by a label too. A pod that only labels match, for several Applications, stays in the namespace. When the Application list can't be read, no owner label claims a pod until the next measurement, as one of the other Applications may own it.
- Rightsizing lists workloads only (Deployments, StatefulSets, Rollouts, ...), plus any other kind a VPA targets, not the routes, gateways and KEDA objects an Application also lists.
- `UNMANAGED_GROUP_LABELS` (`costIntelligence.unmanagedGroupLabels`, off by default) groups pods in the namespace view and in an application's pod list, so CI job pods read per team and project. Presentation only.
- A monthly budget per application. Set the `cost-intelligence.octopus.com/monthly-budget` annotation on an Application to a plain number of dollars, and its Cost Intelligence tab compares the projected monthly cost with it, turns amber above 75% and red above 90%, and shows a banner once the cost is over.
- `POST /api/cost-analysis/<app>/change-cost` estimates what a proposed change to an application's workloads will cost a month, before it is merged. It takes the workloads the manifests render at a base and a head revision, and prices the change in requests and replicas at what OpenCost charged on this cluster over the last day: the workload's own rate, else its namespace's or the cluster's average. It also returns the application's cloud estimate a month (`cloudMonthly`), so a budget covers the same total as the application's tab. It stores nothing. A GitHub Action that posts the estimate on a pull request will use it.
- A GitHub Action (`action.yml`, `cmd/pr-cost`, `pkg/prcost`) that renders each matched Argo CD Application at a pull request's base and head revisions, prices the change through Argo CD's extension proxy, and posts or updates one cost comment on the pull request with budget alerts and folded per-workload details. A budget is checked against the Kubernetes cost after the change plus the application's cloud estimate, as on its tab; against a server that does not send the cloud estimate, the comment shows no budget. Pull requests from forks or Dependabot, which get no repository secrets, are skipped before the inputs are checked, and applications that deploy to another cluster are listed as not estimated. Workloads a HorizontalPodAutoscaler or a KEDA ScaledObject scales are priced at the pods measured. GPUs and other extended resources are not priced; the comment notes a pull request that changes them, and its estimate is partial when something else was priced, or none when nothing was. Workloads that have only a generated name, whose base and head can't be matched, and workloads that set pod-level resources are not priced either; a change to one, its GPUs included, is listed as not priced and leaves the estimate incomplete. Rendering or pricing failures are reported in the comment with a short reason, the full error going to the Action log only, without failing CI. A run whose commit is no longer the pull request's head posts nothing, which makes it unlikely to replace the comment of a newer commit; a workflow `concurrency` group per pull request with `cancel-in-progress: true` is recommended as well. A pull request with more files than GitHub lists (3,000) fails the run rather than miss an application. The `estimate-status` output (`complete`, `partial`, `none` or `skipped`) shows how much of the change was priced, and `monthly-change` is empty when nothing was. See [Cost of a pull request](docs/pr-cost.md).

### Fixed

- The namespace page now counts the pods of an application's CronJob runs and Argo Rollouts under the application, the same way the application's own cost is measured, instead of listing them as not managed by an Argo CD app.
- The cost anomaly notice now groups the thousands of the rolling average, like every other amount.
- For an older cost record that covers the whole namespace, an application's tab now counts the pods of its CronJob runs and Argo Rollouts as its own, instead of as other workloads in the namespace. A pod without a controller no longer counts as the application's just because it shares the name of one of its Deployments.

## [0.2.0] - 2026-11-05

### Changed

- **Breaking:** the project is now called Cost Intelligence for Argo CD, and its technical names follow.
  - The repository, Go module, chart, images and docs site are now `cost-intelligence-argocd`.
  - The default namespace is now `cost-intelligence`.
  - Metrics now start with `cost_intelligence_` and alerts with `CostIntelligence`, so dashboards, custom rules, Alertmanager routes and silences need updating.
  - To upgrade an existing install without losing its data, see [Upgrade from 0.1.0](docs/installation.md#upgrade-from-010).

## [0.1.0] - 2026-11-01

The first public release.

### Added

- A sync webhook (`POST /api/cost-analysis/on-sync`). Argo CD Notifications calls it after each successful sync. The service then asks OpenCost what the application's namespace and its own pods cost, projects that onto a 30-day month from the hours OpenCost has data for, and stores it in PostgreSQL. The webhook needs a bearer token (`WEBHOOK_SECRET`). When OpenCost has less than 5 minutes of data for the namespace, nothing is stored and the namespace is measured again, waiting 1, 2, 4 and then 8 minutes between tries.
- Costs right after install. When the service starts, it measures each Application that has no cost yet, instead of waiting for its next sync. These records are marked "Measured at install" and are never compared with a later sync. `BACKFILL_CONCURRENCY` (Helm `costIntelligence.backfillConcurrency`, 4 by default, `0` to turn it off) bounds how many namespaces are measured at once.
- A REST API behind Argo CD's extension proxy. Application routes only answer for the application named in the `Argocd-Application-Name` header. Cluster-wide routes answer for a gate Application: the one in `CLUSTER_SCOPE_APP`, otherwise the Argo CD Application that installed Cost Intelligence, otherwise the chart's `cost-intelligence-access` Application. Anyone who can `get` the gate sees every namespace's cost. `CLUSTER_SCOPE_APP=off` turns cluster-wide routes off.
- A UI plugin for Argo CD 3.4, 3.5 and 3.6, in Octopus Deploy's look:
  - On each application, a Cost Intelligence tab with actual costs (split by CPU, memory, network and storage), idle spend, efficiency, what changed since the last sync, a resources view and a trends view.
  - A system-level page with cost per namespace, idle spend per application with the saving from lowering its CPU request, chargeback by Kubernetes label and the control-plane fee.
- Trends with a date range, a month-end forecast and anomaly notices. The service records each application's daily cost itself (`DAILY_HISTORY_DAYS`, 400 by default), so the history reaches back further than OpenCost's Prometheus.
- Rightsizing from Vertical Pod Autoscaler recommendations in `Off` mode (including those Goldilocks creates), priced with OpenCost, once a recommendation has a day of history. It only suggests requests, never limits.
- Cloud service costs: Infracost estimates pushed from CI, shown next to the Kubernetes cost.
- Prometheus metrics on a port of their own (`METRICS_PORT`, 9102). A single exporter publishes each Application's cost per hour, and every API replica reports its own health. The chart can add ServiceMonitors and a PrometheusRule with a recording rule and starter alerts. See [docs/metrics.md](docs/metrics.md).
- A Helm chart, published to `oci://ghcr.io/octopusdeploy/charts/argocd-cost-intelligence`. It deploys the backend, the exporter, the UI plugin and a bundled PostgreSQL, with NetworkPolicies that only let Argo CD's server, notifications controller and repo server reach the backend's API. It checks the type of each value, so a wrongly typed value stops `helm install` with an error naming the key. A post-install hook registers the extension and the webhook in Argo CD, installed with `install.yaml` or its Helm chart, and lets `role:admin` open the extension (`argoCd.rbac.grantAdmin`). It only writes keys of its own, plus its entry in `subscriptions`. `postInstallHook.extensionInitImage` sets the image that downloads the plugin, for clusters that mirror images. Multi-arch images (amd64 and arm64) are on GHCR.
- A PostgreSQL you already run, with `postgres.enabled=false`: `postgres.host` and `postgres.port` point the chart at it, or an ExternalName Service called `postgres` when `postgres.host` is empty.
- A guide for installing when Git manages Argo CD's own configuration, with the hook turned off. See [docs/gitops-install.md](docs/gitops-install.md). Each release attaches the UI plugin as `extension.tar.gz`, with its checksum in `extension_checksums.txt`, for the Argo CD extension installer.
- Applications that deploy to another cluster are never measured, since OpenCost only sees the cluster it runs in, and their tab shows which cluster they deploy to. `PRUNE_REMOTE_COST` (Helm `costIntelligence.pruneRemoteCost`, off by default) deletes cost already stored for them, and can't be undone.
- `LOG_LEVEL` (Helm `costIntelligence.logLevel`, `info` by default). OpenCost request URLs and responses, which name each namespace and its cost, are only logged at `debug`.

### Security

- Application data is scoped to the application in `Argocd-Application-Name`. Argo CD's proxy checks that header against the viewer's RBAC but not the request path, so the service checks the path itself.
- Records are keyed by the Application's namespace and name, so `team-a/web` and `team-b/web` stay separate with apps-in-any-namespace.
- `/on-sync` needs `Authorization: Bearer <WEBHOOK_SECRET>`. The backend won't start with a secret shorter than 16 characters.
- The NetworkPolicies are what make the headers trustworthy, so they need a CNI that enforces NetworkPolicy. k3s and k3d do, unless k3s was started with `--disable-network-policy`.

[Unreleased]: https://github.com/OctopusDeploy/cost-intelligence-argocd/compare/v0.2.0...HEAD
[0.2.0]: https://github.com/OctopusDeploy/cost-intelligence-argocd/compare/v0.1.0...v0.2.0
[0.1.0]: https://github.com/OctopusDeploy/cost-intelligence-argocd/releases/tag/v0.1.0
