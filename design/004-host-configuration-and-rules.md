# Host configuration and rules

**Status:** Draft. What, Why and Who are agreed. How is not discussed yet.

This design covers coraza-rs and coraza-kubernetes-operator (CKO). It will be split into one document for each. Both changes ship together.

## What

Today, rule files hold two different things: rules, and settings for the WAF itself. We separate them.

- **Rules** say what to look for and what to do on a match. They stay in rule files.
- **WAF settings** say how the WAF runs, for example the engine mode or the maximum body size. They move to the `Engine` API.

### coraza-rs

- The engine runs SecLang rules and the OWASP Core Rule Set (CRS). It does not have to be a full Coraza reimplementation.
- Rule files accept only the 13 rule directives. Any other directive, such as `SecRuleEngine`, is a load error. There is no legacy mode.
- The WAF settings come from the Envoy plugin configuration.
- Choosing the JSON or XML parser, and refusing broken requests, become part of the engine. Today this needs eight rules from the recommended configuration file. Broken requests are: a body that cannot be parsed, bad multipart, too many arguments, and a bad URI.
- The engine does no I/O to deliver data. It builds the audit entry, and the connector decides where it goes. `envoy-coraza` is not the only connector: Praxis and an Envoy dynamic module may also use the library.
- CRS 4.31 must work. The FTW and e2e tests must pass, or we explain why a test does not.
- Go Coraza stays a reference for how rules behave, but not for settings or defaults.

### coraza-kubernetes-operator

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

### Where each check runs

| Where | What it checks | Examples |
| :-- | :-- | :-- |
| Engine (`envoy-coraza`) | Anything that changes how a request is handled | WAF settings, and refusing rules that override the engine mode, body or audit settings |
| CKO API only | What rule text may contain | Denied operators, rule removal |

CKO also runs the engine checks when it can, so users see the problem early. The engine makes the final decision on its own checks.

This keeps rule parsing in the engine small. The cost is that Envoy without CKO does not get the API-only checks.

### Out of scope

- Upgrade, migration and compatibility with current installations. The project is alpha.
- Other rule languages, such as F5 or AWS.
- Settings that the Envoy filter cannot use, such as upload and data directories.
- Debug log settings. They can be added later if someone needs them.

### Separate plan

A modernization plan for coraza-rs will be a separate document in the coraza-rs repo. It can ship after this design. It covers:

- Removing code that does I/O from the engine. Candidates are the audit log writers (file, syslog, HTTPS), the debug log file, upload storage, `@inspectFile`, `@rbl` and `SecRemoteRules`. Each one gets its own decision.
- How a connector gets the log of a request from the engine.
- Which fields an audit entry has, and its format. This replaces the ModSecurity audit log parts. Until then, the connector uses a fixed default.

### Future scope

- WAF settings for a smaller part of the traffic, such as per host or per route. The [application team](#application-team-future) will need this.

## Why

### Where we are today

coraza-rs follows Coraza, the modern implementation of ModSecurity. We keep that approach, including how connectors work. What we leave behind is the old way of configuring everything in one place, as it was done on Apache servers. We want rules and settings to be separate.

coraza-rs reads 70 directives today. Most of the names come from ModSecurity. Coraza kept some of them only so that old configurations still load. They fall into four groups:

| Group | Count | Examples | After this design |
| :-- | :-- | :-- | :-- |
| Rules | 13 | `SecRule`, `SecAction`, `SecMarker`, `SecRuleRemoveById`, `Include` | Stay in rule files |
| WAF settings | 34 | `SecRuleEngine`, `SecRequestBodyLimit`, `SecAuditEngine` | Load error. The ones we need move to the `Engine` |
| Rule loading | 4 | `SecIgnoreRuleCompilationErrors`, `SecRemoteRules`, `SecRxPreFilter` | Load error |
| Accepted, but do nothing | 19 | `SecRuleScript`, `SecHashEngine`, `SecCookieFormat` | Load error |

The full list is in the [appendix](#appendix-all-directives).

CRS 4.31 already works this way. It uses only six directives, all from the first group:

| Directive | Uses in CRS 4.31 |
| :-- | :-- |
| `SecRule` | 706 |
| `SecRuleUpdateTargetById` | 55 |
| `SecMarker` | 31 |
| `SecAction` | 8 |
| `SecDefaultAction` | 5 |
| `SecComponentSignature` | 1 |

### Why this is confusing

This is part of the `RuleSource` that CKO users copy today ([full file](../docs/assets/samples/recommended-base-rules.yaml)). Settings and rules are mixed:

```
SecRuleEngine On
SecRxPreFilter Off
SecRequestBodyAccess On
SecRule REQUEST_HEADERS:Content-Type "^(?:application(?:/soap\+|/)|text/)xml" \
     "id:'200000',phase:1,t:none,t:lowercase,pass,nolog,ctl:requestBodyProcessor=XML"
SecRule REQUEST_HEADERS:Content-Type "^application/json" \
     "id:'200001',phase:1,t:none,t:lowercase,pass,nolog,ctl:requestBodyProcessor=JSON"
SecRule REQUEST_HEADERS:Content-Type "^application/[a-z0-9.-]+[+]json" \
     "id:'200006',phase:1,t:none,t:lowercase,pass,nolog,ctl:requestBodyProcessor=JSON"
SecRule URI_PARSE_ERROR "@eq 1" \
    "id:'200009',phase:1,t:none,log,deny,status:400,msg:'URI failed to parse.'"
```

- **A setting looks like a rule, but is not.** A rule looks at one request. `SecRuleEngine On` changes the whole WAF. If two files set it, the last one wins, so the order of the files can turn blocking off.
- **The same setting can change in two ways.** `SecRuleEngine` sets the mode for all requests. `ctl:ruleEngine`, inside a rule, changes it for one request.
- **Many names do nothing.** In coraza-rs, 27 of the 70 names have no effect, and the user is not told: the 19 in the last group, six WAF settings such as `SecDataDir`, and two rule loading directives. The [appendix](#appendix-all-directives) shows which ones, and where Go Coraza is different.
- **Some settings do not fit Envoy.** `SecUploadDir` works in Go Coraza and coraza-rs when there is a file system. The Envoy filter does not have one, so it refuses this setting.

### What we want to fix

1. **Rules can undo what the administrator set.** A setting in a rule file replaces the one set by the administrator. A rule can also change the engine mode for a request.
2. **Safety depends on text that users must copy.** The recommended settings and the eight rules above are in a file that each user copies and keeps up to date. Without it, rules do not see JSON, XML or response bodies, and a request body that cannot be parsed is not refused.
3. **One file mixes the work of two people.** The person who writes rules can also change the WAF settings, so access cannot be split.
4. **A smaller engine is easier to maintain.** It only has to support CRS and SecLang rules.

## Who

### WAF/Gateway administrator

Owns the `Engine`. Sets how the WAF runs, chooses which `RuleSet` it uses, and decides what rules may override or remove.

In Envoy without CKO, this is the person who writes the plugin configuration.

### Rule manager

Owns `RuleSet`, `RuleSource` and `RuleData`. Writes the default rules, and chooses which rules are in a `RuleSet` and in which order.

The administrator and the rule manager are usually the same person, but do not have to be.

### Application team (future)

Nice to have, not part of this design. This team would adjust the WAF for its own hosts. It could only affect its own hosts, and never do more than the `Engine` allows.

### Who can change the WAF behavior

Only the administrator, in the `Engine`.

A rule can change some settings for one request. This is refused by default. The administrator can allow each one:

- Switching to detection only.
- Switching the engine off. This is a separate permission from detection only.
- Changing the body or audit settings.

The overrides that CRS 4.31 needs always work.

These permissions apply to all rules of the `Engine`, not to one user or team.

### Who can create default rules

The rule manager. Default rules are the ones that apply to all traffic of an `Engine`, such as CRS and the company's own rules. The operator does not add hidden rules.

CRS settings, such as the anomaly threshold and the sampling percentage, also belong to the rule manager. They can weaken the WAF: with a very high threshold, CRS never blocks.

### Who can bypass rules

The administrator decides which rules may be removed by other rules:

- None. This is the default.
- Some, listed by rule ID.
- All, for an administrator who trusts the rule manager.

Telling a rule to skip one field, such as `ARGS:password`, also counts as removal. This is the usual fix for a false positive, so by default the administrator must allow it first.

- **CRS can always remove its own rules.** CRS 4.31 needs this. We will revisit it, because we have not decided how to recognize these rules.
- **Leaving a rule out is allowed.** The rule manager can leave a `RuleSource` out of the `RuleSet`. The administrator chooses the `RuleSet`, so they trust what is in it.

### What happens when a rule is not allowed

The whole configuration is rejected for that `Engine`, and the reason is in the `Engine` status. The `RuleSet` stays valid, because another `Engine` may allow the rule. The rule manager needs read access to the `Engine` to see the reason.

## How

Not discussed yet. These documents have ideas for it. If they disagree with this document, this document wins.

- [draft-host-rules.md](draft-host-rules.md)
- [draft-host-rules-research.md](draft-host-rules-research.md)

To decide:

- How to recognize the rules that CRS removes by itself.
- The exact fields and default values.
- What happens to each of the 57 directives that leave rule files: which `Engine` field replaces it, or that nothing does.
- How CKO runs coraza-rs to check rules. One idea is a webhook, for example as a sidecar.
- How CKO keeps refusing operators that `envoy-coraza` does not support, once it no longer uses Go Coraza.
- How to split this design into two documents.

## Appendix: all directives

Read from coraza-rs `ea7de12` (2026-12-16) and Go Coraza `4cc95a33` (2026-11-27).

### Rules (13)

`Include`, `SecRule`, `SecAction`, `SecMarker`, `SecDefaultAction`, `SecDataset`, `SecComponentSignature`, `SecRuleRemoveById`, `SecRuleRemoveByMsg`, `SecRuleRemoveByTag`, `SecRuleUpdateActionById`, `SecRuleUpdateTargetById`, `SecRuleUpdateTargetByTag`

### WAF settings (34)

"Not used" means the setting is accepted but has no effect, in both Go Coraza and coraza-rs.

| Area | Directives |
| :-- | :-- |
| Engine | `SecRuleEngine` |
| Request body | `SecRequestBodyAccess`, `SecRequestBodyLimit`, `SecRequestBodyLimitAction`, `SecRequestBodyJsonDepthLimit`, `SecRequestBodyInMemoryLimit`, `SecRequestBodyNoFilesLimit` (not used) |
| Response body | `SecResponseBodyAccess`, `SecResponseBodyLimit`, `SecResponseBodyLimitAction`, `SecResponseBodyJsonDepthLimit`, `SecResponseBodyMimeType`, `SecResponseBodyMimeTypesClear` |
| Arguments | `SecArgumentsLimit` |
| Audit log | `SecAuditEngine`, `SecAuditLog`, `SecAuditLogFormat`, `SecAuditLogParts`, `SecAuditLogType`, `SecAuditLogRelevantStatus`, `SecAuditLogDirMode`, `SecAuditLogFileMode`, `SecAuditLogStorageDir` |
| Debug log | `SecDebugLog`, `SecDebugLogLevel` |
| Uploads | `SecUploadDir`, `SecUploadFileLimit`, `SecUploadFileMode`, `SecUploadKeepFiles` |
| Storage and names | `SecDataDir` (not used), `SecCollectionTimeout` (not used), `SecWebAppId` (not used), `SecSensorId` (not used), `SecServerSignature` (not used) |

### Rule loading (4)

| Directive | Go Coraza | coraza-rs |
| :-- | :-- | :-- |
| `SecIgnoreRuleCompilationErrors` | Skips rules that do not compile | Same |
| `SecRxPreFilter` | Experimental, off by default. When on, `@rx` can skip a regex that cannot match. It only makes rules faster | No effect. The regex library already does this |
| `SecRemoteRules` | Always an error: not implemented | Always an error: not supported |
| `SecRemoteRulesFailAction` | No effect, because `SecRemoteRules` does not work | Same |

### Accepted, but do nothing (19)

The same in Go Coraza and coraza-rs.

`SecArgumentSeparator`, `SecConnEngine`, `SecConnReadStateLimit`, `SecConnWriteStateLimit`, `SecCookieFormat`, `SecGsbLookupDb`, `SecHashEngine`, `SecHashKey`, `SecHashMethodPm`, `SecHashMethodRx`, `SecHashParam`, `SecHttpBlKey`, `SecPcreMatchLimit`, `SecPcreMatchLimitRecursion`, `SecRulePerfTime`, `SecRuleScript`, `SecRuleUpdateTargetByMsg`, `SecTmpDir`, `SecUnicodeMap`
