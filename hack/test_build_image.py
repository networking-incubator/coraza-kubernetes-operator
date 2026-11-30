"""Tests for host-platform and multi-arch image build commands."""

import os
import unittest
from unittest import mock

from lib.container_runtime import image_build_commands, multi_arch_enabled

ARGS = ["--label", "a=b c", "-f", "Dockerfile", "."]


class MultiArchEnabledTest(unittest.TestCase):
    def test_values(self):
        for value, want in [("", False), ("0", False), ("false", False), ("1", True), ("true", True)]:
            with mock.patch.dict(os.environ, {"MULTI_ARCH": value}):
                self.assertEqual(multi_arch_enabled(), want, value)

    def test_unset(self):
        with mock.patch.dict(os.environ, {}, clear=True):
            self.assertFalse(multi_arch_enabled())


class ImageBuildCommandsTest(unittest.TestCase):
    def test_host_platform(self):
        for runtime in ("docker", "podman"):
            self.assertEqual(
                image_build_commands(runtime, "img:v1", ARGS, multi_arch=False, platforms="linux/amd64"),
                [[runtime, "build", "-t", "img:v1", *ARGS]],
            )

    def test_docker_multi_arch_uses_buildx_and_pushes(self):
        self.assertEqual(
            image_build_commands("docker", "img:v1", ARGS, multi_arch=True, platforms="linux/amd64,linux/arm64"),
            [["docker", "buildx", "build", "--platform", "linux/amd64,linux/arm64", "--push", "-t", "img:v1", *ARGS]],
        )

    def test_podman_multi_arch_builds_and_pushes_a_manifest(self):
        self.assertEqual(
            image_build_commands("podman", "img:v1", ARGS, multi_arch=True, platforms="linux/amd64,linux/arm64"),
            [
                ["podman", "manifest", "rm", "img:v1"],
                ["podman", "build", "--platform", "linux/amd64,linux/arm64", "--manifest", "img:v1", *ARGS],
                ["podman", "manifest", "push", "--all", "img:v1", "docker://img:v1"],
            ],
        )


if __name__ == "__main__":
    unittest.main()
