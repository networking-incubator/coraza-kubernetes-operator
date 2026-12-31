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

### Web Console

1. Log in to the OpenShift web console as a cluster administrator.
2. Navigate to **Operators > OperatorHub**.
3. Search for **Coraza Kubernetes Operator**.
4. Select the operator tile and click **Install**.
5. Choose the update channel, installation mode, and approval strategy.
6. Click **Install** and wait for the operator to reach the **Succeeded** phase.

### CLI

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

### Serving certificate

An OLM install mints its own xDS certificate: the operator creates a CA and a serving certificate at startup and keeps both in memory. Nothing has to be created by hand, and the same bundle works on clusters with no OpenShift service CA. The trade-off is that a restart mints a new CA, briefly interrupting ECDS until Gateways receive the new bundle, and that the mode works at one replica only — see [Operator-minted certificate]({{< relref "../reference/helm-values#operator-minted-certificate" >}}).

A Helm install is different: there the OpenShift service CA issues the certificate, as described under [OpenShift Values](#openshift-values).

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

On OpenShift Container Platform 5.1 and later, OLM no longer aggregates
CRD permissions into cluster roles automatically. Cluster administrators
must explicitly grant users or groups permission to create and manage
Coraza WAF resources (Engine, RuleSet, RuleSource, RuleData).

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

Check that the operator pod is running:

```bash
oc get pods -n coraza-system
```

The operator pod should be in a `Running` state.

Check the operator logs:

```bash
oc logs -n coraza-system deploy/coraza-kubernetes-operator
```

## Uninstall

### OperatorHub

1. Navigate to **Operators > Installed Operators**.
2. Select the Coraza Kubernetes Operator.
3. Click **Uninstall Operator**.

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
