---
title: "Known Limitations"
linkTitle: "Known Limitations"
weight: 40
description: "Conformance limitations for Coraza running as envoy-coraza in Istio."
---

This page summarizes the CRS conformance baseline and known limitations for the
operator's Envoy WASM deployment. Results are specific to the tested
environment, not a claim about every Coraza deployment mode.

## Conformance baseline

The full matrix uses `envoy-coraza` from `coraza-rs` commit `4952d5b`,
CoreRuleSet `v4.31.0`, Istio `1.31.1` / Envoy `1.39`, and
`tx.blocking_paranoia_level=4`, which `--include-test-rule` sets in the
conformance ruleset (default generation stays at Paranoia Level 1).

| Result | Cases |
|---|---:|
| Passed | 5,254 |
| Failed | 0 |
| Ignored | 36 |
| Skipped | 0 |
| Total | 5,290 |

Every non-ignored case passed. Ignore patterns are anchored because go-ftw
treats each `testoverride.ignore` key as a regular expression. Platform
overrides assert the observed Envoy response instead of suppressing the case.

| Ignored category | Cases | Test IDs |
|---|---:|---|
| PL4 false positives and cascades | 7 | `920274-2/-3/-5/-6`, `949110-2/-3`, `980170-3` |
| Envoy chunked-framing normalization | 2 | `920171-2/-3` |
| Other CRS/engine conformance differences | 10 | `934120-23/-24/-25/-26/-39`, `932300-10`, `933120-2`, `920540-4/-5`, `931130-24` |
| Under investigation | 7 | `921140-1`, `922130-1/-2/-7`, `932200-13`, `941210-6`, `944200-1` |
| CRS test-plugin fixtures not shipped by the operator | 9 | `901600-1/-2`, `901610-1/-2`, `901620-1`, `901630-2`, `901640-1`, `901650-1`, `901660-1` |
| Multiphase response-rule phase handling | 1 | `950020-2` |
| **Total** | **36** | |

`901630-2` is counted once under plugin-fixture cases. Its HTTP/1.2 request is
also rejected by Envoy before the WAF.

## Operator behavior and rule tiers

The RuleSet controller rejects IDs in the runtime unsupported-rule registry.
A rejected revision is marked `Degraded` with reason `UnsupportedRules` and is
not accepted for delivery; a previously accepted configuration continues to
be served. Remove or replace the rule and submit a new RuleSource revision to
retry. The check can be skipped with
`waf.k8s.coraza.io/skip-unsupported-rules-check: "true"`, but the issue is
still logged and reported.

The registry is per rule ID; conformance is measured per test ID:

| Tier | Meaning |
|---|---|
| **Incompatible** | A rule has a verified detection gap or false-positive behavior in this WASM deployment. |
| **Redundant** | Envoy rejects, normalizes, or sanitizes some inputs before the WAF sees them, changing which CRS rules can match. |

Both tiers are rejected by default (26 rules total: 10 incompatible and 16
redundant). Compared with the previous baseline, the CRS 4.31 matrix removed 12
rule IDs from the default registry (`911100`, `920270`, `920300`, `920310`,
`920311`, `920320`, `920330`, `921250`, `922110`, `932237`, `941310`, and
`959100`) and added `950020`. `920430` is redundant because Envoy's codec
rejects or normalizes anomalous protocol versions before the WAF sees them.
The final registry removes `949110` and `980170` and classifies `920171` as
redundant: Envoy decodes chunked framing and strips hop-by-hop
`Transfer-Encoding`, while the decoded body remains inspected. Default
`kubectl-coraza` generation (`--ignore-unsupported-rules=wasm`) emits `911100`,
`949110`, `949111`, `959100`, and `980170`; it strips every ID in the final
26-rule registry.

Default output does not enforce the same rules as the full CRS:

- Requests are denied in phase 1 by `949111`, which is why `911100` enforces
  the CRS method allowlist (`|GET| |HEAD| |POST| |OPTIONS|`) and returns `403`
  for `PUT`, `PATCH` and `DELETE`. REST APIs must extend the allowlist; see
  [CRS 4.31 policy configuration](#crs-431-policy-configuration).
- Phase-2 body anomaly scores can be blocked by the emitted `949110`. Base
  phase-2 rules `200002` and `200003` separately deny body-parser and multipart
  syntax errors with `400`; those parser errors do not depend on the anomaly
  score.
- Responses are blocked in phase 4 by `959100`.
- `980170` works as designed as a phase-5 reporting `SecAction`. It is no
  longer in the registry, so default output includes it and restores the
  "Anomaly Scores" log line; it does not block requests.

Automated FTW conformance exercises the full CRS
(`--ignore-unsupported-rules=none`), so default-profile
(`--ignore-unsupported-rules=wasm`) blocking has no automated conformance
coverage in this release.

## Envoy protocol handling

Rule `911100` is emitted in the default CRS profile: valid parsed methods
(`911100-1..4/-6/-8`) reach `envoy-coraza` and evaluate against the CRS method
allowlist normally. Envoy's HTTP/1.1 codec rejects the non-standard method
tokens in `911100-5/-7/-9..13` with `400` before `envoy-coraza` runs, so those
cases are platform overrides asserting the Envoy response and the absence of a
CRS match. This is protocol-layer enforcement and defense in depth, not a
method-allowlist bypass.

Rule `920430` is registered as redundant and is not emitted by default. No FTW
case shows it firing behind Envoy's codec: the unsupported-version cases assert
the observed `426 Upgrade Required` response and absence of a CRS match, while
the passing cases either assert only its absence or expect the `400` Envoy
itself returns.

`920100-4` sends an authority-form `CONNECT` request without `:path`;
`envoy-coraza` refuses it fail-closed (`outcome=incomplete
phase=request-metadata status=503`) before any CRS rule evaluates, tracked in
[#704](https://github.com/networking-incubator/coraza-kubernetes-operator/issues/704).
`920290-1` expects `400` but Envoy returns `200`, and the WAF logs `920280`
rather than `920290`; its override asserts the `920280` match and the absence of
`920290`, tracked in
[#705](https://github.com/networking-incubator/coraza-kubernetes-operator/issues/705).
Both rules are stripped from default output, so empty and missing `Host` are
undetected by the WAF by default.

`920610-2` expects `400` for a raw URI fragment, but Envoy removes the fragment
before WAF inspection and returns `200` without a `920610` match. This case
still demonstrates a per-rule divergence.

## Detection gaps and impact

### GET/HEAD request bodies (920171)

Envoy's HTTP/1.1 codec decodes chunked framing and strips hop-by-hop
`Transfer-Encoding` before `envoy-coraza` runs. The decoded body is still
inspected: the covered cases log CRS body rules such as `920640` and `920273`.
This is a proxy-stripping difference, not a body-inspection bypass, so `920171`
is classified as redundant like `920210`.

**Impact:** Envoy can forward a chunked GET or HEAD request with a valid
`Content-Type` and benign body; the decoded body remains available to CRS rules.

### Invalid HTTP protocol versions (920430)

Rule `920430` is registered as redundant, so default output does not emit it.
No FTW case demonstrates it firing: Envoy's codec rejects or normalizes
anomalous protocol versions before `envoy-coraza` sees them.

**Impact:** A deployment that relies on CRS-level protocol-version enforcement
loses it by default. Envoy still rejects malformed request lines, but a parsed
version outside the CRS allowlist is no longer denied by the WAF.

### Request-body anomaly blocking (949110)

`949110` is the phase-2 inbound blocking rule and is emitted in default output.
It denies requests when body-inspection rules raise the inbound anomaly score
to the threshold, including the verified form SQLi, form XSS, JSON SQLi, and
form RCE probes. Phase-1 early blocking (`949111`) stays active too.

Base phase-2 rules `200002` and `200003` separately deny body-parser and
multipart syntax errors with `400`; these are not anomaly-score blocks. At PL4,
a false positive from `920274` can still cascade into `949110` on benign
gateway traffic; see [PL4 false positives](#pl4-false-positives-920274).

### Enclosed alphanumerics in HTTP/2 (934120)

Some enclosed-alphanumeric inputs are not detected in HTTP/2 requests.

**Impact:** Node.js encoding-bypass attacks using these characters may succeed
over HTTP/2.

### Multiphase evaluation (932300 and 933120)

These CRS cases do not produce their expected results with multiphase
evaluation.

**Impact:** The affected RCE and PHP-injection patterns may bypass detection.

### Response-rule phase handling (950020)

`envoy-coraza` enables multiphase evaluation unconditionally. In this mode,
`coraza-rs` promotes each rule to the earliest phase of its inspected variables
(`min_phase`). Phase-4 `skipAfter` rule `950020`
(`skipAfter:END-RESPONSE-959-BLOCKING-EVALUATION`) inspects
`RESPONSE_HEADERS:Content-Encoding` (a phase-3 variable), so it runs in phase 3,
where its jump skips phase-3 response checks such as `950100`, and it does not
run again in phase 4. The affected FTW case (`950020-2`) has an empty response
body, so this is a phase-handling bug, not a body-decoding gap.

Stock CRS v4.31.0 defines 35 `phase:4` `skipAfter` rules in total: 32
paranoia-level guards (`950012`–`959018`) inspecting
`TX:DETECTION_PARANOIA_LEVEL`, `950022` inspecting
`TX:crs_skip_response_analysis`, `951100` inspecting `RESPONSE_BODY`, and
`950020` inspecting `RESPONSE_HEADERS:Content-Encoding`. Because `TX` has no
minimum phase and `RESPONSE_BODY` has minimum phase 4, the other 34 stock rules
remain in phase 4; `950020` is the only stock CRS v4.31.0 `phase:4` `skipAfter`
rule promoted into phase 3. Custom `phase:4` `skipAfter` rules that inspect
phase 1–3 variables (such as `REQUEST_HEADERS`, `REQUEST_URI`,
`RESPONSE_STATUS`, or `RESPONSE_HEADERS`) are subject to the same promotion.

**Impact:** Including `950020` under multiphase evaluation skips phase-3
response checks without guarding phase 4.

Rule `950020` is in the incompatible registry while multiphase evaluation is
always on in the deployed filter. The default generator strips `950020` while
emitting `959100`, and the operator rejects RuleSets that include `950020`
unless the check is explicitly skipped. Stripping `950020` does not expose
compressed response bodies to false positives in phase-4 body rules or `959100`,
because `envoy-coraza` refuses those responses fail-closed before phase-4 body
rules evaluate (see
[Compressed responses are refused with 502](#compressed-responses-are-refused-with-502)).
This multiphase `skipAfter` limitation is public in `coraza-rs` and matches the
`950020-2` entry in Go Coraza's
[`testing/coreruleset/.ftw-multiphase.yml`](https://github.com/corazawaf/coraza/blob/main/testing/coreruleset/.ftw-multiphase.yml).

### Compressed responses are refused with 502

When `SecResponseBodyAccess On` (the generated CRS base rules set it), the
response `Content-Type` matches `SecResponseBodyMimeType`, and
`Content-Encoding` is anything other than `identity`, `envoy-coraza` answers
with a `502` local reply instead of inspecting or forwarding the response. The
check runs at the response headers, so it also applies to a `HEAD` response,
and a comma-separated encoding list that mixes `identity` with another encoding
still counts as compressed. The filter records the refusal as
`outcome=unsupported` with reason `response-content-encoding`.

**Impact:** A backend that compresses an inspected response type returns `502`
to clients through a gateway with the default CRS policy. Non-inspected types
(for example `application/octet-stream`) are unaffected.

**Workaround:** If using Envoy's
[decompressor filter](https://www.envoyproxy.io/docs/envoy/latest/configuration/http/http_filters/decompressor_filter),
place it after the WAF filter in the configured `http_filters` list. Envoy
processes response filters in reverse order, so the decompressor then runs
before WAF inspection. By default, the decompressor skips responses with
`Cache-Control: no-transform`; those can still reach the WAF compressed and
receive `502`. Alternatively, disable backend compression or response
inspection for the affected types. The behavior is documented in
`envoy-coraza`'s README at the pinned commit (`4952d5b`) and applies with or
without `950020`.

### PL4 false positives (920274)

Two gateway-populated request-header values can trigger rule 920274 at PL4.
Istio adds `x-envoy-peer-metadata-id` with `~` (ASCII 126) on every request
through the gateway; Envoy exposes its `:path` pseudo-header in
`REQUEST_HEADERS` with `?` (ASCII 63) on URIs with query strings. Both bytes are
outside the rule's `@validateByteRange` set
(`32,34,38,42-59,61,65-90,95,97-122`). The observed cases score 10 when both
triggers are present and 5 when only the Istio header is present.

**Impact:** Benign requests may be blocked at PL4.

**Mitigation:** Stay at PL1–3, where this PL4 rule does not run. Default
generated output also strips `920274`. If keeping it at PL4, exclude both
`REQUEST_HEADERS:x-envoy-peer-metadata-id` and `REQUEST_HEADERS::path`; excluding
only one leaves the other trigger.

### Other observed differences

The `920540-4/-5` and `931130-24` target-format or exclusion expectations
differ from the tested plugin behavior. Log-target formatting affects
anomaly-log accuracy; a CRS exclusion that does not match can leave a rule
active when CRS expects it to be removed. Rule `932237` is emitted by default
because its primary RCE cases pass, while three cases require per-test handling:
Envoy sanitizes the malicious `Referer` header before WAF inspection in
`932237-4` and `932237-10` (both overridden to `200` without `932237`; the same
Referer-with-spaces shape), and `932237-12` is covered by an override for the
observed `200` response and `932237` match on its Ansible `User-Agent`.

Rule `980170` works as designed as a phase-5 reporting `SecAction`. It is no
longer in the registry, so default output includes it and restores the "Anomaly
Scores" log line.

## CRS 4.31 policy configuration

Rule `911100` is active in the default `kubectl-coraza` output, so the CRS
method allowlist is enforced and `PUT`, `PATCH` and `DELETE` return `403`. Give
the policy a `RuleSource` that sets `tx.allowed_methods` before
`request-911-method-enforcement`, with pipe-delimited, pipe-wrapped entries such as
`setvar:'tx.allowed_methods=|GET| |HEAD| |POST| |OPTIONS| |PUT| |PATCH| |DELETE|'`,
and list it before `request-911-method-enforcement` in `spec.sources`. Prefer
placing it before or immediately after `base-rules`, but before
`request-901-initialization` (`901160`), so initialization does not set the
default and the CRS plugin's `tx.plugin_allowed_methods_*` rules still compose.
Space-only lists fail closed because `!@within` then fires on every request.
Rule `920430` is not emitted by default.

```yaml
apiVersion: waf.k8s.coraza.io/v1alpha1
kind: RuleSource
metadata:
  name: crs-policy
spec:
  rules: |
    SecAction "id:1000,phase:1,nolog,pass,setvar:'tx.allowed_methods=|GET| |HEAD| |POST| |OPTIONS| |PUT| |PATCH| |DELETE|'"
---
apiVersion: waf.k8s.coraza.io/v1alpha1
kind: RuleSet
metadata:
  name: default-ruleset
spec:
  sources:
    - name: base-rules
    - name: crs-policy   # before request-901-initialization and request-911-method-enforcement
    - name: request-901-initialization
    - name: request-911-method-enforcement
    # ... the remaining generated RuleSources
```

## Unsupported operators

`envoy-coraza` is built without `@inspectFile`, `@rbl`, and `@validateSchema`.
The operator rejects rule text using those operators, including text in an
included RuleData file. See
[Rule text references]({{< relref "../reference/ecds-plugin-contract#rule-text-references" >}}).

For the detailed registry and exact ignored tests and overrides, see
`LIMITATIONS.md`, `test/conformance/ftw.yml`, and
`test/conformance/.ftw-overrides.yml`.
