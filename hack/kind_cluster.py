#!/usr/bin/env python3
# pylint: disable=missing-function-docstring,missing-module-docstring
# flake8: noqa: E501
#
# NOTE: generally you should run this from the Makefile ("make cluster.kind")

import argparse
import ipaddress
import json
import os
import re
import sys
import time

from lib.constants import HELM_CHART_DIR, HELM_RELEASE_NAME
from lib.container_runtime import detect_container_runtime
from lib.error import die
from lib.run import run

# ---------------------------------------------------------------------------
# Constants
# ---------------------------------------------------------------------------

DEFAULT_NAMESPACE = "integration-tests"
GATEWAY_API_URL = (
    "https://github.com/kubernetes-sigs/gateway-api"
    "/releases/download/v1.6.1/standard-install.yaml"
)
SAIL_REPO = "https://istio-ecosystem.github.io/sail-operator"
OTEL_OPERATOR_REPO = "https://open-telemetry.github.io/opentelemetry-helm-charts"
KIND_CLUSTER_NAME_RE = re.compile(r"[a-z0-9](?:[-a-z0-9]{0,61}[a-z0-9])?")


# ---------------------------------------------------------------------------
# Environment Helpers
# ---------------------------------------------------------------------------


def require_env(key: str) -> str:
    """Read a required environment variable or exit."""
    value = os.environ.get(key)
    if not value:
        die(f"{key} environment variable is required")
        return ""  # unreachable
    return value


def get_kind_context(name: str) -> str:
    return f"kind-{name}"


def kind_cluster_name(value: str) -> str:
    """Accept the DNS-label names KIND uses for clusters."""
    if not KIND_CLUSTER_NAME_RE.fullmatch(value):
        raise argparse.ArgumentTypeError("must be a lowercase DNS label up to 63 characters")
    return value


# ---------------------------------------------------------------------------
# KIND Cluster Lifecycle
# ---------------------------------------------------------------------------


def sync_kind_provider() -> None:
    """Set KIND_EXPERIMENTAL_PROVIDER from the detected container runtime.

    The kind binary reads this env var to choose its provider. When podman is
    the runtime, kind needs KIND_EXPERIMENTAL_PROVIDER=podman for both create
    and delete. Deriving it here (from CONTAINER_TOOL / autodetection) means
    users no longer have to set it alongside CONTAINER_TOOL. An explicit value
    already in the environment is left untouched.
    """
    if os.environ.get("KIND_EXPERIMENTAL_PROVIDER"):
        return
    if detect_container_runtime() == "podman":
        os.environ["KIND_EXPERIMENTAL_PROVIDER"] = "podman"


def create_cluster(name: str) -> None:
    """Create a KIND cluster (no-op if it already exists)."""
    sync_kind_provider()
    print(f"Creating kind cluster: {name}")
    result = run(f"kind get clusters | grep -q '^{name}$'", check=False)
    if result.returncode == 0:
        print(f"Cluster {name} already exists, skipping creation")
    else:
        run(f"kind create cluster --name {name}")


def delete_cluster(name: str) -> None:
    sync_kind_provider()
    print(f"Deleting kind cluster: {name}")
    run(f"kind delete cluster --name {name}", check=False)


# ---------------------------------------------------------------------------
# Image Build & Load
# ---------------------------------------------------------------------------


def build_images() -> None:
    print("Building container images")
    run("make build.image")


def load_images(name: str) -> None:
    print(f"Loading images into kind cluster: {name}")
    run("make cluster.load-images")


# ---------------------------------------------------------------------------
# Gateway API
# ---------------------------------------------------------------------------


def deploy_gateway_api_crds(context: str) -> None:
    print("Deploying Gateway API CRDs")
    run(f"kubectl --context {context} apply -f {GATEWAY_API_URL}")


# ---------------------------------------------------------------------------
# MetalLB
# ---------------------------------------------------------------------------


def _kind_network_ipv4_cidr(network: dict) -> str:
    """Extract the IPv4 CIDR of the kind network from docker or podman JSON.

    docker reports {"IPAM": {"Config": [{"Subnet": ..., "IPRange": ...}]}};
    podman reports {"subnets": [{"subnet": ..., "gateway": ...}]}. Podman also
    accepts docker-compatible output in some versions, so both are handled.
    """
    ipam_config = network.get("IPAM", {}).get("Config") or []
    for entry in ipam_config:
        subnet = entry.get("Subnet", "")
        if subnet and ":" not in subnet:
            return entry.get("IPRange") or subnet

    for entry in network.get("subnets") or []:
        subnet = entry.get("subnet", "")
        if subnet and ":" not in subnet:
            return subnet

    raise ValueError("No IPv4 subnet found for the kind network")


def get_kind_network_range() -> str:
    """Derive a MetalLB IP pool from the KIND container network subnet.

    Returns an empty string when the network cannot be inspected, so the caller
    can fall back to a ClusterIP Gateway instead of failing the whole setup.
    """
    runtime = detect_container_runtime()
    result = run(f"{runtime} network inspect kind", check=False, capture_output=True)
    if result.returncode != 0:
        print(
            f"WARNING: could not inspect the kind {runtime} network",
            file=sys.stderr,
        )
        return ""

    try:
        pool_size = int(os.environ.get("METALLB_POOL_SIZE", "128"))
        if pool_size > 255 or pool_size < 1:
            print(f"WARNING: Unusual METALLB_POOL_SIZE: {pool_size}", file=sys.stderr)

        networks = json.loads(result.stdout)
        cidr = _kind_network_ipv4_cidr(networks[0])
        net = ipaddress.ip_network(cidr)
        if pool_size > net.num_addresses - 2:
            raise ValueError("METALLB_POOL_SIZE exceeds usable subnet addresses")
        last = net.broadcast_address - 1
        first = net.broadcast_address - pool_size
        return f"{first}-{last}"
    except (ValueError, KeyError, IndexError, TypeError, json.JSONDecodeError) as e:
        print(f"WARNING: could not derive a MetalLB range: {e}", file=sys.stderr)
        return ""


def deploy_metallb(context: str) -> bool:
    """Deploy MetalLB. Returns True on success, False if METALLB_VERSION is unset."""
    metallb_version = os.environ.get("METALLB_VERSION")
    if not metallb_version:
        print("WARNING: METALLB_VERSION is not set, skipping MetalLB", file=sys.stderr)
        return False

    print("Deploying MetalLB")
    try:
        metallb_manifest_url = (
            f"https://raw.githubusercontent.com/metallb/metallb"
            f"/v{metallb_version}/config/manifests/metallb-native.yaml"
        )
        run(
            f"kubectl --context {context} apply --server-side "
            f"-f {metallb_manifest_url}",
            capture_output=True,
        )
        run(
            f"kubectl --context {context} wait --for=condition=Available "
            f"deployment/controller -n metallb-system --timeout=300s",
            capture_output=True,
        )
        # Webhook may not exist in all MetalLB versions
        run(
            f"kubectl --context {context} wait --for=condition=Ready "
            f"pod -l component=webhook-server -n metallb-system --timeout=300s",
            check=False, capture_output=True,
        )
        return True
    except Exception as e:
        die(f"Failed to deploy MetalLB: {e}")
        return False  # unreachable


def create_metallb_manifests(context: str, iprange: str) -> None:
    """Create the MetalLB IPAddressPool and L2Advertisement."""
    print("Creating MetalLB pool and L2Advertisement")
    manifests = f"""
apiVersion: metallb.io/v1beta1
kind: IPAddressPool
metadata:
  namespace: metallb-system
  name: kube-services
spec:
  addresses:
  - {iprange}
---
apiVersion: metallb.io/v1beta1
kind: L2Advertisement
metadata:
  name: kube-services
  namespace: metallb-system
spec:
  ipAddressPools:
  - kube-services
"""
    # The MetalLB validating webhook can lag behind the controller rollout on a
    # fresh cluster; retry until it accepts the pool.
    for attempt in range(1, 7):
        if run(
            f"echo '{manifests}' | kubectl --context {context} apply --server-side -f -",
            check=False,
        ).returncode == 0:
            return
        print(f"MetalLB webhook not ready (attempt {attempt}), retrying in 5s", file=sys.stderr)
        time.sleep(5)
    die("Failed to create the MetalLB IPAddressPool after 6 attempts")


# ---------------------------------------------------------------------------
# Istio (Sail Operator)
# ---------------------------------------------------------------------------


def resolve_sail_version(istio_version: str) -> str:
    """Pick a Sail operator chart that supports the requested Istio version.

    Sail chart releases share the Istio minor version they ship, so an override
    on a different minor can never manage the requested control plane.
    """
    minor = ".".join(istio_version.split(".")[:2])
    override = os.environ.get("SAIL_OPERATOR_VERSION", "").strip()
    if override:
        if not re.fullmatch(r"[0-9]+\.[0-9]+\.[0-9]+", override):
            die(f"invalid SAIL_OPERATOR_VERSION: {override!r} (expected X.Y.Z)")
        if ".".join(override.split(".")[:2]) != minor:
            die(
                f"SAIL_OPERATOR_VERSION {override} does not match ISTIO_VERSION "
                f"{istio_version}: the Sail operator chart must use Istio minor {minor}.x"
            )
        return override

    result = run(
        "helm search repo sail-operator/sail-operator --versions -o json",
        check=False, capture_output=True,
    )
    if result.returncode == 0:
        try:
            entries = json.loads(result.stdout or "[]")
        except json.JSONDecodeError:
            entries = []
        versions = [
            entry.get("version", "")
            for entry in entries
            if isinstance(entry, dict)
        ]
        matching = [
            version for version in versions
            if re.fullmatch(r"[0-9]+\.[0-9]+\.[0-9]+", version)
            and version.startswith(minor + ".")
        ]
        if matching:
            newest = max(matching, key=lambda version: tuple(int(part) for part in version.split(".")))
            return newest

    die(
        f"no sail-operator chart found for Istio {minor}: "
        f"set SAIL_OPERATOR_VERSION to a {minor}.x release"
    )
    return ""  # unreachable


def deploy_istio_sail(context: str) -> None:
    """Install the Sail operator via Helm and wait for readiness."""
    istio_version = require_env("ISTIO_VERSION")

    print("Deploying Istio Sail Operator")
    run(f"helm repo add sail-operator {SAIL_REPO}")
    # Named, not a bare `helm repo update`: that updates every repo in the
    # caller's helm config and fails the whole command if any one of them is
    # unreachable, so an unrelated stale repo on a developer's machine would
    # break cluster setup.
    run("helm repo update sail-operator")

    sail_version = resolve_sail_version(istio_version)
    print(f"Using Sail operator {sail_version} for Istio {istio_version}")
    run(f"kubectl --context {context} create namespace sail-operator", check=False)

    result = run(
        f"helm list --namespace sail-operator --kube-context {context} "
        f"-o json | grep -q sail-operator",
        check=False,
    )
    if result.returncode != 0:
        run(
            f"helm install sail-operator sail-operator/sail-operator "
            f"--version {sail_version} "
            f"--namespace sail-operator --kube-context {context}"
        )
    else:
        print("Sail operator already installed, skipping")

    run(
        f"kubectl --context {context} wait --for=condition=Available "
        f"deployment/sail-operator -n sail-operator --timeout=300s"
    )


def create_istio_control_plane(context: str) -> None:
    """Create the Istio CR for the control plane and wait for readiness."""
    istio_version = require_env("ISTIO_VERSION")

    run(f"kubectl --context {context} create namespace coraza-system", check=False)

    print("Creating Istio control-plane")
    istio_cr = f"""
apiVersion: sailoperator.io/v1
kind: Istio
metadata:
  namespace: coraza-system
  name: coraza
spec:
  namespace: coraza-system
  version: v{istio_version}
  values:
    pilot:
      env:
        PILOT_GATEWAY_API_CONTROLLER_NAME: "istio.io/gateway-controller"
        PILOT_ENABLE_GATEWAY_API: "true"
        PILOT_ENABLE_GATEWAY_API_STATUS: "true"
        PILOT_ENABLE_ALPHA_GATEWAY_API: "false"
        PILOT_ENABLE_GATEWAY_API_DEPLOYMENT_CONTROLLER: "true"
        PILOT_ENABLE_GATEWAY_API_GATEWAYCLASS_CONTROLLER: "false"
        PILOT_GATEWAY_API_DEFAULT_GATEWAYCLASS_NAME: "istio"
        PILOT_MULTI_NETWORK_DISCOVER_GATEWAY_API: "false"
        ENABLE_GATEWAY_API_MANUAL_DEPLOYMENT: "false"
        PILOT_ENABLE_GATEWAY_API_CA_CERT_ONLY: "true"
        PILOT_ENABLE_GATEWAY_API_COPY_LABELS_ANNOTATIONS: "false"
"""
    run(f"echo '{istio_cr}' | kubectl --context {context} apply -f -")
    run(
        f"kubectl --context {context} --namespace coraza-system wait "
        "--for=condition=Ready istio/coraza --timeout=300s"
    )


# ---------------------------------------------------------------------------
# Gateway
# ---------------------------------------------------------------------------


def create_gateway_class(context: str) -> None:
    print("Creating GatewayClass for Istio")
    gateway_class = """
apiVersion: gateway.networking.k8s.io/v1
kind: GatewayClass
metadata:
  name: istio
spec:
  controllerName: istio.io/gateway-controller
"""
    run(f"echo '{gateway_class}' | kubectl --context {context} apply -f -")


def create_gateway(context: str, loadbalancer: bool) -> None:
    """Create the sample Gateway, optionally with ClusterIP annotation."""
    run(f"kubectl --context {context} create namespace {DEFAULT_NAMESPACE}", check=False)

    print("Creating Gateway for Istio")
    gw_manifest = "config/samples/gateway.yaml"
    ns_ctx = f"--context {context} -n {DEFAULT_NAMESPACE}"
    if loadbalancer:
        run(f"kubectl {ns_ctx} apply -f {gw_manifest}")
    else:
        run(
            f"kubectl annotate -f {gw_manifest} "
            f"networking.istio.io/service-type=ClusterIP "
            f"--local -o yaml "
            f"| kubectl {ns_ctx} apply -f -"
        )

    run(
        f"kubectl --context {context} -n {DEFAULT_NAMESPACE} wait "
        "--for=condition=Programmed gateway/coraza-gateway --timeout=300s"
    )


# ---------------------------------------------------------------------------
# OpenTelemetry Operator
# ---------------------------------------------------------------------------


def deploy_opentelemetry_operator(context: str) -> None:
    """Install the OpenTelemetry Operator via Helm and wait for readiness."""
    otel_operator_version = require_env("OTEL_OPERATOR_VERSION")
    print("Deploying OpenTelemetry Operator")
    run(f"helm repo add open-telemetry {OTEL_OPERATOR_REPO}")
    # Named for the same reason as in deploy_istio_sail.
    run("helm repo update open-telemetry")

    ns = "opentelemetry-operator-system"
    run(
        f"helm upgrade --install opentelemetry-operator "
        f"open-telemetry/opentelemetry-operator "
        f"--version {otel_operator_version} "
        f"--namespace {ns} --create-namespace --kube-context {context} "
        f"--set admissionWebhooks.certManager.enabled=false "
        f"--set admissionWebhooks.autoGenerateCert.enabled=true "
        f'--set "manager.collectorImage.repository='
        f'ghcr.io/open-telemetry/opentelemetry-collector-releases/'
        f'opentelemetry-collector-contrib"'
    )

    run(
        f"kubectl --context {context} wait --for=condition=Available "
        f"deployment/opentelemetry-operator "
        f"-n {ns} --timeout=300s"
    )


# ---------------------------------------------------------------------------
# Operator Deployment
# ---------------------------------------------------------------------------


def deploy_coraza_operator(context: str) -> None:
    """Deploy the Coraza operator via Helm and wait for readiness."""
    print("Deploying Coraza Operator")
    collector_arg = ""
    if os.environ.get("INSTALL_OTEL_OPERATOR", "").lower() == "true":
        collector_arg = (
            "--set-string "
            "observability.collectorAddress="
            "central-waf-als-collector.coraza-central-waf-telemetry.svc.cluster.local:4317"
        )

    image_repo = os.environ.get(
        "CONTROLLER_MANAGER_CONTAINER_IMAGE_BASE",
        "ghcr.io/networking-incubator/coraza-kubernetes-operator",
    )
    image_tag = os.environ.get("CONTROLLER_MANAGER_CONTAINER_IMAGE_TAG", "v0.0.0-dev")

    run(
        f"helm upgrade --install {HELM_RELEASE_NAME} {HELM_CHART_DIR} "
        f"--namespace coraza-system "
        f"--create-namespace "
        f"--set image.repository={image_repo} "
        f"--set image.tag={image_tag} "
        f"--set createNamespace=false "
        f"--set istio.revision=coraza "
        f"{collector_arg} "
        f"--kube-context {context}"
    )

    run(
        f"kubectl --context {context} --namespace coraza-system wait "
        "--for=condition=Available "
        "deployment/coraza-kubernetes-operator --timeout=300s"
    )


# ---------------------------------------------------------------------------
# Full Cluster Setup
# ---------------------------------------------------------------------------


def setup_cluster(name: str) -> None:
    """End-to-end cluster setup: create, load images, install components."""
    if os.environ.get("SKIP_IMAGE_BUILD", "").lower() != "true":
        build_images()
    create_cluster(name)
    load_images(name)

    context = get_kind_context(name)

    deploy_gateway_api_crds(context)

    # MetalLB works on any runtime whose kind network exposes an IPv4 subnet
    # (docker and podman both do); without one the Gateway falls back to
    # ClusterIP.
    metallb_enabled = False
    iprange = get_kind_network_range()
    if not iprange:
        print("Skipping MetalLB: no IPv4 range for the kind network", file=sys.stderr)
    elif deploy_metallb(context):
        create_metallb_manifests(context, iprange)
        metallb_enabled = True

    deploy_istio_sail(context)
    create_istio_control_plane(context)
    create_gateway_class(context)
    # Default off: OTC sidecars overload CI load tests. Enable with make cluster.kind.otel.
    if os.environ.get("INSTALL_OTEL_OPERATOR", "").lower() == "true":
        deploy_opentelemetry_operator(context)
    else:
        print("Skipping OpenTelemetry Operator (set INSTALL_OTEL_OPERATOR=true to enable)")
    create_gateway(context, metallb_enabled)

    # The OLMv1 e2e installs the operator from a ClusterExtension instead, and
    # two operators reconciling the same CRDs would fight. Skipping the Helm
    # release leaves everything else (Gateway API and Istio CRDs, which the
    # manager's watches need at startup) in place.
    if os.environ.get("SKIP_OPERATOR_INSTALL", "").lower() == "true":
        print("Skipping Helm operator install (SKIP_OPERATOR_INSTALL=true)")
    else:
        deploy_coraza_operator(context)

    print("Cluster setup complete")


# ---------------------------------------------------------------------------
# Main
# ---------------------------------------------------------------------------


def main() -> None:
    parser = argparse.ArgumentParser(description="Manage KIND integration clusters")
    parser.add_argument(
        "action",
        choices=["create", "delete", "setup", "otel-operator"],
        help="otel-operator installs the OpenTelemetry Operator on an existing cluster, as setup does "
        "with INSTALL_OTEL_OPERATOR=true",
    )
    parser.add_argument("--name", default="coraza-kubernetes-operator-integration", type=kind_cluster_name)
    args = parser.parse_args()

    if args.action == "create":
        create_cluster(args.name)
    elif args.action == "setup":
        setup_cluster(args.name)
    elif args.action == "delete":
        delete_cluster(args.name)
    elif args.action == "otel-operator":
        deploy_opentelemetry_operator(get_kind_context(args.name))


if __name__ == "__main__":
    main()
