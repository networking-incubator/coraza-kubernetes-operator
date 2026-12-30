---
title: "OLM Install Paths"
linkTitle: "OLM Install Paths"
weight: 60
description: "Why the operator supports both OLMv1 ClusterExtension and OLMv0 Subscription installs, and why OLMv1 is the recommended path."
---

The operator can be installed on OpenShift through either generation of the
Operator Lifecycle Manager. **OLMv1 (`ClusterExtension`) is the recommended
path. The OLMv0 (`Subscription`) path is deprecated and will be removed.**

This page explains the difference, the security reason behind the
recommendation, and what the deprecation means for existing installs.

## The shipped artifacts are the same

Both paths consume the same two images, built by the same targets:

| Artifact | Built by | Format |
|---|---|---|
| Bundle image | `make bundle` / `make bundle.publish` | `registry+v1` |
| Catalog image | `make catalog.update` / `make catalog.publish` | File-Based Catalog (FBC) |

Supporting both generations costs nothing in packaging, because `registry+v1`
and FBC are exactly the formats OLMv1 reads. What differs is the resource a
cluster administrator applies, and the controller that acts on it.

## OLMv0: Subscription

```text
CatalogSource -> Subscription -> InstallPlan -> ClusterServiceVersion -> Deployment + RBAC
```

A `CatalogSource` points at the catalog image. A `Subscription` names a package
and channel. OLM resolves a version, creates an `InstallPlan` (optionally
pending manual approval), and from it a `ClusterServiceVersion`, whose
controller finally creates the Deployment and RBAC. An `OperatorGroup` declares
which namespaces the operator watches.

## OLMv1: ClusterExtension

```text
ClusterCatalog -> ClusterExtension -> Deployment + RBAC
```

A `ClusterCatalog` replaces `CatalogSource`. A single `ClusterExtension`
replaces the `Subscription`, `InstallPlan`, `ClusterServiceVersion` and
`OperatorGroup`: operator-controller unpacks the same bundle image and applies
its contents into `spec.namespace` directly. No `OperatorGroup` is needed
because OLMv1 installs in AllNamespaces mode only, which is the only mode this
operator supports.

## Why OLMv1 is recommended

### It removes a privilege escalation by construction

For every CRD a bundle declares as owned, OLMv0 auto-generates aggregated
`ClusterRole` objects that fold write permissions for those CRDs into the
cluster's built-in `admin` and `edit` roles. The intent is convenience:
namespace administrators can use an operator's CRDs without a cluster
administrator granting anything.

For a WAF operator that is the wrong default. It means any subject holding
`edit` in a namespace silently gains the ability to create and modify `Engine`,
`RuleSet`, `RuleSource` and `RuleData` objects, and therefore to weaken or
disable the firewall protecting workloads in that namespace. No cluster
administrator ever decided to grant that. This is the flaw tracked as
[GHSA-vxwj-92r2-mjgg](https://github.com/advisories/GHSA-vxwj-92r2-mjgg)
(CVE-2026-133354).

OLMv1 performs no such aggregation. Permissions over the WAF CRDs must be
granted explicitly, so on the OLMv1 path there is no mechanism to exploit — the
flaw is absent rather than mitigated.

OpenShift Container Platform 5.1 stopped performing the aggregation on the
OLMv0 path as well, so the exposure above is specific to OCP 5.0. That narrows
the window but does not change the recommendation: on OLMv1 the behaviour is a
property of the architecture rather than of the platform version you happen to
be running.

{{% alert title="This protection does not extend to OLMv0 installs" color="warning" %}}
Supporting both paths means the exposure above remains reachable by anyone who
installs through a `Subscription` on a cluster whose OLM still aggregates. If
you install via OLMv0, treat the explicit RBAC in
[Grant users access to WAF resources]({{< relref "../howto/install-openshift-operatorhub#grant-users-access-to-waf-resources" >}})
as mandatory, and audit who already holds `admin` or `edit` in namespaces where
Gateways run.
{{% /alert %}}

### The platform is moving

OLMv0 is planned for deprecation in OpenShift Container Platform 5.2 and
removal in OCP 6.0. The OLMv1 MVP targets OCP 5.2 GA. Installs created through
a `Subscription` will need migrating before OCP 6.0 regardless of what this
project does.

## Why OLMv0 is still supported

It is kept for compatibility, not parity:

- OCP 5.0 and 5.1 clusters may not have OLMv1 enabled.
- Publication to the community-operators OperatorHub catalog is still an
  OLMv0-based flow (see `hack/publish_operatorhub.sh`).

Both reasons expire. The `Subscription` path will be removed once the OCP
versions that need it are out of support; until then it is documented as
deprecated, and new installs should not use it.

## Choosing a path

| Situation | Path |
|---|---|
| New install on OCP 5.2 or later | OLMv1 `ClusterExtension` |
| New install on OCP 5.0 / 5.1 without OLMv1 | OLMv0 `Subscription`, with explicit RBAC |
| Not using OLM at all | [Helm]({{< relref "../howto/install-openshift-operatorhub#install-with-helm" >}}) |

Step-by-step instructions for each are in
[Install on OpenShift]({{< relref "../howto/install-openshift-operatorhub" >}}).
The operator's own RBAC, which is unaffected by the install path, is described
in [Security Model]({{< relref "security-model" >}}).
