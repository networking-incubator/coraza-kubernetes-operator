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

{{% alert title="This protection does not extend to OLMv0 installs" color="warning" %}}
[RHSB-2026-022](https://access.redhat.com/security/vulnerabilities/RHSB-2026-022)
lists **both OpenShift Container Platform 4 and 5** as affected, so do not read
this as a problem of one release.

Clusters *newly provisioned* on OCP 5.1 or later ship with OLMv0 role
aggregation disabled. Clusters **upgraded** to a fixed release keep it enabled
until an administrator turns it off explicitly — updating alone does not close
the exposure.

If you install through a `Subscription`, update to a fixed release and then
disable aggregation cluster-wide:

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

OLM strips the aggregated permissions on its next reconciliation, so first
review any bindings that rely on the built-in `admin`, `edit` and `view` roles
and grant the access they need directly — see
[Grant users access to WAF resources]({{< relref "../howto/install-openshift-operatorhub#grant-users-access-to-waf-resources" >}}).
Disabling aggregation does not revoke separately granted access or undo prior
exploitation, so also audit who already holds `admin` or `edit` in namespaces
where Gateways run.
{{% /alert %}}

None of this applies on the OLMv1 path, where the behaviour is a property of
the architecture rather than of the platform version you happen to be running
or the cluster settings you remembered to change.

### The platform is moving

OLMv1 has been generally available since OpenShift Container Platform 4.18,
where it is enabled by default alongside OLM (Classic) and can be turned off as
a cluster capability. OLMv0 is planned for deprecation in OCP 5.2 and removal
in OCP 6.0, so installs created through a `Subscription` will need migrating
before then regardless of what this project does.

## Why OLMv0 is still supported

It is kept for compatibility, not parity:

- OLMv1 can be disabled as a cluster capability, and some clusters run with it
  off.
- Publication to the community-operators OperatorHub catalog is still an
  OLMv0-based flow (see `hack/publish_operatorhub.sh`).

Both reasons expire. The `Subscription` path will be removed once the OCP
versions that need it are out of support; until then it is documented as
deprecated, and new installs should not use it.

## Choosing a path

| Situation | Path |
|---|---|
| OLMv1 available (the `ClusterExtension` CRD exists) | OLMv1 `ClusterExtension` |
| OLMv1 disabled as a cluster capability | OLMv0 `Subscription`, with explicit RBAC and `OLMConfig` above |
| Not using OLM at all | [Helm]({{< relref "../howto/install-openshift-operatorhub#install-with-helm" >}}) |

Step-by-step instructions for each are in
[Install on OpenShift]({{< relref "../howto/install-openshift-operatorhub" >}}).
The operator's own RBAC, which is unaffected by the install path, is described
in [Security Model]({{< relref "security-model" >}}).
