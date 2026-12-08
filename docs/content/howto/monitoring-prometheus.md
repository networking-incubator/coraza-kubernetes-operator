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

### ECDS serving plane

Every operator replica serves ECDS streams and the WASM module to the Gateway proxies connected to it, so every series below is per replica: read it by the `pod` label your scrape adds. Labels and series counts are in the [Metrics cardinality reference]({{< relref "../reference/metrics-cardinality" >}}). The Overview dashboard shows their headline values in the second **Health summary** row, graphs delivery in the **ECDS delivery** row, and keeps the rest in the collapsed **ECDS security & internals** row.

#### Streams and saturation

| Metric | Type | Description |
|--------|------|-------------|
| `coraza_xds_streams_active` | Gauge | Registered streams: streams with an authorized subscription. |
| `coraza_xds_streams_admitted` | Gauge | Streams holding a slot against `--xds-max-streams`, including authenticated streams that have not subscribed yet. |
| `coraza_xds_max_streams` | Gauge | The configured `--xds-max-streams` (default 512). |
| `coraza_xds_stream_reconnects_total` | Counter | Streams registered, reconnects included. |
| `coraza_xds_stream_limit_rejections_total` | Counter | Streams refused because `--xds-max-streams`, the per-pod cap (4 streams), the per-ServiceAccount cap or the per-namespace cap was reached. |
| `coraza_xds_stream_closes_total` | Counter | Registered streams that ended, by `cause`. Every cause is exported at 0 from start. |

Saturation is admitted streams over the limit:

```promql
coraza_xds_streams_admitted / (coraza_xds_max_streams > 0)
```

At 1, new streams are refused and counted in `coraza_xds_stream_limit_rejections_total`. Envoy retries, but until a retry is admitted the Gateway pod gets no new WAF configuration. To add headroom, scale out the operator (Helm value `replicas`); `--xds-max-streams` is a manager flag, not a Helm value. Rejections while saturation is low come from the per-pod, per-ServiceAccount or per-namespace caps; a scale-up can see brief ones.

What each `coraza_xds_stream_closes_total` cause means:

| `cause` | Meaning |
|---------|---------|
| `lifetime_expired` | The stream reached `--xds-stream-max-lifetime` (default 10m) and was closed so the proxy reconnects with a fresh token. A steady rate is normal. |
| `revoked` | No Engine or Gateway authorizes the stream's identity for its resource any more, or its token's ServiceAccount was recreated with a new UID, for example after an Engine was deleted or retargeted. |
| `revalidate_failed` | The stream's token was rejected on two revalidation passes with no successful review in between (every `--xds-token-review-revalidate`, default 2m). A TokenReview outage does not close streams. |
| `resubscribe` | The operator reset the stream so the proxy subscribes again after it rejected a configuration. It follows `coraza_xds_nacks_total{reason="rejected"}`. |
| `other` | The proxy closed the stream, or the server ended it, including on a refusal counted in `coraza_xds_refusals_total` and on operator shutdown. |

#### ACK/NACK and responses

| Metric | Type | Description |
|--------|------|-------------|
| `coraza_xds_responses_total` | Counter | Discovery responses handed to a stream for sending, counted before the write. |
| `coraza_xds_acks_total` | Counter | Responses the proxy acknowledged. |
| `coraza_xds_nacks_total` | Counter | Responses the proxy rejected, by `reason`: `rejected` for a new rejection of the last response sent, `ignored` for a stale rejection of an earlier response or a repeat while a retry waits. |

The rejection ratio is rejected NACKs per response sent:

```promql
sum by (pod) (rate(coraza_xds_nacks_total{reason="rejected"}[10m]))
/
sum by (pod) (rate(coraza_xds_responses_total[10m]))
```

`coraza_xds_nacks_total{reason="rejected"}` is normal for a short time when a Gateway pod starts: Envoy rejects the configuration until it has fetched and cached the WASM module, and the operator resends it after a back-off that starts at 2s and is capped at 30s. A ratio that stays high means proxies keep rejecting the configuration: a rejecting proxy keeps the last configuration it accepted, and a new Gateway pod has none. The ratio hides one stuck Gateway among many healthy streams, so also watch whether rejected NACKs keep occurring at all: `increase(coraza_xds_nacks_total{reason="rejected"}[10m]) > 0` window after window. Both are per operator replica, not per Engine; per-Engine attribution is tracked in [issue #633](https://github.com/networking-incubator/coraza-kubernetes-operator/issues/633). The operator logs `resubscribing proxy after rejected configuration` with the resource and proxy, and the Gateway proxy logs why it rejected it.

#### Refusals and authentication

| Metric | Type | Description |
|--------|------|-------------|
| `coraza_xds_refusals_total` | Counter | Requests and streams the listener refused or reset, by `reason`; the reasons are listed in the [Metrics cardinality reference]({{< relref "../reference/metrics-cardinality" >}}). |
| `coraza_xds_auth_successes_total` | Counter | Streams authenticated and admitted. |
| `coraza_xds_auth_failures_total` | Counter | Authentication and authorization failures, by `result`: `error` for a missing, malformed or rejected token or a failed TokenReview, `unauthorized` for an identity no Engine authorizes for the resource it asked for, or, on revalidation, a token whose ServiceAccount was recreated with a new UID (the stream then closes as `revoked`). |
| `coraza_xds_auth_throttled_total` | Counter | Authentication attempts refused by the per-peer-IP failure budget (`xds.authFailureRate`, `xds.authFailureBurst`). |
| `coraza_xds_token_review_duration_seconds` | Histogram | Each TokenReview API attempt, retries included, at admission and on revalidation, by `result`: `success` when the API server answered, whether or not it authenticated the token, `error` when the attempt failed or timed out. |

TokenReview latency:

```promql
histogram_quantile(0.99, sum by (le, result) (rate(coraza_xds_token_review_duration_seconds_bucket[5m])))
```

The top bucket, 5s, equals the TokenReview timeout, which is fixed at 5s, so attempts that time out land only in the `+Inf` bucket and a quantile that reaches them reports 5s. Compare `coraza_xds_token_review_duration_seconds_count{result="error"}` with `{result="success"}` to see how many attempts failed.

#### Publication

| Metric | Type | Description |
|--------|------|-------------|
| `coraza_xds_publication_lag_seconds` | Gauge | Seconds since this replica first saw an accepted configuration it could not reproduce; `0` when it published them all. A RuleSource or RuleData edit that the RuleSet refused, or that still waits for acceptance, also raises it on every replica, while they keep serving the accepted configuration correctly. |
| `coraza_xds_hash_mismatch_total` | Counter | Reconstructions whose locally rendered artifact did not match the Engine's accepted record: rule content, rendering schema, WASM binary URL or digest, or failure policy. It moves on routine edits, because each RuleSource or RuleData edit counts until the leader accepts it, and when replicas run different operator versions during an upgrade. |
| `coraza_xds_cold_reconstruction_failures_total` | Counter | Accepted configurations a restarted or new replica could not reconstruct within its 2-minute readiness deadline. The replica then serves without them. |
| `coraza_xds_snapshot_version_info` | Gauge | `1` for each Engine whose configuration this replica serves; labels `namespace`, `engine`. |

#### Assets

| Metric | Type | Description |
|--------|------|-------------|
| `coraza_wasm_asset_requests_total` | Counter | WASM module requests by HTTP status `code`. `200` and `206` are downloads; `404` is a path other than the bundled module's digest. |
| `coraza_bundled_manifest_verified` | Gauge | `1` when the bundled WASM module matches its manifest digest. At `0` the `xds-assets` readiness check fails, so the replica is not Ready. |

#### Certificates

The serving certificate and CA gauges and their alerts are described in [xDS serving certificate](#xds-serving-certificate).

#### Alerts

With `metrics.prometheusRule.enabled=true`, the chart adds these alerts for the serving plane, each per replica. Their thresholds are starting values; tune them for your fleet.

| Alert | Severity | Fires when | What to do |
|-------|----------|------------|------------|
| `CorazaXDSStreamSaturation` | warning | Admitted streams stay above 80% of `coraza_xds_max_streams` for 10m. | Scale out the operator (Helm value `replicas`). `--xds-max-streams` can also be raised, but it is a manager flag, not a Helm value. |
| `CorazaXDSStreamLimitRejections` | warning | Streams are refused over a concurrency limit in every 5m window for 15m. A scale-up burst stays pending. | If saturation is high, as above; otherwise a Gateway pod, ServiceAccount or namespace is over its own cap. |
| `CorazaXDSConfigurationRejected` | warning | Rejected NACKs exceed half the responses sent over 10m, for 15m, responses were sent, and rejections occurred in the last 2m. | Read the rejection reason in the Gateway proxy logs; check WASM module fetches and the certificate alerts. |
| `CorazaXDSConfigurationRejectedSustained` | warning | Rejected NACKs occur in every 10m window for 30m, whatever the ratio, so it catches one stuck Gateway among many healthy streams. It is per replica, not per Engine (see [issue #633](https://github.com/networking-incubator/coraza-kubernetes-operator/issues/633)), and it can also fire in a fleet that starts Gateway pods more often than about every 10 minutes, because each new pod rejects until it has cached the WASM module. | Find the proxy that appears again and again in the `resubscribing proxy after rejected configuration` log lines and read its logs. |
| `CorazaXDSPublicationLagging` | warning | `coraza_xds_publication_lag_seconds` stays above 300 for 5m. | Check RuleSet Ready first: an edit the RuleSet refused, or one still waiting for acceptance, raises the lag on every replica while serving stays correct, and overlaps `CorazaRuleSetNotReady`; fix or revert it. Otherwise set `logging.level=debug` to see the `Publication:` reason, for example replicas on different operator versions during an upgrade. |
| `CorazaXDSColdReconstructionFailed` | warning | A restarted or new replica counted a cold reconstruction failure in the last 15m. | Read the `accepted configuration was not reconstructed within the readiness deadline` log line for the Engine and reason. |
| `CorazaWASMManifestUnverified` | critical | `coraza_bundled_manifest_verified` is `0` for 5m. | The image's bundled module does not match its manifest; deploy an intact operator image. |

The alert tests live in `hack/prometheusrule_test.yaml` and run with `make helm.validate` when `promtool` is installed.

For controller resource gauges, condition metrics, and cardinality guidance, see [Metrics cardinality reference]({{< relref "../reference/metrics-cardinality" >}}).

## Data-plane WAF metrics (Gateway / WASM)

Control-plane metrics above are from the operator. Data-plane WAF observability uses the [`coraza_waf_*` contract](https://github.com/networking-incubator/coraza-kubernetes-operator/blob/main/docs/driver-metrics-contract.md).

### Central Istio ALS to platform collector

The platform supplies an Istio-visible Service with a reachable OTLP gRPC port.
Kubernetes and OpenShift use the same configuration; the operator does not
deploy the collector or modify Istio MeshConfig, GatewayClass annotations, or
ordinary mesh access-log policy.

Set the collector's Service FQDN and Service port in the operator Helm values:

```yaml
observability:
  collectorAddress: central-waf-als-collector.coraza-central-waf-telemetry.svc.cluster.local:4317
```

The address format is
`<service>.<namespace>.svc.<cluster-domain>:<port>`. Then set
`spec.observability.mode: Enabled` on the Engine. Enabling it is a tenant
action: once the address is configured, any namespace that may create an
Engine can ship one log record per request to the shared collector. The
operator applies no rate limit or quota, so bound ingest at the collector.
The operator adds an
Engine-owned access-log EnvoyFilter for that Gateway. It sends only these OTLP
log record attributes: `engine`, `namespace`, `driver_type`, `waf_event`,
`rule_id`, `action`, `phase`, `waf_status`, `severity`, and `category`. It
does not include generic HTTP attributes or a request-formatted body.

The collector Service's OTLP port must be classified as gRPC/HTTP/2 for Istio:
set `appProtocol: grpc` or use a port name beginning with `grpc` (for example,
`grpc-otlp`). The Service must also be exported to the Gateway namespace using
Istio's `networking.istio.io/exportTo` visibility (or `*`). A wrong port
protocol can make ALS delivery fail silently; `ObservabilityReady` does not
detect protocol or collector health.

#### Upgrading from the Telemetry-based setup

Earlier releases shipped WAF access logs through an Engine-owned Istio
`Telemetry` resource (`coraza-engine-<engine>-telemetry`). This operator no
longer creates or manages those objects, and it does not migrate or delete
them. After upgrading, remove them once so a Gateway does not receive both the
old and the new access-log configuration:

```sh
kubectl delete telemetry -A -l waf.k8s.coraza.io/engine-name
```

Leave Istio's `PILOT_FILTER_GATEWAY_CLUSTER_CONFIG` at its default (`false`).
On Istio 1.31.1 the `referenced-services` annotation kept the collector cluster
across a route update with the flag both off and on, but the flag-on path
depends on Istio's delta cluster computation. Re-verify it after an Istio
upgrade that changes that behavior.

`ObservabilityReady=True` means the operator applied the access-log
EnvoyFilter. It does not report proxy acknowledgement or collector health.
With no collector address and an accepted WAF configuration that enables
filter-state logging, the Engine remains Ready, the logger is absent, and
`ObservabilityReady=False` reports `CollectorNotConfigured`.

#### Scrape target

Scrape the central collector Service on port `9090`. The operator sets
`engine`, `namespace`, and `driver_type` from the Engine and its resolved WASM
driver on each WAF access-log record.

#### Baseline metrics from ALS

| Metric | Notes |
|--------|--------|
| `coraza_waf_requests_total` | `outcome` + D1 labels |
| `coraza_waf_blocked_requests_total` | block `severity` / `category` |

The collector infers `outcome="pass"` from Gateway access logs without a WAF
outcome. Therefore `coraza_waf_requests_total{outcome="pass"}` is not an exact
count of WAF evaluations.

The initial collector pipeline is baseline-only (2 of the 7 [contract](https://github.com/networking-incubator/coraza-kubernetes-operator/blob/main/docs/driver-metrics-contract.md) metrics). A per-rule `rule_id` metric is not included: bounding its cardinality safely needs a top-N/allow-list this collector pipeline cannot express. `plugin_load` / `coraza_waf_plugin_loads_total` is likewise not synthesized from access logs (lifecycle stays on the proxy log path).

The [central ALS fixture](https://github.com/networking-incubator/coraza-kubernetes-operator/tree/main/test/e2e/testdata/central-als)
shows a minimal platform collector configuration used by the end-to-end test.

### Block ratio query

```promql
sum(rate(coraza_waf_requests_total{outcome="block"}[5m]))
/
clamp_min(sum(rate(coraza_waf_requests_total[5m])), 1e-9)
```

Use a short `rate` window (5m to 15m) for a near-term pulse.

### Envoy stats scrape

Gateway Envoy may still expose legacy `waf_filter_*` series on `/stats/prometheus` (port **15090** `http-envoy-prom`). Contract `coraza_waf_*` series come from the central ALS -> collector path. Do not use EnvoyFilter `stats_tags` for tenancy labels.
