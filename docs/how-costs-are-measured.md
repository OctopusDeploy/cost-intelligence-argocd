# How costs are measured

What the figures on an application's **Cost Intelligence** tab mean, where they come from and how fresh they are. For how the service works inside, see [Architecture](architecture.md).

## Measurements

After each successful sync, the service asks OpenCost what the application cost over the previous 24 hours and stores the result. The tab shows the latest measurement, and its header says when it was taken.

- **Monthly figures** are projected onto a 30-day month from the hours OpenCost has data for. With less than a day of data, as for a new application, the header says "Projected from N hours of data". Less than 5 minutes of data is too little to project from, so a new application is first measured once OpenCost has 5 minutes of data for its namespace.
- **A job that has ended.** A pod that no longer runs at the end of the 24 hours is projected from the whole window, not from its own run time: the window is taken as a day of the job's pattern, so a job that runs once a day shows 30 runs a month. A job that ran once shows more than it will cost. The month's real cost, from the first of the month, is in the **Month so far** figure below.
- **Kubecost's adjustments.** Kubecost reconciles its estimates with the cloud bill and reports the correction beside each cost (`cpuCostAdjustment`, `networkCostAdjustment`, ...). The service adds them to the costs they adjust, so the figures match Kubecost's own.
- **A sync shows in full a day later.** A measurement covers the 24 hours before it, so the one taken right after a sync mostly reflects the previous version. The Trends tab shows the change from the next day on.
- **Measured at install.** An application without a measurement when the service starts is measured then, without waiting for a sync. Its next sync measures it again.
- **Stale** marks a measurement 7 days old or more.

An application shows no costs until its first measurement.

### In Argo CD's status panel

The application's monthly cost also shows in the status panel of the application page, next to Sync Status and Last Sync. It is the tab's Monthly cost: the Kubernetes cost plus the cloud estimate. The idle part of the CPU and memory requests is already inside the Kubernetes cost, so it is shown as detail ("incl. $X idle") and never added. The item is hidden for an application deploying to a cluster that is not measured and until the first measurement.

### The application's own cost

Figures cover only the pods of the workloads Argo CD manages for the application. A CronJob's Jobs and a Rollout's ReplicaSets count under their parent. Other workloads in the same namespace are left out, so applications that share a namespace each see their own cost.

A measurement stored by an earlier version, or sent by a notifications template without the application's resources, covers the whole namespace. On a shared namespace the tab then narrows the monthly cost to the application's pods and says which other figures still cover the whole namespace.

#### Pods without a controller

A pod belongs to the application whose workload owns it. Some pods have no owner Argo CD lists, and are attributed another way, so they are not left out of every application:

- **Operator-created workloads.** Pods of a StatefulSet or Deployment an operator creates (a database or message broker, for example) belong to the custom resource that Argo CD lists, found through the pod's labels. The built-in labels cover the common operators; [`OWNER_LABELS`](configuration.md#backend) adds others, and [`NON_OWNER_KINDS`](configuration.md#backend) names listed kinds that never own pods. When several Applications share a namespace, a pod found through a label is never given to an Application if another one owns it too, so their costs never add up to more than the namespace. When the live Application list cannot be read (it is not read at all without Argo CD access, where labels do claim), no label gives a pod to an Application until it can be.
- **Bare pods.** A pod with no controller, such as a CI job pod created by GitLab Runner or Airflow's Kubernetes executor, is charged to the only application deployed in its namespace when it carries one of the [`UNOWNED_POD_LABELS`](configuration.md#backend). For example, `project.runner.gitlab.com/name` charges GitLab Runner's job pods to the application that deploys the runner. Nothing is attributed this way until you set a label. With several applications in the namespace, such a pod stays in the namespace's cost: each of them would claim it. Each pod is counted once, under one application.
- **Kubecost** reports pods without a controller. They are matched to their Deployment, Rollout, StatefulSet, DaemonSet or Job by the shape of their name.

Pods that still belong to no application stay in the namespace's cost and show as unmanaged in the namespace view.

#### Volumes

A volume mounted by a pod is part of that pod's cost. A claimed volume that no pod mounts, such as a build cache between two jobs, is charged to the application that lists its PersistentVolumeClaim. When one application is the only one deploying to a namespace, it also owns every other unmounted volume there. With several applications, the unmounted volumes they do not list stay in the namespace's cost, so an application is never charged for another's.

#### Grouping job pods

An application with thousands of short-lived pods, such as CI jobs, lists them grouped instead of one by one. A group is named by the values of [`UNMANAGED_GROUP_LABELS`](configuration.md#backend) the pods carry, so the cost reads per team and project. Grouping is presentation only; it never changes which application a pod is charged to.

## Actual costs

![Actual costs: monthly cost, change since the last sync, rightsizing advice, cost breakdown and resource efficiency](images/actual-costs.webp)

| Figure | Meaning |
|---|---|
| Monthly cost | The application's Kubernetes cost per month, plus its [cloud services estimate](installation.md#optional-cloud-service-costs) when CI pushes one. |
| Month so far | The calendar month (UTC), which is what the cloud bill covers: what the application has cost since the 1st, today included. It comes from the [daily history](#trends), so pods that no longer exist count. Shown once there is history. |
| Month-end estimate | The month at its end, from the same history: the days so far plus the days left at the average daily cost of the last 7 complete days (fewer for a young application, and the detail says so). Trends shows the same figure under the same name. The day an application with an always-on workload (Deployment, StatefulSet, DaemonSet, Rollout) was created covers only the hours it ran, so it is not counted as a whole day: until the application has its first whole day, the projection extrapolates the cost recorded so far from the hours it covers, spread over at least six, and is marked as an estimate. An application with only Jobs, CronJobs or ephemeral pods has no such start, so its first day counts as a whole one; an hourly CronJob created in the afternoon is therefore projected too low for a few days. |
| Since last sync | The change in Kubernetes cost from the measurement at the previous sync. Empty for a measurement at install, which has no sync to compare with. |
| Idle spend | The part of the monthly CPU and memory cost paid for requested capacity the pods did not use: per pod, `cost x (request - usage) / request`, and nothing for a pod using at least its request. |
| Pricing | Whether OpenCost prices resources with your cloud provider's prices (Real) or public list prices (Estimated). Unknown when the service cannot ask OpenCost. |

**Resource efficiency** compares the average and peak CPU and memory use with the requests. Average use below 50% of the request is over-provisioned, 50% to 80% moderate, 80% to 100% healthy, and above 100% is shown as above request. When peak use is above the request, pods may be throttled.

**Cost breakdown** splits the monthly cost into CPU, memory, storage, network, cloud services, load balancer and GPU. Only resources with a cost are shown. Shared costs and the carbon footprint are listed below it and are not part of the total.

**What changed** explains the change since the previous sync per workload. It lists up to five changes of at least $1 a month or 2% of the cost. "Not tied to a pod" covers unmounted volumes and other costs OpenCost does not assign to a pod.

A **CPU request suggestion** appears when pods use less than half of their CPU request over a full day of data. It suggests a request 25% above the higher of average and peak use, rounded up to 50m, when that saves at least $1 a month. Where a Vertical Pod Autoscaler gives advice (see [Resources](#resources)), its advice is shown instead.

**Cost warning** appears when the monthly Kubernetes cost is more than 30% above the average of the earlier measurements, up to 30 of them, and becomes a **Cost alert** above 100%. It needs at least 3 earlier measurements and flags increases only.

**Budget** compares the monthly cost, including the cloud services estimate, with a monthly budget you set on the application. The cost is a projected month, not what has been spent so far. The row turns amber above 75% of the budget and red above 90%, and a banner appears once the cost is over it.

To set a budget, add the `cost-intelligence.octopus.com/monthly-budget` annotation to the Application, in its manifest or with `kubectl annotate`. The value is a positive number of dollars per month with at most two decimals, such as `500` or `1250.50`. Anything else, such as `500 USD` or `1,000`, shows a note in place of the gauge.

An application without the annotation shows no budget, and neither does a measurement that covers the whole namespace, because that is not the application's own cost.

## Resources

![Resources: cost per controller and Vertical Pod Autoscaler rightsizing suggestions](images/resources.webp)

The monthly cost per workload, with its CPU, memory, total and share of the total. The total also counts the costs that have no column of their own, such as storage and network. Each workload expands to its pods.

**Rightsizing** shows when a workload has a Vertical Pod Autoscaler ([setup](installation.md#optional-rightsizing)). Only a VPA in `Off` mode gives advice; one in any other mode sets requests itself and is shown as managed. A recommendation counts once the VPA has about a day of history; before that the workload shows "Not enough data yet". Suggestions are per container and priced with OpenCost's figures. They cover requests only, never limits.

**Orphaned pods**, listed when there are any, are pods that report no CPU or memory use, such as evicted pods, pods stuck in `Pending`, or finished Jobs still holding volumes or load balancers.

## Trends

![Trends: daily cost for this month with a month-end estimate](images/trends.webp)

Daily cost, queried from OpenCost for each day whether or not the application synced. The service stores each finished day, so the history outlives OpenCost's own retention, for 400 days by default ([`costIntelligence.dailyHistoryDays`](configuration.md#backend); `0` turns recording off). Today is still being measured, so it is left out of the averages and the run rate.

Ranges run from 30 days to a year, this month or last month, or a custom range of up to 365 days. Ranges up to 92 days show daily cost, up to 200 days weekly, and longer ones monthly.

**Month-end estimate** is the figure of the same name on Actual costs: what the month has cost so far plus the rest of the month at the daily run rate, drawn as a dashed line. The daily series and the estimate are fetched separately, so for a moment after a refresh the chart can sit a day behind the figure. It shows when the range includes today and the application has history for the month. On a namespace shared with other applications, where the history covers the whole namespace, it is left out, as on Actual costs. A monthly range is titled Cost by month.

A day with no cost means OpenCost reported nothing for it: the application's pods were not running, or OpenCost no longer had that day when it was first recorded.

Kubecost keeps hourly data for a few days, then one entry per day, then one per month. An entry covering more than a day is skipped and not stored as one day's cost, so the recorded history reaches back as far as Kubecost keeps daily data.

**Month so far** and **Month-end estimate** (on Actual costs and Trends) are the calendar month in UTC. What it has cost so far is the sum of the recorded days from the 1st, today included. The month is projected as the days so far, plus today and the days left at the average daily cost of the last 7 complete days. A day with no cost counts as zero in that average, so a job that ran once in the week is a seventh of a day's cost, and it starts no earlier than the application's first recorded day. An application with no history shows neither figure. The status panel gives both in one line: the month so far and the estimate at month end.

<!-- The plugin links to this heading. Do not rename or move it without a redirect. -->
## Applications on another cluster

OpenCost measures only the cluster it runs in, so an application that Argo CD deploys to another cluster has no costs. Its tab says "Deploys to another cluster" instead. Measuring it needs OpenCost and Cost Intelligence in that cluster.

The cluster is matched by name: an application is on this cluster only when its destination server is `https://kubernetes.default.svc` or empty and its destination name is `in-cluster` or empty. One that targets this cluster by its API server URL, or by a renamed in-cluster entry, is treated as being on another cluster. See [Limits and requirements](limits-and-requirements.md#only-this-cluster-is-measured).
