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
| Passed | 5,250 |
| Failed | 0 |
| Ignored | 40 |
| Skipped | 0 |
| Total | 5,290 |

Every non-ignored case passed. Ignore patterns are anchored because go-ftw
treats each `testoverride.ignore` key as a regular expression. Platform
overrides assert the observed Envoy response instead of suppressing the case.

| Ignored category | Cases | Test IDs |
|---|---:|---|
| PL4 false positives | 4 | `920274-2/-3/-5/-6` |
| CRS request-inspection gaps | 16 | `920171-2/-3`, `920430-3/-5/-8/-9`, `934120-23/-24/-25/-26/-39`, `932300-10`, `933120-2`, `920540-4/-5`, `931130-24` |
| Under investigation | 10 | `921140-1`, `922130-1/-2/-7`, `932200-13`, `941210-6`, `944200-1`, `949110-2/-3`, `980170-3` |
| CRS test-plugin fixtures not shipped by the operator | 9 | `901600-1/-2`, `901610-1/-2`, `901620-1`, `901630-2`, `901640-1`, `901650-1`, `901660-1` |
| Multiphase response-rule phase handling | 1 | `950020-2` |
| **Total** | **40** | |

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

Both tiers are rejected by default (28 rules total: 13 incompatible and 15
redundant). Compared with the previous baseline, the CRS 4.31 matrix removed 12
rule IDs from the default registry (`911100`, `920270`, `920300`, `920310`,
`920311`, `920320`, `920330`, `921250`, `922110`, `932237`, `941310`, and
`959100`), added `950020`, and reclassified `920430` (now redundant) and
`949110` (now incompatible). Default `kubectl-coraza` generation
(`--ignore-unsupported-rules=wasm`) therefore emits `911100` (method
allowlist), `949111` (phase-1 early blocking) and `959100` (phase-4 outbound
anomaly blocking) while stripping the rest.

Default output does not enforce the same rules as the full CRS:

- Requests are denied in phase 1 by `949111`, which is why `911100` enforces
  the CRS method allowlist (`|GET| |HEAD| |POST| |OPTIONS|`) and returns `403`
  for `PUT`, `PATCH` and `DELETE`. REST APIs must extend the allowlist; see
  [CRS 4.31 policy configuration](#crs-431-policy-configuration).
- Request bodies are inspected but never blocked, because the phase-2 blocking
  rule `949110` is stripped (see
  [Request-body anomalies are detected but not blocked](#request-body-anomalies-are-detected-but-not-blocked-949110)).
- Responses are blocked in phase 4 by `959100`.
- `980170`, a phase-5 reporting `SecAction`, is stripped, so the "Anomaly
  Scores" log line is absent. It never blocked anything.

Automated FTW conformance exercises the full CRS
(`--ignore-unsupported-rules=none`), so default-profile
(`--ignore-unsupported-rules=wasm`) blocking has no automated conformance
coverage in this release; see
[Upgrading the Operator]({{< relref "../howto/upgrading#coreruleset-rule-availability" >}})
for reconcile and rollout details.

## Envoy protocol handling

Rule `911100` is emitted in the default CRS profile: valid parsed methods
(`911100-1..4/-6/-8`) reach `envoy-coraza` and evaluate against the CRS method
allowlist normally. Envoy's HTTP/1.1 codec rejects the non-standard method
tokens in `911100-5/-7/-9..13` with `400` before `envoy-coraza` runs, so those
cases are platform overrides asserting the Envoy response and the absence of a
CRS match. This is protocol-layer enforcement and defense in depth, not a
method-allowlist bypass.

Rule `920430` is registered as redundant and is not emitted by default. No FTW
case shows it firing behind Envoy's codec: the cases that expect a match are
ignored or overridden to no-match, and the passing cases either assert only its
absence or expect the `400` Envoy itself returns.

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

The covered cases do not detect message bodies on GET or HEAD requests.

**Impact:** HTTP request-smuggling attacks using GET/HEAD bodies may bypass
request-body inspection.

### Invalid HTTP protocol versions (920430)

Rule `920430` is registered as redundant, so default output does not emit it.
No FTW case demonstrates it firing: Envoy's codec rejects or normalizes
anomalous protocol versions before `envoy-coraza` sees them.

**Impact:** A deployment that relies on CRS-level protocol-version enforcement
loses it by default. Envoy still rejects malformed request lines, but a parsed
version outside the CRS allowlist is no longer denied by the WAF. Re-add the
rule with `--ignore-unsupported-rules=none` if needed.

### Request-body anomalies are detected but not blocked (949110)

`949110` is the phase-2 inbound blocking rule and is stripped from default
output, while phase-1 early blocking (`949111`) stays. A SQL injection in a
request body still matches `942100` and raises the score, but nothing denies the
request. This is a detection gap that follows from the registry, not a rule
that fails to match.

**Mitigation:** Re-add `949110` with `--ignore-unsupported-rules=none`. Its
covered FTW cases fail only through a PL4 false positive (`920274`).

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
still counts as compressed.

**Impact:** A backend that compresses an inspected response type returns `502`
to clients through a gateway with the default CRS policy. Non-inspected types
(for example `application/octet-stream`) are unaffected.

**Workaround:** Insert Envoy's
[decompressor filter](https://www.envoyproxy.io/docs/envoy/latest/configuration/http/http_filters/decompressor_filter)
before the WAF filter, or disable response inspection for those types. The
behavior is documented in `envoy-coraza`'s README at the pinned commit
(`4952d5b`) and applies with or without `950020`.

### PL4 false positives (920274)

Envoy's `:path` value can trigger rule 920274 for benign requests at PL4.

**Impact:** Benign requests may be blocked at PL4.

**Mitigation:** Use Paranoia Level 3 or add a narrowly scoped rule exception.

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

## CRS 4.31 policy configuration

Rule `911100` is active in the default `kubectl-coraza` output, so the CRS
method allowlist is enforced and `PUT`, `PATCH` and `DELETE` return `403`. Give
the policy a `RuleSource` that sets `tx.allowed_methods` before the generated
sources, with pipe-delimited, pipe-wrapped entries such as
`setvar:'tx.allowed_methods=|GET| |HEAD| |POST| |OPTIONS| |PUT| |PATCH| |DELETE|'`,
and list it first in `spec.sources`; a `SecAction` placed after `base-rules`
still denies the request. Space-only lists fail closed because `!@within` then
fires on every request. Rule `920430` is not emitted by default; use the same
shape for `tx.allowed_http_versions` if you re-add it. See
[Upgrading the Operator]({{< relref "../howto/upgrading#coreruleset-rule-availability" >}})
for the full RuleSet example.

## Unsupported operators

`envoy-coraza` is built without `@inspectFile`, `@rbl`, and `@validateSchema`.
The operator rejects rule text using those operators, including text in an
included RuleData file. See
[Rule text references]({{< relref "../reference/ecds-plugin-contract#rule-text-references" >}}).

For the detailed registry and exact ignored tests and overrides, see
`LIMITATIONS.md`, `test/conformance/ftw.yml`, and
`test/conformance/.ftw-overrides.yml`.
