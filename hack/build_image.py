#!/usr/bin/env python3
"""
Build a container image with the detected container runtime.

Builds for the host platform and pushes nothing. With --buildx-cache, Docker
uses the GitHub Actions BuildKit cache and loads the result into the local image
store; this mode also never pushes.

With --multi-arch it builds every platform in PLATFORMS (default
linux/amd64,linux/arm64) and pushes the result as one manifest list. That flag
both builds and publishes, because a manifest list cannot be kept locally, so
only release targets pass it; no environment variable turns it on.

Usage: build_image.py [--multi-arch|--buildx-cache] <image> <build args...> <context>
"""

import os
import shlex
import subprocess
import sys

from lib.container_runtime import (
    DEFAULT_PLATFORMS,
    detect_container_runtime,
    image_build_commands,
)
from lib.error import die

MULTI_ARCH_FLAG = "--multi-arch"
BUILDX_CACHE_FLAG = "--buildx-cache"


def parse_args(argv: list[str]) -> tuple[bool, bool, str, list[str]]:
    """Split argv into (multi_arch, buildx_cache, image, build args).

    Build mode comes from one leading flag only. It is deliberately not readable
    from the environment: a manifest-list build always pushes, so no ambient
    variable should be able to turn a plain build into a publish. The cache mode
    is explicit for the same reason and always loads rather than pushes.
    """
    multi_arch = bool(argv) and argv[0] == MULTI_ARCH_FLAG
    buildx_cache = bool(argv) and argv[0] == BUILDX_CACHE_FLAG
    if multi_arch or buildx_cache:
        argv = argv[1:]
    if len(argv) < 2:
        die(
            "usage: build_image.py "
            f"[{MULTI_ARCH_FLAG}|{BUILDX_CACHE_FLAG}] <image> <build args...> <context>"
        )
    return multi_arch, buildx_cache, argv[0], argv[1:]


def main():
    multi_arch, buildx_cache, image, build_args = parse_args(sys.argv[1:])

    commands = image_build_commands(
        detect_container_runtime(),
        image,
        build_args,
        multi_arch=multi_arch,
        buildx_cache=buildx_cache,
        platforms=os.environ.get("PLATFORMS", "").strip() or DEFAULT_PLATFORMS,
    )
    for cmd in commands:
        if cmd[1:3] == ["manifest", "rm"]:
            # Drop a podman manifest left by an earlier run; usually there is none.
            subprocess.run(cmd, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, check=False)
            continue
        print(f"+ {shlex.join(cmd)}", flush=True)
        result = subprocess.run(cmd, check=False)
        if result.returncode != 0:
            sys.exit(result.returncode)


if __name__ == "__main__":
    main()
