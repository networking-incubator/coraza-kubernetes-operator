---
title: "Metrics Cardinality Reference"
linkTitle: "Metrics Cardinality"
weight: 50
description: "Cardinality reference and metricRelabelings examples for the Coraza operator."
---

## Overview

Budget target: < 5,000 operator-side series for a 50-engine cluster. Gauges with
`_info` suffix follow the info-metric pattern (constant value=1, identity labels only);
numeric observations are separate gauges. Never use `_total` suffix on gauges (reserved
for counters by Prometheus convention).

## Control-Plane Metrics (operator /metrics on :8443)

### Controller Observability (PR #397 - `internal/controller/metrics.go`)

> **Note:** The metrics in this section are defined in `internal/controller/metrics.go` (merged via PR #397).

| Metric | Type | Labels | Worst-case series/cluster | Notes |
|--------|------|--------|--------------------------|-------|
| `coraza_engine_info` | gauge=1 | `namespace`, `name`, `target_name`, `target_type`, `driver_type`, `ruleset_name`, `failure_policy` | 1 per Engine | Info pattern |
| `coraza_engine_condition` | gauge | `namespace`, `name`, `condition` | 4 per Engine (Ready/Progressing/Degraded/Accepted) | |
| `coraza_engines` | gauge | `namespace` | 1 per namespace | |
| `coraza_ruleset_info` | gauge=1 | `namespace`, `name` | 1 per RuleSet | Info pattern |
| `coraza_ruleset_condition` | gauge | `namespace`, `name`, `condition` | 3 per RuleSet (Ready/Progressing/Degraded) | |
| `coraza_rulesets` | gauge | `namespace` | 1 per namespace | |
| `coraza_ruleset_sources` | gauge | `namespace`, `name` | 1 per RuleSet | |
| `coraza_ruleset_data_files` | gauge | `namespace`, `name` | 1 per RuleSet | |
| `coraza_rulesource_info` | gauge=1 | `namespace`, `name` | 1 per RuleSource | Info pattern |
| `coraza_rulesource_condition` | gauge | `namespace`, `name`, `condition` | 2 per RuleSource (Ready/Degraded) | |
| `coraza_rulesources` | gauge | `namespace` | 1 per namespace | |
| `coraza_ruledata_info` | gauge=1 | `namespace`, `name` | 1 per referenced RuleData | Only RuleDatas referenced by a RuleSet |
| `coraza_ruledata_condition` | gauge | `namespace`, `name`, `condition` | 1 per referenced RuleData (Ready) | |
| `coraza_ruledatas` | gauge | `namespace` | 1 per namespace | Refreshed on RuleSet reconcile and RuleData watch events |
| `coraza_rulesource_validations_total` | counter | `namespace`, `outcome` | 3 per namespace (valid/invalid/skipped) | Incremented once per status transition, not per informer resync |
| `coraza_ruleset_validations_total` | counter | `namespace`, `outcome` | 2 per namespace (valid/invalid) | `valid` recorded after successful aggregate validation; `invalid` on degrade transition |
| `coraza_rulesource_validation_duration_seconds` | histogram | `namespace`, `outcome` | 2 × 13 per namespace (valid/invalid) | `skipped` increments the counter only; 11 buckets + sum + count |
| `coraza_ruleset_validation_duration_seconds` | histogram | `namespace`, `outcome` | 2 × 13 per namespace | Aggregate validation; excludes status patches and unsupported-rule checks |

### xDS Serving Plane (`internal/xds/metrics.go`)

| Metric | Type | Labels | Worst-case series/cluster | Notes |
|--------|------|--------|--------------------------|-------|
| `coraza_xds_streams_active` | gauge | none | 1 per replica | Registered ECDS streams: streams with an authorized subscription. |
| `coraza_xds_streams_admitted` | gauge | none | 1 per replica | Streams holding a slot against `--xds-max-streams`, including authenticated streams not yet registered by an authorized subscription. Read at scrape time from the counter the limit is enforced on. |
| `coraza_xds_max_streams` | gauge | none | 1 per replica | The configured `--xds-max-streams` (default 512). |
| `coraza_xds_stream_reconnects_total` | counter | none | 1 per replica | Streams registered, reconnects included. |
| `coraza_xds_stream_limit_rejections_total` | counter | none | 1 per replica | Streams refused because `--xds-max-streams`, the per-pod cap (4 streams), the per-ServiceAccount cap or the per-namespace cap was reached. |
| `coraza_xds_stream_closes_total` | counter | `cause` | 5 per replica | Registered streams that ended. Every cause is exported at 0 from start. `cause` ∈ {`lifetime_expired` (the stream reached `--xds-stream-max-lifetime`, default 10m, so a rotated token is re-read), `revoked` (no Engine or Gateway authorizes the stream's identity for its resource any more, or its token's ServiceAccount was recreated with a new UID), `revalidate_failed` (its token was rejected on two revalidation passes with no successful review in between, every `--xds-token-review-revalidate`, default 2m), `resubscribe` (the operator reset it so the proxy subscribes again after it rejected a configuration), `other` (the peer closed it or the handler returned, including on a refusal counted in `coraza_xds_refusals_total`, and shutdown closes)}. |
| `coraza_xds_responses_total` | counter | none | 1 per replica | ECDS discovery responses handed to a stream for sending, counted before the write, so a failed write is counted too. |
| `coraza_xds_acks_total` | counter | none | 1 per replica | Responses the proxy acknowledged. |
| `coraza_xds_nacks_total` | counter | `reason` | 2 per replica | Responses the proxy rejected. `reason` ∈ {`rejected` (a new rejection of the last response sent; the operator resets the stream after a back-off), `ignored` (a stale rejection of an earlier response, or a repeat while a retry waits)}. Created on first use. |
| `coraza_xds_auth_successes_total` | counter | none | 1 per replica | Streams authenticated and admitted. |
| `coraza_xds_auth_failures_total` | counter | `result` | 2 per replica | `result` ∈ {`error` (missing or malformed bearer token, a rejected token or a failed TokenReview, including on revalidation), `unauthorized` (an authenticated identity no Engine authorizes for the resource it asked for, at subscription or on revalidation, or a token whose ServiceAccount was recreated with a new UID, on revalidation)}. Created on first use. |
| `coraza_xds_auth_throttled_total` | counter | none | 1 per replica | Authentication attempts refused by the per-peer-IP failure budget (`--xds-auth-failure-rate`, `--xds-auth-failure-burst`). |
| `coraza_xds_token_review_duration_seconds` | histogram | `result` | 2 × 13 per replica | Each TokenReview API attempt, retries included, at stream admission and on revalidation. `result` ∈ {`success` (the API server answered, whether or not it authenticated the token), `error` (failed, timed out or panicked)}; both exported from start. Buckets 5ms to 5s: 10 buckets + `+Inf` + sum + count. |
| `coraza_xds_refusals_total` | counter | `reason` | 9 per replica | ECDS requests and streams the listener refused or reset. `reason` ∈ {`method` (a gRPC method other than the ECDS stream), `request_size` (a request above `--xds-max-request-bytes`), `slow_request` (a request that did not arrive in time), `write_timeout` (a client that stopped reading, including WASM asset downloads), `invalid_request` (a discovery request no Envoy sends: another type URL, a malformed or missing subscription, or an oversized field), `response_budget` (one Gateway pod, or one ServiceAccount without pod-bound tokens, asking for full configurations faster than about one per second after a burst of 16), `connection_evicted` (a connection without an admitted ECDS stream closed to make room for a newer one, over `--xds-max-connections-per-source` or the global share), `unauthorized` (a stream whose ServiceAccount no Engine authorizes), `authentication_queue` (a stream that waited longer than the 5s TokenReview timeout for an authentication slot and a review permit)}. Streams over `--xds-max-streams`, the per-pod cap, the per-ServiceAccount cap or the per-namespace cap are counted in `coraza_xds_stream_limit_rejections_total`. |
| `coraza_xds_publication_lag_seconds` | gauge | none | 1 per replica | Seconds since this replica first saw an accepted configuration it could not reproduce; 0 when every one is published. Computed at scrape time, so a stuck Engine keeps aging. It also grows on every replica while an edited RuleSource or RuleData waits for, or was refused, a new acceptance, while serving stays correct. |
| `coraza_xds_hash_mismatch_total` | counter | none | 1 per replica | Reconstructions whose locally rendered artifact did not match the Engine's accepted record (rule content, rendering schema, WASM binary URL or digest, failure policy); the replica keeps its previous snapshot. It counts each RuleSource or RuleData edit until the leader accepts it, and version skew between replicas during an upgrade. Unavailable inputs, a replaced RuleSet and limit violations are not counted. |
| `coraza_xds_cold_reconstruction_failures_total` | counter | none | 1 per replica | Accepted configurations a restarted or new replica could not reconstruct within its 2m readiness deadline; one per configuration, at the deadline. |
| `coraza_xds_snapshot_version_info` | gauge=1 | `namespace`, `engine` | 1 per published Engine per replica | Info pattern; removed when the Engine has no accepted configuration or is deleted. |
| `coraza_wasm_asset_requests_total` | counter | `code` | at most 7 per replica | WASM module requests by HTTP status: `200`, `206`, `304`, `404`, `405`, `412` or `416` (`http.ServeContent` plus the handler's own `404` and `405`). |
| `coraza_bundled_manifest_verified` | gauge | none | 1 per replica | `1` when every bundled WASM manifest entry exists and matches its digest; `0` fails the `xds-assets` readiness check. |
| `coraza_xds_serving_cert_not_after_seconds` | gauge | none | 1 per replica | See [xDS serving certificate]({{< relref "../howto/monitoring-prometheus#xds-serving-certificate" >}}). |
| `coraza_xds_ca_not_after_seconds` | gauge | none | 1 per replica | See [xDS serving certificate]({{< relref "../howto/monitoring-prometheus#xds-serving-certificate" >}}). |
| `coraza_xds_serving_cert_verified` | gauge | none | 1 per replica | See [xDS serving certificate]({{< relref "../howto/monitoring-prometheus#xds-serving-certificate" >}}). |

Per replica, the serving plane exports 67 series that do not grow with the cluster (16 unlabelled
series, 2 + 2 + 9 + 5 + 7 labelled children, and 26 histogram series), plus 1
`coraza_xds_snapshot_version_info` series per published Engine.

### Controller-Runtime Built-ins (not `coraza_` prefixed)

These metrics are emitted automatically by controller-runtime and are not configurable
by this chart. They appear in the same scrape job as the `coraza_` metrics.

| Metric | Notes |
|--------|-------|
| `controller_runtime_reconcile_total{controller, result}` | ~4 series per controller |
| `controller_runtime_reconcile_errors_total{controller}` | ~2 series |
| `workqueue_depth{name}` | ~2 series |

Many more standard operator observability metrics are emitted. Refer to the
[controller-runtime documentation](https://book.kubebuilder.io/reference/metrics-reference)
for the full list.

## Worked Example: 50-engine cluster

Three operator replicas. The Engine, RuleSet and RuleSource controllers run only on the
leader, so their lines count once; every replica serves ECDS, so the xDS line counts three times.

```
50 Engines × (1 info + 4 conditions)                              =  250 Engine series
50 Engines grouped in 5 namespaces: 5 namespace aggregates         =    5 series
50 RuleSets × (1 info + 3 conditions + 1 sources + 1 data_files)  =  300 RuleSet series
50 RuleSets in 5 namespaces: 5 namespace aggregates                =    5 series
200 RuleSources × (1 info + 2 conditions)                          =  600 RuleSource series
200 RuleSources in 5 namespaces: 5 namespace aggregates            =    5 series
50 referenced RuleData × (1 info + 1 condition)                    =  100 RuleData series
50 RuleData in 5 namespaces: 5 namespace aggregates                =    5 series
Validation counters: 5 ns × (3 rulesource + 2 ruleset outcomes)    =   25 series
Validation histograms: 5 ns × (2×13 rulesource + 2×13 ruleset)    =  260 series
xDS serving plane: 3 replicas × (67 fixed + 50 snapshot info)      =  351 series
                                                                     ─────────────────
Total coraza_* operator series:                                   ~1906
```

With the default single replica the xDS line is 117 series and the total about 1,672.

Well within the 5,000 series budget.

## What NOT to use as label values

### Rule IDs on the operator side

The operator never sees per-rule decisions - those live in Envoy after the WAF driver
processes traffic. Adding `rule_id` labels on the operator side would require
data-plane scraping (see [Data-Plane Metrics](#data-plane-metrics) below). Rule-level
cardinality explodes quickly: CRS alone contains thousands of rules.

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

## Data-Plane Metrics (coraza_waf_* - WAF driver / collector)

Data-plane contract metrics are **not** scraped from the operator. Prefer a
platform-owned OpenTelemetry Collector that materializes them from Istio
OpenTelemetry access logs (`wasm.io.coraza.waf.*` filter-state attributes).
Envoy `/stats/prometheus` (and legacy `waf_filter_*`) may be used transitionally.

For names, labels, and cardinality constraints (including the top-N rule limit),
see [driver metrics contract](https://github.com/networking-incubator/coraza-kubernetes-operator/blob/main/docs/driver-metrics-contract.md).

The baseline collector path does not materialize a per-`rule_id` metric:
bounding that label's cardinality safely needs a top-N / allow-list the initial
OpenTelemetry Collector pipeline cannot express. Get per-rule metrics (bounded
per the top-N contract above) from the WASM driver's structured logs instead.

**Key differences from operator metrics:**

| Property | Operator metrics | Data-plane metrics |
|----------|------------------|--------------------|
| Source | operator `/metrics` on `:8443` | central ALS -> collector export for baseline metrics; structured logs for per-rule metrics |
| Scrape target | ServiceMonitor on operator pod | Service/PodMonitor on the platform collector |
| Per-rule detail | No - operator never sees rule decisions | Not from central ALS; structured logs can provide it, bounded by the top-N limit |
| Worst-case (10-engine cluster) | ~585 series | ~7,000 series |
| Label path | CRD labels / controller | Required: `engine`/`namespace`/`driver_type` (see [driver metrics contract](https://github.com/networking-incubator/coraza-kubernetes-operator/blob/main/docs/driver-metrics-contract.md)); `gateway` optional |

## ServiceMonitor label handling

The Helm chart enables `honorLabels: true` on the operator ServiceMonitor so the
`namespace` label on `coraza_*` metrics reflects the **CR namespace**, not the
operator pod namespace. Prometheus normally overwrites `namespace` with the scrape
target namespace when `honorLabels` is false.

`honorLabels` also preserves any `job` or `instance` labels emitted by the
operator. Those labels are reserved for scrape-target identity; if the operator
ever emitted them, aggregation would silently break. The chart therefore applies a
built-in `metricRelabelings` rule to drop `job` and `instance` before user-supplied
`metrics.serviceMonitor.metricRelabelings` are applied.

**Contract:** operator metrics must not emit `job` or `instance` labels.

## Reducing Cardinality with metricRelabelings

The Helm chart exposes `metrics.serviceMonitor.metricRelabelings` to drop or transform
series before they are stored in your TSDB. The following examples can be pasted into
`values.yaml`.

**Example 1 - drop all info metrics in large multi-tenant clusters (keep only conditions + counts):**

```yaml
metrics:
  serviceMonitor:
    metricRelabelings:
      - sourceLabels: [__name__]
        regex: 'coraza_(engine|ruleset|rulesource|ruledata)_info'
        action: drop
```

This reduces series by 1 per Engine, 1 per RuleSet, 1 per RuleSource, and 1 per
referenced RuleData. Useful when you have many short-lived resources and do not
need the identity labels captured in info metrics.

**Example 2 - keep only `coraza_` prefixed metrics (drop controller-runtime built-ins from this scrape job):**

```yaml
metrics:
  serviceMonitor:
    metricRelabelings:
      - sourceLabels: [__name__]
        regex: 'coraza_.*'
        action: keep
```

This is useful when controller-runtime built-ins are already collected by a
cluster-wide scrape job and you want to avoid duplication.
