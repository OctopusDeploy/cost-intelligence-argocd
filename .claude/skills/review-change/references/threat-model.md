# argocd-cost-intelligence threat model (sensitive-surface reviews)

Load this whenever Step 1b reports a sensitive surface. The actor list is what the
"Trigger and input owners" check and the Step 2c discovery pass go through: for every
input the change reads, name the actors who control it, at the moment the code runs.

Facts below were checked against `eb24e55` on 2026-10-17. Re-check one with a tool
before it carries a finding.

## Actors, least trusted first

1. **Direct network caller.** Anyone who reaches the API port without going through
   Argo CD's extension proxy can set `Argocd-Application-Name` to any value, and
   authorization rests on that header alone (`pkg/server/auth.go`). The Helm chart's
   NetworkPolicy restricts ingress to the port. `deploy/` ships no NetworkPolicy, and
   `helm/templates/ingress.yaml` can expose the service when `ingress.enabled` is set.
2. **Webhook caller** holding `WEBHOOK_SECRET`: Argo CD Notifications, or anyone the
   secret leaked to. Controls the whole `SyncNotification` body on `/on-sync`,
   including namespaces and the resource list.
3. **Viewer of one Application.** Passes the proxy with that app's header. Wants
   another app's costs, a namespace roll-up, or cluster-scope data.
4. **Viewer of the gate Application** (`CLUSTER_SCOPE_APP`). Sees every cluster-wide
   route (namespaces, chargeback, overhead).
5. **Workload owner** in any namespace OpenCost sees. Controls pod names, labels,
   annotations and resource requests. These flow into cost records, chargeback label
   keys and values, orphaned-pod lists, metric labels and UI text.
6. **Application owner.** Controls the app name, namespace, labels and annotations
   stored with cost records and shown in the UI.
7. **Data sources:** OpenCost, Prometheus, cloud pricing, and anyone who can tamper
   with them in the cluster. Their responses are inputs to the cost math.
8. **Operator.** Helm values, env vars, Secrets, images. Trusted.

A lower-numbered actor reaching something a higher-numbered one owns is the finding.

## Assets

- **Other teams' cost data:** per-app and per-namespace figures, chargeback.
  Business-confidential; the whole authorization model exists to keep actor 3 inside
  one app.
- **The database:** `DB_PASSWORD`, plus every stored record. `DB_SSL_MODE` defaults
  to `disable`.
- **`WEBHOOK_SECRET`:** whoever holds it is actor 2.
- **The service account:** a ClusterRole with `get`/`list` on namespaces, pods,
  applications and VPAs cluster-wide. Pod specs include inline env values.
- **The Argo CD UI session:** the plugin bundle runs inside the Argo CD UI origin, so
  script injected through rendered text runs with the viewer's Argo CD session.

## Sensitive surfaces and their mandatory questions

For every surface Step 1b reports, answer every question in the report's
"Sensitive surfaces" block, with `file:line` or a tool result as evidence. `n/a`
needs a reason. A surface is not done when one finding has been found.

### C1 Authorization and scope
Paths: `pkg/server/auth.go`, `pkg/server/api.go`, any handler in `pkg/server/`.
- Which route group does each new or changed route sit in (`requireCaller`,
  `requireClusterScope`, `requireApp` with `appScoped`)? Cite `setupRoutes`.
- Can actor 3 change a path, query, body or header value to get another app's,
  namespace's or cluster's data? Name every request field the handler reads.
- What does a refused caller get: 403, 404, an empty list, or the data? Does an empty
  result reveal that something exists?
- Do sibling routes that serve the same data (app route and namespace route, API and
  exporter, API and UI-computed figure) apply the same scope (rule 10)?

### C2 Webhook
Paths: `pkg/hook/**`, the `/on-sync` handler, `pkg/validation/**`.
- Is the token check unchanged: constant-time, fails closed on an empty secret?
- Which body fields does the new code trust, and are they validated and bounded
  before they reach storage, OpenCost queries or logs?
- Can a replayed or forged body overwrite another app's records (idempotency key,
  `ON CONFLICT`)?

### C3 Storage and SQL
Paths: `pkg/storage/**`, migrations.
- Is every query parameterised, including new filters and sort keys?
- Can a value from actors 2, 5 or 6 reach a query, an identifier or a migration?
- Can one app's write change or delete another app's rows?

### C4 Network exposure
Paths: `cmd/main.go`, new listeners or ports, `helm/templates/network-policy.yaml`,
`helm/templates/ingress.yaml`, `deploy/**`, Service manifests.
- Which port does the new code listen on, and which actor can reach it in both the
  Helm and `deploy/` installs?
- Does anything new let actor 1 reach a route that trusts the proxy header?

### C5 Credentials and Secrets
Paths: `pkg/config/**`, `helm/templates/secrets.yaml`, `deploy/secrets.yaml`,
`pkg/cloudcost/**`, `pkg/opencost/**`.
- Which secret does the new code read, and can its value reach a log, error,
  response, metric label or URL?
- Do the Helm chart and `deploy/` keep the secret in a Secret, never inline in env or
  values?

### C6 Kubernetes RBAC
Paths: `helm/templates/rbac.yaml`, `deploy/rbac.yaml`, `helm/templates/serviceaccount.yaml`.
- Is any new verb or resource the minimum the code uses? Grep the client calls.
- Does a new read (pods, secrets, configmaps) put data that actors 3 to 6 should not
  see within reach of an API route?

### C7 UI plugin trust
Paths: `ui/src/**`.
- Where does each rendered string come from, and which actor controls it (5 and 6 in
  particular)? Is any of it rendered as HTML (`dangerouslySetInnerHTML`, `href` built
  from data, inline style from data)?
- Does the plugin send requests anywhere other than the extension proxy, or attach
  headers the proxy would not?

### C8 Outbound calls and data sources
Paths: `pkg/opencost/**`, `pkg/cloudcost/**`, Prometheus clients, `pkg/exporter/**`.
- Who chooses the destination URL and the query text? Can actors 2, 5 or 6 influence
  them?
- What does the code do with a hostile or absurd response from actor 7 (negative
  cost, huge arrays, NaN): clamp, reject, or store and show it?

### C9 CI Action and public output
Paths: `action.yml`, `Dockerfile*`, `cmd/<binary>/main.go`, `pkg/prcost/**`. Actors here are not
the ones above: the Action runs in someone's repository on their pull requests.
- **P1 PR author, a fork included.** Controls the manifests at head, file names and paths, the
  PR title and body. On a fork, the workflow's secrets are empty.
- **P2 Anyone who can comment on the PR.** Can quote or copy the Action's comment, marker
  included.
- **P3 The workflow author.** Chooses the token types (`GITHUB_TOKEN`, a GitHub App, a personal
  token) and the Argo CD token. Trusted, but picks among types the code must all handle.
Questions:
- Which token reaches which host, and can a value from P1 change the host, the path or the query
  (an app name, a path, a revision)? Is any token or Argo CD response echoed into the comment or
  the log?
- What does a fork PR get: skipped before any secret is required, with a test where the secrets
  are empty?
- Can P2 make the Action edit or delete a comment it did not write, or post a new one each run?
  Ownership is author and marker together, for every token type P3 may use.
- Can text from P1 (names, paths, labels) break the comment's Markdown, ping people (`@name`),
  or inject links? Escape it.
- What does the comment state when a step failed or was partial: is any missing figure shown as
  zero, "no change" or "within budget"?
