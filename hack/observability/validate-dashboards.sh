#!/usr/bin/env bash
# Validate committed chart dashboard JSON (syntax, required fields, metric refs, size).
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
DASH_DIR="${ROOT_DIR}/charts/coraza-kubernetes-operator/dashboards"

PASS=0
FAIL=0

pass() { echo "  PASS: $1"; PASS=$((PASS + 1)); }
fail() { echo "  FAIL: $1"; FAIL=$((FAIL + 1)); }

require_cmd() {
  command -v "$1" &>/dev/null || { echo "ERROR: $1 required" >&2; exit 1; }
}

require_cmd jq

echo "=== Dashboard JSON syntax ==="
for f in "${DASH_DIR}"/*.json; do
  if jq empty "${f}" 2>/dev/null; then
    pass "$(basename "${f}") valid JSON"
  else
    fail "$(basename "${f}") invalid JSON"
  fi
done

echo "=== Dashboard required fields ==="
for f in "${DASH_DIR}"/*.json; do
  uid="$(jq -r '.uid // empty' "${f}")"
  title="$(jq -r '.title // empty' "${f}")"
  if [ -n "${uid}" ] && [ -n "${title}" ]; then
    pass "$(basename "${f}") has uid and title"
  else
    fail "$(basename "${f}") missing uid or title"
  fi
done

echo "=== PromQL metric references ==="
OVERVIEW="${DASH_DIR}/coraza-operator-overview.json"
RESOURCES="${DASH_DIR}/coraza-operator-resources.json"
DATAPLANE="${DASH_DIR}/coraza-operator-dataplane.json"

# Collect expr fields from panel targets (nested rows included), not arbitrary JSON text.
collect_exprs() {
  jq -r '[.. | objects | .expr? | select(type == "string" and length > 0)] | unique | .[]' "$1"
}

check_metric_in_exprs() {
  local file="$1"
  local metric="$2"
  local label="$3"
  # Match the whole metric name, not a prefix of a longer one. grep reads to the
  # end: with -q it would exit on the first match, and under pipefail jq's
  # resulting SIGPIPE would fail the check.
  if collect_exprs "${file}" | grep -E "(^|[^[:alnum:]_:])${metric}([^[:alnum:]_:]|\$)" >/dev/null; then
    pass "${label} references ${metric}"
  else
    fail "${label} missing reference to ${metric}"
  fi
}

for metric in \
  coraza:engines_not_ready:count \
  coraza_rulesource_validations_total \
  coraza_ruleset_validations_total \
  rest_client_requests_total \
  coraza_xds_streams_admitted \
  coraza_xds_streams_active \
  coraza_xds_max_streams \
  coraza_xds_responses_total \
  coraza_xds_acks_total \
  coraza_xds_nacks_total \
  coraza_xds_refusals_total \
  coraza_xds_stream_limit_rejections_total \
  coraza_xds_stream_closes_total \
  coraza_xds_auth_failures_total \
  coraza_xds_auth_successes_total \
  coraza_xds_auth_throttled_total \
  coraza_xds_stream_reconnects_total \
  coraza_xds_token_review_duration_seconds_bucket \
  coraza_xds_publication_lag_seconds \
  coraza_xds_hash_mismatch_total \
  coraza_xds_cold_reconstruction_failures_total \
  coraza_wasm_asset_requests_total \
  coraza_bundled_manifest_verified \
  coraza_xds_serving_cert_not_after_seconds \
  coraza_xds_ca_not_after_seconds \
  coraza_xds_serving_cert_verified; do
  check_metric_in_exprs "${OVERVIEW}" "${metric}" "overview"
done

check_metric_in_exprs "${OVERVIEW}" controller_runtime_reconcile_total "overview"
check_metric_in_exprs "${RESOURCES}" controller_runtime_reconcile_total "resources"

for metric in coraza_engine_condition coraza_ruleset_condition; do
  check_metric_in_exprs "${RESOURCES}" "${metric}" "resources"
done

for metric in \
  coraza_waf_requests_total \
  coraza_waf_blocked_requests_total \
  coraza_waf_incomplete_inspections_total \
  coraza_engine_condition \
  istio_requests_total \
  envoy_wasm_envoy_wasm_runtime_v8_active; do
  check_metric_in_exprs "${DATAPLANE}" "${metric}" "dataplane"
done

echo "=== ConfigMap size budget ==="
# Per-file limit (Kubernetes ConfigMap value size). Combined budget leaves headroom
# for Helm template keys and etcd's ~1.5MiB ConfigMap object limit.
MAX_CONFIGMAP_COMBINED_BYTES=1048576
total=0
for f in "${DASH_DIR}"/*.json; do
  size=$(wc -c < "${f}")
  total=$((total + size))
  if [ "${size}" -lt 524288 ]; then
    pass "$(basename "${f}") size ${size} bytes (<512KiB)"
  else
    fail "$(basename "${f}") too large: ${size} bytes"
  fi
done
pass "combined dashboard JSON size ${total} bytes"
# Helm embeds JSON as indented YAML (~20% overhead vs raw files).
helm_budget=$((MAX_CONFIGMAP_COMBINED_BYTES * 80 / 100))
if [ "${total}" -gt "${MAX_CONFIGMAP_COMBINED_BYTES}" ]; then
  fail "combined dashboard JSON ${total} bytes exceeds safe ConfigMap budget (${MAX_CONFIGMAP_COMBINED_BYTES})"
elif [ "${total}" -gt "${helm_budget}" ]; then
  fail "combined dashboard JSON ${total} bytes leaves little headroom for Helm YAML embedding (budget ${helm_budget})"
else
  pass "combined dashboard JSON within safe ConfigMap budget (${MAX_CONFIGMAP_COMBINED_BYTES}, helm headroom ${helm_budget})"
fi

echo
echo "Results: ${PASS} passed, ${FAIL} failed"
if [ "${FAIL}" -gt 0 ]; then
  exit 1
fi
