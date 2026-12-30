#!/usr/bin/env bash
set -euo pipefail

CHART_DIR="$(cd "$(dirname "$0")/.." && pwd)/charts/coraza-kubernetes-operator"
RELEASE="coraza-test"
NAMESPACE="coraza-system"
PASS=0
FAIL=0

pass() { echo "  PASS: $1"; PASS=$((PASS+1)); }
fail() { echo "  FAIL: $1"; FAIL=$((FAIL+1)); }
section() { echo; echo "=== $1 ==="; }

require_cmd() {
  if ! command -v "$1" &>/dev/null; then
    echo "ERROR: $1 is required but not found" >&2
    exit 1
  fi
}

require_cmd helm

render() {
  helm template "$RELEASE" "$CHART_DIR" --namespace "$NAMESPACE" "$@" 2>&1
}

# expect_render_fail PATTERN ARGS...: rendering with ARGS must fail with an
# error that matches PATTERN.
expect_render_fail() {
  local pattern=$1 render_err
  shift
  if render_err=$(render "$@"); then
    fail "$* should fail the render"
  elif grep -qE -- "$pattern" <<<"$render_err"; then
    pass "$* rejected with descriptive error"
  else
    fail "Render with $* failed without matching '$pattern': $render_err"
  fi
}

# ── Test 1: default render (no optional features) ────────────────────────────
section "Default render"
out=$(render)
echo "$out" | grep -q "kind: ServiceAccount" && pass "ServiceAccount present" || fail "ServiceAccount missing"
echo "$out" | grep -q "kind: PrometheusRule" && fail "PrometheusRule should not be present by default" || pass "PrometheusRule absent (correct)"
echo "$out" | grep -q "kind: ServiceMonitor" && fail "ServiceMonitor should not be present by default" || pass "ServiceMonitor absent when disabled (correct)"

# ── Test 1a: WAF access-log collector address ────────────────────────────────
section "WAF access-log collector address"
if echo "$out" | grep -qF -- "--waf-log-collector-address"; then
  fail "collector address should be omitted by default"
else
  pass "collector address omitted by default"
fi
out=$(render --set-string observability.collectorAddress=collector.telemetry.svc.cluster.local:4317)
grep -qxF -- '            - "--waf-log-collector-address=collector.telemetry.svc.cluster.local:4317"' <<<"$out" \
  && pass "configured collector address is passed as one quoted argument" || fail "configured collector address missing or malformed"
# helm upgrade --reuse-values from a release predating the observability key
# leaves it nil; the render must treat that as unset instead of failing.
if out=$(render --set observability=null); then
  echo "$out" | grep -qF -- "--waf-log-collector-address" &&
    fail "null observability should render no collector flag" ||
    pass "null observability tolerated (reuse-values upgrade path)"
else
  fail "render with observability=null should not fail: $out"
fi
if out=$(render --set observability.collectorAddress=null); then
  echo "$out" | grep -qF -- "--waf-log-collector-address" &&
    fail "null collectorAddress should render no collector flag" ||
    pass "null collectorAddress tolerated"
else
  fail "render with null collectorAddress should not fail: $out"
fi
expect_render_fail "observability must be a map" --set observability=false
expect_render_fail "observability must be a map" --set observability=0
expect_render_fail "observability must be a map" --set-string observability=
expect_render_fail "observability.collectorAddress must be a string" --set observability.collectorAddress=4317

# ── Test 1b: operator memory sizing ──────────────────────────────────────────
section "Operator memory sizing"
out=$(render -s templates/deployment.yaml)
echo "$out" | grep -A4 "^ *limits:" | grep -q "memory: 1Gi" && pass "memory limit defaults to 1Gi" || fail "memory limit default is not 1Gi"
echo "$out" | grep -A4 "^ *requests:" | grep -q "memory: 512Mi" && pass "memory request defaults to 512Mi" || fail "memory request default is not 512Mi"
echo "$out" | grep -A3 "name: MEMORY_LIMIT_BYTES" | grep -q "resource: limits.memory" &&
  pass "MEMORY_LIMIT_BYTES comes from limits.memory" || fail "MEMORY_LIMIT_BYTES is not set from limits.memory"
echo "$out" | grep -A1 "resourceName: memory" | grep -q "restartPolicy: RestartContainer" &&
  pass "a memory resize restarts the container" || fail "memory resizePolicy is not RestartContainer"

# ── Test 2: ServiceMonitor enabled ───────────────────────────────────────────
section "ServiceMonitor enabled"
out=$(render --set metrics.enabled=true --set metrics.serviceMonitor.enabled=true)
echo "$out" | grep -q "kind: ServiceMonitor" && pass "ServiceMonitor rendered" || fail "ServiceMonitor missing"
echo "$out" | grep -q "honorLabels: true" && pass "ServiceMonitor honorLabels enabled" || fail "ServiceMonitor honorLabels missing"
echo "$out" | grep -q 'action: labeldrop' && echo "$out" | grep -qF '^(job|instance)$' && pass "ServiceMonitor drops reserved scrape labels" || fail "ServiceMonitor labeldrop guard missing"
echo "$out" | grep -q "monitoring.coreos.com" && pass "monitoring.coreos.com API group" || fail "Wrong API group"
# Scrape auth: dedicated ServiceAccount + least-privilege RBAC + token Secret.
# bearerTokenFile must never come back: OpenShift's monitoring stack rejects
# any ServiceMonitor that sets it (PrometheusOperatorRejectedResources).
echo "$out" | grep -qE "^ +bearerTokenFile:" && fail "bearerTokenFile field present (OpenShift monitoring rejects it)" || pass "no bearerTokenFile field"
grep -qxF "  name: coraza-test-coraza-kubernetes-operator-metrics-reader" <<<"$out" && pass "scrape ServiceAccount + RBAC created" || fail "scrape ServiceAccount/RBAC missing"
grep -qxF "  name: coraza-test-coraza-kubernetes-operator-metrics-reader-token" <<<"$out" && pass "chart-managed scrape token Secret created" || fail "scrape token Secret missing"
grep -q "nonResourceURLs:" <<<"$out" && grep -q -- "- /metrics" <<<"$out" && pass "scrape ClusterRole allows GET /metrics" || fail "scrape ClusterRole /metrics rule missing"
echo "$out" | grep -A2 "authorization:" | grep -q "coraza-test-coraza-kubernetes-operator-metrics-reader-token" && pass "ServiceMonitor presents scrape token via authorization.credentials" || fail "ServiceMonitor authorization.credentials missing"

# ── Test 3: PrometheusRule enabled ───────────────────────────────────────────
section "PrometheusRule enabled"
out=$(render --set metrics.enabled=true --set metrics.prometheusRule.enabled=true)
grep -q "kind: PrometheusRule" <<<"$out" && pass "PrometheusRule rendered" || fail "PrometheusRule missing"
grep -q "CorazaEngineNotReady" <<<"$out" && pass "CorazaEngineNotReady alert present" || fail "CorazaEngineNotReady alert missing"
grep -q "coraza:engines_not_ready:count" <<<"$out" && pass "Recording rule present" || fail "Recording rule missing"
for alert in CorazaXDSCertificateExpiringSoon CorazaXDSCertificateExpired CorazaXDSServingCertificateUnverified \
  CorazaXDSStreamSaturation CorazaXDSStreamLimitRejections CorazaXDSConfigurationRejected \
  CorazaXDSConfigurationRejectedSustained CorazaXDSPublicationLagging CorazaXDSColdReconstructionFailed \
  CorazaWASMManifestUnverified; do
  grep -q "alert: $alert$" <<<"$out" && pass "$alert alert present" || fail "$alert alert missing"
done
grep -q "coraza_xds_serving_cert_not_after_seconds" <<<"$out" && grep -q "coraza_xds_ca_not_after_seconds" <<<"$out" &&
  pass "certificate expiry alerts read both gauges" || fail "certificate expiry alerts do not read both gauges"
grep -q "coraza_xds_serving_cert_verified == 0" <<<"$out" &&
  pass "certificate verification alert reads its gauge" || fail "certificate verification alert does not read its gauge"

# ── Test 4: PrometheusRule disabled when metrics.enabled=false ───────────────
section "PrometheusRule respects metrics.enabled gate"
out=$(render --set metrics.enabled=false --set metrics.prometheusRule.enabled=true)
echo "$out" | grep -q "kind: PrometheusRule" && fail "PrometheusRule should be gated on metrics.enabled" || pass "PrometheusRule correctly gated"

# ── Test 8: additionalLabels merged into PrometheusRule ──────────────────────
section "PrometheusRule additionalLabels"
out=$(render --set metrics.enabled=true --set metrics.prometheusRule.enabled=true \
  --set 'metrics.prometheusRule.additionalLabels.release=kube-prometheus-stack')
grep -q "release: kube-prometheus-stack" <<<"$out" && pass "additionalLabels merged" || fail "additionalLabels not merged"

# ── Test 10: PrometheusRule custom rules injection ───────────────────────────
section "PrometheusRule custom rules"
out=$(render --set metrics.enabled=true --set metrics.prometheusRule.enabled=true \
  --set-json 'metrics.prometheusRule.rules=[{"alert":"CustomAlert","expr":"up == 0","for":"1m","labels":{"severity":"info"},"annotations":{"summary":"custom"}}]')
grep -q "CustomAlert" <<<"$out" && pass "Custom alert rule injected" || fail "Custom alert rule missing"

# ── Test 14: Grafana dashboard ConfigMap ─────────────────────────────────────
section "Grafana dashboard ConfigMap"
dash_tmp=$(mktemp /tmp/coraza-dashboard-helm-XXXXXX.yaml)
render --set metrics.enabled=true --set metrics.grafanaDashboard.enabled=true \
  --set metrics.prometheusRule.enabled=true \
  -s templates/grafana-dashboard-configmap.yaml > "${dash_tmp}"
grep -q "kind: ConfigMap" "${dash_tmp}" && pass "Dashboard ConfigMap rendered" || fail "Dashboard ConfigMap missing"
grep -q "grafana_dashboard" "${dash_tmp}" && pass "grafana_dashboard label present" || fail "grafana_dashboard label missing"
grep -q "coraza-operator-overview.json" "${dash_tmp}" && pass "Overview dashboard embedded" || fail "Overview dashboard missing"
grep -q "coraza-operator-resources.json" "${dash_tmp}" && pass "Resources dashboard embedded" || fail "Resources dashboard missing"
grep -q "coraza-operator-dataplane.json" "${dash_tmp}" && pass "WAF dataplane dashboard embedded" || fail "WAF dataplane dashboard missing"
grep -q "grafana_folder" "${dash_tmp}" && pass "grafana_folder annotation present" || fail "grafana_folder annotation missing"
rm -f "${dash_tmp}"

# ── Test 15: ServiceMonitor additionalLabels ─────────────────────────────────
section "ServiceMonitor additionalLabels"
out=$(render --set metrics.enabled=true --set metrics.serviceMonitor.enabled=true \
  --set 'metrics.serviceMonitor.additionalLabels.release=kube-prometheus-stack')
echo "$out" | grep -q "release: kube-prometheus-stack" && pass "ServiceMonitor additionalLabels merged" || fail "ServiceMonitor additionalLabels not merged"

# ── Test 16: Grafana dashboard gated on metrics.enabled ──────────────────────
section "Grafana dashboard respects metrics.enabled gate"
out=$(render --set metrics.enabled=false --set metrics.grafanaDashboard.enabled=true)
grep -q "coraza-operator-overview.json" <<<"$out" && fail "Dashboard should be gated on metrics.enabled" || pass "Dashboard correctly gated"

# ── Test 16b: Grafana dashboard requires PrometheusRule ───────────────────────
section "Grafana dashboard requires prometheusRule"
out=$(render --set metrics.enabled=true --set metrics.grafanaDashboard.enabled=true \
  --set metrics.prometheusRule.enabled=false)
grep -q "coraza-operator-overview.json" <<<"$out" && fail "Dashboard should require prometheusRule.enabled" || pass "Dashboard correctly gated on prometheusRule"

# ── Test 17: promtool check rules and alert unit tests (optional) ────────────
if command -v promtool &>/dev/null; then
  section "promtool check rules"
  tmpdir=$(mktemp -d)
  tmpfile="$tmpdir/prometheusrule.yaml"
  # Render only the PrometheusRule template and extract spec.groups with
  # dedented indentation so promtool sees a valid rules file.
  render --set metrics.enabled=true --set metrics.prometheusRule.enabled=true \
    -s templates/prometheusrule.yaml \
    | sed -n '/^  groups:/,$ { s/^  //; p; }' > "$tmpfile"
  if promtool check rules "$tmpfile" &>/dev/null; then
    pass "promtool check rules passed"
  else
    fail "promtool check rules failed"
  fi
  section "promtool test rules"
  # The tests name the rendered rules by a path relative to themselves.
  cp "$(dirname "$0")/prometheusrule_test.yaml" "$tmpdir/"
  if test_out=$(cd "$tmpdir" && promtool test rules prometheusrule_test.yaml 2>&1); then
    pass "promtool test rules passed (hack/prometheusrule_test.yaml)"
  else
    echo "$test_out"
    fail "promtool test rules failed (hack/prometheusrule_test.yaml)"
  fi
  rm -rf "$tmpdir"
else
  echo
  echo "SKIP: promtool not found — install prometheus to validate rules"
fi

# ── Rule policy: defaults pass only the ceiling and response access ──────────
section "Rule policy defaults"
out=$(render)
echo "$out" | grep -q -- "--rule-max-request-body-limit=16777216" && pass "default request body ceiling passed" || fail "default request body ceiling missing"
echo "$out" | grep -q -- "--rule-response-body-access=Allowed" && pass "default response body access passed" || fail "default response body access missing"
echo "$out" | grep -q -- "--rule-denied-" && fail "no denied lists should be passed by default" || pass "no denied lists by default"
echo "$out" | grep -qF -- '- "--rule-max-rules=20000"' && pass "default rule limit passed" || fail "default rule limit missing"

# ── Rule policy: lists and limits render as manager flags ────────────────────
section "Rule policy values"
out=$(render --set 'rulePolicy.deniedOperators={pmFromFile,rx}' \
  --set 'rulePolicy.deniedDirectives={SecRuleEngine,Include}' \
  --set rulePolicy.maxRequestBodyLimit=1048576 \
  --set rulePolicy.responseBodyAccess=Denied \
  --set rulePolicy.maxRules=500)
echo "$out" | grep -qF -- '- "--rule-denied-operators=pmFromFile,rx"' && pass "denied operators joined and quoted" || fail "denied operators missing"
echo "$out" | grep -qF -- '- "--rule-denied-directives=SecRuleEngine,Include"' && pass "denied directives joined and quoted" || fail "denied directives missing"
echo "$out" | grep -qF -- '- "--rule-max-request-body-limit=1048576"' && pass "request body ceiling rendered as a quoted integer" || fail "request body ceiling not rendered as a quoted integer"
echo "$out" | grep -qF -- '- "--rule-response-body-access=Denied"' && pass "response body access quoted" || fail "response body access missing"
echo "$out" | grep -qF -- '- "--rule-max-rules=500"' && pass "rule limit rendered as a quoted integer" || fail "rule limit not rendered as a quoted integer"

# ── Rule policy: list entries with spaces or '#' stay one quoted argument ────
section "Rule policy entries are quoted"
out=$(render --set 'rulePolicy.deniedDirectives={Sec Rule,#x}')
echo "$out" | grep -qF -- '- "--rule-denied-directives=Sec Rule,#x"' && pass "entries with spaces and '#' rendered whole" || fail "entries with spaces and '#' not rendered whole"

# ── Rule policy: invalid body limit or response access fails ─────────────────
section "Rule policy values are validated"
for value in "--set rulePolicy.maxRequestBodyLimit=1.5" "--set-string rulePolicy.maxRequestBodyLimit=16Mi" \
  "--set rulePolicy.maxRequestBodyLimit=0" "--set rulePolicy.maxRequestBodyLimit=16777217" \
  "--set rulePolicy.responseBodyAccess=null" "--set rulePolicy.responseBodyAccess=denied" \
  "--set rulePolicy.deniedOperators=pm" "--set rulePolicy.deniedDirectives=SecRuleEngine" \
  "--set rulePolicy.maxRules=0" "--set rulePolicy.maxRules=1.5" "--set-string rulePolicy.maxRules=many"; do
  key=${value#* rulePolicy.}
  key=${key%%=*}
  # shellcheck disable=SC2086
  expect_render_fail "rulePolicy.$key must be" $value
done

# ── Rule policy: list entries must be strings ────────────────────────────────
section "Rule policy list entries are validated"
for value in "rulePolicy.deniedOperators[0]=1" "rulePolicy.deniedDirectives[0]=true"; do
  expect_render_fail "${value%%\[*} entries must be strings" --set "$value"
done

# ── Rule policy: empty list entries are dropped ──────────────────────────────
section "Rule policy empty entries"
out=$(render --set 'rulePolicy.deniedOperators={}' --set 'rulePolicy.deniedDirectives={}')
echo "$out" | grep -q -- "--rule-denied-" && fail "empty lists should pass no denied flags" || pass "empty lists pass no denied flags"
out=$(render --set 'rulePolicy.deniedOperators={pm,}')
echo "$out" | grep -qF -- '- "--rule-denied-operators=pm"' && pass "empty entries dropped from a list" || fail "empty entries not dropped from a list"

# ── Test 18: serving certificate generated by default ────────────────────────
section "Serving certificate generated by default"
out=$(render)
echo "$out" | grep -qE "^  name: .+-serving-cert$" && pass "generated serving Secret present" || fail "generated serving Secret missing"
echo "$out" | grep -q "^  ca.crt:" && pass "generated Secret carries ca.crt" || fail "generated Secret missing ca.crt"
echo "$out" | grep -q "^  tls.key:" && pass "generated Secret carries tls.key" || fail "generated Secret missing tls.key"

# ── Test 19: generated certificate lifetime is 365 days ──────────────────────
section "Generated certificate lifetime"
if command -v openssl &>/dev/null; then
  crt_b64=$(echo "$out" | awk '/^  tls.crt:/{print $2}')
  if [ -n "$crt_b64" ]; then
    # -checkend is portable; `date -d` is GNU-only and fails on macOS.
    crt=$(printf '%s' "$crt_b64" | openssl base64 -d -A)
    if printf '%s' "$crt" | openssl x509 -noout -checkend $((360 * 86400)) >/dev/null 2>&1 &&
      ! printf '%s' "$crt" | openssl x509 -noout -checkend $((370 * 86400)) >/dev/null 2>&1; then
      pass "generated certificate valid ~365 days"
    else
      fail "generated certificate lifetime is not ~365 days"
    fi
  else
    fail "generated certificate not found in render"
  fi
else
  echo
  echo "SKIP: openssl not found — cannot check certificate lifetime"
fi

# ── Test 20: tls.generate=false renders no serving certificate or key ────────
section "tls.generate=false omits serving certificate"
out=$(render --set tls.generate=false)
if echo "$out" | grep -q "^kind: Secret"; then
  fail "serving Secret should be absent with tls.generate=false"
else
  pass "serving Secret absent with tls.generate=false"
fi
if echo "$out" | grep -q "^  tls.key:"; then
  fail "private key rendered with tls.generate=false"
else
  pass "no private key rendered with tls.generate=false"
fi

# ── Test 21: tls.existingSecret suppresses generation ────────────────────────
section "tls.existingSecret suppresses generation"
out=$(render --set tls.existingSecret=my-serving-cert)
if echo "$out" | grep -q "^kind: Secret"; then
  fail "chart should not create a serving Secret when existingSecret is set"
else
  pass "no serving Secret with tls.existingSecret set"
fi
echo "$out" | grep -q "secretName: my-serving-cert" && pass "deployment mounts existingSecret" || fail "deployment does not reference existingSecret"

# ── Test 21b: OpenShift uses the service CA by default ───────────────────────
# The service CA issues the key pair from the Service annotation and injects
# its CA into the ConfigMap; Helm must mint nothing and the operator must read
# the CA from the injected bundle, since the issued Secret holds none.
section "OpenShift service CA by default"
SCA_SECRET="${RELEASE}-coraza-kubernetes-operator-service-ca-cert"
SCA_BUNDLE="${RELEASE}-coraza-kubernetes-operator-service-ca"
out=$(render --set openshift.enabled=true)
if echo "$out" | grep -q "^kind: Secret"; then
  fail "chart should not create a serving Secret with the service CA"
else
  pass "no Helm-generated serving Secret with the service CA"
fi
echo "$out" | grep -qx "    service.beta.openshift.io/serving-cert-secret-name: ${SCA_SECRET}" \
  && pass "Service annotated to issue the serving Secret" || fail "Service missing serving-cert-secret-name"
echo "$out" | grep -qx "    service.beta.openshift.io/inject-cabundle: \"true\"" \
  && pass "CA bundle ConfigMap annotated for injection" || fail "inject-cabundle ConfigMap missing"
echo "$out" | grep -qx "            secretName: ${SCA_SECRET}" \
  && pass "deployment mounts the service CA Secret" || fail "deployment does not mount the service CA Secret"
echo "$out" | grep -A1 -x "          configMap:" | grep -qx "            name: ${SCA_BUNDLE}" \
  && pass "deployment mounts the CA bundle ConfigMap" || fail "deployment does not mount the CA bundle ConfigMap"
echo "$out" | grep -A1 -x "              - key: service-ca.crt" | grep -qx "                path: ca.crt" \
  && pass "injected CA projected as ca.crt" || fail "service-ca.crt not projected as ca.crt"
grep -qxE -- " *- --xds-ca-path=/etc/coraza-ca/ca.crt" <<<"$out" \
  && pass "operator reads the CA from the injected bundle" || fail "--xds-ca-path does not point at the injected bundle"

# ── Test 21c: the service CA stays off outside OpenShift ────────────────────
section "Service CA off by default outside OpenShift"
out=$(render)
echo "$out" | grep -q "service.beta.openshift.io" \
  && fail "service CA annotations rendered without openshift.enabled" || pass "no service CA annotations by default"
grep -qxE -- " *- --xds-ca-path=/etc/coraza-tls/ca.crt" <<<"$out" \
  && pass "CA read from the serving Secret by default" || fail "default --xds-ca-path changed"

# ── Test 21d: explicit tls.serviceCA.enabled wins over openshift.enabled ─────
section "tls.serviceCA.enabled overrides"
out=$(render --set openshift.enabled=true --set tls.serviceCA.enabled=false)
echo "$out" | grep -q "service.beta.openshift.io" \
  && fail "service CA rendered with tls.serviceCA.enabled=false" || pass "service CA can be turned off on OpenShift"
echo "$out" | grep -qE "^  name: .+-serving-cert$" \
  && pass "falls back to the Helm-generated Secret" || fail "no serving Secret when the service CA is off"
out=$(render --set tls.serviceCA.enabled=true)
echo "$out" | grep -q "service.beta.openshift.io/serving-cert-secret-name" \
  && pass "service CA can be forced on without openshift.enabled" || fail "tls.serviceCA.enabled=true ignored"

# ── Test 21e: existingSecret takes over from the service CA by default ───────
section "tls.existingSecret on OpenShift"
out=$(render --set openshift.enabled=true --set tls.existingSecret=my-serving-cert)
echo "$out" | grep -q "service.beta.openshift.io" \
  && fail "service CA rendered alongside existingSecret" || pass "existingSecret turns the default service CA off"
echo "$out" | grep -q "secretName: my-serving-cert" && pass "deployment mounts existingSecret" || fail "deployment does not reference existingSecret"

# ── Test 21f: settings the service CA cannot honour are rejected ─────────────
section "Service CA rejects incompatible settings"
expect_render_fail "mutually exclusive" --set tls.serviceCA.enabled=true --set tls.existingSecret=my-serving-cert
expect_render_fail "must keep their default names" --set openshift.enabled=true --set tls.certName=server.pem
expect_render_fail "must keep their default names" --set openshift.enabled=true --set tls.caName=root.crt
expect_render_fail "tls.sans cannot be honoured" --set openshift.enabled=true --set 'tls.sans={waf.example.com}'

# ── Test 21g: TLS and OpenShift switches accept only booleans ───────────────
# Go templates treat every non-empty string as true, so a quoted "false" would
# switch the feature on instead of off.
section "TLS and OpenShift switches reject strings"
expect_render_fail 'tls.generate must be true or false, got "false"' --set-string tls.generate=false
expect_render_fail 'tls.serviceCA.enabled must be true or false, got "false"' --set openshift.enabled=true --set-string tls.serviceCA.enabled=false
expect_render_fail 'openshift.enabled must be true or false, got "false"' --set-string openshift.enabled=false
expect_render_fail 'tls.generate must be true or false' --set-string tls.generate=false --set tls.existingSecret=my-serving-cert
expect_render_fail 'tls.selfSigned.enabled must be true or false, got "true"' --set-string tls.selfSigned.enabled=true

# ── Test 21h: the operator mints its own certificate ─────────────────────────
# The only mode that needs neither Helm nor a cluster issuer, so it is what an
# OLM bundle on vanilla Kubernetes uses. The material stays in the operator
# process: Helm mints nothing, no Secret is mounted, and the operator is
# never granted Secret access for it.
section "tls.selfSigned.enabled"
out=$(render --set tls.selfSigned.enabled=true)
if echo "$out" | grep -q "^kind: Secret"; then
  fail "chart should mint no Secret when the operator mints its own"
else
  pass "no Helm-generated serving Secret in self-signed mode"
fi
echo "$out" | grep -q "service.beta.openshift.io" \
  && fail "service CA rendered alongside tls.selfSigned.enabled" || pass "self-signed mode turns the service CA off"
grep -qxE -- " *- --xds-self-signed-cert=true" <<<"$out" \
  && pass "manager told to mint its own certificate" || fail "--xds-self-signed-cert not passed"
# The certificate is never stored, so no Secret is named and none is mounted.
grep -q -- "--xds-self-signed-secret" <<<"$out" \
  && fail "a Secret name is still passed for the self-signed certificate" || pass "no Secret named for the minted certificate"
grep -q -x "        - name: xds-serving-cert" <<<"$out" \
  && fail "a serving certificate volume is mounted in self-signed mode" || pass "no serving certificate volume"
grep -q "emptyDir" <<<"$out" \
  && fail "self-signed mode still writes the certificate to a volume" || pass "nothing is written to a volume"
# The maintainers ruled out giving the operator Secret access for this.
echo "$out" | awk '/^kind: (Cluster)?Role$/,/^---/' | grep -q -x "  - secrets" \
  && fail "self-signed mode grants the operator access to Secrets" || pass "no Secret access granted"

# A Secret supplied on purpose would be silently ignored, so refuse the combination.
expect_render_fail "mutually exclusive" --set tls.selfSigned.enabled=true --set tls.existingSecret=my-serving-cert

# It wins over both of the other issuers rather than rendering a mix of them.
section "tls.selfSigned.enabled takes precedence"
out=$(render --set openshift.enabled=true --set tls.selfSigned.enabled=true)
echo "$out" | grep -q "service.beta.openshift.io" \
  && fail "service CA rendered on OpenShift despite tls.selfSigned.enabled" || pass "wins over the OpenShift service CA"
grep -qxE -- " *- --xds-self-signed-cert=true" <<<"$out" \
  && pass "manager still mints its own certificate on OpenShift" || fail "--xds-self-signed-cert dropped on OpenShift"
out=$(render --set tls.generate=true --set tls.selfSigned.enabled=true)
if echo "$out" | grep -q "^kind: Secret"; then
  fail "tls.generate minted a Secret despite tls.selfSigned.enabled"
else
  pass "wins over tls.generate"
fi

# tls.sans reaches the operator so a certificate it mints can cover an
# ingress name the Service does not resolve to.
out=$(render --set tls.selfSigned.enabled=true --set 'tls.sans={waf.example.com,alt.example.com}')
grep -qxE -- " *- --xds-self-signed-dns-names=waf.example.com,alt.example.com" <<<"$out" \
  && pass "tls.sans passed to the operator" || fail "tls.sans not passed to the operator"

# Off by default: a cluster that already issues the certificate must keep
# using what it has.
out=$(render)
grep -q -- "--xds-self-signed-cert" <<<"$out" \
  && fail "self-signed minting is on by default" || pass "self-signed minting is off by default"
out=$(render --set openshift.enabled=true)
grep -q -- "--xds-self-signed-cert" <<<"$out" \
  && fail "self-signed minting is on by default on OpenShift" || pass "self-signed minting stays off on OpenShift"
# helm template skips NOTES.txt; a client-side dry-run install renders it.
notes() { helm install "$RELEASE" "$CHART_DIR" --namespace "$NAMESPACE" --dry-run=client "$@" 2>&1; }
grep -q "WARNING: a self-signed" <<<"$(notes)" \
  && pass "NOTES warn about the generated self-signed certificate" || fail "NOTES do not warn about the generated certificate"
grep -q "WARNING: a self-signed" <<<"$(notes --set openshift.enabled=true)" \
  && fail "NOTES warn about a self-signed certificate with the service CA" || pass "no self-signed warning with the service CA"
# The in-memory mode is not production grade, so an operator turning it on has
# to be told what it costs before anything depends on it.
ss_notes=$(notes --set tls.selfSigned.enabled=true)
grep -q "tls.selfSigned.enabled is on" <<<"$ss_notes" \
  && pass "NOTES warn about the in-memory certificate" || fail "NOTES do not warn about the in-memory certificate"
grep -q "replicas: 1" <<<"$ss_notes" \
  && pass "NOTES state the single-replica limit" || fail "NOTES omit the single-replica limit"

# A second replica mints a second CA while only one bundle is published, so the
# chart pins the Deployment rather than letting replicas decide.
out=$(render --set tls.selfSigned.enabled=true --set replicas=3 -s templates/deployment.yaml)
grep -qx "  replicas: 1" <<<"$out" \
  && pass "self-signed mode pins the Deployment to one replica" || fail "replicas not pinned to 1 in self-signed mode"
out=$(render --set replicas=3 -s templates/deployment.yaml)
grep -qx "  replicas: 3" <<<"$out" \
  && pass "replicas is honoured in every other mode" || fail "replicas no longer honoured without self-signed mode"
grep -q "overridden to 1" <<<"$(notes --set tls.selfSigned.enabled=true --set replicas=3)" \
  && pass "NOTES report the replica override" || fail "NOTES do not report the replica override"

# ── Test 22: operator egress restriction is off by default ───────────────────
section "NetworkPolicy egress disabled by default"
out=$(render -s templates/networkpolicy.yaml)
echo "$out" | grep -q "^    - Egress" && fail "Egress policyType should be absent by default" || pass "Egress policyType absent by default"
echo "$out" | grep -q "^  egress:" && fail "egress rules should be absent by default" || pass "egress rules absent by default"

# ── Test 22b: null networkPolicy maps still render the ingress policy ────────
section "NetworkPolicy with null values"
for value in "networkPolicy=null" "networkPolicy.egress=null" "networkPolicy.egress.apiServer=null" "networkPolicy.egress.enabled=null"; do
  if out=$(render -s templates/networkpolicy.yaml --set "$value"); then
    echo "$out" | grep -q "port: 8081" && ! echo "$out" | grep -q "^  egress:" &&
      pass "$value renders the ingress policy without egress" || fail "$value did not render the ingress policy alone"
  else
    fail "$value should render: $out"
  fi
done

# ── Test 23: egress restricted to the configured API server addresses ────────
section "NetworkPolicy egress with apiServer.cidrs"
out=$(render -s templates/networkpolicy.yaml --set networkPolicy.egress.enabled=true \
  --set-json 'networkPolicy.egress.apiServer.cidrs=[" 10.0.0.1/32 ","fd00::1/128"]')
echo "$out" | grep -q "^    - Egress" && pass "Egress policyType added" || fail "Egress policyType missing"
echo "$out" | grep -qF 'cidr: "10.0.0.1/32"' && echo "$out" | grep -qF 'cidr: "fd00::1/128"' && pass "API server cidrs trimmed and quoted" || fail "API server cidrs missing"
echo "$out" | grep -q "port: 6443" && echo "$out" | grep -q "port: 443" && pass "API server ports rendered" || fail "API server ports missing"
echo "$out" | grep -q "0.0.0.0/0" && fail "egress must not allow all addresses" || pass "no allow-all egress rule"

# ── Test 24: egress enabled without addresses fails under helm template ──────
section "NetworkPolicy egress without cidrs fails"
expect_render_fail "networkPolicy.egress.apiServer.cidrs" -s templates/networkpolicy.yaml --set networkPolicy.egress.enabled=true

# ── Test 25: egress needs at least one valid port, with explicit cidrs too ───
section "NetworkPolicy egress ports are required"
for ports in "networkPolicy.egress.apiServer.ports=null" "networkPolicy.egress.apiServer.ports={}" \
  "networkPolicy.egress.apiServer.ports={443.7}" "networkPolicy.egress.apiServer.ports=443"; do
  expect_render_fail "networkPolicy.egress.apiServer.ports" -s templates/networkpolicy.yaml \
    --set networkPolicy.egress.enabled=true --set 'networkPolicy.egress.apiServer.cidrs={10.0.0.1/32}' --set "$ports"
done

# ── Test 26: explicit egress cidrs need a non-zero prefix length ─────────────
section "NetworkPolicy egress cidrs are validated"
for cidr in "10.0.0.1" "0.0.0.0/0" "::/0" "10.0.0.1/00" "::/00" "10.0.0.1/33" "fd00::1/129" "256.0.0.1/32"; do
  expect_render_fail "networkPolicy.egress.apiServer.cidrs entries must be" -s templates/networkpolicy.yaml \
    --set networkPolicy.egress.enabled=true --set "networkPolicy.egress.apiServer.cidrs={$cidr}"
done

# ── Test 27: egress values must have the right type ──────────────────────────
section "NetworkPolicy egress value types are validated"
expect_render_fail "networkPolicy.egress.enabled must be true or false" -s templates/networkpolicy.yaml \
  --set networkPolicy.egress.enabled=true --set-string networkPolicy.egress.enabled=false
expect_render_fail "networkPolicy.egress.apiServer.cidrs must be a list" -s templates/networkpolicy.yaml \
  --set networkPolicy.egress.enabled=true --set networkPolicy.egress.apiServer.cidrs=10.0.0.1/32

# ── Test 28: xDS request and write bounds ────────────────────────────────────
section "xDS request and write bounds"
out=$(render)
grep -qxE -- " *- --xds-max-request-bytes=262144" <<<"$out" && pass "default request size limit passed" || fail "default --xds-max-request-bytes missing"
grep -qxE -- " *- --xds-write-timeout=30s" <<<"$out" && pass "default write timeout passed" || fail "default --xds-write-timeout missing"
out=$(render --set xds.maxRequestBytes=1048576 --set xds.writeTimeout=45s)
grep -qxE -- " *- --xds-max-request-bytes=1048576" <<<"$out" && pass "request size limit override rendered as an integer" || fail "--xds-max-request-bytes override missing"
grep -qxE -- " *- --xds-write-timeout=45s" <<<"$out" && pass "write timeout override passed" || fail "--xds-write-timeout override missing"

# ── Test 29: xDS per-source connection cap ───────────────────────────────────
section "xDS per-source connection cap"
out=$(render)
grep -qxE -- " *- --xds-max-connections-per-source=0" <<<"$out" && pass "default per-source connection share passed" || fail "default --xds-max-connections-per-source missing"
out=$(render --set xds.maxConnectionsPerSource=4096)
grep -qxE -- " *- --xds-max-connections-per-source=4096" <<<"$out" && pass "per-source connection cap override passed" || fail "--xds-max-connections-per-source override missing"

# ── Test 30: CRD startup check interval ──────────────────────────────────────
section "CRD startup check interval"
out=$(render)
grep -qxE -- ' *- "--crd-check-interval=10s"' <<<"$out" && pass "default CRD check interval passed" || fail "default --crd-check-interval missing"
out=$(render --set crdCheckInterval=25s)
grep -qxE -- ' *- "--crd-check-interval=25s"' <<<"$out" && pass "CRD check interval override passed" || fail "--crd-check-interval override missing"
for valid in "+5s" "1.5s" "1500ms" "1000000μs"; do
  out=$(render --set "crdCheckInterval=$valid")
  grep -qxF -- "            - \"--crd-check-interval=$valid\"" <<<"$out" && pass "CRD check interval $valid accepted" || fail "CRD check interval $valid rejected"
done
expect_render_fail "crdCheckInterval must be a Go duration of at least 1s" --set crdCheckInterval=0
expect_render_fail "crdCheckInterval must be a Go duration of at least 1s" --set crdCheckInterval=0s
expect_render_fail "crdCheckInterval must be a Go duration of at least 1s" --set crdCheckInterval=500ms
expect_render_fail "crdCheckInterval must be a Go duration of at least 1s" --set crdCheckInterval=.5s
expect_render_fail "crdCheckInterval must be a Go duration of at least 1s" --set crdCheckInterval=-5s
expect_render_fail "crdCheckInterval must be a Go duration of at least 1s" --set-string crdCheckInterval=10
expect_render_fail "crdCheckInterval must be a Go duration of at least 1s" --set 'crdCheckInterval=10s: broken'

# ── Test 31: metrics scrape token Secret override ────────────────────────────
section "Metrics scrape token Secret override"
out=$(render --set metrics.enabled=true --set metrics.serviceMonitor.enabled=true \
  --set-string metrics.serviceMonitor.tokenSecretName=eso-synced-token)
grep -qxF "  name: coraza-test-coraza-kubernetes-operator-metrics-reader-token" <<<"$out" &&
  fail "chart-managed token Secret should not render when tokenSecretName is set" ||
  pass "chart-managed token Secret skipped"
grep -qxF "  name: coraza-test-coraza-kubernetes-operator-metrics-reader" <<<"$out" &&
  pass "scrape ServiceAccount + RBAC still created" || fail "scrape ServiceAccount/RBAC missing with override"
echo "$out" | grep -A2 "authorization:" | grep -q "eso-synced-token" &&
  pass "ServiceMonitor references the externally managed Secret" || fail "ServiceMonitor does not reference tokenSecretName"
# helm upgrade --reuse-values from a release predating tokenSecretName leaves
# it nil; the render must treat that as unset instead of failing.
out=$(render --set metrics.enabled=true --set metrics.serviceMonitor.enabled=true \
  --set metrics.serviceMonitor.tokenSecretName=null)
grep -qxF "  name: coraza-test-coraza-kubernetes-operator-metrics-reader-token" <<<"$out" &&
  pass "nil tokenSecretName tolerated (reuse-values upgrade path)" || fail "nil tokenSecretName broke the render"
# Secret names are rendered as quoted strings: a numeric-looking value must
# not end up as a YAML number (invalid for the ServiceMonitor CRD).
out=$(render --set metrics.enabled=true --set metrics.serviceMonitor.enabled=true \
  --set-string metrics.serviceMonitor.tokenSecretName=123)
echo "$out" | grep -A3 "authorization:" | grep -qF 'name: "123"' &&
  pass "numeric tokenSecretName rendered as quoted string" || fail "numeric tokenSecretName not quoted"

# ── Test 32: metrics scrape auth gated on ServiceMonitor ─────────────────────
section "Metrics scrape auth gated on ServiceMonitor"
out=$(render --set metrics.enabled=true)
echo "$out" | grep -q "metrics-reader" &&
  fail "scrape auth resources should not render when ServiceMonitor is disabled" ||
  pass "scrape auth resources gated on ServiceMonitor"

# ── Summary ───────────────────────────────────────────────────────────────────
echo
echo "Results: $PASS passed, $FAIL failed"
if [ "$FAIL" -gt 0 ]; then
  exit 1
fi
