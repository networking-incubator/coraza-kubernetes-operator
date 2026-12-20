# Engine WAF settings

**Status:** Draft. What is agreed. How is agreed, with open points at the end.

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

### `Engine` fields

All settings go in one block, `spec.settings`. The values shown are the defaults of coraza-rs.

```yaml
spec:
  settings:
    mode: On                      # On | DetectionOnly | Off
    requestBody:
      inspection: Enabled         # Enabled | Disabled
      limitBytes: 13107200        # 1 to 16777216
      overLimit: Reject           # Reject | ProcessPartial
      jsonDepthLimit: 1024
    responseBody:
      inspection: Enabled
      limitBytes: 524288          # 1 to 1048576
      overLimit: ProcessPartial
      jsonDepthLimit: 1024
      contentTypes: [text/plain, text/html, text/xml]
    arguments:
      limit: 1000
    auditLog:
      mode: RelevantOnly          # All | RelevantOnly | None
    brokenRequests:
      action: Reject              # Reject | Allow
    overrides:
      modes: []                   # any of: DetectionOnly, Off
      requestBody: Denied         # Denied | Allowed
      responseBody: Denied
      auditLog: Denied
    ruleRemoval:
      allow: None                 # None | ByID | All
      ids: []                     # only with ByID
    deniedOperators: []
```

- **Every field is optional.** The CRD has no default values. A field that is left out is not sent, and coraza-rs applies its default.
- **The status shows what is enforced.** The `Engine` status lists the settings in effect, including the defaults. The program that checks the rules returns them, so CKO keeps no copy of the defaults. With a custom driver, the gateway may enforce something else: see the open question at the end.
- **States are enums.** There are no boolean fields and no pointers.
- **Related settings are nested**, so a block can get more fields later. An empty block is refused.
- **Numbers have a minimum of 1 and a maximum.** The two body limits use the `envoy-coraza` ceilings as their maximum, so a value that is too high is refused when the object is applied.
- **Lists are sets** with a maximum size: `contentTypes`, `overrides.modes`, `ruleRemoval.ids` and `deniedOperators`.
- **`ruleRemoval.ids` holds strings.** Each one is a rule ID or a range, such as `"942100"` or `"942000-942999"`. The object is refused when `ids` is set without `allow: ByID`, or when `allow: ByID` has no `ids`.
- **One vocabulary.** The settings in the plugin configuration use the same words in snake case, such as `request_body.limit_bytes`.

### Checking rules with coraza-rs

- A small native program, built from coraza-rs, runs as a second container in the operator pod. CKO sends it rules and settings, and gets back "ok" or the error.
- The program uses the same policy compile code as `envoy-coraza`, ceilings included. Both give the same answer.
- Rule text from tenants is compiled outside the operator process.
- Go Coraza is removed from CKO.
- With its "ok", the program returns the settings in effect. CKO copies them into the `Engine` status.
- CKO talks to the program over a Unix socket, in a volume that the two containers share. There is no network port.
- When CKO cannot reach the program, it accepts nothing new. The last accepted configuration keeps running, and the status gives the reason.

The program is strict and sandboxed. A crafted rule or setting must not be able to abuse it:

- It reads no files. Rule data comes in the request and stays in memory, as in `envoy-coraza`.
- It opens no connections.
- It has the same rule limits as `envoy-coraza`, because it uses the same compile code.

### Unsupported operators

coraza-rs does not have `inspectFile`, `rbl` and `validateSchema`, so the program refuses them as unknown operators. The Go Coraza build tag and the refusing factories go away. One test checks that the program refuses all three. `AGENTS.md` changes in the same PR, so the protection is never missing.

### Rule removal

- The check covers `SecRuleRemoveBy...`, `SecRuleUpdateTargetBy...` and `ctl:ruleRemove...`.
- With `allow: ByID`, only forms that name rule IDs from `ids` pass. Forms by tag or by message need `allow: All`, because CKO cannot know which rules they match.
- CKO checks only the rule text it holds. The CRS embedded in the module is not checked, because CKO never sees its text. So nothing has to be recognized.
- A CRS loaded as generated `RuleSource` objects is checked like any other rule text. Its own removals use tags, so its users set `allow: All` or use the embedded CRS.

To decide:

- The exact sandbox of the program: file system, network, memory, CPU and time limits.
- The maximum of `jsonDepthLimit` and `arguments.limit`, and the maximum list sizes.

Open question, not for the first version:

- **Keeping the driver and CKO in step across versions.** Users can set their own driver and URL, so the driver in a gateway may not match what CKO expects. The driver, or ECDS, may need to tell CKO what it accepted, so the status can show it. This needs care, because a gateway can have more than one pod.
