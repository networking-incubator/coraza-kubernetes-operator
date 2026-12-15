---
title: "Admission Policy (CVE-2026-133354)"
linkTitle: "Admission Policy"
weight: 15
description: "ValidatingAdmissionPolicy that restricts Engine writes (CVE-2026-133354) and known gaps."
---

The operator reconciles a cluster-wide `ValidatingAdmissionPolicy` named `coraza-engine-writes` (plus a `ValidatingAdmissionPolicyBinding` with `validationActions: [Deny]` and `failurePolicy: Fail`). It mitigates [CVE-2026-133354](https://access.redhat.com/security/cve/cve-2026-133354): OLMv0 automatically aggregates `ClusterRoles` for every `namespaced` + `owned` CRD listed in the `CSV`, so any `edit`/`admin` in a namespace can `create/update/delete` `engines`, `rulesets`, `rulesources` and `ruledata`. The operator then acts with its own `cluster-admin`-level permissions (e.g. `envoyfilters.networking.istio.io`, `networkpolicies`).

The policy matches `CREATE/UPDATE/DELETE` on `engines` and `engines/status` in `waf.k8s.coraza.io/*` (namespaced scope, `matchPolicy: Equivalent`) and denies unless the request comes from:

* the operator's own `ServiceAccount` (`system:serviceaccount:<operator-namespace>:<operator-service-account>`), or
* a `DELETE` by `system:serviceaccount:kube-system:namespace-controller` or `system:serviceaccount:kube-system:generic-garbage-collector` (namespace termination / GC — `DELETE` only, no `CREATE`), or
* a user in one of the writer groups (`system:cluster-admins`, `system:masters` by default, plus any groups listed in `admissionPolicy.engineWriterGroups`), or
* a user listed in `admissionPolicy.engineWriterUsers`.

Rejected requests return `Engine writes are restricted to the Coraza operator service account and cluster admins`. Every matched request is audit-logged under `principal` (username + groups, via `auditAnnotations`).

## Configuration

| Helm value | Flag | Default | Description |
|---|---|---|---|
| `admissionPolicy.enabled` | `--disable-engine-admission-policy` | `true` | Create the policy. Disable only if you provide an equivalent external guard (e.g. OPA/Kyverno). |
| `admissionPolicy.engineWriterGroups` | `--engine-writer-groups` | `[]` | Extra groups allowed to write Engines. Default groups are `system:cluster-admins` (OpenShift `kube:admin`) and `system:masters` (client-cert `kubernetes-admin`). Use for GitOps groups and OCP users who got `cluster-admin` via a `ClusterRoleBinding` rather than a group. Example: `["waf-admins"]`. |
| `admissionPolicy.engineWriterUsers` | `--engine-writer-users` | `[]` | Extra usernames allowed to write Engines. Example: `system:serviceaccount:openshift-gitops:argocd-application-controller`. |

Example for Argo CD on OpenShift:

```yaml
admissionPolicy:
  engineWriterGroups: ["waf-admins"]
  engineWriterUsers: ["system:serviceaccount:openshift-gitops:argocd-application-controller"]
```

Then bind the group/user:

```bash
oc adm groups new waf-admins
oc adm groups add-users waf-admins alice
```

Requires Kubernetes >= 1.30 (ValidatingAdmissionPolicy GA) — the chart already requires `>=1.32.0-0`.

## Known gaps

1. **`deletecollection` bypasses the policy.** `admissionregistration.k8s.io/v1` only defines `CREATE/UPDATE/DELETE/CONNECT/*` — there is no `DELETECOLLECTION`. A subject with `deletecollection` on `engines` can remove all Engines in a namespace without hitting the policy. Defense-in-depth is via RBAC: the default OLM-aggregated `edit`/`admin` roles do **not** grant `deletecollection`; `cluster-admin` does but is already allow-listed. Do not grant `deletecollection` on `engines` to tenants.
2. **EnvoyFilter overwrite (path 5 of the CVE).** `EnvoyFilter` is not an owned CRD, so OLM does not aggregate it. A tenant who already has `networking.istio.io` RBAC can create an `EnvoyFilter` that overrides the WAF without touching `Engine`. The operator's drift predicate only repairs its own `coraza-engine-*` filters. Treat Istio RBAC as part of the trust boundary.
3. **RuleSet tampering on shared gateways.** The policy does not cover `rulesets`/`rulesources`/`ruledata`. A tenant with `edit` in a namespace that hosts a shared `Gateway` + `Engine` can weaken the `RuleSet` (e.g. `SecRuleRemoveById`). Either isolate shared gateways in a platform namespace without tenant `edit`, or add a second VAP/workflow that marks `RuleSet`s with `platform-owned: "true"`.
4. **Pre-existing Engines and uninstall orphans.** The policy is forward-looking (created at runtime by the operator). Engines created during the OLM install window (CRDs aggregated before the operator reconciles) stay valid — audit them after upgrade. On `helm uninstall` / OLM uninstall the `ValidatingAdmissionPolicy` is left orphaned (`FailurePolicy: Fail`); remove it explicitly: `kubectl delete validatingadmissionpolicy coraza-engine-writes`.
