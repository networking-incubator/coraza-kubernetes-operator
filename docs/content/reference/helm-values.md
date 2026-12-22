---
title: "Helm Chart Values"
linkTitle: "Helm Chart Values"
weight: 20
description: "Complete reference for Helm chart configuration values."
---

The Coraza Kubernetes Operator Helm chart is located at `charts/coraza-kubernetes-operator/`.

## Values Reference

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `replicas` | int | `1` | Number of operator replicas. A PodDisruptionBudget with `minAvailable: 1` is created automatically when greater than 1. |
| `image.repository` | string | `ghcr.io/networking-incubator/coraza-kubernetes-operator` | Container image repository. |
| `image.tag` | string | `latest` | Container image tag. |
| `image.pullPolicy` | string | `IfNotPresent` | Image pull policy. |
| `imagePullSecrets` | list | `[]` | Image pull secrets for private registries. |
| `resources.requests.cpu` | string | `10m` | CPU request. |
| `resources.requests.memory` | string | `512Mi` | Memory request. See [Sizing the operator](#sizing-the-operator). |
| `resources.limits.cpu` | string | `500m` | CPU limit. |
| `resources.limits.memory` | string | `1Gi` | Memory limit. The operator sets its Go memory limit to 90% of it. See [Sizing the operator](#sizing-the-operator). |
| `metrics.enabled` | bool | `true` | Enable the controller-runtime metrics endpoint (HTTPS on port 8443). |
| `metrics.certSecret` | string | `""` | Name of a Secret with TLS cert/key for metrics. When empty, a self-signed certificate is generated. |
| `metrics.certName` | string | `tls.crt` | Key name of the certificate file inside `certSecret`. |
| `metrics.keyName` | string | `tls.key` | Key name of the private key file inside `certSecret`. |
| `metrics.caName` | string | `""` | Key name of a CA certificate inside `certSecret` for ServiceMonitor TLS verification. |
| `metrics.serviceMonitor.enabled` | bool | `false` | Create a Prometheus ServiceMonitor resource. |
| `logging.development` | bool | `false` | Use console encoder with debug level (development mode). When false, the production settings below apply. |
| `logging.encoder` | string | `json` | Log encoding format (`json` or `console`). Only used when `development` is false. |
| `logging.level` | string | `info` | Minimum log level (`debug`, `info`, `error`). Only used when `development` is false. |
| `logging.stacktraceLevel` | string | `error` | Minimum level for stack traces (`info`, `error`, `panic`). Only used when `development` is false. |
| `logging.timeEncoding` | string | `rfc3339nano` | Timestamp format (`epoch`, `millis`, `nano`, `iso8601`, `rfc3339`, `rfc3339nano`). Only used when `development` is false. |
| `crdCheckInterval` | string | `10s` | Interval between API discovery checks while waiting for required CRDs before starting controllers. |
| `istio.revision` | string | `""` | Istio control plane revision label. When empty, no revision label is set on managed resources. |
| `observability.collectorAddress` | string | `""` | Istio-visible OTLP gRPC Service address in `<service>.<namespace>.svc.<cluster-domain>:<port>` form. Required only for observability-enabled Engines; see [Monitoring WAF traffic]({{< relref "../howto/monitoring-waf-traffic" >}}). |
| `xds.authFailureRate` | number | `10` | Failed ECDS authentication attempts allowed per second per peer IP. Successful authentication does not consume the bucket. |
| `xds.authFailureBurst` | int | `1024` | Burst of failed ECDS authentication attempts per peer IP before the rate applies. It also bounds how many new streams from one peer IP can be in token review at once. The budget is per source address, so Gateways that share an address (host-network pods on one node, or pods behind NAT) share it, and a client on that address that sends many invalid tokens can delay those Gateways' reconnects until the budget refills; Gateways whose tokens are already cached are not affected. |
| `xds.maxRequestBytes` | int | `262144` | Maximum size in bytes of one ECDS request from a Gateway. Envoy's node metadata dominates the first request on a stream (about 47 KB for an Istio Gateway) and grows with the Gateway pod's labels and annotations; a Gateway whose requests exceed the limit stays on its bootstrap policy. |
| `xds.writeTimeout` | string | `30s` | Each 256 KiB of a response to an ECDS or WASM asset client must be written within this time, and a whole ECDS response within it plus its size at 64 KiB/s; otherwise the stream is reset. A connection whose writes make no progress for this long is closed with all its streams. Idle ECDS streams between updates are not affected; a connection idle for a minute is pinged and closed if it does not answer within 15s. |
| `xds.maxConnectionsPerSource` | int | `0` | Maximum connections from one source address that carry no admitted ECDS stream, such as module downloads; over it one of them is closed for the newest, one without a request first. `0` means a 16th of the stream limit. Connections that carry an admitted ECDS stream are never closed for room. How fair the rest is depends on how many source addresses hold such connections, Gateways included, not only flooding ones: when sources tie, a newcomer from another source closes the oldest connection without a request, which can be a Gateway's connection still in its handshake or before its first stream; a connection with a request in progress, under token review or downloading the module is closed only after idle ones. Host-network Gateway pods on one node share the node's address. Under connection pressure a module download in progress can be closed this way; Envoy retries it. |
| `rulePolicy.deniedOperators` | list | `[]` | Operator names (without `@`) tenants may not use in new or changed rules. Matched case-insensitively; an alias is denied with its operator. An operator `envoy-coraza` does not support fails startup. |
| `rulePolicy.deniedDirectives` | list | `[]` | Directive names tenants may not use in new or changed rules, and the `ctl` actions with the same effect. Matched case-insensitively; a directive `envoy-coraza` does not support fails startup. |
| `rulePolicy.maxRequestBodyLimit` | int | `16777216` | Highest `SecRequestBodyLimit` accepted in new or changed rules, in bytes; at most 16777216, the `envoy-coraza` ceiling. Below it, new or changed rule text also needs a `SecRequestBodyLimit` within it or `SecRequestBodyAccess Off`, because `envoy-coraza` turns request body access on with a 16777216 limit by default. |
| `rulePolicy.responseBodyAccess` | string | `Allowed` | `Allowed` or `Denied`. `Denied` rejects `SecResponseBodyAccess On` in new or changed rules. |
| `rulePolicy.maxRules` | int | `20000` | Most rules one RuleSet may hold; see `--rule-max-rules` in [Operator CLI Flags]({{< relref "operator-cli-flags" >}}). Applies to every RuleSet. |
| `tls.existingSecret` | string | `""` | Existing Secret with `ca.crt`, `tls.crt`, and `tls.key` for the ECDS/WASM endpoint. When set, the chart creates no serving Secret. Required for Argo CD and static-manifest installs. |
| `tls.generate` | bool | `true` | Generate a self-signed serving certificate (365-day CA and leaf) when `tls.existingSecret` is empty. Reuse across upgrades via `lookup` works only with `helm install`/`helm upgrade`; set to `false` for `helm template`, `--dry-run`, and Argo CD, which cannot reuse the Secret and would regenerate the CA on every sync. Flux HelmRelease uses `helm install`/`helm upgrade`, so the certificate is reused. |
| `tls.sans` | list | `[]` | Extra DNS SANs added when the serving certificate is generated. Changing this list does not update a reused Secret; rotate the certificate and restart the operator before using a newly added hostname. |
| `tls.serviceCA.enabled` | bool | `null` | Take the serving certificate from the OpenShift service CA: the operator Service is annotated with `service.beta.openshift.io/serving-cert-secret-name` and a `<fullname>-service-ca` ConfigMap with `service.beta.openshift.io/inject-cabundle: "true"` supplies the CA. `null` follows `openshift.enabled` unless `tls.existingSecret` is set; `true`/`false` force it. Takes precedence over `tls.generate`. Incompatible with `tls.existingSecret`, `tls.sans`, and custom `tls.certName`/`keyName`/`caName`. See [OpenShift service CA](#openshift-service-ca). |
| `tls.selfSigned.enabled` | bool | `false` | Let the operator mint and renew its own CA and serving certificate at startup, keeping them in a Secret it owns and writing them to an emptyDir mounted at `/etc/coraza-tls`. Needs neither Helm nor a cluster certificate issuer, so it is the only mode that works for OLM bundles and static manifests on vanilla Kubernetes. Takes precedence over `tls.serviceCA.enabled` and `tls.generate`. Incompatible with `tls.existingSecret`. See [Operator-minted certificate](#operator-minted-certificate). |
| `tls.selfSigned.secretName` | string | `""` | Secret the operator creates and renews when `tls.selfSigned.enabled` is on. Empty uses `<chart-fullname>-xds-cert`, for example `coraza-test-coraza-kubernetes-operator-xds-cert` for release `coraza-test`. Must not name a Secret written by anything else: the operator overwrites it on renewal. |
| `networkPolicy.egress.enabled` | bool | `false` | Restrict the operator's egress to the Kubernetes API server. Adds `Egress` to the operator NetworkPolicy with one rule for `apiServer.cidrs` on `apiServer.ports`. No DNS rule is added. |
| `networkPolicy.egress.apiServer.cidrs` | list | `[]` | API server endpoint addresses in CIDR form (usually `/32` or `/128`). When empty, `helm install`/`helm upgrade` read them from the `kubernetes` EndpointSlice in the `default` namespace; if none are found, rendering fails. Set explicitly for `helm template` and GitOps renderers. |
| `networkPolicy.egress.apiServer.ports` | list | `[6443, 443]` | API server endpoint ports allowed by the egress rule; at least one is required. When the addresses are read from the `kubernetes` EndpointSlice, its ports are allowed too. |
| `defaultWasmImage` | string | `""` | Deprecated and ignored. Use the bundled module or `spec.driver.wasm.url` with `sha256`. |
| `createNamespace` | bool | `true` | Manage the release namespace with Pod Security Standard labels. Requires `--create-namespace` on first install. |
| `openshift.enabled` | bool | `false` | Omit `runAsUser`, `fsGroup`, and `fsGroupChangePolicy` from the pod security context for OpenShift SCC compatibility. Also turns on `tls.serviceCA.enabled` unless that is set explicitly or `tls.existingSecret` is set. |
| `podSecurityStandard.version` | string | `latest` | Kubernetes version for Pod Security Standard labels (`latest` or `vX.YZ`). |
| `nodeSelector` | object | `{}` | Node selector constraints. |
| `tolerations` | list | `[]` | Tolerations. |
| `affinity` | object | `{}` | Affinity rules. |
| `topologySpreadConstraints` | list | `[]` | Topology spread constraints for pod scheduling. |

## ECDS stream limits

The chart keeps the operator's default ECDS stream limits; see [Operator CLI flags]({{< relref "operator-cli-flags" >}}). A Gateway pod may hold 4 streams and a ServiceAccount 4 per Gateway pod running as it plus 16, at most `--xds-max-streams-per-identity`; separately, and not bounded by that flag, the ServiceAccounts of one namespace together may hold 4 per Gateway pod counted there plus 16. The namespace allowance counts pods that carry the Gateway's label, are Running and not being deleted, are controlled by a ReplicaSet or Deployment, and name an existing ServiceAccount, so many namespaces each with Gateways and Engines, or many running pods, can still use most of a replica's streams; cluster administrators bound that with ResourceQuota and by who may create Engines. A Gateway scaled to more than about three times its counted pods before the pod count refreshes can see brief refusals, which Envoy retries.

## Cluster rule policy

The `rulePolicy` values narrow what tenants may use in rule text. They apply to new or changed RuleSet content only; see [Rule Processing]({{< relref "../explanation/rule-processing#cluster-rule-policy" >}}).

```yaml
rulePolicy:
  deniedOperators: [pmFromFile, ipMatchFromFile]
  deniedDirectives: [SecRuleEngine]
  maxRequestBodyLimit: 1048576
  responseBodyAccess: Denied
```

## Sizing the operator

Every replica's informer cache holds RuleSource and RuleData objects in the cluster. The operator compiles one RuleSet at a time, but the independent RuleSource controller can compile a RuleSource for validation at the same time. Budget for:

- **Steady state:** the informer-cached rule text and RuleData (about 1 byte of memory per byte stored; the kubectl last-applied annotation and managed fields are not cached), plus one published configuration per Engine and a runtime baseline. Size this for the total rule and data content and the number of Engines.
- **One RuleSet compile:** its cost depends on the shape of the rules, not only on their size, and the content limits bound what can be delivered rather than what a compile costs. Measured on a kind cluster: a maximal CRS-shaped RuleSet peaked at 492 to 556 MiB of container memory, with up to about 350 MiB of live heap. The rule limit refuses RuleSets of many small rules; the costliest shape within it, rules with long inline `@pm` lists, reached about 400 MiB of live heap and took about 18 s at 500m of CPU. Regular expressions that expand when compiled are not bounded yet. Without a memory limit the heap grows further.
- **Overlapping RuleSource validation:** leave extra headroom for a RuleSource compile that runs alongside a RuleSet compile. The measurements above are for RuleSet compiles.

The `1Gi` memory limit leaves room for one maximal CRS-shaped compile alongside operator overhead; the `512Mi` request is used for scheduling, not as a usage cap. The operator sets the Go runtime memory limit to 90% of `resources.limits.memory`, read from the `MEMORY_LIMIT_BYTES` environment variable when the container starts (an explicit `GOMEMLIMIT` takes precedence), so the garbage collector works harder before the container reaches its limit; it does not cap the live heap. Because the value is read at start, the chart's `resizePolicy` restarts the container on an in-place memory resize. Without a memory limit, Kubernetes passes the node's allocatable memory instead. Raise the limit when tenants store many large RuleSources.

Because every replica's informer cache holds every rule object, and every RuleSet change can start a compile, cluster administrators should bound how many of each a tenant can create with a `ResourceQuota` in each tenant namespace, for example:

```yaml
apiVersion: v1
kind: ResourceQuota
metadata:
  name: coraza-rule-objects
  namespace: tenant-a
spec:
  hard:
    count/rulesets.waf.k8s.coraza.io: "10"
    count/rulesources.waf.k8s.coraza.io: "100"
    count/ruledata.waf.k8s.coraza.io: "20"
```

## Serving certificate and GitOps

The chart's default `tls.generate=true` mints a self-signed CA and leaf (365-day lifetime) and reuses the generated Secret across upgrades via `lookup`. That reuse is a **`helm install`/`helm upgrade` behavior only**: `helm template`, `--dry-run`, and Argo CD (which renders server-side without cluster access for template functions) regenerate the CA on every render, which breaks the Gateway trust bundle inlined into EnvoyFilters and causes ECDS TLS failures. Flux HelmRelease uses `helm install`/`helm upgrade`, so `lookup` works and the certificate is reused.

For Argo CD, `helm template`, and static-manifest installs, set `tls.generate=false` and provide the serving Secret out-of-band — via `tls.existingSecret`, platform tooling, or a certificate manager such as cert-manager (the chart itself adds no cert-manager dependency). Rotate a helm-managed certificate by deleting the generated Secret and re-running `helm upgrade`. Changing `tls.sans` does not update a reused Secret; rotate the certificate and restart the chart-rendered Deployment before using a newly added hostname. A new CA requires this restart so EnvoyFilters receive the new trust bundle; a leaf-only renewal does not.

Rotate before expiry: Gateways reject an expired certificate. The operator reports upcoming expiry through metrics, logs and alerts (see [xDS serving certificate]({{< relref "../howto/monitoring-prometheus#xds-serving-certificate" >}})); expiry does not affect operator readiness.

### Operator-minted certificate

`tls.selfSigned.enabled=true` moves the job into the operator: at startup it mints a CA and a serving certificate, stores both in the Secret named by `tls.selfSigned.secretName` (default `<chart-fullname>-xds-cert`, for example `coraza-test-coraza-kubernetes-operator-xds-cert` for release `coraza-test`), and writes them to an emptyDir the Deployment mounts at `/etc/coraza-tls`. Helm renders no key material and the cluster issues nothing, so this is the only mode that works with no certificate issuer present at all — which is what an OLM bundle on vanilla Kubernetes has. It is what the published bundle uses.

The Secret, not the local copy, is the source of truth. Every replica reads the same one, so they all serve a chain that verifies against the single CA published to Gateways; a replica that loses the race to create or renew adopts the winner's material rather than overwriting it. Renewal is a compare-and-swap on the stored `resourceVersion`.

| Lifetime | Value | On expiry |
|---|---|---|
| CA | 10 years | Replaced wholesale; every Engine re-renders its EnvoyFilter to publish the new bundle |
| Serving certificate | 1 year | Renewed under the same CA 30 days ahead, checked every 12 hours. Gateways see no change |

The certificate covers every form of the operator Service name (`<fullname>`, `.<namespace>`, `.svc`, `.svc.cluster.local`), the `--xds-advertise-address` host, `localhost` and the loopback addresses. Add more with `tls.sans`, which is passed through as `--xds-self-signed-dns-names`.

**Adding** a name takes effect on its own, unlike the Helm-generated mode: the operator sees that the stored certificate no longer covers every configured name and renews it under the same CA. **Removing** one does not. The operator only checks that the configured names are covered, and tolerates extra ones, so a removed name stays on the certificate until the next renewal — up to a year. To retire a name sooner, force a renewal as below.

To force a leaf renewal, blank the stored certificate and let the operator sign a new one under the same CA. Use the Secret named by `tls.selfSigned.secretName`, or its fullname-based default if that value is empty:

```bash
kubectl patch secret <secret-name> -n <namespace> --type merge -p '{"data":{"tls.crt":""}}'
```

Set the value empty rather than removing the key: Kubernetes rejects a `kubernetes.io/tls` Secret that has no `tls.crt`. The operator picks it up on its next 12-hour pass, or immediately on restart. The CA is untouched, so Gateways notice nothing — unless the CA is itself inside its last 30 days, in which case see the exception below.

**Replacing the CA needs a restart, and a restart alone will not do it.** A running operator never mints a CA; it reports an error on each pass instead. That is deliberate: the listener caches the CA bundle it read at startup and the Engine reconciler publishes that copy into every EnvoyFilter, so a replica that quietly switched CAs would serve a chain its own Gateways could not verify, with nothing to retract it. For the same reason a running replica refuses material whose CA another replica replaced.

A restart only mints a CA when the stored one is missing or unusable — otherwise startup finds the stored material valid and keeps it. So the two cases differ:

- **Intentional rotation.** Delete the Secret (or blank its `ca.crt` and `ca.key`), then restart every replica. One mints the new CA and the rest adopt it.
- **Recovery after the Secret was lost.** Restart every replica. Nothing else is needed; the first one to start mints a new CA.
- **The CA's last 30 days.** The stored CA can no longer sign a certificate that outlives the renewal window, so it counts as unusable. A running replica stops renewing the leaf and reports an error on every pass; a restart replaces the CA even though it has not expired. Treat a restart in this window as a CA rotation, and watch `coraza_xds_ca_not_after_seconds` so it does not come as a surprise.

Restart the replicas in quick succession. Once one has minted a new CA, the others refuse the new material until they restart too, and keep serving under the old one. Either way, let the Engines reconcile afterwards to publish the new bundle; Gateways fail ECDS TLS until they receive it.

This mode needs `get`, `create` and `update` on Secrets in the release namespace. The chart's Role grants them.

### OpenShift service CA

With `openshift.enabled=true` the chart hands the certificate to the OpenShift service CA instead of generating one (`tls.serviceCA.enabled`):

| Object | Annotation | What the service CA does | Operator reads |
|---|---|---|---|
| Service `<fullname>` | `service.beta.openshift.io/serving-cert-secret-name: <fullname>-service-ca-cert` | Issues `tls.crt`/`tls.key` for `<fullname>.<namespace>.svc` and `<fullname>.<namespace>.svc.cluster.local` | `/etc/coraza-tls/tls.crt`, `/etc/coraza-tls/tls.key` |
| ConfigMap `<fullname>-service-ca` | `service.beta.openshift.io/inject-cabundle: "true"` | Writes the CA under `service-ca.crt` | `/etc/coraza-ca/ca.crt` (`--xds-ca-path`) |

Helm renders no key material, so this mode is also safe for `helm template` and GitOps renderers. The operator pod stays in `ContainerCreating` until both the Secret and the injected CA exist, usually a few seconds after install.

The service CA renews the leaf on its own, and the operator reloads it without a restart. When the service CA itself rotates (roughly once a year), restart the operator Deployment so the new CA reaches the EnvoyFilters: the operator caches the CA it reads at startup. After a rotation the service CA adds an intermediate to `tls.crt`, the new CA signed by the previous one, so the renewed certificate still chains to the cached CA: `CorazaXDSServingCertificateUnverified` normally stays silent, and `CorazaXDSCertificateExpiringSoon` warns before that intermediate or the previous CA expires (see [xDS serving certificate]({{< relref "../howto/monitoring-prometheus#xds-serving-certificate" >}})).

Upgrading an existing OpenShift release to this chart switches it from the Helm-generated CA to the service CA. The new operator pod publishes the new CA and re-renders every EnvoyFilter, and Gateways briefly fail ECDS TLS until they receive it. To keep the generated certificate instead, set `tls.serviceCA.enabled=false`.

## Restricting operator egress

The operator only opens outbound connections to the Kubernetes API server (including TokenReview); the ECDS listener, metrics and probes are inbound. `networkPolicy.egress.enabled=true` adds `Egress` to the operator's NetworkPolicy with a single rule: the API server endpoint addresses in `apiServer.cidrs`, on `apiServer.ports`. Everything else, including DNS, is denied. It is off by default because the right addresses depend on where the cluster's API server runs.

### When to enable it

Enable it when the API server endpoint addresses are known and stable, for example a self-managed cluster whose control-plane nodes keep their addresses.

Leave it off, or manage egress with your own policy, when:

- the API server runs outside the cluster behind addresses that change, such as a hosted or managed control plane whose load-balancer addresses are replaced during upgrades or scaling. A stale address cuts the operator off from the API server;
- the cluster's CNI does not match API server traffic against `ipBlock` rules for those addresses. CNIs differ here, so test it once per cluster type.

The rule lists the API server endpoint addresses, not the `kubernetes` Service ClusterIP, because most CNIs evaluate NetworkPolicy after the Service address is translated. The operator uses `KUBERNETES_SERVICE_HOST` (an IP), so no DNS rule is needed.

### Enable it with `helm install` or `helm upgrade`

When `apiServer.cidrs` is empty, the chart reads the addresses from the `kubernetes` EndpointSlice in the `default` namespace, and adds that EndpointSlice's ports to `apiServer.ports`:

```bash
helm upgrade --install coraza-kubernetes-operator charts/coraza-kubernetes-operator \
  --namespace coraza-system --reset-then-reuse-values \
  --set networkPolicy.egress.enabled=true
```

`--reset-then-reuse-values` keeps the values you set before and takes the new chart's defaults for the rest.

The addresses are read when the chart is rendered. If the API server endpoints change later, run `helm upgrade` again so the policy picks up the new addresses.

### Enable it with `helm template` or a GitOps tool

`lookup` returns nothing under `helm template`, `--dry-run` and GitOps renderers, so set the addresses explicitly; rendering fails if they are missing. Find them with:

```bash
kubectl get endpointslices -n default -l kubernetes.io/service-name=kubernetes \
  -o jsonpath='{range .items[*].endpoints[*]}{.addresses[*]}{"\n"}{end}'
kubectl get endpointslices -n default -l kubernetes.io/service-name=kubernetes \
  -o jsonpath='{.items[*].ports[*].port}'
```

Then set them as `/32` (IPv4) or `/128` (IPv6) entries:

```yaml
networkPolicy:
  egress:
    enabled: true
    apiServer:
      cidrs: ["172.18.0.2/32"]
      ports: [6443, 443]
```

On OpenShift and managed clusters (EKS, GKE, AKS) the endpoints are control-plane node or load-balancer addresses. Include every address the cluster can return, and keep the list up to date when the control plane is scaled or replaced.

### Check that it works

After enabling it:

1. The operator pod stays `Ready` and does not restart: `kubectl -n coraza-system get pods`.
2. Leader election keeps renewing: `kubectl -n coraza-system get lease waf.k8s.coraza.io -o jsonpath='{.spec.renewTime}'` changes over time.
3. The operator logs show no API connection errors, and Engines keep reconciling.

If the operator loses the API server, set `networkPolicy.egress.enabled=false` (or fix `apiServer.cidrs`) and run `helm upgrade` again.

## Platform Requirements

| Platform | Minimum Version |
|----------|----------------|
| Kubernetes | v1.32+ |
| OpenShift Container Platform | v4.20+ |

## OpenShift Values Example

For OpenShift installations, use the following values overlay:

```yaml
openshift:
  enabled: true

istio:
  revision: openshift-gateway

metrics:
  serviceMonitor:
    enabled: true
```

This overlay is also available at `charts/coraza-kubernetes-operator/examples/openshift-values.yaml` in the repository.
