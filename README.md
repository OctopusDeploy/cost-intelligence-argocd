# Cost Intelligence for Argo CD

[![CI](https://github.com/OctopusDeploy/cost-intelligence-argocd/actions/workflows/ci.yml/badge.svg)](https://github.com/OctopusDeploy/cost-intelligence-argocd/actions/workflows/ci.yml)
[![Docs](https://img.shields.io/readthedocs/cost-intelligence-argocd)](https://cost-intelligence-argocd.readthedocs.io/)
[![License](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](LICENSE)
[![Release](https://img.shields.io/github/v/release/OctopusDeploy/cost-intelligence-argocd?include_prereleases)](https://github.com/OctopusDeploy/cost-intelligence-argocd/releases)

Cost Intelligence for Argo CD shows what each Argo CD application actually costs, in a **Cost Intelligence** tab inside the Argo CD UI. After every successful sync, and again every day, it asks [OpenCost](https://www.opencost.io) what the application's pods cost and keeps the result, so application owners see their cost where they already work. You need Argo CD and OpenCost running in the same cluster, and only the applications Argo CD deploys to that cluster are measured. If Argo CD also manages other clusters, the tab of an application deployed there says it is not measured, unless you use Kubecost (see below). The service can read [Kubecost](https://www.kubecost.com) 3.1 with its aggregator instead of OpenCost (experimental). One aggregator then answers for every cluster it knows, so the applications Argo CD deploys to those clusters are measured too ([Limits and requirements](docs/limits-and-requirements.md#only-this-cluster-is-measured), [Configuration](docs/configuration.md#backend)).

![Actual costs: monthly cost, change since the last sync, rightsizing advice, cost breakdown and resource efficiency](docs/images/actual-costs.webp)

## Try it on a laptop

To see the plugin before you install it, `scripts/demo.sh up` creates a local k3d cluster with Argo CD, a mock OpenCost and three sample applications, and prints the Argo CD URL and login. It needs only Docker, k3d, kubectl and Helm, every cost in it is made up, and `scripts/demo.sh down` removes it. See [Try it on a laptop](docs/demo.md).

## Quick start

Requires Argo CD 3.4, 3.5 or 3.6 on a Kubernetes version it supports, OpenCost 1.121.1+ (or Kubecost 3.1 with its aggregator, experimental) and Helm 3.8+ ([Limits and requirements](docs/limits-and-requirements.md)). If you do not have OpenCost yet, start with [Install OpenCost first](docs/installation.md#install-opencost-first). To use Kubecost, set `openCost.provider=kubecost` and the other `openCost.*` values in [Configuration](docs/configuration.md#backend).

<!-- The release workflow fails a release tag that does not match the --version below. -->
```bash
helm install cost-intelligence-argocd \
  oci://ghcr.io/octopusdeploy/charts/cost-intelligence-argocd \
  --version 0.2.0 \
  --namespace cost-intelligence --create-namespace \
  --set namespace.create=false \
  --set postgres.auth.password=<your-secure-password> \
  --wait --timeout 10m
```

A post-install hook registers the extension and the notification webhook in Argo CD. If Git manages Argo CD itself, the hook's changes would be reverted: turn it off and follow [Install when Git manages Argo CD](docs/gitops-install.md) instead. At first only the built-in `admin` role can see the tab; see [Grant access in Argo CD](docs/installation.md#grant-access-in-argo-cd) for other roles.

Sync an application and open its **Cost Intelligence** tab. The cost shows within about half a minute. A new application can take up to about a quarter of an hour, as OpenCost needs a few minutes of data for the namespace its first sync creates.

Next: the [installation guide](docs/installation.md) for the OpenCost URL, cluster-wide costs and upgrades, and [configuration](docs/configuration.md) for every setting.

> **Early release (v0.x).** Helm values and the database schema may still change between minor versions; breaking changes are listed in the [CHANGELOG](CHANGELOG.md). This is an independent community project maintained by Octopus Deploy, not affiliated with or endorsed by the Argo project, the CNCF or OpenCost.

## What you get

- **Actual cost per application:** the monthly cost split into CPU, memory, network and storage, counting only the controllers Argo CD manages for that application, plus efficiency (requested against used) and idle spend.
- **Costs without a sync:** each application is measured again once its latest measurement is a day old, so a cost does not go stale between syncs ([Configuration](docs/configuration.md#backend)).
- **Trends:** a daily cost history of up to a year, a month-end estimate and anomaly notices. The history is kept in PostgreSQL, so it outlives OpenCost's Prometheus retention. With Kubecost, which corrects a day's cost with the cloud bill up to 72 hours later, the last days are fetched again once a day ([Configuration](docs/configuration.md#backend)).
- **Namespaces, idle spend, chargeback and cluster overhead:** a system-level page with the cost per namespace, the applications ranked by idle spend, the cost per Kubernetes label, and the control-plane fee, for the people you choose ([Choose your settings](docs/installation.md#choose-your-settings)).
- **Several clusters, with Kubecost:** the system page opens on all clusters and has a cluster picker, a namespace is its cluster and its name, and each application's tab follows the cluster it deploys to. Argo CD clusters are matched to Kubecost's by name, or through a map ([Configuration](docs/configuration.md#backend)).
- **Shared and external cost, with Kubecost, optional:** tenancy costs and the cost of namespaces such as `kube-system` can be spread over the applications, and the external cost Kubecost attributes to a workload counted in its cost, each shown as its own row or column ([Configuration](docs/configuration.md#backend)).
- **Rightsizing, optional:** request suggestions from the [Vertical Pod Autoscaler](https://github.com/kubernetes/autoscaler/tree/master/vertical-pod-autoscaler) or [Goldilocks](https://goldilocks.docs.fairwinds.com/), priced with OpenCost ([Optional: rightsizing](docs/installation.md#optional-rightsizing)).
- **Cloud service costs, optional:** [Infracost](https://www.infracost.io/) estimates for RDS, S3 and other services OpenCost cannot see, pushed from CI and shown next to the Kubernetes cost ([Optional: cloud service costs](docs/installation.md#optional-cloud-service-costs)).
- **Prometheus metrics, optional:** the cost of each Application per hour, labelled to join with `argocd_app_info`, plus recording rules and alerts ([Prometheus metrics](docs/metrics.md)).
- **Cost of a pull request, optional:** a GitHub Action that estimates what a pull request to your GitOps repository changes in each Application's monthly cost, and posts it as a comment on the pull request ([Cost of a pull request](docs/pr-cost.md)).

<details markdown="1">
<summary>More screenshots</summary>

![Resources: cost per controller and Vertical Pod Autoscaler rightsizing suggestions](docs/images/resources.webp)

![Trends: daily cost for this month with a month-end estimate](docs/images/trends.webp)

The system page, for people who can see cluster-wide costs:

![Namespaces: cost, idle spend and efficiency per namespace](docs/images/namespaces.webp)

![Idle spend: applications ranked by the requested CPU and memory their pods did not use](docs/images/idle-spend.webp)

![Chargeback: cost grouped by a Kubernetes label](docs/images/chargeback.webp)

These come from a test cluster with sample OpenCost data, in the Argo CD dark theme.

</details>

## Compared with the OpenCost UI

Cost Intelligence for Argo CD gets its costs from OpenCost (or Kubecost), and you can keep using the OpenCost UI alongside it.

The OpenCost UI covers the whole cluster. It breaks cost down by Kubernetes objects, such as node, namespace, controller or pod, and you can build your own reports and dashboards there. Where OpenCost is set up for them, it also shows cloud bills, assets, external services and AI inference cost. For cloud services this project shows only the Infracost estimates your CI pushes, not the bills.

Cost Intelligence for Argo CD works per Argo CD application. It counts only the controllers Argo CD manages for the application and measures it again at every sync and once a day, so the tab shows how much the last sync changed the cost. It also stores the cost of each day in PostgreSQL, for 400 days by default, so the history outlives OpenCost's own retention, and with Kubecost it covers every cluster Argo CD deploys to that Kubecost knows.

Your Argo CD RBAC configuration controls who can see an application's cost and the cluster-wide page, and people sign in with the Argo CD login they already have. The optional Prometheus metrics are the exception, as anyone who can query that Prometheus sees every application's cost. The OpenCost UI does not come with a login of its own, so who can open it depends on how you expose it, for example with a port-forward or an ingress.

## Documentation

The guides are also published at [cost-intelligence-argocd.readthedocs.io](https://cost-intelligence-argocd.readthedocs.io/).

| I want to... | Read |
|---|---|
| Understand the figures on the Cost Intelligence tab | [How costs are measured](docs/how-costs-are-measured.md) |
| Check what it runs on and what it does not do | [Limits and requirements](docs/limits-and-requirements.md) |
| Try it on a laptop with made-up costs | [Try it on a laptop](docs/demo.md) |
| Install the plugin, upgrade it or remove it | [Installation](docs/installation.md) |
| Install it when Git manages Argo CD | [Install when Git manages Argo CD](docs/gitops-install.md) |
| Look up a Helm value or manage secrets | [Configuration](docs/configuration.md) |
| Fix a problem, understand the NetworkPolicy, back up the database | [Operations](docs/operations.md) |
| Scrape cost and health metrics, query them, alert on them | [Prometheus metrics](docs/metrics.md) |
| Estimate the cost of a pull request before it is merged | [Cost of a pull request](docs/pr-cost.md) |
| Understand how it works inside | [Architecture](docs/architecture.md) |
| Build it, run the tests, try it locally | [Development](docs/development.md) |
| Work on the Argo CD UI plugin | [ui/README.md](ui/README.md) |
| See what is planned next | [Roadmap](ROADMAP.md) |

## Contributing

Issues and pull requests are welcome. Read [CONTRIBUTING.md](CONTRIBUTING.md) first; commits need a DCO sign-off (`git commit -s`). Please report vulnerabilities privately as described in the [Security policy](SECURITY.md), and follow the [Code of Conduct](CODE_OF_CONDUCT.md). [GOVERNANCE.md](GOVERNANCE.md) describes how the project is run and how to become a maintainer, and [MAINTAINERS.md](MAINTAINERS.md) lists who maintains it today.

## License

Licensed under the [Apache License, Version 2.0](LICENSE).

Argo, OpenCost and Kubernetes are registered trademarks of The Linux Foundation in the United States and/or other countries. Octopus Deploy and its logo are trademarks of Octopus Deploy. See [GOVERNANCE.md](GOVERNANCE.md#trademarks).
