# coraza-rs as a filtering engine: scope, I/O and audit log

**Status:** Draft. Some points still need a decision, see [Open questions](#open-questions).

This is the separate plan that [Host configuration and rules](https://github.com/networking-incubator/coraza-kubernetes-operator/pull/710) announces. That design is still in review in pull request 710. Here, "004" is its main document and "001" is its coraza-rs side.

Code facts were read at coraza-rs `83ed3d8` (2026-12-21), Go Coraza `4cc95a33`, and `0e5945b` for the Envoy dynamic module ([coraza-rs #145](https://github.com/networking-incubator/coraza-rs/pull/145)). CRS means version 4.31.0. "Not used by CRS" covers its rule files, not third-party plugins or the rules of a user.

## What

- coraza-rs is a filtering engine. It gets a request, a response and rules, and returns a decision and a log entry.
- The engine does not open files, use the network, start programs or read the process environment. It only reads the clock.
- The connector supplies the rule files, gets the log of a request as data, and decides where the log goes.
- The audit entry has named fields and one JSON format. They replace the ModSecurity audit log parts (`SecAuditLogParts ABIJ...`).
- A rule that uses something the engine cannot do fails to load. It is never accepted and then ignored. `initcol` is the one exception.
- Users can see on one page what Coraza supports, what coraza-rs supports, and that the difference is intentional.

### Out of scope

- How each connector stores or sends the log.
- Settings and `WafConfig` as a whole. See 001. This design only removes fields that have no effect or that served a removed feature.
- Migration. The project is alpha, so nothing is kept for compatibility.

## Why

- **The connector knows better.** Envoy, a native proxy and a test runner each have their own way to write logs. Four writers inside the engine cannot match all of them.
- **I/O in the request path is a risk.** A slow disk, DNS server or log collector can hold a request thread. A started program is one more thing to limit and to secure.
- **Less to secure.** Code that handles files, sockets, threads and timeouts, or that runs host callbacks during a request, needs its own limits and its own review.
- **No false safety.** Today `@geoLookup` always matches, and `exec` never runs anything. A user who writes such a rule thinks it works.
- **Most of it is not used.** The WASM filter and the dynamic module both refuse file audit logs, kept uploads and spilled bodies. CRS uses none of the removed operators.
- **Less to test.** Each option that changes how rules run doubles the cases to test.

## Coraza and coraza-rs compared

This table is the base for the [user documentation page](#user-documentation-page). The coraza-rs column shows the state after this design.

"Accepted, no effect" means that the rule loads but the feature does not do its job.

| Feature | Coraza | coraza-rs | Why, or what to use instead |
| :-- | :-- | :-- | :-- |
| **Filtering** | | | |
| Pattern, text, number and IP operators | Yes | Yes | |
| `@detectSQLi`, `@detectXSS` | Yes | Yes | |
| `@pmFromFile`, `@ipMatchFromFile`, `Include` | Yes, read from disk | Yes, read from memory | The connector supplies the files |
| Bodies: form, multipart, JSON, XML | Yes | Yes | |
| Anomaly scoring with `setvar:tx.*` | Yes | Yes | |
| `ctl` to remove or change rules | Yes | Yes | The settings that `ctl` accepts are in 001 |
| `t:sha1` | Yes | Yes | CRS uses it |
| `t:md5` | Yes | No | Not used by CRS |
| `@validateSchema` | Yes | No | Large dependency, opens files. To reconsider |
| `@restpath`, `ARGS_PATH` | Yes | No | Not used by CRS. Use `@rx` on `REQUEST_FILENAME` |
| `@validateNid` | Yes | No | Covers only two countries. Use `@rx`, without the check digit |
| **I/O** | | | |
| Audit log to a file, syslog or HTTPS | Yes | No | The connector delivers the log |
| Debug log to a file | Yes | No | The connector passes a logger |
| Uploaded files saved to disk, `FILES_TMPNAMES` | Yes | No | Rules still see file names and sizes |
| `@inspectFile` | Yes | No | The engine starts no programs |
| `@rbl` | Yes | No | No network calls while rules run |
| Large bodies written to disk | Yes | No | Bodies stay in memory, up to the limit |
| `SecRemoteRules` | No | No | A control plane delivers the rules |
| `setenv`, `ENV` | Yes, changes the process environment | No | Use `setvar:tx.*` |
| Time zone of `TIME*` variables | Local | UTC | Same result on every host |
| **Accepted by Coraza without doing the job** | | | |
| `exec` | Accepted, no effect | No | The engine starts no programs |
| `@geoLookup` | Accepted, always matches | No | The proxy adds the country as a header |
| `initcol` | Accepted, no effect | Accepted, no effect, with a warning | CRS has a rule with it |
| `expirevar` | Accepted, no effect | No | Needs storage across requests |
| `DURATION`, `FULL_REQUEST_LENGTH`, `RESPONSE_XML` | Accepted, no effect | No | Never have a real value |
| **Extending the engine** | | | |
| Custom operators, actions, transformations, body parsers | Yes | No | Host code must not run inside rule evaluation |
| Custom audit writers and formatters | Yes | No | The connector has the log entry |
| HTTP server middleware | Yes | No | That is the job of a connector |
| Choice of when a rule runs (multiphase) | Build option | Always on | See [One way to run rules](#one-way-to-run-rules) |
| Case-sensitive argument names | Build option | No | No option. Names always ignore case, the default in Coraza 3.9.0. See [Argument names ignore case](#argument-names-ignore-case) |

## How

### Features that do I/O

| Feature | Decision | What to use instead |
| :-- | :-- | :-- |
| Audit writers: serial, concurrent, syslog, HTTPS | Removed, with the `https-audit` feature | The connector delivers the entry |
| Custom audit writers and formatters | Removed | The connector has the entry, so it can format and send it |
| Debug log file, stdout and stderr | Removed | The connector passes its own debug logger |
| Uploaded files saved to disk | Removed | None. Names and sizes stay available to rules |
| `@inspectFile` | Removed, with the `inspect-file` feature | None. Virus scanning is not a goal |
| `@rbl` | Removed, with the `rbl` feature | The connector can do the lookup before it calls the engine |
| Large bodies written to a temp file | Removed | Bodies stay in memory, up to the body limit |
| `SecRemoteRules` | Not supported, as today | A control plane delivers the rules |

There is no optional crate for the removed features. The settings that only served them leave `WafConfig` too.

### Body spilling: removed, to reconsider

> **To reconsider.** We remove this now because it cannot help with the current API. It may be worth a new look if the engine accepts a body in pieces.

- The connector already holds the whole body in memory, and gives it to the engine as one block. The dynamic module works this way too.
- With spilling, the engine writes its copy to disk and reads it back in full before it parses it. That adds work and does not lower the peak memory while parsing.
- Disk access would also block the proxy thread.
- The only gain is less memory while the request waits for the upstream response. After parsing, only the audit entry reads the engine's copy, and the entry no longer has bodies. So the engine can drop that copy, with no disk.

### Rules that need files on disk

- `@inspectFile` and `@rbl` are load errors.
- A rule that uses `FILES_TMPNAMES` is a load error. Without files on disk the variable is always empty, so the rule would never match and nobody would notice.
- `FILES`, `FILES_NAMES`, `FILES_SIZES` and `FILES_COMBINED_SIZE` keep working.

### Rule files come from memory

The engine stops opening rule files. The connector reads them and passes them with `RuleData`, as both Envoy connectors do today.

- `FileSystem` and `RuleData::as_file_system` are removed. `Memory` and `RuleData` stay.
- `Include`, `@pmFromFile` and `@ipMatchFromFile` keep working. They look up names in `Memory`.
- A native connector reads its files before it creates the parser. The FTW server and the tests do the same with a small helper outside the engine.

**It is safer.** `FileSystem` opens any path that a rule names, including `/etc/...` and `..`. `Memory` refuses both. It also limits an include to 1024 files, and `FileSystem` has no limit.

**It does not cost speed.** Files are read only when rules load, never during a request. This is CRS 4.31 in a native build, on a busy development machine:

| Step | From disk | From memory |
| :-- | :-- | :-- |
| Load all rules, median of 7 | 269 ms | 274 ms, plus 1 ms to read the files |

Request times showed no steady difference. The cost is memory while loading: the source text of CRS is about 1 MB.

### Other features that go away

| Removed | Notes |
| :-- | :-- |
| `@validateSchema` and the `jsonschema` dependency | [coraza-rs #281](https://github.com/networking-incubator/coraza-rs/issues/281) decides if it comes back |
| Time zone code | `TIME*` variables use UTC. A rule about office hours must be written in UTC |
| `register_operator`, `register_transformation`, `register_action`, `register_body_processor` | Only tests use them |
| `@restPath`, `ARGS_PATH` and `add_path_argument` | |
| `@validateNid`, `t:md5` | |
| `case_sensitive_args_keys` | |
| `WafConfig` fields `web_app_id`, `sensor_id`, `server_signature`, `collection_timeout`, `data_dir`, `request_body_no_files_limit`, `upload_file_mode` | They have no effect on filtering. 001 must not list them |

### Features that load but do nothing

These become load errors. CRS uses none of them. The last column says what a user really loses.

| Feature | What it is for | Why it does nothing today | What a user loses |
| :-- | :-- | :-- | :-- |
| `@geoLookup` | Find the country of an IP | No database. It always matches, so a `deny` rule with it blocks everybody | Nothing. A proxy can add the country as a header |
| `exec` | Run a script when a rule matches | Never written, in Go too | Nothing. It is also what this design forbids |
| `expirevar` | Forget a stored value after some time | Only useful with storage across requests | Nothing |
| `setenv`, `ENV` | Give a value to the web server, mainly Apache | coraza-rs keeps the value only inside the transaction | A second name for `TX`. Use `setvar:tx.*` |
| `RESPONSE_XML` | Look inside an XML response | Never filled, in Go too | Nothing. `RESPONSE_BODY` still works |
| `DURATION` | Time since the request started | Always `0` | Nothing. A proxy measures this |
| `FULL_REQUEST_LENGTH` | Size of the whole request | Always `0` | Nothing. `REQUEST_BODY_LENGTH` still works |

### `initcol` still loads

`initcol` opens a store that lives across requests, for example one counter per client IP. Rules use it for rate limits and for blocking repeat offenders.

- **We do not implement it.** The store would have to be shared by all workers and all gateway replicas. Without that, each one counts alone and the limit is wrong. A shared store means network I/O during a request. Rate limits belong in the proxy.
- **It still loads, with a warning.** One CRS rule contains it. That rule runs only when `tx.enable_default_collections` is set, and CRS leaves it off. The CRS rules do not read the stored values.
- **Plugins that count requests do not work.** The user page must say this. The CRS setup file names the DoS protection plugin as an example.

### How a connector gets the log

`finish()` ends the transaction and returns the entry:

```rust
pub fn finish(&mut self) -> Option<AuditLog>
```

- It returns the entry when the request must be logged, and nothing otherwise.
- It works from any phase: a request blocked early, a client that went away, or a stop by the engine itself. It runs the logging phase first, so rules of phase 5 still count.
- It does not return an error, because no step in it does I/O.
- A second call returns nothing.

`audit_log()` stays. A connector can build an entry at any moment before `finish()`, even for a request that would not be logged.

The log is not part of `Interruption`. A request can be logged without being blocked, for example in "only detect" mode, and then there is no interruption.

These go away: `on_audit_log`, `finalization_error()`, `process_logging()`, `Waf::activate()`, `Waf::activation_error()` and `Waf::debug_log_error()`.

### What a connector must do

- Call `finish()` once for every transaction, also when the client goes away or the connector itself fails the request.
- Deliver the entry that it returns.

A transaction that is dropped without `finish()` loses its log entry. Today the callback still delivers it, so each connector needs a test for this.

### Matching-rule log

`on_error_log` goes away. The connector reads the same data from the transaction:

- `matched_rules()` returns the rules that matched. Each one says if it has the `log` action.
- `engine_events()` returns the stops made by the engine itself, such as a body over the limit.
- `MatchedRule::error_log()` stays, to build the text line.

The lines appear when the connector reads them, not at the moment of the match. A crash in the middle of a request loses them.

### Which requests are logged

The audit log mode has three values: all requests, only the relevant ones (the default), or none.

A request is relevant when a rule with the `auditlog` action matched, or when the engine stopped it. There is no status pattern any more.

The pattern in 001 looked only at the response status. It logged every plain 404 from the upstream, and missed a rule that matched on a 200 response. The cost of this change is more entries for matches with a low score that do not block.

### Audit entry fields

The names are a proposal.

| Group | Fields |
| :-- | :-- |
| Request, always | `id`, `time`, `client` and `server` (address and port), `method`, `uri`, `protocol` |
| Response, always | `status` |
| Decision, always | `engine_mode`, `outcome`, and when a rule or the engine decided: `rule_id`, `action`, `status`, `phase` |
| Inspection, always | `request_body_truncated`, `response_body_truncated` |
| Each matched rule, always | `id`, `message`, `log_data`, `severity`, `tags`, `phase`, `file`, `line` |
| Only when the connector asks | Request headers, response headers, names and sizes of uploaded files |
| Never | Request body, response body, the list of all arguments, the text of the rule |

`outcome` has one of these values:

| Value | Meaning |
| :-- | :-- |
| `blocked` | The engine stopped the request or the response |
| `would_block` | "Only detect" mode, and the request would have been stopped |
| `passed` | Neither |

### Headers: no masking yet

> **Warning.** There is no way to mask values in this version. A connector that asks for headers gets them as they were sent, including `Authorization`, `Cookie` and `Set-Cookie`. The user documentation must say this next to the option.

- Headers are off unless the connector asks for them.
- Leaving headers out does not remove every secret. The URI can hold one in its query, and the log data of a rule can hold the text that matched, including text from a header.

How to mask is an [open question](#masking-headers-log-data-and-the-uri).

### JSON format

- The engine can write the entry as JSON. It is a new format with snake case names and a version number. It is not the JSON of Go Coraza, so tools that read that format will not read this one.
- `Native`, `JSON`, `JSONLegacy` and `OCSF` are removed. A connector that needs another format builds it from the entry.
- The connector gives a maximum size. The result is always one valid JSON document on one line. When something was cut, it has `"truncated": true`.
- When it does not fit, the matched rules are kept longer than the request data, and the rule that blocked is kept longest. This is how the size limit works today.

### Debug log

- The connector passes a debug logger, or there is no debug log.
- The debug level stays a setting of `WafConfig`.

### One way to run rules

Today `multiphase_evaluation` selects one of two ways to run rules:

- **As written:** a rule runs in the phase that its author chose. This is the default in Go Coraza.
- **Multiphase:** a rule runs as early as its data exists. Both Envoy connectors use this today.

We keep only multiphase, and the setting goes away. Its value is early blocking: with `tx.early_blocking=1`, CRS can stop an attack in the query before the body arrives. As written, that attack is stopped only after the body.

Median time inside the engine for CRS in a native build. The body has 200 form fields:

| Request | As written | Multiphase |
| :-- | :-- | :-- |
| Normal GET | 0.25 ms | 0.29 ms |
| Normal POST with the body | 4.4 ms | 4.4 ms |
| Attack in the query with the body, CRS defaults | 4.4 ms, blocked after the body | 4.5 ms, blocked after the body |
| Attack in the query with the body, early blocking | 4.5 ms, blocked after the body | 0.56 ms, blocked at the headers |

- **Early blocking is off in CRS by default.** Then multiphase blocks nothing earlier and small requests cost a little more. The user page must explain the setting.
- **CRS accepts multiphase, with known differences.** Of 5328 CRS tests, 16 fail in both ways, all known differences from Apache. Multiphase adds 8, the same 8 that Go Coraza ignores.
- **Two of the differences must be fixed before the other way is removed.** In `950020-2` a rule that should match is skipped, because a `skipAfter` runs in an earlier phase. In `920540-5` a valid request matches, because a rule runs before the one that turns it off.
- The other tests are `950020-1`, the same `skipAfter` problem, and 5 that report another variable name, such as `ARGS_GET` in place of `ARGS`.

### Argument names ignore case

A rule on `ARGS:id` also inspects `ID`. An exclusion such as `!ARGS:password` also excludes `PASSWORD`. This is the default in Go Coraza 3.9.0, and there is no option to change it.

- **Why not exact names:** a rule on `ARGS:id` would miss an attack in `ID`, and some applications treat both as the same argument.
- **Known gap:** an exclusion covers every spelling of the name. This matters only when an application uses `PASSWORD` and `password` for different things, or processes every argument it gets. The user page must say this.
- Go Coraza plans to match names exactly by default in its next major version. We look at this again then.

### Changes to the connectors

| Connector | Change |
| :-- | :-- |
| `envoy-coraza` | Use the return value of `finish()`. Read matched rules instead of the callback. Remove the checks for settings that no longer exist |
| Envoy dynamic module (#145) | The same. Its `StreamState::finish` already covers streams that end early |
| FTW example server | Write the log lines from `matched_rules()` and `engine_events()` |
| Praxis | Nothing today, it has no Coraza integration. Its access log already has its own destinations |

The benchmark, tests and examples that set `SecRequestBodyInMemoryLimit` drop that line.

### The test server leaves the engine crate

The FTW server moves to its own crate, which is not published. The `async-server` feature leaves the engine, together with `hyper` and `tokio`.

### Keep I/O out

A lint rejects calls to files, network, processes and the environment in the engine crate. `clippy.toml` already has an empty `disallowed-methods` list. All crates in the workspace share that file, so the rule must apply to the engine only. Tests may still use files.

### Conformance and tests

- The capability manifest drops the removed features. Today it wrongly says that `DURATION` and `FULL_REQUEST_LENGTH` are implemented.
- The difference ledger lists each removal as intentional.
- Tests of removed features are deleted. Tests that use an audit callback to look at a result use `finish()`.
- New tests cover each new load error, and `finish()` after each phase, after an early stop, and with a client that goes away.
- The FTW and e2e tests must pass, as design 004 requires.
- The CRS tests run with multiphase. This needs a fix first: the runner refuses the CRS file `920539.yaml`, because all its tests are commented out.
- `coraza/README.md`, `docs/ci.md`, `ftw-runner/README.md` and the CI jobs for the removed features are updated.

## User documentation page

This design must ship with a simple page that compares Coraza and coraza-rs. It is the page that design 004 already asks for, with a table at the top. It lives in the coraza-rs docs, and the CKO docs link to it.

- It opens by saying that coraza-rs supports less on purpose. It is a filtering engine, and what does not filter traffic belongs somewhere else.
- The table has one row per feature, and covers directives, operators, transformations, actions, variables and logging.
- Each "No" says why, or what to use instead.

The page starts from the table [above](#coraza-and-coraza-rs-compared).

The page must not say "Yes" for something that Coraza accepts but does not do. For example, Coraza accepts `initcol`, but it stores nothing.

## Changes to designs 004 and 001

- 004, "Separate plan": the document is here, not in the coraza-rs repo.
- 004, "User documentation": the page starts with the comparison table.
- 001, "Settings in the library": the audit log default is "relevant requests only" as defined [above](#which-requests-are-logged), with no status pattern.
- 001, "Connectors that are not WASM": the section goes away. No connector can set upload storage, the in-memory limit, the debug log file, or the audit log file, type, format and parts.
- 001: remove the fields listed [above](#other-features-that-go-away) from `WafConfig`, and add `initcol` as an exception to "what the engine cannot honor is an error".

## Open questions

### Masking headers, log data and the URI

We want a setting that masks header values. Praxis has two mechanisms that we can learn from:

- Its access log has a list of allowed headers. A header that is not listed is never logged. Nothing is masked.
- Its configuration views replace a value with `[REDACTED]` when the header name is well known, such as `authorization` or `cookie`, or contains a word such as `token`, `secret` or `password`.

To decide:

- A list of allowed headers, a list of masked headers, or both.
- Whether some names are always masked.
- Whether the same setting covers the log data of a rule and the query of the URI. Masking only the header fields leaves the same value visible in the log data.
- Who sets it: the connector, or a field in the `Engine`.

### File uploads in Envoy

`envoy-coraza` refuses file uploads because it has no file system. When the engine stops writing files, that reason is gone. But rules see only the name and size of a file, not its content, so allowing uploads would let content through without inspection. The refusal stays until we decide this.

### Body spilling

Tracked in [coraza-rs #282](https://github.com/networking-incubator/coraza-rs/issues/282). When the engine can accept a body in pieces, check again if spilling to disk helps a native connector. This needs measurements.

### `@validateSchema`

[coraza-rs #281](https://github.com/networking-incubator/coraza-rs/issues/281) decides if it comes back, and how: with a smaller dependency, or outside the engine.

### The `fips` feature

With `fips`, `t:md5` and `t:sha1` do not hash. Today they return the input unchanged, so a rule checks the wrong value. A rule with `t:sha1` becomes a load error in a `fips` build. CRS uses `t:sha1` in 2 rules, so CRS does not load there as shipped. Decide how a `fips` build gets a CRS that loads.
