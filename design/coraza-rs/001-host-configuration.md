# Host configuration in coraza-rs

**Status:** Draft. What is agreed. How is not discussed yet.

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

Not discussed yet.

To decide:

- What happens to each of the 57 directives that leave rule files: which setting replaces it, or that nothing does.
- The WAF settings and their default values.
