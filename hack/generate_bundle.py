#!/usr/bin/env python3
"""
Generate an OLM operator bundle from the Helm chart.

Runs helm template, extracts the Deployment spec, ClusterRole rules,
and ServiceAccount name, then injects them into the CSV template.
Populates metadata.annotations.alm-examples from owned CRs in config/samples.
Additional manifests (Service, CRDs) are copied into bundle/manifests/.
"""

import argparse
import copy
import datetime
import json
import os
import re
import shutil
import sys
from pathlib import Path

import yaml

from lib.error import die
from lib.run import run
from lib.yaml_helpers import SemverYAML, load_yaml_docs, write_yaml


class LiteralBlockStr(str):
    """Multiline string that PyYAML emits as a literal block (|) for readability."""


def _represent_literal_block_str(dumper, data):
    return dumper.represent_scalar("tag:yaml.org,2002:str", str(data), style="|")


yaml.add_representer(LiteralBlockStr, _represent_literal_block_str)

# ---------------------------------------------------------------------------
# Constants
# ---------------------------------------------------------------------------

# Resource kinds to include as extra bundle manifests (beyond CRDs and the CSV).
BUNDLE_RESOURCE_KINDS = {"Service"}

# The bundle is rendered for OpenShift, where the chart takes the xDS serving
# certificate from the service CA: the Service annotation issues the key pair,
# and the Deployment mounts this ConfigMap for the CA. It must ship with the
# bundle or the operator pod never starts. Other ConfigMaps stay out.
SERVICE_CA_BUNDLE_ANNOTATION = "service.beta.openshift.io/inject-cabundle"


def is_bundle_manifest(doc: dict) -> bool:
    """Report whether a rendered document ships as an extra bundle manifest."""
    if doc.get("kind") in BUNDLE_RESOURCE_KINDS:
        return True
    annotations = doc.get("metadata", {}).get("annotations") or {}
    return doc.get("kind") == "ConfigMap" and annotations.get(SERVICE_CA_BUNDLE_ANNOTATION) == "true"

# Kinds rendered by Helm that are NOT included in the bundle.
EXCLUDED_KINDS = {"Namespace", "PodDisruptionBudget", "ServiceMonitor",
                  "ServiceAccount", "ClusterRole", "ClusterRoleBinding",
                  "Role", "RoleBinding"}

# Default when --min-kube-version is omitted. Keep in sync with KUBE_VERSION in the Makefile.
DEFAULT_MIN_KUBE_VERSION = "1.32.0"

# CRD apiVersion prefix for OLM alm-examples (owned APIs only).
OWNED_API_PREFIX = "waf.k8s.coraza.io/"

# Display order for alm-examples (RuleSet before Engine: engine references the ruleset).
_ALM_EXAMPLE_KIND_ORDER = {"RuleSet": 0, "Engine": 1}

# OperatorHub requires createdAt in this exact shape.
CREATED_AT_FORMAT = "%Y-%m-%dT%H:%M:%SZ"
CREATED_AT_PATTERN = re.compile(r"^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}Z$")

# Target platforms the bundle can be rendered for. OperatorHub.io requires a
# bundle that works on vanilla Kubernetes; "openshift" is for the separate
# redhat-openshift-ecosystem/community-operators-prod submission.
PLATFORMS = ("kubernetes", "openshift")


def resolve_created_at(explicit: str | None) -> str:
    """
    Return the CSV createdAt stamp.

    SOURCE_DATE_EPOCH is honoured so a rebuild of the same commit produces an
    identical bundle; reviewers diff regenerated bundles against the submitted
    ones.
    """
    if explicit:
        if not CREATED_AT_PATTERN.match(explicit):
            die(f"--created-at must match yyyy-mm-ddThh:mm:ssZ, got '{explicit}'")
        return explicit

    epoch = os.environ.get("SOURCE_DATE_EPOCH")
    if epoch:
        try:
            when = datetime.datetime.fromtimestamp(int(epoch), tz=datetime.timezone.utc)
        except ValueError:
            die(f"SOURCE_DATE_EPOCH must be an integer, got '{epoch}'")
    else:
        when = datetime.datetime.now(tz=datetime.timezone.utc)
    return when.strftime(CREATED_AT_FORMAT)

# ---------------------------------------------------------------------------
# Helm Rendering
# ---------------------------------------------------------------------------


def helm_values(platform: str) -> dict:
    """
    Return the Helm values the bundle is rendered with.

    tls.generate is off for every platform. The chart's generate branch mints a
    private key, and this render is published to a public Git repository and
    catalog image, so the key must never be produced here. Only kinds in
    BUNDLE_RESOURCE_KINDS reach the bundle today, which already excludes
    Secrets, but turning generation off states the intent rather than relying
    on that list staying unchanged.

    The serving Secret is therefore a prerequisite the cluster administrator
    creates before installing the bundle; see the CSV description.
    """
    values = {"tls.generate": "false"}
    if platform == "openshift":
        # OpenShift assigns the UID range through its SCC, and OpenShift
        # Service Mesh labels gateways with this revision.
        values["openshift.enabled"] = "true"
        values["istio.revision"] = "openshift-gateway"
    return values


def helm_template(chart_dir: str, release_name: str, namespace: str,
                  version: str, kube_version: str, platform: str) -> list:
    """Render the Helm chart and return parsed YAML documents."""
    sets = " ".join(f"--set {k}={v}" for k, v in helm_values(platform).items())
    cmd = (
        f"helm template {release_name} {chart_dir} "
        f"--namespace {namespace} "
        f"--kube-version {kube_version} "
        f"--version {version} "
        f"{sets}"
    )
    result = run(cmd, capture_output=True)
    docs = list(yaml.safe_load_all(result.stdout))
    return [d for d in docs if d is not None]


# ---------------------------------------------------------------------------
# Document Helpers
# ---------------------------------------------------------------------------


def find_by_kind(docs: list, kind: str) -> dict:
    """Return the first document matching the given kind, or None."""
    for doc in docs:
        if doc.get("kind") == kind:
            return doc
    return None


def find_all_by_kind(docs: list, kind: str) -> list:
    """Return all documents matching the given kind."""
    return [d for d in docs if d.get("kind") == kind]


def strip_helm_labels(doc: dict) -> dict:
    """Remove Helm-specific labels and namespace from a manifest."""
    doc = copy.deepcopy(doc)
    labels = doc.get("metadata", {}).get("labels", {})
    for key in list(labels.keys()):
        if (key.startswith("helm.sh/")
                or key == "app.kubernetes.io/managed-by"
                or key == "app.kubernetes.io/version"):
            del labels[key]
    if "namespace" in doc.get("metadata", {}):
        del doc["metadata"]["namespace"]
    return doc


def load_owned_cr_examples(samples_dir: Path) -> list:
    """
    Load Engine / RuleSet documents from config/samples for CSV alm-examples.
    Only includes APIs owned by this operator (waf.k8s.coraza.io).
    """
    if not samples_dir.is_dir():
        die(f"Samples directory not found: {samples_dir}")

    out = []
    for path in sorted(samples_dir.glob("*.yaml")):
        for doc in load_yaml_docs(str(path)):
            av = doc.get("apiVersion")
            if isinstance(av, str) and av.startswith(OWNED_API_PREFIX):
                out.append(copy.deepcopy(doc))

    def sort_key(d):
        kind = d.get("kind", "")
        name = (d.get("metadata") or {}).get("name") or ""
        return (_ALM_EXAMPLE_KIND_ORDER.get(kind, 99), name)

    out.sort(key=sort_key)
    return out


# ---------------------------------------------------------------------------
# CSV Builder
# ---------------------------------------------------------------------------


def override_container_image(deployment: dict, image: str):
    """Overwrite all container images in a Deployment with the given ref."""
    for container in deployment["spec"]["template"]["spec"]["containers"]:
        container["image"] = image


def build_csv(template_path: str, deployment: dict, cluster_role: dict,
              sa_name: str, version: str, image: str,
              replaces: str, channels: str, default_channel: str,
              package_name: str, min_kube_version: str,
              alm_examples: list, created_at: str,
              roles: list | None = None) -> dict:
    """Build the CSV by injecting Helm-rendered resources into the template."""
    with open(template_path) as f:
        csv = yaml.safe_load(f)

    csv["spec"]["minKubeVersion"] = min_kube_version

    csv["metadata"]["name"] = f"{package_name}.v{version}"
    csv["metadata"]["annotations"]["containerImage"] = image
    csv["metadata"]["annotations"]["createdAt"] = created_at
    alm_json = json.dumps(alm_examples, indent=2, ensure_ascii=False) + "\n"
    csv["metadata"]["annotations"]["alm-examples"] = LiteralBlockStr(alm_json)
    csv["spec"]["version"] = SemverYAML(version)

    if replaces:
        csv["spec"]["replaces"] = replaces

    deploy_spec = copy.deepcopy(deployment["spec"])
    csv["spec"]["install"]["spec"]["deployments"] = [
        {"name": deployment["metadata"]["name"], "spec": deploy_spec},
    ]

    rules = copy.deepcopy(cluster_role["rules"])
    csv["spec"]["install"]["spec"]["clusterPermissions"] = [
        {"serviceAccountName": sa_name, "rules": rules},
    ]

    if roles:
        permissions = []
        for role in roles:
            permissions.append({
                "serviceAccountName": sa_name,
                "rules": copy.deepcopy(role.get("rules", [])),
            })
        csv["spec"]["install"]["spec"]["permissions"] = permissions

    return csv


# ---------------------------------------------------------------------------
# Bundle Writer
# ---------------------------------------------------------------------------


def sanitize_manifest_name(doc: dict) -> str:
    """Generate a file name for a bundle manifest from its metadata."""
    kind = doc["kind"].lower()
    name = doc["metadata"]["name"]
    return f"{name}-{kind}.yaml"


def write_bundle(bundle_dir: str, csv: dict, extra_manifests: list,
                 crd_dir: str, version: str, channels: str,
                 default_channel: str, package_name: str):
    """Write all bundle artifacts (manifests, metadata, scorecard, Dockerfile)."""
    manifests_dir = os.path.join(bundle_dir, "manifests")
    metadata_dir = os.path.join(bundle_dir, "metadata")
    scorecard_dir = os.path.join(bundle_dir, "tests", "scorecard")

    for d in (manifests_dir, metadata_dir, scorecard_dir):
        if os.path.isdir(d):
            shutil.rmtree(d)
        os.makedirs(d)

    # CSV
    csv_path = os.path.join(manifests_dir, f"{package_name}.clusterserviceversion.yaml")
    write_yaml(csv_path, csv)
    print(f"  wrote {csv_path}", file=sys.stderr)

    # Extra manifests (e.g. Services)
    for doc in extra_manifests:
        path = os.path.join(manifests_dir, sanitize_manifest_name(doc))
        write_yaml(path, doc)
        print(f"  wrote {path}", file=sys.stderr)

    # CRDs
    for crd_file in sorted(Path(crd_dir).glob("*.yaml")):
        dest = os.path.join(manifests_dir, crd_file.name)
        shutil.copy2(str(crd_file), dest)
        print(f"  wrote {dest}", file=sys.stderr)

    # OLM annotations
    annotations = {
        "annotations": {
            "operators.operatorframework.io.bundle.mediatype.v1": "registry+v1",
            "operators.operatorframework.io.bundle.manifests.v1": "manifests/",
            "operators.operatorframework.io.bundle.metadata.v1": "metadata/",
            "operators.operatorframework.io.bundle.package.v1": package_name,
            "operators.operatorframework.io.bundle.channels.v1": channels,
            "operators.operatorframework.io.bundle.channel.default.v1": default_channel,
        }
    }
    annotations_path = os.path.join(metadata_dir, "annotations.yaml")
    write_yaml(annotations_path, annotations)
    print(f"  wrote {annotations_path}", file=sys.stderr)

    # Scorecard config
    scorecard_config = {
        "apiVersion": "scorecard.operatorframework.io/v1alpha3",
        "kind": "Configuration",
        "metadata": {"name": "config"},
        "stages": [{
            "parallel": True,
            "tests": [
                {
                    "entrypoint": ["scorecard-test", "basic-check-spec"],
                    "image": "quay.io/operator-framework/scorecard-test:v1.42.0",
                    "labels": {"suite": "basic", "test": "basic-check-spec-test"},
                },
                {
                    "entrypoint": ["scorecard-test", "olm-bundle-validation"],
                    "image": "quay.io/operator-framework/scorecard-test:v1.42.0",
                    "labels": {"suite": "olm", "test": "olm-bundle-validation-test"},
                },
            ],
        }],
    }
    scorecard_path = os.path.join(scorecard_dir, "config.yaml")
    write_yaml(scorecard_path, scorecard_config)
    print(f"  wrote {scorecard_path}", file=sys.stderr)

    # Dockerfile
    dockerfile_path = os.path.join(bundle_dir, "bundle.Dockerfile")
    with open(dockerfile_path, "w") as f:
        f.write(f"""FROM scratch

LABEL operators.operatorframework.io.bundle.mediatype.v1=registry+v1
LABEL operators.operatorframework.io.bundle.manifests.v1=manifests/
LABEL operators.operatorframework.io.bundle.metadata.v1=metadata/
LABEL operators.operatorframework.io.bundle.package.v1={package_name}
LABEL operators.operatorframework.io.bundle.channels.v1={channels}
LABEL operators.operatorframework.io.bundle.channel.default.v1={default_channel}

COPY manifests /manifests/
COPY metadata /metadata/
COPY tests/scorecard /tests/scorecard/
""")
    print(f"  wrote {dockerfile_path}", file=sys.stderr)

    # OperatorHub repo expects operators/<name>/ci.yaml; source lives under bundle/base/.
    ci_src = os.path.join(bundle_dir, "base", "ci.yaml")
    ci_dest = os.path.join(bundle_dir, "ci.yaml")
    if not os.path.isfile(ci_src):
        die(f"OperatorHub ci.yaml not found at {ci_src}")
    shutil.copy2(ci_src, ci_dest)
    print(f"  wrote {ci_dest}", file=sys.stderr)


# ---------------------------------------------------------------------------
# Main
# ---------------------------------------------------------------------------


def main():
    parser = argparse.ArgumentParser(description="Generate OLM bundle from Helm chart")
    parser.add_argument("--chart-dir", required=True, help="Path to the Helm chart directory")
    parser.add_argument("--bundle-dir", required=True, help="Path to the output bundle directory")
    parser.add_argument("--version", required=True, help="Operator version (semver, optional 'v' prefix is stripped)")
    parser.add_argument("--image", required=True, help="Operator container image ref (repo:tag or repo@sha256:digest)")
    parser.add_argument("--channels", default="alpha", help="Comma-separated OLM channel list")
    parser.add_argument("--default-channel", default="alpha", help="Default OLM channel")
    parser.add_argument("--replaces", default="", help="CSV version this replaces (e.g. coraza-kubernetes-operator.v0.2.0)")
    parser.add_argument("--package-name", default="coraza-kubernetes-operator", help="OLM package name")
    parser.add_argument("--release-name", default="coraza-kubernetes-operator", help="Helm release name for rendering")
    parser.add_argument("--namespace", default="coraza-system", help="Namespace for Helm rendering")
    parser.add_argument(
        "--min-kube-version",
        default=None,
        metavar="SEMVER",
        help=f"Kubernetes version for Helm --kube-version and CSV minKubeVersion (default: {DEFAULT_MIN_KUBE_VERSION})",
    )
    parser.add_argument(
        "--platform",
        choices=PLATFORMS,
        default="kubernetes",
        help="Target platform for the rendered bundle (default: kubernetes, for OperatorHub.io)",
    )
    parser.add_argument(
        "--created-at",
        default=None,
        metavar="TIMESTAMP",
        help="CSV createdAt (yyyy-mm-ddThh:mm:ssZ); defaults to SOURCE_DATE_EPOCH or now",
    )
    default_samples = Path(__file__).resolve().parent.parent / "config/samples"
    parser.add_argument(
        "--samples-dir",
        type=Path,
        default=default_samples,
        help=f"Directory with sample YAML for CSV alm-examples (default: {default_samples})",
    )
    args = parser.parse_args()

    version = args.version.lstrip("v")
    chart_dir = args.chart_dir
    crd_dir = os.path.join(chart_dir, "crds")
    template_path = os.path.join(args.bundle_dir, "base", "csv-template.yaml")

    if not os.path.isfile(template_path):
        die(f"CSV template not found at {template_path}")

    min_kube_version = args.min_kube_version or DEFAULT_MIN_KUBE_VERSION
    kube_version = min_kube_version

    created_at = resolve_created_at(args.created_at)

    # Render Helm chart
    print(f"Rendering Helm chart for {args.platform}...", file=sys.stderr)
    docs = helm_template(chart_dir, args.release_name, args.namespace, version,
                         kube_version, args.platform)
    print(f"  got {len(docs)} documents", file=sys.stderr)

    deployment = find_by_kind(docs, "Deployment")
    cluster_role = find_by_kind(docs, "ClusterRole")
    service_account = find_by_kind(docs, "ServiceAccount")
    roles = find_all_by_kind(docs, "Role")

    if not deployment:
        die("No Deployment found in Helm output")
    if not cluster_role:
        die("No ClusterRole found in Helm output")
    if not service_account:
        die("No ServiceAccount found in Helm output")

    override_container_image(deployment, args.image)
    sa_name = service_account["metadata"]["name"]

    extra_manifests = [strip_helm_labels(d) for d in docs if is_bundle_manifest(d)]

    alm_examples = load_owned_cr_examples(args.samples_dir)
    print(f"  alm-examples: {len(alm_examples)} owned CR(s) from {args.samples_dir}", file=sys.stderr)

    # Build and write bundle
    print("Building CSV...", file=sys.stderr)
    csv = build_csv(
        template_path=template_path,
        deployment=deployment,
        cluster_role=cluster_role,
        sa_name=sa_name,
        version=version,
        image=args.image,
        replaces=args.replaces,
        channels=args.channels,
        default_channel=args.default_channel,
        package_name=args.package_name,
        min_kube_version=min_kube_version,
        alm_examples=alm_examples,
        created_at=created_at,
        roles=roles,
    )
    csv = strip_helm_labels(csv)

    print("Writing bundle...", file=sys.stderr)
    write_bundle(
        bundle_dir=args.bundle_dir,
        csv=csv,
        extra_manifests=extra_manifests,
        crd_dir=crd_dir,
        version=version,
        channels=args.channels,
        default_channel=args.default_channel,
        package_name=args.package_name,
    )

    print("\nBundle generation complete.", file=sys.stderr)


if __name__ == "__main__":
    main()
