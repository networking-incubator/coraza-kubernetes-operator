#!/usr/bin/env bash

# Wrapper for curl that runs curl inside a container attached to the `kind`
# network when the host cannot reach that network itself.
#
# Two situations need it, and neither is about which runtime is installed:
#
#   - podman: with rootless podman the container network is namespaced away
#     from the host, so the MetalLB LoadBalancer address is not routable.
#   - macOS/Windows: docker (Docker Desktop, colima, Rancher Desktop) runs the
#     engine inside a Linux VM. The `kind` bridge (172.18.0.0/16 by default)
#     lives inside that VM and is not routed from the host, so a host curl to
#     the Gateway address just times out. Only a Linux host gets a direct route
#     to the bridge.
#
# Set CURL_IN_CONTAINER=1 or 0 to force the choice.

# type -P, not command -v: once this file has been sourced, `curl` is a shell
# function, and command -v would answer with that function instead of the
# binary. Host mode would then call the wrapper from inside itself.
__original_curl="$(type -P curl)"

if [ -n "${CURL_IN_CONTAINER:-}" ]; then
  __curl_in_container="${CURL_IN_CONTAINER}"
elif [[ ${CONTAINER_TOOL:-} =~ podman ]] || [ "$(uname -s)" != "Linux" ]; then
  __curl_in_container=1
else
  __curl_in_container=0
fi

# Image providing curl inside the kind network. Override for an air-gapped
# mirror.
__curl_image="${CURL_IMAGE:-quay.io/curl/curl:latest}"
__curl_network="${KIND_DOCKER_NETWORK:-kind}"

function curl() {
  if [ "${__curl_in_container}" = "1" ]; then
    "${CONTAINER_TOOL:-docker}" run --rm --network="${__curl_network}" \
      "${__curl_image}" curl "$@"
  else
    "$__original_curl" "$@"
  fi
}

# used for reverting sourced wrapper overrides
function curl_restore() {
    unset curl_restore
    unset __original_curl
    unset __curl_in_container
    unset __curl_image
    unset __curl_network
    unset curl
}
