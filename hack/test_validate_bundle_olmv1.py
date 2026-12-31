"""Tests for the OLMv1 bundle constraint checks.

Each test breaks one OLMv1 constraint in a copy of the committed bundle and
asserts the checker reports it. A checker that silently passes everything would
be worse than no checker at all, because the `bundle-validate` CI job would
look like it covers the ClusterExtension install path when it does not.
"""

import copy
import tempfile
import unittest
from pathlib import Path

import yaml

from validate_bundle_olmv1 import validate

REPO_ROOT = Path(__file__).resolve().parent.parent
BUNDLE_DIR = REPO_ROOT / "bundle"


def _write_yaml(path: Path, doc: dict) -> None:
    path.write_text(yaml.safe_dump(doc), encoding="utf-8")


def _load_yaml(path: Path) -> dict:
    return yaml.safe_load(path.read_text(encoding="utf-8"))


def _minimal_bundle(root: Path) -> Path:
    """Build a compliant bundle from scratch.

    Deliberately not a copy of bundle/: that tree is generated, so a fresh
    checkout does not have it and `make test.tools` would skip every case
    here, leaving a checker that accepts anything looking like it passes CI.
    Only the fields the checker reads are present.
    """
    bundle = root / "bundle"
    (bundle / "manifests").mkdir(parents=True)
    (bundle / "metadata").mkdir(parents=True)

    _write_yaml(bundle / "metadata" / "annotations.yaml", {
        "annotations": {
            "operators.operatorframework.io.bundle.mediatype.v1": "registry+v1",
            "operators.operatorframework.io.bundle.package.v1": "coraza-kubernetes-operator",
        }
    })
    _write_yaml(bundle / "manifests" / "coraza-kubernetes-operator.clusterserviceversion.yaml", {
        "apiVersion": "operators.coreos.com/v1alpha1",
        "kind": "ClusterServiceVersion",
        "metadata": {"name": "coraza-kubernetes-operator.v0.0.0"},
        "spec": {
            "installModes": [
                {"type": "AllNamespaces", "supported": True},
                {"type": "OwnNamespace", "supported": False},
                {"type": "SingleNamespace", "supported": False},
                {"type": "MultiNamespace", "supported": False},
            ],
            "install": {"spec": {"clusterPermissions": [
                {"serviceAccountName": "coraza-kubernetes-operator", "rules": [
                    {"apiGroups": ["waf.k8s.coraza.io"], "resources": ["engines"], "verbs": ["get"]},
                ]},
            ]}},
        },
    })
    return bundle


class ValidateBundleOLMv1Test(unittest.TestCase):
    """Each case stages a bundle, breaks one thing, and checks the message."""

    def stage(self) -> Path:
        """Create a compliant bundle in a temp dir that lives for one test."""
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        return _minimal_bundle(Path(tmp.name))

    def csv_path(self, bundle: Path) -> Path:
        matches = sorted((bundle / "manifests").glob("*.clusterserviceversion.yaml"))
        self.assertEqual(len(matches), 1, "expected exactly one CSV in the staged bundle")
        return matches[0]

    def edit_csv(self, bundle: Path, mutate) -> None:
        path = self.csv_path(bundle)
        csv = _load_yaml(path)
        mutate(csv)
        _write_yaml(path, csv)

    # -- baselines ---------------------------------------------------------

    def test_fixture_satisfies_every_constraint(self):
        self.assertEqual(validate(self.stage()), [])

    def test_committed_bundle_satisfies_every_constraint(self):
        """Guards the real artifact, when it has been generated."""
        if not (BUNDLE_DIR / "manifests").is_dir():
            self.skipTest("bundle/manifests is absent; run `make bundle` first")
        self.assertEqual(validate(BUNDLE_DIR), [])

    # -- one broken constraint per test ------------------------------------

    def test_rejects_non_registryv1_mediatype(self):
        bundle = self.stage()
        path = bundle / "metadata" / "annotations.yaml"
        annotations = _load_yaml(path)
        annotations["annotations"]["operators.operatorframework.io.bundle.mediatype.v1"] = "plain"
        _write_yaml(path, annotations)

        errors = validate(bundle)
        self.assertTrue(any("mediatype" in e for e in errors), errors)

    def test_rejects_install_mode_other_than_allnamespaces(self):
        bundle = self.stage()

        def enable_own_namespace(csv):
            for mode in csv["spec"]["installModes"]:
                if mode["type"] == "OwnNamespace":
                    mode["supported"] = True

        self.edit_csv(bundle, enable_own_namespace)

        errors = validate(bundle)
        self.assertTrue(any("OwnNamespace" in e for e in errors), errors)

    def test_rejects_allnamespaces_being_unsupported(self):
        bundle = self.stage()

        def disable_all_namespaces(csv):
            for mode in csv["spec"]["installModes"]:
                if mode["type"] == "AllNamespaces":
                    mode["supported"] = False

        self.edit_csv(bundle, disable_all_namespaces)

        errors = validate(bundle)
        self.assertTrue(any("AllNamespaces" in e for e in errors), errors)

    def test_rejects_webhook_definitions(self):
        bundle = self.stage()

        def add_webhook(csv):
            csv["spec"]["webhookdefinitions"] = [
                {"generateName": "vengine.kb.io", "type": "ValidatingAdmissionWebhook"}
            ]

        self.edit_csv(bundle, add_webhook)

        errors = validate(bundle)
        self.assertTrue(any("webhookdefinition" in e for e in errors), errors)

    def test_rejects_dependencies_file(self):
        bundle = self.stage()
        _write_yaml(bundle / "metadata" / "dependencies.yaml", {"dependencies": []})

        errors = validate(bundle)
        self.assertTrue(any("dependencies.yaml" in e for e in errors), errors)

    def test_rejects_unsupported_property_types(self):
        for prop_type in ("olm.gvk.required", "olm.package.required", "olm.constraint"):
            with self.subTest(property=prop_type):
                bundle = self.stage()
                _write_yaml(
                    bundle / "metadata" / "properties.yaml",
                    {"properties": [{"type": prop_type, "value": {}}]},
                )

                errors = validate(bundle)
                self.assertTrue(any(prop_type in e for e in errors), errors)

    def test_rejects_operatorconditions_rbac(self):
        bundle = self.stage()

        def grant_operator_conditions(csv):
            permissions = csv["spec"]["install"]["spec"]["clusterPermissions"]
            rules = copy.deepcopy(permissions[0]["rules"])
            rules.append({
                "apiGroups": ["operators.coreos.com"],
                "resources": ["operatorconditions"],
                "verbs": ["get"],
            })
            permissions[0]["rules"] = rules

        self.edit_csv(bundle, grant_operator_conditions)

        errors = validate(bundle)
        self.assertTrue(any("operatorconditions" in e for e in errors), errors)


if __name__ == "__main__":
    unittest.main()
