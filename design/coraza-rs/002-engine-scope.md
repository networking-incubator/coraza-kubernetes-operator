# coraza-rs as a filtering engine: scope, I/O and audit log

**Status:** Draft. Some points still need a decision, see [Open questions](#open-questions).

This is the separate plan that [Host configuration and rules](https://github.com/networking-incubator/coraza-kubernetes-operator/pull/710) announces. That design is still in review in pull request 710. Here, "004" is its main document and "001" is its coraza-rs side.

Code facts were read at coraza-rs `83ed3d8` (2026-12-21), Go Coraza `4cc95a33` and 3.9.0, and `0e5945b` for the Envoy dynamic module ([coraza-rs #145](https://github.com/networking-incubator/coraza-rs/pull/145)). CRS means version 4.31.0. "Not used by CRS" covers its rule files, not third-party plugins or the rules of a user.

## What

- coraza-rs is a filtering engine. It gets a request, a response and rules, and returns a decision and a log entry.
- The engine does not open files, use the network, start programs or read the process environment. It asks the system for only two things: the current time, for the audit entry and the `TIME*` variables, and a random seed, which protects its hash tables from crafted input. Neither waits on a disk or the network.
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
| `@pmFromFile`, `@ipMatchFromFile`, `Include` | Yes, from disk or a file system that the host supplies | Yes, from memory | The connector supplies the files |
| Bodies: form, multipart, JSON, XML | Yes | Yes | See [Why multipart stays](#why-multipart-stays) |
| Multipart bodies that applications can read in different ways | Flagged, a rule must refuse them | Refused by the engine, with the "broken requests" setting | See [Why multipart stays](#why-multipart-stays) |
| Limit on the number of files in a request | Setting | Fixed at 100 | |
| Anomaly scoring with `setvar:tx.*` | Yes | Yes | |
| `ctl` to remove or change rules | Yes | Yes | The settings that `ctl` accepts are in 001 |
| `ctl:responseBodyProcessor` | Yes | Only `JSON` | It selects the JSON parser, which fills `RESPONSE_ARGS` |
| `ctl:forceResponseBodyVariable` | Yes | No | The content types to inspect are a setting |
| `t:sha1` | Yes, but in FIPS mode the rule loads and the value is not hashed | Yes, with the `hash-transformations` feature and without `fips` | Otherwise a load error, see [The `fips` feature](#the-fips-feature) |
| `t:md5` | Yes, with the same limit in FIPS mode | No | Not used by CRS. A rule that compares with a list of MD5 values has no replacement |
| `@validateSchema` | Yes | No | Its dependency is too large. It can be added again, see [Why `@validateSchema` leaves for now](#why-validateschema-leaves-for-now) |
| `@restpath`, `ARGS_PATH` | Yes | Yes | See [Why `@restpath` stays](#why-restpath-stays) |
| `@validateNid` | Yes | No | Covers only two countries. Use `@rx`, without the check digit |
| **I/O** | | | |
| Audit log to a file, syslog or HTTPS | Yes | No | The connector delivers the log |
| Debug log to a file | Yes | No | The connector passes a logger |
| Uploaded files saved to disk, `FILES_TMPNAMES` | Yes | No | Rules still see file names and sizes |
| `@inspectFile` | Yes | No | The engine starts no programs |
| `@rbl` | Yes | No | No network calls while rules run |
| Large bodies written to disk | Yes | No | Bodies stay in memory, up to the limit. Inspection is the same. The body limit decides how much is inspected |
| `SecRemoteRules` | No | No | A control plane delivers the rules |
| `setenv`, `ENV` | Yes, inside the request, and for the program that `@inspectFile` starts | No | Use `setvar:tx.*` |
| Time zone of `TIME*` variables | Local | UTC | Same result on every host |
| **Accepted by Coraza without doing the job** | | | |
| `exec` | Accepted without a script, no effect. With a script, a load error | No | The engine starts no programs |
| `@geoLookup` | Only with a plugin, such as `coraza-geoip`. Without it, accepted and always matches | No | The proxy adds the country as a header, and removes any copy that the client sends |
| `initcol` | Accepted, no effect | Accepted, no effect, with a warning | CRS has a rule with it |
| `expirevar` | Accepted, no effect | No | Needs storage across requests |
| `DURATION`, `RESPONSE_XML` | Accepted, no effect | No | Never have a real value |
| `AUTH_TYPE`, `PATH_INFO`, `REMOTE_HOST`, `FULL_REQUEST_LENGTH`, `MULTIPART_FILE_LIMIT_EXCEEDED` | Yes | Yes | See [Variables that are always empty](#variables-that-are-always-empty) |
| `FULL_REQUEST` | Yes | No | A second copy of the whole request. Use the variables for its parts |
| `GEO`, `IP`, `SESSIONID`, `USERID` and other variables that never get a value | Accepted, no effect | No | See [Variables that are always empty](#variables-that-are-always-empty) |
| **Extending the engine** | | | |
| Custom operators, actions, transformations, body parsers | Yes | No | A connector cannot add its own code to rules, so rules give the same result in every connector. Some Go projects use this, for example for GeoIP and rate limits, so it is a real loss. We can add it back when a connector needs it |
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
| `@inspectFile` | Removed, with the `inspect-file` and `host-operators` features | None. Virus scanning is not a goal |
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

### Why multipart stays

Multipart is not only for file uploads. It is a second way to send the fields of a form, and many applications accept both. If the engine cannot read it, an attacker changes the format and the same attack passes. Few CRS rules name multipart, but the parser fills `ARGS`, which most CRS attack rules check.

We took the attack payloads from the CRS tests. CRS with its default settings blocks 1158 of them in a normal form. We sent those again as a multipart field:

| How the engine handles multipart | Attacks blocked | Harmless requests |
| :-- | :-- | :-- |
| Parse it, as today | 1158 of 1158 | 4 short fields and 136 real files pass |
| Raw text in `REQUEST_BODY` | 58 | All pass |
| Read it as a normal form | 1158 | All blocked, even a field with "John" |
| The whole raw body as one argument | 1128 | The fields pass, all 136 files are blocked |
| Attack in the content of a file, parsed as today | 0 | |

CRS causes the third case if we only delete the parser, because rule 901340 forces a body that has no parser to be read as a normal form.

**The case against it.** It is about 2200 lines that read hostile input, and applications do not all read multipart in the same way. It costs CPU too: 3 to 5 ms for a body of 1 MB, in a native build on a busy machine. We looked at these options:

| Option | Why not |
| :-- | :-- |
| Let multipart pass without inspection | An open bypass |
| Refuse all multipart | Breaks every application that uses these forms. It fits only a gateway for APIs |
| Each connector parses it | The same hard code several times, with different results |
| A separate crate | The same code and the same risk |

**What the engine does:**

- It reads fields, part headers, file names and file sizes, in memory. It stores no files.
- It does not inspect the content of a file. The user page must say this.
- **It refuses a fixed list of bodies that applications can read in different ways**, instead of guessing what each one does. The list is [below](#which-multipart-bodies-are-refused). This is part of the "broken requests" setting of 001, so it needs no rule. The cost is that a few unusual but valid clients get a 400.
- A request with more than 100 files counts as a broken request. The number is fixed in this version, not a setting. It has its own fixed name, such as `TooManyFiles`, apart from bad multipart, so telemetry can count it. When "broken requests" are not refused, more files pass, and rules still see all their names and sizes.

**File uploads in Envoy** stay refused by default, in both connectors. A setting of the `Engine` allows them, with the values `Refuse` (the default) and `Allow`. Then the fields, the file names and the sizes are still inspected, and the content of the files is not. Today, while the engine blocks, the only way to accept an upload is to turn off body inspection for that path, which also stops the inspection of the fields.

The refusal of an upload (413) comes before the refusal of a broken request (400). As today, an upload that the parser finds is refused before the rules of phase 2 run. When the parser could not read the whole body, an upload could hide in the rest, so the body is refused after those rules.

#### Which multipart bodies are refused

The list is everything that sets `MULTIPART_STRICT_ERROR` in Go Coraza 3.9.0, and parts without a name. We sent these bodies to both engines:

| Body | Go 3.9.0 | coraza-rs today |
| :-- | :-- | :-- |
| A space after `boundary=` | Flagged | Not flagged |
| CR LF and LF line endings mixed | Flagged | Not flagged |
| Data before the first boundary | Flagged | Not flagged |
| Data after the last boundary | Flagged | Not flagged |
| A part header split over two lines | Flagged | Not flagged |
| A part with no name, whose value is not in `ARGS` | Not flagged | Not flagged |
| A file part with only `filename*`, and no `filename` | Flagged | Not flagged |
| A boundary with an open quote, or that is not in the body | Flagged | Flagged |
| No final boundary | Flagged | Flagged |
| A part header with no colon, or with a control character | Flagged | Flagged |
| A missing semicolon in `Content-Type` or in a part header | Flagged | Flagged |

coraza-rs also flags a repeated part header, invalid quoting and a malformed file name, as Go does.

These bodies are not refused: a boundary in quotes, a space before the `=` or after the boundary line, and LF line endings everywhere. Both engines read their fields.

A file part whose `filename` and `filename*` are different is not refused either, because some clients send a plain name and a UTF-8 version of it. **Rules must see both names**, in `FILES` and `MULTIPART_FILENAME`, as in Go. Then a rule that looks for `shell.php` finds it, whichever name the application uses. Both engines already do this for `FILES`.

If the users of coraza-rs never send multipart forms, refusing all of them becomes a good option. We have no numbers on that.

### Why `@restpath` stays

CRS does not use `@restpath`, but it makes CRS stronger. CRS looks for most attacks in `ARGS`, and a value in the path, such as `/users/{id}`, is not there. `@restpath` takes it from the path and puts it in `ARGS_PATH` and `ARGS`:

```seclang
SecRule REQUEST_FILENAME "@restpath /users/{id}" "id:1,phase:1,pass,nolog"
```

We took 764 attack payloads that CRS blocks in the query string, and sent them in the path. This is a native build, without multiphase:

| Setup | All attacks blocked | SQL injection blocked |
| :-- | :-- | :-- |
| CRS alone | 573 of 764 | 72 of 198 |
| CRS and the rule above | 764 of 764 | 198 of 198 |

- **It must behave as in Go Coraza 3.9.0.** Today it does not, and these differences must be fixed:
  - The template must match from the start of the path. Today it can match in the middle.
  - Text outside the placeholders is literal. Today it is read as a regular expression.
  - An encoded `/` or `?` stays inside the placeholder.
  - Different values for the same name are all kept. Today a new value replaces the first one.
  - `ARGS_COMBINED_SIZE` counts the path arguments. CRS uses it to limit the total size of the arguments.
- **With multiphase it adds nothing today**, because a rule on `ARGS` does not read `ARGS_PATH` there. This must be fixed first, see [One way to run rules](#one-way-to-run-rules).
- It is not automatic. The engine does not know the routes of an application, so the user writes one rule for each route that has values in the path. The user page must explain this.
- **`add_path_argument` stays public.** A connector inside a web framework knows the routes, so it can pass the values itself and the user needs no rule. Our connectors do not call it, and neither do the official Coraza ones that we checked. Two community projects call it in Go: [`fox-toolkit/waf`](https://github.com/fox-toolkit/waf) passes route parameters, and [`barbacana`](https://github.com/barbacana-waf/barbacana) passes decoded parts of the path. It only supplies data of the request, like `add_get_argument` and `add_post_argument`.

### Rule files come from memory

The engine stops opening rule files. The connector reads them and passes them with `RuleData`, as both Envoy connectors do today.

- `FileSystem` and `RuleData::as_file_system` are removed. `Memory` and `RuleData` stay.
- `Include`, `@pmFromFile` and `@ipMatchFromFile` keep working. They look up names in `Memory`.
- `PmFromFile::new`, `IpMatchFromFile::new` and the default operator context read from disk today. They change too.
- `SecUploadDir` writes a test file when rules load. That check goes away with uploads.
- A native connector reads its files before it creates the parser. The FTW server and the tests do the same with a small helper outside the engine.

**It is safer.** `FileSystem` opens any path that a rule names, including `/etc/...` and `..`. `Memory` refuses both. It also reads at most 1024 rule files in one load, and `FileSystem` has no limit.

**It does not cost speed.** Files are read only when rules load, never during a request. This is CRS 4.31 in a native build, on a busy development machine:

| Step | From disk | From memory |
| :-- | :-- | :-- |
| Load all rules, median of 7 | 269 ms | 274 ms, plus 1 ms to read the files |

Request times showed no steady difference. The cost is memory while loading: the source text of CRS is about 1 MB.

### Other features that go away

| Removed | Notes |
| :-- | :-- |
| `@validateSchema`, the `validate-schema` feature and the `jsonschema` dependency | See [Why `@validateSchema` leaves for now](#why-validateschema-leaves-for-now) |
| Time zone code | `TIME*` variables use UTC. A rule about office hours must be written in UTC, and shifts by an hour when daylight saving time changes. The user page must say this |
| `register_operator`, `register_transformation`, `register_action`, `register_body_processor` | In coraza-rs only tests use them. In Go, public projects use them for GeoIP, rate limits and their own operators. We can add one back when a connector needs it |
| `@validateNid`, `t:md5` | `@validateNid` checks Chilean and US identity numbers, and `@rx` cannot check the Chilean check digit. `t:sha1` stays |
| `case_sensitive_args_keys` | |
| `WafConfig` fields `web_app_id`, `sensor_id`, `server_signature`, `collection_timeout`, `data_dir`, `request_body_no_files_limit`, `upload_file_mode` | They have no effect on filtering. 001 must not list them |

### Why `@validateSchema` leaves for now

A schema describes what a valid JSON body looks like, and refuses everything else. CRS looks for known attacks. They complement each other, so this is a real loss.

We tested one example API with a strict schema:

| Requests | Stopped by CRS defaults | Stopped by the schema |
| :-- | :-- | :-- |
| 11 invalid requests, such as an extra `isAdmin` field or a negative age | 2 | 11 |
| 1669 CRS test payloads in a strict `name` field | 1157 | 1523 |
| The same payloads in a free text field | 1157 | 6 |

It leaves because of its cost. The `jsonschema` dependency makes the `envoy-coraza` WASM module grow from 3.6 MB to 8.8 MB, and the engine from 37 to 78 packages. No Envoy user loses it: `envoy-coraza` is already built without it, and the operator already refuses rules that use it.

**We can add it again when a user requires it.** Speed and I/O are not a problem: it added about 3 µs for a small body, and the schema can come from memory. The new version must:

- Read the schema from the rule data in memory, never from a file.
- Avoid a large dependency. A small validator for the common keywords may be enough.
- Refuse to load a schema that uses a keyword it does not support.

Until then, a rule that uses it is a load error. [coraza-rs #281](https://github.com/networking-incubator/coraza-rs/issues/281) tracks the request.

### Features that load but do nothing

These become load errors. CRS uses none of them. The last column says what a user really loses.

| Feature | What it is for | Why it does nothing today | What a user loses |
| :-- | :-- | :-- | :-- |
| `@geoLookup` | Find the country of an IP | No database. It always matches, so a `deny` rule with it blocks everybody | Nothing that works in coraza-rs today. In Go it works with the `coraza-geoip` plugin. Here the proxy adds the country as a header, and must remove any copy that the client sends |
| `exec` | Run a script when a rule matches | Never written, in Go too | Nothing. It is also what this design forbids |
| `expirevar` | Forget a stored value after some time | Only useful with storage across requests | Nothing |
| `setenv`, `ENV` | Give a value to the web server, mainly Apache | It works, but only inside the transaction. Go also passes the value to the program that `@inspectFile` starts | A second name for `TX`. Use `setvar:tx.*` |
| `RESPONSE_XML` | Look inside an XML response | The built-in parsers never fill it, in Go too. Only a custom parser can, and those go away | Nothing. `RESPONSE_BODY` still works |
| `DURATION` | Time since the request started | Always `0` | Nothing. A proxy measures this |

### Variables that are always empty

More than 20 other variables load today but never get a real value. Their names came from ModSecurity through Go Coraza, so that old rules load, but no code sets them. A rule on them does not do its job, and nobody notices.

We fill the ones that the engine has the data for, with the same values as Go Coraza 3.9.0:

| Variable | Value |
| :-- | :-- |
| `REMOTE_HOST` | The IP address of the client, the same as `REMOTE_ADDR`. Not a host name, because that needs a DNS lookup |
| `AUTH_TYPE` | The scheme of the `Authorization` header, such as `Basic`. The first `Authorization` header decides |
| `PATH_INFO` | The decoded path of the request, the same as `REQUEST_FILENAME` |
| `FULL_REQUEST_LENGTH` | The size of the request line, the headers and the buffered body, with the separators that Go adds when it builds `FULL_REQUEST`. It is not the size on the wire |
| `MULTIPART_FILE_LIMIT_EXCEEDED` | `1` when a request has more than 100 files |
| `REQUEST_BODY_LENGTH` | The size of the buffered body, for every body. Today it is `0` for JSON, XML and multipart bodies, and for a body with no parser |

The rest are load errors. The user learns at once that the rule does not protect them:

| Variable | Why we do not fill it |
| :-- | :-- |
| `FULL_REQUEST` | Go fills it, but it is a second copy of the whole request in memory. Rules can check the URI, the headers and the body |
| `GEO` | Needs a country database. The proxy can add the country as a header |
| `IP`, `SESSIONID`, `USERID` | Need storage across requests, or actions that the engine does not have. See [`initcol`](#initcol-still-loads) |
| `STATUS_LINE` | Go never fills it, and HTTP/2 has no status line. Use `RESPONSE_STATUS` and `RESPONSE_PROTOCOL` |
| `JSON` | Go never fills it. The values of a JSON body are in `ARGS` |
| `FILES_TMP_CONTENT` | Go never fills it. The engine does not inspect the content of files, see [Why multipart stays](#why-multipart-stays) |
| `URLENCODED_ERROR`, `MULTIPART_DATA_AFTER` | Always `0`, in Go too |
| `UNKNOWN` | A placeholder, not a real variable |
| `MULTIPART_BOUNDARY_QUOTED`, `MULTIPART_BOUNDARY_WHITESPACE`, `MULTIPART_CRLF_LF_LINES`, `MULTIPART_DATA_BEFORE`, `MULTIPART_HEADER_FOLDING`, `MULTIPART_INVALID_HEADER_FOLDING`, `MULTIPART_INVALID_PART`, `MULTIPART_LF_LINE`, `MULTIPART_MISSING_SEMICOLON`, `MULTIPART_UNMATCHED_BOUNDARY` | Go never fills them. `MULTIPART_STRICT_ERROR` is the general flag for a malformed multipart body, see [the list](#which-multipart-bodies-are-refused) |

- The error applies wherever a rule can name a variable: a target, a macro such as `%{GEO.country_code}`, a `ctl` action, and a rule update.
- CRS uses none of the variables that become errors.

### `ctl` actions for response bodies

- **`ctl:responseBodyProcessor=JSON` stays.** It is the only way to select the JSON parser for a response, and without it `RESPONSE_ARGS` is always empty. Any other value is a load error, because no other parser reads responses.
- **`RESPONSE_BODY` is always filled for a response that is inspected**, also when the JSON parser runs, as in Go 3.9.0. Today it is empty then, so the CRS rules that look for data leaks see nothing.
- **`ctl:forceResponseBodyVariable` is a load error.** It lets a rule inspect a response whose content type is not on the list, and that list is a setting. CRS does not use it.

### `block` needs a default action

`block` means "do what `SecDefaultAction` says for this phase". Without a default action for the phase, the rule loads today with a warning and never blocks. This becomes a load error.

- The check runs after all rules are loaded, because `SecRuleUpdateActionById` can still replace the action.
- CRS sets a default action for every phase, so it is not affected.

### Raw copies of JSON bodies

`TX.json_request_body` and `TX.json_response_body` go away. They hold a second copy of the body, for `@validateSchema` only. CRS does not use them.

- The fields of a JSON request are in `ARGS`, and a response is in `RESPONSE_BODY`.
- A rule that needs the raw JSON of a request must select the `RAW` parser, and then the fields are not in `ARGS`.
- `TX` accepts any name, so a rule that reads these two still loads and finds nothing. The user page must say this.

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
- It works from any phase: a request blocked early, a client that went away, or a stop by the engine itself. It runs the logging phase first, so rules of phase 5 still count. The exception is a request that used up the memory for rule evaluation: no rule runs after that stop, and the entry has what was recorded before it.
- It does not return an error, because no step in it does I/O.
- The entry exists only in memory until the connector writes it. A crash of the connector or the proxy in the middle of a request loses it, as it loses the matching-rule lines.
- A second call returns nothing.

`audit_log()` stays. A connector can build an entry at any moment before `finish()`, even for a request that would not be logged.

The log is not part of `Interruption`. A request can be logged without being blocked, for example in "only detect" mode, and then there is no interruption.

These go away: `on_audit_log`, `finalization_error()`, `process_logging()`, `Waf::activate()`, `Waf::activation_error()` and `Waf::debug_log_error()`.

### What a connector must do

- Call `finish()` once for every transaction, also when the client goes away or the connector itself fails the request.
- Deliver the entry that it returns, and read the matched rules, before it drops the transaction.
- Do this also when the stream or the request task is dropped. Today the dynamic module calls `finish()` in its `Drop` and throws the result away, and the callback delivers the entry. Without the callback that entry would be lost.
- Keep the final decision and what made it, the rule or the engine stop, so that alerts work without an audit entry.

The access log record of design 003 (`waf_event`, `rule_id`, `terminal_outcome` and the other fields) comes from the decision, not from the audit entry. `envoy-coraza` publishes it as the Envoy properties `io.coraza.waf.v1.*`. `ctl:auditEngine=Off`, `noauditlog` and the size limit of the entry do not change it.

A transaction that is dropped without `finish()` loses its log entry. Today the callback still delivers it, so each connector needs a test that drops a real stream and counts the entries.

### Matching-rule log

`on_error_log` goes away. The connector reads the same data from the transaction:

- `matched_rules()` returns the rules that matched. Each one says if it has the `log` action.
- `engine_events()` returns the stops made by the engine itself, such as a body over the limit.
- `MatchedRule::error_log()` stays, to build the text line.

Each connector limits how many lines one request can write. It always writes the rule that decided, unless that rule has `nolog`, and says how many lines it left out. The connector picks the number. Today nothing limits it.

The lines appear when the connector reads them, not at the moment of the match. A crash in the middle of a request loses them.

### Which requests are logged

The audit log mode has three values: all requests, only the relevant ones (the default), or none.

`ctl:auditEngine=Off` always wins. The request has no audit entry, even when it was blocked. CRS uses this for two localhost exceptions. Both Envoy connectors ignore it today (`audit_engine_locked`), and that lock goes away. A rule that uses it can hide a block from the audit log, but `matched_rules()` and `engine_events()` still report it.

- `ctl:auditEngine=Off` removes only the audit entry. It does not change the decision, the [matching-rule log](#matching-rule-log), or the access log record of design 003.
- **No audit entry does not mean a clean request.** The request may have been excluded, or blocked by a rule with `noauditlog`.

A request is relevant when a rule that has audit logging on matched, or when the engine stopped it. Whether a rule has audit logging on follows Go Coraza 3.9.0, and the order of the actions in a list does not matter:

| Step | Rule |
| :-- | :-- |
| 1 | The rule's own actions decide. If they say nothing, `SecDefaultAction` decides. If that says nothing, audit logging is on |
| 2 | In one list, `noauditlog` turns it off. Without it, `auditlog` turns it on. Without either, `nolog` turns it off |
| 3 | `log` does not change audit logging. It only turns on the [matching-rule log](#matching-rule-log) line |

For example, `auditlog,nolog` is in the audit log, and `log` under a `SecDefaultAction` with `noauditlog` is not. Today coraza-rs uses the last action written and `log` also turns audit logging on, so the engine must change. The match of a rule that has it off never appears in the entry, even when another rule makes the request relevant. When such a rule blocks, the decision fields still give its ID, action, status and phase, but not its message or log data. CRS needs this: rule 901450 asks for a log line without an audit entry. There is no status pattern any more.

The pattern in 001 looked only at the response status. It logged a plain 403 or 500 from the upstream, and missed a rule that matched on a 200 response. The cost of this change is more entries for matches with a low score that do not block.

### Audit entry fields

The names are a proposal.

| Group | Fields |
| :-- | :-- |
| Request, always | `id`, `time`, `client` and `server` (address and port), `method`, `uri`, `protocol` |
| Response | `status`, absent when there was no response |
| Decision, always | `engine_mode`, `outcome`, and when a rule or the engine decided: `rule_id`, `action`, `status`, `phase`. For a stop by the engine also `reason`, the fixed name that 001 gives to each case |
| Connector, optional | `connector_outcome`, set by the connector before it writes the entry |
| Inspection, always | `request_body_truncated`, `response_body_truncated` |
| Rule sets, always | Names from `SecComponentSignature`, such as the CRS version |
| Each match of a rule with audit logging on | `id`, `severity`, `tags`, `phase`, `file`, `line`, and a list with the `message` and `log_data` of each matched value |
| Only when the connector asks | Request headers, response headers, names and sizes of uploaded files |
| Never, as a field of its own | Request body, response body, the list of all arguments, the text of the rule |

There is one record per match of a rule. Today there is one per matched value, so a single rule can fill the entry.

`outcome` is the decision of the engine only. When the connector refuses a request itself, it says so in `connector_outcome`. For example, when the memory for rules runs out in "only detect" mode, Envoy returns 503 while `outcome` is `would_block`.

`outcome` has one of these values:

| Value | Meaning |
| :-- | :-- |
| `blocked` | The engine stopped the request or the response |
| `would_block` | "Only detect" mode, and the request would have been stopped |
| `passed` | Neither |

- `phase` is the phase in which the rule ran. With multiphase it can be earlier than the phase written in the rule, so the engine must record it at the match.
- `outcome` is the first decision made before the logging phase. A real block always wins over a "would block", also when the mode changed in the middle of the request.
- `engine_mode` is the mode when that decision was made, or the last mode when there was none.
- Phase 5 never changes `outcome`, in any mode. A `deny` there comes after the response was sent.

### Headers: no masking yet

> **Warning.** There is no way to mask values in this version. A connector that asks for headers gets their values in clear, including `Authorization`, `Cookie` and `Set-Cookie`. The user documentation must say this next to the option.

- Headers are off unless the connector asks for them.
- Leaving headers out does not remove every secret. The URI can hold one in its query, and the message and the log data of a rule can hold the text that matched, from a header or from the body.

- **No opt-out in this version.** The URI, `message` and `log_data` are always in the entry. A user cannot turn them off yet.
- **Masking and opt-out belong to the connector, not to coraza-rs.** The engine returns the entry as data and never masks it. A connector can drop or mask a field before it writes the entry.
- **In CKO this will be a new field of the `Engine` API**, defined in the settings design of PR 710. How it masks is an [open question](#masking-headers-log-data-and-the-uri).

### JSON format

- The engine can write the entry as JSON. It is a new format with snake case names and a version number. It is not the JSON of Go Coraza, so tools that read that format will not read this one.
- `Native`, `JSON`, `JSONLegacy` and `OCSF` are removed. A connector that needs another format builds it from the entry.
- There is a maximum size, which the connector sets when the rules load. In Envoy it stays 16 KiB. It counts the bytes of the final line, after escaping and with `connector_outcome`, so the engine keeps room for that field. It applies while `finish()` or `audit_log()` builds the entry, not only when the entry becomes JSON. Otherwise a request with many matches could use a lot of memory first.
- The result is always one valid JSON document on one line. When something was cut, it has `"truncated": true`.
- A cut entry always keeps the version, the request ID (cut to a fixed length), and the decision fields, which all have a fixed maximum length. A maximum too small for that is a configuration error.
- When it does not fit, the matched rules are kept longer than the request data, and the rule that blocked is kept longest. This is how the size limit works today.

### Debug log

- The connector passes a debug logger, or there is no debug log.
- The debug logger is the only connector code that the engine calls while rules run. It cannot change the result of a rule.
- The debug level stays a setting of `WafConfig`, for the library only. The `Engine` has no field for it, as 004 says.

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
- **CRS accepts multiphase, with known differences.** Of 5328 CRS tests, 16 fail in both ways, all known differences from Apache. At `83ed3d8`, multiphase added 8, the same 8 that Go Coraza ignores. Three of them are gates in the table below.
- The other 5 differences only report another variable name, such as `ARGS_GET` in place of `ARGS`.

**The other way is removed in one step, once every gate below is closed.** The project gives no compatibility promise yet, and both Envoy connectors already use multiphase. A deprecation period would mean keeping and testing both ways for longer.

| Gate | State on 2026-12-30 |
| :-- | :-- |
| `950020-1` and `950020-2`: a `skipAfter` that ran in an earlier phase skipped rules that should run | Fixed, [coraza-rs#332](https://github.com/networking-incubator/coraza-rs/pull/332) |
| `920540-5`: a rule ran before the rule that turns it off | Fixed, [coraza-rs#332](https://github.com/networking-incubator/coraza-rs/pull/332) |
| A rule on `ARGS` also reads `ARGS_PATH`, so [`@restpath`](#why-restpath-stays) works with multiphase | Fixed, [coraza-rs#319](https://github.com/networking-incubator/coraza-rs/pull/319) and [coraza-rs#340](https://github.com/networking-incubator/coraza-rs/pull/340) |
| A target such as `REQUEST_URI\|TX:flag` read `TX` in two phases, so its `setvar` ran twice. Go 3.9.0 reads `TX` only in the phase of the rule | Fixed, [coraza-rs#319](https://github.com/networking-incubator/coraza-rs/pull/319), and [coraza-rs#324](https://github.com/networking-incubator/coraza-rs/pull/324) for chains |
| A rule of phase 3 or later that counts `&ARGS` adds to a score twice | Open, [waf-planning#110](https://github.com/networking-incubator/waf-planning/issues/110) |

We ran `920540` and `950020` on `main` with multiphase on and off, and all their cases pass. The removal itself is [waf-planning#94](https://github.com/networking-incubator/waf-planning/issues/94).

Order under multiphase follows these rules, from coraza-rs#328 and #332:

- **A rule runs early only when that is safe.** It may only block, log or add to a score, and it may not depend on a rule written before it. Any other rule waits for its own phase. A score that an `allow` reads waits too.
- **After its own phase, a rule can only block and log.** Its `setvar`, `allow`, `skip` and similar actions do nothing in a later run, so collections such as `TX` change only in the phase that the author chose.
- **An exclusion is compared with the variable the rule was written with**, as without multiphase and as in Go Coraza 3.9.0. `!ARGS:x` does not exclude a target written as `ARGS_GET`.
- A `ctl` about a body in a phase that comes too late does nothing, and the parser warns.

### Argument names ignore case

A rule on `ARGS:id` also inspects `ID`. An exclusion such as `!ARGS:password` also excludes `PASSWORD`. This is the default in Go Coraza 3.9.0, and there is no option to change it.

- **Why not exact names:** a rule on `ARGS:id` would miss an attack in `ID`, and some applications treat both as the same argument.
- **Known gap:** an exclusion covers every spelling of the name. This matters only when an application uses `PASSWORD` and `password` for different things, or processes every argument it gets. The user page must say this.
- Go Coraza plans to match names exactly by default in its next major version. We look at this again then.

### Changes to the connectors

| Connector | Change |
| :-- | :-- |
| `envoy-coraza` | Use the return value of `finish()`. Add the setting that allows file uploads. Remove its own refusal (413) of too many arguments, and follow the "broken requests" setting of 001: 400, or only a log entry in "only detect" mode. Then the arguments over the limit pass without inspection in that mode, or when the setting is off. The user page must say this. Read matched rules instead of the callback. Remove the checks for settings that no longer exist |
| Envoy dynamic module (#145) | The same. Its `StreamState::finish` already covers streams that end early, but must keep the result. It must also stop adding ` [truncated]` after the JSON, which makes a cut entry invalid JSON |
| FTW server and `run-crs.sh` | Write the log lines from `matched_rules()` and `engine_events()`. Read the rule files into memory. Stop using the features and settings that go away here and in 001 |
| Praxis | Nothing today, it has no Coraza integration. Its access log already has its own destinations |

The benchmark, tests and examples that set `SecRequestBodyInMemoryLimit` drop that line.

### The test server leaves the engine crate

The FTW server moves to its own crate, which is not published. The `async-server` feature leaves the engine, together with `hyper` and `tokio`.

### Keep I/O out

A lint rejects calls to files, network, processes and the environment in the engine crate. `clippy.toml` already has an empty `disallowed-methods` list. All crates in the workspace share that file, so the rule must apply to the engine only. Tests may still use files.

### Conformance and tests

- The capability manifest drops the removed features. Today it wrongly says that `DURATION`, `FULL_REQUEST_LENGTH`, `URLENCODED_ERROR` and `MULTIPART_DATA_AFTER` are implemented, and that Go never fills `AUTH_TYPE`, `PATH_INFO`, `REMOTE_HOST` and `FULL_REQUEST`.
- The difference ledger lists each removal as intentional.
- Tests of removed features are deleted. Tests that use an audit callback to look at a result use `finish()`.
- New tests cover an attack in the path with `@restpath` and multiphase, multipart bodies that applications read in different ways, a file part with two different names, a request with more than 100 files, uploads allowed and refused with each engine mode and "broken requests" value, an attack in a field next to an allowed upload, each variable that the engine starts to fill, each new load error in each place where a rule can name the feature, a rule that blocks with `nolog` or `noauditlog`, `outcome` after a mode change and after a `deny` in phase 5, data leak rules on a JSON response, a request with many matches at the size limit, `ctl:auditEngine=Off` on a blocked request, and `finish()` after each phase, after an early stop, and with a client that goes away.
- Before the other way to run rules is removed: p99 latency in Envoy with the WASM filter, measured with multiphase and CRS. Today the design has native numbers only.
- Before the other way to run rules is removed: a test of `finish()` in each connector, after each phase and after a dropped stream.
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

**Rollout order.** CKO publishes configurations for a driver with the new load errors of this document only after the coraza-rs check of design 005 is active. That check uses the same build profile as the driver, and the effective `Engine` settings. The new load errors are handed to design 005. This is tracked in [waf-planning#101](https://github.com/networking-incubator/waf-planning/issues/101).

- 004, "Separate plan": the document is here, not in the coraza-rs repo.
- 004, "User documentation": the page starts with the comparison table.
- 001, "Settings in the library": the audit log default is "relevant requests only" as defined [above](#which-requests-are-logged), with no status pattern.
- 001, "Connectors that are not WASM": the section goes away. No connector can set upload storage, the in-memory limit, the debug log file, or the audit log file, type, format and parts.
- 001: remove the fields listed [above](#other-features-that-go-away) from `WafConfig`, and add `initcol` as an exception to "what the engine cannot honor is an error".
- 001, `ctl:` table: add `forceResponseBodyVariable` as "always a load error", and `responseBodyProcessor=JSON` as "always allowed".
- 001, what becomes a load error: add `block` in a phase that has no `SecDefaultAction`.
- 001, `WafConfig`: add the maximum size of the audit entry, which only the connector sets, and the setting for file uploads.
- 004, settings: add an `Engine` field for file uploads, with the values `Refuse` (default) and `Allow`.
- 004, settings: add an `Engine` field to leave out or mask values in the audit log. The connector applies it, not coraza-rs. Its shape follows the [masking question](#masking-headers-log-data-and-the-uri).
- 001, "Broken requests": "bad multipart" is the [list above](#which-multipart-bodies-are-refused). A body with more than 100 files is a broken request with its own name. The refusal of an upload (413) comes before a broken request.

## Open questions

### Masking headers, log data and the URI

We want a setting that masks header values. Praxis has two mechanisms that we can learn from:

- Its access log has a list of allowed headers. A header that is not listed is never logged. Nothing is masked.
- Its configuration views replace a value with `[REDACTED]` when the header name is well known, such as `authorization` or `cookie`, or contains a word such as `token`, `secret` or `password`.

To decide:

- A list of allowed headers, a list of masked headers, or both.
- Whether some names are always masked.
- Whether the same setting covers the message and the log data of a rule, and the query of the URI. Masking only the header fields leaves the same value visible there.
- Whether it also covers the matching-rule lines and the debug log. They can hold the same values.

Decided: the connector masks, not coraza-rs, and CKO users set it with a new field of the `Engine` API.

### Body spilling

Tracked in [coraza-rs #282](https://github.com/networking-incubator/coraza-rs/issues/282). When the engine can accept a body in pieces, check again if spilling to disk helps a native connector. This needs measurements.

### The `fips` feature

With `fips`, or without the `hash-transformations` feature, `t:md5` and `t:sha1` do not hash. Today they return the input unchanged, so a rule checks the wrong value. A rule with `t:sha1` becomes a load error in both builds.

**CRS as shipped is not supported in these builds.** CRS uses `t:sha1` in 2 rules, one for `initcol` and one for sampling, so it does not load. The user page must say this.

To decide later: whether to maintain a version of CRS for `fips`. It would leave out the `initcol` rule and turn sampling off, and it would need its own tests.
