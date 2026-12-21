# External contracts (L8)

Load this whenever the diff reads from or writes to a system this repo does not own: the GitHub
REST API or the Actions runner, Argo CD (its API or its Application objects), Kubernetes objects
(rendered manifests, the API), Argo Rollouts, OpenCost or Prometheus. Most of what Copilot found on
#163 and #166 was a fact about one of these systems that the code got wrong while its own tests,
written with the same assumption, passed.

How to use it: L8 in SKILL.md asks for the inventory. For each system the diff touches, list every
fact the new code relies on, find it below or open the upstream source or docs, and write down the
input that breaks it. Entries tagged with a PR number come from a finding confirmed on that PR.
Untagged entries were written from the upstream docs as known on 2026-12-07 and were not
re-checked then. Re-check any entry with a tool before it carries a finding, and name any new fact a
review or a bot finds in the report, so the maintainers can add it here in a separate change.

## GitHub Actions runner
- A Docker container Action (`runs.using: docker`, `image: Dockerfile.x`) is built with the
  Dockerfile's own directory as the build context. A Dockerfile in a subdirectory cannot `COPY`
  `go.mod`, `cmd/` or `pkg/` from the root (#166).
- On `pull_request` events from forks, repository secrets are empty strings. Any fork check must
  run before any "required input" check, with a test that sets the secret env vars empty (#166).
- `action.yml` `required: true` is not enforced by the runner for Docker actions; the value just
  arrives empty. Validate in code, after the fork check.
- `${{ github.event.* }}` or `${{ inputs.* }}` interpolated into `run:` is script injection. A
  Docker action gets inputs as `INPUT_*` env vars, which is safe.

## GitHub REST API
- `pull_request.base.sha` is the target branch's tip when the event fired, not the merge base. Use
  the compare API's `merge_base_commit`, or the PR's changed files will not match the base you
  render (#166).
- `pulls/{n}/files` gives a rename as `filename` (new) plus `previous_filename` (old); match both.
  It pages at 100 and stops at 3000 files: a larger PR is incomplete and must say so.
- A comment body is at most 65,536 characters. Compute the largest body the code can build from
  the request maxima (workloads × longest row + fixed text) and compare (#166).
- A comment is found by its author and a hidden marker together; a marker alone can be quoted by
  anyone in the thread (#166). The author is not knowable from the token alone:
  - `GITHUB_TOKEN` posts as `github-actions[bot]`, and `GET /user` returns 403;
  - a GitHub App installation token posts as `<app-slug>[bot]`, and `GET /user` also returns 403;
  - a personal token posts as that user, and `GET /user` returns them.
  So "403 means `github-actions[bot]`" is wrong for App tokens (#166 round 2, after the first
  fix enshrined it). The way out is an explicit input, or `GET /app` with the App's JWT, or
  matching on `performed_via_github_app`.
- Secondary rate limits apply to comment writes; one Action run should write one comment.

## Argo CD
- An Application has `spec.source` or `spec.sources` (multi-source). `argocd app manifests
  --revision` and the API's `revision` override only a single source. A multi-source app needs
  `revisions` with `sourcePositions`, or must be reported as not estimated. Rendering it with
  `revision` silently renders the configured revisions (#166 round 2).
- Apps in any namespace: an Application is `<namespace>/<name>`, and the CLI and API take the
  namespace separately (`--app-namespace`, `appNamespace`).
- `status.resources` lists what Argo CD manages now. It lags a hard refresh and is empty before
  the first sync; an empty list is not proof of "no workloads" without knowing which of the two.
- A destination is `server` or `name`; the in-cluster one is `https://kubernetes.default.svc` or
  `in-cluster`. Never compare only one of the two fields.
- The extension proxy forwards `Argocd-Application-Name` as `<namespace>:<name>`.

## Kubernetes objects (rendered manifests)
- Rendered manifests are not defaulted: no admission controller has run. A container with only a
  limit gets that limit as its request when it is admitted; read limits and use them where the
  request is absent, keeping an explicit zero request (#166).
- A quantity can be a JSON string (`"500m"`) or a number (`1`, `0.5`). Decode with
  `resource.Quantity`, never `map[string]string` (#166).
- Filter by `apiVersion`/`kind` before decoding `spec`: custom resources reuse field names with
  other shapes (a Flux Kustomization's list-valued `spec.replicas`), and one bad decode must not
  drop the whole application (#166).
- A namespaced object without `metadata.namespace` takes the Application's destination namespace.
  Every key built from (kind, namespace, name) normalises that the same way on both sides of a
  match: workload to HPA, base to head, request to measurement (#163, #166).
- `initContainers` with `restartPolicy: Always` are native sidecars that run for the pod's whole
  life and count towards its cost; ordinary init containers do not (#166 round 2).
- Pod spec location by kind: `spec.template` (Deployment, StatefulSet, DaemonSet, ReplicaSet,
  Job), `spec.jobTemplate.spec.template` (CronJob). `spec.replicas` absent means 1, except for a
  DaemonSet, which has none.
- An HPA targets `scaleTargetRef` by `apiVersion` + `kind` + `name` in its own namespace.

## Argo Rollouts
- A Rollout has its pod template in `spec.template`, or points at a Deployment through
  `spec.workloadRef` and has no template of its own; pricing it as zero containers is wrong
  (#166 round 2).
- Its pods' controller is a ReplicaSet `<rollout>-<hash>` (see `rolloutReplicaSet` in
  `pkg/models/resources.go`).

## OpenCost
- `/allocation` with `aggregate=pod,container`: each allocation's `start` and `end` are when that
  pod ran, clamped to the query window; `window` is the query window (`applyPodResults` in
  `pkg/costmodel/allocation_helpers.go`, checked 2026-12-04).
- Costs are rounded per allocation: a small pod can show core-hours with a cost of 0. Costs can be
  negative after adjustments. Neither is a rate.
- `__idle__`, `__unallocated__` and similar keys are not namespaces (`isVirtualAllocation`).
- With no `filter`, `aggregate=namespace` returns every namespace. The mock OpenCost must do the
  same (fixed on #163).
