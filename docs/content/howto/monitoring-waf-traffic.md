---
title: "Monitoring WAF Traffic"
linkTitle: "Monitoring WAF traffic"
weight: 44
description: "Send WAF access logs from Gateways to an OpenTelemetry collector and get per-Engine request and block metrics."
---

This guide turns on WAF traffic metrics for an Engine: how many requests each Gateway passed and how many the WAF blocked. It works the same way on Kubernetes and OpenShift; only the OpenTelemetry Operator install differs.

For metrics about the operator itself (reconciliation, validation, ECDS serving), see [Monitoring the operator with Prometheus]({{< relref "monitoring-prometheus" >}}).

## How it works

When an Engine has `spec.observability.mode: Enabled`, the operator adds an access-log EnvoyFilter named `coraza-als-<engine>` to the Engine's Gateway. The Gateway then sends one OpenTelemetry (OTLP) log record per request to a collector, and the collector turns those records into Prometheus metrics:

```
Gateway (WASM WAF) → coraza-als-<engine> EnvoyFilter → OTLP gRPC :4317 → collector → Prometheus endpoint :9090
```

The operator does not deploy the collector. You deploy it once, tell the operator its address with the Helm value `observability.collectorAddress`, and then enable observability on each Engine that should report.

Each log record carries only these attributes: `engine`, `namespace`, `driver_type`, `waf_event`, `rule_id`, `action`, `phase`, `waf_status`, `severity`, `category`, `inspection_complete`, `inspection_reason` and `terminal_outcome`. It carries no request headers, paths or bodies.

{{% alert title="Enabling is a tenant action" color="warning" %}}
Once the collector address is set, anyone who can create an Engine can make its Gateway send one log record per request to the shared collector. The operator applies no rate limit or quota, so size and limit the collector for your traffic.
{{% /alert %}}

## Prerequisites

- The operator installed with Helm: [Kubernetes]({{< relref "install-kubernetes-helm" >}}) or [OpenShift]({{< relref "install-openshift-operatorhub#install-with-helm" >}}).
- A Gateway protected by a `Ready` Engine. The [Getting Started tutorials]({{< relref "../tutorials" >}}) create one: Engine `tutorial-engine` in namespace `waf-tutorial`, used in the examples below. Follow a tutorial through Step 7 and skip its clean-up step, which deletes that namespace. If the operator is already installed, also skip the tutorial's Step 1, which reinstalls it without your current Helm values.
- Pull access to `ghcr.io`, for the collector image.

## Step 1: Install the OpenTelemetry Operator

The collector is managed by the [OpenTelemetry Operator](https://github.com/open-telemetry/opentelemetry-operator). Skip this step if the `opentelemetrycollectors.opentelemetry.io` CRD already exists:

```bash
kubectl get crd opentelemetrycollectors.opentelemetry.io
```

### Kubernetes

Install the operator from its Helm chart. This example lets the chart generate the webhook certificate, so cert-manager is not needed:

```bash
helm repo add open-telemetry https://open-telemetry.github.io/opentelemetry-helm-charts
helm repo update
```

```bash
helm upgrade --install opentelemetry-operator open-telemetry/opentelemetry-operator \
  --namespace opentelemetry-operator-system \
  --create-namespace \
  --set admissionWebhooks.certManager.enabled=false \
  --set admissionWebhooks.autoGenerateCert.enabled=true \
  --wait
```

If you already run cert-manager, you can drop the two `admissionWebhooks` settings. See the [chart documentation](https://github.com/open-telemetry/opentelemetry-helm-charts/tree/main/charts/opentelemetry-operator) for other options.

### OpenShift

Install the Red Hat build of OpenTelemetry from OperatorHub. In the web console, go to **Operators > OperatorHub**, search for **Red Hat build of OpenTelemetry**, and install it with the defaults. From the CLI:

1. Check whether it is already installed:

   ```bash
   oc get csv -n openshift-opentelemetry-operator
   ```

2. Create the namespace and an OperatorGroup. OLM allows one OperatorGroup per namespace, so skip the OperatorGroup if `oc get operatorgroup -n openshift-opentelemetry-operator` already lists one:

   ```bash
   oc apply -f - <<'EOF'
   apiVersion: v1
   kind: Namespace
   metadata:
     name: openshift-opentelemetry-operator
   ---
   apiVersion: operators.coreos.com/v1
   kind: OperatorGroup
   metadata:
     name: opentelemetry-product
     namespace: openshift-opentelemetry-operator
   spec:
     upgradeStrategy: Default
   EOF
   ```

3. Subscribe to the operator:

   ```bash
   oc apply -f - <<'EOF'
   apiVersion: operators.coreos.com/v1alpha1
   kind: Subscription
   metadata:
     name: opentelemetry-product
     namespace: openshift-opentelemetry-operator
   spec:
     channel: stable
     installPlanApproval: Automatic
     name: opentelemetry-product
     source: redhat-operators
     sourceNamespace: openshift-marketplace
   EOF
   ```

4. Wait until the installed ClusterServiceVersion reports `Succeeded`. The Subscription names it only after OLM resolves the install, and its status is a phase, not a condition, so wait for the name first and then for the phase:

   ```bash
   for i in $(seq 1 60); do
     CSV=$(oc get subscription opentelemetry-product -n openshift-opentelemetry-operator \
       -o jsonpath='{.status.installedCSV}')
     [ -n "$CSV" ] && break
     sleep 5
   done
   oc wait csv "$CSV" -n openshift-opentelemetry-operator \
     --for=jsonpath='{.status.phase}'=Succeeded --timeout=300s
   ```

   If it does not reach `Succeeded`, inspect `oc get subscription,installplan,csv -n openshift-opentelemetry-operator`.

## Step 2: Deploy the collector

Deploy the collector in the operator's namespace, `coraza-system`. The manifest has three objects:

- a ServiceAccount for the collector pods;
- an `OpenTelemetryCollector` named `waf`. It receives OTLP on port `4317`, counts the WAF access logs, and serves `coraza_waf_requests_total`, `coraza_waf_blocked_requests_total` and `coraza_waf_incomplete_inspections_total` on port `9090`;
- a NetworkPolicy that admits OTLP only from Gateway pods (pods labeled `gateway.networking.k8s.io/gateway-name`) and metrics scrapes from any namespace. It selects only the collector pods, so the operator pods are not affected.

{{< sample-manifest "waf-collector.yaml" kubectl >}}

The OpenTelemetry Operator creates a Deployment and a Service, both named `waf-collector`. Wait for the collector to run:

```bash
kubectl wait deployment/waf-collector -n coraza-system --for=create --timeout=120s
kubectl rollout status deployment/waf-collector -n coraza-system --timeout=180s
```

Istio must treat the collector's OTLP port as gRPC, or the Gateway cannot deliver logs to it and nothing reports the failure. The OpenTelemetry Operator names the port `otlp-grpc` and sets `appProtocol: grpc`. Check it:

```bash
kubectl get service waf-collector -n coraza-system \
  -o jsonpath='{range .spec.ports[*]}{.name} {.port} {.appProtocol}{"\n"}{end}'
```

The output must include `otlp-grpc 4317 grpc`. If you run your own collector instead, give its OTLP Service port `appProtocol: grpc` or a name that starts with `grpc`, and make sure Istio's `networking.istio.io/exportTo` does not hide the Service from Gateway namespaces.

If the collector does not start, check `kubectl describe opentelemetrycollector waf -n coraza-system` and `kubectl logs deployment/waf-collector -n coraza-system`.

## Step 3: Point the operator at the collector

Set the Helm value `observability.collectorAddress` to the collector Service in `<service>.<namespace>.svc.<cluster-domain>:<port>` form. The operator accepts only that form: no IP addresses and no short names.

For a new install, add the value to your install command:

```bash
helm upgrade --install coraza-kubernetes-operator \
  coraza-kubernetes-operator/coraza-kubernetes-operator \
  --namespace coraza-system \
  --create-namespace \
  --set-string observability.collectorAddress=waf-collector.coraza-system.svc.cluster.local:4317
```

On OpenShift, keep the `openshift.enabled`, `istio.revision` and other values from the [OpenShift install]({{< relref "install-openshift-operatorhub#install-with-helm" >}}).

For an existing release, record its current values, then add the address and keep everything else:

```bash
helm get values coraza-kubernetes-operator -n coraza-system
```

```bash
helm upgrade coraza-kubernetes-operator \
  coraza-kubernetes-operator/coraza-kubernetes-operator \
  --namespace coraza-system \
  --reuse-values \
  --version <installed-chart-version> \
  --set-string observability.collectorAddress=waf-collector.coraza-system.svc.cluster.local:4317
```

`--reuse-values` keeps the chart version's defaults from the original install, so pin `--version` to the chart version you run (the `CHART` column of `helm list -n coraza-system`). To move to a new chart version at the same time, use `--reset-then-reuse-values` (Helm 3.14 or later) so the new chart's defaults apply.

The upgrade restarts the operator. Check that it received the address:

```bash
kubectl get deployment coraza-kubernetes-operator -n coraza-system \
  -o jsonpath='{.spec.template.spec.containers[0].args}' | tr ',' '\n' | grep waf-log-collector-address
```

Expected output: `"--waf-log-collector-address=waf-collector.coraza-system.svc.cluster.local:4317"`

If your cluster domain is not `cluster.local`, use yours in the address. The setting applies to the whole operator: every Engine with observability enabled sends to this collector.

## Step 4: Enable observability on the Engine

Set `spec.observability.mode` to `Enabled` on each Engine that should report. For the tutorial Engine:

```bash
kubectl patch engine tutorial-engine -n waf-tutorial --type=merge \
  -p '{"spec":{"observability":{"mode":"Enabled"}}}'
```

In a manifest, the field sits next to `ruleSet` and `target`:

```yaml
apiVersion: waf.k8s.coraza.io/v1alpha1
kind: Engine
metadata:
  name: tutorial-engine
spec:
  ruleSet:
    name: tutorial-ruleset
  target:
    type: Gateway
    name: waf-gateway
    provider: Istio
  observability:
    mode: Enabled
```

Wait for the `ObservabilityReady` condition:

```bash
kubectl wait engine/tutorial-engine -n waf-tutorial \
  --for=condition=ObservabilityReady --timeout=120s
```

The operator has now created the access-log EnvoyFilter next to the WAF EnvoyFilter:

```bash
kubectl get envoyfilter -n waf-tutorial
```

```
NAME                            AGE
coraza-als-tutorial-engine      10s
coraza-engine-tutorial-engine   5m
```

`ObservabilityReady=True` means the operator applied the EnvoyFilter. It does not mean the Gateway accepted it or that the collector receives logs; the next step checks that.

## Step 5: Check the metrics

Send a normal request and a blocked one through the Gateway. With the tutorial on Kubernetes (on OpenShift, the Service is `waf-gateway-openshift-default`):

```bash
kubectl port-forward -n waf-tutorial svc/waf-gateway-istio 8080:80 &
```

Wait until it prints `Forwarding from 127.0.0.1:8080`, then send the requests. If the tutorial's port-forward to the Gateway is still running, skip the command above and reuse it.

```bash
curl -s -o /dev/null -w "%{http_code}\n" http://localhost:8080/
curl -s -o /dev/null -w "%{http_code}\n" "http://localhost:8080/?q=attack"
```

Expected output: `200`, then `403`.

Read the collector's metrics endpoint. The counters can take a few seconds to appear:

```bash
kubectl port-forward -n coraza-system svc/waf-collector 9090:9090 &
```

Wait until it prints `Forwarding from 127.0.0.1:9090`, then read the metrics:

```bash
curl -s http://localhost:9090/metrics | grep '^coraza_waf_'
```

Expected output, with counts that match your traffic:

```
coraza_waf_blocked_requests_total{category="other",driver_type="wasm",engine="tutorial-engine",namespace="waf-tutorial",severity="unknown"} 1
coraza_waf_requests_total{driver_type="wasm",engine="tutorial-engine",namespace="waf-tutorial",outcome="block"} 1
coraza_waf_requests_total{driver_type="wasm",engine="tutorial-engine",namespace="waf-tutorial",outcome="pass"} 1
```

`category` and `severity` come from the rule that blocked the request; the tutorial rule sets neither, so they show their defaults. `coraza_waf_incomplete_inspections_total` appears only once a request was not inspected completely, for example a body larger than the inspection limit.

## Scrape the collector with Prometheus

The collector serves its metrics on the `prometheus` port (`9090`) of Service `waf-collector`. With the Prometheus Operator, a ServiceMonitor selects it. The `collector-service-type: base` label excludes the headless Service the OpenTelemetry Operator also creates, so each pod is scraped once:

```yaml
apiVersion: monitoring.coreos.com/v1
kind: ServiceMonitor
metadata:
  name: waf-collector
  namespace: coraza-system
spec:
  selector:
    matchLabels:
      app.kubernetes.io/name: waf-collector
      operator.opentelemetry.io/collector-service-type: base
  endpoints:
    - port: prometheus
      honorLabels: true
```

`honorLabels: true` keeps the Engine's namespace in the `namespace` label. Without it, Prometheus sets `namespace` to the collector's namespace (`coraza-system`) and moves the Engine's namespace to `exported_namespace`; the same happens if your Prometheus setup overrides `honorLabels`, so query `exported_namespace` in that case. The operator's own ServiceMonitor sets `honorLabels: true` for the same reason.

Add the labels your Prometheus uses to select ServiceMonitors, for example `release: kube-prometheus-stack`. On OpenShift, the ServiceMonitor is scraped by monitoring for user-defined projects, which a cluster administrator must enable first.

The share of blocked requests over the last 5 minutes:

```promql
sum(rate(coraza_waf_requests_total{outcome="block"}[5m]))
/
clamp_min(sum(rate(coraza_waf_requests_total[5m])), 1e-9)
```

## Grafana dashboard

When the chart's Grafana dashboards are enabled (`metrics.grafanaDashboard.enabled=true`), the **Coraza Operator — WAF dataplane** dashboard shows these metrics: requests by outcome, the block ratio, blocks per Engine, category and severity, and in its **Incomplete inspections** stat and row, the requests the WAF did not inspect completely, per Engine and `inspection_reason`. Pick the Engine's namespace, the Engine and its Gateway at the top of the dashboard. The limits listed under [Metrics reference](#metrics-reference) apply to these panels: a zero rate of incomplete inspections does not mean that every request was inspected. Rates also miss the request that creates a series, such as an Engine's first block: Prometheus first scrapes the new counter at 1, so a single such event may not show.

The dashboard needs the operator's own metrics too: its Namespace, Engine and Gateway pickers and its Gateway panels read `coraza_engine_info`, so enable the operator's ServiceMonitor as described in [Monitoring the operator with Prometheus]({{< relref "monitoring-prometheus#enabling-the-servicemonitor" >}}). It filters the WAF metrics by their `namespace` label, which must hold the Engine's namespace: keep `honorLabels: true` on the collector's ServiceMonitor, or restore the label with metric relabeling where your setup moves it to `exported_namespace`.

Its Gateway panels read metrics the operator does not provide: the **Wasm VMs per pod (min)** and **Gateway 5xx ratio** stats and the **Istio traffic** and **Envoy internals** rows need your platform to scrape the Gateway pods' Istio and Envoy metrics (`/stats/prometheus` on port `15020`) and the kubelet's cAdvisor metrics. They find a Gateway's pods by their name, `<gateway>-<class>`: set **Gateway class** when your Gateways use a GatewayClass other than `istio` or `openshift-default`. Kubernetes cuts generated pod names to 63 characters, so the per-pod panels exclude the pods of a Gateway whose name has 52 or more characters with class `istio`, or 40 or more with `openshift-default`. Its **Rule analysis** row stays empty with this collector, which produces no per-rule metric.

## Metrics reference

| Metric | Type | Labels |
|--------|------|--------|
| `coraza_waf_requests_total` | Counter | `engine`, `namespace`, `driver_type`, `outcome` (`pass` or `block`) |
| `coraza_waf_blocked_requests_total` | Counter | `engine`, `namespace`, `driver_type`, `category`, `severity` |
| `coraza_waf_incomplete_inspections_total` | Counter | `engine`, `namespace`, `driver_type`, `inspection_reason` (one of the WAF's 15 reasons, such as `body_partially_inspected` or `engine_off`, or `other` for any value outside that set) |

These metrics are built by the collector from access logs, so keep these limits in mind:

- **`outcome="pass"` is inferred.** A request whose log has no WAF outcome counts as `pass`, so the count is not an exact number of WAF evaluations.
- **`coraza_waf_incomplete_inspections_total` counts only what the WAF reported before the access-log line.** Its record must carry `inspection_complete=false` and an `inspection_reason`; the WAF omits the reason only when publishing it fails. These requests are not counted, so a zero rate does not mean every request was inspected:
  - streams the WAF finalizes after Envoy wrote the access-log line: a client that cancels, an upstream that fails or resets, a request or response body cut off by a reset, and a request that never reached the WAF;
  - traffic the WAF never saw, such as requests that pass a failed module under `failurePolicy: allow`, or that arrive before the Gateway has loaded its configuration.
- **With `SecRuleEngine Off`, every request counts as incomplete,** with `inspection_reason="engine_off"`.
- **Gateways must run the module this operator ships.** The access log reads the filter state of the coraza-rs version the operator pins. While a Gateway still runs an older module, for example during an upgrade before the Gateway has fetched the new one, the block fields of its records (`waf_event`, `rule_id`, `action`, `phase`, `waf_status`, `severity`, `category`) are `-`: blocked requests count as `outcome="pass"` and `coraza_waf_blocked_requests_total` does not grow. `ObservabilityReady` does not detect this.
- **Counters live in the collector's memory.** They restart from zero when the collector pod restarts; Prometheus `rate()` handles the reset.
- **No per-rule metric.** `rule_id` is in each log record but is not a metric label, because its cardinality cannot be bounded in this pipeline.

These are 2 of the 7 metrics in the [driver metrics contract](https://github.com/networking-incubator/coraza-kubernetes-operator/blob/main/docs/driver-metrics-contract.md). The Gateway's Envoy stats (port `15090`) carry no `coraza_waf_*` series; these metrics come only from the collector.

## Troubleshooting

Start with the Engine's `ObservabilityReady` condition:

```bash
kubectl get engine tutorial-engine -n waf-tutorial \
  -o jsonpath='{range .status.conditions[?(@.type=="ObservabilityReady")]}{.status} {.reason}: {.message}{"\n"}{end}'
```

| What you see | Cause | Fix |
|--------------|-------|-----|
| `False CollectorNotConfigured` | The operator has no collector address. | Set `observability.collectorAddress` ([Step 3](#step-3-point-the-operator-at-the-collector)). |
| `False InvalidCollectorAddress` | The address is not `<service>.<namespace>.svc.<cluster-domain>:<port>`. | Correct the value; the operator logs the parse error. |
| `False WAFNotProvisioned` | The Engine has no accepted WAF configuration for its Gateway yet. | Check the Engine's `Ready` and `Accepted` conditions. |
| `True AccessLogReady`, but no `coraza_waf_` metrics | Logs do not reach the collector. | Check the port protocol ([Step 2](#step-2-deploy-the-collector)), the NetworkPolicy, and `kubectl logs deployment/waf-collector -n coraza-system`. Make sure the requests went through the Gateway of an Engine with observability enabled. |
| Every request returns `403`, even normal ones | The Gateway has not loaded the WAF yet and its fail-closed policy denies traffic. This is not caused by observability. | See [Verifying the Engine]({{< relref "deploying-waf-engine#verifying-the-engine" >}}). |

The other reasons are listed in [Status Conditions]({{< relref "../reference/status-conditions#observabilityready" >}}).

If the collector is down, the Gateway keeps serving traffic and the WAF keeps enforcing; only the access logs are lost until the collector is back.

The EnvoyFilter tells Istio to keep the collector's cluster on the Gateway through the `envoyfilter.istio.io/referenced-services` annotation. Leave Istio's `PILOT_FILTER_GATEWAY_CLUSTER_CONFIG` at its default (`false`). On Istio 1.31.1 the cluster was kept with the flag both off and on, but with it on the result depends on how Istio computes Gateway clusters; check again after an Istio upgrade that changes that behavior.

## Turn it off

To stop one Engine from reporting, set its mode to `Disabled` (or remove `spec.observability`). The operator deletes its `coraza-als-<engine>` EnvoyFilter:

```bash
kubectl patch engine tutorial-engine -n waf-tutorial --type=merge \
  -p '{"spec":{"observability":{"mode":"Disabled"}}}'
```

To remove the collector, unset the address first so Engines report `CollectorNotConfigured` instead of sending to a missing Service, then delete the collector:

```bash
helm upgrade coraza-kubernetes-operator \
  coraza-kubernetes-operator/coraza-kubernetes-operator \
  --namespace coraza-system \
  --reuse-values \
  --version <installed-chart-version> \
  --set-string observability.collectorAddress="" &&
  kubectl delete opentelemetrycollector waf -n coraza-system &&
  kubectl delete serviceaccount,networkpolicy waf-collector -n coraza-system
```

If you created the tutorial resources only for this guide, delete them too:

```bash
kubectl delete namespace waf-tutorial
```
