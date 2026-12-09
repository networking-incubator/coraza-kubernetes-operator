#!/usr/bin/env python3
"""
Build a container image with the detected container runtime.

Builds for the host platform and pushes nothing.

With --multi-arch it builds every platform in PLATFORMS (default
linux/amd64,linux/arm64) and pushes the result as one manifest list. That flag
both builds and publishes, because a manifest list cannot be kept locally, so
only release targets pass it; no environment variable turns it on.

Usage: build_image.py [--multi-arch] <image> <build args...> <context>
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


def parse_args(argv: list[str]) -> tuple[bool, str, list[str]]:
    """Split argv into (multi_arch, image, build args).

    Multi-arch comes from the leading flag only. It is deliberately not readable
    from the environment: a manifest-list build always pushes, so no ambient
    variable should be able to turn a plain build into a publish.
    """
    multi_arch = bool(argv) and argv[0] == MULTI_ARCH_FLAG
    if multi_arch:
        argv = argv[1:]
    if len(argv) < 2:
        die(f"usage: build_image.py [{MULTI_ARCH_FLAG}] <image> <build args...> <context>")
    return multi_arch, argv[0], argv[1:]


def main():
    multi_arch, image, build_args = parse_args(sys.argv[1:])

    commands = image_build_commands(
        detect_container_runtime(),
        image,
        build_args,
        multi_arch=multi_arch,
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
