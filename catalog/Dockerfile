# ------------------------------------------------------------------------------
# Build
# ------------------------------------------------------------------------------

ARG OPM_VERSION=v1.64.0

FROM quay.io/operator-framework/opm:${OPM_VERSION} AS opm

# Rendering is architecture-independent, so it runs on the build host; only the
# final stage is built per target platform.
FROM --platform=$BUILDPLATFORM quay.io/operator-framework/opm:${OPM_VERSION} AS opm-build

FROM --platform=$BUILDPLATFORM registry.access.redhat.com/ubi9/ubi-minimal AS builder

COPY --from=opm-build /bin/opm /bin/opm

RUN mkdir -p /etc/containers && \
    echo '{"default":[{"type":"insecureAcceptAnything"}]}' > /etc/containers/policy.json

COPY coraza-kubernetes-operator /configs/coraza-kubernetes-operator
COPY bundles/ /tmp/bundles/

ARG BUNDLE_IMGS
RUN for img in ${BUNDLE_IMGS}; do \
    /bin/opm render "$img" -o yaml >> /configs/coraza-kubernetes-operator/catalog.yaml; \
    done && \
    /bin/opm validate /configs

# ------------------------------------------------------------------------------
# Final
# ------------------------------------------------------------------------------

FROM opm

COPY --from=builder /configs /configs

RUN ["/bin/opm", "serve", "/configs", "--cache-dir=/tmp/cache", "--cache-only"]

LABEL operators.operatorframework.io.index.configs.v1=/configs

ENTRYPOINT ["/bin/opm"]
CMD ["serve", "/configs", "--cache-dir=/tmp/cache"]
