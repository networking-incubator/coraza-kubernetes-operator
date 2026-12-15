---
title: "Metrics Design Guidelines"
linkTitle: "Metrics Design Guidelines"
weight: 10
description: "Naming, label and cardinality rules for contributors who add or change operator metrics."
---

These guidelines are for contributors who add or change the operator's own
`coraza_*` metrics. For the metrics that exist today, their labels and their
worst-case series counts, see the
[Metrics Cardinality Reference]({{< relref "../reference/metrics-cardinality" >}}).

Data-plane `coraza_waf_*` metrics are not emitted by the operator. Their names,
labels and cardinality limits are set by the
[driver metrics contract](https://github.com/networking-incubator/coraza-kubernetes-operator/blob/main/docs/driver-metrics-contract.md).

## Where metrics are defined

- `internal/controller/metrics.go`: the Engine, RuleSet, RuleSource and RuleData
  info, condition and count gauges, and the rule validation counters and histograms.
- `internal/xds/metrics.go`: the xDS serving-plane metrics.

The controller-runtime built-ins (`controller_runtime_*`, `workqueue_*` and others)
come from the library, not from this repository.

## Naming conventions

- Prefix every operator metric with `coraza_`. The prefix separates operator
  metrics from the controller-runtime built-ins, and a metric without it is
  dropped for users who keep only `coraza_.*` with `metricRelabelings`
  ([Example 2]({{< relref "../reference/metrics-cardinality#reducing-cardinality-with-metricrelabelings" >}})
  in the reference).
- Gauges with the `_info` suffix follow the [info-metric pattern](#info-metric-pattern)
  (constant value=1, identity labels only); numeric observations are separate gauges.
- Never use the `_total` suffix on gauges: it is reserved for counters by Prometheus
  convention. Every counter name ends in `_total`.
- Use base units and name them in the suffix: durations are seconds, as in
  `coraza_ruleset_validation_duration_seconds`.
- Write metric and label names in `snake_case`.

`TestNewCorazaMetricsGatherAndLint` in `internal/controller/metrics_test.go` runs
promlint (`testutil.GatherAndLint`) over the controller gauges. It reports, among
other problems, a gauge that ends in `_total`, a counter that does not, a metric
without help text, a metric in non-base units and a `camelCase` name. promlint only
checks the metrics the test records and lists, so when you add a controller metric,
record a sample in the test and add the metric name to the list. No test lints the
xDS serving-plane metrics; apply the same rules to them by hand. promlint does not
check label values or cardinality: the rules below cover those.

## Cardinality budget

Budget target: < 5,000 operator-side `coraza_*` series for a 50-engine cluster. The
[worked example]({{< relref "../reference/metrics-cardinality#worked-example-50-engine-cluster" >}})
in the reference shows how the current metrics add up against it.

Every new or changed metric must follow these rules:

1. **Bound every label.** Each label value comes either from the identity of a
   resource (such as `namespace` and `name`, which grow only with the number of
   objects) or from a small fixed set (such as `condition`, `outcome`, `reason`,
   `result`, `cause` or `code`). Anything else falls under
   [What NOT to use as label values](#what-not-to-use-as-label-values).
2. **State the worst case.** Express the worst-case series count per Engine,
   RuleSet, RuleSource, RuleData, namespace or replica, as the reference tables
   do. Count every series the metric exports: for each label combination, a
   histogram exports one series per bucket, `+Inf` included, plus `_sum` and
   `_count`.
3. **Keep the reference current.** Add the metric to its table in the
   [Metrics Cardinality Reference]({{< relref "../reference/metrics-cardinality" >}})
   with its labels and worst-case series, and update the worked example. The new
   total must stay under the budget.
4. **Delete series that no longer describe anything.** Remove an object's series
   when the object is deleted (`ForgetEngine` and the other `Forget*` methods in
   `internal/controller/metrics.go`), and delete a per-namespace count when it
   reaches zero instead of exporting `0` (`setNamespaceTotal`). Otherwise stale
   series accumulate over the operator's lifetime.

## What NOT to use as label values

### Rule IDs on the operator side

The operator never sees per-rule decisions - those live in Envoy after the WAF driver
processes traffic. Adding `rule_id` labels on the operator side would require
data-plane scraping (see
[Data-Plane Metrics]({{< relref "../reference/metrics-cardinality#data-plane-metrics" >}})
in the reference). Rule-level cardinality explodes quickly: CRS alone contains
thousands of rules.

### IP addresses

IP addresses are unbounded cardinality and violate standard Prometheus cardinality
policy. Never use client IPs, source IPs, or any IP-derived value as a label.

### Numeric counts as label values

Use separate gauge metrics rather than encoding counts in label values. For example,
`coraza_ruleset_sources{namespace="...", name="..."}` carrying the numeric count is
correct. A label like `source_count="5"` on a parent metric is not - each distinct
count creates a new time series and the label conveys no structural identity.

### Raw error messages

Use error type or reason codes, never free-form error strings. Free-form strings have
effectively unbounded cardinality (every unique message is a new series) and are
difficult to query reliably.

### Hashes, tokens and configuration content

Never use hashes, nonces, tokens, proxy IDs, rule bodies or RuleData contents as
label values. Hashes and nonces change with every configuration, proxy IDs with
every Gateway pod, and rule bodies and RuleData contents are free-form text, so
their cardinality is unbounded; tokens are credentials.
The xDS serving-plane metrics already follow this rule (see the `Metrics` type in
`internal/xds/metrics.go`).

## No `job` or `instance` labels

**Contract:** operator metrics must not emit `job` or `instance` labels.

The chart's ServiceMonitor sets `honorLabels: true` so that the `namespace` label on
`coraza_*` metrics keeps the namespace of the custom resource a series describes;
give `namespace` that meaning in new metrics too. `honorLabels` also preserves any
`job` or `instance` labels emitted by the operator. Those labels are reserved for
scrape-target identity; if the operator ever emitted them, aggregation would silently
break.

The chart drops `job` and `instance` with a built-in `metricRelabelings` rule, applied
before user-supplied `metrics.serviceMonitor.metricRelabelings`, but that rule exists
only in the chart's ServiceMonitor, so do not rely on it. See
[ServiceMonitor label handling]({{< relref "../reference/metrics-cardinality#servicemonitor-label-handling" >}})
for what users see.

## Info-metric pattern

An info metric describes one object:

- Its name ends in `_info`, it is a gauge and its value is always `1`. Say so in the
  help text, as `coraza_engine_info` does ("Value is always 1.").
- Its labels identify the object: its `namespace` and `name`, plus descriptive
  labels with bounded values taken from its spec. `coraza_engine_info` adds
  `target_name`, `target_type`, `driver_type`, `ruleset_name` and `failure_policy`.
- It has exactly one series per object at any time. When a descriptive label can
  change on a spec update, delete the object's series before setting the new one, as
  `RecordEngine` does with `DeletePartialMatch` on `namespace` and `name`; otherwise
  the old label combination stays behind as a stale series. Delete the series when
  the object is deleted (`ForgetEngine`) or no longer has what the metric describes
  (`coraza_xds_snapshot_version_info` is removed when the Engine has no accepted
  configuration).
- Numbers never go into its labels. Export them as separate gauges with the same
  identity labels, such as `coraza_ruleset_sources` and `coraza_ruleset_data_files`
  (see [Numeric counts as label values](#numeric-counts-as-label-values)).

The identity labels then cost one series per object instead of being repeated on
every other metric, and queries join them in where they need them:

```promql
coraza_engine_condition * on (namespace, name) group_left (ruleset_name) coraza_engine_info
```

Dashboards read label values from info metrics too: the Engine and RuleSet variables
of the Resources dashboard shipped with the chart query `coraza_engine_info` and
`coraza_ruleset_info`. Renaming an info metric or one of its labels breaks that
dashboard, as well as user queries such as the one above. Read
[`tools/grafana-dashboards/README.md`](https://github.com/networking-incubator/coraza-kubernetes-operator/blob/main/tools/grafana-dashboards/README.md)
before changing a dashboard.
