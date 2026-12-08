# End-to-End (E2E) Tests

E2E tests validate the **data plane** by deploying Gateways, Coraza
Engines, RuleSets, and backend applications, then sending real HTTP
traffic via port-forwards to verify the WAF blocks malicious requests
and allows benign ones.

This differs from `/test/integration`, which focuses on control-plane
behavior (reconciliation, status updates).

## Prerequisites

- Active cluster with Gateway API CRDs and a Gateway controller
  (e.g. Istio)
- Coraza Operator deployed
- `KUBECONFIG` pointing to the target cluster

## Running

```bash
# Kind cluster
make test.e2e \
  KIND_CLUSTER_NAME=coraza-kubernetes-operator-integration \
  ISTIO_VERSION=1.30.3

# OpenShift (override default GatewayClass)
GATEWAY_CLASS=openshift-default make test.e2e
```

### Coraza upstream e2e suite

`TestE2E_CorazaUpstreamSuite` runs Coraza's connector e2e suite
(`github.com/corazawaf/coraza/v3/http/e2e`, at the version in `go.mod`)
against a Gateway whose Engine carries the suite's directives, with
go-httpbin behind it (`HTTPBIN_IMAGE` overrides the image). CI runs it in
the integration job, on the same KIND cluster, before the integration tests.

```bash
make test.e2e TEST_ARGS='-run ^TestE2E_CorazaUpstreamSuite$$'
```

### Central Istio ALS metrics

`TestCentralALSMetricsPipeline` validates the complete data-plane path:
Coraza Engine, WasmPlugin, Istio ALS, central OpenTelemetry Collector, and
the collector's Prometheus metrics endpoint. It requires a dedicated KIND
cluster with the OpenTelemetry Operator installed. The test applies the
collector fixture; the platform supplies an Istio-visible OTLP gRPC Service.

```bash
export KIND_CLUSTER_NAME=coraza-kubernetes-operator-integration
make cluster.kind.otel
kubectl config use-context "kind-${KIND_CLUSTER_NAME}"

make deploy HELM_EXTRA_ARGS='--set-string observability.collectorAddress=central-waf-als-collector.coraza-central-waf-telemetry.svc.cluster.local:4317'

make test.e2e \
  TEST_ARGS='-run ^TestCentralALSMetricsPipeline$$ -count=1 -v'
```

The test owns its minimal Kubernetes fixtures under
`test/e2e/testdata/central-als/`; it does not change MeshConfig, GatewayClass
annotations, or the operator Deployment.

Run the no-collector case separately against the default Helm values. It
asserts `Ready=True`, `ObservabilityReady=False` with
`CollectorNotConfigured`, no access-log EnvoyFilter, and working WAF
enforcement:

```bash
kubectl config use-context "kind-${KIND_CLUSTER_NAME}"
make deploy
make test.e2e \
  TEST_ARGS='-run ^TestCentralALSMetricsUnconfiguredDoesNotBlockWAF$$ -count=1 -v'
```
