---
title: "Getting Started on Kubernetes"
linkTitle: "Getting Started (Kubernetes)"
weight: 10
description: "Install the operator and deploy your first WAF rule on a Kubernetes cluster."
---

This tutorial walks you through installing the Coraza Kubernetes Operator on a Kubernetes cluster, creating firewall rules, and verifying that the WAF is filtering traffic.

By the end, you will have a working WAF protecting a sample application behind a Kubernetes Gateway.

## Local demo in one command

To see the whole flow on a local [KIND](https://kind.sigs.k8s.io/) cluster — operator,
Gateway, demo rules, and the CRS-enabled `envoy-coraza` module built from `coraza-rs` —
run from the repository root:

```bash
make demo
```

By default, `make demo` downloads the published CRS-enabled `coraza-rs` v0.0.3-rc.2 artifact,
verifies its SHA-256 digest, and bundles it into the operator image. It then creates the
cluster with Istio (Sail operator), installs the operator, applies `config/samples`, and
asserts that a normal request passes while the demo attacks are blocked:

```
  allowed  GET /                      -> 200 (want 200)
  blocked  GET /?q=evilmonkey         -> 403 (want 403)
  blocked  GET /?q=evildata           -> 403 (want 403, @pmFromFile RuleData)
  blocked  GET /?q=select+*+from+users -> 403 (want 403, block action)
  blocked  GET /?q=<script>alert(1)</script> -> 403 (want 403, block action)
```

Requirements: Docker, `kind`, `helm`, `kubectl`, `python3`, `curl`, `sha256sum`, and
network access.
Rust, `rustup`, Cargo, and Binaryen are **not** needed for the default demo. To build the
module from source instead, run `make demo WASM_SOURCE=build`; that path installs the
pinned Rust toolchain and `wasm32-wasip1` target, fetches CRS, and links the WASI stubs
with Binaryen.

The downloaded module replaces the fixture in `internal/assets`; restore it with
`git checkout internal/assets`. The demo overwrites both `plugin.wasm` and
`plugin.manifest.yaml`, and the suggested checkout discards any other local edits in that
directory. Save or stash them first. That is the only directory `make demo` changes in
the operator checkout; build inputs stay in `.cache/`.

The artifact also contains the pinned OWASP CRS. See [Using the OWASP
CoreRuleSet]({{< relref "/howto/using-coreruleset" >}}) for a RuleSet that includes
the embedded `crs/` tree.

The rest of this tutorial assumes you bring your own cluster.

## Prerequisites

Before you begin, ensure you have:

- A Kubernetes cluster running **v1.32 or later**
- [Istio](https://istio.io/latest/docs/setup/) installed with [Gateway API CRDs](https://gateway-api.sigs.k8s.io/)
- [Helm 3](https://helm.sh/docs/intro/install/) installed
- [kubectl](https://kubernetes.io/docs/tasks/tools/) configured to access your cluster

## Step 1: Install the Operator

Add the Helm repository and install the operator:

```bash
helm repo add coraza-kubernetes-operator \
  https://networking-incubator.github.io/coraza-kubernetes-operator/
helm repo update
```

```bash
helm upgrade --install coraza-kubernetes-operator \
  coraza-kubernetes-operator/coraza-kubernetes-operator \
  --namespace coraza-system \
  --create-namespace
```

{{% alert title="Namespace conflict on versions 0.4.0 and earlier" color="warning" %}}
Versions 0.4.0 and earlier have a bug where the first install fails with `namespaces "coraza-system" already exists`. If you hit this error, run the same command again. The first run creates the namespace and a failed release record; the second run succeeds because Helm treats it as an upgrade, which patches the existing namespace instead of trying to create it.
{{% /alert %}}

{{% alert title="WAF traffic metrics" color="info" %}}
To get per-Engine request and block metrics, the operator needs the address of an OpenTelemetry collector. Add `--set-string observability.collectorAddress=waf-collector.coraza-system.svc.cluster.local:4317` to the install command and deploy the collector as described in [Monitoring WAF traffic]({{< relref "../howto/monitoring-waf-traffic" >}}). You can also add it later with `helm upgrade`.
{{% /alert %}}

For more installation options (version pinning, custom values), see the [Install on Kubernetes with Helm]({{< relref "../howto/install-kubernetes-helm" >}}) how-to guide.

Verify that the operator is running:

```bash
kubectl get pods -n coraza-system
```

You should see the operator pod in a `Running` state.

## Step 2: Deploy a Sample Application

Create a namespace for the tutorial and deploy a simple echo service:

```bash
kubectl create namespace waf-tutorial
```

```bash
kubectl apply -n waf-tutorial -f - <<EOF
apiVersion: apps/v1
kind: Deployment
metadata:
  name: echo
spec:
  replicas: 1
  selector:
    matchLabels:
      app: echo
  template:
    metadata:
      labels:
        app: echo
    spec:
      containers:
        - name: echo
          image: registry.k8s.io/gateway-api/conformance/echo-basic:v0.1.0
          ports:
            - containerPort: 3000
---
apiVersion: v1
kind: Service
metadata:
  name: echo
spec:
  selector:
    app: echo
  ports:
    - port: 80
      targetPort: 3000
EOF
```

## Step 3: Create a Gateway and HTTPRoute

Create a Gateway to receive traffic and an HTTPRoute to send it to the echo service:

```bash
kubectl apply -n waf-tutorial -f - <<EOF
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  name: waf-gateway
spec:
  gatewayClassName: istio
  listeners:
    - name: http
      port: 80
      protocol: HTTP
      allowedRoutes:
        namespaces:
          from: Same
---
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: echo-route
spec:
  parentRefs:
    - name: waf-gateway
  rules:
    - backendRefs:
        - name: echo
          port: 80
EOF
```

Wait for the Gateway to be ready:

```bash
kubectl wait -n waf-tutorial gateway/waf-gateway \
  --for=condition=Programmed --timeout=60s
```

## Step 4: Define Firewall Rules

Apply the recommended Coraza configuration as your `base-rules` **RuleSource**.
It enables enforcement and adds JSON/XML parsing and rules for malformed requests.

{{< recommended-conf kubectl >}}

Add a second **RuleSource** that blocks requests whose query string contains the word "attack":

```bash
kubectl apply -n waf-tutorial -f - <<EOF
apiVersion: waf.k8s.coraza.io/v1alpha1
kind: RuleSource
metadata:
  name: block-attack
spec:
  rules: |
    SecRule ARGS "@contains attack" \
      "id:1001,\
      phase:2,\
      deny,\
      status:403,\
      msg:'Blocked: attack keyword detected'"
EOF
```

## Step 5: Create a RuleSet

Create a **RuleSet** that lists those RuleSource names in order (sources are concatenated in list order):

```bash
kubectl apply -n waf-tutorial -f - <<EOF
apiVersion: waf.k8s.coraza.io/v1alpha1
kind: RuleSet
metadata:
  name: tutorial-ruleset
spec:
  sources:
    - name: base-rules
    - name: block-attack
EOF
```

Check that the RuleSet is ready:

```bash
kubectl get ruleset -n waf-tutorial tutorial-ruleset
```

The `READY` column should show `True`.

## Step 6: Deploy an Engine

Create an Engine resource that attaches the RuleSet to the Gateway:

```bash
kubectl apply -n waf-tutorial -f - <<EOF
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
  failurePolicy: fail
EOF
```

Wait for the Engine to become ready:

```bash
kubectl wait -n waf-tutorial engine/tutorial-engine \
  --for=condition=Ready --timeout=120s
```

## Step 7: Verify the WAF

Port-forward to the Gateway:

```bash
kubectl port-forward -n waf-tutorial svc/waf-gateway-istio 8080:80 &
```

Send a normal request (should succeed):

```bash
curl -s -o /dev/null -w "%{http_code}" http://localhost:8080/
```

Expected output: `200`

Send a request containing the blocked keyword (should be denied):

```bash
curl -s -o /dev/null -w "%{http_code}" "http://localhost:8080/?q=attack"
```

Expected output: `403`

The WAF is working. Requests containing the word "attack" in any query parameter are blocked with a 403 status.

Check the Gateway logs to see the blocked request:

```bash
kubectl logs -n waf-tutorial deploy/waf-gateway-istio
```

You should see a log entry from Coraza indicating the request was denied.

## Step 8: Clean Up

Remove all tutorial resources:

```bash
kubectl delete namespace waf-tutorial
```

## Next Steps

- Learn how to [create more complex firewall rules]({{< relref "../howto/creating-firewall-rules" >}}).
- Deploy the [OWASP CoreRuleSet]({{< relref "../howto/using-coreruleset" >}}) for comprehensive protection.
- Collect [WAF traffic metrics]({{< relref "../howto/monitoring-waf-traffic" >}}): requests passed and blocked per Engine.
- Read the [Architecture]({{< relref "../explanation/architecture" >}}) overview to understand how the operator works.
