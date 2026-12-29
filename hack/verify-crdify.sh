#!/usr/bin/env bash
# Compares the CRDs in config/crd/bases against a base ref using crdify and
# fails on backwards-incompatible changes. See DEVELOPMENT.md ("CRD
# compatibility gate") and crdify.yaml for the enforced policy.
#
# Usage:
#   CRDIFY_BASE_SHA=<ref> make crdify.check
#
# CRDIFY_BASE_SHA is the git ref to compare against (a SHA, tag or branch,
# e.g. the base of a pull request or the latest release tag). It is resolved
# to a commit SHA and fetched from origin if missing.
#
# Set CRDIFY_ENFORCE=false to report incompatibilities without failing.
# CI does this automatically for pull requests carrying the `breaking-change`
# label (the documented escape hatch for a PR that intentionally changes the
# API, e.g. the v0.7.0 breaking-change batch tracked in
# networking-incubator/waf-planning#7), so the incompatibility report stays
# in the CI logs.

set -euo pipefail

SCRIPT_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
CRDIFY_ENFORCE="${CRDIFY_ENFORCE:-true}"
CRDIFY_BASE_SHA="${CRDIFY_BASE_SHA:-}"
CRDIFY_CONFIG_FILE="${SCRIPT_ROOT}/crdify.yaml"
REMOTE="${REMOTE:-origin}"

if [[ -z "${CRDIFY_BASE_SHA}" ]]; then
  echo "ERROR: CRDIFY_BASE_SHA is required (git ref to compare against, e.g. origin/main or v0.6.0)" >&2
  exit 1
fi

# The tool runs from the repository root: crdify's git loader opens the
# repository at the working directory and resolves relative paths from it.
cd "${SCRIPT_ROOT}"

if ! git cat-file -e "${CRDIFY_BASE_SHA}^{commit}" >/dev/null 2>&1; then
  echo "Base ref ${CRDIFY_BASE_SHA} not found locally, fetching from ${REMOTE}"
  git fetch "${REMOTE}" "${CRDIFY_BASE_SHA}"
fi
# Resolve to a full commit SHA once: crdify's git:// URL parsing truncates
# slash-containing refs at the "/", and an unresolvable ref must fail the
# check instead of silently skipping every comparison.
if ! CRDIFY_BASE_SHA="$(git rev-parse --verify "${CRDIFY_BASE_SHA}^{commit}")"; then
  echo "ERROR: cannot resolve base ref ${CRDIFY_BASE_SHA} to a commit" >&2
  exit 1
fi

# The version pin lives in tools/crdify/go.mod; build it into bin/ (gitignored)
# so the operator module does not carry crdify's dependencies. Always build:
# Go's build cache makes it near-instant and the binary can never go stale
# after a pin bump.
CRDIFY_BIN="${SCRIPT_ROOT}/bin/crdify"
go -C tools/crdify build -o "${CRDIFY_BIN}" sigs.k8s.io/crdify

error_count=0
error_files=""

# A file present in the base but missing from the working tree means the CRD
# is gone: controller-gen file names are the CRD identity, so a vanished file
# is always a breaking change. The loop below only visits current files.
for file in $(git ls-tree --name-only "${CRDIFY_BASE_SHA}" -- config/crd/bases/); do
  if [[ ! -f "${file}" ]]; then
    error_count=$((error_count + 1))
    error_files="${error_files}
- ${file} (removed CRD)"
  fi
done

for file in config/crd/bases/*.yaml; do
  filename="$(basename "${file}")"

  if ! git cat-file -e "${CRDIFY_BASE_SHA}:${file}" 2>/dev/null; then
    echo "Skipping ${filename}: not present in ${CRDIFY_BASE_SHA} (new CRD)"
    continue
  fi

  echo
  echo "${filename}:"
  if ! "${CRDIFY_BIN}" \
    "git://${CRDIFY_BASE_SHA}?path=${file}" \
    "file://${SCRIPT_ROOT}/${file}" \
    --config "${CRDIFY_CONFIG_FILE}"; then
    error_count=$((error_count + 1))
    error_files="${error_files}
- ${filename}"
  fi
done

echo
echo "CRD compatibility check summary:"
if [[ ${error_count} -gt 0 ]]; then
  echo "Breaking changes detected in ${error_count} CRD file(s):${error_files}"
  if [[ "${CRDIFY_ENFORCE}" == "true" ]]; then
    exit 1
  fi
  echo "CRDIFY_ENFORCE is false: continuing despite the incompatibilities."
else
  echo "No breaking changes detected."
fi
