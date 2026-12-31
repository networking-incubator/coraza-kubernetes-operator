# AGENTS.md

This file provides guidance to coding agents (Claude Code, CodeRabbit and others) when working with code in this repository. `CLAUDE.md` imports it.

## What this project is

A Kubernetes operator that manages Web Application Firewall (WAF) deployments using Coraza, integrated with Istio via WASM plugins. CRDs include **RuleSource** (stores SecLang rule text), **RuleData** (stores data files for `@pmFromFile`), **RuleSet** (ordered `spec.sources` listing RuleSource names + optional `spec.data` listing RuleData names), and **Engine** (attaches a RuleSet to a Gateway by rendering an EnvoyFilter and serving the artifact over xDS/ECDS).

Data flow: `RuleSource (validated by RuleSourceReconciler) + RuleData + RuleSet -> RuleSetReconciler -> rendered artifact -> PublicationReconciler -> xDS ECDS snapshot -> WASM plugin in Envoy -> traffic filtering`

## Rules that must not be relaxed

Tests and review guard these rules. A change that removes or weakens any of them must not be merged.

- **The manager is built without Coraza's `validateSchema` operator.** Both the `Makefile` (`build.binaries`) and the `Dockerfile` pass the build tag `coraza.disabled_operators.validateSchema` alongside `no_fs_access coraza.no_memoize`. Do not remove the tag from either file, and do not add a shipped build of the manager (a binary or image that is released or deployed) without it. `TestManagerBuildTags` (`internal/rulesets/validation/buildtags_test.go`) asserts it on the manager build lines of both files. Development and analysis builds such as `make run` and the CodeQL workflow do not carry it; the refusing operators below still apply to them.
- **Operators the gateway module does not provide stay refused.** `internal/rulesets/validation/operators.go` registers refusing factories for `inspectFile`, `rbl`, `validateNid` and `validateSchema`, so rule text using them never compiles. Do not remove an entry, re-register the real operator, or add a flag or value that re-enables one. The admin rule policy can only deny more; it must never allow these.
- **Do not weaken the tests that guard these rules** (`TestManagerBuildTags`, the unsupported-operator and gateway-parity tests in `internal/rulesets/validation/`): no skips, no removed cases, no loosened assertions.

Why: `envoy-coraza` is built without these operators, and the operator compiles rule text supplied by tenants, so it must not compile operators that only the operator process would run.

## Build, test, and lint commands

```bash
make build                  # Build manager + kubectl-coraza (runs manifests, generate, fmt, vet, lint)
make test                   # Unit tests (sets ISTIO_VERSION automatically)
make lint                   # golangci-lint with -build-tags integration
make lint.fix               # Auto-fix lint issues
make manifests generate helm.sync  # Regenerate CRDs, RBAC, and sync to Helm chart
```

Run a single unit test (read the default `ISTIO_VERSION` from `Makefile`, never hardcode it):
```bash
ISTIO_VERSION=$(grep '^ISTIO_VERSION' Makefile | cut -d' ' -f3) go test -v -run TestMyFunction ./internal/controller/...
```

Verify test files compile (go build silently ignores `_test.go`):
```bash
ISTIO_VERSION=$(grep '^ISTIO_VERSION' Makefile | cut -d' ' -f3) go test -run ^$ ./...
```

### Test tiers (require build tags and a cluster)

```bash
make test.integration       # -tags=integration, needs KIND cluster
make test.e2e               # -tags=e2e, needs KIND cluster
make test.conformance       # -tags=conformance, runs CoreRuleSet FTW tests
make test.e2e.olmv1         # -tags=e2e, needs the separate cluster.kind.olmv1 cluster
```

Without the build tag, `go test` silently finds zero tests.

### Cluster setup

```bash
make cluster.kind           # Create KIND cluster with Istio + MetalLB + operator
make cluster.kind.otel      # Same, plus OpenTelemetry Operator (central collector CRDs)
make cluster.kind.olmv1     # Separate cluster running OLMv1, operator NOT installed by Helm
make clean.cluster.kind     # Destroy it
make clean.cluster.kind.olmv1
```

### OLMv1 e2e

`make test.e2e.olmv1` covers the `ClusterExtension` install path. It needs its own cluster (`make cluster.kind.olmv1`) because it installs the operator from OLM, and a Helm-installed operator would reconcile the same CRDs and fight it. Three things about that setup are easy to get wrong:

- **catalogd pulls catalog images itself, not through the kubelet.** `kind load docker-image` does nothing for a `ClusterCatalog`. The setup runs an in-cluster registry whose TLS certificate is issued by the `olmv1-ca` ClusterIssuer that ships in the operator-controller manifest — the same CA catalogd loads from `--pull-cas-dir` — so the pull is trusted with no extra configuration.
- **Pushes go through a `kubectl port-forward`, using `crane`, not `docker push`.** On Docker Desktop the daemon runs in a VM and cannot reach a port-forward listening on the host.
- **The bundle is rendered with `openshift.enabled=true`,** so it expects the OpenShift service-ca-operator to issue its serving certificate. KIND has no such operator, so `hack/olmv1_cluster.py install` issues an equivalent certificate with cert-manager and the test fills in the CA bundle ConfigMap. That substitutes a platform component only; the bundle under test is the one that would ship.

## Architecture

### Controllers and reconciliation

- **RuleSourceReconciler** - watches `RuleSource` (spec generation and validation annotation). Validates `spec.rules` with Coraza per fragment (skips patch-only fragments that contain only `SecRuleUpdate*` / `SecRuleRemove*`; without RuleSet-scoped RuleData; aggregate validation on the RuleSet remains authoritative for `@pmFromFile`) and patches **RuleSource** status (`Validated`, `InvalidRules`, or `ValidationSkipped`).
- **RuleSetReconciler** - watches RuleSet + referenced RuleSources + referenced RuleData. Gates on **RuleSource** status before aggregating; merges rules and RuleData, runs aggregate Coraza validation, and checks for WASM-unsupported rules.
  - It runs the gateway-parity checks (`validation.CheckGatewayParity`: rule text Coraza and envoy-coraza read differently) before every aggregate compile and on every reconcile of accepted content; accepted content that fails them reports `InvalidRuleSet` and keeps its accepted record, so the Engine keeps its configuration. The cluster rule policy (`validation.CheckRulePolicy`, `--rule-*` flags / `rulePolicy` Helm values) runs only on content that differs from what the RuleSet last accepted.
- **EngineReconciler** - watches Engine + referenced RuleSet + Gateways. When the RuleSet is ready, renders the artifact, records the accepted configuration in Engine status, and applies an EnvoyFilter (server-side apply) that configures the WASM filter and its ECDS config source. Dataplane metrics use platform-owned central Istio ALS collectors (not per-Engine OTC sidecars). It may also apply the optional Engine-owned `coraza-als-<engine>` access-log EnvoyFilter.
- **PublicationReconciler** - watches Engine, RuleSet, RuleSource, RuleData, Gateway and Pods. On every replica it reconstructs the accepted Engine configuration, publishes the artifact to the local xDS snapshot store, and authorizes Gateway pod ServiceAccounts to subscribe. It never writes status.

### xDS / ECDS delivery

The operator serves ECDS over its own listener (`internal/xds/`): EnvoyFilter-generated WASM filters subscribe to `coraza.waf.<namespace>.<engine>.<uid>` and receive the rendered runtime configuration, while the raw WASM binary is fetched from `https://<operator-service>:<xds-port>/wasm/<sha256>.wasm` (port defaults to 18080). The listener terminates TLS 1.3 and intentionally negotiates both HTTP/2 (gRPC/ECDS and asset fetches) and HTTP/1.1 (asset fetches). Subscribers are authorized by a ServiceAccount bearer token validated through TokenReview and by matching Gateway pod ServiceAccounts.

### Key directories

- `api/v1alpha1/` - CRD types (Engine, RuleSet, RuleSource, RuleData, DriverConfig)
- `internal/controller/` - reconcilers and watch setup
- `internal/rulesets/` - memfs (virtual FS for rule validation), unsupported rule detection, `validation/` (shared Coraza helpers for rule text)
- `cmd/manager/` - operator entry point
- `cmd/kubectl-coraza/` - CLI plugin for rule generation
- `test/framework/` - integration test helpers (Scenario pattern, port-forwarding, assertions)

## Source of truth and generation pipeline

| Change | Edit (source of truth) | Then run |
|---|---|---|
| CRD fields/validation/status | `api/**/*_types.go` | `make manifests helm.sync` |
| RBAC permissions | `+kubebuilder:rbac` markers in controllers | `make manifests helm.sync` |
| Helm templates | `charts/.../templates/*.yaml` | nothing |
| Helm values | `charts/.../values.yaml` | nothing |
| Grafana dashboards | `tools/grafana-dashboards/internal/**` (Go) | `make observability.dashboard.generate` |

**Never edit directly**: `config/crd/bases/*.yaml`, `config/rbac/role.yaml`, `charts/.../crds/*.yaml`, `charts/.../dashboards/*.json` - these are all regenerated.

CRD changes are gated on backwards compatibility by crdify (own `crd-compat` CI job running `make crdify.check`, policy in `crdify.yaml`, tool pinned in `tools/crdify/go.mod`). Incompatible changes fail the build; a PR that intentionally changes the API carries the `breaking-change` label, which runs the check report-only.

## Grafana dashboards

Read [`tools/grafana-dashboards/README.md`](tools/grafana-dashboards/README.md) before adding, moving or restyling a dashboard panel. It holds the layout, color and query rules the dashboards follow, the workflow to regenerate and check them, and the design sources the rules come from. `TestBuildOverview` and the golden files check structure (visible panel limit, descriptions, panel IDs, rows and positions) but not colors, so check a styling change in a rendered Grafana.

## Controller patterns and conventions

### Environment: ISTIO_VERSION is always required

Unit tests download Istio CRDs at startup. Without `ISTIO_VERSION`, tests fail immediately. Always read the default from `Makefile` - never hardcode it:
```bash
grep '^ISTIO_VERSION' Makefile
```

### GenerationChangedPredicate

The Engine controller uses `predicate.GenerationChangedPredicate{}` on its primary watch and on the Gateway watch. Metadata-only changes (labels, annotations, finalizers) do NOT bump `.metadata.generation`, so the update event is filtered out.

If you introduce a finalizer to a controller that uses `GenerationChangedPredicate`, the finalizer-add write won't trigger an update event. You must use `RequeueAfter` (never `Requeue`, which is deprecated) to re-enter reconciliation:
```go
return ctrl.Result{RequeueAfter: 100 * time.Millisecond}, nil
```
This also means unit tests need two `Reconcile()` calls - the first to add the Engine NetworkPolicy finalizer, the second to do the actual work.

### EngineReconciler in tests must set operatorNamespace

The NetworkPolicy logic uses `operatorNamespace` to determine the target namespace. Missing it silently creates resources in the wrong namespace.

### Kubernetes resource naming limits

Kubernetes naming limits depend on the resource type. Many object names use the DNS subdomain constraint and may be up to 253 characters, while some fields and name segments are limited to 63. When constructing names from user input (for example, namespace + name), validate against the specific target resource's constraint and, where needed, truncate and append a stable hash suffix.

### Watch predicates for SSA-managed resources

When watching resources the controller creates via server-side apply, filter out update events to prevent reconcile loops:
```go
predicate.And(
    predicate.NewPredicateFuncs(labelFilter),
    predicate.Funcs{
        CreateFunc:  func(event.CreateEvent) bool { return true },
        DeleteFunc:  func(event.DeleteEvent) bool { return true },
        UpdateFunc:  func(event.UpdateEvent) bool { return false },
        GenericFunc: func(event.GenericEvent) bool { return false },
    },
)
```

The Engine controller's own EnvoyFilters (server-side apply) and NetworkPolicy (`Update`) are the exception: it repairs their metadata, so their watches use `ownedObjectDriftPredicate()` (spec, labels, annotations or owner references changed). That is safe only because a write that changes nothing emits no event and the Engine keeps the metadata other writers set (their labels, annotations, owner references and finalizers); do not add a field to the predicate that the Engine rewrites on every reconcile, or have the Engine remove metadata it did not set.

### TLS: two listeners with different rules

The manager's metrics server disables HTTP/2 via `NextProtos: []string{"http/1.1"}` to mitigate CVE-2023-44487 (HTTP/2 Rapid Reset). Preserve that when modifying TLS in `cmd/manager/main.go`; the health-probe server is separate and plaintext.

The xDS listener (`internal/xds/listener.go`) is the opposite: ECDS requires HTTP/2, so it negotiates `h2` and `http/1.1` and caps concurrent streams (`h2MaxConcurrentStreams`) to bound Rapid Reset exposure. Do not apply the metrics-server ALPN override there.

### RBAC changes require manifest regeneration

When adding or modifying `+kubebuilder:rbac` markers, you must regenerate and sync:
```bash
make manifests generate helm.sync
```
For cluster tests, also redeploy: `make deploy`.

## Cleanup passes

Use this process when the task is to remove redundant tests, comments, docs or dead code, or to simplify code structure. It does not apply to ordinary changes.

- Find candidates with these tools, and name the ones used in the pull request:
  - [`deslop-please`](https://github.com/deterministic-machines/deslop-please) (`--lang go`) for structure: module cycles, tangles, field leaks, shallow modules, long files. A change must not add diagnostics. Fix a diagnostic by deciding which module owns what; do not move code only to silence it.
  - The `code-simplifier` plugin ([anthropics/claude-plugins-official](https://github.com/anthropics/claude-plugins-official)) and Claude Code's built-in `simplify` skill, when available, for duplicated and over-complex code.
  - `improve-codebase-architecture` from [mattpocock/skills](https://github.com/mattpocock/skills) for module-level candidates.
  - If a tool is not available, apply its criteria by reading the code.
- These tools propose; they prove nothing. Write the findings as a report first and wait for a maintainer to approve the scope before editing. Re-verify each finding on the current tree before applying it.
- Remove or merge a test only with proof: mutate the code it guards and confirm that a remaining test fails. Reading two tests side by side is not proof. When tests merge into a table, keep every distinct input and assertion.
- Keep comments that give a reason the code cannot show: an invariant, a security reason, a Kubernetes or Istio constraint.
- Not cleanup candidates: the rules under "Rules that must not be relaxed" and their tests, generated files (see "Source of truth and generation pipeline"), and CRD fields, flags and Helm values, which are API.

## Integration test framework

### Scenario pattern (mandatory)

All integration tests must use the framework `Scenario` pattern - never reimplement port-forwarding or cleanup logic directly:
```go
s := fw.NewScenario(t)
ns := s.GenerateNamespace("my-test")
s.Step("apply manifests")
s.ApplyManifest(ns, "path/to/manifest.yaml")
s.Step("verify behavior")
```

### Key helpers
- `s.OnCleanup(fn)` - LIFO cleanup, automatic via `t.Cleanup`
- `s.ProxyToGateway(ns, name)` - HTTP testing against a gateway
- `s.ProxyToPod(ns, selector, port)` - port-forward to arbitrary pods
- `framework.DefaultTimeout` / `framework.DefaultInterval` - never hardcode durations

### Skip validation annotations
- RuleSources: `waf.k8s.coraza.io/rule-validation: "false"` - skips per-source Coraza rule validation (also emitted by `kubectl coraza generate coreruleset --skip-validation-rulesource`); patch-only fragments (`SecRuleUpdate*` / `SecRuleRemove*` only) are accepted without this annotation via `IsPatchOnlyFragment` in validation
- RuleSets: `waf.k8s.coraza.io/skip-unsupported-rules-check: "true"` - prevents degrading on unsupported rules
