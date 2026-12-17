package panels

import (
	cog "github.com/grafana/grafana-foundation-sdk/go/cog"
	"github.com/grafana/grafana-foundation-sdk/go/common"
	"github.com/grafana/grafana-foundation-sdk/go/dashboard"
	"github.com/grafana/grafana-foundation-sdk/go/timeseries"

	"github.com/networking-incubator/coraza-kubernetes-operator/tools/grafana-dashboards/internal/prom"
)

// TimeseriesPanelConfig configures a timeseries panel matching the Python generator defaults.
type TimeseriesPanelConfig struct {
	ID          uint32
	Title       string
	Description string
	Unit        string
	GridPos     dashboard.GridPos
	Queries     []prom.QuerySpec
	// Hue colors every series in shades of one color: empty is calm blue, a
	// panel that only plots problems (errors, failures) passes ProblemHue.
	Hue string
	// Thresholds draw dashed reference lines, for example at an alert value.
	Thresholds []ThresholdStep
	// SoftMax keeps the axis at least this high, for example 1 for a ratio,
	// and lets it grow when a value goes past it.
	SoftMax *float64
	// LimitSeries matches series drawn as a grey dashed limit line, for example
	// a configured maximum.
	LimitSeries string
	// SeriesColors give the series whose legend matches a regex a fixed color,
	// for example StatusCodeColors. They come after the problem-series
	// override, so a series that both match takes its SeriesColors color.
	SeriesColors []SeriesColor
}

// SeriesColor is the fixed color of the series whose legend matches Regex,
// which Grafana reads as /.../ like problemSeries.
type SeriesColor struct {
	Regex string
	Color string
}

// StatusCodeColors color a series whose legend starts with an HTTP status code
// by the code's class: 2xx green and 3xx blue stay calm, 4xx orange and 5xx
// red are warm.
func StatusCodeColors() []SeriesColor {
	return []SeriesColor{
		{Regex: "/^2[0-9]{2}( |$)/", Color: "green"},
		{Regex: "/^3[0-9]{2}( |$)/", Color: "blue"},
		{Regex: "/^4[0-9]{2}( |$)/", Color: "orange"},
		{Regex: "/^5[0-9]{2}( |$)/", Color: ProblemHue},
	}
}

// ProblemHue is the color of series and panels that show problems.
const ProblemHue = "red"

// problemSeries matches legends of series that count problems, so they stay
// warm whatever the panel's hue. Grafana reads /.../i as a substring regex; a
// word counts only at the start or after a space, so a pod name never matches.
const problemSeries = "/(^| )(rejected|failure|error|invalid|refused|blocked|stream limit|throttled|hash mismatch|cold reconstruction)( |$)/i"

// TimeseriesPanel builds a timeseries panel: series in shades of one calm hue,
// problem series in ProblemHue.
func TimeseriesPanel(cfg TimeseriesPanelConfig) *timeseries.PanelBuilder {
	unit := cfg.Unit
	if unit == "" {
		unit = "short"
	}
	hue := cfg.Hue
	if hue == "" {
		hue = "blue"
	}

	spanNulls := common.BoolOrFloat64{Bool: cog.ToPtr(true)}

	b := timeseries.NewPanelBuilder().
		Id(cfg.ID).
		Title(cfg.Title).
		Description(cfg.Description).
		Datasource(prom.Datasource()).
		GridPos(cfg.GridPos).
		Unit(unit).
		ColorScheme(dashboard.NewFieldColorBuilder().Mode(dashboard.FieldColorModeIdShades).FixedColor(hue)).
		WithOverride(byRegexp(problemSeries), []dashboard.DynamicConfigValue{fixedColor(ProblemHue)}).
		DrawStyle(common.GraphDrawStyleLine).
		FillOpacity(10).
		LineWidth(1).
		ShowPoints(common.VisibilityModeNever).
		AxisSoftMin(0).
		SpanNulls(spanNulls).
		Legend(common.NewVizLegendOptionsBuilder().
			DisplayMode(common.LegendDisplayModeList).
			Placement(common.LegendPlacementBottom).
			ShowLegend(true),
		).
		Tooltip(common.NewVizTooltipOptionsBuilder().
			Mode(common.TooltipDisplayModeMulti).
			Sort(common.SortOrderDescending),
		).
		Targets(prom.Queries(cfg.Queries))
	for _, sc := range cfg.SeriesColors {
		b = b.WithOverride(byRegexp(sc.Regex), []dashboard.DynamicConfigValue{fixedColor(sc.Color)})
	}
	if cfg.LimitSeries != "" {
		b = b.WithOverride(byRegexp(cfg.LimitSeries), []dashboard.DynamicConfigValue{
			fixedColor("#8e8e8e"), // neutral grey in both themes
			{Id: "custom.lineStyle", Value: map[string]any{"fill": "dash", "dash": []int{10, 10}}},
			{Id: "custom.fillOpacity", Value: 0},
		})
	}
	if len(cfg.Thresholds) > 0 {
		b = b.Thresholds(AbsoluteThresholds(cfg.Thresholds)).
			ThresholdsStyle(common.NewGraphThresholdsStyleConfigBuilder().Mode(common.GraphThresholdsStyleModeDashed))
	}
	if cfg.SoftMax != nil {
		b = b.AxisSoftMax(*cfg.SoftMax)
	}
	return b
}

func byRegexp(regex string) dashboard.MatcherConfig {
	return dashboard.MatcherConfig{Id: "byRegexp", Options: regex}
}

func fixedColor(color string) dashboard.DynamicConfigValue {
	return dashboard.DynamicConfigValue{Id: "color", Value: map[string]any{"mode": "fixed", "fixedColor": color}}
}
