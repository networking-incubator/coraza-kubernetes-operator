---
title: "Operator Dashboards Demo on KIND"
linkTitle: "Operator dashboards demo"
weight: 46
description: "Run Prometheus, Grafana, and the Coraza control-plane and WAF dataplane dashboards on a local KIND cluster."
---

This guide walks through the local observability demo: Prometheus Operator, Grafana,
Coraza operator metrics scraping, and the bundled dashboards. `make observability.demo`
sets up the operator's monitoring and, through `make observability.demo.dataplane`, the
WAF traffic pipeline and the Gateway scrape that the WAF dataplane dashboard reads. To set
up WAF traffic metrics on your own cluster, see [Monitoring WAF traffic]({{< relref "monitoring-waf-traffic" >}}).

## Prerequisites

- Docker (or Podman where supported by KIND)
- `kubectl`, `helm`, `kind`, `curl`, `go`, `jq`
- A KIND cluster from `make cluster.kind`, created **after** `make wasm.release` (see [Quick start](#quick-start))

The observability demo **does not** recreate the KIND cluster. It layers monitoring on
top of an existing cluster.

## Quick start

```bash
# 1. Download the WASM module; a clean checkout only has an empty placeholder
make wasm.release

# 2. Create the KIND cluster (Istio, Gateway, operator) — unchanged from other guides
make cluster.kind

# 3. Deploy Prometheus, enable operator monitoring, seed demo workload,
#    and feed the WAF dataplane dashboard (collector, Engine access logs, Gateway scrape)
make observability.demo

# 4. Open Grafana (port-forward)
make observability.grafana.port-forward
```

`make cluster.kind` builds the module into the operator image, so download it first. With the
placeholder, the Gateway answers every request with `403`; see [Troubleshooting](#troubleshooting).
`make wasm.release` changes files under `internal/assets`; restore them with `git checkout internal/assets`.

Open [http://localhost:3000](http://localhost:3000):

| Field | Value |
|-------|-------|
| User | `admin` |
| Password | `coraza-demo` (demo only — change in production) |

Dashboards appear under folder **Coraza WAF**:

- **Coraza Operator — Overview** — health summary, validation rates/latency, reconciliation, Kubernetes API & workqueue, ECDS serving
- **Coraza Operator — Resources** — per-namespace CR drill-down with condition tables
- **Coraza Operator — WAF dataplane** — WAF traffic and filter health on the Gateways; `make observability.demo` sets up the metrics it reads through `make observability.demo.dataplane` (see [What `make observability.demo.dataplane` does](#what-make-observabilitydemodataplane-does))

Run `make observability.grafana.url` to print credentials and dashboard UIDs.

### Overview dashboard sections

The dashboard reads top to bottom: health stats, then the questions most readers ask first, then collapsed rows with detail. A stat value turns yellow or red only when it needs attention; red and orange lines are problems, blue lines are activity, and dashed lines mark alert thresholds and limits.

| Section | Starts | What to look for |
|---------|--------|------------------|
| Health summary | Open | First row: recording-rule counts for not-ready Engines and RuleSets, degraded RuleSources (click a tile for **Resource drill-down**), and the reconcile error ratio. Second row: ECDS serving health (Gateway streams, stream saturation, NACK ratio, certificate days to expiry, WASM manifest and serving certificate verified), colored at the thresholds of the matching alerts. |
| ECDS delivery | Open | Whether WAF configuration reaches Gateways: streams against the limit, responses and ACK/NACK, the 10m NACK ratio, publication lag, stream churn and WASM downloads; see [ECDS serving plane]({{< relref "monitoring-prometheus#ecds-serving-plane" >}}) |
| Reconciliation | Open | Whether controllers converge: reconcile rate and errors, latency, workqueue depth |
| ECDS security & internals | Collapsed | Refusals and stream-limit rejections, authentication, TokenReview latency, reconstruction failures, certificate expiry per replica |
| Validation | Collapsed | `coraza_*_validations_total` rates and latency — spikes on bad rule edits |
| Kubernetes API & workqueue | Collapsed | `rest_client_*` pressure and controller queue retries |
| Resource counts by namespace | Collapsed | Engines, RuleSets, RuleSources and RuleData per namespace |

## What `make observability.demo` does

1. **`observability.prometheus.deploy`** — installs [kube-prometheus-stack](https://github.com/prometheus-community/helm-charts/tree/main/charts/kube-prometheus-stack) in `monitoring`, configures Grafana dashboard sidecar (`searchNamespace: ALL`), and grants Prometheus RBAC to scrape the operator's authenticated `/metrics` endpoint.
2. **`observability.operator.monitoring`** — Helm upgrade enabling `metrics.serviceMonitor`, `metrics.prometheusRule`, and `metrics.grafanaDashboard` with labels matching the Prometheus release.
3. **`observability.demo.workload`** — applies `config/samples` into `integration-tests` and sends HTTP traffic through `coraza-gateway` to exercise the sample WAF and generate metrics.
4. **`observability.demo.dataplane`** — feeds the WAF dataplane dashboard; see [below](#what-make-observabilitydemodataplane-does).

Prometheus/Grafana config: `config/observability/`. Demo orchestration is `make observability.*`; traffic seeding uses `hack/observability/seed-traffic.sh`, and the OpenTelemetry Operator install reuses `hack/kind_cluster.py`.

## What `make observability.demo.dataplane` does

`make observability.demo` runs it after the steps above. Run it alone to set the dataplane up again on a cluster that already has the rest of the demo; it stops if kube-prometheus-stack or the operator's Helm release is missing. It sets up the data the **WAF dataplane** dashboard reads, as [Monitoring WAF traffic]({{< relref "monitoring-waf-traffic" >}}) describes for your own cluster:

1. Installs the OpenTelemetry Operator (`OTEL_OPERATOR_VERSION`), the same way `make cluster.kind.otel` does.
2. Deploys the sample collector `docs/assets/samples/waf-collector.yaml` in `coraza-system`. It turns the Gateway's WAF access logs into `coraza_waf_*` metrics.
3. Runs `helm upgrade --reuse-values --set-string observability.collectorAddress=waf-collector.coraza-system.svc.cluster.local:4317`, which restarts the operator with the collector address.
4. Sets `spec.observability.mode: Enabled` on the demo Engine `coraza`, so the operator adds the `coraza-als-coraza` access-log EnvoyFilter to `coraza-gateway`.
5. Applies `config/observability/waf-collector-servicemonitor.yaml`, so Prometheus scrapes the collector. It sets `honorLabels: true`, which keeps the Engine's namespace in the `namespace` label the dashboard filters on.
6. Applies `config/observability/istio-gateway-podmonitor.yaml`, a demo-only PodMonitor that scrapes the Gateway pods' Istio and Envoy stats (`:15020/stats/prometheus`) for the **Istio traffic** and **Envoy internals** rows and the **Wasm VMs per pod (min)** and **Gateway 5xx ratio** stats. It is not part of the chart: Gateway pods publish no `coraza_waf_*` metrics, and a production cluster scrapes its Gateways its own way.
7. Waits for the Engine's `ObservabilityReady` condition, then seeds traffic with `hack/observability/seed-traffic.sh`. It seeds traffic again once Prometheus has scraped the first requests, because a rate needs a counter to grow between two scrapes. After the `helm upgrade`, the new operator pod waits for the leader-election lease, about 30 seconds, before the condition appears.

The panels fill within a scrape or two. The rates drop back to 0 about 5 minutes after the traffic stops; run `make observability.demo.workload` to send more. The **Rule analysis** row stays empty: no collector in this pipeline produces a per-rule metric. **Wasm module loads** can also be empty: Envoy removes those counters when it replaces the listener that loaded the module, as this target causes when it adds the access log.

## Production deployment

For production clusters with an existing Prometheus Operator installation:

```yaml
metrics:
  serviceMonitor:
    enabled: true
    additionalLabels:
      release: kube-prometheus-stack   # match your Prometheus release label
  prometheusRule:
    enabled: true
    additionalLabels:
      release: kube-prometheus-stack
  grafanaDashboard:
    enabled: true
    folder: "Coraza WAF"
```

Ensure Prometheus can authenticate to `/metrics` — see [Monitoring the operator with Prometheus]({{< relref "monitoring-prometheus" >}}).

Import dashboards manually by copying JSON from
`charts/coraza-kubernetes-operator/dashboards/` if you do not use the Grafana sidecar.

## Simulating alerts (manual)

The demo script does **not** intentionally degrade resources. To exercise
`PrometheusRule` alerts, validation metrics, and red overview stats manually:

### Validation metrics (Overview → Validation)

Apply a RuleSource with invalid SecLang syntax:

```bash
kubectl apply -f - <<'EOF'
apiVersion: waf.k8s.coraza.io/v1alpha1
kind: RuleSource
metadata:
  name: bad-rules
  namespace: integration-tests
spec:
  rules: |
    SecDefaultActionXPTO "INVALID"
EOF
```

Within one or two scrape intervals, **RuleSource validation rate** should show an
`invalid` series and **RuleSources degraded** in the health row should rise.
Delete the object to clear the signal:

```bash
kubectl delete rulesource bad-rules -n integration-tests
```

### CorazaEngineNotReady

```bash
kubectl apply -f - <<'EOF'
apiVersion: waf.k8s.coraza.io/v1alpha1
kind: Engine
metadata:
  name: broken-engine
  namespace: integration-tests
spec:
  ruleSet:
    name: default-ruleset
  target:
    type: Gateway
    name: nonexistent-gateway
    provider: Istio
  failurePolicy: fail
  driver:
    type: wasm
    wasm: {}
EOF
```

Wait ~5 minutes. The **Engines not ready** stat and `CorazaEngineNotReady` alert should fire.
Cleanup:

```bash
kubectl delete engine broken-engine -n integration-tests
```

### CorazaRuleSetNotReady

Create a RuleSet referencing a missing RuleSource:

```bash
kubectl apply -f - <<'EOF'
apiVersion: waf.k8s.coraza.io/v1alpha1
kind: RuleSet
metadata:
  name: broken-ruleset
  namespace: integration-tests
spec:
  sources:
    - name: does-not-exist
EOF
```

### CorazaReconcileErrorRateHigh

Apply a RuleSource with invalid SecLang syntax (validation may mark it degraded and
drive reconcile errors depending on timing).

## Cleanup

```bash
make observability.prometheus.undeploy
```

This removes the `monitoring` namespace and Prometheus RBAC. The Coraza operator and
KIND cluster remain (`make clean.cluster.kind` destroys the cluster).

The Gateway PodMonitor goes with the `monitoring` namespace. To also remove the rest of what
`make observability.demo.dataplane` added:

```bash
kubectl -n integration-tests patch engine coraza --type=merge \
  -p '{"spec":{"observability":{"mode":"Disabled"}}}'
helm upgrade coraza-kubernetes-operator charts/coraza-kubernetes-operator -n coraza-system \
  --reuse-values --set-string observability.collectorAddress=""
kubectl -n coraza-system delete servicemonitor waf-collector --ignore-not-found
kubectl delete -f docs/assets/samples/waf-collector.yaml --ignore-not-found
helm uninstall opentelemetry-operator -n opentelemetry-operator-system
```

## Makefile reference

| Target | Description |
|--------|-------------|
| `observability.demo` | Full demo orchestration, WAF dataplane included |
| `observability.demo.dataplane` | Feed the WAF dataplane dashboard (collector, Engine access logs, Gateway scrape); part of `observability.demo`, can run alone after it |
| `observability.prometheus.deploy` | Install kube-prometheus-stack only |
| `observability.prometheus.undeploy` | Remove monitoring stack |
| `observability.operator.monitoring` | Enable operator scrape + dashboards |
| `observability.demo.workload` | Apply demo CRs and seed traffic |
| `observability.grafana.port-forward` | Forward Grafana to localhost:3000 |
| `observability.dashboard.generate` | Regenerate dashboard JSON (Go generator) |
| `observability.dashboard.test` | Run generator unit and golden parity tests |
| `observability.dashboard.test-update` | Rewrite the golden files from the generator |
| `observability.dashboard.validate` | Go tests + chart JSON lint (metric refs, size budget) |

## Troubleshooting

**`make observability.demo` stops with `gateway HTTP not reachable`**

If the Gateway answers `403` with `RBAC: access denied` and its logs show
`Missing or unknown Proxy-Wasm ABI version`, the operator image contains the placeholder WASM module.
The demo Engine sets `failurePolicy: fail`, so the Gateway refuses all traffic until the module loads.
Download the module, rebuild the image, and restart the operator, because the chart uses
`imagePullPolicy: IfNotPresent`:

```bash
make wasm.release
make build.image cluster.load-images
kubectl --context kind-coraza-kubernetes-operator-integration -n coraza-system \
  rollout restart deployment/coraza-kubernetes-operator
make observability.demo
```

If you set `KIND_CLUSTER_NAME`, change the context to `kind-<name>`.

**Grafana shows empty panels**

- Confirm Prometheus target `coraza-system/coraza-kubernetes-operator/0` is UP in
  Prometheus → Status → Targets.
- Verify the operator Helm release has `metrics.serviceMonitor.enabled=true`.
- Wait 1–2 scrape intervals (30s) after seeding traffic.

**Empty WAF traffic panels on the WAF dataplane dashboard**

The collector chain is missing; `make observability.demo.dataplane` sets it up. Check each link:

- the collector runs: `kubectl -n coraza-system rollout status deployment/waf-collector`;
- the operator has its address: `helm get values coraza-kubernetes-operator -n coraza-system` shows `observability.collectorAddress`;
- the demo Engine `coraza` has `spec.observability.mode: Enabled` and reports `ObservabilityReady=True`;
- Prometheus scrapes the collector: target `serviceMonitor/coraza-system/waf-collector/0` is UP in Prometheus → Status → Targets.

**Empty Istio traffic and Envoy internals panels**

Nothing scrapes the Gateway pods: kube-prometheus-stack ignores their `prometheus.io/*` annotations.
`make observability.demo.dataplane` applies the demo PodMonitor `monitoring/istio-gateways`; check that
its target `podMonitor/monitoring/istio-gateways/0` is UP.

**`ObservabilityReady` takes a while after the Helm upgrade**

The upgraded operator pod waits for the leader-election lease, about 30 seconds, before it reconciles
Engines. `make observability.demo.dataplane` waits up to 5 minutes for the condition.

**Dashboards not in Grafana**

- Check ConfigMap `coraza-kubernetes-operator-dashboards` exists in `coraza-system`
  with label `grafana_dashboard=1`.
- Confirm Grafana sidecar logs in the `monitoring` namespace.

**401 on metrics scrape**

- Apply `config/observability/prometheus-rbac.yaml` (done automatically by
  `observability.prometheus.deploy`).
