# Engine I/O and audit log in coraza-rs

**Status:** Draft.

This is the separate plan that [Host configuration and rules](https://github.com/networking-incubator/coraza-kubernetes-operator/pull/710) announces. That design is still in review in pull request 710. Here, "004" is its main document and "001" is its coraza-rs side. What coraza-rs drops besides I/O is in [003](003-engine-scope.md).

Code facts were read at coraza-rs `83ed3d8` (2026-12-21), and at `0e5945b` for the Envoy dynamic module ([coraza-rs #145](https://github.com/networking-incubator/coraza-rs/pull/145)). Nothing in this document was measured.

## What

- coraza-rs is a filtering engine. It gets a request and a response, runs the rules, and returns a decision and a log entry.
- The engine does no I/O to deliver data. It writes no files, opens no connections and starts no programs.
- The connector gets the log of a request as data and decides where it goes.
- The audit entry has named fields. They replace the ModSecurity audit log parts (`SecAuditLogParts ABIJ...`).
- There is one JSON format for the entry.
- Users can see on one page what Coraza supports, what coraza-rs supports, and that the difference is intentional.

### Out of scope

- Reading rule files and the data files that rules name (`Include`, `@pmFromFile`, `@ipMatchFromFile`). This is loading rules, not delivering data. See [003](003-engine-scope.md#rule-files-come-from-memory).
- How each connector stores or sends the log.
- Migration. The project is alpha, so nothing is kept for compatibility.

## Why

- **The connector knows better.** Envoy, a native proxy and a test runner each have their own way to write logs. Four writers inside the engine cannot match all of them.
- **I/O in the request path is a risk.** A slow disk, DNS server or log collector can hold a request thread. A started program is one more thing to limit and to secure.
- **Most of it is not used.** The WASM filter and the dynamic module both refuse file audit logs, kept uploads and spilled bodies. CRS 4.31 uses none of the removed operators.
- **Less code to secure.** The writers, `@inspectFile` and `@rbl` are among the parts of the engine that handle threads, sockets, files and timeouts.

## How

### What leaves the engine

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

### Changes to the connectors

| Connector | Change |
| :-- | :-- |
| `envoy-coraza` | Use the return value of `finish()`. Read matched rules instead of the callback. Remove the checks for settings that no longer exist |
| Envoy dynamic module (#145) | The same. Its `StreamState::finish` already covers streams that end early |
| FTW example server | Write the log lines from `matched_rules()` and `engine_events()` |
| Praxis | Nothing today, it has no Coraza integration. Its access log already has its own destinations |

The benchmark, tests and examples that set `SecRequestBodyInMemoryLimit` drop that line.

### Conformance and tests

- The capability manifest drops the audit writers, `@inspectFile`, `@rbl` and `FILES_TMPNAMES`. The difference ledger says that each one is an intentional difference.
- Tests of removed features are deleted. Tests that use an audit callback to look at a result use `finish()`.
- New tests cover `finish()` after each phase, after an early stop, and with a client that goes away.
- The FTW and e2e tests must pass, as design 004 requires.
- `coraza/README.md`, `docs/ci.md`, `ftw-runner/README.md` and the CI jobs for the removed features are updated.

## User documentation: Coraza and coraza-rs compared

This design must ship with a simple page that compares the two. It is the page that design 004 already asks for, with a table at the top. It lives in the coraza-rs docs, and the CKO docs link to it.

- It opens by saying that coraza-rs supports less on purpose. It is a filtering engine, and what does not filter traffic belongs somewhere else.
- The table has one row per feature, and covers directives, operators, transformations, actions, variables and logging.
- Each "No" says why, or what to use instead.

The table is in [003](003-engine-scope.md#coraza-and-coraza-rs-compared).

The page must not say "Yes" for something that Coraza accepts but does not do. For example, Coraza accepts `initcol`, but it stores nothing.

## Changes to designs 004 and 001

- 004, "Separate plan": the document is here, not in the coraza-rs repo.
- 004, "User documentation": the page starts with the comparison table.
- 001, "Settings in the library": the audit log default is "relevant requests only" as defined [above](#which-requests-are-logged), with no status pattern.
- 001, "Connectors that are not WASM": the section goes away. No connector can set upload storage, the in-memory limit, the debug log file, or the audit log file, type, format and parts.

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
