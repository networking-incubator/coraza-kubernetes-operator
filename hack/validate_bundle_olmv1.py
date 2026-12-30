#!/usr/bin/env python3
"""Assert that the generated bundle is installable by OLMv1 (ClusterExtension).

`operator-sdk bundle validate` checks the bundle against OLMv0's rules. OLMv1
is stricter in a few places and silently refuses, or never resolves, a bundle
that trips them. The operator supports both install paths (see
docs/content/explanation/olm-install-paths.md), so the OLMv1 constraints have
to be guarded explicitly or an OLMv0-valid change can break the recommended
install path without any test noticing.

Run against a generated bundle directory:

    python3 hack/validate_bundle_olmv1.py bundle
"""

import argparse
import sys
from pathlib import Path

import yaml

# OLMv1 only reads registry+v1 bundles.
REQUIRED_MEDIATYPE = "registry+v1"
MEDIATYPE_ANNOTATION = "operators.operatorframework.io.bundle.mediatype.v1"

# OLMv1 installs in AllNamespaces mode only; it has no OperatorGroup and no
# way to express a watch namespace.
REQUIRED_INSTALL_MODES = {
    "AllNamespaces": True,
    "OwnNamespace": False,
    "SingleNamespace": False,
    "MultiNamespace": False,
}

# Dependency and constraint properties are an OLMv0 resolver feature. OLMv1
# does not implement them, so a bundle that declares one gets installed with
# the dependency silently unmet.
UNSUPPORTED_PROPERTY_TYPES = {
    "olm.gvk.required",
    "olm.package.required",
    "olm.constraint",
}

# The OperatorConditions API is OLMv0-only. An operator that expects to read or
# write its own OperatorCondition degrades on OLMv1, where the object is never
# created.
OPERATOR_CONDITIONS_RESOURCE = "operatorconditions"


def _load_yaml(path: Path) -> dict:
    with path.open(encoding="utf-8") as handle:
        return yaml.safe_load(handle) or {}


def _find_csv(manifests_dir: Path) -> Path:
    matches = sorted(manifests_dir.glob("*.clusterserviceversion.yaml"))
    if len(matches) != 1:
        raise SystemExit(
            f"expected exactly one ClusterServiceVersion in {manifests_dir}, found {len(matches)}"
        )
    return matches[0]


def check_mediatype(bundle_dir: Path) -> list[str]:
    annotations_path = bundle_dir / "metadata" / "annotations.yaml"
    if not annotations_path.is_file():
        return [f"{annotations_path} is missing"]
    annotations = _load_yaml(annotations_path).get("annotations") or {}
    mediatype = annotations.get(MEDIATYPE_ANNOTATION)
    if mediatype != REQUIRED_MEDIATYPE:
        return [
            f"bundle mediatype is {mediatype!r}, but OLMv1 only installs "
            f"{REQUIRED_MEDIATYPE!r} bundles ({MEDIATYPE_ANNOTATION})"
        ]
    return []


def check_install_modes(csv: dict) -> list[str]:
    declared = {
        mode.get("type"): mode.get("supported")
        for mode in csv.get("spec", {}).get("installModes") or []
    }
    errors = []
    for mode, want in REQUIRED_INSTALL_MODES.items():
        got = declared.get(mode)
        if got is None:
            errors.append(f"installMode {mode} is not declared; OLMv1 expects supported: {str(want).lower()}")
        elif got != want:
            errors.append(
                f"installMode {mode} is supported: {str(got).lower()}, "
                f"but OLMv1 requires supported: {str(want).lower()}"
            )
    return errors


def check_no_webhooks(csv: dict) -> list[str]:
    webhooks = csv.get("spec", {}).get("webhookdefinitions") or []
    if webhooks:
        names = ", ".join(w.get("generateName", "<unnamed>") for w in webhooks)
        return [
            f"CSV declares {len(webhooks)} webhookdefinition(s) ({names}); "
            "registry+v1 bundles with webhooks are not installable by OLMv1 "
            "without the experimental feature gate"
        ]
    return []


def check_no_dependencies(bundle_dir: Path) -> list[str]:
    errors = []

    dependencies_path = bundle_dir / "metadata" / "dependencies.yaml"
    if dependencies_path.is_file():
        errors.append(
            f"{dependencies_path} exists; OLMv1 has no dependency resolver and ignores it"
        )

    properties_path = bundle_dir / "metadata" / "properties.yaml"
    if properties_path.is_file():
        properties = _load_yaml(properties_path).get("properties") or []
        for prop in properties:
            prop_type = prop.get("type")
            if prop_type in UNSUPPORTED_PROPERTY_TYPES:
                errors.append(
                    f"{properties_path} declares property type {prop_type!r}, "
                    "which OLMv1 does not support"
                )
    return errors


def check_no_operator_conditions(csv: dict) -> list[str]:
    install = csv.get("spec", {}).get("install", {}).get("spec", {}) or {}
    permission_sets = (install.get("clusterPermissions") or []) + (install.get("permissions") or [])
    for permission in permission_sets:
        for rule in permission.get("rules") or []:
            resources = rule.get("resources") or []
            if OPERATOR_CONDITIONS_RESOURCE in resources:
                return [
                    "CSV grants RBAC over operatorconditions; the OperatorConditions "
                    "API is OLMv0-only and does not exist on an OLMv1 install"
                ]
    return []


def validate(bundle_dir: Path) -> list[str]:
    manifests_dir = bundle_dir / "manifests"
    if not manifests_dir.is_dir():
        raise SystemExit(f"{manifests_dir} is missing; run `make bundle` first")

    csv = _load_yaml(_find_csv(manifests_dir))

    return [
        *check_mediatype(bundle_dir),
        *check_install_modes(csv),
        *check_no_webhooks(csv),
        *check_no_dependencies(bundle_dir),
        *check_no_operator_conditions(csv),
    ]


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("bundle_dir", nargs="?", default="bundle", help="bundle directory to check")
    args = parser.parse_args()

    bundle_dir = Path(args.bundle_dir)
    errors = validate(bundle_dir)

    if errors:
        print(f"{bundle_dir} is not installable by OLMv1:", file=sys.stderr)
        for error in errors:
            print(f"  - {error}", file=sys.stderr)
        print(
            "\nSee docs/content/explanation/olm-install-paths.md for why the "
            "OLMv1 path is supported.",
            file=sys.stderr,
        )
        return 1

    print(f"{bundle_dir}: OLMv1 constraints satisfied")
    return 0


if __name__ == "__main__":
    sys.exit(main())
