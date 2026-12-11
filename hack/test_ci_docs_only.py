"""Tests for the conservative CI documentation-only path classifier."""

import subprocess
import unittest
from pathlib import Path


REPO_ROOT = Path(__file__).resolve().parent.parent
CLASSIFIER = REPO_ROOT / "hack" / "ci-docs-only.sh"


def classify(*paths: str) -> bool:
    result = subprocess.run(
        [str(CLASSIFIER), *paths],
        cwd=REPO_ROOT,
        check=True,
        capture_output=True,
        text=True,
    )
    return result.stdout.strip() == "true"


class DocsOnlyClassifierTest(unittest.TestCase):
    def test_documentation_content_is_docs_only(self):
        self.assertTrue(classify("README.md", "docs/content/howto/monitoring-waf-traffic.md"))
        self.assertTrue(classify("design/001-engine-api-target-ref-and-driver-redesign.md"))

    def test_empty_change_set_runs_full_ci(self):
        self.assertFalse(classify())

    def test_generated_sample_and_docs_tooling_run_full_ci(self):
        self.assertFalse(classify("docs/assets/samples/recommended-base-rules.yaml"))
        self.assertFalse(classify("docs/Dockerfile"))
        self.assertFalse(classify("docs/hugo.yaml"))

    def test_code_or_mixed_changes_run_full_ci(self):
        self.assertFalse(classify("internal/controller/engine_controller.go"))
        self.assertFalse(classify("README.md", "Makefile"))

    def test_repository_instructions_run_full_ci(self):
        self.assertFalse(classify("AGENTS.md"))
        self.assertFalse(classify("docs/AGENTS.md"))
        self.assertFalse(classify(".github/copilot-instructions.md"))


if __name__ == "__main__":
    unittest.main()
