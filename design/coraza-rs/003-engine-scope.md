# What coraza-rs supports, and what it leaves out

**Status:** Draft. Some points still need a decision, see [Open questions](#open-questions).

[Engine I/O and audit log](002-engine-io-and-audit-log.md) removes the I/O that delivers data. This design covers the rest: the I/O that is left, features that do nothing, and features that do not belong in a filtering engine.

Code facts were read at coraza-rs `83ed3d8` and Go Coraza `4cc95a33`. CRS means version 4.31.0. "Not used by CRS" covers its rule files, not third-party plugins or the rules of a user.

## What

- coraza-rs filters HTTP traffic. It gets a request, a response and rules, and returns a decision and a log entry.
- After this design and 002, the engine does not open files, use the network, start programs or read the process environment. It only reads the clock.
- A rule that uses something the engine cannot do fails to load. It is never accepted and then ignored. `initcol` is the one exception.
- Users can see the differences from Coraza in one table.

### Out of scope

- The log of a request, uploads and body spilling. See 002.
- Settings and `WafConfig` as a whole. See 001, the coraza-rs side of the host configuration design, in review in [pull request 710](https://github.com/networking-incubator/coraza-kubernetes-operator/pull/710). This design only removes fields that have no effect.
- Migration. The project is alpha, so nothing is kept for compatibility.

## Why

- **Less to secure.** Code that opens files or runs host callbacks during a request needs its own limits and its own review.
- **No false safety.** Today `@geoLookup` always matches, and `exec` never runs anything. A user who writes such a rule thinks it works.
- **Less to test.** Each option that changes how rules run doubles the cases to test.

## Coraza and coraza-rs compared

This table is the base for the user documentation page that 002 asks for. The coraza-rs column shows the state after 002 and this design.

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

### Features that go away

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

### The test server leaves the engine crate

The FTW server moves to its own crate, which is not published. The `async-server` feature leaves the engine, together with `hyper` and `tokio`.

### Keep I/O out

A lint rejects calls to files, network, processes and the environment in the engine crate. `clippy.toml` already has an empty `disallowed-methods` list. All crates in the workspace share that file, so the rule must apply to the engine only. Tests may still use files.

### Conformance and tests

- The capability manifest drops the removed features. Today it wrongly says that `DURATION` and `FULL_REQUEST_LENGTH` are implemented.
- The difference ledger lists each removal as intentional.
- Each new load error has a test.
- The CRS tests run with multiphase. This needs a fix first: the runner refuses the CRS 4.31 file `920539.yaml`, because all its tests are commented out.

## Changes to other designs

- 001: remove the fields listed above from `WafConfig`, and add `initcol` as an exception to "what the engine cannot honor is an error".
- 002: its comparison page uses the table in this document.

## Open questions

### `@validateSchema`

[coraza-rs #281](https://github.com/networking-incubator/coraza-rs/issues/281) decides if it comes back, and how: with a smaller dependency, or outside the engine.

### The `fips` feature

With `fips`, `t:md5` and `t:sha1` do not hash. Today they return the input unchanged, so a rule checks the wrong value. A rule with `t:sha1` becomes a load error in a `fips` build. CRS uses `t:sha1` in 2 rules, so CRS does not load there as shipped. Decide how a `fips` build gets a CRS that loads.
