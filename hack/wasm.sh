#!/usr/bin/env bash
# Build, download, bundle, and verify the envoy-coraza WASM module.
#
#   hack/wasm.sh plugin    build from the pinned coraza-rs commit
#   hack/wasm.sh release   download and bundle a published artifact
#   hack/wasm.sh bundle    bundle WASM_MODULE into the assets directory
#   hack/wasm.sh verify    check the bundled module against its manifest
#   hack/wasm.sh recommended-conf {generate|verify}  sync the documented RuleSource
#   hack/wasm.sh filter-state-paths  check the access-log paths against the pinned module
#
# Makefile targets pass the inputs through the environment.
set -euo pipefail

here="$(cd "$(dirname "$0")" && pwd)"
repo_root="$(cd "$here/.." && pwd)"

work=""
cleanup() {
  # The EXIT trap must not fail the script when there is nothing to remove.
  if [ -n "${work:-}" ]; then
    rm -rf "$work"
  fi
}
trap cleanup EXIT

die() { echo "wasm: $*" >&2; exit 1; }

# GNU coreutils first; macOS ships shasum instead.
sha256() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | cut -d' ' -f1
  else
    shasum -a 256 "$1" | cut -d' ' -f1
  fi
}

require() { [ -n "${!1:-}" ] || die "$1 is required"; }

verify_release_tag() {
  require CORAZA_RS_REPO
  require CORAZA_RS_VERSION
  require WASM_RELEASE_VERSION

  local repo="$CORAZA_RS_REPO"
  local version="$WASM_RELEASE_VERSION"
  local expected="$CORAZA_RS_VERSION"
  local tag_ref="refs/tags/$WASM_RELEASE_VERSION"
  local peeled_ref="${tag_ref}^{}"
  local refs tag_sha peeled_sha resolved

  case "$repo" in
    -*) die "invalid coraza-rs repository" ;;
  esac
  git check-ref-format "$tag_ref" >/dev/null 2>&1 || die "invalid coraza-rs release tag $version"
  [[ "$expected" =~ ^[0-9a-f]{40}$ ]] || die "CORAZA_RS_VERSION must be a 40-character lowercase commit SHA"

  if ! refs="$(git ls-remote "$repo" "$tag_ref" "$peeled_ref")"; then
    die "could not resolve coraza-rs release tag $version"
  fi
  tag_sha="$(awk -v ref="$tag_ref" '$2 == ref {print $1; exit}' <<< "$refs")"
  peeled_sha="$(awk -v ref="$peeled_ref" '$2 == ref {print $1; exit}' <<< "$refs")"
  # Annotated tags have a peeled commit ref; lightweight tags point at the commit.
  resolved="${peeled_sha:-$tag_sha}"
  [ -n "$resolved" ] || die "coraza-rs release tag $version was not found"
  [[ "$resolved" =~ ^[0-9a-f]{40}$ ]] || die "coraza-rs release tag $version did not resolve to a commit SHA"
  [ "$resolved" = "$expected" ] || die "coraza-rs tag $version resolves to $resolved, expected $expected"
}

build_plugin() {
  require CORAZA_RS_REPO
  require CORAZA_RS_VERSION
  require CORAZA_RS_DIR
  require WASM_MODULE_OUT
  require WASI_STUB
  require BINARYEN_VERSION
  require BINARYEN_DIR

  local wasm_crs="${WASM_CRS:-0}"
  local default_dir="$repo_root/.cache/coraza-rs"

  if [ -n "${WASM_MODULE:-}" ]; then
    echo "wasm.plugin: reusing $WASM_MODULE"
    return 0
  fi

  if [ "$CORAZA_RS_DIR" = "$default_dir" ]; then
    if [ ! -e "$default_dir/.git" ]; then
      echo "wasm.plugin: cloning $CORAZA_RS_REPO"
      git clone --quiet "$CORAZA_RS_REPO" "$default_dir"
    fi
    if ! git -C "$default_dir" rev-parse --verify --quiet "$CORAZA_RS_VERSION^{commit}" >/dev/null; then
      echo "wasm.plugin: fetching $CORAZA_RS_VERSION"
      git -C "$default_dir" fetch --quiet --all --tags
    fi
  fi
  if ! git -C "$CORAZA_RS_DIR" rev-parse --verify --quiet "$CORAZA_RS_VERSION^{commit}" >/dev/null; then
    die "pinned coraza-rs commit $CORAZA_RS_VERSION is not available in $CORAZA_RS_REPO; pass CORAZA_RS_DIR=<checkout>"
  fi

  work="$(mktemp -d)"
  # git archive exports the commit, so uncommitted edits in CORAZA_RS_DIR are not built.
  git -C "$CORAZA_RS_DIR" archive --format=tar "$CORAZA_RS_VERSION" | tar -x -C "$work"

  if [ "$wasm_crs" = "1" ]; then
    echo "wasm.plugin: fetching the pinned OWASP CRS"
    ( cd "$work" && ./envoy-coraza/crs-fetch.sh )
  fi

  echo "wasm.plugin: building $CORAZA_RS_VERSION with Rust"
  local cargo_args=(build --locked --release --target wasm32-wasip1 -p envoy-coraza)
  if [ "$wasm_crs" = "1" ]; then
    cargo_args+=(--features envoy-coraza/embed-crs)
  fi
  ( cd "$work" &&
    rustup target add wasm32-wasip1 >/dev/null &&
    cargo "${cargo_args[@]}" )

  local module="$work/target/wasm32-wasip1/release/envoy_coraza.wasm"
  [ -f "$module" ] || die "build did not produce $module"

  local bin
  bin="$(BINARYEN_VERSION="$BINARYEN_VERSION" BINARYEN_DIR="$BINARYEN_DIR" "$here/install-binaryen.sh")"
  "$bin/wasm-as" "$WASI_STUB" -o "$work/wasi-stub.wasm"
  mkdir -p "$(dirname "$WASM_MODULE_OUT")"
  "$bin/wasm-merge" "$work/wasi-stub.wasm" wasi_snapshot_preview1 "$module" envoy-coraza \
    -o "$WASM_MODULE_OUT" --rename-export-conflicts --all-features
  echo "wasm.plugin: $WASM_MODULE_OUT"
}

recommended_conf() {
  local mode="$1"
  local sample="$repo_root/docs/assets/samples/recommended-base-rules.yaml"
  require CORAZA_RS_VERSION
  [[ "$CORAZA_RS_VERSION" =~ ^[0-9a-f]{40}$ ]] || die "CORAZA_RS_VERSION must be a full commit SHA for recommended-conf"
  local upstream="networking-incubator/coraza-rs"
  local source="coraza/coraza.conf-recommended"
  work="$(mktemp -d)"
  curl -fsSL --retry 3 -o "$work/recommended.conf" \
    "https://raw.githubusercontent.com/$upstream/$CORAZA_RS_VERSION/$source"

  local rules="$work/wasm.conf" engine_mode
  # Only strip the standalone settings the WASM build omits, not continuations.
  sed -E \
    -e '/^[[:blank:]]*(#|$)/d' \
    -e '/^[[:blank:]]*SecDataDir[[:blank:]]+[^[:space:]\\]+[[:blank:]]*$/d' \
    -e '/^[[:blank:]]*SecRequestBodyInMemoryLimit[[:blank:]]+[0-9]+[[:blank:]]*$/d' \
    "$work/recommended.conf" > "$rules"
  if grep -Eiq '^[[:blank:]]*(SecDataDir|SecRequestBodyInMemoryLimit)([[:space:]]|$)' "$rules"; then
    die "upstream filesystem directives changed shape; review the WASM adaptation"
  fi
  engine_mode="$(grep -Ei '^[[:blank:]]*SecRuleEngine([[:space:]]|$)' "$rules" || true)"
  [[ "$engine_mode" =~ ^[[:blank:]]*SecRuleEngine[[:blank:]]+DetectionOnly[[:blank:]]*$ ]] \
    || die "expected exactly one upstream SecRuleEngine DetectionOnly directive"

  local generated="$work/recommended-base-rules.yaml"
  {
    printf '# Source: https://github.com/%s/blob/%s/%s\n' "$upstream" "$CORAZA_RS_VERSION" "$source"
    cat <<'EOF'
# Generated by make generate-recommended-conf; edit your own copy, not this file.
apiVersion: waf.k8s.coraza.io/v1alpha1
kind: RuleSource
metadata:
  name: base-rules
spec:
  rules: |
EOF
    sed -E -e 's/^([[:blank:]]*SecRuleEngine[[:blank:]]+)DetectionOnly([[:blank:]]*)$/\1On\2/' \
      -e 's/^/    /' "$rules"
  } > "$generated"

  case "$mode" in
    generate) mkdir -p "$(dirname "$sample")"; mv "$generated" "$sample" ;;
    verify) diff -u "$sample" "$generated" || die "recommended config drift; run make generate-recommended-conf" ;;
    *) die "usage: $0 recommended-conf {generate|verify}" ;;
  esac
}

bundle() {
  require ASSETS_DIR
  require WASM_MODULE_NAME
  require WASM_GIT_SHA
  require WASM_CORAZA_VERSION
  require WASM_PROXY_WASM_SDK_VERSION

  # Resolve the embedded CRS release from the commit being bundled. The
  # checkout may sit on another branch, so its working tree would be wrong.
  if [ -z "${WASM_CRS_VERSION:-}" ]; then
    if [ "${WASM_CRS:-0}" = "1" ]; then
      require CORAZA_RS_DIR
      require CORAZA_RS_VERSION
      WASM_CRS_VERSION="$(git -C "$CORAZA_RS_DIR" show "$CORAZA_RS_VERSION:envoy-coraza/crs.pin" 2>/dev/null | awk 'NR==1{print $1}' || true)"
      [ -n "$WASM_CRS_VERSION" ] || die "cannot read crs.pin from $CORAZA_RS_VERSION in $CORAZA_RS_DIR"
    else
      WASM_CRS_VERSION=none
    fi
  fi

  [ -n "${WASM_MODULE:-}" ] || die "WASM_MODULE is required: path to a raw plugin.wasm"
  [ -f "$WASM_MODULE" ] || die "WASM_MODULE not found: $WASM_MODULE"

  local dest="$ASSETS_DIR/plugin.wasm"
  if [ ! "$WASM_MODULE" -ef "$dest" ]; then
    cp "$WASM_MODULE" "$dest"
  fi
  local sum
  sum="$(sha256 "$dest")"

  # Metadata is written as YAML plain scalars: git SHAs and versions are safe unquoted.
  printf 'schema_version: 1\nmodule: %s\nfile: plugin.wasm\nsha256: %s\ngit_sha: %s\ncoraza_version: %s\nproxy_wasm_sdk_version: %s\ncrs_version: %s\n' \
    "$WASM_MODULE_NAME" "$sum" "$WASM_GIT_SHA" "$WASM_CORAZA_VERSION" "$WASM_PROXY_WASM_SDK_VERSION" "$WASM_CRS_VERSION" \
    > "$ASSETS_DIR/plugin.manifest.yaml"

  echo "wasm.bundle: $sum $dest"
}

verify() {
  require ASSETS_DIR

  local manifest="$ASSETS_DIR/plugin.manifest.yaml"
  local want got
  want="$(awk '/^sha256:/{print $2; exit}' "$manifest")"
  [ -n "$want" ] || die "no sha256 in $manifest"
  got="$(sha256 "$ASSETS_DIR/plugin.wasm")"
  [ "$want" = "$got" ] || die "digest mismatch: manifest $want, $ASSETS_DIR/plugin.wasm $got"

  # The checked-in fixture is valid for local tests, but never for a release.
  if [ "${WASM_VERIFY_RELEASE:-0}" = "1" ]; then
    require WASM_RELEASE_SHA256

    local git_sha crs_version
    git_sha="$(awk '/^git_sha:/{print $2; exit}' "$manifest")"
    [ "$git_sha" != "dev" ] || die "release verification refuses the development fixture"
    [ "$got" = "$WASM_RELEASE_SHA256" ] || die "release digest mismatch: got $got, want $WASM_RELEASE_SHA256"
    [ "${WASM_CRS:-0}" = "0" ] || die "release verification requires the non-CRS module"
    verify_release_tag
    [ "$git_sha" = "$CORAZA_RS_VERSION" ] || die "release manifest git_sha mismatch: got $git_sha, want $CORAZA_RS_VERSION"
    crs_version="$(awk '/^crs_version:/{print $2; exit}' "$manifest")"
    [ "$crs_version" = "none" ] || die "release manifest must record crs_version: none"
  fi

  echo "wasm.verify: $got $ASSETS_DIR/plugin.wasm ok"
}

release() {
  require WASM_RELEASE_VERSION
  require WASM_RELEASE_BASE
  require WASM_RELEASE_DIR
  require WASM_RELEASE_ASSET
  require WASM_RELEASE_SHA256

  local out="$WASM_RELEASE_DIR/$WASM_RELEASE_ASSET"
  if [ ! -f "$out" ] || [ "$(sha256 "$out")" != "$WASM_RELEASE_SHA256" ]; then
    echo "wasm.release: downloading $WASM_RELEASE_VERSION/$WASM_RELEASE_ASSET"
    mkdir -p "$WASM_RELEASE_DIR"
    curl -fsSL --retry 3 -o "$out.tmp" "$WASM_RELEASE_BASE/$WASM_RELEASE_ASSET"
    mv "$out.tmp" "$out"
  fi

  local got
  got="$(sha256 "$out")"
  [ "$got" = "$WASM_RELEASE_SHA256" ] || die "digest mismatch for $WASM_RELEASE_ASSET: got $got, want $WASM_RELEASE_SHA256"
  WASM_MODULE="$out" bundle
}

# The WAF access log reads filter state by path. A path the pinned module does
# not publish renders as "-" with no error, so a blocked request would be counted
# as a pass. Check every path the access-log test expects against the prefix and
# field names in the module's publication code at CORAZA_RS_VERSION.
filter_state_paths() {
  require CORAZA_RS_VERSION
  require CORAZA_RS_DIR
  git -C "$CORAZA_RS_DIR" rev-parse --verify --quiet "$CORAZA_RS_VERSION^{commit}" >/dev/null \
    || die "pinned coraza-rs commit $CORAZA_RS_VERSION is not in $CORAZA_RS_DIR; run make wasm.plugin first"
  local source prefix fields paths path field
  # Only the production part of the file: its test module holds unrelated ("name", ...) pairs.
  source="$(git -C "$CORAZA_RS_DIR" show "$CORAZA_RS_VERSION:envoy-coraza/src/observability.rs" | sed '/^#\[cfg(test)\]/,$d')"
  prefix="$(sed -n 's/^const FILTER_STATE_PREFIX: &str = "\([a-z0-9.]*\)";$/\1/p' <<< "$source")"
  [ -n "$prefix" ] || die "FILTER_STATE_PREFIX not found in envoy-coraza/src/observability.rs at $CORAZA_RS_VERSION"
  # Published fields are the first element of ("field", value) pairs.
  fields="$(grep -oE '\("[a-z_]+",' <<< "$source" | tr -d '(",' | sort -u)"
  local formats
  formats="$(grep -oE 'FILTER_STATE\([^)]*\)' "$repo_root/internal/controller/engine_controller_accesslog_test.go" | sort -u)"
  if grep -vE '^FILTER_STATE\(wasm\.[a-z0-9._]+:PLAIN\)$' <<< "$formats"; then
    die "the access-log formats above are not %FILTER_STATE(wasm.<path>:PLAIN)%"
  fi
  paths="$(sed -E 's/^FILTER_STATE\(wasm\.//; s/:PLAIN\)$//' <<< "$formats")"
  [ -n "$paths" ] || die "no filter-state paths found in engine_controller_accesslog_test.go"
  for path in $paths; do
    field="${path#"$prefix".}"
    [ "$field" != "$path" ] || die "access-log path $path is not under $prefix, the prefix the pinned module publishes"
    grep -qxF "$field" <<< "$fields" || die "access-log path $path names a field the pinned module does not publish"
  done
  echo "filter-state-paths: $(wc -w <<< "$paths") access-log paths match $prefix at $CORAZA_RS_VERSION"
}

case "${1:-}" in
  plugin) build_plugin ;;
  release) release ;;
  bundle) bundle ;;
  verify) verify ;;
  recommended-conf) recommended_conf "${2:-}" ;;
  filter-state-paths) filter_state_paths ;;
  *)
    die "usage: $0 {plugin|release|bundle|verify|recommended-conf|filter-state-paths}"
    ;;
esac
