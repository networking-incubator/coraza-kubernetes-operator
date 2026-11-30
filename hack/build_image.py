#!/usr/bin/env python3
"""
Build a container image with the detected container runtime.

Builds for the host platform by default. When MULTI_ARCH is set, builds every
platform in PLATFORMS (default linux/amd64,linux/arm64) and pushes the result
as one manifest list.

Usage: build_image.py <image> <build args...> <context>
"""

import os
import shlex
import subprocess
import sys

from lib.container_runtime import (
    DEFAULT_PLATFORMS,
    detect_container_runtime,
    image_build_commands,
    multi_arch_enabled,
)
from lib.error import die


def main():
    if len(sys.argv) < 3:
        die(f"usage: {sys.argv[0]} <image> <build args...> <context>")

    commands = image_build_commands(
        detect_container_runtime(),
        sys.argv[1],
        sys.argv[2:],
        multi_arch=multi_arch_enabled(),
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
