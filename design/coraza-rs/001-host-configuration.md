# Host configuration in coraza-rs

**Status:** Draft. What and How are agreed.

This is the coraza-rs side of [Host configuration and rules](../004-host-configuration-and-rules.md). That document has the why, the who, and the [list of all directives](../004-host-configuration-and-rules.md#appendix-all-directives). The CKO side is in [005-engine-waf-settings.md](../005-engine-waf-settings.md).

## What

- The engine runs SecLang rules and the OWASP Core Rule Set (CRS). It does not have to be a full Coraza reimplementation.
- Rule files accept only the 13 rule directives. Any other directive, such as `SecRuleEngine`, is a load error. There is no legacy mode.
- The WAF settings come from the Envoy plugin configuration.
- Choosing the JSON or XML parser, and refusing broken requests, become part of the engine. Today this needs eight rules from the recommended configuration file. Broken requests are: a body that cannot be parsed, bad multipart, too many arguments, and a bad URI.
- The engine does no I/O to deliver data. It builds the audit entry, and the connector decides where it goes. `envoy-coraza` is not the only connector: Praxis and an Envoy dynamic module may also use the library.
- CRS 4.31 must work. The FTW and e2e tests must pass, or we explain why a test does not.
- Go Coraza stays a reference for how rules behave, but not for settings or defaults.
- This document defines the WAF settings and their default values. The CKO document only says which `Engine` field sets each one.

The engine runs these checks: [where each check runs](../004-host-configuration-and-rules.md#where-each-check-runs).

## How

### Rule: what the engine cannot honor is an error

Unsupported configuration and invalid syntax are load errors, in rule text and in settings. There is no "warning only" level. Valid SecLang keeps its rule behavior, including operations that match nothing.

Today these are accepted and dropped without telling the user. All of them become load errors:

- The 19 directives that do nothing.
- A rule that does not compile, when `SecIgnoreRuleCompilationErrors` is on.
- `ctl:hashEngine` and `ctl:hashEnforcement`.
- An unknown key in the plugin configuration.
- A `rule_data` value that is not a string.

`SecRuleUpdateTargetById` for a rule that does not exist is valid SecLang that matches nothing, so it stays accepted. This is rule behavior, where Go Coraza is the reference.

### Parser

- The parser keeps handlers for the 13 rule directives only. The 34 setting handlers, the 4 loading handlers and the "ignored" kind are deleted.
- The parser keeps hints only for the directives that have a replacement setting. For those, the error names the directive, the file and the line, and says which setting replaces it. The other removed directives get the generic "unknown directive" error. The differences page lists all 57.
- There is no parser switch, because there is no legacy mode.
- The path that skips a rule that does not compile is removed from the library. Such a rule is always a load error.
- The parser stops at the first error, as today.
- Tests that use setting directives set `WafConfig` in code. There is no test-only way to bring the directives back.

### Settings in the library

- `WafConfig` stays the one place for settings. The connector fills it in code. The parser never writes to it.
- `WafConfig::default()` returns the safe defaults below. There is one set of defaults. The values that matched Go Coraza go away.

| Setting | Default |
| :-- | :-- |
| Engine mode | `Enforce` |
| Request body | Inspect, limit 13107200 bytes, reject over the limit, JSON depth 1024 |
| Response body | Inspect `text/plain`, `text/html` and `text/xml`, limit 524288 bytes, JSON depth 1024. Over the limit, the first part is always inspected: this is not a setting. JSON responses are not inspected by default. To inspect them, add `application/json` to the content types |
| Arguments | 1000 |
| Audit log | Relevant requests only. "Relevant" is a response status of 4xx, except 404, or 5xx: `^(40[0-3]\|40[5-9]\|4[1-9][0-9]\|5[0-9][0-9])$`. The pattern is fixed until the modernization plan decides it |
| Broken requests | Refuse |
| Overrides | None |

The engine modes are named `Enforce`, `DetectionOnly` and `Disabled`. In YAML, an unquoted `On` or `Off` is read as true or false, so we do not use those words. In rule text, `ctl:ruleEngine` keeps the SecLang values `On`, `DetectionOnly` and `Off`.

The CRS conformance tests need other values, such as JSON response inspection. They set them in their own configuration.

### Settings in the plugin configuration

- Each policy has its own settings object, next to its rules. A policy is what a host maps to, so settings per host fit later.
- Inside a settings object, an unknown key, a wrong type, a value out of range or an empty list is a load error. "None" is written by leaving the field out.
- An unknown key at the top of the plugin configuration is also a load error.
- A field that is left out takes the default. A control plane should send every setting, so that it can rebuild what it accepted.
- The plugin configuration carries a version, and the driver reads it. Each driver says which versions it reads. A driver refuses a version it does not know, with a clear error. It never guesses by skipping keys. This lets a control plane and a driver change at their own pace.
- A value above a connector ceiling is a load error. Each connector fixes its own ceilings. In `envoy-coraza` they are 16 MiB for a request body and 1 MiB for a response body.
- The embedded `@recommended-conf` file is removed from `envoy-coraza`.

### Overrides

A rule can change a setting for one request with a `ctl:` action. The library checks these actions at load, using fields in `WafConfig`, so every connector gets the check. A `ctl:` value is always written in the rule and cannot come from a variable, so the check at load sees every case.

| `ctl:` action | Rule |
| :-- | :-- |
| `auditEngine=Off`, `requestBodyProcessor`, `forceRequestBodyVariable` | Always allowed. CRS 4.31 needs them |
| `ruleEngine`, body access, body limits, other `auditEngine` values | Load error unless a setting allows it. For `ruleEngine`, each of the three modes is allowed separately |
| `hashEngine`, `hashEnforcement`, `debugLogLevel`, `auditLogParts` | Always a load error. No setting is behind them |
| Rule removal (`ruleRemove...`) | Not checked by the engine. CKO checks it |

A permitted override can never go above a connector ceiling.

A permitted override applies only to what has not happened yet in the request. A stage that is done is not done again, and a decision already made is not changed. This was not checked against the code.

### Body parser

The engine chooses the JSON or XML parser from `Content-Type`, with the same three patterns as rules `200000`, `200001` and `200006` today. This is fixed, not a setting. A rule can still change it with `ctl:requestBodyProcessor`.

### Broken requests

One setting, refuse or not, covers four cases: a body that cannot be parsed, bad multipart, too many arguments, and a bad URI.

- The engine refuses with status 400 and rule ID 0, plus a fixed name for each case. It uses the mechanism that the body limit uses today.
- The stop happens after the rules of that phase have run, so a rule can still act first. Phase 1 covers a bad URI and too many URL arguments. Phase 2 covers the body, multipart and body arguments.
- In "only detect" mode the request is logged, not refused. In "off" mode nothing happens.
- Logs no longer show rule IDs `200002` to `200005` and `200009`. This goes on the differences page.

The order of decisions is set for each stage of a request, because a body can arrive in pieces and its size is not known at the start:

| Stage | Order |
| :-- | :-- |
| Request headers | A body size that is already known to be over the limit, then a rule that blocks in phase 1, then a broken request found in phase 1 |
| While the body arrives | Over the limit, as soon as it is known: status 413 |
| After the body | A rule that blocks in phase 2, then a broken request found in phase 2 |

A final decision is never replaced by a later one.

A body that was cut by "inspect the first part" and then fails to parse is not a broken request. The limit was the administrator's choice.

This order was not checked against the code. The engine may need changes to match it.

### What happens to each directive

The full list of names is in the [appendix](../004-host-configuration-and-rules.md#appendix-all-directives). All 57 are load errors in rule files.

| Directives | Replaced by |
| :-- | :-- |
| `SecRuleEngine` | Engine mode |
| `SecRequestBodyAccess`, `SecRequestBodyLimit`, `SecRequestBodyLimitAction`, `SecRequestBodyJsonDepthLimit` | Request body settings |
| `SecResponseBodyAccess`, `SecResponseBodyLimit`, `SecResponseBodyJsonDepthLimit`, `SecResponseBodyMimeType`, `SecResponseBodyMimeTypesClear` | Response body settings |
| `SecResponseBodyLimitAction` | Nothing. Over the limit, the first part of a response is always inspected |
| `SecArgumentsLimit` | Arguments |
| `SecAuditEngine` | Audit log |
| `SecAuditLogRelevantStatus` | Nothing. The pattern is fixed for now |
| The other 7 audit log directives, the 2 debug log directives, the 4 upload directives, `SecRequestBodyInMemoryLimit` | Nothing. See the next table |
| `SecRequestBodyNoFilesLimit`, `SecDataDir`, `SecCollectionTimeout`, `SecWebAppId`, `SecSensorId`, `SecServerSignature` | Nothing. They have no effect today |
| The 4 rule loading directives | Nothing |
| The 19 directives that do nothing | Nothing |

### Connectors that are not WASM

This design removes the directive, not the ability. Something that WASM cannot support may be supported by a native connector, if it makes sense in the engine. Until the modernization plan decides each one, a connector can still set these fields in code:

| Setting | In `envoy-coraza` (WASM) | In a native connector |
| :-- | :-- | :-- |
| Upload storage | Refused, no file system | Can be set in code |
| In-memory limit (spill the body to a file) | Refused | Can be set in code |
| Debug log file | Not available | Can be set in code |
| Audit log file, type, format, parts | Locked by the connector | Can be set in code |

### Program for checking rules

coraza-rs also builds a small native program that a control plane uses to check rules and settings before they reach a gateway. The [CKO document](../005-engine-waf-settings.md#checking-rules-with-coraza-rs) describes how it runs.

- It uses the same policy compile code as `envoy-coraza`.
- The program and the WASM module share one build profile: features, operators, ceilings and embedded files. They ship together as one unit.
- Both must pass the same set of accept-and-refuse tests before a release. Sharing the code is not proof that they agree.
- It returns the settings in effect, a list of what the rules use, and errors with a fixed category. The list holds rule removals and operators, as they were written, before the compiler drops operations that match nothing. Each entry says where it came from: an embedded file or supplied text. Overrides are not in the list, because the library decides them alone.
- It is built without network code, and a test proves it.
- Its contract has its own version, separate from the plugin configuration.
- Both ways to call it use one request format. The request holds the settings, the rules, the rule data, the file names, the stage to check and the limits. It also carries an identity of what is checked, which the answer repeats.
- The answer is one of four outcomes: invalid input, a limit exceeded, a temporary failure, or a contract mismatch.
- The list of error categories is complete and fixed. An error carries the file and the line, but never rule text or rule data.
- It counts rules against the limit in the request: each `SecRule` including chain links, each `SecAction` and each `SecMarker`, with a file counted once for each time it is included. It stops compiling when the count is over the limit.
- The coraza-rs release builds the program together with the module. The release manifest, `plugin.manifest.yaml`, records the program file and its checksum, the versions of the plugin configuration that the module reads, and the version of the program's contract.

The program can be called in two ways:

| Way | How | For |
| :-- | :-- | :-- |
| One call | Settings as JSON and rules on standard input, result on standard output | Envoy without a control plane, and CI |
| Service | Listens on a Unix socket | A control plane, such as CKO |

### Setting names

The settings in the plugin configuration use the same words as the `Engine` fields, in snake case, such as `request_body.limit_bytes`. The fields are listed in the [CKO document](../005-engine-waf-settings.md#engine-fields).

To consider:

- A machine-readable list of the settings, exported from the Rust code, to check the CRD and the docs against it.
