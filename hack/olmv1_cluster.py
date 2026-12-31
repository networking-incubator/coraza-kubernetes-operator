#!/usr/bin/env python3
"""Install OLMv1 on a KIND cluster and publish the operator's catalog to it.

OLMv1 (catalogd + operator-controller) installs an operator from a
`ClusterExtension` rather than a `Subscription`. Testing that path locally
needs more than `kubectl apply`, for one reason worth stating up front:

    catalogd pulls catalog images itself, using containers/image, NOT through
    the kubelet.

So `kind load docker-image` does nothing for a `ClusterCatalog` — the image has
to live in a registry that catalogd can reach and whose TLS it trusts. catalogd
runs with `--pull-cas-dir=/var/ca-certs`, mounting the CA of its own serving
certificate, which cert-manager issues from the ClusterIssuer `olmv1-ca` that
ships in the operator-controller manifest. Issuing the registry's certificate
from that same ClusterIssuer therefore makes catalogd (and operator-controller,
which pulls the bundle image the same way) trust it with no extra config.

The host pushes into that registry through a port-forward. Docker treats
127.0.0.0/8 as an insecure registry, so pushing to localhost:5000 works without
trusting the CA on the host side; the in-cluster pull still goes over verified
TLS via the Service DNS name.

Subcommands:

    install    cert-manager, operator-controller and the in-cluster registry
    publish    build the bundle and catalog images and push them to it
"""

import argparse
import json
import os
import socket
import subprocess
import sys
import tempfile
import time
from contextlib import contextmanager
from pathlib import Path

import yaml

REPO_ROOT = Path(__file__).resolve().parent.parent

CERT_MANAGER_VERSION = os.environ.get("CERT_MANAGER_VERSION", "v1.18.2")
OLMV1_VERSION = os.environ.get("OLMV1_VERSION", "v1.12.0")
OPM_VERSION = os.environ.get("OPM_VERSION", "v1.64.0")

CERT_MANAGER_MANIFEST = (
    f"https://github.com/cert-manager/cert-manager/releases/download/"
    f"{CERT_MANAGER_VERSION}/cert-manager.yaml"
)
OLMV1_MANIFEST = (
    f"https://github.com/operator-framework/operator-controller/releases/download/"
    f"{OLMV1_VERSION}/operator-controller.yaml"
)

REGISTRY_NAMESPACE = "olmv1-registry"
REGISTRY_NAME = "docker-registry"
REGISTRY_PORT = 5000
# The address catalogd and operator-controller use. The host pushes the same
# repositories through a port-forward on localhost; only the address differs,
# the stored repository path and tag are identical.
REGISTRY_IN_CLUSTER = f"{REGISTRY_NAME}.{REGISTRY_NAMESPACE}.svc:{REGISTRY_PORT}"

PACKAGE_NAME = "coraza-kubernetes-operator"
CHANNEL = "alpha"

# The namespace the ClusterExtension installs into. Fixed rather than generated
# per test run, because the service CA shim below has to exist before the
# operator's pod is scheduled. Keep the default in sync with
# OLMV1_INSTALL_NAMESPACE in the Makefile and with the install docs.
INSTALL_NAMESPACE = os.environ.get("OLMV1_INSTALL_NAMESPACE", "coraza-system")

# generate_bundle.py renders the chart with openshift.enabled=true, so the
# shipped bundle expects the OpenShift service-ca-operator to issue the
# operator's serving certificate into this Secret and to inject the CA into
# this ConfigMap under service-ca.crt. KIND has no such operator, so without a
# stand-in the operator pod never starts: both mounts fail.
SERVING_CERT_SECRET = f"{PACKAGE_NAME}-service-ca-cert"
SERVICE_CA_CONFIGMAP = f"{PACKAGE_NAME}-service-ca"


# ---------------------------------------------------------------------------
# Shell helpers
# ---------------------------------------------------------------------------


def run(args: list[str], **kwargs) -> subprocess.CompletedProcess:
    print(f"+ {' '.join(args)}", flush=True)
    return subprocess.run(args, check=True, **kwargs)


def kubectl(context: str, *args: str, **kwargs) -> subprocess.CompletedProcess:
    return run(["kubectl", "--context", context, *args], **kwargs)


def kubectl_apply_yaml(context: str, docs: str) -> None:
    print(f"+ kubectl --context {context} apply -f - (stdin)", flush=True)
    subprocess.run(
        ["kubectl", "--context", context, "apply", "-f", "-"],
        input=docs.encode(),
        check=True,
    )


# ---------------------------------------------------------------------------
# Install
# ---------------------------------------------------------------------------


def deploy_cert_manager(context: str) -> None:
    """Install cert-manager, which operator-controller requires."""
    kubectl(context, "apply", "-f", CERT_MANAGER_MANIFEST)
    for deployment in ("cert-manager", "cert-manager-webhook", "cert-manager-cainjector"):
        kubectl(
            context, "-n", "cert-manager", "wait", "--for=condition=Available",
            f"deployment/{deployment}", "--timeout=300s",
        )


def deploy_operator_controller(context: str) -> None:
    """Install catalogd and operator-controller (the OLMv1 control plane).

    The upstream install.sh is deliberately not used: it also applies
    default-catalogs.yaml, which pulls the whole OperatorHub catalog and is
    pure cost for a single-package test.
    """
    kubectl(context, "apply", "-f", OLMV1_MANIFEST)
    for deployment in ("catalogd-controller-manager", "operator-controller-controller-manager"):
        kubectl(
            context, "-n", "olmv1-system", "wait", "--for=condition=Available",
            f"deployment/{deployment}", "--timeout=300s",
        )


def registry_manifests() -> str:
    """Registry whose TLS certificate comes from the ClusterIssuer catalogd trusts."""
    docs = [
        {
            "apiVersion": "v1",
            "kind": "Namespace",
            "metadata": {"name": REGISTRY_NAMESPACE},
        },
        {
            "apiVersion": "cert-manager.io/v1",
            "kind": "Certificate",
            "metadata": {"name": REGISTRY_NAME, "namespace": REGISTRY_NAMESPACE},
            "spec": {
                "secretName": f"{REGISTRY_NAME}-tls",
                "dnsNames": [
                    f"{REGISTRY_NAME}.{REGISTRY_NAMESPACE}.svc",
                    f"{REGISTRY_NAME}.{REGISTRY_NAMESPACE}.svc.cluster.local",
                    "localhost",
                ],
                "ipAddresses": ["127.0.0.1"],
                # olmv1-ca ships in the operator-controller manifest and signs
                # catalogd's serving cert, whose CA catalogd loads from
                # --pull-cas-dir. Sharing the issuer is what makes the pull work.
                "issuerRef": {
                    "name": "olmv1-ca",
                    "kind": "ClusterIssuer",
                    "group": "cert-manager.io",
                },
            },
        },
        {
            "apiVersion": "apps/v1",
            "kind": "Deployment",
            "metadata": {"name": REGISTRY_NAME, "namespace": REGISTRY_NAMESPACE},
            "spec": {
                "replicas": 1,
                "selector": {"matchLabels": {"app": REGISTRY_NAME}},
                "template": {
                    "metadata": {"labels": {"app": REGISTRY_NAME}},
                    "spec": {
                        "containers": [
                            {
                                "name": "registry",
                                "image": "registry:3",
                                "ports": [{"containerPort": REGISTRY_PORT}],
                                "env": [
                                    {"name": "REGISTRY_HTTP_ADDR", "value": f"0.0.0.0:{REGISTRY_PORT}"},
                                    {"name": "REGISTRY_HTTP_TLS_CERTIFICATE", "value": "/certs/tls.crt"},
                                    {"name": "REGISTRY_HTTP_TLS_KEY", "value": "/certs/tls.key"},
                                ],
                                "volumeMounts": [
                                    {"name": "certs", "mountPath": "/certs", "readOnly": True},
                                ],
                            }
                        ],
                        "volumes": [
                            {"name": "certs", "secret": {"secretName": f"{REGISTRY_NAME}-tls"}},
                        ],
                    },
                },
            },
        },
        {
            "apiVersion": "v1",
            "kind": "Service",
            "metadata": {"name": REGISTRY_NAME, "namespace": REGISTRY_NAMESPACE},
            "spec": {
                "selector": {"app": REGISTRY_NAME},
                "ports": [{"port": REGISTRY_PORT, "targetPort": REGISTRY_PORT}],
            },
        },
    ]
    return "\n---\n".join(yaml.safe_dump(doc) for doc in docs)


def deploy_registry(context: str) -> None:
    kubectl_apply_yaml(context, registry_manifests())
    kubectl(
        context, "-n", REGISTRY_NAMESPACE, "wait", "--for=condition=Available",
        f"deployment/{REGISTRY_NAME}", "--timeout=300s",
    )


def service_ca_shim_manifests(namespace: str) -> str:
    """Stand in for the OpenShift service-ca-operator, which KIND does not have.

    Issues the serving certificate the bundle's Deployment mounts, with the
    same Secret name and the same DNS names the service CA would sign
    (<service>.<namespace>.svc and its .cluster.local form). The matching
    ConfigMap key is filled in by the test once the ClusterExtension has
    created the ConfigMap.

    This substitutes a platform component, not anything the operator ships:
    the bundle under test stays exactly the one that would be published.
    """
    docs = [
        {
            "apiVersion": "v1",
            "kind": "Namespace",
            "metadata": {"name": namespace},
        },
        {
            "apiVersion": "cert-manager.io/v1",
            "kind": "Issuer",
            "metadata": {"name": "service-ca-shim", "namespace": namespace},
            "spec": {"selfSigned": {}},
        },
        {
            "apiVersion": "cert-manager.io/v1",
            "kind": "Certificate",
            "metadata": {"name": "service-ca-shim", "namespace": namespace},
            "spec": {
                "secretName": SERVING_CERT_SECRET,
                "dnsNames": [
                    f"{PACKAGE_NAME}.{namespace}.svc",
                    f"{PACKAGE_NAME}.{namespace}.svc.cluster.local",
                ],
                "issuerRef": {"name": "service-ca-shim", "kind": "Issuer", "group": "cert-manager.io"},
            },
        },
    ]
    return "\n---\n".join(yaml.safe_dump(doc) for doc in docs)


def deploy_service_ca_shim(context: str, namespace: str) -> None:
    kubectl_apply_yaml(context, service_ca_shim_manifests(namespace))
    kubectl(
        context, "-n", namespace, "wait", "--for=condition=Ready",
        "certificate/service-ca-shim", "--timeout=120s",
    )


def install(context: str) -> None:
    deploy_cert_manager(context)
    deploy_operator_controller(context)
    deploy_registry(context)
    deploy_service_ca_shim(context, INSTALL_NAMESPACE)
    print(f"OLMv1 install complete (install namespace: {INSTALL_NAMESPACE})")


# ---------------------------------------------------------------------------
# Publish
# ---------------------------------------------------------------------------


def _free_local_port() -> int:
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        return sock.getsockname()[1]


@contextmanager
def port_forward(context: str, local_port: int):
    """Port-forward the in-cluster registry so the host can push into it."""
    proc = subprocess.Popen(
        [
            "kubectl", "--context", context, "-n", REGISTRY_NAMESPACE,
            "port-forward", f"svc/{REGISTRY_NAME}", f"{local_port}:{REGISTRY_PORT}",
        ],
        stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL,
    )
    try:
        deadline = time.monotonic() + 60
        while time.monotonic() < deadline:
            if proc.poll() is not None:
                raise SystemExit("kubectl port-forward exited before becoming ready")
            try:
                with socket.create_connection(("127.0.0.1", local_port), timeout=1):
                    break
            except OSError:
                time.sleep(0.5)
        else:
            raise SystemExit(f"port-forward to {REGISTRY_NAME} never became reachable")
        yield
    finally:
        proc.terminate()
        try:
            proc.wait(timeout=10)
        except subprocess.TimeoutExpired:
            proc.kill()


def render_catalog(container_tool: str, bundle_dir: Path, bundle_ref: str, out_dir: Path) -> None:
    """Render an FBC from the local bundle directory, pointed at bundle_ref.

    `opm render <directory>` emits a complete olm.bundle document but leaves
    `image` empty, because a directory has no registry address. The bundle
    content and the pushed image are built from the same directory, so filling
    that one field in is sound and avoids needing the host to pull from the
    in-cluster registry just to read metadata.
    """
    if not bundle_dir.is_absolute():
        raise SystemExit(f"bundle_dir must be absolute to bind-mount it, got {bundle_dir}")

    result = subprocess.run(
        [
            container_tool, "run", "--rm",
            "-v", f"{bundle_dir}:/tmp/bundle:ro",
            "--entrypoint", "/bin/opm",
            f"quay.io/operator-framework/opm:{OPM_VERSION}",
            "render", "/tmp/bundle", "-o", "yaml",
        ],
        check=True,
        capture_output=True,
    )

    docs = [d for d in yaml.safe_load_all(result.stdout.decode()) if d]
    bundles = [d for d in docs if d.get("schema") == "olm.bundle"]
    if len(bundles) != 1:
        raise SystemExit(
            f"expected exactly one olm.bundle from `opm render {bundle_dir}`, got {len(bundles)}.\n"
            f"opm stderr:\n{result.stderr.decode().strip()}"
        )

    bundle = bundles[0]
    bundle["image"] = bundle_ref
    csv_name = bundle["name"]

    package = {
        "schema": "olm.package",
        "name": PACKAGE_NAME,
        "defaultChannel": CHANNEL,
    }
    channel = {
        "schema": "olm.channel",
        "package": PACKAGE_NAME,
        "name": CHANNEL,
        "entries": [{"name": csv_name}],
    }

    out_dir.mkdir(parents=True, exist_ok=True)
    catalog_path = out_dir / "catalog.yaml"
    catalog_path.write_text(
        "\n---\n".join(yaml.safe_dump(d) for d in (package, channel, bundle)),
        encoding="utf-8",
    )
    print(f"rendered FBC for {csv_name} -> {catalog_path} (bundle image {bundle_ref})")


def crane_push(container_tool: str, crane: Path, local_tag: str, remote_ref: str) -> None:
    """Push a locally built image into the port-forwarded registry.

    `docker push` is unusable here. On Docker Desktop the daemon runs inside a
    VM, so the kubectl port-forward listening on the host's localhost is not
    reachable from it and the push fails with "connection refused". crane runs
    as an ordinary host process, which is the whole reason it is a dependency.
    --insecure skips verification of the registry's cert on this hop; the pull
    that catalogd and operator-controller perform in-cluster still goes over
    verified TLS against the Service DNS name.
    """
    if not crane.is_file():
        raise SystemExit(f"{crane} is missing; run `make crane`")

    with tempfile.TemporaryDirectory() as tmp:
        archive = Path(tmp) / "image.tar"
        run([container_tool, "save", local_tag, "-o", str(archive)])
        run([str(crane), "push", str(archive), remote_ref, "--insecure"])


def build_and_push(container_tool: str, crane: Path, local_tag: str, remote_ref: str,
                   dockerfile: Path, build_context: Path,
                   build_args: list[str] | None = None) -> None:
    run([
        container_tool, "build", "-t", local_tag,
        *(build_args or []),
        "-f", str(dockerfile), str(build_context),
    ])
    crane_push(container_tool, crane, local_tag, remote_ref)


def publish(context: str, version: str, container_tool: str, crane: Path, bundle_dir: Path) -> str:
    """Build and push bundle and catalog images; return the in-cluster catalog ref.

    bundle_dir comes from the Makefile's BUNDLE_DIR rather than being assumed,
    so this publishes the tree `make bundle` actually generated.
    """
    if not (bundle_dir / "manifests").is_dir():
        raise SystemExit(f"{bundle_dir}/manifests is missing; run `make bundle` first")

    local_port = _free_local_port()
    host = f"localhost:{local_port}"

    bundle_repo = f"{PACKAGE_NAME}-bundle"
    catalog_repo = f"{PACKAGE_NAME}-catalog"
    bundle_in_cluster = f"{REGISTRY_IN_CLUSTER}/{bundle_repo}:{version}"
    catalog_in_cluster = f"{REGISTRY_IN_CLUSTER}/{catalog_repo}:{version}"

    with port_forward(context, local_port):
        build_and_push(
            container_tool, crane,
            f"{bundle_repo}:{version}", f"{host}/{bundle_repo}:{version}",
            bundle_dir / "bundle.Dockerfile", bundle_dir,
        )

        with tempfile.TemporaryDirectory() as tmp:
            staging = Path(tmp) / "catalog"
            render_catalog(container_tool, bundle_dir, bundle_in_cluster, staging / PACKAGE_NAME)
            # BUNDLE_IMGS is empty: the FBC is already rendered, so the catalog
            # Dockerfile only has to copy and validate it. That keeps the build
            # offline, which matters because the bundle image it references
            # lives at an address only the cluster can resolve.
            (staging / "bundles").mkdir(parents=True, exist_ok=True)
            build_and_push(
                container_tool, crane,
                f"{catalog_repo}:{version}", f"{host}/{catalog_repo}:{version}",
                REPO_ROOT / "catalog" / "Dockerfile", staging,
                build_args=[
                    "--build-arg", f"OPM_VERSION={OPM_VERSION}",
                    "--build-arg", "BUNDLE_IMGS=",
                ],
            )

    print(f"catalog image available in-cluster at {catalog_in_cluster}")
    return catalog_in_cluster


# ---------------------------------------------------------------------------
# Main
# ---------------------------------------------------------------------------


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("action", choices=["install", "publish"])
    parser.add_argument("--context", default="kind-coraza-olmv1")
    parser.add_argument("--version", default="v0.0.0-dev")
    parser.add_argument(
        "--container-tool",
        default=os.environ.get("CONTAINER_TOOL", "docker"),
        help="container runtime for build/save/run; the Makefile passes CONTAINER_TOOL",
    )
    parser.add_argument(
        "--crane",
        default=str(REPO_ROOT / "bin" / "crane"),
        help="path to crane; the Makefile passes $(CRANE), which honours LOCALBIN",
    )
    parser.add_argument(
        "--bundle-dir",
        default=str(REPO_ROOT / "bundle"),
        help="bundle tree to publish; the Makefile passes $(BUNDLE_DIR)",
    )
    parser.add_argument(
        "--output-ref-file",
        help="write the in-cluster catalog image ref here (publish only)",
    )
    args = parser.parse_args()

    if args.action == "install":
        install(args.context)
    else:
        ref = publish(
            args.context, args.version,
            args.container_tool, Path(args.crane).resolve(),
            # Absolute: BUNDLE_DIR is relative in the Makefile, and a relative
            # path silently bind-mounts the wrong thing into the opm container.
            Path(args.bundle_dir).resolve(),
        )
        if args.output_ref_file:
            Path(args.output_ref_file).write_text(ref + "\n", encoding="utf-8")


if __name__ == "__main__":
    main()
