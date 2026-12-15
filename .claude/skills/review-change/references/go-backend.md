# Go backend checklist (cmd/, pkg/)

Read the file at HEAD before reporting on it. Paths and rules verified against CLAUDE.md and the code.

## Cost correctness (this project's core invariants)
- **Monthly projection.** OpenCost is queried with a 24h window and projected with `monthlyFactor` / `measuredPeriod` (`pkg/opencost/client.go`). Any new `* 30`, `* 24 * 30`, `730` or similar constant applied to an OpenCost cost is a bug: a namespace younger than a day needs a bigger factor.
- **Scope mixing.** A `CostActual`'s own columns are namespace scope; `app_json` / `CostActual.App` is application scope. Flag any sum, ratio, diff or comparison across the two (`comparableHistory` exists for this). Summing records across apps in one namespace double-counts: use `ListNamespaces`.
- **Application identity** is `application_namespace` + name (`models.AppRef`). Any new query, map key, `GROUP BY`, metric label or cache key that uses the name alone merges `team-a:web` and `team-b:web`.
- **Daily history.** Days are stored with their scope and never served in another. `DAILY_HISTORY_DAYS=0` turns it off; new code must tolerate that. Retention and the `cost_daily_progress` row must stay consistent.
- **Rightsizing.** Only a VPA in `Off` mode is advice. Requests only, never limits. Current requests come from OpenCost per-container allocations, not manifests. No VPA API, no permission, no in-cluster config means `available: false`, not an error.
- **Exporter metrics** export measured cost per hour, partitioned by `resource`, no total. Never export projections, derived values or old values. `namespace`/`name` labels are the Application's.

## Authorization (`pkg/server/auth.go`, `api.go` setupRoutes)
- Route groups by scope: caller-only (`requireCaller`), cluster-wide (`requireClusterScope`), app-scoped under `/{appName}` (`requireApp`). A new route in the wrong group is a finding. A new route outside every group is a blocker.
- App-scoped handlers are mounted with `appScoped(...)` and look data up by the `models.AppRef` from the request context. `chi.URLParam(r, "appName")` or any namespace taken from query/body/path on an app route lets a viewer of one app read another.
- Never read or log-and-trust `Argocd-Username` / `Argocd-User-Groups`.
- `/on-sync` is not proxied: bearer `WEBHOOK_SECRET`, constant-time compare, fails closed when the secret is empty. Changes here need a test for missing, wrong and right token.
- Anything that reaches the service without passing the proxy (a new listener, a new port, `/metrics`) must be on its own port with a NetworkPolicy rule, never on the API port.
- Input from the webhook body (`SyncNotification`, `resources`) is attacker-influenced by anyone holding the secret: validate namespaces (`pkg/validation`), bound sizes, no string-built SQL.

## Storage (`pkg/storage`)
- Depend on `storage.CostStorage`, never the PostgreSQL type. A missing record is `storage.ErrNotFound`, not a generic error.
- Writes are idempotent: `ON CONFLICT (id) DO UPDATE`. A replayed webhook or a second history-recorder replica must not duplicate or corrupt rows.
- All SQL parameterised. A new `fmt.Sprintf` into a query is a finding.
- Schema change is a numbered up **and** down migration pair in `pkg/storage/migrations/`, next number in sequence, down actually reverses up. New hot-path filters need an index (`006_index_deployment_namespace` is the precedent).
- New method on the interface also needs `storage.Instrumented` to wrap it, and the fakes in tests to implement it.

## Concurrency, lifecycle, resources
- The sync hook runs a background goroutine after returning 202: it needs a context that outlives the request but is cancelled at shutdown, a bounded wait (not an unbounded `time.Sleep` per request), and a limit on concurrent runs. A burst of webhooks must not mean unbounded goroutines or OpenCost calls.
- Exporter is a singleton (1 replica, `Recreate`); the history recorder may run on several replicas at once. Code in either must hold under that assumption.
- HTTP clients to OpenCost and the Kubernetes API set a timeout and use `NewRequestWithContext`; response bodies are closed and size-limited.
- Maps shared across goroutines are guarded; iterating while another goroutine writes is a fatal error, not a race warning.

## Errors, logging, telemetry
- Wrapped errors (`%w`), `errors.Is/As`, stdlib `errors`. No swallowed errors on the write path.
- No secrets, tokens, DSNs or full webhook bodies in logs. The existing `/on-sync` refusal log prints the remote address only; keep it that way.
- New external call (OpenCost, DB, Kubernetes) is observed through `pkg/telemetry`, and telemetry stays nil-safe (`var m *Metrics` must not panic).
- New metric names/labels follow `docs/metrics.md`; high-cardinality labels (pod name, user) are findings.

## Conventions the linter does not catch
- Imports: `github.com/golang-jwt/jwt/v5`, `dario.cat/mergo`, stdlib `errors`. Kubernetes aliases `appsv1`, `corev1`, `rbacv1`, `apierrors`, `metav1`, `stderrors` are enforced by `importas`.
- `vendor/` is **not** tracked; a diff that adds it, or a `go.mod` change with no `go.sum` change, is wrong.
- Minimum Go version is `go.mod`'s `go 1.25.0` and the Dockerfile's `golang:1.25`; they move together.
- `unparam` is off in tests only. Long parameter lists in production code get a struct.

## Go design and anti-patterns (only what `.golangci.yaml` does not enforce)

Read the repo's `.golangci.yaml` once per review (`enable`, `disabled-checks`, `govet.disable`) and drop any item below that it enforces. Never flag what `errcheck`, `errorlint`, `govet`, `staticcheck`, `revive`, `noctx`, `unparam`, `modernize` or `gocritic` already catch. Typical gaps worth checking: `gocritic deferInLoop`, `govet shadow`, `hugeParam` and `rangeValCopy` when disabled.

- **`defer` in a loop** holds every resource until the function returns (scan loops over rows, files, HTTP responses). Fix: move the body into a function.
- **Shadowed `err` or `ctx`** from `:=` in an inner scope so the outer one is never set. Report only when the outer value is then read or returned.
- **Boolean or mode flag parameters** and options structs that gain one bool per feature. Fix: named options struct or two functions.
- **`context.Context` stored in a struct** that outlives the call. Fix: pass it per call. The background goroutine after the 202 is the one place a long-lived context is correct; check where it is cancelled.
- **Swallowed errors that `errcheck` allows**: `_ = rows.Close()` on a write path, `if err != nil { log; continue }` that turns a failed row into silent partial cost data, `recover()` that drops the panic value.
- **Errors for control flow**: string matching on `err.Error()`, a sentinel compared with `==` across a wrap boundary.
- **Nil map writes and shared slices**: returning an internal map or slice the caller may mutate, appending to a slice whose backing array a caller still holds.
- **Constructors returning an interface**, or an interface defined next to its only implementation. Accept interfaces, return structs. A new interface only to enable one fake is a finding.
- **Package-level mutable state** written after init. Fix: put it on the struct, or guard it and name the owner.
- **Goroutine with no owner**: no `errgroup`, `WaitGroup` or `ctx.Done()` path, so errors and panics vanish. Fix: `errgroup.WithContext`.
- **Hand-rolled retry, backoff, polling or cache** where a helper is already in the tree or a direct dependency already does it. Grep before accepting a new one.
- **Re-implemented dependency code**: the diff hand-writes something a direct `go.mod` dependency already provides at the pinned version (a Prometheus API client or response decoder, a retry loop, an HTTP client for an API that has a Go client). Signals: a new struct whose JSON tags mirror a documented response, `http.NewRequest` built by hand against a standard endpoint, or new code that receives a library type and takes its fields apart instead of calling its methods. Check: list direct deps (`git show <head_sha>:go.mod | grep -v '// indirect'`), open the candidate at the pinned version (`go list -m -f '{{.Dir}}' <module>@<version>`) and grep it for the protocol's terms. Cite the library function by name and version. Rank 🟡, then run rule 8 against the library: a divergence the hand copy introduces is ranked as its own correctness finding.
- **Premature abstraction**: a wrapper, option struct or registry with one caller and no second use in the diff. Ask who the second user is.
- **Two implementations of one rule**: a summary, error, exporter or API path that re-derives something another path already computes (the monthly projection outside `monthlyFactor`/`measuredPeriod`, scope filtering outside `comparableHistory`, namespace roll-ups outside `ListNamespaces`, app identity built by hand instead of `models.AppRef`) with its own logic. They drift, often in the same PR: a dead branch because the original already handles the case, or a figure that differs from the one the other page shows. Fix: one function owns the rule and returns what both callers need. Check by listing every input the original reads and every input the copy reads; any difference is a finding.
- **Copy-paste blocks**: two or more blocks of about 10+ lines that differ only in an argument or a guard (handler bodies per scope, near-identical SQL per filter). Diff them against each other (`diff <(sed -n a,bp f) <(sed -n c,dp f)`) and name the parameter that would merge them. A bot having flagged it first does not demote it to a nit.
- **Re-implemented in-tree helpers**: before accepting a hand-written check or calculation, grep `pkg/` for one that already does it and cite it by `file:line`.
- **Guard on one caller only** (SKILL.md rule 10): a new validation, clamp, auth check or fallback added at one entry point while a sibling entry point reaches the same code another way (one API route but not its sibling, the webhook handler but not the backfill or exporter path, the Helm chart but not `deploy/`). Fix: put the guard where the value is built or consumed (the middleware, the constructor, the env reader), not at one caller. Rank it in Correctness, or Security for an auth check, at the severity of what the unguarded caller does.
- **Logic only reachable through timers**: new pure logic (cost arithmetic, scope resolution) placed inside the post-202 goroutine, the exporter refresh loop or a polling path, so its test needs real sleeps or timeouts. Fix: extract the pure part and test it directly; count the seconds the test adds.
- **Long functions and deep nesting** the diff made worse (over about 80 lines or 4 levels, counted with a tool). Name the extraction, never just "too long".
- **Mixed concerns in one function** (parsing, authorization, I/O and response shaping together, so none can be tested alone). Name the seam; the scope-resolution and cost-arithmetic code should be pure functions.
- **Kubernetes manifest parsing & absent-vs-zero semantics**:
  - Filter `kind`/`metadata` before decoding workload-specific `spec` fields from heterogeneous manifest streams (CRDs can have non-integer `spec.replicas`).
  - Decode resource quantities with `resource.Quantity`, never `map[string]string` (valid K8s JSON allows numeric values such as `cpu: 1`).
  - Apply Kubernetes admission defaulting when reading raw rendered manifests: an omitted CPU/memory request defaults to its limit, while an explicit `0` request is preserved.
  - Normalize omitted namespaces to the application's destination namespace on *both* sides before any key-based matching or deduplication (HPA `scaleTargetRef`, workload pairing, duplicate checks).
  - Never conflate "unknown/absent (`nil`)" with `$0` (e.g., missing `CurrentMonthly` baseline), and never render "no change expected" when the list is empty because every item failed.

Patterns and their usual misuse: **functional options** fit a public constructor with several optional settings (misuse: one construction site); **strategy via a small interface or function type** fits behaviour chosen at construction (misuse: a type-string `switch` repeated in several functions); **middleware and decorators** fit cross-cutting behaviour (check ordering, because order is behaviour: auth before handler, logging before limiter); **composition over embedding** (embedding exports the whole method set, prefer a named field); a `New...` that accepts a nil dependency and fails later should fail in the constructor.
