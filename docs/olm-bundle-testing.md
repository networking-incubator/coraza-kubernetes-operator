# Testing and releasing an OLM bundle

Two procedures that share the same `make bundle` output:

- **[Testing](#prerequisites)** (sections 1-5) — build a bundle from a local
  checkout, publish it to a registry you control, and install it on any
  OLM-enabled cluster (OpenShift, CRC, KIND with OLM) to see it work. Nothing
  is submitted anywhere and prerelease versions are fine.
- **[Releasing](#releasing-the-olm-bundle-and-catalog)** — publish the bundle
  and catalog images under `networking-incubator` and open the OperatorHub PR.
  Final `X.Y.Z` versions only.

[RELEASE.md](../RELEASE.md) is the source of truth for the release as a whole;
the release section here covers only the OLM parts of it.

## Prerequisites

- An OLM-enabled cluster and a kubeconfig for it
- A container engine (`docker` or `podman`) and an account on a registry the
  cluster can pull from (Docker Hub, GHCR, Quay, ...)
- `operator-sdk`: `make operator-sdk` installs it to `bin/operator-sdk`

Confirm the cluster actually has OLM before anything else. This is the single
most common failure:

```bash
export KUBECONFIG=/path/to/your/kubeconfig
kubectl config current-context
kubectl api-resources --api-group=operators.coreos.com
```

The second command must list `catalogsources`, `clusterserviceversions`,
`operatorgroups` and `subscriptions`. A KIND cluster has none of these unless
you ran `bin/operator-sdk olm install` on it.

Also note the node architecture. The multi-arch build below covers it either
way, but you need this if you fall back to a single-arch image:

```bash
kubectl get nodes -o jsonpath='{range .items[*]}{.status.nodeInfo.architecture}{"\n"}{end}' | sort -u
```

## 1. Generate the bundle

```bash
make bundle VERSION=vX.Y.Z
```

This regenerates `bundle/manifests`, `bundle/metadata`, `bundle/tests/scorecard`,
`bundle.Dockerfile` and `ci.yaml`. `VERSION` sets both the CSV version and the
manager image reference baked into the CSV
(`ghcr.io/networking-incubator/coraza-kubernetes-operator:vX.Y.Z`).

Prerelease versions (`v0.6.0-rc.2`) are fine here. They are rejected later by
`bundle.opp` and `release.operatorhub`, but not by `bundle`.

**The manager image in the CSV must already be pushed and pullable by the
cluster.** OLM pulls exactly the reference the CSV names. If you want a manager
image from somewhere else, regenerate with an explicit ref:

```bash
make bundle VERSION=vX.Y.Z CONTROLLER_MANAGER_CONTAINER_IMAGE=<registry>/<repo>:<tag>
```

Nothing here needs cleaning up in git: everything under `bundle/` except
`bundle/base` is gitignored (`.gitignore:90`), so a throwaway version or image
ref never reaches a commit. To drop the generated files, delete them — see
[section 5](#5-clean-up).

## 2. Build and push the bundle image

Publish under a namespace you can write to. Build it **multi-arch**, because
two different machines pull this image and they are often different
architectures:

- the cluster, when OLM unpacks the bundle
- your workstation, because `operator-sdk run bundle` pulls the image locally
  to generate the File-Based Catalog

A single-arch image fails on whichever end does not match, with
`no match for platform in manifest`. The bundle image is `FROM scratch` with
identical content on every platform, so a manifest list costs nothing.

```bash
docker login docker.io -u <your-registry-user>   # use an access token, not a password

make bundle.publish VERSION=vX.Y.Z \
  BUNDLE_IMG_BASE=docker.io/<your-registry-user>/coraza-kubernetes-operator-bundle
```

`bundle.publish` builds every platform in `PLATFORMS` (default
`linux/amd64,linux/arm64`) and pushes them as one manifest list. It needs
QEMU/binfmt for the foreign architecture; Docker Desktop and colima ship it.

The single-arch alternative only works when your workstation and the cluster
share an architecture, and it needs the same overrides — without them it builds
and pushes the default `ghcr.io/networking-incubator` reference, which is not
the image section 3 installs:

```bash
make bundle.build bundle.push VERSION=vX.Y.Z \
  BUNDLE_IMG_BASE=docker.io/<your-registry-user>/coraza-kubernetes-operator-bundle
```

`bundle.build` builds for the host platform and never pushes, because a
multi-platform build cannot be kept in docker's local image store — which is
why building and pushing are fused into `bundle.publish` rather than available
as a flag.

Make the resulting repository **public** if you can. New Docker Hub repos are
public by default; new GHCR packages are private by default.

A private repository needs three things, not just a secret in the namespace:

1. a `kubernetes.io/dockerconfigjson` secret in the install namespace;
2. that secret listed as an `imagePullSecrets` entry on the service account
   `run bundle` runs as (`default`, unless you pass `--service-account`);
3. `--pull-secret-name <secret>` on the `run bundle` command below.

The flag covers the bundle pull only. The manager image named in the CSV is
pulled by the operator's own deployment and needs its own pull secret.

## 3. Install it with OLM

The same bundle image installs under either generation of OLM. The project
supports both, with OLMv1 recommended and OLMv0 deprecated — see
[OLM install paths](content/explanation/olm-install-paths.md). Test whichever
path your change touches; test both before a release.

### 3a. OLMv1 (ClusterExtension)

> **Use a disposable cluster.** These targets create, and the cleanup in
> section 5 deletes, cluster-scoped objects under fixed names
> (`clustercatalog/coraza-kubernetes-operator`,
> `clusterextension/coraza-kubernetes-operator`). Run against a cluster with a
> real Coraza installation and you will retarget and then delete it, taking
> the WAF CRDs and every Engine and RuleSet with them. The release smoke test
> in the last section carries the same risk.

OLMv1 installs from a catalog, not from a bundle image directly, so the bundle
image from section 2 has to be in the catalog's channel before the catalog is
built. `make catalog.update` adds the current `VERSION` to the `alpha` channel
in `catalog/coraza-kubernetes-operator/catalog.yaml`, which is a tracked file —
restore it afterwards unless you meant to commit the entry.

```bash
export KUBECONFIG=/path/to/your/kubeconfig
export VERSION=vX.Y.Z
export REGISTRY=docker.io/<your-registry-user>
export BUNDLE_IMGS=$REGISTRY/coraza-kubernetes-operator-bundle:$VERSION
export CATALOG_IMG=$REGISTRY/coraza-kubernetes-operator-catalog:$VERSION

make catalog.update VERSION=$VERSION                  # add the version to the channel
BUNDLE_IMGS=$BUNDLE_IMGS make catalog.publish VERSION=$VERSION CATALOG_IMG=$CATALOG_IMG
git restore catalog/coraza-kubernetes-operator/catalog.yaml   # unless committing it

make catalog.deploy.olmv1 CATALOG_IMG=$CATALOG_IMG
make olmv1.install OLMV1_INSTALL_NAMESPACE=coraza-olm-test
```

> **`BUNDLE_IMGS` is not optional here.** With it unset and a local
> `bundle/manifests` present from section 1, `catalog.build` copies that
> directory into the image and renders *the directory* rather than the pushed
> image. `opm render` on a directory emits a bundle whose `image` field is
> empty, because a directory has no registry address — so the catalog builds
> and validates cleanly, and then neither OLM generation can pull the bundle
> from it.

`catalog.deploy.olmv1` creates a `ClusterCatalog` and waits for it to serve.
`olmv1.install` creates the install namespace (OLMv1 does not create it),
creates a `ClusterExtension` pinned to that catalog by label selector, and
waits for `Installed`.

On an OLMv1 older than operator-controller v1.12.0, `spec.serviceAccount` is
required rather than ignored. Pass
`OLMV1_INSTALL_SERVICE_ACCOUNT=<name>` to render it, naming a ServiceAccount in
the install namespace with permission to apply the bundle's contents.

There is no `OperatorGroup`, `Subscription`, `InstallPlan` or CSV on this path,
so when it stalls, the `ClusterExtension` conditions are the only place to
look:

```bash
kubectl get clusterextension coraza-kubernetes-operator -o yaml | yq '.status.conditions'
```

### 3b. OLMv0 (Subscription, deprecated)

```bash
export KUBECONFIG=/path/to/your/kubeconfig
kubectl create namespace coraza-olm-test      # on OpenShift: oc new-project coraza-olm-test

bin/operator-sdk run bundle docker.io/<your-registry-user>/coraza-kubernetes-operator-bundle:vX.Y.Z \
  --namespace coraza-olm-test --install-mode AllNamespaces
# private bundle repository: add --pull-secret-name <secret>
```

`run bundle` creates a transient CatalogSource, OperatorGroup and Subscription,
then waits for the CSV to reach `Succeeded`.

`--install-mode AllNamespaces` is required: it is the only mode the CSV declares
supported.

## 4. Verify

### 4a. OLM accepted the bundle

Both branches below, and sections 4b and 4c, use `$NS` for the install
namespace:

```bash
NS=coraza-olm-test
```

**After an OLMv1 install (3a).** There is no CSV, Subscription, InstallPlan or
CatalogSource on this path — every one of those queries returns nothing — so
check the `ClusterExtension` instead:

```bash
kubectl get clusterextension coraza-kubernetes-operator \
  -o jsonpath='{.status.install.bundle.version}{"\n"}'
kubectl get clusterextension coraza-kubernetes-operator \
  -o jsonpath='{range .status.conditions[*]}{.type}={.status} {.reason}{"\n"}{end}'
kubectl get clustercatalog coraza-kubernetes-operator \
  -o jsonpath='{range .status.conditions[*]}{.type}={.status} {.reason}{"\n"}{end}'
```

Expect `Installed=True`. A `Progressing=True` that persists with a retrying
reason means resolution found no matching bundle, or the bundle failed to
apply.

**After an OLMv0 install (3b).**

```bash
kubectl -n $NS get csv
```

Expect `coraza-kubernetes-operator.vX.Y.Z` in phase `Succeeded`. If it is stuck
in `Pending` or `Installing`:

```bash
kubectl -n $NS get subscription,installplan,catalogsource
kubectl -n $NS describe csv coraza-kubernetes-operator.vX.Y.Z | tail -30
kubectl -n $NS get pods      # the catalog pod and the bundle unpack job run here too
```

### 4b. The operator is running

```bash
kubectl get crd | grep waf.k8s.coraza.io          # engines, ruledata, rulesets, rulesources
kubectl -n $NS get deploy coraza-kubernetes-operator
kubectl -n $NS get deploy coraza-kubernetes-operator \
  -o jsonpath='{.spec.template.spec.containers[0].image}{"\n"}'
kubectl -n $NS logs deploy/coraza-kubernetes-operator -c manager --tail=80
```

A healthy start logs leader election, the controllers starting, and the xDS
listener coming up.

### 4c. The operator does its job

Rule validation needs no Istio, so this works on any OLM cluster:

```bash
kubectl -n $NS apply -f config/samples/ruleset.yaml
kubectl -n $NS get rulesource,ruleset
```

Both kinds print a `Ready` column; all should reach `True`.

The negative test is the one that matters most, because it proves the shipped
binary really refuses the operators the gateway module does not provide (see
[AGENTS.md](../AGENTS.md), "Rules that must not be relaxed"):

```bash
kubectl -n $NS apply -f - <<'EOF'
apiVersion: waf.k8s.coraza.io/v1alpha1
kind: RuleSource
metadata:
  name: refused-operator
spec:
  rules: |
    SecRule REMOTE_ADDR "@rbl sbl.spamhaus.org" "id:2001,phase:1,deny,status:403"
EOF

kubectl -n $NS get rulesource refused-operator -o jsonpath='{.status.conditions}' | python3 -m json.tool
```

Expect `Ready: False` with an `InvalidRules` reason naming the unsupported
operator. **If this goes `Ready: True`, the image was built without the operator
refusals and the release is wrong.**

Going further — `config/samples/engine.yaml` — requires Gateway API and
Istio/OpenShift Service Mesh on the cluster. Without them the Engine stays
not-Ready, which is correct behavior rather than a failure. See
[install-openshift-operatorhub.md](content/howto/install-openshift-operatorhub.md).

## 5. Clean up

After an OLMv1 install (3a). Deleting the `ClusterExtension` removes
everything the bundle installed, CRDs included, so the warning below applies
here too:

```bash
make olmv1.uninstall
make catalog.undeploy.olmv1
kubectl delete namespace coraza-olm-test
rm -rf bundle/manifests bundle/metadata bundle/tests bundle/bundle.Dockerfile bundle/ci.yaml
```

After an OLMv0 install (3b):

```bash
bin/operator-sdk cleanup coraza-kubernetes-operator \
  --namespace coraza-olm-test --delete-all=false
kubectl delete namespace coraza-olm-test      # on OpenShift: oc delete project coraza-olm-test
rm -rf bundle/manifests bundle/metadata bundle/tests bundle/bundle.Dockerfile bundle/ci.yaml
```

> **`--delete-all=false` is not optional on a shared cluster.** It defaults to
> **true** in operator-sdk v1.42.0, which turns on `--delete-crds` — and CRDs
> are cluster-scoped, so `--namespace` does not contain the damage. Deleting a
> CRD takes every one of its custom resources with it, in every namespace.
> Add `--delete-crds=true` only when removing the operator from the cluster for
> good.

The `rm -rf` is the way to undo a bundle generated at a throwaway version or
image ref: `bundle/*` is gitignored (`.gitignore:90`) apart from `bundle/base`,
so `git restore bundle/` would leave every generated file exactly where it is.

## Validating without a cluster

Static validation catches most bundle problems and needs nothing running:

```bash
make operator-sdk
bin/operator-sdk bundle validate ./bundle
make bundle.validate.olmv1
```

### Automated OLMv1 install test

`make test.e2e.olmv1` runs the whole of section 3a unattended against a KIND
cluster created by `make cluster.kind.olmv1`: it publishes the bundle and
catalog to an in-cluster registry, applies a `ClusterCatalog` and
`ClusterExtension`, and then drives a RuleSet to Ready to prove the
OLM-installed operator actually reconciles. It runs in CI as the `OLMv1
install e2e` job. `AGENTS.md` documents the three non-obvious parts of that
setup (catalogd pulls images itself, pushes use `crane` through a
port-forward, and the OpenShift service CA is stubbed with cert-manager).

### Static checks

`operator-sdk bundle validate` enforces OLMv0's rules only.
`make bundle.validate.olmv1` adds the constraints OLMv1 imposes on top of
those — `registry+v1` mediatype, AllNamespaces-only install modes, no
webhooks, no dependency or constraint properties, no `OperatorConditions`
RBAC — so that a change valid under OLMv0 cannot quietly break the
recommended install path. Both run in the `bundle-validate` CI job.

For the same checks OperatorHub CI runs, use `make bundle.opp` — but note it
accepts only final `X.Y.Z` versions, so it cannot be pointed at a prerelease
bundle.

## Releasing the OLM bundle and catalog

**This is manual today.** The OLM bundle and catalog jobs in `release.yml` are
disabled with `if: false`, and so is `operatorhub.yml`. Re-enabling the
automation is tracked in
[issue #201](https://github.com/networking-incubator/coraza-kubernetes-operator/issues/201).
OLM publishing is not part of the normal image or Helm chart release, so none
of this happens unless someone runs it.

**Final versions only.** `bundle.opp` and `release.operatorhub` both refuse
anything that is not `X.Y.Z`. Skip OperatorHub entirely for a prerelease unless
maintainers ask for it.

### Before tagging

`catalog.yaml` must be committed before the tag — `catalog.update` rewrites it
in the working tree but nothing commits it back (tracked in
[issue #184](https://github.com/networking-incubator/coraza-kubernetes-operator/issues/184)):

```bash
make catalog.update VERSION=vX.Y.Z
git add catalog/coraza-kubernetes-operator/catalog.yaml
git commit -m "catalog: add vX.Y.Z to OLM channel"
```

This adds the version to the `alpha` channel with `replaces` pointing at the
previous one. If the CSV metadata needs changing (description, icon, install
modes, maintainers), edit `bundle/base/csv-template.yaml` now — it is the
template `make bundle` renders into the CSV.

### After the tag exists and the operator image is published

Everything below runs from the **release tag**, so the bundle is generated from
exactly what was released:

```bash
git checkout vX.Y.Z
export CONTROLLER_MANAGER_CONTAINER_IMAGE=ghcr.io/networking-incubator/coraza-kubernetes-operator:vX.Y.Z
make bundle VERSION=vX.Y.Z
```

**1. Validate the bundle** with the same tests OperatorHub CI runs:

```bash
make bundle.opp VERSION=vX.Y.Z
```

**2. Publish the bundle image** as a manifest list, so the tag serves both the
cluster that unpacks it and any workstation that renders a catalog from it:

```bash
make bundle.publish VERSION=vX.Y.Z
# -> ghcr.io/networking-incubator/coraza-kubernetes-operator-bundle:vX.Y.Z
```

> `bundle.build` + `bundle.push` publishes only the architecture you are
> building on, so the release would depend on which machine ran it. Keep them
> for local work, and give them their own `BUNDLE_IMG_TAG`: both default to the
> same `BUNDLE_IMG`, so a host-platform push over a released tag replaces its
> manifest list and leaves the bundle unpullable on every other architecture.
> The same applies to `catalog.push` below.

**3. Publish the catalog image.** `catalog.publish` runs `opm render` to pull
each bundle image and embed its full content, then pushes `linux/amd64` and
`linux/arm64` as one manifest list:

```bash
BUNDLE_IMGS="$(python3 hack/list_bundle_images.py \
  catalog/coraza-kubernetes-operator/catalog.yaml \
  ghcr.io/networking-incubator/coraza-kubernetes-operator-bundle)" \
  make catalog.publish VERSION=vX.Y.Z
# -> ghcr.io/networking-incubator/coraza-kubernetes-operator-catalog:vX.Y.Z
```

**Pass `BUNDLE_IMGS` from the second release onward.** With it unset,
`catalog.build` sees the `bundle/` directory `make bundle` just produced and
renders *only* that one bundle. The `alpha` channel names every earlier version
too, because `catalog.update` added them with `replaces`, and a channel entry
with no bundle content fails the `opm validate` step inside
`catalog/Dockerfile`. `list_bundle_images.py` reads the channel entries and
prints the bundle image for each, which is exactly the set that must be
rendered.

It builds *and* pushes in one step by design: docker's default image store
cannot hold a manifest list and `buildx --load` rejects several platforms, so a
registry is the only destination a multi-platform build can write to. Keeping
that in its own target is what stops `make catalog.build` from ever pushing.

> **Never point `catalog.push` at a tag `catalog.publish` already published.**
> Both default to `CATALOG_IMG`. Pushing a single-architecture image over a
> manifest list replaces it and leaves the release unpullable everywhere else.
> Override `CATALOG_IMG_TAG` for host-platform pushes.

**4. Smoke-test the catalog** on a cluster with OLM, before OperatorHub sees
it. One catalog image serves both generations, so smoke-test both.

OLMv1, on a cluster with operator-controller:

```bash
make catalog.deploy.olmv1 VERSION=vX.Y.Z   # ClusterCatalog (cluster-scoped)
make olmv1.install OLMV1_INSTALL_NAMESPACE=coraza-olm-test   # then verify as in section 4
make olmv1.uninstall catalog.undeploy.olmv1
```

OLMv0:

```bash
make catalog.deploy VERSION=vX.Y.Z    # CatalogSource in the olm namespace
# create an OperatorGroup + Subscription (channel: alpha), then verify as in section 4
make catalog.undeploy
```

`CATALOG_NAMESPACE` defaults to `olm`; on OpenShift the marketplace namespace
is `openshift-marketplace`.

**5. Submit to OperatorHub:**

```bash
export GIT_USER=... GIT_EMAIL=... GITHUB_TOKEN=...   # classic PAT with repo on the fork
gh auth setup-git                                     # for the HTTPS push
./hack/publish_operatorhub.sh --version X.Y.Z --fork networking-incubator
```

Use the **bare** semver here, no `v`. This clones
`k8s-operatorhub/community-operators`, copies the bundle to
`operators/coraza-kubernetes-operator/X.Y.Z/`, syncs `ci.yaml`, commits with
sign-off, pushes to the fork and opens the PR. It refuses to overwrite a
version that already exists upstream unless you pass `--force`, and
`--dry-run` stages everything without pushing.

> `make release.operatorhub VERSION=vX.Y.Z` wraps the same script but passes no
> `--fork`, which defaults to `$GIT_USER`. Call the script directly, as above,
> unless your `GIT_USER` really is the fork owner.

Then watch the PR for OperatorHub CI feedback until it merges.

## Troubleshooting

| Symptom | Cause |
|---|---|
| `no matches for operators.coreos.com/v1alpha1` | You are talking to a cluster without OLM — usually the wrong kubeconfig or context. Check `kubectl config current-context`. |
| `permission_denied: The token provided does not match expected scopes` on push | GHCR needs a **classic** PAT with `write:packages` (fine-grained PATs do not work for the container registry), plus write access to that specific package. `gh auth refresh -h github.com -s write:packages`. |
| `no match for platform in manifest` from `run bundle` | The bundle image is single-arch and does not match your **workstation** (`run bundle` pulls it locally). Build it multi-arch. |
| `ImagePullBackOff` on the unpack job | The bundle image is private, or single-arch and does not match the **cluster** nodes. |
| `ImagePullBackOff` on the manager pod | The CSV references a manager image that is private or not published. |
| CSV stuck `Pending` with no InstallPlan | Usually a missing OperatorGroup, or one whose install mode does not match `AllNamespaces`. |
| `version 'X.Y.Z-rc.N' must be X.Y.Z` | `bundle.opp` and `release.operatorhub` deliberately refuse prereleases. Only `make bundle` accepts them. |
| `no matches for olm.operatorframework.io/v1` | The cluster has no OLMv1. Check with `kubectl get crd clusterextensions.olm.operatorframework.io`; on OCP it is GA and enabled by default since 4.18, but can be turned off as a cluster capability. |
| `ClusterCatalog` never reaches `Serving` | catalogd could not pull the catalog image. It pulls the image itself rather than through the kubelet, so a `kind load docker-image` does not make the image reachable and a self-signed registry needs its CA in catalogd's `--pull-cas-dir`. |
| `ClusterExtension` stuck with `Progressing=True` and a retrying reason | Resolution found no matching bundle (wrong `packageName`, channel, or catalog selector), or the resolved bundle failed to apply. `.status.conditions` carries the reason; there is no InstallPlan or CSV to inspect on this path. |

## Related

- [RELEASE.md](../RELEASE.md) — the full release process; its "OLM" section and Step 7 are the source of truth for the release steps above
- [content/explanation/olm-install-paths.md](content/explanation/olm-install-paths.md) — why both OLM generations are supported and why OLMv0 is deprecated
- [content/howto/install-openshift-operatorhub.md](content/howto/install-openshift-operatorhub.md) — end-user install on OpenShift

| File | Role |
|---|---|
| `bundle/base/csv-template.yaml` | CSV template — edit to change OLM metadata |
| `bundle/base/ci.yaml` | OperatorHub PR metadata (`reviewers`, `updateGraph`); copied to `bundle/ci.yaml` by `make bundle` |
| `hack/generate_bundle.py` | Renders the Helm chart into the bundle |
| `catalog/coraza-kubernetes-operator/catalog.yaml` | Package and channel definitions (no bundle content) |
| `hack/update_catalog.py` | Adds new versions to the catalog channel |
| `catalog/Dockerfile` | Multi-stage build; runs `opm render` to embed bundle content |
| `hack/publish_operatorhub.sh` | Opens the community-operators PR |
| `hack/operatorhub_opp_test.sh` | Runs the OPP tiers against a staged bundle |
