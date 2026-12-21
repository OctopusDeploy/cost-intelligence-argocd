# Metrics checklist (Prometheus, OpenTelemetry)

The service exports metrics with `prometheus/client_golang` (version in `go.mod`) on its own registries (`cmd/main.go`: one in `runAPI`, one in `runExporter`). OpenTelemetry is indirect only: no package imports `go.opentelemetry.io/otel/sdk/metric` (checked 2026-10-09 at e903847; re-check with `grep -rl 'otel/sdk/metric' --include='*.go' .`). Apply OTel guidance to naming and instrument choice, not to wiring.

Sources: Prometheus [naming](https://prometheus.io/docs/practices/naming/) and [instrumentation](https://prometheus.io/docs/practices/instrumentation/) practices. Quote them only after re-reading the page.

Cost-correctness rules for exported values (measured cost per hour, by `resource`, no total, no projections) live in `go-backend.md`; rule files and promtool tests in `deploy-helm.md`. This file covers the metric contract.

## Naming
- Every name starts with `telemetry.Namespace` (the constant in `pkg/telemetry/telemetry.go`; read it there, do not copy a prefix from this file), set through the `Namespace:` opt or `telemetry.Namespace+"_..."` in a `Desc`. A hard-coded prefix string is a finding.
- Base units with a plural suffix (`_seconds`, `_bytes`); timestamps are `_timestamp_seconds`. Money has no Prometheus base unit: cost metrics carry no currency suffix and say "in OpenCost's currency" in `Help`. Keep it that way.
- `_total` only on counters, never on a gauge. `_info` only on a constant-1 join metric (`application_workload_info`).
- No parameter values in a new name (`_24h`, `_5m`). Existing `_hourly_cost` names stay (rule 7); a new rate follows them rather than inventing a second style.
- `Help` text matches what the code computes, including scope and unit.

## Type and instrumentation
- Counter for things that only go up, gauge for a current value, histogram for durations. A gauge that only increments is a counter.
- Application cost series come from the exporter's custom `Collector` (`pkg/exporter/exporter.go`): `Run` refreshes a snapshot into `atomic.Pointer[[]sample]` and `Collect` only reads it. A new series follows that pattern. A `Collect` that calls OpenCost, PostgreSQL or the Kubernetes API, takes a lock held across I/O, or mutates state is a finding.
- For an in-memory value outside the exporter, prefer `prometheus.NewGaugeFunc` read at scrape time over `Set` on every event. OTel calls this an asynchronous instrument.
- Additive vs non-additive: values whose `sum` across replicas is meaningful (requests, errors) come from every API replica; values that are global state (cost, workload info) come only from the single exporter replica. A cost or Application-level series registered in `runAPI` is double-counted per replica and changes as the HPA scales (`docs/metrics.md`, "Why the exporter is a separate Deployment").
- Label values are pre-initialised so series exist at zero from startup (`e.errors.WithLabelValues(stage)` in `exporter.New`, the result loops in `telemetry.NewMetrics`). A new labelled counter without that is a finding: `rate()` and absence alerts break until the first event.
- Telemetry stays nil-safe: every `*telemetry.Metrics` method must work on a nil receiver, because `METRICS_PORT=0` leaves it nil (`cmd/main.go` `runAPI`).
- `MustRegister` of the same collector twice panics: check constructors that run more than once (tests, mode switches).

## Labels and cardinality
- Application identity is `namespace` + `name` together. A label set with `name` alone merges `team-a:web` and `team-b:web`.
- Every new label has a bounded value set; name the bound. Pods are never a label. User, token, URL, error strings and webhook payload fields are findings.
- The cardinality budget is written down in `docs/metrics.md` ("Cardinality": about 8 series per Application plus one per workload and per estimate). A change to series per Application updates that paragraph with a recomputed number.
- The exporter's `namespace` and `name` labels are the Application's, not the scrape target's: it is scraped with `honor_labels: true` (`deploy/exporter.yaml`, `helm/templates/servicemonitor.yaml`). A new exporter label that collides with a target label (`pod`, `instance`, `job`, `service`) needs the same reasoning, and an API-side metric must not rely on `honor_labels`.
- `sum()` or `avg()` over a metric's label dimensions should be meaningful (Prometheus naming guide). Partitions that overlap (`idle` is a subset of `application_hourly_cost` for the same `resource`) belong in separate metrics, as they are today.

## Lifecycle and replicas
- The exporter is one replica with `strategy: Recreate` (`helm/templates/exporter.yaml`, `deploy/exporter.yaml`); its series have a gap of a minute or two on restart, which `ArgoCDCostIntelligenceExporterAbsent` tolerates. A change that adds a second replica, a rolling strategy or a longer first refresh needs that alert and `Ready()` re-checked.
- API replicas restart and scale freely: in-memory windows or gauges there reset per pod, and the docs must say how to aggregate them.
- Background goroutines a metric needs (refresh loops) have an owner and stop on context cancel.

## Docs, compatibility, tests
- Every new metric has a row in `docs/metrics.md` under the right section (Application cost, exporter health, service health), and an entry in `CHANGELOG.md`.
- A rename, type change, removed or renamed label, or changed unit is a breaking change for users' dashboards and alerts: it needs a `CHANGELOG.md` entry and a grep of `helm/files/prometheus-rules.yaml`, `test/prometheus/*_test.yaml` and the example queries in `docs/metrics.md` for the old name.
- Tests pin the exported contract with `testutil.CollectAndCompare` or `GatherAndCompare` (precedents in `pkg/exporter/exporter_test.go` and `pkg/telemetry/telemetry_test.go`). `testutil.ToFloat64` alone does not catch a rename or a dropped label.
- A collector test goes through the scrape path (collect or gather the registry), not only the function that builds the samples.
