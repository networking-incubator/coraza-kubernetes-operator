# Local observability stack (KIND demo)

Static config for the optional Prometheus/Grafana layer used by `make observability.demo`, and for the WAF dataplane layer that `make observability.demo.dataplane` adds on top of it.

| File | Purpose |
|------|---------|
| `kube-prometheus-stack-values.yaml` | Helm values for [kube-prometheus-stack](https://github.com/prometheus-community/helm-charts/tree/main/charts/kube-prometheus-stack) |
| `prometheus-rbac.yaml` | Lets Prometheus scrape the operator's authenticated `/metrics` endpoint |
| `waf-collector-servicemonitor.yaml` | Scrapes `coraza_waf_*` from the WAF access-log collector (`docs/assets/samples/waf-collector.yaml`), with `honorLabels: true` |
| `istio-gateway-podmonitor.yaml` | Demo only: scrapes the Gateway pods' Istio and Envoy stats for the WAF dataplane dashboard's Istio and Envoy panels. Not a chart resource |

The Makefile fills in the `PLACEHOLDER_*` values when it applies these files.

Orchestration: `make observability.demo` and `make observability.demo.dataplane` (all steps are Makefile targets; traffic seeding uses `hack/observability/seed-traffic.sh`).
