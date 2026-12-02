# Try it on a laptop

The demo runs Cost Intelligence on your own machine with made-up costs. It needs no Kubernetes cluster, no OpenCost and no cloud account, and it removes everything with one command.

!!! warning "Every figure in the demo is made up"
    A mock OpenCost prices the pods with invented prices, multiplied by 100 so small pods show larger amounts. Argo CD shows a banner on every page to remind you. Install a real OpenCost before you rely on any figure; see [Installation](installation.md).

## What it sets up

The script creates a k3d cluster called `cost-intel-demo` and installs:

- Argo CD v3.6.3, without Dex and the ApplicationSet controller, which the demo does not use;
- the mock OpenCost from the same release as the chart;
- the published Cost Intelligence chart and images, version 0.2.0, not a local build;
- three sample applications, all of them [podinfo](https://github.com/stefanprodan/podinfo): `demo-storefront` and `demo-checkout` share the `demo-shop` namespace, and `demo-reports` has `demo-reports` to itself.

The two applications in `demo-shop` show how the namespace's cost splits between the applications that deploy to it.

## Requirements

You need Docker, [k3d](https://k3d.io) 5, kubectl and Helm 3.8 or later. Give Docker at least 4 GB of memory.

It has been run on macOS on Apple silicon, where the cluster used about 1.7 GB of memory. Linux should work the same way, as the script uses only Bash, the four tools and `/dev/urandom`, but it has not been checked there, nor on Windows under WSL.

## Run it

Clone the repository, or download `scripts/demo.sh` from a release that includes it, and read the script before you run it. It is short, and it runs commands against Docker on your machine.

```bash
git clone https://github.com/OctopusDeploy/cost-intelligence-argocd.git
cd cost-intelligence-argocd
scripts/demo.sh up
```

`make demo` runs the same thing.

When it is ready, the script prints the address of Argo CD, `http://127.0.0.1:8090`, and the `admin` password. Open one of the sample applications and choose its **Cost Intelligence** tab. The cluster-wide pages are under **Cost Intelligence** in the left-hand menu.

## How long it takes

The whole run took about eight minutes on a Mac with Apple silicon, with every image pulled fresh. The script prints the time of each step as it goes.

| Step | Time |
|---|---|
| Create the k3d cluster | 7s |
| Install Argo CD and the mock OpenCost | 31s |
| Deploy the sample applications | under 1s |
| Install the chart | 78s |
| Wait for the first costs | 366s |

Most of it is the wait for the first costs. OpenCost needs five minutes of data for a namespace before it reports a cost, so the service measures the new applications again after 1, 2, 4 and 8 minutes until each has a cost. A slower network makes the image pulls take longer.

## What you will see

Each sample application's tab shows a monthly cost projected from the few minutes of data OpenCost has, with its breakdown and resource efficiency. The **Trends** view has a chart from two weeks back, because the mock serves history that is older than the applications.

The **Namespaces** page lists `demo-shop` and `demo-reports`. The cost of `demo-shop` splits between `demo-storefront` and `demo-checkout`, measured from the pods each one runs.

## What it does not show

Some parts of the plugin need things the demo does not have:

- **Rightsizing.** It needs the Vertical Pod Autoscaler, which the demo does not install.
- **Cloud service costs.** They come from an Infracost estimate in Git, and the sample applications have none.
- **Change since the last sync.** The first cost of each application has no earlier measurement to compare with, so the tab shows none. Sync an application in Argo CD and its tab shows the change.

## Security

- Argo CD listens on `127.0.0.1` only, over plain HTTP, so other machines on your network cannot reach it.
- The cluster's API also listens on `127.0.0.1` only. Its kubeconfig goes to `~/.kube/cost-intel-demo.yaml`; the script never changes your current kubectl context.
- The script prints Argo CD's `admin` password in your terminal.
- The demo is for trying the plugin. Do not put real workloads or secrets in it.

## Settings

All are optional environment variables:

| Variable | Default | What it sets |
|---|---|---|
| `DEMO_CLUSTER` | `cost-intel-demo` | the name of the k3d cluster |
| `DEMO_PORT` | `8090` | the local port of Argo CD |
| `DEMO_KUBECONFIG` | `~/.kube/<cluster>.yaml` | where the cluster's kubeconfig is written |

To look inside the cluster, pass the kubeconfig: `kubectl --kubeconfig ~/.kube/cost-intel-demo.yaml get pods -A`.

## If the chart install fails with 403

A `403: denied` from `ghcr.io` while the script installs the chart means Docker or Helm holds an old login for `ghcr.io`. The chart is public, but Helm sends the stored login anyway, and GitHub rejects it. Log out, remove what the script created and start again. Log in to `ghcr.io` again afterwards if you need it for private images:

```bash
docker logout ghcr.io
helm registry logout ghcr.io
scripts/demo.sh down
scripts/demo.sh up
```

## Remove it

```bash
scripts/demo.sh down
```

`make demo-down` does the same. It deletes the k3d cluster and its kubeconfig file. If that file is missing or names any other cluster, it deletes nothing, so a cluster with the same name that is not the demo stays. Nothing else on your machine changes.
