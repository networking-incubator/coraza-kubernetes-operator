# Development

Guide for developing the Coraza Kubernetes Operator (CKO).

> **Note**: See also: [CONTRIBUTING.md](CONTRIBUTING.md).

# Development Environment

A Kubernetes In Docker (KIND) cluster setup is provided. This will deploy
Istio (to provide a `Gateway`) and deploy the Coraza Kubernetes Operator.

> **Note**: Development and testing can be done on any Kubernetes cluster.

## Setup

Build your current changes:

```bash
make all
```

Create the cluster:

```bash
make cluster.kind
```

> **Note**: The Makefile auto-detects whether to use `docker` or `podman`. Docker is preferred.
> Override with `CONTAINER_TOOL` if needed. Export the overide for
> subsequent invocations:
>
> ```bash
> export CONTAINER_TOOL=podman
> make cluster.kind
> ```
>
> `KIND_EXPERIMENTAL_PROVIDER` is derived automatically from the container runtime.
>
> **macOS with Podman**: Ensure the Podman machine is running (`podman machine start`).

> **KNOWN PODMAN LIMITATIONS**
> - Running with `podman` will not deploy *MetalLB* correctly. (to be fixed)
>   - Workaround: use cluster gateway's internal domain name instead of its LoadBalancer IP.
> - Podman rootless network isolation prevents connections from the host.
>   - Workaround: curl from inside cluster, e.g. `kubectl create job curl --image quay.io/curl/curl:latest -- curl http://coraza-gateway-istio.integration-tests.svc.cluster.local/` then `kubectl logs jobs/curl`.

This will have built the operator with your current changes and loaded the
operator image into the cluster, and started the operator in the
`coraza-system` namespace.

When you make changes to the controllers and want to test them, you can just
run it again and it will rebuild, load and deploy:

```bash
make cluster.kind
```

When you're done, you can destroy the cluster with:

```bash
make clean.cluster.kind
```

# Testing

## Test Suites

### Unit Tests

Run all unit tests:

```bash
make test
```

Run unit tests with coverage:

```bash
make test.coverage
```

This generates a `coverage.out` file and displays per-package and total coverage statistics.

### Integration Tests

Run integration tests (requires a KIND cluster - see [Setup](#setup)):

```bash
make test.integration
```

A clean checkout only carries the 8-byte `internal/assets/plugin.wasm` fixture. Enforcement
tests need a real module, and `cluster.kind` builds the operator image from the working tree,
so build and bundle one **before** creating the cluster (this is what CI does):

```bash
make wasm.plugin WASM_CRS=0
make wasm.bundle WASM_MODULE=.cache/wasm/envoy_coraza.wasm WASM_CRS=0
make cluster.kind
# An existing cluster keeps its old pod: the chart uses imagePullPolicy IfNotPresent.
kubectl --context kind-coraza-kubernetes-operator-integration -n coraza-system \
  rollout restart deployment/coraza-kubernetes-operator
```

Adjust the context and release names if you overrode `KIND_CLUSTER_NAME` or
`HELM_RELEASE_NAME`. Restore the committed fixture afterwards with
`git checkout internal/assets`.

These tests validate the operator's behavior on a live cluster, including:
- Engine and RuleSet reconciliation
- Gateway attachment and configuration
- Multiple gateways and engines scenarios
- Live RuleSource mutations

Environment variables:
- `KIND_CLUSTER_NAME` - Name of the KIND cluster to use (default: `coraza-kubernetes-operator-integration`)
- `ISTIO_VERSION` - Istio version for testing (default: from Makefile)
- `GOMAXPROCS` - Maximum number of OS threads for Go's runtime; also sets the default for `-parallel` (concurrent `t.Parallel()` tests). (default: CPU core count)

### Conformance Tests

Run CoreRuleSet conformance tests using the [go-ftw](https://github.com/coreruleset/go-ftw) framework (often run a KIND cluster - see [Setup](#setup)):

```bash
make test.conformance
```

This will:
1. Download CoreRuleSet (version specified by `CORERULESET_VERSION`)
2. Generate RuleSource manifests with test rules included
3. Deploy a test Gateway with the full CoreRuleSet
4. Run FTW (Framework for Testing WAFs) tests against it

**Environment Variables:**

- `CORERULESET_VERSION` - CoreRuleSet version to test (default: `v4.31.0`)
- `CONFORMANCE_EXTRA_FLAGS` - Additional flags passed to the test (e.g., `OUTPUT_FORMAT=github`)
- `INCLUDE_TESTS` - Regex pattern to filter which tests to run (e.g., `"920100.*"` to run only rule 920100 tests)
- `IGNORE_TEST_MANIFEST_ERRORS` - Boolean to ignore FTW test parsing errors (default: `false`)
- `OUTPUT_FORMAT` - Output format for test results: `quiet` (default), `github`, `json`
- `OUTPUT_FILE` - File path to write test output (default: stdout)

**Examples:**

```bash
# Run only tests matching a specific rule ID
CONFORMANCE_EXTRA_FLAGS='INCLUDE_TESTS="920100.*"' make test.conformance

# Run with GitHub Actions-formatted output
CONFORMANCE_EXTRA_FLAGS='OUTPUT_FORMAT=github' make test.conformance

# Run specific tests and save output to file
CONFORMANCE_EXTRA_FLAGS='INCLUDE_TESTS="920.*" OUTPUT_FILE=results.txt' make test.conformance

# Ignore test manifest parsing errors
CONFORMANCE_EXTRA_FLAGS='IGNORE_TEST_MANIFEST_ERRORS=true' make test.conformance
```

### E2E Tests

Run end-to-end tests (requires a KIND cluster - see [Setup](#setup)):

```bash
make test.e2e
```

These tests validate complete user workflows on a live cluster.

Environment variables:
- `GOMAXPROCS` - Maximum number of OS threads for Go's runtime; also sets the default for `-parallel` (concurrent `t.Parallel()` tests). (default: CPU core count)

### Tools Tests

Run tests for auxiliary tools (e.g., grafana-dashboards):

```bash
make test.tools
```

## Integration Test Framework

The `test/framework/` package provides structured integration test utilities.
See [`test/framework/README.md`](test/framework/README.md) for the full API
reference.

A test scenario manages its own namespaces, resources, and port-forwards with
automatic cleanup:

```go
func TestExample(t *testing.T) {
    s := fw.NewScenario(t)

    s.CreateNamespace("my-test")
    s.CreateRuleSource("my-test", "rules", `SecRuleEngine On
SecRule ARGS "@contains attack" "id:1,phase:2,deny,status:403"`)
    s.CreateRuleSet("my-test", "ruleset", []string{"rules"}, nil)
    s.CreateGateway("my-test", "gateway")
    s.ExpectGatewayProgrammed("my-test", "gateway")

    s.CreateEngine("my-test", "engine", framework.EngineOpts{
        RuleSetName: "ruleset",
        GatewayName: "gateway",
    })
    s.ExpectEngineReady("my-test", "engine")

    gw := s.ProxyToGateway("my-test", "gateway")
    gw.ExpectBlocked("/?q=attack")
    gw.ExpectAllowed("/?q=safe")
}
```

Example scenarios for the v0.2.0 validation issues live in `test/integration/`:

- `coreruleset_test.go` - CoreRuleSet compatibility (#12)
- `multiple_gateways_test.go` - Multiple Gateways (#13)
- `multi_engine_gateway_test.go` - Multiple Engines + Gateways (#52)
- `reconcile_test.go` - Reconciliation of live RuleSet/RuleSource mutations

# Working with CoreRuleSet

The project includes tools for testing and development with the OWASP CoreRuleSet.

> **Important**: This project does **not** provide, maintain or support CoreRuleSet rules.
> We support deploying and enforcing CoreRuleSet (or any SecLang-compatible rules),
> but users must supply their own rulesets. The tools below are for **testing and
> development purposes only**.

## Downloading CoreRuleSet

Download a specific version of CoreRuleSet for testing:

```bash
make coraza.coreruleset.download
```

This downloads and extracts the CoreRuleSet to `tmp/coreruleset/`.

Environment variables:
- `CORERULESET_VERSION` - Version to download (default: `v4.31.0`)

## Generating RuleSource Manifests

Generate Kubernetes RuleSource manifests from CoreRuleSet rules for testing:

```bash
make coraza.generaterules
```

This runs `kubectl-coraza` (`go run ./cmd/kubectl-coraza generate coreruleset` via the Makefile) to:
1. Download CoreRuleSet (if not already present)
2. Process each `.conf` file in the rules directory (non-recursive, same as before)
3. Generate a RuleSource for each rule file
4. Generate a RuleData for `.data` files
5. Create a RuleSet resource referencing RuleSources via `spec.sources` and RuleData via `spec.data`
6. Output everything to `tmp/rules/rules.yaml`

Conformance CI runs `make coreruleset.verify-parity`, which regenerates that manifest with `--include-test-rule --ignore-unsupported-rules=none --skip-validation-rulesource=request-999-common-exceptions-after` (see the `coreruleset.verify-parity` target in the Makefile) and checks `sha256sum` against `tools/corerulesetgen/testdata/coreruleset_parity.sha256`. After bumping `CORERULESET_VERSION` or changing generator output, refresh the checksum with `make coreruleset.verify-parity` (it will fail until you run `sha256sum tmp/rules/rules.yaml` and replace the hash line in `tools/corerulesetgen/testdata/coreruleset_parity.sha256`).

Install the plugin for ad hoc use: build `bin/kubectl-coraza` (`make build`) and ensure it is on your `PATH` as `kubectl-coraza` so `kubectl coraza …` resolves it ([plugin discovery](https://kubernetes.io/docs/tasks/extend-kubectl/kubectl-plugins/)).

**Environment Variables:**

- `CORERULESET_EXTRA_FLAGS` - Additional flags passed through to the generator

**Generator flags** (also available as `kubectl coraza generate coreruleset …`):

- `--rules-dir` - Rules directory (required)
- `--version` - CoreRuleSet version (required); accepts `4.24.1` and `v4.24.1`
- `--ignore-rules` - Comma-separated rule IDs to exclude (e.g. `942100,980130`)
- `--ignore-pmFromFile` - Strip rules containing `@pmFromFile` (not supported by Coraza WASM paths)
- `--ignore-unsupported-rules` - Profile to drop WASM-unsupported rule IDs (`wasm` default; `none` for full CRS)
- `--skip-validation-rulesource` - Comma-separated RuleSource names to annotate with `rule-validation: "false"`
- `--include-test-rule` - Append the X-CRS-Test block to the bundled `base-rules` RuleSource
- `--ruleset-name`, `--namespace` / `-n`, `--data-source-name`, `--name-prefix`, `--name-suffix`
- `--dry-run=client` - Same stdout output; stderr notes dry-run (no cluster writes are performed in either case)
- `--skip-size-check` - Override the plugin’s approximate per-RuleSource size guard (avoid unless necessary)

The version is normalized (leading `v` stripped) and validated before use.

**Examples:**

```bash
# Generate rules excluding specific rule IDs
make CORERULESET_EXTRA_FLAGS="--ignore-rules 942100,980130" coraza.generaterules

# Generate rules ignoring @pmFromFile directives
make CORERULESET_EXTRA_FLAGS="--ignore-pmFromFile" coraza.generaterules

# Generate rules with test rule included (used by conformance tests)
make CORERULESET_EXTRA_FLAGS="--include-test-rule" coraza.generaterules

# Combine multiple flags
make CORERULESET_EXTRA_FLAGS="--include-test-rule --ignore-pmFromFile" coraza.generaterules

# Direct invocation (stdout only)
go run ./cmd/kubectl-coraza generate coreruleset --rules-dir /path/to/coreruleset/rules --version 4.24.1
```

## Deploying CoreRuleSet for Testing

Deploy the generated CoreRuleSet to your test cluster:

```bash
make coraza.coreruleset
```

This will:
1. Generate the rules (via `make coraza.generaterules`)
2. Delete existing rules in the target namespace
3. Apply the new rules

Environment variables:
- `NAMESPACE` - Target namespace for deployment (default: `default`)

**Example:**

```bash
# Deploy to a specific namespace
make NAMESPACE=my-namespace coraza.coreruleset
```

# Building Custom WASM Plugins

The operator uses the `envoy-coraza` Proxy-Wasm filter built from
[`coraza-rs`](https://github.com/networking-incubator/coraza-rs), which runs inside
Envoy/Istio. The operator itself stays a Go project; building the plugin does not
change the Go version required to build the operator.

## Prerequisites

- **Rust**: the `coraza-rs` commit pins its toolchain in `rust-toolchain.toml`
  (currently 1.99.1); `rustup` installs it on first build.
- **Rust target**: `wasm32-wasip1` (`rustup target add wasm32-wasip1`).
- **Binaryen**: `make wasm.plugin` downloads the pinned release into `.cache/` and
  verifies its published SHA-256. It links the WASI stubs in `hack/wasi-stub.wat`,
  which Envoy releases before 1.40 need (Istio 1.31 ships Envoy 1.39).
- **CRS (demo only)**: `make wasm.crs` fetches the OWASP CRS release pinned in
  coraza-rs's `envoy-coraza/crs.pin` and builds with `embed-crs`. This needs
  `curl`, `tar`, and `sha256sum` (or `shasum`). The release build uses
  `WASM_CRS=0` and has no embedded CRS; `crs/...` includes then fail.

None of the above is needed for `make demo`: it downloads the published
`coraza-rs` artifact (see below).

## Prebuilt Artifacts

`coraza-rs` publishes the `envoy-coraza` WASM filter for each release:

```bash
make wasm.release              # coraza-rs.wasm (no CRS)
make wasm.release WASM_CRS=1   # coraza-rs-crs.wasm (embedded CRS)
```

`wasm.release` downloads `WASM_RELEASE_VERSION` from the coraza-rs releases,
verifies the pinned digest (a re-uploaded asset fails, it does not get
bundled), and runs `wasm.bundle`. `make demo` uses this path by default. Set
`WASM_RELEASE_VERSION` and the matching `WASM_RELEASE_SHA256` together when
bumping.

## Building from Source

The pinned commit is `CORAZA_RS_VERSION` in the `Makefile`. Build it with:

```bash
make wasm.plugin
```

This clones or fetches the pinned commit into `.cache/coraza-rs`, builds
`envoy-coraza` with Cargo for `wasm32-wasip1`, links the WASI stubs, and writes
`.cache/wasm/envoy_coraza.wasm`. It does not embed CRS. To build the demo module
with CRS, use `make wasm.crs`. To build a local checkout instead:

```bash
make wasm.plugin CORAZA_RS_DIR=/path/to/coraza-rs CORAZA_RS_VERSION=<local-commit>
make wasm.crs CORAZA_RS_DIR=/path/to/coraza-rs CORAZA_RS_VERSION=<local-commit>
```

The targets read the checkout through `git archive` and never modify it.
`git archive` exports the named commit, so **uncommitted edits in the checkout
are not built**: commit them first. `CORAZA_RS_VERSION` defaults to the pinned
coraza-rs commit, which may not exist in a branch checkout.

Bundle the artifact into the operator and verify it:

```bash
make wasm.bundle WASM_MODULE=.cache/wasm/envoy_coraza.wasm
make wasm.verify
```

`make wasm.crs` already bundles its build with `WASM_CRS=1`; skip the command
above for that flow. If you bundle a CRS-enabled module another way, pass
`WASM_CRS=1` so the manifest keeps its `crs_version` instead of recording
`none` and making the operator reject `crs/...` includes.

`wasm.bundle` overwrites `internal/assets/plugin.wasm` and
`internal/assets/plugin.manifest.yaml`; the committed fixture is restored with
`git checkout internal/assets`. Do not commit the built module.

## Using a Custom Module

Serve the built module from a plain HTTPS endpoint that does not redirect (Envoy
rejects redirecting asset URLs), then set both fields on the Engine:

```yaml
spec:
  driver:
    type: wasm
    wasm:
      url: "https://files.example.com/coraza-rs/envoy-coraza-custom.wasm"
      sha256: "<64 lowercase hex characters>"
```

The URL must be HTTPS and the digest must match the served bytes. The Gateway verifies the
asset host only against the operator's xDS CA, so the endpoint must present a certificate
chain signed by that CA and negotiate TLS 1.3; public-CA hosts are not trusted yet.

## Testing Custom WASM Plugins

`make demo` downloads the published module and bundles it before creating the
cluster; `make demo WASM_SOURCE=build` builds it from source instead. To test
any artifact, bundle it first and run the deployment targets without
`wasm.plugin`:

Default (non-CRS) bundle:

```bash
make wasm.bundle WASM_MODULE=/path/to/envoy_coraza.wasm
```

For a CRS-enabled artifact, run exactly one of these instead of the default
command:

```bash
# Option A: read crs.pin from a coraza-rs checkout
make wasm.bundle WASM_MODULE=/path/to/envoy_coraza.wasm WASM_CRS=1 CORAZA_RS_DIR=/path/to/coraza-rs
```

```bash
# Option B: pass the CRS release directly
make wasm.bundle WASM_MODULE=/path/to/envoy_coraza.wasm WASM_CRS=1 WASM_CRS_VERSION=<crs-version>
```

After the bundle command you selected:

```bash
make wasm.verify
make cluster.kind
kubectl --context kind-coraza-kubernetes-operator-integration -n coraza-system \
  rollout restart deployment/coraza-kubernetes-operator
```

# Additional Development Workflows

## Linting

Run the Go linter:

```bash
make lint
```

Auto-fix linting issues:

```bash
make lint.fix
```

Verify linter configuration:

```bash
make lint.config
```

## Source of Truth & Generation Pipeline

The project has several layers of generated artifacts. Understanding what is
the source of truth for each layer avoids editing the wrong file.

```
  Go types (api/)
       │
       │  controller-gen
       ▼
  config/crd/bases/*.yaml   CRDs
  config/rbac/role.yaml     ClusterRole
       │
       │  helm.sync (make helm.sync)
       ▼
  charts/.../crds/          copied from config/crd/bases/
  charts/.../clusterrole    rules injected from config/rbac/role.yaml
       │
       │  generate_bundle.py (make bundle)
       ▼
  bundle/manifests/         CSV, CRDs, extra manifests
  bundle/metadata/          OLM annotations
  bundle/bundle.Dockerfile
       │
       │  docker build (make bundle.build)
       ▼
  Bundle image              pushed to registry
       │
       │  opm render (inside catalog docker build)
       ▼
  Catalog image             serves rendered bundles to OLM
```

| What you want to change | Edit this (source of truth) | Then run |
|---|---|---|
| CRD fields, validation, status | `api/**/*_types.go` | `make manifests` then `make helm.sync` |
| RBAC permissions | `//+kubebuilder:rbac` markers in controllers | `make manifests` then `make helm.sync` |
| Helm chart templates (Deployment, Service, etc.) | `charts/.../templates/*.yaml` | nothing - these are the source |
| Helm chart values | `charts/.../values.yaml` | nothing - this is the source |
| OLM CSV metadata (description, icon, links) | `bundle/base/csv-template.yaml` | `make bundle` |
| OperatorHub `ci.yaml` (reviewers, update graph mode) | `bundle/base/ci.yaml` | `make bundle` |
| OLM catalog channel/versions | `catalog/.../catalog.yaml` | `make catalog.update` to add a version |

**Do not edit directly** (these are regenerated):
- `config/crd/bases/*.yaml` - regenerated by `controller-gen`
- `config/rbac/role.yaml` - regenerated by `controller-gen`
- `charts/.../crds/*.yaml` - copied from `config/crd/bases/`
- `bundle/manifests/` - regenerated by `generate_bundle.py`
- `bundle/ci.yaml` - copy of `bundle/base/ci.yaml` produced by `make bundle`

## Code Generation

Generate code from CRDs and controllers:

```bash
make generate
```

Generate Kubernetes manifests (CRDs, RBAC, etc.):

```bash
make manifests
```

## CRD compatibility gate

CRD changes are checked for backwards compatibility with
[crdify](https://github.com/kubernetes-sigs/crdify) (tracked in
[networking-incubator/waf-planning#7](https://github.com/networking-incubator/waf-planning/issues/7)).
Pull requests that make incompatible changes to the CRDs in `config/crd/bases/`
fail CI. To run the same check locally against a git ref (branch, tag or SHA):

```bash
CRDIFY_BASE_SHA=origin/main make crdify.check
```

The enforced policy lives in `crdify.yaml` at the repository root, and the
crdify version is pinned in `tools/crdify/go.mod`. If a change intentionally
breaks the API (a coordinated breaking-change release), apply the
`breaking-change` label to the pull request: CI runs the check report-only
and the log documents what breaks. Adding or removing the label does not
re-run CI by itself: close and reopen the pull request, or push, so CI
re-evaluates it.

## Helm Chart

Lint the Helm chart:

```bash
make helm.lint
```

Render Helm templates locally:

```bash
make helm.template
```

Sync generated CRDs to the Helm chart:

```bash
make helm.sync-crds
```

Sync all generated resources (CRDs + RBAC):

```bash
make helm.sync
```

## Environment Variables Reference

| Variable | Description | Default |
|----------|-------------|---------|
| `VERSION` | Version tag for builds | `dev` |
| `IMAGE_REGISTRY` | Registry and org prefix for all images | `ghcr.io/networking-incubator` |
| `CONTROLLER_MANAGER_CONTAINER_IMAGE` | Full operator image reference | `$(IMAGE_REGISTRY)/coraza-kubernetes-operator:v0.0.0-dev` |
| `KIND_CLUSTER_NAME` | KIND cluster name for tests | `coraza-kubernetes-operator-integration` |
| `ISTIO_VERSION` | Istio version for deployment | `1.30.3` |
| `METALLB_VERSION` | MetalLB version for KIND | `0.16.1` |
| `CORERULESET_VERSION` | CoreRuleSet version | `v4.31.0` |
| `CORAZA_WASM_IMAGE` | WASM plugin image for tests | (See `test/framework/resources.go`) |
| `NAMESPACE` | Target namespace for deployments | `default` |

# Releasing

See [RELEASE.md](RELEASE.md).
