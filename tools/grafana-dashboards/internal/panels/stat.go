package panels

import (
	cog "github.com/grafana/grafana-foundation-sdk/go/cog"
	"github.com/grafana/grafana-foundation-sdk/go/common"
	"github.com/grafana/grafana-foundation-sdk/go/dashboard"
	"github.com/grafana/grafana-foundation-sdk/go/stat"

	"github.com/networking-incubator/coraza-kubernetes-operator/tools/grafana-dashboards/internal/prom"
)

// StatPanelConfig configures a single-value stat panel.
type StatPanelConfig struct {
	ID          uint32
	Title       string
	Description string
	Expr        string
	Unit        string
	GridPos     dashboard.GridPos
	Steps       []ThresholdStep
	// GraphMode adds a sparkline of the value's history; empty means none.
	GraphMode common.BigValueGraphMode
	// Mappings replace values with text, so a state does not rely on color alone.
	Mappings []dashboard.ValueMapping
	// Links open from the panel, for example a drill-down dashboard.
	Links []cog.Builder[dashboard.DashboardLink]
}

// StatPanel builds a stat panel. The value and its sparkline take the threshold
// color, so a healthy step should be "text" to keep healthy tiles calm and
// their sparklines visible.
func StatPanel(cfg StatPanelConfig) *stat.PanelBuilder {
	// Without a sparkline the stat shows the current value only: an instant
	// query returns nothing once the series is stale, where a range query
	// would let lastNotNull show an old sample as current.
	graphMode := cfg.GraphMode
	query := prom.Query(cfg.Expr)
	if graphMode == "" {
		graphMode = common.BigValueGraphModeNone
		query = prom.InstantQueryWithRef(cfg.Expr, "A", "")
	}
	b := stat.NewPanelBuilder().
		Id(cfg.ID).
		Title(cfg.Title).
		Description(cfg.Description).
		Datasource(prom.Datasource()).
		GridPos(cfg.GridPos).
		Unit(cfg.Unit).
		ColorScheme(dashboard.NewFieldColorBuilder().Mode(dashboard.FieldColorModeIdThresholds)).
		Thresholds(AbsoluteThresholds(cfg.Steps)).
		ColorMode(common.BigValueColorModeValue).
		GraphMode(graphMode).
		ReduceOptions(common.NewReduceDataOptionsBuilder().Calcs([]string{"lastNotNull"})).
		WithTarget(query)
	if len(cfg.Mappings) > 0 {
		b = b.Mappings(cfg.Mappings)
	}
	if len(cfg.Links) > 0 {
		b = b.Links(cfg.Links)
	}
	return b
}
