# Engine WAF settings

**Status:** Draft. What is agreed. How is not discussed yet.

This is the CKO side of [Host configuration and rules](004-host-configuration-and-rules.md). That document has the why, the who, and the [list of all directives](004-host-configuration-and-rules.md#appendix-all-directives). The coraza-rs side is in [coraza-rs/001-host-configuration.md](coraza-rs/001-host-configuration.md).

## What

The `Engine` API gets these settings:

| Group | What it controls |
| :-- | :-- |
| Engine mode | Block, only detect, or off |
| Request body | Inspect or not, maximum size, what to do over the limit, maximum JSON depth |
| Response body | The same, plus which content types to inspect |
| Arguments | Maximum number of arguments |
| Audit log | Log all requests, none, or only the relevant ones |
| Broken requests | Refuse or not |
| Overrides | Which settings a rule may change for one request |
| Rule removal | Which rules may be removed by other rules |
| Denied operators | Which SecLang operators rules may not use |

- **Audit log destination is not a setting.** The connector decides it. In CKO, audit entries go to the Envoy logs.
- **Safe by default.** An `Engine` without any of these settings is safe: mode is on, bodies are inspected, limits are set and broken requests are refused. The owner only writes what they want to change.
- **`rulePolicy` shrinks.** In the Helm values, only `maxRules` stays. It protects the operator, which compiles the rules of every team. Denied operators and body limits move to the `Engine`. The list of denied directives is dropped.
- **CKO will check rules with coraza-rs.** This is part of the development. Today CKO uses Go Coraza, which accepts directives that coraza-rs will refuse.
- **Unsupported operators stay refused.** No `Engine` setting can allow an operator that `envoy-coraza` does not support.
- **The settings are defined by coraza-rs.** The coraza-rs document defines each setting and its default value. This document only says which `Engine` field sets each one. The [plugin contract](../docs/content/reference/ecds-plugin-contract.md) is updated to match.

CKO runs these checks: [where each check runs](004-host-configuration-and-rules.md#where-each-check-runs).

## How

Not discussed yet.

To decide:

- The `Engine` fields.
- How to recognize the rules that CRS removes by itself.
- How CKO runs coraza-rs to check rules. One idea is a webhook, for example as a sidecar.
- How CKO keeps refusing operators that `envoy-coraza` does not support, once it no longer uses Go Coraza.
