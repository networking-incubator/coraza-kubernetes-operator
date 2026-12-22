#!/usr/bin/env bash
set -euo pipefail

# Keep this allowlist deliberately narrow. Documentation build inputs, generated
# samples, styles, and agent/CI instructions must continue through full CI.
if (( $# == 0 )); then
  echo false
  exit 0
fi

for path in "$@"; do
  case "${path}" in
    AGENTS.md | */AGENTS.md)
      echo false
      exit 0
      ;;
  esac

  case "${path}" in
    README.md | CONTRIBUTING.md | DEVELOPMENT.md | LIMITATIONS.md | RELEASE.md | SECURITY.md | CODE_OF_CONDUCT.md | design/*.md | docs/*.md | .github/ISSUE_TEMPLATE/*.md | .github/pull_request_template.md)
      ;;
    *)
      echo false
      exit 0
      ;;
  esac
done

echo true
