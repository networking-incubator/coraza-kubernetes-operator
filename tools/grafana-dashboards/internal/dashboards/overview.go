package dashboards

import (
	"github.com/grafana/grafana-foundation-sdk/go/dashboard"
	"github.com/grafana/grafana-foundation-sdk/go/text"

	"github.com/networking-incubator/coraza-kubernetes-operator/tools/grafana-dashboards/internal/panels"
	"github.com/networking-incubator/coraza-kubernetes-operator/tools/grafana-dashboards/internal/prom"
)

type healthStat struct {
	title       string
	expr        string
	description string
	unit        string
	steps       []panels.ThresholdStep
}

// BuildOverview generates the full Overview dashboard.
func BuildOverview() (dashboard.Dashboard, error) {
	builder := overviewBaseBuilder()
	addOverviewIntro(builder)
	addHealthSummary(builder)
	addReconciliation(builder)
	addValidation(builder)
	addKubernetesAPI(builder)
	addECDSServing(builder)
	addResourceCounts(builder)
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

func addHealthSummary(builder *dashboard.DashboardBuilder) {
	builder.WithRow(dashboard.NewRowBuilder("Health summary").
		Id(2).
		GridPos(dashboard.GridPos{H: 1, W: 24, X: 0, Y: 3}),
	)

	health := []healthStat{
		{
			title:       "Engines not ready",
			expr:        "coraza:engines_not_ready:count",
			description: "Recording rule from PrometheusRule. Count of Engines where Ready != True.",
			unit:        "none",
			steps:       []panels.ThresholdStep{{Color: "green"}, {Value: floatPtr(1), Color: "red"}},
		},
		{
			title:       "RuleSets not ready",
			expr:        "coraza:rulesets_not_ready:count",
			description: "Recording rule from PrometheusRule.",
			unit:        "none",
			steps:       []panels.ThresholdStep{{Color: "green"}, {Value: floatPtr(1), Color: "red"}},
		},
		{
			title:       "RuleSources degraded",
			expr:        "coraza:rulesources_degraded:count",
			description: "Recording rule from PrometheusRule. RuleSources in Degraded condition.",
			unit:        "none",
			steps: []panels.ThresholdStep{
				{Color: "green"},
				{Value: floatPtr(1), Color: "yellow"},
				{Value: floatPtr(2), Color: "red"},
			},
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
				{Color: "green"},
				{Value: floatPtr(0.01), Color: "yellow"},
				{Value: floatPtr(0.1), Color: "red"},
			},
		},
	}

	addStatRow(builder, health, 3, 4)
	addStatRow(builder, ecdsHealth(), 53, 8)
}

// ecdsHealth is the serving-plane stat row. Thresholds match the alerts.
func ecdsHealth() []healthStat {
	verified := []panels.ThresholdStep{{Color: "red"}, {Value: floatPtr(1), Color: "green"}}
	return []healthStat{
		{
			title:       "Gateway streams",
			expr:        "sum(coraza_xds_streams_active)",
			description: "Registered ECDS streams across all replicas. 0 means no Gateway proxy is subscribed to WAF configuration.",
			unit:        "none",
			steps:       []panels.ThresholdStep{{Color: "blue"}},
		},
		{
			title: "Stream saturation",
			expr: "max(max by (namespace, pod) (coraza_xds_streams_admitted) / " +
				"max by (namespace, pod) (coraza_xds_max_streams > 0))",
			description: "Highest share of --xds-max-streams admitted on any replica. CorazaXDSStreamSaturation fires above 80% for 10m.",
			unit:        "percentunit",
			steps: []panels.ThresholdStep{
				{Color: "green"},
				{Value: floatPtr(0.8), Color: "yellow"},
				{Value: floatPtr(0.95), Color: "red"},
			},
		},
		{
			title: "NACK ratio",
			expr: `sum(rate(coraza_xds_nacks_total{reason="rejected"}[10m])) / ` +
				"sum(rate(coraza_xds_responses_total[10m])) " +
				"and sum(rate(coraza_xds_responses_total[10m])) > 0",
			description: "Rejected NACKs per ECDS response over 10m, all replicas. No data when nothing was sent. CorazaXDSConfigurationRejected fires above 50% on a replica.",
			unit:        "percentunit",
			steps: []panels.ThresholdStep{
				{Color: "green"},
				{Value: floatPtr(0.1), Color: "yellow"},
				{Value: floatPtr(0.5), Color: "red"},
			},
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
				{Value: floatPtr(30), Color: "green"},
			},
		},
		{
			title:       "WASM manifest verified",
			expr:        "min(coraza_bundled_manifest_verified)",
			description: "1 when every replica verified its bundled WASM module against the manifest digest. A replica that did not is not Ready.",
			unit:        "none",
			steps:       verified,
		},
		{
			title:       "Serving certificate verified",
			expr:        "min(coraza_xds_serving_cert_verified and coraza_xds_ca_not_after_seconds > 0)",
			description: "1 when the CA bundle every replica cached verifies its serving certificate. Replicas that have not loaded both yet are left out, so no data until one has.",
			unit:        "none",
			steps:       verified,
		},
	}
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
			GridPos:     dashboard.GridPos{H: 4, W: w, X: uint32(i) * w, Y: y},
		}))
	}
}

func addReconciliation(builder *dashboard.DashboardBuilder) {
	const y uint32 = 12
	builder.WithRow(dashboard.NewRowBuilder("Reconciliation").
		Id(9).
		GridPos(dashboard.GridPos{H: 1, W: 24, X: 0, Y: y}),
	)

	controllerFilter := `{controller=~"ruleset|engine|rulesource"}`

	builder.WithPanel(panels.TimeseriesPanel(panels.TimeseriesPanelConfig{
		ID:          10,
		Title:       "Reconcile rate",
		Description: "Reconciles per second by controller and result.",
		Unit:        "ops",
		GridPos:     dashboard.GridPos{H: 8, W: 12, X: 0, Y: y + 1},
		Queries: []prom.QuerySpec{{
			Expr:   `sum by (controller, result) (rate(controller_runtime_reconcile_total` + controllerFilter + `[5m]))`,
			Legend: "{{controller}} {{result}}",
		}},
	}))

	builder.WithPanel(panels.TimeseriesPanel(panels.TimeseriesPanelConfig{
		ID:      11,
		Title:   "Reconcile errors",
		Unit:    "ops",
		GridPos: dashboard.GridPos{H: 8, W: 12, X: 12, Y: y + 1},
		Queries: []prom.QuerySpec{{
			Expr:   `sum by (controller) (rate(controller_runtime_reconcile_errors_total` + controllerFilter + `[5m]))`,
			Legend: "{{controller}}",
		}},
	}))

	builder.WithPanel(panels.TimeseriesPanel(panels.TimeseriesPanelConfig{
		ID:      12,
		Title:   "Reconcile duration p99",
		Unit:    "s",
		GridPos: dashboard.GridPos{H: 8, W: 12, X: 0, Y: y + 9},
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
	}))

	builder.WithPanel(panels.TimeseriesPanel(panels.TimeseriesPanelConfig{
		ID:      13,
		Title:   "Workqueue depth",
		GridPos: dashboard.GridPos{H: 8, W: 12, X: 12, Y: y + 9},
		Queries: []prom.QuerySpec{{
			Expr:   `workqueue_depth{name=~"ruleset|engine|rulesource"}`,
			Legend: "{{name}}",
		}},
	}))
}

func addValidation(builder *dashboard.DashboardBuilder) {
	const y uint32 = 29
	builder.WithRow(dashboard.NewRowBuilder("Validation").
		Id(14).
		GridPos(dashboard.GridPos{H: 1, W: 24, X: 0, Y: y}),
	)

	builder.WithPanel(panels.TimeseriesPanel(panels.TimeseriesPanelConfig{
		ID:          15,
		Title:       "RuleSource validation rate",
		Description: "RuleSource validations per second by outcome (valid=Coraza parse succeeded, invalid=parse failed, skipped=annotation or patch-only).",
		Unit:        "ops",
		GridPos:     dashboard.GridPos{H: 8, W: 12, X: 0, Y: y + 1},
		Queries: []prom.QuerySpec{{
			Expr:   "sum by (outcome) (rate(coraza_rulesource_validations_total[5m]))",
			Legend: "{{outcome}}",
		}},
	}))

	builder.WithPanel(panels.TimeseriesPanel(panels.TimeseriesPanelConfig{
		ID:          16,
		Title:       "RuleSet validation rate",
		Description: "RuleSet aggregate validations per second (valid=Coraza parse succeeded; does not imply Ready).",
		Unit:        "ops",
		GridPos:     dashboard.GridPos{H: 8, W: 12, X: 12, Y: y + 1},
		Queries: []prom.QuerySpec{{
			Expr:   "sum by (outcome) (rate(coraza_ruleset_validations_total[5m]))",
			Legend: "{{outcome}}",
		}},
	}))

	builder.WithPanel(panels.TimeseriesPanel(panels.TimeseriesPanelConfig{
		ID:          17,
		Title:       "RuleSource validation duration",
		Description: "RuleSource validation latency by outcome.",
		Unit:        "s",
		GridPos:     dashboard.GridPos{H: 8, W: 12, X: 0, Y: y + 9},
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
	}))

	builder.WithPanel(panels.TimeseriesPanel(panels.TimeseriesPanelConfig{
		ID:          18,
		Title:       "RuleSet validation duration",
		Description: "RuleSet aggregate validation latency by outcome.",
		Unit:        "s",
		GridPos:     dashboard.GridPos{H: 8, W: 12, X: 12, Y: y + 9},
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
	}))
}

func addKubernetesAPI(builder *dashboard.DashboardBuilder) {
	const y uint32 = 46
	builder.WithRow(dashboard.NewRowBuilder("Kubernetes API & workqueue").
		Id(29).
		GridPos(dashboard.GridPos{H: 1, W: 24, X: 0, Y: y}),
	)

	nameFilter := `{name=~"ruleset|engine|rulesource"}`

	builder.WithPanel(panels.TimeseriesPanel(panels.TimeseriesPanelConfig{
		ID:          30,
		Title:       "API request rate",
		Description: "Kubernetes API request rate by verb and resource (from client-go).",
		Unit:        "reqps",
		GridPos:     dashboard.GridPos{H: 8, W: 12, X: 0, Y: y + 1},
		Queries: []prom.QuerySpec{{
			Expr:   "sum by (verb, resource) (rate(rest_client_requests_total[5m]))",
			Legend: "{{verb}} {{resource}}",
		}},
	}))

	builder.WithPanel(panels.TimeseriesPanel(panels.TimeseriesPanelConfig{
		ID:          31,
		Title:       "API errors (non-2xx)",
		Description: "Non-success API responses by status code.",
		Unit:        "reqps",
		GridPos:     dashboard.GridPos{H: 8, W: 12, X: 12, Y: y + 1},
		Queries: []prom.QuerySpec{{
			Expr:   `sum by (code) (rate(rest_client_requests_total{code!~"2.."}[5m]))`,
			Legend: "{{code}}",
		}},
	}))

	builder.WithPanel(panels.TimeseriesPanel(panels.TimeseriesPanelConfig{
		ID:          32,
		Title:       "API request latency p99",
		Description: "Kubernetes API call latency by verb.",
		Unit:        "s",
		GridPos:     dashboard.GridPos{H: 8, W: 12, X: 0, Y: y + 9},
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
	}))

	builder.WithPanel(panels.TimeseriesPanel(panels.TimeseriesPanelConfig{
		ID:          33,
		Title:       "Workqueue retries",
		Description: "Workqueue retry rate per controller.",
		Unit:        "ops",
		GridPos:     dashboard.GridPos{H: 8, W: 12, X: 12, Y: y + 9},
		Queries: []prom.QuerySpec{{
			Expr:   "sum by (name) (rate(workqueue_retries_total" + nameFilter + "[5m]))",
			Legend: "{{name}}",
		}},
	}))

	builder.WithPanel(panels.TimeseriesPanel(panels.TimeseriesPanelConfig{
		ID:          34,
		Title:       "Longest running processor",
		Description: "Duration of the longest currently-running reconcile per controller.",
		Unit:        "s",
		GridPos:     dashboard.GridPos{H: 8, W: 12, X: 0, Y: y + 17},
		Queries: []prom.QuerySpec{{
			Expr:   "workqueue_longest_running_processor_seconds" + nameFilter,
			Legend: "{{name}}",
		}},
	}))

	builder.WithPanel(panels.TimeseriesPanel(panels.TimeseriesPanelConfig{
		ID:          35,
		Title:       "Unfinished work",
		Description: "Total seconds of unfinished work in the queue per controller.",
		Unit:        "s",
		GridPos:     dashboard.GridPos{H: 8, W: 12, X: 12, Y: y + 17},
		Queries: []prom.QuerySpec{{
			Expr:   "workqueue_unfinished_work_seconds" + nameFilter,
			Legend: "{{name}}",
		}},
	}))
}

func addResourceCounts(builder *dashboard.DashboardBuilder) {
	const y uint32 = 120
	builder.WithRow(dashboard.NewRowBuilder("Resource counts by namespace").
		Id(36).
		GridPos(dashboard.GridPos{H: 1, W: 24, X: 0, Y: y}),
	)

	resourceCounts := []struct {
		title  string
		metric string
		desc   string
	}{
		{"Engines", "coraza_engines", "Current per-namespace engine count (instant; empty when zero)."},
		{"RuleSets", "coraza_rulesets", "Current per-namespace ruleset count (instant; empty when zero)."},
		{"RuleSources", "coraza_rulesources", "Current per-namespace rulesource count (instant; empty when zero)."},
		{"RuleData", "coraza_ruledatas", "Current per-namespace ruledata count (instant; empty when zero)."},
	}

	for i, rc := range resourceCounts {
		builder.WithPanel(panels.ResourceCountTable(panels.ResourceCountTableConfig{
			ID:          uint32(37 + i),
			Title:       rc.title,
			Description: rc.desc,
			Expr:        rc.metric,
			GridPos: dashboard.GridPos{
				H: 6,
				W: 12,
				X: uint32((i % 2) * 12),
				Y: y + 1 + uint32(i/2)*6,
			},
		}))
	}
}

func addECDSServing(builder *dashboard.DashboardBuilder) {
	const y uint32 = 71
	builder.WithRow(dashboard.NewRowBuilder("ECDS serving").
		Id(41).
		GridPos(dashboard.GridPos{H: 1, W: 24, X: 0, Y: y}),
	)

	responses := "sum by (pod) (rate(coraza_xds_responses_total[5m]))"
	series := []panels.TimeseriesPanelConfig{
		{
			Title:       "ECDS streams",
			Description: "Per replica: streams admitted against --xds-max-streams (including authenticated streams not yet subscribed), registered active streams, and the limit.",
			Queries: []prom.QuerySpec{
				{Expr: "sum by (pod) (coraza_xds_streams_admitted)", Legend: "{{pod}} admitted"},
				{Expr: "sum by (pod) (coraza_xds_streams_active)", Legend: "{{pod}} active"},
				{Expr: "sum by (pod) (coraza_xds_max_streams)", Legend: "{{pod}} max"},
			},
		},
		{
			Title:       "ECDS responses, ACKs and NACKs",
			Description: "Discovery responses sent, and client acknowledgements and rejections. NACK reason=ignored is a stale or repeated rejection.",
			Unit:        "ops",
			Queries: []prom.QuerySpec{
				{Expr: responses, Legend: "{{pod}} responses"},
				{Expr: "sum by (pod) (rate(coraza_xds_acks_total[5m]))", Legend: "{{pod}} ACK"},
				{Expr: "sum by (pod, reason) (rate(coraza_xds_nacks_total[5m]))", Legend: "{{pod}} NACK {{reason}}"},
			},
		},
		{
			Title:       "ECDS NACK ratio",
			Description: "Rejected NACKs per response sent. Brief rejections are normal while a new Gateway pod caches the WASM module; a sustained ratio is not.",
			Unit:        "percentunit",
			Queries: []prom.QuerySpec{{
				Expr:   `sum by (pod) (rate(coraza_xds_nacks_total{reason="rejected"}[5m])) / ` + responses + " and " + responses + " > 0",
				Legend: "{{pod}}",
			}},
		},
		{
			Title:       "Refusals and stream-limit rejections",
			Description: "Requests and streams the listener refused or reset, by reason, and streams refused by a concurrency limit (global, per pod, per ServiceAccount or per namespace).",
			Unit:        "ops",
			Queries: []prom.QuerySpec{
				{Expr: "sum by (pod, reason) (rate(coraza_xds_refusals_total[5m]))", Legend: "{{pod}} {{reason}}"},
				{Expr: "sum by (pod) (rate(coraza_xds_stream_limit_rejections_total[5m]))", Legend: "{{pod}} stream limit"},
			},
		},
		{
			Title:       "Stream opens and closes by cause",
			Description: "Registered streams opened, including reconnects, and registered streams that ended, by cause.",
			Unit:        "ops",
			Queries: []prom.QuerySpec{
				{Expr: "sum by (pod) (rate(coraza_xds_stream_reconnects_total[5m]))", Legend: "{{pod}} opened"},
				{Expr: "sum by (pod, cause) (rate(coraza_xds_stream_closes_total[5m]))", Legend: "{{pod}} closed {{cause}}"},
			},
		},
		{
			Title:       "Authentication",
			Description: "Streams authenticated, authentication and authorization failures by result, and attempts refused by the per-peer failure limit.",
			Unit:        "ops",
			Queries: []prom.QuerySpec{
				{Expr: "sum by (pod) (rate(coraza_xds_auth_successes_total[5m]))", Legend: "{{pod}} success"},
				{Expr: "sum by (pod, result) (rate(coraza_xds_auth_failures_total[5m]))", Legend: "{{pod}} failure {{result}}"},
				{Expr: "sum by (pod) (rate(coraza_xds_auth_throttled_total[5m]))", Legend: "{{pod}} throttled"},
			},
		},
		{
			Title:       "TokenReview latency",
			Description: "Duration of each TokenReview attempt. The top bucket is 5s, the fixed TokenReview timeout, so timed-out attempts land only in +Inf and a quantile that reaches them reads 5s.",
			Unit:        "s",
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
		},
		{
			Title:       "Publication lag",
			Description: "Age of the oldest accepted configuration each replica has not reproduced. It also grows, on every replica, while an edit waits for or was refused acceptance; serving stays correct then.",
			Unit:        "s",
			Queries: []prom.QuerySpec{{
				Expr:   "max by (pod) (coraza_xds_publication_lag_seconds)",
				Legend: "{{pod}}",
			}},
		},
		{
			Title:       "Reconstruction failures",
			Description: "Hash mismatches: the locally rendered artifact did not match the accepted record (content, rendering schema, binary, failure policy), as while an edit awaits acceptance or replicas run different versions. Cold: accepted configurations a restarted or new replica could not rebuild within its readiness deadline (5m increase).",
			Queries: []prom.QuerySpec{
				{Expr: "sum by (pod) (increase(coraza_xds_hash_mismatch_total[5m]))", Legend: "{{pod}} hash mismatch"},
				{Expr: "sum by (pod) (increase(coraza_xds_cold_reconstruction_failures_total[5m]))", Legend: "{{pod}} cold reconstruction"},
			},
		},
		{
			Title:       "WASM asset requests",
			Description: "WASM module downloads served by the xDS listener, by HTTP status code.",
			Unit:        "reqps",
			Queries: []prom.QuerySpec{{
				Expr:   "sum by (code) (rate(coraza_wasm_asset_requests_total[5m]))",
				Legend: "{{code}}",
			}},
		},
		{
			Title:       "xDS certificate days to expiry",
			Description: "Days until the loaded serving certificate and the CA chain that verifies it expire, per replica.",
			Unit:        "d",
			Queries: []prom.QuerySpec{
				{Expr: "(min by (pod) (coraza_xds_serving_cert_not_after_seconds > 0) - time()) / 86400", Legend: "{{pod}} serving certificate"},
				{Expr: "(min by (pod) (coraza_xds_ca_not_after_seconds > 0) - time()) / 86400", Legend: "{{pod}} CA"},
			},
		},
	}

	for i, cfg := range series {
		cfg.ID = uint32(42 + i)
		cfg.GridPos = dashboard.GridPos{H: 8, W: 12, X: uint32((i % 2) * 12), Y: y + 1 + uint32(i/2)*8}
		if i == len(series)-1 && i%2 == 0 {
			cfg.GridPos.W = 24
		}
		builder.WithPanel(panels.TimeseriesPanel(cfg))
	}
}

func floatPtr(v float64) *float64 {
	return &v
}
