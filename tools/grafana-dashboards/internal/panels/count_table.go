package panels

import (
	cog "github.com/grafana/grafana-foundation-sdk/go/cog"
	"github.com/grafana/grafana-foundation-sdk/go/common"
	"github.com/grafana/grafana-foundation-sdk/go/dashboard"
	"github.com/grafana/grafana-foundation-sdk/go/table"

	"github.com/networking-incubator/coraza-kubernetes-operator/tools/grafana-dashboards/internal/prom"
)

// CountTableConfig configures an instant table of counts, one row per label set.
type CountTableConfig struct {
	ID          uint32
	Title       string
	Description string
	Expr        string
	// Labels are the label columns, in order, before the count.
	Labels []string
	// CountName names the count column.
	CountName string
	GridPos   dashboard.GridPos
}

// CountTable builds an instant Prometheus table of label columns and a count,
// largest count first. Counts from increase() are extrapolated estimates, so
// they show without decimals.
func CountTable(cfg CountTableConfig) *table.PanelBuilder {
	indexByName := make(map[string]int, len(cfg.Labels)+1)
	for i, label := range cfg.Labels {
		indexByName[label] = i
	}
	indexByName["Value"] = len(cfg.Labels)

	return table.NewPanelBuilder().
		Id(cfg.ID).
		Title(cfg.Title).
		Description(cfg.Description).
		Datasource(prom.Datasource()).
		GridPos(cfg.GridPos).
		Unit("short").
		Decimals(0).
		CellHeight(common.TableCellHeightSm).
		ShowHeader(true).
		Footer(common.NewTableFooterOptionsBuilder().Show(false)).
		WithTarget(prom.TableQuery(cfg.Expr, "A")).
		WithTransformation(dashboard.DataTransformerConfig{
			Id: "organize",
			Options: map[string]any{
				"excludeByName": map[string]bool{"Time": true},
				"indexByName":   indexByName,
				"renameByName":  map[string]string{"Value": cfg.CountName},
			},
		}).
		SortBy([]cog.Builder[common.TableSortByFieldState]{
			common.NewTableSortByFieldStateBuilder().DisplayName(cfg.CountName).Desc(true),
		})
}
