# Engine WAF settings

**Status:** Draft. What is agreed. How is agreed, with open points at the end.

This is the CKO side of [Host configuration and rules](004-host-configuration-and-rules.md). That document has the why, the who, and the [list of all directives](004-host-configuration-and-rules.md#appendix-all-directives). The coraza-rs side is in [coraza-rs/001-host-configuration.md](coraza-rs/001-host-configuration.md).

## What

The `Engine` API gets these settings:

| Group | What it controls |
| :-- | :-- |
| Engine mode | Block, only detect, or off |
| Request body | Inspect or not, maximum size, what to do over the limit, maximum JSON depth |
| Response body | Inspect or not, maximum size, maximum JSON depth, which content types to inspect |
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
    mode: Enforce                 # Enforce | DetectionOnly | Disabled
    requestBody:
      inspection: Enabled         # Enabled | Disabled
      limitBytes: 13107200        # 1 to 16777216
      overLimit: Reject           # Reject | ProcessPartial
      jsonDepthLimit: 1024
    responseBody:
      inspection: Enabled
      limitBytes: 524288          # 1 to 1048576
      jsonDepthLimit: 1024
      contentTypes: [text/plain, text/html, text/xml]   # add application/json to inspect JSON
    arguments:
      limit: 1000
    auditLog:
      mode: RelevantOnly          # All | RelevantOnly | None
    brokenRequests:
      action: Reject              # Reject | Allow
    overrides:
      # modes: [DetectionOnly]    # any of: Enforce, DetectionOnly, Disabled. Left out: none
      requestBody: Denied         # Denied | Allowed
      responseBody: Denied
      auditLog: Denied
    ruleRemoval:
      allow: None                 # None | ByID | All
      # ids: ["942100"]           # only with ByID
    # deniedOperators: [rx]       # left out: none
```

- **Every field is optional.** The CRD has no default values. The program that checks the rules resolves the defaults, so CKO keeps no copy of them.
- **CKO sends every setting.** It writes the full, resolved settings into the plugin configuration and into `status.acceptedConfiguration`. They are part of the configuration version and of every cache key. This way a restarted replica can rebuild what was accepted, and a change to settings alone reaches the gateway.
- **The status shows what was accepted.** The settings are under the existing `status.acceptedConfiguration`, including the defaults. The `Accepted` condition keeps its meaning: the target is valid. The result of the check is in `Ready`, with a reason. The status never says "enforced": CKO does not know whether every gateway pod loaded the configuration. See the open question at the end.
- **States are enums.** There are no boolean fields and no pointers.
- **Related settings are nested**, so a block can get more fields later. An empty block is refused.
- **Numbers have a minimum of 1 and a maximum.** The two body limits use the `envoy-coraza` ceilings as their maximum, so a value that is too high is refused when the object is applied.
- **Lists are sets** with a maximum size: `contentTypes`, `overrides.modes`, `ruleRemoval.ids` and `deniedOperators`. An empty list is refused. "None" is written by leaving the field out.
- **Unknown fields.** The "unknown key is an error" rule of coraza-rs is about the plugin configuration. At the Kubernetes API, the normal field validation applies.
- **Responses over the limit.** The first part is always inspected. There is no `overLimit` for responses, because the design does not yet say what a client gets when a response is refused after its headers were sent.
- **Audit `All`** means every request, unless a rule switches audit off for it. CRS needs that override.
- **An empty `RuleSet`** that is allowed means "no user rules". The `Engine` settings still apply, so a broken request is still refused. `mode: Disabled` is how to switch the WAF off.

Where each field goes:

| `Engine` field | Sent to the program | In the plugin configuration |
| :-- | :-- | :-- |
| `mode`, `requestBody`, `responseBody`, `arguments`, `auditLog`, `brokenRequests`, `overrides` | Yes | Yes |
| `ruleRemoval`, `deniedOperators` | No. CKO applies them to the list from the program | No |
- **`ruleRemoval.ids` holds strings.** Each one is a rule ID or a range, such as `"942100"` or `"942000-942999"`. The object is refused when `ids` is set without `allow: ByID`, or when `allow: ByID` has no `ids`.
- **One vocabulary.** The settings in the plugin configuration use the same words in snake case, such as `request_body.limit_bytes`.

### Checking rules with coraza-rs

- A small native program, built from coraza-rs, runs as a second container in the operator pod. CKO sends it rules and settings.
- The program uses the same policy compile code and build profile as `envoy-coraza`, ceilings included. The [coraza-rs document](coraza-rs/001-host-configuration.md#program-for-checking-rules) says how the two are kept the same.
- Rule text from tenants is compiled outside the operator process.
- Go Coraza is removed from CKO. CKO never reads SecLang itself.
- CKO talks to the program over a Unix socket, in a volume that the two containers share. There is no network port. CKO does not start the program itself, because that would compile tenant rules inside the operator's own container.
- CKO bundles the module, the program and the release manifest from one coraza-rs release, and checks at startup that they belong together. The manifest says which coraza-rs version a CKO release supports.

The program returns:

- **The settings in effect.** CKO copies them into the `Engine` status.
- **A list of what the rules use** that CKO cares about: rule removals and operators, each with file and line. The list holds what was written, before the compiler drops operations that match nothing, and each entry says where it came from: an embedded file or supplied text. CKO applies the administrator's limits to this list. Overrides are not in it, because the library decides them alone.
- **Errors with a fixed category.** The list of categories is complete and fixed. CKO maps the category to a status reason and does not read the message text. An error carries the file and the line, but never rule text or rule data, because errors reach the status and the logs.

Each object is checked in its own way:

| Object | Check |
| :-- | :-- |
| `RuleSource` | Syntax of its own text |
| `RuleSet` | Full compile with every override allowed, so only errors that no `Engine` could accept appear |
| `Engine` | Full compile with its real settings, plus the administrator's limits |

- CKO checks an `Engine` again when its settings change, even if the rules did not.
- Each check carries an identity of what was checked. CKO drops an answer when the objects changed in the meantime, so an old "ok" never approves a new edit.
- The program answers with one of four outcomes:

| Outcome | What CKO does |
| :-- | :-- |
| Invalid input | Reports it and waits for a change |
| A limit exceeded | Reports the limit and waits for a change |
| A temporary failure, or the program is down | Retries with backoff |
| A contract mismatch | Stops accepting and reports an install error |

- What happens to the configuration CKO already accepted:

| Event | The accepted configuration |
| :-- | :-- |
| The program is down | Kept |
| New rules are invalid | Kept |
| The administrator tightens settings, and the accepted rules are now refused | Withdrawn |
| The `RuleSet` is deleted or replaced | Withdrawn, as today |

"Withdrawn" means CKO stops sending it to new pods, which then follow their bootstrap policy. Pods that already have it keep it.

- When CKO cannot reach the program, it accepts nothing new and the status gives the reason. As in design 002, a gateway pod that already has a configuration keeps it, and a new pod follows its bootstrap policy. CKO stores no old payloads.
- On a first deploy with the program down, the `Engine` is not ready. It behaves as when its `RuleSet` is not ready. When the filter is attached to a gateway is part of design 002 and is not changed here.
- An answer that the program cannot complete, or that CKO cannot fully read, is a refusal.

The program is strict and sandboxed. A crafted rule or setting must not be able to abuse it. This is the minimum, and tests must prove it:

- No Kubernetes credentials. The token is mounted only in the manager container.
- It does not run as root, and its file system is read-only.
- It reads no files while it compiles. Rule data comes in the request and stays in memory, as in `envoy-coraza`.
- It is built without network code, and a test proves it. Containers in one pod share the network, so we do not promise isolation from outside.
- Limits on CPU, memory, request size, parallel requests and time.
- It has the same rule limits as `envoy-coraza`.

- CKO writes the newest version of the plugin configuration that the driver reads.

### Other checks CKO has today

| Check today | What it does | After this design |
| :-- | :-- | :-- |
| Go Coraza compile | Compiles the rules, with stand-ins for embedded CRS files | The program |
| Gateway parity and directive syntax | Refuses text that Go Coraza and `envoy-coraza` read differently | Removed. One engine reads the text on both sides |
| `Include` forms | Refuses targets the module cannot resolve | The program |
| `@pmFromFile` data | Every file must exist in `RuleData` | The program. A missing file is an error |
| Rule count | Counts rules against `maxRules` | The program counts in the same way as today, and stops compiling when over the limit. CKO passes the limit |
| Rule policy | Denied operators, directives and body limits | Denied operators use the list from the program. The rest is gone |
| Patch-only sources | Skips sources that only update or remove rules | Removed. A `RuleSource` is checked for syntax only |
| `rule-validation: "false"` annotation | Skips the check of one `RuleSource` | Removed, for the same reason |
| Unsupported rule IDs, and its skip annotation | A fixed list of CRS rule IDs | Not part of this design. It reads rule text in Go, so it needs its own decision |

### CRS generator and conformance tests

These are part of this design, because today the generator writes rules that the engine will refuse:

- `kubectl coraza generate coreruleset` writes no setting directives and no base rules.
- The default CRS version is 4.31.
- The conformance tests set what they need in their own `Engine`, such as JSON response inspection, and no longer use the skip-validation annotation.

### Unsupported operators

coraza-rs does not have `inspectFile`, `rbl` and `validateSchema`, so the program refuses them as unknown operators. The Go Coraza build tag and the refusing factories go away. One test checks that the program refuses all three. `AGENTS.md` changes in the same PR, so the protection is never missing.

### Rule removal

| Form | Counts as removal |
| :-- | :-- |
| `SecRuleRemoveById`, `SecRuleRemoveByTag`, `SecRuleRemoveByMsg` | Yes |
| `ctl:ruleRemoveBy...`, `ctl:ruleRemoveTargetBy...` | Yes |
| `SecRuleUpdateTargetBy...` that excludes a target, such as `!ARGS:x` | Yes |
| `SecRuleUpdateTargetBy...` that only adds targets | No |
| `SecRuleUpdateActionById` | Yes. It can turn a `deny` into a `pass` |

- With `allow: ByID`, every ID or range written in the rule must be inside `ids`, whether or not those rules exist. Forms by tag or by message need `allow: All`, because CKO cannot know which rules they match.
- Rules from a CRS embedded in the module are exempt. The program marks where each entry of its list came from, so CKO knows which ones they are. Supplied text that removes an embedded rule is still checked.
- A CRS loaded as generated `RuleSource` objects is checked like any other rule text. This is the usual way today, because the released module does not embed CRS. CRS 4.31 removes some of its own rules, and some of those removals use tags, so its users set `allow: All`.

To decide:

- The maximum of `jsonDepthLimit` and `arguments.limit`, and the maximum size of each list. The first two should come from measuring the WASM module.
- How much memory a gateway needs with many requests at once. The ceilings are for one request.

Open question, not for the first version:

- **Keeping the driver and CKO in step across versions.** Upgrades must be progressive and never breaking: the control plane supports older drivers, a driver works with a newer control plane, and a newer driver works with an older control plane and uses safe defaults. Users can also set their own driver and URL, so the driver in a gateway may not match what CKO expects. CKO must learn which versions of the plugin configuration a custom driver reads, and a custom module that embeds CRS needs a program with the same CRS. The driver, or ECDS, may need to tell CKO what it accepted, so the status can show it. This needs care, because a gateway can have more than one pod.
