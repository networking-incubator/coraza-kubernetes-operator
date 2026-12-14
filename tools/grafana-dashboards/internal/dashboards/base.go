package dashboards

import (
	cog "github.com/grafana/grafana-foundation-sdk/go/cog"
	"github.com/grafana/grafana-foundation-sdk/go/dashboard"
)

func overviewBaseBuilder() *dashboard.DashboardBuilder {
	return dashboard.NewDashboardBuilder("Coraza Operator — Overview").
		Uid("coraza-operator-overview").
		Tags([]string{"coraza", "operator", "control-plane", "waf"}).
		Timezone("browser").
		Editable().
		Tooltip(dashboard.DashboardCursorSyncCrosshair).
		Refresh("30s").
		Time("now-1h", "now").
		Version(1).
		Link(resourcesDrillDown()).
		Link(dataplaneLink()).
		WithVariable(dashboard.NewDatasourceVariableBuilder("DS_PROMETHEUS").
			Label("Datasource").
			Type("prometheus"),
		).
		Annotation(builtInAnnotations())
}

// gatewayClasses is the default Gateway class picker: the GatewayClasses of
// upstream Istio and OpenShift, as a regex alternation.
const gatewayClasses = "istio|openshift-default"

// dataplaneBaseBuilder starts the WAF dataplane dashboard. Its pickers chain
// from the operator's coraza_engine_info: Namespace, then the Engines there,
// then the Gateways those Engines target. Gateway class names the suffix of
// the Gateways' Deployments, which Istio names <gateway>-<class>.
func dataplaneBaseBuilder() *dashboard.DashboardBuilder {
	return dashboard.NewDashboardBuilder("Coraza Operator — WAF dataplane").
		Uid("coraza-operator-dataplane").
		Tags([]string{"coraza", "operator", "data-plane", "waf"}).
		Timezone("browser").
		Editable().
		Tooltip(dashboard.DashboardCursorSyncCrosshair).
		Refresh("30s").
		Time("now-1h", "now").
		Version(1).
		Link(overviewLink()).
		Link(resourcesDrillDown()).
		WithVariable(dashboard.NewDatasourceVariableBuilder("DS_PROMETHEUS").
			Label("Datasource").
			Type("prometheus"),
		).
		WithVariable(prometheusQueryVariable(
			"namespace",
			"Namespace",
			`label_values(coraza_engine_info, namespace)`,
		)).
		WithVariable(prometheusQueryVariable(
			"engine",
			"Engine",
			`label_values(coraza_engine_info{namespace=~"$namespace"}, name)`,
		)).
		WithVariable(prometheusQueryVariable(
			"gateway",
			"Gateway",
			`label_values(coraza_engine_info{namespace=~"$namespace", name=~"$engine"}, target_name)`,
		)).
		WithVariable(dashboard.NewTextBoxVariableBuilder("gateway_class").
			Label("Gateway class").
			Description("GatewayClass of the selected Gateways, a regex such as istio|openshift-default. " +
				"Istio names a Gateway's Deployment and pods <gateway>-<class>; the Istio and Envoy panels find them by it.").
			DefaultValue(dashboard.StringOrMap{String: cog.ToPtr(gatewayClasses)}).
			Current(dashboard.VariableOption{
				Selected: cog.ToPtr(true),
				Text:     dashboard.StringOrArrayOfString{String: cog.ToPtr(gatewayClasses)},
				Value:    dashboard.StringOrArrayOfString{String: cog.ToPtr(gatewayClasses)},
			}),
		).
		Annotation(builtInAnnotations())
}

// resourcesDrillDown links to the Resources dashboard, keeping the time range.
func resourcesDrillDown() *dashboard.DashboardLinkBuilder {
	return dashboard.NewDashboardLinkBuilder("Resource drill-down").
		Type(dashboard.DashboardLinkTypeLink).
		Url("/d/coraza-operator-resources/coraza-operator-resources?${__url_time_range}").
		Icon("external link")
}

// overviewLink links to the Overview dashboard, keeping the time range.
func overviewLink() *dashboard.DashboardLinkBuilder {
	return dashboard.NewDashboardLinkBuilder("Overview").
		Type(dashboard.DashboardLinkTypeLink).
		Url("/d/coraza-operator-overview/coraza-operator-overview?${__url_time_range}").
		Icon("dashboard")
}

// dataplaneLink links to the WAF dataplane dashboard, keeping the time range.
func dataplaneLink() *dashboard.DashboardLinkBuilder {
	return dashboard.NewDashboardLinkBuilder("WAF dataplane").
		Type(dashboard.DashboardLinkTypeLink).
		Url("/d/coraza-operator-dataplane/coraza-operator-dataplane?${__url_time_range}").
		Icon("dashboard")
}
