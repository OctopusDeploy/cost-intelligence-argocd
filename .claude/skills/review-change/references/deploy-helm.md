# Helm chart, raw manifests, Prometheus rules (helm/, deploy/, test/prometheus/)

The same thing is deployed two ways: the Helm chart (`helm/`) and raw manifests (`deploy/`). A change to one that should exist in the other is the commonest miss. `fetch-diff` prints `helm-vs-deploy=CHECK` when only one side changed; decide whether that is intended.

## Trust boundary (the NetworkPolicy is the security control)
- The headers `Argocd-Application-Name` and friends are trusted **only because** `helm/templates/network-policy.yaml` admits `argocd-server` and `argocd-notifications-controller` and nothing else. Flag any new ingress rule, any rule with `ports` and no `from` (admits every source and lets any pod forge the header), a widened selector, or a new Service/port that bypasses it.
- `/metrics` is on its own port (`METRICS_PORT`, 9102), admitted only from `metrics.allowedFrom`. The API port must never serve metrics.
- It only holds on a CNI that enforces NetworkPolicy (k3d/Flannel do not). A docs claim stronger than that is a finding.
- Secrets: `WEBHOOK_SECRET` is 16+ characters and shared with `argocd-notifications-secret` key `cost-intel-webhook-token`. A default or example value that passes the length check is a finding for production values files. No secret in `values.yaml`, `deploy/secrets.yaml` placeholders must be obviously placeholders, `.gitleaks.toml` allowlists must not grow to cover a real-looking value.

## RBAC (`helm/templates/rbac.yaml`, `deploy/rbac.yaml`)
- Current ClusterRole: `get/list/watch` on `namespaces`, `pods`, and `argoproj.io/applications`; VPA `get/list` only when `costIntelligence.vpa.enabled`. Anything beyond read, any `*`, `secrets`, `configmaps` write, `nodes`, or a verb added without a code path that needs it is a finding. A new Kubernetes call in Go with no matching rule is a bug; the reverse is an over-grant.
- The post-install hook has its own Role/ClusterRole (it patches `argocd-cm`, `argocd-cmd-params-cm`, and `argocd-server`). Hook permissions are the most powerful in the chart: look hard at any widening, and note the hook patches use `|| true`, which hides failure.

## Workload hardening
- `deploy/deployment.yaml` has `runAsNonRoot`, `allowPrivilegeEscalation: false`, `readOnlyRootFilesystem: true`, capabilities dropped. A new container, init container or hook Job in either place without the same is a finding. The Helm deployment template should match.
- The hook injects an init container from `postInstallHook.extensionInitImage` (pinned to a version tag in `helm/values.yaml`); flag any change that makes it an unpinned tag such as `latest`.
- Resource requests/limits, probes (`/health`, `/ready`), `Recreate` for the exporter (1 replica), `maxSurge` and replica count for the API, HPA bounds.

## Values and docs
- A new value is documented in `docs/configuration.md` / `helm/README.md`, set in `values.yaml`, and sensible in `values-minimal.yaml`, `values-production.yaml` and `values-local.yaml`. A renamed or removed value is a breaking change.
- New environment variable: parsed in `pkg/config`, listed in `.env.example`, in `docs/configuration.md#running-without-helm`, wired in **both** the Helm deployment and `deploy/`, with a default that matches the code.
- `helm lint ./helm --set postgres.auth.password=ci-test` and the CI template checks must pass; templates need `{{- if }}` guards for optional features, `quote` on string values, no unquoted values that YAML would coerce.
- Chart version / `appVersion` / image tags move together on a release change.

## Mock OpenCost
- `mock-opencost-server.js` is copied into `deploy/mock-opencost.yaml` by `make sync-mock`, and CI checks they agree. `mock-sync=CHECK` means only one changed.

## Prometheus rules (`helm/files/prometheus-rules.yaml`, `test/prometheus/`)
- Derived values (monthly projection, change since sync, anomaly) are PromQL here, not exported by Go. A rule change has a promtool test case that fails without it.
- Alert `for:` durations, label sets and `honorLabels` assumptions; an expression that divides by a series that can be absent.
