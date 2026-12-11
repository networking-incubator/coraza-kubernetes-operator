import os
import json

from .error import die
from .run import run

# ---------------------------------------------------------------------------
# Container Runtime Detection
# ---------------------------------------------------------------------------

_container_runtime: str = ""


def detect_container_runtime() -> str:
    """Detect whether docker or podman is available. Caches the result."""
    global _container_runtime
    if _container_runtime:
        return _container_runtime

    # Honor an explicit CONTAINER_TOOL override (matches the Makefile variable).
    # This lets callers force a runtime instead of relying on autodetection.
    override = os.environ.get("CONTAINER_TOOL", "").strip()
    if override:
        if override not in ("docker", "podman"):
            die(f"CONTAINER_TOOL must be 'docker' or 'podman', got '{override}'")
        _container_runtime = override
        return _container_runtime

    # Prefer docker if its daemon is reachable. Some Docker CLI builds omit
    # Client.Platform.Name from `docker version --format json`, so checking
    # daemon availability directly (rather than parsing that field) avoids
    # misdetecting a working Docker install as podman when both are present.
    result = run("docker info", check=False, capture_output=True)
    if result.returncode == 0:
        _container_runtime = "docker"
        # Detect podman-docker wrapper: when podman is aliased as docker,
        # `docker info` succeeds but the output mentions "podman".
        if "emulate docker cli using podman." in (result.stdout or "").lower():
            _container_runtime = "podman"

        return _container_runtime

    # Fall back to podman
    result = run("podman version", check=False, capture_output=True)
    if result.returncode == 0:
        _container_runtime = "podman"
        return _container_runtime

    die("Neither docker nor podman is available")
    return ""  # unreachable, satisfies type checker



# ---------------------------------------------------------------------------
# Image Builds
# ---------------------------------------------------------------------------

# Platforms built for a multi-arch build. Keep in sync with the
# operatorframework.io/arch.* labels in bundle/base/csv-template.yaml.
DEFAULT_PLATFORMS = "linux/amd64,linux/arm64"
BUILDX_CACHE_SCOPE = "controller-manager"


def image_build_commands(
    runtime: str,
    image: str,
    args: list[str],
    *,
    multi_arch: bool,
    platforms: str,
    buildx_cache: bool = False,
) -> list[list[str]]:
    """Return the commands that build image from args (build flags and context).

    Without multi_arch the image is built for the host platform and kept in the
    local image store, and nothing is pushed.

    With multi_arch every platform is built and the result is pushed as one
    manifest list. The two are fused because of docker, not because of manifest
    lists: docker's default image store cannot hold one, and `buildx --load`
    rejects several platforms, so the registry is the only destination a docker
    multi-platform build can write to. Podman's local storage does hold a
    manifest list, which is why its branch below really is a local build
    followed by a separate push. Both are kept behind catalog.publish so the
    caller gets one behaviour rather than one that depends on the runtime.
    """
    if buildx_cache:
        if multi_arch:
            die("BuildKit cache mode cannot be combined with a multi-architecture publish")
        if runtime != "docker":
            die("BuildKit GitHub Actions cache mode requires Docker Buildx")
        return [
            [
                "docker",
                "buildx",
                "build",
                "--load",
                "--cache-from",
                f"type=gha,scope={BUILDX_CACHE_SCOPE}",
                "--cache-to",
                f"type=gha,mode=max,scope={BUILDX_CACHE_SCOPE}",
                "-t",
                image,
                *args,
            ]
        ]
    if not multi_arch:
        return [[runtime, "build", "-t", image, *args]]
    if runtime == "podman":
        return [
            ["podman", "manifest", "rm", image],
            ["podman", "build", "--platform", platforms, "--manifest", image, *args],
            ["podman", "manifest", "push", "--all", image, f"docker://{image}"],
        ]
    return [["docker", "buildx", "build", "--platform", platforms, "--push", "-t", image, *args]]
