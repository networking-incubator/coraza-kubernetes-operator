package dashboards

import (
	"strconv"

	cog "github.com/grafana/grafana-foundation-sdk/go/cog"
	"github.com/grafana/grafana-foundation-sdk/go/common"
	"github.com/grafana/grafana-foundation-sdk/go/dashboard"
	"github.com/grafana/grafana-foundation-sdk/go/text"

	"github.com/networking-incubator/coraza-kubernetes-operator/tools/grafana-dashboards/internal/panels"
	"github.com/networking-incubator/coraza-kubernetes-operator/tools/grafana-dashboards/internal/prom"
)

// The Overview reads top to bottom: health stats, then the time series that
// answer "is WAF configuration reaching Gateways?" and "are controllers
// converging?", then collapsed rows for internals and breakdowns.

type healthStat struct {
	title       string
	expr        string
	description string
	unit        string
	steps       []panels.ThresholdStep
	graph       common.BigValueGraphMode
	mappings    []dashboard.ValueMapping
	links       []cog.Builder[dashboard.DashboardLink]
}

// healthEndY is the first line below the two health stat rows.
const healthEndY uint32 = 12

// BuildOverview generates the full Overview dashboard.
func BuildOverview() (dashboard.Dashboard, error) {
	builder := overviewBaseBuilder()
	addOverviewIntro(builder)
	addHealthSummary(builder)
	y := healthEndY
	for _, s := range []section{
		ecdsDelivery(),
		reconciliation(),
		ecdsInternals(),
		validation(),
		kubernetesAPI(),
		resourceCounts(),
	} {
		y = addSection(builder, s, y)
	}
	return builder.Build()
}

func addOverviewIntro(builder *dashboard.DashboardBuilder) {
	builder.WithPanel(text.NewPanelBuilder().
		Id(1).
		Title("").
		GridPos(dashboard.GridPos{H: 3, W: 24, X: 0, Y: 0}).
		Mode(text.TextModeMarkdown).
		Content(
			"Control-plane health for the Coraza Kubernetes Operator. " +
				"Use **Resource drill-down** (top-right link) for per-CR troubleshooting. " +
				"Alerts are defined in the Helm `PrometheusRule` when enabled.",
		),
	)
}

// Stat thresholds: the healthy step is "text", so only a value that needs
// attention takes a color.
func addHealthSummary(builder *dashboard.DashboardBuilder) {
	builder.WithRow(dashboard.NewRowBuilder("Health summary").
		Id(2).
		GridPos(dashboard.GridPos{H: 1, W: 24, X: 0, Y: 3}),
	)

	drillDown := func() []cog.Builder[dashboard.DashboardLink] {
		return []cog.Builder[dashboard.DashboardLink]{resourcesDrillDown()}
	}
	health := []healthStat{
		{
			title:       "Engines not ready",
			expr:        "coraza:engines_not_ready:count",
			description: "Recording rule from PrometheusRule. Count of Engines where Ready != True. Open Resource drill-down to find them.",
			unit:        "none",
			steps:       []panels.ThresholdStep{{Color: "text"}, {Value: floatPtr(1), Color: "red"}},
			links:       drillDown(),
		},
		{
			title:       "RuleSets not ready",
			expr:        "coraza:rulesets_not_ready:count",
			description: "Recording rule from PrometheusRule. Count of RuleSets where Ready != True. Open Resource drill-down to find them.",
			unit:        "none",
			steps:       []panels.ThresholdStep{{Color: "text"}, {Value: floatPtr(1), Color: "red"}},
			links:       drillDown(),
		},
		{
			title:       "RuleSources degraded",
			expr:        "coraza:rulesources_degraded:count",
			description: "Recording rule from PrometheusRule. RuleSources in Degraded condition. Open Resource drill-down to find them.",
			unit:        "none",
			steps: []panels.ThresholdStep{
				{Color: "text"},
				{Value: floatPtr(1), Color: "yellow"},
				{Value: floatPtr(2), Color: "red"},
			},
			links: drillDown(),
		},
		{
			title: "Reconcile error ratio",
			expr: "(sum(rate(controller_runtime_reconcile_errors_total" +
				"{controller=~\"ruleset|engine|rulesource\"}[5m])) / " +
				"sum(rate(controller_runtime_reconcile_total" +
				"{controller=~\"ruleset|engine|rulesource\"}[5m]))) " +
				"and sum(rate(controller_runtime_reconcile_total" +
				"{controller=~\"ruleset|engine|rulesource\"}[5m])) > 0",
			description: "Ratio of reconcile errors to total reconciles (5m rate).",
			unit:        "percentunit",
			steps: []panels.ThresholdStep{
				{Color: "text"},
				{Value: floatPtr(0.01), Color: "yellow"},
				{Value: floatPtr(0.1), Color: "red"},
			},
			graph: common.BigValueGraphModeArea,
		},
	}

	addStatRow(builder, health, 3, 4)
	addStatRow(builder, ecdsHealth(), 53, 8)
}

// ecdsHealth is the serving-plane stat row. Thresholds match the alerts.
func ecdsHealth() []healthStat {
	verified := []panels.ThresholdStep{{Color: "red"}, {Value: floatPtr(1), Color: "text"}}
	return []healthStat{
		{
			title:       "Gateway streams",
			expr:        "sum(coraza_xds_streams_active)",
			description: "Registered ECDS streams across all replicas. 0 means no Gateway proxy is subscribed to WAF configuration.",
			unit:        "none",
			steps:       []panels.ThresholdStep{{Color: "text"}},
			graph:       common.BigValueGraphModeArea,
		},
		{
			title: "Stream saturation",
			expr: "max(max by (namespace, pod) (coraza_xds_streams_admitted) / " +
				"max by (namespace, pod) (coraza_xds_max_streams > 0))",
			description: "Highest share of --xds-max-streams admitted on any replica. CorazaXDSStreamSaturation fires above 80% for 10m.",
			unit:        "percentunit",
			steps: []panels.ThresholdStep{
				{Color: "text"},
				{Value: floatPtr(0.8), Color: "yellow"},
				{Value: floatPtr(0.95), Color: "red"},
			},
			graph: common.BigValueGraphModeArea,
		},
		{
			title:       "NACK ratio",
			expr:        nackRatio("", 10),
			description: "Rejected NACKs per ECDS response over 10m, all replicas: the window the ECDS NACK ratio graph and CorazaXDSConfigurationRejected use. No data when nothing was sent. The alert fires when a replica stays above 50% for 15m while rejections continue (one in the last 2m), so a high value after rejections stopped does not fire it.",
			unit:        "percentunit",
			steps: []panels.ThresholdStep{
				{Color: "text"},
				{Value: floatPtr(0.1), Color: "yellow"},
				{Value: floatPtr(0.5), Color: "red"},
			},
			graph: common.BigValueGraphModeArea,
		},
		{
			title: "Certificate days to expiry",
			expr: "(min({__name__=~\"coraza_xds_serving_cert_not_after_seconds|coraza_xds_ca_not_after_seconds\"} > 0) " +
				"- time()) / 86400",
			description: "Days until the first xDS serving certificate or CA on any replica expires. CorazaXDSCertificateExpiringSoon fires below 30.",
			unit:        "d",
			steps: []panels.ThresholdStep{
				{Color: "red"},
				{Value: floatPtr(7), Color: "yellow"},
				{Value: floatPtr(30), Color: "text"},
			},
		},
		{
			title:       "WASM manifest verified",
			expr:        "min(coraza_bundled_manifest_verified)",
			description: "OK when every replica verified its bundled WASM module against the manifest digest. A replica that did not is not Ready.",
			unit:        "none",
			steps:       verified,
			mappings:    okOrFailed(),
		},
		{
			title:       "Serving certificate verified",
			expr:        "min(coraza_xds_serving_cert_verified and coraza_xds_ca_not_after_seconds > 0)",
			description: "OK when the CA bundle every replica cached verifies its serving certificate. Replicas that have not loaded both yet are left out, so no data until one has.",
			unit:        "none",
			steps:       verified,
			mappings:    okOrFailed(),
		},
	}
}

// okOrFailed shows 1 and 0 as words, so the state does not rely on color.
func okOrFailed() []dashboard.ValueMapping {
	idx0, idx1 := int32(0), int32(1)
	return []dashboard.ValueMapping{{ValueMap: &dashboard.ValueMap{
		Type: dashboard.MappingTypeValueToText,
		Options: map[string]dashboard.ValueMappingResult{
			"0": {Text: cog.ToPtr("FAILED"), Index: &idx0},
			"1": {Text: cog.ToPtr("OK"), Index: &idx1},
		},
	}}}
}

// nackRatio is rejected NACKs per response over window minutes. by is a
// "by (...)" clause, or empty for all replicas. The stat and the graph share
// it so they cannot disagree. The rejected series exists only after a first
// rejection, so the numerator defaults to 0 wherever responses were sent.
func nackRatio(by string, window int) string {
	w := "[" + strconv.Itoa(window) + "m]"
	responses := "sum " + by + "(rate(coraza_xds_responses_total" + w + "))"
	return "(sum " + by + `(rate(coraza_xds_nacks_total{reason="rejected"}` + w + ")) or " + responses + " * 0) / " +
		responses + " and " + responses + " > 0"
}

// addStatRow lays stats out side by side across the full width at row y.
func addStatRow(builder *dashboard.DashboardBuilder, stats []healthStat, firstID, y uint32) {
	w := uint32(24 / len(stats))
	for i, stat := range stats {
		builder.WithPanel(panels.StatPanel(panels.StatPanelConfig{
			ID:          firstID + uint32(i),
			Title:       stat.title,
			Description: stat.description,
			Expr:        stat.expr,
			Unit:        stat.unit,
			Steps:       stat.steps,
			GraphMode:   stat.graph,
			Mappings:    stat.mappings,
			Links:       stat.links,
			GridPos:     dashboard.GridPos{H: 4, W: w, X: uint32(i) * w, Y: y},
		}))
	}
}

// section is one dashboard row. Expanded rows answer the first questions; the
// rest start collapsed, so the first screen stays short and their queries run
// only when opened.
type section struct {
	id        uint32
	title     string
	collapsed bool
	height    uint32
	panels    []placed
}

// placed builds a panel at the grid position its section gives it.
type placed func(dashboard.GridPos) cog.Builder[dashboard.Panel]

func series(cfg panels.TimeseriesPanelConfig) placed {
	return func(pos dashboard.GridPos) cog.Builder[dashboard.Panel] {
		cfg.GridPos = pos
		return panels.TimeseriesPanel(cfg)
	}
}

// addSection adds s at line y, two panels per line with an odd last panel at
// full width, and returns the line of the next row. A collapsed row holds its
// panels, so it takes one line.
func addSection(builder *dashboard.DashboardBuilder, s section, y uint32) uint32 {
	row := dashboard.NewRowBuilder(s.title).Id(s.id).GridPos(dashboard.GridPos{H: 1, W: 24, X: 0, Y: y})
	built := make([]cog.Builder[dashboard.Panel], len(s.panels))
	for i, p := range s.panels {
		pos := dashboard.GridPos{H: s.height, W: 12, X: uint32(i%2) * 12, Y: y + 1 + uint32(i/2)*s.height}
		if i == len(s.panels)-1 && i%2 == 0 {
			pos.W = 24
		}
		built[i] = p(pos)
	}
	if s.collapsed {
		for _, p := range built {
			row.WithPanel(p)
		}
		builder.WithRow(row)
		return y + 1
	}
	builder.WithRow(row)
	for _, p := range built {
		builder.WithPanel(p)
	}
	return y + 1 + uint32((len(s.panels)+1)/2)*s.height
}

// ecdsDelivery answers "is WAF configuration reaching Gateways?".
func ecdsDelivery() section {
	return section{id: 41, title: "ECDS delivery", height: 8, panels: []placed{
		series(panels.TimeseriesPanelConfig{
			ID:          42,
			Title:       "ECDS streams",
			Description: "Per replica: streams admitted against --xds-max-streams (including authenticated streams not yet subscribed) and registered active streams. The grey dashed line is the limit.",
			LimitSeries: "/ max$/",
			Queries: []prom.QuerySpec{
				{Expr: "sum by (pod) (coraza_xds_streams_admitted)", Legend: "{{pod}} admitted"},
				{Expr: "sum by (pod) (coraza_xds_streams_active)", Legend: "{{pod}} active"},
				{Expr: "sum by (pod) (coraza_xds_max_streams)", Legend: "{{pod}} max"},
			},
		}),
		series(panels.TimeseriesPanelConfig{
			ID:          43,
			Title:       "ECDS responses, ACKs and NACKs",
			Description: "Discovery responses sent, and client acknowledgements and rejections. NACK reason=ignored is a stale or repeated rejection.",
			Unit:        "ops",
			Queries: []prom.QuerySpec{
				{Expr: "sum by (pod) (rate(coraza_xds_responses_total[5m]))", Legend: "{{pod}} responses"},
				{Expr: "sum by (pod) (rate(coraza_xds_acks_total[5m]))", Legend: "{{pod}} ACK"},
				{Expr: "sum by (pod, reason) (rate(coraza_xds_nacks_total[5m]))", Legend: "{{pod}} NACK {{reason}}"},
			},
		}),
		series(panels.TimeseriesPanelConfig{
			ID:          44,
			Title:       "ECDS NACK ratio (10m)",
			Description: "Rejected NACKs per response sent over 10m. The dashed line is the 50% ratio threshold of CorazaXDSConfigurationRejected, which also needs a rejection in the last 2m and holds for 15m, so a high ratio after rejections stopped does not fire it. The ratio can pass 100% when responses sent before the window are rejected inside it. Brief rejections are normal while a new Gateway pod caches the WASM module; a sustained ratio is not.",
			Unit:        "percentunit",
			Hue:         panels.ProblemHue,
			SoftMax:     floatPtr(1),
			Thresholds:  []panels.ThresholdStep{{Color: "transparent"}, {Value: floatPtr(0.5), Color: "red"}},
			Queries:     []prom.QuerySpec{{Expr: nackRatio("by (pod) ", 10), Legend: "{{pod}}"}},
		}),
		series(panels.TimeseriesPanelConfig{
			ID:          49,
			Title:       "Publication lag",
			Description: "Age of the oldest accepted configuration each replica has not reproduced; the dashed line is CorazaXDSPublicationLagging's 5m threshold. It also grows, on every replica, while an edit waits for or was refused acceptance; serving stays correct then.",
			Unit:        "s",
			Thresholds:  []panels.ThresholdStep{{Color: "transparent"}, {Value: floatPtr(300), Color: "red"}},
			Queries:     []prom.QuerySpec{{Expr: "max by (pod) (coraza_xds_publication_lag_seconds)", Legend: "{{pod}}"}},
		}),
		series(panels.TimeseriesPanelConfig{
			ID:          46,
			Title:       "Stream opens and closes by cause",
			Description: "Registered streams opened, including reconnects, and registered streams that ended, by cause.",
			Unit:        "ops",
			Queries: []prom.QuerySpec{
				{Expr: "sum by (pod) (rate(coraza_xds_stream_reconnects_total[5m]))", Legend: "{{pod}} opened"},
				{Expr: "sum by (pod, cause) (rate(coraza_xds_stream_closes_total[5m]))", Legend: "{{pod}} closed {{cause}}"},
			},
		}),
		series(panels.TimeseriesPanelConfig{
			ID:           51,
			Title:        "WASM asset requests",
			Description:  "WASM module downloads served by the xDS listener, by HTTP status code. Each line takes its status class color: 2xx green, 3xx blue, 4xx orange.",
			Unit:         "reqps",
			SeriesColors: panels.StatusCodeColors(),
			Queries:      []prom.QuerySpec{{Expr: "sum by (code) (rate(coraza_wasm_asset_requests_total[5m]))", Legend: "{{code}}"}},
		}),
	}}
}

// reconciliation answers "are controllers converging?".
func reconciliation() section {
	controllerFilter := `{controller=~"ruleset|engine|rulesource"}`
	return section{id: 9, title: "Reconciliation", height: 8, panels: []placed{
		series(panels.TimeseriesPanelConfig{
			ID:          10,
			Title:       "Reconcile rate",
			Description: "Reconciles per second by controller and result.",
			Unit:        "ops",
			Queries: []prom.QuerySpec{{
				Expr:   `sum by (controller, result) (rate(controller_runtime_reconcile_total` + controllerFilter + `[5m]))`,
				Legend: "{{controller}} {{result}}",
			}},
		}),
		series(panels.TimeseriesPanelConfig{
			ID:          11,
			Title:       "Reconcile errors",
			Description: "Reconcile errors per second by controller. A sustained rate is a controller that cannot converge; CorazaReconcileErrorRateHigh alerts on it.",
			Unit:        "ops",
			Hue:         panels.ProblemHue,
			Queries: []prom.QuerySpec{{
				Expr:   `sum by (controller) (rate(controller_runtime_reconcile_errors_total` + controllerFilter + `[5m]))`,
				Legend: "{{controller}}",
			}},
		}),
		series(panels.TimeseriesPanelConfig{
			ID:          12,
			Title:       "Reconcile duration (p50, p99)",
			Description: "Reconcile latency by controller: median and 99th percentile.",
			Unit:        "s",
			Queries: []prom.QuerySpec{
				{
					Expr:   `histogram_quantile(0.99, sum by (le, controller) (rate(controller_runtime_reconcile_time_seconds_bucket` + controllerFilter + `[5m])))`,
					Legend: "{{controller}} p99",
				},
				{
					Expr:   `histogram_quantile(0.50, sum by (le, controller) (rate(controller_runtime_reconcile_time_seconds_bucket` + controllerFilter + `[5m])))`,
					Legend: "{{controller}} p50",
				},
			},
		}),
		series(panels.TimeseriesPanelConfig{
			ID:          13,
			Title:       "Workqueue depth",
			Description: "Items waiting in each controller's workqueue. A depth that keeps growing means reconciles fall behind.",
			Queries: []prom.QuerySpec{{
				Expr:   `workqueue_depth{name=~"ruleset|engine|rulesource"}`,
				Legend: "{{name}}",
			}},
		}),
	}}
}

// ecdsInternals holds serving-plane detail: why streams were refused, how
// authentication behaves, and how long the certificates last.
func ecdsInternals() section {
	return section{id: 59, title: "ECDS security & internals", collapsed: true, height: 8, panels: []placed{
		series(panels.TimeseriesPanelConfig{
			ID:          45,
			Title:       "Refusals and stream-limit rejections",
			Description: "Requests and streams the listener refused or reset, by reason, and streams refused by a concurrency limit (global, per pod, per ServiceAccount or per namespace).",
			Unit:        "ops",
			Hue:         panels.ProblemHue,
			Queries: []prom.QuerySpec{
				{Expr: "sum by (pod, reason) (rate(coraza_xds_refusals_total[5m]))", Legend: "{{pod}} refused {{reason}}"},
				{Expr: "sum by (pod) (rate(coraza_xds_stream_limit_rejections_total[5m]))", Legend: "{{pod}} stream limit"},
			},
		}),
		series(panels.TimeseriesPanelConfig{
			ID:          47,
			Title:       "Authentication",
			Description: "Streams authenticated, authentication and authorization failures by result, and attempts refused by the per-peer failure limit.",
			Unit:        "ops",
			Queries: []prom.QuerySpec{
				{Expr: "sum by (pod) (rate(coraza_xds_auth_successes_total[5m]))", Legend: "{{pod}} success"},
				{Expr: "sum by (pod, result) (rate(coraza_xds_auth_failures_total[5m]))", Legend: "{{pod}} failure {{result}}"},
				{Expr: "sum by (pod) (rate(coraza_xds_auth_throttled_total[5m]))", Legend: "{{pod}} throttled"},
			},
		}),
		series(panels.TimeseriesPanelConfig{
			ID:          48,
			Title:       "TokenReview latency",
			Description: "Duration of each TokenReview attempt; the dashed line is the fixed 5s TokenReview timeout. The top bucket is 5s, so timed-out attempts land only in +Inf and a quantile that reaches them reads 5s.",
			Unit:        "s",
			Thresholds:  []panels.ThresholdStep{{Color: "transparent"}, {Value: floatPtr(5), Color: "red"}},
			Queries: []prom.QuerySpec{
				{
					Expr:   "histogram_quantile(0.99, sum by (le, result) (rate(coraza_xds_token_review_duration_seconds_bucket[5m])))",
					Legend: "{{result}} p99",
				},
				{
					Expr:   "histogram_quantile(0.50, sum by (le, result) (rate(coraza_xds_token_review_duration_seconds_bucket[5m])))",
					Legend: "{{result}} p50",
				},
			},
		}),
		series(panels.TimeseriesPanelConfig{
			ID:          50,
			Title:       "Reconstruction failures",
			Description: "Hash mismatches: the locally rendered artifact did not match the accepted record (content, rendering schema, binary, failure policy), as while an edit awaits acceptance or replicas run different versions. Cold: accepted configurations a restarted or new replica could not rebuild within its readiness deadline (5m increase).",
			Hue:         panels.ProblemHue,
			Queries: []prom.QuerySpec{
				{Expr: "sum by (pod) (increase(coraza_xds_hash_mismatch_total[5m]))", Legend: "{{pod}} hash mismatch"},
				{Expr: "sum by (pod) (increase(coraza_xds_cold_reconstruction_failures_total[5m]))", Legend: "{{pod}} cold reconstruction"},
			},
		}),
		series(panels.TimeseriesPanelConfig{
			ID:          52,
			Title:       "xDS certificate days to expiry",
			Description: "Days until the loaded serving certificate and the CA chain that verifies it expire, per replica; the dashed line is CorazaXDSCertificateExpiringSoon's 30-day threshold.",
			Unit:        "d",
			Thresholds:  []panels.ThresholdStep{{Color: "transparent"}, {Value: floatPtr(30), Color: "orange"}},
			Queries: []prom.QuerySpec{
				{Expr: "(min by (pod) (coraza_xds_serving_cert_not_after_seconds > 0) - time()) / 86400", Legend: "{{pod}} serving certificate"},
				{Expr: "(min by (pod) (coraza_xds_ca_not_after_seconds > 0) - time()) / 86400", Legend: "{{pod}} CA"},
			},
		}),
	}}
}

func validation() section {
	return section{id: 14, title: "Validation", collapsed: true, height: 8, panels: []placed{
		series(panels.TimeseriesPanelConfig{
			ID:          15,
			Title:       "RuleSource validation rate",
			Description: "RuleSource validations per second by outcome (valid=Coraza parse succeeded, invalid=parse failed, skipped=annotation or patch-only).",
			Unit:        "ops",
			Queries: []prom.QuerySpec{{
				Expr:   "sum by (outcome) (rate(coraza_rulesource_validations_total[5m]))",
				Legend: "{{outcome}}",
			}},
		}),
		series(panels.TimeseriesPanelConfig{
			ID:          16,
			Title:       "RuleSet validation rate",
			Description: "RuleSet aggregate validations per second (valid=Coraza parse succeeded; does not imply Ready).",
			Unit:        "ops",
			Queries: []prom.QuerySpec{{
				Expr:   "sum by (outcome) (rate(coraza_ruleset_validations_total[5m]))",
				Legend: "{{outcome}}",
			}},
		}),
		series(panels.TimeseriesPanelConfig{
			ID:          17,
			Title:       "RuleSource validation duration",
			Description: "RuleSource validation latency by outcome.",
			Unit:        "s",
			Queries: []prom.QuerySpec{
				{
					Expr:   "histogram_quantile(0.99, sum by (le, outcome) (rate(coraza_rulesource_validation_duration_seconds_bucket[5m])))",
					Legend: "{{outcome}} p99",
				},
				{
					Expr:   "histogram_quantile(0.50, sum by (le, outcome) (rate(coraza_rulesource_validation_duration_seconds_bucket[5m])))",
					Legend: "{{outcome}} p50",
				},
			},
		}),
		series(panels.TimeseriesPanelConfig{
			ID:          18,
			Title:       "RuleSet validation duration",
			Description: "RuleSet aggregate validation latency by outcome.",
			Unit:        "s",
			Queries: []prom.QuerySpec{
				{
					Expr:   "histogram_quantile(0.99, sum by (le, outcome) (rate(coraza_ruleset_validation_duration_seconds_bucket[5m])))",
					Legend: "{{outcome}} p99",
				},
				{
					Expr:   "histogram_quantile(0.50, sum by (le, outcome) (rate(coraza_ruleset_validation_duration_seconds_bucket[5m])))",
					Legend: "{{outcome}} p50",
				},
			},
		}),
	}}
}

func kubernetesAPI() section {
	nameFilter := `{name=~"ruleset|engine|rulesource"}`
	return section{id: 29, title: "Kubernetes API & workqueue", collapsed: true, height: 8, panels: []placed{
		series(panels.TimeseriesPanelConfig{
			ID:          30,
			Title:       "API request rate",
			Description: "Kubernetes API request rate by verb and resource (from client-go).",
			Unit:        "reqps",
			Queries: []prom.QuerySpec{{
				Expr:   "sum by (verb, resource) (rate(rest_client_requests_total[5m]))",
				Legend: "{{verb}} {{resource}}",
			}},
		}),
		series(panels.TimeseriesPanelConfig{
			ID:           31,
			Title:        "API errors (non-2xx)",
			Description:  "Non-success API responses by status code: 4xx lines are orange and 5xx lines red.",
			Unit:         "reqps",
			Hue:          panels.ProblemHue,
			SeriesColors: panels.StatusCodeColors(),
			Queries: []prom.QuerySpec{{
				Expr:   `sum by (code) (rate(rest_client_requests_total{code!~"2.."}[5m]))`,
				Legend: "{{code}}",
			}},
		}),
		series(panels.TimeseriesPanelConfig{
			ID:          32,
			Title:       "API request latency (p50, p99)",
			Description: "Kubernetes API call latency by verb: median and 99th percentile.",
			Unit:        "s",
			Queries: []prom.QuerySpec{
				{
					Expr:   "histogram_quantile(0.99, sum by (le, verb) (rate(rest_client_request_duration_seconds_bucket[5m])))",
					Legend: "{{verb}} p99",
				},
				{
					Expr:   "histogram_quantile(0.50, sum by (le, verb) (rate(rest_client_request_duration_seconds_bucket[5m])))",
					Legend: "{{verb}} p50",
				},
			},
		}),
		series(panels.TimeseriesPanelConfig{
			ID:          33,
			Title:       "Workqueue retries",
			Description: "Workqueue retry rate per controller.",
			Unit:        "ops",
			Hue:         panels.ProblemHue,
			Queries: []prom.QuerySpec{{
				Expr:   "sum by (name) (rate(workqueue_retries_total" + nameFilter + "[5m]))",
				Legend: "{{name}}",
			}},
		}),
		series(panels.TimeseriesPanelConfig{
			ID:          34,
			Title:       "Longest running processor",
			Description: "Duration of the longest currently-running reconcile per controller.",
			Unit:        "s",
			Queries: []prom.QuerySpec{{
				Expr:   "workqueue_longest_running_processor_seconds" + nameFilter,
				Legend: "{{name}}",
			}},
		}),
		series(panels.TimeseriesPanelConfig{
			ID:          35,
			Title:       "Unfinished work",
			Description: "Total seconds of unfinished work in the queue per controller.",
			Unit:        "s",
			Queries: []prom.QuerySpec{{
				Expr:   "workqueue_unfinished_work_seconds" + nameFilter,
				Legend: "{{name}}",
			}},
		}),
	}}
}

func resourceCounts() section {
	table := func(id uint32, title, metric, desc string) placed {
		return func(pos dashboard.GridPos) cog.Builder[dashboard.Panel] {
			return panels.ResourceCountTable(panels.ResourceCountTableConfig{
				ID: id, Title: title, Description: desc, Expr: metric, GridPos: pos,
			})
		}
	}
	return section{id: 36, title: "Resource counts by namespace", collapsed: true, height: 6, panels: []placed{
		table(37, "Engines", "coraza_engines", "Current per-namespace engine count (instant; empty when zero)."),
		table(38, "RuleSets", "coraza_rulesets", "Current per-namespace ruleset count (instant; empty when zero)."),
		table(39, "RuleSources", "coraza_rulesources", "Current per-namespace rulesource count (instant; empty when zero)."),
		table(40, "RuleData", "coraza_ruledatas", "Current per-namespace ruledata count (instant; empty when zero)."),
	}}
}

func floatPtr(v float64) *float64 {
	return &v
}
