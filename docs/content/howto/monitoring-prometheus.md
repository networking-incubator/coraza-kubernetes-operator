---
title: "Monitoring with Prometheus"
linkTitle: "Monitoring with Prometheus"
weight: 45
description: "Enable metrics collection and Prometheus monitoring for the operator."
---

The Coraza Kubernetes Operator exposes control-plane and serving-plane Prometheus metrics over HTTPS.

## Enabling the Metrics Endpoint

Metrics are enabled by default. The endpoint is served over HTTPS on port **8443** with TLS 1.3 and requires authentication via a Kubernetes ServiceAccount token.

To disable metrics:

```yaml
# values.yaml
metrics:
  enabled: false
```

## Enabling the ServiceMonitor

If you use the [Prometheus Operator](https://prometheus-operator.dev/), enable the ServiceMonitor to automatically discover the metrics endpoint:

```yaml
# values.yaml
metrics:
  serviceMonitor:
    enabled: true
```

## Configuring Prometheus RBAC

The metrics endpoint uses Kubernetes authentication. Prometheus must present a valid ServiceAccount token and the ServiceAccount must have permission to access the `/metrics` endpoint.

Create a ClusterRole and ClusterRoleBinding:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: coraza-metrics-reader
rules:
  - nonResourceURLs: ["/metrics"]
    verbs: ["get"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: coraza-metrics-reader
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: coraza-metrics-reader
subjects:
  - kind: ServiceAccount
    name: prometheus
    namespace: monitoring
```

Adjust the ServiceAccount name and namespace to match your Prometheus installation.

## Using User-Provided TLS Certificates

By default, the operator generates a self-signed certificate for the metrics endpoint. To use your own certificate:

1. Create a Secret containing the TLS certificate and key:

   ```bash
   kubectl create secret tls metrics-tls \
     --cert=tls.crt --key=tls.key \
     -n coraza-system
   ```

2. Reference it in the Helm values:

   ```yaml
   metrics:
     certSecret: metrics-tls
     certName: tls.crt
     keyName: tls.key
     caName: ca.crt   # optional: for ServiceMonitor TLS verification
   ```

## Available Metrics

### Rule validation

Counters and histograms are emitted during Coraza validation in the RuleSource and RuleSet reconcilers. The `outcome` label is `valid`, `invalid`, or (RuleSource only) `skipped`. A `valid` outcome means Coraza parsing succeeded; it does not imply the resource is Ready.

| Metric | Type | Description |
|--------|------|-------------|
| `coraza_rulesource_validations_total` | Counter | RuleSource validation outcomes. Labels: `namespace`, `outcome`. |
| `coraza_rulesource_validation_duration_seconds` | Histogram | RuleSource validation latency. Labels: `namespace`, `outcome` (`valid` or `invalid` only). |
| `coraza_ruleset_validations_total` | Counter | RuleSet aggregate validation outcomes. Labels: `namespace`, `outcome`. |
| `coraza_ruleset_validation_duration_seconds` | Histogram | RuleSet aggregate validation latency. Labels: `namespace`, `outcome`. |

### xDS serving certificate

| Metric | Type | Description |
|--------|------|-------------|
| `coraza_xds_serving_cert_not_after_seconds` | Gauge | Unix time at which the loaded xDS serving certificate expires; `0` until one is loaded. Updated when the certificate is reloaded. |
| `coraza_xds_ca_not_after_seconds` | Gauge | Unix time at which the CA chain that verifies the serving certificate expires: the earliest of its intermediates (from `tls.crt`) and root (from the CA bundle). A bundle may keep an expired CA next to the one in use. When no chain verifies the certificate, the earliest certificate in the bundle. `0` until both are loaded. |
| `coraza_xds_serving_cert_verified` | Gauge | `1` when a chain in the CA bundle this pod cached verifies its loaded serving certificate, intermediates from `tls.crt` included; `0` when none does, and also until both are loaded, so pair it with `coraza_xds_ca_not_after_seconds > 0` in rules. The chain is checked at a time inside the serving certificate's validity window: the current time, moved to its `NotBefore` or `NotAfter` when it falls outside. So the gauge can be `1` for a certificate not valid yet, or already expired, that clients checking at the current time reject; expiry is reported by `coraza_xds_serving_cert_not_after_seconds`. Updated on every reload and daily. |

With `metrics.prometheusRule.enabled=true`, the chart alerts on the sooner of the two per pod: `CorazaXDSCertificateExpiringSoon` (warning, less than 30 days left) and `CorazaXDSCertificateExpired` (critical). The operator also logs a warning from 30 days before expiry, repeated daily, and an error once a certificate has expired. A certificate issued for less than 30 days, such as a short-lived certificate from a certificate manager, keeps the warning alert firing and the daily warning logged; silence that alert for such issuers and rely on `CorazaXDSCertificateExpired`. Expiry never affects operator readiness. `CorazaXDSServingCertificateUnverified` (critical) fires when the CA bundle a pod cached no longer verifies its serving certificate and no certificate in the cached bundle or `tls.crt` has expired; expired certificates are left to `CorazaXDSCertificateExpired`. This happens when the serving certificate is reissued under a new CA, unless `tls.crt` carries the new CA signed by the old one: for example a Helm-generated certificate regenerated after deleting its Secret, or a `tls.existingSecret` replaced with a certificate from a different CA. Each replica caches the CA it first reads, and EnvoyFilters carry the leader's cached CA; restarting the operator Deployment reloads it on all replicas. If `CorazaXDSCertificateExpired` fires and the CA on disk was already rotated, restart the operator Deployment to reload it, because the operator caches the CA it first reads. To rotate, see [Serving certificate and GitOps]({{< relref "../reference/helm-values#serving-certificate-and-gitops" >}}).

For controller resource gauges, condition metrics, and cardinality guidance, see [Metrics cardinality reference]({{< relref "../reference/metrics-cardinality" >}}).

## Data-plane WAF metrics (Gateway / WASM)

Control-plane metrics above are from the operator. Data-plane WAF observability uses the [`coraza_waf_*` contract](https://github.com/networking-incubator/coraza-kubernetes-operator/blob/main/docs/driver-metrics-contract.md).

### Central Istio ALS to platform collector

The operator does not create per-Engine OpenTelemetryCollector sidecars or patch Gateways for `sidecar.opentelemetry.io/inject`. Dataplane `coraza_waf_*` metrics come from Istio OpenTelemetry access logs (WAF filter state `wasm.io.coraza.waf.*` via `%FILTER_STATE%`) into a platform-owned central collector.

Choose the platform setup:

- On OpenShift, use the platform ALS configuration; do not modify Istio MeshConfig.
- On other Istio distributions, create the collector and configure the
  `waf-log-collector` ALS provider in Istio MeshConfig.

Then add the opt-in marker to the target GatewayClass:

   ```yaml
   metadata:
     annotations:
       internal.do-not-use.openshift.io/waf-otel-collector: "true"
   ```

Finally, set `spec.observability.mode: Enabled` on the Engine.

The annotation is a non-empty opt-in marker. Coraza always uses the
`waf-log-collector` provider. Istio MeshConfig owns the provider's collector
service and port; Coraza does not reconcile either resource.

#### Scrape target

Scrape the central collector Service on port `9090`. Baseline series include `engine`, `namespace`, and `driver_type`. On the default FILTER_STATE path, `namespace` is the Gateway pod namespace and `driver_type` defaults to `wasm`; `engine` is `unknown` until filter state carries the Engine name.

#### Baseline metrics from ALS

| Metric | Notes |
|--------|--------|
| `coraza_waf_requests_total` | `outcome` + D1 labels |
| `coraza_waf_blocked_requests_total` | block `severity` / `category` |

The initial collector pipeline is baseline-only (2 of the 7 [contract](https://github.com/networking-incubator/coraza-kubernetes-operator/blob/main/docs/driver-metrics-contract.md) metrics). A per-rule `rule_id` metric is not included: bounding its cardinality safely needs a top-N/allow-list this collector pipeline cannot express. `plugin_load` / `coraza_waf_plugin_loads_total` is likewise not synthesized from access logs (lifecycle stays on the proxy log path).

### Block ratio query

```promql
sum(rate(coraza_waf_requests_total{outcome="block"}[5m]))
/
clamp_min(sum(rate(coraza_waf_requests_total[5m])), 1e-9)
```

Use a short `rate` window (5m to 15m) for a near-term pulse.

### Envoy stats scrape

Gateway Envoy may still expose legacy `waf_filter_*` series on `/stats/prometheus` (port **15090** `http-envoy-prom`). Contract `coraza_waf_*` series come from the central ALS -> collector path. Do not use EnvoyFilter `stats_tags` for tenancy labels.
