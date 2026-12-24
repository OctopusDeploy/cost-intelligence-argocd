# Cost of a pull request

A GitHub Action in this repository estimates what a pull request to your GitOps repository will change in the monthly cost of the Argo CD Applications it touches, and posts the estimate as a comment on the pull request. Reviewers see the change in cost before they merge it, next to the change itself.

It works with the Cost Intelligence service you already run: the service prices the change at what OpenCost charged on your cluster over the last day, the same way it measures the Cost Intelligence tab ([How costs are measured](how-costs-are-measured.md)).

## What it does

On every push to a pull request, the Action:

1. lists the files the pull request changes and finds the Applications whose paths they touch, from the `apps` input;
2. asks Argo CD to render each of those Applications at the pull request's merge base and at its head commit;
3. sends the workloads of both renders to the Cost Intelligence service, through Argo CD's extension proxy, which prices the difference in CPU and memory requests and replicas;
4. posts one comment on the pull request with the result, or updates the comment it posted before.

The comment shows, for each Application with a changed workload, its monthly cost now, its cost after the pull request, the change, and how it compares with the Application's [monthly budget](#budgets). A folded section lists the change per workload. A run whose commit is no longer the pull request's head posts nothing. The head is checked just before the comment is posted, so a push in between can still let an older run replace a newer estimate; the [concurrency group](#add-the-workflow) in the workflow cancels the older run.

What it never does:

- It never fails the check because of cost. A pull request over budget gets an alert in the comment; the step still succeeds. To act on the cost, read the [outputs](#outputs) in a later step. By default it does not fail because of how much of the change could be priced either; `fail-on` makes it do so ([Fail when the estimate is incomplete](#fail-when-the-estimate-is-incomplete)).
- It stores nothing. Neither the Action nor the service records the estimate; the Cost Intelligence tab is unchanged until the pull request is merged and Argo CD syncs it.
- It never reads live state from the cluster to build the change. Both sides of the comparison come from the manifests Argo CD renders from Git.

Unless [`fail-on`](#fail-when-the-estimate-is-incomplete) is set, the step fails only when the Action cannot run at all: a required input is missing, `apps`, `figures`, `fail-on` or `insecure` is not valid, the workflow event is not a pull request, a GitHub API call fails, or the pull request changes more files than GitHub lists (3,000). A problem with one Application, such as a manifest Argo CD cannot render, is reported in the comment instead (see [Applications that are not estimated](#applications-that-are-not-estimated)).

## Before you start

- The Cost Intelligence service is installed and its extension is registered in Argo CD ([Installation](installation.md)). The Action calls the same `cost-intel` extension the UI uses.
- The GitHub runner can reach the Argo CD API. If Argo CD is not reachable from the internet, use a self-hosted runner in your network.
- The runner runs Linux: the Action runs in a Docker container.
- An Argo CD token for the Action, stored as a GitHub secret ([Create the Argo CD token](#create-the-argo-cd-token)).

An Application's "now" figure is its last measured cost. Until Cost Intelligence has measured it, or while its record covers its whole namespace, the comment shows the change without a "now" or "after" figure and checks no budget.

## Create the Argo CD token

The Action makes three calls to Argo CD, each with the token:

| Call | Argo CD permission |
|---|---|
| Read the Application (project, destination namespace, sources, budget annotation) | `applications, get` |
| Render its manifests at a revision | `applications, get` |
| Price the change through the extension proxy | `applications, get` and `extensions, invoke, cost-intel` |

`applications, get` is enough to render manifests at any revision; the token needs no `sync` or `override` permission.

### A local account (recommended)

Create a local account that can use API tokens but cannot log in. In `argocd-cm`:

```yaml
data:
  accounts.pr-cost: apiKey
```

Give it the two permissions in a policy key of your own in `argocd-rbac-cm`, as for any role ([Grant access in Argo CD](installation.md#grant-access-in-argo-cd)). Replace `<project>` with the Argo CD project of the Applications the Action estimates, or add one `applications` line per project:

```bash
kubectl patch configmap argocd-rbac-cm -n argocd --type merge -p '{"data":{"policy.cost-intel-pr-cost.csv":"p, pr-cost, applications, get, <project>/*, allow\np, pr-cost, extensions, invoke, cost-intel, allow\n"}}'
```

`<project>/*` matches every Application of the project, in whichever namespace it lives. Do not add these lines to `policy.cost-intel.csv`: the post-install hook rewrites that key on every upgrade.

Then, logged in to the `argocd` CLI as an administrator, generate the token:

```bash
argocd account generate-token --account pr-cost --expires-in 2160h
```

Without `--expires-in`, the token never expires. Store the token as a repository or organization secret, for example `ARGOCD_TOKEN`. Rotate it by generating a new one and revoking the old one with `argocd account delete-token --account pr-cost <token-id>`.

### A project role

A token of an Argo CD project role works too, with one more line. A project role can hold `applications, get` for its own project, but its own policies accept only rules on the project's Applications and other project resources. Add the extension rule for the role to `argocd-rbac-cm` instead, in a policy key of your own:

```text
p, proj:<project>:<role>, extensions, invoke, cost-intel, allow
```

A project role's token only reaches Applications of its own project, and the Action takes one token. If one repository feeds Applications in several projects, use a local account.

## Add the workflow

Add a workflow to the GitOps repository whose pull requests you want estimated:

```yaml
name: Cost of this pull request

on:
  pull_request:

permissions:
  contents: read
  pull-requests: write

concurrency:
  group: pr-cost-${{ github.event.pull_request.number }}
  cancel-in-progress: true

jobs:
  cost:
    runs-on: ubuntu-latest
    steps:
      - uses: OctopusDeploy/cost-intelligence-argocd@<commit-sha> # <release tag>
        with:
          argocd-url: https://argocd.example.com
          argocd-token: ${{ secrets.ARGOCD_TOKEN }}
          apps: |
            argocd:payments: apps/payments/
            argocd:storefront:
              - apps/storefront/**
              - charts/web/**
```

- Pin the Action to a full commit SHA, with the release tag in a comment. A tag can be moved to another commit; a SHA cannot.
- `pull-requests: write` lets the Action post and update its comment; `contents: read` keeps the token read-only for the rest of the repository.
- The `concurrency` group cancels the run of an older commit when a new one is pushed. The Action already refuses to post for a commit that is no longer the head; the group also stops the older run before it finishes its estimate.
- The Action reads everything it needs through the GitHub and Argo CD APIs, so the job does not check out the repository.

Use the `pull_request` event. Any event without a pull request fails the step. Under `pull_request_target`, pull requests from forks are still [skipped](#pull-requests-that-are-skipped).

### Inputs

| Input | Default | Meaning |
|---|---|---|
| `argocd-url` | required | Base URL of the Argo CD API server, such as `https://argocd.example.com`. |
| `argocd-token` | required | The Argo CD token ([Create the Argo CD token](#create-the-argo-cd-token)). |
| `apps` | required | Which Applications to estimate and which paths in this repository feed each one ([Map files to Applications](#map-files-to-applications)). |
| `figures` | `full` | `full` shows each Application's cost now, after the pull request and against its budget. `change-only` shows only the change ([Public repositories](#public-repositories)). |
| `github-token` | `${{ github.token }}` | Token used to list the pull request's files and to post the comment. |
| `comment-author` | empty | Login of the account that posts the comment, used to find it again. Set it to `<app-slug>[bot]` when `github-token` is a GitHub App installation token. Empty: the token's own user, or `github-actions[bot]` when the token cannot read its user, as with the default token. |
| `extension-path` | `/extensions/cost-intel` | Path of the Cost Intelligence extension on the Argo CD server. Change it only if you registered the extension under another name. |
| `argocd-namespace` | `argocd` | Namespace for Applications listed in `apps` without one. |
| `fail-on` | `never` | `never` never fails the step because of the estimate. `none` fails it when nothing could be priced. `partial` fails it when any of the change could not be priced ([Fail when the estimate is incomplete](#fail-when-the-estimate-is-incomplete)). |
| `insecure` | `false` | `true` skips TLS certificate verification for Argo CD, for a server with a self-signed certificate. |

### Outputs

| Output | Meaning |
|---|---|
| `estimate-status` | How much of the change was priced: `complete`, `partial`, `none` or `skipped` (the pull request was [skipped](#pull-requests-that-are-skipped)). See [What the status means](#what-the-status-means). |
| `monthly-change` | Total monthly change of the Applications that were priced, in dollars with two decimals, such as `42.50` or `-12.00`. Empty when the status is `none` or `skipped`, so a later step cannot read an unpriced pull request as one that changes nothing. With `partial`, it covers only the part that was priced. |
| `apps-estimated` | Number of Applications with an estimate. With `complete`, those whose change is zero count too; with `partial`, only those with a priced workload; with `none`, `0`. |
| `comment-id` | ID of the comment posted or updated, or `0` when none was. |

#### What the status means

The status describes the change in the pull request, not the Applications that were checked. An Application with no change counts neither for nor against it.

- `complete`: everything that changed was priced, or nothing changed. `monthly-change` is the full change, and `0.00` means no change in cost.
- `partial`: at least one workload was priced and something else was not: an Application that could not be estimated, a workload that is not priced, or a GPU. `monthly-change` covers only the priced part, so `0.00` there is a priced total of zero, not a missing figure.
- `none`: something changed, or an Application could not be estimated, and nothing was priced. `monthly-change` is empty.
- `skipped`: the pull request was not estimated.

A pull request that changes one Application's workloads and leaves another untouched is `complete`. A pull request whose only change is a GPU request, or one that no Application could be estimated for, is `none`, even when other Applications in `apps` have no change.

A pull request that touches none of the paths in `apps` gets no comment and ends with `estimate-status` `complete`, `monthly-change` `0.00` and `comment-id` `0`. If an earlier push to it had touched them, the comment it got is updated to show no change, and `comment-id` is that comment's ID, or `0` if a newer commit was pushed in the meantime.

For example, to require a review label on a pull request that adds more than $100 a month:

```yaml
      - uses: OctopusDeploy/cost-intelligence-argocd@<commit-sha> # <release tag>
        id: cost
        with:
          # ... as above
      - if: steps.cost.outputs.monthly-change != '' && fromJSON(steps.cost.outputs.monthly-change) > 100
        run: echo "::warning::This pull request adds more than \$100 a month"
```

## Map files to Applications

`apps` is a YAML map. Each key is an Application, written `<namespace>:<name>` (the namespace the Application resource lives in, not where it deploys) or `<name>`, which takes `argocd-namespace`. Each value is one path pattern or a list of them, relative to the repository root:

- `*` matches within one path segment, `?` one character, and `**` any number of segments;
- a pattern ending in `/` matches everything under that directory, as `/**` does.

An Application is estimated when at least one changed file matches one of its patterns. A renamed file counts under both its old and its new path. List the paths that feed the Application's manifests: its own directory, and any shared chart or base it uses. An Application listed twice is an error.

## Pull requests that are skipped

GitHub gives no repository secrets to a pull request opened from a fork or to a run Dependabot triggers, so the Action has no Argo CD token there. It skips both, and any pull request Dependabot opened, before it reads its inputs, posts nothing, and ends with `estimate-status` `skipped` and an empty `monthly-change`. The step succeeds.

### Fail when the estimate is incomplete

By default the step succeeds whatever the status, so a wrong token, an Argo CD that cannot be reached or an Application that cannot be rendered all end with a green check and a status of `none`. To make the step fail instead, set `fail-on`:

```yaml
      - uses: OctopusDeploy/cost-intelligence-argocd@<commit-sha> # <release tag>
        with:
          fail-on: none # or: partial
```

- `none` fails the step when `estimate-status` is `none`.
- `partial` fails it when the status is `partial` or `none`.

`partial` also fails when an Application is listed as not estimated for a reason that does not go away, such as one that deploys to another cluster, so with a standing case like that `none` is the safer setting.

The comment and the outputs are written first, so a later step with `if: always()` can still read them. A pull request that is `skipped` never fails, and neither does a run for a commit that is no longer the pull request's head, which posts no comment.

## Applications that are not estimated

An Application that cannot be estimated is listed under "Not estimated" in the comment with a short reason, and the rest of the pull request is still estimated. The estimate is then `partial`, or `none` if no Application was estimated. An Application is not estimated when:

- it deploys to another cluster than the one Cost Intelligence runs in, which the service does not measure ([Limits and requirements](limits-and-requirements.md#only-this-cluster-is-measured));
- it uses `spec.sources`, even with a single source;
- it has an Argo Rollout that uses `spec.workloadRef`;
- Argo CD cannot read it or render its manifests, its manifests cannot be parsed, or the service cannot price the change.

For the last group, the comment gives only the kind of failure; the full error is in the Action's log.

## What a partial estimate leaves out

The Action prices CPU and memory requests and replicas of Deployments, StatefulSets, DaemonSets, ReplicaSets, Argo Rollouts, Jobs and CronJobs. Workloads a HorizontalPodAutoscaler or a KEDA ScaledObject scales are priced at the pods measured, not at the replicas in the manifest. Some changes are not priced. When a pull request makes one of them, `estimate-status` is `partial` if something else in it was priced, and `none`, with an empty `monthly-change`, if nothing was priced (an Application with no change does not count as priced):

- Requests for GPUs and other extended resources, such as `nvidia.com/gpu`. A pull request that changes them gets a note naming the resource.
- Resources set for the whole pod instead of per container. The workload is listed as not priced.
- Workloads with `metadata.generateName` and no `metadata.name`, as Argo CD hook Jobs often have. Such a workload gets a different name every time, so its base and head cannot be matched, and it is listed as not priced.
- Workloads the service cannot price, such as one that deploys to another namespace than its Application's.

In each case, `monthly-change` covers only the workloads that were priced.

## Budgets

Set a monthly budget on an Application with the `cost-intelligence.octopus.com/monthly-budget` annotation, a plain number of dollars such as `500` or `499.99`. It is the same budget the Cost Intelligence tab shows.

The comment compares the Application's cost after the pull request with the budget, and adds an alert above 75% and 90% of it, and once the cost is over. As on the tab, the cost includes the Application's [cloud service estimate](installation.md#optional-cloud-service-costs) when it has one. The budget is checked only when the whole change was priced, the Application has a measured cost of its own to start from (not one for its whole namespace), and the service could read its cloud service estimate; otherwise its budget column is empty.

## Public repositories

On a public repository, anyone can read the comment and the Action's log. With the default `figures: full`, the comment shows each Application's monthly cost and budget. To show only the change, set:

```yaml
        with:
          figures: change-only
```

The comment then leaves out the "now" and "after" figures and the budget amounts. It still shows the change per Application and per workload, and whether each Application is within its budget.

The Action's log holds the full error of any Application that is not estimated. Those errors can include the Argo CD URL, internal addresses or text from the manifests. On a public repository, consider who can read the workflow's logs before you enable the Action.
