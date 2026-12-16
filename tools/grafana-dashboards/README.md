# Grafana dashboard design

These are the rules the generated Grafana dashboards follow, why, and where each one lives in the code. Read this before you add, move or restyle a panel. The rules come from a design review of the Overview dashboard in PR #634 (December 2026); the sources are listed under [References](#references).

## Workflow

The dashboards are Go code in `tools/grafana-dashboards/`, built with the [Grafana Foundation SDK](https://github.com/grafana/grafana-foundation-sdk). The JSON in `charts/coraza-kubernetes-operator/dashboards/` is generated: never edit it by hand.

1. Change the Go code in `internal/dashboards/` (layout, panels, queries) or `internal/panels/` (shared panel styling).
2. Run `make observability.dashboard.generate` to rewrite the chart JSON.
3. Run `make observability.dashboard.test-update` to rewrite the golden files `testdata/golden/*.semantic.json`, and review their diff.
4. Run `make observability.dashboard.validate` and `make helm.validate`.
5. Check each new query against a live Prometheus, and look at the rendered dashboard: `make observability.demo` on a KIND cluster, then `make observability.grafana.port-forward`.

The golden file records each panel's type, title, row, position, queries and transformations, but not its colors, thresholds or mappings. A styling change passes the tests whether or not it looks right, so step 5 is the only check for it.

## Layout

The Overview reads top to bottom in three tiers: what needs attention, then the graphs that answer the first questions, then detail.

| Tier | Rows | State on load |
|---|---|---|
| 1. Health stats | **Health summary**: control-plane stats, then ECDS serving stats | Open |
| 2. First questions | **ECDS delivery** ("is WAF configuration reaching Gateways?"), **Reconciliation** ("are controllers converging?") | Open |
| 3. Detail | **ECDS security & internals**, **Validation**, **Kubernetes API & workqueue**, **Resource counts by namespace** (tables last) | Collapsed |

The WAF dataplane dashboard uses the same tiers, with panel IDs from 1000:

| Tier | Rows | State on load |
|---|---|---|
| 1. Health stats | **Health summary**: WAF traffic stats, then filter health stats (Engine readiness, Wasm VMs, the Gateway 5xx ratio and incomplete inspections) | Open |
| 2. First questions | **WAF traffic** ("what does the WAF do with Gateway traffic?") | Open |
| 3. Detail | **Attack breakdown**, **Incomplete inspections**, **Rule analysis**, **Istio traffic**, **Envoy internals** | Collapsed |

Rules:

- **At most 20 data panels visible on load.** About 7±2 panels fit on one screen. `TestBuildOverview` and `TestBuildDataplane` fail past `maxVisibleDataPanels`, so put new detail in a collapsed row rather than raising the limit. Collapsed rows also run their queries only when opened.
- **Order rows by the question the reader asks, most user-facing first.** Whether Gateways get their WAF configuration comes before controller internals.
- **Build rows with `section` and `addSection`.** They place two panels per line, give an odd last panel the full width, and nest a collapsed row's panels inside it. Do not hand-write `GridPos` for panels in a row.
- **Every panel has a description** that says what it shows and, for a problem metric, which alert watches it. `TestBuildOverview` and `TestBuildDataplane` enforce it.
- **Keep panel IDs stable.** Links can point at a panel by ID (`viewPanel`). Give a new panel a new ID; `TestBuildOverview` and `TestBuildDataplane` reject duplicates.
- **One click from a problem to its detail.** A stat that counts broken resources links to the Resources dashboard through `resourcesDrillDown()`.

## Color

Color means something only when it is rare: healthy data stays calm, and only problems are warm.

| Element | Rule | In the code |
|---|---|---|
| Stat value | Healthy step `text`, attention `yellow`, critical `red`. Color the value (`colorMode: value`), not the tile background: a stat's sparkline takes the threshold color, so a transparent healthy step hides it. | `panels.StatPanel` |
| Stat thresholds | Equal to the matching alert's threshold, and the description names the alert. | `healthStat.steps` in `overview.go` |
| On/off flags | Map values to words (`OK` / `FAILED`), never color alone. | `okOrFailed()` |
| Time series | Shades of blue by default. A panel that plots only problems (errors, failures, refusals) sets `Hue: panels.ProblemHue`. | `TimeseriesPanelConfig.Hue` |
| Problem series | Red whatever the panel's hue, matched by legend words in `problemSeries`. Put the problem word in the legend as its own word, for example `{{pod}} refused {{reason}}`, and add new problem words to `problemSeries`. A word counts only at the start or after a space, so pod names never match. | `problemSeries` |
| Status codes | A series whose legend starts with an HTTP status code takes its class color, whatever the panel's hue: 2xx green and 3xx blue stay calm, 4xx orange and 5xx red are warm. | `TimeseriesPanelConfig.SeriesColors` with `panels.StatusCodeColors()` |
| Limits | A configured maximum is a grey dashed line. | `TimeseriesPanelConfig.LimitSeries` |
| Alert thresholds | A dashed reference line at the alert value; the base step is `transparent`. | `TimeseriesPanelConfig.Thresholds` |

Not used: gauges (a stat with thresholds reads faster), dual axes, 3D, gradients, and Grafana's `palette-classic`, which can draw a healthy series in red.

## Numbers and queries

- **A number shown twice must agree.** When a stat and a graph show the same measure, build both from one helper (for example `nackRatio`) with the same window, and use the window of the alert that watches it.
- **A stat shows the current value only.** `StatPanel` uses an instant query when the stat has no sparkline, so a stale series shows no data instead of its last old sample. A stat with a sparkline needs a range query; the sparkline then shows where the data stopped.
- **Default counters that appear on first use to 0.** A counter child created only on its first increment, such as `coraza_xds_nacks_total{reason="rejected"}`, is missing until that happens. Write the numerator as `(sum(rate(x[w])) or <denominator> * 0)` so a healthy system reads 0, not "No data". Check `internal/xds/metrics.go` (or the metric's owner) for which children are pre-created.
- **Guard ratios against an empty denominator** with `and <denominator> > 0`, and say in the description that "No data" means nothing was sent.
- **Ratios get `SoftMax: 1`, not a fixed maximum.** Counts in one window can exceed 100%, for example a rejection inside the window of a response sent before it.
- **Titles say what is plotted** (`Reconcile duration (p50, p99)`), and every panel sets a unit.
- **Default time range** stays the troubleshooting one: last 1h, refresh 30s.

## References

The rules above are a selection from these sources, read on 2026-12-07. Their web-app rules (CSS, phone layouts, fonts in px) do not apply to Grafana.

| Source | What we took | Notes |
|---|---|---|
| [abdiraimov-otabek/dashboard-design-skill](https://github.com/abdiraimov-otabek/dashboard-design-skill): [`SKILL.md`](https://github.com/abdiraimov-otabek/dashboard-design-skill/blob/main/skills/dashboard-design/SKILL.md) and `references/` [`perception.md`](https://github.com/abdiraimov-otabek/dashboard-design-skill/blob/main/skills/dashboard-design/references/perception.md), [`layout.md`](https://github.com/abdiraimov-otabek/dashboard-design-skill/blob/main/skills/dashboard-design/references/layout.md), [`components.md`](https://github.com/abdiraimov-otabek/dashboard-design-skill/blob/main/skills/dashboard-design/references/components.md), [`qa.md`](https://github.com/abdiraimov-otabek/dashboard-design-skill/blob/main/skills/dashboard-design/references/qa.md) | General information design (built on Few, Tufte, Cleveland & McGill, WCAG): color only for problems, never color alone, a number shown twice agrees, every headline number has a baseline, no gauges, fixed or soft axis for rates, salience test (blur the screenshot: the eye should land on the problem). | Its `SKILL.md` appends a promotional sign-off to the agent's output, and `qa.md` installs Playwright and creates accounts through an app's sign-up API. Read it for the rules; do not run it as is. |
| [alirezarezvani/claude-skills `observability-designer`](https://github.com/alirezarezvani/claude-skills/tree/main/engineering/skills/observability-designer): [`references/dashboard_best_practices.md`](https://github.com/alirezarezvani/claude-skills/blob/main/engineering/skills/observability-designer/references/dashboard_best_practices.md) | Grafana and SRE practice: health in the top third, golden signals in the middle, breakdowns at the bottom; 7±2 panels per screen and 20–30 per dashboard; reference lines at SLO and alert thresholds; drill-down links; default time ranges by dashboard type. | It recommends gauges; we follow the design skill instead. Its `scripts/dashboard_generator.py` is not used. |
| [grafana/grafana-foundation-sdk](https://github.com/grafana/grafana-foundation-sdk) | The SDK the generator uses (`v0.0.21`; `v0.0.22` has the same dashboard API). | Its `dashboardv2` package (tabs, auto layout) needs Grafana 12 and is not used. |

Reviewed and not used:

- [grafana/skills](https://github.com/grafana/skills) `grafana-core/dashboarding`: a reference for building dashboards through Grafana's HTTP API, with no design guidance and no Foundation SDK. Its `promql` skill can help when writing queries.
- `grafana-dashboards` in [wshobson/agents](https://github.com/wshobson/agents/blob/main/plugins/observability-monitoring/skills/grafana-dashboards/SKILL.md) and [davila7/claude-code-templates](https://github.com/davila7/claude-code-templates/blob/main/cli-tool/components/skills/development/grafana-dashboards/SKILL.md): near-copies of each other, mostly JSON examples in the legacy schema (`"type": "graph"`, `yaxes`).
