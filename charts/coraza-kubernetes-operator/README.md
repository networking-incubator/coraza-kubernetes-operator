# coraza-kubernetes-operator Helm Chart

Deploys the [Coraza Kubernetes Operator](https://github.com/networking-incubator/coraza-kubernetes-operator) — declarative Web Application Firewall (WAF) support for Kubernetes Gateways.

> **Requires Kubernetes ≥1.32.0 or OpenShift Container Platform ≥4.20.** The `Chart.yaml` enforces this minimum via `kubeVersion`.


## Installation

### Helm repository (GitHub Pages)

After a version tag is pushed, CI publishes the packaged chart to the GitHub release and deploys the Helm repo index to [GitHub Pages](https://docs.github.com/en/pages) (source: GitHub Actions). Install from the hosted repo:

```bash
helm repo add coraza-kubernetes-operator https://networking-incubator.github.io/coraza-kubernetes-operator/
helm repo update
helm upgrade --install coraza-kubernetes-operator coraza-kubernetes-operator/coraza-kubernetes-operator \
  --namespace coraza-system \
  --create-namespace
```

Forks and other remotes use their own Pages URL: `https://<owner>.github.io/<repository>/`.

### OCI registry (GitHub Container Registry)

Install directly from GitHub Container Registry without adding a Helm repository:

```bash
helm upgrade --install coraza-kubernetes-operator \
  oci://ghcr.io/networking-incubator/charts/coraza-kubernetes-operator \
  --namespace coraza-system \
  --create-namespace
```

### Default (Kubernetes)

```bash
helm template coraza-kubernetes-operator \
  ./charts/coraza-kubernetes-operator \
  --namespace coraza-system \
  --include-crds
```

> **GitOps / static renders:** `helm template` cannot reuse the generated serving certificate (see [Serving certificate](#serving-certificate) below) — it mints a fresh CA on every render. Add `--set tls.generate=false` and provide `tls.existingSecret`.

### OpenShift

```bash
helm template coraza-kubernetes-operator \
  ./charts/coraza-kubernetes-operator \
  --namespace coraza-system \
  --include-crds \
  -f charts/coraza-kubernetes-operator/examples/openshift-values.yaml
```

When `openshift.enabled=true`, `runAsUser`, `fsGroup`, and `fsGroupChangePolicy` are omitted from the pod security context so OpenShift can inject its own UID via SCCs, and the serving certificate comes from the OpenShift service CA (see [Serving certificate](#serving-certificate)).

## Values

| Key                                                   | Type   | Default                                                   | Description                                                                                                 |
| ----------------------------------------------------- | ------ | --------------------------------------------------------- | ----------------------------------------------------------------------------------------------------------- |
| `replicas`                                            | int    | `1`                                                       | Number of operator replicas. A PodDisruptionBudget with `minAvailable: 1` is created automatically when > 1 |
| `image.repository`                                    | string | `ghcr.io/networking-incubator/coraza-kubernetes-operator` | Container image repository                                                                                  |
| `image.tag`                                           | string | `latest`                                                     | Container image tag                                                                                         |
| `image.pullPolicy`                                    | string | `IfNotPresent`                                            | Image pull policy                                                                                           |
| `imagePullSecrets`                                    | list   | `[]`                                                      | Image pull secrets                                                                                          |
| `resources.requests.cpu`                              | string | `10m`                                                     | CPU request                                                                                                 |
| `resources.requests.memory`                           | string | `512Mi`                                                   | Memory request                                                                                              |
| `resources.limits.cpu`                                | string | `500m`                                                    | CPU limit                                                                                                   |
| `resources.limits.memory`                             | string | `1Gi`                                                     | Memory limit; the operator sets its Go memory limit to 90% of it                                            |
| `metrics.enabled`                                     | bool   | `true`                                                    | Enable the controller-runtime metrics endpoint (HTTPS on port 8443)                                         |
| `metrics.certSecret`                                  | string | `""`                                                      | Name of a Secret with TLS cert/key for metrics. When empty, a self-signed certificate is generated          |
| `metrics.certName`                                    | string | `tls.crt`                                                 | Key name of the certificate file inside `certSecret`                                                        |
| `metrics.keyName`                                     | string | `tls.key`                                                 | Key name of the private key file inside `certSecret`                                                        |
| `metrics.caName`                                      | string | `""`                                                      | Key name of a CA certificate inside `certSecret` for ServiceMonitor TLS verification                        |
| `metrics.serviceMonitor.enabled`                      | bool   | `false`                                                   | Create a ServiceMonitor resource                                                                            |
| `metrics.serviceMonitor.additionalLabels`             | object | `{}`                                                      | Extra labels on ServiceMonitor metadata (e.g. `release: kube-prometheus-stack`)                             |
| `metrics.serviceMonitor.tokenSecretName`              | string | `""`                                                      | Existing Secret with a `token` key for scrape auth; empty: chart-created and token-controller-populated     |
| `metrics.prometheusRule.enabled`                      | bool   | `false`                                                   | Create PrometheusRule alerting and recording rules                                                            |
| `metrics.grafanaDashboard.enabled`                    | bool   | `false`                                                   | Create ConfigMap(s) with Grafana dashboard JSON for sidecar provisioning                                     |
| `metrics.grafanaDashboard.folder`                     | string | `Coraza WAF`                                              | Grafana folder annotation on dashboard ConfigMaps                                                           |
| `logging.development`                                 | bool   | `false`                                                   | Use console encoder with debug level (dev mode); when false, production flags below apply                   |
| `logging.encoder`                                     | string | `json`                                                    | Log encoding format (`json` or `console`). Only used when `development=false`                               |
| `logging.level`                                       | string | `info`                                                    | Minimum log level (`debug`, `info`, `error`). Only used when `development=false`                            |
| `logging.stacktraceLevel`                             | string | `error`                                                   | Minimum level for stack traces (`info`, `error`, `panic`). Only used when `development=false`               |
| `logging.timeEncoding`                                | string | `rfc3339nano`                                             | Timestamp format (`epoch`, `millis`, `nano`, `iso8601`, `rfc3339`, `rfc3339nano`). Only used when `development=false` |
| `crdCheckInterval`                                    | string | `10s`                                                     | Interval between API discovery checks while waiting for required CRDs before starting controllers           |
| `istio.revision`                                      | string | `""`                                                      | Istio control plane revision label; empty means no revision label on managed resources                      |
| `observability.collectorAddress`                      | string | `""`                                                      | Istio-visible OTLP gRPC Service address (`<service>.<namespace>.svc.<cluster-domain>:<port>`) for WAF access logs |
| `xds.authFailureRate`                                 | number | `10`                                                      | Failed ECDS authentication attempts allowed per second per peer IP; successful authentication does not consume the bucket |
| `xds.authFailureBurst`                                | int    | `1024`                                                    | Burst of failed ECDS authentication attempts per peer IP before the rate applies. It also bounds how many new streams from one peer IP can be in token review at once. The budget is per source address, so Gateways that share an address (host-network pods on one node, or pods behind NAT) share it, and a client on that address that sends many invalid tokens can delay those Gateways' reconnects until the budget refills; Gateways whose tokens are already cached are not affected |
| `xds.maxRequestBytes`                                 | int    | `262144`                                                  | Maximum size of one ECDS request from a Gateway; Envoy node metadata dominates the first request on a stream and grows with Gateway pod labels and annotations |
| `xds.writeTimeout`                                    | string | `30s`                                                     | Each 256 KiB of a response must be written within this time, and a whole ECDS response within it plus its size at 64 KiB/s, or the stream is reset; a connection whose writes make no progress for this long is closed with all its streams. Idle ECDS streams are not affected |
| `xds.maxConnectionsPerSource`                         | int    | `0`                                                       | Maximum connections from one source address that carry no admitted ECDS stream, such as module downloads; over it one of them is closed for the newest, one without a request first. 0 means a 16th of the stream limit. Connections that carry an admitted ECDS stream are never closed for room. How fair the rest is depends on how many source addresses hold such connections, Gateways included, not only flooding ones: when sources tie, a newcomer from another source closes the oldest connection without a request, which can be a Gateway's connection still in its handshake or before its first stream; a connection with a request in progress, under token review or downloading the module is closed only after idle ones. Host-network Gateway pods on one node share the node's address |
| `rulePolicy.deniedOperators`                          | list   | `[]`                                                      | Operator names (without `@`) tenants may not use in new or changed rules; matched case-insensitively, an alias is denied with its operator, an unsupported name fails startup |
| `rulePolicy.deniedDirectives`                         | list   | `[]`                                                      | Directive names tenants may not use in new or changed rules, and the `ctl` actions with the same effect; matched case-insensitively, an unsupported name fails startup |
| `rulePolicy.maxRequestBodyLimit`                      | int    | `16777216`                                                | Highest `SecRequestBodyLimit` accepted in new or changed rules, in bytes; at most 16777216 (the `envoy-coraza` ceiling). Below it, new or changed rule text also needs a `SecRequestBodyLimit` within it or `SecRequestBodyAccess Off` |
| `rulePolicy.responseBodyAccess`                       | string | `Allowed`                                                 | `Allowed` or `Denied`; `Denied` rejects `SecResponseBodyAccess On` in new or changed rules |
| `rulePolicy.maxRules`                                 | int    | `20000`                                                   | Most rules one RuleSet may hold (`--rule-max-rules`); applies to every RuleSet |
| `tls.existingSecret`                                  | string | `""`                                                      | Existing Secret with `ca.crt`, `tls.crt`, and `tls.key` for the ECDS/WASM endpoint. Required for Argo CD and static-manifest installs |
| `tls.generate`                                        | bool   | `true`                                                    | Generate a self-signed serving certificate (365-day CA and leaf) when `tls.existingSecret` is empty. Reuse across upgrades via `lookup` works only with `helm install`/`helm upgrade`; set to `false` for `helm template`, `--dry-run`, and Argo CD. Flux HelmRelease uses `helm install`/`helm upgrade`, so the certificate is reused |
| `tls.sans`                                            | list   | `[]`                                                      | Extra DNS SANs added when the serving certificate is generated. Changing this list does not update a reused Secret; rotate the certificate and restart the operator before using a newly added hostname. |
| `tls.serviceCA.enabled`                               | bool   | `null`                                                    | Use the OpenShift service CA for the serving certificate (`serving-cert-secret-name` on the Service, `inject-cabundle` ConfigMap for the CA). `null` follows `openshift.enabled` unless `tls.existingSecret` is set. Takes precedence over `tls.generate` |
| `tls.selfSigned.enabled`                              | bool   | `false`                                                   | Let the operator mint a CA and serving certificate **in memory** at startup. Nothing is stored and nothing is renewed, so a restart mints a new CA and the mode only works at `replicas: 1`. Not for production: it exists for OLM bundles on vanilla Kubernetes, where no issuer is available. Takes precedence over `tls.serviceCA.enabled` and `tls.generate`; incompatible with `tls.existingSecret` |
| `defaultWasmImage`                                    | string | `""`                                                      | Deprecated and ignored. Use the bundled module or `spec.driver.wasm.url` with `sha256`. |
| `createNamespace`                                     | bool   | `true`                                                    | Manage the release namespace with Pod Security Standard labels. Requires `--create-namespace` on first install |
| `openshift.enabled`                                   | bool   | `false`                                                   | Omit UID/fsGroup from pod security context for OpenShift SCC compatibility, and default `tls.serviceCA.enabled` on |
| `podSecurityStandard.version`                         | string | `latest`                                                  | Kubernetes version for Pod Security Standard labels (`latest` or `vX.YZ`)                                    |
| **Kubernetes version**                                | string | `1.32+`                                                   | Minimum cluster version required by this chart                                                              |
| `nodeSelector`                                        | object | `{}`                                                      | Node selector constraints                                                                                   |
| `tolerations`                                         | list   | `[]`                                                      | Tolerations                                                                                                 |
| `affinity`                                            | object | `{}`                                                      | Affinity rules                                                                                              |
| `topologySpreadConstraints`                           | list   | `[]`                                                      | Topology spread constraints for pod scheduling                                                              |
| `networkPolicy.egress.enabled`                        | bool   | `false`                                                   | Restrict the operator's egress to the Kubernetes API server                                                 |
| `networkPolicy.egress.apiServer.cidrs`                | list   | `[]`                                                      | API server endpoint addresses in CIDR form (usually `/32` or `/128`); read from the `kubernetes` EndpointSlice when empty |
| `networkPolicy.egress.apiServer.ports`                | list   | `[6443, 443]`                                             | API server endpoint ports allowed by the egress rule (at least one); the EndpointSlice ports are added when the addresses are read from it |

For per-Engine WAF traffic metrics, deploy an OpenTelemetry collector, set
`observability.collectorAddress` to its OTLP gRPC Service, and set
`spec.observability.mode: Enabled` on the Engine. See
[Monitoring WAF traffic](https://github.com/networking-incubator/coraza-kubernetes-operator/blob/main/docs/content/howto/monitoring-waf-traffic.md)
and the [collector manifest](https://github.com/networking-incubator/coraza-kubernetes-operator/blob/main/docs/assets/samples/waf-collector.yaml).

### Serving certificate

The ECDS and WASM asset endpoint is served over TLS. The chart has four modes:

- **OpenShift service CA (default with `openshift.enabled=true`, `tls.serviceCA.enabled`):** the operator Service is annotated with `service.beta.openshift.io/serving-cert-secret-name`, so OpenShift issues and renews `tls.crt`/`tls.key` into `<release>-service-ca-cert`; a `<release>-service-ca` ConfigMap annotated `service.beta.openshift.io/inject-cabundle: "true"` provides the CA, mounted at `/etc/coraza-ca`. Helm renders no key material, so this is also safe for `helm template` and GitOps. Restart the operator after the service CA itself rotates. Upgrading an existing OpenShift release switches it to the service CA; set `tls.serviceCA.enabled=false` to keep the generated certificate.

- **`helm install` / `helm upgrade` (default, `tls.generate=true`):** Helm generates a self-signed CA and leaf certificate, both valid for **365 days**, into `<release>-serving-cert`, and reuses that Secret on later upgrades via `lookup`. Reuse — and therefore a stable CA — is a `helm install`/`helm upgrade` behavior only.
- **`tls.existingSecret` / `tls.generate=false`:** the chart creates no certificate; the named Secret (keys `ca.crt`, `tls.crt`, `tls.key`) must already exist in the release namespace.
- **Operator-minted, in memory (`tls.selfSigned.enabled=true`), not for production:** the operator mints a CA and a serving certificate at startup and keeps both in the process. No Secret, no file on disk, no renewal and no rotation; the material dies with the pod. Needs neither Helm nor a cluster issuer, so it is safe for `helm template` and GitOps, and it is what the OLM bundle uses, because a bundle installed on vanilla Kubernetes has no service CA to issue anything. Two consequences follow from there being nothing to persist: a restart mints a new CA, so the operator re-renders every EnvoyFilter and Gateways fail ECDS TLS until they pick it up; and each replica mints its own CA while only one is published, so the mode works at `replicas: 1` only. Use cert-manager or the OpenShift service CA wherever either is available. Takes precedence over the two modes above; incompatible with `tls.existingSecret`.

#### GitOps (Argo CD) and static renders

`lookup` returns nothing under `helm template`, `--dry-run`, and the server-side renders performed by Argo CD. With `tls.generate=true` such a pipeline takes the generate branch and **mints a fresh CA on every sync**. The Gateway trust bundle is inlined into the EnvoyFilter and only updates when the CA hash changes, so proxies end up trusting the old CA while the operator serves the new leaf: every ECDS stream fails TLS and, with the fail-closed bootstrap, Gateways return 503s. Flux HelmRelease uses `helm install`/`helm upgrade`, so `lookup` works and the certificate is reused.

Argo CD, `helm template`, and static-manifest installs must instead:

1. Set `tls.generate=false` (and `tls.existingSecret` to the Secret's name).
2. Provide the Secret out-of-band — created manually, by your platform tooling, or by a certificate manager such as cert-manager (a `Certificate` + `Issuer`, not a chart-managed resource; the chart adds no cert-manager dependency).

#### Rotation

Gateways reject an expired certificate, so rotate before it expires. The operator reports upcoming expiry through the `coraza_xds_serving_cert_not_after_seconds` and `coraza_xds_ca_not_after_seconds` metrics, its logs, and the `CorazaXDSCertificateExpiringSoon` and `CorazaXDSCertificateExpired` alerts (see the monitoring guide in the documentation); expiry does not affect operator readiness. The `coraza_xds_serving_cert_verified` metric and the `CorazaXDSServingCertificateUnverified` alert report when the CA bundle a pod cached no longer verifies its serving certificate, for example after the certificate is reissued under a new CA, unless `tls.crt` carries the new CA signed by the old one; restart the operator Deployment to reload the CA. If `CorazaXDSCertificateExpired` fires and the CA on disk was already rotated, restart the operator Deployment to reload it, because the operator caches the CA it first reads.

The generated certificate is reused until the Secret is deleted, so it expires after 365 days even across upgrades. Changing `tls.sans` does not update the reused certificate: to use a newly added hostname, rotate the certificate first. For a Helm-generated certificate, delete `<chart-fullname>-serving-cert` and re-run `helm upgrade`. For `tls.existingSecret`, replace the Secret with a certificate containing the new SAN. Then restart the operator before using the hostname:

```bash
helm_release=coraza-kubernetes-operator
deployment=$(kubectl -n coraza-system get deployments \
  -l "app.kubernetes.io/instance=${helm_release},control-plane=coraza-controller-manager" \
  -o jsonpath='{.items[0].metadata.name}')
kubectl -n coraza-system rollout restart "deployment/${deployment}"
```

Set `helm_release` to your release name. The selector discovers the chart-rendered Deployment fullname rather than assuming it equals the release name. The operator reads `ca.crt` only at startup and inlines it into every EnvoyFilter, so after a CA change this restart publishes the new trust bundle. A leaf-only renewal under the same CA does not change the trust bundle.

An Engine whose RuleSet is `Degraded` (or whose inputs are unavailable) returns before applying its EnvoyFilter, so the restart does not publish the new CA for it and new Gateway connections can fail TLS. Repair those RuleSets, then confirm each EnvoyFilter carries the new `waf.k8s.coraza.io/ca-hash` annotation.

Static manifests built with `make build.installer` or `make release.manifests` disable generation (`tls.generate=false`) so no private key is published. Before applying one of those manifests, create the serving Secret named `coraza-kubernetes-operator-serving-cert` (the default `<release-fullname>-serving-cert`) in the release namespace with keys `ca.crt`, `tls.crt`, and `tls.key`, as described above.

### Restricting operator egress

The operator only connects to the Kubernetes API server. With `networkPolicy.egress.enabled=true` the operator NetworkPolicy also limits egress to `networkPolicy.egress.apiServer.cidrs` on `networkPolicy.egress.apiServer.ports`; no DNS rule is added. The addresses must be the API server endpoints (the `kubernetes` EndpointSlice in the `default` namespace), not the Service ClusterIP. When `cidrs` is empty, `helm install`/`helm upgrade` read them from that EndpointSlice; `helm template` and GitOps renderers cannot, so set `cidrs` explicitly. See the [Helm values reference](https://github.com/networking-incubator/coraza-kubernetes-operator/blob/main/docs/content/reference/helm-values.md) for how to find the endpoints on OpenShift and managed clusters. It is off by default: leave it off when the API server runs outside the cluster behind addresses that change (for example a hosted control plane), because a stale address cuts the operator off. CNIs differ in how they match API server traffic, so verify the policy with the cluster's CNI before enabling it.

## Metrics

The metrics endpoint is always served over HTTPS on port **8443** with TLS 1.3 and requires authentication via [controller-runtime authentication/authorization filters](https://pkg.go.dev/sigs.k8s.io/controller-runtime/pkg/metrics/filters).

### Self-signed certificates (default)

When `metrics.certSecret` is empty, controller-runtime generates a self-signed certificate automatically. No extra configuration is needed.

### User-provided certificates

To use your own TLS certificate, create a Secret containing the certificate and key, then reference it:

```yaml
metrics:
  certSecret: my-metrics-tls
  certName: tls.crt    # key name inside the secret
  keyName: tls.key      # key name inside the secret
  caName: ca.crt        # optional: CA for ServiceMonitor TLS verification
```

### Prometheus RBAC

The metrics endpoint enforces Kubernetes authentication: every scrape must present
a ServiceAccount token, and that ServiceAccount must be allowed to `GET /metrics`.

When `metrics.serviceMonitor.enabled=true`, the chart provisions this end to end: a
dedicated `<release>-<chart>-metrics-reader` ServiceAccount, a ClusterRole and
ClusterRoleBinding allowing `GET /metrics` (`nonResourceURLs`), and an empty Secret
that the cluster's token controller populates with a token. The ServiceMonitor
presents that token via `spec.endpoints[].authorization.credentials` — never
`bearerTokenFile`, which OpenShift's monitoring stack rejects outright
(`PrometheusOperatorRejectedResources`) and which would otherwise hand the scrape
target the Prometheus pod's own token.

To supply the token Secret yourself (e.g. synced by External Secrets Operator), set
`metrics.serviceMonitor.tokenSecretName` to an existing Secret containing a `token`
key; the chart then creates only the ServiceAccount and RBAC. Note that the
chart's ClusterRoleBinding grants access to the generated ServiceAccount only:
the token in the Secret must be issued for that same ServiceAccount
(`<release>-<chart>-metrics-reader`), or its identity must receive a separate
`GET /metrics` grant.

If you scrape the endpoint without the chart's ServiceMonitor (custom scrape
config), create the RBAC for your Prometheus ServiceAccount yourself:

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
    name: prometheus  # adjust to your Prometheus SA
    namespace: monitoring
```

### Grafana dashboards

When `metrics.grafanaDashboard.enabled=true` **and** `metrics.prometheusRule.enabled=true`,
the chart deploys ConfigMaps labeled `grafana_dashboard=1` containing **Coraza Operator —
Overview**, **Coraza Operator — Resources** and **Coraza Operator — WAF dataplane** dashboards.
Health summary panels query recording rules from the chart PrometheusRule; enabling dashboards
without PrometheusRule is not supported. The WAF dataplane dashboard also needs a scrape of the
WAF access-log collector (see [Monitoring WAF traffic](https://github.com/networking-incubator/coraza-kubernetes-operator/blob/main/docs/content/howto/monitoring-waf-traffic.md))
and reads the platform's own Istio, Envoy and cAdvisor metrics. Compatible with the
kube-prometheus-stack Grafana sidecar.

See [Operator dashboards demo on KIND](https://github.com/networking-incubator/coraza-kubernetes-operator/blob/main/docs/content/howto/observability-demo.md) for a local walkthrough.
