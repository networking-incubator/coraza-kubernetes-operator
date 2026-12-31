---
title: "Install on OpenShift"
linkTitle: "Install (OpenShift)"
weight: 15
description: "Install the Coraza Kubernetes Operator on OpenShift via OperatorHub or Helm."
---

This guide covers installing the Coraza Kubernetes Operator on OpenShift Container Platform.

## Prerequisites

- OpenShift Container Platform **v4.20 or later**
- Cluster administrator privileges
- Gateway API enabled on your cluster (see [Enable Gateway API](#enable-gateway-api) below)
- [OpenShift Service Mesh](https://docs.redhat.com/en/documentation/red_hat_openshift_service_mesh/3.0/html-single/gateways/index) or Istio installed with Gateway API support

### Enable Gateway API

On OpenShift 4.20 and later, the Gateway API CRDs are included by default. You must create the `openshift-default` GatewayClass, which is the [officially supported GatewayClass](https://docs.redhat.com/en/documentation/openshift_container_platform/4.21/html/ingress_and_load_balancing/configuring-ingress-cluster-traffic#ingress-gateway-api) provided by the OpenShift Ingress Operator:

```bash
oc apply -f - <<EOF
apiVersion: gateway.networking.k8s.io/v1
kind: GatewayClass
metadata:
  name: openshift-default
spec:
  controllerName: openshift.io/gateway-controller/v1
EOF
```

## Install from OperatorHub

OperatorHub is the preferred installation method on OpenShift.

{{% alert title="Note" color="info" %}}
The Coraza Kubernetes Operator is not yet published to OperatorHub. Track progress in [issue #201](https://github.com/networking-incubator/coraza-kubernetes-operator/issues/201). In the meantime, use the [Helm installation method](#install-with-helm) below.
{{% /alert %}}

The operator ships a single `registry+v1` bundle that both generations of the
Operator Lifecycle Manager can install. Use the
[OLMv1 `ClusterExtension`](#cli-olmv1-clusterextension) path; the
[OLMv0 `Subscription`](#cli-olmv0-subscription-deprecated) path is deprecated
and kept only for clusters without OLMv1. See
[OLM install paths]({{< relref "../explanation/olm-install-paths" >}}) for the
reasoning.

### Web Console

1. Log in to the OpenShift web console as a cluster administrator.
2. Navigate to **Operators > OperatorHub**.
3. Search for **Coraza Kubernetes Operator**.
4. Select the operator tile and click **Install**.
5. Choose the update channel and, if the cluster offers them, the installation
   mode and approval strategy. The operator supports AllNamespaces mode only.
   On OLMv1 there is no installation mode or approval strategy to choose.
6. Click **Install** and wait for the operator to report that it is installed.

### CLI (OLMv1 `ClusterExtension`)

This is the recommended CLI install path. It requires OLMv1, generally
available since OpenShift Container Platform 4.18 and enabled by default,
though it can be turned off as a cluster capability. See
[OLM install paths]({{< relref "../explanation/olm-install-paths" >}})
for why this path is preferred over a `Subscription`.

Check that OLMv1 is available on the cluster:

```bash
oc get crd clusterextensions.olm.operatorframework.io
```

If the CRD is absent, OLMv1 is not enabled; use the
[deprecated OLMv0 path](#cli-olmv0-subscription-deprecated) instead.

OLMv1 does not create the install namespace, so create it first:

```bash
oc create namespace coraza-system
```

Then create the `ClusterExtension`:

```yaml
apiVersion: olm.operatorframework.io/v1
kind: ClusterExtension
metadata:
  name: coraza-kubernetes-operator
spec:
  namespace: coraza-system
  source:
    sourceType: Catalog
    catalog:
      packageName: coraza-kubernetes-operator
      channels:
        - alpha
```

```bash
oc apply -f clusterextension.yaml
```

Wait for it to install:

```bash
oc wait --for=condition=Installed clusterextension/coraza-kubernetes-operator --timeout=300s
```

{{% alert title="spec.serviceAccount on older OLMv1 versions" color="info" %}}
On operator-controller v1.12.0 and later, `spec.serviceAccount` is deprecated
and ignored: the controller installs the bundle using its own service account.
Earlier versions require the field, and reject a `ClusterExtension` without it.
If `oc apply` fails validation on `spec.serviceAccount`, create a service
account with permission to apply the bundle's contents and add:

```yaml
spec:
  serviceAccount:
    name: coraza-kubernetes-operator-installer
```
{{% /alert %}}

#### Custom or development catalogs

The `ClusterExtension` above resolves `packageName` against every
`ClusterCatalog` on the cluster. To install from a catalog image you publish
yourself, create a `ClusterCatalog` — the OLMv1 equivalent of a
`CatalogSource`:

```yaml
apiVersion: olm.operatorframework.io/v1
kind: ClusterCatalog
metadata:
  name: coraza-operator-catalog
spec:
  priority: 100
  source:
    type: Image
    image:
      ref: ghcr.io/networking-incubator/coraza-kubernetes-operator-catalog:v0.5.0
      pollIntervalMinutes: 10
```

```bash
oc apply -f clustercatalog.yaml
oc wait --for=condition=Serving clustercatalog/coraza-operator-catalog --timeout=300s
```

To pin resolution to that catalog rather than any other that carries the same
package, add a selector to the `ClusterExtension`:

```yaml
spec:
  source:
    sourceType: Catalog
    catalog:
      packageName: coraza-kubernetes-operator
      selector:
        matchLabels:
          olm.operatorframework.io/metadata.name: coraza-operator-catalog
```

Replace the image reference with your own catalog image. `make catalog.publish`
builds and pushes it; see
[Testing and releasing an OLM bundle](https://github.com/networking-incubator/coraza-kubernetes-operator/blob/main/docs/olm-bundle-testing.md).

### CLI (OLMv0 `Subscription`, deprecated)

{{% alert title="Deprecated install path" color="warning" %}}
OLMv0 is planned for deprecation in OCP 5.2 and removal in OCP 6.0, and on
both OCP 4 and OCP 5 this path carries a privilege escalation that the OLMv1
path does not:
OLMv0 folds write permissions for the WAF CRDs into the built-in `admin` and
`edit` cluster roles, so any subject holding `edit` in a namespace can modify
`Engine` and `RuleSet` objects and weaken the firewall
([GHSA-vxwj-92r2-mjgg](https://github.com/advisories/GHSA-vxwj-92r2-mjgg)).

Use this path only when OLMv1 is unavailable — that is, when the CRD check
above fails — and treat
[Grant users access to WAF resources](#grant-users-access-to-waf-resources)
as mandatory when you do. New installs should use the
[OLMv1 path](#cli-olmv1-clusterextension).
{{% /alert %}}

Create a Subscription resource:

```yaml
apiVersion: operators.coreos.com/v1alpha1
kind: Subscription
metadata:
  name: coraza-kubernetes-operator
  namespace: openshift-operators
spec:
  channel: alpha
  name: coraza-kubernetes-operator
  source: community-operators
  sourceNamespace: openshift-marketplace
```

```bash
oc apply -f subscription.yaml
```

## Install with Helm

If the operator is not yet available in OperatorHub, you can install it with Helm.

### Prerequisites

- [Helm 3](https://helm.sh/docs/intro/install/) installed

### Install from the Helm Repository

Add the Helm repository hosted on GitHub Pages and install:

```bash
helm repo add coraza-kubernetes-operator \
  https://networking-incubator.github.io/coraza-kubernetes-operator/
helm repo update
```

```bash
helm upgrade --install coraza-kubernetes-operator \
  coraza-kubernetes-operator/coraza-kubernetes-operator \
  --namespace coraza-system \
  --create-namespace \
  --set openshift.enabled=true \
  --set istio.revision=openshift-gateway \
  --set metrics.serviceMonitor.enabled=true
```

{{% alert title="Namespace conflict on versions 0.4.0 and earlier" color="warning" %}}
Versions 0.4.0 and earlier have a bug where the first install fails with `namespaces "coraza-system" already exists`. If you hit this error, run the same command again. The first run creates the namespace and a failed release record; the second run succeeds because Helm treats it as an upgrade, which patches the existing namespace instead of trying to create it.
{{% /alert %}}

### Pin a Specific Version

Add `--version <chart-version>` to any of the install commands above. Replace `<chart-version>` with the desired version (e.g. `0.1.0`). Available versions are listed on the [releases page](https://github.com/networking-incubator/coraza-kubernetes-operator/releases).

### OpenShift Values

Setting `openshift.enabled` to `true` omits `runAsUser`, `fsGroup`, and `fsGroupChangePolicy` from the pod security context so that OpenShift can inject its own UID via Security Context Constraints (SCCs).

It also has the OpenShift service CA issue the operator's serving certificate: the chart annotates the operator Service with `service.beta.openshift.io/serving-cert-secret-name` and creates a ConfigMap annotated `service.beta.openshift.io/inject-cabundle: "true"`, whose CA the operator publishes to Gateways. No certificate needs to be created by hand, and the service CA renews it. See [OpenShift service CA]({{< relref "../reference/helm-values#openshift-service-ca" >}}) for rotation and for upgrading an existing release; set `tls.serviceCA.enabled=false` to keep a Helm-generated or supplied certificate.

For more advanced configuration, use a values file:

```yaml
# openshift-values.yaml
openshift:
  enabled: true

istio:
  revision: openshift-gateway

metrics:
  serviceMonitor:
    enabled: true
```

```bash
helm upgrade --install coraza-kubernetes-operator \
  coraza-kubernetes-operator/coraza-kubernetes-operator \
  --namespace coraza-system \
  --create-namespace \
  -f openshift-values.yaml
```

An example values file is also available in the repository at `charts/coraza-kubernetes-operator/examples/openshift-values.yaml`.

For the complete list of configurable values, see the [Helm Chart Values reference]({{< relref "../reference/helm-values" >}}).

### Enable WAF Traffic Metrics

To get per-Engine request and block metrics, set the address of an OpenTelemetry collector that receives the Gateways' WAF access logs, in your values file or with `--set-string observability.collectorAddress=...`:

```yaml
observability:
  collectorAddress: waf-collector.coraza-system.svc.cluster.local:4317
```

[Monitoring WAF traffic]({{< relref "monitoring-waf-traffic" >}}) shows how to deploy that collector and enable metrics on an Engine.

## Grant Users Access to WAF Resources

Installing the operator does not by itself give anyone permission to use it.
Cluster administrators must explicitly grant users or groups permission to
create and manage Coraza WAF resources (Engine, RuleSet, RuleSource, RuleData).

This applies to every install path, but for different reasons:

- **OLMv1 and Helm** never aggregate CRD permissions into the built-in cluster
  roles, so explicit grants are the only way to hand out access.
- **OLMv0** aggregates them, folding write access to the WAF CRDs into the
  built-in `admin` and `edit` roles. That is the privilege escalation described
  in [GHSA-vxwj-92r2-mjgg](https://github.com/advisories/GHSA-vxwj-92r2-mjgg),
  and [RHSB-2026-022](https://access.redhat.com/security/vulnerabilities/RHSB-2026-022)
  lists both OCP 4 and OCP 5 as affected. Only clusters *newly provisioned* on
  OCP 5.1 or later ship with aggregation disabled; a cluster **upgraded** to a
  fixed release keeps it on until an administrator disables it explicitly.

  On such a cluster, update to a fixed release and then apply:

  ```yaml
  apiVersion: operators.coreos.com/v1
  kind: OLMConfig
  metadata:
    name: cluster
  spec:
    features:
      roleAggregation:
        disable: true
  ```

  Grant the access below explicitly *before* applying it, because OLM strips
  the aggregated permissions on its next reconciliation. Disabling aggregation
  revokes neither separately granted access nor prior exploitation, so also
  audit who already holds `admin` or `edit` in namespaces where Gateways run.

Create a `ClusterRole` with the required permissions:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: coraza-waf-editor
rules:
  - apiGroups: ["waf.k8s.coraza.io"]
    resources:
      - engines
      - rulesets
      - rulesources
      - ruledata
    verbs:
      - create
      - delete
      - get
      - list
      - patch
      - update
      - watch
```

Bind the role to a user or group in the target namespace with a
`RoleBinding`:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: coraza-waf-editor
  namespace: my-app
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: coraza-waf-editor
subjects:
  - apiGroup: rbac.authorization.k8s.io
    kind: User
    name: developer@example.com
```

Replace `my-app` with the namespace where WAF resources will be created,
and adjust the `subjects` to match the users or groups that need access.

## Verify the Installation

On an OLMv1 install, check that the extension reconciled and see which bundle
it resolved to:

```bash
oc get clusterextension coraza-kubernetes-operator \
  -o jsonpath='{.status.install.bundle.version}{"\n"}'
oc get clusterextension coraza-kubernetes-operator \
  -o jsonpath='{range .status.conditions[*]}{.type}={.status} {.reason}{"\n"}{end}'
```

`Installed` should be `True`. A `Progressing` condition that stays `True` with
a retrying reason usually means the catalog image could not be pulled or the
resolved bundle failed to apply.

Then, for any install path, check that the operator pod is running:

```bash
oc get pods -n coraza-system
```

The operator pod should be in a `Running` state.

Check the operator logs:

```bash
oc logs -n coraza-system deploy/coraza-kubernetes-operator
```

## Uninstall

### Web Console

1. Navigate to **Operators > Installed Operators**.
2. Select the Coraza Kubernetes Operator.
3. Click **Uninstall Operator**.

### OLMv1

Deleting the `ClusterExtension` removes everything the bundle installed:
the operator Deployment, its RBAC, **and the WAF CRDs**. Deleting a CRD
deletes every custom resource of that type, so this destroys every `Engine`,
`RuleSet`, `RuleSource` and `RuleData` in the cluster, in all namespaces.
Back up anything you need first:

```bash
oc delete clusterextension coraza-kubernetes-operator
```

If you created a `ClusterCatalog` for a custom catalog image, remove it too:

```bash
oc delete clustercatalog coraza-operator-catalog
```

### OLMv0

```bash
oc delete subscription coraza-kubernetes-operator -n openshift-operators
oc delete csv -n openshift-operators -l operators.coreos.com/coraza-kubernetes-operator.openshift-operators
```

### Helm

```bash
helm uninstall coraza-kubernetes-operator -n coraza-system
```

To also remove the CRDs:

```bash
oc delete crd engines.waf.k8s.coraza.io rulesets.waf.k8s.coraza.io
```

{{% alert title="Note" color="warning" %}}
Removing CRDs will delete all Engine and RuleSet resources in the cluster.
{{% /alert %}}
