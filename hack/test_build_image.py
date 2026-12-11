"""Tests for host-platform and multi-arch image build commands."""

import os
import shutil
import subprocess
import tempfile
import unittest
from pathlib import Path
from unittest import mock

from build_image import parse_args
from lib.container_runtime import image_build_commands

ARGS = ["--label", "a=b c", "-f", "Dockerfile", "."]
PLATFORMS = "linux/amd64,linux/arm64"
REPO_ROOT = Path(__file__).resolve().parent.parent


class ImageBuildCommandsTest(unittest.TestCase):
    def test_host_platform_builds_locally_and_never_pushes(self):
        for runtime in ("docker", "podman"):
            commands = image_build_commands(runtime, "img:v1", ARGS, multi_arch=False, platforms=PLATFORMS)
            self.assertEqual(commands, [[runtime, "build", "-t", "img:v1", *ARGS]])
            flat = [arg for cmd in commands for arg in cmd]
            self.assertNotIn("--push", flat)
            self.assertNotIn("push", flat)

    def test_docker_buildx_cache_loads_locally_and_never_pushes(self):
        commands = image_build_commands(
            "docker",
            "img:v1",
            ARGS,
            multi_arch=False,
            buildx_cache=True,
            platforms=PLATFORMS,
        )
        self.assertEqual(
            commands,
            [
                [
                    "docker",
                    "buildx",
                    "build",
                    "--load",
                    "--cache-from",
                    "type=gha,scope=controller-manager",
                    "--cache-to",
                    "type=gha,mode=max,scope=controller-manager",
                    "-t",
                    "img:v1",
                    *ARGS,
                ]
            ],
        )
        flat = commands[0]
        self.assertNotIn("--push", flat)
        self.assertNotIn("push", flat)

    def test_docker_multi_arch_uses_buildx_and_pushes(self):
        self.assertEqual(
            image_build_commands("docker", "img:v1", ARGS, multi_arch=True, platforms=PLATFORMS),
            [["docker", "buildx", "build", "--platform", PLATFORMS, "--push", "-t", "img:v1", *ARGS]],
        )

    def test_podman_multi_arch_builds_and_pushes_a_manifest(self):
        self.assertEqual(
            image_build_commands("podman", "img:v1", ARGS, multi_arch=True, platforms=PLATFORMS),
            [
                ["podman", "manifest", "rm", "img:v1"],
                ["podman", "build", "--platform", PLATFORMS, "--manifest", "img:v1", *ARGS],
                ["podman", "manifest", "push", "--all", "img:v1", "docker://img:v1"],
            ],
        )


class ParseArgsTest(unittest.TestCase):
    """Multi-arch must come from the explicit CLI flag, never from the environment.

    A manifest-list build always pushes, so no ambient variable may turn a plain
    `make build.image` into a publish.
    """

    def test_without_the_flag(self):
        self.assertEqual(
            parse_args(["img:v1", "-f", "Dockerfile", "."]),
            (False, False, "img:v1", ["-f", "Dockerfile", "."]),
        )

    def test_with_the_flag(self):
        self.assertEqual(parse_args(["--multi-arch", "img:v1", "."]), (True, False, "img:v1", ["."]))

    def test_with_the_buildx_cache_flag(self):
        self.assertEqual(parse_args(["--buildx-cache", "img:v1", "."]), (False, True, "img:v1", ["."]))

    def test_the_flag_is_only_recognised_in_first_position(self):
        # Anything later belongs to the build args and must reach the runtime
        # verbatim, not silently enable a push.
        multi_arch, buildx_cache, image, args = parse_args(["img:v1", "--multi-arch", "."])
        self.assertFalse(multi_arch)
        self.assertFalse(buildx_cache)
        self.assertEqual((image, args), ("img:v1", ["--multi-arch", "."]))

    def test_environment_cannot_enable_multi_arch(self):
        for name in ("MULTI_ARCH", "BUILDX_CACHE", "PUSH"):
            with mock.patch.dict(os.environ, {name: "1"}):
                multi_arch, buildx_cache, _, _ = parse_args(["img:v1", "."])
                self.assertFalse(multi_arch, name)
                self.assertFalse(buildx_cache, name)

    def test_too_few_arguments_exits(self):
        with mock.patch("build_image.die", side_effect=SystemExit(1)):
            with self.assertRaises(SystemExit):
                parse_args(["--multi-arch", "img:v1"])


@unittest.skipIf(shutil.which("make") is None, "make not installed")
class MakefileTargetsTest(unittest.TestCase):
    """No environment variable may turn a build target into a publish.

    CATALOG_BUILD_FLAGS must stay a plain `=` assignment. With `?=` an exported
    CATALOG_BUILD_FLAGS=--multi-arch reaches catalog.build and pushes the
    catalog, defeating the point of a separate catalog.publish.
    """

    def dry_run(self, target, **env):
        result = subprocess.run(
            ["make", "-n", target],
            cwd=REPO_ROOT,
            env={**os.environ, **env},
            capture_output=True,
            text=True,
            check=False,
        )
        self.assertEqual(result.returncode, 0, result.stderr)
        return result.stdout

    def test_catalog_build_ignores_the_environment(self):
        self.assertNotIn("--multi-arch", self.dry_run("catalog.build", CATALOG_BUILD_FLAGS="--multi-arch"))

    def test_catalog_build_does_not_push(self):
        self.assertNotIn("--multi-arch", self.dry_run("catalog.build"))

    def test_catalog_publish_builds_multi_arch(self):
        self.assertIn("--multi-arch", self.dry_run("catalog.publish"))

    def test_build_image_never_builds_multi_arch(self):
        self.assertNotIn("--multi-arch", self.dry_run("build.image"))

    def test_ci_build_uses_buildx_cache_without_pushing(self):
        command = self.dry_run("build.image.ci")
        self.assertIn("--buildx-cache", command)
        self.assertNotIn("--multi-arch", command)

    def test_cached_versioned_tool_recreates_symlink_without_compiling(self):
        with tempfile.TemporaryDirectory() as temp_dir:
            localbin = Path(temp_dir)
            versioned = localbin / "controller-gen-v0.21.0"
            versioned.write_text("cached tool\n")
            versioned.chmod(0o755)
            target = localbin / "controller-gen"

            result = subprocess.run(
                [
                    "make",
                    "controller-gen",
                    f"LOCALBIN={localbin}",
                    f"CONTROLLER_GEN={target}",
                ],
                cwd=REPO_ROOT,
                capture_output=True,
                text=True,
                check=False,
            )

            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertTrue(target.is_symlink())
            self.assertEqual(target.resolve(), versioned)
            self.assertNotIn("Downloading", result.stdout)


if __name__ == "__main__":
    unittest.main()
