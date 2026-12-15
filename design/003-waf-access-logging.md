# WAF access logging via Istio EnvoyFilter (#649)

**Status:** Decision recorded and verified on KIND with Istio 1.31.1 (2026-12-08).

**Source:** [Issue #649](https://github.com/networking-incubator/coraza-kubernetes-operator/issues/649), reviewed against `df24362`.

## Context

The operator already configures WAF traffic filtering through an Engine-owned EnvoyFilter and ECDS. The prior optional access-logging path used Istio Telemetry, a GatewayClass annotation, and a platform-defined provider. WAF metrics need an Engine identity and a bounded set of WAF event fields, while the platform must retain ownership of its central collector and ordinary mesh access logging.

## Decisions

1. **One operator-wide collector address.** The operator accepts an optional `<service>.<namespace>.svc.<cluster-domain>:<port>` address. It is not an Engine API field. An empty or invalid value does not stop the manager; an enabled Engine reports the corresponding `ObservabilityReady=False` condition.
2. **Engine-owned opt-in logger.** `spec.observability.mode: Enabled` opts an Engine into a separate, Engine-owned access-log EnvoyFilter alongside its ECDS EnvoyFilter. WAF logging is independent of ordinary mesh access-log policy. Once the platform sets the address, any namespace that may create an Engine can also enable per-request log shipping; the operator applies no rate limit or quota. Bound ingest and cardinality at the collector.
3. **Platform-owned collector.** The platform deploys an Istio-visible OTLP gRPC Service. The operator references Istio's outbound Service cluster; it does not deploy a collector or create per-Engine sidecars.
4. **Operator-owned WAF log format.** Records contain only `engine`, `namespace`, `driver_type`, `waf_event`, `rule_id`, `action`, `phase`, `waf_status`, `severity`, and `category`. (Updated 2026-12-15: records also carry `inspection_complete`, `inspection_reason` and `terminal_outcome`, read from `wasm.io.coraza.waf.v1.<field>` since coraza-rs `4952d5b`.) They contain no generic HTTP attributes or request-formatted body. The collector may infer `pass` from Gateway records without a WAF outcome, so the ALS counter is not an exact count of WAF evaluations. `ObservabilityReady=True` reports that the operator applied the logger; it does not report proxy acknowledgement or collector health.

The replacement is one change: no migration or cleanup of old Telemetry objects, per-Engine collector settings, new metrics, or changes to ECDS delivery.

## Rejected alternatives

- **Istio Telemetry plus a GatewayClass annotation/provider:** keeps collector configuration and opt-in in separate platform-managed resources, including mesh configuration that differs across distributions.
- **Per-Engine collectors or sidecars:** conflicts with the platform-owned central-collector boundary and adds lifecycle/configuration per Engine.
- **Service lookup/watch, extra permissions, or a ServiceEntry/DestinationRule:** not added without evidence from the release-gate spike. A Service lookup alone cannot establish what Istio has programmed into a Gateway proxy.
- **Migration of existing Telemetry resources or an Engine collector-address field:** explicitly outside this change.

## Verification

Verified on KIND with the Istio version pinned in `Makefile` (1.31.1) on 2026-12-08.

- `TestCentralALSMetricsPipeline` passes: allowed and blocked traffic; `coraza_waf_requests_total` and `coraza_waf_blocked_requests_total` carry `engine`, `namespace`, and `driver_type`; scaling the collector to zero leaves traffic unaffected.
- A temporary gate scenario additionally verified, from the Gateway's `config_dump` and live traffic:
  - the logger is present on the target Gateway and absent from a Gateway without an Engine;
  - an ordinary mesh stdout access log still records the same requests;
  - the collector cluster survives an `HTTPRoute` update;
  - with the `OpenTelemetryCollector` deleted (collector Service absent) and the Gateway pod restarted, the listener is accepted with the logger, benign traffic passes, malicious traffic is blocked, and logs resume after the collector is restored.
- The flag-on case was exercised too: with `PILOT_FILTER_GATEWAY_CLUSTER_CONFIG=true`, the same scenario passed. The earlier static concern that delta CDS would evict the collector cluster did not reproduce. The default stays the recommended setting because the flag-on path depends on Istio's delta cluster computation and can change across upgrades.

The temporary gate test was not kept: it needs a dedicated KIND cluster with the OpenTelemetry Operator and is not part of CI. Re-run the scenario above after an Istio upgrade that changes cluster or access-log behavior.
