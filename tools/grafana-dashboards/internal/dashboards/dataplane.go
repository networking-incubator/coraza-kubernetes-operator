package dashboards

import (
	cog "github.com/grafana/grafana-foundation-sdk/go/cog"
	"github.com/grafana/grafana-foundation-sdk/go/common"
	"github.com/grafana/grafana-foundation-sdk/go/dashboard"
	"github.com/grafana/grafana-foundation-sdk/go/text"

	"github.com/networking-incubator/coraza-kubernetes-operator/tools/grafana-dashboards/internal/panels"
	"github.com/networking-incubator/coraza-kubernetes-operator/tools/grafana-dashboards/internal/prom"
)

// The WAF dataplane dashboard reads top to bottom: traffic and filter health
// stats, then the time series that answer "what does the WAF do with Gateway
// traffic?", then collapsed rows for attacks, incomplete inspections, rules,
// Gateway traffic and Envoy internals.
// Its panel IDs start at 1000, apart from the other dashboards' ranges.
//
// envoy-coraza publishes no Prometheus metrics. It sets filter state that the
// Engine's coraza-als-<engine> access logger sends to a platform-owned
// collector, which counts the records into coraza_waf_requests_total,
// coraza_waf_blocked_requests_total and coraza_waf_incomplete_inspections_total
// (docs/content/howto/monitoring-waf-traffic.md).
// Istio, Envoy and cAdvisor metrics come from the platform's own scrape.

const (
	// dataplaneHealthEndY is the first line below the two health stat rows.
	dataplaneHealthEndY uint32 = 12

	// dataplaneWindow is the rate window of every dataplane stat and graph.
	dataplaneWindow = "[5m]"

	// wafSelector scopes coraza_waf_* series to the selected Engines. The
	// collector's ServiceMonitor keeps the Engine's namespace in the namespace
	// label only with honorLabels: true.
	wafSelector = `namespace=~"$namespace", engine=~"$engine"`

	// engineReady is the operator's Ready condition of each selected Engine.
	engineReady = `coraza_engine_condition{condition="Ready", namespace=~"$namespace", name=~"$engine"}`

	// workloadLabels are Istio's labels for the workload that sent a request;
	// a Gateway reports as the source of the requests it proxies.
	workloadLabels = "source_workload_namespace, source_workload"

	// gatewayIstioSelector narrows Istio request metrics to the selected
	// Gateways' Deployments, which Istio names <gateway>-<class>.
	gatewayIstioSelector = `reporter="source", source_workload_namespace=~"$namespace", ` +
		`source_workload=~"${gateway}-(${gateway_class})"`

	// gatewayPodSelector narrows per-pod Envoy and cAdvisor metrics to the
	// selected Gateways' pods, <gateway>-<class>-<hash>-<suffix>. The API
	// server cuts a generated name to 58 characters before it appends the
	// suffix, so a long name loses its last dash. From a 58-character
	// Deployment name on, a Gateway name of 52 characters with class istio or
	// 40 with openshift-default, the pod name no longer holds -<class>- and
	// the pods drop out: the documented scrapes attach no Gateway label to
	// select them by instead.
	gatewayPodSelector = `namespace=~"$namespace", pod=~"${gateway}-(${gateway_class})-[^-]+(-[^-]+)?"`

	// longGatewayNote ends the description of every panel built on
	// gatewayPodSelector.
	longGatewayNote = " Pods of a Gateway named with 52 or more characters (40 or more with openshift-default) " +
		"are left out, because Kubernetes cuts their pod names."

	// engineTargets is one series per selected Engine, its Gateway in
	// target_name. The selectors above also match a Gateway of the same name in
	// another selected namespace; joining on (namespace, target_name) keeps
	// only the Gateways the Engines protect. The last 15m bridge an operator
	// restart, when the series is gone until the Engines reconcile again. The
	// same window keeps a Gateway in scope for up to 15m after its Engine is
	// deleted or retargeted: both leave successful scrapes without the series,
	// so the query cannot tell a deletion from a restart.
	engineTargets = `last_over_time(coraza_engine_info{namespace=~"$namespace", name=~"$engine", target_name=~"$gateway"}[15m])`
)

// BuildDataplane generates the WAF dataplane dashboard.
func BuildDataplane() (dashboard.Dashboard, error) {
	builder := dataplaneBaseBuilder()
	addDataplaneIntro(builder)
	addDataplaneHealth(builder)
	y := dataplaneHealthEndY
	for _, s := range []section{
		wafTraffic(),
		attackBreakdown(),
		incompleteInspections(),
		ruleAnalysis(),
		istioTraffic(),
		envoyInternals(),
	} {
		y = addSection(builder, s, y)
	}
	return builder.Build()
}

func addDataplaneIntro(builder *dashboard.DashboardBuilder) {
	builder.WithPanel(text.NewPanelBuilder().
		Id(1000).
		Title("").
		Description("What this dashboard shows, where its metrics come from, and the dashboards it links to.").
		GridPos(dashboard.GridPos{H: 3, W: 24, X: 0, Y: 0}).
		Mode(text.TextModeMarkdown).
		Content(
			"WAF traffic and filter health on the Gateways that Coraza Engines protect. " +
				"Request and block counts come from the WAF access-log collector (`coraza_waf_*`; see the " +
				"*Monitoring WAF traffic* guide), because the bundled envoy-coraza filter publishes no Prometheus " +
				"metrics; the Gateway panels read the platform's own Istio, Envoy and cAdvisor metrics and find " +
				"the Gateways through the operator's Engine metrics and **Gateway class**. Use **Overview** " +
				"(top-right link) for WAF configuration delivery and **Resource drill-down** for per-Engine status.",
		),
	)
}

// addDataplaneHealth adds two stat rows: WAF traffic, then filter health. No
// alert watches the traffic stats, so they stay calm; only a broken Engine or
// filter takes a color.
func addDataplaneHealth(builder *dashboard.DashboardBuilder) {
	builder.WithRow(dashboard.NewRowBuilder("Health summary").
		Id(1001).
		GridPos(dashboard.GridPos{H: 1, W: 24, X: 0, Y: 3}),
	)

	calm := []panels.ThresholdStep{{Color: "text"}}
	traffic := []healthStat{
		{
			title:       "Requests reported",
			expr:        wafRequests("", ""),
			description: "Gateway requests the WAF access logs reported for the selected Engines, per second over 5m. When reports stop, the stat keeps its last value and the sparkline shows where they stopped. No data means nothing was reported in the whole time range (1h by default): no request reached a Gateway whose Engine has observability enabled, or its logs do not reach a collector that Prometheus scrapes.",
			unit:        "reqps",
			steps:       calm,
			graph:       common.BigValueGraphModeArea,
		},
		{
			title:       "Blocked requests",
			expr:        wafOutcome("", "block"),
			description: "Requests the WAF blocked, per second over 5m: the blocked line of Requests by outcome. It reads 0 while requests are reported and none is blocked. The rate misses an Engine's first block, which creates its series: Prometheus first scrapes the new counter at 1.",
			unit:        "reqps",
			steps:       calm,
			graph:       common.BigValueGraphModeArea,
		},
		{
			title:       "Block ratio",
			expr:        blockRatio(""),
			description: "Blocked requests per request reported over 5m, across the selected Engines: the window the Block ratio graph uses. When reports stop, the stat keeps its last value and the sparkline shows where they stopped; No data means no request was reported in the whole time range (1h by default). Passed requests are inferred from access logs, so this is a share of logged Gateway requests.",
			unit:        "percentunit",
			steps:       calm,
			graph:       common.BigValueGraphModeArea,
		},
	}
	filter := []healthStat{
		{
			title:       "Engines not ready",
			expr:        "count(" + engineReady + " != 1) or count(" + engineReady + ") * 0",
			description: "Selected Engines whose Ready condition is not True; their Gateways may not run the latest WAF configuration. It reads 0 while every selected Engine reports Ready, and No data when Prometheus has no Ready condition for them. CorazaEngineNotReady fires when any Engine stays not ready for 5m. Open Resource drill-down to find them.",
			unit:        "none",
			steps:       []panels.ThresholdStep{{Color: "text"}, {Value: floatPtr(1), Color: "red"}},
			links:       []cog.Builder[dashboard.DashboardLink]{resourcesDrillDown()},
		},
		{
			title:       "Wasm VMs per pod (min)",
			expr:        "min(" + wasmVMsByPod() + ")",
			description: "Fewest Wasm VMs on any selected Gateway pod that reports Envoy stats: the lowest line of Wasm VMs per pod. 0 means a pod has not loaded the WAF, so it answers every request with 403, or passes it uninspected under failurePolicy allow. A pod whose Envoy stats are not scraped is not counted, and No data means none is. No chart alert watches it." + longGatewayNote,
			unit:        "none",
			steps:       []panels.ThresholdStep{{Color: "red"}, {Value: floatPtr(1), Color: "text"}},
		},
		{
			title:       "Gateway 5xx ratio",
			expr:        gatewayErrorRatio(""),
			description: "5xx responses per response the selected Gateways sent over 5m, from Istio: the window the Gateway 5xx ratio graph uses. It includes upstream errors and the WAF connector's 501, 502 and 503 refusals, which the WAF metrics count as passed. When the Gateways stop sending, the stat keeps its last value and the sparkline shows where it stopped; No data means they sent nothing in the whole time range (1h by default), or Istio metrics are not scraped.",
			unit:        "percentunit",
			steps:       calm,
			graph:       common.BigValueGraphModeArea,
		},
		{
			title:       "Incomplete inspections",
			expr:        wafIncomplete(""),
			description: "Requests the WAF did not inspect completely, per second over 5m: the lines of Incomplete inspections by Engine together. It reads 0 while requests are reported and none is incomplete; when reports stop, it keeps its last value, and No data means no request was reported in the whole time range (1h by default). It misses streams the WAF finishes after the access-log line, such as cancellations and upstream failures, and traffic the WAF never saw, so 0 does not prove that every request was inspected. With SecRuleEngine Off every request counts. The rate misses an Engine's first incomplete inspection of each reason, which creates the series: Prometheus first scrapes the new counter at 1.",
			unit:        "reqps",
			steps:       calm,
			graph:       common.BigValueGraphModeArea,
		},
	}

	addStatRow(builder, traffic, 1002, 4)
	addStatRow(builder, filter, 1005, 8)
}

// sumBy sums v by labels, a comma-separated list, or into one series when
// labels is empty.
func sumBy(labels, v string) string {
	if labels == "" {
		return "sum (" + v + ")"
	}
	return "sum by (" + labels + ") (" + v + ")"
}

// wafRequests is the rate of requests the WAF access logs reported for the
// selected Engines, summed by labels. matcher, when set, is one more label
// matcher.
func wafRequests(by, matcher string) string {
	selector := wafSelector
	if matcher != "" {
		selector += ", " + matcher
	}
	return sumBy(by, "rate(coraza_waf_requests_total{"+selector+"}"+dataplaneWindow+")")
}

// wafOutcome is the rate of requests with one outcome. An outcome's series
// exists only after its first request, so it defaults to 0 wherever requests
// were reported, and stays empty when no collector reports at all.
func wafOutcome(by, outcome string) string {
	return wafRequests(by, `outcome="`+outcome+`"`) + " or " + wafRequests(by, "") + " * 0"
}

// blockRatio is blocked requests per request reported. The stat and the graph
// share it so they cannot disagree.
func blockRatio(by string) string {
	requests := wafRequests(by, "")
	return "(" + wafOutcome(by, "block") + ") / " + requests + " and " + requests + " > 0"
}

// wafIncomplete is the rate of requests the WAF did not inspect completely,
// shared by the stat and the per-Engine graph. Its series exists only after a
// first incomplete request, so it defaults to 0 wherever requests were
// reported; by takes Engine labels only, which the fallback also carries.
func wafIncomplete(by string) string {
	return sumBy(by, "rate(coraza_waf_incomplete_inspections_total{"+wafSelector+"}"+dataplaneWindow+")") +
		" or " + wafRequests(by, "") + " * 0"
}

// onGatewayWorkloads keeps the series of v, which carry Istio's workload
// labels, whose workload is a selected Gateway in the Engine's namespace.
func onGatewayWorkloads(v string) string {
	return `(label_replace(label_replace(` + v + `, "namespace", "$1", "source_workload_namespace", "(.+)"), ` +
		`"target_name", "$1", "source_workload", "(.+)-(?:${gateway_class})") and on (namespace, target_name) ` +
		engineTargets + `)`
}

// onGatewayPods keeps the series of v, which carry namespace and pod, whose pod
// belongs to a selected Gateway in the Engine's namespace.
func onGatewayPods(v string) string {
	return `(label_replace(` + v + `, "target_name", "$1", "pod", "(.+)-(?:${gateway_class})-[^-]+(?:-[^-]+)?") ` +
		`and on (namespace, target_name) ` + engineTargets + `)`
}

// gatewayResponses is the rate of responses the selected Gateways sent, as
// Istio counts them, summed by labels. matcher, when set, is one more label
// matcher.
func gatewayResponses(by, matcher string) string {
	selector := gatewayIstioSelector
	if matcher != "" {
		selector += ", " + matcher
	}
	inner := workloadLabels
	if by != "" && by != workloadLabels {
		inner += ", " + by
	}
	return sumBy(by, onGatewayWorkloads(sumBy(inner, "rate(istio_requests_total{"+selector+"}"+dataplaneWindow+")")))
}

// gatewayErrorRatio is 5xx responses per response the selected Gateways sent.
// A 5xx series exists only after a first 5xx, so it defaults to 0.
func gatewayErrorRatio(by string) string {
	responses := gatewayResponses(by, "")
	return "(" + gatewayResponses(by, `response_code=~"5.."`) + " or " + responses + " * 0) / " +
		responses + " and " + responses + " > 0"
}

// istioDurationQuantile is a request duration quantile per Gateway workload.
func istioDurationQuantile(q string) string {
	buckets := sumBy("le, "+workloadLabels,
		"rate(istio_request_duration_milliseconds_bucket{"+gatewayIstioSelector+"}"+dataplaneWindow+")")
	return "histogram_quantile(" + q + ", " + sumBy("le, "+workloadLabels, onGatewayWorkloads(buckets)) + ")"
}

// gatewayPodGauge is a gauge's value on each selected Gateway pod. matcher,
// when set, is one more label matcher.
func gatewayPodGauge(metric, matcher string) string {
	selector := gatewayPodSelector
	if matcher != "" {
		selector += ", " + matcher
	}
	return onGatewayPods("max by (namespace, pod) (" + metric + "{" + selector + "})")
}

// gatewayPodIncrease is a counter's increase on each selected Gateway pod.
func gatewayPodIncrease(metric string) string {
	return onGatewayPods(sumBy("namespace, pod", "increase("+metric+"{"+gatewayPodSelector+"}"+dataplaneWindow+")"))
}

// wasmVMsByPod is the Wasm VMs running on each selected Gateway pod. Envoy
// creates the gauge with its first VM, so a pod that never loaded the WAF
// reads 0 through envoy_server_live, which every Envoy has. The stat shows the
// lowest pod and the graph every pod.
func wasmVMsByPod() string {
	return gatewayPodGauge("envoy_wasm_envoy_wasm_runtime_v8_active", "") + " or " +
		gatewayPodGauge("envoy_server_live", "") + " * 0"
}

func countTable(cfg panels.CountTableConfig) placed {
	return func(pos dashboard.GridPos) cog.Builder[dashboard.Panel] {
		cfg.GridPos = pos
		return panels.CountTable(cfg)
	}
}

// wafTraffic answers "what does the WAF do with Gateway traffic?".
func wafTraffic() section {
	return section{id: 1010, title: "WAF traffic", height: 8, panels: []placed{
		series(panels.TimeseriesPanelConfig{
			ID:          1011,
			Title:       "Requests by outcome",
			Description: "Requests the WAF access logs reported for the selected Engines, by outcome (5m rate). Passed is inferred: the collector counts each logged Gateway request without a WAF block as passed, including requests the WAF connector refused, such as 421 for a host no policy covers, and requests it did not inspect. A collector that reports other outcomes adds a line for each.",
			Unit:        "reqps",
			Queries: []prom.QuerySpec{
				{Expr: wafOutcome("", "pass"), Legend: "passed"},
				{Expr: wafOutcome("", "block"), Legend: "blocked"},
				{Expr: wafRequests("outcome", `outcome!~"pass|block"`), Legend: "{{outcome}}"},
			},
		}),
		series(panels.TimeseriesPanelConfig{
			ID:          1012,
			Title:       "Block ratio (5m)",
			Description: "Blocked requests per request reported, per Engine, over 5m; the Block ratio stat is the same ratio across the selected Engines. No data when an Engine reported no request. A rise is an attack, or a rule that started matching legitimate traffic.",
			Unit:        "percentunit",
			Hue:         panels.ProblemHue,
			SoftMax:     floatPtr(1),
			Queries:     []prom.QuerySpec{{Expr: blockRatio("namespace, engine"), Legend: "{{namespace}}/{{engine}}"}},
		}),
		series(panels.TimeseriesPanelConfig{
			ID:          1013,
			Title:       "Requests by Engine",
			Description: "Requests reported per Engine, every outcome together (5m rate). An Engine missing here sends no access logs: check its observability mode, its ObservabilityReady condition and the collector.",
			Unit:        "reqps",
			Queries:     []prom.QuerySpec{{Expr: wafRequests("namespace, engine", ""), Legend: "{{namespace}}/{{engine}}"}},
		}),
		series(panels.TimeseriesPanelConfig{
			ID:          1014,
			Title:       "Blocked requests by Engine",
			Description: "Requests the WAF blocked per Engine (5m rate); together they make the blocked line of Requests by outcome.",
			Unit:        "reqps",
			Hue:         panels.ProblemHue,
			Queries:     []prom.QuerySpec{{Expr: wafOutcome("namespace, engine", "block"), Legend: "{{namespace}}/{{engine}}"}},
		}),
	}}
}

// attackBreakdown splits blocks by what the blocking rule says about the attack.
func attackBreakdown() section {
	blocked := "coraza_waf_blocked_requests_total{" + wafSelector + "}"
	return section{id: 1020, title: "Attack breakdown", collapsed: true, height: 8, panels: []placed{
		series(panels.TimeseriesPanelConfig{
			ID:          1021,
			Title:       "Blocked requests by category",
			Description: "Blocked requests by attack category (5m rate): the lowercase suffix of the blocking rule's first attack- tag, such as sqli, or other. With CRS anomaly scoring the blocking rule is 949110, which has no attack tag, so most blocks read other; a rule that blocks on its own shows its category.",
			Unit:        "reqps",
			Hue:         panels.ProblemHue,
			Queries:     []prom.QuerySpec{{Expr: sumBy("category", "rate("+blocked+dataplaneWindow+")"), Legend: "{{category}}"}},
		}),
		series(panels.TimeseriesPanelConfig{
			ID:          1022,
			Title:       "Blocked requests by severity",
			Description: "Blocked requests by the severity of the blocking rule (5m rate), in lowercase: critical, error, warning and so on. unknown means the rule sets no severity, as CRS 949110 does.",
			Unit:        "reqps",
			Hue:         panels.ProblemHue,
			Queries:     []prom.QuerySpec{{Expr: sumBy("severity", "rate("+blocked+dataplaneWindow+")"), Legend: "{{severity}}"}},
		}),
		countTable(panels.CountTableConfig{
			ID:          1023,
			Title:       "Blocked requests by category and severity",
			Description: "Blocked requests over the dashboard time range by category and severity, largest first; the graphs above say what the labels mean.",
			Expr:        sumBy("category, severity", "increase("+blocked+"[$__range])"),
			Labels:      []string{"category", "severity"},
			CountName:   "Blocked",
		}),
	}}
}

// incompleteInspections splits the requests the WAF did not inspect completely
// by the reason it reported.
func incompleteInspections() section {
	incomplete := "coraza_waf_incomplete_inspections_total{" + wafSelector + "}"
	return section{id: 1060, title: "Incomplete inspections", collapsed: true, height: 8, panels: []placed{
		series(panels.TimeseriesPanelConfig{
			ID:          1061,
			Title:       "Incomplete inspections by reason",
			Description: "Requests the WAF did not inspect completely, by inspection_reason (5m rate): one of the 15 reasons the WAF reports, such as body_partially_inspected for a body cut at SecRequestBodyLimit under ProcessPartial, or engine_off, which SecRuleEngine Off gives every request; other stands for any value outside that set. See the Incomplete inspections stat for what the counter misses.",
			Unit:        "reqps",
			Hue:         panels.ProblemHue,
			Queries:     []prom.QuerySpec{{Expr: sumBy("inspection_reason", "rate("+incomplete+dataplaneWindow+")"), Legend: "{{inspection_reason}}"}},
		}),
		series(panels.TimeseriesPanelConfig{
			ID:          1062,
			Title:       "Incomplete inspections by Engine",
			Description: "Requests the WAF did not inspect completely per Engine (5m rate); together they make the Incomplete inspections stat. An Engine reads 0 while its Gateway reports requests and none is incomplete.",
			Unit:        "reqps",
			Hue:         panels.ProblemHue,
			Queries:     []prom.QuerySpec{{Expr: wafIncomplete("namespace, engine"), Legend: "{{namespace}}/{{engine}}"}},
		}),
		countTable(panels.CountTableConfig{
			ID:          1063,
			Title:       "Incomplete inspections by Engine and reason",
			Description: "Requests the WAF did not inspect completely over the dashboard time range, by Engine and inspection_reason, largest first.",
			Expr:        sumBy("namespace, engine, inspection_reason", "increase("+incomplete+"[$__range])"),
			Labels:      []string{"namespace", "engine", "inspection_reason"},
			CountName:   "Incomplete",
		}),
	}}
}

// ruleAnalysis reads the per-rule counter of the driver metrics contract. Its
// rankings leave out the rule_id="other" overflow bucket, which is no rule.
func ruleAnalysis() section {
	hits := "coraza_waf_rule_hits_total{" + wafSelector + `, rule_id!="other"}`
	blockingHits := "coraza_waf_rule_hits_total{" + wafSelector + `, rule_id!="other", outcome="block"}`
	return section{id: 1030, title: "Rule analysis", collapsed: true, height: 8, panels: []placed{
		countTable(panels.CountTableConfig{
			ID:          1031,
			Title:       "Top 10 rules by hits",
			Description: "The ten rule and outcome pairs with the most hits over the dashboard time range, from coraza_waf_rule_hits_total in the driver metrics contract (top 200 rules per Engine; the rest, counted as rule_id other, are left out here). The bundled envoy-coraza filter and the sample collector do not produce it, so this row has no data until a driver or collector does.",
			Expr:        "topk(10, " + sumBy("rule_id, outcome", "increase("+hits+"[$__range])") + ")",
			Labels:      []string{"rule_id", "outcome"},
			CountName:   "Hits",
		}),
		series(panels.TimeseriesPanelConfig{
			ID:          1032,
			Title:       "Top 5 blocking rules",
			Description: "Blocking hits per second (5m rate) of the five rules with the most blocking hits over the dashboard time range, from coraza_waf_rule_hits_total, without the rule_id other overflow bucket; see Top 10 rules by hits for when it has data.",
			Unit:        "ops",
			Hue:         panels.ProblemHue,
			Queries: []prom.QuerySpec{{
				Expr: sumBy("rule_id", "rate("+blockingHits+dataplaneWindow+")") + " and on (rule_id) topk(5, " +
					sumBy("rule_id", "increase("+blockingHits+"[$__range] @ end())") + ")",
				Legend: "rule {{rule_id}}",
			}},
		}),
	}}
}

// istioTraffic shows what the selected Gateways answered, from Istio's metrics.
func istioTraffic() section {
	return section{id: 1040, title: "Istio traffic", collapsed: true, height: 8, panels: []placed{
		series(panels.TimeseriesPanelConfig{
			ID:           1041,
			Title:        "Gateway responses by status code",
			Description:  "Responses the selected Gateways sent per second by HTTP status (5m rate, Istio istio_requests_total). A WAF block answers with its rule's status, 403 by default; the WAF connector refuses with 400, 413, 415, 421, 431, 501, 502 or 503. Each line takes its status class color: 2xx green, 3xx blue, 4xx orange, 5xx red.",
			Unit:         "reqps",
			SeriesColors: panels.StatusCodeColors(),
			Queries: []prom.QuerySpec{
				{Expr: gatewayResponses("response_code", `response_code!~"5.."`), Legend: "{{response_code}}"},
				{Expr: gatewayResponses("response_code", `response_code=~"5.."`), Legend: "{{response_code}} error"},
			},
		}),
		series(panels.TimeseriesPanelConfig{
			ID:          1042,
			Title:       "Gateway 5xx ratio (5m)",
			Description: "5xx responses per response, per Gateway workload (namespace/Deployment), over 5m; the Gateway 5xx ratio stat is the same ratio across the selected Gateways. No data when a Gateway sent nothing.",
			Unit:        "percentunit",
			Hue:         panels.ProblemHue,
			SoftMax:     floatPtr(1),
			Queries: []prom.QuerySpec{{
				Expr:   gatewayErrorRatio(workloadLabels),
				Legend: "{{source_workload_namespace}}/{{source_workload}}",
			}},
		}),
		series(panels.TimeseriesPanelConfig{
			ID:          1043,
			Title:       "Gateway request duration (p50, p99)",
			Description: "Request duration at the selected Gateways, which includes WAF inspection and the backend: median and 99th percentile per Gateway workload (Istio istio_request_duration_milliseconds).",
			Unit:        "ms",
			Queries: []prom.QuerySpec{
				{Expr: istioDurationQuantile("0.99"), Legend: "{{source_workload_namespace}}/{{source_workload}} p99"},
				{Expr: istioDurationQuantile("0.50"), Legend: "{{source_workload_namespace}}/{{source_workload}} p50"},
			},
		}),
		series(panels.TimeseriesPanelConfig{
			ID:          1044,
			Title:       "WAF-reported vs Gateway requests",
			Description: "Requests the WAF access logs reported for the selected Engines next to the requests Istio counted on the selected Gateways (5m rate). When the Gateway picker holds those Engines' Gateways, as with All, the two lines track each other while every selected Engine has observability enabled; a WAF line below the Gateway line means access logs are lost on the way to the collector. The WAF line follows the Engine picker only: when the selected Engines protect different Gateways and only one Gateway is selected, it still counts the traffic of every selected Engine, while the Istio line counts only that Gateway's, so the lines differ with no logs lost. Select that Gateway's Engine as well to compare them.",
			Unit:        "reqps",
			Queries: []prom.QuerySpec{
				{Expr: wafRequests("", ""), Legend: "WAF-reported"},
				{Expr: gatewayResponses("", ""), Legend: "Gateway (Istio)"},
			},
		}),
	}}
}

// envoyInternals shows the WAF filter's runtime inside the Gateway proxies.
func envoyInternals() section {
	return section{id: 1050, title: "Envoy internals", collapsed: true, height: 8, panels: []placed{
		series(panels.TimeseriesPanelConfig{
			ID:          1051,
			Title:       "Wasm VMs per pod",
			Description: "Wasm VMs running on each selected Gateway pod that reports Envoy stats (Envoy stat envoy_wasm_envoy_wasm_runtime_v8_active), 0 for a pod that never created one; a pod whose Envoy stats are not scraped has no line. Envoy counts every Wasm VM in the proxy, so another Wasm extension keeps a pod above 0. The Wasm VMs stat shows the lowest line." + longGatewayNote,
			Unit:        "none",
			Queries:     []prom.QuerySpec{{Expr: wasmVMsByPod(), Legend: "{{pod}}"}},
		}),
		series(panels.TimeseriesPanelConfig{
			ID:          1052,
			Title:       "Wasm VMs created",
			Description: "Wasm VMs each selected Gateway pod created (5m increase). Envoy creates them when a pod starts and when the VM's identity changes: a new WAF module, or a new delivery tag in the VM ID, which the operator sets after it restarts or a proxy rejects a configuration. Other rule updates reuse the running VMs." + longGatewayNote,
			Unit:        "none",
			Queries:     []prom.QuerySpec{{Expr: gatewayPodIncrease("envoy_wasm_envoy_wasm_runtime_v8_created"), Legend: "{{pod}} created"}},
		}),
		series(panels.TimeseriesPanelConfig{
			ID:          1053,
			Title:       "Wasm module loads",
			Description: "WAF module downloads from the operator's asset server per selected Gateway pod, and loads served from Envoy's module cache (5m increase). A fetch failure keeps a new module from loading; compare WASM asset requests on the Overview." + longGatewayNote,
			Unit:        "none",
			Queries: []prom.QuerySpec{
				{Expr: gatewayPodIncrease("envoy_wasm_remote_load_fetch_successes"), Legend: "{{pod}} fetched"},
				{Expr: gatewayPodIncrease("envoy_wasm_remote_load_cache_hits"), Legend: "{{pod}} cache hit"},
				{Expr: gatewayPodIncrease("envoy_wasm_remote_load_fetch_failures"), Legend: "{{pod}} fetch failure"},
			},
		}),
		series(panels.TimeseriesPanelConfig{
			ID:          1054,
			Title:       "Listener updates (LDS)",
			Description: "Listener configuration from istiod that each selected Gateway pod accepted, rejected or failed to fetch (5m increase). The WAF filter and its access logger reach the listeners through EnvoyFilters in these updates; after a rejection the pod keeps its previous listeners." + longGatewayNote,
			Unit:        "none",
			Queries: []prom.QuerySpec{
				{Expr: gatewayPodIncrease("envoy_listener_manager_lds_update_success"), Legend: "{{pod}} accepted"},
				{Expr: gatewayPodIncrease("envoy_listener_manager_lds_update_rejected"), Legend: "{{pod}} rejected"},
				{Expr: gatewayPodIncrease("envoy_listener_manager_lds_update_failure"), Legend: "{{pod}} failure"},
			},
		}),
		series(panels.TimeseriesPanelConfig{
			ID:          1055,
			Title:       "Gateway proxy CPU (cores)",
			Description: "CPU the istio-proxy container of each selected Gateway pod uses (cAdvisor, 5m rate), WAF inspection included; it grows with the rules in force and the bodies inspected." + longGatewayNote,
			Unit:        "short",
			Queries: []prom.QuerySpec{{
				Expr: onGatewayPods(sumBy("namespace, pod",
					"rate(container_cpu_usage_seconds_total{"+gatewayPodSelector+`, container="istio-proxy"}`+dataplaneWindow+")")),
				Legend: "{{pod}}",
			}},
		}),
		series(panels.TimeseriesPanelConfig{
			ID:          1056,
			Title:       "Gateway proxy memory",
			Description: "Working-set memory of the istio-proxy container of each selected Gateway pod (cAdvisor), Wasm VMs included. Each WAF root context, one per Envoy worker, may retain 64 MiB of bodies, and Wasm memory never shrinks, so a peak stays." + longGatewayNote,
			Unit:        "bytes",
			Queries: []prom.QuerySpec{{
				Expr:   gatewayPodGauge("container_memory_working_set_bytes", `container="istio-proxy"`),
				Legend: "{{pod}}",
			}},
		}),
	}}
}
