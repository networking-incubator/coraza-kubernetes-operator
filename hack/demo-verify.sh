#!/usr/bin/env bash
# Assert the demo Gateway passes normal traffic and blocks the demo attacks.
# Called by `make demo.verify`; KIND_CLUSTER_NAME and DEMO_NAMESPACE come from
# the environment.
set -euo pipefail

: "${KIND_CLUSTER_NAME:?KIND_CLUSTER_NAME is required}"
: "${DEMO_NAMESPACE:?DEMO_NAMESPACE is required}"

source "$(dirname "$(readlink -f "$0")")/curl_wrapper.sh"

ctx="kind-$KIND_CLUSTER_NAME"
addr=""
deadline=$(( $(date +%s) + 300 ))
while [ "$(date +%s)" -lt "$deadline" ]; do
  addr="$(kubectl --context "$ctx" -n "$DEMO_NAMESPACE" get gateway coraza-gateway \
    -o jsonpath='{.status.addresses[0].value}' 2>/dev/null || true)"
  [ -n "$addr" ] && break
  sleep 5
done
[ -n "$addr" ] || { echo "ERROR: Gateway coraza-gateway has no address" >&2; exit 1; }

if [ "${__curl_in_container}" = "1" ]; then
  echo "=== Host cannot route the kind network; running curl in a container on '${__curl_network}' ==="
  # Pull once up front so the first probe is not charged for the image pull.
  # Non-fatal: the probes below run the image without pulling, so a cached copy
  # still works with no registry. Warn by name, because the probe failure that
  # follows a genuinely missing image does not mention the image at all.
  "${CONTAINER_TOOL:-docker}" pull -q "${__curl_image}" >/dev/null 2>&1 ||
    echo "WARNING: could not pull ${__curl_image}; using a cached copy if there is one" >&2
fi

echo "=== Sending demo traffic to http://$addr/ ==="
allowed=""; blocked=""; data=""; sqli=""; xss=""
deadline=$(( $(date +%s) + 240 ))
while [ "$(date +%s)" -lt "$deadline" ]; do
  allowed="$(curl -s --max-time 5 -o /dev/null -w '%{http_code}' "http://$addr/" || true)"
  blocked="$(curl -s --max-time 5 -o /dev/null -w '%{http_code}' "http://$addr/?q=evilmonkey" || true)"
  data="$(curl -s --max-time 5 -o /dev/null -w '%{http_code}' "http://$addr/?q=evildata" || true)"
  sqli="$(curl -s --max-time 5 -o /dev/null -w '%{http_code}' "http://$addr/?q=select+*+from+users" || true)"
  xss="$(curl -s --max-time 5 -o /dev/null -w '%{http_code}' "http://$addr/?q=%3Cscript%3Ealert(1)%3C%2Fscript%3E" || true)"
  [ "$allowed" = "200" ] && [ "$blocked" = "403" ] && [ "$data" = "403" ] && \
    [ "$sqli" = "403" ] && [ "$xss" = "403" ] && break
  sleep 5
done

echo "  allowed  GET /                      -> $allowed (want 200)"
echo "  blocked  GET /?q=evilmonkey         -> $blocked (want 403)"
echo "  blocked  GET /?q=evildata           -> $data (want 403, @pmFromFile RuleData)"
echo "  blocked  GET /?q=select+*+from+users -> $sqli (want 403, block action)"
echo "  blocked  GET /?q=<script>alert(1)</script> -> $xss (want 403, block action)"
if [ "$allowed" != "200" ] || [ "$blocked" != "403" ] || [ "$data" != "403" ] || \
   [ "$sqli" != "403" ] || [ "$xss" != "403" ]; then
  echo "ERROR: the WAF is not enforcing (is the WASM module loaded?)" >&2
  exit 1
fi
echo "=== Demo verified: rules from the cluster block the request ==="
